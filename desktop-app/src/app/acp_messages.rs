use super::*;

impl Waku {
    pub(super) fn apply_acp_message(
        &mut self,
        session_id: Uuid,
        runtime: &mut SessionRuntime,
        patch: crate::model::AcpMessage,
    ) {
        let allow_new = self.accepts_turn_output(session_id);
        let selected = self.state.selected_session == Some(session_id);
        let id = acp_entity_id(session_id, &patch);
        let Some(session) = self.state.session_mut(session_id) else {
            return;
        };
        let phase = if patch.reasoning {
            StreamPhase::Reasoning
        } else {
            StreamPhase::Text
        };
        let replace = patch.replace;
        let Some((index, tail, created)) =
            apply_acp_patch(session, id, patch, allow_new, runtime.stream_phase)
        else {
            return;
        };
        if created {
            runtime.stream_phase = Some(phase);
        }
        self.state.mark_session_dirty(session_id);
        if replace {
            if phase == StreamPhase::Reasoning {
                self.activity_markdown.borrow_mut().remove(&id);
            } else {
                self.message_markdown.borrow_mut().remove(&id);
            }
        }
        // The stream pump already measures the tail once per commit. Interleaved ACP
        // entities can modify an earlier row without changing its timeline position.
        if selected && (!tail || (replace && !created)) {
            if phase == StreamPhase::Reasoning {
                self.remeasure_transcript_block(index)
            } else {
                self.remeasure_transcript_message(index)
            }
        }
    }
}

fn acp_entity_id(session: Uuid, patch: &crate::model::AcpMessage) -> Uuid {
    use sha2::{Digest, Sha256};
    let mut hash = Sha256::new();
    hash.update(b"waku/acp/message/v2");
    hash.update(session.as_bytes());
    hash.update([u8::from(patch.reasoning)]);
    hash.update(patch.message_id.as_bytes());
    let digest = hash.finalize();
    Uuid::from_bytes(digest[..16].try_into().expect("SHA-256 has 32 bytes"))
}

/// Returns the affected row index, whether it is at the tail, and whether it was inserted.
fn apply_acp_patch(
    session: &mut AgentSession,
    id: Uuid,
    patch: crate::model::AcpMessage,
    allow_new: bool,
    previous: Option<StreamPhase>,
) -> Option<(usize, bool, bool)> {
    let replace_content = |content: &mut String, text: String| {
        if patch.replace {
            *content = text
        } else {
            content.push_str(&text)
        }
    };
    if patch.reasoning {
        let count = session.transcript_blocks.len();
        for (index, block) in session.transcript_blocks.iter_mut().enumerate().rev() {
            if let Some(reason) = block
                .activities
                .iter_mut()
                .rev()
                .find(|a| a.id == id)
                .and_then(|a| a.reasoning.as_mut())
            {
                replace_content(&mut reason.content, patch.text);
                reason.finished_at_ms = unix_time_millis();
                session.updated_at = unix_time();
                let tail = index + 1 == count && block.after_message == session.messages.len();
                return Some((index, tail, false));
            }
        }
    } else {
        let count = session.messages.len();
        if let Some((index, message)) = session
            .messages
            .iter_mut()
            .enumerate()
            .rev()
            .find(|(_, m)| m.id == id)
        {
            replace_content(&mut message.content, patch.text);
            session.updated_at = unix_time();
            let tail = index + 1 == count
                && session
                    .transcript_blocks
                    .last()
                    .is_none_or(|b| b.after_message <= index);
            return Some((index, tail, false));
        }
    }
    if !allow_new {
        return None;
    }
    for message in session.messages.iter_mut().rev().filter(|m| m.streaming) {
        message.streaming = false;
    }
    if previous == Some(StreamPhase::Reasoning)
        && let Some(activity) = session
            .transcript_blocks
            .iter_mut()
            .rev()
            .flat_map(|b| b.activities.iter_mut().rev())
            .find(|a| a.reasoning.is_some() && !a.complete)
    {
        activity.complete = true;
    }
    let index = if patch.reasoning {
        let now = unix_time_millis();
        let mut item = ActivityItem::from_reasoning(
            ReasoningBlock {
                content: patch.text,
                started_at_ms: now,
                finished_at_ms: now,
            },
            false,
        );
        item.id = id;
        push_transcript_activity(
            session,
            item,
            matches!(
                previous,
                Some(StreamPhase::Reasoning | StreamPhase::Activity)
            ),
        );
        session.transcript_blocks.len() - 1
    } else {
        let mut message = Message::new(MessageRole::Assistant, patch.text);
        message.turn_id = session.active_turn_id();
        message.id = id;
        message.streaming = true;
        session.messages.push(message);
        session.messages.len() - 1
    };
    session.updated_at = unix_time();
    Some((index, true, true))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::AcpMessage;

    fn patch(id: &str, text: &str, reasoning: bool, replace: bool) -> AcpMessage {
        AcpMessage {
            message_id: id.into(),
            text: text.into(),
            reasoning,
            replace,
            legacy_delta: !replace,
        }
    }

    #[test]
    fn acp_rewrites_and_clears_the_original_rows_after_reload() {
        let mut session = AgentSession::new(Uuid::new_v4(), ProviderKind::DeerFlow);
        session.begin_turn("start");
        for p in [
            patch("m", "old", false, false),
            patch("m", "thought", true, false),
            patch("b", "second", false, false),
        ] {
            let id = acp_entity_id(session.id, &p);
            apply_acp_patch(&mut session, id, p, true, None).unwrap();
        }
        let mut session: AgentSession =
            serde_json::from_value(serde_json::to_value(session).unwrap()).unwrap();
        for p in [
            patch("m", "new", false, true),
            patch("m", "!", false, false),
            patch("m", "", true, true),
        ] {
            let id = acp_entity_id(session.id, &p);
            // A known entity can still be corrected after the turn ended.
            apply_acp_patch(&mut session, id, p, false, None).unwrap();
        }
        assert_eq!(
            session
                .messages
                .iter()
                .map(|m| m.content.as_str())
                .collect::<Vec<_>>(),
            ["start", "new!", "second"]
        );
        assert!(
            session.transcript_blocks[0].activities[0]
                .reasoning
                .as_ref()
                .unwrap()
                .content
                .is_empty()
        );
    }

    #[test]
    fn acp_stream_batches_preserve_id_and_overwrite_boundaries() {
        let mut events: VecDeque<_> = [
            patch("m", "old", false, false),
            patch("m", "new", false, true),
            patch("m", "!", false, false),
            patch("other", "next", false, false),
        ]
        .into_iter()
        .map(DriverEvent::AcpMessage)
        .collect();
        let Some(DriverEvent::AcpMessage(first)) =
            pop_stream_batch(&mut events, StreamDeltaKind::Acp)
        else {
            panic!("missing coalesced ACP patch")
        };
        assert_eq!(
            (
                first.message_id.as_str(),
                first.text.as_str(),
                first.replace
            ),
            ("m", "new!", true)
        );
        assert_eq!(events.len(), 1);
    }
}
