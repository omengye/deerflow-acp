use std::collections::{BTreeMap, HashMap, HashSet};
use std::time::Duration;

use super::*;

pub(super) mod client;
pub(super) mod config_file;
mod config_save;
pub(super) mod events;
mod modal;
pub(super) mod paths;
mod planner;
pub(super) mod supervisor;
pub(super) mod view;
mod workflows;

use client::{
    JobInfo, JobResultDetail, ProfileInfo, Stage, TaskInfo, TeamCliClient, TeamInfo,
    TeamShowResponse, ToolCallInfo,
};
use config_file::{CommandShell, TeamConfigDoc, load_tokens};
use events::{TeamEventStream, TeamStreamSignal};
use futures::StreamExt as _;
use paths::TeamPaths;
use supervisor::{ServeState, TeamSupervisor};

const LEGACY_FALLBACK_POLL_INTERVAL: Duration = Duration::from_secs(3);
const STATE_REFRESH_COALESCE: Duration = Duration::from_millis(80);
pub(super) const PROCESS_DRAWER_WIDTH: f32 = 380.0;
pub(super) const PROCESS_DRAWER_DOCK_MIN_CHAT_WIDTH: f32 = 520.0;
pub(super) const PROCESS_DRAWER_OVERLAY_MIN_WIDTH: f32 = 280.0;

#[derive(Clone, Copy, Debug, PartialEq)]
pub(super) enum ProcessDrawerMode {
    Closed,
    Docked(f32),
    Overlay(f32),
}

pub(super) fn team_process_drawer_mode(open: bool, available_main_width: f32) -> ProcessDrawerMode {
    if !open {
        return ProcessDrawerMode::Closed;
    }
    if available_main_width >= PROCESS_DRAWER_DOCK_MIN_CHAT_WIDTH + PROCESS_DRAWER_WIDTH {
        ProcessDrawerMode::Docked(PROCESS_DRAWER_WIDTH)
    } else {
        ProcessDrawerMode::Overlay(
            PROCESS_DRAWER_WIDTH
                .min((available_main_width - 24.0).max(PROCESS_DRAWER_OVERLAY_MIN_WIDTH)),
        )
    }
}

pub(super) fn single_step_auto_expand_id(task: &TaskInfo) -> Option<String> {
    (task.steps.len() == 1).then(|| task.steps[0].id.clone())
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) enum TeamEditor {
    Create { request_id: String },
    Edit(TeamInfo),
}

/// A destructive team action awaiting explicit confirmation.
#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) enum TeamConfirm {
    DeleteTeam {
        team_id: String,
        name: String,
    },
    RemoveMember {
        team_id: String,
        member_id: String,
        name: String,
    },
}

impl TeamConfirm {
    fn is_current(&self, tw: &TeamWorkbench) -> bool {
        let Some(team) = tw.selected_team() else {
            return false;
        };
        match self {
            Self::DeleteTeam { team_id, name } => team.id == *team_id && team.name == *name,
            Self::RemoveMember {
                team_id,
                member_id,
                name,
            } => {
                let Some(detail) = &tw.team_detail else {
                    return false;
                };
                team.id == *team_id
                    && detail.team.id == *team_id
                    && detail.members.iter().any(|member| {
                        !member.removed
                            && member.team_id == *team_id
                            && member.id == *member_id
                            && member.name == *name
                    })
            }
        }
    }
}

#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub(super) enum TeamPendingOp {
    #[default]
    None,
    Refresh,
    Submitting,
    Stopping,
    Other,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum TeamComposerAction {
    Send,
    Preparing,
    Stop,
    Stopping,
}

pub(super) fn team_composer_action_state(
    pending_op: TeamPendingOp,
    running: bool,
    cancelling: bool,
) -> TeamComposerAction {
    if pending_op == TeamPendingOp::Stopping || cancelling {
        TeamComposerAction::Stopping
    } else if pending_op == TeamPendingOp::Submitting {
        TeamComposerAction::Preparing
    } else if running {
        TeamComposerAction::Stop
    } else {
        TeamComposerAction::Send
    }
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub(super) struct TeamEscapeStopTarget {
    pub root: String,
    pub turn_id: String,
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub(super) struct TeamEscapeStopArm {
    target: TeamEscapeStopTarget,
    expires_at: Instant,
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub(super) enum TeamEscapeStopPress {
    Arm(TeamEscapeStopArm),
    Stop,
}

#[derive(Default)]
pub(super) struct TeamEscapeStopConfirmation {
    arm: Option<TeamEscapeStopArm>,
}

impl TeamEscapeStopConfirmation {
    pub(super) fn press(
        &mut self,
        target: TeamEscapeStopTarget,
        now: Instant,
    ) -> TeamEscapeStopPress {
        if self
            .arm
            .as_ref()
            .is_some_and(|arm| arm.target == target && now < arm.expires_at)
        {
            self.arm = None;
            TeamEscapeStopPress::Stop
        } else {
            let arm = TeamEscapeStopArm {
                target,
                expires_at: now + ESCAPE_STOP_CONFIRMATION_TIMEOUT,
            };
            self.arm = Some(arm.clone());
            TeamEscapeStopPress::Arm(arm)
        }
    }

    pub(super) fn is_armed_for(&self, target: &TeamEscapeStopTarget, now: Instant) -> bool {
        self.arm
            .as_ref()
            .is_some_and(|arm| &arm.target == target && now < arm.expires_at)
    }

    pub(super) fn expire(&mut self, arm: TeamEscapeStopArm) -> bool {
        if self.arm.as_ref() != Some(&arm) {
            return false;
        }
        self.arm = None;
        true
    }

    pub(super) fn clear(&mut self) {
        self.arm = None;
    }
}

#[derive(Default)]
struct TeamRequests {
    generation: u64,
    action: Option<u64>,
    action_op: TeamPendingOp,
    poll: Option<u64>,
}

impl TeamRequests {
    fn begin(&mut self, poll: bool) -> Option<u64> {
        self.begin_op(poll, TeamPendingOp::Other)
    }

    fn begin_op(&mut self, poll: bool, op: TeamPendingOp) -> Option<u64> {
        if poll {
            if self.action.is_some() || self.poll.is_some() {
                return None;
            }
        } else if self.action.is_some() {
            if op == TeamPendingOp::Stopping && self.action_op == TeamPendingOp::Refresh {
                // Allow urgent stop requests to preempt a background refresh.
            } else {
                return None;
            }
        }
        if !poll {
            self.poll = None;
        }
        self.generation = self.generation.wrapping_add(1);
        if poll {
            self.poll = Some(self.generation);
        } else {
            self.action = Some(self.generation);
            self.action_op = op;
        }
        Some(self.generation)
    }

    fn finish(&mut self, poll: bool, generation: u64) -> bool {
        let slot = if poll {
            &mut self.poll
        } else {
            &mut self.action
        };
        if *slot != Some(generation) {
            return false;
        }
        *slot = None;
        if !poll {
            self.action_op = TeamPendingOp::None;
        }
        generation == self.generation
    }
}

// Only a successful load for this visit may enable Save. Polling the team
// timeline is independent and never grants permission to write the editor.
#[derive(Default, PartialEq, Eq)]
enum ConfigEditor {
    #[default]
    Closed,
    Loading(Uuid),
    Failed(String),
    Ready,
    Saving,
}

impl ConfigEditor {
    fn begin_load(&mut self) -> Option<Uuid> {
        if *self == Self::Saving {
            return None;
        }
        let request = Uuid::new_v4();
        *self = Self::Loading(request);
        Some(request)
    }

    fn finish_load(&mut self, request: Uuid, error: Option<String>) -> bool {
        if *self != Self::Loading(request) {
            return false;
        }
        *self = error.map_or(Self::Ready, Self::Failed);
        true
    }
}

pub(super) struct TeamWorkbench {
    pub(super) paths: TeamPaths,
    pub(super) supervisor: TeamSupervisor,
    pub(super) serve_state: ServeState,
    pub(super) serve_logs: Vec<String>,
    pub(super) profiles: Vec<ProfileInfo>,
    pub(super) teams: Vec<TeamInfo>,
    pub(super) selected_team_id: Option<String>,
    pub(super) team_detail: Option<TeamShowResponse>,
    pub(super) selected_task_root: Option<String>,
    pub(super) task_snapshot: Option<TaskInfo>,
    pub(super) job_outputs: HashMap<String, JobResultDetail>,
    pub(super) loading_job_outputs: HashSet<String>,
    pub(super) composer_input: Entity<TextInput>,
    pub(super) work: workflows::Workflows,
    modal_focus: modal::ModalFocus,
    pub(super) confirm: Option<TeamConfirm>,
    pub(super) expanded_steps: HashSet<String>,
    pub(super) pending_approval_count: usize,
    pub(super) escape_stop: TeamEscapeStopConfirmation,
    pub(super) selection: TranscriptSelection,
    pub(super) drawer_selection: TranscriptSelection,
    pub(super) markdown_cache: RefCell<HashMap<String, MarkdownView>>,
    pub(super) config_doc: TeamConfigDoc,
    config_editor: ConfigEditor,
    pub(super) config_tokens: BTreeMap<String, String>,
    pub(super) selected_profile_name: Option<String>,
    pub(super) profile_mode_remote: bool,
    pub(super) command_shell: CommandShell,
    pub(super) cfg_mcp_listen: Entity<TextInput>,
    pub(super) cfg_mcp_url: Entity<TextInput>,
    pub(super) cfg_max_active: Entity<TextInput>,
    pub(super) prof_name: Entity<TextInput>,
    pub(super) prof_desc: Entity<TextInput>,
    pub(super) prof_workspace: Entity<TextInput>,
    pub(super) prof_desktop_root: Entity<TextInput>,
    pub(super) prof_bridge: Entity<TextInput>,
    pub(super) prof_remote_url: Entity<TextInput>,
    pub(super) prof_token_env: Entity<TextInput>,
    pub(super) prof_token_value: Entity<TextInput>,
    pub(super) prof_mcp_url: Entity<TextInput>,
    pub(super) prof_permission: String,
    pub(super) token_revealed: bool,
    pub(super) team_editor: Option<TeamEditor>,
    pub(super) modal_team_name: Entity<TextInput>,
    pub(super) modal_team_goal: Entity<TextInput>,
    /// Validation or backend error for the open create/add-member dialog,
    /// shown inside the dialog rather than in the page banner behind it.
    pub(super) modal_error: Option<String>,
    pub(super) add_member_team_id: Option<String>,
    pub(super) modal_member_name: Entity<TextInput>,
    pub(super) modal_member_profile: Option<String>,
    pub(super) modal_member_desc: Entity<TextInput>,
    requests: TeamRequests,
    event_stream: Option<TeamEventStream>,
    pub(super) event_stream_connected: bool,
    pub(super) live_tool_calls: HashMap<String, Vec<ToolCallInfo>>,
    pub(super) pending_state_refresh: bool,
    pub(super) legacy_fallback_polling: bool,
    pub(super) error: Option<String>,
    pub(super) notice: Option<String>,
    pub(super) roster_scroll: ScrollHandle,
    pub(super) drawer_scroll: ScrollHandle,
    pub(super) drawer_scrollbar: Rc<ScrollbarState>,
    pub(super) timeline_scrollbar: Rc<ScrollbarState>,
}

impl TeamWorkbench {
    pub(super) fn new(window: &mut Window, cx: &mut App) -> Self {
        let paths = TeamPaths::discover();
        let composer_input = cx.new(|cx| {
            let mut input = TextInput::new(window, cx)
                .tab_stop(0)
                .localized_placeholder("deerflow.team.message_hint")
                .multi_line()
                .submit_on_enter()
                .auto_height();
            input.set_padding_x(px(14.0));
            input
        });
        let cfg_mcp_listen = cx.new(|cx| {
            TextInput::new(window, cx).localized_placeholder("deerflow.team.listen_hint")
        });
        let cfg_mcp_url = cx.new(|cx| {
            TextInput::new(window, cx).localized_placeholder("deerflow.team.callback_hint")
        });
        let cfg_max_active = cx.new(|cx| TextInput::new(window, cx).placeholder("4"));
        let prof_name = cx
            .new(|cx| TextInput::new(window, cx).localized_placeholder("deerflow.team.node_hint"));
        let prof_desc = cx.new(|cx| {
            TextInput::new(window, cx).localized_placeholder("deerflow.team.description_hint")
        });
        let prof_workspace = cx.new(|cx| {
            TextInput::new(window, cx).localized_placeholder("deerflow.team.workspace_hint")
        });
        let prof_desktop_root = cx
            .new(|cx| TextInput::new(window, cx).localized_placeholder("deerflow.team.root_hint"));
        let prof_bridge = cx.new(|cx| {
            TextInput::new(window, cx).localized_placeholder("deerflow.team.bridge_hint")
        });
        let prof_remote_url = cx.new(|cx| {
            TextInput::new(window, cx).localized_placeholder("deerflow.team.remote_hint")
        });
        let prof_token_env =
            cx.new(|cx| TextInput::new(window, cx).localized_placeholder("deerflow.team.env_hint"));
        let prof_token_value = cx.new(|cx| {
            let mut input =
                TextInput::new(window, cx).localized_placeholder("deerflow.team.token_hint");
            input.set_masked(true, cx);
            input
        });
        let prof_mcp_url = cx.new(|cx| {
            TextInput::new(window, cx).localized_placeholder("deerflow.team.override_hint")
        });
        let modal_team_name = cx.new(|cx| {
            TextInput::new(window, cx)
                .tab_stop(0)
                .localized_placeholder("deerflow.team.name_hint")
        });
        let modal_team_goal = cx.new(|cx| {
            TextInput::new(window, cx)
                .tab_stop(0)
                .multi_line()
                .localized_placeholder("deerflow.team.goal_hint")
        });
        let modal_member_name = cx.new(|cx| {
            TextInput::new(window, cx)
                .tab_stop(0)
                .localized_placeholder("deerflow.team.member_hint")
        });
        let modal_member_desc = cx.new(|cx| {
            TextInput::new(window, cx)
                .tab_stop(0)
                .localized_placeholder("deerflow.team.role_hint")
        });

        Self {
            paths,
            supervisor: TeamSupervisor::new(),
            serve_state: ServeState::Stopped,
            serve_logs: Vec::new(),
            profiles: Vec::new(),
            teams: Vec::new(),
            selected_team_id: None,
            team_detail: None,
            selected_task_root: None,
            task_snapshot: None,
            job_outputs: HashMap::new(),
            loading_job_outputs: HashSet::new(),
            composer_input,
            work: workflows::Workflows::new(window, cx),
            modal_focus: modal::ModalFocus::new(cx),
            confirm: None,
            expanded_steps: HashSet::new(),
            pending_approval_count: 0,
            escape_stop: TeamEscapeStopConfirmation::default(),
            selection: TranscriptSelection::default(),
            drawer_selection: TranscriptSelection::default(),
            markdown_cache: RefCell::new(HashMap::new()),
            config_doc: TeamConfigDoc::default(),
            config_editor: ConfigEditor::default(),
            config_tokens: BTreeMap::new(),
            selected_profile_name: None,
            profile_mode_remote: false,
            command_shell: if cfg!(windows) {
                CommandShell::PowerShell
            } else {
                CommandShell::Bash
            },
            cfg_mcp_listen,
            cfg_mcp_url,
            cfg_max_active,
            prof_name,
            prof_desc,
            prof_workspace,
            prof_desktop_root,
            prof_bridge,
            prof_remote_url,
            prof_token_env,
            prof_token_value,
            prof_mcp_url,
            prof_permission: "ask".to_owned(),
            token_revealed: false,
            team_editor: None,
            modal_team_name,
            modal_team_goal,
            modal_error: None,
            add_member_team_id: None,
            modal_member_name,
            modal_member_profile: None,
            modal_member_desc,
            requests: TeamRequests::default(),
            event_stream: None,
            event_stream_connected: false,
            live_tool_calls: HashMap::new(),
            pending_state_refresh: false,
            legacy_fallback_polling: false,
            error: None,
            notice: None,
            roster_scroll: ScrollHandle::new(),
            drawer_scroll: ScrollHandle::new(),
            drawer_scrollbar: ScrollbarState::new(),
            timeline_scrollbar: ScrollbarState::new(),
        }
    }

    pub(super) fn busy(&self) -> bool {
        self.requests.action.is_some()
    }

    pub(super) fn composer_action_state(&self) -> TeamComposerAction {
        let cancelling = self
            .work
            .timeline
            .last()
            .is_some_and(|turn| turn.status == "cancelling");
        team_composer_action_state(self.requests.action_op, self.running(), cancelling)
    }

    pub(super) fn can_trigger_stop(&self) -> bool {
        self.composer_action_state() == TeamComposerAction::Stop
            && self.requests.action_op != TeamPendingOp::Other
    }

    pub(super) fn escape_stop_target(&self) -> Option<TeamEscapeStopTarget> {
        if !self.can_trigger_stop() {
            return None;
        }
        let turn = self.work.timeline.last()?;
        Some(TeamEscapeStopTarget {
            root: self.selected_task_root.clone().unwrap_or_default(),
            turn_id: turn.id.clone(),
        })
    }

    pub(super) fn clear_selection(&self) {
        self.selection.selection.borrow_mut().clear();
        self.selection.registry.borrow_mut().clear();
        self.clear_drawer_selection();
    }

    pub(super) fn clear_drawer_selection(&self) {
        self.drawer_selection.selection.borrow_mut().clear();
        self.drawer_selection.registry.borrow_mut().clear();
    }

    pub(super) fn active_detail_stage(&self) -> Option<&Stage> {
        let root = self.work.detail.as_deref()?;
        self.work
            .timeline
            .iter()
            .rev()
            .flat_map(|turn| turn.steps.iter().rev())
            .find(|stage| stage.task.as_ref().is_some_and(|task| task.root == root))
    }

    pub(super) fn selected_team(&self) -> Option<&TeamInfo> {
        let id = self.selected_team_id.as_deref()?;
        self.teams.iter().find(|team| team.id == id)
    }

    // A refresh may select a fallback team or remove a member while a dialog is open.
    fn discard_stale_team_modals(&mut self) {
        if let Some(TeamEditor::Edit(original)) = &self.team_editor
            && self.selected_team().map(|t| &t.id) != Some(&original.id)
        {
            self.team_editor = None;
            self.modal_error = None;
        }
        if self
            .confirm
            .as_ref()
            .is_some_and(|action| !action.is_current(self))
        {
            self.confirm = None;
        }
        if self.add_member_team_id.is_some()
            && self.add_member_team_id.as_ref() != self.selected_team().map(|team| &team.id)
        {
            self.add_member_team_id = None;
        }
    }

    pub(super) fn active_members(&self) -> Vec<&client::MemberInfo> {
        self.team_detail
            .as_ref()
            .map(|detail| detail.members.iter().filter(|m| !m.removed).collect())
            .unwrap_or_default()
    }

    pub(super) fn member_name(&self, member_id: &str) -> String {
        self.team_detail
            .as_ref()
            .and_then(|detail| detail.members.iter().find(|m| m.id == member_id))
            .map(|m| m.name.clone())
            .unwrap_or_else(|| member_id.to_owned())
    }

    pub(super) fn profile_is_remote(&self, profile_name: &str) -> bool {
        self.profiles
            .iter()
            .find(|p| p.name == profile_name)
            .is_some_and(|p| !p.remote_url.trim().is_empty())
    }

    pub(super) fn resolved_database_path(&self) -> std::path::PathBuf {
        let doc = if self.config_doc.database.trim().is_empty() && self.paths.config_path.is_file()
        {
            TeamConfigDoc::load(&self.paths.config_path).unwrap_or_else(|_| self.config_doc.clone())
        } else {
            self.config_doc.clone()
        };
        doc.resolved_database_path(&self.paths.config_path, &self.paths.database_path)
    }

    pub(super) fn has_active_threads(&self) -> bool {
        self.work.threads.iter().any(|r| {
            matches!(
                r.status.as_str(),
                "running" | "queued" | "submitting" | "waiting_input" | "cancelling" | "blocked"
            )
        })
    }

    pub(super) fn patch_timeline_tool_calls(
        &mut self,
        job_id: &str,
        tool_calls: &[ToolCallInfo],
    ) -> bool {
        let mut patched = false;
        let used = !tool_calls.is_empty();
        for turn in &mut self.work.timeline {
            for stage in &mut turn.steps {
                if let Some(task) = stage.task.as_mut() {
                    for step in &mut task.steps {
                        if step.id == job_id {
                            step.tool_calls = tool_calls.to_vec();
                            if used {
                                step.tools_used = true;
                            }
                            patched = true;
                        }
                    }
                }
            }
        }
        if let Some(task) = self.task_snapshot.as_mut() {
            for step in &mut task.steps {
                if step.id == job_id {
                    step.tool_calls = tool_calls.to_vec();
                    if used {
                        step.tools_used = true;
                    }
                    patched = true;
                }
            }
        }
        patched
    }

    pub(super) fn merge_live_tool_calls_into_timeline(&mut self) {
        merge_live_tool_calls(&mut self.work.timeline, &mut self.task_snapshot, &mut self.live_tool_calls);
    }
}

/// Mirrors agent-team's `team.MaxMembers`.
pub(super) const MAX_TEAM_MEMBERS: usize = 8;
/// Mirrors agent-team's `team.Text` limits for names: 80 characters and at
/// most twice that many UTF-8 bytes (so about 53 CJK characters).
const MAX_TEAM_NAME_CHARS: usize = 80;
const MAX_TEAM_GOAL_CHARS: usize = 2000;

pub(super) fn validate_team_name(name: &str) -> Result<(), String> {
    let name = name.trim();
    if name.is_empty() {
        return Err(crate::i18n::label("deerflow.team.name_required").to_owned());
    }
    if name.chars().count() > MAX_TEAM_NAME_CHARS || name.len() > MAX_TEAM_NAME_CHARS * 2 {
        return Err(crate::i18n::label("deerflow.team.name_long").to_owned());
    }
    Ok(())
}

/// Picks `base`, or `base-2`, `base-3`, … so the default member name never
/// collides (case-insensitively) with an active member.
pub(super) fn unique_member_name<'a>(
    base: &str,
    taken: impl IntoIterator<Item = &'a str>,
) -> String {
    let taken: Vec<String> = taken.into_iter().map(str::to_lowercase).collect();
    let free = |candidate: &str| !taken.contains(&candidate.to_lowercase());
    if free(base) {
        return base.to_owned();
    }
    (2..)
        .map(|n| format!("{base}-{n}"))
        .find(|candidate| free(candidate))
        .expect("unbounded suffix search always finds a free name")
}

pub(super) fn is_terminal_job_status(status: &str) -> bool {
    matches!(status, "completed" | "failed" | "cancelled")
}

pub(super) fn merge_live_tool_calls(
    timeline: &mut [client::Turn],
    task_snapshot: &mut Option<TaskInfo>,
    live_tool_calls: &mut HashMap<String, Vec<ToolCallInfo>>,
) {
    let mut terminal_ids = Vec::new();
    for turn in timeline.iter_mut() {
        for stage in &mut turn.steps {
            if let Some(task) = stage.task.as_mut() {
                for step in &mut task.steps {
                    if is_terminal_job_status(&step.status) {
                        terminal_ids.push(step.id.clone());
                    } else if let Some(live) = live_tool_calls.get(&step.id)
                        && !live.is_empty()
                        && live.len() >= step.tool_calls.len()
                    {
                        step.tool_calls = live.clone();
                        step.tools_used = true;
                    }
                }
            }
        }
    }
    if let Some(task) = task_snapshot.as_mut() {
        for step in &mut task.steps {
            if is_terminal_job_status(&step.status) {
                terminal_ids.push(step.id.clone());
            } else if let Some(live) = live_tool_calls.get(&step.id)
                && !live.is_empty()
                && live.len() >= step.tool_calls.len()
            {
                step.tool_calls = live.clone();
                step.tools_used = true;
            }
        }
    }
    for id in terminal_ids {
        live_tool_calls.remove(&id);
    }
}

struct TeamRefreshPayload {
    threads: Vec<client::ThreadInfo>,
    timeline: Vec<client::Turn>,
    serve_state: ServeState,
    serve_logs: Vec<String>,
    profiles: Vec<ProfileInfo>,
    teams: Vec<TeamInfo>,
    selected_team_id: Option<String>,
    team_detail: Option<TeamShowResponse>,
    selected_task_root: Option<String>,
    task_snapshot: Option<TaskInfo>,
    answer_output: Option<JobResultDetail>,
    config_doc: TeamConfigDoc,
    pending_approval_count: usize,
}

impl Waku {
    pub(super) fn team_pending_approvals_count(&self) -> usize {
        self.team_workbench.pending_approval_count
    }

    pub(super) fn open_team_page(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        self.settings_page = None;
        self.team_page_open = true;
        let focus = self.team_workbench.composer_input.read(cx).focus();
        window.focus(&focus, cx);
        self.ensure_team_event_stream(cx);
        self.team_refresh_all(false, cx);
        cx.notify();
    }

    pub(super) fn close_team_page(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if !self.team_page_open {
            return;
        }
        self.team_page_open = false;
        self.team_workbench.clear_page_modals();
        self.team_workbench.escape_stop.clear();
        self.team_workbench.clear_selection();
        self.team_workbench.markdown_cache.borrow_mut().clear();
        self.stop_team_event_stream_if_idle();
        let focus = self.composer_focus(cx);
        window.focus(&focus, cx);
        cx.notify();
    }

    pub(super) fn set_team_roster_collapsed(
        &mut self,
        collapsed: bool,
        cx: &mut Context<Self>,
    ) {
        if self.state.team_roster_collapsed != collapsed {
            self.state.team_roster_collapsed = collapsed;
            self.save();
            cx.notify();
        }
    }

    pub(super) fn handle_team_escape(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        let tw = &mut self.team_workbench;
        if tw.modal_open() {
            self.dismiss_team_modal(cx);
            return;
        }
        if !tw.work.picker.is_empty() {
            tw.work.picker.clear();
            tw.escape_stop.clear();
            cx.notify();
            return;
        }
        if tw.work.detail.is_some() {
            tw.escape_stop.clear();
            self.team_close_detail_drawer(cx);
            return;
        }
        if let Some(target) = tw.escape_stop_target() {
            match tw.escape_stop.press(target, Instant::now()) {
                TeamEscapeStopPress::Stop => {
                    self.team_stop_active_turn(cx);
                }
                TeamEscapeStopPress::Arm(arm) => {
                    cx.notify();
                    cx.spawn(async move |this, cx| {
                        cx.background_executor()
                            .timer(ESCAPE_STOP_CONFIRMATION_TIMEOUT)
                            .await;
                        let _ = this.update(cx, |this, cx| {
                            if this.team_workbench.escape_stop.expire(arm) {
                                cx.notify();
                            }
                        });
                    })
                    .detach();
                }
            }
            return;
        }
        if matches!(
            tw.composer_action_state(),
            TeamComposerAction::Preparing | TeamComposerAction::Stopping
        ) {
            return;
        }
        self.close_team_page(window, cx);
    }

    pub(super) fn ensure_team_event_stream(&mut self, cx: &mut Context<Self>) {
        let db_path = self.team_workbench.resolved_database_path();
        if self
            .team_workbench
            .event_stream
            .as_ref()
            .is_some_and(|stream| stream.db_path() == db_path.as_path())
        {
            return;
        }
        if let Some(mut old) = self.team_workbench.event_stream.take() {
            old.stop();
        }
        self.team_workbench.event_stream_connected = false;
        let (stream, mut rx) = TeamEventStream::start(db_path);
        self.team_workbench.event_stream = Some(stream);
        cx.spawn(async move |this, cx| {
            while let Some(signal) = rx.next().await {
                let keep = this
                    .update(cx, |this, cx| {
                        this.handle_team_stream_signal(signal, cx);
                        true
                    })
                    .unwrap_or(false);
                if !keep {
                    break;
                }
            }
        })
        .detach();
    }

    pub(super) fn kick_team_event_stream(&mut self, cx: &mut Context<Self>) {
        self.ensure_team_event_stream(cx);
        if let Some(stream) = &self.team_workbench.event_stream {
            stream.kick();
        }
    }

    pub(super) fn stop_team_event_stream_if_idle(&mut self) {
        if !self.team_page_open && !self.team_workbench.has_active_threads() {
            if let Some(mut stream) = self.team_workbench.event_stream.take() {
                stream.stop();
            }
            self.team_workbench.event_stream_connected = false;
            self.team_workbench.legacy_fallback_polling = false;
        }
    }

    fn handle_team_stream_signal(&mut self, signal: TeamStreamSignal, cx: &mut Context<Self>) {
        match signal {
            TeamStreamSignal::Connected => {
                self.team_workbench.event_stream_connected = true;
                self.team_workbench.legacy_fallback_polling = false;
                if self.team_page_open {
                    self.team_refresh_all(true, cx);
                } else {
                    self.team_index(cx);
                }
            }
            TeamStreamSignal::Snapshot(jobs) => {
                self.team_workbench.event_stream_connected = true;
                self.team_workbench.live_tool_calls.clear();
                for job in jobs {
                    self.team_workbench
                        .patch_timeline_tool_calls(&job.job_id, &job.tool_calls);
                    self.team_workbench
                        .live_tool_calls
                        .insert(job.job_id, job.tool_calls);
                }
                cx.notify();
            }
            TeamStreamSignal::ToolCalls {
                job_id, tool_calls, ..
            } => {
                self.team_workbench
                    .patch_timeline_tool_calls(&job_id, &tool_calls);
                self.team_workbench
                    .live_tool_calls
                    .insert(job_id, tool_calls);
                cx.notify();
            }
            TeamStreamSignal::StateChanged { job_id, .. } => {
                if !job_id.is_empty() {
                    self.team_workbench.job_outputs.remove(&job_id);
                    if self.team_page_open && self.team_workbench.expanded_steps.contains(&job_id) {
                        self.team_ensure_step_output_loaded(job_id, cx);
                    }
                }
                self.schedule_team_state_refresh(cx);
            }
            TeamStreamSignal::Disconnected { endpoint_missing } => {
                self.team_workbench.event_stream_connected = false;
                if endpoint_missing
                    && matches!(self.team_workbench.serve_state, ServeState::RunningExternal)
                    && (self.team_page_open || self.team_workbench.has_active_threads())
                {
                    self.start_legacy_fallback_polling(cx);
                }
            }
        }
    }

    fn schedule_team_state_refresh(&mut self, cx: &mut Context<Self>) {
        if self.team_workbench.pending_state_refresh {
            return;
        }
        self.team_workbench.pending_state_refresh = true;
        cx.spawn(async move |this, cx| {
            cx.background_executor().timer(STATE_REFRESH_COALESCE).await;
            let _ = this.update(cx, |this, cx| {
                this.team_workbench.pending_state_refresh = false;
                if this.team_page_open {
                    this.team_refresh_all(true, cx);
                } else {
                    this.team_index(cx);
                }
            });
        })
        .detach();
    }

    /// Fallback polling ONLY for legacy external `agent-team serve` binaries that
    /// predate the local SSE endpoint. Stops immediately once SSE connects or idle.
    fn start_legacy_fallback_polling(&mut self, cx: &mut Context<Self>) {
        if self.team_workbench.legacy_fallback_polling {
            return;
        }
        self.team_workbench.legacy_fallback_polling = true;
        cx.spawn(async move |this, cx| {
            loop {
                cx.background_executor()
                    .timer(LEGACY_FALLBACK_POLL_INTERVAL)
                    .await;
                let keep = this
                    .update(cx, |this, cx| {
                        let tw = &mut this.team_workbench;
                        if tw.event_stream_connected
                            || !matches!(tw.serve_state, ServeState::RunningExternal)
                        {
                            tw.legacy_fallback_polling = false;
                            return false;
                        }
                        if !this.team_page_open {
                            if tw.has_active_threads() {
                                this.team_index(cx);
                                return true;
                            }
                            tw.legacy_fallback_polling = false;
                            return false;
                        }
                        this.team_refresh_all(true, cx);
                        true
                    })
                    .unwrap_or(false);
                if !keep {
                    break;
                }
            }
        })
        .detach();
    }

    pub(super) fn team_refresh_all(&mut self, poll: bool, cx: &mut Context<Self>) {
        self.team_refresh_all_with_op(
            poll,
            if poll {
                TeamPendingOp::None
            } else {
                TeamPendingOp::Refresh
            },
            cx,
        );
    }

    pub(super) fn team_refresh_all_with_op(
        &mut self,
        poll: bool,
        op: TeamPendingOp,
        cx: &mut Context<Self>,
    ) {
        let Some(generation) = self.team_workbench.requests.begin_op(poll, op) else {
            return;
        };
        if !poll {
            self.team_workbench.error = None;
            cx.notify();
        }
        let paths = self.team_workbench.paths.clone();
        let supervisor = self.team_workbench.supervisor.clone();
        let selected_team_hint = self.team_workbench.selected_team_id.clone();
        let selected_task_hint = self.team_workbench.selected_task_root.clone();
        let draft = self.team_workbench.work.fresh;
        let detail_hint = self.team_workbench.work.detail.clone();
        let cached_answer_id = self
            .team_workbench
            .task_snapshot
            .as_ref()
            .and_then(|t| t.answer.as_ref().map(|a| a.id.clone()));
        let have_cached_answer = cached_answer_id
            .as_ref()
            .is_some_and(|id| self.team_workbench.job_outputs.contains_key(id));

        cx.spawn(async move |this, cx| {
            let res: anyhow::Result<TeamRefreshPayload> = cx
                .background_executor()
                .spawn(async move {
                    paths.ensure_initialized()?;
                    let tokens = load_tokens(&paths.tokens_path).unwrap_or_default();
                    let config_doc = TeamConfigDoc::load_for_editor(&paths.config_path)?;
                    let (serve_state, serve_logs) = supervisor.snapshot();

                    let Some(bin) = paths.agent_team_bin.clone() else {
                        return Ok(TeamRefreshPayload {
                            threads: vec![],
                            timeline: vec![],
                            serve_state,
                            serve_logs,
                            profiles: config_doc
                                .profiles
                                .values()
                                .map(|p| ProfileInfo {
                                    name: p.name.clone(),
                                    workspace: p.workspace.clone(),
                                    permission: p.permission.clone(),
                                    description: p.description.clone(),
                                    remote_url: p.remote_url.clone(),
                                })
                                .collect(),
                            teams: Vec::new(),
                            selected_team_id: None,
                            team_detail: None,
                            selected_task_root: None,
                            task_snapshot: None,
                            answer_output: None,
                            config_doc,
                            pending_approval_count: 0,
                        });
                    };

                    let cli = TeamCliClient::new(bin, paths.config_path.clone(), tokens);
                    let profiles = cli.list_profiles()?;
                    let teams = cli.list_teams()?;

                    let selected_team_id = selected_team_hint
                        .filter(|id| teams.iter().any(|t| &t.id == id))
                        .or_else(|| teams.first().map(|t| t.id.clone()));

                    let team_detail = match &selected_team_id {
                        Some(id) => Some(cli.show_team(id)?),
                        None => None,
                    };

                    let index = cli.thread_index()?;
                    supervisor.observe_service(index.running);
                    let (serve_state, serve_logs) = supervisor.snapshot();
                    let threads = index.threads;
                    let pending_approval_count = threads
                        .iter()
                        .filter(|t| t.status == "waiting_input")
                        .count();
                    let selected_task_root = if draft {
                        None
                    } else {
                        selected_task_hint
                            .filter(|root| {
                                threads.iter().any(|r| {
                                    &r.root == root && Some(&r.team_id) == selected_team_id.as_ref()
                                })
                            })
                            .or_else(|| {
                                threads
                                    .iter()
                                    .find(|r| Some(&r.team_id) == selected_team_id.as_ref())
                                    .map(|r| r.root.clone())
                            })
                    };
                    let timeline = if let Some(root) = &selected_task_root {
                        cli.timeline(root)?
                    } else {
                        Vec::new()
                    };
                    let selected = timeline
                        .iter()
                        .rev()
                        .flat_map(|turn| turn.steps.iter().rev())
                        .filter_map(|s| s.task.as_ref())
                        .find(|task| detail_hint.as_ref().is_none_or(|r| r == &task.root));
                    let (task_snapshot, answer_output) = if let Some(task) = selected {
                        let answer_output = if let Some(ans) = task.answer.as_ref() {
                            if Some(&ans.id) != cached_answer_id.as_ref() || !have_cached_answer {
                                cli.job_result(&ans.id).ok()
                            } else {
                                None
                            }
                        } else {
                            None
                        };
                        (Some(task.clone()), answer_output)
                    } else {
                        (None, None)
                    };

                    Ok(TeamRefreshPayload {
                        threads,
                        timeline,
                        serve_state,
                        serve_logs,
                        profiles,
                        teams,
                        selected_team_id,
                        team_detail,
                        selected_task_root,
                        task_snapshot,
                        answer_output,
                        config_doc,
                        pending_approval_count,
                    })
                })
                .await;

            let _ = this.update(cx, |this, cx| {
                if !this.team_workbench.requests.finish(poll, generation) {
                    return;
                }
                match res {
                    Ok(payload) => {
                        let task_changed =
                            this.team_workbench.selected_task_root != payload.selected_task_root;
                        this.team_workbench.work.threads = payload.threads;
                        let work = &mut this.team_workbench.work;
                        let count = payload.timeline.len();
                        let old_count = work.rows.item_count();
                        if count != old_count || task_changed {
                            work.rows.reset(count);
                            if let Some(offset) = work.restore.take() {
                                work.rows.scroll_to(offset);
                            } else if count > 0 {
                                work.rows.scroll_to_end();
                            }
                        } else if count > 0 {
                            let new_activity = work
                                .timeline
                                .last()
                                .zip(payload.timeline.last())
                                .is_some_and(|(old, new)| {
                                    old.steps.len() != new.steps.len()
                                        || old.planning != new.planning
                                        || old.status != new.status
                                        || old.steps.last().map(|s| &s.status)
                                            != new.steps.last().map(|s| &s.status)
                                });
                            let following = new_activity
                                && work.rows.is_scrolled_to_end().unwrap_or(true);
                            work.rows.remeasure_items(count - 1..count);
                            if following {
                                work.rows.scroll_to_end();
                            }
                        }
                        work.timeline = payload.timeline;
                        if let Some(detail_root) = work.detail.as_deref() {
                            let still_present = work.timeline.iter().any(|turn| {
                                turn.steps.iter().any(|step| {
                                    step.task
                                        .as_ref()
                                        .is_some_and(|task| task.root == detail_root)
                                })
                            });
                            if !still_present {
                                work.detail = None;
                                this.team_workbench.expanded_steps.clear();
                                this.team_workbench.clear_drawer_selection();
                            }
                        }
                        this.team_workbench.work.sync_reply(cx);
                        this.team_workbench.serve_state = payload.serve_state;
                        this.team_workbench.serve_logs = payload.serve_logs;
                        this.team_workbench.profiles = payload.profiles;
                        this.team_workbench.teams = payload.teams;
                        this.team_workbench.selected_team_id = payload.selected_team_id;
                        this.team_workbench.team_detail = payload.team_detail;
                        this.team_workbench.discard_stale_team_modals();
                        this.team_workbench.selected_task_root = payload.selected_task_root;
                        this.team_workbench.task_snapshot = payload.task_snapshot;
                        this.team_workbench.merge_live_tool_calls_into_timeline();
                        this.team_workbench.pending_approval_count = payload.pending_approval_count;
                        if this.settings_page != Some(SettingsPage::Team) {
                            this.team_workbench.config_doc = payload.config_doc;
                        }
                        if this.team_page_open || this.team_workbench.has_active_threads() {
                            this.ensure_team_event_stream(cx);
                        }
                        if let Some(ans) = payload.answer_output {
                            this.team_workbench.job_outputs.insert(ans.id.clone(), ans);
                        }
                        if this.team_workbench.modal_member_profile.is_none() {
                            this.team_workbench.modal_member_profile =
                                this.team_workbench.profiles.first().map(|p| p.name.clone());
                        }
                    }
                    Err(err) => {
                        if !poll {
                            this.team_workbench.error = Some(err.to_string());
                        }
                    }
                }
                cx.notify();
            });
        })
        .detach();
    }

    pub(super) fn team_toggle_serve(&mut self, cx: &mut Context<Self>) {
        if matches!(self.team_workbench.serve_state, ServeState::RunningExternal) {
            self.team_refresh_all(false, cx);
            return;
        }
        let is_running = matches!(
            self.team_workbench.serve_state,
            ServeState::RunningManaged { .. } | ServeState::Starting
        );
        if !is_running && self.team_workbench.profiles.is_empty() {
            self.team_workbench.error =
                Some(crate::i18n::label("deerflow.team.node_first").to_owned());
            cx.notify();
            return;
        }
        let Some(generation) = self.team_workbench.requests.begin(false) else {
            return;
        };
        let paths = self.team_workbench.paths.clone();
        let supervisor = self.team_workbench.supervisor.clone();
        self.team_workbench.error = None;
        self.team_workbench.notice = None;
        cx.notify();

        cx.spawn(async move |this, cx| {
            let res: anyhow::Result<(ServeState, Vec<String>, Option<String>)> = cx
                .background_executor()
                .spawn(async move {
                    paths.ensure_initialized()?;
                    if is_running {
                        supervisor.stop();
                        let (state, logs) = supervisor.snapshot();
                        Ok((
                            state,
                            logs,
                            Some(crate::i18n::label("deerflow.team.stopped").to_owned()),
                        ))
                    } else {
                        let bin = paths.agent_team_bin.clone().ok_or_else(|| {
                            anyhow::anyhow!(crate::i18n::label("deerflow.team.missing"))
                        })?;
                        let tokens = load_tokens(&paths.tokens_path).unwrap_or_default();
                        supervisor.start(&bin, &paths.config_path, &tokens)?;
                        std::thread::sleep(Duration::from_millis(350));
                        let (state, logs) = supervisor.snapshot();
                        let msg = match &state {
                            ServeState::RunningManaged { pid } => {
                                Some(tr!("deerflow.team.started", pid = pid))
                            }
                            ServeState::RunningExternal => {
                                Some(crate::i18n::label("deerflow.team.attached").to_owned())
                            }
                            ServeState::Failed(err) => anyhow::bail!("{err}"),
                            _ => None,
                        };
                        Ok((state, logs, msg))
                    }
                })
                .await;

            let _ = this.update(cx, |this, cx| {
                if !this.team_workbench.requests.finish(false, generation) {
                    return;
                }
                match res {
                    Ok((state, logs, notice)) => {
                        this.team_workbench.serve_state = state;
                        this.team_workbench.serve_logs = logs;
                        if let Some(msg) = notice {
                            this.team_workbench.notice = Some(msg);
                        }
                        if matches!(
                            this.team_workbench.serve_state,
                            ServeState::RunningManaged { .. } | ServeState::RunningExternal
                        ) {
                            this.kick_team_event_stream(cx);
                        }
                    }
                    Err(err) => {
                        this.team_workbench.error = Some(err.to_string());
                    }
                }
                cx.notify();
            });
        })
        .detach();
    }

    pub(super) fn team_approve_job(
        &mut self,
        job_id: String,
        version: i64,
        option_id: Option<String>,
        reject: bool,
        cx: &mut Context<Self>,
    ) {
        let Some(generation) = self.team_workbench.requests.begin(false) else {
            return;
        };
        let paths = self.team_workbench.paths.clone();
        self.team_workbench.error = None;
        cx.notify();
        cx.spawn(async move |this, cx| {
            let res: anyhow::Result<JobInfo> = cx
                .background_executor()
                .spawn(async move {
                    let bin = paths.agent_team_bin.clone().ok_or_else(|| {
                        anyhow::anyhow!(crate::i18n::label("deerflow.team.missing"))
                    })?;
                    let tokens = load_tokens(&paths.tokens_path).unwrap_or_default();
                    let cli = TeamCliClient::new(bin, paths.config_path.clone(), tokens);
                    cli.approve_job(&job_id, version, option_id.as_deref(), reject)
                })
                .await;

            let _ = this.update(cx, |this, cx| {
                if !this.team_workbench.requests.finish(false, generation) {
                    return;
                }
                match res {
                    Ok(_) => {
                        this.team_workbench.notice = Some(if reject {
                            crate::i18n::label("deerflow.team.denied").to_owned()
                        } else {
                            crate::i18n::label("deerflow.team.submitted").to_owned()
                        });
                        this.team_refresh_all(false, cx);
                    }
                    Err(err) => {
                        this.team_workbench.error =
                            Some(tr!("deerflow.team.approval_failed", err = err));
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }

    pub(super) fn team_cancel_task(&mut self, root_id: String, cx: &mut Context<Self>) {
        self.team_workbench.escape_stop.clear();
        let Some(generation) = self
            .team_workbench
            .requests
            .begin_op(false, TeamPendingOp::Stopping)
        else {
            return;
        };
        let paths = self.team_workbench.paths.clone();
        self.team_workbench.error = None;
        cx.notify();
        cx.spawn(async move |this, cx| {
            let res = cx
                .background_executor()
                .spawn(async move {
                    let bin = paths.agent_team_bin.clone().ok_or_else(|| {
                        anyhow::anyhow!(crate::i18n::label("deerflow.team.missing"))
                    })?;
                    let tokens = load_tokens(&paths.tokens_path).unwrap_or_default();
                    let cli = TeamCliClient::new(bin, paths.config_path.clone(), tokens);
                    cli.cancel_task(&root_id)
                })
                .await;

            let _ = this.update(cx, |this, cx| {
                if !this.team_workbench.requests.finish(false, generation) {
                    return;
                }
                match res {
                    Ok(task) => {
                        this.team_workbench.task_snapshot = Some(task);
                        this.team_workbench.notice =
                            Some(crate::i18n::label("deerflow.team.cancel_sent").to_owned());
                        this.team_refresh_all_with_op(false, TeamPendingOp::Stopping, cx);
                    }
                    Err(err) => {
                        this.team_workbench.error =
                            Some(tr!("deerflow.team.cancel_failed", err = err));
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }

    pub(super) fn team_close_detail_drawer(&mut self, cx: &mut Context<Self>) {
        self.team_workbench.work.detail = None;
        self.team_workbench.expanded_steps.clear();
        self.team_workbench.clear_drawer_selection();
        cx.notify();
    }

    pub(super) fn team_toggle_detail_drawer(&mut self, root: String, cx: &mut Context<Self>) {
        if self.team_workbench.work.detail.as_deref() == Some(root.as_str()) {
            self.team_close_detail_drawer(cx);
            return;
        }
        self.team_workbench.work.detail = Some(root);
        self.team_workbench.expanded_steps.clear();
        self.team_workbench.clear_drawer_selection();
        self.team_workbench
            .drawer_scroll
            .set_offset(point(px(0.0), px(0.0)));
        let auto_expand = self
            .team_workbench
            .active_detail_stage()
            .and_then(|stage| stage.task.as_ref())
            .and_then(single_step_auto_expand_id);
        if let Some(step_id) = auto_expand {
            self.team_workbench.expanded_steps.insert(step_id.clone());
            self.team_ensure_step_output_loaded(step_id, cx);
        } else {
            cx.notify();
        }
    }

    pub(super) fn team_ensure_step_output_loaded(&mut self, job_id: String, cx: &mut Context<Self>) {
        if self.team_workbench.job_outputs.contains_key(&job_id)
            || self.team_workbench.loading_job_outputs.contains(&job_id)
        {
            cx.notify();
            return;
        }
        self.team_workbench
            .loading_job_outputs
            .insert(job_id.clone());
        let paths = self.team_workbench.paths.clone();
        cx.notify();

        cx.spawn(async move |this, cx| {
            let job_id_req = job_id.clone();
            let res = cx
                .background_executor()
                .spawn(async move {
                    let bin = paths.agent_team_bin.clone().ok_or_else(|| {
                        anyhow::anyhow!(crate::i18n::label("deerflow.team.missing"))
                    })?;
                    let tokens = load_tokens(&paths.tokens_path).unwrap_or_default();
                    let cli = TeamCliClient::new(bin, paths.config_path.clone(), tokens);
                    cli.job_result(&job_id_req)
                })
                .await;

            let _ = this.update(cx, |this, cx| {
                this.team_workbench.loading_job_outputs.remove(&job_id);
                if let Ok(detail) = res {
                    this.team_workbench.loading_job_outputs.remove(&detail.id);
                    this.team_workbench
                        .job_outputs
                        .insert(detail.id.clone(), detail);
                }
                cx.notify();
            });
        })
        .detach();
    }

    pub(super) fn team_toggle_step_output(&mut self, job_id: String, cx: &mut Context<Self>) {
        if !self.team_workbench.expanded_steps.insert(job_id.clone()) {
            self.team_workbench.expanded_steps.remove(&job_id);
            cx.notify();
            return;
        }
        self.team_ensure_step_output_loaded(job_id, cx);
    }

    pub(super) fn team_open_create_modal(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        let editor = TeamEditor::Create {
            request_id: format!("waku-{}", Uuid::new_v4()),
        };
        self.team_open_editor(editor, window, cx);
    }

    pub(super) fn team_open_edit_modal(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if let Some(team) = self.team_workbench.selected_team().cloned() {
            self.team_open_editor(TeamEditor::Edit(team), window, cx);
        }
    }

    fn team_open_editor(
        &mut self,
        editor: TeamEditor,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let tw = &mut self.team_workbench;
        if tw.busy() {
            return;
        }
        let (name, goal) = match &editor {
            TeamEditor::Create { .. } => (String::new(), String::new()),
            TeamEditor::Edit(team) => (team.name.clone(), team.goal.clone()),
        };
        tw.team_editor = Some(editor);
        tw.modal_error = None;
        tw.modal_team_name
            .update(cx, |i, cx| i.set_content(name, cx));
        tw.modal_team_goal
            .update(cx, |i, cx| i.set_content(goal, cx));
        let focus = tw.modal_team_name.read(cx).focus();
        self.team_workbench
            .modal_focus
            .enter(Some(focus), window, cx);
        cx.notify();
    }

    pub(super) fn team_modal_field_edited(&mut self, cx: &mut Context<Self>) {
        if self.team_workbench.modal_error.take().is_some() {
            cx.notify();
        }
    }

    pub(super) fn team_save_editor(&mut self, cx: &mut Context<Self>) {
        let Some(editor) = self.team_workbench.team_editor.clone() else {
            return;
        };
        let name = self
            .team_workbench
            .modal_team_name
            .read(cx)
            .content()
            .trim()
            .to_owned();
        if let Err(message) = validate_team_name(&name) {
            self.team_workbench.modal_error = Some(message);
            cx.notify();
            return;
        }
        let goal = self
            .team_workbench
            .modal_team_goal
            .read(cx)
            .content()
            .trim()
            .to_owned();
        if let TeamEditor::Edit(original) = &editor {
            let error = if self.team_workbench.selected_team() != Some(original) {
                Some(crate::i18n::label("deerflow.team.changed"))
            } else if goal.len() > MAX_TEAM_GOAL_CHARS * 2
                || goal.chars().count() > MAX_TEAM_GOAL_CHARS
            {
                Some(crate::i18n::label("deerflow.team.goal_long"))
            } else {
                None
            };
            if let Some(message) = error {
                self.team_workbench.modal_error = Some(message.to_owned());
                cx.notify();
                return;
            }
        }
        let Some(generation) = self.team_workbench.requests.begin(false) else {
            return;
        };
        let paths = self.team_workbench.paths.clone();
        self.team_workbench.modal_error = None;
        cx.notify();

        let creating = matches!(editor, TeamEditor::Create { .. });
        cx.spawn(async move |this, cx| {
            let res = cx
                .background_executor()
                .spawn(async move {
                    let bin = paths.agent_team_bin.clone().ok_or_else(|| {
                        anyhow::anyhow!(crate::i18n::label("deerflow.team.missing"))
                    })?;
                    let tokens = load_tokens(&paths.tokens_path).unwrap_or_default();
                    let cli = TeamCliClient::new(bin, paths.config_path.clone(), tokens);
                    match editor {
                        TeamEditor::Create { request_id } => cli.create_team(&name, &request_id),
                        TeamEditor::Edit(original) => cli.update_team(&original, &name, &goal),
                    }
                })
                .await;

            let _ = this.update(cx, |this, cx| {
                if !this.team_workbench.requests.finish(false, generation) {
                    return;
                }
                match res {
                    Ok(team) => {
                        this.team_workbench.team_editor = None;
                        this.team_workbench.modal_error = None;
                        let notice = if creating {
                            this.team_workbench.select_thread(team.id, None, cx);
                            tr!("deerflow.team.created", name = team.name)
                        } else {
                            tr!("deerflow.team.updated", name = team.name)
                        };
                        this.team_workbench.notice = Some(notice);
                        this.team_refresh_all(false, cx);
                    }
                    Err(err) => {
                        let message = tr!("deerflow.team.save_failed", err = err);
                        if this.team_workbench.team_editor.is_some() {
                            this.team_workbench.modal_error = Some(message);
                        } else {
                            this.team_workbench.error = Some(message);
                        }
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }

    /// Ask before deleting the selected team; deletion is permanent.
    pub(super) fn team_request_delete_team(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        let tw = &mut self.team_workbench;
        let Some((team_id, name)) = tw
            .selected_team()
            .map(|team| (team.id.clone(), team.name.clone()))
        else {
            return;
        };
        tw.confirm = Some(TeamConfirm::DeleteTeam { team_id, name });
        tw.modal_focus.enter(None, window, cx);
        cx.notify();
    }

    /// Ask before removing a member from the selected team.
    pub(super) fn team_request_remove_member(
        &mut self,
        member_id: String,
        name: String,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let tw = &mut self.team_workbench;
        let Some(team_id) = tw.selected_team_id.clone() else {
            return;
        };
        let action = TeamConfirm::RemoveMember {
            team_id,
            member_id,
            name,
        };
        if !action.is_current(tw) {
            return;
        }
        tw.confirm = Some(action);
        tw.modal_focus.enter(None, window, cx);
        cx.notify();
    }

    pub(super) fn team_confirm_pending_action(&mut self, cx: &mut Context<Self>) {
        let Some(confirm) = self.team_workbench.confirm.take() else {
            return;
        };
        if !self.team_page_open || !confirm.is_current(&self.team_workbench) {
            cx.notify();
            return;
        }
        match confirm {
            TeamConfirm::DeleteTeam { team_id, .. } => self.team_delete_team(team_id, cx),
            TeamConfirm::RemoveMember {
                team_id, member_id, ..
            } => {
                let tw = &mut self.team_workbench;
                tw.modal_focus.return_to(tw.composer_input.read(cx).focus());
                self.team_remove_member(team_id, member_id, cx);
            }
        }
        cx.notify();
    }

    fn team_delete_team(&mut self, team_id: String, cx: &mut Context<Self>) {
        let Some(generation) = self.team_workbench.requests.begin(false) else {
            return;
        };
        let paths = self.team_workbench.paths.clone();
        self.team_workbench.error = None;
        cx.notify();

        cx.spawn(async move |this, cx| {
            let res = cx
                .background_executor()
                .spawn(async move {
                    let bin = paths.agent_team_bin.clone().ok_or_else(|| {
                        anyhow::anyhow!(crate::i18n::label("deerflow.team.missing"))
                    })?;
                    let tokens = load_tokens(&paths.tokens_path).unwrap_or_default();
                    let cli = TeamCliClient::new(bin, paths.config_path.clone(), tokens);
                    cli.delete_team(&team_id)
                })
                .await;

            let _ = this.update(cx, |this, cx| {
                if !this.team_workbench.requests.finish(false, generation) {
                    return;
                }
                match res {
                    Ok(()) => {
                        this.team_workbench.select_thread(String::new(), None, cx);
                        this.team_workbench.selected_team_id = None;
                        this.team_workbench.team_detail = None;
                        this.team_workbench.selected_task_root = None;
                        this.team_workbench.task_snapshot = None;
                        this.team_workbench.notice =
                            Some(crate::i18n::label("deerflow.team.deleted").to_owned());
                        this.team_refresh_all(false, cx);
                    }
                    Err(err) => {
                        this.team_workbench.error =
                            Some(tr!("deerflow.team.delete_failed", err = err));
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }

    /// Opens the add-member dialog. `profile` preselects a node (from the
    /// onboarding card) and prefills a unique member name derived from it.
    pub(super) fn team_open_add_member_modal(
        &mut self,
        profile: Option<String>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.team_workbench.profiles.is_empty() {
            self.open_settings_page(SettingsPage::Team, cx);
            return;
        }
        let Some(team) = self.team_workbench.selected_team() else {
            return;
        };
        self.team_workbench.add_member_team_id = Some(team.id.clone());
        self.team_workbench.modal_error = None;
        let default_name = profile.as_deref().map(|base| {
            let members = self.team_workbench.active_members();
            unique_member_name(base, members.iter().map(|m| m.name.as_str()))
        });
        self.team_workbench.modal_member_name.update(cx, |i, cx| {
            i.clear(cx);
            if let Some(name) = default_name {
                i.set_content(name, cx);
            }
        });
        self.team_workbench
            .modal_member_desc
            .update(cx, |i, cx| i.clear(cx));
        let known = |name: &str| self.team_workbench.profiles.iter().any(|p| p.name == name);
        if let Some(profile) = profile.filter(|p| known(p)) {
            self.team_workbench.modal_member_profile = Some(profile);
        } else if self
            .team_workbench
            .modal_member_profile
            .as_deref()
            .is_none_or(|p| !known(p))
        {
            self.team_workbench.modal_member_profile =
                self.team_workbench.profiles.first().map(|p| p.name.clone());
        }
        let focus = self.team_workbench.modal_member_name.read(cx).focus();
        self.team_workbench.modal_focus.enter(Some(focus), window, cx);
        cx.notify();
    }

    pub(super) fn team_add_member(&mut self, cx: &mut Context<Self>) {
        self.team_workbench.discard_stale_team_modals();
        let Some(team_id) = self.team_workbench.add_member_team_id.clone() else {
            cx.notify();
            return;
        };
        if !self.team_page_open {
            return;
        }
        let name = self
            .team_workbench
            .modal_member_name
            .read(cx)
            .content()
            .trim()
            .to_owned();
        let local_error = {
            let members = self.team_workbench.active_members();
            if name.is_empty() {
                Some(crate::i18n::label("deerflow.team.member_required").to_owned())
            } else if members.len() >= MAX_TEAM_MEMBERS {
                Some(tr!(
                    "deerflow.team.limit",
                    MAX_TEAM_MEMBERS = MAX_TEAM_MEMBERS
                ))
            } else if members
                .iter()
                .any(|m| m.name.to_lowercase() == name.to_lowercase())
            {
                Some(tr!("deerflow.team.duplicate", name = name))
            } else if self.team_workbench.modal_member_profile.is_none() {
                Some(crate::i18n::label("deerflow.team.select_node").to_owned())
            } else {
                None
            }
        };
        if let Some(message) = local_error {
            self.team_workbench.modal_error = Some(message);
            cx.notify();
            return;
        }
        let Some(profile) = self.team_workbench.modal_member_profile.clone() else {
            return;
        };
        let desc = self
            .team_workbench
            .modal_member_desc
            .read(cx)
            .content()
            .trim()
            .to_owned();
        let spec = if desc.is_empty() {
            format!("{name}={profile}")
        } else {
            format!("{name}={profile}:{desc}")
        };
        let Some(generation) = self.team_workbench.requests.begin(false) else {
            return;
        };
        let paths = self.team_workbench.paths.clone();
        self.team_workbench.modal_error = None;
        cx.notify();

        cx.spawn(async move |this, cx| {
            let res = cx
                .background_executor()
                .spawn(async move {
                    let bin = paths.agent_team_bin.clone().ok_or_else(|| {
                        anyhow::anyhow!(crate::i18n::label("deerflow.team.missing"))
                    })?;
                    let tokens = load_tokens(&paths.tokens_path).unwrap_or_default();
                    let cli = TeamCliClient::new(bin, paths.config_path.clone(), tokens);
                    cli.add_member(&team_id, &spec)
                })
                .await;

            let _ = this.update(cx, |this, cx| {
                if !this.team_workbench.requests.finish(false, generation) {
                    return;
                }
                match res {
                    Ok(added) => {
                        this.team_workbench.add_member_team_id = None;
                        this.team_workbench.modal_error = None;
                        this.team_workbench.notice =
                            Some(tr!("deerflow.team.member_added", name = added.member.name));
                        this.team_refresh_all(false, cx);
                    }
                    Err(err) => {
                        // Only surface the error if the dialog is still up.
                        let message = tr!("deerflow.team.add_failed", err = err);
                        if this.team_workbench.add_member_team_id.is_some() {
                            this.team_workbench.modal_error = Some(message);
                        } else {
                            this.team_workbench.error = Some(message);
                        }
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }

    fn team_remove_member(&mut self, team_id: String, member_id: String, cx: &mut Context<Self>) {
        let Some(generation) = self.team_workbench.requests.begin(false) else {
            return;
        };
        let paths = self.team_workbench.paths.clone();
        self.team_workbench.error = None;
        cx.notify();

        cx.spawn(async move |this, cx| {
            let res = cx
                .background_executor()
                .spawn(async move {
                    let bin = paths.agent_team_bin.clone().ok_or_else(|| {
                        anyhow::anyhow!(crate::i18n::label("deerflow.team.missing"))
                    })?;
                    let tokens = load_tokens(&paths.tokens_path).unwrap_or_default();
                    let cli = TeamCliClient::new(bin, paths.config_path.clone(), tokens);
                    cli.remove_member(&team_id, &member_id)
                })
                .await;

            let _ = this.update(cx, |this, cx| {
                if !this.team_workbench.requests.finish(false, generation) {
                    return;
                }
                match res {
                    Ok(removed) => {
                        this.team_workbench.notice =
                            Some(tr!("deerflow.team.member_removed", name = removed.name));
                        this.team_refresh_all(false, cx);
                    }
                    Err(err) => {
                        this.team_workbench.error =
                            Some(tr!("deerflow.team.remove_failed", err = err));
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }

    pub(super) fn team_load_config_editor(&mut self, cx: &mut Context<Self>) {
        self.team_workbench.token_revealed = false;
        self.team_workbench
            .prof_token_value
            .update(cx, |i, cx| i.set_masked(true, cx));
        let Some(request) = self.team_workbench.config_editor.begin_load() else {
            return;
        };
        self.team_workbench.error = None;
        self.team_workbench.notice = None;
        let paths = self.team_workbench.paths.clone();
        let supervisor = self.team_workbench.supervisor.clone();
        cx.notify();
        cx.spawn(async move |this, cx| {
            let loaded: anyhow::Result<_> = cx
                .background_executor()
                .spawn(async move {
                    paths.ensure_initialized()?;
                    let doc = TeamConfigDoc::load(&paths.config_path)?;
                    let tokens = load_tokens(&paths.tokens_path)?;
                    if let Some(bin) = paths.agent_team_bin.as_ref() {
                        if let Ok(index) = TeamCliClient::new(
                            bin.clone(),
                            paths.config_path.clone(),
                            tokens.clone(),
                        )
                        .thread_index()
                        {
                            supervisor.observe_service(index.running);
                        }
                    }
                    let (serve_state, serve_logs) = supervisor.snapshot();
                    Ok((doc, tokens, serve_state, serve_logs))
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                if this.settings_page != Some(SettingsPage::Team) {
                    return;
                }
                let error = loaded.as_ref().err().map(|err| format!("{err:#}"));
                if !this.team_workbench.config_editor.finish_load(request, error) {
                    return;
                }
                if let Ok((doc, tokens, state, logs)) = loaded {
                    this.team_workbench.config_doc = doc;
                    this.team_workbench.config_tokens = tokens;
                    this.team_workbench.serve_state = state;
                    this.team_workbench.serve_logs = logs;
                    this.sync_config_drawer_inputs(cx);
                }
                cx.notify();
            });
        })
        .detach();
    }

    fn sync_config_drawer_inputs(&mut self, cx: &mut Context<Self>) {
        let doc = &self.team_workbench.config_doc;
        let listen = doc.mcp_listen.clone();
        let mcp_url = doc.mcp_url.clone();
        let max_active = doc.max_active.filter(|v| *v != 0).unwrap_or(4).to_string();
        self.team_workbench
            .cfg_mcp_listen
            .update(cx, |i, cx| i.set_content(listen, cx));
        self.team_workbench
            .cfg_mcp_url
            .update(cx, |i, cx| i.set_content(mcp_url, cx));
        self.team_workbench
            .cfg_max_active
            .update(cx, |i, cx| i.set_content(max_active, cx));

        let first_name = doc.profiles.keys().next().cloned();
        let selected = self
            .team_workbench
            .selected_profile_name
            .clone()
            .filter(|n| doc.profiles.contains_key(n))
            .or(first_name);
        if let Some(name) = selected {
            self.load_profile_into_editor(&name, cx);
        } else {
            self.team_start_new_profile(false, cx);
        }
    }

    pub(super) fn load_profile_into_editor(&mut self, name: &str, cx: &mut Context<Self>) {
        let Some(prof) = self.team_workbench.config_doc.profiles.get(name).cloned() else {
            return;
        };
        self.team_workbench.selected_profile_name = Some(prof.name.clone());
        self.team_workbench.profile_mode_remote = prof.is_remote();
        self.team_workbench.prof_permission = if prof.permission.trim().is_empty() {
            "ask".to_owned()
        } else {
            prof.permission.clone()
        };
        let token_secret = if prof.token_env.trim().is_empty() {
            String::new()
        } else {
            self.team_workbench
                .config_tokens
                .get(prof.token_env.trim())
                .cloned()
                .unwrap_or_default()
        };
        self.team_workbench
            .prof_name
            .update(cx, |i, cx| i.set_content(prof.name, cx));
        self.team_workbench
            .prof_desc
            .update(cx, |i, cx| i.set_content(prof.description, cx));
        self.team_workbench
            .prof_workspace
            .update(cx, |i, cx| i.set_content(prof.workspace, cx));
        self.team_workbench
            .prof_desktop_root
            .update(cx, |i, cx| i.set_content(prof.desktop_root, cx));
        self.team_workbench
            .prof_bridge
            .update(cx, |i, cx| i.set_content(prof.bridge, cx));
        self.team_workbench
            .prof_remote_url
            .update(cx, |i, cx| i.set_content(prof.remote_url, cx));
        self.team_workbench
            .prof_token_env
            .update(cx, |i, cx| i.set_content(prof.token_env, cx));
        self.team_workbench
            .prof_token_value
            .update(cx, |i, cx| i.set_content(token_secret, cx));
        self.team_workbench
            .prof_mcp_url
            .update(cx, |i, cx| i.set_content(prof.mcp_url, cx));
        cx.notify();
    }

    pub(super) fn team_start_new_profile(&mut self, remote: bool, cx: &mut Context<Self>) {
        self.team_workbench.selected_profile_name = None;
        self.team_workbench.profile_mode_remote = remote;
        self.team_workbench.prof_permission = "ask".to_owned();
        let suggest = if remote {
            format!(
                "worker-{}",
                self.team_workbench.config_doc.profiles.len() + 1
            )
        } else {
            format!(
                "local-{}",
                self.team_workbench.config_doc.profiles.len() + 1
            )
        };
        let ws = self
            .team_workbench
            .paths
            .default_workspace
            .to_string_lossy()
            .replace('\\', "/");
        self.team_workbench
            .prof_name
            .update(cx, |i, cx| i.set_content(suggest, cx));
        self.team_workbench.prof_desc.update(cx, |i, cx| {
            i.set_content(
                if remote {
                    crate::i18n::label("deerflow.team.remote_node").to_owned()
                } else {
                    crate::i18n::label("deerflow.team.local_node").to_owned()
                },
                cx,
            )
        });
        self.team_workbench.prof_workspace.update(cx, |i, cx| {
            i.set_content(if remote { String::new() } else { ws }, cx)
        });
        self.team_workbench
            .prof_desktop_root
            .update(cx, |i, cx| i.clear(cx));
        self.team_workbench
            .prof_bridge
            .update(cx, |i, cx| i.clear(cx));
        self.team_workbench.prof_remote_url.update(cx, |i, cx| {
            i.set_content(
                if remote {
                    "http://192.168.1.50:8765".to_owned()
                } else {
                    String::new()
                },
                cx,
            )
        });
        self.team_workbench.prof_token_env.update(cx, |i, cx| {
            i.set_content(
                if remote {
                    "TEAM_NODE_TOKEN".to_owned()
                } else {
                    String::new()
                },
                cx,
            )
        });
        self.team_workbench
            .prof_token_value
            .update(cx, |i, cx| i.clear(cx));
        self.team_workbench
            .prof_mcp_url
            .update(cx, |i, cx| i.clear(cx));
        cx.notify();
    }

    pub(super) fn team_delete_profile(&mut self, name: &str, cx: &mut Context<Self>) {
        self.team_workbench.config_doc.profiles.remove(name);
        if self.team_workbench.selected_profile_name.as_deref() == Some(name) {
            self.team_workbench.selected_profile_name = self
                .team_workbench
                .config_doc
                .profiles
                .keys()
                .next()
                .cloned();
            if let Some(next) = self.team_workbench.selected_profile_name.clone() {
                self.load_profile_into_editor(&next, cx);
            } else {
                // Do not add the removed profile back when saving the empty draft.
                self.team_start_new_profile(false, cx);
                self.team_workbench
                    .prof_name
                    .update(cx, |i, cx| i.clear(cx));
                self.team_workbench.notice =
                    Some(crate::i18n::label("deerflow.team.no_nodes").to_owned());
            }
        }
        cx.notify();
    }

    pub(super) fn team_save_config(&mut self, restart_serve: bool, cx: &mut Context<Self>) {
        if self.settings_page != Some(SettingsPage::Team)
            || self.team_workbench.config_editor != ConfigEditor::Ready
            || self.team_workbench.busy()
        {
            return;
        }
        let mut doc = self.team_workbench.config_doc.clone();
        let original_tokens = self.team_workbench.config_tokens.clone();
        let mut tokens = original_tokens.clone();

        doc.mcp_listen = self
            .team_workbench
            .cfg_mcp_listen
            .read(cx)
            .content()
            .trim()
            .to_owned();
        doc.mcp_url = self
            .team_workbench
            .cfg_mcp_url
            .read(cx)
            .content()
            .trim()
            .to_owned();
        let max_raw = self
            .team_workbench
            .cfg_max_active
            .read(cx)
            .content()
            .trim()
            .to_owned();
        if !max_raw.is_empty() {
            match max_raw.parse::<i64>() {
                Ok(4) if matches!(doc.max_active, None | Some(0)) => {}
                Ok(v) if v > 0 => doc.max_active = Some(v),
                _ => {
                    self.team_workbench.error =
                        Some(crate::i18n::label("deerflow.team.concurrency").to_owned());
                    cx.notify();
                    return;
                }
            }
        }

        let prof_name = self
            .team_workbench
            .prof_name
            .read(cx)
            .content()
            .trim()
            .to_owned();
        if !prof_name.is_empty() {
            let mut profile = self
                .team_workbench
                .selected_profile_name
                .as_ref()
                .and_then(|old| doc.profiles.get(old))
                .cloned()
                .unwrap_or_default();
            profile.name = prof_name.clone();
            profile.description = self
                .team_workbench
                .prof_desc
                .read(cx)
                .content()
                .trim()
                .to_owned();
            profile.workspace = self
                .team_workbench
                .prof_workspace
                .read(cx)
                .content()
                .trim()
                .to_owned();
            profile.permission = self.team_workbench.prof_permission.clone();
            profile.mcp_url = self
                .team_workbench
                .prof_mcp_url
                .read(cx)
                .content()
                .trim()
                .to_owned();
            profile.bridge = self
                .team_workbench
                .prof_bridge
                .read(cx)
                .content()
                .trim()
                .to_owned();
            if self.team_workbench.profile_mode_remote {
                if let Err(err) = profile.configure_remote(
                    self.team_workbench.prof_remote_url.read(cx).content(),
                    self.team_workbench.paths.deerflow_acp_bin.as_deref(),
                ) {
                    self.team_workbench.error = Some(err.to_string());
                    cx.notify();
                    return;
                }
                profile.token_env = self
                    .team_workbench
                    .prof_token_env
                    .read(cx)
                    .content()
                    .trim()
                    .to_owned();
                let secret = self
                    .team_workbench
                    .prof_token_value
                    .read(cx)
                    .content()
                    .to_owned();
                if !profile.token_env.is_empty() && !secret.is_empty() {
                    tokens.insert(profile.token_env.clone(), secret);
                }
            } else {
                profile.desktop_root = self
                    .team_workbench
                    .prof_desktop_root
                    .read(cx)
                    .content()
                    .trim()
                    .to_owned();
                profile.remote_url.clear();
                if !profile.args.iter().any(|arg| arg == "--remote") {
                    profile.token_env.clear();
                }
            }
            if let Err(err) = doc.put_profile(
                self.team_workbench.selected_profile_name.as_deref(),
                profile,
            ) {
                self.team_workbench.error = Some(err.to_string());
                cx.notify();
                return;
            }
        }
        if restart_serve && doc.profiles.is_empty() {
            self.team_workbench.error =
                Some(crate::i18n::label("deerflow.team.start_requires_node").to_owned());
            cx.notify();
            return;
        }

        let Some(generation) = self.team_workbench.requests.begin(false) else {
            return;
        };
        let paths = self.team_workbench.paths.clone();
        let supervisor = self.team_workbench.supervisor.clone();
        self.team_workbench.config_editor = ConfigEditor::Saving;
        self.team_workbench.error = None;
        self.team_workbench.notice = None;
        cx.notify();

        cx.spawn(async move |this, cx| {
            let res: anyhow::Result<_> = cx
                .background_executor()
                .spawn(async move {
                    let bin = paths.agent_team_bin.as_ref().ok_or_else(|| {
                        anyhow::anyhow!(crate::i18n::label("deerflow.team.cannot_validate"))
                    })?;
                    let mut restore_service = false;
                    let saved = config_save::save_checked(
                        &paths,
                        &doc,
                        &original_tokens,
                        &tokens,
                        |path| {
                            TeamCliClient::new(bin.clone(), path.to_owned(), tokens.clone())
                                .validate_config()
                        },
                        || {
                            if !restart_serve {
                                return Ok(());
                            }
                            let state = supervisor.snapshot().0;
                            if matches!(state, ServeState::RunningExternal) {
                                return Ok(());
                            }
                            restore_service = matches!(state, ServeState::RunningManaged { .. });
                            supervisor.restart(bin, &paths.config_path, &tokens)?;
                            std::thread::sleep(Duration::from_millis(350));
                            if let ServeState::Failed(reason) = supervisor.snapshot().0 {
                                anyhow::bail!("{reason}");
                            }
                            Ok(())
                        },
                    );
                    // Only restore a service we stopped, and only when both
                    // on-disk inputs still match the previous configuration.
                    if let Err(save_error) = &saved
                        && restore_service
                        && std::fs::read_to_string(&paths.config_path).ok().as_deref()
                            == doc.original_text()
                        && load_tokens(&paths.tokens_path).is_ok_and(|t| t == original_tokens)
                        && let Err(err) = supervisor.start(bin, &paths.config_path, &original_tokens)
                    {
                        anyhow::bail!(tr!(
                            "deerflow.team.restore_failed",
                            save_error = format!("{:#}", save_error),
                            err = format!("{:#}", err)
                        ));
                    }
                    let (saved_doc, profiles) = saved?;
                    Ok((saved_doc, tokens, supervisor.snapshot(), profiles))
                })
                .await;

            let _ = this.update(cx, |this, cx| {
                if !this.team_workbench.requests.finish(false, generation) {
                    return;
                }
                this.team_workbench.config_editor = ConfigEditor::Ready;
                match res {
                    Ok((saved_doc, saved_tokens, (serve_state, serve_logs), profiles)) => {
                        this.team_workbench.config_doc = saved_doc;
                        this.team_workbench.config_tokens = saved_tokens;
                        if !prof_name.is_empty() {
                            this.team_workbench.selected_profile_name = Some(prof_name);
                        }
                        this.team_workbench.serve_state = serve_state;
                        this.team_workbench.serve_logs = serve_logs;
                        this.team_workbench.profiles = profiles;
                        this.team_workbench.notice = Some(
                            if matches!(
                                this.team_workbench.serve_state,
                                ServeState::RunningExternal
                            ) {
                                crate::i18n::label("deerflow.team.saved_external").to_owned()
                            } else if restart_serve {
                                crate::i18n::label("deerflow.team.restarted").to_owned()
                            } else {
                                crate::i18n::label("deerflow.team.validated").to_owned()
                            },
                        );
                        if let Some(mut old) = this.team_workbench.event_stream.take() {
                            old.stop();
                        }
                        this.team_workbench.event_stream_connected = false;
                        this.kick_team_event_stream(cx);
                        this.team_refresh_all(false, cx);
                    }
                    Err(err) => {
                        this.team_workbench.error = Some(format!("{err:#}"));
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn unique_member_name_skips_taken_names_case_insensitively() {
        assert_eq!(unique_member_name("desktop", []), "desktop");
        assert_eq!(unique_member_name("desktop", ["worker"]), "desktop");
        assert_eq!(unique_member_name("desktop", ["Desktop"]), "desktop-2");
        assert_eq!(
            unique_member_name("desktop", ["desktop", "DESKTOP-2"]),
            "desktop-3"
        );
    }

    #[test]
    fn team_name_validation_matches_backend_limits() {
        assert!(validate_team_name("  ").is_err());
        assert!(validate_team_name("研发").is_ok());
        assert!(validate_team_name(&"a".repeat(80)).is_ok());
        assert!(validate_team_name(&"a".repeat(81)).is_err());
        assert!(validate_team_name(&"团".repeat(53)).is_ok());
        assert!(validate_team_name(&"团".repeat(54)).is_err());
    }

    #[gpui::test]
    fn history_needs_explicit_participants_after_removal(cx: &mut gpui::TestAppContext) {
        cx.add_empty_window().update(|window, cx| {
            let mut tw = TeamWorkbench::new(window, cx);
            let team = TeamInfo { id: "team".into(), ..Default::default() };
            tw.selected_team_id = Some(team.id.clone());
            tw.selected_task_root = Some("thread".into());
            tw.team_detail = Some(TeamShowResponse {
                team,
                members: vec![
                    client::MemberInfo {
                        id: "old".into(),
                        name: "previous".into(),
                        removed: true,
                        ..Default::default()
                    },
                    client::MemberInfo {
                        id: "current".into(),
                        name: "dev".into(),
                        ..Default::default()
                    },
                ],
                ..Default::default()
            });
            // A coordinator that asked for clarification can have no public steps.
            tw.work.timeline.push(serde_json::from_str(
                r#"{"id":"t1","body":"draft","memberIds":["old","current"],"status":"needs_reply","steps":[]}"#,
            ).unwrap());
            tw.composer_input.update(cx, |input, cx| input.set_content("继续", cx));
            assert!(tw.needs_reselection());
            assert!(tw.participants(cx).is_err());
            tw.composer_input.update(cx, |input, cx| input.set_content("@dev 继续", cx));
            assert_eq!(tw.participants(cx).unwrap(), ["current"]);
            tw.work.timeline[0].member_ids = vec!["current".into()];
            tw.composer_input.update(cx, |input, cx| input.set_content("继续", cx));
            assert!(!tw.needs_reselection());
            assert!(tw.participants(cx).unwrap().is_empty());
            tw.team_detail.as_mut().unwrap().members[1].removed = true;
            assert!(tw.participants(cx).is_err());
        });
    }

    #[gpui::test]
    fn editing_is_scoped_to_the_selected_team(cx: &mut gpui::TestAppContext) {
        cx.add_empty_window().update(|window, cx| {
            let mut tw = TeamWorkbench::new(window, cx);
            let team = TeamInfo {
                id: "alpha".into(),
                ..Default::default()
            };
            tw.selected_team_id = Some(team.id.clone());
            tw.teams.push(team.clone());
            tw.team_editor = Some(TeamEditor::Edit(team));
            tw.discard_stale_team_modals();
            assert!(tw.modal_open());
            tw.modal_error = Some("stale".into());
            tw.selected_team_id = None;
            tw.discard_stale_team_modals();
            assert!(!tw.modal_open());
            assert!(tw.modal_error.is_none());
        });
    }

    #[gpui::test]
    fn member_confirmation_requires_the_original_active_member(cx: &mut gpui::TestAppContext) {
        cx.add_empty_window().update(|window, cx| {
            let mut tw = TeamWorkbench::new(window, cx);
            let team = TeamInfo {
                id: "alpha".into(),
                ..Default::default()
            };
            tw.selected_team_id = Some(team.id.clone());
            tw.teams.push(team.clone());
            let member = client::MemberInfo {
                team_id: team.id.clone(),
                id: "m1".into(),
                name: "worker".into(),
                ..Default::default()
            };
            tw.team_detail = Some(TeamShowResponse {
                team,
                members: vec![member.clone()],
                ..Default::default()
            });
            let remove = TeamConfirm::RemoveMember {
                team_id: member.team_id,
                member_id: member.id,
                name: member.name,
            };
            tw.confirm = Some(remove.clone());
            tw.discard_stale_team_modals();
            assert_eq!(tw.confirm.as_ref(), Some(&remove));

            tw.team_detail.as_mut().unwrap().members[0].removed = true;
            tw.discard_stale_team_modals();
            assert!(tw.confirm.is_none());
            let row = &mut tw.team_detail.as_mut().unwrap().members[0];
            row.removed = false;
            row.id = "m2".into();
            assert!(!remove.is_current(&tw));
            tw.teams.push(TeamInfo {
                id: "beta".into(),
                ..Default::default()
            });
            tw.selected_team_id = Some("beta".into());
            tw.team_detail.as_mut().unwrap().members[0].id = "m1".into();
            assert!(!remove.is_current(&tw));
        });
    }

    #[gpui::test]
    fn team_modals_expire_on_switch_or_refresh_fallback(cx: &mut gpui::TestAppContext) {
        cx.add_empty_window().update(|window, cx| {
            let mut tw = TeamWorkbench::new(window, cx);
            for id in ["alpha", "beta"] {
                tw.teams.push(TeamInfo {
                    id: id.into(),
                    name: id.into(),
                    ..Default::default()
                });
            }
            tw.selected_team_id = Some("alpha".into());
            tw.confirm = Some(TeamConfirm::DeleteTeam {
                team_id: "alpha".into(),
                name: "alpha".into(),
            });
            tw.discard_stale_team_modals();
            assert!(tw.confirm.is_some());
            tw.select_thread("beta".into(), None, cx);
            assert!(tw.confirm.is_none());

            tw.add_member_team_id = Some("beta".into());
            tw.discard_stale_team_modals();
            assert!(tw.add_member_team_id.is_some());
            assert_eq!(tw.modal_fallback_focus().as_ref(), Some(&tw.modal_focus.cancel));
            tw.selected_team_id = Some("alpha".into());
            tw.discard_stale_team_modals();
            assert!(tw.add_member_team_id.is_none());
            assert!(tw.modal_fallback_focus().is_none());
        });
    }

    #[test]
    fn only_the_latest_successful_config_load_enables_saving() {
        let mut editor = ConfigEditor::default();
        let first = editor.begin_load().unwrap();
        let second = editor.begin_load().unwrap();
        assert!(!editor.finish_load(first, None));
        assert!(editor == ConfigEditor::Loading(second));
        assert!(editor.finish_load(second, Some("bad TOML".into())));
        assert!(!editor.finish_load(first, None));
        assert!(matches!(editor, ConfigEditor::Failed(_)));

        let retry = editor.begin_load().unwrap();
        assert!(editor.finish_load(retry, None));
        assert!(editor == ConfigEditor::Ready);
        let reopen = editor.begin_load().unwrap();
        assert!(editor != ConfigEditor::Ready);
        assert!(!editor.finish_load(retry, None));
        assert!(editor.finish_load(reopen, None));
        editor = ConfigEditor::Saving;
        assert!(editor.begin_load().is_none());
    }

    #[test]
    fn team_composer_action_state_covers_send_preparing_stop_stopping() {
        assert_eq!(
            team_composer_action_state(TeamPendingOp::None, false, false),
            TeamComposerAction::Send
        );
        assert_eq!(
            team_composer_action_state(TeamPendingOp::Refresh, false, false),
            TeamComposerAction::Send
        );
        assert_eq!(
            team_composer_action_state(TeamPendingOp::Submitting, false, false),
            TeamComposerAction::Preparing
        );
        assert_eq!(
            team_composer_action_state(TeamPendingOp::None, true, false),
            TeamComposerAction::Stop
        );
        assert_eq!(
            team_composer_action_state(TeamPendingOp::Refresh, true, false),
            TeamComposerAction::Stop
        );
        assert_eq!(
            team_composer_action_state(TeamPendingOp::Stopping, true, false),
            TeamComposerAction::Stopping
        );
        assert_eq!(
            team_composer_action_state(TeamPendingOp::None, true, true),
            TeamComposerAction::Stopping
        );
    }

    #[test]
    fn stopping_preempts_refresh_but_not_submitting_or_other() {
        let mut req = TeamRequests::default();
        let refresh_gen = req.begin_op(false, TeamPendingOp::Refresh).unwrap();
        assert_eq!(req.action_op, TeamPendingOp::Refresh);
        assert!(req.begin_op(false, TeamPendingOp::Refresh).is_none());

        let stop_gen = req.begin_op(false, TeamPendingOp::Stopping).unwrap();
        assert_ne!(stop_gen, refresh_gen);
        assert_eq!(req.action_op, TeamPendingOp::Stopping);
        assert!(!req.finish(false, refresh_gen));
        assert_eq!(req.action_op, TeamPendingOp::Stopping);
        assert!(req.finish(false, stop_gen));
        assert_eq!(req.action_op, TeamPendingOp::None);

        let submit_gen = req.begin_op(false, TeamPendingOp::Submitting).unwrap();
        assert!(req.begin_op(false, TeamPendingOp::Stopping).is_none());
        assert!(req.finish(false, submit_gen));

        let other_gen = req.begin_op(false, TeamPendingOp::Other).unwrap();
        assert!(req.begin_op(false, TeamPendingOp::Stopping).is_none());
        assert!(req.finish(false, other_gen));
    }

    #[test]
    fn team_escape_stop_requires_matching_second_press_before_expiry() {
        let mut conf = TeamEscapeStopConfirmation::default();
        let target = TeamEscapeStopTarget {
            root: "root-1".into(),
            turn_id: "turn-1".into(),
        };
        let other = TeamEscapeStopTarget {
            root: "root-1".into(),
            turn_id: "turn-2".into(),
        };
        let t0 = Instant::now();
        let arm = match conf.press(target.clone(), t0) {
            TeamEscapeStopPress::Arm(arm) => arm,
            TeamEscapeStopPress::Stop => panic!("first press should arm"),
        };
        assert!(conf.is_armed_for(&target, t0 + Duration::from_millis(500)));
        assert!(!conf.is_armed_for(&other, t0 + Duration::from_millis(500)));

        // Different turn re-arms rather than stopping.
        assert!(matches!(
            conf.press(other.clone(), t0 + Duration::from_millis(600)),
            TeamEscapeStopPress::Arm(_)
        ));
        assert!(matches!(
            conf.press(other, t0 + Duration::from_millis(700)),
            TeamEscapeStopPress::Stop
        ));

        // Expiry clears matching arm.
        let arm2 = match conf.press(target.clone(), t0 + Duration::from_secs(1)) {
            TeamEscapeStopPress::Arm(a) => a,
            TeamEscapeStopPress::Stop => panic!("should arm again"),
        };
        assert!(!conf.expire(arm));
        assert!(conf.expire(arm2));
        assert!(!conf.is_armed_for(&target, t0 + Duration::from_secs(1)));
    }

    #[test]
    fn process_drawer_mode_docks_when_wide_and_overlays_when_narrow() {
        assert_eq!(
            team_process_drawer_mode(false, 1200.0),
            ProcessDrawerMode::Closed
        );
        assert_eq!(
            team_process_drawer_mode(true, 900.0),
            ProcessDrawerMode::Docked(PROCESS_DRAWER_WIDTH)
        );
        assert_eq!(
            team_process_drawer_mode(true, 1200.0),
            ProcessDrawerMode::Docked(PROCESS_DRAWER_WIDTH)
        );
        assert_eq!(
            team_process_drawer_mode(true, 899.0),
            ProcessDrawerMode::Overlay(PROCESS_DRAWER_WIDTH)
        );
        assert_eq!(
            team_process_drawer_mode(true, 600.0),
            ProcessDrawerMode::Overlay(PROCESS_DRAWER_WIDTH)
        );
        assert_eq!(
            team_process_drawer_mode(true, 300.0),
            ProcessDrawerMode::Overlay(PROCESS_DRAWER_OVERLAY_MIN_WIDTH)
        );
    }

    #[test]
    fn single_step_auto_expand_only_triggers_for_one_step() {
        let mut task = TaskInfo::default();
        assert_eq!(single_step_auto_expand_id(&task), None);

        task.steps.push(client::TaskStep {
            id: "step-1".into(),
            ..Default::default()
        });
        assert_eq!(single_step_auto_expand_id(&task).as_deref(), Some("step-1"));

        task.steps.push(client::TaskStep {
            id: "step-2".into(),
            ..Default::default()
        });
        assert_eq!(single_step_auto_expand_id(&task), None);
    }

    #[test]
    fn tool_call_view_helpers_format_status_duration_and_summary() {
        assert_eq!(view::tool_call_status_label("completed", ""), "Succeeded");
        assert_eq!(view::tool_call_status_label("in_progress", ""), "Running");
        assert_eq!(view::tool_call_status_label("pending", ""), "Waiting");
        assert_eq!(view::tool_call_status_label("failed", ""), "Failed");
        assert_eq!(
            view::tool_call_status_label("failed", "not_executed"),
            crate::i18n::label("deerflow.receipts.not_executed")
        );
        assert_eq!(
            view::tool_call_status_label("failed", "uncertain"),
            crate::i18n::label("deerflow.channels.needs_review")
        );

        assert_eq!(
            view::format_tool_duration("2026-12-12T00:00:00.000Z", "2026-12-12T00:00:00.250Z")
                .as_deref(),
            Some("250ms")
        );
        assert_eq!(
            view::format_tool_duration("2026-12-12T00:00:00Z", "2026-12-12T00:00:02.400Z")
                .as_deref(),
            Some("2.4s")
        );
        assert_eq!(
            view::format_tool_duration("2026-12-12T00:00:00Z", "2026-12-12T00:01:05Z").as_deref(),
            Some("1m 5s")
        );

        let calls = vec![
            ToolCallInfo {
                call_id: "c1".into(),
                name: "read_file".into(),
                status: "completed".into(),
                ..Default::default()
            },
            ToolCallInfo {
                call_id: "c2".into(),
                name: "bash".into(),
                status: "failed".into(),
                ..Default::default()
            },
        ];
        assert_eq!(
            view::tool_calls_summary_label(&calls).as_deref(),
            Some("Tools · 2 · 1 failed")
        );
        let running = vec![ToolCallInfo {
            call_id: "c1".into(),
            name: "bash".into(),
            status: "in_progress".into(),
            ..Default::default()
        }];
        assert_eq!(
            view::tool_calls_summary_label(&running).as_deref(),
            Some("Tools · 1 · Running")
        );
    }

    #[test]
    fn merge_live_tool_calls_preserves_fresher_running_calls_and_prunes_terminal() {
        let mut timeline = vec![client::Turn {
            id: "r1".into(),
            member_ids: vec!["m1".into()],
            body: "go".into(),
            status: "running".into(),
            planning: false,
            planning_since: String::new(),
            wait_reason: String::new(),
            note: String::new(),
            steps: vec![Stage {
                member_id: "m1".into(),
                index: 0,
                coordinating: false,
                restart_profile: String::new(),
                can_skip: true,
                status: "running".into(),
                attempt: 1,
                error: String::new(),
                task: Some(TaskInfo {
                    root: "j1".into(),
                    status: "running".into(),
                    steps: vec![
                        client::TaskStep {
                            id: "j1".into(),
                            status: "running".into(),
                            ..Default::default()
                        },
                        client::TaskStep {
                            id: "j2".into(),
                            status: "completed".into(),
                            ..Default::default()
                        },
                    ],
                    ..Default::default()
                }),
            }],
        }];
        let mut live = HashMap::new();
        live.insert(
            "j1".to_owned(),
            vec![ToolCallInfo {
                call_id: "c1".into(),
                name: "read_file".into(),
                status: "in_progress".into(),
                ..Default::default()
            }],
        );
        live.insert(
            "j2".to_owned(),
            vec![ToolCallInfo {
                call_id: "c2".into(),
                name: "bash".into(),
                status: "in_progress".into(),
                ..Default::default()
            }],
        );
        let mut snapshot = None;
        merge_live_tool_calls(&mut timeline, &mut snapshot, &mut live);

        let steps = &timeline[0].steps[0].task.as_ref().unwrap().steps;
        assert_eq!(steps[0].tool_calls.len(), 1);
        assert!(steps[0].tools_used);
        assert!(steps[1].tool_calls.is_empty());
        assert!(live.contains_key("j1"));
        assert!(!live.contains_key("j2"));
    }
}
