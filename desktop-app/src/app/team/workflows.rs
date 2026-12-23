use super::client::{Collaboration, ThreadInfo, Turn};
use super::*;

#[derive(Default)]
struct Draft {
    approval: Option<RuntimeMode>,
    body: String,
    scroll: Option<ListOffset>,
}

pub(in super::super) struct Workflows {
    pub(super) approval: Option<RuntimeMode>,
    pub threads: Vec<ThreadInfo>,
    pub timeline: Vec<Turn>,
    pub rows: ListState,
    pub restore: Option<ListOffset>,
    pub coordination_detail: Option<(String, usize)>,
    pub fresh: bool,
    pub picker: Vec<String>,
    pub cursor: usize,
    pub detail: Option<String>,
    pub dialog: Option<(ThreadInfo, bool)>,
    pub title: Entity<TextInput>,
    pub reply_input: Entity<TextInput>,
    pub pending_reply: Option<PendingUserInput>,
    reply_drafts: HashMap<String, String>,
    drafts: HashMap<(String, String), Draft>,
    last: HashMap<String, String>,
    submission: Option<(String, String)>,
}

impl Workflows {
    pub fn new(window: &mut Window, cx: &mut App) -> Self {
        Self {
            approval: None,
            threads: Vec::new(),
            timeline: Vec::new(),
            coordination_detail: None,
            fresh: false,
            rows: ListState::new(0, ListAlignment::Top, px(500.)),
            restore: None,
            picker: Vec::new(),
            cursor: 0,
            detail: None,
            dialog: None,
            title: cx.new(|cx| {
                TextInput::new(window, cx)
                    .tab_stop(0)
                    .localized_placeholder("deerflow.team.task_hint")
            }),
            reply_input: cx.new(|cx| {
                TextInput::new(window, cx).localized_placeholder("deerflow.team.reply_hint")
            }),
            pending_reply: None,
            reply_drafts: HashMap::new(),
            drafts: HashMap::new(),
            last: HashMap::new(),
            submission: None,
        }
    }

    pub(super) fn sync_reply(&mut self, cx: &mut App) {
        let question = self
            .timeline
            .last()
            .and_then(|turn| turn.question().map(|text| (&turn.id, text)));
        if self.pending_reply.as_ref().map(|p| &p.request_id) == question.map(|(id, _)| id) {
            return;
        }
        self.pending_reply = question.map(|(id, text)| {
            PendingUserInput::new(
                id.clone(),
                vec![UserInputQuestion {
                    id: id.clone(),
                    header: crate::i18n::label("deerflow.team.more").into(),
                    question: text.to_owned(),
                    options: Vec::new(),
                    multi_select: false,
                }],
            )
        });
        let draft = question
            .and_then(|(id, _)| self.reply_drafts.remove(id))
            .unwrap_or_default();
        self.reply_input
            .update(cx, |i, cx| i.set_content(draft, cx));
    }
}

impl TeamWorkbench {
    /// Implicit follow-ups reuse the entire previous roster, including any
    /// participant who did not produce a visible step. Never switch it silently.
    pub(super) fn needs_reselection(&self) -> bool {
        let (Some(detail), Some(last)) = (&self.team_detail, self.work.timeline.last()) else {
            return false;
        };
        let missing = |id: &str| !detail.members.iter().any(|m| !m.removed && m.id == id);
        last.member_ids.is_empty() || last.member_ids.iter().any(|id| missing(id))
    }

    pub(super) fn participants(&self, cx: &App) -> Result<Vec<String>, String> {
        let ids = planner::participants(
            self.composer_input.read(cx).content(),
            &self.active_members(),
        )?;
        match &self.setup.audience {
            turn::Audience::One(id) => {
                if !self.active_members().iter().any(|m| &m.id == id)
                    || ids.iter().any(|other| other != id)
                {
                    return Err(crate::i18n::label("deerflow.team.direct_conflict").into());
                }
                return Ok(vec![id.clone()]);
            }
            turn::Audience::All if ids.is_empty() => {
                return Ok(self.active_members().iter().map(|m| m.id.clone()).collect());
            }
            _ => {}
        }
        if ids.is_empty() && self.needs_reselection() {
            return Err(crate::i18n::label("deerflow.team.choose_again").to_owned());
        }
        if ids.is_empty()
            && let Some(last) = self.work.timeline.last()
        {
            return Ok(last.member_ids.clone());
        }
        Ok(ids)
    }

    pub(super) fn missing_slots(&self, ids: &[String]) -> Vec<&'static str> {
        if self.setup.free || ids.len() < 2 {
            return vec![];
        }
        let policy = self
            .selected_team()
            .map_or("free", |t| t.completion_policy.as_str());
        let active = self.active_members();
        super::presets::required(policy)
            .unwrap_or_default()
            .iter()
            .copied()
            .filter(|slot| {
                !active
                    .iter()
                    .any(|m| ids.contains(&m.id) && m.slot == *slot)
            })
            .collect()
    }

    pub(super) fn running(&self) -> bool {
        self.work.timeline.last().is_some_and(|turn| {
            matches!(
                turn.status.as_str(),
                "running"
                    | "queued"
                    | "paused"
                    | "cancelling"
                    | "waiting_input"
                    | "blocked"
                    | "waiting_approval"
            )
        })
    }

    fn save_draft(&mut self, cx: &mut App) {
        if let Some(reply) = self.work.pending_reply.take() {
            let answer = self.work.reply_input.read(cx).content();
            if !answer.is_empty() {
                self.work
                    .reply_drafts
                    .insert(reply.request_id, answer.to_owned());
            }
        }
        if let Some(team) = self.selected_team_id.clone() {
            let root = self.selected_task_root.clone().unwrap_or_default();
            self.work.last.insert(team.clone(), root.clone());
            self.work.drafts.insert(
                (team, root),
                Draft {
                    approval: self.work.approval,
                    body: self.composer_input.read(cx).content().to_owned(),
                    scroll: Some(self.work.rows.logical_scroll_top()),
                },
            );
        }
    }

    pub(super) fn select_thread(&mut self, team: String, root: Option<String>, cx: &mut App) {
        self.save_draft(cx);
        let draft = self
            .work
            .drafts
            .remove(&(team.clone(), root.clone().unwrap_or_default()))
            .unwrap_or_default();
        if self.selected_team_id.as_ref() != Some(&team) {
            self.team_detail = None;
            self.confirm = None;
            self.add_member_team_id = None;
            self.team_editor = None;
            self.modal_error = None;
        }
        self.selected_team_id = Some(team);
        self.selected_task_root = root;
        self.work.fresh = self.selected_task_root.is_none();
        self.work.coordination_detail = None;
        self.work.detail = None;
        self.work.submission = None;
        self.setup.clear_run();
        self.work.timeline.clear();
        self.work.picker.clear();
        self.escape_stop.clear();
        self.clear_selection();
        self.markdown_cache.borrow_mut().clear();
        self.task_snapshot = None;
        self.expanded_steps.clear();
        self.work.rows.reset(0);
        self.work.restore = draft.scroll;
        self.work.approval = draft.approval;
        self.composer_input
            .update(cx, |i, cx| i.set_content(draft.body, cx));
    }
}

impl Waku {
    pub(in super::super) fn open_team_thread(
        &mut self,
        team: String,
        root: Option<String>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.team_workbench.busy() {
            return;
        }
        self.set_section_collapsed(sidebar::SidebarSection::Team, false, cx);
        self.team_workbench.select_thread(team, root, cx);
        self.request_sidebar_team_reveal();
        self.open_team_page(window, cx);
    }

    pub(in super::super) fn new_team_thread(
        &mut self,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let team = self.team_workbench.selected_team_id.clone().or_else(|| {
            self.team_workbench
                .work
                .threads
                .first()
                .map(|t| t.team_id.clone())
        });
        if let Some(team) = team {
            self.open_team_thread(team, None, window, cx);
        } else {
            self.team_workbench.work.fresh = true;
            self.open_team_page(window, cx);
        }
    }

    pub(in super::super) fn team_composer_edited(&mut self, cx: &mut Context<Self>) {
        let tw = &mut self.team_workbench;
        let input = tw.composer_input.read(cx);
        tw.work.picker = planner::candidates(input.content(), input.cursor(), &tw.active_members());
        tw.work.cursor = 0;
        cx.notify();
    }

    pub(super) fn team_choose_participants(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        let tw = &mut self.team_workbench;
        tw.work.picker = tw
            .active_members()
            .into_iter()
            .map(|m| m.name.clone())
            .collect();
        tw.work.cursor = 0;
        window.focus(&tw.composer_input.read(cx).focus(), cx);
        cx.notify();
    }

    pub(super) fn insert_team_member(
        &mut self,
        name: &str,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let tw = &mut self.team_workbench;
        let input = tw.composer_input.read(cx);
        let body = input.content();
        let range = planner::at_cursor(body, input.cursor())
            .map(|part| part.range)
            .unwrap_or_else(|| {
                if tw.needs_reselection() {
                    // Keep the draft intact even when the text was selected.
                    input.cursor()..input.cursor()
                } else {
                    input.selected_range()
                }
            });
        let prefix = if body[..range.start]
            .ends_with(|c: char| c.is_ascii_alphanumeric() || "_.%+-@＠".contains(c))
        {
            " "
        } else {
            ""
        };
        let space = if body[range.end..].starts_with(char::is_whitespace) {
            ""
        } else {
            " "
        };
        let value = format!("{prefix}@{name}{space}");
        tw.composer_input
            .update(cx, |i, cx| i.replace_range(range, &value, cx));
        tw.work.picker.clear();
        window.focus(&tw.composer_input.read(cx).focus(), cx);
        cx.notify();
    }

    pub(super) fn team_picker_key(
        &mut self,
        key: &str,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let tw = &mut self.team_workbench;
        let n = tw.work.picker.len();
        if n == 0 || !tw.composer_input.read(cx).focus().is_focused(window) {
            return;
        }
        match key {
            "up" => tw.work.cursor = (tw.work.cursor + n - 1) % n,
            "down" => tw.work.cursor = (tw.work.cursor + 1) % n,
            "escape" => tw.work.picker.clear(),
            "tab" | "enter" => {
                let name = tw.work.picker[tw.work.cursor].clone();
                self.insert_team_member(&name, window, cx);
            }
            _ => return,
        }
        window.prevent_default();
        cx.stop_propagation();
        cx.notify();
    }

    pub(in super::super) fn team_submit_composer(&mut self, cx: &mut Context<Self>) {
        self.submit_team_message(None, cx);
    }

    pub(in super::super) fn team_submit_reply(&mut self, cx: &mut Context<Self>) {
        let Some(reply) = &self.team_workbench.work.pending_reply else {
            return;
        };
        self.submit_team_message(Some(reply.request_id.clone()), cx);
    }

    fn submit_team_message(&mut self, reply_to: Option<String>, cx: &mut Context<Self>) {
        let tw = &mut self.team_workbench;
        let Some(team_id) = tw.selected_team_id.clone() else {
            return;
        };
        let replying = reply_to.is_some();
        let input = if replying {
            &tw.work.reply_input
        } else {
            &tw.composer_input
        };
        let body = input.read(cx).content().trim().to_owned();
        if body.is_empty() || tw.busy() || tw.running() {
            return;
        }
        if tw.profiles.is_empty() {
            tw.error = Some(crate::i18n::label("deerflow.team.setup_first").to_owned());
            cx.notify();
            return;
        }
        if replying && tw.needs_reselection() {
            tw.error = Some(crate::i18n::label("deerflow.team.send_again").to_owned());
            cx.notify();
            return;
        }
        // Answers are literal text. Even an @name must not change the original roster.
        let member_ids = if replying {
            Vec::new()
        } else {
            match tw.participants(cx) {
                Ok(ids) => ids,
                Err(e) => {
                    tw.error = Some(e);
                    cx.notify();
                    return;
                }
            }
        };
        let members = tw.active_members();
        let member_ids = if !replying && member_ids.is_empty() {
            members.iter().map(|m| m.id.clone()).collect()
        } else {
            member_ids
        };
        if !replying && let Err(message) = tw.check_turn(&member_ids) {
            tw.error = Some(message);
            cx.notify();
            return;
        }
        let request = Collaboration {
            approval: if replying {
                String::new()
            } else {
                tw.approval_mode()
                    .deerflow_approval()
                    .unwrap_or("auto")
                    .into()
            },
            expected_team_revision: tw
                .selected_team()
                .map(|t| t.revision)
                .filter(|r| *r > 0 && !replying),
            expected_profiles: tw
                .turn_profiles(&member_ids)
                .into_iter()
                .map(|p| (p.name, p.connection_revision))
                .collect(),
            completion_policy: if replying {
                String::new()
            } else {
                tw.turn_policy(&member_ids).into()
            },
            body: body.clone(),
            member_ids,
            reply_to,
        };
        let root = tw.selected_task_root.clone().unwrap_or_default();
        let fingerprint =
            serde_json::to_string(&(&team_id, &root, &request)).expect("serializable task");
        let request_id = match tw.work.submission.as_ref() {
            Some((old, id)) if old == &fingerprint => id.clone(),
            _ => format!("waku-{}", Uuid::new_v4()),
        };
        tw.work.submission = Some((fingerprint, request_id.clone()));
        tw.escape_stop.clear();
        let Some(generation) = tw.requests.begin_op(false, TeamPendingOp::Submitting) else {
            return;
        };
        if replying {
            if let Some(reply) = &mut tw.work.pending_reply {
                reply.delivery = AnswerDelivery::Sending;
            }
            tw.work.reply_input.update(cx, |i, _| i.set_read_only(true));
        }
        tw.work.picker.clear();
        let paths = tw.paths.clone();
        let supervisor = tw.supervisor.clone();
        tw.error = None;
        tw.notice = None;
        cx.notify();
        cx.spawn(async move |this, cx| {
            let result: anyhow::Result<client::SubmittedPlan> = cx
                .background_executor()
                .spawn(async move {
                    let bin = paths.agent_team_bin.ok_or_else(|| {
                        anyhow::anyhow!(crate::i18n::label("deerflow.team.not_found"))
                    })?;
                    let tokens = load_tokens(&paths.tokens_path).unwrap_or_default();
                    if matches!(
                        supervisor.snapshot().0,
                        ServeState::Stopped | ServeState::Failed(_)
                    ) {
                        supervisor.start(&bin, &paths.config_path, &tokens)?;
                    }
                    let cli = TeamCliClient::new(bin, paths.config_path, tokens);
                    cli.collaborate(&team_id, &root, &request_id, &request)
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let tw = &mut this.team_workbench;
                if !tw.requests.finish(false, generation) {
                    return;
                }
                if replying {
                    tw.work
                        .reply_input
                        .update(cx, |i, _| i.set_read_only(false));
                }
                match result {
                    Ok(res) => {
                        tw.work.submission = None;
                        tw.setup.clear_run();
                        tw.work.fresh = false;
                        tw.work.restore = None;
                        tw.selected_task_root = Some(res.root);
                        tw.work.detail = None;
                        tw.expanded_steps.clear();
                        tw.clear_drawer_selection();
                        if replying {
                            tw.work.pending_reply = None;
                            tw.work.reply_input.update(cx, |i, cx| i.clear(cx));
                        } else if tw.composer_input.read(cx).content().trim() == body {
                            tw.composer_input.update(cx, |i, cx| i.clear(cx));
                        }
                        this.set_section_collapsed(sidebar::SidebarSection::Team, false, cx);
                        this.request_sidebar_team_reveal();
                        this.kick_team_event_stream(cx);
                        this.team_refresh_all_with_op(false, TeamPendingOp::Submitting, cx);
                    }
                    Err(e) => {
                        if let Some(reply) = &mut tw.work.pending_reply {
                            reply.delivery = AnswerDelivery::Editing;
                        }
                        tw.error = Some(tr!("deerflow.team.send_failed", e = e));
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }

    pub(in super::super) fn team_index(&mut self, cx: &mut Context<Self>) {
        let tw = &self.team_workbench;
        let paths = tw.paths.clone();
        let generation = tw.requests.generation;
        cx.spawn(async move |this, cx| {
            let result = cx
                .background_executor()
                .spawn(async move {
                    if !paths.config_path.is_file() {
                        return None;
                    }
                    let cli = TeamCliClient::new(
                        paths.agent_team_bin?,
                        paths.config_path,
                        load_tokens(&paths.tokens_path).unwrap_or_default(),
                    );
                    Some((cli.thread_index().ok()?, cli.list_teams().ok()?))
                })
                .await;
            if let Some((index, teams)) = result {
                let _ = this.update(cx, |this, cx| {
                    let tw = &mut this.team_workbench;
                    if tw.requests.generation == generation
                        && this.workspace_page != WorkspacePage::Team
                    {
                        tw.supervisor.observe_service(index.running);
                        tw.pending_approval_count = index
                            .threads
                            .iter()
                            .filter(|t| t.status == "waiting_input")
                            .count();
                        let active = index.threads.iter().any(|t| {
                            matches!(
                                t.status.as_str(),
                                "running"
                                    | "queued"
                                    | "submitting"
                                    | "waiting_input"
                                    | "cancelling"
                                    | "blocked"
                            )
                        });
                        tw.work.threads = index.threads;
                        tw.teams = teams;
                        tw.discard_stale_team_modals();
                        if active {
                            this.ensure_team_event_stream(cx);
                        } else {
                            this.stop_team_event_stream_if_idle();
                        }
                        cx.notify();
                    }
                });
            }
        })
        .detach();
    }

    pub(super) fn team_select_team(&mut self, team_id: String, cx: &mut Context<Self>) {
        let tw = &mut self.team_workbench;
        if tw.busy() {
            return;
        }
        let root = tw
            .work
            .last
            .get(&team_id)
            .cloned()
            .or_else(|| {
                tw.work
                    .threads
                    .iter()
                    .find(|r| r.team_id == team_id)
                    .map(|r| r.root.clone())
            })
            .filter(|id| !id.is_empty());
        tw.select_thread(team_id, root, cx);
        self.team_refresh_all(false, cx);
    }

    pub(in super::super) fn thread_dialog(
        &mut self,
        thread: ThreadInfo,
        delete: bool,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let tw = &mut self.team_workbench;
        if delete
            && !matches!(
                thread.status.as_str(),
                "completed" | "failed" | "cancelled" | "needs_reply"
            )
        {
            self.show_toast(crate::i18n::label("deerflow.team.cancel_first"));
            cx.notify();
            return;
        }
        tw.work.title.update(cx, |i, cx| {
            i.set_content(thread.title.clone(), cx);
            i.select_all_text(cx);
        });
        tw.work.dialog = Some((thread, delete));
        let title = (!delete).then(|| tw.work.title.read(cx).focus());
        tw.modal_focus.enter(title, window, cx);
        cx.notify();
    }

    pub(in super::super) fn confirm_thread_dialog(&mut self, cx: &mut Context<Self>) {
        let Some((row, delete)) = self.team_workbench.work.dialog.clone() else {
            return;
        };
        let title = self
            .team_workbench
            .work
            .title
            .read(cx)
            .content()
            .trim()
            .to_owned();
        if !delete && (title.is_empty() || title.chars().count() > 80) {
            self.show_toast(crate::i18n::label("deerflow.team.name_length"));
            cx.notify();
            return;
        }
        self.change_team_thread(
            row,
            if delete { "delete" } else { "rename" },
            title,
            String::new(),
            0,
            0,
            cx,
        );
    }

    // Only an explicit button press can restart the local service. The desktop
    // owns its launch policy and refuses a stop while other work is active.
    pub(super) fn reconnect_team_member(
        &mut self,
        profile: &str,
        run: &str,
        index: usize,
        attempt: usize,
        cx: &mut Context<Self>,
    ) {
        let tw = &mut self.team_workbench;
        let Some(generation) = tw.requests.begin(false) else {
            return;
        };
        let daemon = self.daemon.client();
        let root = tw.selected_task_root.clone();
        let config = tw.paths.config_path.clone();
        let profile = profile.to_owned();
        let run = run.to_owned();
        tw.error = None;
        tw.notice = Some(crate::i18n::label("deerflow.team.reconnecting").into());
        cx.notify();
        cx.spawn(async move |this, cx| {
            let result: anyhow::Result<()> = cx
                .background_executor()
                .spawn(async move {
                    let doc = TeamConfigDoc::load(&config)?;
                    let member = doc.profiles.get(&profile).ok_or_else(|| {
                        anyhow::anyhow!(crate::i18n::label("deerflow.team.member_changed"))
                    })?;
                    let configured = config
                        .parent()
                        .ok_or_else(|| {
                            anyhow::anyhow!(crate::i18n::label("deerflow.team.config_path"))
                        })?
                        .join(&member.desktop_root);
                    if member.desktop_root.is_empty()
                        || !member.remote_url.is_empty()
                        || configured.canonicalize()?
                            != waku_protocol::identity::portable_root().canonicalize()?
                    {
                        anyhow::bail!(crate::i18n::label("deerflow.team.other_service"));
                    }
                    let request = |operation: &str| -> anyhow::Result<serde_json::Value> {
                        match daemon.request(
                            Uuid::nil(),
                            Uuid::nil(),
                            waku_client::Command::DeerFlow {
                                operation: operation.to_owned(),
                                input: serde_json::json!({}),
                            },
                        )? {
                            waku_client::ResponsePayload::DeerFlow { data } => Ok(data),
                            _ => anyhow::bail!(crate::i18n::label("deerflow.team.bad_response")),
                        }
                    };
                    let status = request("status")?;
                    if status["applying"] == true {
                        anyhow::bail!(crate::i18n::label("deerflow.team.applying"));
                    }
                    if status["running"] == true {
                        request("stop")?;
                    }
                    let mut status = request("start")?;
                    let deadline = std::time::Instant::now() + Duration::from_secs(45);
                    while status["applying"] == true && std::time::Instant::now() < deadline {
                        std::thread::sleep(Duration::from_millis(300));
                        status = request("status")?;
                    }
                    if let Some(error) =
                        crate::app::deerflow_settings::localized_apply_error(&status)
                            .filter(|e| !e.is_empty())
                    {
                        anyhow::bail!(tr!("deerflow.team.startup_failed", error = error));
                    }
                    if status["running"] != true
                        || status["draining"] == true
                        || status["applying"] == true
                    {
                        anyhow::bail!(crate::i18n::label("deerflow.team.not_ready"));
                    }
                    Ok(())
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let tw = &mut this.team_workbench;
                if !tw.requests.finish(false, generation) {
                    return;
                }
                tw.notice = None;
                match result {
                    Err(err) => tw.error = Some(tr!("deerflow.team.reconnect_failed", err = err)),
                    Ok(()) if tw.selected_task_root == root => {
                        this.control_team_turn("retry", run, index, attempt, cx);
                    }
                    Ok(()) => this.team_refresh_all(false, cx),
                }
                cx.notify();
            });
        })
        .detach();
    }

    pub(super) fn control_team_turn(
        &mut self,
        op: &'static str,
        run: String,
        index: usize,
        attempt: usize,
        cx: &mut Context<Self>,
    ) {
        let tw = &self.team_workbench;
        let thread = tw
            .work
            .threads
            .iter()
            .find(|r| Some(&r.root) == tw.selected_task_root.as_ref())
            .cloned()
            .or_else(|| {
                if op == "stop" {
                    let root = tw.selected_task_root.clone()?;
                    let team_id = tw.selected_team_id.clone()?;
                    Some(ThreadInfo {
                        root,
                        team_id,
                        ..Default::default()
                    })
                } else {
                    None
                }
            });
        if let Some(thread) = thread {
            self.change_team_thread(thread, op, String::new(), run, index, attempt, cx);
        }
    }

    fn change_team_thread(
        &mut self,
        row: ThreadInfo,
        op: &'static str,
        title: String,
        run: String,
        index: usize,
        attempt: usize,
        cx: &mut Context<Self>,
    ) {
        let tw = &mut self.team_workbench;
        let op_kind = if op == "stop" {
            tw.escape_stop.clear();
            TeamPendingOp::Stopping
        } else {
            TeamPendingOp::Other
        };
        let Some(generation) = tw.requests.begin_op(false, op_kind) else {
            return;
        };
        let paths = tw.paths.clone();
        let expected = row.clone();
        cx.notify();
        cx.spawn(async move |this, cx| {
            let result: anyhow::Result<()> = cx
                .background_executor()
                .spawn(async move {
                    let cli = TeamCliClient::new(
                        paths.agent_team_bin.ok_or_else(|| {
                            anyhow::anyhow!(crate::i18n::label("deerflow.team.not_found"))
                        })?,
                        paths.config_path,
                        load_tokens(&paths.tokens_path).unwrap_or_default(),
                    );
                    cli.change_thread(&expected, op, &title, &run, index, attempt)
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let tw = &mut this.team_workbench;
                if !tw.requests.finish(false, generation) {
                    return;
                }
                if let Err(e) = result {
                    tw.work.dialog = None;
                    tw.error = Some(e.to_string());
                    this.show_toast(tr!("deerflow.team.task_failed", e = e));
                    cx.notify();
                    return;
                }
                tw.work.dialog = None;
                if op == "delete" {
                    let focus = if this.workspace_page == WorkspacePage::Team {
                        tw.composer_input.read(cx).focus()
                    } else {
                        this.composer.read(cx).focus()
                    };
                    tw.modal_focus.return_to(focus);
                    let pos = tw
                        .work
                        .threads
                        .iter()
                        .position(|r| r.root == row.root)
                        .unwrap_or(0);
                    tw.work.threads.retain(|r| r.root != row.root);
                    if tw.selected_task_root.as_ref() == Some(&row.root) {
                        let at = pos.min(tw.work.threads.len());
                        let next = tw.work.threads[at..]
                            .iter()
                            .chain(tw.work.threads[..at].iter().rev())
                            .find(|r| r.team_id == row.team_id)
                            .map(|r| r.root.clone());
                        tw.select_thread(row.team_id.clone(), next, cx);
                    }
                    tw.work
                        .drafts
                        .remove(&(row.team_id.clone(), row.root.clone()));
                    tw.work.last.retain(|_, r| r != &row.root);
                }
                if op == "retry" || op == "skip" {
                    tw.work.coordination_detail = None;
                    tw.work.detail = None;
                    tw.expanded_steps.clear();
                    tw.clear_drawer_selection();
                }
                this.team_refresh_all_with_op(
                    false,
                    if op == "stop" {
                        TeamPendingOp::Stopping
                    } else {
                        TeamPendingOp::Refresh
                    },
                    cx,
                );
            });
        })
        .detach();
    }
}
