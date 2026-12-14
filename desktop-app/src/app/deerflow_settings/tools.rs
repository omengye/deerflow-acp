//! Native tool parameter forms. All data is taken from the in-memory draft.
use super::*;

pub(super) const NAMES: &[&str] = &[
    "web_search",
    "web_fetch",
    "image_search",
    "host_opencli",
    "glob",
    "grep",
    "ls",
    "read_file",
    "write_file",
    "str_replace",
    "move_path",
    "delete_path",
    "bash",
];

pub(super) fn index(document: &Value, selected: usize) -> Option<usize> {
    let name = *NAMES.get(selected)?;
    document["tools"]
        .as_array()?
        .iter()
        .position(|tool| tool["name"] == name)
}

pub(super) fn change_membership(document: &mut Value, selected: usize) -> Result<(), String> {
    let name = *NAMES.get(selected).ok_or(crate::i18n::label("deerflow.tools.unknown"))?;
    if let Some(index) = index(document, selected) {
        document["tools"]
            .as_array_mut()
            .ok_or(crate::i18n::label("deerflow.tools.invalid_list"))?
            .remove(index);
        return Ok(());
    }
    let descriptors = document["config_schema"]["fields"]
        .as_array()
        .ok_or(crate::i18n::label("deerflow.tools.no_fields"))?;
    let mut tool = serde_json::Map::new();
    for field in descriptors {
        let Some(key) = field["path"]
            .as_str()
            .and_then(|path| path.strip_prefix("/tools/*/"))
        else {
            continue;
        };
        if field["for_tools"]
            .as_array()
            .is_some_and(|names| names.iter().any(|item| item == name))
        {
            tool.insert(key.into(), field["default"].clone());
        }
    }
    if !tool.contains_key("name") {
        return Err(crate::i18n::label("deerflow.tools.unsupported").into());
    }
    tool.insert("name".into(), json!(name));
    // A re-added entry is a fresh configuration and never borrows hidden keys.
    tool.insert("original_name".into(), json!(""));
    document["tools"]
        .as_array_mut()
        .ok_or(crate::i18n::label("deerflow.tools.invalid_list"))?
        .push(Value::Object(tool));
    Ok(())
}

pub(super) fn fields(document: &Value, selected: usize) -> Vec<Field> {
    let Some(index) = index(document, selected) else {
        return Vec::new();
    };
    let item = &document["tools"][index];
    let name = NAMES[selected];
    let root = format!("/tools/{index}");
    let mut fields = Vec::new();
    for (key, label, hint, kind) in [
        (
            "https_proxy",
            crate::i18n::label("deerflow.search.proxy"),
            crate::i18n::label("deerflow.tools.proxy_hint"),
            Kind::Text,
        ),
        (
            "clear_https_proxy",
            crate::i18n::label("deerflow.search.clear_proxy"),
            crate::i18n::label("deerflow.tools.clear_proxy_hint"),
            Kind::Bool,
        ),
        (
            "executable",
            crate::i18n::label("deerflow.tools.opencli"),
            crate::i18n::label("deerflow.tools.opencli_hint"),
            Kind::Text,
        ),
        (
            "timeout",
            crate::i18n::label("deerflow.tools.timeout"),
            crate::i18n::label("deerflow.tools.timeout_hint"),
            Kind::Integer,
        ),
        (
            "max_results",
            crate::i18n::label("deerflow.tools.max_results"),
            match name {
                "glob" => crate::i18n::label("deerflow.tools.range_1000"),
                "grep" => crate::i18n::label("deerflow.tools.range_500"),
                "image_search" => crate::i18n::label("deerflow.tools.range_50"),
                _ => crate::i18n::label("deerflow.tools.range_20"),
            },
            Kind::Integer,
        ),
        (
            "max_output_chars",
            crate::i18n::label("deerflow.tools.web_limit"),
            crate::i18n::label("deerflow.tools.range_50000"),
            Kind::Integer,
        ),
        (
            "allowed_sites",
            crate::i18n::label("deerflow.tools.sites"),
            crate::i18n::label("deerflow.tools.sites_hint"),
            Kind::Names,
        ),
    ] {
        if name == "web_search" && key != "max_results" {
            continue;
        }
        if item.get(key).is_some() {
            fields.push(Field::new(format!("{root}/{key}"), label, hint, kind));
        }
    }
    fields
}

impl Waku {
    pub(super) fn render_deerflow_tools(&self, theme: Theme, cx: &mut Context<Self>) -> AnyElement {
        let state = &self.deerflow_settings;
        let Some(document) = &state.draft else {
            return div().into_any_element();
        };
        let selected = state.selected_tool.min(NAMES.len() - 1);
        let mut picker = div()
            .w(px(210.0))
            .flex_shrink_0()
            .flex()
            .flex_col()
            .gap(px(5.0));
        for (index, name) in NAMES.iter().enumerate() {
            if let Some(label) = match index {
                0 => Some(crate::i18n::label("deerflow.tools.web")),
                3 => Some("OpenCLI"),
                4 => Some(crate::i18n::label("deerflow.tools.files")),
                12 => Some(crate::i18n::label("deerflow.tools.command")),
                _ => None,
            } {
                picker = picker.child(
                    div()
                        .mt(px(6.0))
                        .text_size(sp(12.0))
                        .text_color(theme.text_tertiary)
                        .child(label),
                );
            }
            let configured = self::index(document, index).is_some();
            picker = picker.child(
                df_button(
                    SharedString::from(format!("df-tool-{name}")),
                    if index == 0 {
                        format!("{name} · {}", self.current_search_provider_label())
                    } else if configured {
                        tr!("deerflow.tools.configured", name = name)
                    } else {
                        format!(
                            "{name} · {}",
                            if index <= 3 {
                                crate::i18n::label("common.unconfigured")
                            } else {
                                crate::i18n::label("deerflow.tools.default")
                            }
                        )
                    },
                    state.busy(),
                    index == selected,
                    theme,
                    cx,
                    move |this, _, cx| {
                        this.deerflow_settings.selected_tool = index;
                        this.deerflow_rebind(cx);
                        if index <= 1 {
                            this.search_plugins_request("search-status", json!({}), cx);
                        }
                        cx.notify();
                    },
                )
                .w_full()
                .justify_start(),
            );
        }
        let configured = index(document, selected).is_some();
        let mut detail = div().flex_1().min_w_0().flex().flex_col().gap(px(12.0));
        if selected == 0 {
            detail = detail.child(self.render_search_plugin_settings(theme, cx));
        } else if selected == 1 {
            detail = detail.child(self.render_search_fetch_settings(theme, cx));
        }
        detail = detail.child(df_button(
            "df-tool-membership",
            if configured {
                crate::i18n::label("deerflow.tools.remove")
            } else {
                crate::i18n::label("deerflow.tools.add")
            },
            !state.can_edit_field("/tools") || !state.errors.is_empty(),
            false,
            theme,
            cx,
            |this, _, cx| {
                if !this.deerflow_settings.can_edit_field("/tools")
                    || !this.deerflow_settings.errors.is_empty()
                {
                    return;
                }
                let selected = this.deerflow_settings.selected_tool;
                if let Some(document) = &mut this.deerflow_settings.draft {
                    if let Err(error) = change_membership(document, selected) {
                        this.deerflow_settings.error = Some(error);
                        cx.notify();
                        return;
                    }
                }
                this.deerflow_settings.dirty = true;
                this.deerflow_settings.edit_generation += 1;
                this.deerflow_settings.notice = None;
                this.deerflow_rebind(cx);
                cx.notify();
            },
        ));
        if let Some(index) = index(document, selected) {
            let tool = &document["tools"][index];
            if matches!(selected, 1 | 2) {
                let independent = tool["clear_https_proxy"] != true
                    && (tool["https_proxy_configured"] == true
                        || tool["https_proxy"]
                            .as_str()
                            .is_some_and(|value| !value.is_empty()));
                detail = detail.child(df_label(
                    crate::i18n::label("deerflow.tools.local_proxy"),
                    self.deerflow_proxy_source(independent),
                    theme,
                ));
            }
            let keys = ["api_key", "https_proxy"]
                .into_iter()
                .filter(|key| tool[format!("{key}_configured")] == true)
                .collect::<Vec<_>>();
            if !keys.is_empty() {
                detail = detail.child(df_label(
                    crate::i18n::label("deerflow.tools.stored"),
                    tr!("deerflow.tools.stored_hint", name = keys.join("、")),
                    theme,
                ));
            }
            if ![
                "api_key",
                "https_proxy",
                "executable",
                "timeout",
                "max_results",
                "max_output_chars",
                "allowed_sites",
            ]
            .iter()
            .any(|key| tool.get(*key).is_some())
            {
                detail = detail.child(df_label(
                    crate::i18n::label("deerflow.tools.no_options"),
                    crate::i18n::label("deerflow.tools.list_hint"),
                    theme,
                ));
            }
        }
        if let Some(diagnostics) = document["tool_diagnostics"].as_array() {
            for (index, diagnostic) in diagnostics.iter().enumerate() {
                if let Some(message) = diagnostic.as_str() {
                    detail = detail.child(df_label(
                        tr!("deerflow.tools.legacy", name = index + 1),
                        message.to_owned(),
                        theme,
                    ));
                }
            }
        }
        df_group(theme)
            .child(df_label(
                crate::i18n::label("deerflow.tools.title"),
                crate::i18n::label("deerflow.tools.hint"),
                theme,
            ))
            .child(
                div()
                    .flex()
                    .items_start()
                    .gap(px(18.0))
                    .child(picker)
                    .child(detail),
            )
            .into_any_element()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn deerflow_tools_show_consumed_fields_and_preserve_site_list_semantics() {
        let doc = json!({"tools":[{"name":"host_opencli","executable":"opencli","timeout":0,"allowed_sites":null}]});
        let paths: Vec<_> = fields(&doc, 3)
            .into_iter()
            .map(|field| field.path)
            .collect();
        assert_eq!(
            paths,
            vec![
                "/tools/0/executable",
                "/tools/0/timeout",
                "/tools/0/allowed_sites"
            ]
        );
        assert!(fields(&doc, 0).is_empty());
        assert_eq!(parse_field("", Kind::Names).unwrap(), Value::Null);
        assert_eq!(parse_field("[]", Kind::Names).unwrap(), json!([]));
    }

    #[test]
    fn deerflow_tool_replacement_uses_schema_defaults_without_old_credentials() {
        let mut doc = json!({"tools":[{"name":"web_search","original_name":"web_search","api_key_configured":true,"api_key":""}],"config_schema":{"fields":[
            {"path":"/tools/*/name","for_tools":["web_search"],"default":""},
            {"path":"/tools/*/api_key","for_tools":["web_search"],"default":""},
            {"path":"/tools/*/timeout","for_tools":["web_search"],"default":0},
            {"path":"/tools/*/executable","for_tools":["host_opencli"],"default":""}
        ]}});
        change_membership(&mut doc, 0).unwrap();
        change_membership(&mut doc, 0).unwrap();
        assert_eq!(
            doc["tools"][0],
            json!({"name":"web_search","original_name":"","api_key":"","timeout":0})
        );
        assert!(change_membership(&mut doc, NAMES.len()).is_err());
    }

    #[test]
    fn deerflow_search_parameters_hide_obsolete_credentials_and_transport_fields() {
        let doc = json!({"tools":[{"name":"web_search", "api_key":"", "clear_api_key":false,
            "https_proxy":"", "clear_https_proxy":false, "timeout":30, "max_results":5}]});
        let fields = fields(&doc, 0);
        assert_eq!(fields.len(), 1);
        assert_eq!(fields[0].path, "/tools/0/max_results");
    }
}
