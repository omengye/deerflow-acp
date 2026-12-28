//! DeerFlow session approvals. Render reads local state; provider changes run
//! on background workers and become effective only after the ACP reply.
use super::*;

#[derive(Clone, Copy)]
pub(super) struct PendingApproval {
    id: Uuid,
    mode: RuntimeMode,
    sent: bool,
}

fn approval_runtime_mode(value: &str) -> Option<RuntimeMode> {
    match value {
        "off" => Some(RuntimeMode::FullAccess),
        _ => RuntimeMode::from_deerflow_approval(value),
    }
}

pub(super) fn mode_description(mode: RuntimeMode) -> &'static str {
    crate::i18n::label(match mode {
        RuntimeMode::FullAccess => "deerflow.approval.full_description",
        RuntimeMode::Auto => "deerflow.approval.auto_description",
        _ => "deerflow.approval.ask_description",
    })
}

pub(super) fn mode_label(mode: RuntimeMode) -> &'static str {
    match mode {
        RuntimeMode::Ask => "Ask",
        RuntimeMode::FullAccess => "Full Access",
        _ => "Auto",
    }
}

/// Both approval surfaces use the active workspace as their backdrop.
/// Keep long commands scrollable without displacing the decision controls.
pub(super) fn approval_dialog(card: impl IntoElement, theme: Theme, count: usize) -> Div {
    div()
        .absolute()
        .inset_0()
        .flex()
        .items_center()
        .justify_center()
        .bg(gpui::hsla(
            0.,
            0.,
            0.,
            if theme.is_dark { 0.34 } else { 0.16 },
        ))
        .child(
            div()
                .id("deerflow-approval-dialog")
                .occlude()
                .w_full()
                .max_w(px(640.))
                .max_h(gpui::relative(0.85))
                .p(px(12.))
                .rounded(px(12.))
                .bg(theme.surface)
                .overflow_y_scroll()
                .when(count > 1, |view| {
                    view.child(
                        div()
                            .mb(px(6.))
                            .text_size(sp(12.))
                            .text_color(theme.text_secondary)
                            .child(format!(
                                "{} · 1 / {count}",
                                crate::i18n::label("deerflow.approvals.request")
                            )),
                    )
                })
                .child(card),
        )
}

impl Waku {
    // The overview may suppress a duplicate only when this exact chat can
    // render the approval. Other prompts take precedence over tool cards.
    pub(super) fn visible_tool_approval(&self) -> Option<(&PendingPermission, usize)> {
        if self.workspace_page != WorkspacePage::Chat
            || self.settings_page.is_some()
            || self.selected_session()?.provider != ProviderKind::DeerFlow
        {
            return None;
        }
        let runtime = self.selected_runtime()?;
        let p = runtime.pending_permission.as_ref()?;
        if runtime.pending_user_input.is_some() || runtime.pending_computer_approval.is_some() {
            return None;
        }
        Some((p, 1 + runtime.permission_queue.len()))
    }

    pub(super) fn tool_approval_dialog(&self, cx: &mut Context<Self>) -> Option<Div> {
        let (p, count) = self.visible_tool_approval()?;
        Some(approval_dialog(
            self.render_deerflow_permission_card(p, "composer", cx),
            Theme::current(cx),
            count,
        ))
    }

    pub(super) fn block_during_deerflow_approval(&mut self, cx: &mut Context<Self>) -> bool {
        if self.selected_session().is_some_and(|session| {
            self.pending_deerflow_approvals.contains_key(&session.id)
                || self
                    .runtimes
                    .get(&session.id)
                    .is_some_and(|runtime| runtime.deerflow_options_pending)
        }) {
            self.show_toast(crate::i18n::label("deerflow.approval.settings_pending"));
            cx.notify();
            true
        } else {
            false
        }
    }

    pub(super) fn record_deerflow_approval(&mut self, session_id: Uuid, value: String) {
        let Some(mode) = approval_runtime_mode(&value) else {
            return;
        };
        let Some(session) = self.state.session_mut(session_id) else {
            return;
        };
        if session.provider != ProviderKind::DeerFlow {
            return;
        }
        session.runtime_mode = mode;
        self.deerflow_approval_states.insert(session_id, value);
        self.state.mark_session_dirty(session_id);
    }

    pub(super) fn set_deerflow_tool_approval(&mut self, mode: RuntimeMode, cx: &mut Context<Self>) {
        if mode.deerflow_approval().is_none() {
            return;
        }
        let Some(session) = self.selected_session() else {
            return;
        };
        let session_id = session.id;
        if session.is_busy()
            || self.submission_preparations.contains(&session_id)
            || self.idle_runtime_starts.contains(&session_id)
            || self.pending_deerflow_approvals.contains_key(&session_id)
            || self
                .runtimes
                .get(&session_id)
                .is_some_and(|runtime| runtime.deerflow_options_pending)
        {
            self.show_toast(crate::i18n::label("deerflow.approval.wait_for_idle"));
            cx.notify();
            return;
        }
        if self
            .deerflow_approval_states
            .get(&session_id)
            .is_some_and(|value| value == "off")
        {
            self.show_toast(crate::i18n::label("deerflow.approval.service_disabled"));
            cx.notify();
            return;
        }
        // A draft has no provider session yet. This is its launch preference,
        // applied and confirmed by the driver before the first prompt.
        if session.provider_cursor.is_none() && !self.runtimes.contains_key(&session_id) {
            self.state.session_mut(session_id).unwrap().runtime_mode = mode;
            self.state.last_runtime_mode = mode;
            self.state.mark_session_dirty(session_id);
            self.save();
            cx.notify();
            return;
        }
        self.pending_deerflow_approvals.insert(
            session_id,
            PendingApproval {
                id: Uuid::new_v4(),
                mode,
                sent: false,
            },
        );
        if let Some(runtime) = self.runtimes.get(&session_id) {
            // A reattached runtime may have replayed past its initial policy
            // event. The explicit request still goes to its live ACP session.
            self.send_pending_deerflow_approval(session_id, runtime.driver.clone(), cx);
        } else {
            // Reuse the existing background-only runtime start, without
            // adding a chat turn. Its initial approval event drains this request.
            self.start_idle_runtime(session_id, cx);
            if !self.idle_runtime_starts.contains(&session_id)
                && !self.runtimes.contains_key(&session_id)
            {
                self.pending_deerflow_approvals.remove(&session_id);
            }
        }
        cx.notify();
    }

    pub(super) fn send_pending_deerflow_approval(
        &mut self,
        session_id: Uuid,
        driver: DriverHandle,
        cx: &mut Context<Self>,
    ) {
        let Some(pending) = self.pending_deerflow_approvals.get_mut(&session_id) else {
            return;
        };
        if pending.sent {
            return;
        }
        pending.sent = true;
        let request = *pending;
        let value = request.mode.deerflow_approval().unwrap().to_owned();
        cx.spawn(async move |this, cx| {
            let result = cx
                .background_executor()
                .spawn(async move { driver.set_tool_approval(value) })
                .await;
            let _ = this.update(cx, |this, cx| {
                if !this
                    .pending_deerflow_approvals
                    .get(&session_id)
                    .is_some_and(|pending| pending.id == request.id)
                {
                    return;
                }
                this.pending_deerflow_approvals.remove(&session_id);
                match result {
                    Ok(value) if Some(value.as_str()) == request.mode.deerflow_approval() => {
                        this.record_deerflow_approval(session_id, value);
                        this.state.last_runtime_mode = request.mode;
                        this.save();
                    }
                    Ok(_) => this.show_toast(crate::i18n::label("deerflow.approval.unconfirmed")),
                    Err(error) => this.show_toast(tr!("deerflow.approval.failed", error = error)),
                }
                cx.notify();
            });
        })
        .detach();
    }

    pub(super) fn render_deerflow_access_control(&self, cx: &mut Context<Self>) -> AnyElement {
        let Some(session) = self.selected_session() else {
            return div().into_any_element();
        };
        let session_id = session.id;
        let confirmed = self
            .deerflow_approval_states
            .get(&session_id)
            .map(String::as_str);
        let pending = self.pending_deerflow_approvals.contains_key(&session_id);
        let busy = session.is_busy()
            || self.submission_preparations.contains(&session_id)
            || self.idle_runtime_starts.contains(&session_id);
        let disabled = confirmed == Some("off");
        let label = if pending {
            crate::i18n::label("deerflow.approval.switching").to_owned()
        } else {
            let label = match confirmed {
                Some("off") => crate::i18n::label("deerflow.approval.disabled"),
                _ => mode_label(
                    confirmed
                        .and_then(approval_runtime_mode)
                        .unwrap_or(session.runtime_mode),
                ),
            };
            if confirmed.is_none() && session.provider_cursor.is_some() {
                tr!("deerflow.approval.pending", label = label)
            } else {
                label.to_owned()
            }
        };
        let theme = Theme::current(cx);
        let handle = self.menu_handle("deerflow-tool-approval", cx);
        let weak = cx.entity().downgrade();
        let selected_mode = confirmed
            .and_then(approval_runtime_mode)
            .unwrap_or(session.runtime_mode);
        dropdown_menu(
            super::composer::composer_menu_chip("deerflow-tool-approval")
                .icon(selected_mode.icon(), theme.text_tertiary)
                .label(label.clone())
                .tooltip(Tooltip::text(label))
                .selected(handle.is_open()),
            "deerflow-tool-approval-menu",
            &handle,
            MenuAlign::AboveLeft,
            move |_| {
                let mut items = vec![MenuItem::Header(
                    crate::i18n::label("deerflow.approval.title").into(),
                )];
                for mode in RuntimeMode::DEERFLOW_MODES {
                    let label = mode_description(mode);
                    let weak = weak.clone();
                    items.push(
                        MenuItem::new(label, move |_, cx| {
                            let _ = weak.update(cx, |this, cx| this.set_runtime_mode(mode, cx));
                        })
                        .selected(!disabled && selected_mode == mode)
                        .disabled(busy || pending || disabled),
                    );
                }
                items.push(MenuItem::Separator);
                items.push(MenuItem::Header(crate::i18n::label("deerflow.approval.limits").into()));
                if busy || pending {
                    items.push(MenuItem::Header(crate::i18n::label("deerflow.approval.wait_hint").into()));
                }
                if disabled {
                    let weak = weak.clone();
                    items.push(MenuItem::new(
                        crate::i18n::label("deerflow.approval.open_settings"),
                        move |_, cx| {
                            let _ =
                                weak.update(cx, |this, cx| this.open_deerflow_tools_settings(cx));
                        },
                    ));
                }
                items
            },
        )
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn deerflow_modes_round_trip_and_default_to_auto() {
        assert_eq!(RuntimeMode::default(), RuntimeMode::Auto);
        for (mode, value) in
            RuntimeMode::DEERFLOW_MODES
                .into_iter()
                .zip(["ask", "auto", "full_access"])
        {
            assert_eq!(mode.deerflow_approval(), Some(value));
            assert_eq!(approval_runtime_mode(value), Some(mode));
        }
        assert_eq!(approval_runtime_mode("unknown"), None);
        assert_eq!(approval_runtime_mode("global"), None);
    }
}
