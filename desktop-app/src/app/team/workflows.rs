use super::client::{Collaboration, ThreadInfo, Turn};
use super::*;

#[derive(Default)]
struct Draft {
    body: String,
    scroll: Option<ListOffset>,
}

pub(in super::super) struct Workflows {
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
    pub cancel_focus: FocusHandle,
    drafts: HashMap<(String, String), Draft>,
    last: HashMap<String, String>,
    submission: Option<(String, String)>,
}

impl Workflows {
    pub fn new(window: &mut Window, cx: &mut App) -> Self {
        Self {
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
            cancel_focus: cx.focus_handle(),
            title: cx.new(|cx| TextInput::new(window, cx).placeholder("任务名称")),
            drafts: HashMap::new(),
            last: HashMap::new(),
            submission: None,
        }
    }
}

impl TeamWorkbench {
    pub(super) fn participants(&self, cx: &App) -> Result<Vec<String>, String> {
        planner::participants(
            self.composer_input.read(cx).content(),
            &self.active_members(),
        )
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
        if let Some(team) = self.selected_team_id.clone() {
            let root = self.selected_task_root.clone().unwrap_or_default();
            self.work.last.insert(team.clone(), root.clone());
            self.work.drafts.insert(
                (team, root),
                Draft {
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
        }
        self.selected_team_id = Some(team);
        self.selected_task_root = root;
        self.work.fresh = self.selected_task_root.is_none();
        self.work.coordination_detail = None;
        self.work.detail = None;
        self.work.submission = None;
        self.work.timeline.clear();
        self.work.picker.clear();
        self.team_dropdown_open = false;
        self.task_snapshot = None;
        self.event_cursor = 0;
        self.task_events.clear();
        self.expanded_steps.clear();
        self.active_tab = TeamDetailTab::Tree;
        self.work.rows.reset(0);
        self.work.restore = draft.scroll;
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
            .unwrap_or_else(|| input.selected_range());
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
        let tw = &mut self.team_workbench;
        let Some(team_id) = tw.selected_team_id.clone() else {
            return;
        };
        let body = tw.composer_input.read(cx).content().trim().to_owned();
        if body.is_empty() || tw.busy() || tw.running() {
            return;
        }
        let member_ids = match tw.participants(cx) {
            Ok(ids) => ids,
            Err(e) => {
                tw.error = Some(e);
                cx.notify();
                return;
            }
        };
        let request = Collaboration {
            body: body.clone(),
            member_ids,
        };
        let root = tw.selected_task_root.clone().unwrap_or_default();
        let fingerprint = serde_json::to_string(&request).expect("serializable task");
        let request_id = match tw.work.submission.as_ref() {
            Some((old, id)) if old == &fingerprint => id.clone(),
            _ => format!("waku-{}", Uuid::new_v4()),
        };
        tw.work.submission = Some((fingerprint, request_id.clone()));
        let Some(generation) = tw.requests.begin(false) else {
            return;
        };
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
                    let bin = paths
                        .agent_team_bin
                        .ok_or_else(|| anyhow::anyhow!("未找到 agent-team"))?;
                    let tokens = load_tokens(&paths.tokens_path).unwrap_or_default();
                    if matches!(
                        supervisor.snapshot().0,
                        ServeState::Stopped | ServeState::Failed(_)
                    ) {
                        supervisor.start(&bin, &paths.config_path, &tokens)?;
                    }
                    TeamCliClient::new(bin, paths.config_path, tokens).collaborate(
                        &team_id,
                        &root,
                        &request_id,
                        &request,
                    )
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let tw = &mut this.team_workbench;
                if !tw.requests.finish(false, generation) {
                    return;
                }
                match result {
                    Ok(res) => {
                        tw.work.submission = None;
                        tw.work.fresh = false;
                        tw.work.restore = None;
                        tw.selected_task_root = Some(res.root);
                        tw.work.detail = None;
                        tw.event_cursor = 0;
                        tw.task_events.clear();
                        if tw.composer_input.read(cx).content().trim() == body {
                            tw.composer_input.update(cx, |i, cx| i.clear(cx));
                        }
                        this.set_section_collapsed(sidebar::SidebarSection::Team, false, cx);
                        this.team_refresh_all(false, cx);
                    }
                    Err(e) => {
                        tw.error = Some(format!("发送失败：{e}"));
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
                    if tw.requests.generation == generation && !this.team_page_open {
                        tw.supervisor.observe_service(index.running);
                        tw.pending_approval_count = index
                            .threads
                            .iter()
                            .filter(|t| t.status == "waiting_input")
                            .count();
                        let active = index.threads.iter().any(|t| {
                            matches!(
                                t.status.as_str(),
                                "running" | "waiting_input" | "cancelling" | "blocked"
                            )
                        });
                        tw.work.threads = index.threads;
                        tw.teams = teams;
                        if active {
                            this.start_team_polling(cx);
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
            self.show_toast("请先取消任务，等待所有步骤结束后再删除");
            cx.notify();
            return;
        }
        tw.work.title.update(cx, |i, cx| {
            i.set_content(thread.title.clone(), cx);
            i.select_all_text(cx);
        });
        tw.work.dialog = Some((thread, delete));
        if delete {
            window.focus(&tw.work.cancel_focus, cx);
        } else {
            window.focus(&tw.work.title.read(cx).focus(), cx);
        }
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
            self.show_toast("请输入 1 至 80 个字符的任务名称");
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
        tw.notice = Some("正在重新连接本地后台…".into());
        cx.notify();
        cx.spawn(async move |this, cx| {
            let result: anyhow::Result<()> = cx
                .background_executor()
                .spawn(async move {
                    let doc = TeamConfigDoc::load(&config)?;
                    let member = doc
                        .profiles
                        .get(&profile)
                        .ok_or_else(|| anyhow::anyhow!("成员配置已更改，请刷新团队"))?;
                    let configured = config
                        .parent()
                        .ok_or_else(|| anyhow::anyhow!("团队配置路径无效"))?
                        .join(&member.desktop_root);
                    if member.desktop_root.is_empty()
                        || !member.remote_url.is_empty()
                        || configured.canonicalize()?
                            != waku_protocol::identity::portable_root().canonicalize()?
                    {
                        anyhow::bail!("该成员使用其他后台，请在对应节点重新加载工具授权");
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
                            _ => anyhow::bail!("本地后台响应异常"),
                        }
                    };
                    let status = request("status")?;
                    if status["applying"] == true {
                        anyhow::bail!("正在应用本地配置，请在完成后重试");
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
                    if let Some(error) = status["apply_error"].as_str().filter(|e| !e.is_empty()) {
                        anyhow::bail!("本地后台启动失败：{error}");
                    }
                    if status["running"] != true
                        || status["draining"] == true
                        || status["applying"] == true
                    {
                        anyhow::bail!("后台尚未就绪，请检查服务状态后重试");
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
                    Err(err) => tw.error = Some(format!("重新连接失败：{err}")),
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
        if let Some(thread) = tw
            .work
            .threads
            .iter()
            .find(|r| Some(&r.root) == tw.selected_task_root.as_ref())
            .cloned()
        {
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
        let Some(generation) = tw.requests.begin(false) else {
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
                        paths
                            .agent_team_bin
                            .ok_or_else(|| anyhow::anyhow!("未找到 agent-team"))?,
                        paths.config_path,
                        load_tokens(&paths.tokens_path)?,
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
                    this.show_toast(format!("团队任务操作失败：{e}"));
                    cx.notify();
                    return;
                }
                tw.work.dialog = None;
                if op == "delete" {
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
                }
                this.team_refresh_all(false, cx);
            });
        })
        .detach();
    }
}
