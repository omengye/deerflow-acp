//! Configuration is scoped to one plugin instance. Credentials travel only via login.
use super::channel_list::{binding, connection, name, panel, tag};
use super::*;

const PRIMARY: SettingsButtonStyle = SettingsButtonStyle::ModelEmphasis;
const SECONDARY: SettingsButtonStyle = SettingsButtonStyle::ModelNavigation { selected: false };

fn section(theme: Theme) -> Div {
    div()
        .w_full()
        .min_w_0()
        .flex_none()
        .pt(px(12.))
        .border_t_1()
        .border_color(theme.border)
        .flex()
        .flex_col()
        .gap(px(9.))
}
fn line() -> Div {
    div()
        .min_w_0()
        .flex()
        .flex_wrap()
        .items_center()
        .gap(px(8.))
}
fn heading(text: impl IntoElement) -> Div {
    div()
        .text_size(sp(13.5))
        .font_weight(FontWeight::SEMIBOLD)
        .child(text)
}
fn hint(theme: Theme, text: impl IntoElement) -> Div {
    div()
        .text_size(sp(12.))
        .line_height(sp(18.))
        .text_color(theme.text_secondary)
        .child(text)
}

fn has_config_changes(s: &ChannelSettings, cx: &App) -> bool {
    let form = &s.form;
    s.workspace.read(cx).content() != form["workspace"].as_str().unwrap_or("")
        || visible_channel_fields(&form["descriptor"]).any(|(i, field)| {
            let key = field["key"].as_str().unwrap_or_default();
            field["login"] != true
                && s.options[i].read(cx).content()
                    != form["options"][key].as_str().unwrap_or_default()
        })
}

impl Waku {
    fn start_channel_login(&mut self, cx: &mut Context<Self>) {
        let item = self.channel_settings.current();
        if item["descriptor"]["id"] == "feishu" && !self.feishu_credentials_entered(cx) {
            self.channel_settings.error =
                Some(crate::i18n::label("deerflow.channels.feishu_required").into());
            cx.notify();
            return;
        }
        if item["enabled"] != true || has_config_changes(&self.channel_settings, cx) {
            self.channel_save(true, true, cx);
        } else {
            self.channel_login(cx);
        }
    }

    fn set_channel_permission(&mut self, mode: &str, cx: &mut Context<Self>) {
        let item = self.channel_settings.current();
        if item["bound"] != true
            || self.channel_has_draft(cx)
            || self.channel_settings.login_pending()
        {
            return;
        }
        if mode == "full_access" && self.channel_settings.confirm != Some(Confirmation::FullAccess)
        {
            self.channel_settings.confirm = Some(Confirmation::FullAccess);
            cx.notify();
            return;
        }
        self.channel_settings.confirm = None;
        self.channel_request(
            json!({"operation":"channel.permissions","id":self.channel_settings.selected,
            "revision":item["revision"],"approval":mode}),
            cx,
        );
    }

    fn render_channel_confirmation(
        &self,
        confirm: Confirmation,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Div {
        let (message, action) = match confirm {
            Confirmation::Disable => (
                "deerflow.channels.disable_notice",
                "deerflow.channels.disable",
            ),
            Confirmation::Logout => (
                "deerflow.channels.logout_warning",
                "deerflow.channels.confirm_logout",
            ),
            Confirmation::Discard => (
                "deerflow.channels.draft_pending",
                "deerflow.channels.discard",
            ),
            Confirmation::FullAccess => (
                "deerflow.channels.full_warning",
                "deerflow.channels.authorize",
            ),
            Confirmation::CancelLogin => (
                "deerflow.channels.login_pending",
                "deerflow.channels.cancel_back",
            ),
        };
        let busy = self.channel_settings.busy();
        let cancel = df_button(
            "channel-cancel-confirm",
            crate::i18n::label("common.cancel"),
            busy,
            false,
            theme,
            cx,
            |this, _, cx| {
                this.channel_settings.confirm = None;
                cx.notify();
            },
        );
        let accept = df_button(
            "channel-confirm",
            crate::i18n::label(action),
            busy,
            PRIMARY,
            theme,
            cx,
            move |this, window, cx| {
                if this.channel_settings.confirm != Some(confirm) {
                    return;
                }
                let id = &this.channel_settings.selected;
                match confirm {
                    Confirmation::Disable => this.channel_save(false, false, cx),
                    Confirmation::Logout => {
                        this.channel_request(json!({"operation":"channel.logout","id":id}), cx)
                    }
                    Confirmation::FullAccess => this.set_channel_permission("full_access", cx),
                    Confirmation::CancelLogin => this
                        .channel_request(json!({"operation":"channel.login.cancel","id":id}), cx),
                    Confirmation::Discard => {
                        this.channel_rebind(cx);
                        this.channel_back(window, cx);
                    }
                }
            },
        )
        .debug_selector(|| "channel-confirm".into())
        .text_color(
            if matches!(
                confirm,
                Confirmation::FullAccess | Confirmation::Disable | Confirmation::Logout
            ) {
                theme.danger
            } else {
                theme.text
            },
        );
        div()
            .flex()
            .flex_col()
            .gap(px(9.))
            .p(px(12.))
            .rounded(px(8.))
            .bg(theme.overlay)
            .child(
                div()
                    .text_size(sp(12.5))
                    .line_height(sp(19.))
                    .child(crate::i18n::label(message)),
            )
            .child(line().child(cancel).child(accept))
    }
    pub(super) fn render_channel_editor(
        &self,
        theme: Theme,
        compact: bool,
        cx: &mut Context<Self>,
    ) -> Div {
        let s = &self.channel_settings;
        let item = s.current();
        let busy = s.busy();
        let enabled = item["enabled"] == true;
        let authenticated = item["authenticated"] == true;
        let feishu = item["descriptor"]["id"] == "feishu";
        let pending = s.login_pending();
        let dirty = self.channel_has_draft(cx);
        let config_changed = has_config_changes(s, cx);
        let missing = s.workspace.read(cx).content().trim().is_empty();
        let mut card = panel(theme)
            .text_size(sp(13.))
            .text_color(theme.text)
            .child(
                line()
                    .justify_between()
                    .child(
                        line()
                            .child(self.channel_back_button(theme, cx))
                            .child(div().w(px(1.)).h(px(16.)).bg(theme.border_strong))
                            .child(
                                div()
                                    .text_size(sp(15.))
                                    .font_weight(FontWeight::SEMIBOLD)
                                    .child(tr!("deerflow.channels.edit_title", name = name(&item))),
                            ),
                    )
                    .child(
                        line()
                            .child(crate::i18n::label("deerflow.channels.enable"))
                            .child(toggle_switch(
                                "channel-enabled",
                                enabled,
                                busy || pending || (enabled && dirty) || (!enabled && missing),
                                theme,
                                cx,
                                move |this, _, cx| {
                                    if enabled {
                                        this.channel_settings.confirm = Some(Confirmation::Disable);
                                        cx.notify();
                                    } else {
                                        let login = !authenticated
                                            && (!feishu || this.feishu_credentials_entered(cx));
                                        this.channel_save(true, login, cx);
                                    }
                                },
                            )),
                    ),
            );
        if let Some(confirm) = s.confirm.filter(|c| *c != Confirmation::FullAccess) {
            card = card.child(self.render_channel_confirmation(confirm, theme, cx));
        }
        let mut info = line()
            .child(connection(&item, theme))
            .child(tag(theme, binding(&item)));
        if let Some(account) = item["account"].as_str().filter(|a| !a.is_empty()) {
            info = info.child(
                div()
                    .id("channel-account")
                    .min_w_0()
                    .truncate()
                    .text_color(theme.text_secondary)
                    .text_size(sp(12.))
                    .tooltip(Tooltip::text(account.to_owned()))
                    .child(account.to_owned()),
            );
        }
        let mut status = section(theme).child(line().justify_between().child(info).when(
            authenticated,
            |line| {
                line.child(df_button(
                    "channel-logout",
                    crate::i18n::label("deerflow.channels.logout"),
                    busy || pending || dirty,
                    SECONDARY,
                    theme,
                    cx,
                    |this, _, cx| {
                        this.channel_settings.confirm = Some(Confirmation::Logout);
                        cx.notify();
                    },
                ))
            },
        ));
        if let Some(error) = item["error"].as_str().filter(|e| !e.is_empty()) {
            let retry = df_button(
                "channel-retry",
                crate::i18n::label("file_picker.refresh"),
                busy,
                false,
                theme,
                cx,
                |this, _, cx| {
                    let id = &this.channel_settings.selected;
                    this.channel_request(json!({"operation":"channel.status","id":id}), cx);
                },
            );
            status = status.child(
                line()
                    .justify_between()
                    .child(div().text_color(theme.danger).child(error.to_owned()))
                    .child(retry),
            );
        }
        if !enabled && authenticated {
            status = status.child(hint(
                theme,
                crate::i18n::label("deerflow.channels.disabled_saved"),
            ));
        }
        if feishu && let Some(count) = item["unknown"].as_u64().filter(|&n| n > 0) {
            status = status.child(
                hint(theme, tr!("deerflow.channels.review_count", count = count))
                    .text_color(theme.warning),
            );
        }
        card = card.child(status);
        let mut config = section(theme)
            .child(heading(crate::i18n::label("background.cwd")))
            .child(
                div()
                    .flex()
                    .gap(px(8.))
                    .items_center()
                    .child(
                        TextField::new("channel-workspace", s.workspace.clone())
                            .debug_selector(|| "channel-workspace".into())
                            .min_w_0()
                            .flex_1(),
                    )
                    .child(df_button(
                        "channel-directory",
                        crate::i18n::label("deerflow.channels.browse"),
                        busy || pending,
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.channel_pick_workspace(cx),
                    )),
            );
        for (index, field) in
            visible_channel_fields(&item["descriptor"]).filter(|(_, f)| f["login"] != true)
        {
            config = config.child(self.channel_field(index, field, theme));
        }
        if config_changed
            && item["workspace"]
                .as_str()
                .is_some_and(|old| !old.is_empty() && old != s.workspace.read(cx).content())
        {
            config = config.child(
                hint(
                    theme,
                    crate::i18n::label("deerflow.channels.change_workspace"),
                )
                .text_color(theme.warning),
            );
        }
        if dirty {
            config = config.child(
                line()
                    .when(config_changed, |line| {
                        line.child(df_button(
                            "channel-save",
                            crate::i18n::label("deerflow.save.save_apply"),
                            busy || pending || (enabled && missing),
                            false,
                            theme,
                            cx,
                            move |this, _, cx| this.channel_save(enabled, false, cx),
                        ))
                    })
                    .child(df_button(
                        "channel-reset",
                        crate::i18n::label("deerflow.channels.revert"),
                        busy || pending,
                        SECONDARY,
                        theme,
                        cx,
                        |this, _, cx| {
                            this.channel_rebind(cx);
                            this.channel_settings.error = None;
                            this.channel_settings.notice = None;
                            cx.notify();
                        },
                    )),
            );
        } else if missing {
            config = config.child(hint(
                theme,
                crate::i18n::label("deerflow.channels.need_workspace"),
            ));
        }
        card = card.child(config);
        if !authenticated || enabled {
            card = card.child(self.render_channel_signin(&item, theme, compact, cx));
        }
        card = card.child(self.render_channel_permissions(&item, theme, cx));
        if item["bound"] == true && item["legacy_policy"] != true {
            card = card.child(self.render_channel_bot_bridge(&item, theme, cx));
        }
        card
    }

    fn channel_field(&self, index: usize, field: &Value, theme: Theme) -> Div {
        div()
            .flex()
            .flex_col()
            .gap(px(5.))
            .min_w_0()
            .child(hint(
                theme,
                field["label"]
                    .as_str()
                    .unwrap_or(crate::i18n::label("deerflow.channels.plugin_settings"))
                    .to_owned(),
            ))
            .child(
                TextField::new(
                    ("channel-option", index),
                    self.channel_settings.options[index].clone(),
                )
                .w_full()
                .flex_none(),
            )
    }

    fn render_channel_signin(
        &self,
        item: &Value,
        theme: Theme,
        compact: bool,
        cx: &mut Context<Self>,
    ) -> Div {
        let s = &self.channel_settings;
        let busy = s.busy();
        let feishu = item["descriptor"]["id"] == "feishu";
        let qr = item["descriptor"]["login"]
            .as_array()
            .is_some_and(|a| a.iter().any(|v| v == "qr"));
        let authenticated = item["authenticated"] == true;
        let enabled = item["enabled"] == true;
        let missing = s.workspace.read(cx).content().trim().is_empty();
        let mut card = section(theme);
        if feishu {
            let mut identity = line().child(heading(crate::i18n::label("deerflow.channels.app")));
            if authenticated {
                identity =
                    identity.child(tag(theme, crate::i18n::label("deerflow.channels.verified")));
            }
            card = card.child(line().justify_between().child(identity).when(
                authenticated,
                |bar| {
                    bar.child(df_button(
                        "channel-reverify",
                        if s.show_credentials {
                            crate::i18n::label("common.cancel")
                        } else {
                            crate::i18n::label("deerflow.channels.verify_again")
                        },
                        busy,
                        false,
                        theme,
                        cx,
                        |this, window, cx| {
                            let s = &mut this.channel_settings;
                            s.show_credentials = !s.show_credentials;
                            if s.show_credentials {
                                window.focus(&s.options[0].read(cx).focus(), cx);
                            } else {
                                for (index, _) in visible_channel_fields(&s.form["descriptor"])
                                    .filter(|(_, f)| f["login"] == true)
                                {
                                    s.options[index].update(cx, |input, cx| input.clear(cx));
                                }
                            }
                            cx.notify();
                        },
                    ))
                },
            ));
            if let Some(minute) = channel_success_minute(item) {
                card = card.child(hint(
                    theme,
                    tr!(
                        "deerflow.channels.last_success",
                        time = format_message_time((minute * 60) as u64)
                    ),
                ));
            }
        }
        if !feishu || !authenticated || s.show_credentials {
            let mut fields = div().flex().gap(px(12.)).when(compact, |d| d.flex_col());
            let mut any = false;
            for (index, field) in
                visible_channel_fields(&item["descriptor"]).filter(|(_, f)| f["login"] == true)
            {
                any = true;
                fields = fields.child(
                    self.channel_field(index, field, theme)
                        .when(!compact, |d| d.flex_1()),
                );
            }
            if any {
                card = card.child(fields);
            }
            let label = match (feishu, qr, enabled, authenticated, s.login_pending()) {
                (true, _, false, _, _) => "deerflow.channels.enable_connect",
                (true, _, true, _, _) => "deerflow.channels.verify_connect",
                (_, true, _, _, true) => "deerflow.channels.scan_again",
                (_, true, false, _, _) => "deerflow.channels.enable_scan",
                (_, _, _, true, _) => "deerflow.channels.relogin",
                (_, true, _, _, _) => "deerflow.channels.scan_start",
                (_, _, false, _, _) => "deerflow.channels.enable_login",
                _ => "deerflow.channels.login",
            };
            card = card.child(
                line().child(
                    df_button(
                        "channel-login",
                        crate::i18n::label(label),
                        busy || missing,
                        if authenticated && !s.show_credentials {
                            SettingsButtonStyle::ModelAction
                        } else {
                            PRIMARY
                        },
                        theme,
                        cx,
                        |this, _, cx| this.start_channel_login(cx),
                    )
                    .debug_selector(|| "channel-login".into()),
                ),
            );
        }
        if feishu && (!authenticated || s.show_credentials || item["bound"] != true) {
            card = card.child(
                line().child(df_button(
                    "channel-feishu-help",
                    div()
                        .flex()
                        .items_center()
                        .gap(px(4.))
                        .child(icon(
                            if s.show_help {
                                "icons/chevron-down.svg"
                            } else {
                                "icons/chevron-right.svg"
                            },
                            12.,
                            theme.text_secondary,
                        ))
                        .child(crate::i18n::label("deerflow.channels.app_help")),
                    false,
                    SECONDARY,
                    theme,
                    cx,
                    |this, _, cx| {
                        this.channel_settings.show_help = !this.channel_settings.show_help;
                        cx.notify();
                    },
                )),
            );
            if s.show_help {
                card = card
                    .child(hint(
                        theme,
                        crate::i18n::label("deerflow.channels.feishu_create"),
                    ))
                    .child(hint(
                        theme,
                        crate::i18n::label("deerflow.channels.feishu_subscribe"),
                    ));
            }
        }
        if feishu && authenticated && item["bound"] != true && !s.show_credentials {
            let refresh = df_button(
                "channel-pair-refresh",
                crate::i18n::label("deerflow.channels.new_code"),
                busy || !enabled,
                false,
                theme,
                cx,
                |this, _, cx| {
                    let id = &this.channel_settings.selected;
                    this.channel_request(json!({"operation":"channel.pair.refresh","id":id}), cx);
                },
            );
            card = card.child(
                line()
                    .justify_between()
                    .child(heading(crate::i18n::label("deerflow.channels.pair_step")))
                    .child(refresh),
            );
            if s.login["state"] != "binding_required" {
                card = card.child(hint(
                    theme,
                    crate::i18n::label("deerflow.channels.pair_hint"),
                ));
            }
        }
        if !feishu || !s.show_credentials {
            card = self.render_channel_challenge(card, feishu, theme, cx);
        }
        card
    }

    fn render_channel_challenge(
        &self,
        mut card: Div,
        feishu: bool,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Div {
        let s = &self.channel_settings;
        let busy = s.busy();
        if !s.login.is_null() {
            card = card.child(phase_label(s.login["state"].as_str().unwrap_or("")));
            if let Some(image) = &s.qr
                && s.login["state"] == "pending"
            {
                if s.form["descriptor"]["id"] == "wechat" {
                    card = card.child(hint(
                        theme,
                        crate::i18n::label("deerflow.channels.wx_scan_hint"),
                    ));
                }
                card = card.child(gpui::img(image.clone()).w(px(210.)).h(px(210.)));
            }
            if s.login["state"] == "verification_required" {
                card =
                    card.child(crate::i18n::label("deerflow.channels.enter_code"))
                        .child(
                            TextField::new("channel-verification-code", s.verify.clone())
                                .w_full()
                                .flex_none(),
                        )
                        .child(df_button(
                            "channel-verify",
                            crate::i18n::label("deerflow.channels.submit_code"),
                            busy,
                            false,
                            theme,
                            cx,
                            |this, _, cx| {
                                this.channel_request(json!({
                                "operation": "channel.login.poll",
                                "id": this.channel_settings.selected,
                                "login_id": this.channel_settings.login["id"],
                                "verify_code": this.channel_settings.verify.read(cx).content()
                            }), cx);
                            },
                        ));
            }
            if let Some(code) = s.login["pairing_code"].as_str().filter(|s| !s.is_empty()) {
                if feishu {
                    if let Some((command, seconds)) =
                        feishu_pairing_command(&s.login, s.pairing_expires, Instant::now())
                    {
                        card = card.child(
                            div()
                                .flex()
                                .flex_wrap()
                                .items_center()
                                .gap(px(8.0))
                                .child(tr!(
                                    "deerflow.channels.pair_feishu",
                                    command = command,
                                    seconds = seconds
                                ))
                                .child(df_button(
                                    "channel-copy-pairing-command",
                                    crate::i18n::label("deerflow.channels.copy_pair"),
                                    busy,
                                    false,
                                    theme,
                                    cx,
                                    move |this, _, cx| {
                                        let state = &this.channel_settings;
                                        if feishu_pairing_command(
                                            &state.login,
                                            state.pairing_expires,
                                            Instant::now(),
                                        )
                                        .is_some_and(|(current, _)| current == command)
                                        {
                                            cx.write_to_clipboard(ClipboardItem::new_string(
                                                command.clone(),
                                            ));
                                            this.show_success_toast(crate::i18n::label(
                                                "deerflow.channels.copied",
                                            ));
                                        }
                                        cx.notify();
                                    },
                                )),
                        );
                    } else {
                        card = card.child(crate::i18n::label("deerflow.channels.expired"));
                    }
                } else {
                    card = card.child(tr!("deerflow.channels.pair", code = code));
                }
            }
            if s.login["id"].as_str().is_some_and(|id| !id.is_empty())
                || (!feishu && s.login["state"] == "binding_required")
            {
                let cancel = df_button(
                    "channel-login-cancel",
                    crate::i18n::label("deerflow.channels.cancel_login"),
                    busy,
                    false,
                    theme,
                    cx,
                    |this, _, cx| {
                        let id = &this.channel_settings.selected;
                        this.channel_request(
                            json!({"operation":"channel.login.cancel","id":id}),
                            cx,
                        );
                    },
                );
                card = card.child(line().child(cancel));
            }
        }

        card
    }

    fn render_channel_permissions(
        &self,
        item: &Value,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Div {
        let s = &self.channel_settings;
        let dirty = self.channel_has_draft(cx);
        let disabled = s.busy() || item["bound"] != true || dirty || s.login_pending();
        let mut actions = line();
        for choice in RuntimeMode::DEERFLOW_MODES {
            let mode = choice.deerflow_approval().unwrap();
            let label = crate::app::deerflow_approval::mode_label(choice);
            let active = item["bound"] == true && item["approval"] == mode;
            actions = actions.child(df_button(
                SharedString::from(format!("channel-permission-{mode}")),
                line()
                    .when(active, |d| {
                        d.child(icon("icons/check.svg", 12., theme.accent))
                    })
                    .child(label),
                disabled,
                active,
                theme,
                cx,
                move |this, _, cx| this.set_channel_permission(mode, cx),
            ));
        }
        let mut access = section(theme)
            .child(heading(crate::i18n::label("deerflow.channels.policy")))
            .child(actions.flex_wrap());
        if let Some(enabled) = item["command_review"].as_bool() {
            access = access
                .child(
                    line().child(df_button(
                        "channel-command-review",
                        line()
                            .when(enabled, |d| {
                                d.child(icon("icons/check.svg", 12., theme.accent))
                            })
                            .child(crate::i18n::label("deerflow.channels.command_review")),
                        disabled || item["legacy_policy"] == true,
                        enabled,
                        theme,
                        cx,
                        move |this, _, cx| {
                            let item = this.channel_settings.current();
                            this.channel_settings.confirm = None;
                            this.channel_request(
                                json!({
                                    "operation": "channel.permissions",
                                    "id": this.channel_settings.selected,
                                    "revision": item["revision"],
                                    "command_review": !enabled,
                                }),
                                cx,
                            );
                        },
                    )),
                )
                .child(hint(
                    theme,
                    crate::i18n::label("deerflow.channels.command_review_hint"),
                ));
        }
        if s.confirm == Some(Confirmation::FullAccess) {
            access =
                access.child(self.render_channel_confirmation(Confirmation::FullAccess, theme, cx));
        }
        let help = if item["bound"] != true {
            "deerflow.channels.link_first"
        } else if dirty {
            "deerflow.channels.save_first"
        } else if item["full_access_authorized"] == true || item["approval"] == "full_access" {
            "deerflow.channels.grant_hint"
        } else {
            "deerflow.channels.hint"
        };
        access.child(hint(theme, crate::i18n::label(help)))
    }

    fn render_channel_bot_bridge(
        &self,
        item: &Value,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Div {
        let s = &self.channel_settings;
        let dirty = self.channel_has_draft(cx);
        let disabled = s.busy() || dirty || s.login_pending();
        let bridge = &item["bot_binding"];
        let bound = bridge["bound"] == true;
        let push_approvals = bridge["push_approvals"].as_bool().unwrap_or(true);
        let push_failures = bridge["push_failures"].as_bool().unwrap_or(true);
        let allow_new_topic = bridge["allow_new_topic"].as_bool().unwrap_or(true);

        let mut body = section(theme)
            .child(heading(crate::i18n::label("bot.channel_bridge_title")))
            .child(
                line().child(df_button(
                    "channel-bot-bridge-toggle",
                    line()
                        .when(bound, |d| {
                            d.child(icon("icons/check.svg", 12., theme.accent))
                        })
                        .child(crate::i18n::label("bot.channel_bridge_toggle")),
                    disabled,
                    bound,
                    theme,
                    cx,
                    move |this, _, cx| {
                        let instance = this.channel_settings.selected.clone();
                        let op = if bound {
                            json!({"operation": "personal.channel.unbind", "instance": instance})
                        } else {
                            json!({
                                "operation": "personal.channel.bind",
                                "instance": instance,
                                "push_approvals": true,
                                "push_failures": true,
                                "allow_new_topic": true,
                            })
                        };
                        this.channel_request(op, cx);
                    },
                )),
            );

        if bound {
            body = body.child(
                line()
                    .child(df_button(
                        "channel-bot-push-approvals",
                        line()
                            .when(push_approvals, |d| {
                                d.child(icon("icons/check.svg", 12., theme.accent))
                            })
                            .child(crate::i18n::label("bot.channel_push_approvals")),
                        disabled,
                        push_approvals,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.channel_request(
                                json!({
                                    "operation": "personal.channel.bind",
                                    "instance": this.channel_settings.selected.clone(),
                                    "push_approvals": !push_approvals,
                                    "push_failures": push_failures,
                                    "allow_new_topic": allow_new_topic,
                                }),
                                cx,
                            );
                        },
                    ))
                    .child(df_button(
                        "channel-bot-push-failures",
                        line()
                            .when(push_failures, |d| {
                                d.child(icon("icons/check.svg", 12., theme.accent))
                            })
                            .child(crate::i18n::label("bot.channel_push_failures")),
                        disabled,
                        push_failures,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.channel_request(
                                json!({
                                    "operation": "personal.channel.bind",
                                    "instance": this.channel_settings.selected.clone(),
                                    "push_approvals": push_approvals,
                                    "push_failures": !push_failures,
                                    "allow_new_topic": allow_new_topic,
                                }),
                                cx,
                            );
                        },
                    ))
                    .child(df_button(
                        "channel-bot-allow-new-topic",
                        line()
                            .when(allow_new_topic, |d| {
                                d.child(icon("icons/check.svg", 12., theme.accent))
                            })
                            .child(crate::i18n::label("bot.channel_allow_new_topic")),
                        disabled,
                        allow_new_topic,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.channel_request(
                                json!({
                                    "operation": "personal.channel.bind",
                                    "instance": this.channel_settings.selected.clone(),
                                    "push_approvals": push_approvals,
                                    "push_failures": push_failures,
                                    "allow_new_topic": !allow_new_topic,
                                }),
                                cx,
                            );
                        },
                    )),
            );
        }

        body.child(hint(
            theme,
            crate::i18n::label("bot.channel_bridge_hint"),
        ))
    }
}
