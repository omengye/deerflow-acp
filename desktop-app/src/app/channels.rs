//! Channel UI only renders cached, redacted host state. Plugin code never runs here.
use super::deerflow_settings::df_button;
use super::*;
use base64::Engine as _;
use serde_json::{Value, json};

mod conversation_list;
#[cfg(test)]
mod history_interaction_tests;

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

pub(super) struct ChannelSettings {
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
    confirm_logout: bool,
    confirm_full_access: bool,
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
            items: vec![],
            selected: String::new(),
            workspace: cx.new(|cx| TextInput::new(window, cx)),
            verify: cx.new(|cx| TextInput::new(window, cx)),
            options: (0..16)
                .map(|_| cx.new(|cx| TextInput::new(window, cx)))
                .collect(),
            requests: ChannelRequests::default(),
            polling: false,
            login: Value::Null,
            pairing_expires: None,
            qr: None,
            error: None,
            poll_error: None,
            notice: None,
            confirm_logout: false,
            confirm_full_access: false,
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
        self.history.clear();
        self.confirm_delete_session = None;
        self.confirm_review = None;
        self.history_loaded = false;
        self.history_loading = false;
        self.history_page = 0;
        self.history_error = None;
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
        self.channel_request(json!({"operation":"channel.list"}), cx);
        if self.channel_settings.polling {
            return;
        }
        self.channel_settings.polling = true;
        cx.spawn(async move |this, cx| {
            loop {
                cx.background_executor().timer(Duration::from_secs(3)).await;
                let keep = this.update(cx, |this, cx| {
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
                    if !this.channel_settings.requests.busy() {
                        let state = &this.channel_settings;
                        let login = state.login["id"].as_str().unwrap_or("");
                        if !login.is_empty() && matches!(state.login["state"].as_str(), Some("pending" | "scanned")) {
                            this.channel_dispatch(json!({
                                "operation": "channel.login.poll", "id": state.selected, "login_id": login
                            }), ChannelRequestMode::Poll, cx);
                        } else if state.login["state"] != "verification_required" {
                            this.channel_dispatch(json!({"operation": "channel.status", "id": state.selected}), ChannelRequestMode::Poll, cx);
                        }
                    }
                    true
                }).unwrap_or(false);
                if !keep {
                    break;
                }
            }
        }).detach();
    }
    fn channel_select(&mut self, id: String, cx: &mut Context<Self>) {
        if self.channel_settings.requests.busy() || self.channel_settings.opening_session {
            return;
        }
        if self.channel_has_draft(cx) {
            self.channel_settings.error =
                Some(crate::i18n::label("deerflow.channels.draft_pending").into());
            cx.notify();
            return;
        }
        if self.channel_settings.login["id"]
            .as_str()
            .is_some_and(|s| !s.is_empty())
        {
            self.channel_settings.error =
                Some(crate::i18n::label("deerflow.channels.login_pending").into());
            cx.notify();
            return;
        }
        self.channel_settings.requests.invalidate_poll();
        self.channel_settings.poll_error = None;
        self.channel_settings.selected = id;
        self.channel_settings.login = Value::Null;
        self.channel_settings.pairing_expires = None;
        self.channel_settings.qr = None;
        self.channel_settings.confirm_logout = false;
        self.channel_settings.confirm_full_access = false;
        self.channel_settings.clear_history();
        self.channel_rebind(cx);
        cx.notify();
    }
    fn channel_rebind(&mut self, cx: &mut Context<Self>) {
        let item = self.channel_settings.current();
        self.channel_settings.confirm_full_access = false;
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
                        || sent["id"] != this.channel_settings.selected)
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
                        if operation.starts_with("channel.login.") {
                            this.channel_settings.login = Value::Null;
                            this.channel_settings.qr = None;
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
                                let preserve_draft = this.channel_has_draft(cx);
                                let previous = this.channel_settings.selected.clone();
                                this.channel_settings.items =
                                    data["channels"].as_array().cloned().unwrap_or_default();
                                if !this
                                    .channel_settings
                                    .items
                                    .iter()
                                    .any(|v| v["id"] == this.channel_settings.selected)
                                {
                                    this.channel_settings.selected = this
                                        .channel_settings
                                        .items
                                        .first()
                                        .and_then(|v| v["id"].as_str())
                                        .unwrap_or("")
                                        .to_owned();
                                    this.channel_settings.clear_history();
                                }
                                if channel_should_rebind(
                                    &this.channel_settings.form,
                                    &this.channel_settings.current(),
                                    preserve_draft && previous == this.channel_settings.selected,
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
                                if channel_should_rebind(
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
                                this.channel_settings.confirm_full_access = false;
                                this.channel_settings.notice = Some(crate::i18n::label("deerflow.channels.permissions_saved").into());
                                this.channel_request(json!({"operation":"channel.list"}),cx);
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
                                if terminal {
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
                                this.channel_settings.login = Value::Null;
                                this.channel_settings.qr = None;
                                this.channel_settings.verify.update(cx, |input, cx| input.set_content("", cx));
                                this.channel_settings.confirm_logout = false;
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
    fn channel_save(&mut self, enabled: bool, cx: &mut Context<Self>) {
        let item = self.channel_settings.current();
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
        self.channel_settings.login_after_save = enabled
            && item["authenticated"] != true
            && (item["descriptor"]["id"] != "feishu" || self.feishu_credentials_entered(cx));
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
        self.channel_settings
            .workspace
            .update(cx, |input, _| input.set_read_only(busy));
        self.channel_settings
            .verify
            .update(cx, |input, _| input.set_read_only(busy));
        for input in &self.channel_settings.options {
            input.update(cx, |input, _| input.set_read_only(busy));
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
        cx.spawn(async move |this, cx| {
            let result = cx.background_executor().spawn(async move { fetch() }).await;
            let _ = handle.update(cx, |_, window, cx| {
                let _ = this.update(cx, |this, cx| {
                    this.channel_settings.opening_session = false;
                    cx.notify();
                    if this.settings_page != Some(SettingsPage::Channels)
                        || this.channel_settings.selected != selected
                    {
                        return;
                    }
                    match result {
                        Ok(history) => {
                            let existing = this.state.sessions.iter().any(|session| {
                                session.provider_cursor.as_ref() == Some(&summary.cursor)
                            });
                            let id = this.import_provider_session(summary, history, window, cx);
                            if !existing && let Some(session) = this.state.session_mut(id) {
                                session.runtime_mode = RuntimeMode::Ask;
                            }
                            this.open_deerflow_tasks(cx);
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
                    if this.channel_settings.selected == id {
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
        self.channel_settings.confirm_logout = false;
        self.channel_settings.login = Value::Null;
        self.channel_settings.qr = None;
        self.channel_settings
            .verify
            .update(cx, |input, cx| input.set_content("", cx));
        self.channel_request(json!({"operation":"channel.login.start","id":self.channel_settings.selected,"fields":fields}),cx);
    }
    pub(super) fn render_channels(&self, cx: &mut Context<Self>) -> AnyElement {
        let theme = Theme::current(cx);
        let s = &self.channel_settings;
        let item = s.current();
        let busy = s.requests.busy() || s.opening_session;
        let mut body = div().mt(px(16.0)).flex().flex_col().gap(px(16.0)).child(
            div()
                .text_color(theme.text_secondary)
                .child(crate::i18n::label("deerflow.channels.hint")),
        );
        body = body.child(df_button(
            "channel-refresh",
            crate::i18n::label("deerflow.channels.refresh"),
            busy,
            false,
            theme,
            cx,
            |this, _, cx| this.channel_request(json!({"operation":"channel.list"}), cx),
        ));
        for entry in &s.items {
            let id = entry["id"].as_str().unwrap_or("").to_owned();
            let label = format!(
                "{} · {}",
                if id == "feishu" {
                    crate::i18n::label("deerflow.channels.feishu")
                } else {
                    entry["descriptor"]["name"].as_str().unwrap_or(&id)
                },
                phase_label(entry["phase"].as_str().unwrap_or(""))
            );
            body = body.child(df_button(
                SharedString::from(format!("channel-{id}")),
                label,
                busy,
                id == s.selected,
                theme,
                cx,
                move |this, _, cx| this.channel_select(id.clone(), cx),
            ));
        }
        if s.items.is_empty() {
            body = body.child(crate::i18n::label("deerflow.channels.empty"));
        }
        if !item.is_null() {
            let enabled = item["enabled"] == true;
            let feishu = item["descriptor"]["id"] == "feishu";
            let authenticated = item["authenticated"] == true;
            let mut card = div()
                .p(px(18.0))
                .rounded(px(12.0))
                .bg(theme.raised)
                .flex()
                .flex_col()
                .gap(px(12.0));
            card = card.child(
                div()
                    .flex()
                    .items_center()
                    .justify_between()
                    .child(crate::i18n::label("deerflow.channels.enable"))
                    .child(toggle_switch(
                        "channel-enabled",
                        enabled,
                        busy,
                        theme,
                        cx,
                        move |this, _, cx| this.channel_save(!enabled, cx),
                    )),
            );
            card = card.child(crate::i18n::label("background.cwd")).child(
                div()
                    .flex()
                    .gap(px(8.0))
                    .child(
                        TextField::new("channel-workspace", s.workspace.clone())
                            .min_w_0()
                            .flex_1(),
                    )
                    .child(df_button(
                        "channel-directory",
                        crate::i18n::label("deerflow.channels.browse"),
                        busy,
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.channel_pick_workspace(cx),
                    )),
            );
            if feishu && !authenticated {
                card = card
                    .child(crate::i18n::label("deerflow.channels.feishu_create"))
                    .child(crate::i18n::label("deerflow.channels.feishu_subscribe"));
            }
            for (index, field) in visible_channel_fields(&item["descriptor"]) {
                s.options[index].update(cx, |input, cx| {
                    input.set_placeholder(channel_field_placeholder(&item, field), cx);
                });
                card = card
                    .child(
                        field["label"]
                            .as_str()
                            .unwrap_or(crate::i18n::label("deerflow.channels.plugin_settings"))
                            .to_owned(),
                    )
                    .child(
                        TextField::new(("channel-option", index), s.options[index].clone())
                            .w_full()
                            .flex_none(),
                    );
            }
            card = card.child(df_button(
                "channel-save",
                crate::i18n::label("deerflow.save.save_apply"),
                busy,
                false,
                theme,
                cx,
                move |this, _, cx| this.channel_save(enabled, cx),
            ));
            card = card.child(df_button(
                "channel-reset",
                crate::i18n::label("deerflow.channels.revert"),
                busy,
                false,
                theme,
                cx,
                |this, _, cx| {
                    this.channel_rebind(cx);
                    this.channel_settings.error = None;
                    cx.notify();
                },
            ));
            card = card
                .child(tr!(
                    "deerflow.channels.binding",
                    status = if item["bound"] == true {
                        crate::i18n::label("deerflow.channels.linked")
                    } else {
                        crate::i18n::label("deerflow.channels.unlinked")
                    }
                ))
                .child(tr!(
                    "deerflow.channels.connection",
                    state = if feishu {
                        feishu_connection_label(&item)
                    } else {
                        phase_label(item["phase"].as_str().unwrap_or(""))
                    }
                ));
            if feishu {
                if authenticated {
                    card = card.child(crate::i18n::label("deerflow.channels.verified"));
                }
                if let Some(minute) = channel_success_minute(&item) {
                    card = card.child(tr!(
                        "deerflow.channels.last_success",
                        time = format_message_time((minute * 60) as u64)
                    ));
                }
                if let Some(count) = item["unknown"].as_u64().filter(|&n| n > 0) {
                    card = card.child(tr!("deerflow.channels.review_count", count = count));
                }
            }
            if let Some(account) = item["account"].as_str().filter(|s| !s.is_empty()) {
                card = card.child(tr!("deerflow.channels.account", account = account));
            }
            if item["legacy_policy"] == true {
                card = card.child(crate::i18n::label("deerflow.channels.legacy_policy"));
            }
            card = card.child(tr!(
                "deerflow.channels.permissions",
                policy = item["permissions"]
                    .as_str()
                    .unwrap_or(crate::i18n::label("deerflow.channels.global"))
            ));
            let policy_busy = busy || item["bound"] != true || self.channel_has_draft(cx);
            if item["bound"] != true {
                card = card.child(crate::i18n::label("deerflow.channels.link_first"));
            } else if self.channel_has_draft(cx) {
                card = card.child(crate::i18n::label("deerflow.channels.save_first"));
            }
            for (mode, label) in [
                ("global", crate::i18n::label("deerflow.channels.revoke")),
                (
                    "read_only",
                    crate::i18n::label("deerflow.channels.read_only"),
                ),
                ("allow_always", "Full Access"),
            ] {
                card = card.child(df_button(
                    SharedString::from(format!("channel-permission-{mode}")),label,policy_busy,item["approval"]==mode,theme,cx,
                    move |this,_,cx| {
                        if mode=="allow_always" {this.channel_settings.confirm_full_access=true;cx.notify();}
                        else {let current=this.channel_settings.current();this.channel_request(json!({"operation":"channel.permissions","id":this.channel_settings.selected,"revision":current["revision"],"approval":mode}),cx);}
                    },
                ));
            }
            if s.confirm_full_access {
                card = card.child(crate::i18n::label("deerflow.channels.full_warning"));
                card=card.child(df_button("channel-confirm-full",crate::i18n::label("deerflow.channels.authorize"),policy_busy,false,theme,cx,|this,_,cx| {
                    let current=this.channel_settings.current();this.channel_request(json!({"operation":"channel.permissions","id":this.channel_settings.selected,"revision":current["revision"],"approval":"allow_always"}),cx);
                })).child(df_button("channel-cancel-full",crate::i18n::label("common.cancel"),busy,false,theme,cx,|this,_,cx|{this.channel_settings.confirm_full_access=false;cx.notify();}));
            }
            if let Some(error) = item["error"].as_str().filter(|s| !s.is_empty()) {
                card = card.child(error.to_owned());
            }
            let login_label = if feishu && authenticated {
                crate::i18n::label("deerflow.channels.verify_again")
            } else if feishu {
                crate::i18n::label("deerflow.channels.verify_connect")
            } else if item["descriptor"]["login"]
                .as_array()
                .is_some_and(|a| a.iter().any(|v| v == "qr"))
            {
                crate::i18n::label("deerflow.channels.scan")
            } else {
                crate::i18n::label("deerflow.channels.login")
            };
            card = card.child(
                div()
                    .flex()
                    .gap(px(8.0))
                    .child(df_button(
                        "channel-login",
                        login_label,
                        busy || !enabled,
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.channel_login(cx),
                    ))
                    .when(feishu && authenticated && item["bound"] != true, |row| row.child(df_button(
                        "channel-pair-refresh", crate::i18n::label("deerflow.channels.new_code"), busy || !enabled, false, theme, cx,
                        |this, _, cx| this.channel_request(json!({"operation":"channel.pair.refresh","id":this.channel_settings.selected}), cx),
                    )))
                    .child(df_button(
                        "channel-logout",
                        crate::i18n::label("deerflow.channels.logout"),
                        busy || item["authenticated"] != true,
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            this.channel_settings.confirm_logout = true;
                            cx.notify()
                        },
                    )),
            );
            if !enabled {
                card = card.child(crate::i18n::label("deerflow.channels.enable_first"));
            }
            if s.confirm_logout {
                card = card.child(crate::i18n::label("deerflow.channels.logout_warning"))
                    .child(df_button("channel-logout-confirm", crate::i18n::label("deerflow.channels.confirm_logout"), busy, false, theme, cx, |this, _, cx| {
                        this.channel_request(json!({"operation": "channel.logout", "id": this.channel_settings.selected}), cx);
                    }));
            }
            if !s.login.is_null() {
                card = card.child(phase_label(s.login["state"].as_str().unwrap_or("")));
                if let Some(image) = &s.qr {
                    card = card.child(gpui::img(image.clone()).w(px(256.0)).h(px(256.0)));
                }
                if s.login["state"] == "verification_required" {
                    card = card
                        .child(crate::i18n::label("deerflow.channels.enter_code"))
                        .child(
                            TextField::new("channel-verification-code", s.verify.clone())
                                .w_full()
                                .flex_none(),
                        )
                        .child(df_button(
                            "channel-verify",
                            crate::i18n::label("deerflow.channels.submit_code"),
                            busy,
                            false,
                            theme,
                            cx,
                            |this, _, cx| {
                                this.channel_request(json!({
                                "operation": "channel.login.poll",
                                "id": this.channel_settings.selected,
                                "login_id": this.channel_settings.login["id"],
                                "verify_code": this.channel_settings.verify.read(cx).content()
                            }), cx);
                            },
                        ));
                }
                if let Some(code) = s.login["pairing_code"].as_str().filter(|s| !s.is_empty()) {
                    if feishu {
                        if let Some((command, seconds)) =
                            feishu_pairing_command(&s.login, s.pairing_expires, Instant::now())
                        {
                            card = card.child(
                                div()
                                    .flex()
                                    .flex_wrap()
                                    .items_center()
                                    .gap(px(8.0))
                                    .child(tr!(
                                        "deerflow.channels.pair_feishu",
                                        command = command,
                                        seconds = seconds
                                    ))
                                    .child(df_button(
                                        "channel-copy-pairing-command",
                                        crate::i18n::label("deerflow.channels.copy_pair"),
                                        busy,
                                        false,
                                        theme,
                                        cx,
                                        move |this, _, cx| {
                                            let state = &this.channel_settings;
                                            if feishu_pairing_command(
                                                &state.login,
                                                state.pairing_expires,
                                                Instant::now(),
                                            )
                                            .is_some_and(|(current, _)| current == command)
                                            {
                                                cx.write_to_clipboard(ClipboardItem::new_string(
                                                    command.clone(),
                                                ));
                                                this.show_success_toast(crate::i18n::label(
                                                    "deerflow.channels.copied",
                                                ));
                                            }
                                            cx.notify();
                                        },
                                    )),
                            );
                        } else {
                            card = card.child(crate::i18n::label("deerflow.channels.expired"));
                        }
                    } else {
                        card = card.child(tr!("deerflow.channels.pair", code = code));
                    }
                }
                if s.login["id"].as_str().is_some_and(|id| !id.is_empty())
                    || (!feishu && s.login["state"] == "binding_required")
                {
                    card = card.child(df_button("channel-login-cancel", crate::i18n::label("deerflow.channels.cancel_login"), busy, false, theme, cx, |this, _, cx| {
                        this.channel_request(json!({"operation": "channel.login.cancel", "id": this.channel_settings.selected}), cx);
                    }));
                }
            }
            body = body.child(card);
            body = body.child(self.render_channel_conversations(busy, &item, theme, cx));
        }
        if let Some(error) = s.error.as_ref().or(s.poll_error.as_ref()) {
            let label = if s.error.is_some() {
                crate::i18n::label("deerflow.channels.failed")
            } else {
                crate::i18n::label("deerflow.channels.update_failed")
            };
            body = body.child(format!("{label} · {error}"));
            body = body.child(df_button(
                "channel-host-settings",
                crate::i18n::label("deerflow.channels.service"),
                busy,
                false,
                theme,
                cx,
                |this, _, cx| this.open_settings_page(SettingsPage::DeerFlow, cx),
            ));
        }
        if let Some(notice) = &s.notice {
            body = body.child(notice.clone());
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
        for key in ["approval", "full_access_authorized"] {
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
