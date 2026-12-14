//! Native source configuration. All rendering reads the cached settings draft.
use super::*;

pub(super) fn fields(document: &Value, selected: usize) -> Vec<Field> {
    let mut fields = vec![
        Field::new(
            "/skill_sources/import_path",
            crate::i18n::label("deerflow.sources.import_path"),
            crate::i18n::label("deerflow.sources.import_hint"),
            Kind::Text,
        ),
        Field::new(
            "/skill_sources/export_root",
            crate::i18n::label("deerflow.sources.export_path"),
            crate::i18n::label("deerflow.sources.export_hint"),
            Kind::Text,
        ),
        Field::new(
            "/skill_sources/include_global",
            crate::i18n::label("deerflow.sources.use_global"),
            crate::i18n::label("deerflow.sources.use_hint"),
            Kind::OptionalBool,
        ),
    ];
    if let Some(items) = document["skill_sources"]["managed"].as_array() {
        if !items.is_empty() {
            let index = selected.min(items.len() - 1);
            for (key, label, hint, kind) in [
                (
                    "id",
                    crate::i18n::label("deerflow.sources.id"),
                    crate::i18n::label("deerflow.sources.id_hint"),
                    Kind::Text,
                ),
                (
                    "root",
                    crate::i18n::label("deerflow.sources.folder"),
                    crate::i18n::label("deerflow.sources.folder_hint"),
                    Kind::Text,
                ),
                (
                    "scope",
                    crate::i18n::label("deerflow.sources.scope"),
                    crate::i18n::label("deerflow.sources.scope_hint"),
                    Kind::Choice(&[("workspace", "deerflow.sources.workspace"), ("global", "deerflow.history.global")]),
                ),
                (
                    "workspace",
                    crate::i18n::label("deerflow.sources.workspace_directory"),
                    crate::i18n::label("deerflow.sources.workspace_hint"),
                    Kind::Text,
                ),
            ] {
                fields.push(Field::new(
                    format!("/skill_sources/managed/{index}/{key}"),
                    label,
                    hint,
                    kind,
                ));
            }
        }
    }
    fields
}

fn change_sources(document: &mut Value, selected: usize, add: bool) -> Result<usize, String> {
    let items = document["skill_sources"]["managed"]
        .as_array_mut()
        .ok_or(crate::i18n::label("deerflow.sources.invalid"))?;
    if add {
        if items.len() >= 32 {
            return Err(crate::i18n::label("deerflow.sources.limit").into());
        }
        let name = (1..)
            .map(|i| format!("managed-{i}"))
            .find(|name| !items.iter().any(|item| item["id"].as_str() == Some(name)))
            .unwrap();
        items.push(json!({"id":name,"root":"","scope":"workspace","workspace":""}));
        Ok(items.len() - 1)
    } else {
        if selected >= items.len() {
            return Err(crate::i18n::label("deerflow.sources.changed").into());
        }
        items.remove(selected);
        Ok(selected.min(items.len().saturating_sub(1)))
    }
}

impl Waku {
    fn deerflow_change_skill_sources(&mut self, add: bool, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings;
        if !state.can_edit_field("/skill_sources/managed") || !state.errors.is_empty() {
            return;
        }
        let Some(document) = &mut state.draft else {
            return;
        };
        match change_sources(document, state.selected_skill_source, add) {
            Ok(index) => state.selected_skill_source = index,
            Err(error) => {
                state.error = Some(error);
                cx.notify();
                return;
            }
        }
        state.dirty = true;
        state.edit_generation += 1;
        state.notice = None;
        state.error = None;
        state.confirm_reload = false;
        self.deerflow_rebind(cx);
        cx.notify();
    }

    pub(super) fn render_deerflow_skill_sources(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let Some(document) = &state.draft else {
            return div().into_any_element();
        };
        let items = document["skill_sources"]["managed"]
            .as_array()
            .map(Vec::as_slice)
            .unwrap_or(&[]);
        let selected = state
            .selected_skill_source
            .min(items.len().saturating_sub(1));
        let mut picker = div().flex().flex_wrap().gap(px(6.0));
        for (index, item) in items.iter().enumerate() {
            picker = picker.child(df_button(
                SharedString::from(format!("df-skill-source-{index}")),
                item["id"]
                    .as_str()
                    .filter(|id| !id.is_empty())
                    .unwrap_or(crate::i18n::label("deerflow.sources.unnamed"))
                    .to_owned(),
                state.busy() || !state.errors.is_empty(),
                index == selected,
                theme,
                cx,
                move |this, _, cx| {
                    if this.deerflow_settings.busy() || !this.deerflow_settings.errors.is_empty() {
                        return;
                    }
                    this.deerflow_settings.selected_skill_source = index;
                    this.deerflow_rebind(cx);
                    cx.notify();
                },
            ));
        }
        let editable = state.can_edit_field("/skill_sources/managed") && state.errors.is_empty();
        let mut group = df_group(theme)
            .child(df_label(crate::i18n::label("deerflow.groups.sources"), crate::i18n::label("deerflow.sources.hint"), theme))
            .child(picker)
            .child(div().flex().flex_wrap().gap(px(6.0))
                .child(df_button("df-source-add", crate::i18n::label("deerflow.sources.add"), !editable || items.len() >= 32, false, theme, cx,
                    |this, _, cx| this.deerflow_change_skill_sources(true, cx)))
                .child(df_button("df-source-remove", crate::i18n::label("deerflow.sources.remove"), !editable || items.is_empty(), false, theme, cx,
                    |this, _, cx| this.deerflow_change_skill_sources(false, cx))))
            .child(df_label(crate::i18n::label("deerflow.sources.published"), crate::i18n::label("deerflow.sources.published_hint"), theme));
        let source = &document["skill_sources"];
        let global = source["include_global"].as_bool().unwrap_or_else(|| {
            source["import_path"]
                .as_str()
                .is_some_and(|path| !path.is_empty())
        });
        group = group.child(df_label(
            crate::i18n::label("deerflow.sources.draft"),
            if global {
                crate::i18n::label("deerflow.sources.on")
            } else {
                crate::i18n::label("deerflow.sources.off")
            },
            theme,
        ));
        for path in document["skill_source_diagnostics"]
            .as_array()
            .into_iter()
            .flatten()
            .filter_map(Value::as_str)
        {
            group = group.child(df_label(crate::i18n::label("deerflow.sources.diagnostics"), path, theme));
        }
        group.into_any_element()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn deerflow_source_add_remove_preserves_other_settings_and_identity() {
        let mut document = json!({"skill_sources":{"import_path":"../skills","export_root":"../exports","include_global":null,"managed":[{"id":"managed-1","root":"../one","scope":"workspace","workspace":".."}]},"skill_evolution":{"enabled":false},"unrelated":{"token":"fixture"}});
        let original = document.clone();
        let index = change_sources(&mut document, 0, true).unwrap();
        assert_eq!(index, 1);
        assert_eq!(document["skill_sources"]["managed"][1]["id"], "managed-2");
        assert_eq!(
            document["skill_sources"]["managed"][0],
            original["skill_sources"]["managed"][0]
        );
        assert_eq!(document["skill_evolution"], original["skill_evolution"]);
        assert_eq!(change_sources(&mut document, 1, false).unwrap(), 0);
        assert_eq!(document, original);
        assert!(change_sources(&mut document, 7, false).is_err());
        assert_eq!(document, original);
    }

    #[test]
    fn deerflow_source_fields_are_native_and_selection_does_not_materialize_changes() {
        let document = json!({"skill_sources":{"managed":[{"id":"one","root":"relative","scope":"global","workspace":""}]}});
        let original = document.clone();
        let fields = fields(&document, 99);
        assert!(fields.iter().all(|field| !matches!(field.kind, Kind::Json)));
        assert!(
            fields
                .iter()
                .any(|field| field.path == "/skill_sources/managed/0/root")
        );
        assert_eq!(document, original);
    }
}
