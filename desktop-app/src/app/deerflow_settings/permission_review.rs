//! The two tabs share one advanced-settings group. Only the log tab owns
//! editable retention fields. Remembered approvals are live service data.
use super::*;
use crate::i18n::label;

const VISIBLE_ROWS: usize = 7;
const ROW_HEIGHT: f32 = 55.0;

impl Section {
    pub(super) fn advanced_group(self) -> Self {
        match self {
            Self::Audit => Self::Remembered,
            other => other,
        }
    }

    pub(super) fn is_permission_review(self) -> bool {
        self.advanced_group() == Self::Remembered
    }
}

// Only project public management fields. In particular, never display arbitrary
// command payloads, hashes, or a verb supplied by a tool as a description.
struct Approval {
    id: String,
    tool: String,
    workspace: String,
    session: String,
    origin: Option<&'static str>,
    refresh: bool,
    operation: Option<&'static str>,
    command: Value,
    time: String,
    date: String,
}

impl Approval {
    fn parse(value: &Value) -> Self {
        let field = |key: &str| value[key].as_str().unwrap_or_default();
        let scope = field("scope");
        let origin = match scope.split_once(':').map(|(source, _)| source) {
            Some("schedule") => Some("deerflow.perm_rules.schedule"),
            Some("channel") => Some("deerflow.perm_rules.channel"),
            _ => None,
        };
        let refresh = scope == "secret_refresh" || scope.ends_with(":secret_refresh");
        let operation = match field("operation_kind") {
            "git_status" => Some("deerflow.review.git_status"),
            "git_diff" => Some("deerflow.review.git_diff"),
            "git_diff_stat" => Some("deerflow.review.git_diff_stat"),
            "git_log" => Some("deerflow.review.git_log"),
            "go_test" => Some("deerflow.review.go_test"),
            _ => None,
        };
        let (time, date) = value["created_ms"]
            .as_i64()
            .filter(|ms| *ms > 0)
            .and_then(DateTime::from_timestamp_millis)
            .map(|at| {
                let at = at.with_timezone(&Local);
                (
                    at.format("%m-%d %H:%M").to_string(),
                    at.format("%Y-%m-%d %H:%M:%S").to_string(),
                )
            })
            .unwrap_or_else(|| ("—".into(), "—".into()));
        Self {
            id: field("id").to_owned(),
            tool: field("tool").to_owned(),
            workspace: field("workspace").to_owned(),
            session: field("session_id").to_owned(),
            origin,
            refresh,
            operation,
            command: if permission_commands::command_tool(field("tool")) {
                value["command"].clone()
            } else {
                Value::Null
            },
            time,
            date,
        }
    }

    fn short_id(&self) -> String {
        self.id.chars().take(8).collect()
    }

    fn title(&self) -> String {
        if let Some(text) = permission_commands::summary(&self.command) {
            return text;
        }
        if self.refresh {
            return label("deerflow.perm_rules.secret_refresh").into();
        }
        if let Some(key) = self.operation {
            return label(key).into();
        }
        if matches!(self.tool.as_str(), "execute" | "bash") {
            return label("deerflow.review.command").into();
        }
        self.tool.clone()
    }

    fn secondary(&self) -> String {
        if self.refresh && permission_commands::visible(&self.command).is_some() {
            return label("deerflow.perm_rules.secret_refresh").into();
        }
        if self.operation.is_some() || self.refresh {
            self.tool.clone()
        } else {
            format!("#{}", self.short_id())
        }
    }

    fn location(&self, full: bool) -> String {
        if self.workspace.is_empty() {
            return format!(
                "{} · {}",
                label("deerflow.review.session"),
                self.session.chars().take(8).collect::<String>()
            );
        }
        let path = if full {
            self.workspace.as_str()
        } else {
            self.workspace
                .trim_end_matches(['/', '\\'])
                .rsplit(['/', '\\'])
                .next()
                .filter(|part| !part.is_empty())
                .unwrap_or(&self.workspace)
        };
        if let Some(source) = self.origin {
            format!("{} · {path}", label(source))
        } else {
            tr!("deerflow.perm_rules.workspace", value = path)
        }
    }
}

pub(super) struct Remembered {
    pub(super) command: permission_commands::Detail,
    rows: Vec<Approval>,
    loaded: bool,
    expanded: Option<usize>,
    cursor: usize,
    focus: FocusHandle,
    list: ListState,
    scrollbar: Rc<ScrollbarState>,
}

impl Remembered {
    pub(super) fn new(cx: &mut App) -> Self {
        Self {
            command: permission_commands::Detail::default(),
            rows: Vec::new(),
            loaded: false,
            expanded: None,
            cursor: 0,
            focus: cx.focus_handle(),
            list: ListState::new(0, ListAlignment::Top, px(ROW_HEIGHT * 2.0)),
            scrollbar: ScrollbarState::new(),
        }
    }

    pub(super) fn invalidate(&mut self) {
        self.command = permission_commands::Detail::default();
        self.loaded = false;
        self.rows.clear();
        self.expanded = None;
        self.cursor = 0;
        self.list.reset(0);
    }

    pub(super) fn loaded(&mut self, data: Value) {
        self.command = permission_commands::Detail::default();
        let Some(rules) = data["rules"].as_array() else {
            self.invalidate();
            return;
        };
        let rows: Vec<_> = rules.iter().map(Approval::parse).collect();
        // Reconcile by full ID, never by row position or the display prefix.
        self.expanded = self
            .expanded
            .and_then(|index| self.rows.get(index))
            .and_then(|old| {
                rows.iter()
                    .position(|row| !old.id.is_empty() && row.id == old.id)
            });
        self.cursor = self.expanded.unwrap_or(0);
        self.list.reset(rows.len());
        self.rows = rows;
        self.loaded = true;
        if self.rows.len() > VISIBLE_ROWS && self.expanded.is_some() {
            self.list.scroll_to_reveal_item(self.cursor);
        }
    }

    pub(super) fn remeasure_command(&self) {
        if self.rows.len() > VISIBLE_ROWS
            && let Some(i) = self.expanded
        {
            self.list.remeasure_items(i..i + 1);
        }
    }

    fn revoke_request(&self, id: &str) -> Value {
        let mut request = json!({"operation":"permissions.remembered.delete","id":id});
        // A legacy list has no command objects. Only request refreshed previews
        // when the host actually returned them. Never replay a revocation.
        if self.rows.iter().any(|row| row.command.is_object()) {
            request["include_commands"] = json!(true);
        }
        request
    }

    fn toggle(&mut self, index: usize) {
        if index >= self.rows.len() {
            return;
        }
        let previous = self.expanded;
        self.cursor = index;
        self.expanded = (self.expanded != Some(index)).then_some(index);
        if self.rows.len() > VISIBLE_ROWS {
            for changed in [previous, self.expanded].into_iter().flatten() {
                self.list.remeasure_items(changed..changed + 1);
            }
            if self.expanded.is_some() {
                self.list.scroll_to(ListOffset {
                    item_ix: index,
                    offset_in_item: px(0.),
                });
            }
        }
    }
}

impl Waku {
    pub(super) fn load_approval_command(&mut self, cx: &mut Context<Self>) {
        let view = &self.deerflow_settings.remembered;
        let input = view
            .expanded
            .and_then(|i| view.rows.get(i))
            .filter(|r| !r.id.is_empty() && permission_commands::visible(&r.command).is_some())
            .map(|r| json!({"operation":"permissions.remembered.command","id":r.id}));
        self.request_permission_command(false, input, cx);
    }

    pub(super) fn open_permission_tab(
        &mut self,
        section: Section,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.settings_page != Some(SettingsPage::DeerFlowAdvanced) {
            self.open_settings_page(SettingsPage::DeerFlowAdvanced, cx);
        }
        self.deerflow_select_section(section, cx);
        let anchor = gpui::ScrollAnchor::for_handle(self.settings_scroll.clone());
        anchor.scroll_to(window, cx);
        self.deerflow_settings.review_anchor = Some(anchor);
    }

    // A shortcut can arrive during the initial snapshot or another request.
    // The last completion must load the tab the user is currently looking at.
    pub(super) fn deerflow_load_permission_tab(&mut self, cx: &mut Context<Self>) {
        if self.settings_page != Some(SettingsPage::DeerFlowAdvanced) {
            return;
        }
        let state = &self.deerflow_settings;
        match state.section {
            Section::Remembered if !state.remembered.loaded => {
                self.deerflow_load_remembered_permissions(cx)
            }
            Section::Audit if state.audit.page.is_null() => self.deerflow_load_audit(0, cx),
            _ => {}
        }
    }

    pub(super) fn deerflow_load_remembered_permissions(&mut self, cx: &mut Context<Self>) {
        let state = &self.deerflow_settings;
        if state.section == Section::Remembered
            && !state.busy()
            && !state.applying()
            && state.status["running"] == true
        {
            self.deerflow_request(
                "manage",
                json!({"operation": "permissions.remembered.list", "include_commands":true}),
                cx,
            );
        }
    }

    pub(super) fn render_permission_shortcuts(&self, theme: Theme, cx: &mut Context<Self>) -> Div {
        let mut actions = div().flex().flex_wrap().gap(px(8.0));
        for (id, key, section) in [
            (
                "df-permission-remembered-open",
                "deerflow.review.link",
                Section::Remembered,
            ),
            (
                "df-permission-audit-open",
                "deerflow.audit.link",
                Section::Audit,
            ),
        ] {
            actions = actions.child(
                df_button(
                    id,
                    label(key),
                    self.deerflow_settings.busy(),
                    false,
                    theme,
                    cx,
                    move |this, window, cx| this.open_permission_tab(section, window, cx),
                )
                .flex_1()
                .min_w(px(180.0)),
            );
        }
        actions
    }

    pub(super) fn render_permission_review(&self, theme: Theme, cx: &mut Context<Self>) -> Div {
        let state = &self.deerflow_settings;
        let remembered = &state.remembered;
        let busy = state.busy() || state.applying();
        let disabled = busy || state.status["running"] != true;
        let mut tabs = div().flex().items_center().flex_wrap().gap(px(15.0));
        for (id, key, section) in [
            (
                "df-review-remembered",
                "deerflow.perm_rules.remembered_title",
                Section::Remembered,
            ),
            ("df-review-audit", "deerflow.audit.title", Section::Audit),
        ] {
            let active = state.section == section;
            let tab = div()
                .id(id)
                .flex()
                .items_center()
                .gap(px(6.0))
                .px(px(3.0))
                .h(px(34.0))
                .text_size(sp(13.5))
                .text_color(if active {
                    theme.text
                } else {
                    theme.text_secondary
                })
                .border_b_2()
                .border_color(if active {
                    theme.accent
                } else {
                    gpui::transparent_black()
                })
                .tab_index(0)
                .focus_visible(|style| style.bg(theme.overlay_strong))
                .on_key_down(cx.listener(move |this, event: &KeyDownEvent, window, cx| {
                    if busy || event.keystroke.modifiers.modified() {
                        return;
                    }
                    let next = match event.keystroke.key.as_str() {
                        "home" => Section::Remembered,
                        "end" => Section::Audit,
                        "left" | "right" if section == Section::Remembered => Section::Audit,
                        "left" | "right" => Section::Remembered,
                        _ => return,
                    };
                    if next != section {
                        if next == Section::Audit {
                            window.focus_next(cx);
                        } else {
                            window.focus_prev(cx);
                        }
                    }
                    if this.deerflow_settings.section != next {
                        this.open_permission_tab(next, window, cx);
                    }
                    cx.stop_propagation();
                }))
                .child(label(key))
                .when(section == Section::Remembered && remembered.loaded, |el| {
                    el.child(
                        div()
                            .px(px(6.0))
                            .rounded(px(5.0))
                            .bg(theme.overlay_strong)
                            .text_size(sp(12.0))
                            .child(remembered.rows.len().to_string()),
                    )
                })
                .when(!busy && !active, |el| {
                    el.hover(|s| s.text_color(theme.text))
                        .on_activation(cx, move |this, window, cx| {
                            this.open_permission_tab(section, window, cx)
                        })
                });
            tabs = tabs.child(tab);
        }
        let mut header = div()
            .flex()
            .items_center()
            .justify_between()
            .flex_wrap()
            .gap(px(8.0))
            .border_b_1()
            .border_color(theme.border_strong)
            .child(tabs);
        if state.section == Section::Remembered {
            header = header.child(
                div()
                    .flex()
                    .gap(px(6.0))
                    .child(df_button(
                        "df-perm-remembered-refresh",
                        label("deerflow.perm_rules.refresh"),
                        disabled,
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.deerflow_load_remembered_permissions(cx),
                    ))
                    .child(df_button(
                        "df-perm-remembered-clear",
                        label("deerflow.perm_rules.clear_all"),
                        disabled || remembered.rows.is_empty(),
                        false,
                        theme,
                        cx,
                        |this, window, cx| this.confirm_approval_removal(None, window, cx),
                    )),
            );
        }
        let content = if state.section == Section::Audit {
            self.render_deerflow_audit(theme, cx)
        } else {
            self.render_remembered(theme, disabled, cx)
                .into_any_element()
        };
        div()
            .flex()
            .flex_col()
            .gap(px(12.0))
            .child(header)
            .child(content)
    }

    fn render_remembered(&self, theme: Theme, disabled: bool, cx: &mut Context<Self>) -> Div {
        let state = &self.deerflow_settings;
        let grants = &state.remembered;
        let hint = if state.status["running"] != true {
            "deerflow.perm_rules.daemon_offline"
        } else if !grants.loaded {
            if state.error.is_some() {
                "deerflow.review.unavailable"
            } else {
                "common.loading_data"
            }
        } else if grants.rows.is_empty() {
            "deerflow.perm_rules.remembered_empty"
        } else {
            "deerflow.perm_rules.remembered_hint"
        };
        let mut body = div().flex().flex_col().gap(px(6.0)).child(
            div()
                .mb(px(5.0))
                .text_size(sp(12.5))
                .text_color(theme.text_secondary)
                .child(label(hint)),
        );
        if !grants.loaded || state.status["running"] != true {
            return body;
        }
        if grants.rows.len() <= VISIBLE_ROWS {
            for i in 0..grants.rows.len() {
                body = body.child(self.approval_row(i, false, disabled, theme, cx));
            }
            return body;
        }
        let owner = cx.entity().downgrade();
        body.child(
            div()
                .id("df-remembered-list")
                .relative()
                .w_full()
                .flex_none()
                .h(px(VISIBLE_ROWS as f32 * ROW_HEIGHT))
                .track_focus(&grants.focus)
                .tab_index(0)
                .on_key_down(cx.listener(Self::approval_list_key))
                .child(
                    list(grants.list.clone(), move |index, window, cx| {
                        let Some(entity) = owner.upgrade() else {
                            return div().into_any_element();
                        };
                        entity.update(cx, |this, cx| {
                            let view = &this.deerflow_settings.remembered;
                            let focused = view.cursor == index && view.focus.is_focused(window);
                            div()
                                .pb(px(6.0))
                                .pr(px(10.0))
                                .child(this.approval_row(index, focused, disabled, theme, cx))
                                .into_any_element()
                        })
                    })
                    .size_full(),
                )
                .child(scrollbar::vertical(&grants.list, &grants.scrollbar)),
        )
    }

    fn approval_list_key(
        &mut self,
        event: &KeyDownEvent,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let view = &mut self.deerflow_settings.remembered;
        if !view.focus.is_focused(window)
            || event.keystroke.modifiers.modified()
            || view.rows.is_empty()
        {
            return;
        }
        let last = view.rows.len() - 1;
        let previous = view.expanded;
        match event.keystroke.key.as_str() {
            "up" => view.cursor = view.cursor.saturating_sub(1),
            "down" => view.cursor = (view.cursor + 1).min(last),
            "home" => view.cursor = 0,
            "end" => view.cursor = last,
            "enter" | "space" => view.toggle(view.cursor),
            "escape" => {
                let Some(index) = view.expanded else { return };
                view.toggle(index);
            }
            _ => return,
        }
        if view.expanded != Some(view.cursor) {
            view.list.scroll_to_reveal_item(view.cursor);
        }
        if previous != view.expanded {
            self.load_approval_command(cx);
        }
        cx.stop_propagation();
        cx.notify();
    }

    fn approval_row(
        &self,
        index: usize,
        focused: bool,
        disabled: bool,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Div {
        let grants = &self.deerflow_settings.remembered;
        let Some(grant) = grants.rows.get(index) else {
            return div();
        };
        let expanded = grants.expanded == Some(index);
        let virtualized = grants.rows.len() > VISIBLE_ROWS;
        let header = div()
            .id(SharedString::from(format!(
                "df-remembered-row-{}",
                grant.id
            )))
            .when(!virtualized, |el| {
                el.tab_index(0)
                    .focus_visible(|s| s.border_color(theme.accent))
            })
            .h(px(47.0))
            .w_full()
            .flex()
            .items_center()
            .px(px(10.0))
            .gap(px(9.0))
            .rounded(px(7.0))
            .border_1()
            .border_color(if focused {
                theme.accent
            } else {
                gpui::transparent_black()
            })
            .hover(|s| s.bg(theme.overlay))
            .text_size(sp(12.5))
            .text_color(theme.text_secondary)
            .child(if expanded { "▾" } else { "▸" })
            .child(permission_rules::action_badge("allow", theme))
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .flex()
                    .items_center()
                    .gap(px(8.0))
                    .child(
                        div()
                            .min_w_0()
                            .truncate()
                            .when(
                                permission_commands::visible(&grant.command).is_some(),
                                |el| el.font_family(md::render::MONO_FAMILY),
                            )
                            .text_size(sp(13.5))
                            .text_color(theme.text)
                            .child(grant.title()),
                    )
                    .child(
                        div()
                            .flex_none()
                            .text_size(sp(12.0))
                            .child(grant.secondary()),
                    ),
            )
            .child(
                div()
                    .w(px(160.0))
                    .min_w_0()
                    .truncate()
                    .child(grant.location(false)),
            )
            .child(div().flex_none().child(grant.time.clone()))
            .on_activation(cx, move |this, window, cx| {
                let view = &mut this.deerflow_settings.remembered;
                if virtualized {
                    window.focus(&view.focus, cx);
                }
                view.toggle(index);
                this.load_approval_command(cx);
                cx.notify();
            });
        let mut row = div()
            .flex()
            .flex_col()
            .w_full()
            .bg(theme.surface)
            .border_1()
            .border_color(if expanded {
                theme.border_strong
            } else {
                theme.border
            })
            .rounded(px(8.0))
            .child(header);
        if expanded {
            if grant.command.is_object() {
                let heading = if grant.refresh {
                    "deerflow.review.first_command"
                } else {
                    "deerflow.review.approved_command"
                };
                row = row.child(div().px(px(12.)).pb(px(9.)).child(grants.command.render(
                    format!("grant-{}", grant.id),
                    heading,
                    &grant.command,
                    false,
                    theme,
                    cx,
                )));
            }
            let lifetime = if grant.workspace.is_empty() {
                "deerflow.review.session_lifetime"
            } else {
                "deerflow.review.workspace_lifetime"
            };
            let matching = if grant.refresh {
                "deerflow.review.bound"
            } else {
                "deerflow.review.exact"
            };
            let mut details = div().flex_1().min_w_0().flex().flex_col().gap(px(6.0));
            for (key, text) in [
                ("deerflow.review.scope", grant.location(true)),
                (
                    "deerflow.review.match",
                    format!("{} · {}", grant.tool, label(matching)),
                ),
                ("deerflow.review.validity", label(lifetime).to_owned()),
                (
                    "deerflow.review.created",
                    format!("{}   #{}", grant.date, grant.short_id()),
                ),
            ] {
                details = details.child(
                    div()
                        .flex()
                        .items_start()
                        .gap(px(10.0))
                        .child(
                            div()
                                .w(px(88.0))
                                .flex_none()
                                .text_color(theme.text_secondary)
                                .child(label(key)),
                        )
                        .child(div().flex_1().min_w_0().text_color(theme.text).child(text)),
                );
            }
            let id = grant.id.clone();
            let revoke = df_button(
                SharedString::from(format!("df-perm-rem-del-{id}")),
                label("deerflow.perm_rules.revoke"),
                disabled || id.is_empty(),
                false,
                theme,
                cx,
                move |this, window, cx| this.confirm_approval_removal(Some(&id), window, cx),
            )
            .text_color(theme.danger);
            row = row.child(
                div()
                    .ml(px(33.0))
                    .mr(px(12.0))
                    .py(px(12.0))
                    .border_t_1()
                    .border_color(theme.border)
                    .flex()
                    .items_end()
                    .gap(px(10.0))
                    .text_size(sp(12.5))
                    .line_height(sp(18.0))
                    .child(details)
                    .child(revoke),
            );
        }
        row
    }

    fn confirm_approval_removal(
        &mut self,
        id: Option<&str>,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let state = &self.deerflow_settings;
        let grants = &state.remembered;
        if !grants.loaded || grants.rows.is_empty() || state.section != Section::Remembered {
            return;
        }
        let (message, detail, action, request) = if let Some(id) = id {
            let Some(row) = grants
                .expanded
                .and_then(|i| grants.rows.get(i))
                .filter(|row| !id.is_empty() && row.id == id)
            else {
                return;
            };
            (
                label("deerflow.review.confirm_revoke").to_owned(),
                format!(
                    "{}  #{}\n{}\n{}",
                    row.title(),
                    row.short_id(),
                    row.location(true),
                    label("deerflow.review.reevaluate")
                ),
                "deerflow.perm_rules.revoke",
                grants.revoke_request(id),
            )
        } else {
            (
                tr!("deerflow.review.confirm_clear", count = grants.rows.len()),
                format!(
                    "{}\n{}",
                    label("deerflow.review.clear_scope"),
                    label("deerflow.review.reevaluate")
                ),
                "deerflow.perm_rules.clear_all",
                json!({"operation": "permissions.remembered.clear"}),
            )
        };
        let generation = state.request_generation;
        let answer = window.prompt(
            gpui::PromptLevel::Warning,
            &message,
            Some(&detail),
            &[
                gpui::PromptButton::cancel(label("common.cancel")),
                gpui::PromptButton::new(label(action)),
            ],
            cx,
        );
        cx.spawn(async move |this, cx| {
            if !matches!(answer.await, Ok(1)) {
                return;
            }
            let _ = this.update(cx, |this, cx| {
                let state = &this.deerflow_settings;
                if this.settings_page == Some(SettingsPage::DeerFlowAdvanced)
                    && state.section == Section::Remembered
                    && state.remembered.loaded
                    && generation == state.request_generation
                    && state.status["running"] == true
                    && !state.busy()
                    && !state.applying()
                {
                    this.deerflow_request("manage", request, cx);
                }
            });
        })
        .detach();
    }
}

#[cfg(all(test, target_os = "windows"))]
#[path = "permission_review_tests.rs"]
mod integration_tests;

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn public_fields_only_and_legacy_fallback() {
        let mut data = json!({
            "id":"12345678-private", "workspace":"D:\\ACP\\workspace", "tool":"execute", "scope":"exact",
            "operation_kind":"untrusted-private", "arguments":"private", "digest":"private", "created_ms":1704067200000_i64
        });
        let old = Approval::parse(&data);
        assert_eq!(old.title(), label("deerflow.review.command"));
        assert_eq!(old.secondary(), "#12345678");
        assert!(old.location(false).ends_with("workspace"));
        assert!(!old.location(false).contains("ACP"));
        assert!(old.location(true).contains("ACP"));
        assert_ne!(old.time, "—");
        assert!(!old.date.is_empty());
        data["operation_kind"] = json!("git_status");
        assert_eq!(
            Approval::parse(&data).title(),
            label("deerflow.review.git_status")
        );
        data["scope"] = json!("schedule:secret_refresh");
        let secret = Approval::parse(&data);
        assert_eq!(secret.title(), label("deerflow.perm_rules.secret_refresh"));
        assert!(
            secret
                .location(true)
                .contains(label("deerflow.perm_rules.schedule"))
        );
        let old_session =
            Approval::parse(&json!({"session_id":"ABCDE12345","tool":"bash","id":"23456"}));
        assert!(old_session.location(true).contains("ABCDE123"));
        assert_eq!(old_session.date, "—");
    }

    #[gpui::test]
    fn one_review_group_with_independent_fields_and_search(cx: &mut gpui::TestAppContext) {
        cx.add_empty_window().update(|window, cx| {
            let mut state = DeerFlowSettings::new(window, cx);
            let groups: Vec<_> = presentation::ADVANCED_GROUPS
                .iter()
                .filter(|(section, _, _)| section.is_permission_review())
                .collect();
            assert_eq!(groups.len(), 1);
            assert_eq!(groups[0].0, Section::Remembered);
            assert_eq!(groups[0].1, "deerflow.review.title");
            assert_eq!(Section::Audit.advanced_group(), Section::Remembered);
            assert!(fields_for_section(&state, Section::Remembered).is_empty());
            assert_eq!(fields_for_section(&state, Section::Audit).len(), 2);
            state.search_catalogue = presentation::search_catalogue(&state);
            for (word, path) in [
                ("已记住的授权", "/permissions/remembered"),
                ("权限审核日志", "/permissions/audit"),
            ] {
                assert!(
                    presentation::search(word, &state)
                        .iter()
                        .any(|item| item.path == path)
                );
            }
        });
    }

    #[gpui::test]
    fn deerflow_revoke_matches_the_hosts_preview_support(cx: &mut gpui::TestAppContext) {
        cx.update(|cx| {
            let mut view = Remembered::new(cx);
            view.loaded(json!({"rules":[{"id":"old","tool":"execute"}]}));
            assert_eq!(
                view.revoke_request("old"),
                json!({"operation":"permissions.remembered.delete","id":"old"})
            );
            view.loaded(json!({"rules":[{"id":"new","tool":"execute","command":{"status":"hidden"}}]}));
            assert_eq!(
                view.revoke_request("new"),
                json!({"operation":"permissions.remembered.delete","id":"new","include_commands":true})
            );
        });
    }

    #[gpui::test]
    fn expand_only_one_and_follow_full_id_across_refresh(cx: &mut gpui::TestAppContext) {
        cx.update(|cx| {
            let mut view = Remembered::new(cx);
            let mut rows = (0..80)
                .map(|n| json!({"id":format!("samehead-{n}"),"tool":"execute"}))
                .collect::<Vec<_>>();
            view.loaded(json!({"rules":rows}));
            assert_eq!(view.list.item_count(), 80);
            view.toggle(1);
            view.toggle(72);
            assert_eq!(view.expanded, Some(72));
            rows.reverse();
            view.loaded(json!({"rules":rows}));
            assert_eq!(view.expanded, Some(7));
            view.toggle(7);
            assert_eq!(view.expanded, None);
            view.toggle(7);
            rows.remove(7);
            view.loaded(json!({"rules":rows}));
            assert_eq!(view.expanded, None);
            view.invalidate();
            assert!(!view.loaded && view.rows.is_empty() && view.list.item_count() == 0);
        });
    }
}
