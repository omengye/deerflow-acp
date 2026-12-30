//! One decision surface for live requests, restored executions and background tasks.
use super::*;
use waku_protocol::model::PermissionOption;

pub(super) fn needs_approval(node: &Node) -> bool {
    !is_terminal(&node.status)
        && node.waiting.as_ref().is_some_and(|waiting| {
            waiting.intent_count > 0 && matches!(waiting.kind.as_str(), "permission" | "mixed")
        })
}

fn permission_label(option: &PermissionOption) -> &str {
    if option.credential_form.is_some() {
        return crate::i18n::label("deerflow.approvals.credentials");
    }
    match (option.id.as_str(), option.allow) {
        ("allow_once", true) => crate::i18n::label("deerflow.approvals.run"),
        ("reject_once", false) => crate::i18n::label("deerflow.approvals.cancel"),
        ("allow_workspace" | "allow_workspace_secret_refresh", true) => {
            crate::i18n::label("deerflow.approvals.allow_workspace")
        }
        ("allow_always" | "allow_secret_refresh", true) => {
            crate::i18n::label("deerflow.approvals.allow_session")
        }
        ("reject_always", false) => crate::i18n::label("deerflow.approvals.deny_session"),
        _ => &option.label,
    }
}

// Use only scopes advertised by the live request. A one-off approval or
// credential form must never manufacture a remembered choice on the client.
fn workspace_allow(option: &PermissionOption) -> bool {
    option.allow
        && option.credential_form.is_none()
        && matches!(
            option.id.as_str(),
            "allow_workspace" | "allow_workspace_secret_refresh"
        )
}

fn session_allow(option: &PermissionOption) -> bool {
    option.allow
        && option.credential_form.is_none()
        && matches!(option.id.as_str(), "allow_always" | "allow_secret_refresh")
}

fn permission_hint(options: &[PermissionOption]) -> &'static str {
    match options
        .iter()
        .find(|o| workspace_allow(o))
        .or_else(|| options.iter().find(|o| session_allow(o)))
        .map(|o| o.id.as_str())
    {
        Some("allow_workspace_secret_refresh") => {
            crate::i18n::label("deerflow.approvals.workspace_refresh_hint")
        }
        Some("allow_workspace") => crate::i18n::label("deerflow.approvals.workspace_match_hint"),
        Some("allow_secret_refresh") => crate::i18n::label("deerflow.approvals.refresh_hint"),
        Some("allow_always") => crate::i18n::label("deerflow.approvals.match_hint"),
        _ => crate::i18n::label("deerflow.approvals.single"),
    }
}

pub(super) fn approval_card(title: impl Into<SharedString>, theme: Theme) -> Div {
    div()
        .flex_none()
        .w_full()
        .flex()
        .flex_col()
        .gap(px(8.0))
        .p(px(12.0))
        .rounded(px(10.0))
        .border_1()
        .border_color(theme.warning.opacity(0.65))
        .bg(theme.raised)
        .child(
            div()
                .flex()
                .items_center()
                .gap(px(8.0))
                .child(icon("icons/alert.svg", 16.0, theme.warning))
                .child(
                    task_text(title, theme)
                        .text_color(theme.text)
                        .font_weight(FontWeight::SEMIBOLD),
                ),
        )
}

pub(super) fn decision_button(
    owner: &Waku,
    id: String,
    label: impl Into<SharedString>,
    primary: bool,
    disabled: bool,
    cx: &mut Context<Waku>,
    action: impl Fn(&mut Waku, &mut Window, &mut Context<Waku>) + 'static,
) -> Stateful<Div> {
    let theme = Theme::current(cx);
    let secondary_background = theme.raised.blend(theme.overlay_strong);
    let secondary_border = theme.raised.blend(theme.text_secondary.opacity(0.85));
    let secondary_hover = theme.raised.blend(theme.text.opacity(0.12));
    let focus = owner.transcript_control_focus(id.clone(), cx);
    task_button(SharedString::from(id), label, disabled, cx, action)
        .track_focus(&focus)
        .tab_stop(true)
        .h(px(30.0))
        .min_h(px(30.0))
        .max_h(px(30.0))
        .px(px(10.0))
        .py(px(0.0))
        .flex()
        .items_center()
        .justify_center()
        .text_size(sp(12.0))
        .line_height(sp(16.0))
        .whitespace_nowrap()
        .font_weight(FontWeight::SEMIBOLD)
        .when(primary, |button| {
            button
                .bg(theme.inverse)
                .text_color(theme.on_inverse)
                .border_color(theme.inverse)
        })
        .when(!primary, |button| {
            button
                .bg(secondary_background)
                .border_color(secondary_border)
        })
        .when(!disabled, |button| {
            button
                .cursor_pointer()
                .when(primary, |button| button.hover(|style| style.opacity(0.85)))
                .when(!primary, |button| {
                    button
                        .hover(|style| style.bg(secondary_hover).border_color(theme.text_secondary))
                })
        })
        .focus_visible(|style| style.border_color(theme.accent))
}

fn operation_detail(
    id: &'static str,
    header: Option<String>,
    text: impl Into<SharedString>,
    theme: Theme,
) -> Stateful<Div> {
    div()
        .id(id)
        .max_h(px(112.0))
        .overflow_y_scroll()
        .p(px(8.0))
        .rounded(px(6.0))
        .bg(theme.inset)
        .when_some(header, |div, header| {
            div.child(task_text(header, theme).whitespace_normal())
        })
        .child(task_text(text, theme).whitespace_normal())
}

impl Waku {
    pub(in crate::app) fn render_deerflow_permission_card(
        &self,
        permission: &PendingPermission,
        cx: &mut Context<Self>,
    ) -> Div {
        let theme = Theme::current(cx);
        let session = self.state.selected_session;
        let mut actions = div().flex().flex_wrap().gap(px(8.0));
        let has_workspace = permission.options.iter().any(workspace_allow);
        let in_menu = |option: &PermissionOption| {
            option.id == "reject_always" || (has_workspace && session_allow(option))
        };
        for option in permission.options.iter().filter(|option| !in_menu(option)) {
            let request = permission.request_id.clone();
            let option_id = option.id.clone();
            let id = format!("df-composer-permission-{request}-{option_id}");
            let enroll = option.credential_form.is_some();
            let respond = move |this: &mut Waku, window: &mut Window, cx: &mut Context<Waku>| {
                if this.state.selected_session == session {
                    if enroll {
                        this.open_enrollment(request.clone(), window, cx);
                    } else {
                        this.respond_permission(request.clone(), option_id.clone(), cx);
                    }
                }
            };
            actions = actions.child(decision_button(
                self,
                id,
                permission_label(option).to_owned(),
                option.allow && !workspace_allow(option) && !session_allow(option),
                false,
                cx,
                respond,
            ));
        }
        let mut card = approval_card(crate::i18n::label("deerflow.approvals.request"), theme)
            .child(
                task_text(permission.title.clone(), theme)
                    .text_color(theme.text)
                    .line_clamp(2),
            )
            .child(operation_detail(
                "df-composer-operation",
                None,
                permission.detail.clone(),
                theme,
            ))
            .child(actions)
            .child(task_text(permission_hint(&permission.options), theme).whitespace_normal());
        let policies: Vec<_> = permission
            .options
            .iter()
            .filter(|option| in_menu(option))
            .cloned()
            .collect();
        if !policies.is_empty() {
            let id = SharedString::from(format!("df-composer-permission-policy"));
            let handle = self.menu_handle(id.clone(), cx);
            let weak = cx.entity().downgrade();
            let request = permission.request_id.clone();
            card = card.child(dropdown_menu(
                MenuChip::new(id)
                    .label(crate::i18n::label("deerflow.approvals.more"))
                    .selected(handle.is_open()),
                SharedString::from(format!("df-composer-permission-policy-menu")),
                &handle,
                MenuAlign::AboveLeft,
                move |_| {
                    let mut items = vec![MenuItem::Header(
                        crate::i18n::label("deerflow.approvals.scope").into(),
                    )];
                    for option in &policies {
                        let weak = weak.clone();
                        let request = request.clone();
                        let option_id = option.id.clone();
                        items.push(MenuItem::new(
                            permission_label(option).to_owned(),
                            move |_, cx| {
                                let _ = weak.update(cx, |this, cx| {
                                    if this.state.selected_session == session {
                                        this.respond_permission(
                                            request.clone(),
                                            option_id.clone(),
                                            cx,
                                        );
                                    }
                                });
                            },
                        ));
                    }
                    items
                },
            ));
        }
        card
    }

    // Operational confirmations (stop, resume, reconnect resources) remain
    // explicit dialogs. They are never rendered in the task inspector.
    pub(in crate::app) fn task_confirmation_dialog(&self, cx: &mut Context<Self>) -> Option<Div> {
        let session = self.selected_session()?.id;
        let browser = self.deerflow_tasks.get(&session)?;
        let (message, action) = browser.confirmation.as_ref()?;
        let theme = Theme::current(cx);
        let action = action.clone();
        let cancel = matches!(action, Action::Cancel { .. });
        let mut card = approval_card(
            crate::i18n::label(if cancel {
                "deerflow.approvals.stop_title"
            } else {
                "deerflow.approvals.title"
            }),
            theme,
        );
        if let Some(selected) = browser.selected() {
            card = card.child(task_text(selected.title.clone(), theme).line_clamp(2));
        }
        if matches!(action, Action::AuthorizeResources { .. })
            && let Some(summary) = &browser.resource_summary
        {
            card = card.child(task_text(summary.clone(), theme));
        }
        let unavailable = browser.connection.is_empty()
            || browser.controls_busy()
            || browser.transfer.is_some()
            || browser.save_selecting
            || browser.stale;
        let card = card
            .child(task_text(crate::i18n::label(message), theme))
            .child(
                div()
                    .flex()
                    .flex_wrap()
                    .gap(px(8.0))
                    .child(decision_button(
                        self,
                        "df-attention-confirm".into(),
                        crate::i18n::label(if cancel {
                            "deerflow.approvals.stop"
                        } else {
                            "deerflow.approvals.run"
                        }),
                        true,
                        unavailable,
                        cx,
                        move |this, _, cx| {
                            if this.state.selected_session == Some(session)
                                && this.deerflow_tasks.get(&session).is_some_and(|b| {
                                    !b.stale
                                        && b.confirmation
                                            .as_ref()
                                            .is_some_and(|(_, a)| a == &action)
                                })
                            {
                                this.request_deerflow_task(session, action.clone(), cx);
                            }
                        },
                    ))
                    .child(decision_button(
                        self,
                        "df-attention-dismiss".into(),
                        crate::i18n::label("deerflow.approvals.back"),
                        false,
                        false,
                        cx,
                        move |this, _, cx| {
                            if let Some(browser) = this.deerflow_tasks.get_mut(&session) {
                                browser.confirmation = None;
                            }
                            cx.notify();
                        },
                    )),
            );
        Some(crate::app::deerflow_approval::approval_dialog(
            card, theme, 1,
        ))
    }

    pub(in crate::app) fn locate_chat_approval(
        &mut self,
        session: Uuid,
        key: Key,
        cx: &mut Context<Self>,
    ) {
        let Some(active) = self
            .selected_session()
            .filter(|s| s.id == session && s.provider == ProviderKind::DeerFlow)
        else {
            return;
        };
        let native = match &active.provider_cursor {
            Some(ProviderResumeCursor::DeerFlow { session_id }) => Some(session_id.clone()),
            _ => None,
        };
        let browser = self.deerflow_tasks.entry(session).or_default();
        if browser
            .pending
            .as_ref()
            .is_some_and(|cmd| browser.chat_command(cmd))
        {
            self.show_toast(crate::i18n::label("deerflow.tasks.busy"));
            return;
        }
        if let Some(native) = native {
            if browser.session != native || !browser.review.select(&key) {
                browser.review.locate = Some((native, key));
                browser.invalidate_status(true, true, false);
            } else {
                browser.review.locate = None;
            }
        } else {
            browser.review.select(&key);
        }
        if browser.connection.is_empty()
            && !self.runtimes.contains_key(&session)
            && !self.idle_runtime_starts.contains(&session)
        {
            self.start_idle_runtime(session, cx);
        }
        self.maybe_refresh_deerflow_tasks(cx);
        cx.notify();
    }

    pub(super) fn locate_approval_button(
        &self,
        session: Uuid,
        key: &Key,
        source: &'static str,
        cx: &mut Context<Self>,
    ) -> Stateful<Div> {
        let key = key.clone();
        let busy = self
            .deerflow_tasks
            .get(&session)
            .is_some_and(|b| b.pending.as_ref().is_some_and(|cmd| b.chat_command(cmd)));
        task_button(
            SharedString::from(format!("df-locate-{source}-{session}-{}-{}", key.0, key.1)),
            crate::i18n::label("deerflow.approvals.locate"),
            busy,
            cx,
            move |this, _, cx| this.locate_chat_approval(session, key.clone(), cx),
        )
    }

    /// The single background decision surface. Drawing it only reads cached data.
    pub(in crate::app) fn render_chat_approval(
        &self,
        width: f32,
        height: f32,
        cx: &mut Context<Self>,
    ) -> Option<Div> {
        let session = self
            .selected_session()
            .filter(|s| s.provider == ProviderKind::DeerFlow)?
            .id;
        let browser = self.deerflow_tasks.get(&session)?;
        let review = &browser.review;
        let node = &browser.chat_approval_node()?.node;
        let count = review.len();
        let pos = review.position() + 1;
        let theme = Theme::current(cx);
        let submitting = browser
            .pending
            .as_ref()
            .is_some_and(|c| matches!(c.action, Action::Approve { .. }));
        let busy = browser
            .pending
            .as_ref()
            .is_some_and(|c| browser.chat_command(c));
        let mut header = div()
            .w_full()
            .flex()
            .flex_wrap()
            .items_center()
            .gap(px(6.0))
            .child(icon("icons/alert.svg", 16.0, theme.warning))
            .child(
                task_text(
                    tr!("deerflow.approvals.child", current = pos, total = count),
                    theme,
                )
                .text_color(theme.text)
                .font_weight(FontWeight::SEMIBOLD),
            );
        if !review.collapsed {
            for (next, label) in [
                (false, "deerflow.approvals.previous"),
                (true, "deerflow.approvals.next"),
            ] {
                if let Some(key) = review.adjacent(next) {
                    header = header.child(task_button(
                        SharedString::from(format!("df-review-switch-{next}")),
                        crate::i18n::label(label),
                        busy,
                        cx,
                        move |this, _, cx| this.locate_chat_approval(session, key.clone(), cx),
                    ));
                }
            }
        }
        header = header.child(div().flex_1()).child(
            task_button(
                "df-review-collapse",
                crate::i18n::label(if review.collapsed {
                    "deerflow.approvals.expand"
                } else {
                    "deerflow.approvals.collapse"
                }),
                submitting,
                cx,
                move |this, _, cx| {
                    if let Some(b) = this.deerflow_tasks.get_mut(&session) {
                        b.review.collapsed = !b.review.collapsed;
                    }
                    this.maybe_refresh_deerflow_tasks(cx);
                    cx.notify();
                },
            )
            .debug_selector(|| "df-chat-collapse".into()),
        );
        let mut card = div()
            .w_full()
            .flex()
            .flex_col()
            .gap(px(6.0))
            .p(px(10.0))
            .rounded(px(10.0))
            .border_1()
            .border_color(theme.warning.opacity(0.65))
            .bg(theme.raised)
            .child(header);
        if !review.collapsed {
            let title = node
                .description
                .lines()
                .next()
                .unwrap_or_default()
                .chars()
                .take(120)
                .collect::<String>();
            let name = if title.is_empty() {
                node.role.clone()
            } else {
                format!("{} · {title}", node.role)
            };
            card = card.child(task_text(name, theme).text_color(theme.text).line_clamp(2));
            if submitting {
                card = card.child(task_text(
                    crate::i18n::label("deerflow.approvals.waiting"),
                    theme,
                ));
            } else if review.error.is_some()
                || browser.connection.is_empty()
                || browser.chat_scan.stale
                || !browser.capabilities.permission
            {
                let error = review.error.clone().unwrap_or_else(|| {
                    crate::i18n::label(if browser.connection.is_empty() {
                        "deerflow.tasks.disconnected"
                    } else if !browser.capabilities.permission {
                        "deerflow.approvals.unsupported"
                    } else {
                        "deerflow.approvals.stale"
                    })
                    .to_owned()
                });
                card = card
                    .child(task_text(error, theme).text_color(theme.danger))
                    .child(task_button(
                        "df-review-retry",
                        crate::i18n::label("deerflow.approvals.reconnect"),
                        busy || self.idle_runtime_starts.contains(&session),
                        cx,
                        move |this, _, cx| {
                            if this.state.selected_session != Some(session) {
                                return;
                            }
                            if let Some(b) = this.deerflow_tasks.get_mut(&session) {
                                b.review.reset_active();
                                b.invalidate_status(true, true, false);
                            }
                            if !this.runtimes.contains_key(&session) {
                                this.start_idle_runtime(session, cx);
                            }
                            this.maybe_refresh_deerflow_tasks(cx);
                            cx.notify();
                        },
                    ));
            } else if let Some(interaction) =
                review.detail.as_ref().and_then(|d| d.interaction.as_ref())
                && let Some(intent) = interaction.inputs().get(review.intent_index())
                && let Some(preview) = &review.preview
            {
                let step = tr!(
                    "deerflow.approvals.step",
                    current = review.intent_index() + 1,
                    total = interaction.inputs().len()
                );
                let tool = tr!("deerflow.approvals.tool", tool = intent.tool_name);
                card = card.child(task_text(
                    if interaction.inputs().len() > 1 {
                        format!("{tool} · {step}")
                    } else {
                        tool
                    },
                    theme,
                ));
                let text = preview
                    .command
                    .as_ref()
                    .unwrap_or(&preview.arguments)
                    .clone();
                let expanded = review.expanded;
                let copy_text = if expanded || preview.options.is_some() {
                    preview.arguments.clone()
                } else {
                    text.clone()
                };
                let id = format!(
                    "df-chat-{session}-{}-{}-{}",
                    node.task_id, interaction.id, intent.id
                );
                let mut operation = div()
                    .id(SharedString::from(format!("{id}-args")))
                    .w_full()
                    .max_h(px(if expanded { 230. } else { 104. }))
                    .overflow_y_scroll()
                    .p(px(8.))
                    .rounded(px(6.))
                    .bg(theme.inset)
                    .child(
                        task_text(text.clone(), theme)
                            .text_color(theme.text)
                            .whitespace_normal(),
                    );
                if !expanded && let Some(options) = &preview.options {
                    operation =
                        operation.child(task_text(options.clone(), theme).whitespace_normal());
                }
                if expanded {
                    if preview.command.is_some() {
                        operation = operation
                            .child(task_text(preview.arguments.clone(), theme).whitespace_normal());
                    }
                    operation = operation.child(
                        task_text(
                            tr!(
                                "deerflow.tasks.tool_preview",
                                call = intent.tool_call_id,
                                digest = intent.arguments_digest
                            ),
                            theme,
                        )
                        .whitespace_normal(),
                    );
                }
                card = card.child(operation);
                let mut buttons = div().w_full().flex().flex_wrap().gap(px(6.0));
                for (label, decision) in [
                    ("deerflow.approvals.allow_once", Decision::AllowOnce),
                    ("deerflow.approvals.reject_once", Decision::RejectOnce),
                ] {
                    let expected = browser.current_permission_action();
                    let connection = browser.connection.clone();
                    let allow = decision == Decision::AllowOnce;
                    buttons = buttons.child(
                        decision_button(
                            self,
                            format!("{id}-{allow}"),
                            crate::i18n::label(label),
                            allow,
                            expected.is_none()
                                || browser.pending.is_some()
                                || browser.controls_busy()
                                || browser.transfer.is_some()
                                || browser.save_selecting,
                            cx,
                            move |this, _, cx| {
                                if this.state.selected_session != Some(session)
                                    || this.workspace_page != WorkspacePage::Chat
                                    || this.settings_page.is_some()
                                    || this.selected_runtime().is_none_or(|r| {
                                        r.pending_permission.is_some()
                                            || r.pending_user_input.is_some()
                                            || r.pending_computer_approval.is_some()
                                    })
                                {
                                    return;
                                }
                                let action = this
                                    .deerflow_tasks
                                    .get_mut(&session)
                                    .filter(|b| b.connection == connection)
                                    .and_then(|b| {
                                        b.decide_intent(expected.as_ref()?, decision.clone())
                                    });
                                if let Some(action) = action {
                                    this.request_deerflow_task(session, action, cx);
                                } else {
                                    this.maybe_refresh_deerflow_tasks(cx);
                                }
                                cx.notify();
                            },
                        )
                        .debug_selector(move || {
                            if allow {
                                "df-chat-allow".into()
                            } else {
                                "df-chat-reject".into()
                            }
                        }),
                    );
                }
                buttons = buttons
                    .child(task_button(
                        "df-review-details",
                        crate::i18n::label(if expanded {
                            "deerflow.receipts.collapse"
                        } else {
                            "deerflow.receipts.expand"
                        }),
                        false,
                        cx,
                        move |this, _, cx| {
                            if let Some(b) = this.deerflow_tasks.get_mut(&session) {
                                b.review.expanded = !expanded;
                            }
                            cx.notify();
                        },
                    ))
                    .child(task_button(
                        "df-review-copy",
                        crate::i18n::label("common.copy"),
                        false,
                        cx,
                        move |_, _, cx| {
                            cx.write_to_clipboard(ClipboardItem::new_string(copy_text.to_string()))
                        },
                    ));
                card = card.child(buttons);
                if interaction.inputs().len() > 1 {
                    card = card.child(task_text(
                        crate::i18n::label("deerflow.approvals.review"),
                        theme,
                    ));
                }
            } else {
                card = card.child(task_text(
                    crate::i18n::label("deerflow.approvals.loading"),
                    theme,
                ));
            }
        }
        Some(
            div()
                .w_full()
                .flex_none()
                .px(px(if width < 540.0 { 16. } else { 24. }))
                .pt(px(8.))
                .child(
                    div()
                        .id("df-chat-approval")
                        .debug_selector(|| "df-chat-approval".into())
                        .w_full()
                        .max_w(px(CONTENT_MAX_WIDTH))
                        .mx_auto()
                        .max_h(px((height * 0.48).clamp(88., 460.)))
                        .overflow_y_scroll()
                        .child(card),
                ),
        )
    }
}

#[cfg(test)]
mod tests {
    use super::super::tests::{approval_browser, browser, load, node};
    use super::*;

    fn preview_current(browser: &mut TaskBrowser) {
        let action = browser.current_permission_action().unwrap();
        let command = browser.begin_chat_read().unwrap();
        assert_eq!(command.action, action);
        browser
            .accept(
                &command,
                Response::Permission(serde_json::json!({
                    "sessionId": "child", "toolCallId": "call", "toolName": "write_file",
                    "configVersion": 2, "arguments": {"path": "report.md", "content": "hello"}
                })),
            )
            .unwrap();
    }

    #[test]
    fn approval_labels_distinguish_once_session_and_workspace() {
        for (id, allow, label) in [
            (
                "allow_once",
                true,
                crate::i18n::label("deerflow.approvals.run"),
            ),
            (
                "reject_once",
                false,
                crate::i18n::label("deerflow.approvals.cancel"),
            ),
            (
                "allow_always",
                true,
                crate::i18n::label("deerflow.approvals.allow_session"),
            ),
            (
                "allow_secret_refresh",
                true,
                crate::i18n::label("deerflow.approvals.allow_session"),
            ),
            (
                "allow_workspace",
                true,
                crate::i18n::label("deerflow.approvals.allow_workspace"),
            ),
            (
                "allow_workspace_secret_refresh",
                true,
                crate::i18n::label("deerflow.approvals.allow_workspace"),
            ),
            (
                "reject_always",
                false,
                crate::i18n::label("deerflow.approvals.deny_session"),
            ),
            ("custom", true, "Provider label"),
        ] {
            assert_eq!(
                permission_label(&PermissionOption {
                    credential_form: None,
                    id: id.into(),
                    label: "Provider label".into(),
                    allow
                }),
                label
            );
        }
    }

    #[test]
    fn approval_hint_tracks_only_the_offered_allowance() {
        let mut option = PermissionOption {
            credential_form: None,
            id: "allow_once".into(),
            label: "Allow".into(),
            allow: true,
        };
        for (id, hint, remembered) in [
            ("allow_once", "deerflow.approvals.single", false),
            ("allow_always", "deerflow.approvals.match_hint", true),
            (
                "allow_secret_refresh",
                "deerflow.approvals.refresh_hint",
                true,
            ),
            (
                "allow_workspace",
                "deerflow.approvals.workspace_match_hint",
                true,
            ),
            (
                "allow_workspace_secret_refresh",
                "deerflow.approvals.workspace_refresh_hint",
                true,
            ),
            ("custom", "deerflow.approvals.single", false),
        ] {
            option.id = id.into();
            assert_eq!(
                workspace_allow(&option) || session_allow(&option),
                remembered
            );
            assert_eq!(
                permission_hint(std::slice::from_ref(&option)),
                crate::i18n::label(hint)
            );
        }
        option.id = "allow_secret_refresh".into();
        let mut durable = option.clone();
        durable.id = "allow_workspace_secret_refresh".into();
        assert_eq!(
            permission_hint(&[option, durable]),
            crate::i18n::label("deerflow.approvals.workspace_refresh_hint")
        );
    }

    #[test]
    fn background_queue_ignores_foreground_waits_and_finished_nodes() {
        let mut browser = browser();
        let mut root = node("root/run", "", "root", 0);
        root.status = "waiting_input".into();
        root.waiting = Some(waku_protocol::deerflow_tasks::Waiting {
            kind: "permission".into(),
            task_ids: vec![],
            intent_count: 1,
            resumable: true,
        });
        load(&mut browser, vec![root.clone()]);
        assert!(
            browser.chat_approval_node().is_none(),
            "foreground approvals never enter the background queue"
        );
        root.status = "completed".into();
        root.version += 1;
        load(&mut browser, vec![root]);
        assert!(browser.chat_approval_node().is_none());
    }

    #[test]
    fn background_approval_preloads_parameters_and_submits_one_explicit_decision() {
        for decision in [Decision::AllowOnce, Decision::RejectOnce] {
            let mut browser = approval_browser();
            let action = browser.current_permission_action().unwrap();
            assert!(browser.next.is_none(), "inspector has no approval work");
            assert!(browser.decide_intent(&action, decision.clone()).is_none());
            preview_current(&mut browser);
            assert!(
                browser.next.is_none(),
                "manual fetch must consume queued fetch"
            );
            let Action::Approve { decisions, .. } =
                browser.decide_intent(&action, decision.clone()).unwrap()
            else {
                panic!("expected approval")
            };
            assert_eq!(decisions.len(), 1);
            assert_eq!(decisions[0].decision, decision);
        }
    }

    #[test]
    fn background_approval_never_accepts_stale_or_busy_decisions() {
        let mut browser = approval_browser();
        preview_current(&mut browser);
        let action = browser.current_permission_action().unwrap();
        let mut wrong = action.clone();
        if let Action::Permission { task_version, .. } = &mut wrong {
            *task_version += 1;
        }
        assert!(browser.decide_intent(&wrong, Decision::AllowOnce).is_none());
        assert!(browser.review.intent_index() == 0);
        browser.chat_scan.stale = true;
        assert!(
            browser
                .decide_intent(&action, Decision::AllowOnce)
                .is_none()
        );
        browser.chat_scan.stale = false;
        browser.begin(action.clone()).unwrap();
        assert!(
            browser
                .decide_intent(&action, Decision::AllowOnce)
                .is_none()
        );
        assert!(browser.review.intent_index() == 0);
    }

    #[test]
    fn background_batch_advances_without_approving_unreviewed_calls() {
        let mut browser = approval_browser();
        let interaction = browser
            .review
            .detail
            .as_mut()
            .unwrap()
            .interaction
            .as_mut()
            .unwrap();
        let inputs = interaction.waiting_inputs.as_mut().unwrap();
        let mut second = inputs[0].clone();
        second.id = "second".into();
        inputs.push(second);
        preview_current(&mut browser);
        let first = browser.current_permission_action().unwrap();
        assert!(
            browser
                .decide_intent(&first, Decision::RejectOnce)
                .is_none()
        );
        assert_eq!(browser.review.intent_index(), 1);
        assert!(browser.review.preview.is_none());
        assert!(browser.decide_intent(&first, Decision::AllowOnce).is_none());
        preview_current(&mut browser);
        let second = browser.current_permission_action().unwrap();
        let Action::Approve { decisions, .. } =
            browser.decide_intent(&second, Decision::AllowOnce).unwrap()
        else {
            panic!("expected batch")
        };
        assert_eq!(decisions[0].decision, Decision::RejectOnce);
        assert_eq!(decisions[1].decision, Decision::AllowOnce);
    }
}
