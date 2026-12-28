use super::*;

/// The execution that owns the chat input. The management panel may be looking
/// at a completely different run in the same session.
#[derive(Default)]
pub(super) struct ForegroundRecovery {
    waiting: Option<Execution>,
    initial_lookup_complete: bool,
    pub(super) refresh_needed: bool,
    pub(super) attach_requested: bool,
    lookup_error: Option<String>,
    cancel_error: Option<String>,
    next_status_poll: Option<Instant>,
    pub(super) confirming_cleanup: bool,
}

impl ForegroundRecovery {
    pub(super) fn refresh_localized_text(&mut self) {
        for text in [&mut self.lookup_error, &mut self.cancel_error].into_iter().flatten() {
            waku_client::Diagnostic::refresh_cached(text);
        }
    }

    pub(super) fn connected(executions: bool) -> Self {
        Self {
            refresh_needed: executions,
            attach_requested: true,
            initial_lookup_complete: !executions,
            ..Self::default()
        }
    }

    pub(super) fn disconnect(&mut self) {
        self.refresh_needed = false;
        self.initial_lookup_complete = false;
        self.lookup_error = None;
        self.next_status_poll = None;
        self.confirming_cleanup = false;
    }

    fn awaiting_initial_state(&self, has_saved_session: bool) -> bool {
        has_saved_session && !self.initial_lookup_complete && self.lookup_error.is_none()
    }

    pub(super) fn connection_failed(&mut self, message: &str) {
        if self.attach_requested {
            self.refresh_needed = false;
            self.lookup_error = Some(message.chars().take(1024).collect());
        }
    }

    pub(super) fn update(&mut self, session: &str, state: Execution) -> anyhow::Result<()> {
        anyhow::ensure!(
            state.session_id == session
                && bounded(&state.run_id, 256)
                && state.version > 0
                && version(state.version)
                && bounded(&state.status, 64)
                && state.blocked_reason.len() <= 4096,
            crate::i18n::label("deerflow.foreground.invalid_execution")
        );
        if self
            .waiting
            .as_ref()
            .is_none_or(|old| old.run_id != state.run_id || old.version != state.version)
        {
            self.cancel_error = None;
        }
        let transitioning = matches!(state.status.as_str(), "running" | "resuming" | "suspending");
        self.confirming_cleanup &= transitioning;
        self.next_status_poll = transitioning.then(|| Instant::now() + Duration::from_secs(2));
        self.waiting = (transitioning
            || state.status == "waiting_input"
                && (state.resumable || state.waiting_tasks.is_empty()))
            .then_some(state);
        self.initial_lookup_complete = true;
        self.lookup_error = None;
        Ok(())
    }

    pub(super) fn failed(&mut self, action: &Action, code: &str, message: &str) -> bool {
        if matches!(action, Action::ExecutionGet {run_id} if run_id.is_empty()) {
            self.next_status_poll = (code == "execution_cleanup_pending")
                .then(|| Instant::now() + Duration::from_secs(2));
            if code == "no_execution" {
                self.confirming_cleanup = false;
                self.initial_lookup_complete = true;
                self.waiting = None;
                self.lookup_error = None;
            } else {
                self.lookup_error = Some(message.chars().take(1024).collect());
            }
            return true;
        }
        if matches!(
            action,
            Action::ExecutionCancel { .. } | Action::ExecutionResume { .. }
        ) {
            self.refresh_needed = true;
        }
        if matches!(action, Action::ExecutionCancel { .. }) {
            self.cancel_error = Some(message.chars().take(1024).collect());
        }
        false
    }
}

fn is_resume_message(prompt: &str) -> bool {
    let prompt = prompt.trim();
    matches!(prompt, "继续" | "继续执行" | "恢复执行")
        || prompt.eq_ignore_ascii_case("continue")
        || prompt.eq_ignore_ascii_case("resume")
}

impl TaskBrowser {
    pub(super) fn foreground_lookup_due(
        &self,
        selected: bool,
        session_idle: impl FnOnce() -> bool,
    ) -> bool {
        // Cleanup can release its in-memory admission fence after the last
        // committed execution event. Keep the bounded retry for that response.
        let retry_due = (!self.capabilities.status_updates || self.foreground.lookup_error.is_some()
            || self.foreground.confirming_cleanup)
            && self.foreground.next_status_poll.is_some_and(|due| Instant::now() >= due);
        (self.foreground.refresh_needed || retry_due)
            && self.capabilities.executions
            && (selected || self.foreground_queue_wait)
            && session_idle()
    }

    pub(super) fn foreground_blocks_queue(&self) -> bool {
        self.foreground.waiting.is_some()
            || self.foreground.refresh_needed
            || self.foreground.lookup_error.is_some()
            || self.pending.as_ref().is_some_and(
                |c| matches!(&c.action, Action::ExecutionGet { run_id } if run_id.is_empty()),
            )
    }

    pub(in crate::app) fn defer_queue_for_foreground(&mut self) -> bool {
        self.foreground_queue_wait = self.foreground_blocks_queue();
        self.foreground_queue_wait
    }

    fn recovery_action(&self, cancel: bool) -> Option<Action> {
        let state = self.foreground.waiting.as_ref()?;
        if state.status != "waiting_input"
            || self.connection.is_empty()
            || self.foreground.refresh_needed
            || self.foreground.lookup_error.is_some()
            || self.controls_busy()
            || self.transfer.is_some()
            || self.save_selecting
        {
            return None;
        }
        if cancel {
            self.capabilities
                .execution_cancel
                .then(|| Action::ExecutionCancel {
                    run_id: state.run_id.clone(),
                    expected_version: state.version,
                })
        } else {
            (self.capabilities.executions && state.resumable).then(|| Action::ExecutionResume {
                run_id: state.run_id.clone(),
                expected_version: state.version,
            })
        }
    }
}

// Only a validated discovery response may replace the app's own last failure
// notice. An older task, user message or partial model answer is never a target.
pub(super) fn settle_cleanup_notice(chat: &mut AgentSession, execution: &Execution) -> bool {
    use waku_client::Diagnostic;
    if chat.provider != ProviderKind::DeerFlow
        || chat.is_busy()
        || !matches!(&chat.provider_cursor, Some(ProviderResumeCursor::DeerFlow { session_id }) if session_id == &execution.session_id)
    {
        return false;
    }
    let (Some(turn), Some(message)) = (chat.turns.last_mut(), chat.messages.last_mut()) else {
        return false;
    };
    let Some(target) = &turn.pending_cleanup else { return false };
    if turn.status != TurnStatus::Failed || target.run_id != execution.run_id
        || target.version > execution.version || message.turn_id != Some(turn.id)
        || message.role != MessageRole::Assistant || message.streaming
        || Diagnostic::from_legacy(&message.content) != Some(Diagnostic::CleanupPending)
    {
        return false;
    }
    let Some(diagnostic) = Diagnostic::cleanup_outcome(&execution.status) else {
        return false;
    };
    if matches!(diagnostic, Diagnostic::Stopped | Diagnostic::CleanupCompleted) {
        turn.status = if diagnostic == Diagnostic::Stopped {
            TurnStatus::Interrupted
        } else {
            TurnStatus::Completed
        };
        chat.status = SessionStatus::Idle;
    }
    message.content = diagnostic.localized();
    turn.pending_cleanup = None;
    true
}

impl Waku {
    fn run_foreground_action(&mut self, session: Uuid, action: &Action, cx: &mut Context<Self>) {
        let cancel = matches!(action, Action::ExecutionCancel { .. });
        if self
            .selected_session()
            .is_some_and(|s| s.id == session && !s.is_busy())
            && self
                .deerflow_tasks
                .get(&session)
                .and_then(|b| b.recovery_action(cancel))
                .as_ref()
                == Some(action)
        {
            self.request_deerflow_task(session, action.clone(), cx);
        }
    }

    pub(in crate::app) fn render_foreground_recovery(&self, cx: &mut Context<Self>) -> Option<Div> {
        let session = self
            .selected_session()
            .filter(|s| s.provider == ProviderKind::DeerFlow && !s.is_busy())?
            .id;
        let browser = self.deerflow_tasks.get(&session)?;
        let state = browser.foreground.waiting.as_ref();
        if state.is_none() && browser.foreground.lookup_error.is_none() {
            return None;
        }
        let theme = Theme::current(cx);
        let mut card = approvals::approval_card(
            tr!(if browser.foreground.next_status_poll.is_some() {
                "session.foreground_active"
            } else if state.is_some() {
                "session.foreground_waiting"
            } else {
                "session.foreground_status_unavailable"
            }),
            theme,
        );
        let mut buttons = div().flex().flex_wrap().gap(px(8.0));
        if state.is_some_and(|s| s.resumable) {
            card = card.child(task_text(tr!("session.foreground_resume_hint"), theme));
        }
        if let Some(state) = state.filter(|s| !s.blocked_reason.is_empty()) {
            card = card.child(task_text(state.blocked_reason.clone(), theme));
        }
        if let Some(error) = browser
            .foreground
            .lookup_error
            .as_ref()
            .or(browser.foreground.cancel_error.as_ref())
        {
            card = card.child(task_text(error.clone(), theme).text_color(theme.danger));
        }
        if browser.connection.is_empty() || browser.foreground.lookup_error.is_some() {
            buttons = buttons.child(approvals::decision_button(
                self,
                "df-chat-recovery-refresh".into(),
                tr!("session.foreground_refresh"),
                true,
                false,
                cx,
                move |this, _, cx| {
                    if this.state.selected_session != Some(session) {
                        return;
                    }
                    if let Some(browser) = this.deerflow_tasks.get_mut(&session) {
                        browser.foreground.refresh_needed = true;
                    }
                    if this.runtimes.contains_key(&session) {
                        this.maybe_refresh_deerflow_tasks(cx);
                    } else {
                        this.start_idle_runtime(session, cx);
                    }
                },
            ));
        } else if let Some(state) = state.filter(|state| state.status == "waiting_input") {
            for (cancel, available, label) in [
                (false, state.resumable, tr!("session.foreground_resume")),
                (
                    true,
                    browser.capabilities.execution_cancel,
                    tr!("session.foreground_cancel"),
                ),
            ] {
                if available {
                    let action = browser.recovery_action(cancel);
                    buttons = buttons.child(approvals::decision_button(
                        self,
                        format!("df-chat-recovery-{cancel}"),
                        label,
                        !cancel,
                        action.is_none(),
                        cx,
                        move |this, _, cx| {
                            if let Some(action) = &action {
                                this.run_foreground_action(session, action, cx);
                            }
                        },
                    ));
                }
            }
        }
        Some(
            div().px(px(20.0)).pb(px(8.0)).child(
                div()
                    .w_full()
                    .max_w(px(CONTENT_MAX_WIDTH))
                    .mx_auto()
                    .child(card.child(buttons)),
            ),
        )
    }

    pub(in crate::app) fn handle_foreground_recovery_input(
        &mut self,
        prompt: &str,
        cx: &mut Context<Self>,
    ) -> bool {
        let Some(session) = self
            .selected_session()
            .filter(|s| s.provider == ProviderKind::DeerFlow && !s.is_busy())
        else {
            return false;
        };
        let id = session.id;
        let has_saved_session = session.provider_cursor.is_some();
        let failed = session.status == SessionStatus::Failed;
        let browser = self.deerflow_tasks.entry(id).or_default();
        let checking = browser.foreground.next_status_poll.is_some()
            || browser.foreground.awaiting_initial_state(has_saved_session)
            || failed
                && (browser.foreground.refresh_needed
                    || self.idle_runtime_starts.contains(&id)
                    || browser.pending.as_ref().is_some_and(
                        |c| matches!(&c.action, Action::ExecutionGet {run_id} if run_id.is_empty()),
                    ));
        if browser.foreground.waiting.is_none()
            && !checking
            && !(browser.foreground.lookup_error.is_some() && is_resume_message(prompt))
        {
            return false;
        }
        if is_resume_message(prompt)
            && self.composer_attachments.is_empty()
            && let Some(action) = browser.recovery_action(false)
        {
            self.composer.update(cx, |input, cx| input.clear(cx));
            self.discard_current_composer_draft(cx);
            self.run_foreground_action(id, &action, cx);
        } else {
            // Both keyboard and button submissions retain the draft until admitted.
            let notice = tr!(if browser.foreground.lookup_error.is_some() {
                "session.foreground_refresh_draft"
            } else if checking {
                "session.foreground_checking"
            } else {
                "session.foreground_draft"
            });
            if checking {
                if browser.connection.is_empty()
                    && !self.idle_runtime_starts.contains(&id)
                    && !self.runtime_attach_pending.contains(&id)
                    && !self.runtimes.contains_key(&id)
                {
                    browser.foreground.attach_requested = false;
                }
                self.maybe_refresh_deerflow_tasks(cx);
            }
            self.show_toast(notice);
            cx.notify();
        }
        true
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::app::deerflow_tasks::tests::browser;

    fn state(run: &str, version: u64) -> Execution {
        Execution {
            session_id: "session".into(),
            run_id: run.into(),
            status: "waiting_input".into(),
            version,
            resumable: true,
            blocked_reason: String::new(),
            waiting_tasks: vec![],
        }
    }

    #[test]
    fn cleanup_discovery_only_updates_the_matching_failed_turn() {
        use waku_client::Diagnostic;
        let mut chat = AgentSession::new(Uuid::new_v4(), ProviderKind::DeerFlow);
        chat.provider_cursor = Some(ProviderResumeCursor::DeerFlow { session_id: "session".into() });
        chat.begin_turn("test");
        chat.push_message(MessageRole::Assistant, "partial response");
        let notice = chat.push_message(MessageRole::Assistant, Diagnostic::CleanupPending.render("en"));
        chat.turns.last_mut().unwrap().pending_cleanup = Some(Box::new(
            waku_protocol::deerflow_tasks::ExecutionReference {
                run_id: "run".into(), version: 8, status: "suspending".into(), resumable: false,
            },
        ));
        chat.finish_active_turn(TurnStatus::Failed);
        chat.status = SessionStatus::Failed;
        let mut chat: AgentSession = serde_json::from_slice(&serde_json::to_vec(&chat).unwrap()).unwrap();
        let mut reply = state("run", 9);
        reply.status = "failed".into();
        reply.blocked_reason = "internal path, never display".into();
        for (session_id, run, version, status) in [
            ("other", "run", 9, "failed"), ("session", "other", 9, "failed"),
            ("session", "run", 7, "failed"), ("session", "run", 8, "suspending"),
        ] {
            let mut stale = state(run, version);
            stale.session_id = session_id.into();
            stale.status = status.into();
            assert!(!settle_cleanup_notice(&mut chat, &stale));
        }
        let mut later = chat.clone();
        later.begin_turn("new prompt");
        assert!(!settle_cleanup_notice(&mut later, &reply));
        let mut edited = chat.clone();
        edited.messages.last_mut().unwrap().content = "provider reply".into();
        assert!(!settle_cleanup_notice(&mut edited, &reply));
        for (status, expected) in [
            ("failed", Diagnostic::CleanupFailed), ("cancelled", Diagnostic::Stopped),
            ("completed", Diagnostic::CleanupCompleted), ("waiting_input", Diagnostic::WaitingInput),
            ("needs_reconciliation", Diagnostic::UnsafeEnd),
        ] {
            let mut current = chat.clone();
            reply.status = status.into();
            assert!(settle_cleanup_notice(&mut current, &reply));
            assert_eq!(current.messages.len(), 3);
            assert_eq!(current.messages[1].content, "partial response");
            assert_eq!(current.messages[2].id, notice);
            assert_eq!(current.messages[2].content, expected.localized());
            assert!(!settle_cleanup_notice(&mut current, &reply));
        }
    }

    #[test]
    fn provisional_cleanup_polls_until_terminal_even_with_notifications() {
        let mut b = browser();
        b.capabilities.status_updates = true;
        b.foreground.confirming_cleanup = true;
        let mut reply = state("run", 9);
        reply.status = "suspending".into();
        b.foreground.update("session", reply.clone()).unwrap();
        b.foreground.next_status_poll = Some(Instant::now());
        assert!(b.foreground_lookup_due(true, || true));
        reply.status = "failed".into();
        b.foreground.update("session", reply).unwrap();
        assert!(!b.foreground_lookup_due(true, || true));
        assert!(!b.defer_queue_for_foreground());
    }

    #[test]
    fn foreground_recovery_uses_active_run_without_panel_selection() {
        let mut b = browser();
        b.capabilities.execution_cancel = true;
        let command = b
            .begin(Action::ExecutionGet {
                run_id: String::new(),
            })
            .unwrap();
        b.accept(&command, Response::Execution(state("active", 7)))
            .unwrap();
        assert_eq!(
            b.recovery_action(false),
            Some(Action::ExecutionResume {
                run_id: "active".into(),
                expected_version: 7
            })
        );
        assert_eq!(
            b.recovery_action(true),
            Some(Action::ExecutionCancel {
                run_id: "active".into(),
                expected_version: 7
            })
        );
        b.foreground.refresh_needed = true;
        assert!(b.recovery_action(false).is_none());
        assert!(b.recovery_action(true).is_none());
        b.foreground.refresh_needed = false;
        let command = b.begin(b.recovery_action(true).unwrap()).unwrap();
        let mut cancelled = state("active", 8);
        cancelled.status = "cancelled".into();
        b.accept(&command, Response::Execution(cancelled)).unwrap();
        assert!(b.foreground.waiting.is_none());
    }

    #[test]
    fn foreground_recovery_rejects_wrong_session_and_automatic_waits() {
        let mut b = browser();
        let mut waiting = state("run", 4);
        assert!(b.foreground.update("other", waiting.clone()).is_err());
        waiting.resumable = false;
        waiting.waiting_tasks.push("background-worker".into());
        b.foreground.update("session", waiting).unwrap();
        assert!(b.foreground.waiting.is_none());
        assert!(!b.foreground.failed(
            &Action::ExecutionResume {
                run_id: "run".into(),
                expected_version: 4,
            },
            "conflict",
            "changed"
        ));
        assert!(b.foreground.refresh_needed);
        let lookup = Action::ExecutionGet {
            run_id: String::new(),
        };
        b.foreground.update("session", state("run", 5)).unwrap();
        assert!(
            b.foreground
                .failed(&lookup, "invalid_response", "malformed data")
        );
        assert!(b.foreground.waiting.is_some());
        assert!(b.foreground.lookup_error.is_some());
        assert!(b.recovery_action(false).is_none());
        assert!(b.foreground.failed(&lookup, "no_execution", "not found"));
        assert!(b.foreground.waiting.is_none());
    }

    #[test]
    fn foreground_recovery_holds_drafts_and_polls_while_run_is_transitioning() {
        let mut b = browser();
        b.capabilities.execution_cancel = true;
        for status in ["suspending", "resuming", "running"] {
            let mut active = state("run", 8);
            active.status = status.into();
            b.foreground.update("session", active).unwrap();
            assert!(b.defer_queue_for_foreground());
            assert!(b.recovery_action(false).is_none() && b.recovery_action(true).is_none());
            assert!(!b.foreground_lookup_due(true, || true));
            b.foreground.next_status_poll = Some(Instant::now());
            assert!(b.foreground_lookup_due(true, || true));
        }
        let mut terminal = state("run", 9);
        terminal.status = "failed".into();
        b.foreground.update("session", terminal).unwrap();
        assert!(!b.defer_queue_for_foreground());
        assert!(!b.foreground_lookup_due(true, || true));
    }

    #[test]
    fn foreground_recovery_preserves_first_input_until_reattachment_is_checked() {
        let mut recovery = ForegroundRecovery::default();
        assert!(!recovery.awaiting_initial_state(false));
        assert!(recovery.awaiting_initial_state(true));
        recovery = ForegroundRecovery::connected(true);
        assert!(recovery.awaiting_initial_state(true));
        let lookup = Action::ExecutionGet {
            run_id: String::new(),
        };
        assert!(recovery.failed(&lookup, "no_execution", "not found"));
        assert!(!recovery.awaiting_initial_state(true));
        recovery.disconnect();
        assert!(recovery.awaiting_initial_state(true));
        recovery.update("session", state("run", 2)).unwrap();
        assert!(recovery.waiting.is_some());
        assert!(!recovery.awaiting_initial_state(true));
        assert!(!ForegroundRecovery::connected(false).awaiting_initial_state(true));
    }

    #[test]
    fn notified_execution_waits_for_a_change_but_retries_pending_cleanup() {
        let mut b = browser();
        b.capabilities.status_updates = true;
        let mut active = state("run", 8);
        active.status = "resuming".into();
        b.foreground.update("session", active).unwrap();
        b.foreground.next_status_poll = Some(Instant::now());
        assert!(!b.foreground_lookup_due(true, || true));
        assert!(b.defer_queue_for_foreground());
        b.apply_status_change("connection", "session", 1, false, true, false);
        assert!(b.foreground_lookup_due(true, || true));
        b.foreground.refresh_needed = false;
        let lookup = Action::ExecutionGet { run_id: String::new() };
        b.foreground.failed(&lookup, "execution_cleanup_pending", "cleanup pending");
        b.foreground.next_status_poll = Some(Instant::now());
        assert!(b.foreground_lookup_due(true, || true));
    }

    #[test]
    fn foreground_recovery_only_exact_continue_requests() {
        for message in [" 继续 ", "继续执行", "恢复执行", "CONTINUE", "Resume"] {
            assert!(is_resume_message(message));
        }
        for message in [
            "",
            "继续解释一下",
            "continue with something else",
            "同意",
            "取消",
        ] {
            assert!(!is_resume_message(message));
        }
    }

    #[test]
    fn native_detached_work_does_not_block_foreground_queue() {
        use super::super::tests::{load, node};
        let mut b = browser();
        let mut child = node("native", "root/run", "background", 1);
        load(&mut b, vec![child.clone()]);
        assert_eq!(b.live_chat_tasks, 1);
        assert!(b.external_updates.is_empty());
        // A real foreground lookup still gates the queue until the root ends.
        let lookup = Action::ExecutionGet { run_id: String::new() };
        let command = b.begin(lookup.clone()).unwrap();
        assert!(b.defer_queue_for_foreground());
        let mut done = state("run", 2);
        done.status = "completed".into();
        done.resumable = false;
        b.accept(&command, Response::Execution(done)).unwrap();
        assert!(!b.defer_queue_for_foreground());
        assert!(b.has_live_detached(), "exit protection remains active");

        // A child waiting for approval belongs in task details, not the
        // foreground recovery controls of an unrelated question.
        child.version += 1;
        child.status = "waiting_input".into();
        child.waiting = Some(waku_protocol::deerflow_tasks::Waiting {
            kind: "permission".into(),
            intent_count: 1,
            task_ids: vec![],
            resumable: false,
        });
        load(&mut b, vec![child.clone()]);
        assert!(approvals::needs_approval(&b.chat_nodes[&key(&child)].node));
        assert!(!b.defer_queue_for_foreground());
        let command = b.begin(lookup).unwrap();
        b.accept(&command, Response::Execution(state("later", 1))).unwrap();
        assert!(b.defer_queue_for_foreground());
    }

    #[test]
    fn foreground_recovery_keeps_queued_input_until_discovery_completes() {
        let mut b = browser();
        b.foreground.refresh_needed = true;
        assert!(!b.foreground_lookup_due(false, || true));
        assert!(b.defer_queue_for_foreground());
        assert!(
            b.foreground_lookup_due(false, || true),
            "a queued background tab must check the run without waiting for selection"
        );
        assert!(!b.foreground_lookup_due(false, || false));
        b.foreground.refresh_needed = false;
        let lookup = Action::ExecutionGet {
            run_id: String::new(),
        };
        let command = b.begin(lookup.clone()).unwrap();
        assert!(b.defer_queue_for_foreground());
        b.accept(&command, Response::Execution(state("run", 7)))
            .unwrap();
        assert!(b.defer_queue_for_foreground());
        assert!(
            b.foreground
                .failed(&lookup, "disconnected", "connection lost")
        );
        assert!(b.defer_queue_for_foreground());
        assert!(b.foreground.failed(&lookup, "no_execution", "not found"));
        assert!(!b.defer_queue_for_foreground());
    }
}
