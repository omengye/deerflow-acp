use std::collections::{BTreeMap, HashMap, HashSet};
use std::time::Duration;

use super::*;

pub(super) mod client;
pub(super) mod config_file;
pub(super) mod paths;
mod planner;
pub(super) mod supervisor;
pub(super) mod view;
mod workflows;

use client::{
    EventsEnvelope, JobInfo, JobResultDetail, ProfileInfo, TaskInfo, TeamCliClient, TeamEvent,
    TeamInfo, TeamShowResponse,
};
use config_file::{CommandShell, TeamConfigDoc, load_tokens, save_tokens};
use paths::TeamPaths;
use supervisor::{ServeState, TeamSupervisor};

const TEAM_POLL_INTERVAL: Duration = Duration::from_secs(2);

#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub(super) enum TeamDetailTab {
    #[default]
    Tree,
    Answer,
    Events,
}

#[derive(Default)]
struct TeamRequests {
    generation: u64,
    action: Option<u64>,
    poll: Option<u64>,
}

impl TeamRequests {
    fn begin(&mut self, poll: bool) -> Option<u64> {
        if self.action.is_some() || (poll && self.poll.is_some()) {
            return None;
        }
        if !poll {
            self.poll = None;
        }
        self.generation = self.generation.wrapping_add(1);
        let slot = if poll {
            &mut self.poll
        } else {
            &mut self.action
        };
        *slot = Some(self.generation);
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
        generation == self.generation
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
    pub(super) task_events: Vec<TeamEvent>,
    pub(super) event_cursor: i64,
    pub(super) job_outputs: HashMap<String, JobResultDetail>,
    pub(super) loading_job_outputs: HashSet<String>,
    pub(super) active_tab: TeamDetailTab,
    pub(super) composer_input: Entity<TextInput>,
    pub(super) work: workflows::Workflows,
    pub(super) team_dropdown_open: bool,
    pub(super) expanded_steps: HashSet<String>,
    pub(super) pending_approval_count: usize,
    pub(super) config_drawer_open: bool,
    pub(super) config_doc: TeamConfigDoc,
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
    pub(super) create_team_open: bool,
    pub(super) modal_team_name: Entity<TextInput>,
    pub(super) modal_team_goal: Entity<TextInput>,
    pub(super) modal_team_members: Entity<TextInput>,
    pub(super) add_member_open: bool,
    pub(super) modal_member_name: Entity<TextInput>,
    pub(super) modal_member_profile: Option<String>,
    pub(super) modal_member_desc: Entity<TextInput>,
    requests: TeamRequests,
    pub(super) polling: bool,
    pub(super) error: Option<String>,
    pub(super) notice: Option<String>,
    pub(super) roster_scroll: ScrollHandle,
    pub(super) drawer_scroll: ScrollHandle,
}

impl TeamWorkbench {
    pub(super) fn new(window: &mut Window, cx: &mut App) -> Self {
        let paths = TeamPaths::discover();
        let composer_input = cx.new(|cx| {
            let mut input = TextInput::new(window, cx)
                .placeholder("给团队发消息，输入 @ 选择成员…")
                .multi_line()
                .submit_on_enter()
                .auto_height();
            input.set_padding_x(px(14.0));
            input
        });
        let cfg_mcp_listen =
            cx.new(|cx| TextInput::new(window, cx).placeholder("127.0.0.1:19830 或 0.0.0.0:19830"));
        let cfg_mcp_url = cx.new(|cx| {
            TextInput::new(window, cx).placeholder("http://192.168.1.10:19830/mcp（跨主机时必填）")
        });
        let cfg_max_active = cx.new(|cx| TextInput::new(window, cx).placeholder("4"));
        let prof_name =
            cx.new(|cx| TextInput::new(window, cx).placeholder("例如 desktop 或 worker-gpu"));
        let prof_desc = cx.new(|cx| TextInput::new(window, cx).placeholder("节点说明"));
        let prof_workspace = cx.new(|cx| TextInput::new(window, cx).placeholder("工作目录路径"));
        let prof_desktop_root =
            cx.new(|cx| TextInput::new(window, cx).placeholder("本地 desktop_root（可选）"));
        let prof_bridge =
            cx.new(|cx| TextInput::new(window, cx).placeholder("bridge 可执行文件路径（可选）"));
        let prof_remote_url =
            cx.new(|cx| TextInput::new(window, cx).placeholder("例如 http://192.168.1.50:8765"));
        let prof_token_env =
            cx.new(|cx| TextInput::new(window, cx).placeholder("环境变量名，例如 GPU_NODE_TOKEN"));
        let prof_token_value = cx.new(|cx| {
            let mut input =
                TextInput::new(window, cx).placeholder("输入 Bearer Token（存于 tokens.json）");
            input.set_masked(true, cx);
            input
        });
        let prof_mcp_url =
            cx.new(|cx| TextInput::new(window, cx).placeholder("可选：覆盖此节点的 mcp_url"));
        let modal_team_name =
            cx.new(|cx| TextInput::new(window, cx).placeholder("例如 架构评审组"));
        let modal_team_goal =
            cx.new(|cx| TextInput::new(window, cx).placeholder("描述该团队的协作目标"));
        let modal_team_members = cx.new(|cx| {
            TextInput::new(window, cx)
                .placeholder("成员定义，例如 coordinator=desktop:主控, worker=worker-gpu:GPU")
        });
        let modal_member_name =
            cx.new(|cx| TextInput::new(window, cx).placeholder("成员名称，例如 docs-editor"));
        let modal_member_desc =
            cx.new(|cx| TextInput::new(window, cx).placeholder("成员职责描述（可选）"));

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
            task_events: Vec::new(),
            event_cursor: 0,
            job_outputs: HashMap::new(),
            loading_job_outputs: HashSet::new(),
            active_tab: TeamDetailTab::Tree,
            composer_input,
            work: workflows::Workflows::new(window, cx),
            team_dropdown_open: false,
            expanded_steps: HashSet::new(),
            pending_approval_count: 0,
            config_drawer_open: false,
            config_doc: TeamConfigDoc::default(),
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
            create_team_open: false,
            modal_team_name,
            modal_team_goal,
            modal_team_members,
            add_member_open: false,
            modal_member_name,
            modal_member_profile: None,
            modal_member_desc,
            requests: TeamRequests::default(),
            polling: false,
            error: None,
            notice: None,
            roster_scroll: ScrollHandle::new(),
            drawer_scroll: ScrollHandle::new(),
        }
    }

    pub(super) fn busy(&self) -> bool {
        self.requests.action.is_some()
    }

    pub(super) fn selected_team(&self) -> Option<&TeamInfo> {
        let id = self.selected_team_id.as_deref()?;
        self.teams.iter().find(|team| team.id == id)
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
    events_env: Option<EventsEnvelope>,
    answer_output: Option<JobResultDetail>,
    config_doc: TeamConfigDoc,
    tokens: BTreeMap<String, String>,
    pending_approval_count: usize,
}

impl Waku {
    pub(super) fn team_pending_approvals_count(&self) -> usize {
        self.team_workbench.pending_approval_count
    }

    pub(super) fn open_team_page(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        self.settings_page = None;
        self.team_page_open = true;
        self.team_workbench.team_dropdown_open = false;
        let focus = self.team_workbench.composer_input.read(cx).focus();
        window.focus(&focus, cx);
        self.start_team_polling(cx);
        self.team_refresh_all(false, cx);
        cx.notify();
    }

    pub(super) fn close_team_page(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if !self.team_page_open {
            return;
        }
        self.team_page_open = false;
        self.team_workbench.team_dropdown_open = false;
        self.team_workbench.config_drawer_open = false;
        self.team_workbench.create_team_open = false;
        self.team_workbench.add_member_open = false;
        let focus = self.composer_focus(cx);
        window.focus(&focus, cx);
        cx.notify();
    }

    pub(super) fn start_team_polling(&mut self, cx: &mut Context<Self>) {
        if self.team_workbench.polling {
            return;
        }
        self.team_workbench.polling = true;
        cx.spawn(async move |this, cx| {
            loop {
                cx.background_executor().timer(TEAM_POLL_INTERVAL).await;
                let keep = this
                    .update(cx, |this, cx| {
                        if !this.team_page_open {
                            if this.team_workbench.work.threads.iter().any(|r| {
                                matches!(
                                    r.status.as_str(),
                                    "running" | "waiting_input" | "cancelling" | "blocked"
                                )
                            }) {
                                this.team_index(cx);
                                return true;
                            }
                            this.team_workbench.polling = false;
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
        let Some(generation) = self.team_workbench.requests.begin(poll) else {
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
        let event_cursor = if selected_task_hint.is_some() {
            self.team_workbench.event_cursor
        } else {
            0
        };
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
                    let config_doc = TeamConfigDoc::load(&paths.config_path).unwrap_or_default();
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
                            events_env: None,
                            answer_output: None,
                            config_doc,
                            tokens,
                            pending_approval_count: 0,
                        });
                    };

                    let cli = TeamCliClient::new(bin, paths.config_path.clone(), tokens.clone());
                    let profiles = cli.list_profiles().unwrap_or_else(|_| Vec::new());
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
                    let (task_snapshot, events_env, answer_output) = if let Some(task) = selected {
                        let events = if detail_hint.is_some() {
                            cli.task_events(&task.root, event_cursor).ok()
                        } else {
                            None
                        };
                        let answer_output = if let Some(ans) = task.answer.as_ref() {
                            if Some(&ans.id) != cached_answer_id.as_ref() || !have_cached_answer {
                                cli.job_result(&ans.id).ok()
                            } else {
                                None
                            }
                        } else {
                            None
                        };
                        (Some(task.clone()), events, answer_output)
                    } else {
                        (None, None, None)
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
                        events_env,
                        answer_output,
                        config_doc,
                        tokens,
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
                                && work.detail.is_none()
                                && work.rows.is_scrolled_to_end().unwrap_or(true);
                            work.rows.remeasure_items(count - 1..count);
                            if following {
                                work.rows.scroll_to_end();
                            }
                        }
                        work.timeline = payload.timeline;
                        this.team_workbench.serve_state = payload.serve_state;
                        this.team_workbench.serve_logs = payload.serve_logs;
                        this.team_workbench.profiles = payload.profiles;
                        this.team_workbench.teams = payload.teams;
                        this.team_workbench.selected_team_id = payload.selected_team_id;
                        this.team_workbench.team_detail = payload.team_detail;
                        this.team_workbench.selected_task_root = payload.selected_task_root;
                        this.team_workbench.task_snapshot = payload.task_snapshot;
                        this.team_workbench.pending_approval_count = payload.pending_approval_count;
                        if !this.team_workbench.config_drawer_open {
                            this.team_workbench.config_doc = payload.config_doc;
                            this.team_workbench.config_tokens = payload.tokens;
                        }
                        if task_changed {
                            this.team_workbench.task_events.clear();
                            this.team_workbench.event_cursor = 0;
                        }
                        if let Some(env) = payload.events_env {
                            if env.cursor >= this.team_workbench.event_cursor {
                                this.team_workbench.event_cursor = env.cursor;
                            }
                            for ev in env.events {
                                if !this
                                    .team_workbench
                                    .task_events
                                    .iter()
                                    .any(|e| e.seq == ev.seq)
                                {
                                    this.team_workbench.task_events.push(ev);
                                }
                            }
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
        let Some(generation) = self.team_workbench.requests.begin(false) else {
            return;
        };
        let paths = self.team_workbench.paths.clone();
        let supervisor = self.team_workbench.supervisor.clone();
        let is_running = matches!(
            self.team_workbench.serve_state,
            ServeState::RunningManaged { .. } | ServeState::Starting
        );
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
                        Ok((state, logs, Some("已停止团队协调器".to_owned())))
                    } else {
                        let bin = paths
                            .agent_team_bin
                            .clone()
                            .ok_or_else(|| anyhow::anyhow!("未找到 agent-team 可执行文件"))?;
                        let tokens = load_tokens(&paths.tokens_path).unwrap_or_default();
                        supervisor.start(&bin, &paths.config_path, &tokens)?;
                        std::thread::sleep(Duration::from_millis(350));
                        let (state, logs) = supervisor.snapshot();
                        let msg = match &state {
                            ServeState::RunningManaged { pid } => {
                                Some(format!("团队协调器已启动 (PID {pid})"))
                            }
                            ServeState::RunningExternal => {
                                Some("检测到外部协调器已在运行，已自动附着".to_owned())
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
                    let bin = paths
                        .agent_team_bin
                        .clone()
                        .ok_or_else(|| anyhow::anyhow!("未找到 agent-team 可执行文件"))?;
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
                            "已拒绝该权限请求".to_owned()
                        } else {
                            "已提交权限审批".to_owned()
                        });
                        this.team_refresh_all(false, cx);
                    }
                    Err(err) => {
                        this.team_workbench.error = Some(format!("审批失败: {err}"));
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }

    pub(super) fn team_cancel_task(&mut self, root_id: String, cx: &mut Context<Self>) {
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
                    let bin = paths
                        .agent_team_bin
                        .clone()
                        .ok_or_else(|| anyhow::anyhow!("未找到 agent-team 可执行文件"))?;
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
                        this.team_workbench.notice = Some("已发送取消请求".to_owned());
                        this.team_refresh_all(false, cx);
                    }
                    Err(err) => {
                        this.team_workbench.error = Some(format!("取消任务失败: {err}"));
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }

    pub(super) fn team_revert_to_review(
        &mut self,
        root_id: String,
        revision: i64,
        cx: &mut Context<Self>,
    ) {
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
                    let bin = paths
                        .agent_team_bin
                        .clone()
                        .ok_or_else(|| anyhow::anyhow!("未找到 agent-team 可执行文件"))?;
                    let tokens = load_tokens(&paths.tokens_path).unwrap_or_default();
                    let cli = TeamCliClient::new(bin, paths.config_path.clone(), tokens);
                    cli.revert_task_to_review(&root_id, revision)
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
                            Some("已回退为只读审查 (review) 模式".to_owned());
                        this.team_refresh_all(false, cx);
                    }
                    Err(err) => {
                        this.team_workbench.error = Some(format!("策略切换失败: {err}"));
                        cx.notify();
                    }
                }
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
            let res = cx
                .background_executor()
                .spawn(async move {
                    let bin = paths
                        .agent_team_bin
                        .clone()
                        .ok_or_else(|| anyhow::anyhow!("未找到 agent-team 可执行文件"))?;
                    let tokens = load_tokens(&paths.tokens_path).unwrap_or_default();
                    let cli = TeamCliClient::new(bin, paths.config_path.clone(), tokens);
                    cli.job_result(&job_id)
                })
                .await;

            let _ = this.update(cx, |this, cx| {
                if let Ok(detail) = res {
                    this.team_workbench.loading_job_outputs.remove(&detail.id);
                    this.team_workbench
                        .job_outputs
                        .insert(detail.id.clone(), detail);
                } else {
                    this.team_workbench.loading_job_outputs.clear();
                }
                cx.notify();
            });
        })
        .detach();
    }

    pub(super) fn team_open_create_modal(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        self.team_workbench.team_dropdown_open = false;
        self.team_workbench.create_team_open = true;
        self.team_workbench
            .modal_team_name
            .update(cx, |i, cx| i.clear(cx));
        self.team_workbench
            .modal_team_goal
            .update(cx, |i, cx| i.clear(cx));
        let default_spec = self
            .team_workbench
            .profiles
            .first()
            .map(|p| format!("coordinator={}:团队主控", p.name))
            .unwrap_or_else(|| "coordinator=desktop:团队主控".to_owned());
        self.team_workbench
            .modal_team_members
            .update(cx, |i, cx| i.set_content(default_spec, cx));
        let focus = self.team_workbench.modal_team_name.read(cx).focus();
        window.focus(&focus, cx);
        cx.notify();
    }

    pub(super) fn team_create_team(&mut self, cx: &mut Context<Self>) {
        let name = self
            .team_workbench
            .modal_team_name
            .read(cx)
            .content()
            .trim()
            .to_owned();
        if name.is_empty() {
            self.team_workbench.error = Some("请输入团队名称".to_owned());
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
        let members_raw = self
            .team_workbench
            .modal_team_members
            .read(cx)
            .content()
            .trim()
            .to_owned();
        let members = members_raw
            .split([',', '\n'])
            .map(str::trim)
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
            .collect::<Vec<_>>();
        if members.is_empty() {
            self.team_workbench.error =
                Some("请至少指定一名初始成员（格式：名称=节点名）".to_owned());
            cx.notify();
            return;
        }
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
                    let bin = paths
                        .agent_team_bin
                        .clone()
                        .ok_or_else(|| anyhow::anyhow!("未找到 agent-team 可执行文件"))?;
                    let tokens = load_tokens(&paths.tokens_path).unwrap_or_default();
                    let cli = TeamCliClient::new(bin, paths.config_path.clone(), tokens);
                    cli.create_team(&name, &goal, &members)
                })
                .await;

            let _ = this.update(cx, |this, cx| {
                if !this.team_workbench.requests.finish(false, generation) {
                    return;
                }
                match res {
                    Ok(team) => {
                        this.team_workbench.create_team_open = false;
                        this.team_workbench.select_thread(team.id, None, cx);
                        this.team_workbench.notice = Some(format!("已创建团队 {}", team.name));
                        this.team_refresh_all(false, cx);
                    }
                    Err(err) => {
                        this.team_workbench.error = Some(format!("创建团队失败: {err}"));
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }

    pub(super) fn team_delete_selected_team(&mut self, cx: &mut Context<Self>) {
        let Some(team_id) = self.team_workbench.selected_team_id.clone() else {
            return;
        };
        let Some(generation) = self.team_workbench.requests.begin(false) else {
            return;
        };
        let paths = self.team_workbench.paths.clone();
        self.team_workbench.team_dropdown_open = false;
        self.team_workbench.error = None;
        cx.notify();

        cx.spawn(async move |this, cx| {
            let res = cx
                .background_executor()
                .spawn(async move {
                    let bin = paths
                        .agent_team_bin
                        .clone()
                        .ok_or_else(|| anyhow::anyhow!("未找到 agent-team 可执行文件"))?;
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
                        this.team_workbench.notice = Some("团队已删除".to_owned());
                        this.team_refresh_all(false, cx);
                    }
                    Err(err) => {
                        this.team_workbench.error = Some(format!("删除团队失败: {err}"));
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }

    pub(super) fn team_open_add_member_modal(
        &mut self,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        self.team_workbench.add_member_open = true;
        self.team_workbench
            .modal_member_name
            .update(cx, |i, cx| i.clear(cx));
        self.team_workbench
            .modal_member_desc
            .update(cx, |i, cx| i.clear(cx));
        if self.team_workbench.modal_member_profile.is_none() {
            self.team_workbench.modal_member_profile =
                self.team_workbench.profiles.first().map(|p| p.name.clone());
        }
        let focus = self.team_workbench.modal_member_name.read(cx).focus();
        window.focus(&focus, cx);
        cx.notify();
    }

    pub(super) fn team_add_member(&mut self, cx: &mut Context<Self>) {
        let Some(team_id) = self.team_workbench.selected_team_id.clone() else {
            return;
        };
        let name = self
            .team_workbench
            .modal_member_name
            .read(cx)
            .content()
            .trim()
            .to_owned();
        if name.is_empty() {
            self.team_workbench.error = Some("请输入成员名称".to_owned());
            cx.notify();
            return;
        }
        let Some(profile) = self.team_workbench.modal_member_profile.clone() else {
            self.team_workbench.error = Some("请选择运行节点 (Profile)".to_owned());
            cx.notify();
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
        self.team_workbench.error = None;
        cx.notify();

        cx.spawn(async move |this, cx| {
            let res = cx
                .background_executor()
                .spawn(async move {
                    let bin = paths
                        .agent_team_bin
                        .clone()
                        .ok_or_else(|| anyhow::anyhow!("未找到 agent-team 可执行文件"))?;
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
                        this.team_workbench.add_member_open = false;

                        this.team_workbench.notice =
                            Some(format!("已添加成员 {}", added.member.name));
                        this.team_refresh_all(false, cx);
                    }
                    Err(err) => {
                        this.team_workbench.error = Some(format!("添加成员失败: {err}"));
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }

    pub(super) fn team_remove_member(&mut self, member_id: String, cx: &mut Context<Self>) {
        let Some(team_id) = self.team_workbench.selected_team_id.clone() else {
            return;
        };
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
                    let bin = paths
                        .agent_team_bin
                        .clone()
                        .ok_or_else(|| anyhow::anyhow!("未找到 agent-team 可执行文件"))?;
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
                        this.team_workbench.notice = Some(format!("已移除成员 {}", removed.name));
                        this.team_refresh_all(false, cx);
                    }
                    Err(err) => {
                        this.team_workbench.error = Some(format!("移除成员失败: {err}"));
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }

    pub(super) fn team_open_config_drawer(&mut self, cx: &mut Context<Self>) {
        self.team_workbench.config_drawer_open = true;
        let paths = self.team_workbench.paths.clone();
        cx.spawn(async move |this, cx| {
            let loaded = cx
                .background_executor()
                .spawn(async move {
                    let _ = paths.ensure_initialized();
                    let doc = TeamConfigDoc::load(&paths.config_path).unwrap_or_default();
                    let tokens = load_tokens(&paths.tokens_path).unwrap_or_default();
                    (doc, tokens)
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                this.team_workbench.config_doc = loaded.0;
                this.team_workbench.config_tokens = loaded.1;
                this.sync_config_drawer_inputs(cx);
                cx.notify();
            });
        })
        .detach();
    }

    fn sync_config_drawer_inputs(&mut self, cx: &mut Context<Self>) {
        let doc = &self.team_workbench.config_doc;
        let listen = doc.mcp_listen.clone();
        let mcp_url = doc.mcp_url.clone();
        let max_active = doc.max_active.unwrap_or(4).to_string();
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
                    "远程跨主机节点".to_owned()
                } else {
                    "本地工作节点".to_owned()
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
        if self.team_workbench.config_doc.profiles.len() <= 1 {
            self.team_workbench.error = Some("至少需要保留一个节点配置".to_owned());
            cx.notify();
            return;
        }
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
            }
        }
        cx.notify();
    }

    pub(super) fn team_save_config(&mut self, restart_serve: bool, cx: &mut Context<Self>) {
        let mut doc = self.team_workbench.config_doc.clone();
        let mut tokens = self.team_workbench.config_tokens.clone();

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
                Ok(v) if v > 0 => doc.max_active = Some(v),
                _ => {
                    self.team_workbench.error = Some("最大并发数必须是正整数".to_owned());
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
            if let Some(old) = &self.team_workbench.selected_profile_name
                && old != &prof_name
            {
                doc.profiles.remove(old);
            }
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
            if self.team_workbench.profile_mode_remote {
                profile.remote_url = self
                    .team_workbench
                    .prof_remote_url
                    .read(cx)
                    .content()
                    .trim()
                    .to_owned();
                profile.token_env = self
                    .team_workbench
                    .prof_token_env
                    .read(cx)
                    .content()
                    .trim()
                    .to_owned();
                profile.desktop_root.clear();
                profile.bridge.clear();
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
                profile.bridge = self
                    .team_workbench
                    .prof_bridge
                    .read(cx)
                    .content()
                    .trim()
                    .to_owned();
                profile.remote_url.clear();
                profile.token_env.clear();
            }
            if let Err(err) = profile.validate() {
                self.team_workbench.error = Some(err.to_string());
                cx.notify();
                return;
            }
            doc.profiles.insert(prof_name.clone(), profile);
            self.team_workbench.selected_profile_name = Some(prof_name);
        }

        let Some(generation) = self.team_workbench.requests.begin(false) else {
            return;
        };
        let paths = self.team_workbench.paths.clone();
        let supervisor = self.team_workbench.supervisor.clone();
        let toml_text = doc.to_toml_string();
        let saved_tokens = tokens.clone();
        self.team_workbench.error = None;
        self.team_workbench.notice = None;
        cx.notify();

        cx.spawn(async move |this, cx| {
            let res: anyhow::Result<(ServeState, Vec<String>, Vec<ProfileInfo>)> = cx
                .background_executor()
                .spawn(async move {
                    paths.ensure_initialized()?;
                    let bin=paths.agent_team_bin.clone().ok_or_else(||anyhow::anyhow!("找不到 agent-team，无法校验配置"))?;
                    // Keep relative paths anchored at the real configuration directory.
                    let candidate=paths.config_path.with_extension(format!("{}.toml",Uuid::new_v4()));
                    std::fs::write(&candidate,&toml_text)?;
                    let validated=TeamCliClient::new(bin.clone(),candidate.clone(),tokens.clone()).validate_config();
                    let _=std::fs::remove_file(&candidate);
                    let validated=validated.map_err(|err|anyhow::anyhow!("配置校验失败：{err}"))?;
                    let old_tokens=load_tokens(&paths.tokens_path).unwrap_or_default();
                    let old_toml=std::fs::read(&paths.config_path)?;
                    save_tokens(&paths.tokens_path,&tokens)?;
                    let apply=(||->anyhow::Result<()>{
                        std::fs::write(&paths.config_path,&toml_text)?;
                        let cli=TeamCliClient::new(bin.clone(),paths.config_path.clone(),tokens.clone());
                        if cli.validate_config()?!=validated {anyhow::bail!("配置回读结果不一致");}
                        if restart_serve && !matches!(supervisor.snapshot().0,ServeState::RunningExternal) {
                            supervisor.restart(&bin,&paths.config_path,&tokens)?;
                            std::thread::sleep(Duration::from_millis(350));
                            if let ServeState::Failed(reason)=supervisor.snapshot().0 {anyhow::bail!("{reason}");}
                        }
                        Ok(())
                    })();
                    if let Err(err)=apply{
                        std::fs::write(&paths.config_path,old_toml)?;
                        save_tokens(&paths.tokens_path,&old_tokens)?;
                        if matches!(supervisor.snapshot().0,ServeState::Failed(_)) && restart_serve {
                            supervisor.start(&bin,&paths.config_path,&old_tokens)?;
                        }
                        return Err(err);
                    }
                    let (serve_state, serve_logs) = supervisor.snapshot();
                    Ok((serve_state, serve_logs, validated))
                })
                .await;

            let _ = this.update(cx, |this, cx| {
                if !this.team_workbench.requests.finish(false, generation) {
                    return;
                }
                match res {
                    Ok((serve_state, serve_logs, profiles)) => {
                        this.team_workbench.config_doc = doc;
                        this.team_workbench.config_tokens = saved_tokens;
                        this.team_workbench.serve_state = serve_state;
                        this.team_workbench.serve_logs = serve_logs;
                        if !profiles.is_empty() {
                            this.team_workbench.profiles = profiles;
                        }
                        this.team_workbench.notice = Some(if matches!(this.team_workbench.serve_state,ServeState::RunningExternal) {
                            "配置已保存。外部协调器将在下次写入时读取权限，其他连接设置需重启协调器生效。".to_owned()
                        } else if restart_serve {
                            "配置已保存并重启协调器".to_owned()
                        } else {
                            "配置已保存并通过校验".to_owned()
                        });
                        this.team_refresh_all(false, cx);
                    }
                    Err(err) => {
                        this.team_workbench.error = Some(err.to_string());
                        cx.notify();
                    }
                }
            });
        })
        .detach();
    }
}
