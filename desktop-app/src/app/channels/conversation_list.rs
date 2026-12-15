use super::*;

const PAGE_SIZE: usize = 8;

pub(super) fn can_open_channel_task(entry: &Value) -> bool {
    entry["session_id"]
        .as_str()
        .is_some_and(|id| !id.is_empty())
        && (entry["status"] != "history_only" || entry["local_history"] == true)
}

impl ChannelSettings {
    // The host returns all accounts. Jump only to a pending message on the
    // current account, including when the row is on a later page.
    pub(super) fn select_requested_review(&mut self) {
        if !std::mem::take(&mut self.jump_to_review) {
            return;
        }
        let channel = self.current();
        let Some(account) = channel["account"].as_str().filter(|v| !v.is_empty()) else {
            return;
        };
        if let Some((index, message)) = self.history.iter().enumerate().find_map(|(i, row)| {
            let message = row["review_message_id"]
                .as_str()
                .filter(|id| !id.is_empty())?;
            (row["account"] == account).then_some((i, message))
        }) {
            self.history_page = index / PAGE_SIZE;
            self.confirm_review = Some((account.to_owned(), message.to_owned()));
        } else {
            self.notice = Some(crate::i18n::label("deerflow.channels.review_missing").into());
        }
    }

    pub(super) fn review_request(&self) -> Option<Value> {
        let (account, message) = self.confirm_review.as_ref()?;
        let still_pending = self.history.iter().any(|entry| {
            entry["account"] == account.as_str() && entry["review_message_id"] == message.as_str()
        });
        (still_pending && !account.is_empty() && !message.is_empty()).then(|| {
            json!({
                "operation": "channel.review", "id": self.selected,
                "account": account, "message_id": message
            })
        })
    }

    pub(super) fn remove_history_row(&mut self, account: &Value, session_id: &Value) {
        self.history
            .retain(|entry| entry["account"] != *account || entry["session_id"] != *session_id);
        self.clamp_history_page();
    }

    pub(super) fn clamp_history_page(&mut self) {
        self.history_page = self
            .history_page
            .min(self.history.len().saturating_sub(1) / PAGE_SIZE);
    }
}

impl Waku {
    pub(super) fn render_channel_conversations(
        &self,
        busy: bool,
        channel: &Value,
        compact: bool,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Div {
        let s = &self.channel_settings;
        let header = div()
            .flex()
            .flex_wrap()
            .items_center()
            .justify_between()
            .gap(px(12.0))
            .px(px(16.0))
            .py(px(12.0))
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(8.0))
                    .flex_wrap()
                    .child(self.channel_back_button(theme, cx))
                    .child(
                        div()
                            .text_size(sp(15.0))
                            .font_weight(FontWeight::SEMIBOLD)
                            .child(format!(
                                "{} · {}",
                                channel_list::name(channel),
                                crate::i18n::label("deerflow.channels.recent")
                            )),
                    )
                    .when(s.history_loaded && !s.history.is_empty(), |el| {
                        el.child(
                            div()
                                .text_size(sp(12.0))
                                .text_color(theme.text_secondary)
                                .child(s.history.len().to_string()),
                        )
                    }),
            )
            .child(
                div()
                    .flex()
                    .gap(px(6.))
                    .child(df_button(
                        "channel-history-settings",
                        crate::i18n::label("deerflow.channels.configure"),
                        busy,
                        SettingsButtonStyle::ModelNavigation { selected: false },
                        theme,
                        cx,
                        |this, window, cx| {
                            let id = this.channel_settings.selected.clone();
                            this.open_channel(&id, ChannelPage::Editor, false, window, cx);
                        },
                    ))
                    .child(df_button(
                        "channel-history",
                        if s.history_loading {
                            crate::i18n::label("deerflow.channels.loading")
                        } else if s.history_loaded {
                            crate::i18n::label("file_picker.refresh")
                        } else {
                            crate::i18n::label("deerflow.channels.show_recent")
                        },
                        busy,
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            this.channel_settings.confirm_delete_session = None;
                            this.channel_request(
                        json!({"operation":"channel.sessions","id":this.channel_settings.selected}),
                        cx,
                    )
                        },
                    )),
            );
        let mut panel = div()
            .w_full()
            .min_w_0()
            .rounded(px(12.0))
            .border_1()
            .border_color(theme.border)
            .bg(theme.raised)
            .text_color(theme.text)
            .flex()
            .flex_col()
            .child(header);
        if let Some(error) = &s.history_error {
            panel = panel.child(
                div()
                    .px(px(16.0))
                    .pb(px(12.0))
                    .text_size(sp(12.5))
                    .text_color(theme.danger)
                    .child(error.clone()),
            );
        } else if s.history_loaded && s.history.is_empty() {
            panel = panel.child(
                div()
                    .px(px(16.0))
                    .py(px(18.0))
                    .border_t_1()
                    .border_color(theme.border)
                    .text_size(sp(13.0))
                    .text_color(theme.text_secondary)
                    .child(crate::i18n::label("deerflow.channels.no_chats")),
            );
        }
        for (index, entry) in s
            .history
            .iter()
            .enumerate()
            .skip(s.history_page * PAGE_SIZE)
            .take(PAGE_SIZE)
        {
            panel = panel.child(
                self.render_channel_conversation(index, entry, channel, busy, compact, theme, cx),
            );
        }
        let pages = s.history.len().div_ceil(PAGE_SIZE);
        if pages > 1 {
            let page = s.history_page;
            panel = panel.child(
                div()
                    .flex()
                    .items_center()
                    .justify_between()
                    .gap(px(8.0))
                    .px(px(16.0))
                    .py(px(10.0))
                    .border_t_1()
                    .border_color(theme.border)
                    .text_size(sp(12.0))
                    .text_color(theme.text_secondary)
                    .child(tr!(
                        "deerflow.channels.page",
                        page = page + 1,
                        pages = pages
                    ))
                    .child(
                        div()
                            .flex()
                            .gap(px(6.0))
                            .child(df_button(
                                "channel-history-prev",
                                crate::i18n::label("common.previous_page"),
                                busy || page == 0,
                                false,
                                theme,
                                cx,
                                |this, _, cx| {
                                    this.channel_settings.confirm_delete_session = None;
                                    this.channel_settings.confirm_review = None;
                                    this.channel_settings.history_page =
                                        this.channel_settings.history_page.saturating_sub(1);
                                    cx.notify();
                                },
                            ))
                            .child(df_button(
                                "channel-history-next",
                                crate::i18n::label("common.next_page"),
                                busy || page + 1 >= pages,
                                false,
                                theme,
                                cx,
                                |this, _, cx| {
                                    this.channel_settings.confirm_delete_session = None;
                                    this.channel_settings.confirm_review = None;
                                    this.channel_settings.history_page += 1;
                                    this.channel_settings.clamp_history_page();
                                    cx.notify();
                                },
                            )),
                    ),
            );
        }
        panel
    }

    fn render_channel_conversation(
        &self,
        index: usize,
        entry: &Value,
        channel: &Value,
        busy: bool,
        compact: bool,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Div {
        let status = entry["status"].as_str().unwrap_or("");
        let can_open = can_open_channel_task(entry);
        let label = match status {
            "" if !can_open => crate::i18n::label("deerflow.channels.unassigned"),
            "" => crate::i18n::label("deerflow.channels.unknown_status"),
            "history_only" if entry["local_history"] == true => {
                crate::i18n::label("deerflow.channels.local_history")
            }
            _ => task_status_label(status),
        };
        let color = match status {
            "completed" => theme.success,
            "failed" | "blocked" => theme.danger,
            "waiting_approval" | "waiting_input" | "needs_reconciliation" => theme.warning,
            "running" | "resuming" | "suspending" => theme.accent,
            _ => theme.text_secondary,
        };
        let count = entry["message_count"].as_u64().unwrap_or(0);
        let mut meta = tr!("deerflow.channels.messages", count = count);
        if let Some(ms) = entry["updated_ms"].as_u64().filter(|&ms| ms > 0) {
            meta.push_str(&format!(" · {}", format_message_time(ms / 1000)));
        }
        if let Some(account) = entry["account"]
            .as_str()
            .filter(|a| !a.is_empty() && channel["account"] != *a)
        {
            meta.push_str(&tr!("deerflow.channels.account_suffix", account = account));
        }
        let title = entry["title"]
            .as_str()
            .filter(|s| !s.trim().is_empty())
            .unwrap_or(crate::i18n::label("deerflow.channels.chat"));
        let summary = div()
            .min_w_0()
            .flex_1()
            .flex()
            .flex_col()
            .gap(px(6.0))
            .child(
                div()
                    .text_size(sp(14.0))
                    .line_height(sp(20.0))
                    .font_weight(FontWeight::MEDIUM)
                    .line_clamp(2)
                    .child(title.to_owned()),
            )
            .child(
                div()
                    .flex()
                    .flex_wrap()
                    .items_center()
                    .gap(px(8.0))
                    .text_size(sp(12.0))
                    .line_height(sp(17.0))
                    .text_color(theme.text_secondary)
                    .child(
                        div()
                            .flex()
                            .items_center()
                            .gap(px(5.0))
                            .child(div().size(px(6.0)).rounded_full().bg(color))
                            .child(label.to_owned()),
                    )
                    .child(div().min_w_0().truncate().child(meta)),
            )
            .when_some(
                entry["delivery_status"]
                    .as_str()
                    .and_then(delivery_status_label),
                |el, reason| {
                    el.child(
                        div()
                            .text_size(sp(12.0))
                            .text_color(theme.warning)
                            .child(reason),
                    )
                },
            );
        let mut row = div()
            .w_full()
            .flex()
            .when(compact, |row| row.flex_wrap())
            .items_center()
            .gap(px(12.0))
            .px(px(16.0))
            .py(px(12.0))
            .border_t_1()
            .border_color(theme.border)
            .child(summary.when(compact, |el| el.flex_none().w_full()));
        if channel["descriptor"]["id"] == "feishu"
            && let Some(message) = entry["review_message_id"]
                .as_str()
                .filter(|id| !id.is_empty())
            && let Some(account) = entry["account"].as_str().filter(|id| !id.is_empty())
        {
            let key = (account.to_owned(), message.to_owned());
            let button = SharedString::from(format!("channel-review-{index}"));
            if self.channel_settings.confirm_review.as_ref() == Some(&key) {
                let preview = entry["review_preview"].as_str().unwrap_or("");
                return div().flex().flex_col().child(row).child(
                    div()
                        .flex()
                        .flex_col()
                        .px(px(16.0))
                        .pb(px(12.0))
                        .gap(px(6.0))
                        .child(tr!("deerflow.channels.message_id", message = message))
                        .when(!preview.is_empty(), |panel| {
                            panel.child(tr!("deerflow.channels.summary", preview = preview))
                        })
                        .child(crate::i18n::label("deerflow.channels.review_hint"))
                        .on_key_down(cx.listener(move |this, event: &gpui::KeyDownEvent, _, cx| {
                            if !busy
                                && event.keystroke.key == "escape"
                                && !event.keystroke.modifiers.modified()
                            {
                                this.channel_settings.confirm_review = None;
                                cx.stop_propagation();
                                cx.notify();
                            }
                        }))
                        .child(
                            div()
                                .flex()
                                .gap(px(8.0))
                                .child(df_button(
                                    button,
                                    crate::i18n::label("common.cancel"),
                                    busy,
                                    false,
                                    theme,
                                    cx,
                                    |this, _, cx| {
                                        this.channel_settings.confirm_review = None;
                                        cx.notify();
                                    },
                                ))
                                .child(df_button(
                                    SharedString::from(format!("channel-review-confirm-{index}")),
                                    crate::i18n::label("deerflow.channels.confirm_review"),
                                    busy,
                                    false,
                                    theme,
                                    cx,
                                    |this, _, cx| {
                                        if let Some(request) =
                                            this.channel_settings.review_request()
                                        {
                                            this.channel_request(request, cx);
                                        }
                                    },
                                )),
                        ),
                );
            }
            row = row.child(df_button(
                button,
                crate::i18n::label("deerflow.channels.review"),
                busy,
                false,
                theme,
                cx,
                move |this, _, cx| {
                    this.channel_settings.confirm_delete_session = None;
                    this.channel_settings.confirm_review = Some(key.clone());
                    cx.notify();
                },
            ));
        }
        let Some(session_id) = entry["session_id"].as_str().filter(|id| !id.is_empty()) else {
            return row;
        };
        let key = (
            entry["account"].as_str().unwrap_or_default().to_owned(),
            session_id.to_owned(),
        );
        // Keep focus on the safe action as the row enters confirmation.
        let delete_button_id = SharedString::from(format!("channel-delete-{index}"));
        if self.channel_settings.confirm_delete_session.as_ref() == Some(&key) {
            return row
                .on_key_down(cx.listener(move |this, event: &gpui::KeyDownEvent, _, cx| {
                    if !busy
                        && event.keystroke.key == "escape"
                        && !event.keystroke.modifiers.modified()
                    {
                        this.channel_settings.confirm_delete_session = None;
                        cx.stop_propagation();
                        cx.notify();
                    }
                }))
                .child(df_button(
                    delete_button_id,
                    crate::i18n::label("common.cancel"),
                    busy,
                    false,
                    theme,
                    cx,
                    |this, _, cx| {
                        this.channel_settings.confirm_delete_session = None;
                        cx.notify();
                    },
                ))
                .child(
                    df_button(
                        SharedString::from(format!("channel-delete-confirm-{index}")),
                        crate::i18n::label("common.confirm_delete"),
                        busy,
                        false,
                        theme,
                        cx,
                        move |this, _, cx| this.channel_delete_session(&key.0, &key.1, cx),
                    )
                    .text_color(theme.danger),
                );
        }
        if can_open {
            let open = entry.clone();
            row = row.child(
                df_button(
                    SharedString::from(format!("channel-task-{index}")),
                    crate::i18n::label("deerflow.channels.open_task"),
                    busy,
                    false,
                    theme,
                    cx,
                    move |this, window, cx| this.channel_open_session(open.clone(), window, cx),
                )
                .gap(px(6.0))
                .child(icon(
                    "icons/arrow-up-right.svg",
                    12.0,
                    theme.text_secondary,
                )),
            );
        }
        row.child(df_button(
            delete_button_id,
            crate::i18n::label("deerflow.channels.delete"),
            busy,
            false,
            theme,
            cx,
            move |this, _, cx| {
                this.channel_settings.confirm_review = None;
                this.channel_settings.confirm_delete_session = Some(key.clone());
                cx.notify();
            },
        ))
    }
}
