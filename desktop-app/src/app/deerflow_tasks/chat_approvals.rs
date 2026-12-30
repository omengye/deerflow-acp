//! Review a background operation in its source chat. The inspector has its own
//! selection and detail. Only the serial ACP transport is shared between them.
use super::*;

#[derive(Clone, Debug, PartialEq, Eq)]
struct Target {
    key: Key,
    task: String,
    version: u64,
}

impl Target {
    fn matches(&self, node: &Node) -> bool {
        self.task == node.task_id && self.version == node.version && reviewable(node)
    }
}

fn reviewable(node: &Node) -> bool {
    node.mode == "background"
        && !node.task_id.is_empty()
        && node.status == "waiting_input"
        && approvals::needs_approval(node)
        && node
            .allowed_actions
            .iter()
            .any(|action| action == "approve")
}

// A partially reviewed batch keeps only its explicit choices on navigation.
// A different attempt, interaction or intent revision invalidates them.
struct Entry {
    target: Target,
    interaction: String,
    choices: Vec<ApprovalDecision>,
}

#[derive(Default)]
pub(super) struct ChatApprovals {
    queue: Vec<Entry>,
    active: usize,
    pub(super) locate: Option<(String, Key)>,
    read_id: Option<String>,
    pub(super) detail: Option<BackgroundDetail>,
    pub(super) preview: Option<Preview>,
    pub(super) error: Option<String>,
    pub(super) collapsed: bool,
    pub(super) expanded: bool,
}

impl ChatApprovals {
    fn target(&self) -> Option<&Target> {
        self.queue.get(self.active).map(|entry| &entry.target)
    }

    #[cfg(test)]
    pub(super) fn key(&self) -> Option<&Key> {
        self.target().map(|target| &target.key)
    }

    pub(super) fn len(&self) -> usize {
        self.queue.len()
    }

    pub(super) fn position(&self) -> usize {
        self.active
    }

    pub(super) fn intent_index(&self) -> usize {
        self.queue
            .get(self.active)
            .map_or(0, |entry| entry.choices.len())
    }

    fn clear_visible(&mut self) {
        self.detail = None;
        self.preview = None;
        self.error = None;
        self.expanded = false;
    }

    pub(super) fn reset_active(&mut self) {
        self.read_id = None;
        self.clear_visible();
        if let Some(entry) = self.queue.get_mut(self.active) {
            entry.choices.clear();
            entry.interaction.clear();
        }
    }

    pub(super) fn invalidate(&mut self) {
        self.read_id = None;
        self.clear_visible();
        for entry in &mut self.queue {
            entry.choices.clear();
            entry.interaction.clear();
        }
    }

    pub(super) fn select(&mut self, key: &Key) -> bool {
        let Some(i) = self.queue.iter().position(|entry| &entry.target.key == key) else {
            return false;
        };
        self.collapsed = false;
        if self.active != i {
            self.clear_visible();
            self.active = i;
        }
        true
    }

    pub(super) fn adjacent(&self, next: bool) -> Option<Key> {
        let len = self.len();
        if len < 2 {
            return None;
        }
        let i = if next {
            self.active + 1
        } else {
            self.active + len - 1
        };
        Some(self.queue[i % len].target.key.clone())
    }

    pub(super) fn sync(&mut self, nodes: &BTreeMap<Key, Rc<CachedNode>>) {
        let previous = self.target().cloned();
        self.queue.retain(|entry| {
            nodes
                .get(&entry.target.key)
                .is_some_and(|n| entry.target.matches(&n.node))
        });
        let known: HashSet<_> = self.queue.iter().map(|e| &e.target.key).collect();
        let mut added = nodes
            .iter()
            .filter(|(key, cached)| reviewable(&cached.node) && !known.contains(key))
            .collect::<Vec<_>>();
        added.sort_by_key(|(_, cached)| cached.node.updated_at.as_deref());
        self.queue
            .extend(added.into_iter().map(|(key, cached)| Entry {
                target: Target {
                    key: key.clone(),
                    task: cached.node.task_id.clone(),
                    version: cached.node.version,
                },
                interaction: String::new(),
                choices: vec![],
            }));
        self.active = self
            .queue
            .iter()
            .position(|e| Some(&e.target) == previous.as_ref())
            .unwrap_or(0);
        if self.target() != previous.as_ref() {
            self.clear_visible();
            self.collapsed = false;
        }
        if let Some((_, key)) = self.locate.clone()
            && self.select(&key)
        {
            self.locate = None;
        }
    }
}

impl TaskBrowser {
    pub(super) fn chat_approval_node(&self) -> Option<&CachedNode> {
        let target = self.review.target()?;
        self.chat_nodes
            .get(&target.key)
            .map(Rc::as_ref)
            .filter(|n| target.matches(&n.node))
    }

    pub(super) fn review_ready(&self) -> bool {
        !self.connection.is_empty()
            && self.capabilities.permission
            && self.capabilities.tree
            && !self.chat_scan.stale
            && !self.chat_scan.dirty
            && self.chat_scan.cursor.is_none()
            && self.review.error.is_none()
            && self.chat_approval_node().is_some()
    }

    pub(super) fn current_permission_action(&self) -> Option<Action> {
        let detail = self.review.detail.as_ref()?;
        let target = self.review.target()?;
        let interaction = detail.interaction.as_ref()?;
        let intent = interaction.inputs().get(self.review.intent_index())?;
        (self.review_ready()
            && detail.status == "waiting_input"
            && detail.id == target.task
            && detail.version == target.version
            && interaction.task_version == target.version)
            .then(|| Action::Permission {
                task_id: detail.id.clone(),
                interaction_id: interaction.id.clone(),
                task_version: interaction.task_version,
                intent_id: intent.id.clone(),
            })
    }

    // Only automatically read the visible operation. A management BackgroundGet
    // must never change the card, even when it addresses the same physical task.
    pub(super) fn begin_chat_read(&mut self) -> Option<Command> {
        if !self.review_ready()
            || self.review.collapsed
            || self.review.preview.is_some()
            || self.pending.is_some()
            || self.controls_busy()
            || self.confirmation.is_some()
            || self.transfer.is_some()
            || self.save_selecting
        {
            return None;
        }
        let action = if self.review.detail.is_some() {
            self.current_permission_action()?
        } else {
            Action::BackgroundGet {
                task_id: self.review.target()?.task.clone(),
            }
        };
        let command = self.begin(action)?;
        self.review.read_id = Some(command.request_id.clone());
        Some(command)
    }

    pub(super) fn chat_command(&self, command: &Command) -> bool {
        self.review.read_id.as_deref() == Some(command.request_id.as_str())
            || matches!(
                command.action,
                Action::Permission { .. } | Action::Approve { .. }
            )
    }

    pub(super) fn fail_review(&mut self, message: String) {
        self.pending = None;
        self.review.reset_active();
        self.review.error = Some(message);
        self.invalidate_status(true, false, false);
    }

    pub(super) fn accept_review(
        &mut self,
        command: &Command,
        response: Response,
    ) -> anyhow::Result<()> {
        let changed = crate::i18n::label("deerflow.tasks.approval_changed");
        let target = self
            .review
            .target()
            .ok_or_else(|| anyhow::anyhow!(changed))?;
        anyhow::ensure!(self.chat_approval_node().is_some(), changed);
        match (&command.action, response) {
            (Action::BackgroundGet { task_id }, Response::Background(detail)) => {
                validate_detail(&self.session, task_id, &detail)?;
                let interaction = detail
                    .interaction
                    .as_ref()
                    .ok_or_else(|| anyhow::anyhow!(changed))?;
                anyhow::ensure!(
                    target.task == *task_id
                        && target.version == detail.version
                        && detail.status == "waiting_input"
                        && !interaction.inputs().is_empty(),
                    changed
                );
                let entry = &mut self.review.queue[self.review.active];
                if entry.interaction != interaction.id
                    || entry.choices.len() >= interaction.inputs().len()
                    || entry
                        .choices
                        .iter()
                        .zip(interaction.inputs())
                        .any(|(choice, input)| {
                            choice.intent_id != input.id || choice.version != input.version
                        })
                {
                    entry.choices.clear();
                }
                entry.interaction = interaction.id.clone();
                self.review.detail = Some(detail);
                self.review.preview = None;
            }
            (
                Action::Permission {
                    task_id,
                    interaction_id,
                    task_version,
                    intent_id,
                },
                Response::Permission(data),
            ) => {
                let detail = self
                    .review
                    .detail
                    .as_ref()
                    .ok_or_else(|| anyhow::anyhow!(changed))?;
                let interaction = detail
                    .interaction
                    .as_ref()
                    .ok_or_else(|| anyhow::anyhow!(changed))?;
                let intent = interaction
                    .inputs()
                    .get(self.review.intent_index())
                    .ok_or_else(|| anyhow::anyhow!(changed))?;
                anyhow::ensure!(
                    target.task == *task_id
                        && target.version == *task_version
                        && detail.id == *task_id
                        && interaction.id == *interaction_id
                        && interaction.task_version == *task_version
                        && intent.id == *intent_id
                        && data["sessionId"] == detail.child_session_id
                        && !detail.child_session_id.is_empty()
                        && data["toolCallId"] == intent.tool_call_id
                        && data["toolName"] == intent.tool_name
                        && data["configVersion"].as_u64() == Some(intent.config_version)
                        && data["arguments"].is_object()
                        && serde_json::to_vec(&data)?.len() <= 131072,
                    crate::i18n::label("deerflow.tasks.preview_mismatch")
                );
                let args = &data["arguments"];
                let command = args["command"]
                    .as_str()
                    .filter(|v| {
                        !v.trim().is_empty()
                            && matches!(intent.tool_name.as_str(), "execute" | "bash")
                    })
                    .map(|v| SharedString::from(v.to_owned()));
                let options =
                    if command.is_some() && args.as_object().is_some_and(|map| map.len() > 1) {
                        let mut other = args.clone();
                        if let Some(map) = other.as_object_mut() {
                            map.remove("command");
                        }
                        Some(serde_json::to_string_pretty(&other)?.into())
                    } else {
                        None
                    };
                self.review.preview = Some(Preview {
                    arguments: serde_json::to_string_pretty(args)?.into(),
                    command,
                    options,
                });
            }
            (
                Action::Approve {
                    task_id,
                    task_version,
                    interaction_id,
                    ..
                },
                Response::Background(detail),
            ) => {
                validate_detail(&self.session, task_id, &detail)?;
                anyhow::ensure!(
                    target.task == *task_id
                        && target.version == *task_version
                        && self.review.queue[self.review.active].interaction == *interaction_id,
                    changed
                );
                // The acknowledgement is not a new task tree snapshot. Invalidate
                // the submitted operation immediately, even with the panel pinned.
                self.review.clear_visible();
                self.review.queue.remove(self.review.active);
                self.review.active = 0;
                self.review.collapsed = false;
                self.invalidate_status(true, false, false);
            }
            _ => anyhow::bail!(crate::i18n::label("deerflow.tasks.response_mismatch")),
        }
        self.review.read_id = None;
        self.pending = None;
        Ok(())
    }

    pub(super) fn decide_intent(
        &mut self,
        expected: &Action,
        decision: Decision,
    ) -> Option<Action> {
        if self.pending.is_some()
            || self.controls_busy()
            || self.transfer.is_some()
            || self.save_selecting
            || self.confirmation.is_some()
            || self.review.collapsed
            || self.review.preview.is_none()
            || self.current_permission_action().as_ref() != Some(expected)
        {
            return None;
        }
        let detail = self.review.detail.as_ref()?;
        let interaction = detail.interaction.as_ref()?;
        let entry = self.review.queue.get_mut(self.review.active)?;
        let intent = interaction.inputs().get(entry.choices.len())?;
        entry.choices.push(ApprovalDecision {
            intent_id: intent.id.clone(),
            version: intent.version,
            decision,
        });
        self.review.preview = None;
        self.review.expanded = false;
        if entry.choices.len() != interaction.inputs().len() {
            return None;
        }
        Some(Action::Approve {
            task_id: detail.id.clone(),
            interaction_id: interaction.id.clone(),
            task_version: interaction.task_version,
            decisions: entry.choices.clone(),
        })
    }
}

#[cfg(test)]
mod tests {
    use super::super::tests::{approval_browser, background, browser, load, node, waiting_node};
    use super::*;
    use serde_json::json;
    use waku_protocol::deerflow_tasks::Page;

    fn read_detail(b: &mut TaskBrowser) {
        let command = b
            .begin_chat_read()
            .expect("read without selecting a panel row");
        let Action::BackgroundGet { ref task_id } = command.action else {
            panic!("detail")
        };
        let mut detail = background();
        detail.id = task_id.clone();
        b.accept(&command, Response::Background(detail)).unwrap();
    }

    fn preview(b: &mut TaskBrowser) -> Action {
        let cmd = b.begin_chat_read().unwrap();
        assert!(matches!(cmd.action, Action::Permission { .. }));
        b.accept(
            &cmd,
            Response::Permission(json!({
                "sessionId":"child","toolCallId":"call","toolName":"write_file","configVersion":2,
                "arguments":{"path":"report.md","content":"verified"}
            })),
        )
        .unwrap();
        cmd.action
    }

    #[test]
    fn closed_inspector_auto_loads_but_never_auto_submits() {
        let mut b = browser();
        load(&mut b, vec![waiting_node("worker", "task")]);
        assert!(b.selected.is_none() && !b.show_management);
        assert_eq!(b.review.len(), 1);
        assert!(b.external_activity_label().is_some());
        read_detail(&mut b);
        let action = preview(&mut b);
        assert!(b.begin_chat_read().is_none());
        assert!(b.selected.is_none() && b.detail.is_none() && b.pending.is_none());
        assert!(!b.foreground_blocks_queue());
        let submit = b.decide_intent(&action, Decision::AllowOnce).unwrap();
        assert!(b.decide_intent(&action, Decision::AllowOnce).is_none());
        let cmd = b.begin(submit).unwrap();
        assert!(b.decide_intent(&action, Decision::RejectOnce).is_none());
        let mut done = background();
        done.version += 1;
        done.status = "running".into();
        done.interaction = None;
        b.accept(&cmd, Response::Background(done.clone())).unwrap();
        assert!(b.accept(&cmd, Response::Background(done)).is_err());
        assert!(b.chat_scan.dirty && b.refresh_needed);
        assert!(b.review.preview.is_none() && b.review.len() == 0);
        assert!(b.selected.is_none() && b.next.is_none());
        let mut running = node("worker", "root/run", "background", 1);
        running.version += 1;
        load(&mut b, vec![running]);
        assert!(b.begin_chat_read().is_none());
    }

    #[test]
    fn inspecting_another_task_and_filtering_cannot_reset_chat_preview() {
        let mut b = approval_browser();
        let expected = preview(&mut b);
        let other = waiting_node("second", "task-b");
        let command = b
            .begin(Action::Get {
                root_id: other.root_id.clone(),
                node_id: other.id.clone(),
            })
            .unwrap();
        b.accept(&command, Response::Node(other.clone())).unwrap();
        let command = b.begin(b.next.clone().unwrap()).unwrap();
        assert!(!b.chat_command(&command));
        let mut detail = background();
        detail.id = "task-b".into();
        b.accept(&command, Response::Background(detail)).unwrap();
        assert!(
            b.next.is_none(),
            "inspector must not fetch operation arguments"
        );
        assert_eq!(b.detail.as_ref().unwrap().id, "task-b");
        assert_eq!(b.current_permission_action().as_ref(), Some(&expected));
        b.root_filter = Some("other-root".into());
        b.drop_cached_nodes();
        assert!(b.selected.is_none() && b.detail.is_none());
        let command = b.begin_chat_scan();
        assert!(b.is_chat_scan(&command));
        b.accept_chat_page(Response::Page(Page {
            session_id: "session".into(),
            consistency: "live_keyset".into(),
            nodes: vec![other, waiting_node("worker", "task")],
            next_cursor: String::new(),
            has_more: false,
        }))
        .unwrap();
        assert_eq!(b.root_filter.as_deref(), Some("other-root"));
        let action = b.decide_intent(&expected, Decision::RejectOnce).unwrap();
        assert!(matches!(action,Action::Approve{task_id,..} if task_id=="task"));
    }

    #[test]
    fn oldest_first_then_stable_when_earlier_node_arrives_and_after_navigation() {
        let mut b = browser();
        let mut a = waiting_node("a", "a1");
        a.updated_at = Some("2026-12-01T15:00:00Z".into());
        let mut z = waiting_node("z", "z1");
        z.updated_at = Some("2026-12-01T13:00:00Z".into());
        load(&mut b, vec![a.clone(), z.clone()]);
        assert_eq!(b.review.key(), Some(&key(&z)));
        read_detail(&mut b);
        let prior = preview(&mut b);
        let c = waiting_node("c", "c1");
        load(&mut b, vec![c.clone(), a.clone(), z.clone()]);
        assert_eq!(b.review.len(), 3);
        assert_eq!(b.current_permission_action().as_ref(), Some(&prior));
        assert_eq!(b.review.adjacent(false), Some(key(&c)));
        assert_eq!(b.review.adjacent(true), Some(key(&a)));
        b.review.collapsed = true;
        assert!(b.decide_intent(&prior, Decision::AllowOnce).is_none());
        assert!(b.review.select(&key(&c)));
        assert!(!b.review.collapsed && b.review.preview.is_none());
        read_detail(&mut b);
        let active = preview(&mut b);
        assert!(b.decide_intent(&prior, Decision::AllowOnce).is_none());
        assert!(
            matches!(b.decide_intent(&active,Decision::RejectOnce),Some(Action::Approve{task_id,..}) if task_id=="c1")
        );
    }

    #[test]
    fn no_approval_for_other_waits_missing_capability_or_revoked_action() {
        let mut b = browser();
        let original = waiting_node("a", "a1");
        let mut wait = original.clone();
        wait.waiting.as_mut().unwrap().kind = "task_wait".into();
        load(&mut b, vec![wait]);
        assert!(b.begin_chat_read().is_none());
        let mut waiting = original.clone();
        waiting.waiting.as_mut().unwrap().kind = "mixed".into();
        load(&mut b, vec![waiting]);
        b.capabilities.permission = false;
        assert!(b.begin_chat_read().is_none());
        b.capabilities.permission = true;
        read_detail(&mut b);
        let op = preview(&mut b);
        b.invalidate_status(true, false, false);
        assert!(b.decide_intent(&op, Decision::AllowOnce).is_none());
        let mut revoked = original;
        revoked.allowed_actions.clear();
        load(&mut b, vec![revoked]);
        assert_eq!(b.review.len(), 0);
        assert!(b.review.preview.is_none());
        assert!(b.decide_intent(&op, Decision::AllowOnce).is_none());
    }

    #[test]
    fn reconnect_discards_arguments_and_late_reply_and_reloads_same_task() {
        let mut b = approval_browser();
        let old = b.begin_chat_read().unwrap();
        b.disconnect();
        assert!(b.review.detail.is_none() && b.begin_chat_read().is_none());
        b.ready(
            "other-connection".into(),
            "session".into(),
            b.capabilities.clone(),
        );
        assert!(!b.accepts(&old));
        assert!(b.begin_chat_read().is_none());
        load(&mut b, vec![waiting_node("worker", "task")]);
        read_detail(&mut b);
        let fresh = preview(&mut b);
        b.ready(
            "other-connection".into(),
            "another".into(),
            b.capabilities.clone(),
        );
        assert_eq!(b.review.len(), 0);
        assert!(b.decide_intent(&fresh, Decision::AllowOnce).is_none());
    }

    #[test]
    fn stale_detail_fails_closed_and_restart_cannot_reuse_old_decision() {
        let mut b = browser();
        let first = waiting_node("worker", "task");
        load(&mut b, vec![first.clone()]);
        let cmd = b.begin_chat_read().unwrap();
        let mut invalid = background();
        invalid.root_session_id = "wrong".into();
        assert!(b.accept(&cmd, Response::Background(invalid)).is_err());
        let mut invalid = background();
        invalid.version += 1;
        invalid.interaction.as_mut().unwrap().task_version += 1;
        assert!(b.accept(&cmd, Response::Background(invalid)).is_err());
        b.fail_review("expired".into());
        load(&mut b, vec![first]);
        assert!(b.review.error.is_some() && b.begin_chat_read().is_none());
        b.review.invalidate();
        read_detail(&mut b);
        let previous = preview(&mut b);
        let mut replacement = waiting_node("worker", "replacement");
        replacement.continuation_of = "task".into();
        load(&mut b, vec![replacement]);
        assert!(b.review.preview.is_none());
        read_detail(&mut b);
        preview(&mut b);
        assert!(b.decide_intent(&previous, Decision::AllowOnce).is_none());
    }

    #[test]
    fn expired_navigation_does_not_replace_a_later_review() {
        let mut b = browser();
        let first = waiting_node("a", "one");
        let second = waiting_node("b", "two");
        b.review.locate = Some(("session".into(), key(&second)));
        load(&mut b, vec![first.clone()]);
        assert!(b.review.locate.is_none());
        load(&mut b, vec![first.clone(), second]);
        assert_eq!(b.review.key(), Some(&key(&first)));
    }

    #[test]
    fn unrelated_preview_failure_does_not_drop_explicit_choices_in_another_batch() {
        let mut b = browser();
        let first = waiting_node("a", "task");
        let second = waiting_node("b", "two");
        load(&mut b, vec![first.clone(), second.clone()]);
        let mut detail = background();
        let intents = detail
            .interaction
            .as_mut()
            .unwrap()
            .waiting_inputs
            .as_mut()
            .unwrap();
        let mut more = intents[0].clone();
        more.id = "next".into();
        intents.push(more);
        let request = b.begin_chat_read().unwrap();
        b.accept(&request, Response::Background(detail.clone()))
            .unwrap();
        let action = preview(&mut b);
        assert!(b.decide_intent(&action, Decision::RejectOnce).is_none());
        assert!(b.review.select(&key(&second)));
        b.begin_chat_read().unwrap();
        b.fail_review("unavailable".into());
        load(&mut b, vec![first.clone(), second]);
        assert!(b.review.select(&key(&first)));
        let request = b.begin_chat_read().unwrap();
        b.accept(&request, Response::Background(detail)).unwrap();
        let action = preview(&mut b);
        let Some(Action::Approve { decisions, .. }) = b.decide_intent(&action, Decision::AllowOnce)
        else {
            panic!("lost the first decision")
        };
        assert_eq!(decisions.len(), 2);
        assert_eq!(decisions[0].decision, Decision::RejectOnce);
        assert_eq!(decisions[1].decision, Decision::AllowOnce);
    }

    #[test]
    fn shell_preview_keeps_additional_options_and_other_tools_show_all_arguments() {
        for tool in ["execute", "bash", "non_shell"] {
            let mut b = approval_browser();
            b.review
                .detail
                .as_mut()
                .unwrap()
                .interaction
                .as_mut()
                .unwrap()
                .waiting_inputs
                .as_mut()
                .unwrap()[0]
                .tool_name = tool.into();
            let cmd = b.begin_chat_read().unwrap();
            let args = json!({"command":"echo hello", "cwd":"other_folder"});
            b.accept(
                &cmd,
                Response::Permission(json!({
                    "sessionId":"child","toolCallId":"call","toolName":tool,"configVersion":2,
                    "arguments":args
                })),
            )
            .unwrap();
            let p = b.review.preview.unwrap();
            assert_eq!(
                serde_json::from_str::<serde_json::Value>(&p.arguments).unwrap(),
                args
            );
            if tool == "non_shell" {
                assert!(p.command.is_none() && p.options.is_none());
            } else {
                assert_eq!(p.command.as_deref(), Some("echo hello"));
                assert!(p.options.unwrap().contains("other_folder"));
            }
        }
    }

    #[test]
    fn pending_navigation_can_target_nested_approval_without_opening_inspector() {
        let mut b = browser();
        let mut child = waiting_node("nested", "task");
        child.depth = 2;
        child.parent_id = "parent".into();
        b.review.locate = Some(("session".into(), key(&child)));
        load(&mut b, vec![waiting_node("a", "another"), child.clone()]);
        assert_eq!(b.review.key(), Some(&key(&child)));
        assert!(b.review.locate.is_none() && b.selected.is_none());
        read_detail(&mut b);
        let op = preview(&mut b);
        child.status = "cancelled".into();
        child.version += 1;
        load(&mut b, vec![child]);
        assert!(b.decide_intent(&op, Decision::AllowOnce).is_none());
        assert!(b.chat_approval_node().is_none() && b.review.preview.is_none());
    }
}
