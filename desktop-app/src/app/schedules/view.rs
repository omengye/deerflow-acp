use super::*;
use crate::ui::ActivationExt;

fn column(gap: f32) -> Div {
    div().flex().flex_col().gap(px(gap)).min_w_0()
}

// Only the row stretches across a card. Its controls keep their intrinsic widths.
fn row() -> Div {
    div()
        .flex()
        .items_center()
        .flex_wrap()
        .gap(px(8.0))
        .min_w_0()
}

fn section(theme: Theme) -> Div {
    column(8.0)
        .pt(px(12.0))
        .border_t_1()
        .border_color(theme.border)
}

fn quiet_action(id: impl Into<gpui::ElementId>, theme: Theme) -> Stateful<Div> {
    div()
        .id(id)
        .tab_index(0)
        .h(px(29.0))
        .px(px(6.0))
        .rounded(px(6.0))
        .flex_none()
        .flex()
        .items_center()
        .gap(px(4.0))
        .text_color(theme.text_secondary)
        .text_size(sp(12.5))
        .focus_visible(|style| style.border_1().border_color(theme.accent))
        .hover(|el| el.bg(theme.overlay))
}

fn disclosure(label: &'static str, expanded: bool, theme: Theme) -> Div {
    row().child(label).child(icon(
        if expanded {
            "icons/chevron-up.svg"
        } else {
            "icons/chevron-down.svg"
        },
        12.0,
        theme.text_secondary,
    ))
}

fn badge(label: &'static str, color: Hsla, theme: Theme) -> Div {
    div()
        .px(px(7.0))
        .py(px(2.0))
        .rounded(px(6.0))
        .bg(theme.overlay)
        .text_size(sp(11.5))
        .text_color(color)
        .child(label)
}

fn compact_time(raw: &str) -> String {
    chrono::DateTime::parse_from_rfc3339(raw)
        .map(|time| {
            let format = if time.timestamp().rem_euclid(60) == 0 {
                "%Y-%m-%d %H:%M %:z"
            } else {
                "%Y-%m-%d %H:%M:%S %:z"
            };
            time.format(format).to_string()
        })
        .unwrap_or_else(|_| raw.to_owned())
}

// Only summarize unambiguous fixed times. Keep the original expression in details.
fn simple_cron(expression: &str) -> Option<String> {
    let mut fields = expression.split_whitespace();
    let minute = fields.next()?.parse::<u8>().ok()?;
    let hour = fields.next()?.parse::<u8>().ok()?;
    if hour >= 24 || minute >= 60 || fields.next()? != "*" || fields.next()? != "*" {
        return None;
    }
    let time = format!("{hour:02}:{minute:02}");
    match (fields.next()?, fields.next()) {
        ("*", None) => Some(tr!("deerflow.schedules.daily", time = time)),
        ("1-5", None) => Some(tr!("deerflow.schedules.weekdays", time = time)),
        _ => None,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn schedule_rule_only_shortens_fixed_daily_and_weekday_times() {
        assert_eq!(
            simple_cron("5 9 * * *"),
            Some(tr!("deerflow.schedules.daily", time = "09:05"))
        );
        assert_eq!(
            simple_cron("0 18 * * 1-5"),
            Some(tr!("deerflow.schedules.weekdays", time = "18:00"))
        );
        for rule in [
            "*/5 * * * *",
            "0 9 1 * *",
            "0 9 * 1 *",
            "0 9 * * 6,0",
            "0 24 * * *",
            "0 9 * * * *",
        ] {
            assert_eq!(simple_cron(rule), None, "{rule}");
        }
    }

    #[test]
    fn schedule_timestamps_keep_offsets_and_nonzero_seconds() {
        assert_eq!(
            compact_time("2026-12-15T09:00:00+08:00"),
            "2026-12-15 09:00 +08:00"
        );
        assert_eq!(
            compact_time("2026-12-15T01:00:03Z"),
            "2026-12-15 01:00:03 +00:00"
        );
        assert_eq!(compact_time("unknown"), "unknown");
    }
}

impl Waku {
    pub(in super::super) fn render_schedule_workspace(
        &self,
        window: &Window,
        cx: &mut Context<Self>,
    ) -> Div {
        use super::super::window_chrome::WindowControlSide;

        let theme = Theme::current(cx);
        let s = &self.schedule_page;
        let header = div()
            .flex_none()
            .h(px(48.0))
            .flex()
            .items_center()
            .gap(px(8.0))
            .border_b_1()
            .border_color(theme.border)
            .when(!self.sidebar_visible, |el| {
                el.children(self.render_client_window_controls(WindowControlSide::Left, window, cx))
                    .child(
                        self.window_drag_region(
                            div()
                                .id("schedule-traffic-lights")
                                .w(px(TRAFFIC_LIGHT_CLEARANCE - 8.0))
                                .h_full()
                                .flex_none(),
                            cx,
                        ),
                    )
                    .child(self.render_sidebar_toggle(cx))
                    .child(self.render_history_button(
                        "schedule-back",
                        "icons/arrow-left.svg",
                        true,
                        true,
                        cx,
                    ))
            })
            .child(
                self.window_drag_region(
                    div()
                        .id("schedule-titlebar")
                        .h_full()
                        .flex_1()
                        .min_w_0()
                        .pl(px(if self.sidebar_visible { 22.0 } else { 4.0 }))
                        .flex()
                        .items_center()
                        .child(
                            div()
                                .truncate()
                                .font_weight(FontWeight::MEDIUM)
                                .text_size(sp(16.0))
                                .child(tr!("sidebar.schedules")),
                        ),
                    cx,
                ),
            )
            .children(self.render_client_window_controls(WindowControlSide::Right, window, cx));

        column(0.0)
            .track_focus(&s.focus)
            .tab_group()
            .tab_stop(false)
            .size_full()
            .min_h_0()
            .text_size(sp(13.0))
            .child(header)
            .child(
                div()
                    .relative()
                    .flex_1()
                    .min_h_0()
                    .child(self.render_schedule_list(theme, cx))
                    .child(scrollbar::vertical(&s.scroll, &s.scrollbar)),
            )
    }

    fn render_schedule_status(&self, theme: Theme, cx: &mut Context<Self>) -> Div {
        let s = &self.schedule_page;
        let busy = s.busy();
        let summary = row()
            .text_color(theme.text_secondary)
            .text_size(sp(12.5))
            .when(s.connected && s.status["running"] == true, |el| {
                el.child(div().size(px(7.0)).rounded_full().bg(theme.success))
                    .child(crate::i18n::label("deerflow.schedules.running"))
            })
            .when(s.loaded, |el| {
                el.child(tr!("deerflow.schedules.count", count = s.items.len()))
            })
            .when(self.schedule_inbox.server_unread_count() > 0, |el| {
                el.child(badge(
                    crate::i18n::label("deerflow.schedules.unread_badge"),
                    theme.accent,
                    theme,
                ))
                .child(tr!(
                    "deerflow.schedules.unread_count",
                    count = self.schedule_inbox.server_unread_count()
                ))
            })
            .child(tr!(
                "deerflow.schedules.auto_refresh",
                seconds = REFRESH_SECONDS
            ));
        let actions = row()
            .child(
                quiet_action("schedule-info", theme)
                    .child(disclosure(
                        crate::i18n::label("deerflow.schedules.info"),
                        s.show_info,
                        theme,
                    ))
                    .on_activation(cx, |this, _, cx| {
                        this.schedule_page.show_info = !this.schedule_page.show_info;
                        cx.notify();
                    }),
            )
            .child(df_button(
                "schedule-refresh",
                row()
                    .child(icon("icons/rotate-cw.svg", 13.0, theme.text_secondary))
                    .child(crate::i18n::label("deerflow.settings.refresh_status")),
                busy,
                false,
                theme,
                cx,
                |this, _, cx| this.schedule_refresh(false, cx),
            ));
        let mut body = column(10.0)
            .child(row().justify_between().child(summary).child(actions));
        if s.loaded {
            let inbox_active_count = s.inbox_counts["running"].as_u64().unwrap_or(0)
                + s.inbox_counts["needs_attention"].as_u64().unwrap_or(0)
                + s.inbox_counts["unread"].as_u64().unwrap_or(0);
            let unread_only = s.inbox_counts["unread"].as_u64().unwrap_or(0);
            let inbox_label = if inbox_active_count > 0 {
                format!(
                    "{} ({})",
                    crate::i18n::label("deerflow.schedules.tab_inbox"),
                    inbox_active_count
                )
            } else {
                crate::i18n::label("deerflow.schedules.tab_inbox").to_owned()
            };
            let plans_label = format!(
                "{} ({})",
                crate::i18n::label("deerflow.schedules.tab_plans"),
                s.items.len()
            );
            let tab_bar = row()
                .justify_between()
                .child(
                    row()
                        .child(df_button(
                            "schedule-tab-inbox",
                            inbox_label,
                            busy,
                            s.tab == ScheduleTab::Inbox,
                            theme,
                            cx,
                            |this, _, cx| {
                                this.schedule_page.tab = ScheduleTab::Inbox;
                                this.schedule_page.tab_initialized = true;
                                cx.notify();
                            },
                        ))
                        .child(df_button(
                            "schedule-tab-plans",
                            plans_label,
                            busy,
                            s.tab == ScheduleTab::Plans,
                            theme,
                            cx,
                            |this, _, cx| {
                                this.schedule_page.tab = ScheduleTab::Plans;
                                this.schedule_page.tab_initialized = true;
                                cx.notify();
                            },
                        )),
                )
                .when(s.tab == ScheduleTab::Inbox && unread_only > 0, |el| {
                    el.child(df_button(
                        "schedule-archive-all-unread",
                        crate::i18n::label("deerflow.schedules.archive_all_unread"),
                        busy || !s.ready(),
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            this.schedule_triage(vec![], "archive_all_unread", cx);
                        },
                    ))
                });
            body = body.child(tab_bar);
        }
        body = body.when(s.show_info, |el| {
                el.child(
                    column(6.0)
                        .text_color(theme.text_secondary)
                        .child(crate::i18n::label("deerflow.schedules.management"))
                        .child(crate::i18n::label("deerflow.schedules.timing")),
                )
            });
        if !s.loaded {
            body = body.child(if busy {
                crate::i18n::label("deerflow.schedules.loading")
            } else {
                crate::i18n::label("deerflow.schedules.load_first")
            });
        } else if !s.connected {
            body = body.child(crate::i18n::label("deerflow.schedules.disconnected"));
        } else if s.status["reschedule_version"] != 1 {
            body = body.child(crate::i18n::label("deerflow.schedules.unsupported"));
        } else if s.status["running"] != true {
            body = body.child(tr!(
                "deerflow.schedules.inactive",
                reason = text(&s.status, "error")
            ));
        } else if s.items.is_empty() {
            body = body.child(crate::i18n::label("deerflow.schedules.empty"));
        }
        if let Some(error) = &s.error
            && (s.pending_id().is_none() || s.needs_review)
        {
            body = body.child(div().text_color(theme.danger).child(error.clone()));
        }
        if let Some(error) = &s.connection_error {
            body = body.child(tr!("deerflow.schedules.offline", error = error));
        }
        if let Some(notice) = &s.notice {
            body = body.child(notice.clone());
        }
        if s.needs_review {
            body = body
                .child(crate::i18n::label("deerflow.schedules.review"))
                .child(row().child(df_button(
                    "schedule-reviewed",
                    crate::i18n::label("deerflow.schedules.discard"),
                    busy || !s.connected,
                    false,
                    theme,
                    cx,
                    |this, _, cx| {
                        let s = &mut this.schedule_page;
                        s.needs_review = false;
                        s.cancel_pending();
                        cx.notify();
                    },
                )));
        }
        body
    }
    fn schedule_more(&self, item: &Value, theme: Theme, cx: &mut Context<Self>) -> AnyElement {
        let s = &self.schedule_page;
        let guard = Guard::from_item(item, &s.instance);
        let expanded = s.details_id.as_deref() == Some(&guard.id);
        let locked = s.busy() || !s.ready() || s.pending_id().is_some() || item["active"] == true;
        let key = SharedString::from(format!("schedule-more-{}", guard.id));
        let handle = self.menu_handle(key.clone(), cx);
        let weak = cx.entity().downgrade();
        let trigger = quiet_action(key, theme)
            .w(px(30.0))
            .justify_center()
            .border_1()
            .border_color(theme.border_strong)
            .when(handle.is_open(), |el| el.bg(theme.overlay))
            .tooltip(Tooltip::text(tr_cow!("deerflow.settings.more")))
            .child(icon("icons/ellipsis.svg", 16.0, theme.text_secondary));
        dropdown_menu(
            trigger,
            SharedString::from(format!("schedule-menu-{}", guard.id)),
            &handle,
            MenuAlign::BelowRight,
            move |_| {
                let details = weak.clone();
                let id = guard.id.clone();
                let delete = weak.clone();
                let guard = guard.clone();
                vec![
                    MenuItem::new(
                        if expanded {
                            crate::i18n::label("deerflow.schedules.hide_details")
                        } else {
                            crate::i18n::label("deerflow.schedules.details")
                        },
                        move |_, cx| {
                            let _ = details.update(cx, |this, cx| {
                                let s = &mut this.schedule_page;
                                s.details_id =
                                    (s.details_id.as_deref() != Some(&id)).then(|| id.clone());
                                if s.details_id.is_some() {
                                    s.reveal_task(&id);
                                }
                                cx.notify();
                            });
                        },
                    )
                    .icon("icons/info.svg"),
                    MenuItem::Separator,
                    MenuItem::new(
                        crate::i18n::label("deerflow.schedules.delete"),
                        move |_, cx| {
                            let _ = delete.update(cx, |this, cx| {
                                let s = &mut this.schedule_page;
                                if s.busy() || !s.ready() || s.pending_id().is_some() {
                                    return;
                                }
                                s.error = None;
                                s.notice = None;
                                s.delete = Some(guard.clone());
                                s.reveal_task(&guard.id);
                                cx.notify();
                            });
                        },
                    )
                    .icon("icons/trash.svg")
                    .disabled(locked),
                ]
            },
        )
    }

    fn schedule_actions(&self, item: &Value, theme: Theme, cx: &mut Context<Self>) -> Div {
        let s = &self.schedule_page;
        let locked = s.busy() || !s.ready() || s.pending_id().is_some();
        let active = item["active"] == true;
        let paused = item["paused"] == true;
        let ended = ended_once(item);
        let guard = Guard::from_item(item, &s.instance);
        let id = guard.id.clone();
        row()
            .when(!active, |el| {
                let run_guard = guard.clone();
                el.child(df_button(
                    SharedString::from(format!("schedule-run-now-{}", guard.id)),
                    crate::i18n::label("deerflow.schedules.run_now"),
                    locked,
                    false,
                    theme,
                    cx,
                    move |this, _, cx| this.schedule_run_now(run_guard.clone(), cx),
                ))
            })
            .when(active, |el| {
                let cancel_id = guard.id.clone();
                el.child(
                    df_button(
                        SharedString::from(format!("schedule-stop-{}", guard.id)),
                        crate::i18n::label("deerflow.schedules.stop_run"),
                        s.busy() || !s.ready(),
                        false,
                        theme,
                        cx,
                        move |this, _, cx| this.schedule_cancel_running(cancel_id.clone(), cx),
                    )
                    .text_color(theme.danger)
                    .border_color(theme.danger),
                )
            })
            .child(df_button(
                SharedString::from(format!("schedule-edit-{id}")),
                if ended {
                    crate::i18n::label("deerflow.schedules.rearm")
                } else {
                    crate::i18n::label("deerflow.schedules.reschedule")
                },
                locked || active,
                false,
                theme,
                cx,
                move |this, window, cx| {
                    this.schedule_edit(&id, ended, cx);
                    if this.schedule_page.pending_id() == Some(&id) {
                        window.focus(&this.schedule_page.value.read(cx).focus(), cx);
                    }
                },
            ))
            .when(!ended, |el| {
                el.child(df_button(
                    SharedString::from(format!("schedule-pause-{}", guard.id)),
                    if paused {
                        crate::i18n::label("deerflow.schedules.resume")
                    } else {
                        crate::i18n::label("deerflow.schedules.pause")
                    },
                    locked || (paused && active),
                    false,
                    theme,
                    cx,
                    move |this, _, cx| this.schedule_mutate(guard.clone(), Some(!paused), cx),
                ))
            })
            .child(self.schedule_more(item, theme, cx))
    }

    fn schedule_log_link(
        &self,
        task: &str,
        entry: &Value,
        latest: bool,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Option<Stateful<Div>> {
        let entry_id = text(entry, "id");
        if entry_id.is_empty() {
            return None;
        }
        let running = entry["outcome"]["status"] == "running";
        let expanded = self.schedule_page.log_occurrence_id.as_deref() == Some(entry_id);
        let label = if expanded {
            crate::i18n::label("deerflow.schedules.hide_log")
        } else if running {
            crate::i18n::label("deerflow.schedules.live_log")
        } else {
            crate::i18n::label("deerflow.schedules.view_result")
        };
        let key = if latest {
            format!("schedule-log-latest-{task}")
        } else {
            format!("schedule-log-{entry_id}")
        };
        let task = task.to_owned();
        let entry_id = entry_id.to_owned();
        Some(
            quiet_action(SharedString::from(key), theme)
                .text_color(if running || expanded {
                    theme.accent
                } else {
                    theme.text_secondary
                })
                .child(label)
                .on_activation(cx, move |this, _, cx| {
                    this.schedule_toggle_log(task.clone(), entry_id.clone(), cx);
                }),
        )
    }

    fn schedule_session_link(
        &self,
        task: &str,
        entry: &Value,
        key_prefix: &str,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Option<Stateful<Div>> {
        if text(&entry["outcome"], "session_id").is_empty() {
            return None;
        }
        let entry_id = text(entry, "id").to_owned();
        let task = task.to_owned();
        let key = if key_prefix == "schedule-open" {
            format!("{key_prefix}-{task}")
        } else {
            format!("{key_prefix}-{entry_id}")
        };
        let disabled = self.schedule_page.busy() || entry["outcome"]["status"] == "running";
        Some(
            quiet_action(SharedString::from(key), theme)
                .text_color(theme.accent)
                .child(crate::i18n::label("deerflow.schedules.open"))
                .child(icon("icons/arrow-up-right.svg", 12.0, theme.accent))
                .when(disabled, |el| el.opacity(0.5).tab_stop(false))
                .when(!disabled, |el| {
                    el.on_activation(cx, move |this, window, cx| {
                        this.schedule_open_session(&task, &entry_id, window, cx);
                    })
                }),
        )
    }

    fn schedule_latest(&self, item: &Value, theme: Theme, cx: &mut Context<Self>) -> Div {
        let id = text(&item["spec"], "id").to_owned();
        let s = &self.schedule_page;
        let last = &item["last"];
        let expanded = s.history_id == id;
        let history = quiet_action(SharedString::from(format!("schedule-history-{id}")), theme)
            .child(disclosure(
                crate::i18n::label("deerflow.schedules.history"),
                expanded,
                theme,
            ))
            .when(s.busy(), |el| el.opacity(0.5).tab_stop(false))
            .when(!s.busy(), |el| {
                el.on_activation(cx, {
                    let id = id.clone();
                    move |this, _, cx| {
                        let s = &mut this.schedule_page;
                        s.today_occurrence = None;
                        s.history_id = if s.history_id == id {
                            String::new()
                        } else {
                            id.clone()
                        };
                        s.history.clear();
                        s.history_page = 0;
                        if s.history_id.is_empty() {
                            cx.notify();
                        } else {
                            s.reveal_task(&id);
                            this.schedule_refresh(false, cx);
                        }
                    }
                })
            });
        let mut summary = row().text_size(sp(12.5)).text_color(theme.text_secondary);
        if last.is_null() {
            summary = summary.child(crate::i18n::label("deerflow.schedules.no_runs"));
        } else {
            let unread = last["read"] == false
                && text(last, "notification") != "suppressed"
                && matches!(
                    text(&last["outcome"], "status"),
                    "completed" | "needs_attention" | "unknown" | "cancelled"
                );
            summary = summary
                .when(unread, |el| {
                    el.child(badge(
                        crate::i18n::label("deerflow.schedules.unread_badge"),
                        theme.accent,
                        theme,
                    ))
                })
                .child(tr!(
                    "deerflow.schedules.last_short",
                    time = compact_time(text(last, "due")),
                    status = occurrence_label(last)
                ))
                .children(self.schedule_log_link(&id, last, true, theme, cx))
                .children(self.schedule_session_link(&id, last, "schedule-open", theme, cx));
        }
        row().justify_between().child(summary).child(history)
    }

    fn schedule_followup_link(
        &self,
        entry: &Value,
        fallback_name: &str,
        key_prefix: &str,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Stateful<Div> {
        let occ_id = text(entry, "id");
        let entry_clone = entry.clone();
        let fallback_name = fallback_name.to_owned();
        let disabled = self.schedule_page.busy() || entry["outcome"]["status"] == "running";
        quiet_action(SharedString::from(format!("{key_prefix}-{occ_id}")), theme)
            .text_color(theme.text_secondary)
            .child(crate::i18n::label("deerflow.schedules.followup_bot"))
            .when(disabled, |el| el.opacity(0.5).tab_stop(false))
            .when(!disabled, |el| {
                el.on_activation(cx, move |this, window, cx| {
                    this.schedule_followup_in_bot(&entry_clone, &fallback_name, window, cx);
                })
            })
    }

    fn render_inline_approvals(
        &self,
        entry: &Value,
        key_prefix: &str,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Option<Div> {
        let (id, expected_version, approvals) = inline_approvals(entry)?;
        let s = &self.schedule_page;
        let disabled = s.busy() || !s.ready();
        let occ_id = id.to_owned();
        let mut box_col = column(6.0)
            .p(px(10.0))
            .rounded(px(8.0))
            .bg(theme.overlay)
            .border_1()
            .border_color(theme.warning);
        for req in approvals {
            let intent_id = text(req, "id").to_owned();
            let tool_name = text(req, "toolName");
            let summary = text(req, "argumentsSummary");
            let allow_occ = occ_id.clone();
            let allow_intent = intent_id.clone();
            let reject_occ = occ_id.clone();
            let reject_intent = intent_id.clone();
            let mut item_col = column(4.0).child(
                row()
                    .justify_between()
                    .child(
                        div()
                            .font_weight(FontWeight::MEDIUM)
                            .text_color(theme.warning)
                            .text_size(sp(12.5))
                            .child(tr!(
                                "deerflow.schedules.approval_prompt",
                                tool = tool_name
                            )),
                    )
                    .child(
                        row()
                            .child(df_button(
                                SharedString::from(format!(
                                    "{key_prefix}-allow-{occ_id}-{intent_id}"
                                )),
                                crate::i18n::label("deerflow.schedules.approve_allow"),
                                disabled,
                                true,
                                theme,
                                cx,
                                move |this, _, cx| {
                                    this.schedule_approve_occurrence(
                                        allow_occ.clone(),
                                        allow_intent.clone(),
                                        "allow_once",
                                        expected_version,
                                        cx,
                                    );
                                },
                            ))
                            .child(
                                df_button(
                                    SharedString::from(format!(
                                        "{key_prefix}-reject-{occ_id}-{intent_id}"
                                    )),
                                    crate::i18n::label("deerflow.schedules.approve_reject"),
                                    disabled,
                                    false,
                                    theme,
                                    cx,
                                    move |this, _, cx| {
                                        this.schedule_approve_occurrence(
                                            reject_occ.clone(),
                                            reject_intent.clone(),
                                            "reject_once",
                                            expected_version,
                                            cx,
                                        );
                                    },
                                )
                                .text_color(theme.danger)
                                .border_color(theme.danger),
                            ),
                    ),
            );
            if !summary.is_empty() {
                item_col = item_col.child(
                    div()
                        .text_size(sp(12.0))
                        .text_color(theme.text_secondary)
                        .child(summary.to_owned()),
                );
            }
            box_col = box_col.child(item_col);
        }
        Some(box_col)
    }

    fn render_schedule_card(&self, item: &Value, theme: Theme, cx: &mut Context<Self>) -> Div {
        let s = &self.schedule_page;
        let spec = &item["spec"];
        let id = text(spec, "id");
        let name = text(spec, "name");
        let active = item["active"] == true;
        let paused = item["paused"] == true;
        let plan_color = if !paused {
            theme.success
        } else if matches!(
            text(item, "pause_reason"),
            "invalid_spec" | "needs_attention" | "interrupted"
        ) {
            theme.warning
        } else {
            theme.text_secondary
        };
        let title = row()
            .flex_1()
            .min_w(px(150.0))
            .child(
                div()
                    .min_w_0()
                    .text_size(sp(14.0))
                    .font_weight(FontWeight::MEDIUM)
                    .child(if name.is_empty() { id } else { name }.to_owned()),
            )
            .child(badge(plan_label(item), plan_color, theme))
            .when(active, |el| {
                el.child(badge(outcome_label("running"), theme.accent, theme))
            });
        let rule = if spec["kind"] == "cron" {
            simple_cron(text(spec, "cron")).unwrap_or_else(|| schedule_rule(item))
        } else {
            schedule_rule(item)
        };
        let timing = row()
            .gap(px(12.0))
            .child(div().text_color(theme.text_secondary).child(format!(
                "{} · {}",
                rule,
                text(spec, "timezone")
            )))
            .when(!ended_once(item), |el| {
                if paused {
                    el.child(crate::i18n::label("deerflow.schedules.paused_short"))
                } else if text(item, "next_local").is_empty() {
                    el.child(tr!(
                        "deerflow.schedules.next_short",
                        time = crate::i18n::label("file_picker.none")
                    ))
                } else {
                    el.child(tr!(
                        "deerflow.schedules.next_short",
                        time = compact_time(text(item, "next_local"))
                    ))
                }
            });
        let mut card = column(7.0)
            .p(px(16.0))
            .rounded(px(12.0))
            .bg(theme.raised)
            .child(
                row()
                    .justify_between()
                    .child(title)
                    .child(self.schedule_actions(item, theme, cx)),
            )
            .child(timing)
            .child(self.schedule_latest(item, theme, cx))
            .when(active, |el| {
                let last = &item["last"];
                let phase = progress_phase_label(
                    text(last, "progress_phase"),
                    text(last, "current_tool"),
                );
                let elapsed = format_elapsed_ms(
                    last["started_ms"].as_i64().unwrap_or(0),
                    last["finished_ms"].as_i64().unwrap_or(0),
                );
                let tools = last["outcome"]["tool_calls"].as_u64().unwrap_or(0);
                el.child(
                    div()
                        .text_color(theme.accent)
                        .text_size(sp(12.5))
                        .child(tr!(
                            "deerflow.schedules.progress_line",
                            phase = phase,
                            elapsed = elapsed,
                            tools = tools
                        )),
                )
            })
            .when_some(
                {
                    let last = &item["last"];
                    let status = text(&last["outcome"], "status");
                    if matches!(status, "needs_attention" | "unknown" | "cancelled") {
                        attention_reason_label(text(&last["outcome"], "attention_reason"))
                    } else {
                        None
                    }
                },
                |el, reason| {
                    el.child(
                        div()
                            .text_color(theme.warning)
                            .text_size(sp(12.5))
                            .child(reason),
                    )
                },
            )
            .when_some(
                self.render_inline_approvals(&item["last"], "plan-approval", theme, cx),
                |el, box_col| el.child(box_col),
            )
            .when_some(failure_streak(item), |el, warning| {
                el.child(div().text_color(theme.warning).child(warning))
            });
        if s.pending_id() == Some(id) {
            card = card.child(self.render_schedule_pending(theme, cx));
        }
        if s.log_schedule_id == id && s.log_occurrence_id.is_some() {
            card = card.child(self.render_schedule_log_drawer(id, name, theme, cx));
        }
        if s.details_id.as_deref() == Some(id) {
            card = card.child(self.render_schedule_details(item, theme, cx));
        }
        if s.history_id == id && !id.is_empty() {
            card = card.child(self.render_schedule_history(item, theme, cx));
        }
        card
    }

    fn render_schedule_pending(&self, theme: Theme, cx: &mut Context<Self>) -> Div {
        let s = &self.schedule_page;
        let mut panel = section(theme);
        if let Some(error) = &s.error
            && !s.needs_review
        {
            panel = panel.child(div().text_color(theme.danger).child(error.clone()));
        }
        if let Some(draft) = &s.draft {
            return panel.child(self.render_schedule_editor(draft, theme, cx));
        }
        if let Some(guard) = s.delete.as_ref().or(s.confirm_full.as_ref()) {
            let full = s.confirm_full.is_some();
            let item = s.item(&guard.id);
            let valid = guard.matches(&s.items, &s.instance)
                && item.is_some_and(|item| item["active"] != true);
            let name = item
                .map(|item| text(&item["spec"], "name"))
                .filter(|name| !name.is_empty())
                .unwrap_or(&guard.id);
            panel = panel
                .child(if full {
                    tr!("deerflow.schedules.full_prompt", name = name)
                } else {
                    tr!("deerflow.schedules.delete_prompt", name = name)
                })
                .when(!valid, |el| {
                    el.child(crate::i18n::label("deerflow.schedules.reselect"))
                })
                .child(
                    row()
                        .justify_end()
                        .child(df_button(
                            "schedule-delete-cancel",
                            crate::i18n::label("common.cancel"),
                            s.busy(),
                            false,
                            theme,
                            cx,
                            |this, window, cx| this.schedule_escape(window, cx),
                        ))
                        .child(
                            df_button(
                                if full {
                                    "schedule-full-confirm"
                                } else {
                                    "schedule-delete-confirm"
                                },
                                if full {
                                    crate::i18n::label("deerflow.channels.authorize")
                                } else {
                                    crate::i18n::label("common.confirm_delete")
                                },
                                s.busy() || !s.ready() || !valid,
                                false,
                                theme,
                                cx,
                                {
                                    let guard = guard.clone();
                                    move |this, _, cx| {
                                        if full {
                                            let page = &this.schedule_page;
                                            if !page.busy()
                                                && page.ready()
                                                && page
                                                    .confirm_full
                                                    .as_ref()
                                                    .is_some_and(|g| g.id == guard.id)
                                                && guard.matches(&page.items, &page.instance)
                                                && page
                                                    .item(&guard.id)
                                                    .is_some_and(|item| item["active"] != true)
                                            {
                                                this.schedule_dispatch(
                                                    guard.approval_request("full_access"),
                                                    false,
                                                    cx,
                                                );
                                            }
                                        } else {
                                            this.schedule_mutate(guard.clone(), None, cx);
                                        }
                                    }
                                },
                            )
                            .text_color(theme.danger)
                            .border_color(theme.danger)
                            .bg(theme.danger_soft),
                        ),
                );
        }
        panel
    }

    fn render_schedule_editor(&self, draft: &Draft, theme: Theme, cx: &mut Context<Self>) -> Div {
        let s = &self.schedule_page;
        let busy = s.busy();
        let stale = !draft.guard.matches(&s.items, &s.instance)
            || s.item(&draft.guard.id)
                .is_some_and(|item| item["active"] == true);
        let disabled = busy || !s.ready() || stale;
        let mut editor = column(10.0).child(if draft.rearm {
            crate::i18n::label("deerflow.schedules.rearm")
        } else {
            crate::i18n::label("deerflow.schedules.edit")
        });
        if stale {
            editor = editor.child(crate::i18n::label("deerflow.schedules.draft_stale"));
        }
        let mut kinds = div().flex().flex_wrap().gap(px(8.0));
        for (kind, label) in [
            ("once", crate::i18n::label("deerflow.schedules.once")),
            (
                "interval",
                crate::i18n::label("deerflow.schedules.interval"),
            ),
            ("cron", "Cron"),
        ] {
            kinds = kinds.child(df_button(
                SharedString::from(format!("schedule-kind-{kind}")),
                label,
                disabled || draft.rearm,
                draft.kind == kind,
                theme,
                cx,
                move |this, _, cx| this.schedule_change_kind(kind, cx),
            ));
        }
        editor = editor
            .child(kinds)
            .child(match draft.kind.as_str() {
                "once" => crate::i18n::label("deerflow.schedules.run_at"),
                "interval" => crate::i18n::label("deerflow.schedules.seconds"),
                _ => crate::i18n::label("deerflow.schedules.cron"),
            })
            .child(s.value.clone())
            .child(crate::i18n::label("deerflow.schedules.timezone"))
            .child(s.timezone.clone())
            .child(if draft.rearm {
                crate::i18n::label("deerflow.schedules.once_hint")
            } else {
                crate::i18n::label("deerflow.schedules.edit_hint")
            });
        let timing = s.timing(cx).ok();
        if let Some((payload, next)) = &s.preview
            && timing.as_ref() == Some(payload)
            && !stale
        {
            editor = editor.child(tr!("deerflow.schedules.preview", next = next));
        }
        editor = editor.child(
            div()
                .flex()
                .flex_wrap()
                .gap(px(8.0))
                .child(df_button(
                    "schedule-preview",
                    crate::i18n::label("deerflow.schedules.preview_time"),
                    disabled,
                    false,
                    theme,
                    cx,
                    |this, _, cx| this.schedule_save(true, cx),
                ))
                .child(df_button(
                    "schedule-save",
                    crate::i18n::label("deerflow.schedules.save_time"),
                    disabled,
                    true,
                    theme,
                    cx,
                    |this, _, cx| this.schedule_save(false, cx),
                ))
                .child(df_button(
                    "schedule-cancel",
                    crate::i18n::label("deerflow.schedules.cancel_edit"),
                    busy,
                    false,
                    theme,
                    cx,
                    |this, window, cx| this.schedule_escape(window, cx),
                )),
        );
        editor
    }

    fn render_schedule_details(&self, item: &Value, theme: Theme, cx: &mut Context<Self>) -> Div {
        let spec = &item["spec"];
        let id = text(spec, "id");
        let page = &self.schedule_page;
        let disabled =
            page.busy() || !page.ready() || page.pending_id().is_some() || item["active"] == true;
        let mut modes = row().flex_wrap();
        for choice in RuntimeMode::DEERFLOW_MODES {
            let mode = choice.deerflow_approval().unwrap();
            let active = spec["approval"] == mode;
            let guard = Guard::from_item(item, &page.instance);
            modes = modes.child(df_button(
                SharedString::from(format!("schedule-approval-{mode}")),
                crate::app::deerflow_approval::mode_label(choice),
                disabled || active,
                active,
                theme,
                cx,
                move |this, _, cx| {
                    let page = &this.schedule_page;
                    if page.busy()
                        || !page.ready()
                        || page.pending_id().is_some()
                        || !guard.matches(&page.items, &page.instance)
                        || page
                            .item(&guard.id)
                            .is_none_or(|item| item["active"] == true)
                    {
                        this.schedule_page.error =
                            Some(crate::i18n::label("deerflow.schedules.stale").into());
                        cx.notify();
                        return;
                    }
                    if mode == "full_access" {
                        this.schedule_page.confirm_full = Some(guard.clone());
                        this.schedule_page.reveal_task(&guard.id);
                        cx.notify();
                        return;
                    }
                    let request = guard.approval_request(mode);
                    this.schedule_dispatch(request, false, cx);
                },
            ));
        }
        let mut details = section(theme)
            .child(tr!(
                "deerflow.schedules.rule",
                rule = schedule_rule(item),
                timezone = text(spec, "timezone")
            ))
            .child(tr!(
                "deerflow.channels.permissions",
                policy = permission_label(text(spec, "approval"))
            ))
            .child(modes)
            .child(tr!(
                "deerflow.schedules.source",
                source = if text(&spec["source"], "kind").is_empty() {
                    crate::i18n::label("deerflow.schedules.local")
                } else {
                    text(&spec["source"], "kind")
                },
                notification = if spec["notify"].is_object() {
                    tr!(
                        "deerflow.schedules.notify_rule",
                        channel = notify_destination_label(&spec["notify"]),
                        when = notify_when_label(&spec["notify"])
                    )
                } else if !text(spec, "notify_wechat").is_empty() {
                    "wechat".to_owned()
                } else {
                    crate::i18n::label("deerflow.schedules.history_only").to_owned()
                }
            ))
            .child({
                let notify = &spec["notify"];
                if is_bot_current_notify(notify) {
                    row()
                        .child(badge(
                            crate::i18n::label("deerflow.schedules.routed_to_bot"),
                            theme.accent,
                            theme,
                        ))
                } else {
                    let guard = Guard::from_item(item, &page.instance);
                    let existing_when = text(notify, "when").to_owned();
                    row().child(df_button(
                        SharedString::from(format!("schedule-route-bot-{id}")),
                        crate::i18n::label("deerflow.schedules.route_to_bot"),
                        disabled,
                        false,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.schedule_set_notify_bot(guard.clone(), existing_when.clone(), cx);
                        },
                    ))
                }
            })
            .child(div().text_color(theme.text_secondary).child(tr!(
                "deerflow.schedules.workspace",
                path = text(spec, "workspace")
            )))
            .child(div().text_color(theme.text_secondary).child(tr!(
                "deerflow.schedules.summary",
                summary = text(spec, "prompt")
            )))
            .child(div().text_color(theme.text_secondary).child(tr!(
                "deerflow.schedules.identity",
                id = id,
                version = item["revision"]
            )));
        let last = &item["last"];
        if !text(last, "notification").is_empty() {
            details = details.child(tr!(
                "deerflow.schedules.delivery",
                status = notification_label(text(last, "notification"))
            ));
        }
        if !text(&last["outcome"], "text").is_empty() {
            details = details.child(text(&last["outcome"], "text").to_owned());
        }
        details.child(
            row().child(
                quiet_action("schedule-hide-details", theme)
                    .child(crate::i18n::label("deerflow.schedules.hide_details"))
                    .on_activation(cx, |this, _, cx| {
                        this.schedule_page.details_id = None;
                        cx.notify();
                    }),
            ),
        )
    }

    fn render_schedule_log_drawer(
        &self,
        task_id: &str,
        fallback_name: &str,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Div {
        let s = &self.schedule_page;
        let occ = s.log_occurrence.as_ref();
        let status_text = occ.map(occurrence_status_label).unwrap_or_else(|| outcome_label("running"));
        let started_ms = occ.and_then(|o| o["started_ms"].as_i64()).unwrap_or(0);
        let finished_ms = occ.and_then(|o| o["finished_ms"].as_i64()).unwrap_or(0);
        let tool_calls = occ
            .and_then(|o| o["outcome"]["tool_calls"].as_u64())
            .unwrap_or(0);
        let mut panel = section(theme)
            .p(px(12.0))
            .rounded(px(8.0))
            .bg(theme.overlay)
            .child(
                row()
                    .justify_between()
                    .child(
                        row()
                            .child(
                                div()
                                    .font_weight(FontWeight::MEDIUM)
                                    .child(tr!(
                                        "deerflow.schedules.log_title",
                                        status = status_text
                                    )),
                            )
                            .when(started_ms > 0, |el| {
                                el.child(
                                    div()
                                        .text_color(theme.text_secondary)
                                        .text_size(sp(12.0))
                                        .child(format_elapsed_ms(started_ms, finished_ms)),
                                )
                            })
                            .when(tool_calls > 0, |el| {
                                el.child(
                                    div()
                                        .text_color(theme.text_secondary)
                                        .text_size(sp(12.0))
                                        .child(tr!(
                                            "deerflow.schedules.log_tools",
                                            count = tool_calls
                                        )),
                                )
                            }),
                    )
                    .child(
                        row()
                            .children(occ.map(|o| {
                                self.schedule_followup_link(
                                    o,
                                    fallback_name,
                                    "schedule-log-followup",
                                    theme,
                                    cx,
                                )
                            }))
                            .children(
                                occ.and_then(|o| {
                                    self.schedule_session_link(
                                        task_id,
                                        o,
                                        "schedule-log-open",
                                        theme,
                                        cx,
                                    )
                                }),
                            )
                            .child(df_button(
                                "schedule-log-refresh",
                                crate::i18n::label("common.refresh"),
                                s.log_in_flight,
                                false,
                                theme,
                                cx,
                                |this, _, cx| this.schedule_poll_occurrence_events(false, cx),
                            ))
                            .child(quiet_action("schedule-log-close", theme)
                                .child(crate::i18n::label("deerflow.schedules.hide_log"))
                                .on_activation(cx, |this, _, cx| {
                                    this.schedule_page.clear_log();
                                    cx.notify();
                                })),
                    ),
            );

        if let Some(error) = &s.log_error {
            panel = panel.child(div().text_color(theme.danger).child(error.clone()));
        }
        if let Some(o) = occ
            && let Some(reason) = attention_reason_label(text(&o["outcome"], "attention_reason"))
        {
            panel = panel.child(div().text_color(theme.warning).child(reason));
        }
        if let Some(o) = occ
            && let Some(approval_box) =
                self.render_inline_approvals(o, "drawer-approval", theme, cx)
        {
            panel = panel.child(approval_box);
        }

        if s.log_loading && s.log_events.is_empty() && occ.is_none() {
            return panel.child(
                div()
                    .text_color(theme.text_secondary)
                    .child(crate::i18n::label("deerflow.schedules.reading")),
            );
        }

        let mut tool_rows: Vec<Div> = Vec::new();
        let mut live_text = String::new();
        for ev in &s.log_events {
            match text(ev, "kind") {
                "text_delta" => {
                    live_text.push_str(text(ev, "text"));
                }
                "tool_start" => {
                    let name = text(ev, "tool_name");
                    let summary = text(ev, "summary");
                    let line = if summary.is_empty() {
                        format!("▶ {name}")
                    } else {
                        format!("▶ {name} · {summary}")
                    };
                    tool_rows.push(
                        div()
                            .text_size(sp(12.0))
                            .text_color(theme.text_secondary)
                            .child(line),
                    );
                }
                "tool_end" => {
                    let name = text(ev, "tool_name");
                    let status = text(ev, "status");
                    let summary = text(ev, "summary");
                    let line = if summary.is_empty() {
                        format!("✓ {name} ({status})")
                    } else {
                        format!("✓ {name} ({status}) · {summary}")
                    };
                    tool_rows.push(
                        div()
                            .text_size(sp(12.0))
                            .text_color(theme.text_secondary)
                            .child(line),
                    );
                }
                "plan_update" | "budget_exhausted" | "output_limit" | "no_progress" => {
                    let summary = text(ev, "summary");
                    if !summary.is_empty() {
                        tool_rows.push(
                            div()
                                .text_size(sp(12.0))
                                .text_color(theme.warning)
                                .child(format!("[{}] {}", text(ev, "kind"), summary)),
                        );
                    }
                }
                _ => {}
            }
        }

        if !tool_rows.is_empty() {
            let mut trace = column(3.0).child(
                div()
                    .text_size(sp(12.0))
                    .font_weight(FontWeight::MEDIUM)
                    .text_color(theme.text_secondary)
                    .child(tr!(
                        "deerflow.schedules.log_tools",
                        count = tool_rows.len()
                    )),
            );
            for row_el in tool_rows.into_iter().rev().take(24).rev() {
                trace = trace.child(row_el);
            }
            panel = panel.child(trace);
        }

        let final_text = occ
            .map(|o| text(&o["outcome"], "text"))
            .unwrap_or("")
            .trim();
        let display_text = if !final_text.is_empty() {
            final_text.to_owned()
        } else {
            live_text.trim().to_owned()
        };
        if !display_text.is_empty() {
            panel = panel.child(
                column(4.0)
                    .child(
                        div()
                            .text_size(sp(12.0))
                            .font_weight(FontWeight::MEDIUM)
                            .text_color(theme.text_secondary)
                            .child(crate::i18n::label("deerflow.schedules.log_output")),
                    )
                    .child(
                        div()
                            .p(px(10.0))
                            .rounded(px(6.0))
                            .bg(theme.raised)
                            .text_size(sp(12.5))
                            .child(display_text),
                    ),
            );
        } else if s.log_events.is_empty() {
            panel = panel.child(
                div()
                    .text_color(theme.text_secondary)
                    .child(crate::i18n::label("deerflow.schedules.log_empty")),
            );
        }
        panel
    }

    fn render_schedule_history(&self, item: &Value, theme: Theme, cx: &mut Context<Self>) -> Div {
        let s = &self.schedule_page;
        let busy = s.busy();
        let mut card = section(theme);
        card = card.child(crate::i18n::label("deerflow.schedules.history_hint"));
        if s.history.is_empty() {
            card = card.child(if !s.connected {
                crate::i18n::label("deerflow.schedules.history_unavailable")
            } else if busy {
                crate::i18n::label("deerflow.schedules.reading")
            } else {
                crate::i18n::label("deerflow.schedules.history_empty")
            });
        }
        for entry in s
            .history
            .iter()
            .skip(s.history_page * PAGE_SIZE)
            .take(PAGE_SIZE)
        {
            let unread = entry["read"] == false
                && text(entry, "notification") != "suppressed"
                && matches!(
                    text(&entry["outcome"], "status"),
                    "completed" | "needs_attention" | "unknown" | "cancelled"
                );
            let mut run = column(4.0)
                .when(s.today_occurrence.as_deref() == Some(text(entry, "id")), |row| {
                    row.border_l_2().border_color(theme.accent).pl(px(6.0)).bg(theme.overlay)
                })
                .child(
                    row()
                        .justify_between()
                        .child(
                            row()
                                .when(unread, |el| {
                                    el.child(badge(
                                        crate::i18n::label("deerflow.schedules.unread_badge"),
                                        theme.accent,
                                        theme,
                                    ))
                                })
                                .child(format!(
                                    "{} · {}",
                                    compact_time(text(entry, "due")),
                                    occurrence_label(entry)
                                )),
                        )
                        .child(
                            row()
                                .children(self.schedule_log_link(
                                    text(&item["spec"], "id"),
                                    entry,
                                    false,
                                    theme,
                                    cx,
                                ))
                                .children(self.schedule_session_link(
                                    text(&item["spec"], "id"),
                                    entry,
                                    "schedule-history-open",
                                    theme,
                                    cx,
                                )),
                        ),
                );
            if let Some(reason) =
                attention_reason_label(text(&entry["outcome"], "attention_reason"))
            {
                run = run.child(
                    div()
                        .text_color(theme.warning)
                        .text_size(sp(12.0))
                        .child(reason),
                );
            }
            if !text(&entry["outcome"], "text").is_empty() {
                run = run.child(
                    div()
                        .text_color(theme.text_secondary)
                        .child(text(&entry["outcome"], "text").to_owned()),
                );
            }
            if !text(entry, "notification").is_empty() {
                run = run.child(div().text_color(theme.text_secondary).child(tr!(
                    "deerflow.schedules.delivery",
                    status = notification_label(text(entry, "notification"))
                )));
            }
            card = card.child(run);
        }
        if s.history.len() > PAGE_SIZE {
            card = card.child(
                row()
                    .child(df_button(
                        "schedule-history-prev",
                        crate::i18n::label("deerflow.schedules.previous"),
                        busy || s.history_page == 0,
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            this.schedule_page.history_page =
                                this.schedule_page.history_page.saturating_sub(1);
                            cx.notify();
                        },
                    ))
                    .child(df_button(
                        "schedule-history-next",
                        crate::i18n::label("deerflow.schedules.next_page"),
                        busy || (s.history_page + 1) * PAGE_SIZE >= s.history.len(),
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            this.schedule_page.history_page += 1;
                            cx.notify();
                        },
                    )),
            );
        }
        card
    }

    fn render_inbox_card(&self, entry: &Value, theme: Theme, cx: &mut Context<Self>) -> Div {
        let s = &self.schedule_page;
        let occ_id = text(entry, "id").to_owned();
        let schedule_id = text(entry, "schedule_id").to_owned();
        let name = {
            let n = text(entry, "schedule_name");
            if n.is_empty() {
                schedule_id.as_str()
            } else {
                n
            }
        };
        let status = text(&entry["outcome"], "status");
        let bucket = inbox_triage_bucket(entry);
        let running = status == "running";
        let status_color = match status {
            "running" => theme.accent,
            "completed" => theme.success,
            "needs_attention" | "unknown" => theme.warning,
            _ => theme.text_secondary,
        };
        let busy = s.busy() || !s.ready();
        let mut actions = row()
            .children(self.schedule_log_link(&schedule_id, entry, false, theme, cx))
            .children(self.schedule_session_link(
                &schedule_id,
                entry,
                "schedule-inbox-open",
                theme,
                cx,
            ));
        if !running {
            actions = actions.child(self.schedule_followup_link(
                entry,
                name,
                "inbox-followup",
                theme,
                cx,
            ));
        }
        if running {
            let cancel_id = schedule_id.clone();
            actions = actions.child(
                df_button(
                    SharedString::from(format!("inbox-stop-{occ_id}")),
                    crate::i18n::label("deerflow.schedules.stop_run"),
                    busy,
                    false,
                    theme,
                    cx,
                    move |this, _, cx| this.schedule_cancel_running(cancel_id.clone(), cx),
                )
                .text_color(theme.danger)
                .border_color(theme.danger),
            );
        } else if matches!(bucket, "archived" | "auto_archived") {
            let unread_id = occ_id.clone();
            actions = actions.child(df_button(
                SharedString::from(format!("inbox-unread-{occ_id}")),
                crate::i18n::label("deerflow.schedules.mark_unread"),
                busy,
                false,
                theme,
                cx,
                move |this, _, cx| {
                    this.schedule_triage(vec![unread_id.clone()], "unread", cx);
                },
            ));
        } else {
            let archive_id = occ_id.clone();
            actions = actions.child(df_button(
                SharedString::from(format!("inbox-archive-{occ_id}")),
                crate::i18n::label("deerflow.schedules.archive"),
                busy,
                false,
                theme,
                cx,
                move |this, _, cx| {
                    this.schedule_triage(vec![archive_id.clone()], "archive", cx);
                },
            ));
        }
        let title_row = row()
            .flex_1()
            .min_w(px(150.0))
            .child(
                div()
                    .min_w_0()
                    .text_size(sp(14.0))
                    .font_weight(FontWeight::MEDIUM)
                    .child(name.to_owned()),
            )
            .child(badge(occurrence_status_label(entry), status_color, theme))
            .when(bucket == "auto_archived", |el| {
                el.child(badge(
                    crate::i18n::label("deerflow.schedules.auto_archived"),
                    theme.text_secondary,
                    theme,
                ))
            });
        let mut card = column(7.0)
            .p(px(14.0))
            .rounded(px(12.0))
            .bg(theme.raised)
            .child(row().justify_between().child(title_row).child(actions))
            .child(
                div()
                    .text_size(sp(12.0))
                    .text_color(theme.text_secondary)
                    .child(format!(
                        "{} · {}",
                        compact_time(text(entry, "due")),
                        occurrence_label(entry)
                    )),
            );
        if running {
            let phase =
                progress_phase_label(text(entry, "progress_phase"), text(entry, "current_tool"));
            let elapsed = format_elapsed_ms(
                entry["started_ms"].as_i64().unwrap_or(0),
                entry["finished_ms"].as_i64().unwrap_or(0),
            );
            let tools = entry["outcome"]["tool_calls"].as_u64().unwrap_or(0);
            card = card.child(
                div()
                    .text_color(theme.accent)
                    .text_size(sp(12.5))
                    .child(tr!(
                        "deerflow.schedules.progress_line",
                        phase = phase,
                        elapsed = elapsed,
                        tools = tools
                    )),
            );
        }
        if let Some(reason) = attention_reason_label(text(&entry["outcome"], "attention_reason")) {
            card = card.child(
                div()
                    .text_color(theme.warning)
                    .text_size(sp(12.5))
                    .child(reason),
            );
        }
        if let Some(approval_box) = self.render_inline_approvals(entry, "inbox-approval", theme, cx)
        {
            card = card.child(approval_box);
        }
        if !text(&entry["outcome"], "text").is_empty() {
            card = card.child(
                div()
                    .text_color(theme.text_secondary)
                    .text_size(sp(12.5))
                    .child(text(&entry["outcome"], "text").to_owned()),
            );
        }
        if s.log_occurrence_id.as_deref() == Some(occ_id.as_str()) {
            card = card.child(self.render_schedule_log_drawer(&schedule_id, name, theme, cx));
        }
        card
    }

    fn render_schedule_inbox(&self, theme: Theme, cx: &mut Context<Self>) -> Vec<Div> {
        let s = &self.schedule_page;
        let mut running_items = Vec::new();
        let mut attention_items = Vec::new();
        let mut unread_items = Vec::new();
        let mut archived_items = Vec::new();
        for entry in &s.inbox {
            match inbox_triage_bucket(entry) {
                "running" => running_items.push(entry),
                "needs_attention" => attention_items.push(entry),
                "unread" => unread_items.push(entry),
                _ => archived_items.push(entry),
            }
        }
        let mut sections = Vec::new();
        if running_items.is_empty() && attention_items.is_empty() && unread_items.is_empty() {
            sections.push(
                div()
                    .p(px(18.0))
                    .rounded(px(12.0))
                    .bg(theme.raised)
                    .text_color(theme.text_secondary)
                    .child(crate::i18n::label("deerflow.schedules.inbox_zero")),
            );
        }
        for (title, color, group) in [
            (
                tr!("deerflow.schedules.group_running", count = running_items.len()),
                theme.accent,
                running_items,
            ),
            (
                tr!(
                    "deerflow.schedules.group_needs_attention",
                    count = attention_items.len()
                ),
                theme.warning,
                attention_items,
            ),
            (
                tr!("deerflow.schedules.group_unread", count = unread_items.len()),
                theme.text,
                unread_items,
            ),
        ] {
            if group.is_empty() {
                continue;
            }
            let mut sec = column(8.0).child(
                div()
                    .text_size(sp(12.5))
                    .font_weight(FontWeight::MEDIUM)
                    .text_color(color)
                    .child(title),
            );
            for entry in group {
                sec = sec.child(self.render_inbox_card(entry, theme, cx));
            }
            sections.push(sec);
        }
        if !archived_items.is_empty() {
            let mut sec = column(8.0).child(
                quiet_action("schedule-toggle-archived", theme)
                    .child(tr!(
                        "deerflow.schedules.group_archived",
                        count = archived_items.len()
                    ))
                    .child(icon(
                        if s.show_archived {
                            "icons/chevron-up.svg"
                        } else {
                            "icons/chevron-down.svg"
                        },
                        12.0,
                        theme.text_secondary,
                    ))
                    .on_activation(cx, |this, _, cx| {
                        this.schedule_page.show_archived = !this.schedule_page.show_archived;
                        cx.notify();
                    }),
            );
            if s.show_archived {
                for entry in archived_items {
                    sec = sec.child(self.render_inbox_card(entry, theme, cx));
                }
            }
            sections.push(sec);
        }
        sections
    }

    fn render_schedule_list(&self, theme: Theme, cx: &mut Context<Self>) -> Stateful<Div> {
        let s = &self.schedule_page;
        let busy = s.busy() || s.pending_id().is_some();
        let content = |item: Div| item.flex_none().w_full().max_w(px(940.0)).mx_auto();
        let mut status = self.render_schedule_status(theme, cx);
        // A remote deletion must leave the stale form reachable for cancellation.
        if s.pending_id().is_some_and(|id| s.item(id).is_none()) {
            status = status.child(self.render_schedule_pending(theme, cx));
        }
        let mut body = column(12.0)
            .id("schedule-scroll")
            .size_full()
            .overflow_y_scroll()
            .track_scroll(&s.scroll)
            .px(px(22.0))
            .pt(px(16.0))
            .pb(px(40.0))
            .child(content(status));
        if s.tab == ScheduleTab::Inbox && s.loaded {
            for sec in self.render_schedule_inbox(theme, cx) {
                body = body.child(content(sec));
            }
            return body;
        }
        for item in s.items.iter().skip(s.page * PAGE_SIZE).take(PAGE_SIZE) {
            body = body.child(content(self.render_schedule_card(item, theme, cx)));
        }
        if s.items.len() > PAGE_SIZE {
            body = body.child(content(
                row()
                    .child(tr!(
                        "deerflow.schedules.page",
                        page = s.page + 1,
                        pages = s.items.len().div_ceil(PAGE_SIZE),
                        count = s.items.len()
                    ))
                    .child(df_button(
                        "schedule-prev",
                        crate::i18n::label("common.previous_page"),
                        busy || s.page == 0,
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            let s = &mut this.schedule_page;
                            s.change_page(s.page.saturating_sub(1));
                            cx.notify();
                        },
                    ))
                    .child(df_button(
                        "schedule-next",
                        crate::i18n::label("common.next_page"),
                        busy || (s.page + 1) * PAGE_SIZE >= s.items.len(),
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            let s = &mut this.schedule_page;
                            s.change_page(s.page + 1);
                            cx.notify();
                        },
                    )),
            ));
        }
        body
    }
}
