//! Desktop MCP servers and their saved connection settings.
use super::*;

const MAX_SERVERS: usize = 8;
const TRANSPORTS: [(&str, &str); 3] = [
    ("stdio", "deerflow.mcp.stdio"),
    ("http", "Streamable HTTP"),
    ("sse", "SSE"),
];

fn transport(server: &Value) -> &str {
    server["type"].as_str().unwrap_or("stdio")
}

pub(super) fn pair_key(server: &Value) -> &'static str {
    if transport(server) == "stdio" {
        "env"
    } else {
        "headers"
    }
}

fn switch_transport(server: &mut Value, next: &str) {
    let name = server["name"].as_str().unwrap_or_default();
    *server = if next == "stdio" {
        json!({"name":name, "type":next, "command":"", "args":[], "env":[]})
    } else {
        let url = server["url"]
            .as_str()
            .filter(|url| *url != "__DEERFLOW_REDACTED__" && !url.contains('?'))
            .unwrap_or_default();
        json!({"name":name, "type":next, "url":url, "headers":[]})
    };
}

pub(super) fn fields(state: &DeerFlowSettings, doc: &Value) -> Vec<Field> {
    if state.advanced {
        return vec![Field::new(
            "/client_mcp_servers",
            crate::i18n::label("deerflow.mcp.raw"),
            crate::i18n::label("deerflow.mcp.credentials_hint"),
            Kind::Json,
        )];
    }
    let Some(servers) = doc["client_mcp_servers"]
        .as_array()
        .filter(|items| !items.is_empty())
    else {
        return vec![];
    };
    let index = state.selected_mcp.min(servers.len() - 1);
    let root = format!("/client_mcp_servers/{index}");
    let server = &servers[index];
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
    if let Some(entries) = server[key].as_array().filter(|items| !items.is_empty()) {
        let i = state.selected_mcp_pair.min(entries.len() - 1);
        fields.extend([
            Field::new(
                format!("{root}/{key}/{i}/name"),
                if local {
                    crate::i18n::label("deerflow.mcp.env_name")
                } else {
                    crate::i18n::label("deerflow.mcp.header_name")
                },
                if local {
                    crate::i18n::label("deerflow.mcp.env_hint")
                } else {
                    crate::i18n::label("deerflow.mcp.header_hint")
                },
                Kind::Text,
            ),
            Field::new(
                format!("{root}/{key}/{i}/value"),
                if local {
                    crate::i18n::label("deerflow.mcp.env_value")
                } else {
                    crate::i18n::label("deerflow.mcp.header_value")
                },
                crate::i18n::label("deerflow.mcp.keep_hint"),
                Kind::Text,
            ),
        ]);
    }
    fields
}

impl Waku {
    pub(super) fn render_deerflow_mcp_editor(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let servers = state
            .draft
            .as_ref()
            .and_then(|doc| doc["client_mcp_servers"].as_array());
        let selected = state.selected_mcp;
        let editable = state.can_edit_field("/client_mcp_servers") && state.errors.is_empty();
        let mut group = df_group(theme)
            .child(df_label(
                crate::i18n::label("deerflow.search_fields.mcp"),
                crate::i18n::label("deerflow.mcp.activation"),
                theme,
            ))
            .child(
                div()
                    .flex()
                    .flex_wrap()
                    .gap(px(6.0))
                    .child(df_button(
                        "df-mcp-back",
                        crate::i18n::label("deerflow.mcp.back"),
                        state.busy(),
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.deerflow_select_section(Section::Tools, cx),
                    ))
                    .child(df_button(
                        "df-mcp-add",
                        crate::i18n::label("deerflow.mcp.add"),
                        !editable || servers.is_some_and(|items| items.len() >= MAX_SERVERS),
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.deerflow_mcp_mutation("add", cx),
                    ))
                    .child(df_button(
                        "df-mcp-remove",
                        crate::i18n::label("deerflow.mcp.remove"),
                        !editable || servers.is_none_or(|items| items.is_empty()),
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.deerflow_mcp_mutation("remove", cx),
                    )),
            );
        if let Some(servers) = servers {
            for (index, server) in servers.iter().enumerate() {
                let name = server["name"]
                    .as_str()
                    .filter(|name| !name.is_empty())
                    .unwrap_or(crate::i18n::label("deerflow.mcp.untitled"));
                group = group.child(
                    df_button(
                        SharedString::from(format!("df-mcp-{index}")),
                        name.to_owned(),
                        state.busy(),
                        selected == index,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.deerflow_settings.selected_mcp = index;
                            this.deerflow_settings.selected_mcp_pair = 0;
                            this.deerflow_rebind(cx);
                            cx.notify();
                        },
                    )
                    .w_full()
                    .justify_start(),
                );
            }
            if let Some(server) = servers.get(selected) {
                let kind = transport(server);
                let mut kinds = div().flex().flex_wrap().gap(px(6.0));
                for (value, title) in TRANSPORTS {
                    kinds = kinds.child(df_button(
                        SharedString::from(format!("df-mcp-type-{value}")),
                        if value == "stdio" { crate::i18n::label(title) } else { title },
                        !editable,
                        kind == value,
                        theme,
                        cx,
                        move |this, _, cx| this.deerflow_mcp_mutation(value, cx),
                    ));
                }
                let local = kind == "stdio";
                group = group
                    .child(df_label(
                        crate::i18n::label("deerflow.mcp.transport"),
                        crate::i18n::label("deerflow.mcp.switch_hint"),
                        theme,
                    ))
                    .child(kinds);
                if local {
                    group = group.child(df_button(
                        "df-mcp-pick",
                        crate::i18n::label("deerflow.mcp.choose"),
                        !editable,
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.deerflow_pick_program(Section::MCP, cx),
                    ));
                }
                let entries = server[pair_key(server)]
                    .as_array()
                    .map(Vec::as_slice)
                    .unwrap_or_default();
                let mut choices = div().flex().flex_wrap().gap(px(6.0));
                for (index, entry) in entries.iter().enumerate() {
                    let label = entry["name"]
                        .as_str()
                        .filter(|name| !name.is_empty())
                        .unwrap_or(if local {
                            crate::i18n::label("deerflow.mcp.unnamed_variable")
                        } else {
                            crate::i18n::label("deerflow.mcp.unnamed_header")
                        });
                    choices = choices.child(df_button(
                        SharedString::from(format!("df-mcp-pair-{index}")),
                        label.to_owned(),
                        state.busy(),
                        state.selected_mcp_pair == index,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.deerflow_settings.selected_mcp_pair = index;
                            this.deerflow_rebind(cx);
                            cx.notify();
                        },
                    ));
                }
                group = group
                    .child(df_label(
                        if local { crate::i18n::label("deerflow.mcp.variables") } else { crate::i18n::label("deerflow.mcp.headers") },
                        if local {
                            crate::i18n::label("deerflow.mcp.variables_hint")
                        } else {
                            crate::i18n::label("deerflow.mcp.headers_hint")
                        },
                        theme,
                    ))
                    .child(choices)
                    .child(
                        div()
                            .flex()
                            .gap(px(6.0))
                            .child(df_button(
                                "df-mcp-pair-add",
                                if local {
                                    crate::i18n::label("deerflow.mcp.add_variable")
                                } else {
                                    crate::i18n::label("deerflow.mcp.add_header")
                                },
                                !editable || entries.len() >= if local { 128 } else { 64 },
                                false,
                                theme,
                                cx,
                                |this, _, cx| this.deerflow_mcp_mutation("pair-add", cx),
                            ))
                            .child(df_button(
                                "df-mcp-pair-remove",
                                if local {
                                    crate::i18n::label("deerflow.mcp.remove_variable")
                                } else {
                                    crate::i18n::label("deerflow.mcp.remove_header")
                                },
                                !editable || entries.is_empty(),
                                false,
                                theme,
                                cx,
                                |this, _, cx| this.deerflow_mcp_mutation("pair-remove", cx),
                            )),
                    );
            }
        }
        group.into_any_element()
    }

    pub(super) fn deerflow_pick_program(&mut self, section: Section, cx: &mut Context<Self>) {
        let (selected, path, title) = if section == Section::Agents {
            (self.deerflow_settings.selected_external_agent, "/external_agents", crate::i18n::label("deerflow.mcp.select_agent"))
        } else {
            (self.deerflow_settings.selected_mcp, "/client_mcp_servers", crate::i18n::label("deerflow.mcp.select_server"))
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
                    let current = if section == Section::Agents { state.selected_external_agent } else { state.selected_mcp };
                    if state.section == section
                        && current == selected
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

    fn deerflow_mcp_mutation(&mut self, action: &str, cx: &mut Context<Self>) {
        if !self.deerflow_settings.can_edit_field("/client_mcp_servers")
            || !self.deerflow_settings.errors.is_empty()
        {
            return;
        }
        let state = &mut self.deerflow_settings;
        let Some(servers) = state
            .draft
            .as_mut()
            .and_then(|doc| doc["client_mcp_servers"].as_array_mut())
        else {
            return;
        };
        match action {
            "add" if servers.len() < MAX_SERVERS => {
                servers.push(json!({"name":"","command":"","args":[],"env":[]}));
                state.selected_mcp = servers.len() - 1;
                state.selected_mcp_pair = 0;
            }
            "remove" if state.selected_mcp < servers.len() => {
                servers.remove(state.selected_mcp);
                state.selected_mcp = state.selected_mcp.min(servers.len().saturating_sub(1));
                state.selected_mcp_pair = 0;
            }
            "stdio" | "http" | "sse" => {
                let Some(server) = servers.get_mut(state.selected_mcp) else {
                    return;
                };
                if transport(server) == action {
                    return;
                }
                switch_transport(server, action);
                state.selected_mcp_pair = 0;
            }
            "pair-add" | "pair-remove" => {
                let Some(server) = servers.get_mut(state.selected_mcp) else {
                    return;
                };
                let key = pair_key(server);
                let limit = if key == "env" { 128 } else { 64 };
                let Some(object) = server.as_object_mut() else {
                    return;
                };
                let Some(entries) = object
                    .entry(key)
                    .or_insert_with(|| json!([]))
                    .as_array_mut()
                else {
                    return;
                };
                if action == "pair-add" && entries.len() < limit {
                    entries.push(json!({"name":"","value":""}));
                    state.selected_mcp_pair = entries.len() - 1;
                } else if action == "pair-remove" && state.selected_mcp_pair < entries.len() {
                    entries.remove(state.selected_mcp_pair);
                    state.selected_mcp_pair =
                        state.selected_mcp_pair.min(entries.len().saturating_sub(1));
                } else {
                    return;
                }
            }
            _ => return,
        }
        state.dirty = true;
        state.edit_generation += 1;
        state.confirm_reload = false;
        state.notice = None;
        self.deerflow_rebind(cx);
        cx.notify();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn switching_transport_rebuilds_the_selected_server_without_carrying_credentials() {
        let mut server = json!({
            "name":"docs", "command":"local", "args":["--stdio"],
            "env":[{"name":"TOKEN","value":"old"}]
        });
        assert_eq!(pair_key(&server), "env");
        switch_transport(&mut server, "http");
        assert_eq!(
            server,
            json!({"name":"docs","type":"http","url":"","headers":[]})
        );
        assert_eq!(pair_key(&server), "headers");

        server["url"] = json!("https://docs.example/mcp");
        server["headers"] = json!([{"name":"Authorization","value":"old"}]);
        switch_transport(&mut server, "sse");
        assert_eq!(
            server,
            json!({"name":"docs","type":"sse","url":"https://docs.example/mcp","headers":[]})
        );
        server["url"] = json!("__DEERFLOW_REDACTED__");
        switch_transport(&mut server, "http");
        assert_eq!(server["url"], "");
        server["url"] = json!("https://docs.example/mcp?key=unsaved");
        switch_transport(&mut server, "sse");
        assert_eq!(server["url"], "");
        switch_transport(&mut server, "stdio");
        assert_eq!(
            server,
            json!({"name":"docs","type":"stdio","command":"","args":[],"env":[]})
        );
    }
}
