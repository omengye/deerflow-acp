//! The schedules workspace renders bounded, cached projections; all host I/O is background work.
use super::deerflow_settings::df_button;
use super::*;
use serde::Deserialize;
use serde_json::{Value, json};
use sha2::{Digest, Sha256};

mod view;

const PAGE_SIZE: usize = 10;
// Safety-net fallback refresh interval; live schedule state, progress, and log
// events arrive immediately over the daemon WATCH event stream.
const REFRESH_SECONDS: u64 = 30;
const MAX_LOG_EVENTS: usize = 500;

#[allow(dead_code)]
#[derive(Clone, Debug, Deserialize)]
pub(super) struct DesktopScheduleDelivery {
    pub(super) id: String,
    #[serde(default)]
    pub(super) schedule_id: String,
    #[serde(default)]
    pub(super) schedule_name: String,
    #[serde(default)]
    pub(super) workspace: String,
    #[serde(default)]
    pub(super) source_session_id: String,
    #[serde(default)]
    pub(super) target_route: String,
    #[serde(default)]
    pub(super) run_session_id: String,
    #[serde(default)]
    pub(super) status: String,
    #[serde(default)]
    pub(super) trigger: String,
    #[serde(default)]
    pub(super) due: String,
    #[serde(default)]
    pub(super) text: String,
    #[serde(default)]
    pub(super) created_ms: i64,
}

#[derive(Default)]
pub(super) struct ScheduleNotificationInbox {
    poll_in_flight: bool,
    poll_pending_recheck: bool,
    ack_in_flight: bool,
    pending: Vec<DesktopScheduleDelivery>,
    alerted_occurrences: HashSet<String>,
    pending_acks: Vec<(String, bool)>,
    unread_sessions: HashSet<Uuid>,
    unread_fallback: usize,
    server_unread: usize,
    last_poll_error: Option<String>,
}

impl ScheduleNotificationInbox {
    pub(super) fn has_pending(&self) -> bool {
        !self.pending.is_empty()
    }

    pub(super) fn has_unread_session(&self, session_id: Uuid) -> bool {
        self.unread_sessions.contains(&session_id)
    }

    pub(super) fn clear_unread_session(&mut self, session_id: Uuid) {
        self.unread_sessions.remove(&session_id);
    }

    pub(super) fn server_unread_count(&self) -> usize {
        self.server_unread
    }

    pub(super) fn set_server_unread(&mut self, count: usize) {
        self.server_unread = count;
    }

    pub(super) fn unread_badge_count(&self) -> usize {
        self.unread_fallback.max(self.server_unread)
    }

    pub(super) fn clear_unread_fallback(&mut self) {
        self.unread_fallback = 0;
    }

    fn knows_occurrence(&self, id: &str) -> bool {
        self.pending.iter().any(|item| item.id == id)
            || self.pending_acks.iter().any(|(ack_id, _)| ack_id == id)
    }

    fn queue_ack(&mut self, id: String, mark_read: bool) {
        if let Some((_, existing_read)) = self
            .pending_acks
            .iter_mut()
            .find(|(ack_id, _)| ack_id == &id)
        {
            *existing_read |= mark_read;
        } else {
            self.pending_acks.push((id, mark_read));
        }
    }
}

fn schedule_delivery_message_id(occurrence_id: &str) -> Uuid {
    let mut hasher = Sha256::new();
    hasher.update(b"deerflow-schedule-delivery:v1:");
    hasher.update(occurrence_id.as_bytes());
    let digest = hasher.finalize();
    let mut bytes = [0u8; 16];
    bytes.copy_from_slice(&digest[..16]);
    bytes[6] = (bytes[6] & 0x0f) | 0x50;
    bytes[8] = (bytes[8] & 0x3f) | 0x80;
    Uuid::from_bytes(bytes)
}

fn notify_channel_label(channel: &str) -> &str {
    match channel {
        "desktop" => crate::i18n::label("deerflow.schedules.desktop"),
        other => other,
    }
}

fn notify_destination_label(notify: &Value) -> &str {
    if text(notify, "channel") == "desktop" && text(notify, "conversation") == "bot_current" {
        return crate::i18n::label("deerflow.schedules.bot_current");
    }
    notify_channel_label(text(notify, "channel"))
}

fn is_bot_current_notify(notify: &Value) -> bool {
    text(notify, "channel") == "desktop" && text(notify, "conversation") == "bot_current"
}

fn attention_reason_label(reason: &str) -> Option<String> {
    let reason = reason.trim();
    if reason.is_empty() {
        return None;
    }
    if let Some(tools) = reason.strip_prefix("permission_required:") {
        let tools = tools.trim();
        return Some(if tools.is_empty() {
            crate::i18n::label("deerflow.schedules.attention_permission_generic").into()
        } else {
            tr!("deerflow.schedules.attention_permission", tools = tools)
        });
    }
    if reason == "permission_required" {
        return Some(crate::i18n::label("deerflow.schedules.attention_permission_generic").into());
    }
    if reason == "waiting_tasks" {
        return Some(crate::i18n::label("deerflow.schedules.attention_waiting_tasks").into());
    }
    if reason == "unverified_execution" {
        return Some(crate::i18n::label("deerflow.schedules.unverified_execution").into());
    }
    if reason == "previous_run_waiting" {
        return None; // Already shown in the occurrence's status.
    }
    if reason == "cancelled" {
        return Some(crate::i18n::label("deerflow.schedules.attention_cancelled").into());
    }
    if let Some(detail) = reason.strip_prefix("blocked:") {
        return Some(tr!("deerflow.schedules.attention_blocked", reason = detail.trim()));
    }
    if let Some(detail) = reason.strip_prefix("error:") {
        return Some(tr!("deerflow.schedules.attention_error", error = detail.trim()));
    }
    Some(tr!("deerflow.schedules.attention_error", error = reason))
}

fn progress_phase_label(phase: &str, tool: &str) -> String {
    match phase {
        "thinking" => crate::i18n::label("deerflow.schedules.phase_thinking").into(),
        "tool" if !tool.trim().is_empty() => {
            tr!("deerflow.schedules.phase_tool", tool = tool.trim())
        }
        "waiting_tasks" => crate::i18n::label("deerflow.schedules.phase_waiting_tasks").into(),
        "responding" => crate::i18n::label("deerflow.schedules.phase_responding").into(),
        _ => crate::i18n::label("deerflow.schedules.phase_starting").into(),
    }
}

fn inbox_triage_bucket(occ: &Value) -> &'static str {
    let status = text(&occ["outcome"], "status");
    if status == "running" {
        return "running";
    }
    match text(occ, "triage_state") {
        "needs_attention" => "needs_attention",
        "unread" => "unread",
        "auto_archived" => "auto_archived",
        "archived" => "archived",
        _ => match status {
            "needs_attention" | "unknown" => "needs_attention",
            "skipped" => "auto_archived",
            _ if text(occ, "notification") == "suppressed" => "auto_archived",
            _ if occ["read"] == true => "archived",
            _ => "unread",
        },
    }
}

fn schedule_followup_draft(name: &str, status: &str, preview: &str) -> String {
    let clean_name = if name.trim().is_empty() {
        crate::i18n::label("deerflow.schedules.task")
    } else {
        name.trim()
    };
    let status_label = outcome_label(status);
    let compact: String = preview.split_whitespace().collect::<Vec<_>>().join(" ");
    let summary = if compact.is_empty() {
        status_label.to_owned()
    } else {
        let mut chars = compact.chars();
        let taken: String = chars.by_ref().take(180).collect();
        if chars.next().is_some() {
            format!("{taken}…")
        } else {
            taken
        }
    };
    tr!(
        "deerflow.schedules.followup_draft",
        name = clean_name,
        status = status_label,
        summary = summary
    )
}

fn format_elapsed_ms(started_ms: i64, finished_ms: i64) -> String {
    if started_ms <= 0 {
        return "0s".into();
    }
    let end_ms = if finished_ms > started_ms {
        finished_ms
    } else {
        (unix_time() as i64).saturating_mul(1000)
    };
    let secs = ((end_ms - started_ms).max(0) / 1000) as u64;
    if secs >= 3600 {
        format!("{}h {}m", secs / 3600, (secs % 3600) / 60)
    } else if secs >= 60 {
        format!("{}m {:02}s", secs / 60, secs % 60)
    } else {
        format!("{secs}s")
    }
}

fn delivery_status_word(status: &str) -> &'static str {
    match status {
        "completed" => crate::i18n::label("deerflow.tasks.completed"),
        "needs_attention" => crate::i18n::label("deerflow.skills.action_required"),
        "skipped" => crate::i18n::label("team.status.skipped"),
        "unknown" => crate::i18n::label("deerflow.schedules.unknown"),
        "cancelled" | "canceled" => crate::i18n::label("deerflow.schedules.cancelled"),
        _ => crate::i18n::label("deerflow.schedules.ran"),
    }
}

fn schedule_notification_title(delivery: &DesktopScheduleDelivery) -> String {
    let prefix = if delivery.trigger == "manual" {
        crate::i18n::label("deerflow.schedules.manual")
    } else {
        crate::i18n::label("deerflow.schedules.task")
    };
    let status = delivery_status_word(&delivery.status);
    let name = delivery.schedule_name.trim();
    if name.is_empty() {
        tr!("deerflow.schedules.title", prefix = prefix, status = status)
    } else {
        tr!(
            "deerflow.schedules.named_title",
            prefix = prefix,
            name = name,
            status = status
        )
    }
}

// The service currently sends a preformatted envelope (automation/notification.go).
// Recognize its own header and footer independently of the UI language. Leave
// the actual result, including any user-authored Chinese text, untouched.
fn schedule_delivery_body(delivery: &DesktopScheduleDelivery) -> std::borrow::Cow<'_, str> {
    let text = delivery.text.trim();
    let prefix = if delivery.trigger == "manual" { "定时任务（手动运行）" } else { "定时任务" };
    let status = match delivery.status.as_str() {
        "completed" => "已完成",
        "needs_attention" => "需要处理",
        "skipped" => "已跳过",
        "unknown" => "结果未知",
        "cancelled" | "canceled" => "已取消",
        status => status,
    };
    let header = format!("{prefix}「{}」{status}", delivery.schedule_name);
    let Some(body) = text.strip_prefix(&header) else {
        return text.into();
    };
    if !body.is_empty() && !body.starts_with(['\r', '\n']) {
        return text.into();
    }
    let body = body.trim();
    if delivery.status == "completed" && body == "（本次执行没有文字结果）" {
        return crate::i18n::label("deerflow.schedules.no_text").into();
    }
    if delivery.status != "completed" && !delivery.run_session_id.is_empty() {
        let footer = format!("会话：{}", delivery.run_session_id);
        if let Some(result) = body.strip_suffix(&footer)
            && (result.is_empty() || result.ends_with('\n'))
        {
            let session = tr!("deerflow.schedules.session_ref", session = delivery.run_session_id);
            return format!("{result}{session}").into();
        }
    }
    body.into()
}

fn schedule_notification_preview(delivery: &DesktopScheduleDelivery) -> String {
    let body = schedule_delivery_body(delivery);
    let compact: String = body
        .split_whitespace()
        .collect::<Vec<_>>()
        .join(" ");
    if compact.is_empty() {
        return match delivery.status.as_str() {
            "completed" => crate::i18n::label("deerflow.schedules.completed_preview").into(),
            "needs_attention" => crate::i18n::label("deerflow.schedules.attention_preview").into(),
            _ => crate::i18n::label("deerflow.schedules.new_run").into(),
        };
    }
    const MAX_PREVIEW_CHARS: usize = 140;
    let mut chars = compact.chars();
    let preview: String = chars.by_ref().take(MAX_PREVIEW_CHARS).collect();
    if chars.next().is_some() {
        format!("{preview}…")
    } else {
        preview
    }
}

fn delivery_timestamp(delivery: &DesktopScheduleDelivery) -> u64 {
    if delivery.created_ms > 0 {
        return (delivery.created_ms / 1000) as u64;
    }
    if let Ok(parsed) = chrono::DateTime::parse_from_rfc3339(delivery.due.trim()) {
        return parsed.timestamp().max(0) as u64;
    }
    unix_time()
}

fn format_desktop_schedule_message(delivery: &DesktopScheduleDelivery) -> String {
    let title = schedule_notification_title(delivery);
    let due_suffix = chrono::DateTime::parse_from_rfc3339(delivery.due.trim())
        .ok()
        .map(|dt| {
            let local = dt.with_timezone(&chrono::Local);
            format!(" · {}", local.format("%Y-%m-%d %H:%M"))
        })
        .unwrap_or_default();
    let header = format!("**{title}**{due_suffix}");
    let body = schedule_delivery_body(delivery);
    if body.is_empty() {
        header
    } else {
        format!("{header}\n\n{body}")
    }
}

#[derive(Default)]
struct Requests {
    generation: u64,
    action: Option<u64>,
    poll: Option<u64>,
}
impl Requests {
    fn begin(&mut self, poll: bool) -> Option<u64> {
        if self.action.is_some() || (poll && self.poll.is_some()) {
            return None;
        }
        if !poll {
            self.poll = None;
        }
        self.generation += 1;
        *if poll {
            &mut self.poll
        } else {
            &mut self.action
        } = Some(self.generation);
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

#[derive(Clone)]
struct Guard {
    id: String,
    revision: i64,
    instance: String,
}
impl Guard {
    fn from_item(item: &Value, instance: &str) -> Self {
        Self {
            id: text(&item["spec"], "id").into(),
            revision: item["revision"].as_i64().unwrap_or(0),
            instance: instance.into(),
        }
    }
    fn matches(&self, items: &[Value], instance: &str) -> bool {
        !self.instance.is_empty()
            && self.instance == instance
            && items.iter().any(|item| {
                item["spec"]["id"] == self.id && item["revision"].as_i64() == Some(self.revision)
            })
    }
    fn approval_request(&self, mode: &str) -> Value {
        let mut request = self.request("schedule.update");
        request["patch"] = json!({"approval":mode});
        request
    }

    fn request(&self, operation: &str) -> Value {
        json!({"operation":operation,"id":self.id,"expected_revision":self.revision,
            "expected_instance_id":self.instance})
    }
}

struct Draft {
    guard: Guard,
    kind: String,
    rearm: bool,
}

#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub(super) enum ScheduleTab {
    Inbox,
    #[default]
    Plans,
}

pub(super) struct SchedulePage {
    pub(super) focus: FocusHandle,
    scroll: ScrollHandle,
    scrollbar: Rc<ScrollbarState>,
    tab: ScheduleTab,
    tab_initialized: bool,
    inbox: Vec<Value>,
    inbox_counts: Value,
    show_archived: bool,
    show_info: bool,
    details_id: Option<String>,
    items: Vec<Value>,
    status: Value,
    instance: String,
    loaded: bool,
    connected: bool,
    requests: Requests,
    polling: bool,
    error: Option<String>,
    connection_error: Option<String>,
    notice: Option<String>,
    needs_review: bool,
    draft: Option<Draft>,
    pub(super) value: Entity<TextInput>,
    pub(super) timezone: Entity<TextInput>,
    preview: Option<(Value, String)>,
    delete: Option<Guard>,
    confirm_full: Option<Guard>,
    history_id: String,
    today_occurrence: Option<String>,
    history: Vec<Value>,
    page: usize,
    history_page: usize,
    opening_session: bool,
    log_schedule_id: String,
    log_occurrence_id: Option<String>,
    log_occurrence: Option<Value>,
    log_events: Vec<Value>,
    log_next_sequence: i64,
    log_loading: bool,
    log_in_flight: bool,
    log_error: Option<String>,
    log_generation: u64,
}
impl SchedulePage {
    pub(super) fn new(window: &mut Window, cx: &mut App) -> Self {
        Self {
            focus: cx.focus_handle(),
            scroll: ScrollHandle::new(),
            scrollbar: ScrollbarState::new(),
            tab: ScheduleTab::Plans,
            tab_initialized: false,
            inbox: vec![],
            inbox_counts: Value::Null,
            show_archived: false,
            show_info: false,
            details_id: None,
            items: vec![],
            status: Value::Null,
            instance: String::new(),
            loaded: false,
            connected: false,
            requests: Requests::default(),
            polling: false,
            error: None,
            connection_error: None,
            notice: None,
            needs_review: false,
            draft: None,
            value: cx.new(|cx| TextInput::new(window, cx)),
            timezone: cx.new(|cx| TextInput::new(window, cx)),
            preview: None,
            delete: None,
            confirm_full: None,
            history_id: String::new(),
            today_occurrence: None,
            history: vec![],
            page: 0,
            history_page: 0,
            opening_session: false,
            log_schedule_id: String::new(),
            log_occurrence_id: None,
            log_occurrence: None,
            log_events: vec![],
            log_next_sequence: 0,
            log_loading: false,
            log_in_flight: false,
            log_error: None,
            log_generation: 0,
        }
    }

    fn has_active_runs(&self) -> bool {
        self.items.iter().any(|item| item["active"] == true)
            || self
                .inbox
                .iter()
                .any(|occ| occ["outcome"]["status"] == "running")
            || self
                .log_occurrence
                .as_ref()
                .is_some_and(|occ| occ["outcome"]["status"] == "running")
    }

    fn clear_log(&mut self) {
        self.log_schedule_id.clear();
        self.log_occurrence_id = None;
        self.log_occurrence = None;
        self.log_events.clear();
        self.log_next_sequence = 0;
        self.log_loading = false;
        self.log_in_flight = false;
        self.log_error = None;
        self.log_generation += 1;
    }

    fn pending_id(&self) -> Option<&str> {
        self.draft
            .as_ref()
            .map(|draft| &draft.guard)
            .or(self.delete.as_ref())
            .or(self.confirm_full.as_ref())
            .map(|guard| guard.id.as_str())
    }

    // The first scroll child is the status row. Reveal only as much of
    // the expanded card as needed, without jumping back to the toolbar.
    fn reveal_task(&self, id: &str) {
        if let Some(index) = self
            .items
            .iter()
            .skip(self.page * PAGE_SIZE)
            .take(PAGE_SIZE)
            .position(|item| item["spec"]["id"] == id)
        {
            self.scroll.scroll_to_item(index + 1);
        }
    }

    fn change_page(&mut self, page: usize) {
        self.today_occurrence = None;
        self.page = page;
        self.details_id = None;
        self.history_id.clear();
        self.history.clear();
        self.history_page = 0;
        self.clear_log();
        self.scroll.set_offset(gpui::Point::default());
    }

    fn cancel_pending(&mut self) {
        self.draft = None;
        self.delete = None;
        self.confirm_full = None;
        self.preview = None;
        if !self.needs_review {
            self.error = None;
        }
    }

    fn busy(&self) -> bool {
        self.requests.action.is_some() || self.opening_session
    }
    fn ready(&self) -> bool {
        self.connected
            && !self.needs_review
            && self.status["running"] == true
            && self.status["reschedule_version"] == 1
            && !self.instance.is_empty()
    }
    fn item(&self, id: &str) -> Option<&Value> {
        self.items.iter().find(|item| item["spec"]["id"] == id)
    }
    fn timing(&self, cx: &App) -> Result<Value, String> {
        let draft = self.draft.as_ref().ok_or(crate::i18n::label("deerflow.schedules.select_first"))?;
        timing_payload(
            &draft.kind,
            self.value.read(cx).content(),
            self.timezone.read(cx).content(),
        )
    }
}

fn text<'a>(value: &'a Value, key: &str) -> &'a str {
    value[key].as_str().unwrap_or("")
}

fn timing_payload(kind: &str, value: &str, timezone: &str) -> Result<Value, String> {
    let value = value.trim();
    let timezone = timezone.trim();
    if timezone.is_empty() {
        return Err(crate::i18n::label("deerflow.schedules.timezone_required").into());
    }
    let mut timing = json!({"kind":kind,"timezone":timezone});
    match kind {
        "once" => {
            chrono::DateTime::parse_from_rfc3339(value)
                .map_err(|_| crate::i18n::label("deerflow.schedules.offset_required").to_owned())?;
            timing["at"] = json!(value);
        }
        "interval" => {
            let seconds = value
                .parse::<u64>()
                .ok()
                .filter(|v| (60..=31_536_000).contains(v))
                .ok_or(crate::i18n::label("deerflow.schedules.interval_invalid"))?;
            timing["every_seconds"] = json!(seconds);
        }
        "cron" => {
            if value.len() > 128 || value.contains("TZ=") || value.split_whitespace().count() != 5 {
                return Err(crate::i18n::label("deerflow.schedules.cron_invalid").into());
            }
            timing["cron"] = json!(value);
        }
        _ => return Err(crate::i18n::label("deerflow.schedules.invalid_type").into()),
    }
    Ok(timing)
}

fn permission_label(approval: &str) -> &'static str {
    RuntimeMode::from_deerflow_approval(approval)
        .map(crate::app::deerflow_approval::mode_label)
        .unwrap_or_else(|| crate::i18n::label("deerflow.schedules.permission_unknown"))
}

fn plan_label(item: &Value) -> &'static str {
    if item["paused"] != true {
        return crate::i18n::label("deerflow.schedules.enabled");
    }
    match text(item, "pause_reason") {
        "exhausted" if item["active"] == true => crate::i18n::label("deerflow.schedules.once_triggered"),
        "exhausted" => crate::i18n::label("deerflow.schedules.once_ended"),
        "interrupted" => crate::i18n::label("deerflow.schedules.interrupted"),
        "needs_attention" => crate::i18n::label("deerflow.schedules.attention"),
        "invalid_spec" => crate::i18n::label("deerflow.schedules.unreadable"),
        _ => crate::i18n::label("deerflow.tasks.paused"),
    }
}

fn outcome_label(status: &str) -> &'static str {
    match status {
        "running" => crate::i18n::label("deerflow.tasks.running"),
        "completed" => crate::i18n::label("deerflow.tasks.completed"),
        "needs_attention" => crate::i18n::label("deerflow.schedules.needs_action"),
        "unknown" => crate::i18n::label("deerflow.schedules.check_chat"),
        "skipped" => crate::i18n::label("deerflow.schedules.missed"),
        "cancelled" | "canceled" => crate::i18n::label("deerflow.schedules.cancelled"),
        _ => crate::i18n::label("deerflow.schedules.no_result"),
    }
}

fn occurrence_status_label(occurrence: &Value) -> &'static str {
    let outcome = &occurrence["outcome"];
    if outcome["status"] == "skipped" && outcome["attention_reason"] == "previous_run_waiting" {
        return crate::i18n::label("deerflow.schedules.previous_run_waiting");
    }
    outcome_label(text(outcome, "status"))
}

fn inline_approvals(entry: &Value) -> Option<(&str, i64, &[Value])> {
    let id = text(entry, "id");
    let version = entry["execution_version"].as_i64()?;
    let approvals = entry["pending_approvals"].as_array()?;
    if entry["outcome"]["status"] != "needs_attention"
        || entry["outcome"]["attention_reason"] == "unverified_execution"
        || id.trim().is_empty()
        || version <= 0
        || approvals.is_empty()
        || approvals.iter().any(|a| text(a, "id").trim().is_empty())
    {
        return None;
    }
    Some((id, version, approvals))
}

/// Execution label of one occurrence, marking explicit run-now requests.
fn occurrence_label(occurrence: &Value) -> String {
    let label = occurrence_status_label(occurrence);
    if text(occurrence, "trigger") == "manual" {
        tr!("deerflow.schedules.manual_label", label = label)
    } else {
        label.to_owned()
    }
}

/// Which outcomes the task pushes; absent means every outcome.
fn notify_when_label(notify: &Value) -> &'static str {
    match text(notify, "when") {
        "failure" => crate::i18n::label("deerflow.schedules.failures_only"),
        "changed" => crate::i18n::label("deerflow.schedules.changes"),
        _ => crate::i18n::label("deerflow.schedules.always"),
    }
}

pub(super) fn notification_label(status: &str) -> &'static str {
    match status {
        "ready" => crate::i18n::label("deerflow.schedules.pending"),
        "sending" => crate::i18n::label("deerflow.schedules.sending"),
        "sent" | "delivered" => crate::i18n::label("deerflow.schedules.delivered"),
        "blocked" | "ignored" => crate::i18n::label("deerflow.schedules.permission_changed"),
        "unknown" => crate::i18n::label("deerflow.schedules.delivery_unknown"),
        "reviewed" => crate::i18n::label("deerflow.schedules.reviewed"),
        // Scheduler-side decisions and the shared outbox's terminal states
        // apply to every channel, so they are not channel-specific wording.
        "suppressed" => crate::i18n::label("deerflow.schedules.conditions_unmet"),
        "enqueue_failed" => crate::i18n::label("deerflow.schedules.not_queued"),
        "rate_limited" => crate::i18n::label("deerflow.schedules.rate_limited"),
        "send_failed" => crate::i18n::label("deerflow.schedules.undelivered"),
        "reply_unavailable" => crate::i18n::label("deerflow.schedules.context_missing"),
        _ => super::channels::delivery_status_label(status).unwrap_or(crate::i18n::label("deerflow.schedules.no_record")),
    }
}

/// Consecutive unsuccessful scheduled runs; the daemon pauses at its limit.
fn failure_streak(item: &Value) -> Option<String> {
    let failures = item["consecutive_failures"].as_i64().unwrap_or(0);
    (failures > 0).then(|| tr!("deerflow.schedules.failures", failures = failures))
}

// A poll can reorder tasks while a form is open. Keep the form with its task.
fn schedule_list_page(items: &[Value], page: usize, pending: Option<&str>) -> usize {
    pending
        .and_then(|id| items.iter().position(|item| item["spec"]["id"] == id))
        .map(|index| index / PAGE_SIZE)
        .unwrap_or_else(|| page.min(items.len().saturating_sub(1) / PAGE_SIZE))
}

fn schedule_rule(item: &Value) -> String {
    let spec = &item["spec"];
    match text(spec, "kind") {
        "once" => tr!("deerflow.schedules.once_at", time = text(spec, "at")),
        "interval" => tr!("deerflow.schedules.every", seconds = spec["every_seconds"].as_i64().unwrap_or(0)),
        "cron" => format!("Cron · {}", text(spec, "cron")),
        _ => crate::i18n::label("deerflow.schedules.invalid_rule").into(),
    }
}

fn ended_once(item: &Value) -> bool {
    item["spec"]["kind"] == "once" && text(item, "next_local").is_empty()
}

fn management_message(envelope: &Value) -> String {
    let hint = match text(envelope, "code") {
        "conflict" => crate::i18n::label("deerflow.schedules.conflict"),
        "busy" => crate::i18n::label("deerflow.schedules.active_warning"),
        "not_found" => crate::i18n::label("deerflow.schedules.gone"),
        "instance_mismatch" => crate::i18n::label("deerflow.schedules.restarted"),
        "invalid_request" => crate::i18n::label("deerflow.schedules.invalid"),
        _ => crate::i18n::label("deerflow.schedules.request_failed"),
    };
    format!("{hint} {}", text(envelope, "error"))
}

fn known_rejection(envelope: &Value) -> bool {
    matches!(
        text(envelope, "code"),
        "conflict" | "busy" | "not_found" | "invalid_request" | "instance_mismatch"
    )
}

impl Waku {
    pub(super) fn schedule_input_edited(&mut self, cx: &mut Context<Self>) {
        self.schedule_page.preview = None;
        cx.notify();
    }

    pub(super) fn viewing_schedules(&self) -> bool {
        self.workspace_page == WorkspacePage::Schedules && self.settings_page.is_none()
    }

    pub(super) fn schedule_escape(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        let s = &mut self.schedule_page;
        if s.pending_id().is_some() {
            if s.busy() {
                return;
            }
            s.cancel_pending();
        } else if s.log_occurrence_id.is_some() {
            s.clear_log();
        } else if !s.history_id.is_empty() {
            s.history_id.clear();
            s.history.clear();
            s.history_page = 0;
        } else if s.details_id.take().is_none() {
            if !s.show_info {
                self.focus_composer_action(&FocusComposer, window, cx);
                return;
            }
            s.show_info = false;
        }
        window.focus(&s.focus, cx);
        cx.notify();
    }

    pub(super) fn open_today_schedule(&mut self, id: String, occurrence: String, window: &mut Window, cx: &mut Context<Self>) {
        let s = &mut self.schedule_page;
        if s.busy() || s.pending_id().is_some() {
            self.show_toast(tr!("bot.today_schedule_busy"));
            return;
        }
        s.tab = ScheduleTab::Plans;
        s.tab_initialized = true;
        s.history_id = id;
        s.history.clear();
        s.history_page = 0;
        s.today_occurrence = Some(occurrence);
        self.open_schedules(window, cx);
    }

    pub(super) fn open_schedules(&mut self, window: &mut Window, cx: &mut Context<Self>) {
        self.bot.leave();
        self.close_team_page(window, cx);
        self.pending_session_activation = None;
        self.settings_page = None;
        self.workspace_page = WorkspacePage::Schedules;
        window.focus(&self.schedule_page.focus, cx);
        cx.notify();
        self.schedule_inbox.clear_unread_fallback();
        self.schedule_refresh(false, cx);
        if self.schedule_page.polling {
            return;
        }
        self.schedule_page.polling = true;
        cx.spawn(async move |this, cx| {
            let mut secs_since_sync: u64 = 0;
            loop {
                let tick_secs = this
                    .read_with(cx, |this, _| {
                        if this.schedule_page.has_active_runs() {
                            1
                        } else {
                            REFRESH_SECONDS
                        }
                    })
                    .unwrap_or(REFRESH_SECONDS);
                cx.background_executor()
                    .timer(Duration::from_secs(tick_secs))
                    .await;
                secs_since_sync = secs_since_sync.saturating_add(tick_secs);
                let do_fallback_sync = secs_since_sync >= REFRESH_SECONDS;
                if do_fallback_sync {
                    secs_since_sync = 0;
                }
                let keep = this
                    .update(cx, |this, cx| {
                        if !this.viewing_schedules() {
                            this.schedule_page.polling = false;
                            return false;
                        }
                        if do_fallback_sync {
                            this.schedule_refresh(true, cx);
                        } else if this.schedule_page.has_active_runs() {
                            // Local-only repaint to advance elapsed-seconds counters without RPC.
                            cx.notify();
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

    pub(super) fn handle_deerflow_schedule_event(
        &mut self,
        event: Value,
        cx: &mut Context<Self>,
    ) -> bool {
        let kind = text(&event, "kind");
        let mut changed = false;
        if let Some(unread) = event["unread_count"].as_u64() {
            let unread = unread as usize;
            if self.schedule_inbox.server_unread_count() != unread {
                self.schedule_inbox.set_server_unread(unread);
                changed = true;
            }
        }
        match kind {
            "occurrence_progress" => {
                if apply_live_progress_event(&mut self.schedule_page.items, &mut self.schedule_page.inbox, &mut self.schedule_page.log_occurrence, &event) {
                    changed = true;
                }
            }
            "occurrence_event" => {
                let occ_id = text(&event, "occurrence_id");
                if !occ_id.is_empty()
                    && self.schedule_page.log_occurrence_id.as_deref() == Some(occ_id)
                    && event["event"].is_object()
                    && append_live_log_event(
                        &mut self.schedule_page.log_events,
                        &mut self.schedule_page.log_next_sequence,
                        event["event"].clone(),
                    )
                {
                    changed = true;
                }
            }
            "occurrence_finished" => {
                if event["desktop_delivery_ready"] == true {
                    self.poll_desktop_schedule_notifications(cx);
                }
                if self.viewing_schedules() {
                    self.schedule_refresh(true, cx);
                }
                let occ_id = text(&event, "occurrence_id");
                if !occ_id.is_empty()
                    && self.schedule_page.log_occurrence_id.as_deref() == Some(occ_id)
                {
                    self.schedule_poll_occurrence_events(true, cx);
                }
                changed = true;
            }
            "schedule_changed" | "occurrence_started" => {
                if self.viewing_schedules() {
                    self.schedule_refresh(true, cx);
                }
                changed = true;
            }
            "resync_needed" => {
                self.poll_desktop_schedule_notifications(cx);
                if self.viewing_schedules() {
                    self.schedule_refresh(true, cx);
                    if self.schedule_page.log_occurrence_id.is_some() {
                        self.schedule_poll_occurrence_events(true, cx);
                    }
                }
                changed = true;
            }
            _ => {}
        }
        changed
    }

    pub(super) fn poll_desktop_schedule_notifications(&mut self, cx: &mut Context<Self>) {
        if self.schedule_inbox.has_pending() {
            self.drain_pending_schedule_deliveries(cx);
        }
        self.flush_schedule_delivery_acks(cx);
        if self.daemon.local_transport_unavailable() {
            return;
        }
        if self.schedule_inbox.poll_in_flight {
            self.schedule_inbox.poll_pending_recheck = true;
            return;
        }
        self.schedule_inbox.poll_in_flight = true;
        self.schedule_inbox.poll_pending_recheck = false;
        let client = self.daemon.client();
        cx.spawn(async move |this, cx| {
            let result: anyhow::Result<Value> = cx
                .background_executor()
                .spawn(async move {
                    match client.request(
                        Uuid::nil(),
                        Uuid::nil(),
                        waku_client::Command::DeerFlow {
                            operation: "manage-envelope".into(),
                            input: json!({"operation": "schedule.desktop.poll", "limit": 50}),
                        },
                    )? {
                        waku_client::ResponsePayload::DeerFlow { data } => Ok(data),
                        _ => anyhow::bail!(crate::i18n::label("deerflow.schedules.notification_invalid")),
                    }
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                this.schedule_inbox.poll_in_flight = false;
                let recheck = std::mem::take(&mut this.schedule_inbox.poll_pending_recheck);
                let envelope = match result {
                    Ok(envelope) => envelope,
                    Err(error) => {
                        this.schedule_inbox.last_poll_error = Some(error.to_string());
                        return;
                    }
                };
                if envelope["ok"] != true {
                    this.schedule_inbox.last_poll_error = Some(text(&envelope, "error").into());
                    return;
                }
                this.schedule_inbox.last_poll_error = None;
                let mut changed = false;
                if let Some(unread) = envelope["data"]["unread_count"].as_u64() {
                    let unread = unread as usize;
                    if this.schedule_inbox.server_unread != unread {
                        this.schedule_inbox.server_unread = unread;
                        changed = true;
                    }
                }
                let Ok(items) = serde_json::from_value::<Vec<DesktopScheduleDelivery>>(
                    envelope["data"]["items"].clone(),
                ) else {
                    if changed {
                        cx.notify();
                    }
                    if recheck {
                        this.poll_desktop_schedule_notifications(cx);
                    }
                    return;
                };
                let mut added = false;
                for item in items {
                    if item.id.is_empty() || this.schedule_inbox.knows_occurrence(&item.id) {
                        continue;
                    }
                    this.schedule_inbox.pending.push(item);
                    added = true;
                }
                if added || this.schedule_inbox.has_pending() {
                    this.drain_pending_schedule_deliveries(cx);
                } else if changed {
                    cx.notify();
                }
                if recheck {
                    this.poll_desktop_schedule_notifications(cx);
                }
            });
        })
        .detach();
    }

    pub(super) fn drain_pending_schedule_deliveries(&mut self, cx: &mut Context<Self>) {
        if self.schedule_inbox.pending.is_empty() {
            return;
        }
        let deliveries = std::mem::take(&mut self.schedule_inbox.pending);
        let mut deferred = Vec::new();
        let mut hydrate_targets = Vec::new();
        let mut mutated_sessions = false;
        let mut delivered_to_session = Vec::new();
        let mut fallback_deliveries = Vec::new();
        let mut changed = false;

        for delivery in deliveries {
            self.invalidate_bot_today(&delivery.source_session_id, cx);
            let find_local = |native_id: &str| {
                let target_id = self.session_for_native(native_id)?;
                self.state
                    .sessions
                    .iter()
                    .find(|session| session.id == target_id)
                    .map(|session| {
                        (
                            session.id,
                            session.detail_loaded,
                            session.active_turn_id().is_some(),
                        )
                    })
            };
            let matched = (!delivery.source_session_id.is_empty())
                .then(|| find_local(&delivery.source_session_id))
                .flatten()
                .or_else(|| {
                    if delivery.target_route == "bot_current" {
                        self.bot
                            .active_native_session_id()
                            .and_then(find_local)
                    } else {
                        None
                    }
                });

            let Some((target_id, detail_loaded, has_active_turn)) = matched else {
                fallback_deliveries.push(delivery);
                continue;
            };

            if !detail_loaded {
                if !hydrate_targets.contains(&target_id) {
                    hydrate_targets.push(target_id);
                }
                deferred.push(delivery);
                continue;
            }

            if has_active_turn {
                if self
                    .schedule_inbox
                    .alerted_occurrences
                    .insert(delivery.id.clone())
                {
                    let title = schedule_notification_title(&delivery);
                    let preview = schedule_notification_preview(&delivery);
                    if cx.active_window().is_none() {
                        crate::platform::show_task_notification(
                            &schedule_session_notification_tag(target_id, &delivery.id),
                            &title,
                            &preview,
                            cx,
                        );
                    } else if self.state.selected_session != Some(target_id)
                        || self.settings_page.is_some()
                        || self.workspace_page != WorkspacePage::Chat
                    {
                        if delivery.status == "completed" {
                            self.show_success_toast(tr!("deerflow.schedules.will_deliver", title = title));
                        } else {
                            self.show_toast(tr!("deerflow.schedules.will_deliver", title = title));
                        }
                    }
                    changed = true;
                }
                deferred.push(delivery);
                continue;
            }

            let msg_id = schedule_delivery_message_id(&delivery.id);
            let ts = delivery_timestamp(&delivery);
            let formatted = format_desktop_schedule_message(&delivery);
            let raw_text = delivery.text.trim();
            enum LocalMatch {
                Absent,
                Identical,
                NeedsUpdate,
            }
            let local_match = self
                .state
                .sessions
                .iter()
                .find(|session| session.id == target_id)
                .map(|session| {
                    if let Some(existing) = session.messages.iter().find(|m| m.id == msg_id) {
                        if existing.content == formatted {
                            LocalMatch::Identical
                        } else {
                            LocalMatch::NeedsUpdate
                        }
                    } else if !raw_text.is_empty()
                        && session.messages.iter().any(|m| {
                            m.role == MessageRole::Assistant && m.content.trim() == raw_text
                        })
                    {
                        LocalMatch::Identical
                    } else {
                        LocalMatch::Absent
                    }
                })
                .unwrap_or(LocalMatch::Absent);

            let already_present = matches!(local_match, LocalMatch::Identical);
            match local_match {
                LocalMatch::Identical => {}
                LocalMatch::NeedsUpdate => {
                    if let Some(session) = self.state.session_mut(target_id)
                        && let Some(existing) = session.messages.iter_mut().find(|m| m.id == msg_id)
                    {
                        existing.content = formatted;
                        existing.created_at = ts;
                        session.updated_at = session.updated_at.max(ts);
                        session.last_reply_at = Some(session.last_reply_at.unwrap_or(0).max(ts));
                        self.state.mark_session_dirty(target_id);
                        mutated_sessions = true;
                        changed = true;
                    }
                }
                LocalMatch::Absent => {
                    let previous_kinds = self.snapshot_selected_transcript_rows(target_id);
                    if let Some(session) = self.state.session_mut(target_id) {
                        let mut message = Message::new(MessageRole::Assistant, formatted);
                        message.id = msg_id;
                        message.created_at = ts;
                        session.messages.push(message);
                        session.updated_at = session.updated_at.max(ts);
                        session.last_reply_at = Some(session.last_reply_at.unwrap_or(0).max(ts));
                        self.state.mark_session_dirty(target_id);
                        mutated_sessions = true;
                        changed = true;
                    }
                    if let Some(previous_kinds) = previous_kinds.as_deref() {
                        self.splice_active_transcript_rows_after_visibility_change(previous_kinds);
                        if !self.transcript_is_scrolled.get() {
                            self.active_transcript_rows().scroll_to_end();
                        }
                    }
                }
            }
            delivered_to_session.push((target_id, already_present, delivery));
        }

        let saved_ok = if mutated_sessions {
            self.save_with_outcome()
        } else {
            true
        };

        for (target_id, already_present, delivery) in delivered_to_session {
            if !saved_ok && !already_present {
                deferred.push(delivery);
                continue;
            }
            let actively_viewing = cx.active_window().is_some()
                && self.settings_page.is_none()
                && self.workspace_page == WorkspacePage::Chat
                && self.state.selected_session == Some(target_id);
            if !actively_viewing {
                self.schedule_inbox.unread_sessions.insert(target_id);
                changed = true;
            }
            self.schedule_inbox
                .queue_ack(delivery.id.clone(), actively_viewing);
            if !already_present
                && self
                    .schedule_inbox
                    .alerted_occurrences
                    .insert(delivery.id.clone())
            {
                let title = schedule_notification_title(&delivery);
                let preview = schedule_notification_preview(&delivery);
                if cx.active_window().is_none() {
                    crate::platform::show_task_notification(
                        &schedule_session_notification_tag(target_id, &delivery.id),
                        &title,
                        &preview,
                        cx,
                    );
                } else if !actively_viewing {
                    if delivery.status == "completed" {
                        self.show_success_toast(tr!("deerflow.schedules.sent", title = title));
                    } else {
                        self.show_toast(tr!("deerflow.schedules.sent", title = title));
                    }
                    changed = true;
                }
            }
        }

        let mut refresh_schedule_page = false;
        for delivery in fallback_deliveries {
            let viewing_schedules =
                cx.active_window().is_some() && self.viewing_schedules();
            // Do not mark the occurrence read on the server until the user
            // actually opens the run or inspects it, so unread results persist
            // across restarts even when the target chat is not loaded locally.
            self.schedule_inbox
                .queue_ack(delivery.id.clone(), false);
            if self
                .schedule_inbox
                .alerted_occurrences
                .insert(delivery.id.clone())
            {
                let title = schedule_notification_title(&delivery);
                let preview = schedule_notification_preview(&delivery);
                if viewing_schedules {
                    refresh_schedule_page = true;
                } else {
                    self.schedule_inbox.unread_fallback += 1;
                    changed = true;
                    if cx.active_window().is_none() {
                        crate::platform::show_task_notification(
                            &schedule_page_notification_tag(&delivery.id),
                            &title,
                            &preview,
                            cx,
                        );
                    } else if delivery.status == "completed" {
                        self.show_success_toast(tr!("deerflow.schedules.see_results", title = title));
                    } else {
                        self.show_toast(tr!("deerflow.schedules.see_results", title = title));
                    }
                }
            }
        }

        self.schedule_inbox.pending.extend(deferred);
        for target_id in hydrate_targets {
            self.ensure_session_loaded(target_id, cx);
        }
        if refresh_schedule_page {
            self.schedule_refresh(true, cx);
        }
        self.flush_schedule_delivery_acks(cx);
        if changed {
            cx.notify();
        }
    }

    fn flush_schedule_delivery_acks(&mut self, cx: &mut Context<Self>) {
        if self.schedule_inbox.ack_in_flight
            || self.schedule_inbox.pending_acks.is_empty()
            || self.daemon.local_transport_unavailable()
        {
            return;
        }
        let mark_read = self.schedule_inbox.pending_acks[0].1;
        let ids: Vec<String> = self
            .schedule_inbox
            .pending_acks
            .iter()
            .filter(|(_, flag)| *flag == mark_read)
            .take(50)
            .map(|(id, _)| id.clone())
            .collect();
        if ids.is_empty() {
            return;
        }
        self.schedule_inbox.ack_in_flight = true;
        let client = self.daemon.client();
        let sent_ids = ids.clone();
        cx.spawn(async move |this, cx| {
            let result: anyhow::Result<Value> = cx
                .background_executor()
                .spawn(async move {
                    match client.request(
                        Uuid::nil(),
                        Uuid::nil(),
                        waku_client::Command::DeerFlow {
                            operation: "manage-envelope".into(),
                            input: json!({
                                "operation": "schedule.desktop.ack",
                                "ids": ids,
                                "mark_read": mark_read,
                            }),
                        },
                    )? {
                        waku_client::ResponsePayload::DeerFlow { data } => Ok(data),
                        _ => anyhow::bail!(crate::i18n::label("deerflow.schedules.ack_invalid")),
                    }
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                this.schedule_inbox.ack_in_flight = false;
                if let Ok(envelope) = result
                    && envelope["ok"] == true
                {
                    let acked: HashSet<&str> = sent_ids.iter().map(String::as_str).collect();
                    this.schedule_inbox
                        .pending_acks
                        .retain(|(id, _)| !acked.contains(id.as_str()));
                    if this.schedule_inbox.alerted_occurrences.len() > 512 {
                        this.schedule_inbox.alerted_occurrences.clear();
                    }
                    if !this.schedule_inbox.pending_acks.is_empty() {
                        this.flush_schedule_delivery_acks(cx);
                    }
                }
            });
        })
        .detach();
    }

    pub(super) fn schedule_refresh(&mut self, poll: bool, cx: &mut Context<Self>) {
        self.schedule_dispatch(
            json!({"operation":"schedule.snapshot", "id":self.schedule_page.history_id}),
            poll,
            cx,
        );
    }

    fn schedule_dispatch(&mut self, request: Value, poll: bool, cx: &mut Context<Self>) {
        let Some(generation) = self.schedule_page.requests.begin(poll) else {
            return;
        };
        let mutation = matches!(
            request["operation"].as_str(),
            Some(
                "schedule.reschedule"
                    | "schedule.delete"
                    | "schedule.pause"
                    | "schedule.update"
                    | "schedule.run"
                    | "schedule.cancel"
                    | "schedule.triage"
                    | "schedule.occurrence.approve"
            )
        );
        if !poll {
            self.schedule_page.error = None;
            self.schedule_page.connection_error = None;
            self.schedule_page.notice = None;
            self.schedule_page
                .value
                .update(cx, |input, _| input.set_read_only(true));
            self.schedule_page
                .timezone
                .update(cx, |input, _| input.set_read_only(true));
            cx.notify();
        }
        let client = self.daemon.client();
        let sent = request.clone();
        cx.spawn(async move |this, cx| {
            let result: anyhow::Result<Value> = cx.background_executor().spawn(async move {
                match client.request(Uuid::nil(), Uuid::nil(), waku_client::Command::DeerFlow {
                    operation: "manage-envelope".into(), input: request,
                })? {
                    waku_client::ResponsePayload::DeerFlow { data } => Ok(data),
                    _ => anyhow::bail!(crate::i18n::label("deerflow.schedules.response_invalid")),
                }
            }).await;
            let _ = this.update(cx, |this, cx| {
                let s = &mut this.schedule_page;
                if !s.requests.finish(poll, generation) { return; }
                if !poll {
                    s.value.update(cx, |input, _| input.set_read_only(false));
                    s.timezone.update(cx, |input, _| input.set_read_only(false));
                }
                let snapshot = sent["operation"] == "schedule.snapshot";
                match result {
                    Ok(envelope) if envelope["ok"] == true => {
                        let data = &envelope["data"];
                        if snapshot {
                            if let Some(items) = data["items"].as_array() {
                                let pending = s.pending_id().map(str::to_owned);
                                let before = pending.as_deref().and_then(|id| s.items.iter().position(|v| v["spec"]["id"] == id));
                                s.items = items.clone();
                                s.status = data["status"].clone();
                                s.instance = text(&envelope["runtime"], "instance_id").into();
                                if let Some(inbox) = data["inbox"].as_array() {
                                    s.inbox = inbox.clone();
                                }
                                if data["inbox_counts"].is_object() {
                                    s.inbox_counts = data["inbox_counts"].clone();
                                }
                                if !s.tab_initialized {
                                    s.tab_initialized = true;
                                    let active_triage = s.inbox_counts["running"].as_u64().unwrap_or(0)
                                        + s.inbox_counts["needs_attention"].as_u64().unwrap_or(0)
                                        + s.inbox_counts["unread"].as_u64().unwrap_or(0);
                                    if active_triage > 0 {
                                        s.tab = ScheduleTab::Inbox;
                                    } else {
                                        s.tab = ScheduleTab::Plans;
                                    }
                                }
                                if let Some(unread) = data["unread_count"].as_u64() {
                                    this.schedule_inbox.set_server_unread(unread as usize);
                                }
                                let s = &mut this.schedule_page;
                                s.loaded = true;
                                s.connected = true;
                                s.page = schedule_list_page(&s.items, s.page, pending.as_deref());
                                if let Some(id) = pending {
                                    let after = s.items.iter().position(|v| v["spec"]["id"] == id);
                                    if before != after {
                                        if after.is_some() {
                                            s.reveal_task(&id);
                                        } else {
                                            s.scroll.scroll_to_item(0);
                                        }
                                    }
                                }
                                if s.details_id.as_deref().is_some_and(|id| s.item(id).is_none()) {
                                    s.details_id = None;
                                }
                                if !s.history_id.is_empty() && s.item(&s.history_id).is_none() {
                                    s.history_id.clear();
                                    s.history.clear();
                                    s.history_page = 0;
                                }
                                let reveal = s.history.is_empty() && !poll;
                                if sent["id"] == s.history_id {
                                    s.history = data["history"].as_array().cloned().unwrap_or_default();
                                    s.history_page = s.history_page.min(s.history.len().saturating_sub(1) / PAGE_SIZE);
                                }
                                if reveal && let Some(occurrence) = s.today_occurrence.as_deref() {
                                    s.page = schedule_list_page(&s.items, s.page, Some(&s.history_id));
                                    s.reveal_task(&s.history_id);
                                    if let Some(i) = s.history.iter().position(|v| v["id"] == occurrence) {
                                        s.history_page = i / PAGE_SIZE;
                                    } else {
                                        s.today_occurrence = None;
                                        s.notice = Some(tr!("bot.today_missing"));
                                    }
                                }
                                // A poll never overwrites a draft or hides an actionable error.
                                s.connection_error = None;
                            } else {
                                s.connected = false;
                                s.error = Some(crate::i18n::label("deerflow.schedules.list_invalid").into());
                            }
                        } else if sent["operation"] == "schedule.preview" {
                            s.preview = Some((sent["timing"].clone(), text(data, "next_local").into()));
                        } else if mutation {
                            s.connected = false;
                            s.draft = None;
                            s.delete = None;
                            s.confirm_full = None;
                            s.preview = None;
                            s.notice = Some(
                                match sent["operation"].as_str() {
                                    Some("schedule.delete") => {
                                        crate::i18n::label("deerflow.schedules.deleted")
                                    }
                                    Some("schedule.run") => {
                                        crate::i18n::label("deerflow.schedules.run_requested")
                                    }
                                    Some("schedule.cancel") => {
                                        crate::i18n::label("deerflow.schedules.cancel_requested")
                                    }
                                    Some("schedule.triage") => {
                                        crate::i18n::label("deerflow.schedules.triage_updated")
                                    }
                                    Some("schedule.occurrence.approve") => {
                                        crate::i18n::label("deerflow.schedules.approval_submitted")
                                    }
                                    _ => crate::i18n::label("deerflow.schedules.saved"),
                                }
                                .into(),
                            );
                        }
                    }
                    Ok(envelope) => {
                        if snapshot {
                            s.connected = false;
                            s.error = Some(tr!("deerflow.schedules.read_failed", error = text(&envelope, "error")));
                        } else if mutation && !known_rejection(&envelope) {
                            s.needs_review = true;
                            s.connected = false;
                            s.error = Some(tr!("deerflow.schedules.unconfirmed", error = text(&envelope, "error")));
                        } else {
                            s.error = Some(management_message(&envelope));
                        }
                    }
                    Err(error) => {
                        s.connected = false;
                        if mutation {
                            s.needs_review = true;
                            s.error = Some(tr!("deerflow.schedules.mutation_unknown", error = error));
                        } else {
                            s.connection_error = Some(error.to_string());
                        }
                    }
                }
                cx.notify();
                if mutation {
                    // Read-after-write only: never replay a mutation whose reply was lost.
                    this.schedule_refresh(true, cx);
                }
            });
        }).detach();
    }

    fn schedule_edit(&mut self, id: &str, rearm: bool, cx: &mut Context<Self>) {
        let s = &mut self.schedule_page;
        if s.busy() || !s.ready() || s.pending_id().is_some() {
            return;
        }
        let Some(item) = s.item(id).cloned() else {
            return;
        };
        if item["active"] == true {
            return;
        }
        let spec = &item["spec"];
        let kind = text(spec, "kind").to_owned();
        let value = match kind.as_str() {
            "once" if rearm => String::new(),
            "once" => text(spec, "at").to_owned(),
            "cron" => text(spec, "cron").to_owned(),
            _ => spec["every_seconds"].to_string(),
        };
        s.value.update(cx, |input, cx| input.set_content(value, cx));
        s.timezone.update(cx, |input, cx| {
            input.set_content(text(spec, "timezone").to_owned(), cx)
        });
        s.draft = Some(Draft {
            guard: Guard::from_item(&item, &s.instance),
            kind,
            rearm,
        });
        s.preview = None;
        s.delete = None;
        s.error = None;
        s.notice = None;
        s.reveal_task(id);
        cx.notify();
    }

    fn schedule_change_kind(&mut self, kind: &str, cx: &mut Context<Self>) {
        let s = &mut self.schedule_page;
        if s.busy() {
            return;
        }
        if let Some(draft) = &mut s.draft {
            if draft.rearm || draft.kind == kind {
                return;
            }
            draft.kind = kind.into();
            s.value.update(cx, |input, cx| {
                input.set_content(
                    match kind {
                        "interval" => "3600",
                        "cron" => "0 9 * * *",
                        _ => "",
                    },
                    cx,
                )
            });
            s.preview = None;
            cx.notify();
        }
    }

    fn schedule_save(&mut self, preview: bool, cx: &mut Context<Self>) {
        let s = &self.schedule_page;
        let Some(draft) = &s.draft else {
            return;
        };
        if s.busy() || !s.ready() || !draft.guard.matches(&s.items, &s.instance) {
            return;
        }
        let timing = match s.timing(cx) {
            Ok(timing) => timing,
            Err(error) => {
                self.schedule_page.error = Some(error);
                cx.notify();
                return;
            }
        };
        let request = if preview {
            json!({"operation":"schedule.preview", "timing":timing, "expected_instance_id":draft.guard.instance})
        } else {
            let mut request = draft.guard.request("schedule.reschedule");
            request["timing"] = timing;
            request["rearm"] = json!(draft.rearm);
            request
        };
        self.schedule_dispatch(request, false, cx);
    }

    fn schedule_mutate(&mut self, guard: Guard, paused: Option<bool>, cx: &mut Context<Self>) {
        let s = &self.schedule_page;
        if s.busy() || !s.ready() || !guard.matches(&s.items, &s.instance) {
            self.schedule_page.error = Some(crate::i18n::label("deerflow.schedules.stale").into());
            cx.notify();
            return;
        }
        let mut request = guard.request(if paused.is_some() {
            "schedule.pause"
        } else {
            "schedule.delete"
        });
        if let Some(paused) = paused {
            request["paused"] = json!(paused);
        }
        self.schedule_dispatch(request, false, cx);
    }

    fn schedule_run_now(&mut self, guard: Guard, cx: &mut Context<Self>) {
        let s = &self.schedule_page;
        if s.busy()
            || !s.ready()
            || s.pending_id().is_some()
            || !guard.matches(&s.items, &s.instance)
            || s.item(&guard.id).is_none_or(|item| item["active"] == true)
        {
            self.schedule_page.error = Some(crate::i18n::label("deerflow.schedules.stale").into());
            cx.notify();
            return;
        }
        let request = guard.request("schedule.run");
        self.schedule_dispatch(request, false, cx);
    }

    fn schedule_cancel_running(&mut self, id: String, cx: &mut Context<Self>) {
        let s = &self.schedule_page;
        if s.busy() || !s.ready() || s.instance.is_empty() {
            return;
        }
        let request = json!({
            "operation": "schedule.cancel",
            "id": id,
            "expected_instance_id": s.instance,
        });
        self.schedule_dispatch(request, false, cx);
    }

    fn schedule_set_notify_bot(&mut self, guard: Guard, when: String, cx: &mut Context<Self>) {
        let s = &self.schedule_page;
        if s.busy()
            || !s.ready()
            || s.pending_id().is_some()
            || !guard.matches(&s.items, &s.instance)
            || s.item(&guard.id).is_none_or(|item| item["active"] == true)
        {
            self.schedule_page.error = Some(crate::i18n::label("deerflow.schedules.stale").into());
            cx.notify();
            return;
        }
        let mut notify = json!({
            "channel": "desktop",
            "account": "local",
            "conversation": "bot_current",
            "sender": "desktop",
        });
        if !when.is_empty() {
            notify["when"] = json!(when);
        }
        let mut request = guard.request("schedule.update");
        request["patch"] = json!({"notify": notify});
        self.schedule_dispatch(request, false, cx);
    }

    fn schedule_triage(&mut self, ids: Vec<String>, action: &str, cx: &mut Context<Self>) {
        let s = &self.schedule_page;
        if s.busy() || !s.ready() || s.instance.is_empty() {
            return;
        }
        let mut request = json!({
            "operation": "schedule.triage",
            "action": action,
            "expected_instance_id": s.instance,
        });
        if !ids.is_empty() {
            request["ids"] = json!(ids);
        }
        self.schedule_dispatch(request, false, cx);
    }

    fn schedule_approve_occurrence(
        &mut self,
        occurrence_id: String,
        intent_id: String,
        decision: &str,
        expected_version: i64,
        cx: &mut Context<Self>,
    ) {
        let s = &self.schedule_page;
        if s.busy() || !s.ready() || s.instance.is_empty() || occurrence_id.trim().is_empty()
            || intent_id.trim().is_empty() || expected_version <= 0
        {
            return;
        }
        let request = json!({
            "operation": "schedule.occurrence.approve",
            "id": occurrence_id,
            "intent_id": intent_id,
            "expected_version": expected_version,
            "decision": decision,
            "expected_instance_id": s.instance,
        });
        self.schedule_dispatch(request, false, cx);
    }

    fn schedule_followup_in_bot(
        &mut self,
        entry: &Value,
        fallback_name: &str,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let name = {
            let n = text(entry, "schedule_name");
            if n.is_empty() { fallback_name } else { n }
        };
        let status = text(&entry["outcome"], "status");
        let preview = {
            let body = text(&entry["outcome"], "text");
            if body.is_empty() {
                text(&entry["outcome"], "attention_reason")
            } else {
                body
            }
        };
        let draft = schedule_followup_draft(name, status, preview);
        self.bot.pending_followup_draft = Some(draft);
        self.open_bot(window, cx);
    }

    fn schedule_toggle_log(&mut self, schedule_id: String, occurrence_id: String, cx: &mut Context<Self>) {
        let s = &mut self.schedule_page;
        if s.log_occurrence_id.as_deref() == Some(occurrence_id.as_str()) {
            s.clear_log();
            cx.notify();
            return;
        }
        s.clear_log();
        s.log_schedule_id = schedule_id.clone();
        s.log_occurrence_id = Some(occurrence_id);
        s.log_loading = true;
        if s.tab == ScheduleTab::Plans {
            s.reveal_task(&schedule_id);
        }
        cx.notify();
        self.schedule_poll_occurrence_events(false, cx);
    }

    fn schedule_ack_occurrence(&mut self, occurrence_id: String, cx: &mut Context<Self>) {
        if occurrence_id.is_empty() || self.daemon.local_transport_unavailable() {
            return;
        }
        let client = self.daemon.client();
        cx.spawn(async move |this, cx| {
            let result: anyhow::Result<Value> = cx
                .background_executor()
                .spawn(async move {
                    match client.request(
                        Uuid::nil(),
                        Uuid::nil(),
                        waku_client::Command::DeerFlow {
                            operation: "manage-envelope".into(),
                            input: json!({"operation": "schedule.ack", "id": occurrence_id}),
                        },
                    )? {
                        waku_client::ResponsePayload::DeerFlow { data } => Ok(data),
                        _ => anyhow::bail!(crate::i18n::label("deerflow.schedules.ack_invalid")),
                    }
                })
                .await;
            if let Ok(envelope) = result
                && envelope["ok"] == true
            {
                let _ = this.update(cx, |this, cx| {
                    if this.viewing_schedules() {
                        this.schedule_refresh(true, cx);
                    }
                });
            }
        })
        .detach();
    }

    fn schedule_poll_occurrence_events(&mut self, poll: bool, cx: &mut Context<Self>) {
        let s = &mut self.schedule_page;
        if s.log_in_flight {
            return;
        }
        let Some(occurrence_id) = s.log_occurrence_id.clone() else {
            return;
        };
        let after_sequence = s.log_next_sequence;
        let generation = s.log_generation;
        s.log_in_flight = true;
        if !poll {
            s.log_loading = true;
            s.log_error = None;
            cx.notify();
        }
        let client = self.daemon.client();
        cx.spawn(async move |this, cx| {
            let result: anyhow::Result<Value> = cx
                .background_executor()
                .spawn(async move {
                    match client.request(
                        Uuid::nil(),
                        Uuid::nil(),
                        waku_client::Command::DeerFlow {
                            operation: "manage-envelope".into(),
                            input: json!({
                                "operation": "schedule.occurrence.events",
                                "id": occurrence_id,
                                "after_sequence": after_sequence,
                                "limit": 100,
                            }),
                        },
                    )? {
                        waku_client::ResponsePayload::DeerFlow { data } => Ok(data),
                        _ => anyhow::bail!(crate::i18n::label("deerflow.schedules.response_invalid")),
                    }
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let s = &mut this.schedule_page;
                if s.log_generation != generation {
                    return;
                }
                s.log_in_flight = false;
                s.log_loading = false;
                let mut ack_id: Option<String> = None;
                match result {
                    Ok(envelope) if envelope["ok"] == true => {
                        let data = &envelope["data"];
                        s.log_error = None;
                        if data["occurrence"].is_object() {
                            let occ = data["occurrence"].clone();
                            let status = text(&occ["outcome"], "status");
                            let unread = occ["read"] == false
                                && text(&occ, "notification") != "suppressed";
                            if unread
                                && matches!(
                                    status,
                                    "completed" | "needs_attention" | "unknown" | "cancelled"
                                )
                            {
                                ack_id = Some(text(&occ, "id").to_owned());
                            }
                            s.log_occurrence = Some(occ);
                        }
                        if let Some(next_seq) = data["next_sequence"].as_i64() {
                            s.log_next_sequence = s.log_next_sequence.max(next_seq);
                        }
                        if let Some(events) = data["events"].as_array() {
                            for event in events {
                                let seq = event["sequence"].as_i64().unwrap_or(0);
                                if seq > 0
                                    && s.log_events
                                        .iter()
                                        .any(|existing| existing["sequence"].as_i64() == Some(seq))
                                {
                                    continue;
                                }
                                s.log_events.push(event.clone());
                            }
                            if s.log_events.len() > MAX_LOG_EVENTS {
                                let drop_count = s.log_events.len() - MAX_LOG_EVENTS;
                                s.log_events.drain(..drop_count);
                            }
                        }
                    }
                    Ok(envelope) => {
                        if !poll {
                            s.log_error = Some(tr!(
                                "deerflow.schedules.log_load_failed",
                                error = text(&envelope, "error")
                            ));
                        }
                    }
                    Err(error) => {
                        if !poll {
                            s.log_error = Some(tr!(
                                "deerflow.schedules.log_load_failed",
                                error = error
                            ));
                        }
                    }
                }
                cx.notify();
                if let Some(id) = ack_id {
                    this.schedule_ack_occurrence(id, cx);
                }
            });
        })
        .detach();
    }

    fn schedule_open_session(
        &mut self,
        task_id: &str,
        entry_id: &str,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.schedule_page.busy() {
            return;
        }
        let s = &self.schedule_page;
        let item = s.item(task_id);
        let entry = item
            .filter(|it| text(&it["last"], "id") == entry_id)
            .map(|it| &it["last"])
            .or_else(|| {
                (s.history_id == task_id)
                    .then(|| s.history.iter().find(|entry| text(entry, "id") == entry_id))
                    .flatten()
            })
            .or_else(|| s.inbox.iter().find(|entry| text(entry, "id") == entry_id))
            .or_else(|| {
                s.log_occurrence
                    .as_ref()
                    .filter(|entry| text(entry, "id") == entry_id)
            });
        let Some(entry) = entry else {
            return;
        };
        if entry["outcome"]["status"] == "running" {
            self.schedule_page.error = Some(
                crate::i18n::label("deerflow.schedules.session_busy").into(),
            );
            cx.notify();
            return;
        }
        let id = text(&entry["outcome"], "session_id");
        if id.is_empty() {
            return;
        }
        let timestamp = chrono::DateTime::parse_from_rfc3339(text(entry, "due"))
            .ok()
            .map(|v| v.timestamp().max(0) as u64)
            .unwrap_or(0);
        let display_name = item
            .map(|it| text(&it["spec"], "name"))
            .filter(|name| !name.is_empty())
            .unwrap_or_else(|| text(entry, "schedule_name"));
        let workspace = item
            .map(|it| text(&it["spec"], "workspace"))
            .unwrap_or("");
        let summary = ProviderSessionSummary {
            cursor: ProviderResumeCursor::DeerFlow {
                session_id: id.into(),
            },
            title: tr!("deerflow.schedules.chat", name = display_name),
            cwd: PathBuf::from(workspace),
            created_at: timestamp,
            updated_at: timestamp,
        };
        if let Some(local_id) = self.session_for_native(id) {
            self.select_session(local_id, cx);
            window.focus(&self.composer_focus(cx), cx);
            self.open_deerflow_tasks(cx);
            return;
        }
        let mode = item
            .and_then(|it| RuntimeMode::from_deerflow_approval(text(&it["spec"], "approval")))
            .unwrap_or_default();
        self.schedule_page.opening_session = true;
        let instance = self.schedule_page.instance.clone();
        let history_id = self.schedule_page.history_id.clone();
        let fetch = self
            .store
            .provider_session_history(summary.cursor.clone(), summary.cwd.clone());
        let handle = window.window_handle();
        cx.notify();
        cx.spawn(async move |this, cx| {
            let result = cx.background_executor().spawn(async move { fetch() }).await;
            let _ = handle.update(cx, |_, window, cx| {
                let _ = this.update(cx, |this, cx| {
                    this.schedule_page.opening_session = false;
                    cx.notify();
                    if !this.viewing_schedules()
                        || this.schedule_page.instance != instance
                        || this.schedule_page.history_id != history_id
                    {
                        return;
                    }
                    match result {
                        Ok(history) => {
                            let existing = this
                                .state
                                .sessions
                                .iter()
                                .any(|s| s.provider_cursor.as_ref() == Some(&summary.cursor));
                            let id = this.import_provider_session(summary, history, window, cx);
                            if !existing && let Some(session) = this.state.session_mut(id) {
                                session.runtime_mode = mode;
                            }
                            this.open_deerflow_tasks(cx);
                        }
                        Err(error) => {
                            this.schedule_page.error = Some(tr!("deerflow.schedules.open_failed", error = error));
                            cx.notify();
                        }
                    }
                });
            });
        })
        .detach();
    }
}

fn apply_live_progress_event(
    items: &mut [Value],
    inbox: &mut [Value],
    log_occurrence: &mut Option<Value>,
    event: &Value,
) -> bool {
    let occ_id = text(event, "occurrence_id");
    if occ_id.is_empty() {
        return false;
    }
    let phase = text(event, "phase");
    let current_tool = text(event, "current_tool");
    let tool_calls = event["tool_calls"].as_u64();
    let mut updated = false;
    let mut patch_occ = |occ: &mut Value| {
        if text(occ, "id") != occ_id {
            return;
        }
        if !phase.is_empty() {
            occ["progress_phase"] = json!(phase);
        }
        occ["current_tool"] = json!(current_tool);
        if let Some(calls) = tool_calls {
            occ["outcome"]["tool_calls"] = json!(calls);
        }
        updated = true;
    };
    for item in items.iter_mut() {
        if item["last"].is_object() {
            patch_occ(&mut item["last"]);
        }
    }
    for occ in inbox.iter_mut() {
        patch_occ(occ);
    }
    if let Some(occ) = log_occurrence.as_mut() {
        patch_occ(occ);
    }
    updated
}

fn append_live_log_event(
    log_events: &mut Vec<Value>,
    log_next_sequence: &mut i64,
    ev: Value,
) -> bool {
    let seq = ev["sequence"].as_i64().unwrap_or(0);
    if seq > 0 && log_events.iter().any(|existing| existing["sequence"].as_i64() == Some(seq)) {
        return false;
    }
    if seq > *log_next_sequence {
        *log_next_sequence = seq;
    }
    log_events.push(ev);
    if log_events.len() > MAX_LOG_EVENTS {
        let drop_count = log_events.len() - MAX_LOG_EVENTS;
        log_events.drain(..drop_count);
    }
    true
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reused_schedule_only_offers_approvals_for_an_identified_execution() {
        let mut entry = json!({
            "id":"o2","outcome":{"status":"needs_attention"},
            "execution_version":3,"pending_approvals":[{"id":"intent"}]
        });
        assert_eq!(inline_approvals(&entry).unwrap().1, 3);
        for (field, value) in [("id", json!("")), ("execution_version", json!(0)),
                               ("pending_approvals", json!([{"id":""}]))] {
            let mut invalid = entry.clone();
            invalid[field] = value;
            assert!(inline_approvals(&invalid).is_none());
        }
        entry["outcome"]["attention_reason"] = json!("unverified_execution");
        assert!(inline_approvals(&entry).is_none());
        entry["outcome"] = json!({"status":"skipped","attention_reason":"previous_run_waiting"});
        assert!(inline_approvals(&entry).is_none());
        assert_ne!(occurrence_label(&entry), outcome_label("skipped"));
        assert!(attention_reason_label("previous_run_waiting").is_none());
    }

    #[test]
    fn schedule_list_tracks_a_moved_draft_and_clamps_after_deletion() {
        let mut items = vec![json!({"spec":{"id":"other"}}); PAGE_SIZE];
        items.push(json!({"spec":{"id":"editing"}}));
        assert_eq!(schedule_list_page(&items, 0, Some("editing")), 1);
        assert_eq!(schedule_list_page(&items, 0, None), 0);
        items.rotate_right(1);
        assert_eq!(schedule_list_page(&items, 1, Some("editing")), 0);
        items.remove(0);
        assert_eq!(schedule_list_page(&items, 1, Some("editing")), 0);
        assert_eq!(schedule_list_page(&[], 1, None), 0);
    }

    #[test]
    fn deerflow_schedule_notification_is_separate_from_execution() {
        assert_eq!(notification_label("unknown"), crate::i18n::label("deerflow.schedules.delivery_unknown"));
        assert_eq!(notification_label("delivered"), crate::i18n::label("deerflow.schedules.delivered"));
        assert_eq!(notification_label("sent"), crate::i18n::label("deerflow.schedules.delivered"));
        assert_eq!(notification_label("blocked"), crate::i18n::label("deerflow.schedules.permission_changed"));
        for status in [
            "permission_denied",
            "reply_unavailable",
            "rate_limited",
            "invalid_credentials",
            "send_rejected",
        ] {
            assert_ne!(notification_label(status), crate::i18n::label("deerflow.schedules.no_record"), "{status}");
        }
        assert_eq!(outcome_label("completed"), crate::i18n::label("deerflow.tasks.completed"));
    }

    #[test]
    fn deerflow_schedule_reliability_states_have_labels() {
        for status in [
            "suppressed",
            "enqueue_failed",
            "rate_limited",
            "send_failed",
            "reply_unavailable",
        ] {
            assert_ne!(notification_label(status), crate::i18n::label("deerflow.schedules.no_record"), "{status}");
            assert!(!notification_label(status).contains(crate::i18n::label("deerflow.channels.feishu")), "{status}");
        }
        assert_eq!(
            outcome_label("skipped"),
            crate::i18n::label("deerflow.schedules.missed")
        );
        assert_eq!(
            occurrence_label(&json!({"trigger":"manual","outcome":{"status":"completed"}})),
            "Completed (manual run)"
        );
        assert_eq!(
            occurrence_label(&json!({"outcome":{"status":"needs_attention"}})),
            crate::i18n::label("deerflow.schedules.needs_action")
        );
        assert_eq!(
            plan_label(&json!({"paused":true,"pause_reason":"invalid_spec"})),
            crate::i18n::label("deerflow.schedules.unreadable")
        );
        assert_eq!(notify_when_label(&json!({"channel":"feishu"})), crate::i18n::label("deerflow.schedules.always"));
        assert_eq!(
            notify_when_label(&json!({"when":"failure"})),
            crate::i18n::label("deerflow.schedules.failures_only")
        );
        assert_eq!(
            notify_when_label(&json!({"when":"changed"})),
            crate::i18n::label("deerflow.schedules.changes")
        );
        assert_eq!(failure_streak(&json!({"consecutive_failures":0})), None);
        assert_eq!(failure_streak(&json!({})), None);
        assert_eq!(
            failure_streak(&json!({"consecutive_failures":2})).as_deref(),
            Some("Consecutive failures · 2 (pauses automatically at the limit)")
        );
    }

    #[test]
    fn deerflow_schedule_timing_contains_no_permission_or_task_fields() {
        assert_eq!(
            timing_payload("interval", " 60 ", "Asia/Shanghai").unwrap(),
            json!({"kind":"interval","every_seconds":60,"timezone":"Asia/Shanghai"})
        );
        assert!(timing_payload("interval", "59", "UTC").is_err());
        assert!(timing_payload("once", "2026-12-01T09:00:00", "Asia/Shanghai").is_err());
        assert!(timing_payload("once", "2026-12-01T09:00:00+08:00", "Asia/Shanghai").is_ok());
        assert!(timing_payload("cron", "0 9 * * 1-5", "UTC").is_ok());
        assert!(timing_payload("cron", "TZ=UTC 0 9 * * *", "UTC").is_err());
        assert!(timing_payload("cron", "* * * * * *", "UTC").is_err());
    }

    #[test]
    fn deerflow_schedule_guard_rejects_changed_deleted_and_restarted_tasks() {
        let item = json!({"spec":{"id":"task"},"revision":2});
        let guard = Guard::from_item(&item, "daemon-a");
        assert!(guard.matches(&[item.clone()], "daemon-a"));
        assert!(!guard.matches(&[item], "daemon-b"));
        assert!(!guard.matches(&[], "daemon-a"));
        assert!(!guard.matches(&[json!({"spec":{"id":"task"},"revision":3})], "daemon-a"));
        for mode in ["ask", "auto", "full_access"] {
            assert_eq!(
                guard.approval_request(mode),
                json!({"operation":"schedule.update","id":"task","expected_revision":2,
                    "expected_instance_id":"daemon-a","patch":{"approval":mode}})
            );
        }
        assert_eq!(
            guard.request("schedule.delete"),
            json!({"operation":"schedule.delete","id":"task","expected_revision":2,"expected_instance_id":"daemon-a"})
        );
    }

    #[test]
    fn deerflow_schedule_actions_supersede_polls() {
        let mut requests = Requests::default();
        let poll = requests.begin(true).unwrap();
        let action = requests.begin(false).unwrap();
        assert!(requests.begin(true).is_none());
        assert!(requests.begin(false).is_none());
        assert!(!requests.finish(true, poll));
        assert!(requests.finish(false, action));
        assert!(requests.begin(true).is_some());
    }

    #[test]
    fn deerflow_schedule_action_readback_does_not_wait_for_stale_poll() {
        let mut requests = Requests::default();
        let stale = requests.begin(true).unwrap();
        let action = requests.begin(false).unwrap();
        assert!(requests.finish(false, action));
        let readback = requests.begin(true).unwrap();
        assert!(!requests.finish(true, stale));
        assert!(requests.finish(true, readback));
    }

    #[test]
    fn deerflow_schedule_labels_do_not_confuse_plan_and_execution() {
        let item =
            json!({"spec":{"kind":"interval"},"paused":true,"pause_reason":"manual","active":true});
        assert_eq!(plan_label(&item), crate::i18n::label("deerflow.tasks.paused"));
        assert_eq!(outcome_label("running"), crate::i18n::label("deerflow.tasks.running"));
        assert!(!ended_once(&item));
        assert_eq!(permission_label("ask"), "Ask");
        assert_eq!(permission_label("auto"), "Auto");
        assert_eq!(
            permission_label(""),
            crate::i18n::label("deerflow.schedules.permission_unknown")
        );
        assert_eq!(permission_label("full_access"), "Full Access");
        assert_eq!(
            plan_label(&json!({"paused":true,"pause_reason":"exhausted","active":true})),
            crate::i18n::label("deerflow.schedules.once_triggered")
        );
    }

    #[test]
    fn deerflow_schedule_generic_errors_require_readback_not_retry() {
        assert!(known_rejection(&json!({"code":"conflict"})));
        assert!(known_rejection(&json!({"code":"instance_mismatch"})));
        assert!(!known_rejection(&json!({"code":"operation_failed"})));
        assert!(!known_rejection(&Value::Null));
    }

    #[test]
    fn deerflow_schedule_localizes_only_the_service_envelope() {
        use crate::i18n::{AppLanguage, set_language};
        if !crate::app::tests::locale_test_child() {
            return;
        }
        let mut delivery: DesktopScheduleDelivery = serde_json::from_value(json!({
            "id":"one", "schedule_name":"构建巡检", "run_session_id":"run-1",
            "status":"needs_attention", "trigger":"manual",
            "text":"定时任务（手动运行）「构建巡检」需要处理\n\n用户结果 / user output\n\n会话：run-1"
        })).unwrap();
        for (language, title, footer, team, channel) in [
            (AppLanguage::SimplifiedChinese, "定时任务（手动运行）「构建巡检」需要处理", "会话：run-1", "等待审批", "飞书发送频率受限，回复未送达"),
            (AppLanguage::English, "Scheduled task (manual run) “构建巡检” · Needs attention", "Chat · run-1", "Waiting for approval", "Feishu rate limit reached. Reply not delivered."),
        ] {
            set_language(language);
            assert_eq!(schedule_notification_title(&delivery), title);
            assert_eq!(schedule_delivery_body(&delivery), format!("用户结果 / user output\n\n{footer}"));
            assert_eq!(crate::app::team::view::job_status_label("waiting_approval"), team);
            assert_eq!(crate::app::channels::delivery_status_label("rate_limited"), Some(channel));
        }
        delivery.text = "定时任务是用户输入的一部分\n\nkeep me".into();
        assert_eq!(schedule_delivery_body(&delivery), delivery.text);
    }

    #[test]
    fn desktop_schedule_delivery_id_formatting_and_preview() {
        let id_a1 = schedule_delivery_message_id("occ-123");
        let id_a2 = schedule_delivery_message_id("occ-123");
        let id_b = schedule_delivery_message_id("occ-456");
        assert_eq!(id_a1, id_a2);
        assert_ne!(id_a1, id_b);
        assert_eq!(notify_channel_label("desktop"), crate::i18n::label("deerflow.schedules.desktop"));
        assert_eq!(notify_channel_label("wechat"), "wechat");

        let delivery = DesktopScheduleDelivery {
            id: "occ-123".into(),
            schedule_id: "sched-1".into(),
            schedule_name: "构建巡检".into(),
            workspace: "D:/repo".into(),
            source_session_id: "sess-1".into(),
            target_route: "origin".into(),
            run_session_id: "run-1".into(),
            status: "completed".into(),
            trigger: String::new(),
            due: "2026-12-14T09:00:00+08:00".into(),
            text: "定时任务「构建巡检」已完成\n\n- 单元测试通过\n- 无新增警告".into(),
            created_ms: 1_797_210_000_000,
        };
        assert_eq!(
            schedule_notification_title(&delivery),
            "Scheduled task “构建巡检” · Completed"
        );
        let formatted = format_desktop_schedule_message(&delivery);
        assert!(formatted.starts_with("**Scheduled task “构建巡检” · Completed** · "));
        assert!(formatted.contains("- 单元测试通过\n- 无新增警告"));
        assert_eq!(formatted.matches("Scheduled task “构建巡检” · Completed").count(), 1);
        assert_eq!(
            schedule_notification_preview(&delivery),
            "- 单元测试通过 - 无新增警告"
        );

        let manual_attention = DesktopScheduleDelivery {
            status: "needs_attention".into(),
            trigger: "manual".into(),
            text: "定时任务（手动运行）「构建巡检」需要处理".into(),
            ..delivery.clone()
        };
        assert_eq!(
            schedule_notification_title(&manual_attention),
            "Scheduled task (manual run) “构建巡检” · Needs attention"
        );
        assert!(
            schedule_notification_preview(&manual_attention).contains("needs attention")
        );

        let cancelled = DesktopScheduleDelivery {
            status: "cancelled".into(),
            trigger: "manual".into(),
            text: "定时任务（手动运行）「构建巡检」已取消\n\nExecution cancelled by user.".into(),
            ..delivery.clone()
        };
        assert_eq!(outcome_label("cancelled"), crate::i18n::label("deerflow.schedules.cancelled"));
        assert_eq!(schedule_delivery_body(&cancelled), "Execution cancelled by user.");

        let long_delivery = DesktopScheduleDelivery {
            text: format!("定时任务「构建巡检」已完成\n\n{}", "测".repeat(200)),
            ..delivery
        };
        let preview = schedule_notification_preview(&long_delivery);
        assert!(preview.ends_with('…'));
        assert_eq!(preview.chars().count(), 141);
    }

    #[test]
    fn bot_current_labels_attention_reasons_and_unread_count() {
        let bot_notify = json!({"channel": "desktop", "conversation": "bot_current"});
        assert!(is_bot_current_notify(&bot_notify));
        assert_eq!(
            notify_destination_label(&bot_notify),
            crate::i18n::label("deerflow.schedules.bot_current")
        );
        assert!(!is_bot_current_notify(&json!({"channel": "desktop", "conversation": "sess-1"})));

        assert!(
            attention_reason_label("permission_required:bash,write_file")
                .unwrap()
                .contains("bash,write_file")
        );
        assert!(attention_reason_label("waiting_tasks").is_some());
        assert!(attention_reason_label("cancelled").is_some());
        assert_eq!(attention_reason_label(""), None);

        assert_eq!(format_elapsed_ms(1_000, 15_000), "14s");
        assert_eq!(format_elapsed_ms(1_000, 126_000), "2m 05s");

        let mut inbox = ScheduleNotificationInbox::default();
        inbox.set_server_unread(3);
        assert_eq!(inbox.unread_badge_count(), 3);
        inbox.unread_fallback = 5;
        assert_eq!(inbox.unread_badge_count(), 5);
        inbox.clear_unread_fallback();
        assert_eq!(inbox.unread_badge_count(), 3);

        assert_eq!(
            progress_phase_label("waiting_tasks", ""),
            crate::i18n::label("deerflow.schedules.phase_waiting_tasks")
        );
        assert_eq!(
            inbox_triage_bucket(&json!({"outcome":{"status":"running"}})),
            "running"
        );
        assert_eq!(
            inbox_triage_bucket(&json!({"triage_state":"needs_attention","outcome":{"status":"needs_attention"}})),
            "needs_attention"
        );
        assert_eq!(
            inbox_triage_bucket(&json!({"triage_state":"auto_archived","outcome":{"status":"completed"}})),
            "auto_archived"
        );
        assert_eq!(
            inbox_triage_bucket(&json!({"read":true,"outcome":{"status":"completed"}})),
            "archived"
        );
        let draft = schedule_followup_draft("Nightly CI", "completed", "All 42 tests passed.");
        assert!(draft.contains("Nightly CI"));
        assert!(draft.contains("All 42 tests passed."));

        // Live occurrence_progress updates plan card, inbox card, and open log occurrence in-place.
        let mut items = vec![json!({"spec":{"id":"s1"},"last":{"id":"o1","progress_phase":"starting","current_tool":"","outcome":{"tool_calls":0}}})];
        let mut inbox_items = vec![json!({"id":"o1","progress_phase":"starting","current_tool":"","outcome":{"tool_calls":0}})];
        let mut log_occ = Some(json!({"id":"o1","progress_phase":"starting","current_tool":"","outcome":{"tool_calls":0}}));
        let progress = json!({"kind":"occurrence_progress","occurrence_id":"o1","phase":"tool","current_tool":"bash","tool_calls":3});
        assert!(apply_live_progress_event(&mut items, &mut inbox_items, &mut log_occ, &progress));
        assert_eq!(items[0]["last"]["progress_phase"], "tool");
        assert_eq!(items[0]["last"]["current_tool"], "bash");
        assert_eq!(items[0]["last"]["outcome"]["tool_calls"], 3);
        assert_eq!(inbox_items[0]["current_tool"], "bash");
        assert_eq!(log_occ.as_ref().unwrap()["outcome"]["tool_calls"], 3);

        // Live occurrence_event deduplicates by sequence and tracks high-water mark.
        let mut log_events = vec![];
        let mut next_seq = 0;
        assert!(append_live_log_event(&mut log_events, &mut next_seq, json!({"sequence":5,"kind":"tool_start","tool_name":"bash"})));
        assert!(!append_live_log_event(&mut log_events, &mut next_seq, json!({"sequence":5,"kind":"tool_start","tool_name":"bash"})));
        assert!(append_live_log_event(&mut log_events, &mut next_seq, json!({"sequence":6,"kind":"text_delta","text":"ok"})));
        assert_eq!(log_events.len(), 2);
        assert_eq!(next_seq, 6);
    }
}
