//! Choose the local stdio wire version before either protocol decodes the handshake.
use std::ffi::{OsStr, OsString};
use std::io::{self, BufRead, Read, Write};

use agent_client_protocol::{AcpAgent, AcpAgentConfig, Agent, ByteStreams, ConnectTo};
use blocking::Unblock;
use futures::io::{AsyncReadExt, Cursor};
use serde_json::{Value, json};

use crate::{AcpProtocol, Result};

// Same per-frame bound as the native Go ACP peer.
const MAX_FRAME: usize = 64 << 20;

#[derive(Debug, PartialEq)]
pub(crate) enum Version {
    One,
    Two,
}

pub(crate) fn select(protocol: AcpProtocol) -> Result<Option<(Version, Vec<u8>)>> {
    match protocol {
        AcpProtocol::V1 => Ok(Some((Version::One, Vec::new()))),
        AcpProtocol::V2 => Ok(Some((Version::Two, Vec::new()))),
        AcpProtocol::Auto => negotiate(io::stdin().lock(), io::stdout().lock()),
    }
}

fn negotiate(
    mut input: impl BufRead,
    mut output: impl Write,
) -> Result<Option<(Version, Vec<u8>)>> {
    let mut line = Vec::new();
    loop {
        line.clear();
        let size = (&mut input)
            .take((MAX_FRAME + 2) as u64)
            .read_until(b'\n', &mut line)?;
        if size == 0 {
            return Ok(None);
        }
        let frame = line.strip_suffix(b"\n").unwrap_or(&line);
        let frame = frame.strip_suffix(b"\r").unwrap_or(frame);
        if frame.len() > MAX_FRAME {
            return Err("ACP initialization frame exceeds 64 MiB".into());
        }
        if frame.iter().all(u8::is_ascii_whitespace) {
            continue;
        }
        let parsed = serde_json::from_slice::<Value>(frame);
        let (id, code, message) = match parsed {
            Err(_) => (Value::Null, -32700, "Parse error"),
            Ok(request) => {
                let id = request
                    .get("id")
                    .filter(|id| id.is_string() || id.is_i64() || id.is_u64());
                let method = request.get("method").and_then(Value::as_str);
                if request.get("jsonrpc").and_then(Value::as_str) != Some("2.0") {
                    (Value::Null, -32600, "Invalid request")
                } else if (method.is_some() && request.get("id").is_none())
                    || (method.is_none()
                        && id.is_some()
                        && (request.get("result").is_some() || request.get("error").is_some()))
                {
                    continue;
                } else if method != Some("initialize") || id.is_none() {
                    (
                        id.cloned().unwrap_or(Value::Null),
                        -32600,
                        "Invalid request",
                    )
                } else {
                    let id = id.cloned().unwrap_or(Value::Null);
                    match request
                        .pointer("/params/protocolVersion")
                        .and_then(Value::as_u64)
                        .and_then(|n| u16::try_from(n).ok())
                    {
                        Some(1) => return Ok(Some((Version::One, line))),
                        Some(2..) => return Ok(Some((Version::Two, line))),
                        Some(0) => {
                            writeln!(
                                output,
                                "{}",
                                json!({"jsonrpc":"2.0", "id":id, "error":{
                                "code":-32022, "message":"Unsupported protocol version",
                                "data":{"requested":0,"supported":[1,2]}}})
                            )?;
                            output.flush()?;
                            continue;
                        }
                        None => (id, -32602, "Invalid params"),
                    }
                }
            }
        };
        writeln!(
            output,
            "{}",
            json!({"jsonrpc":"2.0","id":id,"error":{"code":code,"message":message}})
        )?;
        output.flush()?;
    }
}

/// Replay exactly the bytes consumed by negotiation before reading the rest of stdin.
pub(crate) fn streams(first_frame: Vec<u8>) -> impl ConnectTo<Agent> {
    let input = Cursor::new(first_frame).chain(Unblock::new(io::stdin()));
    ByteStreams::new(Unblock::new(io::stdout()), input)
}

/// Companion mode for deerflow-acp-go. The Go child owns the runtime for this
/// connection. The shared-daemon discovery and portable profile setup are bypassed.
pub(crate) async fn direct_go(mut args: impl Iterator<Item = OsString>) -> Result<()> {
    let protocol = match args.next().as_deref().and_then(OsStr::to_str) {
        Some("auto") => AcpProtocol::Auto,
        Some("v2") => AcpProtocol::V2,
        _ => {
            return Err(
                "--direct-go-stdio requires auto or v2 followed by Go agent arguments".into(),
            );
        }
    };
    let go = args
        .next()
        .map(std::path::PathBuf::from)
        .filter(|path| path.is_absolute())
        .ok_or("direct stdio requires the absolute path of its Go parent")?;
    let Some((version, first_frame)) = select(protocol)? else {
        return Ok(());
    };
    if version == Version::One {
        let mut child = std::process::Command::new(go)
            .arg("--serve-native-v1")
            .args(args)
            .stdin(std::process::Stdio::piped())
            .spawn()?;
        let mut input = child.stdin.take().expect("requested piped stdin");
        // Closing the desktop input must also close the native agent's stdin.
        // Its stdout/stderr go directly to the caller and drain until process exit.
        std::thread::spawn(move || {
            let mut source = Read::chain(io::Cursor::new(first_frame), io::stdin().lock());
            let _ = io::copy(&mut source, &mut input);
        });
        let status = child.wait()?;
        if !status.success() {
            return Err(format!("native ACP process exited with {status}").into());
        }
        return Ok(());
    }
    let args = args
        .map(|arg| {
            arg.into_string()
                .map_err(|_| "Go argument is not valid UTF-8")
        })
        .collect::<std::result::Result<Vec<_>, _>>()?;
    let backend = AcpAgent::new(AcpAgentConfig::new(go).arg("--serve-native-v1").args(args));
    crate::v2::run(backend, first_frame).await
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn invalid_handshake_can_be_retried_and_does_not_consume_the_next_frame() {
        let bad = b"{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":0}}\n";
        for (version, expected) in [(1, Version::One), (2, Version::Two), (9, Version::Two)] {
            let init = format!(
                "{{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"initialize\",\"params\":{{\"protocolVersion\":{version}}}}}\r\n"
            );
            let mut bytes = io::Cursor::new([bad.as_slice(), init.as_bytes(), b"next\n"].concat());
            let mut out = Vec::new();
            assert_eq!(
                negotiate(&mut bytes, &mut out).unwrap(),
                Some((expected, init.into_bytes()))
            );
            assert_eq!(
                serde_json::from_slice::<Value>(&out).unwrap()["error"]["code"],
                -32022
            );
            let mut next = String::new();
            bytes.read_line(&mut next).unwrap();
            assert_eq!(next, "next\n");
        }
    }
}
