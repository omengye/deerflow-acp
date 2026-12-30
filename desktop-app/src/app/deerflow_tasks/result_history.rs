use super::*;

#[cfg_attr(test, derive(Clone))]
pub(super) struct NativeCard {
    title: SharedString,
    status: SharedString,
    preview: Option<SharedString>,
}

impl NativeCard {
    pub(super) fn for_node(n: &Node) -> Option<Self> {
        if n.external.is_some() || !chat_node(n) || n.depth != 1 {
            return None;
        }
        let title = n
            .description
            .trim()
            .lines()
            .next()
            .unwrap_or(&n.role)
            .chars()
            .take(90)
            .collect::<String>();
        let mut status = status_label(&n.status).to_owned();
        if let Some(t) = n
            .updated_at
            .as_ref()
            .and_then(|v| chrono::DateTime::parse_from_rfc3339(v).ok())
        {
            status.push_str(&format!(
                " · {}",
                t.with_timezone(&chrono::Local).format("%m-%d %H:%M")
            ));
        }
        let preview = is_terminal(&n.status).then(|| {
            let Some(result) = n.result.as_ref().filter(|r| !r.text.trim().is_empty()) else {
                return SharedString::from(crate::i18n::label("deerflow.tasks.no_result"));
            };
            let parsed = serde_json::from_str::<serde_json::Value>(&result.text).ok();
            let text = parsed
                .as_ref()
                .and_then(|v| v["summary"].as_str().or_else(|| v.as_str()))
                .unwrap_or(&result.text);
            let mut chars = text.trim().chars();
            let text = chars
                .by_ref()
                .take(140)
                .collect::<String>()
                .split_whitespace()
                .collect::<Vec<_>>()
                .join(" ");
            let mut preview = tr!("bot.report", text = text);
            if result.truncated || chars.next().is_some() {
                preview = format!("{} · {preview}…", tr!("bot.shortened"));
            }
            SharedString::from(preview)
        });
        Some(Self {
            title: title.into(),
            status: status.into(),
            preview,
        })
    }
}

// Dispatch receipts and transcript turn identities are both persisted. Joining them
// on task-list or transcript changes also reconstructs the cards after a restart.
#[derive(Default)]
pub(super) struct ResultHistory {
    pub(super) dirty: bool,
    pub(super) changed: HashSet<Key>,
    confirmed: HashSet<Uuid>,
    stamp: Option<TranscriptStamp>,
    messages: HashMap<Uuid, Vec<Key>>,
    summaries: HashMap<Key, SubtreeSummary>,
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
    fn native_cards_use_receipts_when_call_ids_repeat_and_finish_out_of_order() {
        use super::super::tests::{browser, load, node};
        let mut session = AgentSession::new(Uuid::new_v4(), ProviderKind::DeerFlow);
        let mut nodes = vec![];
        let mut expected = HashMap::new();
        for id in ["a", "b"] {
            let turn = session.begin_turn(id);
            let output = json!({"id":id}).to_string();
            session.transcript_blocks.push(TranscriptBlock {
                turn_id: Some(turn),
                after_message: session.messages.len(),
                activities: vec![
                    ActivityItem::new(
                        Some("repeated".into()),
                        ActivityKind::Tool,
                        "background_agent",
                        None,
                        true,
                    )
                    .with_output(Some(output)),
                ],
            });
            let ack = session.push_message(MessageRole::Assistant, "Acknowledged");
            session.finish_active_turn(TurnStatus::Completed);
            let mut n = node(id, "root/run", "background", 1);
            n.origin_tool_call_id = "repeated".into();
            n.task_id = id.into();
            if id == "b" {
                n.status = "completed".into();
            }
            expected.insert(ack, vec![key(&n)]);
            nodes.push(n);
        }
        let mut unknown = node("unmatched", "root/run", "background", 1);
        unknown.origin_tool_call_id = "repeated".into();
        nodes.push(unknown);
        let mut b = browser();
        load(&mut b, nodes.clone());
        assert_eq!(result_anchors(&session, &b.chat_nodes), expected);
        b.result_history.messages = expected.clone();
        b.result_history.stamp = Some(TranscriptStamp {
            revision: 3,
            messages: 4,
            tail_message: None,
            blocks: 2,
            tail_activity: None,
            turn: None,
        });
        assert!(b.followup_target("a", 3).is_none(), "still running");
        assert!(b.followup_target("b", 3).is_some());
        assert!(b.followup_target("b", 4).is_none(), "history changed");
        assert!(b.followup_target("task", 3).is_none(), "no unique receipt");
        b.chat_scan.stale = true;
        assert!(b.followup_target("b", 3).is_none());
        b.chat_scan.stale = false;
        let mut resumed = nodes[0].clone();
        resumed.task_id = "continuation".into();
        resumed.continuation_of = "a".into();
        resumed.version = 1;
        b.insert(resumed.clone()).unwrap();
        b.insert(nodes[0].clone()).unwrap();
        assert_eq!(b.chat_nodes[&key(&resumed)].node.task_id, "continuation");
        assert_eq!(result_anchors(&session, &b.chat_nodes), expected);
        for block in &mut session.transcript_blocks {
            block.activities[0].output = None;
        }
        assert!(result_anchors(&session, &b.chat_nodes).is_empty());
    }

    #[test]
    fn accepted_dispatch_survives_failed_delivery_without_inventing_a_card() {
        let mut session = AgentSession::new(Uuid::new_v4(), ProviderKind::DeerFlow);
        let turn = session.begin_turn("delegate");
        let accepted = ActivityItem::new(
            Some("a".into()),
            ActivityKind::Tool,
            "background_agent",
            None,
            true,
        )
        .with_failed(true)
        .with_output(Some(r#"{"taskId":"saved"}"#.into()));
        let id = accepted.id;
        let mut other = accepted.clone();
        other.id = Uuid::new_v4();
        other.mcp_server = Some("other".into());
        session.transcript_blocks.push(TranscriptBlock {
            turn_id: Some(turn),
            after_message: 1,
            activities: vec![
                accepted,
                other,
                ActivityItem::new(
                    Some("b".into()),
                    ActivityKind::Tool,
                    "background_agent",
                    None,
                    true,
                ),
            ],
        });
        let ack = session.push_message(MessageRole::Assistant, "I started both jobs");
        session.finish_active_turn(TurnStatus::Completed);
        let mut confirmed = HashSet::new();
        assert!(match_dispatches(&session, &BTreeMap::new(), &mut confirmed).is_empty());
        assert_eq!(confirmed, HashSet::from([id]));

        let mut task = super::super::tests::node("worker", "root/run", "background", 1);
        task.task_id = "saved".into();
        let key = key(&task);
        let nodes = BTreeMap::from([(
            key.clone(),
            Rc::new(CachedNode::parse(task, "session").unwrap()),
        )]);
        assert_eq!(
            result_anchors(&session, &nodes),
            HashMap::from([(ack, vec![key])])
        );
    }

    #[test]
    fn one_legacy_call_cannot_claim_two_tasks_with_the_same_origin() {
        use super::super::tests::{browser, load, node};
        let mut session = AgentSession::new(Uuid::new_v4(), ProviderKind::DeerFlow);
        let turn = session.begin_turn("delegate");
        session.transcript_blocks.push(TranscriptBlock {
            turn_id: Some(turn),
            after_message: 1,
            activities: vec![ActivityItem::new(
                Some("shared".into()),
                ActivityKind::Tool,
                "background_agent",
                None,
                true,
            )],
        });
        let ack = session.push_message(MessageRole::Assistant, "dispatched");
        let mut b = browser();
        let mut first = node("first", "root/run", "background", 1);
        first.task_id = "one".into();
        first.origin_tool_call_id = "shared".into();
        let mut second = node("second", "root/run", "background", 1);
        second.origin_tool_call_id = "shared".into();
        second.task_id = "two".into();
        let key = key(&second);
        load(&mut b, vec![first, second]);
        assert!(result_anchors(&session, &b.chat_nodes).is_empty());
        session.transcript_blocks[0].activities[0].output = Some(r#"{"id":"two"}"#.into());
        assert_eq!(
            result_anchors(&session, &b.chat_nodes),
            HashMap::from([(ack, vec![key])])
        );
    }

    #[test]
    fn terminal_preview_keeps_the_report_bounded_and_marks_truncation() {
        let mut n = super::super::tests::node("a", "root/run", "background", 1);
        n.status = "completed".into();
        n.description = "release check\nprivate instruction".into();
        n.result=Some(serde_json::from_value(json!({"text":json!({"summary":"完成".repeat(200),"unrelated":"hidden"}).to_string(),"truncated":true})).unwrap());
        let card = NativeCard::for_node(&n).unwrap();
        assert_eq!(card.title.as_ref(), "release check");
        let text = card.preview.unwrap();
        assert!(text.contains("完成") && text.contains('…') && text.chars().count() < 200);
        n.result = None;
        assert_eq!(
            NativeCard::for_node(&n).unwrap().preview.unwrap().as_ref(),
            crate::i18n::label("deerflow.tasks.no_result")
        );
        n.status = "running".into();
        assert!(NativeCard::for_node(&n).unwrap().preview.is_none());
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

    #[test]
    fn subtree_summary_aggregates_grandchild_approvals_and_blocks_premature_completion() {
        use super::super::tests::{browser, load, node};
        let mut parent = node("p1", "root/run", "background", 1);
        parent.task_id = "p1".into();
        parent.status = "completed".into();
        let mut child = node("c1", "p1", "background", 2);
        child.task_id = "c1".into();
        child.status = "running".into();
        let mut grand = node("g1", "c1", "background", 3);
        grand.task_id = "g1".into();
        grand.status = "waiting_input".into();
        grand.waiting = Some(
            serde_json::from_value(
                json!({"kind":"permission","intentCount":1,"resumable":true}),
            )
            .unwrap(),
        );
        grand.artifacts = vec![
            serde_json::from_value(json!({"id":"a1","name":"log.txt","mimeType":"text/plain","size":12})).unwrap(),
        ];
        let mut b = browser();
        load(&mut b, vec![parent.clone(), child, grand.clone()]);
        let pk = key(&parent);
        let gk = key(&grand);
        let summary = &b.result_history.summaries[&pk];
        assert_eq!(summary.active_descendants, 2);
        assert_eq!(summary.approval_count, 1);
        assert_eq!(summary.approval_target, Some(gk));
        assert_eq!(summary.artifact_count, 1);
        b.result_history.messages.insert(Uuid::new_v4(), vec![pk.clone()]);
        b.result_history.stamp = Some(TranscriptStamp {
            revision: 1,
            messages: 1,
            tail_message: None,
            blocks: 1,
            tail_activity: None,
            turn: None,
        });
        assert!(
            b.followup_target("p1", 1).is_none(),
            "parent cannot appear followable while descendants are active or awaiting approval"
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

pub(super) fn turn_dispatched_background(session: &AgentSession) -> bool {
    let Some(turn) = session.active_turn_id() else {
        return false;
    };
    session
        .transcript_blocks
        .iter()
        .rev()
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
    let id = payload["id"]
        .as_str()
        .or_else(|| payload["taskId"].as_str())?;
    bounded(id, 256).then(|| id.to_owned())
}

#[cfg(test)]
fn result_anchors(
    session: &AgentSession,
    nodes: &BTreeMap<Key, Rc<CachedNode>>,
) -> HashMap<Uuid, Vec<Key>> {
    match_dispatches(session, nodes, &mut HashSet::new())
}

fn match_dispatches(
    session: &AgentSession,
    nodes: &BTreeMap<Key, Rc<CachedNode>>,
    confirmed: &mut HashSet<Uuid>,
) -> HashMap<Uuid, Vec<Key>> {
    let mut anchored = HashMap::<Uuid, Vec<Key>>::new();
    let outcomes = nodes.iter().filter(|(_, cached)| {
        let n = &cached.node;
        if n.external.is_some() {
            is_terminal(&n.status)
        } else {
            n.depth == 1 && n.mode == "background" && !n.task_id.is_empty()
        }
    });
    let mut calls = HashMap::new();
    let mut tasks = HashMap::new();
    for block in &session.transcript_blocks {
        let Some(turn) = block.turn_id else { continue };
        for item in &block.activities {
            if !is_background_dispatch(item) {
                continue;
            }
            let receipt = item.output.as_deref().and_then(receipt_task);
            if let Some(source) = item.source_id.as_deref().filter(|id| !id.is_empty()) {
                let origin = (turn, block.after_message, item.id);
                // Some providers reuse call IDs between turns. A receipt can still
                // disambiguate them, but a repeated call ID alone cannot.
                calls
                    .entry(source)
                    .and_modify(|entry| *entry = None)
                    .or_insert(receipt.is_none().then_some(origin));
            }
            if let Some(id) = receipt {
                // An accepted ID can survive a transport failure. It confirms
                // admission, but a card still requires a matching tree node.
                confirmed.insert(item.id);
                tasks
                    .entry(id)
                    .and_modify(|entry| *entry = None)
                    .or_insert(Some((turn, block.after_message, item.id)));
            }
        }
    }

    if outcomes.clone().next().is_none() {
        return anchored;
    }
    // A legacy call ID must be unique on both sides of the join. A reloaded
    // transcript can contain only one of two turns with the same provider ID.
    let mut seen = HashSet::new();
    for cached in nodes.values() {
        let id = cached.node.origin_tool_call_id.as_str();
        if !id.is_empty() && !seen.insert(id) {
            calls.remove(id);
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
        let origin = tasks
            .get(&node.task_id)
            .or_else(|| tasks.get(&node.continuation_of))
            .or_else(|| calls.get(node.origin_tool_call_id.as_str()))
            .copied()
            .flatten();
        let Some((turn, after, activity)) = origin else {
            continue;
        };
        confirmed.insert(activity);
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

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub(super) struct SubtreeSummary {
    pub(super) active_descendants: usize,
    pub(super) approval_target: Option<Key>,
    pub(super) approval_count: usize,
    pub(super) blocked_descendant: bool,
    pub(super) artifact_count: usize,
}

impl ResultHistory {
    // Fold a node into its direct dispatch once per snapshot. Rendering a
    // transcript row then costs one lookup even in a long ordinary chat.
    pub(super) fn update_summaries(&mut self, nodes: &BTreeMap<Key, Rc<CachedNode>>) {
        let mut summaries = HashMap::<Key, SubtreeSummary>::new();
        for (key, cached) in nodes {
            let n = &cached.node;
            let mut root = key.clone();
            let mut cursor = n;
            while cursor.depth > 1 {
                root.1.clone_from(&cursor.parent_id);
                let Some(parent) = nodes.get(&root).filter(|p| p.node.depth + 1 == cursor.depth) else {
                    break;
                };
                cursor = &parent.node;
            }
            if cursor.depth != 1 {
                continue;
            }
            let summary = summaries.entry(root).or_default();
            summary.artifact_count += n.artifacts.len();
            if n.depth > 1 {
                summary.active_descendants += usize::from(!is_terminal(&n.status));
                summary.blocked_descendant |= !n.blocked_reason.is_empty();
            }
            if approvals::needs_approval(n) {
                summary.approval_count += 1;
                if n.depth == 1 || summary.approval_target.is_none() {
                    summary.approval_target = Some(key.clone());
                }
            }
        }
        for (key, summary) in &summaries {
            if self.summaries.get(key) != Some(summary) {
                self.changed.insert(key.clone());
                self.dirty = true;
            }
        }
        self.summaries = summaries;
    }
}

impl TaskBrowser {
    pub(super) fn dispatch_message(&self, key: &Key) -> Option<Uuid> {
        self.result_history
            .messages
            .iter()
            .find_map(|(id, keys)| keys.contains(key).then_some(*id))
    }

    fn followup_target(&self, task: &str, revision: u64) -> Option<&CachedNode> {
        if self.activity_syncing()
            || self.chat_scan.dirty
            || self.chat_scan.cursor.is_some()
            || self.result_history.stamp.as_ref()?.revision != revision
        {
            return None;
        }
        let mut matches = self
            .chat_nodes
            .iter()
            .filter(|(_, c)| c.node.task_id == task && c.node.depth == 1);
        let (key, cached) = matches.next()?;
        if matches.next().is_some() || !is_terminal(&cached.node.status) {
            return None;
        }
        let summary = self.result_history.summaries.get(key)?;
        if summary.active_descendants > 0 || summary.approval_count > 0 {
            return None;
        }
        self.dispatch_message(key)?;
        Some(cached)
    }
}

impl Waku {
    pub(in crate::app) fn valid_task_reference(&self, prompt: &str) -> bool {
        if !prompt.contains("[task_status ") {
            return true;
        }
        // Plain, editable references. A restored draft must still point to a
        // real receipt in this transcript before the user can send it.
        let mut refs = prompt
            .lines()
            .filter_map(|line| line.trim().strip_prefix("[task_status "));
        let Some(raw) = refs.next() else { return true };
        if !raw.contains(" rev=") {
            return true;
        }
        if refs.next().is_some() {
            return false;
        }
        let Some((task, rev)) = raw
            .strip_suffix(']')
            .and_then(|text| text.rsplit_once(" rev="))
        else {
            return false;
        };
        let Some(chat) = self.selected_session() else {
            return false;
        };
        rev.parse::<u64>().ok() == Some(chat.history_revision)
            && self.bot.matches(chat)
            && self
                .deerflow_tasks
                .get(&chat.id)
                .and_then(|b| b.followup_target(task, chat.history_revision))
                .is_some()
    }

    fn ask_about_task(
        &mut self,
        session: Uuid,
        task: &str,
        continue_work: bool,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Some(chat) = self.selected_session().filter(|s| s.id == session) else {
            return;
        };
        if self.bot.history(chat) {
            self.show_toast(tr!("bot.resume_first"));
            cx.notify();
            return;
        }
        let Some(cached) = self
            .deerflow_tasks
            .get(&session)
            .and_then(|b| b.followup_target(task, chat.history_revision))
        else {
            self.show_toast(tr!("bot.stale_task"));
            cx.notify();
            return;
        };
        if continue_work
            && (cached.node.status != "completed" || !cached.node.blocked_reason.is_empty())
        {
            self.show_toast(tr!("bot.stale_task"));
            cx.notify();
            return;
        }
        let title = cached.card.as_ref().map_or_else(
            || {
                cached
                    .node
                    .description
                    .lines()
                    .next()
                    .unwrap_or(&cached.node.role)
                    .chars()
                    .take(90)
                    .collect()
            },
            |card| card.title.to_string(),
        );
        let body = if !continue_work {
            tr!("bot.follow_draft", title = title)
        } else if cached.node.external.is_some() {
            tr!("bot.continue_external_draft", title = title, task = task)
        } else {
            tr!("bot.continue_native_draft", title = title)
        };
        let instruction = format!("[task_status {task} rev={}]\n{body}", chat.history_revision);
        let draft = self.composer.read(cx).content(cx);
        if draft.contains("[task_status ") && !draft.starts_with(&instruction) {
            self.show_toast(tr!("bot.stale_task"));
            cx.notify();
            return;
        }
        self.add_bot_instruction(session, &instruction, window, cx);
    }

    fn followup_button(&self, session: Uuid, n: &Node, cx: &mut Context<Self>) -> Stateful<Div> {
        let task = n.task_id.clone();
        task_button(
            SharedString::from(format!("bot-followup-{session}-{task}")),
            tr!("bot.follow"),
            false,
            cx,
            move |this, window, cx| this.ask_about_task(session, &task, false, window, cx),
        )
    }

    fn continue_button(&self, session: Uuid, n: &Node, cx: &mut Context<Self>) -> Stateful<Div> {
        let task = n.task_id.clone();
        task_button(
            SharedString::from(format!("bot-continue-{session}-{task}")),
            tr!("bot.continue_task"),
            false,
            cx,
            move |this, window, cx| this.ask_about_task(session, &task, true, window, cx),
        )
    }

    fn card_steer_button(&self, session: Uuid, n: &Node, cx: &mut Context<Self>) -> Stateful<Div> {
        let task = n.task_id.clone();
        let title: String = n
            .description
            .lines()
            .next()
            .unwrap_or(&n.role)
            .trim()
            .chars()
            .take(48)
            .collect();
        task_button(
            SharedString::from(format!("bot-steer-{session}-{task}")),
            tr!("bot.steer_task"),
            false,
            cx,
            move |this, window, cx| {
                let display = if title.is_empty() {
                    task.clone()
                } else {
                    title.clone()
                };
                let draft = tr!("bot.steer_task_draft", title = display, task = task);
                this.add_bot_instruction(session, &draft, window, cx);
            },
        )
    }

    fn card_stop_button(
        &self,
        session: Uuid,
        key: &Key,
        n: &Node,
        cx: &mut Context<Self>,
    ) -> Stateful<Div> {
        let target = key.clone();
        let task = n.task_id.clone();
        let action = Action::Cancel {
            root_id: n.root_id.clone(),
            node_id: n.id.clone(),
            scope: CancelScope::Subtree,
            expected_version: n.version,
        };
        task_button(
            SharedString::from(format!("bot-stop-{session}-{}", n.task_id)),
            tr!("bot.stop"),
            false,
            cx,
            move |this, _, cx| {
                if this.state.selected_session == Some(session)
                    && let Some(browser) = this.deerflow_tasks.get_mut(&session)
                    && !browser.stale && !browser.controls_busy()
                    && browser.nodes.get(&target).is_some_and(|cached| cached.node.task_id == task)
                {
                    // Opening the inspector here would enqueue a Get whose reply
                    // clears the confirmation before the user can act.
                    if browser.selected.as_ref() != Some(&target) {
                        browser.clear_detail();
                        browser.artifact_page = None;
                        browser.selected = Some(target.clone());
                    }
                    if browser.selected().and_then(|n| browser.stop_selected_agent(&n.node)).as_ref() == Some(&action) {
                        browser.confirmation = Some(("deerflow.tasks.stop_confirm", action.clone()));
                    }
                }
                cx.notify();
            },
        )
    }

    pub(in crate::app) fn unconfirmed_dispatch(&self, id: Uuid) -> bool {
        self.selected_session().is_some_and(|s| {
            self.bot.hidden(s)
                && self
                    .deerflow_tasks
                    .get(&s.id)
                    .is_none_or(|b| !b.result_history.confirmed.contains(&id))
        })
    }

    fn native_task_card(
        &self,
        session: Uuid,
        key: &Key,
        cached: &CachedNode,
        cx: &mut Context<Self>,
    ) -> Div {
        let theme = Theme::current(cx);
        let Some(card) = cached.card.as_ref() else {
            return div();
        };
        let n = &cached.node;
        let browser = self.deerflow_tasks.get(&session);
        let sync = browser.is_some_and(|b| {
            b.activity_syncing() || b.chat_scan.dirty || b.chat_scan.cursor.is_some()
        });
        let unread = browser.is_some_and(|b| b.result_unread(key));
        let Some(summary) = browser.and_then(|b| b.result_history.summaries.get(key)) else {
            return div();
        };
        let needs_approval = summary.approval_count > 0;
        let subtree_terminal =
            is_terminal(&n.status) && summary.active_descendants == 0 && !needs_approval;
        let status_line: SharedString = if needs_approval {
            tr!("bot.today_approval").into()
        } else if is_terminal(&n.status) && summary.active_descendants > 0 {
            tr!("bot.descendants_active", count = summary.active_descendants).into()
        } else {
            card.status.clone()
        };
        let detail_target = summary.approval_target.as_ref().unwrap_or(key);
        let bot = self
            .selected_session()
            .is_some_and(|s| self.bot.hidden(s) && self.bot.topics());
        let can_steer = bot && !subtree_terminal
            && !sync
            && !needs_approval
            && n.external.is_none()
            && !n.task_id.is_empty()
            && matches!(n.status.as_str(), "running" | "pending");
        let can_stop = !subtree_terminal
            && !sync
            && n.status != "cancelling"
            && n.version > 0
            && browser.is_some_and(|b| b.capabilities.cancel && !b.stale && !b.controls_busy()
                && b.nodes.get(key).is_some_and(|node| node.node.task_id == n.task_id && node.node.version == n.version))
            && n.allowed_actions.iter().any(|a| a == "cancel_subtree");
        let can_continue = bot && subtree_terminal
            && !sync
            && n.status == "completed"
            && n.blocked_reason.is_empty()
            && !summary.blocked_descendant;
        let status = div()
            .flex()
            .flex_col()
            .flex_1()
            .min_w_0()
            .gap(px(4.))
            .child(
                task_text(card.title.clone(), theme)
                    .text_color(theme.text)
                    .font_weight(FontWeight::SEMIBOLD)
                    .truncate(),
            )
            .child(
                task_text(status_line, theme)
                    .truncate()
                    .when(needs_approval || unread, |el| {
                        el.text_color(theme.accent).when(unread, |el| el.child(" ●"))
                    }),
            )
            .when(n.status == "running" && n.usage.is_some(), |el| {
                el.child(task_text(cached.progress.clone(), theme).truncate())
            })
            .when(summary.artifact_count > 0, |el| {
                el.child(
                    task_text(
                        tr!("bot.artifacts_count", count = summary.artifact_count),
                        theme,
                    )
                    .truncate(),
                )
            })
            .when_some(
                subtree_terminal.then(|| card.preview.clone()).flatten(),
                |el, text| el.child(task_text(text, theme).truncate()),
            )
            .when(sync, |el| {
                el.child(task_text(
                    crate::i18n::label("deerflow.tasks.syncing_cached"),
                    theme,
                ))
            })
            .when(n.waiting.is_some(), |el| {
                el.child(task_text(cached.subtitle.clone(), theme).truncate())
            })
            .when(!n.blocked_reason.is_empty(), |el| {
                el.child(task_text(n.blocked_reason.clone(), theme).truncate())
            });
        div()
            .w_full()
            .max_w(px(540.))
            .min_w_0()
            .flex()
            .items_center()
            .gap(px(8.))
            .px(px(14.))
            .py(px(10.))
            .rounded(px(9.))
            .border_1()
            .border_color(theme.border)
            .bg(theme.surface)
            .child(status)
            .child(
                div()
                    .flex()
                    .flex_col()
                    .items_start()
                    .gap(px(4.))
                    .when(needs_approval, |row| {
                        row.child(self.locate_approval_button(session, detail_target, "card", cx))
                    })
                    .child(self.external_task_details_button(
                        session, &key.0, &key.1, crate::i18n::label("deerflow.external_tasks.details"), cx,
                    ))
                    .when(can_steer, |row| {
                        row.child(self.card_steer_button(session, n, cx))
                    })
                    .when(can_stop, |row| {
                        row.child(self.card_stop_button(session, key, n, cx))
                    })
                    .when(bot && subtree_terminal && !sync, |row| {
                        row.child(self.followup_button(session, n, cx))
                    })
                    .when(can_continue, |row| {
                        row.child(self.continue_button(session, n, cx))
                    }),
            )
    }

    pub(super) fn sync_task_result_history(&mut self, id: Uuid) -> bool {
        let Some(browser) = self.deerflow_tasks.get_mut(&id) else {
            return false;
        };
        let Some(session) = self
            .state
            .sessions
            .iter()
            .find(|s| s.id == id && s.detail_loaded)
        else {
            return false;
        };
        if browser.chat_nodes.is_empty()
            && browser.result_history.messages.is_empty()
            && !self.bot.hidden(session)
        {
            return false;
        }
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
        let revision_changed = history
            .stamp
            .as_ref()
            .is_some_and(|old| old.revision != stamp.revision);
        history.dirty = false;
        history.stamp = Some(stamp);
        history.confirmed.clear();
        let next = match_dispatches(session, &browser.chat_nodes, &mut history.confirmed);
        if revision_changed {
            let anchored: HashSet<Key> = next.values().flatten().cloned().collect();
            browser.attention.retain_anchored(&anchored);
            browser.attention.rebuild(&browser.chat_nodes);
        }
        let history = &mut browser.result_history;
        let updated = std::mem::take(&mut history.changed);
        if next == history.messages && updated.is_empty() {
            return false;
        }
        let old = std::mem::replace(&mut history.messages, next);
        if self.state.selected_session == Some(id) {
            let changed: Vec<_> = session
                .messages
                .iter()
                .enumerate()
                .filter(|(_, msg)| {
                    old.get(&msg.id) != history.messages.get(&msg.id)
                        || history
                            .messages
                            .get(&msg.id)
                            .is_some_and(|keys| keys.iter().any(|key| updated.contains(key)))
                })
                .map(|(index, _)| index)
                .collect();
            for index in changed {
                self.remeasure_transcript_message(index);
            }
        }
        true
    }

    pub(in crate::app) fn task_cards_for_message(
        &self,
        id: Uuid,
        cx: &mut Context<Self>,
    ) -> Option<AnyElement> {
        let chat = self.selected_session()?;
        let session = chat.id;
        let browser = self.deerflow_tasks.get(&session)?;
        let keys = browser.result_history.messages.get(&id)?;
        let bot = self.bot.hidden(chat) && self.bot.topics();
        let theme = Theme::current(cx);
        let mut group = div().w_full().flex().flex_col().items_start().gap(px(6.0));
        for key in keys {
            let Some(cached) = browser.chat_nodes.get(key) else {
                continue;
            };
            let Some(report) = cached.node.external.as_ref() else {
                group = group.child(self.native_task_card(session, key, cached, cx));
                continue;
            };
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
                    .when(
                        bot && cached.node.depth == 1 && !cached.node.task_id.is_empty(),
                        |row| {
                            let can_continue = cached.node.status == "completed"
                                && cached.node.blocked_reason.is_empty();
                            row.child(self.followup_button(session, &cached.node, cx))
                                .when(can_continue, |row| {
                                    row.child(self.continue_button(session, &cached.node, cx))
                                })
                        },
                    )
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
