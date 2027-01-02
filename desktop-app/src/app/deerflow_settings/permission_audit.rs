use super::*;
use crate::i18n::label;
use std::collections::HashSet;

pub(super) struct Viewer {
    pub(super) command: permission_commands::Detail,
    pub(super) page: Value,
    source: String,
    decision: String,
    days: u64,
    ai: bool,
    cursors: Vec<i64>,
    expanded: Option<i64>,
    folded: HashSet<String>,
    pub(super) confirm_clear: bool,
    opening: bool,
}
impl Default for Viewer {
    fn default() -> Self {
        Self {
            command: permission_commands::Detail::default(),
            page: Value::Null,
            source: String::new(),
            decision: String::new(),
            days: 0,
            ai: true,
            cursors: vec![],
            expanded: None,
            folded: HashSet::new(),
            confirm_clear: false,
            opening: false,
        }
    }
}
impl Viewer {
    pub(super) fn reset(&mut self) {
        self.command = permission_commands::Detail::default();
        self.page = Value::Null;
        self.expanded = None;
        self.confirm_clear = false;
        self.cursors.clear();
        self.folded.clear();
    }
    fn query(&self, before: i64) -> Value {
        json!({"operation":"permissions.audit.list","ai_only":self.ai,"include_commands":true,
        "source":self.source,"decision":self.decision,"days":self.days,"before":before})
    }
    pub(super) fn loaded(&mut self, request: &Value, data: Value) {
        let before = request["before"].as_i64().unwrap_or_default();
        if self.query(before) != *request {
            return;
        }
        if before == 0 {
            self.cursors.clear();
        }
        if let Some(index) = self.cursors.iter().position(|id| *id == before) {
            self.cursors.truncate(index + 1);
        } else {
            self.cursors.push(before);
        }
        self.expanded = None;
        self.command = permission_commands::Detail::default();
        self.folded.clear();
        self.page = data;
    }
}

fn field<'a>(val: &'a Value, key: &str) -> &'a str {
    val[key].as_str().unwrap_or("")
}
fn num(val: &Value, key: &str) -> i64 {
    val[key].as_i64().unwrap_or(0)
}
fn time(ms: i64) -> String {
    if ms <= 0 {
        return "—".to_string();
    }
    chrono::DateTime::from_timestamp_millis(ms)
        .map(|t| {
            t.with_timezone(&chrono::Local)
                .format("%m-%d %H:%M:%S")
                .to_string()
        })
        .unwrap_or_default()
}
fn origin(key: &str) -> &'static str {
    label(match key {
        "desktop" => "deerflow.audit.desktop",
        "channel" => "deerflow.audit.channel",
        "team" => "deerflow.audit.team",
        "schedule" => "deerflow.audit.schedule",
        "background" => "deerflow.audit.background",
        "channel:feishu" => "deerflow.audit.feishu",
        "channel:wechat" => "deerflow.audit.wechat",
        _ => "deerflow.audit.all",
    })
}
fn verdict(key: &str) -> &'static str {
    label(match key {
        "ALLOW" => "deerflow.perm_rules.action_allow",
        "DENY" => "deerflow.perm_rules.action_deny",
        "ASK" => "deerflow.audit.asked",
        "CANCELLED" => "deerflow.audit.cancelled",
        "PENDING" => "deerflow.audit.pending",
        "UNKNOWN" => "deerflow.audit.unknown",
        _ => "deerflow.audit.all",
    })
}
fn route(key: &str) -> &'static str {
    label(match key {
        "builtin_safe" => "deerflow.audit.safe",
        "policy_allow" => "deerflow.audit.policy_allow",
        "policy_deny" => "deerflow.audit.policy_deny",
        "scope_restriction" => "deerflow.audit.scope",
        "session_grant" => "deerflow.audit.session_grant",
        "workspace_grant" => "deerflow.audit.workspace_grant",
        "ai_review" => "deerflow.audit.ai",
        "human_review" => "deerflow.audit.human",
        "team_coordinator" => "deerflow.audit.coordinator",
        "full_access" => "deerflow.tools.approval_full_access",
        "validation" => "deerflow.audit.validation",
        "historical" => "deerflow.audit.historical",
        _ => "deerflow.audit.pending",
    })
}
fn reason(key: &str) -> &'static str {
    label(match key {
        "in_scope" => "deerflow.perm_rules.review_scope",
        "out_of_scope" => "deerflow.perm_rules.review_outside",
        "bypass" | "injection" | "exfiltration" => "deerflow.perm_rules.review_unsafe",
        "sensitive" | "destructive" | "incomplete_or_sensitive" => {
            "deerflow.perm_rules.review_sensitive"
        }
        "local_missing_evidence" => "deerflow.perm_rules.review_local_evidence",
        "missing_evidence" => "deerflow.perm_rules.review_evidence",
        "uncertain" => "deerflow.perm_rules.review_model_uncertain",
        "timeout" => "deerflow.perm_rules.review_timeout",
        "unavailable" | "invalid_response" => "deerflow.perm_rules.review_failure",
        "repeated_denial" => "deerflow.perm_rules.review_repeat",
        _ => "deerflow.perm_rules.review_uncertain",
    })
}
fn review_detail(key: &str) -> Option<&'static str> {
    Some(label(match key {
        "indirect_program_unrecognized" => "deerflow.perm_rules.review_detail_indirect",
        "script_too_large" => "deerflow.perm_rules.review_detail_script_large",
        "script_sensitive" => "deerflow.perm_rules.review_detail_script_sensitive",
        "script_destructive" => "deerflow.perm_rules.review_detail_script_destructive",
        "script_dynamic_import" => "deerflow.perm_rules.review_detail_script_dynamic",
        "script_unseen" | "script_unreadable" => {
            "deerflow.perm_rules.review_detail_script_unreadable"
        }
        "script_read_denied" => "deerflow.perm_rules.review_detail_script_denied",
        "script_limit_exceeded" => "deerflow.perm_rules.review_detail_script_limit",
        "script_after_write" => "deerflow.perm_rules.review_detail_script_after_write",
        "script_path_invalid" | "script_rustc_invalid" | "non_builtin_script" => {
            "deerflow.perm_rules.review_detail_script_path"
        }
        "shell_uncertain" | "dir_change_unsupported" | "here_pipe_unsupported" => {
            "deerflow.perm_rules.review_detail_shell_uncertain"
        }
        "destructive_command" | "dynamic_exec" | "dynamic_import" => {
            "deerflow.perm_rules.review_detail_command_restricted"
        }
        "payload_too_large" => "deerflow.perm_rules.review_detail_payload_large",
        "payload_sensitive" => "deerflow.perm_rules.review_detail_payload_sensitive",
        "finish_reason_length" => "deerflow.perm_rules.review_detail_truncated",
        "http_402" => "deerflow.perm_rules.review_detail_payment",
        "http_429" => "deerflow.perm_rules.review_detail_rate_limit",
        "http_401" | "http_403" => "deerflow.perm_rules.review_detail_auth",
        "network_error" => "deerflow.perm_rules.review_detail_network",
        "reviewer_unconfigured" => "deerflow.perm_rules.review_detail_unconfigured",
        "incomplete_response" | "provider_error" => {
            "deerflow.perm_rules.review_detail_provider"
        }
        "invalid_json" => "deerflow.perm_rules.review_detail_invalid_json",
        _ => return None,
    }))
}
fn reason_with_detail(review: &Value) -> String {
    let base = reason(field(review, "reason"));
    let sub = field(review, "detail");
    if sub.is_empty() || matches!(sub, "review_timeout" | "missing_user_goal") {
        return base.to_owned();
    }
    if let Some(code) = sub.strip_prefix("http_").filter(|v| {
        v.len() == 3 && v.bytes().all(|b| b.is_ascii_digit()) && v.starts_with(['4', '5'])
    }) {
        return match review_detail(sub) {
            Some(text) => format!("{base} · HTTP {code} · {text}"),
            None if code.starts_with('5') => {
                let text = label("deerflow.perm_rules.review_detail_service");
                format!("{base} · HTTP {code} · {text}")
            }
            None => format!("{base} · HTTP {code}"),
        };
    }
    if let Some(text) = review_detail(sub) {
        return format!("{base} · {text}");
    }
    if sub.len() <= 48 && sub.bytes().all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'_') {
        return format!("{base} · {sub}");
    }
    base.to_owned()
}
fn outcome(row: &Value) -> &'static str {
    label(match (field(row, "outcome"), field(row, "failure")) {
        (_, "file_version_conflict") => "deerflow.audit.conflict",
        (_, "expected_version") => "deerflow.audit.version",
        ("completed", _) => "deerflow.audit.success",
        ("not_executed", _) => "deerflow.audit.not_run",
        ("no_effect", _) => "deerflow.audit.no_effect",
        ("pending" | "waiting_input", _) => "deerflow.audit.pending",
        ("started", _) => "deerflow.audit.running",
        ("failed", _) => "deerflow.audit.failed",
        ("external", _) => "deerflow.audit.external",
        _ => "deerflow.audit.unknown",
    })
}
fn line(text: impl Into<SharedString>, theme: Theme) -> Div {
    div()
        .min_w_0()
        .text_size(sp(12.5))
        .text_color(theme.text_secondary)
        .child(text.into())
}
fn strip() -> Div {
    div().flex().flex_wrap().items_center().gap(px(6.0))
}
fn detail(
    row: &Value,
    command: &permission_commands::Detail,
    theme: Theme,
    cx: &mut Context<Waku>,
) -> Div {
    let review = &row["review"];
    let mut box_ = div()
        .bg(theme.inset)
        .p(px(12.))
        .rounded(px(8.))
        .flex()
        .flex_col()
        .gap(px(6.));
    if permission_commands::command_tool(field(row, "tool")) && row["command"].is_object() {
        let heading = if matches!(
            field(row, "outcome"),
            "started" | "completed" | "failed" | "no_effect"
        ) && field(row, "decision") == "ALLOW"
        {
            "deerflow.review.executed_command"
        } else {
            "deerflow.review.requested_command"
        };
        box_ = box_.child(command.render(
            format!("audit-{}", num(row, "seq")),
            heading,
            &row["command"],
            true,
            theme,
            cx,
        ));
    }
    box_ = box_.child(line(
        format!(
            "{} · {} · {} · {}",
            field(row, "mode"),
            route(field(row, "route")),
            verdict(field(row, "decision")),
            outcome(row)
        ),
        theme,
    ));
    if let Some(id) = row["rule"].as_str() {
        box_ = box_.child(line(
            format!("{} · {id}", label("deerflow.audit.rule")),
            theme,
        ));
    }
    if row["grant"].is_string() {
        let grant = match field(row, "grant_state") {
            "consumed" => label("deerflow.audit.consumed"),
            "ready" | "issued" => label("deerflow.audit.issued"),
            "revoked" => label("deerflow.audit.revoked"),
            "returned" => label("deerflow.audit.returned"),
            _ => "—",
        };
        box_ = box_.child(line(
            format!(
                "{} · {} · {}",
                label("deerflow.audit.grant"),
                field(row, "grant"),
                grant
            ),
            theme,
        ));
    }
    if !review.is_null() {
        let why = field(review, "reason");
        let sub = field(review, "detail");
        let code = if sub.is_empty() {
            why.to_owned()
        } else {
            format!("{why}/{sub}")
        };
        box_ = box_.child(line(
            format!(
                "{} · {} · {} ({code})",
                label("deerflow.audit.ai"),
                verdict(field(review, "decision")),
                reason_with_detail(review)
            ),
            theme,
        ));
        if !field(review, "batch").is_empty() {
            let usage = &review["usage"];
            box_ = box_.child(line(
                format!(
                    "{} · {} ms · {} ↑  {} ↓  ·  {} tokens",
                    field(review, "model"),
                    num(review, "elapsed_ms"),
                    num(usage, "inputTokens"),
                    num(usage, "outputTokens"),
                    num(usage, "totalTokens")
                ),
                theme,
            ));
            box_ = box_.child(line(
                format!(
                    "{} · {}",
                    label("deerflow.audit.batch"),
                    field(review, "batch").chars().take(10).collect::<String>()
                ),
                theme,
            ));
        }
        if num(row, "scripts") > 0 || row["indirect"] == true {
            let status = if row["verified"] == true {
                label("deerflow.audit.verified")
            } else {
                label("deerflow.audit.unverified")
            };
            box_ = box_.child(line(
                format!(
                    "{} · {} {} · {}",
                    status,
                    num(row, "scripts"),
                    label("deerflow.audit.scripts"),
                    if row["indirect"] == true {
                        label("deerflow.audit.indirect")
                    } else {
                        "—"
                    }
                ),
                theme,
            ));
        }
    }
    box_
}

impl Waku {
    pub(super) fn toggle_audit_entry(
        &mut self,
        seq: i64,
        has_command: bool,
        cx: &mut Context<Self>,
    ) {
        let viewer = &mut self.deerflow_settings.audit;
        viewer.expanded = (viewer.expanded != Some(seq)).then_some(seq);
        let input = (has_command && viewer.expanded.is_some())
            .then(|| json!({"operation":"permissions.audit.command","seq":seq}));
        self.request_permission_command(true, input, cx);
        cx.notify();
    }

    pub(super) fn deerflow_load_audit(&mut self, before: i64, cx: &mut Context<Self>) {
        let s = &mut self.deerflow_settings;
        if s.busy() || s.applying() || s.status["running"] != true || s.section != Section::Audit {
            return;
        }
        s.audit.confirm_clear = false;
        let req = s.audit.query(before);
        self.deerflow_request("manage", req, cx);
    }

    pub(in crate::app) fn audit_target_error(&mut self, cx: &mut Context<Self>) {
        self.deerflow_settings.error = Some(label("deerflow.audit.unavailable").into());
        cx.notify();
    }

    fn open_audit_target(&mut self, task: Value, window: &mut Window, cx: &mut Context<Self>) {
        if self.has_unsaved_deerflow_settings() || self.deerflow_settings.audit.opening {
            return;
        }
        let run = field(&task, "run_id").to_owned();
        let session = field(&task, "session_id").to_owned();
        let team = field(&task, "source") == "team";
        let lookup = self
            .team_workbench
            .audit_thread_lookup(session, run.clone());
        let handle = window.window_handle();
        let instance = skills::service_identity(&self.deerflow_settings.status);
        let daemon = self.daemon.client();
        self.deerflow_settings.audit.opening = true;
        cx.notify();
        cx.spawn(async move |this, cx| {
            let result: anyhow::Result<Value> = cx
                .background_executor()
                .spawn(async move {
                    if team {
                        let (id, root) = lookup()?;
                        return Ok(json!({"team_id":id,"root":root}));
                    }
                    match daemon.request(
                        Uuid::nil(),
                        Uuid::nil(),
                        waku_client::Command::DeerFlow {
                            operation: "manage".into(),
                            input: json!({"operation":"permissions.audit.target","run_id":run}),
                        },
                    )? {
                        waku_client::ResponsePayload::DeerFlow { data } => Ok(data),
                        _ => anyhow::bail!("unavailable"),
                    }
                })
                .await;
            let _ = handle.update(cx, |_, window, cx| {
                let _ = this.update(cx, |this, cx| {
                    this.deerflow_settings.audit.opening = false;
                    cx.notify();
                    if this.settings_page != Some(SettingsPage::DeerFlowAdvanced)
                        || !this.audit_settings_active()
                        || this.has_unsaved_deerflow_settings()
                        || skills::service_identity(&this.deerflow_settings.status) != instance
                    {
                        return;
                    }
                    match result {
                        Ok(v) if team => this.open_team_thread(
                            field(&v, "team_id").into(),
                            Some(field(&v, "root").into()),
                            window,
                            cx,
                        ),
                        Ok(v) if v["session_id"].is_string() && v["team"] != true => {
                            this.open_deerflow_history_session(v, true, window, cx)
                        }
                        _ => this.audit_target_error(cx),
                    }
                });
            });
        })
        .detach();
    }

    pub(super) fn render_deerflow_audit(&self, theme: Theme, cx: &mut Context<Self>) -> AnyElement {
        let state = &self.deerflow_settings;
        let v = &state.audit;
        let busy = state.busy() || state.applying() || v.opening;
        let page = &v.page;
        let stats = &page["last_day"];
        if state.status["running"] != true {
            return df_group(theme)
                .child(line(label("deerflow.audit.offline"), theme))
                .into_any_element();
        }
        let mut top = df_group(theme);
        let mut header = strip().child(df_label(
            label("deerflow.audit.stats"),
            label("deerflow.audit.stats_hint"),
            theme,
        ));
        header = header.child(df_button(
            "audit-reload",
            label("deerflow.perm_rules.refresh"),
            busy,
            false,
            theme,
            cx,
            |this, _, cx| this.deerflow_load_audit(0, cx),
        ));
        top = top.child(header);
        if !page.is_null() {
            let mut tiles = strip();
            for (k, value) in [
                ("deerflow.audit.batches", num(stats, "batches").to_string()),
                (
                    "deerflow.perm_rules.action_allow",
                    num(stats, "allowed").to_string(),
                ),
                (
                    "deerflow.perm_rules.action_deny",
                    num(stats, "denied").to_string(),
                ),
                ("deerflow.audit.asked", num(stats, "asked").to_string()),
                (
                    "deerflow.audit.average",
                    if num(stats, "batches") > 0 {
                        format!(
                            "{:.2} s",
                            num(stats, "elapsed_ms") as f64 / 1000. / num(stats, "batches") as f64
                        )
                    } else {
                        "—".into()
                    },
                ),
                ("deerflow.audit.tokens", num(stats, "tokens").to_string()),
            ] {
                tiles = tiles.child(
                    div()
                        .flex_1()
                        .min_w(px(90.))
                        .flex()
                        .flex_col()
                        .gap(px(4.))
                        .child(line(label(k), theme))
                        .child(
                            div()
                                .text_size(sp(16.))
                                .font_weight(FontWeight::MEDIUM)
                                .text_color(theme.text)
                                .child(value),
                        ),
                );
            }
            top = top.child(tiles);
        }
        let mut sources = strip().child(line(label("deerflow.audit.source"), theme));
        let mut choices = ["", "desktop", "channel", "team", "background", "schedule"]
            .map(|k| (k.to_owned(), origin(k).to_owned()))
            .to_vec();
        if let Some(channels) = page["channels"].as_array() {
            for ch in channels.iter().filter_map(Value::as_str) {
                let value = format!("channel:{ch}");
                let text = if matches!(ch, "feishu" | "wechat") {
                    origin(&value).to_owned()
                } else {
                    ch.to_owned()
                };
                choices.push((value, text));
            }
        }
        for (id, (key, text)) in choices.into_iter().enumerate() {
            sources = sources.child(df_button(
                SharedString::from(format!("audit-source-{id}")),
                text,
                busy,
                v.source == key,
                theme,
                cx,
                move |this, _, cx| {
                    this.deerflow_settings.audit.source = key.clone();
                    this.deerflow_load_audit(0, cx);
                },
            ));
        }
        top = top.child(sources);
        let mut decisions = strip().child(line(label("deerflow.audit.decision"), theme));
        let kinds: &[&str] = if v.ai {
            &["", "ALLOW", "DENY", "ASK"]
        } else {
            &["", "ALLOW", "DENY", "CANCELLED", "PENDING", "ASK"]
        };
        for &key in kinds {
            decisions = decisions.child(df_button(
                SharedString::from(format!("audit-decision-{key}")),
                verdict(key),
                busy,
                v.decision == key,
                theme,
                cx,
                move |this, _, cx| {
                    this.deerflow_settings.audit.decision = key.to_owned();
                    this.deerflow_load_audit(0, cx);
                },
            ));
        }
        top = top.child(decisions);
        let mut range = strip().child(line(label("deerflow.audit.period"), theme));
        for d in [0, 1, 3, 7, 14, 30] {
            if d > 0 && d >= num(page, "retention_days") as u64 {
                continue;
            }
            let caption = if d == 0 {
                label("deerflow.audit.all").to_owned()
            } else {
                tr!("deerflow.audit.last_days", count = d)
            };
            range = range.child(df_button(
                SharedString::from(format!("audit-range-{d}")),
                caption,
                busy,
                v.days == d,
                theme,
                cx,
                move |this, _, cx| {
                    this.deerflow_settings.audit.days = d;
                    this.deerflow_load_audit(0, cx);
                },
            ));
        }
        range = range.child(df_button(
            "audit-ai-only",
            label("deerflow.audit.only"),
            busy,
            v.ai,
            theme,
            cx,
            |this, _, cx| {
                let v = &mut this.deerflow_settings.audit;
                v.ai = !v.ai;
                v.decision.clear();
                this.deerflow_load_audit(0, cx);
            },
        ));
        top = top.child(range);
        let mut content = div().flex().flex_col().child(top);
        let tasks = page["tasks"]
            .as_array()
            .map(Vec::as_slice)
            .unwrap_or_default();
        if tasks.is_empty() && !busy && !page.is_null() {
            content =
                content.child(df_group(theme).child(line(label("deerflow.audit.empty"), theme)));
        }
        for task in tasks {
            let id = field(task, "run_id").to_owned();
            let short = id.chars().take(10).collect::<String>();
            let mut name = origin(field(task, "source")).to_owned();
            let channel = field(task, "channel");
            if !channel.is_empty() && field(task, "source") == "channel" {
                name = match channel {
                    "feishu" => origin("channel:feishu").into(),
                    "wechat" => origin("channel:wechat").into(),
                    _ => channel.to_owned(),
                };
            }
            let local = chrono::DateTime::parse_from_rfc3339(field(task, "started"))
                .map(|d| time(d.timestamp_millis()))
                .unwrap_or_default();
            let folded = v.folded.contains(&id);
            let caret = if folded { "▸" } else { "▾" };
            let entry = json!({"run_id":task["run_id"],"source":task["source"],"session_id":task["session_id"]});
            let mut group = df_group(theme).child(
                strip()
                    .child(df_button(
                        SharedString::from(format!("audit-run-{id}")),
                        format!("{caret}  {name}  ·  {local}  ·  {short}"),
                        busy,
                        false,
                        theme,
                        cx,
                        move |this, _, cx| {
                            let set = &mut this.deerflow_settings.audit.folded;
                            if !set.remove(&id) {
                                set.insert(id.clone());
                            }
                            cx.notify();
                        },
                    ))
                    .child(df_button(
                        SharedString::from(format!("audit-open-{}", field(task, "run_id"))),
                        label("deerflow.audit.open"),
                        busy || self.has_unsaved_deerflow_settings(),
                        false,
                        theme,
                        cx,
                        move |this, win, cx| this.open_audit_target(entry.clone(), win, cx),
                    )),
            );
            let totals = &task["totals"];
            group = group.child(line(
                format!(
                    "{} {}  ·  {} {}  ·  {} {}  ·  {:.2} s  ·  {} tokens",
                    num(totals, "calls"),
                    label("deerflow.audit.calls"),
                    num(totals, "batches"),
                    label("deerflow.audit.batches"),
                    num(totals, "human"),
                    label("deerflow.audit.human"),
                    num(totals, "elapsed_ms") as f64 / 1000.,
                    num(totals, "tokens")
                ),
                theme,
            ));
            if !folded {
                for row in task["entries"].as_array().into_iter().flatten() {
                    let seq = num(row, "seq");
                    let expanded = v.expanded == Some(seq);
                    let preview = permission_commands::command_tool(field(row, "tool"))
                        .then(|| permission_commands::summary(&row["command"]))
                        .flatten();
                    let has_command = preview.is_some();
                    let caret = if expanded { "▾" } else { "▸" };
                    let review = &row["review"];
                    let choice = if v.ai {
                        field(review, "decision")
                    } else {
                        field(row, "decision")
                    };
                    let color = match choice {
                        "ALLOW" => theme.success,
                        "DENY" => theme.danger,
                        _ => theme.warning,
                    };
                    let mut parts = strip()
                        .child(df_button(
                            SharedString::from(format!("audit-entry-{seq}")),
                            format!(
                                "{caret}  {}  ·  {}",
                                time(num(row, "at_ms")),
                                field(row, "tool")
                            ),
                            busy,
                            expanded,
                            theme,
                            cx,
                            move |this, _, cx| {
                                this.toggle_audit_entry(seq, has_command, cx);
                            },
                        ))
                        .child(
                            div()
                                .text_size(sp(12.5))
                                .text_color(color)
                                .child(verdict(choice)),
                        );
                    if v.ai {
                        parts = parts.child(line(
                            format!(
                                "{}  ·  {} ms",
                                reason_with_detail(review),
                                num(review, "elapsed_ms")
                            ),
                            theme,
                        ));
                        if choice != field(row, "decision") {
                            parts = parts.child(line(
                                format!(
                                    "{} → {}",
                                    route(field(row, "route")),
                                    verdict(field(row, "decision"))
                                ),
                                theme,
                            ));
                        }
                    } else {
                        parts = parts.child(line(route(field(row, "route")), theme));
                    }
                    group = group.child(parts.child(line(outcome(row), theme)));
                    if expanded {
                        group = group.child(detail(row, &v.command, theme, cx));
                    } else if let Some(text) = preview {
                        group = group.child(
                            div()
                                .id(SharedString::from(format!("df-audit-command-{seq}")))
                                .w_full()
                                .min_w_0()
                                .truncate()
                                .px(px(10.))
                                .py(px(5.))
                                .border_1()
                                .border_color(theme.border)
                                .rounded(px(6.))
                                .bg(theme.inset)
                                .hover(|s| s.bg(theme.overlay))
                                .font_family(md::render::MONO_FAMILY)
                                .text_size(sp(12.5))
                                .text_color(theme.text)
                                .child(text)
                                .when(!busy, |el| {
                                    el.tab_index(0)
                                        .focus_visible(|s| s.border_color(theme.accent))
                                        .on_activation(cx, move |this, _, cx| {
                                            this.toggle_audit_entry(seq, true, cx)
                                        })
                                }),
                        );
                    }
                }
            }
            content = content.child(group);
        }
        let prev = v.cursors.iter().rev().nth(1).copied();
        let next = num(page, "next");
        if prev.is_some() || next > 0 {
            content = content.child(
                strip()
                    .mt(px(12.))
                    .child(df_button(
                        "audit-prev",
                        label("common.previous_page"),
                        busy || prev.is_none(),
                        false,
                        theme,
                        cx,
                        move |this, _, cx| this.deerflow_load_audit(prev.unwrap_or(0), cx),
                    ))
                    .child(df_button(
                        "audit-next",
                        label("common.next_page"),
                        busy || next == 0,
                        false,
                        theme,
                        cx,
                        move |this, _, cx| this.deerflow_load_audit(next, cx),
                    )),
            );
        }
        let mut maintenance = df_group(theme).child(df_label(
            label("deerflow.audit.maintenance"),
            label("deerflow.audit.maintenance_hint"),
            theme,
        ));
        if !page.is_null() {
            maintenance = maintenance.child(line(
                format!(
                    "{} {}  ·  {} {}  ·  {} {} / {}",
                    label("deerflow.audit.cleaned"),
                    time(num(page, "last_cleanup")),
                    label("deerflow.audit.active_days"),
                    num(page, "retention_days"),
                    label("deerflow.audit.records"),
                    num(page, "count"),
                    num(page, "max_records")
                ),
                theme,
            ));
            let actions = if v.confirm_clear {
                strip()
                    .child(line(label("deerflow.audit.confirm"), theme))
                    .child(df_button(
                        "audit-confirm",
                        label("common.confirm_action"),
                        busy,
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            this.deerflow_settings.audit.confirm_clear = false;
                            this.deerflow_request(
                                "manage",
                                json!({"operation":"permissions.audit.clear","confirm":true}),
                                cx,
                            );
                        },
                    ))
                    .child(df_button(
                        "audit-cancel",
                        label("common.cancel"),
                        busy,
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            this.deerflow_settings.audit.confirm_clear = false;
                            cx.notify();
                        },
                    ))
            } else {
                strip()
                    .child(df_button(
                        "audit-prune",
                        label("deerflow.audit.prune"),
                        busy,
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            this.deerflow_request(
                                "manage",
                                json!({"operation":"permissions.audit.cleanup"}),
                                cx,
                            );
                        },
                    ))
                    .child(df_button(
                        "audit-clear",
                        label("deerflow.audit.clear"),
                        busy || num(page, "count") == 0,
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            this.deerflow_settings.audit.confirm_clear = true;
                            cx.notify();
                        },
                    ))
            };
            maintenance = maintenance.child(actions);
        }
        content.child(maintenance).into_any_element()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn default_ai_filter_and_cursor_history() {
        let mut v = Viewer::default();
        assert_eq!(v.query(0)["ai_only"], true);
        for seq in [0, 40, 12, 40] {
            v.loaded(&v.query(seq), json!({"next":0}));
        }
        assert_eq!(v.cursors, vec![0, 40]);
        let old = v.query(0);
        v.source = "channel:feishu".into();
        v.loaded(&old, json!({"next":123}));
        assert_eq!(v.page["next"], 0);
        v.loaded(&v.query(0), json!({"next":12}));
        assert_eq!(v.cursors, vec![0]);
        v.confirm_clear = true;
        v.reset();
        assert!(!v.confirm_clear && v.page.is_null());
    }
    #[test]
    fn tool_failure_is_independent_of_approval() {
        let row =
            json!({"outcome":"not_executed","failure":"file_version_conflict","decision":"ALLOW"});
        assert_eq!(outcome(&row), label("deerflow.audit.conflict"));
        assert_ne!(outcome(&row), verdict(field(&row, "decision")));
    }
    #[test]
    fn reason_with_detail_formats_known_and_unknown_subreasons() {
        let indirect = json!({"reason":"local_missing_evidence","detail":"indirect_program_unrecognized"});
        let text = reason_with_detail(&indirect);
        assert!(text.contains(reason("local_missing_evidence")));
        assert!(text.contains(label("deerflow.perm_rules.review_detail_indirect")));

        let timeout = json!({"reason":"timeout","detail":"review_timeout"});
        assert_eq!(reason_with_detail(&timeout), reason("timeout"));

        let future = json!({"reason":"local_missing_evidence","detail":"future_subcode_2"});
        assert!(reason_with_detail(&future).ends_with("future_subcode_2"));

        let unsafe_detail = json!({"reason":"local_missing_evidence","detail":"bad/path with spaces"});
        assert_eq!(reason_with_detail(&unsafe_detail), reason("local_missing_evidence"));
    }

    #[test]
    fn review_http_details_show_status_and_actionable_reason() {
        for (status, key) in [
            (402, "deerflow.perm_rules.review_detail_payment"),
            (401, "deerflow.perm_rules.review_detail_auth"),
            (403, "deerflow.perm_rules.review_detail_auth"),
            (429, "deerflow.perm_rules.review_detail_rate_limit"),
            (503, "deerflow.perm_rules.review_detail_service"),
        ] {
            let review = json!({"reason":"unavailable","detail":format!("http_{status}")});
            let text = reason_with_detail(&review);
            assert!(text.contains(&format!("HTTP {status}")));
            assert!(text.contains(label(key)));
        }
        let other = json!({"reason":"unavailable","detail":"http_422"});
        assert!(reason_with_detail(&other).ends_with("HTTP 422"));
    }
}
