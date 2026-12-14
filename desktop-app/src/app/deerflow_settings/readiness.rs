//! Cached local checks; rendering never probes files, programs or the network.
use super::*;

impl Waku {
    pub(super) fn render_deerflow_readiness(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let mut group = df_group(theme)
            .child(df_label(crate::i18n::label("deerflow.readiness.title"), crate::i18n::label("deerflow.readiness.hint"), theme))
            .child(df_button("df-readiness-refresh", crate::i18n::label("deerflow.readiness.check"), state.busy(), false, theme, cx, |this, _, cx| {
                this.deerflow_request("check-readiness", json!({}), cx);
            }));
        if state.dirty || state.needs_apply {
            group = group.child(df_label(
                crate::i18n::label("deerflow.readiness.pending"),
                crate::i18n::label("deerflow.readiness.pending_hint"),
                theme,
            ));
        }
        if let Some(report) = &state.readiness {
            if state.saved_draft.as_ref().map(|d| &d["config_revision"])
                != Some(&report["config_revision"])
            {
                group = group.child(df_label(
                    crate::i18n::label("deerflow.readiness.expired"),
                    crate::i18n::label("deerflow.readiness.expired_hint"),
                    theme,
                ));
            } else {
                for item in report["items"].as_array().into_iter().flatten().take(8) {
                    let name = match item["id"].as_str() {
                        Some("model") => crate::i18n::label("deerflow.provider.default"),
                        Some("web_search") => crate::i18n::label("deerflow.readiness.search"),
                        Some("host_opencli") => crate::i18n::label("deerflow.readiness.browser"),
                        Some("commands") => crate::i18n::label("deerflow.readiness.command"),
                        _ => continue,
                    };
                    let status = match item["state"].as_str() {
                        Some("ready") => crate::i18n::label("deerflow.readiness.passed"),
                        Some("not_authorized") => crate::i18n::label("deerflow.readiness.unauthorized"),
                        Some("missing_credential") => crate::i18n::label("deerflow.readiness.credentials"),
                        Some("missing_dependency") => crate::i18n::label("deerflow.readiness.dependencies"),
                        Some("not_configured") => crate::i18n::label("common.unconfigured"),
                        _ => crate::i18n::label("deerflow.readiness.unverified"),
                    };
                    group = group.child(df_label(
                        format!("{name} · {status}"),
                        item["reason"].as_str().unwrap_or(crate::i18n::label("deerflow.readiness.repeat")).to_owned(),
                        theme,
                    ));
                }
            }
        }
        let mut links = div().flex().gap(px(6.0));
        for (section, label) in [
            (Section::Models, crate::i18n::label("deerflow.readiness.models")),
            (Section::Tools, crate::i18n::label("deerflow.readiness.tools")),
        ] {
            links = links.child(df_button(
                SharedString::from(format!("df-readiness-{label}")),
                label,
                state.busy(),
                false,
                theme,
                cx,
                move |this, _, cx| {
                    this.open_settings_page(
                        match section {
                            Section::Models => SettingsPage::DeerFlowModels,
                            _ => SettingsPage::DeerFlowTools,
                        },
                        cx,
                    );
                },
            ));
        }
        group.child(links).into_any_element()
    }
}
