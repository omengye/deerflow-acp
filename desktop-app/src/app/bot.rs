//! Bot is a shortcut to a native foreground session. No second transcript,
//! driver, credential store, or copy of a project's chat state.
use super::*;
use crate::ui::ActivationExt;
use serde_json::{Value, json};

#[cfg(test)]
mod tests;
mod today;

#[derive(Clone, Debug, PartialEq, Eq)]
struct Home {
    today_supported: bool,
    instance: String,
    revision: u64,
    native: Option<String>,
    state: String,
    created_by_bot: bool,
    session: Value,
    past: Option<Rc<Vec<Value>>>,
    past_index: Rc<HashMap<String, usize>>,
}

impl Home {
    fn from_envelope(reply: &Value) -> Option<Self> {
        let data = &reply["data"];
        let instance = reply["runtime"]["instance_id"].as_str()?;
        let state = data["state"].as_str()?;
        let native = data["main_session_id"].as_str().filter(|s| !s.is_empty());
        if reply["ok"] != true
            || instance.is_empty()
            || !matches!(state, "ready" | "unset" | "archived" | "unavailable")
            || (state == "ready") != native.is_some()
        {
            return None;
        }
        let past = match data.get("past_sessions") {
            Some(v) => Some(Rc::new(
                v.as_array()?.iter().take(50).cloned().collect::<Vec<_>>(),
            )),
            None => None,
        };
        let mut index = HashMap::new();
        if let Some(entries) = &past {
            for (pos, item) in entries.iter().enumerate() {
                let id = item["session_id"].as_str()?;
                if id.is_empty() || native == Some(id) || index.insert(id.to_owned(), pos).is_some()
                {
                    return None;
                }
            }
        }
        Some(Self {
            today_supported: data["today_supported"] == true,
            instance: instance.into(),
            revision: data["revision"].as_u64()?,
            native: native.map(str::to_owned),
            state: state.into(),
            created_by_bot: data["main_origin"] == "bot",
            session: data["session"].clone(),
            past,
            past_index: Rc::new(index),
        })
    }

    fn same_binding(&self, other: &Self) -> bool {
        self.instance == other.instance
            && self.revision == other.revision
            && self.native == other.native
            && self.state == other.state
    }

    fn previous(&self, id: &str) -> Option<&Value> {
        self.past.as_ref()?.get(*self.past_index.get(id)?)
    }

    fn topic_request(&self, operation: &str) -> Value {
        json!({"operation":operation, "expected_instance_id":self.instance,"expected_revision":self.revision})
    }

    fn restore(&self) -> Value {
        json!({"operation":"personal.home.restore", "expected_instance_id": self.instance,
            "expected_revision": self.revision})
    }
}

fn import_target(native: String, entry: &Value) -> Option<(ProviderSessionSummary, RuntimeMode)> {
    let mode = RuntimeMode::from_deerflow_approval(entry["approval_mode"].as_str()?)?;
    let time = |key: &str| {
        entry[key]
            .as_str()
            .and_then(|s| chrono::DateTime::parse_from_rfc3339(s).ok())
            .and_then(|t| u64::try_from(t.timestamp()).ok())
            .unwrap_or_default()
    };
    let summary = ProviderSessionSummary {
        cursor: ProviderResumeCursor::DeerFlow { session_id: native },
        cwd: PathBuf::from(entry["cwd"].as_str().filter(|s| !s.is_empty())?),
        title: entry["title"].as_str().unwrap_or_default().to_owned(),
        created_at: time("created_at"),
        updated_at: time("updated_at"),
    };
    Some((summary, mode))
}

fn native_id(session: &AgentSession) -> Option<&str> {
    match &session.provider_cursor {
        Some(ProviderResumeCursor::DeerFlow { session_id })
            if session.provider == ProviderKind::DeerFlow && !session_id.is_empty() =>
        {
            Some(session_id)
        }
        _ => None,
    }
}

// Older builds could import the same Bot more than once. Keep all local
// history, and always prefer a copy that already holds a live ACP runtime (so
// switching never opens a second competing connection to the same native
// session), followed by the currently selected copy and the most recently used.
pub(super) fn preferred_native_session(
    sessions: &[AgentSession],
    native: &str,
    active_runtimes: &HashSet<Uuid>,
    selected_session: Option<Uuid>,
) -> Option<Uuid> {
    sessions
        .iter()
        .filter(|s| native_id(s) == Some(native))
        .max_by_key(|s| {
            (
                active_runtimes.contains(&s.id),
                selected_session == Some(s.id),
                s.is_busy(),
                s.last_reply_at.unwrap_or(0),
                s.updated_at,
                s.id,
            )
        })
        .map(|s| s.id)
}

#[derive(Clone, Debug, Default, PartialEq, Eq)]
struct BotPrefs {
    loaded: bool,
    revision: u64,
    brief_summary: bool,
    busy_side_reply: bool,
}

#[derive(Default)]
pub(super) struct Bot {
    today: today::Today,
    home: Option<Home>,
    prefs: BotPrefs,
    draft_parked: bool,
    pub(super) opening: bool,
    pub(super) draft: Option<Uuid>,
    pub(super) pending_followup_draft: Option<String>,
    writing: bool,
    request: u64,
    navigation: u64,
    connection: Option<Uuid>,
}

impl Bot {
    pub(super) fn available(&self) -> bool {
        self.home.is_some()
    }

    pub(super) fn active_native_session_id(&self) -> Option<&str> {
        self.home.as_ref().and_then(|h| h.native.as_deref())
    }

    pub(super) fn matches(&self, session: &AgentSession) -> bool {
        self.home
            .as_ref()
            .and_then(|h| h.native.as_deref())
            .is_some_and(|id| native_id(session) == Some(id))
    }

    pub(super) fn history(&self, session: &AgentSession) -> bool {
        native_id(session)
            .is_some_and(|id| self.home.as_ref().is_some_and(|h| h.previous(id).is_some()))
    }

    pub(super) fn hidden(&self, session: &AgentSession) -> bool {
        self.draft == Some(session.id) || self.matches(session) || self.history(session)
    }

    pub(super) fn topics(&self) -> bool {
        self.home.as_ref().is_some_and(|h| h.past.is_some())
    }

    pub(super) fn leave(&mut self) {
        self.today.leave();
        self.navigation += 1;
        self.opening = false;
    }

    pub(super) fn forget(&mut self, id: Uuid) {
        if self.draft == Some(id) {
            self.draft = None;
        }
    }

    pub(super) fn today_attention_count(&self, hidden: Option<&str>) -> (usize, bool) {
        self.today.attention_count(hidden)
    }
}

fn manage(client: &waku_client::DaemonClient, input: Value) -> anyhow::Result<Value> {
    match client.request(
        Uuid::nil(),
        Uuid::nil(),
        waku_client::Command::DeerFlow {
            operation: "manage-envelope".into(),
            input,
        },
    )? {
        waku_client::ResponsePayload::DeerFlow { data } => Ok(data),
        _ => anyhow::bail!("invalid Bot reply"),
    }
}

enum Action {
    Refresh,
    Today(today::Item, gpui::AnyWindowHandle),
    Open(gpui::AnyWindowHandle),
    History(String, gpui::AnyWindowHandle),
    Resume(String, gpui::AnyWindowHandle),
    Rename(String, String),
    Restore(gpui::AnyWindowHandle),
}

impl Waku {
    fn bot_changing_topic(&self) -> bool {
        self.bot.opening
            || self.bot.writing
            || self
                .bot
                .draft
                .is_some_and(|id| self.submission_preparations.contains(&id))
    }

    pub(super) fn bot_blocks_input(&self) -> bool {
        self.bot.opening
            || self.bot.writing
            || self.bot.draft.is_some_and(|id| {
                self.state.selected_session == Some(id)
                    && (self.submission_preparations.contains(&id) || self.bot.home.is_none())
            })
            || self.selected_session().is_some_and(|s| self.bot.history(s))
            || self.pending_session_activation.is_some()
    }

    pub(super) fn bot_session(&self) -> Option<Uuid> {
        self.session_for_native(self.bot.home.as_ref()?.native.as_deref()?)
    }

    pub(super) fn refresh_bot(&mut self, cx: &mut Context<Self>) {
        if !self.bot.opening && !self.bot.writing && !self.daemon.local_transport_unavailable() {
            self.bot_request(Action::Refresh, cx);
            self.refresh_bot_prefs(cx);
        }
    }

    fn bot_reset_for_connection(&mut self) {
        if self
            .pending_session_activation
            .is_some_and(|p| Some(p.session_id) == self.bot_session())
        {
            self.pending_session_activation = None;
        }
        self.bot.leave();
        self.bot.today = today::Today::default();
        self.bot.prefs = BotPrefs::default();
        self.bot.request += 1;
        self.bot.writing = false;
        self.bot.home = None;
        self.bot.pending_followup_draft = None;
    }

    pub(super) fn bot_reconnected(&mut self, connection: Uuid, cx: &mut Context<Self>) {
        if self.bot.connection.is_some_and(|old| old != connection) {
            self.bot_reset_for_connection();
            self.bot.connection = Some(connection);
            self.refresh_bot(cx);
            cx.notify();
        }
    }

    pub(super) fn open_bot(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if self.bot_changing_topic() {
            return;
        }
        self.close_team_page(window, cx);
        self.settings_page = None;
        self.pending_session_activation = None;
        if let Some(id) = self
            .bot
            .draft
            .filter(|_| !self.bot.draft_parked && self.bot.home.is_some())
        {
            self.goto_bot(id, cx);
            self.apply_pending_bot_followup(id, window, cx);
            window.focus(&self.composer_focus(cx), cx);
            return;
        }
        self.bot.opening = true;
        self.bot_request(Action::Open(window.window_handle()), cx);
        cx.notify();
    }

    fn apply_pending_bot_followup(
        &mut self,
        id: Uuid,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if let Some(draft) = self.bot.pending_followup_draft.take() {
            self.add_bot_instruction(id, &draft, window, cx);
        }
    }

    fn goto_bot(&mut self, id: Uuid, cx: &mut Context<Self>) {
        self.bot.leave();
        self.workspace_page = WorkspacePage::Chat;
        self.settings_page = None;
        if self.state.selected_session != Some(id) {
            self.select_session(id, cx);
        }
        cx.notify();
    }

    pub(super) fn cancel_bot_open(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        self.bot.leave();
        window.focus(&self.page_focus(cx), cx);
        cx.notify();
    }

    fn bot_request(&mut self, action: Action, cx: &mut Context<Self>) {
        let client = self.daemon.client();
        let connection = client.connection_id();
        if self.bot.connection.is_some_and(|old| old != connection) {
            self.bot_reset_for_connection();
        }
        let read = json!({"operation":"personal.home.get"});
        let request = match &action {
            Action::Resume(native, _) | Action::Rename(native, _) => {
                let Some(home) = self
                    .bot
                    .home
                    .as_ref()
                    .filter(|h| h.previous(native).is_some())
                else {
                    self.show_toast(tr!("bot.conflict"));
                    return;
                };
                self.bot.writing = true;
                let mut request = if let Action::Rename(_, title) = &action {
                    let mut req = home.topic_request("personal.topic.rename");
                    req["title"] = json!(title);
                    req
                } else {
                    home.topic_request("personal.topic.resume")
                };
                request["session_id"] = json!(native);
                cx.notify();
                request
            }
            Action::Restore(_) => {
                let Some(home) = self.bot.home.as_ref() else {
                    return;
                };
                self.bot.writing = true;
                cx.notify();
                home.restore()
            }
            _ => read.clone(),
        };
        self.bot.request += 1;
        let generation = self.bot.request;
        let nav = self.bot.navigation;
        self.bot.connection = Some(connection);
        let writing = self.bot.writing;
        cx.spawn(async move |this, cx| {
            let result = cx
                .background_executor()
                .spawn(async move {
                    let reply = manage(&client, request);
                    // A lost response may mean the write committed. Never retry the mutation.
                    if writing && !reply.as_ref().is_ok_and(|r| r["ok"] == true) {
                        manage(&client, read)
                    } else {
                        reply
                    }
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                if generation != this.bot.request {
                    return;
                }
                let live = this.daemon.client().connection_id();
                if connection != live {
                    this.bot_reconnected(live, cx);
                    return;
                }
                this.bot.writing = false;
                let current = nav == this.bot.navigation;
                if current {
                    this.bot.opening = false;
                }
                let Some(home) = result.as_ref().ok().and_then(Home::from_envelope) else {
                    if result.is_ok_and(|v| v["code"] == "unsupported_operation") {
                        this.bot.leave();
                        this.bot.home = None;
                    }
                    if !matches!(action, Action::Refresh) {
                        this.show_toast(tr!("bot.failed"));
                    }
                    cx.notify();
                    return;
                };
                let changed = !this
                    .bot
                    .home
                    .as_ref()
                    .is_some_and(|old| old.same_binding(&home));
                let updated = this.bot.home.as_ref() != Some(&home);
                if changed {
                    this.bot.today = today::Today::default();
                    if this.pending_session_activation.is_some_and(|p| {
                        this.state
                            .sessions
                            .iter()
                            .any(|s| s.id == p.session_id && this.bot.hidden(s))
                    }) {
                        this.pending_session_activation = None;
                    }
                }
                if updated || current && !matches!(action, Action::Refresh) {
                    this.bot.today.reconcile(&home);
                    this.bot.home = Some(home.clone());
                    this.refresh_history_palette(cx);
                    cx.notify();
                }
                match action {
                    Action::Refresh => {
                        if this.workspace_page == WorkspacePage::Chat
                            && this.settings_page.is_none()
                            && this.selected_session().is_some_and(|s| this.bot.matches(s))
                        {
                            this.bot_entered_main_session();
                        }
                        this.refresh_background_today(cx);
                    }
                    Action::Restore(handle) => {
                        if home.state != "ready" {
                            this.show_toast(tr!("bot.conflict"));
                        } else if current {
                            if let Some(id) = this.bot_session() {
                                this.goto_bot(id, cx);
                                this.open_today_summary(cx);
                                let _ = handle.update(cx, |_, window, cx| {
                                    window.focus(&this.composer_focus(cx), cx)
                                });
                            } else if let Some(native) = home.native {
                                this.import_bot(native, &home.session, handle, None, cx);
                            }
                        }
                        cx.notify();
                    }
                    Action::Today(item, handle) if current => {
                        if changed || !home.today_supported || !item.belongs_to(&home) {
                            this.show_toast(tr!("bot.conflict"));
                            return;
                        }
                        if item.kind == "schedule" {
                            let weak = cx.entity().downgrade();
                            cx.defer(move |cx| {
                                let _ = handle.update(cx, |_, window, cx| {
                                    let _ = weak.update(cx, |this, cx| {
                                        if this.bot.navigation == nav
                                            && this.bot.request == generation
                                            && connection == this.daemon.client().connection_id()
                                        {
                                            this.open_today_schedule(
                                                item.schedule_id,
                                                item.occurrence_id,
                                                window,
                                                cx,
                                            );
                                        }
                                    });
                                });
                            });
                        } else if let Some(id) = this.session_for_native(&item.source_session_id) {
                            this.goto_bot(id, cx);
                            this.goto_today_task(id, item, cx);
                        } else if let Some(entry) = home.previous(&item.source_session_id) {
                            this.import_bot(
                                item.source_session_id.clone(),
                                &entry["session"],
                                handle,
                                Some(item),
                                cx,
                            );
                        } else {
                            this.show_toast(tr!("bot.failed"));
                        }
                    }
                    Action::Resume(native, handle) => {
                        if home.native.as_deref() != Some(&native) {
                            this.show_toast(tr!("bot.conflict"));
                        } else if current {
                            this.bot.draft_parked = true;
                            if let Some(id) = this.bot_session() {
                                this.goto_bot(id, cx);
                                this.open_today_summary(cx);
                                let _ = handle.update(cx, |_, window, cx| {
                                    window.focus(&this.composer_focus(cx), cx)
                                });
                            } else {
                                this.import_bot(native, &home.session, handle, None, cx);
                            }
                        }
                        cx.notify();
                    }
                    Action::Rename(native, title) => {
                        if !home
                            .previous(&native)
                            .is_some_and(|e| e["session"]["title"] == title)
                        {
                            this.show_toast(tr!("bot.conflict"));
                        } else if let Some(id) = this.session_for_native(&native) {
                            if let Some(s) = this.state.session_mut(id) {
                                s.set_title(&title);
                            }
                            this.save();
                        }
                        this.refresh_history_palette(cx);
                        this.refresh_background_today(cx);
                        cx.notify();
                    }
                    Action::History(native, handle) if current => {
                        let Some(item) = home.previous(&native).filter(|_| !changed) else {
                            this.show_toast(tr!("bot.conflict"));
                            return;
                        };
                        if let Some(id) = this.session_for_native(&native) {
                            this.goto_bot(id, cx);
                            let _ = handle
                                .update(cx, |_, window, cx| window.focus(&this.page_focus(cx), cx));
                        } else {
                            this.import_bot(native, &item["session"], handle, None, cx);
                        }
                    }
                    Action::Open(handle) if current => {
                        if let Some(id) = this.bot_session() {
                            this.goto_bot(id, cx);
                            this.open_today_summary(cx);
                            let weak = cx.entity().downgrade();
                            cx.defer(move |cx| {
                                let _ = handle.update(cx, |_, window, cx| {
                                    let _ = weak.update(cx, |this, cx| {
                                        this.apply_pending_bot_followup(id, window, cx);
                                        window.focus(&this.composer_focus(cx), cx);
                                    });
                                });
                            });
                        } else if let Some(native) = home.native {
                            this.import_bot(native, &home.session, handle, None, cx);
                        } else {
                            if home.state == "archived" {
                                this.bot_request(Action::Restore(handle), cx);
                            } else {
                                this.start_bot_topic(handle, cx);
                            }
                        }
                    }
                    _ => {}
                }
            });
        })
        .detach();
    }

    // Another client may have started the topic. Only import on an explicit click.
    fn import_bot(
        &mut self,
        native: String,
        entry: &Value,
        handle: gpui::AnyWindowHandle,
        target: Option<today::Item>,
        cx: &mut Context<Self>,
    ) {
        let Some((summary, mode)) = import_target(native.clone(), entry) else {
            self.show_toast(tr!("bot.failed"));
            cx.notify();
            return;
        };
        let fetch = self
            .store
            .provider_session_history(summary.cursor.clone(), summary.cwd.clone());
        let nav = self.bot.navigation;
        let generation = self.bot.request;
        self.bot.opening = true;
        cx.notify();
        cx.spawn(async move |this, cx| {
            let result = cx.background_executor().spawn(async move { fetch() }).await;
            let _ = handle.update(cx, |_, window, cx| {
                let _ = this.update(cx, |this, cx| {
                    if nav != this.bot.navigation || generation != this.bot.request {
                        return;
                    }
                    this.bot.opening = false;
                    if this.bot.connection != Some(this.daemon.client().connection_id()) {
                        this.bot_reconnected(this.daemon.client().connection_id(), cx);
                        return;
                    }
                    let id = if let Some(id) = this.session_for_native(&native) {
                        this.goto_bot(id, cx);
                        id
                    } else {
                        match result {
                            Ok(history) => this.import_provider_session_with_mode(
                                summary, history, mode, window, cx,
                            ),
                            Err(error) => {
                                let msg = if error
                                    .to_string()
                                    .to_ascii_lowercase()
                                    .contains("attached to another connection")
                                {
                                    tr!("bot.today_other_client")
                                } else {
                                    tr!("bot.failed")
                                };
                                this.show_toast(msg);
                                cx.notify();
                                return;
                            }
                        }
                    };
                    if let Some(target) = target {
                        this.goto_today_task(id, target, cx);
                    } else if this.bot_session() == Some(id) {
                        this.open_today_summary(cx);
                    }
                    this.apply_pending_bot_followup(id, window, cx);
                    cx.notify();
                });
            });
        })
        .detach();
    }
}

impl Waku {
    pub(super) fn session_for_native(&self, native: &str) -> Option<Uuid> {
        let active: HashSet<Uuid> = self
            .runtimes
            .keys()
            .copied()
            .chain(self.idle_runtime_starts.iter().copied())
            .collect();
        preferred_native_session(
            &self.state.sessions,
            native,
            &active,
            self.state.selected_session,
        )
    }

    pub(super) fn bot_history_items(&self, query: &str) -> Vec<(String, String, String, u64)> {
        let Some(items) = self.bot.home.as_ref().and_then(|h| h.past.as_ref()) else {
            return vec![];
        };
        let query = query.trim().to_lowercase();
        items
            .iter()
            .filter_map(|e| {
                let native = e["session_id"].as_str()?;
                let session = &e["session"];
                let local = self
                    .state
                    .sessions
                    .iter()
                    .find(|s| native_id(s) == Some(native));
                let mut title = session["title"]
                    .as_str()
                    .filter(|s| !s.trim().is_empty())
                    .map(str::to_owned)
                    .or_else(|| local.map(super::sidebar::localized_session_title))
                    .unwrap_or_default();
                if title.is_empty() {
                    title = tr!("session.new_task");
                }
                if !title.to_lowercase().contains(&query) {
                    return None;
                }
                if local.is_some_and(|s| {
                    self.schedule_inbox.has_unread_session(s.id)
                        || self
                            .deerflow_tasks
                            .get(&s.id)
                            .is_some_and(|tasks| tasks.bot_attention().0 > 0)
                }) {
                    title.insert_str(0, "● ");
                }
                let time = chrono::DateTime::parse_from_rfc3339(e["ended_at"].as_str()?)
                    .ok()?
                    .timestamp()
                    .max(0) as u64;
                Some((
                    native.to_owned(),
                    title,
                    session["cwd"].as_str()?.to_owned(),
                    time,
                ))
            })
            .collect()
    }

    pub(super) fn open_bot_history(
        &mut self,
        native: String,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.bot_changing_topic() {
            return;
        }
        self.bot.opening = true;
        self.bot_request(Action::History(native, window.window_handle()), cx);
        cx.notify();
    }

    fn new_topic(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if self.bot_changing_topic() {
            return;
        }
        self.start_bot_topic(window.window_handle(), cx);
    }

    // Keep the unsent topic separate from project-scoped local drafts. Repeated
    // clicks return to this same composer, without allocating an ACP session.
    fn start_bot_topic(&mut self, handle: gpui::AnyWindowHandle, cx: &mut Context<Self>) {
        self.bot.draft_parked = false;
        if let Some(id) = self.bot.draft {
            self.focus_bot_draft(id, handle, cx);
            return;
        }
        let project = self
            .selected_project()
            .filter(|p| {
                !p.is_projectless() || self.selected_session().is_some_and(|s| self.bot.matches(s))
            })
            .map(|p| p.id);
        if let Some(project) = project {
            self.install_bot_draft(project, handle, cx);
        } else {
            self.bot_projectless(None, Some(handle), cx);
        }
    }

    fn focus_bot_draft(&mut self, id: Uuid, handle: gpui::AnyWindowHandle, cx: &mut Context<Self>) {
        self.goto_bot(id, cx);
        let weak = cx.entity().downgrade();
        cx.defer(move |cx| {
            let _ = handle.update(cx, |_, window, cx| {
                let _ = weak.update(cx, |this, cx| {
                    if this.state.selected_session == Some(id)
                        && this.workspace_page == WorkspacePage::Chat
                        && this.settings_page.is_none()
                    {
                        window.focus(&this.composer_focus(cx), cx);
                    }
                });
            });
        });
    }

    fn install_bot_draft(
        &mut self,
        project: Uuid,
        handle: gpui::AnyWindowHandle,
        cx: &mut Context<Self>,
    ) {
        let session = self.topic_session(project);
        let id = session.id;
        self.state.push_session(session);
        self.bot.draft = Some(id);
        self.focus_bot_draft(id, handle, cx);
    }

    pub(super) fn editable_bot_draft(&self) -> Option<Uuid> {
        self.bot.draft.filter(|id| {
            self.selected_session()
                .is_some_and(|s| s.id == *id && !s.has_started() && !s.is_busy())
        })
    }

    pub(super) fn bot_change_project(
        &mut self,
        id: Uuid,
        project_id: Uuid,
        cx: &mut Context<Self>,
    ) {
        if self.editable_bot_draft() != Some(id) || self.bot_changing_topic() {
            return;
        }
        if let Some(s) = self.state.session_mut(id) {
            if s.project_id == project_id {
                return;
            }
            s.project_id = project_id;
            s.workspace = SessionWorkspace::Local;
            s.additional_directories.clear();
        }
        self.state.selected_project = Some(project_id);
        self.invalidate_workspace_queries(cx);
        self.refresh_composer_sources(cx);
        self.save();
        cx.notify();
    }

    pub(super) fn bot_projectless(
        &mut self,
        id: Option<Uuid>,
        handle: Option<gpui::AnyWindowHandle>,
        cx: &mut Context<Self>,
    ) {
        if self.bot_changing_topic() {
            return;
        }
        self.bot.opening = true;
        cx.notify();
        let nav = self.bot.navigation;
        let workspace = waku_client::WorkspaceClient::new(self.daemon.client());
        cx.spawn(async move |this, cx| {
            let result = cx
                .background_executor()
                .spawn(async move { super::sessions::projectless_workspace(workspace) })
                .await;
            let _ = this.update(cx, |this, cx| {
                if this.bot.navigation != nav
                    || this.bot.draft != id
                    || id.is_some() && this.editable_bot_draft() != id
                {
                    return;
                }
                this.bot.opening = false;
                match result {
                    Ok(project) => {
                        let project_id = project.id;
                        this.state.projects.push(project);
                        if let Some(id) = id {
                            this.bot_change_project(id, project_id, cx)
                        } else if let Some(handle) = handle {
                            this.install_bot_draft(project_id, handle, cx)
                        }
                    }
                    Err(error) => {
                        this.show_toast(tr!("errors.create_projectless_task", error = error))
                    }
                }
                cx.notify();
            });
        })
        .detach();
    }

    fn topic_session(&self, project_id: Uuid) -> AgentSession {
        let mut next = self.state.new_session(project_id);
        next.runtime_mode = self.team_workbench.default_approval;
        if self.bot.topics()
            && let Some(prev) = self.selected_session().filter(|s| self.bot.matches(s))
        {
            if prev.workspace.path().is_some() && prev.project_id == project_id {
                next.workspace.clone_from(&prev.workspace);
            }
            next.model.clone_from(&prev.model);
            let model = self.provider_probe(prev.provider).and_then(|probe| {
                probe
                    .models
                    .iter()
                    .find(|m| Some(&m.id) == prev.model.as_ref())
            });
            next.reasoning_effort = prev
                .reasoning_effort
                .clone()
                .filter(|v| model.is_none_or(|m| m.reasoning_efforts.iter().any(|o| o.id == *v)));
            next.thinking_mode = prev
                .thinking_mode
                .clone()
                .filter(|v| model.is_none_or(|m| m.thinking_modes.iter().any(|o| o.id == *v)));
            next.service_tier = prev
                .service_tier
                .clone()
                .filter(|v| model.is_none_or(|m| m.service_tiers.iter().any(|o| o.id == *v)));
            next.context_window = prev
                .context_window
                .clone()
                .filter(|v| model.is_none_or(|m| m.context_windows.iter().any(|o| o.id == *v)));
        }
        next
    }

    pub(super) fn bot_creation_request(
        &self,
        session: &AgentSession,
    ) -> anyhow::Result<Option<Value>> {
        if self.bot.draft != Some(session.id) {
            return Ok(None);
        }
        let home = self
            .bot
            .home
            .as_ref()
            .ok_or_else(|| anyhow::anyhow!(tr!("bot.failed")))?;
        anyhow::ensure!(
            session.provider == ProviderKind::DeerFlow
                && session.provider_cursor.is_none()
                && self.bot.connection == Some(self.daemon.client().connection_id()),
            "{}",
            tr!("bot.conflict")
        );
        let mut req = home.topic_request("personal.topic.new");
        req["approval_mode"] = json!(session.runtime_mode.deerflow_approval());
        Ok(Some(req))
    }

    pub(super) fn accept_created_topic(&mut self, id: Uuid, reply: Value, cx: &mut Context<Self>) {
        let Some(home) = Home::from_envelope(&reply) else {
            return;
        };
        let Some(native) = home.native.clone() else {
            return;
        };
        if let Some(s) = self.state.session_mut(id) {
            s.provider_cursor = Some(ProviderResumeCursor::DeerFlow { session_id: native });
        }
        self.bot.forget(id);
        if self
            .bot
            .home
            .as_ref()
            .is_some_and(|h| h.instance == home.instance && h.revision <= home.revision)
        {
            self.bot.request += 1;
            self.bot.home = Some(home);
            self.bot.today = today::Today::default();
            if self.state.selected_session == Some(id) {
                self.open_today_summary(cx)
            }
            self.refresh_history_palette(cx);
        }
        cx.notify();
    }

    fn bot_info(&self, id: Uuid, window: &mut Window, cx: &mut Context<Self>) {
        let Some(s) = self.state.sessions.iter().find(|s| s.id == id) else {
            return;
        };
        let Some(path) = self.workspace_path_for_session(s) else {
            return;
        };
        let detail = format!(
            "{}\n{}\n{} · {}",
            s.display_title(),
            path.display(),
            s.model.as_deref().unwrap_or("DeerFlow"),
            s.runtime_mode.label()
        );
        let _ = window.prompt(
            gpui::PromptLevel::Info,
            &tr!("bot.info"),
            Some(&detail),
            &[gpui::PromptButton::new("OK")],
            cx,
        );
    }

    pub(super) fn resume_bot_topic(
        &mut self,
        native: String,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.bot_changing_topic() {
            return;
        }
        let Some(home) = self.bot.home.clone() else {
            return;
        };
        let Some(entry) = home.previous(&native) else {
            return;
        };
        let session = &entry["session"];
        let title = self.topic_title(&native).unwrap_or_default();
        let mut detail = format!(
            "{}\n{}\n{} · {}",
            title,
            session["cwd"].as_str().unwrap_or_default(),
            session["model"].as_str().unwrap_or("DeerFlow"),
            session["approval_mode"].as_str().unwrap_or_default()
        );
        if let Some(id) = self.bot_session() {
            let (count, mut approvals) = self
                .deerflow_tasks
                .get(&id)
                .map_or((0, 0), |tasks| tasks.bot_pending_counts());
            if let Some(r) = self.runtimes.get(&id) {
                approvals += r.permission_queue.len() + usize::from(r.pending_permission.is_some());
            }
            if count + approvals > 0 {
                detail.push_str(&format!(
                    "\n{}",
                    tr!("bot.past_pending", count = count, approvals = approvals)
                ));
            }
        }
        let answer = window.prompt(
            gpui::PromptLevel::Info,
            &tr!("bot.resume"),
            Some(&detail),
            &[
                gpui::PromptButton::cancel(crate::i18n::label("common.cancel")),
                gpui::PromptButton::new(tr!("bot.resume")),
            ],
            cx,
        );
        let handle = window.window_handle();
        let nav = self.bot.navigation;
        cx.spawn(async move |this, cx| {
            if !matches!(answer.await, Ok(1)) {
                return;
            }
            let _ = this.update(cx, |this, cx| {
                if this.bot.navigation != nav
                    || this.bot_changing_topic()
                    || !this
                        .bot
                        .home
                        .as_ref()
                        .is_some_and(|h| h.same_binding(&home))
                {
                    this.show_toast(tr!("bot.conflict"));
                    return;
                }
                this.bot_request(Action::Resume(native, handle), cx);
            });
        })
        .detach();
    }

    pub(super) fn topic_title(&self, native: &str) -> Option<String> {
        self.bot_history_items("")
            .into_iter()
            .find(|(id, _, _, _)| id == native)
            .map(|(_, title, _, _)| title.trim_start_matches("● ").to_owned())
    }

    pub(super) fn rename_bot_topic(
        &mut self,
        native: String,
        title: String,
        cx: &mut Context<Self>,
    ) {
        if !self.bot_changing_topic() {
            self.bot_request(Action::Rename(native, title), cx);
        }
    }

    pub(super) fn delete_bot_topic(
        &mut self,
        native: String,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let Some(home) = self.bot.home.clone() else {
            return;
        };
        let Some(entry) = home.previous(&native) else {
            return;
        };
        let title = self.topic_title(&native).unwrap_or_default();
        let detail = format!(
            "{}\n{}",
            tr!("bot.delete_confirm", title = title),
            entry["session"]["cwd"].as_str().unwrap_or_default()
        );
        let answer = window.prompt(
            gpui::PromptLevel::Warning,
            &tr!("bot.delete"),
            Some(&detail),
            &[
                gpui::PromptButton::cancel(crate::i18n::label("common.cancel")),
                gpui::PromptButton::new(tr!("bot.delete")),
            ],
            cx,
        );
        cx.spawn(async move |this, cx| {
            if !matches!(answer.await, Ok(1)) {
                return;
            }
            let _ = this.update(cx, |this, cx| {
                if this.bot_changing_topic()
                    || !this
                        .bot
                        .home
                        .as_ref()
                        .is_some_and(|h| h.same_binding(&home))
                {
                    this.show_toast(tr!("bot.conflict"));
                    return;
                }
                let Ok(ids) = this.deerflow_local_sessions_for_deletion(&native) else {
                    this.show_toast(tr!("bot.busy"));
                    return;
                };
                if ids.iter().any(|id| {
                    this.deerflow_tasks
                        .get(id)
                        .is_some_and(|b| b.bot_pending_counts() != (0, 0))
                        || this.runtimes.get(id).is_some_and(|r| {
                            r.pending_permission.is_some()
                                || !r.permission_queue.is_empty()
                                || r.pending_user_input.is_some()
                                || r.pending_computer_approval.is_some()
                        })
                }) {
                    this.show_toast(tr!("bot.busy"));
                    return;
                }
                let drivers: Vec<_> = ids
                    .iter()
                    .filter_map(|id| this.runtimes.get(id).map(|r| r.driver.clone()))
                    .collect();
                let mut input = home.topic_request("personal.topic.delete");
                input["session_id"] = json!(native);
                let client = this.daemon.client();
                let connection = client.connection_id();
                this.bot.writing = true;
                this.bot.request += 1;
                cx.notify();
                cx.spawn(async move |this, cx| {
                    let local = ids.clone();
                    let result = cx
                        .background_executor()
                        .spawn(async move {
                            super::deerflow_settings::delete_deerflow_history(
                                Some(input),
                                &native,
                                &local,
                                !drivers.is_empty(),
                                |id, command| client.request(id, Uuid::nil(), command),
                                || {
                                    for driver in &drivers {
                                        driver.close();
                                    }
                                },
                                || std::thread::sleep(Duration::from_millis(200)),
                            )
                        })
                        .await;
                    let _ = this.update(cx, |this, cx| {
                        if this.daemon.client().connection_id() != connection {
                            this.bot_reconnected(this.daemon.client().connection_id(), cx);
                            return;
                        }
                        this.bot.writing = false;
                        match result {
                            Ok(()) => {
                                for id in ids {
                                    this.forget_session(id, cx)
                                }
                                this.show_success_toast(tr!("deerflow.history.deleted"));
                            }
                            Err(error) => this.show_toast(error.to_string()),
                        }
                        this.refresh_bot(cx);
                        cx.notify();
                    });
                })
                .detach();
            });
        })
        .detach();
    }

    fn bot_delegation_block(&self) -> Option<String> {
        if self.editable_bot_draft().is_some() {
            return None;
        }
        let session = &self.bot.home.as_ref()?.session;
        if session["mode"].as_str() == Some("plan") {
            return Some(tr!("bot.plan_no_delegate"));
        }
        if session["subagents"].as_bool() == Some(false) {
            return Some(tr!("bot.subagents_disabled"));
        }
        None
    }

    pub(super) fn request_bot_delegation_draft(
        &mut self,
        id: Uuid,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if let Some(reason) = self.bot_delegation_block() {
            self.show_toast(reason);
            cx.notify();
            return;
        }
        self.add_bot_instruction(id, crate::i18n::label("bot.delegate_draft"), window, cx);
    }

    // Preserve staged attachments and the existing draft. Only the normal
    // send action turns these editable instructions into a model request.
    pub(super) fn add_bot_instruction(
        &mut self,
        id: Uuid,
        text: &str,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.bot_blocks_input()
            || !self
                .selected_session()
                .is_some_and(|s| s.id == id && (self.bot.matches(s) || self.bot.draft == Some(id)))
        {
            return;
        }
        self.composer.update(cx, |input, cx| {
            let draft = input.content(cx);
            if draft.starts_with(text) {
                return;
            }
            let addition = if draft.is_empty() {
                format!("{text}\n")
            } else {
                format!("{text}\n\n")
            };
            input.replace_range(0..0, &addition, cx);
        });
        self.capture_and_save_current_composer_draft(cx);
        window.focus(&self.composer_focus(cx), cx);
        cx.notify();
    }

    pub(super) fn render_bot_menu(&self, id: Uuid, cx: &mut Context<Self>) -> AnyElement {
        let theme = Theme::current(cx);
        let w = cx.entity().downgrade();
        let entity_notify_enabled = self.bot.today.system_notifications_enabled();
        let brief_summary_enabled = self.bot.prefs.brief_summary;
        let busy_side_reply_enabled = self.bot.prefs.busy_side_reply;
        let can_return = self.editable_bot_draft() == Some(id)
            && self
                .bot
                .home
                .as_ref()
                .is_some_and(|home| home.native.is_some());
        dropdown_menu(
            div()
                .id("bot-actions")
                .size(px(28.))
                .rounded(px(6.))
                .flex()
                .items_center()
                .justify_center()
                .hover(|s| s.bg(theme.overlay))
                .focus_visible(|s| s.border_1().border_color(theme.accent))
                .tooltip(Tooltip::text(tr!("bot.options")))
                .child(icon("icons/ellipsis.svg", 16., theme.text_secondary)),
            "bot-actions-menu",
            &self.menu_handle("bot-actions", cx).with_tab_trigger(),
            MenuAlign::BelowRight,
            move |_| {
                let (info, new, history, delegate, notify, summary_cb, busy_cb) = (
                    w.clone(),
                    w.clone(),
                    w.clone(),
                    w.clone(),
                    w.clone(),
                    w.clone(),
                    w.clone(),
                );
                let mut items = vec![
                    MenuItem::new(tr!("bot.topic"), move |window, cx| {
                        let _ = new.update(cx, |this, cx| this.new_topic(window, cx));
                    }),
                    MenuItem::new(tr!("bot.history"), move |window, cx| {
                        let _ =
                            history.update(cx, |this, cx| this.open_history_palette(window, cx));
                    }),
                    MenuItem::Separator,
                    MenuItem::new(tr!("bot.delegate"), move |window, cx| {
                        let _ = delegate.update(cx, |this, cx| {
                            this.request_bot_delegation_draft(id, window, cx)
                        });
                    }),
                    MenuItem::new(tr!("bot.info"), move |window, cx| {
                        let _ = info.update(cx, |this, cx| this.bot_info(id, window, cx));
                    }),
                    MenuItem::Separator,
                    MenuItem::new(
                        if brief_summary_enabled {
                            tr!("bot.completion_summary_off")
                        } else {
                            tr!("bot.completion_summary_on")
                        },
                        move |_, cx| {
                            let _ = summary_cb
                                .update(cx, |this, cx| this.toggle_bot_completion_report(cx));
                        },
                    ),
                    MenuItem::new(
                        if busy_side_reply_enabled {
                            tr!("bot.busy_side_reply_off")
                        } else {
                            tr!("bot.busy_side_reply_on")
                        },
                        move |_, cx| {
                            let _ =
                                busy_cb.update(cx, |this, cx| this.toggle_bot_busy_side_reply(cx));
                        },
                    ),
                    MenuItem::new(
                        if entity_notify_enabled {
                            tr!("bot.os_notify_off")
                        } else {
                            tr!("bot.os_notify_on")
                        },
                        move |_, cx| {
                            let _ = notify
                                .update(cx, |this, cx| this.toggle_bot_system_notifications(cx));
                        },
                    ),
                ];
                if can_return {
                    let back = w.clone();
                    items.insert(
                        1,
                        MenuItem::new(tr!("bot.return"), move |window, cx| {
                            let _ =
                                back.update(cx, |this, cx| this.return_to_bot_topic(window, cx));
                        }),
                    );
                }
                items
            },
        )
    }

    fn return_to_bot_topic(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if self.bot_changing_topic() {
            return;
        }
        self.bot.draft_parked = true;
        self.open_bot(window, cx);
    }

    pub(super) fn refresh_bot_prefs(&mut self, cx: &mut Context<Self>) {
        if self.daemon.local_transport_unavailable() {
            return;
        }
        let client = self.daemon.client();
        let connection = client.connection_id();
        cx.spawn(async move |this, cx| {
            let reply = cx
                .background_executor()
                .spawn(async move {
                    manage(&client, json!({"operation": "personal.prefs.get"}))
                })
                .await
                .unwrap_or_default();
            let _ = this.update(cx, |this, cx| {
                if connection != this.daemon.client().connection_id() || reply["ok"] != true {
                    return;
                }
                let data = &reply["data"];
                this.bot.prefs = BotPrefs {
                    loaded: true,
                    revision: data["revision"].as_u64().unwrap_or(0),
                    brief_summary: data["completion_report"] == "brief_summary",
                    busy_side_reply: data["busy_side_reply"] == true,
                };
                cx.notify();
            });
        })
        .detach();
    }

    fn toggle_bot_completion_report(&mut self, cx: &mut Context<Self>) {
        let next = if self.bot.prefs.brief_summary {
            "card_only"
        } else {
            "brief_summary"
        };
        let payload = json!({
            "operation": "personal.prefs.set",
            "completion_report": next,
        });
        let client = self.daemon.client();
        let connection = client.connection_id();
        cx.spawn(async move |this, cx| {
            let reply = cx
                .background_executor()
                .spawn(async move { manage(&client, payload) })
                .await
                .unwrap_or_default();
            let _ = this.update(cx, |this, cx| {
                if connection != this.daemon.client().connection_id() {
                    return;
                }
                if reply["ok"] == true {
                    let data = &reply["data"];
                    this.bot.prefs = BotPrefs {
                        loaded: true,
                        revision: data["revision"].as_u64().unwrap_or(0),
                        brief_summary: data["completion_report"] == "brief_summary",
                        busy_side_reply: data["busy_side_reply"] == true,
                    };
                    let msg = if this.bot.prefs.brief_summary {
                        tr!("bot.completion_summary_enabled")
                    } else {
                        tr!("bot.completion_summary_disabled")
                    };
                    this.show_toast(msg);
                } else {
                    this.show_toast(tr!("bot.conflict"));
                }
                cx.notify();
            });
        })
        .detach();
    }

    fn toggle_bot_busy_side_reply(&mut self, cx: &mut Context<Self>) {
        let next = !self.bot.prefs.busy_side_reply;
        let payload = json!({
            "operation": "personal.prefs.set",
            "busy_side_reply": next,
        });
        let client = self.daemon.client();
        let connection = client.connection_id();
        cx.spawn(async move |this, cx| {
            let reply = cx
                .background_executor()
                .spawn(async move { manage(&client, payload) })
                .await
                .unwrap_or_default();
            let _ = this.update(cx, |this, cx| {
                if connection != this.daemon.client().connection_id() {
                    return;
                }
                if reply["ok"] == true {
                    let data = &reply["data"];
                    this.bot.prefs = BotPrefs {
                        loaded: true,
                        revision: data["revision"].as_u64().unwrap_or(0),
                        brief_summary: data["completion_report"] == "brief_summary",
                        busy_side_reply: data["busy_side_reply"] == true,
                    };
                    let msg = if this.bot.prefs.busy_side_reply {
                        tr!("bot.busy_side_reply_enabled")
                    } else {
                        tr!("bot.busy_side_reply_disabled")
                    };
                    this.show_toast(msg);
                } else {
                    this.show_toast(tr!("bot.conflict"));
                }
                cx.notify();
            });
        })
        .detach();
    }

    pub(super) fn render_history_actions(&self, id: Uuid, cx: &mut Context<Self>) -> Div {
        let theme = Theme::current(cx);
        let button = |id: &'static str, title: String| {
            div()
                .id(id)
                .tab_index(0)
                .rounded(px(6.))
                .px(px(14.))
                .py(px(8.))
                .bg(theme.overlay)
                .text_color(theme.text)
                .hover(|s| s.bg(theme.overlay_strong))
                .focus_visible(|s| s.border_1().border_color(theme.accent))
                .child(title)
        };
        div()
            .flex()
            .items_center()
            .justify_center()
            .gap(px(12.))
            .p(px(14.))
            .child(button("back-to-bot", tr!("bot.return")).on_activation(cx, Self::open_bot))
            .child(button("resume-bot", tr!("bot.resume")).on_activation(
                cx,
                move |this, window, cx| {
                    if let Some(native) = this
                        .selected_session()
                        .filter(|s| s.id == id)
                        .and_then(native_id)
                        .map(str::to_owned)
                    {
                        this.resume_bot_topic(native, window, cx)
                    }
                },
            ))
    }
}

// Runs on the submission worker after the final workspace (including a
// new worktree) is known. Never fall back to creating a regular session.
pub(super) fn create_topic(
    client: &waku_client::DaemonClient,
    mut request: Value,
    cwd: &Path,
) -> anyhow::Result<Value> {
    request["cwd"] = json!(cwd);
    let reply = manage(client, request.clone())?;
    let home = Home::from_envelope(&reply).filter(|h| {
        h.state == "ready"
            && h.created_by_bot
            && request["expected_instance_id"] == h.instance
            && request["expected_revision"]
                .as_u64()
                .and_then(|r| r.checked_add(1))
                == Some(h.revision)
            && h.session["approval_mode"] == request["approval_mode"]
    });
    anyhow::ensure!(home.is_some(), "{}", tr!("bot.conflict"));
    Ok(reply)
}
