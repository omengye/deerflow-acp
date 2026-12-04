use super::ActivityItem;
use serde::{Deserialize, Serialize};
use serde_json::Value;

#[derive(Clone, Debug, PartialEq, Eq, Deserialize, Serialize)]
pub struct ExternalAcpActivity {
    pub agent: String,
    pub started_at: Option<u64>,
    pub latest_activity: Option<String>,
    pub outcome: Option<ExternalAcpOutcome>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum ExternalAcpOutcome {
    Returned,
    ReportedFailure,
    Failed,
}

const AGY_EXECUTOR_DIAGNOSTIC: &str =
    "failed to construct executor: plan model not specified; you must specify a valid model";

impl ExternalAcpActivity {
    pub fn from_input(input: &Value) -> Option<Self> {
        let agent = input.get("agent")?.as_str()?;
        if !agent
            .as_bytes()
            .first()
            .is_some_and(u8::is_ascii_alphabetic)
            || agent.len() > 64
            || !agent
                .bytes()
                .all(|b| b.is_ascii_alphanumeric() || b == b'-' || b == b'_')
        {
            return None;
        }
        Some(Self {
            agent: agent.to_owned(),
            started_at: None,
            latest_activity: None,
            outcome: None,
        })
    }

    pub fn terminal_outcome(&self, failed: bool, text: Option<&str>) -> ExternalAcpOutcome {
        if failed {
            return ExternalAcpOutcome::Failed;
        }
        let message = text.unwrap_or_default().trim();
        let diagnostic = message
            .strip_prefix("⚠️")
            .or_else(|| message.strip_prefix('⚠'))
            .unwrap_or(message)
            .trim_start();
        if self.agent.eq_ignore_ascii_case("agy") && diagnostic == AGY_EXECUTOR_DIAGNOSTIC {
            ExternalAcpOutcome::ReportedFailure
        } else {
            ExternalAcpOutcome::Returned
        }
    }
}

impl ActivityItem {
    pub fn set_external_acp_description(&mut self, input: &Value) {
        if let Some(prompt) = input
            .get("prompt")
            .and_then(Value::as_str)
            .map(str::trim)
            .filter(|v| !v.is_empty())
        {
            let mut chars = prompt.chars();
            let mut preview: String = chars.by_ref().take(500).collect();
            if chars.next().is_some() {
                preview.push('…');
            }
            self.display_description = Some(preview);
        }
    }

    /// Decode the ACP text blocks once, before the item reaches the renderer.
    /// Older activity formatting joined multiple JSON objects with blank lines.
    fn unpack_external_acp_output(&mut self) -> bool {
        let Some(raw) = self.output.as_deref() else {
            return false;
        };
        let mut blocks = Vec::new();
        for value in serde_json::Deserializer::from_str(raw).into_iter::<Value>() {
            let Ok(value) = value else { return false };
            if value.get("type").and_then(Value::as_str) != Some("content")
                || value.pointer("/content/type").and_then(Value::as_str) != Some("text")
            {
                return false;
            }
            let Some(text) = value.pointer("/content/text").and_then(Value::as_str) else {
                return false;
            };
            blocks.push(text.to_owned());
        }
        if !blocks.is_empty() {
            self.output = Some(blocks.join("\n\n"));
            return true;
        }
        false
    }

    pub fn restore_external_acp(&mut self) {
        if self.external_acp.is_some()
            || self.mcp_server.is_some()
            || self.tool_name.as_deref().unwrap_or(&self.title) != "invoke_acp_agent"
        {
            return;
        }
        let Some(input) = self
            .arguments
            .as_deref()
            .and_then(|args| serde_json::from_str(args).ok())
        else {
            return;
        };
        let Some(mut external) = ExternalAcpActivity::from_input(&input) else {
            return;
        };
        self.set_external_acp_description(&input);
        let decoded = self.unpack_external_acp_output();
        // Older turn closure also marked unfinished tool activities complete.
        // A missing output, or only a child tool notification, is no receipt.
        if self.complete {
            let text = self
                .output
                .as_deref()
                .map(str::trim)
                .filter(|v| !v.is_empty());
            if self.failed || decoded && text.is_some_and(|v| !v.starts_with("External tool ")) {
                external.outcome = Some(external.terminal_outcome(self.failed, text));
            }
        }
        self.external_acp = Some(external);
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::ActivityKind;
    use serde_json::json;

    #[test]
    fn external_acp_restore_projects_only_supported_evidence() {
        use ExternalAcpOutcome::*;
        let exact_error = format!("\n⚠ {AGY_EXECUTOR_DIAGNOSTIC}\n");
        let quoted_error = format!("The log said: {AGY_EXECUTOR_DIAGNOSTIC}");
        for (agent, text, failed, expected) in [
            ("agy", exact_error.as_str(), false, Some(ReportedFailure)),
            ("agy", quoted_error.as_str(), false, Some(Returned)),
            ("agy", "weather 8 °C", false, Some(Returned)),
            ("agy", "External tool Read files: in_progress", false, None),
            ("agy", "", false, None),
            ("agy", "process failed", true, Some(Failed)),
            ("other", exact_error.as_str(), false, Some(Returned)),
        ] {
            let block = json!({"type":"content","content":{"type":"text","text":text}});
            let mut item = ActivityItem::new(
                Some("parent".into()),
                ActivityKind::Tool,
                "invoke_acp_agent",
                None,
                true,
            )
            .with_arguments(Some(json!({"agent":agent,"prompt":"check"}).to_string()))
            .with_output(Some(block.to_string()))
            .with_failed(failed);
            let mut same_name_mcp = item
                .clone()
                .with_tool_name(Some("mcp__foreign__invoke_acp_agent"));
            same_name_mcp.restore_external_acp();
            assert!(same_name_mcp.external_acp.is_none());
            item.restore_external_acp();
            let info = item.external_acp.as_ref().unwrap();
            assert_eq!(info.outcome, expected);
            assert_eq!(info.started_at, None);
            assert_eq!(item.failed, failed);
            assert_eq!(item.output.as_deref(), Some(text));
            assert_eq!(item.display_description.as_deref(), Some("check"));
            // A persisted projection can be loaded again without reinterpreting agent text.
            let mut restored: ActivityItem =
                serde_json::from_value(serde_json::to_value(&item).unwrap()).unwrap();
            restored.restore_external_acp();
            assert_eq!(item.external_acp, restored.external_acp);
        }
    }
}
