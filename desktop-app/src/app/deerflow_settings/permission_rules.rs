//! Remembered approvals (live) and fine-grained Deny > Ask > Allow rules editor
//! for Settings > Tools & Permissions.
use super::*;

pub(super) struct PermissionRulesEditor {
    pub(super) remembered: Vec<Value>,
    pub(super) remembered_loaded: bool,
    pub(super) adding: bool,
    pub(super) draft_action: &'static str,
    pub(super) tool_input: Entity<TextInput>,
    pub(super) command_prefix_input: Entity<TextInput>,
    pub(super) command_pattern_input: Entity<TextInput>,
    pub(super) path_pattern_input: Entity<TextInput>,
    pub(super) note_input: Entity<TextInput>,
}

impl PermissionRulesEditor {
    pub(super) fn new(window: &mut Window, cx: &mut App) -> Self {
        Self {
            remembered: Vec::new(),
            remembered_loaded: false,
            adding: false,
            draft_action: "allow",
            tool_input: cx.new(|cx| {
                TextInput::new(window, cx)
                    .localized_placeholder("deerflow.perm_rules.tool_placeholder")
            }),
            command_prefix_input: cx.new(|cx| {
                TextInput::new(window, cx)
                    .localized_placeholder("deerflow.perm_rules.cmd_prefix_placeholder")
            }),
            command_pattern_input: cx.new(|cx| {
                TextInput::new(window, cx)
                    .localized_placeholder("deerflow.perm_rules.cmd_pattern_placeholder")
            }),
            path_pattern_input: cx.new(|cx| {
                TextInput::new(window, cx)
                    .localized_placeholder("deerflow.perm_rules.path_pattern_placeholder")
            }),
            note_input: cx.new(|cx| {
                TextInput::new(window, cx)
                    .localized_placeholder("deerflow.perm_rules.note_placeholder")
            }),
        }
    }

    pub(super) fn clear_form(&mut self, cx: &mut Context<Waku>) {
        self.adding = false;
        self.draft_action = "allow";
        for input in [
            &self.tool_input,
            &self.command_prefix_input,
            &self.command_pattern_input,
            &self.path_pattern_input,
            &self.note_input,
        ] {
            input.update(cx, |field, cx| field.set_content("", cx));
        }
    }
}

pub(super) fn rule_summary(rule: &Value) -> String {
    let mut parts = Vec::new();
    if let Some(tool) = rule["tool"].as_str().filter(|v| !v.is_empty()) {
        parts.push(tool.to_owned());
    }
    if let Some(path) = rule["workspace"].as_str().filter(|v| !v.is_empty()) {
        parts.push(tr!("deerflow.perm_rules.workspace", value = path));
    } else if let Some(session) = rule["session_id"].as_str().filter(|v| !v.is_empty()) {
        parts.push(session.chars().take(8).collect());
    }
    let scope = rule["scope"].as_str().unwrap_or_default();
    if scope.starts_with("channel:") {
        parts.push(crate::i18n::label("deerflow.perm_rules.channel").to_owned());
    } else if scope.starts_with("schedule:") {
        parts.push(crate::i18n::label("deerflow.perm_rules.schedule").to_owned());
    }
    if scope.ends_with("secret_refresh") {
        parts.push(crate::i18n::label("deerflow.perm_rules.secret_refresh").to_owned());
    }
    if let Some(prefix) = rule["command_prefix"].as_str().filter(|v| !v.is_empty()) {
        parts.push(tr!("deerflow.perm_rules.summary_cmd_prefix", value = prefix));
    }
    if let Some(pattern) = rule["command_pattern"].as_str().filter(|v| !v.is_empty()) {
        parts.push(tr!(
            "deerflow.perm_rules.summary_cmd_pattern",
            value = pattern
        ));
    }
    if let Some(path) = rule["path_pattern"].as_str().filter(|v| !v.is_empty()) {
        parts.push(tr!("deerflow.perm_rules.summary_path", value = path));
    }
    if parts.is_empty() {
        return crate::i18n::label("deerflow.perm_rules.summary_any").into();
    }
    parts.join(" · ")
}

fn action_badge(action: &str, theme: Theme) -> Div {
    let (label, color) = match action {
        "deny" => (crate::i18n::label("deerflow.perm_rules.action_deny"), theme.danger),
        "ask" => (crate::i18n::label("deerflow.perm_rules.action_ask"), theme.warning),
        _ => (crate::i18n::label("deerflow.perm_rules.action_allow"), theme.success),
    };
    div()
        .px(px(7.0))
        .py(px(2.0))
        .rounded(px(5.0))
        .border_1()
        .border_color(color)
        .text_size(sp(11.5))
        .font_weight(FontWeight::MEDIUM)
        .text_color(color)
        .flex_none()
        .child(label)
}

fn same_rule_matcher(a: &Value, b: &Value) -> bool {
    a["action"] == b["action"]
        && a["tool"].as_str().unwrap_or("") == b["tool"].as_str().unwrap_or("")
        && a["command_prefix"].as_str().unwrap_or("") == b["command_prefix"].as_str().unwrap_or("")
        && a["command_pattern"].as_str().unwrap_or("")
            == b["command_pattern"].as_str().unwrap_or("")
        && a["path_pattern"].as_str().unwrap_or("") == b["path_pattern"].as_str().unwrap_or("")
}

pub(super) fn append_rules_dedup(document: &mut Value, rules: &[Value]) -> usize {
    let runtime = document
        .as_object_mut()
        .and_then(|root| root.get_mut("runtime"))
        .and_then(Value::as_object_mut);
    let Some(runtime) = runtime else {
        return 0;
    };
    let entry = runtime
        .entry("permission_rules")
        .or_insert_with(|| json!([]));
    if !entry.is_array() {
        *entry = json!([]);
    }
    let Some(list) = entry.as_array_mut() else {
        return 0;
    };
    let mut added = 0;
    for rule in rules {
        if list.iter().any(|existing| same_rule_matcher(existing, rule)) {
            continue;
        }
        list.push(rule.clone());
        added += 1;
    }
    added
}

pub(super) fn remove_rule_at(document: &mut Value, index: usize) -> bool {
    let Some(list) = document
        .pointer_mut("/runtime/permission_rules")
        .and_then(Value::as_array_mut)
    else {
        return false;
    };
    if index >= list.len() {
        return false;
    }
    list.remove(index);
    true
}

fn preset_rules(kind: &str) -> Vec<Value> {
    match kind {
        "deny-rm-rf" => vec![json!({
            "id": "default-deny-rm-rf",
            "action": "deny",
            "tool": "bash",
            "command_pattern": r"(?i)(rm\s+-[a-z]*r[a-z]*f|rm\s+-[a-z]*f[a-z]*r|Remove-Item\b.*-Recurse.*-Force|Remove-Item\b.*-Force.*-Recurse)",
            "note": "Block recursive force deletion",
        })],
        "ask-env" => vec![json!({
            "id": "default-ask-env-files",
            "action": "ask",
            "path_pattern": "**/.env",
            "note": "Confirm before accessing .env files",
        })],
        "ask-git-push" => vec![json!({
            "id": "default-ask-git-push",
            "action": "ask",
            "tool": "bash",
            "command_prefix": "git push",
            "note": "Confirm before pushing to remote",
        })],
        "allow-git-read" => vec![json!({
            "id": "default-allow-git-status",
            "action": "allow",
            "tool": "bash",
            "command_pattern": "^git status$",
            "note": "Allow git status without arguments",
        })],
        _ => Vec::new(),
    }
}

fn input_box(label: impl Into<SharedString>, input: Entity<TextInput>, theme: Theme) -> Div {
    div()
        .flex()
        .flex_col()
        .gap(px(4.0))
        .child(
            div()
                .text_size(sp(12.0))
                .text_color(theme.text_secondary)
                .child(label.into()),
        )
        .child(
            div()
                .px(px(10.0))
                .py(px(6.0))
                .rounded(px(7.0))
                .border_1()
                .border_color(theme.border_strong)
                .bg(theme.inset)
                .text_size(sp(12.5))
                .line_height(sp(18.0))
                .child(input),
        )
}

impl Waku {
    pub(super) fn deerflow_load_remembered_permissions(&mut self, cx: &mut Context<Self>) {
        if self.deerflow_settings.busy()
            || self.deerflow_settings.status["running"].as_bool() != Some(true)
        {
            return;
        }
        self.deerflow_request(
            "manage",
            json!({"operation": "permissions.remembered.list"}),
            cx,
        );
    }

    pub(super) fn render_deerflow_permission_rules(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let editor = &state.permission_rules;
        let running = state.status["running"].as_bool() == Some(true);
        let manage_disabled = state.busy() || state.applying() || !running;
        let can_edit_rules = state.can_edit_field("/runtime/permission_rules");

        // Card 1: Revocable approvals held by active sessions.
        let mut remembered_card = df_group(theme).child(
            div()
                .flex()
                .items_start()
                .gap(px(12.0))
                .child(df_label(
                    crate::i18n::label("deerflow.perm_rules.remembered_title"),
                    crate::i18n::label("deerflow.perm_rules.remembered_hint"),
                    theme,
                ))
                .child(
                    div()
                        .flex()
                        .items_center()
                        .gap(px(6.0))
                        .flex_none()
                        .child(df_button(
                            "df-perm-remembered-refresh",
                            crate::i18n::label("deerflow.perm_rules.refresh"),
                            manage_disabled,
                            false,
                            theme,
                            cx,
                            |this, _, cx| this.deerflow_load_remembered_permissions(cx),
                        ))
                        .child(df_button(
                            "df-perm-remembered-clear",
                            crate::i18n::label("deerflow.perm_rules.clear_all"),
                            manage_disabled || editor.remembered.is_empty(),
                            false,
                            theme,
                            cx,
                            |this, _, cx| {
                                this.deerflow_request(
                                    "manage",
                                    json!({"operation": "permissions.remembered.clear"}),
                                    cx,
                                );
                            },
                        )),
                ),
        );

        if !running {
            remembered_card = remembered_card.child(
                div()
                    .text_size(sp(12.5))
                    .text_color(theme.text_tertiary)
                    .child(crate::i18n::label("deerflow.perm_rules.daemon_offline")),
            );
        } else if editor.remembered.is_empty() {
            remembered_card = remembered_card.child(
                div()
                    .text_size(sp(12.5))
                    .text_color(theme.text_tertiary)
                    .child(crate::i18n::label("deerflow.perm_rules.remembered_empty")),
            );
        } else {
            let mut list = div().flex().flex_col().gap(px(6.0));
            for (idx, rule) in editor.remembered.iter().enumerate() {
                let id = rule["id"].as_str().unwrap_or("").to_owned();
                let summary = rule_summary(rule);
                list = list.child(
                    div()
                        .px(px(10.0))
                        .py(px(8.0))
                        .rounded(px(8.0))
                        .border_1()
                        .border_color(theme.border)
                        .bg(theme.surface)
                        .flex()
                        .items_center()
                        .gap(px(8.0))
                        .child(action_badge("allow", theme))
                        .child(
                            div()
                                .flex_1()
                                .min_w_0()
                                .text_size(sp(12.5))
                                .text_color(theme.text)
                                .child(SharedString::from(summary)),
                        )
                        .child(df_button(
                            SharedString::from(format!("df-perm-rem-del-{idx}")),
                            crate::i18n::label("deerflow.perm_rules.revoke"),
                            manage_disabled || id.is_empty(),
                            false,
                            theme,
                            cx,
                            move |this, _, cx| {
                                this.deerflow_request(
                                    "manage",
                                    json!({
                                        "operation": "permissions.remembered.delete",
                                        "id": id,
                                    }),
                                    cx,
                                );
                            },
                        )),
                );
            }
            remembered_card = remembered_card.child(list);
        }

        // Card 2: Fine-grained Deny > Ask > Allow rules in config.yaml.
        let rules = state
            .draft
            .as_ref()
            .and_then(|doc| doc.pointer("/runtime/permission_rules"))
            .and_then(Value::as_array)
            .cloned()
            .unwrap_or_default();

        let mut rules_card = df_group(theme).child(
            div()
                .flex()
                .items_start()
                .gap(px(12.0))
                .child(df_label(
                    crate::i18n::label("deerflow.perm_rules.title"),
                    crate::i18n::label("deerflow.perm_rules.hint"),
                    theme,
                ))
                .child(df_button(
                    "df-perm-rule-toggle-add",
                    if editor.adding {
                        crate::i18n::label("common.cancel")
                    } else {
                        crate::i18n::label("deerflow.perm_rules.add_rule")
                    },
                    !can_edit_rules,
                    editor.adding,
                    theme,
                    cx,
                    |this, _, cx| {
                        if this.deerflow_settings.permission_rules.adding {
                            this.deerflow_settings.permission_rules.clear_form(cx);
                        } else {
                            this.deerflow_settings.permission_rules.adding = true;
                        }
                        cx.notify();
                    },
                )),
        );

        // Quick preset buttons (zero regex typing required for common personal safety).
        let mut presets = div().flex().flex_wrap().items_center().gap(px(6.0));
        for (preset_id, label_key) in [
            ("deny-rm-rf", "deerflow.perm_rules.preset_deny_rm"),
            ("ask-env", "deerflow.perm_rules.preset_ask_env"),
            ("ask-git-push", "deerflow.perm_rules.preset_ask_git_push"),
            ("allow-git-read", "deerflow.perm_rules.preset_allow_git_read"),
        ] {
            presets = presets.child(df_button(
                SharedString::from(format!("df-perm-preset-{preset_id}")),
                crate::i18n::label(label_key),
                !can_edit_rules,
                false,
                theme,
                cx,
                move |this, _, cx| {
                    if !this
                        .deerflow_settings
                        .can_edit_field("/runtime/permission_rules")
                    {
                        return;
                    }
                    let items = preset_rules(preset_id);
                    let added = this
                        .deerflow_settings
                        .draft
                        .as_mut()
                        .map(|doc| append_rules_dedup(doc, &items))
                        .unwrap_or(0);
                    if added > 0 {
                        this.deerflow_settings.dirty = true;
                        this.deerflow_settings.edit_generation += 1;
                        this.deerflow_settings.notice = Some(
                            tr!("deerflow.perm_rules.preset_added", count = added).into(),
                        );
                    } else {
                        this.deerflow_settings.notice =
                            Some(crate::i18n::label("deerflow.perm_rules.preset_exists").into());
                    }
                    cx.notify();
                },
            ));
        }
        rules_card = rules_card.child(presets);

        if editor.adding {
            let mut action_row = div().flex().items_center().gap(px(6.0));
            for (value, label_key) in [
                ("deny", "deerflow.perm_rules.action_deny"),
                ("ask", "deerflow.perm_rules.action_ask"),
                ("allow", "deerflow.perm_rules.action_allow"),
            ] {
                action_row = action_row.child(df_button(
                    SharedString::from(format!("df-perm-action-{value}")),
                    crate::i18n::label(label_key),
                    !can_edit_rules,
                    editor.draft_action == value,
                    theme,
                    cx,
                    move |this, _, cx| {
                        this.deerflow_settings.permission_rules.draft_action = value;
                        cx.notify();
                    },
                ));
            }
            rules_card = rules_card.child(
                div()
                    .p(px(12.0))
                    .rounded(px(9.0))
                    .border_1()
                    .border_color(theme.border_strong)
                    .bg(theme.surface)
                    .flex()
                    .flex_col()
                    .gap(px(10.0))
                    .child(action_row)
                    .child(input_box(
                        crate::i18n::label("deerflow.perm_rules.tool_label"),
                        editor.tool_input.clone(),
                        theme,
                    ))
                    .child(input_box(
                        crate::i18n::label("deerflow.perm_rules.cmd_prefix_label"),
                        editor.command_prefix_input.clone(),
                        theme,
                    ))
                    .child(input_box(
                        crate::i18n::label("deerflow.perm_rules.path_pattern_label"),
                        editor.path_pattern_input.clone(),
                        theme,
                    ))
                    .child(input_box(
                        crate::i18n::label("deerflow.perm_rules.cmd_pattern_label"),
                        editor.command_pattern_input.clone(),
                        theme,
                    ))
                    .child(input_box(
                        crate::i18n::label("deerflow.perm_rules.note_label"),
                        editor.note_input.clone(),
                        theme,
                    ))
                    .child(
                        div()
                            .flex()
                            .items_center()
                            .gap(px(8.0))
                            .child(df_button(
                                "df-perm-rule-confirm-add",
                                crate::i18n::label("deerflow.perm_rules.confirm_add"),
                                !can_edit_rules,
                                true,
                                theme,
                                cx,
                                |this, _, cx| {
                                    let action =
                                        this.deerflow_settings.permission_rules.draft_action;
                                    let tool = this
                                        .deerflow_settings
                                        .permission_rules
                                        .tool_input
                                        .read(cx)
                                        .content()
                                        .trim()
                                        .to_owned();
                                    let cmd_prefix = this
                                        .deerflow_settings
                                        .permission_rules
                                        .command_prefix_input
                                        .read(cx)
                                        .content()
                                        .trim()
                                        .to_owned();
                                    let cmd_pattern = this
                                        .deerflow_settings
                                        .permission_rules
                                        .command_pattern_input
                                        .read(cx)
                                        .content()
                                        .trim()
                                        .to_owned();
                                    let path_pattern = this
                                        .deerflow_settings
                                        .permission_rules
                                        .path_pattern_input
                                        .read(cx)
                                        .content()
                                        .trim()
                                        .to_owned();
                                    let note = this
                                        .deerflow_settings
                                        .permission_rules
                                        .note_input
                                        .read(cx)
                                        .content()
                                        .trim()
                                        .to_owned();
                                    if tool.is_empty()
                                        && cmd_prefix.is_empty()
                                        && cmd_pattern.is_empty()
                                        && path_pattern.is_empty()
                                    {
                                        this.deerflow_settings.error = Some(
                                            crate::i18n::label(
                                                "deerflow.perm_rules.matcher_required",
                                            )
                                            .into(),
                                        );
                                        cx.notify();
                                        return;
                                    }
                                    let mut obj = serde_json::Map::new();
                                    obj.insert("action".into(), json!(action));
                                    if !tool.is_empty() {
                                        obj.insert("tool".into(), json!(tool));
                                    }
                                    if !cmd_prefix.is_empty() {
                                        obj.insert("command_prefix".into(), json!(cmd_prefix));
                                    }
                                    if !cmd_pattern.is_empty() {
                                        obj.insert("command_pattern".into(), json!(cmd_pattern));
                                    }
                                    if !path_pattern.is_empty() {
                                        obj.insert("path_pattern".into(), json!(path_pattern));
                                    }
                                    if !note.is_empty() {
                                        obj.insert("note".into(), json!(note));
                                    }
                                    if let Some(doc) = &mut this.deerflow_settings.draft {
                                        append_rules_dedup(doc, &[Value::Object(obj)]);
                                        this.deerflow_settings.dirty = true;
                                        this.deerflow_settings.edit_generation += 1;
                                        this.deerflow_settings.error = None;
                                        this.deerflow_settings.notice = None;
                                    }
                                    this.deerflow_settings.permission_rules.clear_form(cx);
                                    cx.notify();
                                },
                            )),
                    ),
            );
        }

        if rules.is_empty() {
            rules_card = rules_card.child(
                div()
                    .text_size(sp(12.5))
                    .text_color(theme.text_tertiary)
                    .child(crate::i18n::label("deerflow.perm_rules.empty")),
            );
        } else {
            let mut list = div().flex().flex_col().gap(px(6.0));
            for (idx, rule) in rules.iter().enumerate() {
                let action = rule["action"].as_str().unwrap_or("ask");
                let summary = rule_summary(rule);
                let note = rule["note"].as_str().filter(|v| !v.is_empty()).map(str::to_owned);
                list = list.child(
                    div()
                        .px(px(10.0))
                        .py(px(8.0))
                        .rounded(px(8.0))
                        .border_1()
                        .border_color(theme.border)
                        .bg(theme.surface)
                        .flex()
                        .items_center()
                        .gap(px(8.0))
                        .child(action_badge(action, theme))
                        .child(
                            div()
                                .flex_1()
                                .min_w_0()
                                .flex()
                                .flex_col()
                                .gap(px(2.0))
                                .child(
                                    div()
                                        .text_size(sp(12.5))
                                        .text_color(theme.text)
                                        .child(SharedString::from(summary)),
                                )
                                .when_some(note, |el, text| {
                                    el.child(
                                        div()
                                            .text_size(sp(11.5))
                                            .text_color(theme.text_tertiary)
                                            .child(SharedString::from(text)),
                                    )
                                }),
                        )
                        .child(df_button(
                            SharedString::from(format!("df-perm-rule-del-{idx}")),
                            crate::i18n::label("deerflow.tools.remove"),
                            !can_edit_rules,
                            false,
                            theme,
                            cx,
                            move |this, _, cx| {
                                if let Some(doc) = &mut this.deerflow_settings.draft
                                    && remove_rule_at(doc, idx)
                                {
                                    this.deerflow_settings.dirty = true;
                                    this.deerflow_settings.edit_generation += 1;
                                    this.deerflow_settings.notice = None;
                                    cx.notify();
                                }
                            },
                        )),
                );
            }
            rules_card = rules_card.child(list);
        }

        div()
            .w_full()
            .flex()
            .flex_col()
            .child(df_button("df-permission-audit-open",crate::i18n::label("deerflow.audit.link"),state.busy(),false,theme,cx,|this,_,cx|{
                this.open_settings_page(SettingsPage::DeerFlowAdvanced,cx);
                this.deerflow_select_section(Section::Audit,cx);
                this.settings_scroll.set_offset(gpui::Point::default());
            }))
            .child(remembered_card)
            .child(rules_card)
            .into_any_element()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn preset_append_deduplicates_and_remove_updates_draft() {
        let mut doc = json!({ "runtime": { "permission_rules": [] } });
        let first = append_rules_dedup(&mut doc, &preset_rules("allow-git-read"));
        assert_eq!(first, 1);
        let status = &doc["runtime"]["permission_rules"][0];
        assert_eq!(status["command_pattern"], "^git status$");
        assert!(status.get("command_prefix").is_none());
        let second = append_rules_dedup(&mut doc, &preset_rules("allow-git-read"));
        assert_eq!(second, 0);
        assert!(remove_rule_at(&mut doc, 0));
        assert_eq!(
            doc["runtime"]["permission_rules"].as_array().unwrap().len(),
            0
        );
    }

    #[test]
    fn remembered_summary_identifies_the_session_without_arguments() {
        let rule = json!({ "tool": "bash", "session_id": "abcd1234-5678", "arguments": "private" });
        assert_eq!(rule_summary(&rule), "bash · abcd1234");
        let refresh = json!({ "tool": "execute", "session_id": "abcd1234-5678", "scope": "secret_refresh", "arguments": "private" });
        let summary = rule_summary(&refresh);
        assert!(summary.contains(crate::i18n::label("deerflow.perm_rules.secret_refresh")));
        assert!(!summary.contains("private"));
        let durable = json!({ "tool": "execute", "workspace": "/work/demo", "scope": "secret_refresh", "arguments": "private" });
        let summary = rule_summary(&durable);
        assert!(summary.contains("/work/demo") && summary.contains("execute"));
        assert!(!summary.contains("private"));
    }

    #[test]
    fn rule_summary_formats_tool_command_and_path() {
        let rule = json!({
            "action": "deny",
            "tool": "bash",
            "command_prefix": "git push",
            "path_pattern": "**/.env"
        });
        let text = rule_summary(&rule);
        assert!(text.contains("bash"));
        assert!(text.contains("git push"));
        assert!(text.contains("**/.env"));
    }
}
