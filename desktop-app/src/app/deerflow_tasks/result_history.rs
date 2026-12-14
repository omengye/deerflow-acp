use super::*;

// Dispatch receipts and transcript turn identities are both persisted. Joining them
// on task-list or transcript changes also reconstructs the cards after a restart.
#[derive(Default)]
pub(super) struct ResultHistory {
    pub(super) dirty: bool,
    stamp: Option<TranscriptStamp>,
    messages: HashMap<Uuid, Vec<Key>>,
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn node_for(call: &str) -> Rc<CachedNode> {
        let mut node = super::super::tests::node("subtask", "root/run", "background", 1);
        node.status = "completed".into();
        node.origin_tool_call_id = call.into();
        node.external =
            Some(serde_json::from_value(json!({"agent":"agy","workspace":"repo"})).unwrap());
        Rc::new(CachedNode::parse(node, "session").unwrap())
    }

    #[test]
    fn terminal_result_stays_below_the_dispatch_acknowledgment_across_turns_and_reload() {
        let mut session = AgentSession::new(Uuid::new_v4(), ProviderKind::DeerFlow);
        let first = session.begin_turn("Run the tests");
        session.transcript_blocks.push(TranscriptBlock {
            after_message: 1,
            turn_id: Some(first),
            activities: vec![ActivityItem::new(
                Some("call-1".into()),
                ActivityKind::Tool,
                "background_agent",
                None,
                true,
            )],
        });
        let ack = session.push_message(MessageRole::Assistant, "Dispatched to agy.");
        session.finish_active_turn(TurnStatus::Completed);
        session.begin_turn("Discuss something else");
        session.push_message(MessageRole::Assistant, "A new reply.");
        let restored: AgentSession =
            serde_json::from_slice(&serde_json::to_vec(&session).unwrap()).unwrap();
        let node = node_for("call-1");
        let key = key(&node.node);
        let outcomes = BTreeMap::from([(key.clone(), node)]);
        assert_eq!(
            result_anchors(&restored, &outcomes),
            HashMap::from([(ack, vec![key])])
        );
    }

    #[test]
    fn legacy_dispatch_receipt_handles_acp_text_envelope_and_ignores_other_tools() {
        let mut session = AgentSession::new(Uuid::new_v4(), ProviderKind::DeerFlow);
        let first = session.begin_turn("Dispatch");
        let result = Some(
            json!({"type":"content","content":{"type":"text","text":r#"{"id":"task"}"#}})
                .to_string(),
        );
        session.transcript_blocks.push(TranscriptBlock {
            after_message: 1,
            turn_id: Some(first),
            activities: vec![
                ActivityItem::new(None, ActivityKind::Tool, "background_agent", None, true)
                    .with_output(result.clone()),
            ],
        });
        let ack = session.push_message(MessageRole::Assistant, "Working in the background.");
        session.finish_active_turn(TurnStatus::Completed);
        let next = session.begin_turn("Check task status");
        session.transcript_blocks.push(TranscriptBlock {
            after_message: 3,
            turn_id: Some(next),
            activities: vec![
                ActivityItem::new(None, ActivityKind::Tool, "task_status", None, true)
                    .with_output(result),
            ],
        });
        let node = node_for("");
        let key = key(&node.node);
        assert_eq!(
            result_anchors(&session, &BTreeMap::from([(key.clone(), node)])),
            HashMap::from([(ack, vec![key])])
        );
    }
}

#[derive(PartialEq)]
struct TranscriptStamp {
    revision: u64,
    messages: usize,
    tail_message: Option<(Uuid, bool)>,
    blocks: usize,
    tail_activity: Option<(Uuid, bool)>,
    turn: Option<(Uuid, TurnStatus)>,
}

fn is_background_dispatch(item: &ActivityItem) -> bool {
    item.title == "background_agent" || item.tool_name.as_deref() == Some("background_agent")
}

pub(super) fn turn_dispatched_background(session: &AgentSession) -> bool {
    let Some(turn) = session.active_turn_id() else { return false };
    session.transcript_blocks.iter().rev()
        .filter(|block| block.turn_id == Some(turn))
        .any(|block| block.activities.iter().any(is_background_dispatch))
}

fn receipt_task(output: &str) -> Option<String> {
    // Older ACP transcripts persist the text result inside a content envelope.
    let result: serde_json::Value = serde_json::from_str(output).ok()?;
    let payload = match result
        .pointer("/content/text")
        .and_then(|text| text.as_str())
    {
        Some(text) => serde_json::from_str(text).ok()?,
        None => result,
    };
    let id = payload["id"].as_str()?;
    bounded(id, 256).then(|| id.to_owned())
}

fn result_anchors(
    session: &AgentSession,
    nodes: &BTreeMap<Key, Rc<CachedNode>>,
) -> HashMap<Uuid, Vec<Key>> {
    let mut anchored = HashMap::<Uuid, Vec<Key>>::new();
    let outcomes = nodes
        .iter()
        .filter(|(_, cached)| is_terminal(&cached.node.status));
    if outcomes.clone().next().is_none() {
        return anchored;
    }

    let mut calls = HashMap::new();
    let mut tasks = HashMap::new();
    for block in &session.transcript_blocks {
        let Some(turn) = block.turn_id else { continue };
        for item in &block.activities {
            if !is_background_dispatch(item) {
                continue;
            }
            if let Some(source) = item.source_id.as_deref() {
                let origin = (turn, block.after_message);
                // Some providers reuse call IDs between turns. A receipt can still
                // disambiguate them, but a repeated call ID alone cannot.
                calls
                    .entry(source)
                    .and_modify(|entry| {
                        if *entry != Some(origin) {
                            *entry = None;
                        }
                    })
                    .or_insert(Some(origin));
            }
            if let Some(id) = item.output.as_deref().and_then(receipt_task) {
                tasks.insert(id, (turn, block.after_message));
            }
        }
    }

    // A settled turn can fold interim assistant text away. Anchor to its visible
    // acknowledgment (or the user's dispatch if the agent never replied).
    let mut messages = HashMap::<Uuid, Vec<(usize, &Message)>>::new();
    for (index, message) in session.messages.iter().enumerate() {
        if let Some(turn) = message.turn_id {
            messages.entry(turn).or_default().push((index, message));
        }
    }
    let mut last_work = HashMap::new();
    for block in &session.transcript_blocks {
        if let Some(turn) = block.turn_id {
            last_work
                .entry(turn)
                .and_modify(|n: &mut usize| *n = (*n).max(block.after_message))
                .or_insert(block.after_message);
        }
    }
    for (key, cached) in outcomes {
        let node = &cached.node;
        let origin = tasks.get(&node.task_id).copied().or_else(|| {
            calls
                .get(node.origin_tool_call_id.as_str())
                .copied()
                .flatten()
        });
        let Some((turn, after)) = origin else {
            continue;
        };
        let Some(parts) = messages.get(&turn) else {
            continue;
        };
        let mut answers = parts.iter().filter(|(index, msg)| {
            *index >= after && msg.role == MessageRole::Assistant && !msg.content.trim().is_empty()
        });
        let visible_from = last_work.get(&turn).copied().unwrap_or(after);
        let anchor = answers
            .clone()
            .find(|(i, _)| *i >= visible_from)
            .or_else(|| answers.next_back())
            .or_else(|| parts.iter().find(|(_, msg)| msg.role == MessageRole::User));
        if let Some((_, message)) = anchor {
            anchored.entry(message.id).or_default().push(key.clone());
        }
    }
    anchored
}

impl Waku {
    pub(super) fn sync_external_result_history(&mut self, id: Uuid) -> bool {
        let Some(browser) = self.deerflow_tasks.get_mut(&id) else {
            return false;
        };
        if browser.external_nodes.is_empty() && browser.result_history.messages.is_empty() {
            return false;
        }
        let Some(session) = self
            .state
            .sessions
            .iter()
            .find(|s| s.id == id && s.detail_loaded)
        else {
            return false;
        };
        let stamp = TranscriptStamp {
            revision: session.history_revision,
            messages: session.messages.len(),
            tail_message: session
                .messages
                .last()
                .map(|m| (m.id, m.content.trim().is_empty())),
            blocks: session.transcript_blocks.len(),
            tail_activity: session
                .transcript_blocks
                .last()
                .and_then(|b| b.activities.last())
                .map(|a| (a.id, a.complete)),
            turn: session.turns.last().map(|turn| (turn.id, turn.status)),
        };
        let history = &mut browser.result_history;
        if !history.dirty && history.stamp.as_ref() == Some(&stamp) {
            return false;
        }
        history.dirty = false;
        history.stamp = Some(stamp);
        let next = result_anchors(session, &browser.external_nodes);
        if next == history.messages {
            return false;
        }
        let old = std::mem::replace(&mut history.messages, next);
        if self.state.selected_session == Some(id) {
            let changed: Vec<_> = session
                .messages
                .iter()
                .enumerate()
                .filter(|(_, msg)| old.get(&msg.id) != history.messages.get(&msg.id))
                .map(|(index, _)| index)
                .collect();
            for index in changed {
                self.remeasure_transcript_message(index);
            }
        }
        true
    }

    pub(in crate::app) fn external_results_for_message(
        &self,
        id: Uuid,
        cx: &mut Context<Self>,
    ) -> Option<AnyElement> {
        let session = self.state.selected_session?;
        let browser = self.deerflow_tasks.get(&session)?;
        let keys = browser.result_history.messages.get(&id)?;
        let theme = Theme::current(cx);
        let mut group = div().w_full().flex().flex_col().items_start().gap(px(6.0));
        for key in keys {
            let cached = browser.external_nodes.get(key)?;
            let report = cached.node.external.as_ref()?;
            let (symbol, color) = match cached.node.status.as_str() {
                "completed" => ("icons/check.svg", theme.success),
                "failed" => ("icons/x.svg", theme.danger),
                "canceled" | "cancelled" => ("icons/stop.svg", theme.text_secondary),
                _ => ("icons/alert.svg", theme.warning),
            };
            let mut summary = vec![];
            if let Some(count) = report.change_count {
                summary.push(tr!("deerflow.results.file_count", count = count));
            }
            summary.push(
                match report.test_outcome.as_deref() {
                    Some("passed") => crate::i18n::label("deerflow.results.passed"),
                    Some("failed") => crate::i18n::label("deerflow.results.failed"),
                    Some("") => crate::i18n::label("deerflow.results.missing"),
                    Some(_) => crate::i18n::label("deerflow.results.unconfirmed"),
                    None => crate::i18n::label("deerflow.results.details"),
                }
                .to_owned(),
            );
            let record = div()
                .min_w_0()
                .flex_1()
                .flex()
                .flex_col()
                .gap(px(4.0))
                .child(
                    task_text(cached.title.clone(), theme)
                        .text_color(theme.text)
                        .font_weight(FontWeight::SEMIBOLD),
                )
                .when(
                    keys.len() > 1 && !cached.node.description.is_empty(),
                    |record| {
                        record.child(task_text(cached.node.description.clone(), theme).truncate())
                    },
                )
                .child(task_text(summary.join(" · "), theme));
            group = group.child(
                div()
                    .w_full()
                    .max_w(px(500.0))
                    .min_w_0()
                    .flex()
                    .items_center()
                    .gap(px(12.0))
                    .px(px(16.0))
                    .py(px(10.0))
                    .rounded(px(9.0))
                    .border_1()
                    .border_color(theme.border)
                    .bg(theme.surface)
                    .child(icon(symbol, 16.0, color))
                    .child(record)
                    .child(self.external_task_details_button(
                        session,
                        &key.0,
                        &key.1,
                        crate::i18n::label("deerflow.external_tasks.details"),
                        cx,
                    )),
            );
        }
        Some(group.into_any_element())
    }
}
