use std::io::{self, BufRead, BufReader, Read, Write};
use std::net::{SocketAddr, TcpStream};
use std::path::{Path, PathBuf};
use std::sync::{Arc, Condvar, Mutex};
use std::thread::JoinHandle;
use std::time::Duration;

use anyhow::{Context as _, bail};
use futures::channel::mpsc::{UnboundedReceiver, UnboundedSender, unbounded};
use serde::Deserialize;

use super::client::ToolCallInfo;

const CONNECT_TIMEOUT: Duration = Duration::from_secs(2);
const READ_TIMEOUT: Duration = Duration::from_secs(25);
const INITIAL_BACKOFF: Duration = Duration::from_millis(500);
const MAX_BACKOFF: Duration = Duration::from_secs(5);
const MAX_SSE_LINE_BYTES: usize = 1024 * 1024;

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub(super) struct EventsEndpoint {
    #[serde(default)]
    pub version: i32,
    pub addr: String,
    pub token: String,
    #[serde(default)]
    pub pid: u32,
}

#[derive(Clone, Debug, Default, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "camelCase")]
pub(super) struct JobToolSnapshot {
    #[serde(default)]
    pub team_id: String,
    #[serde(default)]
    pub root: String,
    #[serde(default)]
    pub job_id: String,
    #[serde(default)]
    pub tool_calls: Vec<ToolCallInfo>,
}

#[derive(Clone, Debug, Deserialize)]
#[serde(rename_all = "camelCase")]
struct WireStreamEvent {
    #[serde(default)]
    seq: u64,
    #[serde(rename = "type", default)]
    kind: String,
    #[serde(default)]
    team_id: String,
    #[serde(default)]
    root: String,
    #[serde(default)]
    job_id: String,
    #[serde(default)]
    status: String,
    #[serde(default)]
    tool_calls: Vec<ToolCallInfo>,
    #[serde(default)]
    jobs: Vec<JobToolSnapshot>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) enum TeamStreamSignal {
    Connected,
    Snapshot(Vec<JobToolSnapshot>),
    ToolCalls {
        team_id: String,
        root: String,
        job_id: String,
        tool_calls: Vec<ToolCallInfo>,
    },
    StateChanged {
        team_id: String,
        root: String,
        job_id: String,
        status: String,
    },
    Disconnected {
        endpoint_missing: bool,
    },
}

pub(super) fn events_endpoint_path(db_path: &Path) -> PathBuf {
    let mut raw = db_path.as_os_str().to_os_string();
    raw.push(".events.json");
    PathBuf::from(raw)
}

pub(super) fn read_events_endpoint(db_path: &Path) -> Option<EventsEndpoint> {
    let path = events_endpoint_path(db_path);
    let raw = std::fs::read_to_string(path).ok()?;
    let endpoint: EventsEndpoint = serde_json::from_str(&raw).ok()?;
    if endpoint.addr.trim().is_empty() || endpoint.token.trim().is_empty() {
        return None;
    }
    Some(endpoint)
}

#[derive(Default)]
struct StreamControl {
    stop: bool,
    kicked: bool,
}

pub(super) struct TeamEventStream {
    db_path: PathBuf,
    control: Arc<(Mutex<StreamControl>, Condvar)>,
    thread: Option<JoinHandle<()>>,
}

impl TeamEventStream {
    pub(super) fn start(db_path: PathBuf) -> (Self, UnboundedReceiver<TeamStreamSignal>) {
        let (tx, rx) = unbounded();
        let control = Arc::new((Mutex::new(StreamControl::default()), Condvar::new()));
        let bg_control = Arc::clone(&control);
        let bg_path = db_path.clone();
        let thread = std::thread::Builder::new()
            .name("team-sse-events".into())
            .spawn(move || run_stream_loop(bg_path, bg_control, tx))
            .ok();
        (
            Self {
                db_path,
                control,
                thread,
            },
            rx,
        )
    }

    pub(super) fn db_path(&self) -> &Path {
        &self.db_path
    }

    pub(super) fn kick(&self) {
        let (lock, cvar) = &*self.control;
        if let Ok(mut guard) = lock.lock() {
            guard.kicked = true;
            cvar.notify_all();
        }
    }

    pub(super) fn stop(&mut self) {
        let (lock, cvar) = &*self.control;
        if let Ok(mut guard) = lock.lock() {
            guard.stop = true;
            cvar.notify_all();
        }
        // Detach rather than blocking the UI thread if a TCP read is in flight.
        let _ = self.thread.take();
    }
}

impl Drop for TeamEventStream {
    fn drop(&mut self) {
        self.stop();
    }
}

fn should_stop(control: &(Mutex<StreamControl>, Condvar)) -> bool {
    control.0.lock().map(|g| g.stop).unwrap_or(true)
}

fn wait_backoff(control: &(Mutex<StreamControl>, Condvar), duration: Duration) -> bool {
    let (lock, cvar) = control;
    let Ok(mut guard) = lock.lock() else {
        return true;
    };
    if guard.stop {
        return true;
    }
    if guard.kicked {
        guard.kicked = false;
        return false;
    }
    let (mut guard, _) = cvar.wait_timeout(guard, duration).unwrap_or_else(|e| e.into_inner());
    guard.kicked = false;
    guard.stop
}

fn run_stream_loop(
    db_path: PathBuf,
    control: Arc<(Mutex<StreamControl>, Condvar)>,
    tx: UnboundedSender<TeamStreamSignal>,
) {
    let mut backoff = INITIAL_BACKOFF;
    let mut was_connected = false;
    let mut reported_missing = false;

    while !should_stop(&control) {
        let Some(endpoint) = read_events_endpoint(&db_path) else {
            if was_connected || !reported_missing {
                was_connected = false;
                reported_missing = true;
                if tx
                    .unbounded_send(TeamStreamSignal::Disconnected {
                        endpoint_missing: true,
                    })
                    .is_err()
                {
                    break;
                }
            }
            if wait_backoff(&control, backoff) {
                break;
            }
            backoff = (backoff * 2).min(MAX_BACKOFF);
            continue;
        };
        reported_missing = false;

        match stream_once(&endpoint, &control, &tx, &mut was_connected) {
            Ok(()) => {
                backoff = INITIAL_BACKOFF;
            }
            Err(_) => {
                if was_connected {
                    was_connected = false;
                    backoff = INITIAL_BACKOFF;
                }
                let endpoint_missing = read_events_endpoint(&db_path).is_none();
                if tx
                    .unbounded_send(TeamStreamSignal::Disconnected { endpoint_missing })
                    .is_err()
                {
                    break;
                }
                if wait_backoff(&control, backoff) {
                    break;
                }
                backoff = (backoff * 2).min(MAX_BACKOFF);
            }
        }
    }
}

fn stream_once(
    endpoint: &EventsEndpoint,
    control: &(Mutex<StreamControl>, Condvar),
    tx: &UnboundedSender<TeamStreamSignal>,
    was_connected: &mut bool,
) -> anyhow::Result<()> {
    let addr: SocketAddr = endpoint
        .addr
        .parse()
        .with_context(|| tr!("deerflow.team.event_url", address = endpoint.addr))?;
    if !addr.ip().is_loopback() {
        bail!(tr!(
            "deerflow.team.external_stream",
            address = endpoint.addr
        ));
    }
    let mut stream = TcpStream::connect_timeout(&addr, CONNECT_TIMEOUT)?;
    stream.set_read_timeout(Some(READ_TIMEOUT))?;
    stream.set_write_timeout(Some(CONNECT_TIMEOUT))?;
    let request = format!(
        "GET /events HTTP/1.1\r\nHost: {}\r\nAuthorization: Bearer {}\r\nAccept: text/event-stream\r\nConnection: keep-alive\r\n\r\n",
        endpoint.addr, endpoint.token
    );
    stream.write_all(request.as_bytes())?;
    stream.flush()?;

    let mut reader = BufReader::new(stream);
    let mut status_line = String::new();
    if reader.read_line(&mut status_line)? == 0 {
        bail!(crate::i18n::label("deerflow.team.stream_closed"));
    }
    if !status_line.starts_with("HTTP/1.1 200") && !status_line.starts_with("HTTP/1.0 200") {
        bail!(tr!(
            "deerflow.team.stream_status",
            status = status_line.trim()
        ));
    }

    let mut chunked = false;
    loop {
        let mut header = String::new();
        if reader.read_line(&mut header)? == 0 {
            bail!(crate::i18n::label("deerflow.team.stream_headers"));
        }
        let trimmed = header.trim();
        if trimmed.is_empty() {
            break;
        }
        if let Some((name, value)) = trimmed.split_once(':')
            && name.eq_ignore_ascii_case("transfer-encoding")
            && value.to_ascii_lowercase().contains("chunked")
        {
            chunked = true;
        }
    }

    *was_connected = true;
    if tx.unbounded_send(TeamStreamSignal::Connected).is_err() {
        return Ok(());
    }

    if chunked {
        let mut body = BufReader::new(ChunkedReader::new(reader));
        read_sse_frames(&mut body, control, tx)
    } else {
        read_sse_frames(&mut reader, control, tx)
    }
}

fn read_sse_frames<R: BufRead>(
    reader: &mut R,
    control: &(Mutex<StreamControl>, Condvar),
    tx: &UnboundedSender<TeamStreamSignal>,
) -> anyhow::Result<()> {
    let mut event_name = String::new();
    let mut data_lines: Vec<String> = Vec::new();
    let mut line_buf = String::new();

    loop {
        if should_stop(control) {
            return Ok(());
        }
        line_buf.clear();
        let n = match reader.read_line(&mut line_buf) {
            Ok(n) => n,
            Err(err)
                if matches!(
                    err.kind(),
                    io::ErrorKind::WouldBlock | io::ErrorKind::TimedOut
                ) =>
            {
                if should_stop(control) {
                    return Ok(());
                }
                bail!(crate::i18n::label("deerflow.team.stream_timeout"));
            }
            Err(err) => return Err(err.into()),
        };
        if n == 0 {
            bail!(crate::i18n::label("deerflow.team.stream_eof"));
        }
        if line_buf.len() > MAX_SSE_LINE_BYTES {
            bail!(crate::i18n::label("deerflow.team.stream_limit"));
        }
        let line = line_buf.trim_end_matches(['\r', '\n']);
        if line.is_empty() {
            if !data_lines.is_empty() {
                let payload = data_lines.join("\n");
                if let Some(signal) = parse_sse_signal(&event_name, &payload)
                    && tx.unbounded_send(signal).is_err()
                {
                    return Ok(());
                }
            }
            event_name.clear();
            data_lines.clear();
            continue;
        }
        if line.starts_with(':') {
            continue;
        }
        if let Some(rest) = line.strip_prefix("event:") {
            event_name = rest.trim().to_owned();
        } else if let Some(rest) = line.strip_prefix("data:") {
            let value = rest.strip_prefix(' ').unwrap_or(rest);
            data_lines.push(value.to_owned());
        }
    }
}

fn parse_sse_signal(event_name: &str, payload: &str) -> Option<TeamStreamSignal> {
    let parsed: WireStreamEvent = serde_json::from_str(payload).ok()?;
    let _ = parsed.seq;
    let kind = if !parsed.kind.is_empty() {
        parsed.kind.as_str()
    } else {
        event_name
    };
    match kind {
        "snapshot" => Some(TeamStreamSignal::Snapshot(parsed.jobs)),
        "tool_calls" => Some(TeamStreamSignal::ToolCalls {
            team_id: parsed.team_id,
            root: parsed.root,
            job_id: parsed.job_id,
            tool_calls: parsed.tool_calls,
        }),
        "state_changed" => Some(TeamStreamSignal::StateChanged {
            team_id: parsed.team_id,
            root: parsed.root,
            job_id: parsed.job_id,
            status: parsed.status,
        }),
        _ => None,
    }
}

/// Decodes HTTP/1.1 `Transfer-Encoding: chunked` streams transparently.
struct ChunkedReader<R: BufRead> {
    inner: R,
    remaining: usize,
    eof: bool,
}

impl<R: BufRead> ChunkedReader<R> {
    fn new(inner: R) -> Self {
        Self {
            inner,
            remaining: 0,
            eof: false,
        }
    }

    fn read_next_chunk_size(&mut self) -> io::Result<usize> {
        let mut line = String::new();
        let n = self.inner.read_line(&mut line)?;
        if n == 0 {
            self.eof = true;
            return Ok(0);
        }
        let trimmed = line.trim();
        let size_hex = trimmed.split(';').next().unwrap_or("").trim();
        let size = usize::from_str_radix(size_hex, 16).map_err(|_| {
            io::Error::new(
                io::ErrorKind::InvalidData,
                format!("invalid chunk size: {trimmed}"),
            )
        })?;
        if size == 0 {
            self.eof = true;
            // Drain trailing headers until empty line.
            loop {
                let mut trailer = String::new();
                if self.inner.read_line(&mut trailer)? == 0 || trailer.trim().is_empty() {
                    break;
                }
            }
        }
        Ok(size)
    }

    fn consume_crlf(&mut self) -> io::Result<()> {
        let mut tail = String::new();
        let _ = self.inner.read_line(&mut tail)?;
        Ok(())
    }
}

impl<R: BufRead> Read for ChunkedReader<R> {
    fn read(&mut self, buf: &mut [u8]) -> io::Result<usize> {
        if self.eof || buf.is_empty() {
            return Ok(0);
        }
        if self.remaining == 0 {
            self.remaining = self.read_next_chunk_size()?;
            if self.remaining == 0 {
                return Ok(0);
            }
        }
        let to_read = self.remaining.min(buf.len());
        let n = self.inner.read(&mut buf[..to_read])?;
        if n == 0 {
            self.eof = true;
            return Ok(0);
        }
        self.remaining -= n;
        if self.remaining == 0 {
            self.consume_crlf()?;
        }
        Ok(n)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::io::Cursor;
    use std::net::TcpListener;

    #[test]
    fn chunked_reader_decodes_split_utf8_and_sse_lines() {
        let frame = "event: tool_calls\ndata: {\"type\":\"tool_calls\",\"jobId\":\"j1\",\"toolCalls\":[{\"callId\":\"c1\",\"name\":\"read_file\",\"status\":\"completed\",\"summary\":\"说明.md\"}]}\n\n";
        let bytes = frame.as_bytes();
        // Deliberately split inside a multi-byte UTF-8 character.
        let split = bytes.len() - 18;
        let mut wire = Vec::new();
        write!(&mut wire, "{:x}\r\n", split).unwrap();
        wire.extend_from_slice(&bytes[..split]);
        wire.extend_from_slice(b"\r\n");
        write!(&mut wire, "{:x}\r\n", bytes.len() - split).unwrap();
        wire.extend_from_slice(&bytes[split..]);
        wire.extend_from_slice(b"\r\n0\r\n\r\n");

        let mut decoded = String::new();
        ChunkedReader::new(BufReader::new(Cursor::new(wire)))
            .read_to_string(&mut decoded)
            .unwrap();
        assert_eq!(decoded, frame);
    }

    #[test]
    fn sse_frame_parser_handles_snapshot_tool_calls_and_state_changed() {
        let mut body = Cursor::new(
            concat!(
                ": ping\n\n",
                "event: snapshot\n",
                "data: {\"seq\":0,\"type\":\"snapshot\",\"jobs\":[{\"teamId\":\"t1\",\"root\":\"r1\",\"jobId\":\"j1\",\"toolCalls\":[{\"callId\":\"c1\",\"name\":\"read_file\",\"status\":\"in_progress\"}]}]}\n\n",
                "event: tool_calls\n",
                "data: {\"seq\":1,\"type\":\"tool_calls\",\"teamId\":\"t1\",\"root\":\"r1\",\"jobId\":\"j1\",\"toolCalls\":[{\"callId\":\"c1\",\"name\":\"read_file\",\"status\":\"completed\"}]}\n\n",
                "event: state_changed\n",
                "data: {\"seq\":2,\"type\":\"state_changed\",\"teamId\":\"t1\",\"root\":\"r1\",\"jobId\":\"j1\",\"status\":\"completed\"}\n\n",
            )
            .as_bytes(),
        );
        let control = (Mutex::new(StreamControl::default()), Condvar::new());
        let (tx, mut rx) = unbounded();
        let _ = read_sse_frames(&mut body, &control, &tx);

        assert!(matches!(
            rx.try_recv(),
            Ok(TeamStreamSignal::Snapshot(jobs)) if jobs.len() == 1 && jobs[0].tool_calls[0].status == "in_progress"
        ));
        assert!(matches!(
            rx.try_recv(),
            Ok(TeamStreamSignal::ToolCalls { job_id, tool_calls, .. })
                if job_id == "j1" && tool_calls[0].status == "completed"
        ));
        assert!(matches!(
            rx.try_recv(),
            Ok(TeamStreamSignal::StateChanged { job_id, status, .. })
                if job_id == "j1" && status == "completed"
        ));
    }

    #[test]
    fn event_stream_connects_to_chunked_loopback_server_and_stops_cleanly() {
        let listener = TcpListener::bind("127.0.0.1:0").unwrap();
        let addr = listener.local_addr().unwrap();
        let token = "secret-token-123";

        let server = std::thread::spawn(move || {
            let (mut sock, _) = listener.accept().unwrap();
            let mut req = [0u8; 1024];
            let n = sock.read(&mut req).unwrap();
            let req_str = String::from_utf8_lossy(&req[..n]);
            assert!(req_str.contains("GET /events HTTP/1.1"));
            assert!(req_str.contains("Authorization: Bearer secret-token-123"));

            sock.write_all(
                b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nTransfer-Encoding: chunked\r\n\r\n",
            )
            .unwrap();
            let ev1 = "event: snapshot\ndata: {\"type\":\"snapshot\",\"jobs\":[]}\n\n";
            write!(&mut sock, "{:x}\r\n{}\r\n", ev1.len(), ev1).unwrap();
            let ev2 = "event: tool_calls\ndata: {\"type\":\"tool_calls\",\"teamId\":\"t1\",\"root\":\"r1\",\"jobId\":\"j1\",\"toolCalls\":[{\"callId\":\"c1\",\"name\":\"bash\",\"status\":\"in_progress\",\"summary\":\"go test\"}]}\n\n";
            write!(&mut sock, "{:x}\r\n{}\r\n", ev2.len(), ev2).unwrap();
            sock.flush().unwrap();
            // Keep open briefly so client receives before EOF.
            std::thread::sleep(Duration::from_millis(200));
            sock.write_all(b"0\r\n\r\n").unwrap();
        });

        let dir = tempfile::tempdir().unwrap();
        let db_path = dir.path().join("team.sqlite3");
        let ep_path = events_endpoint_path(&db_path);
        std::fs::write(
            &ep_path,
            format!(
                r#"{{"version":1,"addr":"{}","token":"{}","pid":1}}"#,
                addr, token
            ),
        )
        .unwrap();

        let (mut stream, mut rx) = TeamEventStream::start(db_path);
        let mut got_connected = false;
        let mut got_snapshot = false;
        let mut got_tool = false;
        let deadline = std::time::Instant::now() + Duration::from_secs(3);
        while std::time::Instant::now() < deadline && !(got_connected && got_snapshot && got_tool) {
            match rx.try_recv() {
                Ok(TeamStreamSignal::Connected) => got_connected = true,
                Ok(TeamStreamSignal::Snapshot(_)) => got_snapshot = true,
                Ok(TeamStreamSignal::ToolCalls { job_id, tool_calls, .. }) => {
                    assert_eq!(job_id, "j1");
                    assert_eq!(tool_calls[0].name, "bash");
                    assert_eq!(tool_calls[0].summary, "go test");
                    got_tool = true;
                }
                _ => std::thread::sleep(Duration::from_millis(15)),
            }
        }
        stream.stop();
        server.join().unwrap();
        assert!(got_connected && got_snapshot && got_tool);
    }
}
