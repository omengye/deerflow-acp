//! Optional, default-off OTLP/HTTP JSON tracer for the Rust ACP Bridge.
//!
//! Compatible with Langfuse (`/api/public/otel/v1/traces`) and any standard
//! OpenTelemetry OTLP/HTTP JSON collector. Disabled by default unless
//! `DEERFLOW_OTEL_ENABLED=true|1|yes` and an endpoint/Langfuse host is set.

use agent_client_protocol::{
    RawJsonRpcMessage, RawJsonRpcParams, TransportBatchEntry, TransportFrame,
};
use std::collections::BTreeMap;
use std::sync::OnceLock;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::{SystemTime, UNIX_EPOCH};

static CONFIG: OnceLock<Option<OtelConfig>> = OnceLock::new();
static CLIENT: OnceLock<reqwest::Client> = OnceLock::new();
static COUNTER: AtomicU64 = AtomicU64::new(1);

#[derive(Clone, Debug)]
struct OtelConfig {
    traces_url: String,
    service_name: String,
    headers: BTreeMap<String, String>,
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(crate) struct TraceContext {
    pub(crate) trace_id: String,
    pub(crate) span_id: String,
}

fn env_trimmed(key: &str) -> Option<String> {
    std::env::var(key)
        .ok()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
}

fn config() -> Option<&'static OtelConfig> {
    CONFIG
        .get_or_init(|| {
            let enabled = env_trimmed("DEERFLOW_OTEL_ENABLED")
                .map(|v| {
                    v.eq_ignore_ascii_case("true") || v == "1" || v.eq_ignore_ascii_case("yes")
                })
                .unwrap_or(false);
            if !enabled {
                return None;
            }
            let endpoint = env_trimmed("DEERFLOW_OTEL_ENDPOINT")
                .or_else(|| env_trimmed("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT"))
                .or_else(|| env_trimmed("OTEL_EXPORTER_OTLP_ENDPOINT"))
                .or_else(|| {
                    env_trimmed("LANGFUSE_HOST")
                        .or_else(|| env_trimmed("LANGFUSE_BASE_URL"))
                        .map(|h| format!("{}/api/public/otel", h.trim_end_matches('/')))
                })?;
            let traces_url = if endpoint.trim_end_matches('/').ends_with("/v1/traces") {
                endpoint.trim_end_matches('/').to_string()
            } else {
                format!("{}/v1/traces", endpoint.trim_end_matches('/'))
            };
            let mut headers = BTreeMap::new();
            if let (Some(pk), Some(sk)) = (
                env_trimmed("LANGFUSE_PUBLIC_KEY"),
                env_trimmed("LANGFUSE_SECRET_KEY"),
            ) {
                headers.insert(
                    "Authorization".to_string(),
                    format!("Basic {}", base64_encode(format!("{pk}:{sk}").as_bytes())),
                );
                headers.insert("x-langfuse-ingestion-version".to_string(), "4".to_string());
            }
            if let Some(pid) = env_trimmed("LANGFUSE_PROJECT_ID") {
                headers.insert("langfuse-project-id".to_string(), pid);
            }
            let service_name = env_trimmed("OTEL_SERVICE_NAME")
                .unwrap_or_else(|| "deerflow-acp-bridge".to_string());
            Some(OtelConfig {
                traces_url,
                service_name,
                headers,
            })
        })
        .as_ref()
}

pub(crate) fn parse_traceparent(value: &str) -> Option<TraceContext> {
    let parts: Vec<&str> = value.trim().split('-').collect();
    if parts.len() != 4
        || parts[0].len() != 2
        || parts[0].eq_ignore_ascii_case("ff")
        || parts[1].len() != 32
        || parts[2].len() != 16
        || parts[3].len() != 2
    {
        return None;
    }
    let valid_hex = |s: &str| s.chars().all(|c| c.is_ascii_hexdigit()) && s.chars().any(|c| c != '0');
    if !valid_hex(parts[1]) || !valid_hex(parts[2]) || !parts[3].chars().all(|c| c.is_ascii_hexdigit()) {
        return None;
    }
    Some(TraceContext {
        trace_id: parts[1].to_ascii_lowercase(),
        span_id: parts[2].to_ascii_lowercase(),
    })
}

pub(crate) fn format_traceparent(tc: &TraceContext) -> String {
    format!("00-{}-{}-01", tc.trace_id, tc.span_id)
}

fn unix_nanos() -> u128 {
    SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .map(|d| d.as_nanos())
        .unwrap_or(0)
}

fn next_id_bytes() -> u64 {
    let now = unix_nanos() as u64;
    let pid = std::process::id() as u64;
    let seq = COUNTER.fetch_add(1, Ordering::Relaxed);
    let mut x = now ^ pid.rotate_left(17) ^ seq.wrapping_mul(0x9E37_79B9_7F4A_7C15);
    x ^= x >> 30;
    x = x.wrapping_mul(0xBF58_476D_1CE4_E5B9);
    x ^= x >> 27;
    x = x.wrapping_mul(0x94D0_49BB_1331_11EB);
    x ^ (x >> 31)
}

fn new_span_id() -> String {
    let v = next_id_bytes().max(1);
    format!("{v:016x}")
}

fn new_trace_id() -> String {
    let hi = next_id_bytes().max(1);
    let lo = next_id_bytes().max(1);
    format!("{hi:016x}{lo:016x}")
}

/// Instruments an outgoing HTTP/SSE gateway transport frame when telemetry is enabled.
pub(crate) fn instrument_frame(frame: &mut TransportFrame) {
    if config().is_none() {
        return;
    }
    match frame {
        TransportFrame::Single(message) => instrument_outgoing_request(message),
        TransportFrame::Malformed { .. } => {}
        TransportFrame::Batch(batch) => {
            for entry in batch.entries_mut() {
                if let TransportBatchEntry::Message(message) = entry {
                    instrument_outgoing_request(message);
                }
            }
        }
    }
}

/// If telemetry is enabled, creates a bridge forwarding span for `session/prompt`,
/// updates `_meta.traceparent` for the downstream Go daemon, and exports the
/// span asynchronously without blocking forwarding. No-op when disabled.
pub(crate) fn instrument_outgoing_request(message: &mut RawJsonRpcMessage) {
    let Some(cfg) = config() else {
        return;
    };
    let RawJsonRpcMessage::Request(request) = message else {
        return;
    };
    if request.method.as_ref() != "session/prompt" {
        return;
    }
    let Some(RawJsonRpcParams::Object(params)) = &mut request.params else {
        return;
    };
    let session_id = params
        .get("sessionId")
        .and_then(|v| v.as_str())
        .unwrap_or("")
        .to_string();
    let incoming = params
        .get("_meta")
        .and_then(|m| m.get("traceparent"))
        .and_then(|v| v.as_str())
        .and_then(parse_traceparent);
    let (trace_id, parent_span_id) = match incoming {
        Some(tc) => (tc.trace_id, Some(tc.span_id)),
        None => (new_trace_id(), None),
    };
    let span_id = new_span_id();
    let child_tp = format_traceparent(&TraceContext {
        trace_id: trace_id.clone(),
        span_id: span_id.clone(),
    });
    match params.get_mut("_meta") {
        Some(serde_json::Value::Object(meta)) => {
            meta.insert("traceparent".to_string(), serde_json::Value::String(child_tp));
        }
        None => {
            let mut meta = serde_json::Map::new();
            meta.insert("traceparent".to_string(), serde_json::Value::String(child_tp));
            params.insert("_meta".to_string(), serde_json::Value::Object(meta));
        }
        _ => {}
    }
    let now = unix_nanos().to_string();
    let cfg = cfg.clone();
    tokio::spawn(async move {
        export_span(&cfg, &trace_id, &span_id, parent_span_id.as_deref(), &session_id, &now).await;
    });
}

async fn export_span(
    cfg: &OtelConfig,
    trace_id: &str,
    span_id: &str,
    parent_span_id: Option<&str>,
    session_id: &str,
    ts_nanos: &str,
) {
    let mut span = serde_json::json!({
        "traceId": trace_id,
        "spanId": span_id,
        "name": "bridge.session_prompt",
        "kind": 3,
        "startTimeUnixNano": ts_nanos,
        "endTimeUnixNano": ts_nanos,
        "attributes": [
            {"key": "rpc.method", "value": {"stringValue": "session/prompt"}},
            {"key": "session.id", "value": {"stringValue": session_id}}
        ],
        "status": {"code": 1}
    });
    if let Some(parent) = parent_span_id {
        span["parentSpanId"] = serde_json::Value::String(parent.to_string());
    }
    let body = serde_json::json!({
        "resourceSpans": [{
            "resource": {
                "attributes": [
                    {"key": "service.name", "value": {"stringValue": cfg.service_name}}
                ]
            },
            "scopeSpans": [{
                "scope": {"name": "deerflow.bridge", "version": "1.0.0"},
                "spans": [span]
            }]
        }]
    });
    let client = CLIENT.get_or_init(|| {
        reqwest::Client::builder()
            .timeout(std::time::Duration::from_secs(5))
            .build()
            .unwrap_or_default()
    });
    let mut req = client
        .post(&cfg.traces_url)
        .header("Content-Type", "application/json")
        .json(&body);
    for (k, v) in &cfg.headers {
        req = req.header(k, v);
    }
    let _ = req.send().await;
}

fn base64_encode(input: &[u8]) -> String {
    const TABLE: &[u8; 64] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
    let mut out = String::with_capacity(input.len().div_ceil(3) * 4);
    for chunk in input.chunks(3) {
        let b0 = chunk[0] as u32;
        let b1 = if chunk.len() > 1 { chunk[1] as u32 } else { 0 };
        let b2 = if chunk.len() > 2 { chunk[2] as u32 } else { 0 };
        let n = (b0 << 16) | (b1 << 8) | b2;
        out.push(TABLE[((n >> 18) & 0x3f) as usize] as char);
        out.push(TABLE[((n >> 12) & 0x3f) as usize] as char);
        out.push(if chunk.len() > 1 {
            TABLE[((n >> 6) & 0x3f) as usize] as char
        } else {
            '='
        });
        out.push(if chunk.len() > 2 {
            TABLE[(n & 0x3f) as usize] as char
        } else {
            '='
        });
    }
    out
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn parses_and_formats_traceparent() {
        let tp = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01";
        let parsed = parse_traceparent(tp).expect("valid traceparent");
        assert_eq!(parsed.trace_id, "4bf92f3577b34da6a3ce929d0e0e4736");
        assert_eq!(parsed.span_id, "00f067aa0ba902b7");
        assert_eq!(format_traceparent(&parsed), tp);
        assert!(parse_traceparent("invalid").is_none());
        assert!(parse_traceparent("00-00000000000000000000000000000000-00f067aa0ba902b7-01").is_none());
    }

    #[test]
    fn base64_encodes_basic_auth() {
        assert_eq!(base64_encode(b"pk:sk"), "cGs6c2s=");
        assert_eq!(base64_encode(b"pk-lf:sk-lf"), "cGstbGY6c2stbGY=");
    }
}
