use super::*;

pub(super) fn render(data: &Value, theme: Theme) -> AnyElement {
    let text = |key: &str| data[key].as_str().unwrap_or(crate::i18n::label("common.unrecorded"));
    let number = |key: &str| {
        data[key]
            .as_i64()
            .map(|v| v.to_string())
            .unwrap_or_else(|| crate::i18n::label("common.unrecorded").into())
    };
    let mut group = df_group(theme).child(df_label(crate::i18n::label("deerflow.diagnostics.title"), tr!(
            "deerflow.diagnostics.summary",
            chat = text("session_id"),
            run = text("run_id"),
            status = text("status"),
            phase = text("phase"),
            execution = text("execution_status"),
            stop = text("stop_reason"),
            blocked = text("blocked_reason"),
            models = number("model_calls"),
            tools = number("tool_calls"),
            spent = number("spent_tokens"),
            reserved = number("held_tokens"),
            unknown = number("unreconciled_receipts")
        ), theme));
    if let Some(rows) = data["model_timings"].as_array() {
        for (index, row) in rows.iter().take(6).enumerate() {
            let t = &row["timing"];
            group = group.child(df_label(
                tr!(
                        "deerflow.diagnostics.request",
                        number = index + 1,
                        status = row["status"].as_str().unwrap_or(crate::i18n::label("common.unknown_value"))
                    ),
                tr!(
                        "deerflow.diagnostics.timing",
                        duration = t["duration_ms"],
                        first = t["first_token_ms"],
                        attempt = t["attempt_id"].as_str().unwrap_or(crate::i18n::label("common.unrecorded"))
                    ),
                theme,
            ));
        }
    }
    if let Some(rows) = data["tools"].as_array() {
        for row in rows.iter().take(6) {
            group = group.child(df_label(
                row["name"].as_str().unwrap_or(crate::i18n::label("deerflow.diagnostics.tool")).to_owned(),
                tr!(
                        "deerflow.diagnostics.tool_timing",
                        state = row["state"].as_str().unwrap_or(crate::i18n::label("common.unknown_value")),
                        reason = row["failure_code"].as_str().unwrap_or(crate::i18n::label("common.unrecorded")),
                        duration = row["lifecycle_ms"]
                    ),
                theme,
            ));
        }
    }
    group.child(df_label(crate::i18n::label("deerflow.diagnostics.snapshot"), tr!("deerflow.diagnostics.sampled", time = text("sampled_at")),theme)).into_any_element()
}
