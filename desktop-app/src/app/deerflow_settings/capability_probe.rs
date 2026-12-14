use serde_json::Value;

pub(super) fn capability_notice(data: &Value) -> String {
    let c = &data["capabilities"];
    let state = |key: &str| {
        if c[key]["ok"] == true {
            crate::i18n::label("deerflow.probe.passed")
        } else {
            crate::i18n::label("deerflow.probe.failed")
        }
    };
    tr!(
            "deerflow.probe.probe",
            stream = state("streaming"),
            tools = state("tools"),
            usage = if c["usage_reported"] == true {
            crate::i18n::label("deerflow.probe.reported")
        } else {
            crate::i18n::label("deerflow.probe.estimated")
        },
            requests = c["requests"],
            ms = data["latency_ms"]
        )
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn deerflow_agent_probe_distinguishes_missing_usage() {
        let text = capability_notice(
            &serde_json::json!({"capabilities":{"streaming":{"ok":true},"tools":{"ok":false},"usage_reported":false,"requests":2},"latency_ms":42}),
        );
        assert!(text.contains("Streaming text · Passed"));
        assert!(text.contains("Tool calls · Failed"));
        assert!(text.contains("Estimated (not reported)"));
    }
}
