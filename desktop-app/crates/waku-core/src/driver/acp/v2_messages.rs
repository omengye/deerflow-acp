use super::{Error, Result};
use serde_json::{Value, json};
use std::collections::HashMap;

fn message(update: &Value) -> Option<(&'static str, &str, bool)> {
    let (kind, chunk) = match update["sessionUpdate"].as_str()? {
        "agent_message" => ("agent_message", false),
        "agent_message_chunk" => ("agent_message", true),
        "agent_thought" => ("agent_thought", false),
        "agent_thought_chunk" => ("agent_thought", true),
        "user_message" => ("user_message", false),
        "user_message_chunk" => ("user_message", true),
        _ => return None,
    };
    Some((kind, update["messageId"].as_str()?, chunk))
}

// Keep the first appearance of each message in stream order during replay. A later
// snapshot replaces that entity's content, including an explicit null or empty array.
#[derive(Default)]
pub(super) struct Replay {
    pub(super) updates: Vec<Value>,
    pub(super) latest_state: Option<Value>,
    indices: HashMap<(&'static str, String), usize>,
    received_bytes: usize,
}

impl Replay {
    pub(super) fn push(&mut self, mut value: Value) -> Result<()> {
        self.received_bytes = self
            .received_bytes
            .saturating_add(128 + serde_json::to_vec(&value)?.len());
        if self.received_bytes > 64 * 1024 * 1024 {
            return Err(Error::internal_error().data("ACP replay exceeds the desktop memory limit"));
        }
        let Some((kind, id, chunk)) = message(&value["update"]) else {
            self.updates.push(value);
            return Ok(());
        };
        let key = (kind, id.to_owned());
        let i = *self.indices.entry(key).or_insert_with(|| {
            let mut seed = value.clone();
            seed["update"]["sessionUpdate"] = json!(kind);
            seed["update"]["content"] = json!([]);
            self.updates.push(seed);
            self.updates.len() - 1
        });
        let stored = &mut self.updates[i];
        if chunk {
            let content = value["update"]["content"].take();
            if !content.is_null() {
                stored["update"]["content"]
                    .as_array_mut()
                    .expect("replay content array")
                    .push(content);
            }
        } else if let Some(content) = value["update"].get_mut("content") {
            stored["update"]["content"] = match content {
                Value::Array(_) => content.take(),
                Value::Null => json!([]),
                _ => {
                    return Err(
                        Error::invalid_params().data("invalid ACP message content in history")
                    );
                }
            };
        }
        // The bridge can seed an empty snapshot with null metadata. In that
        // case the first real chunk carries the message's replay timestamps.
        if (!chunk || stored["update"]["_meta"].is_null())
            && let Some(meta) = value["update"].get_mut("_meta")
        {
            stored["update"]["_meta"] = meta.take();
        }
        Ok(())
    }
}

#[derive(Default)]
pub(super) struct Transcript {
    messages: HashMap<(&'static str, String), Vec<Value>>,
    tools: HashMap<String, Vec<Value>>,
}

#[derive(PartialEq)]
pub(super) enum Projection {
    Skip,
    Emit,
    Snapshot,
    Replace,
}

impl Transcript {
    /// Prefer a delta when a snapshot extends content already seen on this connection.
    /// Otherwise send an authoritative replacement for the durable, keyed desktop row.
    pub(super) fn apply(&mut self, value: &mut Value) -> Projection {
        let update = &mut value["update"];
        // An explicit clear is equivalent to absent metadata on the projected v1 chunk.
        if update.get("_meta").is_some_and(Value::is_null)
            && let Some(fields) = update.as_object_mut()
        {
            fields.remove("_meta");
        }
        let Some((kind, id, chunk)) = message(update) else {
            return if self.tool(update) {
                Projection::Emit
            } else {
                Projection::Skip
            };
        };
        let previous = self.messages.entry((kind, id.to_owned())).or_default();
        if chunk {
            append(previous, update["content"].clone());
            return Projection::Emit;
        }
        let Some(content) = update.get("content") else {
            return Projection::Skip;
        };
        let blocks = content.as_array().map(Vec::as_slice).unwrap_or_default();
        if previous.is_empty() {
            for block in blocks {
                append(previous, block.clone())
            }
            if blocks.is_empty() {
                update["content"] = json!([{"type":"text","text":""}]);
            }
            return Projection::Snapshot;
        }
        let mut current = Vec::new();
        for block in blocks {
            append(&mut current, block.clone())
        }
        let suffix = suffix(previous, &current);
        *previous = current;
        let Some(suffix) = suffix else {
            if previous.is_empty() {
                update["content"] = json!([{"type":"text","text":""}]);
            }
            return Projection::Replace;
        };
        if suffix.is_empty() {
            return Projection::Skip;
        }
        update["content"] = Value::Array(suffix);
        Projection::Emit
    }

    fn tool(&mut self, update: &mut Value) -> bool {
        let chunk = match update["sessionUpdate"].as_str() {
            Some("tool_call_update") => false,
            Some("tool_call_content_chunk") => true,
            _ => return true,
        };
        let Some(id) = update["toolCallId"].as_str() else {
            return false;
        };
        let content = self.tools.entry(id.to_owned()).or_default();
        if chunk {
            content.push(update["content"].take());
            update["sessionUpdate"] = json!("tool_call_update");
            update["content"] = Value::Array(content.clone());
        } else if let Some(blocks) = update.get_mut("content") {
            if blocks.is_null() {
                *blocks = json!([])
            }
            *content = blocks.as_array().cloned().unwrap_or_default();
        }
        // The v1 display has no tri-state scalar fields. Null collections clear to empty.
        if update.get("locations").is_some_and(Value::is_null) {
            update["locations"] = json!([])
        }
        if let Some(object) = update.as_object_mut() {
            object.retain(|_, v| !v.is_null());
        }
        true
    }
}

fn simple_text(block: &Value) -> Option<&str> {
    (block["type"] == "text" && block.as_object()?.len() == 2)
        .then(|| block["text"].as_str())
        .flatten()
}

fn append(blocks: &mut Vec<Value>, block: Value) {
    if let Some(text) = simple_text(&block)
        && let Some(last) = blocks.last_mut().filter(|last| simple_text(last).is_some())
        && let Value::String(s) = &mut last["text"]
    {
        s.push_str(text);
        return;
    }
    blocks.push(block);
}

fn suffix(previous: &[Value], current: &[Value]) -> Option<Vec<Value>> {
    let common = previous
        .iter()
        .zip(current)
        .take_while(|(a, b)| a == b)
        .count();
    if common == previous.len() {
        return Some(current[common..].to_vec());
    }
    if common + 1 != previous.len() {
        return None;
    }
    let last = current.get(common)?;
    let text = simple_text(last)?.strip_prefix(simple_text(&previous[common])?)?;
    let mut delta = vec![json!({"type":"text","text":text})];
    delta.extend_from_slice(&current[common + 1..]);
    Some(delta)
}
