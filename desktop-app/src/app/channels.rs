//! Channel UI only renders cached, redacted host state. Plugin code never runs here.
use super::deerflow_settings::SettingsButtonStyle;
use super::deerflow_settings::df_button;
use super::*;
use base64::Engine as _;
use serde_json::{Value, json};

mod channel_list;
mod conversation_list;
mod editor;
use channel_list::ChannelList;
#[cfg(test)]
mod history_interaction_tests;
#[cfg(all(test, target_os = "windows"))]
mod window_tests;

#[derive(Clone, Copy, PartialEq, Eq)]
enum ChannelRequestMode {
    Action,
    Poll,
}

#[derive(Default)]
struct ChannelRequests {
    generation: u64,
    action: Option<u64>,
    poll: Option<u64>,
}

impl ChannelRequests {
    fn busy(&self) -> bool {
        self.action.is_some()
    }

    fn begin(&mut self, mode: ChannelRequestMode) -> Option<u64> {
        if self.busy() || (mode == ChannelRequestMode::Poll && self.poll.is_some()) {
            return None;
        }
        self.generation += 1;
        let slot = match mode {
            ChannelRequestMode::Action => &mut self.action,
            ChannelRequestMode::Poll => &mut self.poll,
        };
        *slot = Some(self.generation);
        Some(self.generation)
    }

    fn finish(&mut self, mode: ChannelRequestMode, generation: u64) -> bool {
        let slot = match mode {
            ChannelRequestMode::Action => &mut self.action,
            ChannelRequestMode::Poll => &mut self.poll,
        };
        if *slot != Some(generation) {
            return false;
        }
        *slot = None;
        self.generation == generation
    }

    fn invalidate_poll(&mut self) {
        self.generation += 1;
    }
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
enum ChannelPage {
    #[default]
    List,
    Editor,
    Conversations,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Confirmation {
    Disable,
    Logout,
    FullAccess,
    Discard,
    CancelLogin,
}

pub(super) struct ChannelSettings {
    page: ChannelPage,
    list: ChannelList,
    back_focus: FocusHandle,
    list_scroll: gpui::Point<Pixels>,
    show_credentials: bool,
    show_help: bool,
    jump_to_review: bool,
    items: Vec<Value>,
    selected: String,
    workspace: Entity<TextInput>,
    verify: Entity<TextInput>,
    options: Vec<Entity<TextInput>>,
    requests: ChannelRequests,
    polling: bool,
    login: Value,
    pairing_expires: Option<Instant>,
    qr: Option<Arc<gpui::Image>>,
    error: Option<String>,
    poll_error: Option<String>,
    notice: Option<String>,
    confirm: Option<Confirmation>,
    confirm_delete_session: Option<(String, String)>,
    confirm_review: Option<(String, String)>,
    login_after_save: bool,
    history: Vec<Value>,
    history_loaded: bool,
    history_loading: bool,
    history_page: usize,
    history_error: Option<String>,
    form: Value,
    opening_session: bool,
}
impl ChannelSettings {
    pub(super) fn new(window: &mut Window, cx: &mut App) -> Self {
        Self {
            page: ChannelPage::List,
            list: ChannelList::new(window, cx),
            back_focus: cx.focus_handle(),
            list_scroll: gpui::Point::default(),
            show_credentials: false,
            show_help: false,
            jump_to_review: false,
            items: vec![],
            selected: String::new(),
            workspace: cx.new(|cx| TextInput::new(window, cx).tab_stop(0)),
            verify: cx.new(|cx| TextInput::new(window, cx).tab_stop(0)),
            options: (0..16)
                .map(|_| cx.new(|cx| TextInput::new(window, cx).tab_stop(0)))
                .collect(),
            requests: ChannelRequests::default(),
            polling: false,
            login: Value::Null,
            pairing_expires: None,
            qr: None,
            error: None,
            poll_error: None,
            notice: None,
            confirm: None,
            confirm_delete_session: None,
            confirm_review: None,
            login_after_save: false,
            history: vec![],
            history_loaded: false,
            history_loading: false,
            history_page: 0,
            history_error: None,
            form: Value::Null,
            opening_session: false,
        }
    }
    fn current(&self) -> Value {
        self.items
            .iter()
            .find(|v| v["id"] == self.selected)
            .cloned()
            .unwrap_or(Value::Null)
    }

    fn clear_history(&mut self) {
        self.jump_to_review = false;
        self.history.clear();
        self.confirm_delete_session = None;
        self.confirm_review = None;
        self.history_loaded = false;
        self.history_loading = false;
        self.history_page = 0;
        self.history_error = None;
    }

    fn busy(&self) -> bool {
        self.requests.busy() || self.opening_session
    }

    fn login_pending(&self) -> bool {
        self.login["id"].as_str().is_some_and(|id| !id.is_empty())
    }

    fn poll_request(&self) -> Option<Value> {
        if self.busy() {
            return None;
        }
        if self.page == ChannelPage::List {
            return Some(json!({"operation":"channel.list"}));
        }
        if self.selected.is_empty() || self.login["state"] == "verification_required" {
            return None;
        }
        if self.login_pending()
            && matches!(self.login["state"].as_str(), Some("pending" | "scanned"))
        {
            return Some(
                json!({"operation":"channel.login.poll","id":self.selected,"login_id":self.login["id"]}),
            );
        }
        Some(json!({"operation":"channel.status","id":self.selected}))
    }

    fn reset_detail(&mut self, cx: &mut App) {
        self.requests.invalidate_poll();
        self.list.refresh(&self.items, cx);
        self.page = ChannelPage::List;
        self.selected.clear();
        self.clear_history();
        self.error = None;
        self.poll_error = None;
        self.notice = None;
        self.confirm = None;
        self.show_credentials = false;
        self.show_help = false;
        self.login_after_save = false;
        self.login = Value::Null;
        self.pairing_expires = None;
        self.qr = None;
        self.form = Value::Null;
        for input in [&self.workspace, &self.verify]
            .into_iter()
            .chain(&self.options)
        {
            if !input.read(cx).content().is_empty() {
                input.update(cx, |input, cx| input.clear(cx));
            }
        }
    }

    pub(super) fn observe_inputs(&self, cx: &mut Context<Waku>) {
        self.list.observe(cx);
        for input in std::iter::once(&self.workspace).chain(&self.options) {
            cx.subscribe(input, |this, _, event: &InputEvent, cx| {
                if matches!(event, InputEvent::Edited)
                    && this.channel_settings.page == ChannelPage::Editor
                {
                    this.channel_settings.confirm = None;
                    this.channel_settings.notice = None;
                    cx.notify();
                }
            })
            .detach();
        }
    }
}

fn task_status_label(status: &str) -> &str {
    match status {
        "completed" => crate::i18n::label("deerflow.tasks.completed"),
        "running" | "resuming" | "suspending" => crate::i18n::label("deerflow.tasks.running"),
        "waiting_tasks" => crate::i18n::label("deerflow.overview.background"),
        "waiting_approval" => crate::i18n::label("deerflow.channels.waiting_confirmation"),
        "waiting_input" => crate::i18n::label("deerflow.channels.waiting_input"),
        "blocked" => crate::i18n::label("deerflow.channels.blocked"),
        "stopped" => crate::i18n::label("deerflow.channels.stopped"),
        "needs_reconciliation" => crate::i18n::label("deerflow.channels.needs_review"),
        "failed" => crate::i18n::label("deerflow.external_tasks.failed"),
        "cancelled" => crate::i18n::label("deerflow.tasks.cancelled"),
        "idle" => crate::i18n::label("deerflow.channels.idle"),
        "history_only" => crate::i18n::label("deerflow.channels.history_only"),
        other => other,
    }
}

pub(super) fn delivery_status_label(status: &str) -> Option<&'static str> {
    Some(match status {
        "permission_denied" => crate::i18n::label("deerflow.channels.denied"),
        "reply_unavailable" => crate::i18n::label("deerflow.channels.no_reply"),
        "rate_limited" => crate::i18n::label("deerflow.channels.rate_limited"),
        "invalid_credentials" => crate::i18n::label("deerflow.channels.invalid_credentials"),
        "send_rejected" => crate::i18n::label("deerflow.channels.rejected"),
        "unknown" => crate::i18n::label("deerflow.channels.unknown"),
        _ => return None,
    })
}

fn channel_view_changed(previous: &Value, next: &Value) -> bool {
    // Feishu displays pending reviews and the time of the last successful poll to the minute.
    if next["descriptor"]["id"] == "feishu"
        && (previous["unknown"] != next["unknown"]
            || channel_success_minute(previous) != channel_success_minute(next))
    {
        return true;
    }
    [
        "id",
        "descriptor",
        "enabled",
        "workspace",
        "options",
        "authenticated",
        "bound",
        "connected",
        "account",
        "owner",
        "phase",
        "error",
        "legacy_policy",
        "approval",
        "command_review",
        "full_access_authorized",
    ]
    .iter()
    .any(|key| previous[*key] != next[*key])
}

fn channel_success_minute(item: &Value) -> Option<i64> {
    let timestamp = chrono::DateTime::parse_from_rfc3339(item["last_success"].as_str()?)
        .ok()?
        .timestamp();
    (timestamp > 0).then_some(timestamp / 60)
}

fn feishu_pairing_command(
    login: &Value,
    expires: Option<Instant>,
    now: Instant,
) -> Option<(String, u64)> {
    let code = login["pairing_code"].as_str()?.trim();
    let remaining = expires?.saturating_duration_since(now);
    if login["state"] != "binding_required" || code.is_empty() || remaining.is_zero() {
        return None;
    }
    let seconds = remaining.as_secs() + u64::from(remaining.subsec_nanos() > 0);
    Some((format!("/pair {code}"), seconds))
}

fn feishu_connection_label(item: &Value) -> &'static str {
    if item["enabled"] != true {
        crate::i18n::label("deerflow.channels.disabled")
    } else if item["authenticated"] != true {
        crate::i18n::label("deerflow.channels.verify_wait")
    } else if item["connected"] == true {
        crate::i18n::label("deerflow.channels.ready")
    } else if item["error"].as_str().is_some_and(|e| !e.is_empty()) {
        crate::i18n::label("deerflow.channels.connection_error")
    } else {
        crate::i18n::label("deerflow.channels.connecting")
    }
}

fn channel_should_rebind(form: &Value, item: &Value, has_draft: bool) -> bool {
    !has_draft
        && ["id", "descriptor", "workspace", "options", "revision"]
            .iter()
            .any(|key| form[*key] != item[*key])
}

fn visible_channel_fields(descriptor: &Value) -> impl Iterator<Item = (usize, &Value)> {
    let wechat = descriptor["id"] == "wechat";
    descriptor["fields"]
        .as_array()
        .into_iter()
        .flatten()
        .take(16)
        .enumerate()
        .filter(move |(_, field)| {
            !(wechat && matches!(field["key"].as_str(), Some("progress_mode" | "typing")))
        })
}

fn channel_field_placeholder(item: &Value, field: &Value) -> &'static str {
    if item["descriptor"]["id"] == "feishu"
        && item["authenticated"] == true
        && matches!(field["key"].as_str(), Some("app_id" | "app_secret"))
    {
        crate::i18n::label("deerflow.channels.saved_secret")
    } else {
        ""
    }
}

fn channel_login_changed(previous: &Value, next: &Value) -> bool {
    ["id", "state", "pairing_code", "qr_png"]
        .iter()
        .any(|key| previous[*key] != next[*key])
}

fn channel_login_poll_matches(request: &Value, selected: &str, login: &Value) -> bool {
    request["operation"] == "channel.login.poll"
        && request["id"] == selected
        && request["login_id"]
            .as_str()
            .is_some_and(|id| !id.is_empty())
        && request["login_id"] == login["id"]
}

fn phase_label(value: &str) -> &'static str {
    match value {
        "disabled" => crate::i18n::label("deerflow.channels.disabled"),
        "login_required" => crate::i18n::label("deerflow.channels.login_required"),
        "login_pending" | "pending" => crate::i18n::label("deerflow.channels.scan_wait"),
        "scanned" => crate::i18n::label("deerflow.channels.scan_confirm"),
        "verification_required" => crate::i18n::label("deerflow.channels.code_required"),
        "binding_required" => crate::i18n::label("deerflow.channels.confirm_owner"),
        "connecting" => crate::i18n::label("deerflow.overview.connecting"),
        "connected" => crate::i18n::label("daemon.phase_connected"),
        "error" => crate::i18n::label("deerflow.channels.connection_error"),
        "expired" => crate::i18n::label("deerflow.channels.qr_expired"),
        "failed" => crate::i18n::label("deerflow.channels.login_failed"),
        "confirmed" => crate::i18n::label("deerflow.channels.linked"),
        _ => crate::i18n::label("deerflow.channels.updating"),
    }
}

impl Waku {
    pub(super) fn enter_channels(&mut self, cx: &mut Context<Self>) {
        // Keep unfinished input/login intact across settings navigation.
        if self.channel_settings.page != ChannelPage::List
            && !self.channel_settings.busy()
            && !self.channel_settings.login_pending()
            && !self.channel_has_draft(cx)
        {
            self.channel_settings.reset_detail(cx);
        }
        self.channel_request(json!({"operation":"channel.list"}), cx);
        if self.channel_settings.polling {
            return;
        }
        self.channel_settings.polling = true;
        cx.spawn(async move |this, cx| {
            loop {
                cx.background_executor().timer(Duration::from_secs(3)).await;
                let keep = this
                    .update(cx, |this, cx| {
                        if this.settings_page != Some(SettingsPage::Channels) {
                            this.channel_settings.polling = false;
                            return false;
                        }
                        if this.channel_settings.login["state"] == "binding_required"
                            && let Some(expires) = this.channel_settings.pairing_expires
                        {
                            if Instant::now() >= expires {
                                this.channel_settings.pairing_expires = None;
                            }
                            cx.notify();
                        }
                        if let Some(request) = this.channel_settings.poll_request() {
                            this.channel_dispatch(request, ChannelRequestMode::Poll, cx);
                        }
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

    fn open_channel(
        &mut self,
        id: &str,
        page: ChannelPage,
        review: bool,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let s = &mut self.channel_settings;
        if s.busy()
            || s.page == ChannelPage::Editor
            || id.is_empty()
            || !s.items.iter().any(|v| v["id"] == id)
        {
            return;
        }
        if s.page == ChannelPage::List {
            s.list_scroll = self.settings_scroll.offset();
            s.list.select(&s.items, id);
        }
        s.reset_detail(cx);
        s.selected = id.to_owned();
        s.page = page;
        s.jump_to_review = review;
        window.focus(&s.back_focus, cx);
        self.settings_scroll.set_offset(gpui::Point::default());
        if page == ChannelPage::Conversations {
            self.channel_request(json!({"operation":"channel.sessions", "id":id}), cx);
        } else {
            self.channel_rebind(cx);
        }
        cx.notify();
    }

    fn channel_back(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        if self.channel_settings.busy() {
            return;
        }
        let dirty = self.channel_settings.page == ChannelPage::Editor && self.channel_has_draft(cx);
        let s = &mut self.channel_settings;
        if s.login_pending() {
            s.confirm = Some(Confirmation::CancelLogin);
        } else if dirty {
            s.confirm = Some(Confirmation::Discard);
        } else {
            s.reset_detail(cx);
            self.settings_scroll.set_offset(s.list_scroll);
            if window.last_input_was_keyboard() {
                window.focus(&s.list.focus, cx);
            } else {
                window.focus(&self.settings_focus, cx);
            }
            self.channel_dispatch(
                json!({"operation":"channel.list"}),
                ChannelRequestMode::Poll,
                cx,
            );
        }
        cx.notify();
    }

    fn channel_back_button(&self, theme: Theme, cx: &mut Context<Self>) -> Stateful<Div> {
        df_button(
            "channel-back",
            div()
                .flex()
                .items_center()
                .gap(px(5.))
                .child(icon("icons/arrow-left.svg", 14., theme.text_secondary))
                .child(crate::i18n::label("deerflow.channels.list")),
            self.channel_settings.busy(),
            SettingsButtonStyle::ModelNavigation { selected: false },
            theme,
            cx,
            |this, window, cx| this.channel_back(window, cx),
        )
        .track_focus(&self.channel_settings.back_focus)
        .debug_selector(|| "channel-back".into())
    }

    fn channel_escape(
        &mut self,
        event: &KeyDownEvent,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if event.keystroke.key != "escape"
            || event.keystroke.modifiers.modified()
            || self.channel_settings.busy()
        {
            return;
        }
        let s = &mut self.channel_settings;
        if s.confirm.take().is_some()
            || s.confirm_delete_session.take().is_some()
            || s.confirm_review.take().is_some()
        {
            cx.notify();
        } else {
            self.channel_back(window, cx);
        }
        cx.stop_propagation();
    }
    fn channel_rebind(&mut self, cx: &mut Context<Self>) {
        let item = self.channel_settings.current();
        self.channel_settings.confirm = None;
        self.channel_settings.form = item.clone();
        self.channel_settings.workspace.update(cx, |input, cx| {
            let value = item["workspace"].as_str().unwrap_or("");
            if input.content() != value {
                input.set_content(value.to_owned(), cx);
            }
        });
        for (index, input) in self.channel_settings.options.iter().enumerate() {
            let key = item["descriptor"]["fields"][index]["key"]
                .as_str()
                .unwrap_or("");
            input.update(cx, |input, cx| {
                input.set_masked(item["descriptor"]["fields"][index]["secret"] == true, cx);
                input.set_placeholder(
                    channel_field_placeholder(&item, &item["descriptor"]["fields"][index]),
                    cx,
                );
                let value = item["options"][key].as_str().unwrap_or("");
                if input.content() != value {
                    input.set_content(value.to_owned(), cx);
                }
            });
        }
    }
    fn channel_has_draft(&self, cx: &App) -> bool {
        let state = &self.channel_settings;
        let form = &state.form;
        if state.workspace.read(cx).content() != form["workspace"].as_str().unwrap_or("") {
            return true;
        }
        form["descriptor"]["fields"]
            .as_array()
            .is_some_and(|fields| {
                fields.iter().take(16).enumerate().any(|(index, field)| {
                    let key = field["key"].as_str().unwrap_or("");
                    state.options[index].read(cx).content()
                        != form["options"][key].as_str().unwrap_or("")
                })
            })
    }
    fn channel_request(&mut self, request: Value, cx: &mut Context<Self>) {
        self.channel_dispatch(request, ChannelRequestMode::Action, cx);
    }
    fn channel_dispatch(
        &mut self,
        request: Value,
        mode: ChannelRequestMode,
        cx: &mut Context<Self>,
    ) {
        if request["operation"] == "channel.status" && self.channel_settings.selected.is_empty() {
            return;
        }
        let Some(generation) = self.channel_settings.requests.begin(mode) else {
            return;
        };
        if mode == ChannelRequestMode::Action
            && matches!(
                request["operation"].as_str(),
                Some("channel.logout" | "channel.login.cancel")
            )
        {
            self.channel_settings.login = Value::Null;
            self.channel_settings.qr = None;
        }
        if mode == ChannelRequestMode::Action && request["operation"] == "channel.login.poll" {
            self.channel_settings
                .verify
                .update(cx, |input, cx| input.set_content("", cx));
        }
        let read_only = matches!(
            request["operation"].as_str(),
            Some("channel.status" | "channel.sessions")
        );
        if request["operation"] == "channel.sessions" {
            self.channel_settings.history_loading = true;
        }
        if matches!(
            request["operation"].as_str(),
            Some("channel.sessions" | "channel.session.delete" | "channel.review")
        ) {
            self.channel_settings.history_error = None;
            if request["operation"] != "channel.review" {
                self.channel_settings.confirm_review = None;
            }
        }
        if mode == ChannelRequestMode::Action {
            self.channel_freeze_inputs(!read_only, cx);
        }
        let client = self.daemon.client();
        let mut sent = request.clone();
        if let Some(object) = sent.as_object_mut() {
            object.remove("fields");
            object.remove("verify_code");
        }
        cx.spawn(async move |this, cx| {
            let result: anyhow::Result<(Value, Option<Arc<gpui::Image>>)> = cx
                .background_executor()
                .spawn(async move {
                    let response = client.request(
                        Uuid::nil(),
                        Uuid::nil(),
                        waku_client::Command::DeerFlow {
                            operation: "manage".into(),
                            input: request,
                        },
                    )?;
                    let waku_client::ResponsePayload::DeerFlow { data } = response else {
                        anyhow::bail!(crate::i18n::label("deerflow.channels.invalid_response"))
                    };
                    let image = data["qr_png"]
                        .as_str()
                        .filter(|s| s.len() < 256 * 1024)
                        .and_then(|s| base64::engine::general_purpose::STANDARD.decode(s).ok())
                        .map(|bytes| {
                            Arc::new(gpui::Image::from_bytes(gpui::ImageFormat::Png, bytes))
                        });
                    Ok((data, image))
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                // Actions supersede polls without waiting for a background IPC round trip.
                let current = this.channel_settings.requests.finish(mode, generation);
                // Login polling may commit credentials on the host. A history/list refresh
                // must not discard its completion; cancel/start/save clear the attempt instead.
                let current_login = mode == ChannelRequestMode::Poll
                    && channel_login_poll_matches(
                        &sent,
                        &this.channel_settings.selected,
                        &this.channel_settings.login,
                    );
                if !current && !current_login {
                    return;
                }
                if mode == ChannelRequestMode::Poll
                    && (this.settings_page != Some(SettingsPage::Channels)
                        || if sent["operation"] == "channel.list" {
                            this.channel_settings.page != ChannelPage::List
                        } else {
                            sent["id"] != this.channel_settings.selected
                        })
                {
                    return;
                }
                if mode == ChannelRequestMode::Action {
                    this.channel_freeze_inputs(false, cx);
                }
                let mut changed = mode == ChannelRequestMode::Action;
                let operation = sent["operation"].as_str().unwrap_or("");
                if operation == "channel.sessions" {
                    this.channel_settings.history_loading = false;
                }
                match result {
                    Err(error) => {
                        if operation == "channel.sessions" {
                            this.channel_settings.history_error = Some(tr!("deerflow.channels.history_error", error = error));
                        } else if operation == "channel.session.delete" {
                            this.channel_settings.history_error = Some(tr!("deerflow.channels.delete_error", error = error));
                        } else if operation == "channel.review" {
                            this.channel_settings.confirm_review = None;
                            this.channel_settings.history_error = Some(tr!("deerflow.channels.review_error", error = error));
                        } else if mode == ChannelRequestMode::Poll {
                            let error = Some(error.to_string());
                            changed |= this.channel_settings.poll_error != error;
                            this.channel_settings.poll_error = error;
                        } else {
                            this.channel_settings.error = Some(error.to_string());
                            this.channel_settings.login_after_save = false;
                        }
                        if matches!(operation,"channel.login.start" | "channel.login.poll") {
                            this.channel_settings.login = Value::Null;
                            this.channel_settings.qr = None;
                            this.channel_settings.confirm = None;
                            this.channel_freeze_inputs(false,cx);
                            changed = true;
                        }
                    }
                    Ok((data, image)) => {
                        changed |= this.channel_settings.poll_error.take().is_some();
                        if mode == ChannelRequestMode::Action {
                            this.channel_settings.error = None;
                        }
                        match operation {
                            "channel.list" => {
                                let Some(channels) = data["channels"].as_array() else {
                                    this.channel_settings.poll_error = Some(crate::i18n::label("deerflow.channels.invalid_response").into());
                                    cx.notify();
                                    return;
                                };
                                let preserve_draft = this.channel_settings.page == ChannelPage::Editor && this.channel_has_draft(cx);
                                let s = &mut this.channel_settings;
                                if s.page == ChannelPage::List {
                                    changed |= s.error.take().is_some();
                                }
                                changed |= s.update_items(channels, cx);
                                if s.page != ChannelPage::List && !s.items.iter().any(|v| v["id"] == s.selected) {
                                    s.reset_detail(cx);
                                    s.error = Some(crate::i18n::label("deerflow.channels.missing").into());
                                } else if s.page == ChannelPage::Editor && channel_should_rebind(
                                    &s.form, &s.current(), preserve_draft,
                                ) {
                                    this.channel_rebind(cx);
                                }
                            }
                            "channel.status" => {
                                let preserve_draft = this.channel_has_draft(cx);
                                if let Some(item) = this
                                    .channel_settings
                                    .items
                                    .iter_mut()
                                    .find(|v| v["id"] == data["id"])
                                {
                                    changed |= channel_view_changed(item, &data);
                                    *item = data;
                                }
                                if this.channel_settings.page == ChannelPage::Editor && channel_should_rebind(
                                    &this.channel_settings.form,
                                    &this.channel_settings.current(),
                                    preserve_draft,
                                ) {
                                    this.channel_rebind(cx);
                                }
                                let item = this.channel_settings.current();
                                if (item["bound"] == true || item["authenticated"] != true)
                                    && this.channel_settings.login["state"] == "binding_required"
                                {
                                    this.channel_settings.login = Value::Null;
                                    this.channel_settings.pairing_expires = None;
                                    changed = true;
                                }
                            }
                            "channel.configure" => {
                                if let Some(item) = this
                                    .channel_settings
                                    .items
                                    .iter_mut()
                                    .find(|v| v["id"] == sent["id"])
                                {
                                    for key in ["workspace", "enabled", "options"] {
                                        item[key] = sent[key].clone();
                                    }
                                    item["revision"] = data["revision"].clone();
                                    this.channel_settings.form = item.clone();
                                }
                                if this.channel_settings.login_after_save {
                                    this.channel_settings.login_after_save = false;
                                    this.channel_login(cx)
                                } else {
                                    this.channel_request(json!({"operation":"channel.list"}), cx)
                                }
                                this.channel_settings.notice =
                                    Some(crate::i18n::label("deerflow.channels.applied").into());
                            }
                            "channel.permissions" => {
                                this.channel_settings.confirm = None;
                                this.channel_settings.notice = Some(crate::i18n::label("deerflow.channels.permissions_saved").into());
                                this.channel_request(json!({"operation":"channel.list"}),cx);
                            }
                            "personal.channel.bind" | "personal.channel.unbind" => {
                                this.channel_settings.notice = Some(crate::i18n::label("bot.channel_bridge_saved").into());
                                this.channel_request(json!({"operation":"channel.list"}), cx);
                                this.refresh_bot(cx);
                            }
                            "channel.login.start" | "channel.login.poll" | "channel.pair.refresh" => {
                                changed |= channel_login_changed(&this.channel_settings.login, &data);
                                if image.is_some()
                                    && (this.channel_settings.qr.is_none()
                                        || this.channel_settings.login["qr_png"] != data["qr_png"])
                                {
                                    this.channel_settings.qr = image;
                                    changed = true;
                                }
                                let terminal = matches!(
                                    data["state"].as_str(),
                                    Some("confirmed" | "binding_required" | "expired" | "failed")
                                );
                                this.channel_settings.pairing_expires =
                                    if data["state"] == "binding_required" && this.channel_settings.current()["descriptor"]["id"] == "feishu" {
                                        data["expires_in"].as_u64().filter(|&s| (1..=180).contains(&s))
                                            .map(|seconds| Instant::now() + Duration::from_secs(seconds))
                                    } else {
                                        None
                                    };
                                this.channel_settings.login = data;
                                if this.channel_settings.confirm == Some(Confirmation::CancelLogin) && terminal {
                                    this.channel_settings.confirm = None;
                                }
                                if changed || terminal {
                                    this.channel_freeze_inputs(false,cx);
                                }
                                if terminal {
                                    this.channel_settings.show_credentials = false;
                                    this.channel_settings.qr = None;
                                    this.channel_settings.login["id"] = json!("");
                                    if this.channel_settings.login["state"] == "confirmed" {
                                        this.channel_settings.login = Value::Null;
                                        this.channel_settings.notice = Some(crate::i18n::label("deerflow.channels.signed_in").into());
                                    }
                                    this.channel_settings
                                        .verify
                                        .update(cx, |input, cx| input.set_content("", cx));
                                    this.channel_request(json!({"operation":"channel.list"}), cx)
                                }
                            }
                            "channel.logout" | "channel.login.cancel" => {
                                this.channel_settings.show_credentials = false;
                                this.channel_settings.pairing_expires = None;
                                this.channel_settings.login = Value::Null;
                                this.channel_settings.qr = None;
                                this.channel_settings.verify.update(cx, |input, cx| input.set_content("", cx));
                                if this.channel_settings.confirm == Some(Confirmation::CancelLogin) {
                                    this.channel_settings.reset_detail(cx);
                                    this.settings_scroll.set_offset(this.channel_settings.list_scroll);
                                }
                                this.channel_settings.confirm = None;
                                this.channel_request(json!({"operation":"channel.list"}), cx)
                            }
                            "channel.review" => {
                                this.channel_settings.confirm_review = None;
                                if data["reviewed_without_replay"] == true {
                                    this.channel_settings.notice = Some(crate::i18n::label("deerflow.channels.reviewed").into());
                                    this.channel_request(json!({"operation":"channel.sessions", "id":sent["id"]}), cx);
                                } else {
                                    this.channel_settings.history_error = Some(crate::i18n::label("deerflow.channels.review_unknown").into());
                                }
                            }
                            "channel.session.delete" => {
                                if let Some(release_local) = data["release_local"].as_bool() {
                                    if release_local && let Some(id) = sent["session_id"].as_str() {
                                        match this.deerflow_local_sessions_for_deletion(id) {
                                            Ok(local_ids) => {
                                                for local_id in local_ids {
                                                    this.remove_session(local_id, cx);
                                                }
                                            }
                                            Err(message) => this.show_toast(message),
                                        }
                                    }
                                    this.channel_settings.remove_history_row(&sent["account"], &sent["session_id"]);
                                    this.channel_request(json!({"operation":"channel.sessions","id":sent["id"]}), cx);
                                } else {
                                    this.channel_settings.history_error = Some(crate::i18n::label("deerflow.channels.delete_unknown").into());
                                }
                            }
                            "channel.sessions" => {
                                this.channel_settings.history =
                                    data.as_array().cloned().unwrap_or_default();
                                this.channel_settings.history_loaded = true;
                                this.channel_settings.select_requested_review();
                                this.channel_settings.clamp_history_page();
                                // A purged provider session can still have a local transcript.
                                for entry in &mut this.channel_settings.history {
                                    if entry["status"] == "history_only" {
                                        let local = this.state.sessions.iter().any(|s| matches!(
                                            s.provider_cursor.as_ref(),
                                            Some(ProviderResumeCursor::DeerFlow { session_id }) if entry["session_id"] == session_id.as_str()
                                        ));
                                        entry["local_history"] = json!(local);
                                    }
                                }
                            }
                            _ => this.channel_request(json!({"operation":"channel.list"}), cx),
                        }
                    }
                }
                if changed {
                    cx.notify();
                }
            });
        })
        .detach();
        if mode == ChannelRequestMode::Action {
            cx.notify();
        }
    }
    fn channel_save(&mut self, enabled: bool, login: bool, cx: &mut Context<Self>) {
        let item = self.channel_settings.current();
        if enabled
            && self
                .channel_settings
                .workspace
                .read(cx)
                .content()
                .trim()
                .is_empty()
        {
            self.channel_settings.error =
                Some(crate::i18n::label("deerflow.channels.need_workspace").into());
            cx.notify();
            return;
        }
        let mut options = serde_json::Map::new();
        if let Some(fields) = item["descriptor"]["fields"].as_array() {
            for (index, field) in fields.iter().take(16).enumerate() {
                if field["login"] == true {
                    continue;
                }
                if let Some(key) = field["key"].as_str() {
                    options.insert(
                        key.into(),
                        json!(self.channel_settings.options[index].read(cx).content()),
                    );
                }
            }
        }
        self.channel_settings.confirm = None;
        self.channel_settings.login_after_save = enabled && login;
        self.channel_settings.login = Value::Null;
        self.channel_settings.qr = None;
        self.channel_request(
            json!({
                "operation": "channel.configure",
                "id": self.channel_settings.selected,
                "revision": self.channel_settings.form["revision"],
                "workspace": self.channel_settings.workspace.read(cx).content(),
                "enabled": enabled,
                "options": options
            }),
            cx,
        );
    }
    fn channel_freeze_inputs(&mut self, busy: bool, cx: &mut Context<Self>) {
        let lock_config = busy || self.channel_settings.login_pending();
        self.channel_settings
            .workspace
            .update(cx, |input, _| input.set_read_only(lock_config));
        self.channel_settings
            .verify
            .update(cx, |input, _| input.set_read_only(busy));
        for input in &self.channel_settings.options {
            input.update(cx, |input, _| input.set_read_only(lock_config));
        }
    }
    fn channel_delete_session(&mut self, account: &str, session_id: &str, cx: &mut Context<Self>) {
        let settings = &self.channel_settings;
        if settings.requests.busy()
            || settings.opening_session
            || session_id.is_empty()
            || !settings
                .confirm_delete_session
                .as_ref()
                .is_some_and(|(a, s)| a == account && s == session_id)
        {
            return;
        }
        self.channel_settings.confirm_delete_session = None;
        if let Err(message) = self.deerflow_local_sessions_for_deletion(session_id) {
            self.channel_settings.history_error = Some(message.into());
            cx.notify();
            return;
        }
        self.channel_request(
            json!({
                "operation": "channel.session.delete",
                "id": self.channel_settings.selected,
                "account": account,
                "session_id": session_id,
            }),
            cx,
        );
    }

    fn channel_open_session(&mut self, entry: Value, window: &mut Window, cx: &mut Context<Self>) {
        self.open_deerflow_history_session(entry,false,window,cx);
    }
    pub(super) fn open_deerflow_history_session(&mut self,entry:Value,audit:bool,window:&mut Window,cx:&mut Context<Self>){
        if self.channel_settings.opening_session {
            return;
        }
        let Some(id) = entry["session_id"].as_str().filter(|v| !v.is_empty()) else {
            return;
        };
        let summary = ProviderSessionSummary {
            cursor: ProviderResumeCursor::DeerFlow {
                session_id: id.to_owned(),
            },
            title: entry["title"]
                .as_str()
                .unwrap_or(crate::i18n::label("deerflow.channels.chat"))
                .to_owned(),
            cwd: std::path::PathBuf::from(entry["workspace"].as_str().unwrap_or("")),
            created_at: entry["created_ms"].as_u64().unwrap_or(0) / 1000,
            updated_at: entry["updated_ms"].as_u64().unwrap_or(0) / 1000,
        };
        if let Some(id) = self
            .state
            .sessions
            .iter()
            .find(|session| session.provider_cursor.as_ref() == Some(&summary.cursor))
            .map(|session| session.id)
        {
            self.settings_page = None;
            self.select_session(id, cx);
            self.open_deerflow_tasks(cx);
            return;
        }
        self.channel_settings.opening_session = true;
        cx.notify();
        let fetch = self
            .store
            .provider_session_history(summary.cursor.clone(), summary.cwd.clone());
        let handle = window.window_handle();
        let selected = self.channel_settings.selected.clone();
        let current = self.channel_settings.current();
        let mode = if audit { &entry["approval"] } else { &current["approval"] }
            .as_str()
            .and_then(RuntimeMode::from_deerflow_approval)
            .unwrap_or_default();
        cx.spawn(async move |this, cx| {
            let result = cx.background_executor().spawn(async move { fetch() }).await;
            let _ = handle.update(cx, |_, window, cx| {
                let _ = this.update(cx, |this, cx| {
                    this.channel_settings.opening_session = false;
                    cx.notify();
                    let still_open = if audit {
                        this.settings_page == Some(SettingsPage::DeerFlowAdvanced)
                            && this.audit_settings_active()
                            && !this.has_unsaved_deerflow_settings()
                    } else {
                        this.settings_page == Some(SettingsPage::Channels) && this.channel_settings.selected == selected
                    };
                    if !still_open { return; }
                    match result {
                        Ok(history) => {
                            let existing = this.state.sessions.iter().any(|session| {
                                session.provider_cursor.as_ref() == Some(&summary.cursor)
                            });
                            let id = this.import_provider_session(summary, history, window, cx);
                            if !existing && let Some(session) = this.state.session_mut(id) {
                                session.runtime_mode = mode;
                            }
                            this.open_deerflow_tasks(cx);
                        }
                        Err(_) if audit => {
                            this.audit_target_error(cx);
                        }
                        Err(e) => {
                            this.channel_settings.error = Some(e.to_string());
                            cx.notify()
                        }
                    }
                });
            });
        })
        .detach();
    }
    fn channel_pick_workspace(&mut self, cx: &mut Context<Self>) {
        if self.daemon.is_remote() {
            self.channel_settings.error =
                Some(crate::i18n::label("deerflow.channels.remote_path").into());
            cx.notify();
            return;
        }
        let receiver = cx.prompt_for_paths(PathPromptOptions {
            files: false,
            directories: true,
            multiple: false,
            prompt: Some(crate::i18n::label("deerflow.channels.pick_path").into()),
        });
        let id = self.channel_settings.selected.clone();
        cx.spawn(async move |this, cx| {
            if let Ok(Ok(Some(paths))) = receiver.await
                && let Some(path) = paths.first()
            {
                let path = path.to_string_lossy().into_owned();
                let _ = this.update(cx, |this, cx| {
                    if this.channel_settings.page == ChannelPage::Editor
                        && this.channel_settings.selected == id
                        && !this.channel_settings.busy()
                    {
                        this.channel_settings.confirm = None;
                        this.channel_settings
                            .workspace
                            .update(cx, |input, cx| input.set_content(path, cx));
                        cx.notify()
                    }
                });
            }
        })
        .detach();
    }
    fn feishu_credentials_entered(&self, cx: &App) -> bool {
        let state = &self.channel_settings;
        state.form["descriptor"]["fields"]
            .as_array()
            .is_some_and(|fields| {
                fields.iter().take(16).enumerate().all(|(index, field)| {
                    field["login"] != true
                        || field["required"] != true
                        || !state.options[index].read(cx).content().trim().is_empty()
                })
            })
    }

    fn channel_login(&mut self, cx: &mut Context<Self>) {
        let item = self.channel_settings.current();
        if item["descriptor"]["id"] == "feishu" && !self.feishu_credentials_entered(cx) {
            self.channel_settings.error =
                Some(crate::i18n::label("deerflow.channels.feishu_required").into());
            cx.notify();
            return;
        }
        let mut fields = serde_json::Map::new();
        if let Some(list) = item["descriptor"]["fields"].as_array() {
            for (index, field) in list.iter().take(16).enumerate() {
                if field["login"] != true {
                    continue;
                }
                if let Some(key) = field["key"].as_str() {
                    fields.insert(
                        key.into(),
                        json!(self.channel_settings.options[index].read(cx).content()),
                    );
                    self.channel_settings.options[index]
                        .update(cx, |input, cx| input.set_content("", cx));
                }
            }
        }
        self.channel_settings.confirm = None;
        self.channel_settings.login = Value::Null;
        self.channel_settings.qr = None;
        self.channel_settings
            .verify
            .update(cx, |input, cx| input.set_content("", cx));
        self.channel_request(json!({"operation":"channel.login.start","id":self.channel_settings.selected,"fields":fields}),cx);
    }
    pub(super) fn render_channels(&self, window: &Window, cx: &mut Context<Self>) -> AnyElement {
        let theme = Theme::current(cx);
        let s = &self.channel_settings;
        let busy = s.busy();
        let compact = window.viewport_size().width < px(DEFAULT_SIDEBAR_WIDTH + 64.0 + 620.0);
        let mut body = div()
            .mt(px(16.))
            .w_full()
            .min_w_0()
            .flex()
            .flex_col()
            .gap(px(12.))
            .when(s.page != ChannelPage::List, |body| {
                body.on_key_down(cx.listener(Self::channel_escape))
            });
        if let Some(error) = s.error.as_ref().or(s.poll_error.as_ref()) {
            let label = if s.error.is_some() {
                crate::i18n::label("deerflow.channels.failed")
            } else {
                crate::i18n::label("deerflow.channels.update_failed")
            };
            body = body.child(
                div()
                    .flex()
                    .flex_wrap()
                    .gap(px(8.))
                    .items_center()
                    .text_size(sp(12.5))
                    .text_color(theme.danger)
                    .child(format!("{label} · {error}"))
                    .child(df_button(
                        "channel-host-settings",
                        crate::i18n::label("deerflow.channels.service"),
                        busy,
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.open_settings_page(SettingsPage::DeerFlow, cx),
                    )),
            );
        }
        body = body.child(match s.page {
            ChannelPage::List => self
                .render_channel_list(theme, compact, cx)
                .into_any_element(),
            ChannelPage::Editor => self
                .render_channel_editor(theme, compact, cx)
                .into_any_element(),
            ChannelPage::Conversations => self
                .render_channel_conversations(busy, &s.current(), compact, theme, cx)
                .into_any_element(),
        });
        if let Some(notice) = &s.notice {
            body = body.child(
                div()
                    .text_size(sp(12.5))
                    .text_color(theme.text_secondary)
                    .child(notice.clone()),
            );
        }
        body.into_any_element()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn saved_credential_hint_follows_feishu_authentication() {
        let mut item = json!({"descriptor": {"id": "feishu"}});
        for key in ["app_id", "app_secret"] {
            let field = json!({"key": key});
            item["authenticated"] = json!(false);
            assert_eq!(channel_field_placeholder(&item, &field), "");
            item["authenticated"] = json!(true);
            assert_eq!(
                channel_field_placeholder(&item, &field),
                crate::i18n::label("deerflow.channels.saved_secret")
            );
        }
        assert_eq!(
            channel_field_placeholder(&item, &json!({"key": "other"})),
            ""
        );
        item["descriptor"]["id"] = json!("other");
        assert_eq!(
            channel_field_placeholder(&item, &json!({"key": "app_secret"})),
            ""
        );
    }

    #[test]
    fn feishu_pairing_command_is_available_only_until_expiration() {
        let now = Instant::now();
        let expires = now + Duration::from_millis(250);
        let mut login = json!({"state": "binding_required", "pairing_code": "012345"});
        assert_eq!(
            feishu_pairing_command(&login, Some(expires), now),
            Some(("/pair 012345".into(), 1)),
        );
        assert_eq!(feishu_pairing_command(&login, Some(expires), expires), None);
        assert_eq!(feishu_pairing_command(&login, None, now), None);
        login["state"] = json!("confirmed");
        assert_eq!(feishu_pairing_command(&login, Some(expires), now), None);
    }

    #[test]
    fn wechat_feedback_fields_are_hidden_without_shifting_other_inputs() {
        let mut descriptor = json!({
            "id": "wechat",
            "fields": [{"key": "progress_mode"}, {"key": "other"}, {"key": "typing"}]
        });
        let visible: Vec<_> = visible_channel_fields(&descriptor).collect();
        assert_eq!(visible, vec![(1, &descriptor["fields"][1])]);

        descriptor["id"] = json!("other-plugin");
        assert_eq!(visible_channel_fields(&descriptor).count(), 3);
    }

    #[test]
    fn status_labels_distinguish_binding_and_transport() {
        assert_ne!(phase_label("confirmed"), phase_label("connected"));
        assert_ne!(phase_label("disabled"), phase_label("login_required"));
    }

    #[test]
    fn feishu_connection_can_be_healthy_before_owner_binding() {
        let mut previous = status();
        previous["descriptor"]["id"] = json!("feishu");
        previous["bound"] = json!(false);
        previous["phase"] = json!("binding_required");
        assert_eq!(
            feishu_connection_label(&previous),
            crate::i18n::label("deerflow.channels.ready")
        );
        let mut next = previous.clone();
        next["last_success"] = json!("2026-10-17T15:00:12Z");
        assert!(!channel_view_changed(&previous, &next));
        next["last_success"] = json!("2026-10-17T15:01:00Z");
        assert!(channel_view_changed(&previous, &next));
        next["connected"] = json!(false);
        assert_eq!(
            feishu_connection_label(&next),
            crate::i18n::label("deerflow.channels.connecting")
        );
        next["last_success"] = json!("0001-01-01T00:00:00Z");
        assert_eq!(channel_success_minute(&next), None);
    }

    #[test]
    fn task_status_distinguishes_different_waits() {
        assert_eq!(
            task_status_label("blocked"),
            crate::i18n::label("deerflow.channels.blocked")
        );
        assert_ne!(
            task_status_label("waiting_tasks"),
            task_status_label("waiting_approval")
        );
    }

    #[test]
    fn permission_changes_are_visible() {
        let previous = status();
        for key in ["approval", "command_review", "full_access_authorized"] {
            let mut next = previous.clone();
            next[key] = json!("changed");
            assert!(channel_view_changed(&previous, &next));
        }
    }

    #[test]
    fn background_polls_never_set_action_busy_or_overlap() {
        let mut requests = ChannelRequests::default();
        let poll = requests.begin(ChannelRequestMode::Poll).unwrap();
        assert!(!requests.busy());
        assert!(requests.begin(ChannelRequestMode::Poll).is_none());
        assert!(requests.finish(ChannelRequestMode::Poll, poll));
        assert!(!requests.busy());
        assert!(requests.begin(ChannelRequestMode::Poll).is_some());
    }

    #[test]
    fn actions_supersede_polls_and_stale_results_cannot_unlock_them() {
        let mut requests = ChannelRequests::default();
        let poll = requests.begin(ChannelRequestMode::Poll).unwrap();
        let action = requests.begin(ChannelRequestMode::Action).unwrap();
        assert!(requests.busy());
        assert!(requests.begin(ChannelRequestMode::Action).is_none());
        assert!(requests.begin(ChannelRequestMode::Poll).is_none());
        assert!(!requests.finish(ChannelRequestMode::Poll, poll));
        assert!(requests.busy());
        assert!(requests.finish(ChannelRequestMode::Action, action));
        assert!(!requests.busy());
        let next = requests.begin(ChannelRequestMode::Poll).unwrap();
        assert!(requests.finish(ChannelRequestMode::Poll, next));
    }

    #[test]
    fn polls_remain_stale_even_if_the_action_finishes_first() {
        let mut requests = ChannelRequests::default();
        let poll = requests.begin(ChannelRequestMode::Poll).unwrap();
        let action = requests.begin(ChannelRequestMode::Action).unwrap();
        assert!(requests.finish(ChannelRequestMode::Action, action));
        assert!(!requests.busy());
        assert!(requests.begin(ChannelRequestMode::Poll).is_none());
        assert!(!requests.finish(ChannelRequestMode::Poll, poll));
        let next = requests.begin(ChannelRequestMode::Poll).unwrap();
        assert!(!requests.finish(ChannelRequestMode::Poll, poll));
        assert!(requests.finish(ChannelRequestMode::Poll, next));
    }

    #[test]
    fn switching_channels_invalidates_in_flight_polls() {
        let mut requests = ChannelRequests::default();
        let poll = requests.begin(ChannelRequestMode::Poll).unwrap();
        requests.invalidate_poll();
        assert!(!requests.finish(ChannelRequestMode::Poll, poll));
        let next = requests.begin(ChannelRequestMode::Poll).unwrap();
        assert!(requests.finish(ChannelRequestMode::Poll, next));
    }

    fn status() -> Value {
        json!({
            "id": "wechat", "descriptor": {"name": "WeChat", "fields": []},
            "workspace": "D:\\work", "options": {}, "revision": 2,
            "enabled": true, "authenticated": true, "bound": true,
            "connected": true, "account": "account", "owner": "owner",
            "phase": "connected", "error": "", "legacy_policy": false,
            "last_success": "2026-10-17T15:00:00Z", "queued": 0, "unknown": 0
        })
    }

    #[test]
    fn unchanged_and_heartbeat_only_status_does_not_repaint_or_rebind() {
        let previous = status();
        let mut next = previous.clone();
        assert!(!channel_view_changed(&previous, &next));
        assert!(!channel_should_rebind(&previous, &next, false));
        next["last_success"] = json!("2026-10-17T15:00:03Z");
        next["queued"] = json!(3);
        next["unknown"] = json!(1);
        assert!(!channel_view_changed(&previous, &next));
        assert!(!channel_should_rebind(&previous, &next, false));
    }

    #[test]
    fn visible_status_changes_refresh_without_resetting_the_form() {
        let previous = status();
        for (key, value) in [
            ("phase", json!("error")),
            ("error", json!("connection lost")),
            ("connected", json!(false)),
            ("bound", json!(false)),
            ("authenticated", json!(false)),
            ("account", json!("other account")),
            ("owner", json!("other owner")),
            ("enabled", json!(false)),
            ("legacy_policy", json!(true)),
        ] {
            let mut next = previous.clone();
            next[key] = value;
            assert!(channel_view_changed(&previous, &next), "{key}");
            assert!(!channel_should_rebind(&previous, &next, false), "{key}");
        }
    }

    #[test]
    fn saved_configuration_refreshes_the_form_without_overwriting_drafts() {
        let previous = status();
        for (key, value) in [
            ("id", json!("another-channel")),
            ("workspace", json!("D:\\another-workspace")),
            ("options", json!({"server": "https://example.com"})),
            (
                "descriptor",
                json!({"name": "Updated plugin", "fields": []}),
            ),
            ("revision", json!(3)),
        ] {
            let mut next = previous.clone();
            next[key] = value;
            assert!(channel_should_rebind(&previous, &next, false), "{key}");
            assert!(!channel_should_rebind(&previous, &next, true), "{key}");
        }
    }

    #[test]
    fn login_countdown_does_not_repaint_but_state_and_qr_changes_do() {
        let previous = json!({
            "id": "attempt", "state": "pending", "expires_in": 180,
            "qr_png": "first-image", "pairing_code": ""
        });
        let mut next = previous.clone();
        assert!(!channel_login_changed(&previous, &next));
        next["expires_in"] = json!(177);
        assert!(!channel_login_changed(&previous, &next));
        for (key, value) in [
            ("id", "new-attempt"),
            ("state", "scanned"),
            ("state", "verification_required"),
            ("state", "confirmed"),
            ("state", "expired"),
            ("pairing_code", "pair-code"),
            ("qr_png", "new-image"),
        ] {
            let mut next = previous.clone();
            next[key] = json!(value);
            assert!(channel_login_changed(&previous, &next), "{key}");
        }
    }

    #[test]
    fn login_completion_survives_history_refresh_but_not_cancellation_or_replacement() {
        let request = json!({
            "operation": "channel.login.poll", "id": "wechat", "login_id": "attempt"
        });
        let login = json!({"id": "attempt", "state": "pending"});
        let mut requests = ChannelRequests::default();
        let poll = requests.begin(ChannelRequestMode::Poll).unwrap();
        let action = requests.begin(ChannelRequestMode::Action).unwrap();
        assert!(!requests.finish(ChannelRequestMode::Poll, poll));
        assert!(channel_login_poll_matches(&request, "wechat", &login));
        assert!(!channel_login_poll_matches(&request, "other", &login));
        assert!(!channel_login_poll_matches(
            &request,
            "wechat",
            &Value::Null
        ));
        assert!(!channel_login_poll_matches(
            &request,
            "wechat",
            &json!({"id": "new-attempt"})
        ));
        assert!(requests.busy());
        assert!(requests.finish(ChannelRequestMode::Action, action));
    }
}
