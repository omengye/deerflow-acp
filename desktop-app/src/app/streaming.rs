use super::*;

#[path = "acp_messages.rs"]
mod acp_messages;

impl Waku {
    pub(super) fn finish_streaming_assistant(&mut self, session_id: Uuid) {
        if let Some(session) = self.state.session_mut(session_id) {
            for message in &mut session.messages {
                if message.role == MessageRole::Assistant && message.streaming {
                    message.streaming = false;
                }
            }
        }
    }

    pub(super) fn append_text_delta(
        &mut self,
        session_id: Uuid,
        runtime: &mut SessionRuntime,
        delta: String,
    ) {
        let previous_phase = runtime.stream_phase;
        if previous_phase == Some(StreamPhase::Reasoning) {
            self.complete_reasoning_activity(session_id);
        }
        let continuing = previous_phase == Some(StreamPhase::Text);
        append_text_delta_to_session(&mut self.state.sessions, session_id, continuing, delta);
        self.state.mark_session_dirty(session_id);
        runtime.stream_phase = Some(StreamPhase::Text);
    }

    fn complete_reasoning_activity(&mut self, session_id: Uuid) {
        let Some(session) = self.state.session_mut(session_id) else {
            return;
        };
        let reasoning = session
            .transcript_blocks
            .iter_mut()
            .rev()
            .flat_map(|block| block.activities.iter_mut().rev())
            .find(|activity| activity.reasoning.is_some() && !activity.complete);
        if let Some(reasoning) = reasoning {
            reasoning.complete = true;
            session.updated_at = unix_time();
        }
    }

    pub(super) fn append_reasoning_delta(
        &mut self,
        session_id: Uuid,
        runtime: &mut SessionRuntime,
        delta: String,
    ) {
        let previous_phase = runtime.stream_phase;
        let continuing = previous_phase == Some(StreamPhase::Reasoning);
        if !continuing && delta.trim().is_empty() {
            return;
        }
        let now = unix_time_millis();
        if !continuing {
            self.finish_streaming_assistant(session_id);
        }
        if let Some(session) = self.state.session_mut(session_id) {
            if continuing
                && let Some(reasoning) = session
                    .transcript_blocks
                    .last_mut()
                    .and_then(|block| block.activities.last_mut())
                    .and_then(|activity| activity.reasoning.as_mut())
            {
                reasoning.content.push_str(&delta);
                reasoning.finished_at_ms = now;
            } else {
                push_transcript_activity(
                    session,
                    ActivityItem::from_reasoning(
                        ReasoningBlock {
                            content: delta,
                            started_at_ms: now,
                            finished_at_ms: now,
                        },
                        false,
                    ),
                    matches!(
                        previous_phase,
                        Some(StreamPhase::Reasoning | StreamPhase::Activity)
                    ),
                );
            }
            session.updated_at = unix_time();
        }
        runtime.stream_phase = Some(StreamPhase::Reasoning);
    }

    pub(super) fn update_activity(
        &mut self,
        session_id: Uuid,
        runtime: &mut SessionRuntime,
        mut item: ActivityItem,
    ) {
        if let Some(session) = self
            .state
            .sessions
            .iter()
            .find(|s| s.id == session_id && s.provider == ProviderKind::DeerFlow)
        {
            let browser = self.deerflow_tasks.entry(session_id).or_default();
            browser.sync_runtime(session);
            browser.runtime_view.observe(&item);
        }
        let previous_phase = runtime.stream_phase;
        if previous_phase == Some(StreamPhase::Text) {
            self.finish_streaming_assistant(session_id);
        }
        if previous_phase == Some(StreamPhase::Reasoning) {
            self.complete_reasoning_activity(session_id);
        }

        let continuing_work = matches!(
            previous_phase,
            Some(StreamPhase::Reasoning | StreamPhase::Activity)
        );
        if let Some(session) = self.state.session_mut(session_id) {
            let turn_id = session.active_turn_id();
            let provider = session.provider;
            let scoped_to_turn = item.kind == ActivityKind::Plan
                || (provider == ProviderKind::DeerFlow
                    && (item.external_acp.is_some() || deerflow_tasks::is_background_dispatch(&item)));
            for block in session.transcript_blocks.iter_mut().rev() {
                let same_turn = block.turn_id == turn_id;
                if !same_turn && scoped_to_turn {
                    continue;
                }
                let matching = block.activities.iter_mut().rev().find(|activity| {
                    activity_patch_matches(activity, &item, provider, same_turn)
                });
                if let Some(activity) = matching {
                    let recognized_external_call = activity.external_acp.is_none()
                        && item.external_acp.is_some();
                    if provider == ProviderKind::DeerFlow
                        && !merge_external_acp_update(activity, &mut item)
                    {
                        return;
                    }
                    if recognized_external_call {
                        self.transcript_row_kinds_fingerprint.set(None);
                    }
                    let has_arguments = item.arguments.is_some();
                    let replaces_changes = !item.file_changes.is_empty();
                    let activity_id = activity.id;
                    activity.kind = item.kind;
                    activity.title = item.title;
                    if item.tool_name.is_some() {
                        activity.tool_name = item.tool_name;
                    }
                    if item.mcp_server.is_some() {
                        activity.mcp_server = item.mcp_server;
                    }
                    activity.complete = item.complete;
                    activity.failed = item.failed;
                    if item.detail.is_some() {
                        activity.detail = item.detail;
                    }
                    if item.arguments.is_some() {
                        activity.arguments = item.arguments;
                    }
                    if item.output.is_some() {
                        activity.output = item.output;
                    }
                    if !item.image_urls.is_empty() {
                        activity.image_urls = item.image_urls;
                    }
                    if !item.file_changes.is_empty() {
                        activity.file_changes = item.file_changes;
                    }
                    if item.display_target.is_some()
                        && (activity.display_target.is_none() || has_arguments)
                    {
                        activity.display_target = item.display_target;
                    }
                    if item.display_description.is_some()
                        && (activity.display_description.is_none() || has_arguments)
                    {
                        activity.display_description = item.display_description;
                    }
                    if item.reasoning.is_some() {
                        activity.reasoning = item.reasoning;
                    }
                    session.updated_at = unix_time();
                    runtime.stream_phase = Some(StreamPhase::Activity);
                    if replaces_changes {
                        // The rows this activity's diff was built from are gone;
                        // an expanded card rebuilds from the new ones.
                        self.activity_diffs.borrow_mut().remove(&activity_id);
                    }
                    return;
                }
            }

            push_transcript_activity(session, item, continuing_work);
            session.updated_at = unix_time();
        }
        runtime.stream_phase = Some(StreamPhase::Activity);
    }

    pub(super) fn complete_turn_blocks(&mut self, session_id: Uuid) {
        if let Some(session) = self.state.session_mut(session_id) {
            for block in &mut session.transcript_blocks {
                for activity in &mut block.activities {
                    activity.complete = true;
                }
            }
        }
    }

    pub(super) fn turn_has_assistant_message(&self, session_id: Uuid) -> bool {
        self.state
            .sessions
            .iter()
            .find(|session| session.id == session_id)
            .is_some_and(|session| {
                let Some(turn_id) = session.active_turn_id() else {
                    return false;
                };
                session.messages.iter().any(|message| {
                    message.role == MessageRole::Assistant && message.turn_id == Some(turn_id)
                })
            })
    }

    /// Whether the running turn was prompted — a provider-started wake has no
    /// user message of its own.
    pub(super) fn active_turn_has_user_message(&self, session_id: Uuid) -> bool {
        self.state
            .sessions
            .iter()
            .find(|session| session.id == session_id)
            .and_then(|session| {
                let turn_id = session.active_turn_id()?;
                Some(session.messages.iter().any(|message| {
                    message.turn_id == Some(turn_id) && message.role == MessageRole::User
                }))
            })
            .unwrap_or(false)
    }

    pub(super) fn accepts_turn_output(&mut self, session_id: Uuid) -> bool {
        // The turn begins at submission accept, before its prompt has reached
        // any provider. While preparation is still running, a reused runtime
        // could only be draining leftovers of a settled turn — output landing
        // in the new turn then would attribute stale text to it.
        if self.submission_preparations.contains(&session_id) {
            return false;
        }
        self.state
            .session_mut(session_id)
            .is_some_and(session_accepts_turn_output)
    }

    /// Returns whether the runtime should remain attached after this event.
    ///
    /// `allow_queue_drain` is false when the caller is flushing buffered
    /// events for a turn the user just stopped: a settling event must not
    /// start queued follow-ups then, because the user asked to stop, not to
    /// continue.
    pub(super) fn handle_driver_event(
        &mut self,
        session_id: Uuid,
        runtime: &mut SessionRuntime,
        event: DriverEvent,
        allow_queue_drain: bool,
        cx: &mut Context<Self>,
    ) -> bool {
        runtime.last_active_at = Instant::now();
        if matches!(
            &event,
            DriverEvent::TurnStarted
                | DriverEvent::TurnFinished { .. }
                | DriverEvent::TurnCancelled
                | DriverEvent::TurnParked
                | DriverEvent::ProcessExited
                | DriverEvent::Error(_)
                | DriverEvent::LocalSessionAttachmentFailed(_)
        ) {
            runtime.model_retry = None;
        }
        match event {
            DriverEvent::ModelRetry(retry) => {
                runtime.model_retry =
                    (retry.attempt > 0 && self.accepts_turn_output(session_id)).then_some(retry);
                cx.notify();
            }
            DriverEvent::RuntimeEventCursorAdvanced(cursor) => {
                if let Some(session) = self.state.session_mut(session_id) {
                    session.runtime_event_cursor = Some(cursor);
                }
            }
            DriverEvent::Connected { provider_cursor } => {
                runtime.last_driver_error = None;
                runtime.last_background_refresh_at = Instant::now();
                runtime.driver.refresh_background_work();
                if let Some(session) = self.state.session_mut(session_id) {
                    session.provider_cursor = provider_cursor;
                    if session.status == SessionStatus::Connecting {
                        session.status = SessionStatus::Working;
                    }
                }
                if self.state.selected_session == Some(session_id)
                    && self
                        .selected_session()
                        .is_some_and(|session| session.provider == ProviderKind::DeerFlow)
                {
                    self.search_plugins_request("search-status", serde_json::json!({}), cx);
                }
            }
            DriverEvent::ToolApprovalChanged(mode) => {
                self.record_deerflow_approval(session_id, mode);
                self.send_pending_deerflow_approval(session_id, runtime.driver.clone(), cx);
            }
            DriverEvent::DeerFlowModelsChanged {
                models,
                model,
                reasoning_effort,
                thinking_mode,
            } => {
                runtime.deerflow_options_pending = false;
                if let Some(probe) = self
                    .probes
                    .iter_mut()
                    .find(|probe| probe.provider == ProviderKind::DeerFlow)
                {
                    probe.models = models;
                }
                if let Some(session) = self.state.session_mut(session_id) {
                    session.model = model;
                    session.reasoning_effort = reasoning_effort;
                    session.thinking_mode = thinking_mode;
                }
                if self.state.selected_session == Some(session_id) {
                    self.remember_selected_model_traits();
                    self.state.last_reasoning_effort = self
                        .state
                        .session_mut(session_id)
                        .and_then(|session| session.reasoning_effort.clone());
                }
                if allow_queue_drain {
                    self.pending_queue_drains.push(session_id);
                }
                self.state.mark_session_dirty(session_id);
            }
            DriverEvent::AgentPresetSelected(agent_preset) => {
                if let Some(session) = self.state.session_mut(session_id) {
                    session.agent_preset = agent_preset;
                }
            }
            DriverEvent::AutoTitleUpdated(title) => {
                if let Some(session) = self.state.session_mut(session_id) {
                    session.set_auto_title(title);
                }
            }
            DriverEvent::AvailableCommands(names) => {
                if let Some(session) = self
                    .state
                    .session_mut(session_id)
                    .filter(|session| session.available_commands != names)
                {
                    session.available_commands = names;
                    // The drain has no `Context`; the frame loop rebuilds the
                    // drawn index when it sees this.
                    self.composer_sources_stale = true;
                }
            }
            DriverEvent::PromptSubmitted {
                message,
                turn_id,
                message_id,
            } => {
                if runtime.pending_local_prompt.is_some_and(|(turn, message, _)| (turn, message) == (turn_id, message_id)) {
                    runtime.pending_local_prompt = None;
                }
                // A prompt reached this runtime: another client's submission,
                // or the echo of this one. The session decides whether that
                // is news; a mirrored turn is marked for the next save so the
                // projection this client persists carries the prompt whose
                // reply it is about to stream.
                if let Some(session) = self.state.session_mut(session_id)
                    && session.adopt_submitted_prompt(&message, turn_id, message_id)
                {
                    self.state.mark_session_dirty(session_id);
                }
            }
            DriverEvent::TurnStarted => {
                if runtime.cancel_drain.is_pending() {
                    return true;
                }
                runtime.last_driver_error = None;
                if let Some(session) = self.state.session_mut(session_id) {
                    if session.active_turn_id().is_some() {
                        // Covers submissions and the optimistic pursuit turn
                        // a `/goal` began: the provider's start confirms it.
                        session.mark_active_turn_provider_started();
                        session.status = SessionStatus::Working;
                    } else if session.provider.is_available() {
                        // Explicit DeerFlow recovery can start a turn without a user prompt.
                        session.begin_provider_turn();
                        session.mark_active_turn_provider_started();
                        session.status = SessionStatus::Working;
                        self.state.mark_session_dirty(session_id);
                    }
                }
            }
            DriverEvent::TurnParked => {
                // The reply ended while detached work the provider will wake
                // the session for is still running. The turn stays open for
                // that wake; only its streaming state settles, and the session
                // shows the wait instead of a finish. A prompted turn announces
                // the wait once; a wake that parks again stays quiet.
                if self
                    .state
                    .sessions
                    .iter()
                    .find(|session| session.id == session_id)
                    .and_then(AgentSession::active_turn_id)
                    .is_none()
                {
                    return true;
                }
                self.settle_foreground_work(session_id, BackgroundWorkStatus::Completed);
                let previous_kinds = self.snapshot_selected_transcript_rows(session_id);
                let announce = cx.active_window().is_none()
                    && !runtime.park_announced
                    && self.active_turn_has_user_message(session_id);
                let task_notification = announce
                    .then(|| {
                        self.state
                            .sessions
                            .iter()
                            .find(|session| session.id == session_id)
                            .map(|session| {
                                if session.display_title() == AgentSession::DEFAULT_TITLE {
                                    tr!("session.new_task")
                                } else {
                                    session.display_title().to_owned()
                                }
                            })
                    })
                    .flatten();
                self.finish_streaming_assistant(session_id);
                self.complete_turn_blocks(session_id);
                runtime.stream_phase = None;
                runtime.park_announced = true;
                if let Some(session) = self.state.session_mut(session_id) {
                    session.status = SessionStatus::Background;
                    session.updated_at = unix_time();
                }
                if let Some(previous_kinds) = previous_kinds.as_deref() {
                    self.splice_active_transcript_rows_after_visibility_change(previous_kinds);
                }
                if let Some(title) = task_notification {
                    crate::platform::show_task_notification(
                        &task_notification_tag(session_id),
                        &title,
                        &tr!("session.turn_waiting_background"),
                        cx,
                    );
                }
            }
            DriverEvent::TextDelta(delta) => {
                if self.accepts_turn_output(session_id) {
                    self.append_text_delta(session_id, runtime, delta);
                }
            }
            DriverEvent::AcpMessage(patch) => {
                self.apply_acp_message(session_id, runtime, patch);
            }
            DriverEvent::ReasoningDelta(delta) => {
                if self.accepts_turn_output(session_id) {
                    self.append_reasoning_delta(session_id, runtime, delta);
                }
            }
            DriverEvent::Activity {
                id,
                kind,
                title,
                detail,
                complete,
            } => {
                if self.accepts_turn_output(session_id) {
                    let refresh_branch = should_refresh_branch_after_activity(kind, complete)
                        && self.state.selected_session == Some(session_id);
                    let item = ActivityItem::new(id, kind, title, detail, complete);
                    self.observe_foreground_command_activity(session_id, &item);
                    self.update_activity(session_id, runtime, item);
                    if refresh_branch {
                        self.refresh_selected_branch_snapshot(cx);
                    }
                }
            }
            DriverEvent::RichActivity(item) => {
                if self.accepts_turn_output(session_id) {
                    if item.kind == ActivityKind::Search
                        && self.state.selected_session == Some(session_id)
                    {
                        self.search_plugins_request("search-status", serde_json::json!({}), cx);
                    }
                    let refresh_branch =
                        should_refresh_branch_after_activity(item.kind, item.complete)
                            && self.state.selected_session == Some(session_id);
                    self.observe_foreground_command_activity(session_id, &item);
                    self.update_activity(session_id, runtime, item);
                    if refresh_branch {
                        self.refresh_selected_branch_snapshot(cx);
                    }
                }
            }
            DriverEvent::BackgroundWork(event) => {
                // Background work is session state, not turn output. It must
                // survive a settled or rewound turn and therefore bypasses
                // `accepts_turn_output` deliberately.
                self.handle_background_work_event(session_id, event);
            }
            DriverEvent::DeerFlowTasks(event) => self.handle_deerflow_task_event(session_id, event, cx),
            DriverEvent::PermissionResolved { request_id } => {
                let known = runtime.pending_permission.iter().chain(&runtime.permission_queue)
                    .any(|p| p.request_id == request_id);
                if runtime.pending_local_permission.as_ref().is_some_and(|sent| sent.request_id == request_id) {
                    runtime.pending_local_permission = None;
                }
                runtime
                    .permission_queue
                    .retain(|p| p.request_id != request_id);
                if runtime
                    .pending_permission
                    .as_ref()
                    .is_some_and(|p| p.request_id == request_id)
                {
                    runtime.pending_permission = runtime.permission_queue.pop_front();
                    self.credential_submissions.remove(&session_id);
                    if let Some(session) = self.state.session_mut(session_id) {
                        session.status = if runtime.pending_permission.is_some() {
                            SessionStatus::Waiting
                        } else {
                            SessionStatus::Working
                        };
                    }
                }
                if known {
                    self.bot_permission_changed(session_id, runtime.pending_permission.is_none(), cx);
                }
            }
            DriverEvent::Permission {
                request_id,
                external_acp_parent_id,
                title,
                detail,
                options,
            } => {
                if self.accepts_turn_output(session_id) {
                    let incoming = PendingPermission {
                        request_id,
                        external_acp_parent_id,
                        title,
                        detail,
                        options,
                    };
                    if runtime.pending_permission.is_none() {
                        runtime.pending_local_permission = None;
                        runtime.pending_permission = Some(incoming);
                    } else if !runtime
                        .pending_permission
                        .as_ref()
                        .is_some_and(|p| p.request_id == incoming.request_id)
                        && !runtime
                            .permission_queue
                            .iter()
                            .any(|p| p.request_id == incoming.request_id)
                    {
                        runtime.permission_queue.push_back(incoming);
                    }
                    if let Some(session) = self.state.session_mut(session_id) {
                        session.status = SessionStatus::Waiting;
                    }
                    self.bot_permission_changed(session_id, false, cx);
                }
            }
            DriverEvent::UserInputRequested {
                request_id,
                questions,
            } => {
                if !self.daemon.is_remote()
                    && runtime.pending_user_input.as_ref().is_some_and(|p| p.request_id == request_id)
                {
                    return true;
                }
                if self.accepts_turn_output(session_id) && !questions.is_empty() {
                    runtime.pending_user_input = Some(PendingUserInput::new(request_id, questions));
                    if self.state.selected_session == Some(session_id) {
                        self.user_input_answer
                            .update(cx, |input, cx| input.clear(cx));
                    }
                    if let Some(session) = self.state.session_mut(session_id) {
                        session.status = SessionStatus::Waiting;
                    }
                }
            }
            DriverEvent::LocalUserInputResult { request_id, result } => {
                use waku_protocol::model::LocalUserInputResult;
                if let Some(pending) = runtime.pending_user_input.as_mut().filter(|p| p.request_id == request_id) {
                    match result {
                        LocalUserInputResult::Delivered | LocalUserInputResult::NotPending => {
                            runtime.pending_user_input = None;
                            if result == LocalUserInputResult::Delivered
                                && let Some(session) = self.state.session_mut(session_id)
                                && session.status == SessionStatus::Waiting
                            {
                                session.status = SessionStatus::Working;
                            }
                            if self.state.selected_session == Some(session_id) {
                                self.user_input_answer.update(cx, |input, cx| input.clear(cx));
                            }
                        }
                        LocalUserInputResult::Unknown => pending.delivery = AnswerDelivery::Unknown,
                        LocalUserInputResult::NotSent => pending.delivery = AnswerDelivery::Editing,
                    }
                }
            }
            DriverEvent::ComputerUseUpdated(state) => {
                if self.accepts_turn_output(session_id) {
                    Self::upsert_computer_use_preview(session_id, runtime, state, cx);
                }
            }
            DriverEvent::SteeringCapability { run_id, .. } => {
                runtime.steering_run_id = run_id;
                cx.notify();
            }
            DriverEvent::ConversationCapability { supported } => {
                if let Some(session) = self.state.session_mut(session_id) {
                    session.conversation_capability = Some(supported);
                }
                cx.notify();
            }
            DriverEvent::SteeringUpdated(update) => {
                let exists = self
                    .state
                    .sessions
                    .iter()
                    .find(|session| session.id == session_id)
                    .is_some_and(|session| {
                        session
                            .messages
                            .iter()
                            .any(|message| message.id.to_string() == update.request_id)
                    });
                let reply_already_present = update.reply.as_ref().is_some_and(|reply| {
                    self.state
                        .sessions
                        .iter()
                        .find(|session| session.id == session_id)
                        .is_some_and(|session| {
                            session.messages.iter().any(|message| message.id == reply.id)
                        })
                });
                if !exists {
                    if let Some(index) = runtime
                        .pending_steers
                        .iter()
                        .position(|submission| submission.prompt == update.message)
                    {
                        runtime.pending_steers.remove(index);
                    }
                }
                let mut mark_dirty = false;
                let mut should_enqueue = false;
                if let Some(session) = self.state.session_mut(session_id) {
                    session.apply_steering_update(&update);
                    if update.status == "answered"
                        && let Some(reply) = &update.reply
                    {
                        let badge = match reply.kind.as_str() {
                            "side_reply" => Some(tr!("bot.side_reply_badge")),
                            "queued_ack" => Some(tr!("bot.queued_ack_badge")),
                            _ => None,
                        };
                        if let Some(badge) = badge
                            && let Some(answer) =
                                session.messages.iter_mut().find(|m| m.id == reply.id)
                        {
                            answer.display_content = Some(format!("{badge}\n\n{}", reply.text));
                            mark_dirty = true;
                        }
                        if !reply_already_present
                            && update.queue_followup
                            && !update.message.trim().is_empty()
                            && session.is_busy()
                            && !session
                                .queued_messages
                                .iter()
                                .any(|queued| queued.content.trim() == update.message.trim())
                        {
                            should_enqueue = true;
                        }
                    }
                }
                if mark_dirty {
                    self.state.mark_session_dirty(session_id);
                }
                if should_enqueue {
                    self.enqueue_follow_up_submission(
                        session_id,
                        ComposerSubmission::plain(update.message.clone()),
                        cx,
                    );
                }
            }
            DriverEvent::SteerAccepted { message } => {
                let submission = runtime
                    .pending_steers
                    .iter()
                    .position(|submission| submission.prompt == message)
                    .and_then(|index| runtime.pending_steers.remove(index))
                    // Providers normally echo the exact transport text, but a
                    // normalized echo still acknowledges the oldest pending
                    // steer. Preserve its attachment presentation metadata.
                    .or_else(|| runtime.pending_steers.pop_front())
                    .unwrap_or_else(|| ComposerSubmission::plain(message.clone()));
                // The provider folded the message into the live turn. Append
                // it to the same turn so the transcript mirrors the provider
                // conversation (no new turn boundary).
                if let Some(session) = self.state.session_mut(session_id) {
                    session.push_user_message_with_presentation(
                        message,
                        submission.display_content,
                        submission.attachments,
                    );
                    session.updated_at = unix_time();
                }
            }
            DriverEvent::SteerRejected { message, reason } => {
                let submission = runtime
                    .pending_steers
                    .iter()
                    .position(|submission| submission.prompt == message)
                    .and_then(|index| runtime.pending_steers.remove(index))
                    .or_else(|| runtime.pending_steers.pop_front())
                    .unwrap_or_else(|| ComposerSubmission::plain(message));
                let (busy, settled_cleanly) = self
                    .state
                    .sessions
                    .iter()
                    .find(|session| session.id == session_id)
                    .map(|session| {
                        let settled_cleanly = session
                            .turns
                            .last()
                            .is_some_and(|turn| turn.status == TurnStatus::Completed);
                        (session.is_busy(), settled_cleanly)
                    })
                    .unwrap_or((false, false));
                if busy {
                    self.enqueue_follow_up_submission(session_id, submission, cx);
                    if self.state.selected_session == Some(session_id) {
                        self.show_toast(tr!(
                            "session.steer_rejected",
                            error = compact_driver_error(&reason)
                        ));
                    }
                } else if settled_cleanly {
                    // The turn settled before the steer arrived; run the
                    // message as a fresh turn instead of losing it. Submission
                    // is deferred through the queue-drain pass because this
                    // session's runtime is detached from the map while its
                    // events are handled — an inline submit would spawn a
                    // second driver process only to have it clobbered when the
                    // drain re-inserts the detached runtime.
                    if let Some(session) = self.state.session_mut(session_id) {
                        session
                            .queued_messages
                            .insert(0, submission.into_queued_message());
                    }
                    if allow_queue_drain {
                        self.pending_queue_drains.push(session_id);
                    }
                } else {
                    // The user stopped the turn (or the provider died) before
                    // the steer landed. Keep the message visible and
                    // user-controlled instead of auto-running it.
                    self.enqueue_follow_up_submission(session_id, submission, cx);
                }
            }
            DriverEvent::UsageUpdated {
                context_tokens,
                context_window,
                compaction_threshold,
                output_reserve,
                estimate_scale,
                breakdown,
            } => {
                // Meta about the conversation, not turn output: it applies
                // even while a rewound or cancelled turn's tail drains.
                if let Some(session) = self.state.session_mut(session_id) {
                    let usage = session.context_usage.get_or_insert(ContextUsage::default());
                    if let Some(tokens) = context_tokens {
                        usage.tokens = tokens;
                    }
                    if let Some(window) = context_window {
                        usage.window = Some(window);
                    }
                    if let Some(threshold) = compaction_threshold {
                        usage.compaction_threshold = Some(threshold);
                    }
                    if let Some(reserve) = output_reserve {
                        usage.output_reserve = Some(reserve);
                    }
                    if let Some(scale) = estimate_scale {
                        usage.estimate_scale = Some(scale);
                    }
                    if let Some(detail) = breakdown {
                        usage.breakdown = Some(detail);
                    }
                    self.state.mark_session_dirty(session_id);
                }
            }
            finished @ (DriverEvent::TurnFinished { .. } | DriverEvent::TurnCancelled) => {
                runtime.pending_local_permission = None;
                let local_stop_requested = runtime.local_cancel_generation.take().is_some();
                let (success, summary, cancelled) = match finished {
                    DriverEvent::TurnFinished { success, summary } => (success, summary, false),
                    _ => (true, None, true),
                };
                self.credential_submissions.remove(&session_id);
                if cancelled || local_stop_requested {
                    self.pending_queue_drains.retain(|id| *id != session_id);
                    self.queues_waiting_for_connection.remove(&session_id);
                }
                if runtime.cancel_drain.finish() && allow_queue_drain {
                    self.pending_queue_drains.push(session_id);
                }
                self.settle_foreground_work(
                    session_id,
                    if cancelled {
                        BackgroundWorkStatus::Stopped
                    } else if success {
                        BackgroundWorkStatus::Completed
                    } else {
                        BackgroundWorkStatus::Failed
                    },
                );
                let previous_kinds = self.snapshot_selected_transcript_rows(session_id);
                let driver_error = runtime.last_driver_error.take();
                let Some(chat) = self.state.sessions.iter().find(|s| s.id == session_id)
                    .filter(|s| s.active_turn_id().is_some()) else {
                    return true;
                };
                let defer_notification = success && !cancelled
                    && self.deerflow_tasks.get_mut(&session_id)
                        .is_some_and(|browser| browser.defer_completion_notification(chat));
                let task_notification = (cx.active_window().is_none() && !defer_notification).then(|| {
                    self.state
                        .sessions
                        .iter()
                        .find(|session| session.id == session_id)
                        .map(|session| {
                            let title = if session.display_title() == AgentSession::DEFAULT_TITLE {
                                tr!("session.new_task")
                            } else {
                                session.display_title().to_owned()
                            };
                            let body = if success && !cancelled {
                                tr!("session.turn_completed")
                            } else {
                                tr!("session.stopped")
                            };
                            (title, body)
                        })
                });
                self.finish_streaming_assistant(session_id);
                self.complete_turn_blocks(session_id);
                runtime.stream_phase = None;
                runtime.park_announced = false;
                if let Some(session) = self.state.session_mut(session_id) {
                    session.status = if success {
                        SessionStatus::Idle
                    } else {
                        SessionStatus::Failed
                    };
                    if cancelled {
                        if !session.messages.iter().any(|message| {
                            message.role == MessageRole::Assistant && message.turn_id == session.active_turn_id()
                        }) {
                            session.push_message(MessageRole::Assistant, tr!("session.stopped"));
                        }
                    } else {
                        persist_turn_finish_message(session, &mut runtime.failure_notice, success, summary, driver_error);
                    }
                }
                self.finish_active_turn_for(
                    session_id,
                    if cancelled {
                        TurnStatus::Interrupted
                    } else if success {
                        TurnStatus::Completed
                    } else {
                        TurnStatus::Failed
                    },
                );
                self.refresh_settled_bot_turn(session_id, cx);
                runtime.pending_permission = None;
                runtime.permission_queue.clear();
                runtime.pending_user_input = None;
                runtime.pending_computer_approval = None;
                runtime.driver.cancel_computer_use();
                // The agent may have edited files or switched branches, so the
                // cached view of the workspace is no longer trustworthy. This
                // handler has no `Context`, so the drain loop acts on the flag.
                if self.state.selected_session == Some(session_id) {
                    self.workspace_queries_stale = true;
                }
                runtime.computer_use_previews.clear();
                runtime.driver.refresh_background_work();
                self.capture_latest_turn_checkpoint_for(session_id);
                if allow_queue_drain && success && !cancelled && !local_stop_requested {
                    // Start the next queued follow-up once the runtime has
                    // been re-inserted so the same process is reused.
                    self.pending_queue_drains.push(session_id);
                }
                if let Some(previous_kinds) = previous_kinds.as_deref() {
                    self.splice_active_transcript_rows_after_visibility_change(previous_kinds);
                }
                if let Some(Some((title, body))) = task_notification {
                    crate::platform::show_task_notification(
                        &task_notification_tag(session_id),
                        &title,
                        &body,
                        cx,
                    );
                }
            }
            failure @ (DriverEvent::Error(_) | DriverEvent::Diagnostic(_)) => {
                let error = match failure {
                    DriverEvent::Diagnostic(diagnostic) => compact_message(&diagnostic.localized()),
                    DriverEvent::Error(error) => compact_driver_error(&error),
                    _ => unreachable!(),
                };
                self.fail_deerflow_budget_connection(session_id, error.clone());
                runtime.last_driver_error = Some(error.clone());
                if self.state.selected_session == Some(session_id) {
                    if self.selected_session().is_some_and(|s| self.bot.hidden(s))
                        && error.to_ascii_lowercase().contains("attached to another connection")
                    {
                        self.show_toast(tr!("bot.today_other_client"));
                    } else {
                        self.show_toast(error.clone());
                    }
                }
                // An optimistic pursuit turn has no submission to fail with.
                // Unwind it so the error cannot strand a spinner; if the
                // pursuit does start later, its own start report recreates
                // the turn.
                let has_active_turn = self
                    .state
                    .sessions
                    .iter()
                    .find(|session| session.id == session_id)
                    .and_then(AgentSession::active_turn_id)
                    .is_some();
                if let Some(session) = self.state.session_mut(session_id)
                    && has_active_turn
                {
                    if session.status != SessionStatus::Working {
                        session.status = SessionStatus::Failed;
                        persist_turn_failure(session, &mut runtime.failure_notice, error);
                    }
                }
            }
            DriverEvent::LocalSessionAttachmentFailed(error) => {
                let message = tr!("deerflow.session.reconnect_failed", error = compact_driver_error(&error));
                if self.state.selected_session == Some(session_id) {
                    self.show_toast(message);
                }
                // Drop this adapter. An explicit session attach can query the
                // running daemon again without resubmitting a provider command.
                return false;
            }
            DriverEvent::ProcessExited => {
                self.credential_submissions.remove(&session_id);
                if let Some(session) = self.state.session_mut(session_id) {
                    session.conversation_capability = None;
                }
                self.disconnect_deerflow_tasks(session_id);
                self.pending_deerflow_approvals.remove(&session_id);
                self.deerflow_approval_states.remove(&session_id);
                self.mark_background_work_lost(session_id);
                let previous_kinds = self.snapshot_selected_transcript_rows(session_id);
                self.finish_streaming_assistant(session_id);
                self.complete_turn_blocks(session_id);
                runtime.stream_phase = None;
                runtime.pending_permission = None;
                runtime.permission_queue.clear();
                runtime.pending_user_input = None;
                runtime.pending_computer_approval = None;
                runtime.driver.cancel_computer_use();
                runtime.computer_use_previews.clear();
                let failure_message = runtime
                    .last_driver_error
                    .take()
                    .unwrap_or_else(|| tr!("session.agent_exited_during_turn"));
                let should_finish_turn = if let Some(session) = self.state.session_mut(session_id)
                    && (session.status.is_busy() || session.active_turn_id().is_some())
                {
                    session.status = SessionStatus::Failed;
                    session.updated_at = unix_time();
                    persist_turn_failure(session, &mut runtime.failure_notice, failure_message);
                    true
                } else {
                    false
                };
                let finished_turn = should_finish_turn
                    && self
                        .finish_active_turn_for(session_id, TurnStatus::Failed)
                        .is_some();
                if finished_turn {
                    self.capture_latest_turn_checkpoint_for(session_id);
                }
                if let Some(previous_kinds) = previous_kinds.as_deref() {
                    self.splice_active_transcript_rows_after_visibility_change(previous_kinds);
                }
                return false;
            }
        }
        true
    }

    fn upsert_computer_use_preview(
        session_id: Uuid,
        runtime: &mut SessionRuntime,
        state: ComputerUseState,
        cx: &mut Context<Self>,
    ) {
        if !state.visible {
            return;
        }
        let Some(window_id) = state.target.as_ref().map(|target| target.window_id) else {
            return;
        };
        let mut preview = if let Some(index) =
            runtime.computer_use_previews.iter().position(|preview| {
                preview
                    .target
                    .as_ref()
                    .is_some_and(|target| target.window_id == window_id)
            }) {
            if !runtime.computer_use_previews[index].visible {
                return;
            }
            runtime.computer_use_previews.remove(index)
        } else {
            ComputerUsePreview {
                target: None,
                phase: state.phase,
                visible: state.visible,
                frames: Default::default(),
                decode_task: None,
            }
        };
        preview.target = state.target;
        preview.phase = state.phase;
        preview.visible = state.visible;
        if let Some(image_url) = state.image_url {
            let generation = preview.frames.begin();
            // Dropping the prior task also prevents a dismissed/recreated
            // window or replaced runtime from receiving its stale completion.
            preview.decode_task = None;
            let renderer = cx.svg_renderer();
            let current_source = preview.frames.current.as_ref().map(|frame| frame.source_id);
            let decode = cx.background_executor().spawn(async move {
                crate::computer_use::decode_preview_image_url(&image_url, renderer, current_source)
                    .ok()
                    .flatten()
            });
            preview.decode_task = Some(cx.spawn(async move |this, cx| {
                let image = decode.await;
                let _ = this.update(cx, |this, cx| {
                    let Some(preview) = this.runtimes.get_mut(&session_id).and_then(|runtime| {
                        runtime.computer_use_previews.iter_mut().find(|preview| {
                            preview
                                .target
                                .as_ref()
                                .is_some_and(|target| target.window_id == window_id)
                        })
                    }) else {
                        return;
                    };
                    let image = image.map(|(source_id, image)| {
                        crate::computer_use::PreviewImage::new(source_id, image, cx)
                    });
                    if preview.frames.complete(generation, image) {
                        cx.notify();
                    }
                });
            }));
        }
        runtime.computer_use_previews.push(preview);
    }
}

/// Foreground output is stronger evidence of a started provider turn than a
/// replayed lifecycle cursor. Repair both pieces of transient state here so a
/// runtime attachment that missed `TurnStarted` cannot leave Cmd-Enter
/// permanently falling back to the follow-up queue while output is visible.
pub(super) fn session_accepts_turn_output(session: &mut AgentSession) -> bool {
    if session.active_turn_id().is_none() || !session.status.is_busy() {
        return false;
    }
    session.mark_active_turn_provider_started();
    if session.status == SessionStatus::Connecting {
        session.status = SessionStatus::Working;
    }
    true
}

/// A completed edit or shell command is the earliest provider-neutral point at
/// which its filesystem effects are stable enough to re-read. The actual Git
/// work remains behind the branch cache's background fetch.
pub(super) fn should_refresh_branch_after_activity(
    kind: crate::model::ActivityKind,
    complete: bool,
) -> bool {
    complete
        && matches!(
            kind,
            crate::model::ActivityKind::Command | crate::model::ActivityKind::FileChange
        )
}

fn activity_patch_matches(
    activity: &ActivityItem,
    patch: &ActivityItem,
    provider: ProviderKind,
    same_turn: bool,
) -> bool {
    // Providers can reuse call IDs. A later turn, even an untyped update,
    // must not overwrite the original dispatch and its persisted task ID.
    if !same_turn && provider == ProviderKind::DeerFlow
        && (activity.external_acp.is_some() || deerflow_tasks::is_background_dispatch(activity))
    {
        return false;
    }
    match &patch.source_id {
        Some(id) => activity.source_id.as_ref() == Some(id),
        None => activity.title == patch.title && !activity.complete,
    }
}

/// Keep the original result and raw output when a late progress event is replayed.
fn merge_external_acp_update(activity: &mut ActivityItem, update: &mut ActivityItem) -> bool {
    if let Some(previous) = &activity.external_acp {
        if previous.outcome.is_some() {
            return false;
        }
        if let Some(incoming) = &mut update.external_acp {
            incoming.started_at = previous.started_at.or(incoming.started_at);
            if incoming.latest_activity.is_none() {
                incoming.latest_activity.clone_from(&previous.latest_activity);
            }
        }
    }
    if update.external_acp.is_some() {
        // A terminal notification can have no body. Its previous progress text
        // belongs to the child activity, not to the completed invocation.
        if update.complete && update.output.is_none() {
            activity.output = None;
        }
        activity.external_acp = update.external_acp.take();
    }
    true
}

#[cfg(test)]
mod external_acp_stream_tests {
    use super::*;
    use crate::model::{ExternalAcpActivity, ExternalAcpOutcome};

    #[test]
    fn a_reused_tool_call_id_cannot_replace_a_previous_dispatch_receipt() {
        let dispatch = ActivityItem::new(
            Some("call".into()), ActivityKind::Tool, "background_agent", None, true,
        ).with_output(Some(r#"{"id":"first"}"#.into()));
        for title in ["background_agent", "task_status", "Tool"] {
            let patch = ActivityItem::new(
                Some("call".into()), ActivityKind::Tool, title, None, false,
            );
            assert!(!activity_patch_matches(&dispatch, &patch, ProviderKind::DeerFlow, false));
            assert!(activity_patch_matches(&dispatch, &patch, ProviderKind::DeerFlow, true));
        }
    }

    #[test]
    fn terminal_receipt_keeps_first_observation_and_survives_late_progress() {
        let mut call = ActivityItem::new(
            Some("call".into()), ActivityKind::Tool, "invoke_acp_agent", None, false,
        );
        call.external_acp = Some(ExternalAcpActivity {
            agent: "agy".into(),
            started_at: Some(100),
            latest_activity: Some("Web".into()),
            outcome: None,
        });
        call.output = Some("Reading".into());
        let mut receipt = call.clone();
        let state = receipt.external_acp.as_mut().unwrap();
        state.started_at = Some(110);
        state.latest_activity = None;
        state.outcome = Some(ExternalAcpOutcome::ReportedFailure);
        receipt.complete = true;
        receipt.output = None;

        let mut late_progress = call.clone();
        assert!(activity_patch_matches(
            &call, &receipt, ProviderKind::DeerFlow, true
        ));
        assert!(!activity_patch_matches(
            &call, &receipt, ProviderKind::DeerFlow, false
        ));
        assert!(merge_external_acp_update(&mut call, &mut receipt));
        assert!(!merge_external_acp_update(&mut call, &mut late_progress));
        assert!(call.output.is_none());
        let state = call.external_acp.unwrap();
        assert_eq!(state.started_at, Some(100));
        assert_eq!(state.latest_activity.as_deref(), Some("Web"));
        assert!(matches!(
            state.outcome, Some(ExternalAcpOutcome::ReportedFailure)
        ));
    }
}

pub(super) fn push_transcript_activity(
    session: &mut AgentSession,
    item: ActivityItem,
    continuing_work: bool,
) {
    let after_message = session.messages.len();
    let turn_id = session.active_turn_id();
    if continuing_work
        && let Some(block) = session.transcript_blocks.last_mut()
        && block.after_message == after_message
        && block.turn_id == turn_id
    {
        block.activities.push(item);
    } else {
        session.transcript_blocks.push(TranscriptBlock {
            after_message,
            turn_id,
            activities: vec![item],
        });
    }
}

pub(super) fn stream_delta_kind(event: &DriverEvent) -> Option<StreamDeltaKind> {
    match event {
        DriverEvent::TextDelta(_) => Some(StreamDeltaKind::Text),
        DriverEvent::ReasoningDelta(_) => Some(StreamDeltaKind::Reasoning),
        DriverEvent::AcpMessage(_) => Some(StreamDeltaKind::Acp),
        _ => None,
    }
}

pub(super) fn stream_delta_text(event: &DriverEvent, kind: StreamDeltaKind) -> Option<&str> {
    match (kind, event) {
        (StreamDeltaKind::Text, DriverEvent::TextDelta(text))
        | (StreamDeltaKind::Reasoning, DriverEvent::ReasoningDelta(text)) => Some(text),
        (StreamDeltaKind::Acp, DriverEvent::AcpMessage(patch)) => Some(&patch.text),
        _ => None,
    }
}

pub(super) fn compact_driver_error(error: &str) -> String {
    // Historical errors may contain obsolete instructions for the removed
    // result-review form. Keep their uncertainty without directing users there.
    if error.contains("needs_reconciliation")
        || error.contains("reconciliation_required")
        || error.contains("ReceiptReconciliationRequired")
        || error.contains("Uncertain tool effects require review")
    {
        return crate::i18n::label("deerflow.session.interrupted").to_owned();
    }
    compact_message(&waku_client::Diagnostic::localize_legacy(error))
}

fn compact_message(error: &str) -> String {
    const MAX_LINES: usize = 6;
    const MAX_CHARS: usize = 800;

    let lines = error.lines().collect::<Vec<_>>();
    let mut compact = lines
        .iter()
        .take(MAX_LINES)
        .copied()
        .collect::<Vec<_>>()
        .join("\n");
    if lines.len() > MAX_LINES {
        compact.push_str("\n…");
    }
    if compact.chars().count() > MAX_CHARS {
        compact = compact.chars().take(MAX_CHARS - 1).collect();
        compact.push('…');
    }
    compact
}

pub(super) fn turn_finish_summary(
    success: bool,
    summary: Option<String>,
    driver_error: Option<String>,
) -> Option<String> {
    if success {
        return summary;
    }
    summary.map(|text| waku_client::Diagnostic::localize_legacy(&text).into_owned())
        .or(driver_error)
}

pub(super) struct TurnFailureNotice {
    turn_id: Uuid,
    message_id: Uuid,
}

pub(super) fn persist_turn_failure(
    session: &mut AgentSession,
    notice: &mut Option<TurnFailureNotice>,
    error: String,
) {
    let Some(turn_id) = session.active_turn_id() else {
        return;
    };
    // Error, TurnFinished and ProcessExited can describe the same failure.
    // Update only our notice, never replace the provider's partial answer.
    if let Some(previous) = notice.as_ref().filter(|notice| notice.turn_id == turn_id)
        && let Some(message) = session
            .messages
            .iter_mut()
            .rev()
            .find(|message| message.id == previous.message_id)
    {
        message.content = error;
        return;
    }
    *notice = Some(TurnFailureNotice {
        turn_id,
        message_id: session.push_message(MessageRole::Assistant, error),
    });
}

pub(super) fn persist_turn_finish_message(
    session: &mut AgentSession,
    notice: &mut Option<TurnFailureNotice>,
    success: bool,
    summary: Option<String>,
    driver_error: Option<String>,
) {
    let Some(turn_id) = session.active_turn_id() else {
        return;
    };
    let has_response = session
        .messages
        .iter()
        .any(|message| message.role == MessageRole::Assistant && message.turn_id == Some(turn_id));
    if success {
        if !has_response {
            session.push_message(
                MessageRole::Assistant,
                summary.unwrap_or_else(|| tr!("session.turn_completed")),
            );
        }
        return;
    }
    let error = turn_finish_summary(false, summary, driver_error).unwrap_or_else(|| {
        if has_response {
            tr!("session.failed_after_partial_response")
        } else {
            tr!("session.stopped_before_response")
        }
    });
    persist_turn_failure(session, notice, error);
}

/// Coalesce every adjacent delta of one kind while retaining provider order.
/// Runtime cursors are acknowledgements rather than visible boundaries, so the
/// newest cursor follows the combined delta. The full text enters layout in
/// this pass; Markdown's paint-only veil provides the progressive dissolve.
pub(super) fn pop_stream_batch(
    events: &mut VecDeque<DriverEvent>,
    kind: StreamDeltaKind,
) -> Option<DriverEvent> {
    let mut chunk = String::new();
    let mut latest_cursor = None;
    let mut acp: Option<crate::model::AcpMessage> = None;
    loop {
        match events.front() {
            Some(DriverEvent::RuntimeEventCursorAdvanced(_)) => {
                latest_cursor = events.pop_front();
            }
            Some(event) if stream_delta_text(event, kind).is_some() => {
                if let Some(part) = &acp
                    && let DriverEvent::AcpMessage(next) = event
                    && (part.message_id != next.message_id || part.reasoning != next.reasoning)
                {
                    break;
                }
                let event = events.pop_front()?;
                match (kind, event) {
                    (StreamDeltaKind::Acp, DriverEvent::AcpMessage(next)) => {
                        if let Some(part) = &mut acp {
                            if next.replace {
                                part.text = next.text;
                                part.replace = true;
                            } else {
                                part.text.push_str(&next.text);
                            }
                        } else {
                            acp = Some(next);
                        }
                    }
                    (StreamDeltaKind::Text, DriverEvent::TextDelta(text))
                    | (StreamDeltaKind::Reasoning, DriverEvent::ReasoningDelta(text)) => {
                        chunk.push_str(&text);
                    }
                    _ => unreachable!("the stream kind was checked before removing the event"),
                }
            }
            _ => break,
        }
    }
    if let Some(cursor) = latest_cursor {
        events.push_front(cursor);
    }
    match kind {
        StreamDeltaKind::Acp => acp.map(DriverEvent::AcpMessage),
        StreamDeltaKind::Text => Some(DriverEvent::TextDelta(chunk)),
        StreamDeltaKind::Reasoning => Some(DriverEvent::ReasoningDelta(chunk)),
    }
}

pub(super) fn append_text_delta_to_session(
    sessions: &mut [AgentSession],
    session_id: Uuid,
    continuing: bool,
    delta: String,
) {
    let Some(session) = sessions.iter_mut().find(|session| session.id == session_id) else {
        return;
    };
    if !continuing {
        for message in &mut session.messages {
            if message.role == MessageRole::Assistant && message.streaming {
                message.streaming = false;
            }
        }
    }
    let existing = continuing.then(|| {
        session
            .messages
            .iter_mut()
            .rev()
            .find(|message| message.role == MessageRole::Assistant && message.streaming)
    });
    if let Some(Some(message)) = existing {
        message.content.push_str(&delta);
    } else {
        let mut message = session
            .active_turn_id()
            .map(|turn_id| Message::new_for_turn(MessageRole::Assistant, delta.clone(), turn_id))
            .unwrap_or_else(|| Message::new(MessageRole::Assistant, delta));
        message.streaming = true;
        session.messages.push(message);
    }
    session.updated_at = unix_time();
}
