//! Transparent stdio relay for the local ACP v1 daemon.
use std::io;
use std::net::TcpStream;
use std::time::Duration;

use blocking::Unblock;
use tokio::io::{AsyncRead, AsyncReadExt, AsyncWrite, AsyncWriteExt, copy, split};
use tokio::time::timeout;
use tokio_util::compat::{FuturesAsyncReadCompatExt, FuturesAsyncWriteCompatExt};

use crate::Result;

const CLOSE_GRACE: Duration = Duration::from_secs(3);
const BUFFER_SIZE: usize = 16 * 1024;

pub(super) async fn run(stream: TcpStream, first_frame: &[u8]) -> Result<()> {
    stream.set_nonblocking(true)?;
    let daemon = tokio::net::TcpStream::from_std(stream)?;
    // A blocking stdin read can outlive the daemon. Use the same cancellable
    // stdio adapters as v2 so runtime shutdown never waits for another keypress.
    let input = first_frame.chain(Unblock::with_capacity(BUFFER_SIZE, io::stdin()).compat());
    let output = Unblock::with_capacity(BUFFER_SIZE, io::stdout()).compat_write();
    let trace = std::env::var("DEER_FLOW_ACP_PROXY_TRACE").as_deref() == Ok("1");
    relay(input, output, daemon, CLOSE_GRACE, trace).await
}

async fn relay(
    mut input: impl AsyncRead + Unpin,
    mut output: impl AsyncWrite + Unpin,
    daemon: impl AsyncRead + AsyncWrite,
    grace: Duration,
    trace: bool,
) -> Result<()> {
    let (mut reader, mut writer) = split(daemon);
    // Keep this exact future across stdin EOF. Recreating it would drop bytes
    // already read from the socket but still waiting for stdout capacity.
    let download = async {
        copy(&mut reader, &mut output)
            .await
            .map_err(|err| format!("ACP v1 daemon to stdout: {err}"))
    };
    tokio::pin!(download);
    let received = tokio::select! {
        result = &mut download => result,
        result = copy(&mut input, &mut writer) => {
            let sent = result.map_err(|err| format!("ACP v1 stdin to daemon: {err}"))?;
            if trace {
                eprintln!("ACP v1: stdin EOF after {sent} bytes");
            }
            // Idle sessions have no deadline. Once stdin ends, send FIN and
            // allow outstanding replies to drain before dropping this socket.
            timeout(grace, async {
                writer.shutdown().await.map_err(|err| format!("ACP v1 TCP write shutdown: {err}"))?;
                if trace {
                    eprintln!("ACP v1: TCP write side closed");
                }
                download.await
            }).await.map_err(|_| format!("ACP v1 shutdown timed out {grace:?} after stdin EOF"))?
        }
    }?;
    if trace {
        eprintln!("ACP v1: daemon EOF, flushed {received} bytes to stdout");
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use tokio::io::{duplex, empty, sink};

    #[tokio::test]
    async fn idle_client_can_resume_and_the_daemon_can_close_first() {
        let (mut client, input) = duplex(16);
        let (daemon, mut peer) = duplex(16);
        let mut output = Vec::new();
        let grace = Duration::from_millis(10);
        let exchange = async {
            tokio::time::sleep(grace * 4).await;
            client.write_all(b"request").await.unwrap();
            let mut request = [0; 7];
            peer.read_exact(&mut request).await.unwrap();
            assert_eq!(&request, b"request");
            peer.write_all(b"reply").await.unwrap();
            peer.shutdown().await.unwrap();
            // Leave the client's stdin open. Daemon EOF must still end the relay.
        };
        let (result, ()) = timeout(Duration::from_secs(2), async {
            tokio::join!(relay(input, &mut output, daemon, grace, false), exchange)
        })
        .await
        .unwrap();
        result.unwrap();
        assert_eq!(output, b"reply");
    }

    #[tokio::test]
    async fn preserves_a_partial_stdout_write_and_the_reply_after_fin() {
        let (mut client, input) = duplex(16);
        let (output, mut receiver) = duplex(16);
        let (daemon, mut peer) = duplex(1024);
        let prefix = [b'x'; 512];
        let exchange = async {
            peer.write_all(&prefix).await.unwrap();
            // Force the download to be mid-write when stdin closes.
            let mut received = vec![receiver.read_u8().await.unwrap()];
            client.shutdown().await.unwrap();
            assert_eq!(peer.read(&mut [0; 1]).await.unwrap(), 0);
            peer.write_all(b"tail").await.unwrap();
            peer.shutdown().await.unwrap();
            receiver.read_to_end(&mut received).await.unwrap();
            assert_eq!(received, [&prefix[..], b"tail"].concat());
        };
        let (result, ()) = timeout(Duration::from_secs(5), async {
            tokio::join!(relay(input, output, daemon, CLOSE_GRACE, false), exchange)
        })
        .await
        .unwrap();
        result.unwrap();
    }

    #[tokio::test]
    async fn blocked_stdout_cannot_defeat_the_post_eof_deadline() {
        let (output, _unread) = duplex(1);
        let (daemon, mut peer) = duplex(32);
        peer.write_all(b"pending").await.unwrap();
        peer.shutdown().await.unwrap();
        let result = timeout(
            Duration::from_secs(2),
            relay(empty(), output, daemon, Duration::from_millis(20), false),
        )
        .await
        .unwrap();
        assert!(
            result
                .unwrap_err()
                .to_string()
                .contains("shutdown timed out")
        );
    }

    #[tokio::test]
    async fn upload_failures_are_reported_even_while_the_daemon_is_silent() {
        let (reader, _open) = duplex(16);
        let (writer, closed) = duplex(16);
        drop(closed);
        let daemon = tokio::io::join(reader, writer);
        let result = timeout(
            Duration::from_secs(2),
            relay(&b"request"[..], sink(), daemon, CLOSE_GRACE, false),
        )
        .await
        .unwrap();
        assert!(result.unwrap_err().to_string().contains("stdin to daemon"));
    }
}
