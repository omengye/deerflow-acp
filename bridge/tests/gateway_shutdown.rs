#![cfg(unix)]

use std::{
    fs,
    process::{Child, Command, Stdio},
    time::Duration,
};

use reqwest::{Client, Response};
use tokio::{
    io::{AsyncBufReadExt, AsyncReadExt, AsyncWriteExt, BufReader},
    net::{TcpListener, TcpStream},
    time::{sleep, timeout},
};

const TOKEN: &str = "gateway-test-token-for-loopback-only";

struct Gateway {
    child: Child,
    root: tempfile::TempDir,
    daemon: TcpListener,
}

impl Drop for Gateway {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

impl Gateway {
    async fn launch() -> Self {
        let root = tempfile::tempdir().unwrap();
        let daemon = TcpListener::bind("127.0.0.1:0").await.unwrap();
        let endpoint = serde_json::json!({
            "host": "127.0.0.1", "port": daemon.local_addr().unwrap().port(),
            "token": "local", "pid": std::process::id(), "build_id": "test", "config_path": ""
        });
        fs::write(root.path().join("endpoint.json"), endpoint.to_string()).unwrap();
        let child = Command::new(env!("CARGO_BIN_EXE_deerflow-acp"))
            .args(["--gateway", "--gateway-multi-session", "--no-auto-start"])
            .args([
                "--listen",
                "127.0.0.1:0",
                "--workspace",
                ".",
                "--runtime-dir",
                ".",
            ])
            .current_dir(root.path())
            .env_remove("DEER_FLOW_CONFIG_PATH")
            .env_remove("DEER_FLOW_PORTABLE_ROOT")
            .env_remove("DEERFLOW_GO_DATA_DIR")
            .env("DEER_FLOW_ACP_GATEWAY_TOKEN", TOKEN)
            .env("TOKIO_WORKER_THREADS", "2")
            .stderr(Stdio::from(
                fs::File::create(root.path().join("log")).unwrap(),
            ))
            .spawn()
            .unwrap();
        Self {
            child,
            root,
            daemon,
        }
    }

    async fn handshake(&self, command: &str) -> BufReader<TcpStream> {
        let mut stream = BufReader::new(self.daemon.accept().await.unwrap().0);
        let mut line = String::new();
        stream.read_line(&mut line).await.unwrap();
        assert_eq!(line, format!("DFACP/1 local {command}\n"));
        stream
    }

    async fn ready(&self) -> String {
        self.handshake("STATUS")
            .await
            .write_all(b"OK\n")
            .await
            .unwrap();
        loop {
            if let Some(addr) = self
                .log()
                .lines()
                .find_map(|line| line.strip_prefix("deerflow-acp: gateway listening on http://"))
            {
                return addr.to_owned();
            }
            sleep(Duration::from_millis(10)).await;
        }
    }

    fn log(&self) -> String {
        fs::read_to_string(self.root.path().join("log")).unwrap()
    }

    fn signal(&self, signal: &str) {
        let status = Command::new("kill")
            .args([signal, &self.child.id().to_string()])
            .status()
            .unwrap();
        assert!(status.success());
    }

    async fn wait(&mut self) {
        loop {
            if let Some(status) = self.child.try_wait().unwrap() {
                assert!(status.success(), "{status}: {}", self.log());
                assert!(self.root.path().join("endpoint.json").is_file());
                return;
            }
            sleep(Duration::from_millis(10)).await;
        }
    }
}

#[tokio::test]
async fn sigterm_interrupts_a_pending_daemon_probe() {
    let mut gateway = Gateway::launch().await;
    let _probe = timeout(Duration::from_secs(5), gateway.handshake("STATUS"))
        .await
        .unwrap();
    gateway.signal("-TERM");
    timeout(Duration::from_secs(2), gateway.wait())
        .await
        .unwrap();
}

#[tokio::test]
async fn sigterm_stops_an_idle_team_gateway() {
    timeout(Duration::from_secs(5), async {
        let mut gateway = Gateway::launch().await;
        gateway.ready().await;
        gateway.signal("-TERM");
        gateway.wait().await;
    })
    .await
    .unwrap();
}

async fn initialize(
    gateway: &Gateway,
    http: &Client,
    url: &str,
    before_reply: impl Future<Output = ()>,
) -> (Response, BufReader<TcpStream>) {
    let init = http
        .post(url)
        .bearer_auth(TOKEN)
        .header("content-type", "application/json")
        .body(r#"{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":2}}"#)
        .send();
    let reply = async {
        let mut socket = gateway.handshake("ACP").await;
        socket.write_all(b"OK\n").await.unwrap();
        let mut line = String::new();
        socket.read_line(&mut line).await.unwrap();
        assert_eq!(
            serde_json::from_str::<serde_json::Value>(&line).unwrap()["method"],
            "initialize"
        );
        before_reply.await;
        socket
            .write_all(b"{\"jsonrpc\":\"2.0\",\"id\":1,\"result\":{\"protocolVersion\":2}}\n")
            .await
            .unwrap();
        socket
    };
    let (response, socket) = tokio::join!(init, reply);
    (response.unwrap().error_for_status().unwrap(), socket)
}

// Keep a real SDK stream and its backing ACP socket open across shutdown.
async fn open_stream(
    gateway: &Gateway,
    http: &Client,
    url: &str,
) -> (Response, BufReader<TcpStream>) {
    let (response, socket) = initialize(gateway, http, url, async {}).await;
    let sse = http
        .get(url)
        .bearer_auth(TOKEN)
        .header(
            "acp-connection-id",
            response.headers()["acp-connection-id"].clone(),
        )
        .header("deerflow-stream-lease", "connection")
        .header("accept", "text/event-stream")
        .send()
        .await
        .unwrap()
        .error_for_status()
        .unwrap();
    assert_eq!(sse.headers()["content-type"], "text/event-stream");
    (sse, socket)
}

// Wait for the server to start reading the body before sending a signal.
async fn pending_post(addr: &str) -> TcpStream {
    let mut stream = TcpStream::connect(addr).await.unwrap();
    let request = format!(
        "POST /acp HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer {TOKEN}\r\n\
         Content-Type: application/json\r\nContent-Length: 2\r\nExpect: 100-continue\r\n\r\n"
    );
    stream.write_all(request.as_bytes()).await.unwrap();
    let mut buf = [0; 25];
    stream.read_exact(&mut buf).await.unwrap();
    assert_eq!(&buf, b"HTTP/1.1 100 Continue\r\n\r\n");
    stream
}

#[tokio::test]
async fn sigterm_ends_team_streams_and_drains_an_in_flight_post() {
    timeout(Duration::from_secs(10), async {
        let mut gateway = Gateway::launch().await;
        let addr = gateway.ready().await;
        let http = Client::builder().no_proxy().build().unwrap();
        let url = format!("http://{addr}/acp");
        let first = open_stream(&gateway, &http, &url).await;
        let second = open_stream(&gateway, &http, &url).await;
        // Hold the third client's response until both long-lived streams end.
        let (response, third) = initialize(&gateway, &http, &url, async {
            gateway.signal("-TERM");
            assert!(first.0.bytes().await.unwrap().is_empty());
            assert!(second.0.bytes().await.unwrap().is_empty());
        })
        .await;
        assert_eq!(response.status(), 200);
        let reply: serde_json::Value =
            serde_json::from_slice(&response.bytes().await.unwrap()).unwrap();
        assert_eq!(reply["result"]["protocolVersion"], 2);
        gateway.wait().await;
        assert!(!gateway.log().contains("drain timed out"));
        for mut socket in [first.1, second.1, third] {
            assert_eq!(socket.read(&mut [0]).await.unwrap(), 0);
        }
    })
    .await
    .unwrap();
}

#[tokio::test]
async fn sigint_bounds_the_wait_for_a_stalled_request() {
    timeout(Duration::from_secs(10), async {
        let mut gateway = Gateway::launch().await;
        let addr = gateway.ready().await;
        let _post = pending_post(&addr).await;
        gateway.signal("-INT");
        gateway.wait().await;
        assert!(gateway.log().contains("drain timed out"));
    })
    .await
    .unwrap();
}
