//! Optional, default-off W3C Trace Context generator for ACP prompts.
//!
//! When `DEERFLOW_OTEL_ENABLED` is not explicitly truthy (`1`/`true`/`yes`),
//! this module is a complete no-op and injects no `_meta.traceparent`.

use std::sync::OnceLock;
use uuid::Uuid;

static ENABLED: OnceLock<bool> = OnceLock::new();

fn env_truthy(key: &str) -> bool {
    std::env::var(key)
        .ok()
        .map(|v| {
            let v = v.trim();
            v.eq_ignore_ascii_case("true") || v == "1" || v.eq_ignore_ascii_case("yes")
        })
        .unwrap_or(false)
}

/// Returns whether desktop-side trace propagation is enabled (default: `false`).
pub fn enabled() -> bool {
    *ENABLED.get_or_init(|| env_truthy("DEERFLOW_OTEL_ENABLED"))
}

/// Generates a fresh W3C `traceparent` (`00-<32hex>-<16hex>-01`) when enabled,
/// or `None` when observability is off.
pub fn new_prompt_traceparent() -> Option<String> {
    if !enabled() {
        return None;
    }
    Some(format_traceparent(Uuid::new_v4(), Uuid::new_v4()))
}

fn format_traceparent(trace: Uuid, span: Uuid) -> String {
    let trace_hex = trace.as_simple().to_string();
    let span_hex = &span.as_simple().to_string()[..16];
    format!("00-{trace_hex}-{span_hex}-01")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn formats_valid_w3c_traceparent() {
        let tp = format_traceparent(Uuid::new_v4(), Uuid::new_v4());
        let parts: Vec<&str> = tp.split('-').collect();
        assert_eq!(parts.len(), 4);
        assert_eq!(parts[0], "00");
        assert_eq!(parts[1].len(), 32);
        assert_eq!(parts[2].len(), 16);
        assert_eq!(parts[3], "01");
        assert!(parts[1].chars().all(|c| c.is_ascii_hexdigit()));
        assert!(parts[2].chars().all(|c| c.is_ascii_hexdigit()));
    }
}
