use super::super::composer::{
    composer_card, composer_controls, composer_send_button, composer_spinner_button,
    composer_stack, composer_stop_button, composer_toolbar,
};
use super::super::deerflow_settings::df_button;
use super::super::*;
use super::{
    ConfigEditor, MAX_TEAM_MEMBERS, ProcessDrawerMode, TeamComposerAction, TeamConfirm,
    team_process_drawer_mode,
};
use super::config_file::{CommandShell, gateway_command_preview};
use super::supervisor::ServeState;

use crate::ui::ActivationExt;
use gpui::{ClipboardItem, hsla};

const MEMBER_COLUMN_WIDTH: f32 = 264.0;

impl Waku {
    pub(in super::super) fn render_team_workspace(
        &mut self,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let theme = Theme::current(cx);
        let tw = &self.team_workbench;
        let busy = tw.busy();

        let roster_collapsed = self.state.team_roster_collapsed;
        let available_main_width = (f32::from(window.viewport_size().width)
            - self.sidebar_rendered_width
            - if roster_collapsed {
                0.0
            } else {
                MEMBER_COLUMN_WIDTH
            })
        .max(0.0);
        let detail_open = tw
            .active_detail_stage()
            .and_then(|stage| stage.task.as_ref())
            .is_some();
        let drawer_mode = team_process_drawer_mode(detail_open, available_main_width);
        let chat_width = match drawer_mode {
            ProcessDrawerMode::Docked(w) => (available_main_width - w).max(0.0),
            _ => available_main_width,
        };
        let overlay_open = matches!(drawer_mode, ProcessDrawerMode::Overlay(_));
        let mut body = div()
            .relative()
            .flex_1()
            .min_h_0()
            .w_full()
            .flex()
            .flex_col();

        if let Some(banner) = self.render_team_status_banners(&theme, false, cx) {
            body = body.child(banner);
        }

        if tw.paths.agent_team_bin.is_none() {
            body = body.child(self.render_missing_binary_banner(&theme, false, cx));
        }

        body = body
            .child(
                div()
                    .flex_1()
                    .min_h_0()
                    .flex()
                    .when(!roster_collapsed, |row| {
                        row.child(self.render_team_left_column(&theme, cx))
                    })
                    .child(self.render_team_detail_column(
                        chat_width,
                        overlay_open,
                        &theme,
                        busy,
                        cx,
                    ))
                    .when_some(
                        match drawer_mode {
                            ProcessDrawerMode::Docked(w) => Some(w),
                            _ => None,
                        },
                        |row, w| {
                            row.child(self.render_team_process_drawer(w, false, &theme, busy, cx))
                        },
                    ),
            )
            .when_some(
                match drawer_mode {
                    ProcessDrawerMode::Overlay(w) => Some(w),
                    _ => None,
                },
                |body, w| {
                    body.child(
                        div()
                            .id("team-process-drawer-backdrop")
                            .absolute()
                            .inset_0()
                            .occlude()
                            .bg(team_scrim(&theme))
                            .flex()
                            .justify_end()
                            .on_click(cx.listener(|this, _, _, cx| {
                                this.team_close_detail_drawer(cx);
                            }))
                            .child(self.render_team_process_drawer(w, true, &theme, busy, cx)),
                    )
                },
            );

        div()
            .id("team-workspace-root")
            .relative()
            .flex_1()
            .min_h_0()
            .w_full()
            .flex()
            .flex_col()
            .bg(theme.surface)
            .child(self.render_team_header(window, &theme, busy, cx))
            .child(body)
            .into_any_element()
    }

    fn render_team_header(
        &self,
        window: &Window,
        theme: &Theme,
        busy: bool,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let tw = &self.team_workbench;
        let team_title = tw
            .selected_team()
            .map(|t| t.name.clone())
            .unwrap_or_else(|| crate::i18n::label("deerflow.team.empty").to_owned());
        let team_goal = match tw.selected_team() {
            None => crate::i18n::label("deerflow.team.start_hint").to_owned(),
            Some(team) if team.goal.trim().is_empty() => {
                crate::i18n::label("deerflow.team.set_goal").to_owned()
            }
            Some(team) => team
                .goal
                .trim()
                .lines()
                .next()
                .unwrap_or_default()
                .to_owned(),
        };

        let (dot_color, serve_label) = match &tw.serve_state {
            ServeState::RunningManaged { .. } => {
                let listen = if tw.config_doc.mcp_listen.trim().is_empty() {
                    crate::i18n::label("deerflow.team.running").to_owned()
                } else {
                    tr!(
                        "deerflow.team.running_at",
                        address = tw.config_doc.mcp_listen.trim()
                    )
                };
                (theme.success, listen)
            }
            ServeState::RunningExternal => (
                theme.success,
                crate::i18n::label("deerflow.team.external_running").to_owned(),
            ),
            ServeState::Starting => (
                theme.warning,
                crate::i18n::label("deerflow.team.starting").to_owned(),
            ),
            ServeState::Failed(_) => (
                theme.danger,
                crate::i18n::label("deerflow.team.retry_coordinator").to_owned(),
            ),
            ServeState::Stopped => (
                theme.text_tertiary,
                crate::i18n::label("deerflow.team.start_coordinator").to_owned(),
            ),
        };

        let left_window_controls = (!self.sidebar_visible)
            .then(|| {
                self.render_client_window_controls(
                    super::super::window_chrome::WindowControlSide::Left,
                    window,
                    cx,
                )
            })
            .flatten();
        let right_window_controls = self.render_client_window_controls(
            super::super::window_chrome::WindowControlSide::Right,
            window,
            cx,
        );

        div()
            .id("team-window-header")
            .h(px(48.0))
            .flex_none()
            .flex()
            .items_center()
            .gap(px(8.0))
            .border_b_1()
            .border_color(theme.border)
            .children(left_window_controls)
            .pl(if self.sidebar_visible {
                px(14.0 + (TRAFFIC_LIGHT_CLEARANCE - self.sidebar_rendered_width).max(0.0))
            } else {
                px(0.0)
            })
            .pr(px(14.0))
            .when(!self.sidebar_visible, |element| {
                element
                    .child(
                        self.window_drag_region(
                            div()
                                .id("team-header-traffic-light-drag-region")
                                .w(px(TRAFFIC_LIGHT_CLEARANCE - 8.0))
                                .h_full()
                                .flex_none(),
                            cx,
                        ),
                    )
                    .child(
                        div()
                            .flex()
                            .items_center()
                            .gap(px(6.0))
                            .child(self.render_sidebar_toggle(cx))
                            .child(
                                div()
                                    .flex()
                                    .items_center()
                                    .gap(px(2.0))
                                    .child(self.render_history_button(
                                        "team-navigate-back",
                                        "icons/arrow-left.svg",
                                        !self.session_navigation.back.is_empty()
                                            || self.team_page_open,
                                        true,
                                        cx,
                                    ))
                                    .child(self.render_history_button(
                                        "team-navigate-forward",
                                        "icons/arrow-right.svg",
                                        !self.session_navigation.forward.is_empty(),
                                        false,
                                        cx,
                                    )),
                            ),
                    )
            })
            .child(self.render_team_selector(team_title, theme, busy, cx))
            .child(df_button(
                "team-header-create",
                crate::i18n::label("deerflow.team.new"),
                busy,
                false,
                *theme,
                cx,
                |this, window, cx| this.team_open_create_modal(window, cx),
            ))
            .child(
                self.window_drag_region(
                    div()
                        .id("team-header-drag-region")
                        .h_full()
                        .flex_1()
                        .min_w_0()
                        .flex()
                        .items_center()
                        .child(
                            div()
                                .min_w_0()
                                .truncate()
                                .text_size(sp(12.5))
                                .text_color(theme.text_secondary)
                                .child(team_goal),
                        ),
                    cx,
                ),
            )
            .child(
                div()
                    .flex_none()
                    .flex()
                    .items_center()
                    .gap(px(8.0))
                    .child(
                        div()
                            .id("team-serve-status-pill")
                            .h(px(29.0))
                            .px(px(10.0))
                            .rounded(px(7.0))
                            .border_1()
                            .border_color(theme.border_strong)
                            .bg(theme.raised)
                            .flex()
                            .items_center()
                            .gap(px(7.0))
                            .cursor_default()
                            .hover(|el| el.bg(theme.overlay))
                            .tab_index(0)
                            .focus_visible(|el| el.border_color(theme.accent))
                            .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
                            .on_activation(cx, |this, _, cx| this.team_toggle_serve(cx))
                            .child(div().size(px(7.0)).rounded_full().bg(dot_color))
                            .child(
                                div()
                                    .text_size(sp(12.5))
                                    .text_color(theme.text_secondary)
                                    .child(serve_label),
                            ),
                    ),
            )
            .children(right_window_controls)
            .into_any_element()
    }

    fn render_team_status_banners(
        &self,
        theme: &Theme,
        rounded: bool,
        cx: &mut Context<Self>,
    ) -> Option<AnyElement> {
        let tw = &self.team_workbench;
        if let Some(err) = &tw.error {
            return Some(
                banner_frame(div(), rounded, theme.danger)
                    .px(px(16.0))
                    .py(px(8.0))
                    .bg(theme.danger_soft)
                    .flex()
                    .items_center()
                    .justify_between()
                    .gap(px(8.0))
                    .child(
                        div()
                            .flex_1()
                            .min_w_0()
                            .text_size(sp(12.5))
                            .text_color(theme.danger)
                            .child(err.clone()),
                    )
                    .child(df_button(
                        "team-dismiss-error",
                        crate::i18n::label("deerflow.team.close"),
                        false,
                        false,
                        *theme,
                        cx,
                        |this, _, cx| {
                            this.team_workbench.error = None;
                            cx.notify();
                        },
                    ))
                    .into_any_element(),
            );
        }
        if let Some(notice) = &tw.notice {
            return Some(
                banner_frame(div(), rounded, theme.border)
                    .px(px(16.0))
                    .py(px(6.0))
                    .bg(theme.raised)
                    .flex()
                    .items_center()
                    .justify_between()
                    .gap(px(8.0))
                    .child(
                        div()
                            .flex_1()
                            .min_w_0()
                            .text_size(sp(12.5))
                            .text_color(theme.text_secondary)
                            .child(notice.clone()),
                    )
                    .child(df_button(
                        "team-dismiss-notice",
                        crate::i18n::label("deerflow.team.dismiss"),
                        false,
                        false,
                        *theme,
                        cx,
                        |this, _, cx| {
                            this.team_workbench.notice = None;
                            cx.notify();
                        },
                    ))
                    .into_any_element(),
            );
        }
        None
    }

    fn render_missing_binary_banner(
        &self,
        theme: &Theme,
        rounded: bool,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        banner_frame(div(), rounded, theme.border)
            .px(px(16.0))
            .py(px(10.0))
            .bg(theme.raised)
            .flex()
            .items_center()
            .justify_between()
            .gap(px(12.0))
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .text_size(sp(12.5))
                    .text_color(theme.text_secondary)
                    .child(tr!(
                        "deerflow.team.missing_hint",
                        path = self.team_workbench.paths.config_path.display()
                    )),
            )
            .child(df_button(
                "team-missing-bin-refresh",
                crate::i18n::label("deerflow.team.detect"),
                false,
                false,
                *theme,
                cx,
                |this, _, cx| {
                    this.team_workbench.paths = super::paths::TeamPaths::discover();
                    this.team_refresh_all(false, cx);
                },
            ))
            .into_any_element()
    }

    fn render_team_left_column(&self, theme: &Theme, cx: &mut Context<Self>) -> AnyElement {
        let tw = &self.team_workbench;
        let members = tw.active_members();
        let participants = tw.participants(cx).unwrap_or_default();
        let has_team = tw.selected_team_id.is_some();

        let mut member_list = div()
            .flex()
            .flex_col()
            .gap(px(4.0))
            .px(px(8.0))
            .pb(px(10.0));
        if members.is_empty() {
            member_list = member_list.child(
                div()
                    .px(px(8.0))
                    .py(px(10.0))
                    .text_size(sp(12.0))
                    .text_color(theme.text_tertiary)
                    .child(if has_team && tw.profiles.is_empty() {
                        crate::i18n::label("deerflow.team.configure_first")
                    } else if has_team {
                        crate::i18n::label("deerflow.team.no_members")
                    } else {
                        crate::i18n::label("deerflow.team.roster_hint")
                    }),
            );
        } else {
            for member in &members {
                let selected = participants.contains(&member.id);
                let active_step = tw.work.timeline.last().and_then(|turn| {
                    turn.steps.iter().find(|s| {
                        s.member_id == member.id
                            && matches!(
                                s.status.as_str(),
                                "running" | "queued" | "waiting_input" | "blocked"
                            )
                    })
                });
                let is_remote = tw.profile_is_remote(&member.profile);
                let initial: String = member
                    .name
                    .chars()
                    .next()
                    .map(|c| c.to_uppercase().to_string())
                    .unwrap_or_else(|| "A".to_owned());
                let name = member.name.clone();
                let member_id_remove = member.id.clone();
                let member_name_remove = member.name.clone();
                member_list = member_list.child(
                    div()
                        .id(SharedString::from(format!("team-member-row-{}", member.id)))
                        .group("member-row")
                        .px(px(8.0))
                        .py(px(7.0))
                        .rounded(px(8.0))
                        .border_1()
                        .border_color(if selected {
                            theme.accent
                        } else {
                            gpui::transparent_black()
                        })
                        .bg(if selected {
                            theme.sidebar_item_background
                        } else {
                            gpui::transparent_black()
                        })
                        .flex()
                        .items_center()
                        .gap(px(8.0))
                        .cursor_default()
                        .hover(|el| el.bg(theme.sidebar_item_background))
                        .tab_index(0)
                        .focus_visible(|el| el.border_color(theme.accent))
                        .on_activation(cx, move |this, window, cx| {
                            this.insert_team_member(&name, window, cx)
                        })
                        .child(
                            div()
                                .size(px(26.0))
                                .flex_none()
                                .rounded_full()
                                .bg(theme.overlay)
                                .flex()
                                .items_center()
                                .justify_center()
                                .text_size(sp(11.5))
                                .font_weight(FontWeight::SEMIBOLD)
                                .text_color(theme.text)
                                .child(initial),
                        )
                        .child(
                            div()
                                .flex_1()
                                .min_w_0()
                                .flex()
                                .flex_col()
                                .gap(px(2.0))
                                .child(
                                    div()
                                        .flex()
                                        .items_center()
                                        .gap(px(6.0))
                                        .child(
                                            div()
                                                .truncate()
                                                .text_size(sp(12.5))
                                                .font_weight(FontWeight::MEDIUM)
                                                .text_color(theme.text)
                                                .child(member.name.clone()),
                                        )
                                        .child(
                                            div()
                                                .px(px(5.0))
                                                .py(px(1.0))
                                                .rounded(px(4.0))
                                                .bg(theme.overlay)
                                                .text_size(sp(10.5))
                                                .text_color(if is_remote {
                                                    theme.accent
                                                } else {
                                                    theme.text_tertiary
                                                })
                                                .child(if is_remote {
                                                    tr!(
                                                        "deerflow.team.remote_at",
                                                        node = member.profile
                                                    )
                                                } else {
                                                    tr!(
                                                        "deerflow.team.local_at",
                                                        node = member.profile
                                                    )
                                                }),
                                        ),
                                )
                                .when_some(active_step, |col, s| {
                                    col.child(
                                        div()
                                            .text_size(sp(11.5))
                                            .text_color(job_status_color(theme, &s.status))
                                            .child(job_status_label(&s.status)),
                                    )
                                })
                                .when(
                                    active_step.is_none() && !member.description.trim().is_empty(),
                                    |col| {
                                        col.child(
                                            div()
                                                .truncate()
                                                .text_size(sp(11.5))
                                                .text_color(theme.text_tertiary)
                                                .child(member.description.clone()),
                                        )
                                    },
                                ),
                        )
                        .child(
                            div()
                                .id(SharedString::from(format!("team-member-del-{}", member.id)))
                                .size(px(24.0))
                                .flex_none()
                                .rounded(px(6.0))
                                .border_1()
                                .border_color(gpui::transparent_black())
                                .flex()
                                .items_center()
                                .justify_center()
                                .cursor_default()
                                .hover(|el| el.bg(theme.overlay_strong))
                                .tab_index(0)
                                .focus_visible(|el| el.border_color(theme.accent))
                                .tooltip(Tooltip::text(crate::i18n::label(
                                    "deerflow.team.remove_member",
                                )))
                                .child(icon("icons/x.svg", 12.0, theme.text_secondary))
                                .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
                                .on_activation(cx, move |this, window, cx| {
                                    this.team_request_remove_member(
                                        member_id_remove.clone(),
                                        member_name_remove.clone(),
                                        window,
                                        cx,
                                    );
                                }),
                        ),
                );
            }
        }

        div()
            .w(px(MEMBER_COLUMN_WIDTH))
            .flex_none()
            .h_full()
            .min_h_0()
            .border_r_1()
            .border_color(theme.border)
            .flex()
            .flex_col()
            .child(
                div()
                    .px(px(12.0))
                    .pt(px(12.0))
                    .pb(px(6.0))
                    .flex()
                    .items_center()
                    .justify_between()
                    .child(
                        div()
                            .text_size(sp(11.5))
                            .font_weight(FontWeight::SEMIBOLD)
                            .text_color(theme.text_tertiary)
                            .child(tr!("deerflow.team.roster", count = members.len())),
                    )
                    .child(
                        div()
                            .flex()
                            .items_center()
                            .gap(px(4.0))
                            .when(has_team, |el| {
                                el.child(
                                    div()
                                        .id("team-open-add-member")
                                        .px(px(6.0))
                                        .py(px(2.0))
                                        .rounded(px(5.0))
                                        .text_size(sp(11.5))
                                        .text_color(theme.accent)
                                        .border_1()
                                        .border_color(gpui::transparent_black())
                                        .cursor_default()
                                        .hover(|h| h.bg(theme.overlay))
                                        .tab_index(0)
                                        .focus_visible(|el| el.border_color(theme.accent))
                                        .child(if tw.profiles.is_empty() {
                                            crate::i18n::label("deerflow.team.configure")
                                        } else {
                                            crate::i18n::label("deerflow.team.add")
                                        })
                                        .on_activation(cx, |this, window, cx| {
                                            this.team_open_add_member_modal(None, window, cx);
                                        }),
                                )
                            })
                            .child(
                                div()
                                    .id("team-roster-collapse")
                                    .size(px(24.0))
                                    .rounded(px(6.0))
                                    .border_1()
                                    .border_color(gpui::transparent_black())
                                    .flex()
                                    .items_center()
                                    .justify_center()
                                    .cursor_default()
                                    .hover(|el| el.bg(theme.overlay))
                                    .active(|el| el.bg(theme.overlay_strong))
                                    .tab_index(0)
                                    .focus_visible(|el| el.border_color(theme.accent))
                                    .tooltip(Tooltip::text(crate::i18n::label(
                                        "deerflow.team.collapse_members",
                                    )))
                                    .child(icon("icons/panel-left.svg", 14.0, theme.text_tertiary))
                                    .on_activation(cx, |this, _, cx| {
                                        this.set_team_roster_collapsed(true, cx);
                                    }),
                            ),
                    ),
            )
            .child(
                div()
                    .id("team-roster-scroll")
                    .flex_1()
                    .min_h_0()
                    .overflow_y_scroll()
                    .track_scroll(&tw.roster_scroll)
                    .child(member_list),
            )
            .into_any_element()
    }

    fn render_team_detail_column(
        &self,
        width: f32,
        overlay_open: bool,
        theme: &Theme,
        busy: bool,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let tw = &self.team_workbench;
        let thread = tw
            .work
            .threads
            .iter()
            .find(|t| Some(&t.root) == tw.selected_task_root.as_ref());
        let mut header = div()
            .flex()
            .items_center()
            .gap(px(8.))
            .px(px(16.))
            .py(px(10.))
            .border_b_1()
            .border_color(theme.border)
            .when(self.state.team_roster_collapsed, |row| {
                row.child(
                    div()
                        .id("team-roster-expand")
                        .size(px(26.0))
                        .flex_none()
                        .rounded(px(6.0))
                        .border_1()
                        .border_color(gpui::transparent_black())
                        .flex()
                        .items_center()
                        .justify_center()
                        .cursor_default()
                        .hover(|el| el.bg(theme.overlay))
                        .active(|el| el.bg(theme.overlay_strong))
                        .tab_index(0)
                        .focus_visible(|el| el.border_color(theme.accent))
                        .tooltip(Tooltip::text(tr!(
                            "deerflow.team.expand_members",
                            count = tw.active_members().len()
                        )))
                        .child(icon("icons/panel-left.svg", 14.0, theme.text_secondary))
                        .on_activation(cx, |this, _, cx| {
                            this.set_team_roster_collapsed(false, cx);
                        }),
                )
            })
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .truncate()
                    .text_size(sp(14.))
                    .font_weight(FontWeight::SEMIBOLD)
                    .text_color(theme.text)
                    .child(thread.map_or_else(
                        || crate::i18n::label("deerflow.team.new_task").to_owned(),
                        |t| t.title.clone(),
                    )),
            );
        header = header.child(df_button(
            "team-new-turn",
            crate::i18n::label("deerflow.team.add_task"),
            busy,
            false,
            *theme,
            cx,
            |this, window, cx| this.new_team_thread(window, cx),
        ));
        let mut col = div()
            .flex_1()
            .min_w_0()
            .h_full()
            .min_h_0()
            .flex()
            .flex_col()
            .child(header);
        if tw.work.timeline.is_empty() && self.team_needs_members() {
            col = col.child(self.render_team_onboarding(theme, busy, cx));
        } else if tw.work.timeline.is_empty() {
            col = col.child(
                div()
                    .flex_1()
                    .flex()
                    .flex_col()
                    .items_center()
                    .justify_center()
                    .gap(px(10.))
                    .text_size(sp(14.))
                    .text_color(theme.text_secondary)
                    .child(icon("icons/users.svg", 28., theme.text_ghost))
                    .child(if tw.selected_team_id.is_none() {
                        crate::i18n::label("deerflow.team.create_hint")
                    } else if busy && tw.selected_task_root.is_some() {
                        crate::i18n::label("deerflow.team.loading")
                    } else {
                        crate::i18n::label("deerflow.team.prompt")
                    })
                    .when(tw.active_members().len() >= 2, |el| {
                        let members = tw.active_members();
                        el.child(
                            div()
                                .text_size(sp(12.))
                                .text_color(theme.text_tertiary)
                                .child(tr!(
                                    "deerflow.team.example",
                                    first = members[0].name,
                                    second = members[1].name
                                )),
                        )
                    }),
            );
        } else {
            let entity = cx.entity().downgrade();
            let selection = tw.selection.clone();
            col = col.child(
                div()
                    .relative()
                    .min_h_0()
                    .flex_1()
                    .child(md::render::frame_reset(selection.clone()))
                    .child(
                        list(tw.work.rows.clone(), move |index, _, cx| {
                            entity
                                .upgrade()
                                .map(|e| e.update(cx, |this, cx| this.render_team_turn(index, cx)))
                                .unwrap_or_else(|| div().into_any_element())
                        })
                        .size_full(),
                    )
                    .child(scrollbar::vertical(&tw.work.rows, &tw.timeline_scrollbar))
                    .when(!overlay_open, |el| el.child(team_selection_input(selection))),
            );
        }
        if let Some(reply) = &tw.work.pending_reply
            && !tw.needs_reselection()
            && !tw.profiles.is_empty()
        {
            col = col.child(self.render_user_input(
                reply,
                &tw.work.reply_input,
                Self::team_submit_reply,
                cx,
            ));
        }
        col.child(self.render_team_composer(width, theme, busy, cx))
            .into_any_element()
    }

    fn team_menu_handle(&self, id: impl Into<SharedString>, cx: &mut App) -> ContextMenuHandle {
        let composer = self.team_workbench.composer_input.clone();
        self.menu_handle_with(id, cx, move |open, window, cx| {
            composer.update(cx, |composer, cx| {
                if open {
                    composer.preserve_visual_focus_for_context_menu(window, cx);
                } else {
                    composer.release_visual_focus_for_context_menu(window, cx);
                }
            });
        })
    }

    fn team_markdown_ctx<'a>(
        &self,
        row: String,
        palette: &'a MarkdownPalette,
        metrics: MarkdownMetrics,
        selection: TranscriptSelection,
    ) -> MarkdownCtx<'a> {
        MarkdownCtx::new(row, palette, metrics, selection)
            .with_math_enabled(self.state.render_math)
            .with_link_handler(self.markdown_link_handler.clone())
    }

    fn render_team_markdown(
        &self,
        cache_key: &str,
        text: &str,
        streaming: bool,
        theme: &Theme,
        ctx: &MarkdownCtx<'_>,
    ) -> AnyElement {
        let rendered = {
            let mut cache = self.team_workbench.markdown_cache.borrow_mut();
            let view = cache.entry(cache_key.to_owned()).or_default();
            view.set_text(text, streaming);
            md::render::markdown(view, ctx)
        };
        rendered.unwrap_or_else(|| {
            md::render::plain_text(
                text.to_owned(),
                md::render::SANS_FAMILY,
                FontWeight::NORMAL,
                theme.text,
                ctx,
            )
        })
    }

    fn render_team_turn(&self, index: usize, cx: &mut Context<Self>) -> AnyElement {
        let theme = Theme::current(cx);
        let tw = &self.team_workbench;
        let Some(turn) = tw.work.timeline.get(index) else {
            return div().into_any_element();
        };
        let row_count = tw.work.timeline.len();
        let latest = index + 1 == row_count;
        let busy = tw.busy();
        let palette = MarkdownPalette::from_theme(&theme);
        let user_metrics = self.scaled_markdown_metrics(MarkdownMetrics::USER_MESSAGE);
        let body_metrics = self.scaled_markdown_metrics(MarkdownMetrics::BODY);
        let row_id = format!(
            "team-turn-{}-{index}",
            if turn.id.is_empty() {
                tw.selected_task_root.as_deref().unwrap_or("")
            } else {
                turn.id.as_str()
            }
        );
        let selection = tw.selection.clone();
        let composer_input = tw.composer_input.clone();
        let user_menu = self.team_menu_handle(format!("{row_id}-user-menu"), cx);
        let user_body = turn.body.clone();
        let user_ctx = self.team_markdown_ctx(
            format!("{row_id}-user"),
            &palette,
            user_metrics,
            tw.selection.clone(),
        );
        let user_bubble = context_menu(
            div()
                .id(SharedString::from(format!("{row_id}-user-bubble")))
                .max_w(px(540.0))
                .min_w_0()
                .rounded(px(12.0))
                .bg(theme.raised)
                .px(px(11.0))
                .py(px(7.0))
                .text_size(sp(14.0))
                .line_height(sp(20.0))
                .child(self.render_team_markdown(
                    &format!("{row_id}-user"),
                    &user_body,
                    false,
                    &theme,
                    &user_ctx,
                )),
            SharedString::from(format!("{row_id}-user-ctx")),
            &user_menu,
            move |_| {
                team_copy_menu_items(&user_body, &selection, Some(composer_input.clone()))
            },
        );
        let mut inner = div()
            .w_full()
            .max_w(px(CONTENT_MAX_WIDTH))
            .min_w_0()
            .flex()
            .flex_col()
            .gap(px(16.0))
            .text_color(theme.text)
            // Match local chat so a horizontal flex pass can't measure the Markdown at zero width.
            .child(div().w_full().flex().flex_col().items_end().child(user_bubble));
        for step in &turn.steps {
            let step_index = step.index;
            let author = if step.coordinating {
                tr!(
                    "deerflow.team.coordinator",
                    name = tw.member_name(&step.member_id)
                )
            } else {
                format!("@{}", tw.member_name(&step.member_id))
            };
            let key = format!("team-step-{index}-{step_index}");
            let mut heading = div()
                .flex()
                .items_center()
                .gap(px(8.))
                .flex_wrap()
                .child(
                    div()
                        .text_size(sp(13.5))
                        .font_weight(FontWeight::SEMIBOLD)
                        .child(author),
                )
                .when(step.status != "completed", |heading| {
                    heading.child(
                        div()
                            .text_size(sp(11.5))
                            .text_color(job_status_color(&theme, &step.status))
                            .child(job_status_label(&step.status)),
                    )
                })
                .child(div().flex_1());
            let mut details = None;
            if let Some(task) = step.task.as_ref() {
                let root = task.root.clone();
                let expanded = tw.work.detail.as_ref() == Some(&root);
                heading = heading.child(
                    df_button(
                        SharedString::from(format!("{key}-detail")),
                        if expanded {
                            crate::i18n::label("deerflow.team.hide_steps")
                        } else {
                            crate::i18n::label("deerflow.team.show_steps")
                        },
                        false,
                        expanded,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.team_toggle_detail_drawer(root.clone(), cx);
                        },
                    )
                    .when(step.status == "completed" && !expanded, |button| {
                        button
                            .h(px(22.))
                            .px(px(5.))
                            .border_0()
                            .bg(gpui::transparent_black())
                            .text_color(theme.text_tertiary)
                            .hover(|el| el.bg(theme.overlay).text_color(theme.text))
                    }),
                );
            }
            if step.coordinating && !step.error.is_empty() {
                let detail = (turn.id.clone(), step_index);
                let expanded = tw.work.coordination_detail.as_ref() == Some(&detail);
                heading = heading.child(df_button(
                    SharedString::from(format!("{key}-coordination-detail")),
                    if expanded {
                        crate::i18n::label("deerflow.team.hide_details")
                    } else {
                        crate::i18n::label("deerflow.team.details")
                    },
                    false,
                    expanded,
                    theme,
                    cx,
                    move |this, _, cx| {
                        let work = &mut this.team_workbench.work;
                        work.coordination_detail = (!expanded).then(|| detail.clone());
                        work.rows.remeasure();
                        cx.notify();
                    },
                ));
                if expanded {
                    let reason = if step.restart_profile.is_empty() {
                        crate::i18n::label("deerflow.team.check_node")
                    } else {
                        crate::i18n::label("deerflow.team.mcp_denied")
                    };
                    details = Some(
                        div()
                            .text_size(sp(12.))
                            .text_color(theme.text_secondary)
                            .child(tr!(
                                "deerflow.team.attempt",
                                attempt = step.attempt,
                                reason = reason
                            )),
                    );
                }
            }
            if latest && !turn.id.is_empty() && turn.status == "paused" && step.status == "failed" {
                if !step.restart_profile.is_empty() {
                    let run = turn.id.clone();
                    let attempt = step.attempt;
                    let profile = step.restart_profile.clone();
                    heading = heading.child(df_button(
                        SharedString::from(format!("{key}-reconnect")),
                        crate::i18n::label("deerflow.team.restart_retry"),
                        busy,
                        false,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.reconnect_team_member(&profile, &run, step_index, attempt, cx);
                        },
                    ));
                }
                for (op, label) in [
                    ("retry", crate::i18n::label("common.retry")),
                    ("skip", crate::i18n::label("deerflow.team.skip")),
                ] {
                    if op == "skip" && !step.can_skip {
                        continue;
                    }
                    let id = turn.id.clone();
                    let attempt = step.attempt;
                    heading = heading.child(df_button(
                        SharedString::from(format!("{key}-{op}")),
                        label,
                        busy,
                        op == "retry",
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.control_team_turn(op, id.clone(), step_index, attempt, cx)
                        },
                    ));
                }
            }
            let mut block = div().w_full().min_w_0().flex().flex_col().gap(px(7.)).child(heading);
            let mut copy_parts = Vec::new();
            let mut body_area = div()
                .id(SharedString::from(format!("{key}-body")))
                .w_full()
                .min_w_0()
                .flex()
                .flex_col()
                .gap(px(8.));
            if let Some(task) = step.task.as_ref() {
                block = block.children(self.render_approval_banners(task, &theme, busy, cx));
                if let Some(answer) = &task.answer {
                    let output = tw
                        .job_outputs
                        .get(&answer.id)
                        .map(|r| r.output.as_str())
                        .filter(|s| !s.is_empty())
                        .unwrap_or(&answer.result);
                    let output = turn.member_text(output);
                    if !output.is_empty() {
                        copy_parts.push(output.to_owned());
                        let body_ctx = self.team_markdown_ctx(
                            format!("{row_id}-{key}-answer"),
                            &palette,
                            body_metrics,
                            tw.selection.clone(),
                        );
                        let streaming = matches!(step.status.as_str(), "running" | "in_progress");
                        body_area = body_area.child(
                            div().w_full().min_w_0().child(self.render_team_markdown(
                                &format!("{row_id}-{key}-answer"),
                                output,
                                streaming,
                                &theme,
                                &body_ctx,
                            )),
                        );
                    }
                }
            }
            if !step.error.is_empty() {
                copy_parts.push(step.error.clone());
                let error_ctx = self.team_markdown_ctx(
                    format!("{row_id}-{key}-error"),
                    &palette,
                    body_metrics,
                    tw.selection.clone(),
                );
                body_area = body_area.child(
                    div()
                        .w_full()
                        .min_w_0()
                        .text_size(sp(13.5))
                        .line_height(sp(20.0))
                        .child(md::render::plain_text(
                            step.error.clone(),
                            md::render::SANS_FAMILY,
                            FontWeight::NORMAL,
                            theme.danger,
                            &error_ctx,
                        )),
                );
            }
            if !copy_parts.is_empty() {
                let step_copy = copy_parts.join("\n");
                let step_selection = tw.selection.clone();
                let step_menu = self.team_menu_handle(format!("{row_id}-{key}-menu"), cx);
                block = block.child(context_menu(
                    body_area,
                    SharedString::from(format!("{row_id}-{key}-ctx")),
                    &step_menu,
                    move |_| team_copy_menu_items(&step_copy, &step_selection, None),
                ));
            }
            inner = inner.child(block.children(details));
        }
        if turn.planning {
            let waiting = !turn.wait_reason.is_empty();
            let mut status = if waiting {
                turn.wait_reason.clone()
            } else if turn.steps.is_empty() {
                crate::i18n::label("deerflow.team.planning").to_owned()
            } else {
                crate::i18n::label("deerflow.team.next").to_owned()
            };
            if let Ok(start) = chrono::DateTime::parse_from_rfc3339(&turn.planning_since) {
                let seconds = chrono::Utc::now()
                    .timestamp()
                    .saturating_sub(start.timestamp());
                if seconds >= 5 {
                    status.push_str(&tr!("deerflow.team.waiting_suffix", seconds = seconds));
                }
            }
            inner = inner.child(
                div()
                    .text_size(sp(12.5))
                    .text_color(if waiting {
                        theme.warning
                    } else {
                        theme.text_secondary
                    })
                    .child(status),
            );
        }
        if !turn.note.is_empty() && !(latest && turn.question().is_some()) {
            let note_text = turn.note.clone();
            let note_selection = tw.selection.clone();
            let note_menu = self.team_menu_handle(format!("{row_id}-note-menu"), cx);
            let note_ctx = self.team_markdown_ctx(
                format!("{row_id}-note"),
                &palette,
                body_metrics,
                tw.selection.clone(),
            );
            inner = inner.child(context_menu(
                div()
                    .id(SharedString::from(format!("{row_id}-note")))
                    .w_full()
                    .min_w_0()
                    .child(self.render_team_markdown(
                        &format!("{row_id}-note"),
                        &note_text,
                        false,
                        &theme,
                        &note_ctx,
                    )),
                SharedString::from(format!("{row_id}-note-ctx")),
                &note_menu,
                move |_| team_copy_menu_items(&note_text, &note_selection, None),
            ));
        }
        div()
            .w_full()
            .flex()
            .justify_center()
            .px(px(20.0))
            .py(px(12.0))
            .when(index == 0, |element| element.pt(px(22.0)))
            .when(index + 1 == row_count, |element| element.pb(px(22.0)))
            .child(inner)
            .into_any_element()
    }

    fn render_team_process_drawer(
        &self,
        width: f32,
        is_overlay: bool,
        theme: &Theme,
        busy: bool,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let tw = &self.team_workbench;
        let Some(stage) = tw.active_detail_stage() else {
            return div().into_any_element();
        };
        let Some(task) = stage.task.as_ref() else {
            return div().into_any_element();
        };
        let author = if stage.coordinating {
            tr!(
                "deerflow.team.coordinator",
                name = tw.member_name(&stage.member_id)
            )
        } else {
            format!("@{}", tw.member_name(&stage.member_id))
        };
        let (access_label, writable) = match task.policy.access.as_str() {
            "tools" => (crate::i18n::label("deerflow.team.auto_allow"), true),
            "gateway" => (crate::i18n::label("deerflow.team.writable"), true),
            "edit" => (crate::i18n::label("deerflow.team.edit_access"), true),
            _ => (crate::i18n::label("deerflow.team.review_access"), false),
        };
        let step_count = task.steps.len().max(task.jobs);
        let target = task.policy.target.trim();
        let root_id_cancel = task.root.clone();

        let palette = MarkdownPalette::from_theme(theme);
        let drawer_metrics = self.scaled_markdown_metrics(MarkdownMetrics::COMPACT);
        let drawer_ctx = self.team_markdown_ctx(
            format!("drawer-{}", task.root),
            &palette,
            drawer_metrics,
            tw.drawer_selection.clone(),
        );

        let mut panel = div()
            .id("team-process-drawer")
            .w(px(width))
            .flex_none()
            .h_full()
            .min_h_0()
            .flex()
            .flex_col()
            .bg(theme.surface)
            .border_l_1()
            .border_color(if is_overlay {
                theme.border_strong
            } else {
                theme.border
            });
        if is_overlay {
            panel = panel
                .occlude()
                .shadow_lg()
                .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
                .on_click(|_, _, cx| cx.stop_propagation());
        }

        panel
            .child(
                div()
                    .px(px(14.0))
                    .py(px(10.0))
                    .border_b_1()
                    .border_color(theme.border)
                    .flex()
                    .items_center()
                    .justify_between()
                    .gap(px(8.0))
                    .child(
                        div()
                            .flex_1()
                            .min_w_0()
                            .flex()
                            .items_center()
                            .gap(px(8.0))
                            .child(
                                div()
                                    .flex_none()
                                    .text_size(sp(13.5))
                                    .font_weight(FontWeight::SEMIBOLD)
                                    .text_color(theme.text)
                                    .child(crate::i18n::label("deerflow.team.workflow")),
                            )
                            .child(
                                div()
                                    .min_w_0()
                                    .truncate()
                                    .text_size(sp(12.0))
                                    .text_color(theme.text_secondary)
                                    .child(author),
                            ),
                    )
                    .child(
                        div()
                            .id("team-process-drawer-close")
                            .size(px(24.0))
                            .flex_none()
                            .rounded(px(6.0))
                            .border_1()
                            .border_color(gpui::transparent_black())
                            .flex()
                            .items_center()
                            .justify_center()
                            .cursor_default()
                            .hover(|el| el.bg(theme.overlay))
                            .active(|el| el.bg(theme.overlay_strong))
                            .tab_index(0)
                            .focus_visible(|el| el.border_color(theme.accent))
                            .tooltip(Tooltip::text(crate::i18n::label("deerflow.team.close")))
                            .child(icon("icons/x.svg", 13.0, theme.text_secondary))
                            .on_activation(cx, |this, _, cx| {
                                this.team_close_detail_drawer(cx);
                            }),
                    ),
            )
            .child(
                div()
                    .px(px(14.0))
                    .py(px(8.0))
                    .border_b_1()
                    .border_color(theme.border)
                    .flex()
                    .items_center()
                    .justify_between()
                    .gap(px(8.0))
                    .child(
                        div()
                            .flex_1()
                            .min_w_0()
                            .flex()
                            .items_center()
                            .flex_wrap()
                            .gap(px(6.0))
                            .child(
                                div()
                                    .px(px(7.0))
                                    .py(px(2.0))
                                    .rounded(px(5.0))
                                    .bg(theme.overlay)
                                    .text_size(sp(11.5))
                                    .font_weight(FontWeight::MEDIUM)
                                    .text_color(if writable {
                                        theme.warning
                                    } else {
                                        theme.success
                                    })
                                    .child(access_label),
                            )
                            .child(
                                div()
                                    .text_size(sp(11.5))
                                    .text_color(theme.text_tertiary)
                                    .child(tr!("deerflow.team.steps", step_count = step_count)),
                            )
                            .when(!target.is_empty(), |row| {
                                row.child(
                                    div()
                                        .min_w_0()
                                        .truncate()
                                        .text_size(sp(11.5))
                                        .text_color(theme.text_secondary)
                                        .child(target.to_owned()),
                                )
                            }),
                    )
                    .when(task.unfinished > 0, |row| {
                        row.child(df_button(
                            "team-task-cancel",
                            crate::i18n::label("deerflow.team.cancel_task"),
                            busy,
                            false,
                            *theme,
                            cx,
                            move |this, _, cx| {
                                this.team_cancel_task(root_id_cancel.clone(), cx);
                            },
                        ))
                    }),
            )
            .child(
                div()
                    .relative()
                    .flex_1()
                    .min_h_0()
                    .w_full()
                    .child(md::render::frame_reset(tw.drawer_selection.clone()))
                    .child(
                        div()
                            .id("team-process-drawer-scroll")
                            .size_full()
                            .overflow_y_scroll()
                            .track_scroll(&tw.drawer_scroll)
                            .px(px(14.0))
                            .py(px(12.0))
                            .child(self.render_steps_tree(task, theme, &drawer_ctx, cx)),
                    )
                    .child(scrollbar::vertical(&tw.drawer_scroll, &tw.drawer_scrollbar))
                    .child(team_selection_input(tw.drawer_selection.clone())),
            )
            .into_any_element()
    }

    fn render_approval_banners(
        &self,
        task: &super::client::TaskInfo,
        theme: &Theme,
        busy: bool,
        cx: &mut Context<Self>,
    ) -> Vec<AnyElement> {
        let mut cards = Vec::new();
        for (idx, waiting_job) in task.waiting.iter().enumerate() {
            let prompt = waiting_job.parsed_permission();
            let title = prompt
                .as_ref()
                .map(|p| p.title.as_str())
                .filter(|s| !s.is_empty())
                .unwrap_or(crate::i18n::label("deerflow.team.risk"));
            let desc = prompt
                .as_ref()
                .map(|p| p.description.as_str())
                .filter(|s| !s.is_empty())
                .unwrap_or(&waiting_job.text);
            let subject = prompt
                .as_ref()
                .filter(|p| !p.subject.is_null())
                .map(|p| {
                    p.subject
                        .as_str()
                        .map(str::to_owned)
                        .unwrap_or_else(|| p.subject.to_string())
                })
                .filter(|s| !s.is_empty());
            let member = self.team_workbench.member_name(&waiting_job.member_id);
            let job_id_reject = waiting_job.id.clone();
            let version = waiting_job.approval_version;

            let mut buttons = div().flex().flex_wrap().items_center().gap(px(6.0));
            if let Some(perm) = prompt.as_ref()
                && !perm.options.is_empty()
            {
                for (opt_idx, option) in perm.options.iter().enumerate() {
                    let jid = waiting_job.id.clone();
                    let oid = option.option_id.clone();
                    let is_primary = option.kind.contains("allow");
                    buttons = buttons.child(df_button(
                        SharedString::from(format!("team-approve-{idx}-{opt_idx}-{}", task.root)),
                        option.name.clone(),
                        busy,
                        is_primary,
                        *theme,
                        cx,
                        move |this, _, cx| {
                            this.team_approve_job(
                                jid.clone(),
                                version,
                                Some(oid.clone()),
                                false,
                                cx,
                            );
                        },
                    ));
                }
            } else {
                let jid = waiting_job.id.clone();
                buttons = buttons.child(df_button(
                    SharedString::from(format!("team-approve-default-{idx}-{}", task.root)),
                    crate::i18n::label("deerflow.team.allow_once"),
                    busy,
                    true,
                    *theme,
                    cx,
                    move |this, _, cx| {
                        this.team_approve_job(
                            jid.clone(),
                            version,
                            Some("allow-once".to_owned()),
                            false,
                            cx,
                        );
                    },
                ));
            }
            buttons = buttons.child(df_button(
                SharedString::from(format!("team-reject-{idx}-{}", task.root)),
                crate::i18n::label("common.deny"),
                busy,
                false,
                *theme,
                cx,
                move |this, _, cx| {
                    this.team_approve_job(job_id_reject.clone(), version, None, true, cx);
                },
            ));

            cards.push(
                div()
                    .mt(px(4.0))
                    .p(px(12.0))
                    .rounded(px(10.0))
                    .bg(theme.raised)
                    .border_1()
                    .border_color(theme.warning)
                    .flex()
                    .flex_col()
                    .gap(px(8.0))
                    .child(
                        div()
                            .flex()
                            .items_center()
                            .justify_between()
                            .gap(px(8.0))
                            .child(
                                div()
                                    .text_size(sp(13.0))
                                    .font_weight(FontWeight::SEMIBOLD)
                                    .text_color(theme.warning)
                                    .child(tr!(
                                        "deerflow.team.approval",
                                        member = member,
                                        title = title
                                    )),
                            )
                            .child(
                                div()
                                    .text_size(sp(11.5))
                                    .text_color(theme.text_tertiary)
                                    .child(format!("v{version}")),
                            ),
                    )
                    .when_some(subject, |card, subj| {
                        card.child(
                            div()
                                .text_size(sp(12.0))
                                .text_color(theme.code_text)
                                .child(subj.to_owned()),
                        )
                    })
                    .child(
                        div()
                            .text_size(sp(12.5))
                            .text_color(theme.text_secondary)
                            .child(desc.to_owned()),
                    )
                    .child(buttons)
                    .into_any_element(),
            );
        }
        cards
    }

    fn render_steps_tree(
        &self,
        task: &super::client::TaskInfo,
        theme: &Theme,
        ctx: &MarkdownCtx<'_>,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let tw = &self.team_workbench;
        if task.steps.is_empty() {
            return div()
                .text_size(sp(12.5))
                .text_color(theme.text_tertiary)
                .child(crate::i18n::label("deerflow.team.no_steps"))
                .into_any_element();
        }

        let id_set: HashSet<&str> = task.steps.iter().map(|s| s.id.as_str()).collect();
        let mut children_map: HashMap<&str, Vec<&super::client::TaskStep>> = HashMap::new();
        let mut roots = Vec::new();
        for step in &task.steps {
            if step.parent_id.is_empty() || !id_set.contains(step.parent_id.as_str()) {
                roots.push(step);
            } else {
                children_map
                    .entry(step.parent_id.as_str())
                    .or_default()
                    .push(step);
            }
        }

        let mut ordered: Vec<(usize, &super::client::TaskStep)> = Vec::new();
        fn visit<'a>(
            step: &'a super::client::TaskStep,
            depth: usize,
            children_map: &HashMap<&'a str, Vec<&'a super::client::TaskStep>>,
            out: &mut Vec<(usize, &'a super::client::TaskStep)>,
        ) {
            out.push((depth, step));
            if let Some(children) = children_map.get(step.id.as_str()) {
                for child in children {
                    visit(child, depth + 1, children_map, out);
                }
            }
        }
        for root in roots {
            visit(root, 0, &children_map, &mut ordered);
        }

        let palette = MarkdownPalette::from_theme(theme);
        let output_metrics = self.scaled_markdown_metrics(MarkdownMetrics::COMPACT);
        let mut list = div().flex().flex_col().gap(px(8.0));
        for (idx, (depth, step)) in ordered.into_iter().enumerate() {
            let member = tw.member_name(&step.member_id);
            let status_color = job_status_color(theme, &step.status);
            let expanded = tw.expanded_steps.contains(&step.id);
            let loading = tw.loading_job_outputs.contains(&step.id);
            let detail = tw.job_outputs.get(&step.id);
            let step_id_toggle = step.id.clone();
            let tool_calls: &[super::client::ToolCallInfo] =
                if !super::is_terminal_job_status(&step.status)
                    && let Some(live) = tw.live_tool_calls.get(&step.id)
                    && !live.is_empty()
                {
                    live.as_slice()
                } else {
                    step.tool_calls.as_slice()
                };
            let tool_summary = tool_calls_summary_badge(tool_calls, theme);

            let mut card = div()
                .ml(px((depth.min(4) * 14) as f32))
                .p(px(10.0))
                .rounded(px(9.0))
                .bg(theme.raised)
                .border_1()
                .border_color(theme.border)
                .when(depth > 0, |el| {
                    el.border_l_2().border_color(theme.border_strong)
                })
                .flex()
                .flex_col()
                .gap(px(6.0))
                .child(
                    div()
                        .flex()
                        .items_center()
                        .gap(px(7.0))
                        .child(div().size(px(7.0)).flex_none().rounded_full().bg(status_color))
                        .child(
                            div()
                                .min_w_0()
                                .truncate()
                                .text_size(sp(13.0))
                                .font_weight(FontWeight::MEDIUM)
                                .text_color(theme.text)
                                .child(format!("@{member}")),
                        )
                        .child(div().flex_1())
                        .child(
                            div()
                                .flex_none()
                                .text_size(sp(11.5))
                                .text_color(status_color)
                                .child(job_status_label(&step.status)),
                        ),
                )
                .child(
                    div()
                        .flex()
                        .items_center()
                        .justify_between()
                        .gap(px(6.0))
                        .child(
                            div()
                                .flex_1()
                                .min_w_0()
                                .flex()
                                .items_center()
                                .flex_wrap()
                                .gap(px(6.0))
                                .child(
                                    div()
                                        .px(px(6.0))
                                        .py(px(1.0))
                                        .rounded(px(4.0))
                                        .bg(theme.overlay)
                                        .text_size(sp(11.0))
                                        .text_color(theme.text_secondary)
                                        .child(format!("{} · {}", step.kind, step.profile)),
                                )
                                .when_some(tool_summary, |row, (label, color)| {
                                    row.child(
                                        div()
                                            .text_size(sp(11.0))
                                            .text_color(color)
                                            .child(label),
                                    )
                                })
                                .when(tool_calls.is_empty() && step.tools_used, |row| {
                                    row.child(
                                        div()
                                            .text_size(sp(11.0))
                                            .text_color(theme.accent)
                                            .child(crate::i18n::label("deerflow.team.tools_used")),
                                    )
                                }),
                        )
                        .child(df_button(
                            SharedString::from(format!("team-step-output-btn-{idx}")),
                            if expanded {
                                crate::i18n::label("deerflow.team.hide_output")
                            } else {
                                crate::i18n::label("deerflow.team.show_output")
                            },
                            false,
                            expanded,
                            *theme,
                            cx,
                            move |this, _, cx| {
                                this.team_toggle_step_output(step_id_toggle.clone(), cx);
                            },
                        )),
                );

            if !step.reason.trim().is_empty() {
                let reason_text = tr!("deerflow.team.reason", reason = step.reason.trim());
                let reason_copy = reason_text.clone();
                let reason_selection = tw.drawer_selection.clone();
                let reason_menu = self.team_menu_handle(format!("team-step-reason-menu-{}", step.id), cx);
                card = card.child(context_menu(
                    div()
                        .id(SharedString::from(format!("team-step-reason-{}", step.id)))
                        .text_size(sp(12.0))
                        .line_height(sp(18.0))
                        .child(md::render::plain_text(
                            reason_text,
                            md::render::SANS_FAMILY,
                            FontWeight::NORMAL,
                            theme.text_secondary,
                            ctx,
                        )),
                    SharedString::from(format!("team-step-reason-ctx-{}", step.id)),
                    &reason_menu,
                    move |_| team_copy_menu_items(&reason_copy, &reason_selection, None),
                ));
            }

            if !tool_calls.is_empty() {
                card = card.child(render_step_tool_calls(&step.id, tool_calls, theme));
            }

            if expanded {
                let output_ctx = self.team_markdown_ctx(
                    format!("drawer-step-output-{}", step.id),
                    &palette,
                    output_metrics,
                    tw.drawer_selection.clone(),
                );
                let (output_copy, output_content) = if loading {
                    let msg = crate::i18n::label("deerflow.team.loading_output").to_owned();
                    let el = md::render::plain_text(
                        msg.clone(),
                        md::render::SANS_FAMILY,
                        FontWeight::NORMAL,
                        theme.text_tertiary,
                        &output_ctx,
                    );
                    (msg, el)
                } else if let Some(d) = detail {
                    if !d.error.trim().is_empty() {
                        let body = if d.output.trim().is_empty() {
                            tr!("deerflow.team.error", error = d.error)
                        } else {
                            tr!(
                                "deerflow.team.error_output",
                                error = d.error,
                                output = d.output
                            )
                        };
                        let el = self.render_team_markdown(
                            &format!("team-step-output-{}", step.id),
                            &body,
                            false,
                            theme,
                            &output_ctx,
                        );
                        (body, el)
                    } else if d.output.trim().is_empty() {
                        let msg = crate::i18n::label("deerflow.team.no_output").to_owned();
                        let el = md::render::plain_text(
                            msg.clone(),
                            md::render::SANS_FAMILY,
                            FontWeight::NORMAL,
                            theme.text_tertiary,
                            &output_ctx,
                        );
                        (msg, el)
                    } else {
                        let el = self.render_team_markdown(
                            &format!("team-step-output-{}", step.id),
                            &d.output,
                            false,
                            theme,
                            &output_ctx,
                        );
                        (d.output.clone(), el)
                    }
                } else {
                    let msg = crate::i18n::label("deerflow.team.reload_hint").to_owned();
                    let el = md::render::plain_text(
                        msg.clone(),
                        md::render::SANS_FAMILY,
                        FontWeight::NORMAL,
                        theme.text_tertiary,
                        &output_ctx,
                    );
                    (msg, el)
                };
                let output_selection = tw.drawer_selection.clone();
                let output_menu =
                    self.team_menu_handle(format!("team-step-output-menu-{}", step.id), cx);
                card = card.child(context_menu(
                    div()
                        .id(SharedString::from(format!("team-step-output-{}", step.id)))
                        .w_full()
                        .min_w_0()
                        .p(px(10.0))
                        .rounded(px(7.0))
                        .bg(theme.inset)
                        .border_1()
                        .border_color(theme.border)
                        .child(output_content),
                    SharedString::from(format!("team-step-output-ctx-{}", step.id)),
                    &output_menu,
                    move |_| team_copy_menu_items(&output_copy, &output_selection, None),
                ));
            }
            list = list.child(card);
        }
        list.into_any_element()
    }

    fn render_team_composer(
        &self,
        width: f32,
        theme: &Theme,
        busy: bool,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let tw = &self.team_workbench;
        let input = tw.composer_input.read(cx);
        let body = input.content();
        let parsed = tw.participants(cx);
        let action_state = tw.composer_action_state();
        let needs_members = self.team_needs_members();
        let needs_nodes = tw.selected_team_id.is_some() && tw.profiles.is_empty();
        let reselect = !needs_members && !needs_nodes && !tw.running() && tw.needs_reselection();
        let can_send = !busy
            && tw.selected_team_id.is_some()
            && !needs_nodes
            && !needs_members
            && !body.trim().is_empty()
            && parsed.is_ok();
        let can_stop = tw.can_trigger_stop();
        let escape_stop_armed = tw
            .escape_stop_target()
            .is_some_and(|target| tw.escape_stop.is_armed_for(&target, Instant::now()));
        let team_name = tw
            .selected_team()
            .map_or(crate::i18n::label("settings.team"), |team| {
                team.name.as_str()
            });
        let picking = !tw.work.picker.is_empty();
        let hint = match &parsed {
            _ if needs_nodes => crate::i18n::label("deerflow.team.configure_node").to_owned(),
            _ if needs_members => crate::i18n::label("deerflow.team.members_required").to_owned(),
            Ok(ids) if !ids.is_empty() => ids
                .iter()
                .map(|id| tw.member_name(id))
                .collect::<Vec<_>>()
                .join(crate::i18n::label("deerflow.list_separator")),
            Err(_) if picking => crate::i18n::label("deerflow.team.select_members").to_owned(),
            Err(_) if reselect && body.trim().is_empty() => {
                crate::i18n::label("deerflow.team.members_left").to_owned()
            }
            Err(message) if !body.trim().is_empty() => message.clone(),
            _ => crate::i18n::label("deerflow.team.auto_select").to_owned(),
        };
        let tools = composer_controls([
            div()
                .min_w_0()
                .max_w_full()
                .h(px(26.))
                .flex()
                .items_center()
                .px(px(4.))
                .gap(px(6.))
                .text_color(theme.text)
                .child(icon("icons/users.svg", 14., theme.text_secondary))
                .child(div().min_w_0().truncate().child(team_name.to_owned()))
                .into_any_element(),
            div()
                .id("team-target-summary")
                .min_w_0()
                .max_w_full()
                .h(px(26.))
                .flex()
                .items_center()
                .px(px(5.))
                .text_color(if parsed.is_err() && !picking && !body.trim().is_empty() {
                    theme.warning
                } else {
                    theme.text_secondary
                })
                .tooltip(Tooltip::text(hint.clone()))
                .child(div().min_w_0().truncate().child(hint))
                .into_any_element(),
        ])
        .when(reselect && parsed.is_err(), |row| {
            row.child(df_button(
                "team-reselect-members",
                crate::i18n::label("deerflow.team.reselect"),
                busy,
                false,
                *theme,
                cx,
                |this, window, cx| this.team_choose_participants(window, cx),
            ))
        })
        .when(
            (needs_members || needs_nodes) && !tw.work.timeline.is_empty(),
            |row| {
                row.child(df_button(
                    "team-history-add-member",
                    if needs_nodes {
                        crate::i18n::label("deerflow.team.configure")
                    } else {
                        crate::i18n::label("deerflow.team.add_member")
                    },
                    busy,
                    false,
                    *theme,
                    cx,
                    |this, window, cx| this.team_open_add_member_modal(None, window, cx),
                ))
            },
        );
        let action = match action_state {
            TeamComposerAction::Preparing => {
                composer_spinner_button("team-composer-preparing", theme)
                    .tooltip(Tooltip::text(crate::i18n::label("deerflow.team.sending")))
                    .into_any_element()
            }
            TeamComposerAction::Stopping => {
                composer_spinner_button("team-composer-stopping", theme)
                    .tooltip(Tooltip::text(crate::i18n::label("deerflow.team.stopping")))
                    .into_any_element()
            }
            TeamComposerAction::Stop => {
                composer_stop_button("team-composer-stop", theme, escape_stop_armed)
                    .tooltip(Tooltip::text(if escape_stop_armed {
                        crate::i18n::label("deerflow.team.esc")
                    } else {
                        crate::i18n::label("deerflow.team.stop")
                    }))
                    .when(can_stop, |button| {
                        button
                            .tab_index(0)
                            .focus_visible(|el| el.border_1().border_color(theme.accent))
                            .on_click(cx.listener(|this, _, _, cx| this.team_stop_active_turn(cx)))
                            .on_key_down(cx.listener(|this, e: &KeyDownEvent, _, cx| {
                                if matches!(e.keystroke.key.as_str(), "enter" | "space") {
                                    this.team_stop_active_turn(cx);
                                    cx.stop_propagation();
                                }
                            }))
                    })
                    .into_any_element()
            }
            TeamComposerAction::Send => composer_send_button("team-composer-send", theme, can_send)
                .tooltip(Tooltip::text(crate::i18n::label("common.send")))
                .when(can_send, |button| {
                    button
                        .tab_index(0)
                        .focus_visible(|el| el.border_1().border_color(theme.accent))
                        .on_click(cx.listener(|this, _, _, cx| this.team_submit_composer(cx)))
                        .on_key_down(cx.listener(|this, e: &KeyDownEvent, _, cx| {
                            if matches!(e.keystroke.key.as_str(), "enter" | "space") {
                                this.team_submit_composer(cx);
                                cx.stop_propagation();
                            }
                        }))
                })
                .into_any_element(),
        };
        let mut panel = composer_card(theme).relative();
        if picking {
            let mut menu = div()
                .id("team-mention-list")
                .absolute()
                .left(px(0.))
                .bottom(gpui::relative(1.0))
                .mb(px(6.))
                .w_full()
                .max_w(px(360.))
                .occlude()
                .shadow_lg()
                .border_1()
                .border_color(theme.border_strong)
                .flex()
                .flex_col()
                .bg(theme.raised)
                .text_size(sp(12.5))
                .text_color(theme.text_secondary)
                .rounded(px(11.))
                .p(px(5.))
                .gap(px(2.))
                .on_mouse_down_out(cx.listener(|this, _, _, cx| {
                    this.team_workbench.work.picker.clear();
                    cx.notify();
                }));
            let start = (tw.work.cursor / 5) * 5;
            for (i, name) in tw.work.picker.iter().enumerate().skip(start).take(5) {
                let candidate = name.clone();
                let detail = tw
                    .active_members()
                    .into_iter()
                    .find(|m| &m.name == name)
                    .map(|m| m.description.clone())
                    .unwrap_or_default();
                menu = menu.child(
                    div()
                        .id(SharedString::from(format!("team-candidate-{i}")))
                        .flex()
                        .items_center()
                        .gap(px(12.))
                        .px(px(10.))
                        .py(px(6.))
                        .rounded(px(6.))
                        .when(i == tw.work.cursor, |el| {
                            el.bg(theme.sidebar_item_background)
                        })
                        .hover(|el| el.bg(theme.overlay_strong))
                        .child(div().text_color(theme.text).child(format!("@{name}")))
                        .child(div().flex_1().truncate().child(detail))
                        .on_mouse_down(MouseButton::Left, |_, window, cx| {
                            window.prevent_default();
                            cx.stop_propagation();
                        })
                        .on_click(cx.listener(move |this, _, window, cx| {
                            this.insert_team_member(&candidate, window, cx)
                        })),
                );
            }
            panel = panel.child(menu);
        }
        let field = div()
            .pt(px(2.))
            .min_w_0()
            .capture_action(cx.listener(|this, _: &crate::input::Clear, window, cx| {
                this.team_picker_key("escape", window, cx)
            }))
            .capture_action(cx.listener(|this, _: &crate::input::Enter, window, cx| {
                this.team_picker_key("enter", window, cx)
            }))
            .capture_action(cx.listener(|this, _: &crate::input::Up, window, cx| {
                this.team_picker_key("up", window, cx)
            }))
            .capture_action(cx.listener(|this, _: &crate::input::Down, window, cx| {
                this.team_picker_key("down", window, cx)
            }))
            .capture_key_down(cx.listener(|this, event: &KeyDownEvent, window, cx| {
                if !event.keystroke.modifiers.shift {
                    this.team_picker_key(&event.keystroke.key, window, cx);
                }
            }))
            .child(tw.composer_input.clone());
        composer_stack(
            width,
            None,
            None,
            panel.child(field).child(composer_toolbar(tools, action)),
        )
        .mb(px(16.))
        .into_any_element()
    }

    pub(super) fn team_stop_active_turn(&mut self, cx: &mut Context<Self>) {
        if !self.team_workbench.can_trigger_stop() {
            return;
        }
        self.team_workbench.escape_stop.clear();
        let action = self.team_workbench.work.timeline.last().and_then(|turn| {
            if turn.id.is_empty() {
                self.team_workbench
                    .selected_task_root
                    .clone()
                    .map(Err)
            } else if turn.status != "cancelling" {
                Some(Ok(turn.id.clone()))
            } else {
                None
            }
        });
        match action {
            Some(Err(root)) => self.team_cancel_task(root, cx),
            Some(Ok(turn_id)) => self.control_team_turn("stop", turn_id, 0, 0, cx),
            None => {}
        }
    }

    fn render_thread_dialog(
        &self,
        cx: &mut Context<Self>,
    ) -> Option<AnyElement> {
        let tw = &self.team_workbench;
        let (thread, delete) = tw.work.dialog.as_ref()?;
        let theme = Theme::current(cx);
        let mut card = div()
            .w(px(430.))
            .p(px(18.))
            .rounded(px(12.))
            .bg(theme.surface)
            .border_1()
            .border_color(theme.border_strong)
            .flex()
            .flex_col()
            .gap(px(14.))
            .text_color(theme.text)
            .text_size(sp(14.))
            .child(if *delete {
                crate::i18n::label("deerflow.team.delete_task")
            } else {
                crate::i18n::label("deerflow.team.rename_task")
            });
        if *delete {
            card = card.child(
                div()
                    .text_color(theme.text_secondary)
                    .text_size(sp(13.))
                    .child(tr!("deerflow.team.delete_task_hint", name = thread.title)),
            );
        } else {
            card = card.child(render_input_frame(tw.work.title.clone(), &theme));
        }
        card = card.child(
            div()
                .flex()
                .justify_end()
                .gap(px(8.))
                .child(
                    df_button(
                        "team-dialog-cancel",
                        crate::i18n::label("common.cancel"),
                        tw.busy(),
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.dismiss_team_modal(cx),
                    )
                    .track_focus(&tw.modal_focus.cancel),
                )
                .child(
                    df_button(
                        "team-dialog-confirm",
                        if *delete {
                            crate::i18n::label("common.confirm_delete")
                        } else {
                            crate::i18n::label("common.save_action")
                        },
                        tw.busy(),
                        true,
                        theme,
                        cx,
                        |this, _, cx| this.confirm_thread_dialog(cx),
                    )
                    .track_focus(&tw.modal_focus.accept),
                ),
        );
        Some(
            tw.modal_focus
                .surface(
                    "team-thread-dialog",
                    (!*delete).then(|| tw.work.title.read(cx).focus()),
                    Self::dismiss_team_modal,
                    cx,
                )
                .bg(team_scrim(&theme))
                .child(card)
                .into_any_element(),
        )
    }

    /// Team switcher in the header. Uses the shared dropdown menu so it is
    /// keyboard operable, anchored to its trigger and dismissed like every
    /// other Waku menu.
    fn render_team_selector(
        &self,
        team_title: String,
        theme: &Theme,
        busy: bool,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let tw = &self.team_workbench;
        let handle = self.team_menu_handle("team-selector", cx).with_tab_trigger();
        let weak = cx.entity().downgrade();
        let teams: Vec<(String, String)> = tw
            .teams
            .iter()
            .map(|team| (team.id.clone(), team.name.clone()))
            .collect();
        let selected_id = tw.selected_team_id.clone();
        let trigger = div()
            .id("team-selector-button")
            .px(px(10.0))
            .h(px(30.0))
            .flex_none()
            .rounded(px(7.0))
            .border_1()
            .border_color(theme.border_strong)
            .bg(if handle.is_open() { theme.overlay } else { theme.raised })
            .flex()
            .items_center()
            .gap(px(6.0))
            .cursor_default()
            .hover(|el| el.bg(theme.overlay))
            .focus_visible(|el| el.border_color(theme.accent))
            .child(
                div()
                    .text_size(sp(13.0))
                    .font_weight(FontWeight::MEDIUM)
                    .text_color(theme.text)
                    .child(team_title),
            )
            .child(icon("icons/chevron-down.svg", 12.0, theme.text_secondary));
        dropdown_menu(
            trigger,
            "team-selector-menu",
            &handle,
            MenuAlign::BelowLeft,
            move |_| {
                let mut items = Vec::with_capacity(teams.len() + 4);
                if teams.is_empty() {
                    items.push(
                        MenuItem::new(crate::i18n::label("deerflow.team.no_teams"), |_, _| {})
                            .disabled(true),
                    );
                }
                for (id, name) in &teams {
                    let weak = weak.clone();
                    let team_id = id.clone();
                    items.push(
                        MenuItem::new(name.clone(), move |_, cx| {
                            let _ = weak.update(cx, |this, cx| {
                                this.team_select_team(team_id.clone(), cx)
                            });
                        })
                        .selected(selected_id.as_deref() == Some(id.as_str())),
                    );
                }
                items.push(MenuItem::Separator);
                let create = weak.clone();
                items.push(
                    MenuItem::new(
                        crate::i18n::label("deerflow.team.create"),
                        move |window, cx| {
                            let _ = create
                                .update(cx, |this, cx| this.team_open_create_modal(window, cx));
                        },
                    )
                    .disabled(busy),
                );
                if selected_id.is_some() {
                    let edit = weak.clone();
                    items.push(
                        MenuItem::new(
                            crate::i18n::label("deerflow.team.edit_goal"),
                            move |window, cx| {
                                let _ = edit
                                    .update(cx, |this, cx| this.team_open_edit_modal(window, cx));
                            },
                        )
                        .disabled(busy),
                    );
                    let delete = weak.clone();
                    items.push(
                        MenuItem::new(
                            crate::i18n::label("deerflow.team.delete_current"),
                            move |window, cx| {
                                let _ = delete.update(cx, |this, cx| {
                                    this.team_request_delete_team(window, cx)
                                });
                            },
                        )
                        .disabled(busy),
                    );
                }
                items
            },
        )
    }

    /// Thread actions are also available from the sidebar outside the team page.
    pub(in super::super) fn render_team_modals(
        &self,
        cx: &mut Context<Self>,
    ) -> Option<AnyElement> {
        if self.team_workbench.work.dialog.is_some() {
            return self.render_thread_dialog(cx);
        }
        if !self.team_page_open {
            return None;
        }
        let theme = Theme::current(cx);
        let tw = &self.team_workbench;
        if tw.confirm.is_some() {
            return self.render_team_confirm_dialog(&theme, cx);
        }
        if let Some(editor) = &tw.team_editor {
            return Some(self.render_team_editor(editor, &theme, cx));
        }
        if tw.add_member_team_id.is_some() {
            return Some(self.render_add_member_modal(&theme, cx));
        }
        None
    }

    fn render_team_confirm_dialog(
        &self,
        theme: &Theme,
        cx: &mut Context<Self>,
    ) -> Option<AnyElement> {
        let tw = &self.team_workbench;
        let confirm = tw.confirm.as_ref()?;
        let (title, detail, action) = match confirm {
            TeamConfirm::DeleteTeam { name, .. } => (
                crate::i18n::label("deerflow.team.delete_team"),
                tr!("deerflow.team.delete_hint", name = name),
                crate::i18n::label("common.confirm_delete"),
            ),
            TeamConfirm::RemoveMember { name, .. } => (
                crate::i18n::label("deerflow.team.remove_prompt"),
                if tw.active_members().len() <= 1 {
                    tr!("deerflow.team.remove_last", name = name)
                } else {
                    tr!("deerflow.team.remove_hint", name = name)
                },
                crate::i18n::label("deerflow.team.confirm_remove"),
            ),
        };
        let card = div()
            .w(px(430.))
            .p(px(18.))
            .rounded(px(12.))
            .bg(theme.surface)
            .border_1()
            .border_color(theme.border_strong)
            .flex()
            .flex_col()
            .gap(px(14.))
            .text_color(theme.text)
            .text_size(sp(14.))
            .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
            .child(title)
            .child(
                div()
                    .text_color(theme.text_secondary)
                    .text_size(sp(13.))
                    .child(detail),
            )
            .child(
                div()
                    .flex()
                    .justify_end()
                    .gap(px(8.))
                    .child(
                        df_button(
                            "team-confirm-cancel",
                            crate::i18n::label("common.cancel"),
                            false,
                            false,
                            *theme,
                            cx,
                            |this, _, cx| this.dismiss_team_modal(cx),
                        )
                        .track_focus(&tw.modal_focus.cancel),
                    )
                    .child(
                        df_button(
                            "team-confirm-accept",
                            action,
                            tw.busy(),
                            true,
                            *theme,
                            cx,
                            |this, _, cx| this.team_confirm_pending_action(cx),
                        )
                        .track_focus(&tw.modal_focus.accept),
                    ),
            );
        Some(
            tw.modal_focus
                .surface(
                    "team-confirm-dialog",
                    None,
                    Self::dismiss_team_modal,
                    cx,
                )
                .bg(team_scrim(theme))
                .on_click(cx.listener(|this, _, _, cx| this.dismiss_team_modal(cx)))
                .child(card)
                .into_any_element(),
        )
    }

    pub(in super::super) fn render_team_settings(&self, cx: &mut Context<Self>) -> AnyElement {
        let theme = Theme::current(cx);
        let tw = &self.team_workbench;
        let busy = tw.busy();

        // Do not expose a previous visit's inputs while loading or a blank
        // form on error. Both save commands also check readiness on dispatch.
        if tw.config_editor != ConfigEditor::Ready {
            let status = div()
                .mt(px(12.0))
                .text_size(sp(13.0))
                .text_color(theme.text_secondary);
            return match &tw.config_editor {
                ConfigEditor::Failed(err) => status
                    .flex()
                    .flex_col()
                    .items_start()
                    .gap(px(12.0))
                    .child(
                        div()
                            .text_color(theme.danger)
                            .child(tr!("deerflow.team.config_error", err = err)),
                    )
                    .child(df_button(
                        "team-cfg-retry",
                        crate::i18n::label("deerflow.team.reload"),
                        false,
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.team_load_config_editor(cx),
                    )),
                ConfigEditor::Saving => status.child(crate::i18n::label("deerflow.team.saving")),
                _ => status.child(crate::i18n::label("deerflow.team.loading_config")),
            }
            .into_any_element();
        }

        let (dot_color, serve_label) = match &tw.serve_state {
            ServeState::RunningManaged { .. } => {
                let listen = if tw.config_doc.mcp_listen.trim().is_empty() {
                    crate::i18n::label("deerflow.team.running").to_owned()
                } else {
                    tr!(
                        "deerflow.team.running_at",
                        address = tw.config_doc.mcp_listen.trim()
                    )
                };
                (theme.success, listen)
            }
            ServeState::RunningExternal => (
                theme.success,
                crate::i18n::label("deerflow.team.external_running").to_owned(),
            ),
            ServeState::Starting => (
                theme.warning,
                crate::i18n::label("deerflow.team.starting").to_owned(),
            ),
            ServeState::Failed(_) => (
                theme.danger,
                crate::i18n::label("deerflow.team.retry_coordinator").to_owned(),
            ),
            ServeState::Stopped => (
                theme.text_tertiary,
                crate::i18n::label("deerflow.team.start_coordinator").to_owned(),
            ),
        };

        let mut profile_tabs = div().flex().flex_wrap().gap(px(6.0));
        for (idx, name) in tw.config_doc.profiles.keys().enumerate() {
            let selected = tw.selected_profile_name.as_deref() == Some(name.as_str());
            let is_remote = tw
                .config_doc
                .profiles
                .get(name)
                .is_some_and(|p| p.is_remote());
            let name_owned = name.clone();
            profile_tabs = profile_tabs.child(df_button(
                SharedString::from(format!("team-cfg-profile-tab-{idx}")),
                if is_remote {
                    tr!("deerflow.team.named_remote", name = name)
                } else {
                    tr!("deerflow.team.named_local", name = name)
                },
                false,
                selected,
                theme,
                cx,
                move |this, _, cx| {
                    this.load_profile_into_editor(&name_owned, cx);
                },
            ));
        }

        let remote_url_preview = tw.prof_remote_url.read(cx).content().to_owned();
        let token_env_preview = tw.prof_token_env.read(cx).content().to_owned();
        let mcp_url_preview = {
            let override_url = tw.prof_mcp_url.read(cx).content().trim().to_owned();
            if override_url.is_empty() {
                tw.cfg_mcp_url.read(cx).content().to_owned()
            } else {
                override_url
            }
        };
        let cmd_preview = gateway_command_preview(
            &remote_url_preview,
            &token_env_preview,
            &mcp_url_preview,
            tw.command_shell,
        );
        let copy_cmd = cmd_preview.clone();

        div()
            .id("team-settings-page")
            .mt(px(8.0))
            .flex()
            .flex_col()
            .gap(px(14.0))
            .child(
                div()
                    .flex()
                    .flex_wrap()
                    .items_center()
                    .justify_between()
                    .gap(px(10.0))
                    .child(
                        div()
                            .min_w_0()
                            .text_size(sp(12.0))
                            .text_color(theme.text_tertiary)
                            .child(tr!(
                                "deerflow.team.config_paths",
                                path = tw.paths.config_path.display(),
                                token_path = tw.paths.tokens_path.display()
                            )),
                    )
                    .child(
                        div()
                            .id("team-settings-serve-status-pill")
                            .h(px(28.0))
                            .px(px(10.0))
                            .rounded(px(7.0))
                            .border_1()
                            .border_color(theme.border_strong)
                            .bg(theme.raised)
                            .flex()
                            .items_center()
                            .gap(px(7.0))
                            .cursor_default()
                            .hover(|el| el.bg(theme.overlay))
                            .tab_index(0)
                            .focus_visible(|el| el.border_color(theme.accent))
                            .on_activation(cx, |this, _, cx| this.team_toggle_serve(cx))
                            .child(div().size(px(7.0)).rounded_full().bg(dot_color))
                            .child(
                                div()
                                    .text_size(sp(12.0))
                                    .text_color(theme.text_secondary)
                                    .child(serve_label),
                            ),
                    ),
            )
            .when_some(self.render_team_status_banners(&theme, true, cx), |col, banner| {
                col.child(banner)
            })
            .when(tw.paths.agent_team_bin.is_none(), |col| {
                col.child(self.render_missing_binary_banner(&theme, true, cx))
            })
            .child(
                section_card(
                    &theme,
                    crate::i18n::label("deerflow.team.coordinator_settings"),
                )
                .child(labeled_field(
                    crate::i18n::label("deerflow.team.listen"),
                    tw.cfg_mcp_listen.clone(),
                    &theme,
                ))
                .child(labeled_field(
                    crate::i18n::label("deerflow.team.callback"),
                    tw.cfg_mcp_url.clone(),
                    &theme,
                ))
                .child(labeled_field(
                    crate::i18n::label("deerflow.team.max_active"),
                    tw.cfg_max_active.clone(),
                    &theme,
                )),
            )
            .child(
                section_card(&theme, crate::i18n::label("deerflow.team.profiles"))
                    .child(profile_tabs)
                    .child(
                        div()
                            .flex()
                            .flex_wrap()
                            .gap(px(6.0))
                            .child(df_button(
                                "team-cfg-new-local",
                                crate::i18n::label("deerflow.team.add_local"),
                                false,
                                false,
                                theme,
                                cx,
                                |this, _, cx| this.team_start_new_profile(false, cx),
                            ))
                            .child(df_button(
                                "team-cfg-new-remote",
                                crate::i18n::label("deerflow.team.add_remote"),
                                false,
                                false,
                                theme,
                                cx,
                                |this, _, cx| this.team_start_new_profile(true, cx),
                            ))
                            .when_some(tw.selected_profile_name.clone(), |row, sel| {
                                row.child(df_button(
                                    "team-cfg-delete-profile",
                                    crate::i18n::label("deerflow.team.remove_node"),
                                    busy,
                                    false,
                                    theme,
                                    cx,
                                    move |this, _, cx| this.team_delete_profile(&sel, cx),
                                ))
                            }),
                    ),
            )
            .child(
                section_card(&theme, crate::i18n::label("deerflow.team.node_details"))
                    .child(
                        div()
                            .flex()
                            .items_center()
                            .gap(px(6.0))
                            .child(df_button(
                                "team-cfg-mode-local",
                                crate::i18n::label("deerflow.team.daemon"),
                                false,
                                !tw.profile_mode_remote,
                                theme,
                                cx,
                                |this, _, cx| {
                                    this.team_workbench.profile_mode_remote = false;
                                    cx.notify();
                                },
                            ))
                            .child(df_button(
                                "team-cfg-mode-remote",
                                crate::i18n::label("deerflow.team.gateway"),
                                false,
                                tw.profile_mode_remote,
                                theme,
                                cx,
                                |this, _, cx| {
                                    this.team_workbench.profile_mode_remote = true;
                                    cx.notify();
                                },
                            )),
                    )
                    .child(labeled_field(
                        crate::i18n::label("deerflow.team.node_name"),
                        tw.prof_name.clone(),
                        &theme,
                    ))
                    .child(labeled_field(
                        crate::i18n::label("deerflow.team.node_description"),
                        tw.prof_desc.clone(),
                        &theme,
                    ))
                    .when(!tw.profile_mode_remote, |card| {
                        card.child(labeled_field(
                            crate::i18n::label("deerflow.team.workspace"),
                            tw.prof_workspace.clone(),
                            &theme,
                        ))
                        .child(labeled_field(
                            crate::i18n::label("deerflow.team.root"),
                            tw.prof_desktop_root.clone(),
                            &theme,
                        ))
                        .child(labeled_field(
                            crate::i18n::label("deerflow.team.bridge"),
                            tw.prof_bridge.clone(),
                            &theme,
                        ))
                    })
                    .when(tw.profile_mode_remote, |card| {
                        card.child(labeled_field(
                            crate::i18n::label("deerflow.team.remote_url"),
                            tw.prof_remote_url.clone(),
                            &theme,
                        ))
                        .child(labeled_field(
                            crate::i18n::label("deerflow.team.local_bridge"),
                            tw.prof_bridge.clone(),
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
                                .gap(px(4.0))
                                .child(
                                    div()
                                        .flex()
                                        .items_center()
                                        .justify_between()
                                        .child(
                                            div()
                                                .text_size(sp(12.0))
                                                .text_color(theme.text_secondary)
                                                .child(crate::i18n::label("deerflow.team.token")),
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
                                                let next = !this.team_workbench.token_revealed;
                                                this.team_workbench.token_revealed = next;
                                                this.team_workbench
                                                    .prof_token_value
                                                    .update(cx, |i, cx| i.set_masked(!next, cx));
                                                cx.notify();
                                            },
                                        )),
                                )
                                .child(render_input_frame(tw.prof_token_value.clone(), &theme)),
                        )
                        .child(labeled_field(
                            crate::i18n::label("deerflow.team.override"),
                            tw.prof_mcp_url.clone(),
                            &theme,
                        ))
                        .child(
                            div()
                                .p(px(10.0))
                                .rounded(px(8.0))
                                .bg(theme.inset)
                                .border_1()
                                .border_color(theme.border)
                                .flex()
                                .flex_col()
                                .gap(px(6.0))
                                .child(
                                    div()
                                        .flex()
                                        .items_center()
                                        .justify_between()
                                        .child(
                                            div()
                                                .text_size(sp(12.0))
                                                .font_weight(FontWeight::MEDIUM)
                                                .text_color(theme.text)
                                                .child(crate::i18n::label(
                                                    "deerflow.team.launch_command",
                                                )),
                                        )
                                        .child(
                                            div()
                                                .flex()
                                                .items_center()
                                                .gap(px(4.0))
                                                .child(df_button(
                                                    "team-cfg-shell-ps",
                                                    "PowerShell",
                                                    false,
                                                    tw.command_shell == CommandShell::PowerShell,
                                                    theme,
                                                    cx,
                                                    |this, _, cx| {
                                                        this.team_workbench.command_shell =
                                                            CommandShell::PowerShell;
                                                        cx.notify();
                                                    },
                                                ))
                                                .child(df_button(
                                                    "team-cfg-shell-bash",
                                                    "Bash",
                                                    false,
                                                    tw.command_shell == CommandShell::Bash,
                                                    theme,
                                                    cx,
                                                    |this, _, cx| {
                                                        this.team_workbench.command_shell =
                                                            CommandShell::Bash;
                                                        cx.notify();
                                                    },
                                                ))
                                                .child(df_button(
                                                    "team-cfg-copy-cmd",
                                                    crate::i18n::label("common.copy"),
                                                    false,
                                                    false,
                                                    theme,
                                                    cx,
                                                    move |this, _, cx| {
                                                        cx.write_to_clipboard(
                                                            ClipboardItem::new_string(
                                                                copy_cmd.clone(),
                                                            ),
                                                        );
                                                        this.show_toast(
                                                            crate::i18n::label(
                                                                "deerflow.team.copied",
                                                            )
                                                            .to_owned(),
                                                        );
                                                    },
                                                )),
                                        ),
                                )
                                .child(
                                    div()
                                        .text_size(sp(11.5))
                                        .line_height(sp(17.0))
                                        .text_color(theme.code_text)
                                        .child(cmd_preview),
                                ),
                        )
                    })
                    .child(
                        div()
                            .flex()
                            .items_center()
                            .gap(px(6.0))
                            .child(
                                div()
                                    .text_size(sp(12.0))
                                    .text_color(theme.text_secondary)
                                    .child(crate::i18n::label("deerflow.team.default_permissions")),
                            )
                            .flex_wrap()
                            .children(["ask", "allow_always", "deny"].into_iter().map(|perm| {
                                let selected = tw.prof_permission == perm;
                                df_button(
                                    SharedString::from(format!("team-cfg-perm-{perm}")),
                                    match perm {
                                        "ask" => crate::i18n::label("deerflow.team.ask"),
                                        "allow_always" => {
                                            crate::i18n::label("deerflow.team.always")
                                        }
                                        _ => crate::i18n::label("deerflow.team.deny"),
                                    },
                                    false,
                                    selected,
                                    theme,
                                    cx,
                                    move |this, _, cx| {
                                        this.team_workbench.prof_permission = perm.to_owned();
                                        cx.notify();
                                    },
                                )
                            })),
                    ),
            )
            .child(
                div()
                    .text_size(sp(11.5))
                    .text_color(theme.text_tertiary)
                    .child(crate::i18n::label("deerflow.team.always_warning")),
            )
            .when(!tw.serve_logs.is_empty(), |col| {
                let recent_logs = tw
                    .serve_logs
                    .iter()
                    .rev()
                    .take(12)
                    .cloned()
                    .collect::<Vec<_>>()
                    .into_iter()
                    .rev()
                    .collect::<Vec<_>>()
                    .join("\n");
                col.child(
                    section_card(&theme, crate::i18n::label("deerflow.team.logs")).child(
                        div()
                            .p(px(8.0))
                            .rounded(px(6.0))
                            .bg(theme.inset)
                            .text_size(sp(11.5))
                            .line_height(sp(16.0))
                            .text_color(theme.text_secondary)
                            .child(recent_logs),
                    ),
                )
            })
            .child(
                div()
                    .pt(px(4.0))
                    .flex()
                    .items_center()
                    .justify_end()
                    .gap(px(8.0))
                    .when(tw.error.is_some(), |row| {
                        row.child(df_button(
                            "team-cfg-reload",
                            crate::i18n::label("deerflow.team.discard"),
                            busy,
                            false,
                            theme,
                            cx,
                            |this, _, cx| this.team_load_config_editor(cx),
                        ))
                    })
                    .child(df_button(
                        "team-cfg-save",
                        crate::i18n::label("deerflow.team.save_only"),
                        busy,
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.team_save_config(false, cx),
                    ))
                    .child(df_button(
                        "team-cfg-save-restart",
                        crate::i18n::label("deerflow.team.save_restart"),
                        busy,
                        true,
                        theme,
                        cx,
                        |this, _, cx| this.team_save_config(true, cx),
                    )),
            )
            .into_any_element()
    }

    /// True once the selected team's detail has loaded and it has no active
    /// members. Waiting for the detail avoids flashing the onboarding card
    /// while a populated team is still loading.
    pub(super) fn team_needs_members(&self) -> bool {
        let tw = &self.team_workbench;
        let loaded = tw
            .team_detail
            .as_ref()
            .is_some_and(|detail| tw.selected_team_id.as_deref() == Some(detail.team.id.as_str()));
        loaded && tw.active_members().is_empty()
    }

    /// Shown in place of the empty timeline for a team without members: one
    /// button per configured node adds a member bound to it.
    fn render_team_onboarding(&self, theme: &Theme, busy: bool, cx: &mut Context<Self>) -> Div {
        let tw = &self.team_workbench;
        let team_name = tw.selected_team().map_or("", |team| team.name.as_str());
        let mut card = div()
            .w(px(440.))
            .max_w_full()
            .p(px(18.))
            .rounded(px(12.))
            .bg(theme.raised)
            .border_1()
            .border_color(theme.border)
            .flex()
            .flex_col()
            .gap(px(10.))
            .child(
                div()
                    .text_size(sp(14.5))
                    .font_weight(FontWeight::SEMIBOLD)
                    .text_color(theme.text)
                    .child(tr!("deerflow.team.empty_team", team_name = team_name)),
            );
        if tw.profiles.is_empty() {
            card = card
                .child(
                    div()
                        .text_size(sp(12.5))
                        .text_color(theme.text_secondary)
                        .child(crate::i18n::label("deerflow.team.bind_hint")),
                )
                .child(div().flex().child(df_button(
                    "team-onboarding-settings",
                    crate::i18n::label("deerflow.team.setup"),
                    false,
                    true,
                    *theme,
                    cx,
                    |this, _, cx| this.open_settings_page(SettingsPage::Team, cx),
                )));
        } else {
            let mut nodes = div().flex().flex_wrap().gap(px(6.));
            for (idx, prof) in tw.profiles.iter().enumerate() {
                let pname = prof.name.clone();
                let kind = if prof.remote_url.is_empty() {
                    crate::i18n::label("workspace.local")
                } else {
                    crate::i18n::label("deerflow.team.remote")
                };
                nodes = nodes.child(df_button(
                    SharedString::from(format!("team-onboarding-node-{idx}")),
                    format!("+ {} · {kind}", prof.name),
                    busy,
                    false,
                    *theme,
                    cx,
                    move |this, window, cx| {
                        this.team_open_add_member_modal(Some(pname.clone()), window, cx)
                    },
                ));
            }
            nodes = nodes.child(df_button(
                "team-onboarding-custom",
                crate::i18n::label("deerflow.team.custom"),
                busy,
                false,
                *theme,
                cx,
                |this, window, cx| this.team_open_add_member_modal(None, window, cx),
            ));
            card = card
                .child(
                    div()
                        .text_size(sp(12.5))
                        .text_color(theme.text_secondary)
                        .child(tr!(
                            "deerflow.team.choose_hint",
                            MAX_TEAM_MEMBERS = MAX_TEAM_MEMBERS
                        )),
                )
                .child(nodes);
        }
        div()
            .flex_1()
            .flex()
            .flex_col()
            .items_center()
            .justify_center()
            .px(px(16.))
            .child(card)
    }

    fn render_team_editor(
        &self,
        editor: &super::TeamEditor,
        theme: &Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let tw = &self.team_workbench;
        let busy = tw.busy();
        let editing = matches!(editor, super::TeamEditor::Edit(_));

        let modal = div()
            .id("team-create-modal-card")
            .w(px(400.0))
            .p(px(18.0))
            .rounded(px(12.0))
            .bg(theme.surface)
            .border_1()
            .border_color(theme.border_strong)
            .flex()
            .flex_col()
            .gap(px(12.0))
            .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
            .child(
                div()
                    .text_size(sp(14.5))
                    .font_weight(FontWeight::SEMIBOLD)
                    .text_color(theme.text)
                    .child(if editing {
                        crate::i18n::label("deerflow.team.edit")
                    } else {
                        crate::i18n::label("deerflow.team.new_dialog")
                    }),
            )
            .child(labeled_field(
                crate::i18n::label("deerflow.team.name"),
                tw.modal_team_name.clone(),
                theme,
            ))
            .when(editing, |card| {
                card.child(
                    div()
                        .flex()
                        .flex_col()
                        .gap(px(4.0))
                        .child(
                            div()
                                .text_size(sp(12.0))
                                .text_color(theme.text_secondary)
                                .child(crate::i18n::label("deerflow.team.goal")),
                        )
                        .child(render_input_frame(tw.modal_team_goal.clone(), theme).h(px(96.0))),
                )
            })
            .child(
                div()
                    .text_size(sp(12.0))
                    .text_color(theme.text_tertiary)
                    .child(if editing {
                        crate::i18n::label("deerflow.team.goal_hint_edit").to_owned()
                    } else {
                        tr!(
                            "deerflow.team.create_limit",
                            MAX_TEAM_MEMBERS = MAX_TEAM_MEMBERS
                        )
                    }),
            )
            .children(modal_error_line(tw.modal_error.as_deref(), theme))
            .child(
                div()
                    .flex()
                    .items_center()
                    .justify_end()
                    .gap(px(8.0))
                    .child(
                        df_button(
                            "team-create-cancel",
                            crate::i18n::label("common.cancel"),
                            false,
                            false,
                            *theme,
                            cx,
                            |this, _, cx| this.dismiss_team_modal(cx),
                        )
                        .track_focus(&tw.modal_focus.cancel),
                    )
                    .child(
                        df_button(
                            "team-create-submit",
                            if editing {
                                crate::i18n::label("deerflow.save.save")
                            } else {
                                crate::i18n::label("deerflow.team.create_action")
                            },
                            busy,
                            true,
                            *theme,
                            cx,
                            |this, _, cx| this.team_save_editor(cx),
                        )
                        .track_focus(&tw.modal_focus.accept),
                    ),
            );

        tw.modal_focus
            .surface(
                "team-create-modal-backdrop",
                Some(tw.modal_team_name.read(cx).focus()),
                Self::dismiss_team_modal,
                cx,
            )
            .bg(team_scrim(theme))
            .on_click(cx.listener(|this, _, _, cx| this.dismiss_team_modal(cx)))
            .child(modal)
            .into_any_element()
    }

    fn render_add_member_modal(&self, theme: &Theme, cx: &mut Context<Self>) -> AnyElement {
        let tw = &self.team_workbench;
        let busy = tw.busy();

        let mut profile_buttons = div().flex().flex_wrap().gap(px(6.0));
        for (idx, prof) in tw.profiles.iter().enumerate() {
            let selected = tw.modal_member_profile.as_deref() == Some(prof.name.as_str());
            let pname = prof.name.clone();
            profile_buttons = profile_buttons.child(df_button(
                SharedString::from(format!("team-add-member-prof-{idx}")),
                if prof.remote_url.is_empty() {
                    tr!("deerflow.team.local_profile", name = prof.name)
                } else {
                    tr!("deerflow.team.remote_profile", name = prof.name)
                },
                false,
                selected,
                *theme,
                cx,
                move |this, _, cx| {
                    this.team_workbench.modal_member_profile = Some(pname.clone());
                    cx.notify();
                },
            ));
        }

        let modal = div()
            .id("team-add-member-modal-card")
            .w(px(420.0))
            .p(px(18.0))
            .rounded(px(12.0))
            .bg(theme.surface)
            .border_1()
            .border_color(theme.border_strong)
            .flex()
            .flex_col()
            .gap(px(12.0))
            .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
            .child(
                div()
                    .text_size(sp(14.5))
                    .font_weight(FontWeight::SEMIBOLD)
                    .text_color(theme.text)
                    .child(tr!(
                        "deerflow.team.add_count",
                        count = tw.active_members().len(),
                        MAX_TEAM_MEMBERS = MAX_TEAM_MEMBERS
                    )),
            )
            .child(labeled_field(
                crate::i18n::label("deerflow.team.member_name"),
                tw.modal_member_name.clone(),
                theme,
            ))
            .child(
                div()
                    .flex()
                    .flex_col()
                    .gap(px(6.0))
                    .child(
                        div()
                            .text_size(sp(12.0))
                            .text_color(theme.text_secondary)
                            .child(crate::i18n::label("deerflow.team.profile")),
                    )
                    .child(profile_buttons),
            )
            .child(labeled_field(
                crate::i18n::label("deerflow.team.responsibility"),
                tw.modal_member_desc.clone(),
                theme,
            ))
            .child(
                div()
                    .text_size(sp(12.0))
                    .text_color(theme.text_tertiary)
                    .child(crate::i18n::label("deerflow.team.default_role")),
            )
            .children(modal_error_line(tw.modal_error.as_deref(), theme))
            .child(
                div()
                    .flex()
                    .items_center()
                    .justify_end()
                    .gap(px(8.0))
                    .child(
                        df_button(
                            "team-add-member-cancel",
                            crate::i18n::label("common.cancel"),
                            false,
                            false,
                            *theme,
                            cx,
                            |this, _, cx| this.dismiss_team_modal(cx),
                        )
                        .track_focus(&tw.modal_focus.cancel),
                    )
                    .child(
                        df_button(
                            "team-add-member-submit",
                            crate::i18n::label("deerflow.team.confirm_add"),
                            busy,
                            true,
                            *theme,
                            cx,
                            |this, _, cx| this.team_add_member(cx),
                        )
                        .track_focus(&tw.modal_focus.accept),
                    ),
            );

        tw.modal_focus
            .surface(
                "team-add-member-modal-backdrop",
                Some(tw.modal_member_name.read(cx).focus()),
                Self::dismiss_team_modal,
                cx,
            )
            .bg(team_scrim(theme))
            .on_click(cx.listener(|this, _, _, cx| this.dismiss_team_modal(cx)))
            .child(modal)
            .into_any_element()
    }
}

/// The in-dialog error line for the create-team and add-member dialogs.
fn modal_error_line(error: Option<&str>, theme: &Theme) -> Option<Div> {
    error.map(|message| {
        div()
            .text_size(sp(12.0))
            .text_color(theme.danger)
            .child(message.to_owned())
    })
}

/// Dimming behind team dialogs and the overlay drawer, matched to the commit
/// dialog so every Waku modal dims the window the same way in both themes.
fn team_scrim(theme: &Theme) -> gpui::Hsla {
    if theme.is_dark {
        hsla(0.0, 0.0, 0.0, 0.34)
    } else {
        hsla(0.0, 0.0, 0.0, 0.16)
    }
}

/// A banner is either a full-width strip under the header (bottom border) or a
/// standalone rounded card on the settings page. The card variant rounds its
/// own background: `overflow_hidden` on a rounded parent does not clip a
/// child's square corners.
fn banner_frame(el: Div, rounded: bool, border: gpui::Hsla) -> Div {
    if rounded {
        el.rounded(px(8.0)).border_1().border_color(border)
    } else {
        el.border_b_1().border_color(border)
    }
}

fn section_card(theme: &Theme, title: &str) -> Div {
    div()
        .p(px(14.0))
        .rounded(px(10.0))
        .bg(theme.raised)
        .border_1()
        .border_color(theme.border)
        .flex()
        .flex_col()
        .gap(px(10.0))
        .child(
            div()
                .text_size(sp(12.5))
                .font_weight(FontWeight::SEMIBOLD)
                .text_color(theme.text)
                .child(title.to_owned()),
        )
}

fn labeled_field(label: &str, input: Entity<TextInput>, theme: &Theme) -> Div {
    div()
        .flex()
        .flex_col()
        .gap(px(4.0))
        .child(
            div()
                .text_size(sp(12.0))
                .text_color(theme.text_secondary)
                .child(label.to_owned()),
        )
        .child(render_input_frame(input, theme))
}

fn render_input_frame(input: Entity<TextInput>, theme: &Theme) -> Div {
    div()
        .px(px(10.0))
        .py(px(6.0))
        .rounded(px(7.0))
        .bg(theme.inset)
        .border_1()
        .border_color(theme.border)
        .child(input)
}

pub(in super::super) fn job_status_label(status: &str) -> &'static str {
    match status {
        "completed" => crate::i18n::label("deerflow.tasks.completed"),
        "running" | "in_progress" => crate::i18n::label("deerflow.tasks.running"),
        "pending" => crate::i18n::label("team.status.pending"),
        "queued" => crate::i18n::label("team.status.queued"),
        "skipped" => crate::i18n::label("team.status.skipped"),
        "paused" => crate::i18n::label("deerflow.tasks.paused"),
        "cancelling" => crate::i18n::label("team.status.cancelling"),
        "needs_reply" => crate::i18n::label("team.status.needs_reply"),
        "waiting_input" | "waiting_approval" => crate::i18n::label("team.status.waiting_approval"),
        "blocked" => crate::i18n::label("team.status.blocked"),
        "failed" => crate::i18n::label("team.status.failed"),
        "cancelled" => crate::i18n::label("deerflow.tasks.cancelled"),
        _ => crate::i18n::label("team.status.active"),
    }
}

pub(in super::super) fn job_status_color(theme: &Theme, status: &str) -> Hsla {
    match status {
        "completed" => theme.success,
        "running" | "in_progress" | "pending" | "queued" => theme.accent,
        "needs_reply" | "waiting_input" | "waiting_approval" | "paused" | "blocked" => {
            theme.warning
        }
        "failed" | "cancelled" => theme.danger,
        _ => theme.text_secondary,
    }
}

pub(super) fn tool_call_status_label(status: &str, receipt_state: &str) -> &'static str {
    match status {
        "completed" => crate::i18n::label("deerflow.team.success"),
        "in_progress" => crate::i18n::label("deerflow.tasks.running"),
        "pending" => crate::i18n::label("deerflow.team.waiting"),
        "failed" => match receipt_state {
            "not_executed" => crate::i18n::label("deerflow.receipts.not_executed"),
            "uncertain" => crate::i18n::label("deerflow.channels.needs_review"),
            _ => crate::i18n::label("team.status.failed"),
        },
        _ => crate::i18n::label("team.status.active"),
    }
}

fn tool_call_status_color(theme: &Theme, status: &str, receipt_state: &str) -> Hsla {
    match status {
        "completed" => theme.success,
        "in_progress" => theme.accent,
        "pending" => theme.warning,
        "failed" => match receipt_state {
            "not_executed" | "uncertain" => theme.warning,
            _ => theme.danger,
        },
        _ => theme.text_secondary,
    }
}

pub(super) fn format_tool_duration(started_at: &str, completed_at: &str) -> Option<String> {
    let start = chrono::DateTime::parse_from_rfc3339(started_at).ok()?;
    let end = chrono::DateTime::parse_from_rfc3339(completed_at).ok()?;
    let ms = end.signed_duration_since(start).num_milliseconds();
    if ms < 0 {
        return None;
    }
    if ms < 1_000 {
        Some(format!("{ms}ms"))
    } else if ms < 60_000 {
        Some(format!("{:.1}s", (ms as f64) / 1_000.0))
    } else {
        let secs = ms / 1_000;
        let mins = secs / 60;
        let rem = secs % 60;
        Some(format!("{mins}m {rem}s"))
    }
}

pub(super) fn tool_calls_summary_label(calls: &[super::client::ToolCallInfo]) -> Option<String> {
    if calls.is_empty() {
        return None;
    }
    let total = calls.len();
    let failed = calls.iter().filter(|c| c.status == "failed").count();
    let active = calls
        .iter()
        .filter(|c| matches!(c.status.as_str(), "in_progress" | "pending"))
        .count();
    if active > 0 {
        Some(tr!("deerflow.team.tools_running", total = total))
    } else if failed > 0 {
        Some(tr!(
            "deerflow.team.tools_failed",
            total = total,
            failed = failed
        ))
    } else {
        Some(tr!("deerflow.team.tools", total = total))
    }
}

fn tool_calls_summary_badge(
    calls: &[super::client::ToolCallInfo],
    theme: &Theme,
) -> Option<(String, Hsla)> {
    let label = tool_calls_summary_label(calls)?;
    let color = if calls
        .iter()
        .any(|c| matches!(c.status.as_str(), "in_progress" | "pending"))
    {
        theme.accent
    } else if calls.iter().any(|c| c.status == "failed") {
        theme.danger
    } else {
        theme.text_secondary
    };
    Some((label, color))
}

fn render_step_tool_calls(
    step_id: &str,
    calls: &[super::client::ToolCallInfo],
    theme: &Theme,
) -> AnyElement {
    let mut container = div()
        .w_full()
        .min_w_0()
        .rounded(px(7.0))
        .bg(theme.inset)
        .border_1()
        .border_color(theme.border)
        .px(px(8.0))
        .py(px(6.0))
        .flex()
        .flex_col()
        .gap(px(5.0));

    for (idx, call) in calls.iter().enumerate() {
        let status_color = tool_call_status_color(theme, &call.status, &call.receipt_state);
        let status_label = tool_call_status_label(&call.status, &call.receipt_state);
        let status_icon: AnyElement = match call.status.as_str() {
            "in_progress" => motion::spin_slow(icon("icons/loader-circle.svg", 11.5, theme.accent)),
            "pending" => icon("icons/hourglass.svg", 11.5, theme.warning).into_any_element(),
            "completed" => icon("icons/check.svg", 11.5, theme.success).into_any_element(),
            "failed" if call.receipt_state == "uncertain" => {
                icon("icons/alert.svg", 11.5, theme.warning).into_any_element()
            }
            "failed" => icon("icons/x.svg", 11.5, theme.danger).into_any_element(),
            _ => icon("icons/wrench.svg", 11.5, theme.text_secondary).into_any_element(),
        };
        let duration = format_tool_duration(&call.started_at, &call.completed_at);
        let name = if call.name.trim().is_empty() {
            "tool".to_owned()
        } else {
            call.name.clone()
        };

        let mut top = div()
            .w_full()
            .min_w_0()
            .flex()
            .items_center()
            .gap(px(6.0))
            .child(
                div()
                    .size(px(12.0))
                    .flex_none()
                    .flex()
                    .items_center()
                    .justify_center()
                    .child(status_icon),
            )
            .child(
                div()
                    .flex_none()
                    .font_family(md::render::MONO_FAMILY)
                    .text_size(sp(11.5))
                    .font_weight(FontWeight::MEDIUM)
                    .text_color(theme.text)
                    .child(name),
            );

        if !call.summary.trim().is_empty() {
            let summary = call.summary.clone();
            top = top.child(
                div()
                    .id(SharedString::from(format!(
                        "team-tool-summary-{step_id}-{idx}"
                    )))
                    .flex_1()
                    .min_w_0()
                    .truncate()
                    .text_size(sp(11.0))
                    .text_color(theme.text_secondary)
                    .tooltip(Tooltip::text(summary.clone()))
                    .child(summary),
            );
        } else {
            top = top.child(div().flex_1());
        }

        if let Some(dur) = duration {
            top = top.child(
                div()
                    .flex_none()
                    .text_size(sp(10.5))
                    .text_color(theme.text_tertiary)
                    .child(dur),
            );
        }

        top = top.child(
            div()
                .flex_none()
                .text_size(sp(11.0))
                .text_color(status_color)
                .child(status_label),
        );

        let mut row = div().w_full().min_w_0().flex().flex_col().gap(px(2.0)).child(top);
        if !call.error.trim().is_empty() {
            let err_text = call.error.clone();
            row = row.child(
                div()
                    .id(SharedString::from(format!(
                        "team-tool-error-{step_id}-{idx}"
                    )))
                    .pl(px(18.0))
                    .w_full()
                    .min_w_0()
                    .truncate()
                    .text_size(sp(11.0))
                    .line_height(sp(15.0))
                    .text_color(theme.danger)
                    .tooltip(Tooltip::text(err_text.clone()))
                    .child(err_text),
            );
        }
        container = container.child(row);
    }

    container.into_any_element()
}

fn team_selection_input(selection: TranscriptSelection) -> impl IntoElement {
    canvas(
        |_, _, _| (),
        move |_, _, window, _| md::render::install_selection_input(window, &selection),
    )
    .absolute()
    .w(px(0.0))
    .h(px(0.0))
}

fn team_copy_menu_items(
    full_text: &str,
    selection: &TranscriptSelection,
    composer_input: Option<Entity<TextInput>>,
) -> Vec<MenuItem> {
    let mut items = Vec::new();
    if let Some(selected) = selection.selection.borrow().selected_text() {
        items.push(MenuItem::new(tr!("common.copy_selection"), move |_, cx| {
            cx.write_to_clipboard(ClipboardItem::new_string(selected.clone()));
        }));
    }
    if !full_text.is_empty() {
        let copy_content = full_text.to_owned();
        items.push(MenuItem::new(
            tr!("common.copy_message_title"),
            move |_, cx| {
                cx.write_to_clipboard(ClipboardItem::new_string(copy_content.clone()));
            },
        ));
    }
    if let Some(input) = composer_input
        && !full_text.is_empty()
    {
        let edit_content = full_text.to_owned();
        items.push(MenuItem::new(
            tr!("common.copy_to_composer"),
            move |window, cx| {
                input.update(cx, |input, cx| {
                    input.set_content(edit_content.clone(), cx);
                });
                let focus_handle = input.read(cx).focus();
                window.focus(&focus_handle, cx);
            },
        ));
    }
    items
}
