use super::*;

pub(super) fn fields() -> Vec<Field> {
    vec![
        Field::new(
            "/network/proxy/enabled",
            crate::i18n::label("deerflow.network.enable"),
            crate::i18n::label("deerflow.network.enable_hint"),
            Kind::Bool,
        ),
        Field::new(
            "/network/proxy/url",
            crate::i18n::label("deerflow.search_fields.proxy_url"),
            crate::i18n::label("deerflow.network.url_hint"),
            Kind::Text,
        ),
        Field::new(
            "/network/proxy/no_proxy",
            crate::i18n::label("deerflow.search_fields.bypass"),
            crate::i18n::label("deerflow.network.bypass_hint"),
            Kind::Names,
        ),
        Field::new(
            "/network/proxy/clear_url",
            crate::i18n::label("deerflow.network.clear"),
            crate::i18n::label("deerflow.network.clear_hint"),
            Kind::Bool,
        ),
    ]
}

pub(super) fn probe_notice(data: &Value) -> String {
    if data["ok"] == true {
        tr!("deerflow.network.success", ms = data["latency_ms"], detail = data["note"].as_str().unwrap_or(""))
    } else {
        data["note"]
            .as_str()
            .unwrap_or(crate::i18n::label("deerflow.network.failed"))
            .to_owned()
    }
}

pub(super) fn source_label(proxy: &Value, independent: bool) -> &'static str {
    if independent {
        crate::i18n::label("deerflow.network.independent")
    } else if proxy["enabled"] == true {
        crate::i18n::label("deerflow.network.shared")
    } else {
        crate::i18n::label("deerflow.network.disabled")
    }
}

impl Waku {
    pub(in crate::app) fn deerflow_proxy_source(&self, independent: bool) -> String {
        let state = &self.deerflow_settings;
        let proxy = &state.draft.as_ref().unwrap_or(&Value::Null)["network"]["proxy"];
        let label = source_label(proxy, independent);
        if state.dirty || state.needs_apply {
            tr!("deerflow.network.source", label = label)
        } else {
            label.to_owned()
        }
    }
    pub(super) fn render_deerflow_network(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let proxy = &state.draft.as_ref().unwrap_or(&Value::Null)["network"]["proxy"];
        let advanced = state.network_advanced
            || state.search_target.as_deref().is_some_and(|path| {
                matches!(path, "/network/proxy/no_proxy" | "/network/proxy/clear_url")
            });
        let mut group = df_group(theme).child(df_label(
            crate::i18n::label("deerflow.search_fields.network_proxy"),
            crate::i18n::label("deerflow.network.shared_hint"),
            theme,
        ));
        for field in &state.fields {
            if matches!(
                field.path.as_str(),
                "/network/proxy/enabled" | "/network/proxy/url"
            ) {
                group = group.child(self.render_deerflow_field(field, theme, cx));
            }
        }
        group = group.child(df_button(
            "df-network-advanced",
            if advanced {
                crate::i18n::label("deerflow.network.less")
            } else {
                crate::i18n::label("deerflow.network.advanced")
            },
            state.busy(),
            advanced,
            theme,
            cx,
            move |this, _, cx| {
                this.deerflow_settings.network_advanced = !advanced;
                this.deerflow_settings.search_target = None;
                cx.notify();
            },
        ));
        if advanced {
            for field in &state.fields {
                if matches!(
                    field.path.as_str(),
                    "/network/proxy/no_proxy" | "/network/proxy/clear_url"
                ) {
                    group = group.child(self.render_deerflow_field(field, theme, cx));
                }
            }
        }
        group = group.child(df_button("df-network-test", if state.pending.as_deref() == Some("test-network") { crate::i18n::label("deerflow.network.testing") } else { crate::i18n::label("deerflow.settings.test_connection") },
            !state.can_edit_field("/network/proxy/url") || !state.errors.is_empty() || proxy["enabled"] != true,
            false, theme, cx, |this, _, cx| {
                if let Some(doc) = &this.deerflow_settings.draft {
                    let input = json!({"network": doc["network"]});
                    this.deerflow_settings.network_probe = None;
                    this.deerflow_request("test-network", input, cx);
                }
            })).child(df_label(crate::i18n::label("deerflow.network.test"), crate::i18n::label("deerflow.network.test_hint"), theme));
        if let Some(result) = &state.network_probe {
            group = group.child(df_label(crate::i18n::label("deerflow.network.result"), result.clone(), theme));
        }
        group.into_any_element()
    }
}
