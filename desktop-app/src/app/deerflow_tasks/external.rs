use super::*;
use waku_protocol::deerflow_tasks::ExternalDelivery;

pub(super) fn elapsed(node: &Node) -> Option<String> {
    let start = chrono::DateTime::parse_from_rfc3339(node.created_at.as_deref()?)
        .ok()?
        .timestamp();
    let end = if is_terminal(&node.status) {
        chrono::DateTime::parse_from_rfc3339(node.updated_at.as_deref()?)
            .ok()?
            .timestamp()
    } else {
        chrono::Utc::now().timestamp()
    };
    let seconds = (end - start).max(0);
    Some(if seconds < 60 {
        tr!("deerflow.external_tasks.seconds", seconds = seconds)
    } else if seconds < 3600 {
        tr!("deerflow.external_tasks.minutes", minutes = seconds / 60, seconds = seconds % 60)
    } else {
        tr!("deerflow.external_tasks.hours", hours = seconds / 3600, minutes = seconds / 60 % 60)
    })
}

pub(super) fn validate(report: &ExternalDelivery) -> anyhow::Result<()> {
    anyhow::ensure!(
        bounded(&report.agent, 64)
            && bounded(&report.workspace, 32768)
            && report.last_activity.len() <= 512
            && report.note.len() <= 2048
            && report.changes.len() <= 64
            && report.tests.len() <= 32
            && report.changes.iter().all(|f| f.path.len() <= 1030
                && f.diff.len() <= 12300
                && matches!(f.kind.as_str(), "added" | "modified" | "deleted"))
            && report
                .tests
                .iter()
                .all(|t| t.command.len() <= 1030 && t.status.len() <= 64),
        crate::i18n::label("deerflow.external_tasks.invalid_delivery")
    );
    Ok(())
}

impl Waku {
    pub(in crate::app) fn external_running_card(
        &self,
        cx: &mut Context<Self>,
    ) -> Option<AnyElement> {
        let session = self.selected_session()?.id;
        let browser = self.deerflow_tasks.get(&session)?;
        let key = browser.external_updates.first()?;
        let node = &browser.chat_nodes.get(key)?.node;
        let report = node.external.as_ref()?;
        let theme = Theme::current(cx);
        let syncing = browser.activity_syncing();
        let approval = approvals::needs_approval(node);
        let (status, tint) = if syncing {
            (crate::i18n::label("deerflow.tasks.syncing"), theme.text_secondary)
        } else if approval {
            (crate::i18n::label("deerflow.tasks.confirm_required"), theme.warning)
        } else {
            (status_label(&node.status), theme.gauge)
        };
        let activity = if syncing {
            crate::i18n::label("deerflow.external_tasks.checking")
        } else if approval {
            crate::i18n::label("deerflow.external_tasks.waiting_approval")
        } else if report.last_activity.trim().is_empty() {
            crate::i18n::label("deerflow.external_tasks.waiting_progress")
        } else {
            report.last_activity.trim()
        };
        let title = node.description.trim().lines().next().unwrap_or(crate::i18n::label("deerflow.external_tasks.background"));
        let count = browser.external_updates.len();
        let subtitle = if count == 1 {
            SharedString::from(crate::i18n::label("deerflow.external_tasks.background"))
        } else {
            SharedString::from(tr!("deerflow.external_tasks.count", count = count))
        };
        let header = div()
            .flex()
            .items_center()
            .gap(px(8.0))
            .child(icon("icons/terminal.svg", 15.0, theme.text_secondary))
            .child(
                task_text(report.agent.clone(), theme)
                    .font_weight(FontWeight::SEMIBOLD)
                    .text_color(theme.text),
            )
            .child(task_text(subtitle, theme).flex_1().min_w_0().truncate())
            .child(div().size(px(6.0)).flex_none().rounded_full().bg(tint))
            .child(
                task_text(status.to_owned(), theme)
                    .flex_none()
                    .text_color(tint),
            );
        Some(
            div()
                .w_full()
                .min_w_0()
                .flex_none()
                .flex()
                .flex_col()
                .gap(px(5.0))
                .p(px(16.0))
                .rounded(px(12.0))
                .border_1()
                .border_color(theme.border)
                .bg(theme.raised)
                .child(header)
                .child(
                    div()
                        .text_size(sp(14.0))
                        .line_height(sp(19.0))
                        .font_weight(FontWeight::SEMIBOLD)
                        .text_color(theme.text)
                        .truncate()
                        .child(title.chars().take(160).collect::<String>()),
                )
                .child(
                    div()
                        .flex()
                        .items_center()
                        .gap(px(8.0))
                        .child(
                            task_text(activity.to_owned(), theme)
                                .flex_1()
                                .min_w_0()
                                .truncate(),
                        )
                        .when(approval, |row| {
                            row.child(self.locate_approval_button(session, key, "external", cx))
                        })
                        .child(self.external_task_details_button(
                            session,
                            &key.0,
                            &key.1,
                            crate::i18n::label("deerflow.external_tasks.details"),
                            cx,
                        )),
                )
                .into_any_element(),
        )
    }

    pub(in crate::app) fn external_task_details_button(
        &self,
        session: Uuid,
        root_id: &str,
        node_id: &str,
        label: &'static str,
        cx: &mut Context<Self>,
    ) -> Stateful<Div> {
        let theme = Theme::current(cx);
        let id = format!("external-task-details-{session}-{root_id}-{node_id}");
        let focus = self.transcript_control_focus(id.clone(), cx);
        let disabled = self.deerflow_tasks.get(&session).is_some_and(|browser| {
            browser.controls_busy() || browser.transfer.is_some() || browser.save_selecting
        });
        let key = (root_id.to_owned(), node_id.to_owned());
        div()
            .id(SharedString::from(id))
            .track_focus(&focus)
            .tab_index(0)
            .tab_stop(!disabled)
            .flex_none()
            .flex()
            .items_center()
            .gap(px(3.0))
            .px(px(5.0))
            .min_h(px(26.0))
            .rounded(px(5.0))
            .border_1()
            .border_color(gpui::transparent_black())
            .focus_visible(|s| s.border_color(theme.gauge))
            .text_size(sp(12.5))
            .text_color(theme.gauge)
            .child(label)
            .child(icon("icons/chevron-right.svg", 12.0, theme.gauge))
            .when(disabled, |button| button.opacity(0.55))
            .when(!disabled, |button| {
                button
                    .cursor_pointer()
                    .hover(|s| s.bg(theme.overlay))
                    .on_activation(cx, move |this, _, cx| {
                        this.open_external_task_detail(session, &key, cx)
                    })
            })
    }

    pub(in crate::app) fn open_external_task_detail(&mut self, session: Uuid, key: &Key, cx: &mut Context<Self>) {
        let Some(active) = self
            .selected_session()
            .filter(|active| active.id == session)
        else {
            return;
        };
        let native = match &active.provider_cursor {
            Some(ProviderResumeCursor::DeerFlow { session_id }) => Some(session_id.clone()),
            _ => None,
        };
        self.open_right_panel_surface(RightPanelSurface::DeerFlowTasks, cx);
        let browser = self.deerflow_tasks.entry(session).or_default();
        browser.attention.opening = Some(key.clone());
        browser.show_receipts = false;
        browser.show_management = true;
        let action = Action::Get {
            root_id: key.0.clone(),
            node_id: key.1.clone(),
        };
        if !browser.connection.is_empty()
            && browser
                .root_filter
                .as_ref()
                .is_none_or(|root| root == &key.0)
        {
            self.request_deerflow_task(session, action, cx);
            return;
        }
        if browser.nodes.contains_key(key) && browser.selected.as_ref() != Some(key) {
            browser.clear_detail();
            browser.artifact_page = None;
            browser.selected = Some(key.clone());
        }
        if let Some(native) = native
            && browser.queue_task_navigation(&native, action)
        {
            if !self.runtimes.contains_key(&session) {
                self.start_idle_runtime(session, cx);
            }
            self.maybe_refresh_deerflow_tasks(cx);
        }
    }

    pub(super) fn external_task_delivery(
        &self,
        session: Uuid,
        report: &ExternalDelivery,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let theme = Theme::current(cx);
        let selected = self
            .deerflow_tasks
            .get(&session)
            .and_then(|b| b.external_diff);
        let mut view = div().flex().flex_col().gap(px(5.0)).child(task_text(
            tr!("deerflow.external_tasks.workspace", agent = report.agent, path = report.workspace),
            theme,
        ));
        if !report.tests.is_empty() {
            view = view.child(task_text(crate::i18n::label("deerflow.external_tasks.commands"), theme));
        }
        for test in &report.tests {
            let status = match test.status.as_str() {
                "completed" => crate::i18n::label("deerflow.external_tasks.done"),
                "failed" => crate::i18n::label("deerflow.external_tasks.failed"),
                "in_progress" => crate::i18n::label("deerflow.tasks.running"),
                "pending" => crate::i18n::label("deerflow.external_tasks.pending"),
                "" => crate::i18n::label("deerflow.external_tasks.missing"),
                s => s,
            };
            let exit = test
                .exit_code
                .map_or(String::new(), |c| tr!("deerflow.external_tasks.exit", c = c));
            view = view.child(task_text(
                format!("{}\n{status}{exit}", test.command),
                theme,
            ));
        }
        if report.finished {
            view = view.child(task_text(
                tr!("deerflow.external_tasks.changes", count = report.changes.len()),
                theme,
            ));
        }
        if !report.note.is_empty() {
            view = view.child(task_text(report.note.clone(), theme));
        }
        for (index, file) in report.changes.iter().enumerate() {
            let kind = match file.kind.as_str() {
                "added" => crate::i18n::label("deerflow.external_tasks.added"),
                "deleted" => crate::i18n::label("deerflow.external_tasks.deleted"),
                _ => crate::i18n::label("deerflow.external_tasks.modified"),
            };
            view = view.child(task_button(
                SharedString::from(format!("df-external-file-{index}")),
                format!("{kind} · {}", file.path),
                file.diff.is_empty(),
                cx,
                move |this, _, cx| {
                    if let Some(browser) = this.deerflow_tasks.get_mut(&session) {
                        browser.external_diff =
                            (browser.external_diff != Some(index)).then_some(index);
                    }
                    cx.notify();
                },
            ));
            if selected == Some(index) {
                view = view.child(task_text(file.diff.clone(), theme));
            }
        }
        view.into_any_element()
    }
}
