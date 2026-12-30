//! One bounded snapshot per Bot. Foreground display filtering is local and
//! never acknowledges a permission, task or delivery on the server.
use super::*;
use crate::app::{deerflow_tasks::task_button, schedules::notification_label};
use crate::i18n::label;
use serde::Deserialize;

#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn clicks_share_a_read_and_changes_supersede_it_once() {
        let mut today = Today::default();
        assert!(today.queue_change());
        assert!(!today.queue_change());
        let first = today.begin_read().unwrap();
        assert!(!today.queued);
        assert!(today.begin_read().is_none());
        assert!(!today.again);
        today.days = 3;
        assert!(!today.queue_change());
        today.days = 7;
        assert!(!today.queue_change());
        assert!(today.begin_read().is_none());
        assert_eq!(today.finish_read(first), Some(false));
        let next = today.begin_read().unwrap();
        assert_eq!(today.selected_days(), 7);
        assert_eq!(today.finish_read(first), None);
        assert_eq!(today.finish_read(next), Some(true));
        assert!(today.loading.is_none() && !today.again);
    }

    #[cfg(target_os = "windows")]
    impl Waku {
        pub(in crate::app::bot) fn test_open_today(&mut self, cx: &mut Context<Self>) {
            let value = self
                .bot
                .today
                .reminder(None)
                .expect("explicit open shows unresolved work");
            self.dismiss_today(value, cx);
            self.open_right_panel_surface(RightPanelSurface::BotToday, cx);
            self.request_today(cx);
            self.invalidate_bot_today("native", cx);
            self.invalidate_bot_today("foreign", cx);
        }
        pub(in crate::app::bot) fn test_navigate_today(
            &mut self,
            window: &mut Window,
            cx: &mut Context<Self>,
        ) {
            assert!(self.bot.today.reminder(None).is_none());
            assert!(self.bot.today.loading.is_none());
            assert_eq!(
                waku_client::persistence::load_bot_reminder(),
                self.bot.today.dismissed
            );
            let item = self.bot.today.view.as_ref().unwrap().items[0].clone();
            assert_eq!(item.source_session_id, "native");
            self.open_today_item(item, window, cx);
        }
    }

    #[test]
    fn only_the_visible_foreground_approval_is_filtered() {
        let key = "111111111111111111111111";
        let other = "222222222222222222222222";
        let item = |source: &str, kind: &str, status: &str| {
            json!({
                "source_session_id":source,"kind":kind,"group":"attention","status":status,
                "at":"2026-12-28T08:42:01Z","root_id":"r","node_id":"root/r"
            })
        };
        let mut t = Today {
            opened:true,
            view:Some(serde_json::from_value(json!({
                "revision":3,"day":"2026-12-28","generated_at":"2026-12-28T08:42:01Z","timezone":"UTC",
                "partial":false,"reminder_key":key,
                "items":[item("main","foreground","approval")]
            })).unwrap()),
            ..Default::default()
        };
        assert_eq!(t.attention_count(Some("main")), (0, false));
        assert!(t.reminder(Some("main")).is_none());
        assert_eq!(t.reminder(None).unwrap()[1], key);
        let view = t.view.as_mut().unwrap();
        view.other_reminder_key = other.into();
        for i in [
            item("main", "background", "approval"),
            item("past", "foreground", "approval"),
            item("main", "foreground", "blocked"),
            item("main", "schedule", "needs_attention"),
        ] {
            view.items.push(serde_json::from_value(i).unwrap());
        }
        assert_eq!(t.attention_count(Some("main")), (4, false));
        assert_eq!(t.attention_count(None), (5, false));
        assert_eq!(t.reminder(Some("main")).unwrap()[1], other);
        t.dismissed = t.reminder(Some("main"));
        assert_eq!(t.reminder(None).unwrap()[1], key);
        t.view
            .as_mut()
            .unwrap()
            .clear_foreground_approval("main", true);
        assert_eq!(t.attention_count(None), (4, false));
        assert!(
            t.reminder(None).is_none(),
            "a resolved dialog re-armed unrelated reminders"
        );
    }

    #[test]
    fn today_requires_exact_scope_and_manual_open() {
        let home=Home::from_envelope(&json!({"ok":true,"runtime":{"instance_id":"host"},"data":{
            "main_session_id":"main","state":"ready","revision":3,"today_supported":true,"past_sessions":[{"session_id":"past"}]
        }})).unwrap();
        let mut snapshot=serde_json::from_value::<Snapshot>(json!({
            "revision":3,"day":"2026-12-27","generated_at":"2026-12-27T12:00:00Z","timezone":"UTC",
            "partial":false,"reminder_key":"012345678901234567890123",
            "items":[{"kind":"schedule","source_session_id":"past","schedule_id":"plan","occurrence_id":"once",
                "group":"attention","status":"unknown","at":"2026-12-27T11:00:00Z"}]
        })).unwrap();
        assert!(snapshot.accept(&home));
        snapshot.revision += 1;
        assert!(!snapshot.accept(&home));
        snapshot.revision -= 1;
        snapshot.items[0].source_session_id = "other".into();
        assert!(!snapshot.accept(&home));
        snapshot.items[0].source_session_id = "main".into();
        let mut t = Today {
            view: Some(snapshot),
            ..Default::default()
        };
        assert!(t.reminder(None).is_none());
        t.opened = true;
        t.dismissed = t.reminder(None);
        assert!(t.dismissed.is_some() && t.reminder(None).is_none());
        t.view.as_mut().unwrap().day = "2026-12-28".into();
        assert!(t.reminder(None).is_some());
        t.dismissed = t.reminder(None);
        t.view.as_mut().unwrap().reminder_key = "aaaaaaaaaaaaaaaaaaaaaaaa".into();
        assert!(t.reminder(None).is_some());
        t.view.as_mut().unwrap().items[0].group = "active".into();
        assert!(t.reminder(None).is_none());
        assert_eq!(t.attention_count(None), (0, false));
        t.view.as_mut().unwrap().items[0].group = "attention".into();
        assert_eq!(t.attention_count(None), (1, false));
        t.leave();
        assert!(!t.opened);

        let pref = waku_client::persistence::BotNotificationPreference {
            system_approvals: true,
            system_failures: true,
            quiet_hours_enabled: true,
            quiet_start_hour: 22,
            quiet_end_hour: 8,
        };
        assert!(pref.in_quiet_hours(23));
        assert!(pref.in_quiet_hours(7));
        assert!(!pref.in_quiet_hours(8));
        assert!(!pref.in_quiet_hours(14));
    }
}

#[derive(Clone, Debug, Deserialize)]
pub(super) struct Item {
    pub(super) kind: String,
    pub(super) source_session_id: String,
    #[serde(default)]
    pub(super) schedule_id: String,
    #[serde(default)]
    pub(super) occurrence_id: String,
    #[serde(default)]
    root_id: String,
    #[serde(default)]
    node_id: String,
    #[serde(default)]
    title: String,
    #[serde(default)]
    summary: String,
    #[serde(default)]
    failure_kind: String,
    #[serde(default)]
    retries: u32,
    group: String,
    status: String,
    #[serde(default)]
    delivery: String,
    at: String,
}

impl Item {
    fn is_foreground_approval(&self, session: Option<&str>) -> bool {
        self.kind == "foreground"
            && self.group == "attention"
            && self.status == "approval"
            && session == Some(self.source_session_id.as_str())
    }

    pub(super) fn belongs_to(&self, home: &Home) -> bool {
        let id = &self.source_session_id;
        home.native.is_some()
            && (home.native.as_ref() == Some(id) || home.previous(id).is_some())
            && match self.kind.as_str() {
                "schedule" => !self.schedule_id.is_empty() && !self.occurrence_id.is_empty(),
                "background" | "foreground" => !self.root_id.is_empty() && !self.node_id.is_empty(),
                _ => false,
            }
    }

    fn display_title(&self) -> &str {
        if !self.title.is_empty() {
            return &self.title;
        }
        label(match self.kind.as_str() {
            "schedule" => "bot.today_schedule",
            "foreground" => "bot.today_foreground",
            _ => "bot.today_background",
        })
    }

    fn detail(&self, history: bool) -> String {
        let state = label(match self.status.as_str() {
            "approval" => "bot.today_approval",
            "running" => "bot.today_running",
            "pending" => "bot.today_pending",
            "task_wait" => "bot.today_wait",
            "cancelled_roles" => "bot.today_cancelled_roles",
            "suspended" => "bot.today_suspended",
            "blocked" => "bot.today_blocked",
            "unknown" | "needs_attention" | "waiting_input" => "bot.today_unknown",
            "failed" => "bot.today_failed",
            "completed" => "bot.today_done",
            "canceled" | "cancelled" => "bot.today_cancelled",
            "skipped" => "bot.today_skipped",
            _ => "bot.today_refresh_needed",
        });
        let mut parts = vec![state.to_owned()];
        if !self.failure_kind.is_empty() {
            let reason = match self.failure_kind.as_str() {
                "quota" => label("bot.today_fail_quota"),
                "rate_limit" => label("bot.today_fail_rate_limit"),
                "auth" => label("bot.today_fail_auth"),
                "network" => label("bot.today_fail_network"),
                "overloaded" => label("bot.today_fail_overloaded"),
                "budget" => label("bot.today_fail_budget"),
                "cancelled" => label("bot.today_fail_cancelled"),
                _ => "",
            };
            if !reason.is_empty() {
                if self.retries > 0 {
                    parts.push(tr!(
                        "bot.today_fail_retries",
                        reason = reason,
                        count = self.retries
                    ));
                } else {
                    parts.push(reason.to_owned());
                }
            }
        }
        if history {
            parts.push(tr!("bot.history"))
        }
        let at = local_time(&self.at);
        parts.push(if self.kind == "schedule" {
            tr!("bot.today_due", time = at)
        } else {
            at
        });
        if !self.delivery.is_empty() {
            parts.push(notification_label(&self.delivery).into())
        }
        parts.join(" · ")
    }
}

fn local_time(raw: &str) -> String {
    chrono::DateTime::parse_from_rfc3339(raw)
        .map(|v| {
            v.with_timezone(&chrono::Local)
                .format("%m-%d %H:%M")
                .to_string()
        })
        .unwrap_or_else(|_| "–".into())
}

#[derive(Debug, Deserialize)]
struct Snapshot {
    revision: u64,
    day: String,
    generated_at: String,
    timezone: String,
    items: Vec<Item>,
    partial: bool,
    #[serde(default)]
    reminder_key: String,
    #[serde(default)]
    other_reminder_key: String,
}

impl Snapshot {
    fn accept(&self, home: &Home) -> bool {
        self.revision == home.revision
            && self.items.len() <= 50
            && self.items.iter().all(|i| i.belongs_to(home))
    }
    fn reminder(&self, hidden: Option<&str>) -> Option<[String; 2]> {
        if !self
            .items
            .iter()
            .any(|i| i.group == "attention" && !i.is_foreground_approval(hidden))
        {
            return None;
        }
        // Use the server's identity for the remaining set. Resolving the
        // foreground dialog must not re-arm an unrelated, dismissed reminder.
        let key = if hidden.is_some()
            && !self.other_reminder_key.is_empty()
            && self.items.iter().any(|i| i.is_foreground_approval(hidden))
        {
            &self.other_reminder_key
        } else {
            &self.reminder_key
        };
        (key.len() == 24 && key.bytes().all(|b| b.is_ascii_hexdigit()))
            .then(|| [self.day.clone(), key.clone()])
    }

    fn clear_foreground_approval(&mut self, native: &str, current: bool) {
        let before = self.items.len();
        self.items
            .retain(|i| !i.is_foreground_approval(Some(native)));
        if self.items.len() != before && current {
            self.reminder_key = std::mem::take(&mut self.other_reminder_key);
        }
    }
}

#[derive(Default)]
pub(super) struct Today {
    view: Option<Snapshot>,
    days: u8,
    loading: Option<Uuid>,
    queued: bool,
    again: bool,
    recheck_on_switch: bool,
    settling: HashMap<String, Uuid>,
    failed: bool,
    preference_loaded: bool,
    expanded: bool,
    opened: bool,
    dismissed: Option<[String; 2]>,
    notify_pref: waku_client::persistence::BotNotificationPreference,
    notified_baseline: bool,
    notified_key: Option<String>,
    pending: Option<(Uuid, Item)>,
}

impl Today {
    fn begin_read(&mut self) -> Option<Uuid> {
        if self.loading.is_some() {
            return None;
        }
        self.queued = false;
        let request = Uuid::new_v4();
        self.loading = Some(request);
        Some(request)
    }

    fn invalidate_read(&mut self) {
        self.again |= self.loading.is_some();
    }

    fn queue_change(&mut self) -> bool {
        if self.loading.is_some() {
            self.invalidate_read();
            return false;
        }
        !std::mem::replace(&mut self.queued, true)
    }

    // A connection reset can retire a request entirely. If a change arrived
    // during the read, skip its data and notifications and fetch once more.
    fn finish_read(&mut self, request: Uuid) -> Option<bool> {
        if self.loading != Some(request) {
            return None;
        }
        self.loading = None;
        Some(!std::mem::take(&mut self.again))
    }

    fn selected_days(&self) -> u8 {
        match self.days {
            3 | 7 => self.days,
            _ => 1,
        }
    }
    pub(super) fn leave(&mut self) {
        self.pending = None;
        self.recheck_on_switch |= self.opened;
        self.opened = false;
        // The snapshot belongs to all Bot topics. Leaving one chat must
        // not lose an update in flight for that chat or its siblings.
    }
    pub(super) fn reconcile(&mut self, home: &Home) {
        if !home.today_supported || self.view.as_ref().is_some_and(|v| !v.accept(home)) {
            self.view = None;
            self.notified_baseline = false;
            self.notified_key = None;
        }
    }
    pub(super) fn attention_count(&self, hidden: Option<&str>) -> (usize, bool) {
        let Some(view) = self.view.as_ref() else {
            return (0, false);
        };
        let count = view
            .items
            .iter()
            .filter(|i| i.group == "attention" && !i.is_foreground_approval(hidden))
            .count();
        (count, view.partial)
    }
    pub(super) fn system_notifications_enabled(&self) -> bool {
        self.notify_pref.system_approvals
    }
    fn reminder(&self, hidden: Option<&str>) -> Option<[String; 2]> {
        if !self.opened || self.failed {
            return None;
        }
        self.view
            .as_ref()?
            .reminder(hidden)
            .filter(|value| Some(value) != self.dismissed.as_ref())
    }
}

impl Waku {
    pub(in crate::app) fn visible_bot_approval(&self) -> Option<&str> {
        let home = self.bot.home.as_ref()?;
        let current = home.native.as_deref()?;
        if self.bot.today.settling.contains_key(current) {
            return Some(current);
        }
        self.visible_tool_approval()?;
        (native_id(self.selected_session()?) == Some(current)).then_some(current)
    }

    // The driver acknowledges delivery slightly before the backend commits
    // the grant. Drop earlier reads, remove only the resolved foreground row,
    // and reconcile once after the status notification's coalescing interval.
    pub(in crate::app) fn bot_permission_changed(
        &mut self,
        session: Uuid,
        resolved: bool,
        cx: &mut Context<Self>,
    ) {
        let Some(native) = self
            .state
            .sessions
            .iter()
            .find(|s| s.id == session && (self.bot.matches(s) || self.bot.history(s)))
            .and_then(native_id)
            .map(str::to_owned)
        else {
            return;
        };
        let current =
            self.bot.home.as_ref().and_then(|h| h.native.as_deref()) == Some(native.as_str());
        let t = &mut self.bot.today;
        // Do not allow a response started before a permission boundary
        // to overwrite the newer UI state.
        t.invalidate_read();
        if resolved {
            if let Some(view) = &mut t.view {
                view.clear_foreground_approval(&native, current);
            }
            let token = Uuid::new_v4();
            t.settling.insert(native.clone(), token);
            cx.spawn(async move |this, cx| {
                cx.background_executor()
                    .timer(Duration::from_millis(350))
                    .await;
                let _ = this.update(cx, |this, cx| {
                    if this.bot.today.settling.get(&native) == Some(&token) {
                        this.bot.today.settling.remove(&native);
                        this.invalidate_bot_today(&native, cx);
                    }
                });
            })
            .detach();
        } else {
            t.settling.remove(&native);
        }
        self.refresh_background_today(cx);
        cx.notify();
    }

    pub(in crate::app) fn refresh_settled_bot_turn(
        &mut self,
        session: Uuid,
        cx: &mut Context<Self>,
    ) {
        let Some(id) = self
            .state
            .sessions
            .iter()
            .find(|s| s.id == session)
            .and_then(native_id)
        else {
            return;
        };
        if self.bot.today.view.as_ref().is_some_and(|view| {
            view.items
                .iter()
                .any(|item| item.is_foreground_approval(Some(id)))
        }) {
            self.bot_permission_changed(session, true, cx);
        }
    }

    pub(in crate::app) fn bot_entered_main_session(&mut self) {
        self.bot.today.opened = true;
    }

    pub(super) fn open_today_summary(&mut self, cx: &mut Context<Self>) {
        self.bot.today.opened = true;
        self.refresh_visible_today(cx);
    }

    fn save_bot_notify_pref(
        &mut self,
        pref: waku_client::persistence::BotNotificationPreference,
        toast: Option<String>,
        cx: &mut Context<Self>,
    ) {
        self.bot.today.notify_pref = pref;
        self.bot.today.preference_loaded = true;
        if let Some(msg) = toast {
            self.show_toast(msg);
        }
        cx.notify();
        cx.spawn(async move |this, cx| {
            let saved = cx
                .background_executor()
                .spawn(async move {
                    waku_client::persistence::save_bot_notification_preference(&pref)
                })
                .await;
            if saved.is_err() {
                let _ = this.update(cx, |this, cx| {
                    this.show_toast(tr!("bot.today_save_failed"));
                    cx.notify();
                });
            }
        })
        .detach();
    }

    pub(super) fn toggle_bot_system_notifications(&mut self, cx: &mut Context<Self>) {
        let mut pref = self.bot.today.notify_pref;
        pref.system_approvals = !pref.system_approvals;
        let toast = if pref.system_approvals {
            tr!("bot.os_notify_enabled")
        } else {
            tr!("bot.os_notify_disabled")
        };
        self.save_bot_notify_pref(pref, Some(toast), cx);
    }

    fn toggle_bot_failure_notifications(&mut self, cx: &mut Context<Self>) {
        let mut pref = self.bot.today.notify_pref;
        pref.system_failures = !pref.system_failures;
        self.save_bot_notify_pref(pref, None, cx);
    }

    fn toggle_bot_quiet_hours(&mut self, cx: &mut Context<Self>) {
        let mut pref = self.bot.today.notify_pref;
        pref.quiet_hours_enabled = !pref.quiet_hours_enabled;
        self.save_bot_notify_pref(pref, None, cx);
    }

    fn cycle_bot_quiet_hours(&mut self, start: bool, cx: &mut Context<Self>) {
        let mut pref = self.bot.today.notify_pref;
        pref.quiet_hours_enabled = true;
        if start {
            pref.quiet_start_hour = (pref.quiet_start_hour + 1) % 24;
        } else {
            pref.quiet_end_hour = (pref.quiet_end_hour + 1) % 24;
        }
        self.save_bot_notify_pref(pref, None, cx);
    }

    fn set_today_days(&mut self, days: u8, cx: &mut Context<Self>) {
        if self.bot.today.selected_days() == days {
            return;
        }
        self.bot.today.days = days;
        self.refresh_background_today(cx);
        cx.notify();
    }

    pub(in crate::app) fn invalidate_bot_today(&mut self, native: &str, cx: &mut Context<Self>) {
        if self
            .bot
            .home
            .as_ref()
            .is_some_and(|h| h.today_supported && (h.native.as_deref() == Some(native) || h.previous(native).is_some()))
            && self.bot.today.queue_change()
        {
            // One event batch can include the active Bot and its previous
            // topic. Read their shared snapshot after the whole batch.
            let weak = cx.entity().downgrade();
            cx.defer(move |cx| {
                let _ = weak.update(cx, |this, cx| {
                    if std::mem::take(&mut this.bot.today.queued) {
                        this.request_today(cx);
                    }
                });
            });
        }
    }

    pub(super) fn refresh_background_today(&mut self, cx: &mut Context<Self>) {
        if self
            .bot
            .home
            .as_ref()
            .is_some_and(|h| h.today_supported && h.native.is_some())
        {
            self.bot.today.invalidate_read();
            self.request_today(cx);
        }
    }

    pub(in crate::app) fn refresh_visible_today(&mut self, cx: &mut Context<Self>) {
        if self.workspace_page == WorkspacePage::Chat
            && self.settings_page.is_none()
            && (self.bot.today.opened
                || self.right_panel_visible
                    && self.active_right_panel_surface() == Some(&RightPanelSurface::BotToday))
            && self
                .selected_session()
                .is_some_and(|s| self.bot.matches(s) || self.bot.draft == Some(s.id))
        {
            self.request_today(cx);
        }
    }

    fn request_today(&mut self, cx: &mut Context<Self>) {
        let Some(home) = self
            .bot
            .home
            .as_ref()
            .filter(|h| h.today_supported && h.native.is_some())
            .cloned()
        else {
            return;
        };
        if self.bot.writing || self.daemon.local_transport_unavailable() {
            return;
        }
        let Some(request) = self.bot.today.begin_read() else {
            return;
        };
        let client = self.daemon.client();
        let connection = client.connection_id();
        let mut input = json!({"operation":"personal.today","expected_instance_id":home.instance,"expected_revision":home.revision});
        let days = self.bot.today.selected_days();
        if days > 1 {
            input["days"] = json!(days);
        }
        let read_preference = !self.bot.today.preference_loaded;
        cx.spawn(async move |this, cx| {
            let (reply, dismissed, notify_pref) = cx
                .background_executor()
                .spawn(async move {
                    if let Ok(zone) = iana_time_zone::get_timezone() {
                        input["timezone"] = json!(zone)
                    }
                    let result = manage(&client, input);
                    let (dismissed, notify_pref) = if read_preference {
                        (
                            waku_client::persistence::load_bot_reminder(),
                            Some(waku_client::persistence::load_bot_notification_preference()),
                        )
                    } else {
                        (None, None)
                    };
                    (result, dismissed, notify_pref)
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let Some(current) = this.bot.today.finish_read(request) else {
                    return;
                };
                if connection != this.daemon.client().connection_id()
                    || !this.bot.home.as_ref().is_some_and(|h| home.same_binding(h))
                {
                    return;
                }
                if !current {
                    this.request_today(cx);
                    return;
                }
                let reply = reply.unwrap_or_default();
                let changed = matches!(
                    reply["code"].as_str(),
                    Some("revision_conflict" | "instance_mismatch")
                );
                let mut data =
                    if reply["ok"] == true && reply["runtime"]["instance_id"] == home.instance {
                        serde_json::from_value::<Snapshot>(reply["data"].clone())
                            .ok()
                            .filter(|s| this.bot.home.as_ref().is_some_and(|h| s.accept(h)))
                    } else {
                        None
                    };
                let bot_session_id = this.bot_session();
                let viewing_bot = cx.active_window().is_some()
                    && this.workspace_page == WorkspacePage::Chat
                    && this.settings_page.is_none()
                    && this
                        .selected_session()
                        .is_some_and(|s| this.bot.matches(s) || this.bot.draft == Some(s.id));
                let hidden = this.visible_bot_approval().map(str::to_owned);
                let t = &mut this.bot.today;
                if let Some(snapshot) = data.as_mut() {
                    for native in t.settling.keys() {
                        snapshot.clear_foreground_approval(
                            native,
                            home.native.as_ref() == Some(native),
                        );
                    }
                }
                t.failed = data.is_none();
                t.preference_loaded = true;
                if t.dismissed.is_none() {
                    t.dismissed = dismissed;
                }
                if let Some(pref) = notify_pref {
                    t.notify_pref = pref;
                }
                let mut os_notify_body: Option<String> = None;
                if let Some(ref snapshot) = data {
                    let has_approval = snapshot.items.iter().any(|i| {
                        i.group == "attention"
                            && i.status == "approval"
                            && !i.is_foreground_approval(hidden.as_deref())
                    });
                    let has_failure = snapshot.items.iter().any(|i| {
                        i.status == "failed"
                            && (i.group == "attention" || i.group == "result")
                    });
                    let next_key = if has_approval {
                        snapshot.reminder(hidden.as_deref()).map(|r| r[1].clone())
                    } else if has_failure && t.notify_pref.system_failures {
                        snapshot
                            .items
                            .iter()
                            .find(|i| i.status == "failed")
                            .map(|i| format!("fail:{}:{}", i.source_session_id, i.at))
                    } else {
                        None
                    };
                    if !t.notified_baseline {
                        t.notified_baseline = true;
                        t.notified_key = next_key;
                    } else if next_key.is_some() && next_key != t.notified_key {
                        t.notified_key = next_key;
                        let hour = chrono::Timelike::hour(&chrono::Local::now()) as u8;
                        if !t.notify_pref.in_quiet_hours(hour) && !viewing_bot {
                            if has_approval && t.notify_pref.system_approvals {
                                os_notify_body = Some(tr!("bot.os_approval_body"));
                            } else if has_failure && t.notify_pref.system_failures {
                                os_notify_body = Some(tr!("bot.os_failure_body"));
                            }
                        }
                    } else if next_key.is_none() {
                        t.notified_key = None;
                    }
                }
                if data.is_some() || changed {
                    t.view = data;
                }
                if let Some(body) = os_notify_body {
                    let tag = bot_session_id
                        .map(task_notification_tag)
                        .unwrap_or_else(|| "deerflow-bot-approval".into());
                    crate::platform::show_task_notification(
                        &tag,
                        &tr!("bot.title"),
                        &body,
                        cx,
                    );
                }
                if changed {
                    this.refresh_bot(cx);
                }
                cx.notify();
            });
        })
        .detach();
    }

    pub(super) fn goto_today_task(&mut self, id: Uuid, item: Item, cx: &mut Context<Self>) {
        self.bot.today.pending = Some((id, item));
        if self.state.selected_session == Some(id) {
            self.activate_today_target(id, cx)
        }
    }

    pub(in crate::app) fn activate_today_target(&mut self, id: Uuid, cx: &mut Context<Self>) {
        let recheck = std::mem::take(&mut self.bot.today.recheck_on_switch);
        let Some((expected, item)) = self.bot.today.pending.take() else {
            if recheck {
                self.refresh_background_today(cx);
            } else {
                self.refresh_visible_today(cx);
            }
            return;
        };
        if expected != id
            || self.selected_session().and_then(native_id) != Some(&item.source_session_id)
            || !self.bot.home.as_ref().is_some_and(|h| item.belongs_to(h))
        {
            self.show_toast(tr!("bot.conflict"));
            return;
        }
        if item.status == "approval" {
            if item.kind == "background" {
                self.locate_chat_approval(id, (item.root_id, item.node_id), cx);
            } else {
                // The chat owns both live foreground requests and recovery.
                self.maybe_refresh_deerflow_tasks(cx);
            }
        } else {
            self.open_external_task_detail(id, &(item.root_id, item.node_id), cx);
        }
    }

    fn open_today_item(&mut self, item: Item, window: &mut Window, cx: &mut Context<Self>) {
        if self.bot.opening || self.bot.writing {
            return;
        }
        self.bot.opening = true;
        self.bot_request(Action::Today(item, window.window_handle()), cx);
        cx.notify();
    }

    fn dismiss_today(&mut self, value: [String; 2], cx: &mut Context<Self>) {
        self.bot.today.dismissed = Some(value.clone());
        cx.notify();
        cx.spawn(async move |this, cx| {
            let saved = cx
                .background_executor()
                .spawn(async move { waku_client::persistence::save_bot_reminder(&value) })
                .await;
            if saved.is_err() {
                let _ = this.update(cx, |this, cx| {
                    this.show_toast(tr!("bot.today_save_failed"));
                    cx.notify()
                });
            }
        })
        .detach();
    }

    pub(in crate::app) fn bot_today_header(&self, cx: &mut Context<Self>) -> Option<Div> {
        self.bot
            .home
            .as_ref()
            .filter(|h| h.today_supported && h.native.is_some())?;
        let reminder = self.bot.today.reminder(self.visible_bot_approval());
        let theme = Theme::current(cx);
        let title = if reminder.is_some() {
            tr!("bot.today_prompt")
        } else {
            tr!("bot.today")
        };
        let entry = task_button("bot-today", title, false, cx, |this, _, cx| {
            this.open_right_panel_surface(RightPanelSurface::BotToday, cx);
            this.request_today(cx);
        })
        .when(reminder.is_some(), |s| {
            s.text_color(theme.accent).border_color(theme.accent)
        });
        Some(
            div()
                .flex_none()
                .flex()
                .items_center()
                .gap(px(3.))
                .child(entry)
                .when_some(reminder, |row, value| {
                    row.child(
                        task_button("bot-today-dismiss", "×", false, cx, move |this, _, cx| {
                            this.dismiss_today(value.clone(), cx)
                        })
                        .tooltip(Tooltip::text(tr!("bot.today_dismiss"))),
                    )
                }),
        )
    }

    pub(in crate::app) fn render_bot_today(&self, cx: &mut Context<Self>) -> AnyElement {
        let theme = Theme::current(cx);
        let t = &self.bot.today;
        let mut column = div()
            .id("bot-today-scroll")
            .size_full()
            .overflow_y_scroll()
            .flex()
            .flex_col()
            .p(px(14.))
            .gap(px(9.))
            .text_size(sp(13.))
            .text_color(theme.text);
        let Some(home) = self.bot.home.as_ref().filter(|h| {
            h.today_supported
                && self
                    .selected_session()
                    .is_some_and(|s| self.bot.matches(s) || self.bot.draft == Some(s.id))
        }) else {
            return column
                .child(tr!("bot.today_unavailable"))
                .into_any_element();
        };
        let updated = t
            .view
            .as_ref()
            .map(|v| format!("{} · {}", local_time(&v.generated_at), v.timezone))
            .unwrap_or_default();
        column = column.child(
            div()
                .flex_none()
                .flex()
                .items_center()
                .justify_between()
                .gap(px(6.))
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .text_color(theme.text_secondary)
                        .child(if updated.is_empty() {
                            tr!("bot.today")
                        } else {
                            tr!("bot.today_updated", time = updated)
                        }),
                )
                .child(task_button(
                    "today-refresh",
                    tr!("bot.today_refresh"),
                    false,
                    cx,
                    |this, _, cx| this.request_today(cx),
                )),
        );
        let selected_days = t.selected_days();
        let pref = t.notify_pref;
        let range_bar = div()
            .flex_none()
            .flex()
            .items_center()
            .justify_between()
            .gap(px(6.))
            .flex_wrap()
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(4.))
                    .child(
                        task_button("today-days-1", tr!("bot.today_range_1d"), false, cx, |this, _, cx| {
                            this.set_today_days(1, cx)
                        })
                        .when(selected_days == 1, |s| {
                            s.text_color(theme.accent).border_color(theme.accent)
                        }),
                    )
                    .child(
                        task_button("today-days-3", tr!("bot.today_range_3d"), false, cx, |this, _, cx| {
                            this.set_today_days(3, cx)
                        })
                        .when(selected_days == 3, |s| {
                            s.text_color(theme.accent).border_color(theme.accent)
                        }),
                    )
                    .child(
                        task_button("today-days-7", tr!("bot.today_range_7d"), false, cx, |this, _, cx| {
                            this.set_today_days(7, cx)
                        })
                        .when(selected_days == 7, |s| {
                            s.text_color(theme.accent).border_color(theme.accent)
                        }),
                    ),
            )
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(4.))
                    .flex_wrap()
                    .child(
                        task_button(
                            "today-notify-failures",
                            tr!("bot.today_notify_failures"),
                            false,
                            cx,
                            |this, _, cx| this.toggle_bot_failure_notifications(cx),
                        )
                        .when(pref.system_failures, |s| {
                            s.text_color(theme.accent).border_color(theme.accent)
                        }),
                    )
                    .child(
                        task_button(
                            "today-quiet-hours",
                            if pref.quiet_hours_enabled {
                                tr!(
                                    "bot.today_dnd_active",
                                    start = format!("{:02}:00", pref.quiet_start_hour % 24),
                                    end = format!("{:02}:00", pref.quiet_end_hour % 24)
                                )
                            } else {
                                tr!("bot.today_dnd_off")
                            },
                            false,
                            cx,
                            |this, _, cx| this.toggle_bot_quiet_hours(cx),
                        )
                        .when(pref.quiet_hours_enabled, |s| {
                            s.text_color(theme.accent).border_color(theme.accent)
                        }),
                    )
                    .when(pref.quiet_hours_enabled, |row| {
                        row.child(
                            task_button(
                                "today-dnd-start",
                                format!("{:02}h→", pref.quiet_start_hour % 24),
                                false,
                                cx,
                                |this, _, cx| this.cycle_bot_quiet_hours(true, cx),
                            )
                            .tooltip(Tooltip::text(tr!("bot.today_dnd_start_tip"))),
                        )
                        .child(
                            task_button(
                                "today-dnd-end",
                                format!("→{:02}h", pref.quiet_end_hour % 24),
                                false,
                                cx,
                                |this, _, cx| this.cycle_bot_quiet_hours(false, cx),
                            )
                            .tooltip(Tooltip::text(tr!("bot.today_dnd_end_tip"))),
                        )
                    }),
            );
        column = column.child(range_bar);
        if t.failed {
            column = column.child(tr!("bot.today_error"))
        }
        let Some(view) = t.view.as_ref() else {
            return column.into_any_element();
        };
        let hidden = self.visible_bot_approval();
        if view.partial {
            column = column.child(
                div()
                    .flex_none()
                    .text_color(theme.text_secondary)
                    .child(tr!("bot.today_partial")),
            );
        } else if !t.failed && view.items.iter().all(|i| i.is_foreground_approval(hidden)) {
            column = column.child(
                div()
                    .text_color(theme.text_secondary)
                    .child(tr!("bot.today_empty")),
            );
        }
        for (group, caption) in [
            ("attention", "bot.today_attention"),
            ("active", "bot.today_running"),
            ("result", "bot.today_result"),
            ("quiet", "bot.today_quiet"),
        ] {
            let rows: Vec<_> = view
                .items
                .iter()
                .enumerate()
                .filter(|(_, i)| i.group == group && !i.is_foreground_approval(hidden))
                .collect();
            if rows.is_empty() {
                continue;
            }
            if group == "quiet" {
                let title = format!(
                    "{} {} ({})",
                    if t.expanded { "▾" } else { "▸" },
                    label(caption),
                    rows.len()
                );
                column = column.child(task_button(
                    "today-quiet",
                    title,
                    false,
                    cx,
                    |this, _, cx| {
                        this.bot.today.expanded = !this.bot.today.expanded;
                        cx.notify();
                    },
                ));
                if !t.expanded {
                    continue;
                }
            } else {
                column = column.child(
                    div()
                        .flex_none()
                        .mt(px(6.))
                        .font_weight(FontWeight::MEDIUM)
                        .text_color(if group == "attention" {
                            theme.accent
                        } else {
                            theme.text
                        })
                        .child(label(caption)),
                );
            }
            for (pos, item) in rows {
                let history = home.native.as_ref() != Some(&item.source_session_id);
                let target = item.clone();
                column = column.child(
                    div()
                        .id(("bot-today-item", pos))
                        .tab_index(0)
                        .flex_none()
                        .flex()
                        .flex_col()
                        .gap(px(5.))
                        .px(px(10.))
                        .py(px(9.))
                        .rounded(px(7.))
                        .bg(theme.raised)
                        .border_1()
                        .border_color(theme.border)
                        .cursor_pointer()
                        .hover(|s| s.bg(theme.overlay))
                        .focus_visible(|s| s.border_color(theme.accent))
                        .child(
                            div()
                                .font_weight(FontWeight::MEDIUM)
                                .child(item.display_title().to_owned()),
                        )
                        .when(!item.summary.is_empty(), |card| {
                            card.child(
                                div()
                                    .text_size(sp(12.))
                                    .text_color(theme.text)
                                    .child(item.summary.clone()),
                            )
                        })
                        .child(
                            div()
                                .text_size(sp(12.))
                                .text_color(theme.text_secondary)
                                .child(item.detail(history)),
                        )
                        .on_activation(cx, move |this, window, cx| {
                            this.open_today_item(target.clone(), window, cx)
                        }),
                );
            }
        }
        column.into_any_element()
    }
}
