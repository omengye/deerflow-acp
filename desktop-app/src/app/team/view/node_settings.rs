//! Node list and the separate local / remote editor in Team settings.
use super::super::config_file::{CommandShell, gateway_command_preview};
use super::super::nodes::{Editor, Form, ROW_HEIGHT, RowAction, Status};
use super::*;
use crate::app::deerflow_settings::SettingsButtonStyle;

#[cfg(test)]
mod layout_tests;

fn node_icon(remote: bool) -> &'static str {
    if remote {
        "icons/server.svg"
    } else {
        "icons/laptop.svg"
    }
}

fn permission_text(value: &str) -> &'static str {
    match value {
        "full_access" => "Full Access",
        "auto" => "Auto",
        "deny" => crate::i18n::label("deerflow.team.deny"),
        _ => "Ask",
    }
}

fn tag(theme: Theme, text: impl IntoElement) -> Div {
    div()
        .flex_none()
        .px(px(6.))
        .py(px(2.))
        .rounded(px(5.))
        .bg(theme.overlay)
        .text_color(theme.text_secondary)
        .text_size(sp(11.5))
        .child(text)
}

fn panel(theme: Theme) -> Div {
    div()
        .w_full()
        .min_w_0()
        .flex_none()
        .p(px(16.))
        .rounded(px(11.))
        .bg(theme.raised)
        .border_1()
        .border_color(theme.border)
        .flex()
        .flex_col()
        .gap(px(12.))
}

fn heading(theme: Theme, title: &'static str) -> Div {
    div()
        .text_color(theme.text)
        .text_size(sp(15.))
        .font_weight(FontWeight::SEMIBOLD)
        .child(title)
}

// Headers and rows reserve the same space, including the scrollbar gutter.
// Compact rows and removal prompts need the full width for their actions.
fn node_columns(location: Div, permission: Option<Div>, actions: Div) -> Div {
    let fixed_columns = permission.is_some();
    div()
        .w_full()
        .flex()
        .items_center()
        .gap(px(10.))
        .pr(px(10.))
        .child(location.flex_1().min_w_0())
        .when_some(permission, |row, cell| {
            row.child(cell.flex_none().w(px(132.)))
        })
        .child(
            actions
                .flex_none()
                .flex()
                .items_center()
                .gap(px(4.))
                .when(fixed_columns, |cell| cell.w(px(124.)).justify_center()),
        )
}

fn node_list_panel(
    theme: Theme,
    compact: bool,
    editor: &Editor,
    add_node: impl IntoElement,
    viewport: Stateful<Div>,
    cx: &App,
) -> Div {
    let show_filter = editor.draft.count() > 1 || !editor.filter.read(cx).content().is_empty();
    let search = || {
        TextField::new("team-node-filter", editor.filter.clone())
            .icon("icons/search.svg", 14.)
            .debug_selector(|| "node-filter".into())
    };
    let toolbar = div()
        .debug_selector(|| "node-toolbar".into())
        .flex_none()
        .flex()
        .items_center()
        .gap(px(9.))
        .child(heading(theme, crate::i18n::label("deerflow.team.profiles")))
        .child(tag(theme, editor.active.to_string()))
        .child(div().flex_1())
        .when(show_filter && !compact, |bar| {
            bar.child(search().w(px(202.)))
        })
        .child(add_node);
    let card = panel(theme)
        .debug_selector(|| "node-card".into())
        .child(toolbar)
        .when(show_filter && compact, |d| d.child(search().w_full()));
    if editor.rows.is_empty() {
        return card.child(
            div()
                .debug_selector(|| "node-empty".into())
                .py(px(22.))
                .text_size(sp(13.))
                .text_color(theme.text_secondary)
                .child(if editor.draft.count() == 0 {
                    crate::i18n::label("deerflow.team.no_nodes")
                } else {
                    crate::i18n::label("deerflow.team.no_matches")
                }),
        );
    }

    // Keep the header flush with the rows inside a gapless column. A negative
    // margin on the fixed-height viewport collapses the card's intrinsic height.
    let mut table = div().flex_none().flex().flex_col();
    if !compact {
        table = table.child(
            node_columns(
                div().child(crate::i18n::label("deerflow.team.node_location")),
                Some(
                    div()
                        .debug_selector(|| "node-heading-permission".into())
                        .child(crate::i18n::label("deerflow.team.default_permissions")),
                ),
                div()
                    .debug_selector(|| "node-heading-actions".into())
                    .child(crate::i18n::label("deerflow.team.node_actions")),
            )
            .debug_selector(|| "node-headings".into())
            .flex_none()
            .pb(px(6.))
            .border_b_1()
            .border_color(theme.border)
            .text_size(sp(12.))
            .text_color(theme.text_secondary),
        );
    }
    card.child(
        table.child(
            viewport
                .debug_selector(|| "node-viewport".into())
                .relative()
                .w_full()
                .flex_none()
                .h(px(ROW_HEIGHT * editor.rows.len().min(7) as f32))
                .child(scrollbar::vertical(&editor.list, &editor.scrollbar)),
        ),
    )
}

fn node_save_bar() -> Div {
    div()
        .flex_none()
        .flex()
        .items_center()
        .flex_wrap()
        .gap(px(8.))
        .pt(px(2.))
}

impl Waku {
    fn add_node_menu(&self, theme: Theme, cx: &mut Context<Self>) -> AnyElement {
        let tw = &self.team_workbench;
        let trigger = div()
            .id("team-add-node")
            .h(px(31.))
            .px(px(10.))
            .flex_none()
            .rounded(px(7.))
            .flex()
            .items_center()
            .gap(px(6.))
            .border_1()
            .border_color(theme.accent)
            .bg(theme.overlay)
            .text_color(theme.text)
            .text_size(sp(12.5))
            .cursor_default()
            .hover(|s| s.bg(theme.overlay_strong))
            .focus_visible(|s| s.border_2())
            .child(icon("icons/plus.svg", 14., theme.text))
            .child(crate::i18n::label("deerflow.team.add_node"))
            .child(icon("icons/chevron-down.svg", 12., theme.text_secondary));
        if tw.busy() {
            return trigger.opacity(0.5).into_any_element();
        }
        let owner = cx.entity().downgrade();
        dropdown_menu(
            trigger,
            "team-add-choices",
            &tw.nodes.menu,
            MenuAlign::BelowRight,
            move |_| {
                [false, true]
                    .into_iter()
                    .map(|remote| {
                        let owner = owner.clone();
                        let title = if remote {
                            crate::i18n::label("deerflow.team.gateway")
                        } else {
                            crate::i18n::label("deerflow.team.daemon")
                        };
                        MenuItem::new(title, move |window, cx| {
                            let _ = owner.update(cx, |this, cx| {
                                this.open_team_node(None, remote, cx);
                                if this.team_workbench.nodes.form.is_some() {
                                    window
                                        .focus(&this.team_workbench.prof_name.read(cx).focus(), cx);
                                }
                            });
                        })
                        .icon(node_icon(remote))
                    })
                    .collect()
            },
        )
    }

    pub(super) fn render_node_list(
        &self,
        theme: Theme,
        compact: bool,
        cx: &mut Context<Self>,
    ) -> Div {
        let editor = &self.team_workbench.nodes;
        let owner = cx.entity().downgrade();
        let settings_focus = self.settings_focus.clone();
        let viewport = div()
            .id("team-node-list")
            .track_focus(&editor.focus)
            .tab_index(0)
            .on_any_mouse_down(move |_, window, cx| {
                if !window.default_prevented() {
                    window.focus(&settings_focus, cx);
                    window.prevent_default();
                }
            })
            .on_key_down(cx.listener(Self::team_node_key))
            .child(
                list(editor.list.clone(), move |pos, window, cx| {
                    owner
                        .upgrade()
                        .map(|e| {
                            e.update(cx, |this, cx| {
                                this.render_node_row(pos, compact, window, theme, cx)
                            })
                        })
                        .unwrap_or_else(|| div().into_any_element())
                })
                .size_full(),
            );
        node_list_panel(
            theme,
            compact,
            editor,
            self.add_node_menu(theme, cx),
            viewport,
            cx,
        )
    }

    fn team_node_key(&mut self, event: &KeyDownEvent, window: &mut Window, cx: &mut Context<Self>) {
        let tw = &mut self.team_workbench;
        if tw.busy() || event.keystroke.modifiers.modified() {
            return;
        }
        let editor = &mut tw.nodes;
        if !editor.focus.is_focused(window) || editor.rows.is_empty() {
            return;
        }
        let pos = editor.cursor;
        let row = &editor.rows[pos];
        let last = editor.rows.len() - 1;
        match event.keystroke.key.as_str() {
            "up" => editor.cursor = pos.saturating_sub(1),
            "down" => editor.cursor = (pos + 1).min(last),
            "home" => editor.cursor = 0,
            "end" => editor.cursor = last,
            "delete" | "enter" | "space" => {
                let action = if event.keystroke.key == "delete" {
                    RowAction::Confirm
                } else if editor.confirm.as_ref() == Some(&row.name) {
                    RowAction::Remove
                } else if row.status == Status::Removed {
                    RowAction::Undo
                } else {
                    RowAction::Edit
                };
                self.team_node_action(pos, action, cx);
                if self.team_workbench.nodes.form.is_some() {
                    window.focus(&self.team_workbench.prof_name.read(cx).focus(), cx);
                }
                cx.stop_propagation();
                return;
            }
            _ => return,
        }
        editor.confirm = None;
        editor.list.scroll_to_reveal_item(editor.cursor);
        cx.stop_propagation();
        cx.notify();
    }

    fn render_node_row(
        &self,
        pos: usize,
        compact: bool,
        window: &Window,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let tw = &self.team_workbench;
        let editor = &tw.nodes;
        let Some(row) = editor.rows.get(pos) else {
            return div().into_any_element();
        };
        let confirm = editor.confirm.as_ref() == Some(&row.name);
        let removed = row.status == Status::Removed;
        let focus = window.last_input_was_keyboard()
            && editor.focus.is_focused(window)
            && pos == editor.cursor;
        let status = match row.status {
            Status::Added => Some(crate::i18n::label("deerflow.team.node_added")),
            Status::Modified => Some(crate::i18n::label("deerflow.team.node_modified")),
            Status::Removed => Some(crate::i18n::label("deerflow.team.node_removed")),
            Status::Saved => None,
        };
        let kind = if row.remote {
            crate::i18n::label("deerflow.team.remote")
        } else {
            crate::i18n::label("deerflow.team.local")
        };
        let permission = permission_text(&row.permission);
        let permission_color = if row.permission == "full_access" {
            theme.accent
        } else {
            theme.text_secondary
        };
        let detail = if confirm {
            if row.status == Status::Added {
                crate::i18n::label("deerflow.team.discard_new_node")
            } else {
                crate::i18n::label("deerflow.team.node_remove_hint")
            }
        } else {
            row.location.as_str()
        };
        let identity = div()
            .flex_1()
            .min_w_0()
            .flex()
            .flex_col()
            .gap(px(3.))
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(7.))
                    .min_w_0()
                    .child(
                        div()
                            .min_w_0()
                            .truncate()
                            .text_color(if removed {
                                theme.text_tertiary
                            } else {
                                theme.text
                            })
                            .text_size(sp(14.))
                            .font_weight(FontWeight::SEMIBOLD)
                            .child(row.name.clone()),
                    )
                    .child(tag(theme, kind))
                    .when_some(status, |line, text| {
                        line.child(
                            div()
                                .flex_none()
                                .text_size(sp(11.5))
                                .text_color(theme.accent)
                                .child(text),
                        )
                    }),
            )
            .child(
                div()
                    .flex()
                    .min_w_0()
                    .gap(px(6.))
                    .items_center()
                    .when(compact && !confirm && !removed, |line| {
                        line.child(
                            div()
                                .flex_none()
                                .text_size(sp(12.))
                                .text_color(permission_color)
                                .child(permission),
                        )
                    })
                    .child(
                        div()
                            .id(("team-node-location", pos))
                            .min_w_0()
                            .truncate()
                            .text_size(sp(12.))
                            .text_color(if confirm {
                                theme.danger
                            } else {
                                theme.text_secondary
                            })
                            .tooltip(Tooltip::text(if confirm {
                                detail.to_owned()
                            } else {
                                row.full_location.clone()
                            }))
                            .child(detail.to_owned()),
                    ),
            );
        let mut actions = div();
        if removed {
            actions = actions.child(df_button(
                ("team-node-undo", pos),
                crate::i18n::label("deerflow.team.undo_remove"),
                tw.busy(),
                false,
                theme,
                cx,
                move |this, _, cx| this.team_node_action(pos, RowAction::Undo, cx),
            ));
        } else {
            actions = actions
                .child(df_button(
                    ("team-node-edit", pos),
                    if confirm {
                        crate::i18n::label("common.cancel")
                    } else {
                        crate::i18n::label("common.edit_action")
                    },
                    tw.busy(),
                    false,
                    theme,
                    cx,
                    move |this, window, cx| {
                        this.team_node_action(
                            pos,
                            if confirm {
                                RowAction::Cancel
                            } else {
                                RowAction::Edit
                            },
                            cx,
                        );
                        if this.team_workbench.nodes.form.is_some() {
                            window.focus(&this.team_workbench.prof_name.read(cx).focus(), cx);
                        }
                    },
                ))
                .child(
                    df_button(
                        ("team-node-remove", pos),
                        if confirm {
                            crate::i18n::label("deerflow.team.confirm_remove")
                        } else {
                            crate::i18n::label("common.remove")
                        },
                        tw.busy(),
                        SettingsButtonStyle::ModelNavigation { selected: false },
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.team_node_action(
                                pos,
                                if confirm {
                                    RowAction::Remove
                                } else {
                                    RowAction::Confirm
                                },
                                cx,
                            )
                        },
                    )
                    .when(confirm, |button| button.text_color(theme.danger)),
                );
        }
        let location = div()
            .flex()
            .items_center()
            .gap(px(10.))
            .when(!compact, |el| {
                el.child(
                    div()
                        .size(px(34.))
                        .rounded(px(8.))
                        .flex_none()
                        .flex()
                        .items_center()
                        .justify_center()
                        .bg(theme.overlay)
                        .child(icon(node_icon(row.remote), 18., theme.text_secondary)),
                )
            })
            .child(identity);
        let permission = (!compact && !confirm).then(|| {
            div()
                .text_size(sp(12.5))
                .text_color(permission_color)
                .when(!removed, |col| col.child(permission))
        });
        node_columns(location, permission, actions)
            .h(px(ROW_HEIGHT))
            .when(pos > 0, |el| el.border_t_1().border_color(theme.border))
            .when(focus, |el| {
                el.bg(theme.overlay).border_b_1().border_color(theme.accent)
            })
            .into_any_element()
    }

    pub(super) fn render_node_save_bar(&self, theme: Theme, cx: &mut Context<Self>) -> Div {
        let tw = &self.team_workbench;
        let editor = &tw.nodes;
        let pending = editor.draft.pending();
        let dirty = pending > 0 || tw.globals_changed(cx);
        let disabled = tw.busy() || editor.confirm.is_some();
        let external = matches!(tw.serve_state, ServeState::RunningExternal);
        let running = matches!(tw.serve_state, ServeState::RunningManaged { .. });
        node_save_bar()
            .when(pending > 0, |el| {
                el.child(
                    div()
                        .text_size(sp(12.5))
                        .text_color(theme.accent)
                        .child(tr!("deerflow.team.pending_nodes", count = pending)),
                )
                .child(df_button(
                    "team-undo-nodes",
                    crate::i18n::label("deerflow.team.revert_nodes"),
                    disabled,
                    SettingsButtonStyle::ModelNavigation { selected: false },
                    theme,
                    cx,
                    |this, _, cx| {
                        let tw = &mut this.team_workbench;
                        tw.nodes.reset(&tw.config_doc, cx);
                        cx.notify();
                    },
                ))
            })
            .when(editor.active == 0 && editor.draft.count() > 0, |el| {
                el.child(
                    div()
                        .text_size(sp(12.))
                        .text_color(theme.text_secondary)
                        .child(crate::i18n::label("deerflow.team.start_requires_node")),
                )
            })
            .child(div().flex_1())
            .when(tw.error.is_some(), |el| {
                el.child(df_button(
                    "team-cfg-reload",
                    crate::i18n::label("deerflow.team.discard"),
                    tw.busy(),
                    false,
                    theme,
                    cx,
                    |this, _, cx| this.team_load_config_editor(cx),
                ))
            })
            .child(df_button(
                "team-cfg-save",
                crate::i18n::label("deerflow.team.save_only"),
                disabled || !dirty,
                external && dirty,
                theme,
                cx,
                |this, _, cx| this.team_save_config(false, cx),
            ))
            .when(!external, |el| {
                el.child(df_button(
                    "team-cfg-save-restart",
                    if running {
                        crate::i18n::label("deerflow.team.save_restart")
                    } else {
                        crate::i18n::label("deerflow.team.save_start")
                    },
                    disabled
                        || editor.active == 0
                        || matches!(tw.serve_state, ServeState::Starting),
                    dirty,
                    theme,
                    cx,
                    |this, _, cx| this.team_save_config(true, cx),
                ))
            })
    }
}

impl Waku {
    pub(super) fn render_node_form(
        &self,
        form: &Form,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let tw = &self.team_workbench;
        let remote = form.remote;
        let existing = form.previous.is_some();
        let kind = if remote {
            crate::i18n::label("deerflow.team.gateway")
        } else {
            crate::i18n::label("deerflow.team.daemon")
        };
        let title = if existing {
            crate::i18n::label("deerflow.team.edit_node")
        } else {
            crate::i18n::label("deerflow.team.add_node")
        };
        let mut body = panel(theme)
            .mt(px(8.))
            .child(
                div()
                    .flex()
                    .items_center()
                    .justify_between()
                    .gap(px(10.))
                    .pb(px(12.))
                    .border_b_1()
                    .border_color(theme.border)
                    .child(heading(theme, title))
                    .child(
                        tag(
                            theme,
                            div()
                                .flex()
                                .items_center()
                                .gap(px(6.))
                                .child(icon("icons/lock.svg", 12., theme.text_secondary))
                                .child(kind),
                        )
                        .id("team-node-kind")
                        .tooltip(Tooltip::text(crate::i18n::label(
                            "deerflow.team.node_type_locked",
                        ))),
                    ),
            )
            .child(
                div()
                    .flex()
                    .flex_wrap()
                    .gap(px(12.))
                    .child(
                        labeled_field(
                            crate::i18n::label("deerflow.team.node_name"),
                            tw.prof_name.clone(),
                            &theme,
                        )
                        .min_w(px(180.))
                        .flex_1(),
                    )
                    .child(
                        labeled_field(
                            crate::i18n::label("deerflow.team.node_description"),
                            tw.prof_desc.clone(),
                            &theme,
                        )
                        .min_w(px(200.))
                        .flex_1(),
                    ),
            )
            .when(
                form.previous
                    .as_deref()
                    .is_some_and(|prev| tw.prof_name.read(cx).content().trim() != prev),
                |el| {
                    el.child(
                        div()
                            .text_size(sp(12.))
                            .text_color(theme.warning)
                            .child(crate::i18n::label("deerflow.team.rename_hint")),
                    )
                },
            );
        if remote {
            body = body
                .child(labeled_field(
                    crate::i18n::label("deerflow.team.remote_url"),
                    tw.prof_remote_url.clone(),
                    &theme,
                ))
                .child(labeled_field(
                    crate::i18n::label("deerflow.team.token_env"),
                    tw.prof_token_env.clone(),
                    &theme,
                ))
                .child(
                    div()
                        .flex()
                        .flex_col()
                        .gap(px(5.))
                        .child(
                            div()
                                .flex()
                                .items_center()
                                .justify_between()
                                .gap(px(8.))
                                .child(
                                    div()
                                        .flex_1()
                                        .min_w_0()
                                        .text_size(sp(12.))
                                        .text_color(theme.text_secondary)
                                        .child(if tw.token_configured(cx) {
                                            crate::i18n::label("deerflow.team.token_keep")
                                        } else {
                                            crate::i18n::label("deerflow.team.token")
                                        }),
                                )
                                .child(df_button(
                                    "team-cfg-toggle-token",
                                    if tw.token_revealed {
                                        crate::i18n::label("deerflow.team.hide")
                                    } else {
                                        crate::i18n::label("deerflow.team.show")
                                    },
                                    false,
                                    false,
                                    theme,
                                    cx,
                                    |this, _, cx| {
                                        let tw = &mut this.team_workbench;
                                        tw.token_revealed = !tw.token_revealed;
                                        let masked = !tw.token_revealed;
                                        tw.prof_token_value
                                            .update(cx, |i, cx| i.set_masked(masked, cx));
                                        cx.notify();
                                    },
                                )),
                        )
                        .child(render_input_frame(tw.prof_token_value.clone(), &theme)),
                );
        } else {
            body = body.child(labeled_field(
                crate::i18n::label("deerflow.team.workspace"),
                tw.prof_workspace.clone(),
                &theme,
            ));
        }
        body = body
            .child(
                div()
                    .flex()
                    .flex_col()
                    .gap(px(7.))
                    .child(
                        div()
                            .text_size(sp(12.))
                            .text_color(theme.text_secondary)
                            .child(crate::i18n::label("deerflow.team.default_permissions")),
                    )
                    .child(div().flex().flex_wrap().gap(px(6.)).children(
                        ["ask", "auto", "full_access"].into_iter().map(|perm| {
                            let selected = tw.prof_permission == perm;
                            df_button(
                                SharedString::from(format!("team-cfg-perm-{perm}")),
                                div()
                                    .flex()
                                    .items_center()
                                    .gap(px(5.))
                                    .when(selected, |el| {
                                        el.child(icon("icons/check.svg", 13., theme.text))
                                    })
                                    .child(permission_text(perm)),
                                false,
                                selected,
                                theme,
                                cx,
                                move |this, _, cx| {
                                    this.team_workbench.prof_permission = perm.to_owned();
                                    cx.notify();
                                },
                            )
                        }),
                    ))
                    .when(tw.prof_permission == "full_access", |d| {
                        d.child(
                            div()
                                .text_size(sp(12.))
                                .text_color(theme.warning)
                                .child(crate::i18n::label("deerflow.team.always_warning")),
                        )
                    }),
            )
            .child(
                div()
                    .flex()
                    .pt(px(10.))
                    .border_t_1()
                    .border_color(theme.border)
                    .child(df_button(
                        "team-node-advanced",
                        div()
                            .flex()
                            .items_center()
                            .gap(px(6.))
                            .child(icon(
                                if form.advanced {
                                    "icons/chevron-down.svg"
                                } else {
                                    "icons/chevron-right.svg"
                                },
                                13.,
                                theme.text_secondary,
                            ))
                            .child(crate::i18n::label("deerflow.team.node_advanced")),
                        false,
                        SettingsButtonStyle::ModelNavigation { selected: false },
                        theme,
                        cx,
                        |this, _, cx| {
                            if let Some(form) = &mut this.team_workbench.nodes.form {
                                form.advanced = !form.advanced;
                                cx.notify();
                            }
                        },
                    )),
            );
        if form.advanced {
            if remote {
                body = body
                    .child(labeled_field(
                        crate::i18n::label("deerflow.team.local_bridge"),
                        tw.prof_bridge.clone(),
                        &theme,
                    ))
                    .child(labeled_field(
                        crate::i18n::label("deerflow.team.override"),
                        tw.prof_mcp_url.clone(),
                        &theme,
                    ))
                    .child(self.render_node_command(theme, cx));
            } else {
                body = body
                    .child(labeled_field(
                        crate::i18n::label("deerflow.team.root"),
                        tw.prof_desktop_root.clone(),
                        &theme,
                    ))
                    .child(labeled_field(
                        crate::i18n::label("deerflow.team.bridge"),
                        tw.prof_bridge.clone(),
                        &theme,
                    ));
            }
        }
        body.when_some(form.error.clone(), |el, error| {
            el.child(
                div()
                    .text_size(sp(12.5))
                    .text_color(theme.danger)
                    .child(error),
            )
        })
        .child(
            div()
                .pt(px(12.))
                .border_t_1()
                .border_color(theme.border)
                .flex()
                .items_center()
                .flex_wrap()
                .gap(px(8.))
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .text_size(sp(12.))
                        .text_color(theme.text_secondary)
                        .child(crate::i18n::label("deerflow.team.node_stage_hint")),
                )
                .child(df_button(
                    "team-node-cancel",
                    crate::i18n::label("common.cancel"),
                    false,
                    false,
                    theme,
                    cx,
                    |this, window, cx| this.close_team_node(false, window, cx),
                ))
                .child(df_button(
                    "team-node-done",
                    crate::i18n::label("deerflow.team.node_done"),
                    false,
                    true,
                    theme,
                    cx,
                    |this, window, cx| this.close_team_node(true, window, cx),
                )),
        )
        .into_any_element()
    }

    fn render_node_command(&self, theme: Theme, cx: &mut Context<Self>) -> Div {
        let tw = &self.team_workbench;
        let callback = tw.prof_mcp_url.read(cx).content().trim();
        let cmd = gateway_command_preview(
            tw.prof_remote_url.read(cx).content(),
            tw.prof_token_env.read(cx).content(),
            if callback.is_empty() {
                tw.cfg_mcp_url.read(cx).content()
            } else {
                callback
            },
            tw.command_shell,
        );
        let copy_cmd = cmd.clone();
        div()
            .p(px(10.))
            .rounded(px(8.))
            .bg(theme.inset)
            .flex()
            .flex_col()
            .gap(px(7.))
            .child(
                div()
                    .text_size(sp(12.))
                    .text_color(theme.text)
                    .child(crate::i18n::label("deerflow.team.launch_command")),
            )
            .child(
                div()
                    .flex()
                    .flex_wrap()
                    .items_center()
                    .gap(px(5.))
                    .children(
                        [
                            ("PowerShell", CommandShell::PowerShell),
                            ("Bash", CommandShell::Bash),
                        ]
                        .into_iter()
                        .map(|(title, shell)| {
                            df_button(
                                SharedString::from(format!("team-shell-{title}")),
                                title,
                                false,
                                tw.command_shell == shell,
                                theme,
                                cx,
                                move |this, _, cx| {
                                    this.team_workbench.command_shell = shell;
                                    cx.notify();
                                },
                            )
                        }),
                    )
                    .child(df_button(
                        "team-cfg-copy-cmd",
                        crate::i18n::label("common.copy"),
                        false,
                        false,
                        theme,
                        cx,
                        move |this, _, cx| {
                            cx.write_to_clipboard(ClipboardItem::new_string(copy_cmd.clone()));
                            this.show_toast(crate::i18n::label("deerflow.team.copied").to_owned());
                        },
                    )),
            )
            .child(
                div()
                    .text_size(sp(11.5))
                    .line_height(sp(17.))
                    .text_color(theme.code_text)
                    .child(cmd),
            )
    }
}
