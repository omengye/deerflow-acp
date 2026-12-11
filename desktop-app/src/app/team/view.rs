use super::super::composer::{
    composer_card, composer_controls, composer_send_button, composer_stack, composer_stop_button,
    composer_toolbar,
};
use super::super::deerflow_settings::df_button;
use super::super::*;
use super::TeamDetailTab;
use super::config_file::{CommandShell, gateway_command_preview};
use super::supervisor::ServeState;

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

        let dropdown = tw
            .team_dropdown_open
            .then(|| self.render_team_dropdown(&theme, cx));
        let drawer = tw
            .config_drawer_open
            .then(|| self.render_config_drawer(&theme, cx));
        let create_modal = tw
            .create_team_open
            .then(|| self.render_create_team_modal(&theme, cx));
        let add_member_modal = tw
            .add_member_open
            .then(|| self.render_add_member_modal(&theme, cx));

        let chat_width = f32::from(window.viewport_size().width)
            - self.sidebar_rendered_width
            - MEMBER_COLUMN_WIDTH;
        let mut body = div()
            .relative()
            .flex_1()
            .min_h_0()
            .w_full()
            .flex()
            .flex_col();

        if let Some(banner) = self.render_team_status_banners(&theme, cx) {
            body = body.child(banner);
        }

        if tw.paths.agent_team_bin.is_none() {
            body = body.child(self.render_missing_binary_banner(&theme, cx));
        }

        body = body
            .child(
                div()
                    .flex_1()
                    .min_h_0()
                    .flex()
                    .child(self.render_team_left_column(&theme, cx))
                    .child(self.render_team_detail_column(chat_width, &theme, busy, cx)),
            )
            .children(dropdown)
            .children(drawer)
            .children(create_modal)
            .children(add_member_modal);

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
            .unwrap_or_else(|| "尚未创建团队".to_owned());
        let team_goal = tw
            .selected_team()
            .map(|t| t.goal.trim().to_owned())
            .filter(|g| !g.is_empty())
            .unwrap_or_else(|| "点击左侧“+ 新建团队”或从下拉菜单切换团队".to_owned());

        let (dot_color, serve_label) = match &tw.serve_state {
            ServeState::RunningManaged { .. } => {
                let listen = if tw.config_doc.mcp_listen.trim().is_empty() {
                    "协调器运行中".to_owned()
                } else {
                    format!("协调器运行中 · {}", tw.config_doc.mcp_listen.trim())
                };
                (theme.success, listen)
            }
            ServeState::RunningExternal => (theme.success, "外部协调器运行中".to_owned()),
            ServeState::Starting => (theme.warning, "协调器启动中…".to_owned()),
            ServeState::Failed(_) => (theme.danger, "协调器异常 (点击重试)".to_owned()),
            ServeState::Stopped => (theme.text_tertiary, "协调器未启动 (点击启动)".to_owned()),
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
            .child(
                div()
                    .id("team-selector-button")
                    .px(px(10.0))
                    .h(px(30.0))
                    .flex_none()
                    .rounded(px(7.0))
                    .border_1()
                    .border_color(theme.border_strong)
                    .bg(theme.raised)
                    .flex()
                    .items_center()
                    .gap(px(6.0))
                    .cursor_default()
                    .hover(|el| el.bg(theme.overlay))
                    .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
                    .on_click(cx.listener(|this, _, _, cx| {
                        this.team_workbench.team_dropdown_open =
                            !this.team_workbench.team_dropdown_open;
                        cx.notify();
                    }))
                    .child(
                        div()
                            .text_size(sp(13.0))
                            .font_weight(FontWeight::MEDIUM)
                            .text_color(theme.text)
                            .child(team_title),
                    )
                    .child(icon("icons/chevron-down.svg", 12.0, theme.text_secondary)),
            )
            .child(df_button(
                "team-header-create",
                "+ 新建团队",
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
                            .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
                            .on_click(cx.listener(|this, _, _, cx| {
                                this.team_toggle_serve(cx);
                            }))
                            .child(div().size(px(7.0)).rounded_full().bg(dot_color))
                            .child(
                                div()
                                    .text_size(sp(12.5))
                                    .text_color(theme.text_secondary)
                                    .child(serve_label),
                            ),
                    )
                    .child(df_button(
                        "team-open-config-drawer",
                        "节点与远程配置",
                        false,
                        tw.config_drawer_open,
                        *theme,
                        cx,
                        |this, _, cx| this.team_open_config_drawer(cx),
                    )),
            )
            .children(right_window_controls)
            .into_any_element()
    }

    fn render_team_status_banners(
        &self,
        theme: &Theme,
        cx: &mut Context<Self>,
    ) -> Option<AnyElement> {
        let tw = &self.team_workbench;
        if let Some(err) = &tw.error {
            return Some(
                div()
                    .px(px(16.0))
                    .py(px(8.0))
                    .bg(theme.danger_soft)
                    .border_b_1()
                    .border_color(theme.danger)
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
                        "关闭",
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
                div()
                    .px(px(16.0))
                    .py(px(6.0))
                    .bg(theme.raised)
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
                            .text_size(sp(12.5))
                            .text_color(theme.text_secondary)
                            .child(notice.clone()),
                    )
                    .child(df_button(
                        "team-dismiss-notice",
                        "知道了",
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

    fn render_missing_binary_banner(&self, theme: &Theme, cx: &mut Context<Self>) -> AnyElement {
        div()
            .px(px(16.0))
            .py(px(10.0))
            .bg(theme.raised)
            .border_b_1()
            .border_color(theme.border)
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
                    .child(format!(
                        "未检测到 agent-team 可执行文件，当前仅可编辑节点配置（{}）。请先构建 integrations/agent-team 或通过环境变量 AGENT_TEAM_BIN 指定路径。",
                        self.team_workbench.paths.config_path.display()
                    )),
            )
            .child(df_button(
                "team-missing-bin-refresh",
                "重新检测",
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
                    .child(if has_team {
                        "暂无成员，点击右上角“+ 添加”"
                    } else {
                        "新建团队后将在此展示成员与节点"
                    }),
            );
        } else {
            for (idx, member) in members.iter().enumerate() {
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
                let keyboard_name = name.clone();
                let member_id_remove = member.id.clone();
                member_list = member_list.child(
                    div()
                        .id(SharedString::from(format!("team-member-row-{idx}")))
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
                        .on_click(cx.listener(move |this, _, window, cx| {
                            this.insert_team_member(&name, window, cx)
                        }))
                        .on_key_down(cx.listener(move |this, event: &KeyDownEvent, window, cx| {
                            if matches!(event.keystroke.key.as_str(), "enter" | "space") {
                                this.insert_team_member(&keyboard_name, window, cx);
                                cx.stop_propagation();
                            }
                        }))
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
                                                    format!("远程 · {}", member.profile)
                                                } else {
                                                    format!("本地 · {}", member.profile)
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
                                .id(SharedString::from(format!("team-member-del-{idx}")))
                                .size(px(20.0))
                                .flex_none()
                                .rounded(px(5.0))
                                .flex()
                                .items_center()
                                .justify_center()
                                .opacity(0.65)
                                .hover(|el| el.bg(theme.overlay_strong).opacity(1.0))
                                .child(icon("icons/x.svg", 11.0, theme.text_tertiary))
                                .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
                                .on_click(cx.listener(move |this, _, _, cx| {
                                    cx.stop_propagation();
                                    this.team_remove_member(member_id_remove.clone(), cx);
                                })),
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
                            .child(format!("成员名册 ({})", members.len())),
                    )
                    .when(has_team, |el| {
                        el.child(
                            div()
                                .id("team-open-add-member")
                                .px(px(6.0))
                                .py(px(2.0))
                                .rounded(px(5.0))
                                .text_size(sp(11.5))
                                .text_color(theme.accent)
                                .cursor_default()
                                .hover(|h| h.bg(theme.overlay))
                                .child("+ 添加")
                                .on_click(cx.listener(|this, _, window, cx| {
                                    this.team_open_add_member_modal(window, cx);
                                })),
                        )
                    }),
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
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .truncate()
                    .text_size(sp(14.))
                    .font_weight(FontWeight::SEMIBOLD)
                    .text_color(theme.text)
                    .child(thread.map_or_else(|| "新团队任务".to_owned(), |t| t.title.clone())),
            );
        header = header.child(df_button(
            "team-new-turn",
            "＋ 新任务",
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
        if tw.work.timeline.is_empty() {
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
                        "新建团队，添加本地或远程成员"
                    } else if busy && tw.selected_task_root.is_some() {
                        "读取会话中…"
                    } else {
                        "描述希望团队完成的任务，也可以用 @ 指定成员"
                    })
                    .when(tw.active_members().len() >= 2, |el| {
                        let members = tw.active_members();
                        el.child(
                            div()
                                .text_size(sp(12.))
                                .text_color(theme.text_tertiary)
                                .child(format!(
                                    "@{} 先检查问题，之后 @{} 根据结果提出建议",
                                    members[0].name, members[1].name
                                )),
                        )
                    }),
            );
        } else {
            let entity = cx.entity().downgrade();
            col = col.child(
                div().min_h_0().flex_1().child(
                    list(tw.work.rows.clone(), move |index, _, cx| {
                        entity
                            .upgrade()
                            .map(|e| e.update(cx, |this, cx| this.render_team_turn(index, cx)))
                            .unwrap_or_else(|| div().into_any_element())
                    })
                    .size_full(),
                ),
            );
        }
        col.child(self.render_team_composer(width, theme, busy, cx))
            .into_any_element()
    }

    fn render_team_turn(&self, index: usize, cx: &mut Context<Self>) -> AnyElement {
        let theme = Theme::current(cx);
        let tw = &self.team_workbench;
        let Some(turn) = tw.work.timeline.get(index) else {
            return div().into_any_element();
        };
        let latest = index + 1 == tw.work.timeline.len();
        let busy = tw.busy();
        let mut row = div()
            .w_full()
            .px(px(20.))
            .py(px(14.))
            .flex()
            .flex_col()
            .gap(px(12.))
            .text_size(sp(13.))
            .text_color(theme.text)
            .child(
                div().flex().justify_end().child(
                    div()
                        .max_w(gpui::relative(0.88))
                        .rounded(px(12.))
                        .bg(theme.raised)
                        .px(px(14.))
                        .py(px(10.))
                        .child(turn.body.clone()),
                ),
            );
        for step in &turn.steps {
            let step_index = step.index;
            let author = if step.coordinating {
                format!("协调器 · @{}", tw.member_name(&step.member_id))
            } else {
                format!("@{}", tw.member_name(&step.member_id))
            };
            let key = format!("team-step-{index}-{step_index}");
            let mut heading = div()
                .flex()
                .items_center()
                .gap(px(8.))
                .flex_wrap()
                .child(div().font_weight(FontWeight::SEMIBOLD).child(author))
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
                            "收起过程"
                        } else {
                            "查看过程"
                        },
                        busy,
                        expanded,
                        theme,
                        cx,
                        move |this, _, cx| {
                            let tw = &mut this.team_workbench;
                            tw.work.detail = (!expanded).then(|| root.clone());
                            tw.task_events.clear();
                            tw.event_cursor = 0;
                            tw.active_tab = TeamDetailTab::Tree;
                            tw.expanded_steps.clear();
                            tw.work.rows.remeasure();
                            this.team_refresh_all(false, cx);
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
                if expanded {
                    details = Some(
                        div()
                            .flex()
                            .flex_col()
                            .rounded(px(9.))
                            .border_1()
                            .border_color(theme.border)
                            .child(self.render_task_policy_bar(task, &theme, busy, cx))
                            .child(self.render_task_tabs_bar(&theme, cx))
                            .child(div().p(px(12.)).child(match tw.active_tab {
                                TeamDetailTab::Tree => self.render_steps_tree(task, &theme, cx),
                                TeamDetailTab::Answer => self.render_answer_pane(task, &theme, cx),
                                TeamDetailTab::Events => self.render_events_pane(&theme),
                            })),
                    );
                }
            }
            if step.coordinating && !step.error.is_empty() {
                let detail = (turn.id.clone(), step_index);
                let expanded = tw.work.coordination_detail.as_ref() == Some(&detail);
                heading = heading.child(df_button(
                    SharedString::from(format!("{key}-coordination-detail")),
                    if expanded {
                        "收起详情"
                    } else {
                        "查看详情"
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
                        "检查成员节点的连接状态、配置和服务日志。"
                    } else {
                        "MCP 启动授权不匹配（mcp_launch_denied）。请核对本地后台的团队工具授权，更新程序后需重新加载授权。"
                    };
                    details = Some(
                        div()
                            .text_size(sp(12.))
                            .text_color(theme.text_secondary)
                            .child(format!("第 {} 次尝试 · {reason}", step.attempt)),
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
                        "重启本地后台并重试",
                        busy,
                        false,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.reconnect_team_member(&profile, &run, step_index, attempt, cx);
                        },
                    ));
                }
                for (op, label) in [("retry", "重试"), ("skip", "跳过")] {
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
            let mut block = div().flex().flex_col().gap(px(7.)).child(heading);
            if let Some(task) = step.task.as_ref() {
                block = block.children(self.render_approval_banners(task, &theme, busy, cx));
                if let Some(answer) = &task.answer {
                    let output = tw
                        .job_outputs
                        .get(&answer.id)
                        .map(|r| r.output.as_str())
                        .filter(|s| !s.is_empty())
                        .unwrap_or(&answer.result);
                    if !output.is_empty() {
                        block = block.child(div().line_height(sp(21.)).child(output.to_owned()));
                    }
                }
            }
            if !step.error.is_empty() {
                block = block.child(div().text_color(theme.danger).child(step.error.clone()));
            }
            row = row.child(block.children(details));
        }
        if turn.planning {
            let waiting = !turn.wait_reason.is_empty();
            let mut status = if waiting {
                turn.wait_reason.clone()
            } else if turn.steps.is_empty() {
                "正在安排团队成员…".to_owned()
            } else {
                "正在核对结果，安排下一步…".to_owned()
            };
            if let Ok(start) = chrono::DateTime::parse_from_rfc3339(&turn.planning_since) {
                let seconds = chrono::Utc::now()
                    .timestamp()
                    .saturating_sub(start.timestamp());
                if seconds >= 5 {
                    status.push_str(&format!(" · 已等待 {seconds} 秒"));
                }
            }
            row = row.child(
                div()
                    .text_size(sp(12.))
                    .text_color(if waiting {
                        theme.warning
                    } else {
                        theme.text_secondary
                    })
                    .child(status),
            );
        }
        if !turn.note.is_empty() {
            row = row.child(
                div()
                    .text_color(if turn.status == "needs_reply" {
                        theme.warning
                    } else {
                        theme.text
                    })
                    .child(turn.note.clone()),
            );
        }
        row.into_any_element()
    }

    fn render_task_policy_bar(
        &self,
        task: &super::client::TaskInfo,
        theme: &Theme,
        busy: bool,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let is_edit = task.policy.access == "edit";
        let access_label = if is_edit {
            "授权写入 (edit)"
        } else {
            "只读审查 (review)"
        };
        let root_id_revert = task.root.clone();
        let root_id_cancel = task.root.clone();
        let revision = task.policy.revision;

        div()
            .px(px(16.0))
            .py(px(10.0))
            .border_b_1()
            .border_color(theme.border)
            .flex()
            .items_center()
            .justify_between()
            .gap(px(10.0))
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .flex()
                    .items_center()
                    .gap(px(8.0))
                    .child(
                        div()
                            .px(px(8.0))
                            .py(px(3.0))
                            .rounded(px(6.0))
                            .bg(theme.overlay)
                            .text_size(sp(12.0))
                            .font_weight(FontWeight::MEDIUM)
                            .text_color(if is_edit {
                                theme.warning
                            } else {
                                theme.success
                            })
                            .child(access_label),
                    )
                    .when(!task.policy.target.trim().is_empty(), |row| {
                        row.child(
                            div()
                                .truncate()
                                .text_size(sp(12.5))
                                .text_color(theme.text_secondary)
                                .child(format!("目标: {}", task.policy.target.trim())),
                        )
                    })
                    .child(
                        div()
                            .text_size(sp(11.5))
                            .text_color(theme.text_tertiary)
                            .child(format!("rev {revision} · {} 步", task.jobs)),
                    ),
            )
            .child(
                div()
                    .flex_none()
                    .flex()
                    .items_center()
                    .gap(px(6.0))
                    .when(is_edit, |row| {
                        row.child(df_button(
                            "team-policy-revert-review",
                            "回退只读",
                            busy,
                            false,
                            *theme,
                            cx,
                            move |this, _, cx| {
                                this.team_revert_to_review(root_id_revert.clone(), revision, cx);
                            },
                        ))
                    })
                    .when(task.unfinished > 0, |row| {
                        row.child(df_button(
                            "team-task-cancel",
                            "取消任务",
                            busy,
                            false,
                            *theme,
                            cx,
                            move |this, _, cx| {
                                this.team_cancel_task(root_id_cancel.clone(), cx);
                            },
                        ))
                    })
                    .child(df_button(
                        "team-task-refresh",
                        "刷新",
                        false,
                        false,
                        *theme,
                        cx,
                        |this, _, cx| this.team_refresh_all(false, cx),
                    )),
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
                .unwrap_or("成员请求高危操作授权");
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
                    "允许本次",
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
                "拒绝",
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
                    .mx(px(16.0))
                    .mt(px(10.0))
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
                                    .child(format!("待审批 · @{member} · {title}")),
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

    fn render_task_tabs_bar(&self, theme: &Theme, cx: &mut Context<Self>) -> AnyElement {
        let active = self.team_workbench.active_tab;
        let tabs = [
            (TeamDetailTab::Tree, "协作链路"),
            (TeamDetailTab::Answer, "最终回答"),
            (TeamDetailTab::Events, "事件流"),
        ];
        let mut bar = div()
            .px(px(16.0))
            .pt(px(8.0))
            .border_b_1()
            .border_color(theme.border)
            .flex()
            .items_center()
            .gap(px(4.0));

        for (idx, (tab, label)) in tabs.into_iter().enumerate() {
            let selected = active == tab;
            bar = bar.child(
                div()
                    .id(SharedString::from(format!("team-tab-{idx}")))
                    .px(px(12.0))
                    .py(px(7.0))
                    .border_b_2()
                    .border_color(if selected {
                        theme.accent
                    } else {
                        gpui::transparent_black()
                    })
                    .text_size(sp(12.5))
                    .font_weight(if selected {
                        FontWeight::SEMIBOLD
                    } else {
                        FontWeight::NORMAL
                    })
                    .text_color(if selected {
                        theme.text
                    } else {
                        theme.text_secondary
                    })
                    .cursor_default()
                    .hover(|el| el.text_color(theme.text))
                    .child(label)
                    .on_click(cx.listener(move |this, _, _, cx| {
                        this.team_workbench.active_tab = tab;
                        cx.notify();
                    })),
            );
        }
        bar.into_any_element()
    }

    fn render_steps_tree(
        &self,
        task: &super::client::TaskInfo,
        theme: &Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let tw = &self.team_workbench;
        if task.steps.is_empty() {
            return div()
                .text_size(sp(12.5))
                .text_color(theme.text_tertiary)
                .child("暂无步骤记录")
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

        let mut list = div().flex().flex_col().gap(px(8.0));
        for (idx, (depth, step)) in ordered.into_iter().enumerate() {
            let member = tw.member_name(&step.member_id);
            let status_color = job_status_color(theme, &step.status);
            let expanded = tw.expanded_steps.contains(&step.id);
            let loading = tw.loading_job_outputs.contains(&step.id);
            let detail = tw.job_outputs.get(&step.id);
            let step_id_toggle = step.id.clone();

            let mut card = div()
                .ml(px((depth.min(4) * 18) as f32))
                .p(px(12.0))
                .rounded(px(9.0))
                .bg(theme.raised)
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
                        .gap(px(8.0))
                        .child(
                            div()
                                .flex()
                                .items_center()
                                .gap(px(8.0))
                                .child(div().size(px(7.0)).rounded_full().bg(status_color))
                                .child(
                                    div()
                                        .text_size(sp(13.0))
                                        .font_weight(FontWeight::MEDIUM)
                                        .text_color(theme.text)
                                        .child(format!("@{member}")),
                                )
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
                                .when(step.tools_used, |row| {
                                    row.child(
                                        div()
                                            .text_size(sp(11.0))
                                            .text_color(theme.accent)
                                            .child("已调用工具"),
                                    )
                                }),
                        )
                        .child(
                            div()
                                .flex()
                                .items_center()
                                .gap(px(8.0))
                                .child(
                                    div()
                                        .text_size(sp(11.5))
                                        .text_color(status_color)
                                        .child(job_status_label(&step.status)),
                                )
                                .child(df_button(
                                    SharedString::from(format!("team-step-output-btn-{idx}")),
                                    if expanded {
                                        "收起输出"
                                    } else {
                                        "查看输出"
                                    },
                                    false,
                                    expanded,
                                    *theme,
                                    cx,
                                    move |this, _, cx| {
                                        this.team_toggle_step_output(step_id_toggle.clone(), cx);
                                    },
                                )),
                        ),
                );

            if !step.reason.trim().is_empty() {
                card = card.child(
                    div()
                        .text_size(sp(12.0))
                        .text_color(theme.text_secondary)
                        .child(format!("说明：{}", step.reason.trim())),
                );
            }

            if expanded {
                let output_body = if loading {
                    "正在加载输出…".to_owned()
                } else if let Some(d) = detail {
                    if !d.error.trim().is_empty() {
                        format!("错误：{}\n{}", d.error, d.output)
                    } else if d.output.trim().is_empty() {
                        "(该步骤无文本输出)".to_owned()
                    } else {
                        d.output.clone()
                    }
                } else {
                    "点击重新加载".to_owned()
                };
                card = card.child(
                    div()
                        .p(px(10.0))
                        .rounded(px(7.0))
                        .bg(theme.inset)
                        .border_1()
                        .border_color(theme.border)
                        .text_size(sp(12.0))
                        .line_height(sp(18.0))
                        .text_color(theme.text)
                        .child(output_body),
                );
            }
            list = list.child(card);
        }
        list.into_any_element()
    }

    fn render_answer_pane(
        &self,
        task: &super::client::TaskInfo,
        theme: &Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let tw = &self.team_workbench;
        let Some(answer) = task.answer.as_ref() else {
            return div()
                .p(px(14.0))
                .rounded(px(10.0))
                .bg(theme.raised)
                .border_1()
                .border_color(theme.border)
                .text_size(sp(12.5))
                .text_color(theme.text_secondary)
                .child(if task.unfinished > 0 {
                    "任务仍在执行中，完成后最终回答将显示在此处。"
                } else {
                    "尚无最终回答文本，请查看协作链路或事件流。"
                })
                .into_any_element();
        };

        let full_text = tw
            .job_outputs
            .get(&answer.id)
            .map(|d| d.output.clone())
            .filter(|s| !s.is_empty())
            .unwrap_or_else(|| answer.result.clone());
        let copy_payload = full_text.clone();
        let respondent = tw.member_name(&answer.member_id);

        div()
            .p(px(16.0))
            .rounded(px(10.0))
            .bg(theme.raised)
            .border_1()
            .border_color(theme.border)
            .flex()
            .flex_col()
            .gap(px(10.0))
            .child(
                div()
                    .flex()
                    .items_center()
                    .justify_between()
                    .child(
                        div()
                            .text_size(sp(12.5))
                            .font_weight(FontWeight::MEDIUM)
                            .text_color(theme.text_secondary)
                            .child(format!("回答节点：@{respondent} ({})", answer.profile)),
                    )
                    .child(df_button(
                        "team-copy-answer",
                        "复制全文",
                        copy_payload.is_empty(),
                        false,
                        *theme,
                        cx,
                        move |this, _, cx| {
                            cx.write_to_clipboard(ClipboardItem::new_string(copy_payload.clone()));
                            this.show_toast("已复制最终回答".to_owned());
                        },
                    )),
            )
            .child(
                div()
                    .text_size(sp(13.0))
                    .line_height(sp(20.0))
                    .text_color(theme.text)
                    .child(if full_text.trim().is_empty() {
                        "(空输出)".to_owned()
                    } else {
                        full_text
                    }),
            )
            .into_any_element()
    }

    fn render_events_pane(&self, theme: &Theme) -> AnyElement {
        let events = &self.team_workbench.task_events;
        if events.is_empty() {
            return div()
                .text_size(sp(12.5))
                .text_color(theme.text_tertiary)
                .child("暂无事件")
                .into_any_element();
        }
        let mut col = div().flex().flex_col().gap(px(6.0));
        for ev in events.iter().rev() {
            col = col.child(
                div()
                    .px(px(10.0))
                    .py(px(7.0))
                    .rounded(px(7.0))
                    .bg(theme.raised)
                    .border_1()
                    .border_color(theme.border)
                    .flex()
                    .items_center()
                    .justify_between()
                    .gap(px(8.0))
                    .child(
                        div()
                            .flex()
                            .items_center()
                            .gap(px(8.0))
                            .child(
                                div()
                                    .text_size(sp(11.5))
                                    .text_color(theme.text_tertiary)
                                    .child(format!("#{}", ev.seq)),
                            )
                            .child(
                                div()
                                    .text_size(sp(12.5))
                                    .font_weight(FontWeight::MEDIUM)
                                    .text_color(theme.text)
                                    .child(format!("{} · {}", ev.kind, ev.status)),
                            )
                            .child(
                                div()
                                    .text_size(sp(11.5))
                                    .text_color(theme.text_secondary)
                                    .child(ev.job_id.clone()),
                            ),
                    )
                    .child(
                        div()
                            .text_size(sp(11.5))
                            .text_color(theme.text_tertiary)
                            .child(ev.at.clone()),
                    ),
            );
        }
        col.into_any_element()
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
        let running = tw.running();
        let disabled = busy
            || if running {
                tw.work
                    .timeline
                    .last()
                    .is_some_and(|turn| turn.status == "cancelling")
            } else {
                tw.selected_team_id.is_none() || body.trim().is_empty() || parsed.is_err()
            };
        let team_name = tw.selected_team().map_or("团队", |team| team.name.as_str());
        let picking = !tw.work.picker.is_empty();
        let hint = match &parsed {
            Ok(ids) if !ids.is_empty() => ids
                .iter()
                .map(|id| tw.member_name(id))
                .collect::<Vec<_>>()
                .join("、"),
            Err(_) if picking => "选择成员".to_owned(),
            Err(message) if !body.trim().is_empty() => message.clone(),
            _ => "自动选择成员".to_owned(),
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
        ]);
        let action = if running {
            composer_stop_button("team-composer-stop", theme, false)
                .tooltip(Tooltip::text("停止任务"))
        } else {
            composer_send_button("team-composer-send", theme, !disabled)
                .tooltip(Tooltip::text("发送"))
        };
        let action = action.when(!disabled, |button| {
            button
                .tab_index(0)
                .focus_visible(|el| el.border_1().border_color(theme.accent))
                .on_click(cx.listener(move |this, _, _, cx| this.team_composer_action(running, cx)))
                .on_key_down(cx.listener(move |this, e: &KeyDownEvent, _, cx| {
                    if matches!(e.keystroke.key.as_str(), "enter" | "space") {
                        this.team_composer_action(running, cx);
                        cx.stop_propagation();
                    }
                }))
        });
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

    fn team_composer_action(&mut self, stop: bool, cx: &mut Context<Self>) {
        let tw = &self.team_workbench;
        if tw.busy() || stop != tw.running() {
            return;
        }
        if !stop {
            self.team_submit_composer(cx);
        } else if let Some(turn) = tw.work.timeline.last() {
            if turn.id.is_empty() {
                if let Some(root) = tw.selected_task_root.clone() {
                    self.team_cancel_task(root, cx);
                }
            } else if turn.status != "cancelling" {
                self.control_team_turn("stop", turn.id.clone(), 0, 0, cx);
            }
        }
    }

    pub(in super::super) fn render_thread_dialog(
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
                "删除团队任务？"
            } else {
                "重命名团队任务"
            });
        if *delete {
            card = card.child(
                div()
                    .text_color(theme.text_secondary)
                    .text_size(sp(13.))
                    .child(format!(
                        "将永久删除「{}」的全部对话、执行步骤和输出记录。",
                        thread.title
                    )),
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
                        "取消",
                        tw.busy(),
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            this.team_workbench.work.dialog = None;
                            cx.notify();
                        },
                    )
                    .track_focus(&tw.work.cancel_focus),
                )
                .child(df_button(
                    "team-dialog-confirm",
                    if *delete { "确认删除" } else { "保存" },
                    tw.busy(),
                    true,
                    theme,
                    cx,
                    |this, _, cx| this.confirm_thread_dialog(cx),
                )),
        );
        Some(
            div()
                .id("team-thread-dialog")
                .absolute()
                .inset_0()
                .occlude()
                .bg(hsla(0., 0., 0., 0.48))
                .flex()
                .items_center()
                .justify_center()
                .capture_action(cx.listener(|this, _: &crate::input::Clear, _, cx| {
                    this.team_workbench.work.dialog = None;
                    cx.stop_propagation();
                    cx.notify();
                }))
                .capture_key_down(cx.listener(|this, event: &KeyDownEvent, _, cx| {
                    if event.keystroke.key == "escape" {
                        this.team_workbench.work.dialog = None;
                        cx.stop_propagation();
                        cx.notify();
                    }
                }))
                .child(card)
                .into_any_element(),
        )
    }

    fn render_team_dropdown(&self, theme: &Theme, cx: &mut Context<Self>) -> AnyElement {
        let tw = &self.team_workbench;
        let mut menu = div()
            .id("team-dropdown-popover")
            .w(px(260.0))
            .p(px(6.0))
            .rounded(px(10.0))
            .bg(theme.raised)
            .border_1()
            .border_color(theme.border_strong)
            .flex()
            .flex_col()
            .gap(px(4.0))
            .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation());

        if tw.teams.is_empty() {
            menu = menu.child(
                div()
                    .px(px(8.0))
                    .py(px(6.0))
                    .text_size(sp(12.0))
                    .text_color(theme.text_tertiary)
                    .child("暂无团队"),
            );
        } else {
            for (idx, team) in tw.teams.iter().enumerate() {
                let selected = tw.selected_team_id.as_deref() == Some(team.id.as_str());
                let tid = team.id.clone();
                menu = menu.child(
                    div()
                        .id(SharedString::from(format!("team-dropdown-item-{idx}")))
                        .px(px(8.0))
                        .py(px(6.0))
                        .rounded(px(6.0))
                        .bg(if selected {
                            theme.sidebar_item_background
                        } else {
                            gpui::transparent_black()
                        })
                        .hover(|el| el.bg(theme.overlay))
                        .cursor_default()
                        .flex()
                        .items_center()
                        .justify_between()
                        .child(
                            div()
                                .text_size(sp(12.5))
                                .font_weight(FontWeight::MEDIUM)
                                .text_color(theme.text)
                                .child(team.name.clone()),
                        )
                        .when(selected, |row| {
                            row.child(icon("icons/check.svg", 13.0, theme.accent))
                        })
                        .on_click(cx.listener(move |this, _, _, cx| {
                            this.team_select_team(tid.clone(), cx);
                        })),
                );
            }
        }

        if tw.selected_team_id.is_some() {
            menu = menu.child(
                div()
                    .pt(px(4.0))
                    .border_t_1()
                    .border_color(theme.border)
                    .flex()
                    .items_center()
                    .justify_between()
                    .child(df_button(
                        "team-dropdown-create",
                        "+ 新建团队",
                        false,
                        false,
                        *theme,
                        cx,
                        |this, window, cx| this.team_open_create_modal(window, cx),
                    ))
                    .child(df_button(
                        "team-dropdown-delete",
                        "删除当前团队",
                        tw.busy(),
                        false,
                        *theme,
                        cx,
                        |this, _, cx| this.team_delete_selected_team(cx),
                    )),
            );
        }

        div()
            .id("team-dropdown-backdrop")
            .absolute()
            .inset_0()
            .on_click(cx.listener(|this, _, _, cx| {
                this.team_workbench.team_dropdown_open = false;
                cx.notify();
            }))
            .child(div().pt(px(4.0)).pl(px(14.0)).child(menu))
            .into_any_element()
    }

    fn render_config_drawer(&self, theme: &Theme, cx: &mut Context<Self>) -> AnyElement {
        let tw = &self.team_workbench;
        let busy = tw.busy();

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
                    format!("{name} (远程)")
                } else {
                    format!("{name} (本地)")
                },
                false,
                selected,
                *theme,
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

        let drawer = div()
            .id("team-config-drawer-panel")
            .w(px(520.0))
            .h_full()
            .bg(theme.surface)
            .border_l_1()
            .border_color(theme.border_strong)
            .flex()
            .flex_col()
            .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
            .child(
                div()
                    .px(px(18.0))
                    .py(px(14.0))
                    .border_b_1()
                    .border_color(theme.border)
                    .flex()
                    .items_center()
                    .justify_between()
                    .child(
                        div()
                            .flex()
                            .flex_col()
                            .gap(px(2.0))
                            .child(
                                div()
                                    .text_size(sp(14.5))
                                    .font_weight(FontWeight::SEMIBOLD)
                                    .text_color(theme.text)
                                    .child("节点与远程主机配置"),
                            )
                            .child(
                                div()
                                    .text_size(sp(11.5))
                                    .text_color(theme.text_tertiary)
                                    .child(format!(
                                        "{} · Token 存于 {}",
                                        tw.paths.config_path.display(),
                                        tw.paths.tokens_path.display()
                                    )),
                            ),
                    )
                    .child(df_button(
                        "team-cfg-close",
                        "关闭",
                        false,
                        false,
                        *theme,
                        cx,
                        |this, _, cx| {
                            this.team_workbench.config_drawer_open = false;
                            cx.notify();
                        },
                    )),
            )
            .child(
                div()
                    .id("team-config-drawer-scroll")
                    .flex_1()
                    .min_h_0()
                    .overflow_y_scroll()
                    .track_scroll(&tw.drawer_scroll)
                    .p(px(18.0))
                    .flex()
                    .flex_col()
                    .gap(px(14.0))
                    .child(
                        section_card(theme, "全局协调器与 MCP 回调监听")
                            .child(labeled_field("HTTP MCP 监听地址 (mcp_listen)", tw.cfg_mcp_listen.clone(), theme))
                            .child(labeled_field("跨主机回调地址 (mcp_url，远程主机可访问)", tw.cfg_mcp_url.clone(), theme))
                            .child(labeled_field("最大并行成员作业数 (max_active)", tw.cfg_max_active.clone(), theme)),
                    )
                    .child(
                        section_card(theme, "节点列表 (Profiles)")
                            .child(profile_tabs)
                            .child(
                                div()
                                    .flex()
                                    .flex_wrap()
                                    .gap(px(6.0))
                                    .child(df_button(
                                        "team-cfg-new-local",
                                        "+ 新增本地节点",
                                        false,
                                        false,
                                        *theme,
                                        cx,
                                        |this, _, cx| this.team_start_new_profile(false, cx),
                                    ))
                                    .child(df_button(
                                        "team-cfg-new-remote",
                                        "+ 新增远程节点",
                                        false,
                                        false,
                                        *theme,
                                        cx,
                                        |this, _, cx| this.team_start_new_profile(true, cx),
                                    ))
                                    .when_some(tw.selected_profile_name.clone(), |row, sel| {
                                        row.child(df_button(
                                            "team-cfg-delete-profile",
                                            "删除所选节点",
                                            tw.config_doc.profiles.len() <= 1,
                                            false,
                                            *theme,
                                            cx,
                                            move |this, _, cx| this.team_delete_profile(&sel, cx),
                                        ))
                                    }),
                            ),
                    )
                    .child(
                        section_card(theme, "当前节点详情")
                            .child(
                                div()
                                    .flex()
                                    .items_center()
                                    .gap(px(6.0))
                                    .child(df_button(
                                        "team-cfg-mode-local",
                                        "本地 Daemon",
                                        false,
                                        !tw.profile_mode_remote,
                                        *theme,
                                        cx,
                                        |this, _, cx| {
                                            this.team_workbench.profile_mode_remote = false;
                                            cx.notify();
                                        },
                                    ))
                                    .child(df_button(
                                        "team-cfg-mode-remote",
                                        "远程 Gateway",
                                        false,
                                        tw.profile_mode_remote,
                                        *theme,
                                        cx,
                                        |this, _, cx| {
                                            this.team_workbench.profile_mode_remote = true;
                                            cx.notify();
                                        },
                                    )),
                            )
                            .child(labeled_field("节点名称 (profile key)", tw.prof_name.clone(), theme))
                            .child(labeled_field("节点描述", tw.prof_desc.clone(), theme))
                            .when(!tw.profile_mode_remote, |card| {
                                card.child(labeled_field("工作目录 (workspace)", tw.prof_workspace.clone(), theme))
                                    .child(labeled_field("desktop_root (可选)", tw.prof_desktop_root.clone(), theme))
                                    .child(labeled_field("bridge 路径 (可选)", tw.prof_bridge.clone(), theme))
                            })
                            .when(tw.profile_mode_remote, |card| {
                                card.child(labeled_field("远程 Gateway URL (remote_url)", tw.prof_remote_url.clone(), theme))
                                    .child(labeled_field("Token 环境变量名 (token_env)", tw.prof_token_env.clone(), theme))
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
                                                            .child("Bearer Token 值（加密/分离保存于 tokens.json）"),
                                                    )
                                                    .child(df_button(
                                                        "team-cfg-toggle-token",
                                                        if tw.token_revealed { "隐藏" } else { "显示" },
                                                        false,
                                                        false,
                                                        *theme,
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
                                            .child(render_input_frame(tw.prof_token_value.clone(), theme)),
                                    )
                                    .child(labeled_field("覆盖节点回调 mcp_url (可选)", tw.prof_mcp_url.clone(), theme))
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
                                                            .child("远端主机启动命令（含 MCP 白名单前缀）"),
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
                                                                *theme,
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
                                                                *theme,
                                                                cx,
                                                                |this, _, cx| {
                                                                    this.team_workbench.command_shell =
                                                                        CommandShell::Bash;
                                                                    cx.notify();
                                                                },
                                                            ))
                                                            .child(df_button(
                                                                "team-cfg-copy-cmd",
                                                                "复制",
                                                                false,
                                                                false,
                                                                *theme,
                                                                cx,
                                                                move |this, _, cx| {
                                                                    cx.write_to_clipboard(ClipboardItem::new_string(copy_cmd.clone()));
                                                                    this.show_toast("已复制远程启动命令".to_owned());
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
                                            .child("默认权限："),
                                    )
                                     .flex_wrap().children(["ask", "allow_always", "deny"].into_iter().map(
                                        |perm| {
                                            let selected = tw.prof_permission == perm;
                                            df_button(
                                                SharedString::from(format!("team-cfg-perm-{perm}")),
                                                match perm {
                                                    "ask"=>"每次询问 · ask",
                                                    "allow_always"=>"始终允许 · allow_always",
                                                    _=>"禁止 · deny",
                                                },
                                                false,
                                                selected,
                                                *theme,
                                                cx,
                                                move |this, _, cx| {
                                                    this.team_workbench.prof_permission =
                                                        perm.to_owned();
                                                    cx.notify();
                                                },
                                            )
                                        },
                                    )),
                            ),
                    )
                    .child(div().text_size(sp(11.5)).text_color(theme.text_tertiary)
                        .child("始终允许仅对当前步骤明确授权的本地文件生效。远程成员和转交的子任务只读。"))
                    .when(!tw.serve_logs.is_empty(), |scroll| {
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
                        scroll.child(
                            section_card(theme, "最近协调器日志").child(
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
                    }),
            )
            .child(
                div()
                    .px(px(18.0))
                    .py(px(12.0))
                    .border_t_1()
                    .border_color(theme.border)
                    .flex()
                    .items_center()
                    .justify_end()
                    .gap(px(8.0))
                    .child(df_button(
                        "team-cfg-save",
                        "仅保存并校验",
                        busy,
                        false,
                        *theme,
                        cx,
                        |this, _, cx| this.team_save_config(false, cx),
                    ))
                    .child(df_button(
                        "team-cfg-save-restart",
                        "保存并重启协调器",
                        busy,
                        true,
                        *theme,
                        cx,
                        |this, _, cx| this.team_save_config(true, cx),
                    )),
            );

        div()
            .id("team-config-drawer-backdrop")
            .absolute()
            .inset_0()
            .bg(hsla(0.0, 0.0, 0.0, 0.35))
            .flex()
            .justify_end()
            .on_click(cx.listener(|this, _, _, cx| {
                this.team_workbench.config_drawer_open = false;
                cx.notify();
            }))
            .child(drawer)
            .into_any_element()
    }

    fn render_create_team_modal(&self, theme: &Theme, cx: &mut Context<Self>) -> AnyElement {
        let tw = &self.team_workbench;
        let busy = tw.busy();

        let modal = div()
            .id("team-create-modal-card")
            .w(px(440.0))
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
                    .child("新建协同团队"),
            )
            .child(labeled_field("团队名称", tw.modal_team_name.clone(), theme))
            .child(labeled_field("协作目标", tw.modal_team_goal.clone(), theme))
            .child(labeled_field(
                "初始成员（逗号分隔 名称=节点名[:说明]）",
                tw.modal_team_members.clone(),
                theme,
            ))
            .when(!tw.profiles.is_empty(), |card| {
                let mut chips = div().flex().flex_wrap().gap(px(4.0));
                for (idx, prof) in tw.profiles.iter().enumerate() {
                    let pname = prof.name.clone();
                    chips = chips.child(df_button(
                        SharedString::from(format!("team-modal-append-prof-{idx}")),
                        format!("+ 追加 ={pname}"),
                        false,
                        false,
                        *theme,
                        cx,
                        move |this, _, cx| {
                            let current = this
                                .team_workbench
                                .modal_team_members
                                .read(cx)
                                .content()
                                .trim()
                                .to_owned();
                            let entry = format!("{pname}={pname}");
                            let next = if current.is_empty() {
                                entry
                            } else {
                                format!("{current}, {entry}")
                            };
                            this.team_workbench
                                .modal_team_members
                                .update(cx, |i, cx| i.set_content(next, cx));
                            cx.notify();
                        },
                    ));
                }
                card.child(chips)
            })
            .child(
                div()
                    .flex()
                    .items_center()
                    .justify_end()
                    .gap(px(8.0))
                    .child(df_button(
                        "team-create-cancel",
                        "取消",
                        false,
                        false,
                        *theme,
                        cx,
                        |this, _, cx| {
                            this.team_workbench.create_team_open = false;
                            cx.notify();
                        },
                    ))
                    .child(df_button(
                        "team-create-submit",
                        "创建团队",
                        busy,
                        true,
                        *theme,
                        cx,
                        |this, _, cx| this.team_create_team(cx),
                    )),
            );

        div()
            .id("team-create-modal-backdrop")
            .absolute()
            .inset_0()
            .bg(hsla(0.0, 0.0, 0.0, 0.35))
            .flex()
            .items_center()
            .justify_center()
            .on_click(cx.listener(|this, _, _, cx| {
                this.team_workbench.create_team_open = false;
                cx.notify();
            }))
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
                    format!("{} (本地)", prof.name)
                } else {
                    format!("{} (远程)", prof.name)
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
                    .child("添加团队成员"),
            )
            .child(labeled_field(
                "成员名称",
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
                            .child("绑定运行节点 (Profile)"),
                    )
                    .child(profile_buttons),
            )
            .child(labeled_field(
                "职责说明 (可选)",
                tw.modal_member_desc.clone(),
                theme,
            ))
            .child(
                div()
                    .flex()
                    .items_center()
                    .justify_end()
                    .gap(px(8.0))
                    .child(df_button(
                        "team-add-member-cancel",
                        "取消",
                        false,
                        false,
                        *theme,
                        cx,
                        |this, _, cx| {
                            this.team_workbench.add_member_open = false;
                            cx.notify();
                        },
                    ))
                    .child(df_button(
                        "team-add-member-submit",
                        "确认添加",
                        busy,
                        true,
                        *theme,
                        cx,
                        |this, _, cx| this.team_add_member(cx),
                    )),
            );

        div()
            .id("team-add-member-modal-backdrop")
            .absolute()
            .inset_0()
            .bg(hsla(0.0, 0.0, 0.0, 0.35))
            .flex()
            .items_center()
            .justify_center()
            .on_click(cx.listener(|this, _, _, cx| {
                this.team_workbench.add_member_open = false;
                cx.notify();
            }))
            .child(modal)
            .into_any_element()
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
        "completed" => "已完成",
        "running" | "in_progress" => "执行中",
        "pending" => "等待上一步",
        "queued" => "排队中",
        "skipped" => "已跳过",
        "paused" => "已暂停",
        "cancelling" => "取消中",
        "needs_reply" => "等待回复",
        "waiting_input" | "waiting_approval" => "等待审批",
        "blocked" => "受阻",
        "failed" => "失败",
        "cancelled" => "已取消",
        _ => "进行中",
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
