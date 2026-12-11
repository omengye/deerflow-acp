use std::time::Duration;

use agent_client_protocol::{Agent, Client, ConnectTo, Stdio};
use agent_client_protocol_http::HttpClient;
use reqwest::header::{AUTHORIZATION, HeaderMap, HeaderValue};
use tokio::sync::{oneshot, watch};

use crate::{AcpProtocol, Result, gateway_token, v2};

/// How long a finished v2 facade waits for the gateway to acknowledge the end
/// of its connection.
const CLOSE_GRACE: Duration = Duration::from_secs(2);

/// Runs the HTTP transport as a task of its own. The v2 facade drops its
/// transport when its client goes away; dropped in place, the transport could
/// not finish the DELETE that ends its gateway connection, and the gateway
/// would keep that daemon connection, with every session attached to it, open
/// until it restarts. A coordinator restarting would then find its sessions
/// attached elsewhere.
struct ClosingHttp {
    inner: HttpClient,
    closed: watch::Sender<bool>,
}

impl ConnectTo<Client> for ClosingHttp {
    async fn connect_to(self, client: impl ConnectTo<Agent>) -> agent_client_protocol::Result<()> {
        let (result_tx, result_rx) = oneshot::channel();
        let closed = self.closed;
        let inner = self.inner;
        tokio::spawn(async move {
            let result = inner.connect_to(client).await;
            let _ = closed.send(true);
            let _ = result_tx.send(result);
        });
        result_rx.await.unwrap_or(Ok(()))
    }
}

pub(crate) async fn run(endpoint: &str, token_env: &str, protocol: AcpProtocol) -> Result<()> {
    let token = gateway_token(token_env)?;
    let mut headers = HeaderMap::new();
    if protocol == AcpProtocol::V2 {
        headers.insert(
            crate::gateway::STREAM_LEASE_HEADER,
            HeaderValue::from_static("connection"),
        );
    }
    headers.insert(
        AUTHORIZATION,
        HeaderValue::from_str(&format!("Bearer {token}"))
            .map_err(|_| "gateway token contains characters that are invalid in an HTTP header")?,
    );
    let http = reqwest::Client::builder()
        .default_headers(headers)
        .build()?;
    let transport = HttpClient::with_endpoint_and_client(endpoint, http)?;
    if protocol == AcpProtocol::V2 {
        // The gateway exposes the daemon's stable wire protocol. Reuse the
        // local v2 facade, including admission lookup and permission callbacks.
        let (closed, mut done) = watch::channel(false);
        let result = v2::run(
            ClosingHttp {
                inner: transport,
                closed,
            },
            Vec::new(),
        )
        .await;
        let _ = tokio::time::timeout(CLOSE_GRACE, done.wait_for(|closed| *closed)).await;
        return result;
    }

    // The parent DeerFlow process remains the logical ACP client on stdio. This
    // process only converts that line transport into the SDK's HTTP + SSE
    // transport and deliberately does not interpret protocol messages.
    transport.connect_to(Stdio::new()).await?;
    Ok(())
}
