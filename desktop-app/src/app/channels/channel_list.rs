//! Installed channel overview. Filter and dispatch by instance, not by plugin type.
use super::*;

const ROW_HEIGHT: f32 = 66.;
const COMPACT_HEIGHT: f32 = 88.;
const MAX_ROWS: usize = 7;
const NAV: SettingsButtonStyle = SettingsButtonStyle::ModelNavigation { selected: false };

pub(super) struct ChannelList {
    filter: Entity<TextInput>,
    visible: Vec<usize>,
    cursor: usize,
    viewport: ListState,
    scrollbar: Rc<ScrollbarState>,
    pub(super) focus: FocusHandle,
}

impl ChannelList {
    pub(super) fn new(window: &mut Window, cx: &mut App) -> Self {
        Self {
            filter: cx.new(|cx| {
                TextInput::new(window, cx)
                    .tab_stop(0)
                    .clear_on_escape()
                    .localized_placeholder("deerflow.channels.search")
            }),
            visible: Vec::new(),
            cursor: 0,
            viewport: ListState::new(0, ListAlignment::Top, px(ROW_HEIGHT * 2.)),
            scrollbar: ScrollbarState::new(),
            focus: cx.focus_handle(),
        }
    }

    pub(super) fn observe(&self, cx: &mut Context<Waku>) {
        cx.subscribe(&self.filter, |this, _, event: &InputEvent, cx| {
            if matches!(event, InputEvent::Edited) {
                let s = &mut this.channel_settings;
                s.list.cursor = 0;
                s.list.refresh(&s.items, cx);
                s.list.viewport.scroll_to(ListOffset::default());
                cx.notify();
            }
        })
        .detach();
    }

    pub(super) fn refresh(&mut self, items: &[Value], cx: &App) {
        let query = self.filter.read(cx).content().trim().to_lowercase();
        self.visible = items
            .iter()
            .enumerate()
            .filter_map(|(i, item)| matches_query(item, &query).then_some(i))
            .collect();
        self.cursor = self.cursor.min(self.visible.len().saturating_sub(1));
        if self.visible.len() != self.viewport.item_count() {
            self.viewport.reset(self.visible.len());
        }
    }

    pub(super) fn select(&mut self, items: &[Value], id: &str) {
        if let Some(pos) = self.visible.iter().position(|&i| items[i]["id"] == id) {
            self.cursor = pos;
        }
    }
}

impl ChannelSettings {
    pub(super) fn update_items(&mut self, next: &[Value], cx: &App) -> bool {
        let changed = self.items.len() != next.len()
            || self
                .items
                .iter()
                .zip(next)
                .any(|(a, b)| channel_view_changed(a, b));
        let revised = self
            .items
            .iter()
            .zip(next)
            .any(|(a, b)| a["revision"] != b["revision"]);
        if changed || revised {
            self.items = next.to_vec();
            self.list.refresh(&self.items, cx);
        }
        changed
    }
}

fn matches_query(item: &Value, q: &str) -> bool {
    q.is_empty()
        || name(item).to_lowercase().contains(q)
        || [
            &item["id"],
            &item["descriptor"]["id"],
            &item["descriptor"]["name"],
            &item["workspace"],
        ]
        .iter()
        .filter_map(|v| v.as_str())
        .any(|v| v.to_lowercase().contains(q))
}

// Keep the drive and the useful end of long paths, as in the Team node list.
// Filtering and the tooltip use the full path, including remote separators.
pub(super) fn display_workspace(path: &str) -> String {
    if path.chars().count() > 40 {
        let normalized = path.replace('\\', "/");
        let parts: Vec<_> = normalized.split('/').collect();
        if parts.len() > 4 {
            return format!("{}/…/{}", parts[0], parts[parts.len() - 3..].join("/"));
        }
    }
    path.to_owned()
}

pub(super) fn name(item: &Value) -> &str {
    let id = item["id"].as_str().unwrap_or_default();
    match id {
        "feishu" => crate::i18n::label("deerflow.channels.feishu"),
        "wechat" => crate::i18n::label("deerflow.channels.wechat"),
        _ => item["descriptor"]["name"]
            .as_str()
            .filter(|name| !name.is_empty())
            .unwrap_or(id),
    }
}

pub(super) fn policy(item: &Value) -> &'static str {
    if item["bound"] != true {
        return "—";
    }
    item["approval"]
        .as_str()
        .and_then(RuntimeMode::from_deerflow_approval)
        .map(crate::app::deerflow_approval::mode_label)
        .unwrap_or("—")
}

pub(super) fn binding(item: &Value) -> &'static str {
    if item["bound"] == true {
        crate::i18n::label("deerflow.channels.linked")
    } else if item["enabled"] == true
        && item["authenticated"] == true
        && item["descriptor"]["id"] == "feishu"
    {
        crate::i18n::label("deerflow.channels.to_pair")
    } else {
        crate::i18n::label("deerflow.channels.unlinked")
    }
}

pub(super) fn connection(item: &Value, theme: Theme) -> Div {
    let phase = item["phase"].as_str().unwrap_or_default();
    let (text, color) = if item["enabled"] != true {
        let unused = item["workspace"].as_str().unwrap_or_default().is_empty()
            && item["authenticated"] != true;
        (
            if unused {
                crate::i18n::label("deerflow.channels.unconfigured")
            } else {
                phase_label("disabled")
            },
            theme.text_tertiary,
        )
    } else if phase == "login_pending" {
        (phase_label(phase), theme.warning)
    } else if phase == "error" || item["error"].as_str().is_some_and(|s| !s.is_empty()) {
        (phase_label("error"), theme.danger)
    } else if item["descriptor"]["id"] == "feishu"
        && (item["bound"] != true || item["connected"] != true)
    {
        (
            feishu_connection_label(item),
            if item["connected"] == true {
                theme.success
            } else {
                theme.warning
            },
        )
    } else {
        (
            phase_label(phase),
            if phase == "connected" {
                theme.success
            } else {
                theme.warning
            },
        )
    };
    div()
        .flex()
        .items_center()
        .min_w_0()
        .gap(px(7.))
        .text_size(sp(12.5))
        .child(div().flex_none().size(px(7.)).rounded_full().bg(color))
        .child(
            div()
                .min_w_0()
                .truncate()
                .text_color(theme.text)
                .child(text),
        )
}

pub(super) fn panel(theme: Theme) -> Div {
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

pub(super) fn tag(theme: Theme, text: impl IntoElement) -> Div {
    div()
        .flex_none()
        .px(px(6.))
        .py(px(2.))
        .rounded(px(5.))
        .bg(theme.overlay)
        .text_size(sp(11.5))
        .text_color(theme.text_secondary)
        .child(text)
}

fn columns(identity: Div, status: Div, permission: Div, actions: Div) -> Div {
    div()
        .w_full()
        .flex()
        .items_center()
        .gap(px(10.))
        .pr(px(9.))
        .child(identity.flex_1().min_w_0())
        .child(status.flex_none().w(px(113.)))
        .child(permission.flex_none().w(px(110.)))
        .child(
            actions
                .flex_none()
                .w(px(142.))
                .flex()
                .items_center()
                .justify_center()
                .gap(px(4.)),
        )
}

fn overview(
    s: &ChannelSettings,
    theme: Theme,
    compact: bool,
    refresh: impl IntoElement,
    viewport: Stateful<Div>,
    cx: &App,
) -> Div {
    let search = || {
        TextField::new("channel-search", s.list.filter.clone())
            .icon("icons/search.svg", 14.)
            .debug_selector(|| "channel-filter".into())
    };
    let show_filter = s.items.len() > 1 || !s.list.filter.read(cx).content().is_empty();
    let toolbar = div()
        .flex_none()
        .flex()
        .items_center()
        .gap(px(9.))
        .child(
            div()
                .text_size(sp(15.))
                .font_weight(FontWeight::SEMIBOLD)
                .child(crate::i18n::label("deerflow.channels.list")),
        )
        .child(tag(theme, s.items.len().to_string()))
        .child(div().flex_1())
        .when(show_filter && !compact, |bar| {
            bar.child(search().w(px(202.)))
        })
        .child(refresh);
    let card = panel(theme)
        .debug_selector(|| "channel-card".into())
        .child(toolbar)
        .when(show_filter && compact, |el| el.child(search().w_full()));
    if s.list.visible.is_empty() {
        let text = if !s.items.is_empty() {
            crate::i18n::label("deerflow.channels.no_matches")
        } else if s.busy() {
            crate::i18n::label("deerflow.channels.loading")
        } else if s.error.is_some() || s.poll_error.is_some() {
            crate::i18n::label("deerflow.channels.update_failed")
        } else {
            crate::i18n::label("deerflow.channels.empty")
        };
        return card.child(
            div()
                .py(px(18.))
                .text_size(sp(13.))
                .text_color(theme.text_secondary)
                .child(text),
        );
    }
    let row_height = if compact { COMPACT_HEIGHT } else { ROW_HEIGHT };
    let mut table = div().flex_none().flex().flex_col();
    if !compact {
        table = table.child(
            columns(
                div().child(crate::i18n::label("deerflow.channels.location")),
                div().child(crate::i18n::label("deerflow.channels.status")),
                div().child(crate::i18n::label("deerflow.channels.policy")),
                div().child(crate::i18n::label("deerflow.channels.actions")),
            )
            .debug_selector(|| "channel-headings".into())
            .pb(px(6.))
            .flex_none()
            .text_size(sp(12.))
            .text_color(theme.text_secondary)
            .border_b_1()
            .border_color(theme.border),
        );
    }
    card.child(
        table.child(
            viewport
                .relative()
                .w_full()
                .flex_none()
                .debug_selector(|| "channel-viewport".into())
                .h(px(row_height * s.list.visible.len().min(MAX_ROWS) as f32))
                .child(scrollbar::vertical(&s.list.viewport, &s.list.scrollbar)),
        ),
    )
}

impl Waku {
    pub(super) fn render_channel_list(
        &self,
        theme: Theme,
        compact: bool,
        cx: &mut Context<Self>,
    ) -> Div {
        let s = &self.channel_settings;
        let owner = cx.entity().downgrade();
        let settings_focus = self.settings_focus.clone();
        let viewport = div()
            .id("channel-rows")
            .track_focus(&s.list.focus)
            .tab_index(0)
            .on_any_mouse_down(move |_, window, cx| {
                if !window.default_prevented() {
                    window.focus(&settings_focus, cx);
                    window.prevent_default();
                }
            })
            .on_key_down(cx.listener(Self::channel_list_key))
            .child(
                list(s.list.viewport.clone(), move |pos, window, cx| {
                    owner
                        .upgrade()
                        .map(|e| {
                            e.update(cx, |this, cx| {
                                this.render_channel_row(pos, compact, theme, window, cx)
                            })
                        })
                        .unwrap_or_else(|| div().into_any_element())
                })
                .size_full(),
            );
        let refresh = df_button(
            "channel-refresh",
            div()
                .flex()
                .items_center()
                .gap(px(6.))
                .child(icon("icons/rotate-cw.svg", 14., theme.text))
                .child(crate::i18n::label("deerflow.channels.refresh")),
            s.busy(),
            SettingsButtonStyle::ModelEmphasis,
            theme,
            cx,
            |this, _, cx| this.channel_request(json!({"operation":"channel.list"}), cx),
        )
        .h(px(31.));
        overview(s, theme, compact, refresh, viewport, cx)
    }

    fn channel_list_key(
        &mut self,
        event: &KeyDownEvent,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        let s = &mut self.channel_settings;
        if s.busy()
            || !s.list.focus.is_focused(window)
            || event.keystroke.modifiers.modified()
            || s.list.visible.is_empty()
        {
            return;
        }
        let last = s.list.visible.len() - 1;
        match event.keystroke.key.as_str() {
            "up" => s.list.cursor = s.list.cursor.saturating_sub(1),
            "down" => s.list.cursor = (s.list.cursor + 1).min(last),
            "home" => s.list.cursor = 0,
            "end" => s.list.cursor = last,
            "enter" | "space" => {
                let id = s.items[s.list.visible[s.list.cursor]]["id"]
                    .as_str()
                    .unwrap_or_default()
                    .to_owned();
                self.open_channel(&id, ChannelPage::Editor, false, window, cx);
                cx.stop_propagation();
                return;
            }
            _ => return,
        }
        s.list.viewport.scroll_to_reveal_item(s.list.cursor);
        cx.stop_propagation();
        cx.notify();
    }

    fn render_channel_row(
        &self,
        pos: usize,
        compact: bool,
        theme: Theme,
        window: &Window,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let s = &self.channel_settings;
        let Some(item) = s.list.visible.get(pos).and_then(|&i| s.items.get(i)) else {
            return div().into_any_element();
        };
        let id = item["id"].as_str().unwrap_or_default();
        let feishu = item["descriptor"]["id"] == "feishu";
        let mark = match item["descriptor"]["id"].as_str() {
            Some("feishu") => "icons/channel-feishu.svg",
            Some("wechat") => "icons/channel-wechat.svg",
            _ => "icons/server.svg",
        };
        let go = |page, review| {
            let id = id.to_owned();
            move |this: &mut Waku, window: &mut Window, cx: &mut Context<Waku>| {
                this.open_channel(&id, page, review, window, cx)
            }
        };
        let path = item["workspace"]
            .as_str()
            .filter(|s| !s.is_empty())
            .unwrap_or(crate::i18n::label("deerflow.channels.no_workspace"));
        let mut title = div()
            .min_w_0()
            .flex()
            .items_center()
            .gap(px(7.))
            .child(
                div()
                    .min_w_0()
                    .truncate()
                    .text_size(sp(14.))
                    .font_weight(FontWeight::SEMIBOLD)
                    .child(name(item).to_owned()),
            )
            .child(tag(theme, binding(item)));
        if let Some(count) = item["unknown"].as_u64().filter(|n| feishu && *n > 0) {
            title = title.child(
                df_button(
                    SharedString::from(format!("channel-review-link-{id}")),
                    tr!("deerflow.channels.to_review", count = count),
                    s.busy(),
                    NAV,
                    theme,
                    cx,
                    go(ChannelPage::Conversations, true),
                )
                .debug_selector(|| format!("channel-review-link-{id}"))
                .text_size(sp(11.5))
                .text_color(theme.accent)
                .h(px(22.))
                .px(px(2.)),
            );
        }
        let details = div()
            .flex_1()
            .min_w_0()
            .flex()
            .flex_col()
            .gap(px(3.))
            .child(title)
            .child(
                div()
                    .id(("channel-path", pos))
                    .min_w_0()
                    .truncate()
                    .text_size(sp(12.))
                    .text_color(theme.text_secondary)
                    .tooltip(Tooltip::text(path.to_owned()))
                    .child(display_workspace(path)),
            );
        let identity = div()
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
                        .child(icon(mark, 18., theme.text_secondary)),
                )
            })
            .child(details);
        let permission = div()
            .text_size(sp(12.5))
            .truncate()
            .text_color(
                if item["approval"] == "full_access" && item["bound"] == true {
                    theme.accent
                } else {
                    theme.text_secondary
                },
            )
            .child(policy(item));
        let actions = div()
            .flex()
            .items_center()
            .gap(px(4.))
            .child(
                df_button(
                    SharedString::from(format!("channel-configure-{id}")),
                    crate::i18n::label("deerflow.channels.configure"),
                    s.busy(),
                    false,
                    theme,
                    cx,
                    go(ChannelPage::Editor, false),
                )
                .debug_selector(|| format!("channel-configure-{id}")),
            )
            .child(
                df_button(
                    SharedString::from(format!("channel-chats-{id}")),
                    crate::i18n::label("deerflow.channels.chats"),
                    s.busy(),
                    NAV,
                    theme,
                    cx,
                    go(ChannelPage::Conversations, false),
                )
                .debug_selector(|| format!("channel-chats-{id}")),
            );
        let row = if compact {
            div()
                .w_full()
                .h(px(COMPACT_HEIGHT))
                .flex()
                .items_center()
                .gap(px(6.))
                .pr(px(8.))
                .child(
                    div()
                        .min_w_0()
                        .flex_1()
                        .flex()
                        .flex_col()
                        .gap(px(3.))
                        .child(identity)
                        .child(
                            div()
                                .flex()
                                .items_center()
                                .gap(px(8.))
                                .child(connection(item, theme))
                                .child(permission.min_w_0()),
                        ),
                )
                .child(actions.flex_none())
        } else {
            columns(identity, connection(item, theme), permission, actions).h(px(ROW_HEIGHT))
        };
        row.when(pos > 0 || compact, |el| {
            el.border_t_1().border_color(theme.border)
        })
        .when(
            window.last_input_was_keyboard()
                && s.list.focus.is_focused(window)
                && s.list.cursor == pos,
            |el| el.bg(theme.overlay).border_b_1().border_color(theme.accent),
        )
        .into_any_element()
    }
}
