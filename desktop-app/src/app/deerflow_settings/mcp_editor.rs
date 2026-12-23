//! Native MCP server list and connection editor. Only the open editor owns form slots.
use super::*;

const ROW_HEIGHT: f32 = 56.0;
const PAIR_PAGE: usize = 10;
const TRANSPORTS: [&str; 3] = ["stdio", "http", "sse"];

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Page {
    List,
    Add,
    New(usize),
    Edit(usize),
    Json,
}

struct ServerRow {
    // Position in the draft, independent of filtering and scroll position.
    index: usize,
    modified: bool,
}

pub(super) struct Editor {
    page: Page,
    pair_page: usize,
    confirm_remove: Option<usize>,
    filter: Entity<TextInput>,
    rows: Vec<ServerRow>,
    list: ListState,
    scrollbar: Rc<ScrollbarState>,
    focus: FocusHandle,
    cursor: usize,
}

impl Editor {
    pub(super) fn new(window: &mut Window, cx: &mut App) -> Self {
        Self {
            page: Page::List,
            pair_page: 0,
            confirm_remove: None,
            filter: cx.new(|cx| {
                TextInput::new(window, cx)
                    .tab_stop(0)
                    .localized_placeholder("deerflow.mcp.filter")
            }),
            rows: Vec::new(),
            list: ListState::new(0, ListAlignment::Top, px(ROW_HEIGHT * 2.0))
                .with_uniform_item_height(px(ROW_HEIGHT)),
            scrollbar: ScrollbarState::new(),
            focus: cx.focus_handle(),
            cursor: 0,
        }
    }

    pub(super) fn show_list(&mut self) {
        self.page = Page::List;
        self.pair_page = 0;
        self.confirm_remove = None;
    }

    pub(super) fn reveal_path(&mut self, path: &str) {
        self.show_list();
        if let Some(index) = path.split('/').nth(2).and_then(|s| s.parse().ok()) {
            self.page = Page::Edit(index);
            self.pair_page = path
                .split('/')
                .nth(4)
                .and_then(|s| s.parse::<usize>().ok())
                .unwrap_or_default()
                / PAIR_PAGE;
        }
    }

    fn editing(&self) -> Option<usize> {
        match self.page {
            Page::New(i) | Page::Edit(i) => Some(i),
            _ => None,
        }
    }

    pub(super) fn sync(&mut self, doc: &Value, saved: Option<&Value>, cx: &App) {
        let servers = servers(doc);
        if let Some(i) = self.editing() {
            if let Some(server) = servers.get(i) {
                let len = entries(server).len();
                self.pair_page = self.pair_page.min(len.saturating_sub(1) / PAIR_PAGE);
                return;
            }
            self.show_list();
        }
        if self.page != Page::List {
            return;
        }
        self.confirm_remove = None;
        self.rows = filter_servers(servers, saved, self.filter.read(cx).content());
        self.cursor = self.cursor.min(self.rows.len().saturating_sub(1));
        if self.list.item_count() != self.rows.len() {
            self.list
                .reset_with_uniform_height(self.rows.len(), px(ROW_HEIGHT));
            if self.cursor > 0 {
                self.list.scroll_to_reveal_item(self.cursor);
            }
        }
    }
}

fn servers(doc: &Value) -> &[Value] {
    doc["client_mcp_servers"]
        .as_array()
        .map(Vec::as_slice)
        .unwrap_or_default()
}

fn name(server: &Value) -> &str {
    server["name"]
        .as_str()
        .filter(|s| !s.is_empty())
        .unwrap_or_else(|| crate::i18n::label("deerflow.mcp.untitled"))
}

fn transport(server: &Value) -> &str {
    server["type"].as_str().unwrap_or("stdio")
}

fn transport_label(kind: &str) -> &'static str {
    match kind {
        "stdio" => crate::i18n::label("deerflow.mcp.stdio"),
        "http" => "Streamable HTTP",
        "sse" => "SSE",
        _ => crate::i18n::label("deerflow.mcp.unknown"),
    }
}

fn pair_key(server: &Value) -> &'static str {
    if transport(server) == "stdio" {
        "env"
    } else {
        "headers"
    }
}

fn entries(server: &Value) -> &[Value] {
    server[pair_key(server)]
        .as_array()
        .map(Vec::as_slice)
        .unwrap_or_default()
}

fn filter_servers(items: &[Value], saved: Option<&Value>, query: &str) -> Vec<ServerRow> {
    let query = query.trim().to_lowercase();
    let saved: HashMap<_, _> = saved
        .map(servers)
        .unwrap_or_default()
        .iter()
        .filter_map(|s| Some((s["name"].as_str()?, s)))
        .collect();
    items
        .iter()
        .enumerate()
        .filter_map(|(index, s)| {
            let kind = transport(s);
            if !query.is_empty()
                && !name(s).to_lowercase().contains(&query)
                && !kind.contains(&query)
                && !transport_label(kind).to_lowercase().contains(&query)
            {
                return None;
            }
            let original = s["name"].as_str().and_then(|key| saved.get(key).copied());
            Some(ServerRow {
                index,
                modified: original != Some(s),
            })
        })
        .collect()
}

// Lists never display arguments, environment values, URL paths or query strings.
fn summary(server: &Value) -> Option<String> {
    if transport(server) == "stdio" {
        server["command"]
            .as_str()?
            .rsplit(['/', '\\'])
            .next()
            .filter(|s| !s.is_empty())
            .map(str::to_owned)
    } else {
        let endpoint = url::Url::parse(server["url"].as_str()?).ok()?;
        endpoint.host_str().map(str::to_owned)
    }
}

fn new_server(kind: &str) -> Option<Value> {
    match kind {
        "stdio" => Some(json!({"name":"","type":"stdio","command":"","args":[],"env":[]})),
        "http" | "sse" => Some(json!({"name":"","type":kind,"url":"","headers":[]})),
        _ => None,
    }
}

pub(super) fn fields(state: &DeerFlowSettings, doc: &Value) -> Vec<Field> {
    let index = match state.mcp.page {
        Page::Json => {
            return vec![Field::new(
                "/client_mcp_servers",
                crate::i18n::label("deerflow.mcp.raw"),
                crate::i18n::label("deerflow.mcp.credentials_hint"),
                Kind::Json,
            )];
        }
        Page::New(i) | Page::Edit(i) => i,
        Page::List | Page::Add => return vec![],
    };
    let Some(server) = servers(doc).get(index) else {
        return vec![];
    };
    let root = format!("/client_mcp_servers/{index}");
    let mut fields = vec![Field::new(
        format!("{root}/name"),
        crate::i18n::label("deerflow.mcp.name"),
        crate::i18n::label("deerflow.mcp.name_hint"),
        Kind::Text,
    )];
    let local = transport(server) == "stdio";
    if local {
        fields.extend([
            Field::new(
                format!("{root}/command"),
                crate::i18n::label("deerflow.mcp.path"),
                crate::i18n::label("deerflow.mcp.path_hint"),
                Kind::Text,
            ),
            Field::new(
                format!("{root}/args"),
                crate::i18n::label("deerflow.mcp.args"),
                crate::i18n::label("deerflow.mcp.args_hint"),
                Kind::Arguments,
            ),
        ]);
    } else {
        fields.push(Field::new(
            format!("{root}/url"),
            crate::i18n::label("deerflow.mcp.endpoint"),
            crate::i18n::label("deerflow.mcp.endpoint_hint"),
            Kind::Text,
        ));
    }
    let key = pair_key(server);
    let start = state.mcp.pair_page * PAIR_PAGE;
    for i in start..(start + PAIR_PAGE).min(entries(server).len()) {
        let label = if local {
            "deerflow.mcp.env_name"
        } else {
            "deerflow.mcp.header_name"
        };
        let value = if local {
            "deerflow.mcp.env_value"
        } else {
            "deerflow.mcp.header_value"
        };
        fields.extend([
            Field::new(
                format!("{root}/{key}/{i}/name"),
                crate::i18n::label(label),
                crate::i18n::label(label),
                Kind::Text,
            ),
            Field::new(
                format!("{root}/{key}/{i}/value"),
                crate::i18n::label(value),
                crate::i18n::label(value),
                Kind::Text,
            ),
        ]);
    }
    fields
}

impl DeerFlowSettings {
    pub(in crate::app) fn observe_mcp_filter(&self, cx: &mut Context<Waku>) {
        cx.subscribe(&self.mcp.filter, |this, _, event: &InputEvent, cx| {
            let state = &mut this.deerflow_settings;
            if state.section != Section::MCP || state.mcp.page != Page::List {
                return;
            }
            match event {
                InputEvent::Edited => {
                    if let Some(doc) = &state.draft {
                        state.mcp.cursor = 0;
                        state.mcp.sync(doc, state.saved_draft.as_ref(), cx);
                        state.mcp.list.scroll_to(ListOffset::default());
                        cx.notify();
                    }
                }
                InputEvent::Submit(_) if !state.busy() => {
                    if let Some(index) = state.mcp.rows.first().map(|row| row.index) {
                        this.mcp_navigate(Page::Edit(index), cx);
                    }
                }
                _ => {}
            }
        })
        .detach();
    }
}

fn badge(kind: &str, theme: Theme) -> Div {
    div()
        .flex_none()
        .rounded(px(5.0))
        .px(px(7.0))
        .py(px(3.0))
        .bg(theme.overlay)
        .text_size(sp(12.0))
        .text_color(theme.text_secondary)
        .child(transport_label(kind))
}

impl Waku {
    fn mcp_navigate(&mut self, page: Page, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings;
        state.mcp.show_list();
        state.mcp.page = page;
        state.search_target = None;
        state.search_key = None;
        state.focus_pending = None;
        self.settings_scroll.set_offset(gpui::Point::default());
        self.deerflow_rebind(cx);
        cx.notify();
    }

    pub(super) fn render_deerflow_mcp_editor(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let page = state.mcp.page;
        let editable = state.can_edit_field("/client_mcp_servers") && state.errors.is_empty();
        let mut heading = div().flex().flex_wrap().items_center().gap(px(8.0));
        let mut group = df_group(theme);
        if page == Page::List {
            let total = state.draft.as_ref().map_or(0, |doc| servers(doc).len());
            let count = state.mcp.rows.len();
            let title = crate::i18n::label("deerflow.search_fields.mcp");
            let count_text = if count == total {
                total.to_string()
            } else {
                format!("{count} / {total}")
            };
            heading = heading
                .child(df_button(
                    "df-mcp-back",
                    crate::i18n::label("deerflow.mcp.back"),
                    state.busy(),
                    false,
                    theme,
                    cx,
                    |this, _, cx| this.deerflow_select_section(Section::Tools, cx),
                ))
                .child(
                    div()
                        .flex_1()
                        .min_w_0()
                        .text_size(sp(14.0))
                        .font_weight(FontWeight::MEDIUM)
                        .text_color(theme.text)
                        .child(format!("{title}  {count_text}")),
                )
                .child(df_button(
                    "df-mcp-add",
                    div()
                        .flex()
                        .items_center()
                        .gap(px(5.0))
                        .child(icon("icons/plus.svg", 13.0, theme.text))
                        .child(crate::i18n::label("deerflow.mcp.add")),
                    !editable,
                    true,
                    theme,
                    cx,
                    |this, _, cx| this.mcp_navigate(Page::Add, cx),
                ));
            group = group.child(heading).child(
                div()
                    .text_size(sp(12.5))
                    .text_color(theme.text_secondary)
                    .child(crate::i18n::label("deerflow.mcp.activation")),
            );
            if total > 1 || !state.mcp.filter.read(cx).content().is_empty() {
                group = group.child(
                    TextField::new("df-mcp-filter", state.mcp.filter.clone())
                        .icon("icons/search.svg", 14.0)
                        .w_full(),
                );
            }
            if count == 0 {
                group = group.child(
                    div()
                        .py(px(22.0))
                        .text_size(sp(13.0))
                        .text_color(theme.text_secondary)
                        .child(if total == 0 {
                            crate::i18n::label("deerflow.mcp.empty")
                        } else {
                            crate::i18n::label("deerflow.mcp.no_matches")
                        }),
                );
            } else {
                let owner = cx.entity().downgrade();
                let settings_focus = self.settings_focus.clone();
                group = group.child(
                    div()
                        .id("df-mcp-list")
                        .relative()
                        .w_full()
                        .flex_none()
                        .h(px(ROW_HEIGHT * count.min(7) as f32))
                        .track_focus(&state.mcp.focus)
                        .tab_index(0)
                        .on_any_mouse_down(move |_, window, cx| {
                            if !window.default_prevented() {
                                window.focus(&settings_focus, cx);
                                window.prevent_default();
                            }
                        })
                        .on_key_down(cx.listener(Self::mcp_list_key))
                        .child(
                            list(state.mcp.list.clone(), move |pos, window, cx| {
                                owner
                                    .upgrade()
                                    .map(|entity| {
                                        entity.update(cx, |this, cx| {
                                            this.mcp_list_row(pos, window, theme, cx)
                                        })
                                    })
                                    .unwrap_or_else(|| div().into_any_element())
                            })
                            .size_full(),
                        )
                        .child(scrollbar::vertical(&state.mcp.list, &state.mcp.scrollbar)),
                );
            }
            return group
                .child(div().flex().child(df_button(
                    "df-mcp-json",
                    crate::i18n::label("deerflow.mcp.raw"),
                    state.busy(),
                    false,
                    theme,
                    cx,
                    |this, _, cx| this.mcp_navigate(Page::Json, cx),
                )))
                .into_any_element();
        }
        heading = heading.child(df_button(
            "df-mcp-list-back",
            crate::i18n::label("deerflow.mcp.to_list"),
            state.busy(),
            false,
            theme,
            cx,
            |this, _, cx| this.mcp_navigate(Page::List, cx),
        ));
        match page {
            Page::Add => {
                let mut choices = div().flex().flex_wrap().gap(px(8.0));
                for kind in TRANSPORTS {
                    choices = choices.child(df_button(
                        SharedString::from(format!("df-mcp-type-{kind}")),
                        transport_label(kind),
                        !editable,
                        false,
                        theme,
                        cx,
                        move |this, _, cx| this.mcp_mutate(Change::Add(kind), cx),
                    ));
                }
                group = group
                    .child(heading)
                    .child(df_label(
                        crate::i18n::label("deerflow.mcp.transport"),
                        crate::i18n::label("deerflow.mcp.choose_hint"),
                        theme,
                    ))
                    .child(choices);
            }
            Page::Json => {
                group = group.child(heading);
                for field in &state.fields {
                    group = group.child(self.render_deerflow_field(field, theme, cx));
                }
            }
            Page::New(index) | Page::Edit(index) => {
                let server = &state.draft.as_ref().unwrap()["client_mcp_servers"][index];
                heading = heading.child(badge(transport(server), theme));
                if matches!(page, Page::New(_)) {
                    heading = heading.child(div().flex_1()).child(df_button(
                        "df-mcp-cancel-add",
                        crate::i18n::label("deerflow.mcp.cancel_add"),
                        !editable,
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.mcp_mutate(Change::CancelAdd, cx),
                    ));
                }
                group = group.child(heading);
                let field_count = if transport(server) == "stdio" { 3 } else { 2 };
                for field in state.fields.iter().take(field_count) {
                    group = group.child(self.render_deerflow_field(field, theme, cx));
                }
                group = group.child(self.mcp_pairs(server, field_count, editable, theme, cx));
            }
            Page::List => unreachable!(),
        }
        group.into_any_element()
    }

    fn mcp_list_key(&mut self, event: &KeyDownEvent, window: &mut Window, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings;
        if state.busy()
            || event.keystroke.modifiers.modified()
            || !state.mcp.focus.is_focused(window)
            || state.mcp.rows.is_empty()
        {
            return;
        }
        let mcp = &mut state.mcp;
        let last = mcp.rows.len() - 1;
        let index = mcp.rows[mcp.cursor].index;
        match event.keystroke.key.as_str() {
            "up" => mcp.cursor = mcp.cursor.saturating_sub(1),
            "down" => mcp.cursor = (mcp.cursor + 1).min(last),
            "home" => mcp.cursor = 0,
            "end" => mcp.cursor = last,
            "enter" | "space" => {
                if mcp.confirm_remove == Some(index) {
                    self.mcp_mutate(Change::Remove(index), cx);
                } else {
                    self.mcp_navigate(Page::Edit(index), cx);
                }
                cx.stop_propagation();
                return;
            }
            "delete" => {
                mcp.confirm_remove = Some(index);
                cx.stop_propagation();
                cx.notify();
                return;
            }
            "escape" if mcp.confirm_remove.is_some() => {}
            _ => return,
        }
        mcp.confirm_remove = None;
        mcp.list.scroll_to_reveal_item(mcp.cursor);
        cx.stop_propagation();
        cx.notify();
    }

    fn mcp_list_row(
        &self,
        pos: usize,
        window: &Window,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let mcp = &state.mcp;
        let Some(row) = mcp.rows.get(pos) else {
            return div().into_any_element();
        };
        let index = row.index;
        let Some(server) = state.draft.as_ref().and_then(|doc| servers(doc).get(index)) else {
            return div().into_any_element();
        };
        let confirm = mcp.confirm_remove == Some(index);
        let focused = window.last_input_was_keyboard()
            && mcp.focus.is_focused(window)
            && pos == mcp.cursor;
        let symbol = match transport(server) {
            "stdio" => "icons/terminal.svg",
            "http" => "icons/globe.svg",
            _ => "icons/server.svg",
        };
        let mut info = div()
            .flex_1()
            .min_w_0()
            .flex()
            .flex_col()
            .gap(px(2.0))
            .child(
                div()
                    .truncate()
                    .text_size(sp(13.5))
                    .font_weight(FontWeight::MEDIUM)
                    .text_color(theme.text)
                    .child(name(server).to_owned()),
            );
        let details = if confirm {
            Some(crate::i18n::label("deerflow.mcp.remove_hint").to_owned())
        } else {
            summary(server)
        };
        if let Some(detail) = details {
            info = info.child(
                div()
                    .truncate()
                    .text_size(sp(12.0))
                    .text_color(if confirm {
                        theme.danger
                    } else {
                        theme.text_secondary
                    })
                    .child(detail),
            );
        }
        let primary = if confirm {
            crate::i18n::label("common.cancel")
        } else {
            crate::i18n::label("deerflow.mcp.edit")
        };
        let secondary = if confirm {
            crate::i18n::label("deerflow.mcp.confirm_remove")
        } else {
            crate::i18n::label("common.remove")
        };
        div()
            .h(px(ROW_HEIGHT))
            .w_full()
            .flex()
            .items_center()
            .gap(px(10.0))
            .pl(px(6.0))
            .pr(px(12.0))
            .border_b_1()
            .border_color(theme.border)
            .when(focused, |el| {
                el.bg(theme.overlay).border_color(theme.accent)
            })
            .child(
                div()
                    .size(px(30.0))
                    .flex_none()
                    .flex()
                    .items_center()
                    .justify_center()
                    .rounded(px(7.0))
                    .bg(theme.overlay)
                    .child(icon(symbol, 16.0, theme.text_secondary)),
            )
            .child(info)
            .when(row.modified && !confirm, |el| {
                el.child(
                    div()
                        .text_size(sp(12.0))
                        .text_color(theme.accent)
                        .child(crate::i18n::label("deerflow.essentials.modified")),
                )
            })
            .child(badge(transport(server), theme))
            .child(df_button(
                SharedString::from(format!("df-mcp-edit-{index}")),
                primary,
                state.busy(),
                false,
                theme,
                cx,
                move |this, _, cx| {
                    if confirm {
                        this.deerflow_settings.mcp.confirm_remove = None;
                        cx.notify();
                    } else {
                        this.deerflow_settings.mcp.cursor = pos;
                        this.mcp_navigate(Page::Edit(index), cx);
                    }
                },
            ))
            .child(
                df_button(
                    SharedString::from(format!("df-mcp-remove-{index}")),
                    secondary,
                    !state.can_edit_field("/client_mcp_servers") || !state.errors.is_empty(),
                    SettingsButtonStyle::ModelNavigation { selected: false },
                    theme,
                    cx,
                    move |this, _, cx| {
                        if confirm {
                            this.mcp_mutate(Change::Remove(index), cx);
                        } else {
                            this.deerflow_settings.mcp.confirm_remove = Some(index);
                            this.deerflow_settings.mcp.cursor = pos;
                            cx.notify();
                        }
                    },
                )
                .when(confirm, |el| el.text_color(theme.danger)),
            )
            .into_any_element()
    }

    fn mcp_pairs(
        &self,
        server: &Value,
        offset: usize,
        editable: bool,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Div {
        let state = &self.deerflow_settings;
        let local = transport(server) == "stdio";
        let len = entries(server).len();
        let page = state.mcp.pair_page;
        let mut content = div()
            .flex()
            .flex_col()
            .gap(px(8.0))
            .border_t_1()
            .border_color(theme.border)
            .pt(px(12.0))
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(8.0))
                    .child(df_label(
                        if local {
                            crate::i18n::label("deerflow.mcp.variables")
                        } else {
                            crate::i18n::label("deerflow.mcp.headers")
                        },
                        if local {
                            crate::i18n::label("deerflow.mcp.variables_hint")
                        } else {
                            crate::i18n::label("deerflow.mcp.headers_hint")
                        },
                        theme,
                    ))
                    .child(df_button(
                        "df-mcp-pair-add",
                        if local {
                            crate::i18n::label("deerflow.mcp.add_variable")
                        } else {
                            crate::i18n::label("deerflow.mcp.add_header")
                        },
                        !editable || len >= pair_limit(local),
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.mcp_mutate(Change::AddPair, cx),
                    )),
            );
        if len > 0 {
            content = content.child(
                div()
                    .text_color(theme.text_secondary)
                    .text_size(sp(12.0))
                    .child(crate::i18n::label("deerflow.mcp.keep_hint")),
            );
        }
        for (n, pair) in state.fields[offset..].chunks_exact(2).enumerate() {
            let index = page * PAIR_PAGE + n;
            let mut row = div().flex().items_center().gap(px(8.0));
            for field in pair {
                if let Some(slot) = field.slot {
                    row = row.child(
                        div()
                            .flex_1()
                            .min_w_0()
                            .id(SharedString::from(format!("df-anchor-{}", field.path)))
                            .anchor_scroll(state.field_anchors.get(&field.path).cloned())
                            .child(
                                TextField::new(
                                    SharedString::from(format!("df-field-{}", field.path)),
                                    state.inputs[slot].clone(),
                                )
                                .w_full(),
                            ),
                    );
                }
            }
            content = content.child(row.child(df_button(
                SharedString::from(format!("df-mcp-pair-remove-{index}")),
                crate::i18n::label("common.remove"),
                !editable,
                false,
                theme,
                cx,
                move |this, _, cx| this.mcp_mutate(Change::RemovePair(index), cx),
            )));
        }
        if len > PAIR_PAGE {
            content = content.child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(8.0))
                    .child(df_button(
                        "df-mcp-prev",
                        crate::i18n::label("common.previous_page"),
                        page == 0 || state.busy(),
                        false,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.deerflow_settings.mcp.pair_page = page.saturating_sub(1);
                            this.deerflow_rebind(cx);
                            cx.notify();
                        },
                    ))
                    .child(format!("{} / {}", page + 1, len.div_ceil(PAIR_PAGE)))
                    .child(df_button(
                        "df-mcp-next",
                        crate::i18n::label("common.next_page"),
                        (page + 1) * PAIR_PAGE >= len || state.busy(),
                        false,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.deerflow_settings.mcp.pair_page = page + 1;
                            this.deerflow_rebind(cx);
                            cx.notify();
                        },
                    )),
            );
        }
        content
    }

    pub(super) fn deerflow_pick_program(&mut self, section: Section, cx: &mut Context<Self>) {
        let (selected, path, title) = if section == Section::Agents {
            (
                self.deerflow_settings.selected_external_agent,
                "/external_agents",
                crate::i18n::label("deerflow.mcp.select_agent"),
            )
        } else {
            let Some(index) = self.deerflow_settings.mcp.editing() else {
                return;
            };
            (
                index,
                "/client_mcp_servers",
                crate::i18n::label("deerflow.mcp.select_server"),
            )
        };
        let generation = self.deerflow_settings.edit_generation;
        let receiver = cx.prompt_for_paths(PathPromptOptions {
            files: true,
            directories: false,
            multiple: false,
            prompt: Some(title.into()),
        });
        cx.spawn(async move |this, cx| {
            if let Ok(Ok(Some(paths))) = receiver.await
                && let Some(program) = paths.first()
            {
                let _ = this.update(cx, |this, cx| {
                    let state = &this.deerflow_settings;
                    let current = if section == Section::Agents {
                        Some(state.selected_external_agent)
                    } else {
                        state.mcp.editing()
                    };
                    if state.section == section
                        && current == Some(selected)
                        && state.edit_generation == generation
                        && state.can_edit_field(path)
                    {
                        this.deerflow_change(
                            &format!("{path}/{selected}/command"),
                            json!(program),
                            cx,
                        );
                        this.deerflow_rebind(cx);
                    }
                });
            }
        })
        .detach();
    }

    fn mcp_mutate(&mut self, change: Change, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings;
        if state.section != Section::MCP
            || !state.can_edit_field("/client_mcp_servers")
            || !state.errors.is_empty()
        {
            return;
        }
        let Some(items) = state
            .draft
            .as_mut()
            .and_then(|doc| doc["client_mcp_servers"].as_array_mut())
        else {
            return;
        };
        let adding = matches!(change, Change::Add(_));
        let cancelling = matches!(change, Change::CancelAdd);
        if !change.apply(
            items,
            &mut state.mcp.page,
            &mut state.mcp.pair_page,
            state.mcp.confirm_remove,
        ) {
            return;
        }
        state.mcp.confirm_remove = None;
        if adding {
            state.mcp.cursor = items.len() - 1;
            state
                .mcp
                .filter
                .update(cx, |field, cx| field.set_content(String::new(), cx));
        }
        state.dirty = !cancelling
            || state.draft != state.saved_draft
            || !state.pending_model_names.is_empty()
            || state.roles.pending_name.is_some();
        state.edit_generation += 1;
        state.confirm_reload = false;
        state.notice = None;
        state.error = None;
        state.search_target = None;
        self.deerflow_rebind(cx);
        cx.notify();
    }
}

enum Change {
    Add(&'static str),
    CancelAdd,
    Remove(usize),
    AddPair,
    RemovePair(usize),
}

fn pair_limit(local: bool) -> usize {
    if local { 128 } else { 64 }
}

impl Change {
    fn apply(
        self,
        items: &mut Vec<Value>,
        page: &mut Page,
        pair_page: &mut usize,
        confirmed: Option<usize>,
    ) -> bool {
        match self {
            Self::Add(kind) if *page == Page::Add => {
                let Some(server) = new_server(kind) else {
                    return false;
                };
                items.push(server);
                *page = Page::New(items.len() - 1);
                *pair_page = 0;
            }
            Self::CancelAdd if matches!(*page, Page::New(i) if i + 1 == items.len()) => {
                items.pop();
                *page = Page::List;
                *pair_page = 0;
            }
            Self::Remove(i) if *page == Page::List && confirmed == Some(i) && i < items.len() => {
                items.remove(i);
            }
            Self::AddPair | Self::RemovePair(_) => {
                let (Page::New(i) | Page::Edit(i)) = *page else {
                    return false;
                };
                let Some(server) = items.get_mut(i) else {
                    return false;
                };
                let key = pair_key(server);
                let Some(object) = server.as_object_mut() else {
                    return false;
                };
                let Some(pairs) = object
                    .entry(key)
                    .or_insert_with(|| json!([]))
                    .as_array_mut()
                else {
                    return false;
                };
                match self {
                    Self::AddPair if pairs.len() < pair_limit(key == "env") => {
                        *pair_page = pairs.len() / PAIR_PAGE;
                        pairs.push(json!({"name":"","value":""}));
                    }
                    Self::RemovePair(n) if n < pairs.len() => {
                        pairs.remove(n);
                        *pair_page = (*pair_page).min(pairs.len().saturating_sub(1) / PAIR_PAGE);
                    }
                    _ => return false,
                }
            }
            _ => return false,
        }
        true
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[gpui::test]
    fn mcp_list_binds_only_the_open_server_and_reveals_nested_fields(
        cx: &mut gpui::TestAppContext,
    ) {
        cx.add_empty_window().update(|window, cx| {
            let mut state = DeerFlowSettings::new(window, cx);
            let mut items: Vec<_> = (0..100).map(|i| json!({
                "name": format!("service-{i}"), "type": "http", "url": "https://example.invalid/mcp"
            })).collect();
            items[99]["headers"] = json!(vec![json!({"name":"X-Key","value":""}); 23]);
            let doc = json!({"client_mcp_servers":items});
            state.mcp.sync(&doc, None, cx);
            assert_eq!(state.mcp.list.item_count(), 100);
            assert!(fields(&state, &doc).is_empty());
            state
                .mcp
                .filter
                .update(cx, |input, cx| input.set_content("service-99", cx));
            state.mcp.sync(&doc, None, cx);
            assert_eq!(state.mcp.rows.len(), 1);
            assert_eq!(state.mcp.rows[0].index, 99);
            let target = "/client_mcp_servers/99/headers/22/value";
            state.mcp.reveal_path(target);
            state.mcp.sync(&doc, None, cx);
            let visible = fields(&state, &doc);
            assert_eq!(visible.len(), 2 + 3 * 2);
            assert_eq!(visible.last().unwrap().path, target);
            assert!(
                visible
                    .iter()
                    .all(|f| f.path.starts_with("/client_mcp_servers/99/"))
            );
            state.mcp.show_list();
            state.mcp.sync(&doc, None, cx);
            assert_eq!(state.mcp.list.item_count(), 1);
            assert!(fields(&state, &doc).is_empty());
        });
    }

    #[test]
    fn mcp_list_add_filter_edit_and_remove_beyond_eight() {
        let mut items = Vec::new();
        let mut page = Page::Add;
        let mut pair = 0;
        for i in 0..100 {
            assert!(
                Change::Add(if i % 2 == 0 { "stdio" } else { "http" })
                    .apply(&mut items, &mut page, &mut pair, None)
            );
            assert_eq!(page, Page::New(i));
            items[i]["name"] = json!(format!("server-{i}"));
            page = Page::Add;
        }
        let saved = json!({"client_mcp_servers":items});
        let original = items[99].clone();
        page = Page::Edit(99);
        assert!(!Change::CancelAdd.apply(&mut items, &mut page, &mut pair, None));
        assert!(!Change::Add("sse").apply(&mut items, &mut page, &mut pair, None));
        assert_eq!(items[99], original);
        page = Page::List;
        assert_eq!(filter_servers(&items, Some(&saved), "HTTP").len(), 50);
        let rows = filter_servers(&items, Some(&saved), " SERVER-97 ");
        assert_eq!(rows.len(), 1);
        let i = rows[0].index;
        assert_eq!(i, 97);
        assert!(!Change::Remove(i).apply(&mut items, &mut page, &mut pair, None));
        assert!(Change::Remove(i).apply(&mut items, &mut page, &mut pair, Some(i)));
        assert_eq!(items[97]["name"], "server-98");
        assert!(
            filter_servers(&items, Some(&saved), "")
                .iter()
                .all(|row| !row.modified)
        );
    }

    #[test]
    fn cancelling_add_only_discards_the_new_server() {
        let mut items = vec![json!({"name":"edited","command":"local"})];
        let mut page = Page::Add;
        let mut pair = 0;
        assert!(Change::Add("sse").apply(&mut items, &mut page, &mut pair, None));
        assert!(Change::AddPair.apply(&mut items, &mut page, &mut pair, None));
        assert!(Change::CancelAdd.apply(&mut items, &mut page, &mut pair, None));
        assert_eq!(page, Page::List);
        assert_eq!(items, vec![json!({"name":"edited","command":"local"})]);
    }

    #[test]
    fn mcp_list_does_not_expose_arguments_or_url_credentials() {
        assert_eq!(
            summary(&json!({"command":"D:/bin/python.exe","args":["secret"]})).as_deref(),
            Some("python.exe")
        );
        assert_eq!(
            summary(&json!({"type":"http","url":"https://example.org/private?q=secret"}))
                .as_deref(),
            Some("example.org")
        );
        assert_eq!(
            summary(&json!({"type":"sse","url":"__DEERFLOW_REDACTED__"})),
            None
        );
    }

    #[test]
    fn mcp_pair_pages_preserve_rows_and_fit_input_slots() {
        assert!(2 + 2 * PAIR_PAGE <= SINGLE_FIELDS);
        let mut items = vec![new_server("sse").unwrap()];
        let mut page = Page::Edit(0);
        let mut pair = 0;
        for i in 0..=PAIR_PAGE {
            assert!(Change::AddPair.apply(&mut items, &mut page, &mut pair, None));
            items[0]["headers"][i]["name"] = json!(format!("X-{i}"));
        }
        assert_eq!(pair, 1);
        assert!(Change::RemovePair(PAIR_PAGE).apply(&mut items, &mut page, &mut pair, None));
        assert_eq!(pair, 0);
        assert_eq!(items[0]["headers"][0]["name"], "X-0");
    }
}
