use super::evolution::{ConfiguredModel, configured_models};
use super::*;
use gpui::RenderOnce;

struct Choice<'a> {
    key: &'a str,
    model_id: &'a str,
    caption: String,
}

fn group_choices<'a>(models: Vec<ConfiguredModel<'a>>) -> Vec<Choice<'a>> {
    let mut titles = HashMap::new();
    for model in &models {
        *titles.entry(model.title).or_insert(0) += 1;
    }
    let mut captions = HashMap::new();
    let mut choices = Vec::with_capacity(models.len());
    for model in models {
        let caption = if titles[model.title] > 1 {
            model.detailed_title()
        } else {
            model.title.to_owned()
        };
        *captions.entry(caption.clone()).or_insert(0) += 1;
        choices.push(Choice {
            key: model.key,
            model_id: model.model_id,
            caption,
        });
    }
    for choice in &mut choices {
        if captions[&choice.caption] > 1 {
            choice.caption = format!("{} · {}", choice.caption, choice.key);
        }
    }
    choices
}

fn supplier_groups(document: &Value) -> Vec<(String, Vec<Choice<'_>>)> {
    let mut groups = HashMap::new();
    let mut order = Vec::new();
    let mut names = HashMap::new();
    for model in configured_models(document) {
        let models = groups.entry(model.provider_id).or_insert_with(|| {
            let name = if model.provider_id.is_empty() {
                crate::i18n::label("deerflow.default_model.standalone")
            } else {
                model.provider_name
            };
            order.push((model.provider_id, name));
            *names.entry(name).or_insert(0) += 1;
            Vec::new()
        });
        models.push(model);
    }
    // Follow the conversation picker's catalog order, with standalone models last.
    order.sort_by_key(|(id, _)| id.is_empty());
    order
        .into_iter()
        .map(|(id, name)| {
            let label = if !id.is_empty() && names[name] > 1 {
                format!("{name} ({id})")
            } else {
                name.to_owned()
            };
            (label, group_choices(groups.remove(id).unwrap()))
        })
        .collect()
}

#[derive(IntoElement)]
pub(super) struct ModelPicker(pub(super) Entity<Waku>, pub(super) String);

impl RenderOnce for ModelPicker {
    fn render(self, window: &mut Window, cx: &mut App) -> impl IntoElement {
        let path = self.1;
        let (prefix, clear_label, group_label) = if path == "/runtime/auxiliary_model" {
            ("df-auxiliary", "deerflow.runtime.follow_main", "deerflow.runtime.auxiliary_model")
        } else {
            ("df-default", "deerflow.default_model.none", "deerflow.essentials.default_model")
        };
        self.0.update(cx, |app, cx| {
            let state = &app.deerflow_settings;
            let document = state.draft.as_ref().unwrap_or(&Value::Null);
            let current = document.pointer(&path).and_then(Value::as_str).unwrap_or_default();
            let disabled = !state.can_edit_field(&path);
            let theme = Theme::current(cx);
            let mut rows = div().w_full().min_w_0().flex().flex_col().gap(px(8.0));
            let mut selected_detail = None;
            let mut focused_detail = None;

            for (supplier, models) in supplier_groups(document) {
                let mut buttons = div()
                    .flex_1()
                    .min_w(px(140.0))
                    .max_w_full()
                    .flex()
                    .flex_wrap()
                    .gap(px(4.0));
                for model in models {
                    let key = model.key.to_owned();
                    let selected = model.key == current;
                    let detail = if model.model_id.is_empty() {
                        tr!("deerflow.default_model.local_name", name = model.key)
                    } else {
                        tr!("deerflow.default_model.model_id", model = model.model_id)
                    };
                    let focus = window.use_keyed_state(
                        SharedString::from(format!("{prefix}-focus-{key}")),
                        cx,
                        |_, cx| cx.focus_handle(),
                    );
                    let focus = focus.read(cx).clone();
                    if window.last_input_was_keyboard() && focus.is_focused(window) {
                        focused_detail = Some(detail.clone());
                    }
                    if selected {
                        selected_detail = Some(detail.clone());
                    }
                    let label = format!("{supplier} / {}", model.caption);
                    let button_id = SharedString::from(format!("{prefix}-model-{key}"));
                    let path = path.clone();
                    let button = df_button(
                        button_id.clone(),
                        div().min_w_0().truncate().child(model.caption),
                        disabled,
                        selected,
                        theme,
                        cx,
                        move |app, _, cx| app.deerflow_change(&path, json!(key), cx),
                    )
                    .debug_selector(|| button_id.to_string())
                    .track_focus(&focus)
                    .max_w_full()
                    .role(gpui::Role::RadioButton)
                    .aria_label(label)
                    .aria_description(detail.clone())
                    .aria_toggled(selected.into())
                    .tooltip(Tooltip::text(detail));
                    buttons = buttons.child(button);
                }
                rows = rows.child(
                    div()
                        .w_full()
                        .flex()
                        .flex_wrap()
                        .items_start()
                        .gap(px(8.0))
                        .child(
                            div()
                                .w(px(86.0))
                                .flex_none()
                                .pt(px(5.0))
                                .text_size(sp(12.5))
                                .font_weight(FontWeight::MEDIUM)
                                .text_color(theme.text)
                                .child(supplier),
                        )
                        .child(buttons),
                );
            }
            let clear_id = SharedString::from(format!("{prefix}-clear"));
            let clear = df_button(
                clear_id.clone(),
                crate::i18n::label(clear_label),
                disabled,
                current.is_empty(),
                theme,
                cx,
                move |app, _, cx| app.deerflow_change(&path, json!(""), cx),
            )
            .debug_selector(|| clear_id.to_string())
            .role(gpui::Role::RadioButton)
            .aria_label(crate::i18n::label(clear_label))
            .aria_toggled(current.is_empty().into());
            rows.child(
                div()
                    .w_full()
                    .flex()
                    .flex_wrap()
                    .items_center()
                    .justify_between()
                    .gap(px(8.0))
                    .border_t_1()
                    .border_color(theme.border)
                    .pt(px(8.0))
                    .child(clear)
                    .children(focused_detail.or(selected_detail).map(|detail| {
                        div()
                            .max_w_full()
                            .text_size(sp(12.0))
                            .text_color(theme.text_secondary)
                            .child(detail)
                    })),
            )
            .id(SharedString::from(format!("{prefix}-picker")))
            .role(gpui::Role::RadioGroup)
            .aria_label(crate::i18n::label(group_label))
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn groups_use_supplier_ids_and_preserve_local_model_keys() {
        let document = json!({
            "model_providers": [{"id":"a","name":"Relay"},{"id":"b","name":"Relay"},{"id":"unused"}],
            "models": [
                {"name":"legacy"},
                {"name":"b1","provider_id":"b","display_name":"Chat","model":"shared"},
                {"name":"a1","provider_id":"a","display_name":"Chat","model":"shared"},
                {"name":"b2","provider_id":"b","display_name":"Chat","model":"other"},
                {"name":"b3","provider_id":"b","display_name":"Chat","model":"shared"},
                {"name":"old","provider_id":"missing","model":"local"}
            ]
        });
        let groups = supplier_groups(&document);
        let rows: Vec<_> = groups
            .iter()
            .map(|(label, choices)| {
                (
                    label.as_str(),
                    choices
                        .iter()
                        .map(|m| (m.key, m.caption.as_str()))
                        .collect::<Vec<_>>(),
                )
            })
            .collect();
        assert_eq!(
            rows,
            [
                (
                    "Relay (b)",
                    vec![
                        ("b1", "Chat (shared) · b1"),
                        ("b2", "Chat (other)"),
                        ("b3", "Chat (shared) · b3")
                    ]
                ),
                ("Relay (a)", vec![("a1", "Chat")]),
                ("missing", vec![("old", "local")]),
                (crate::i18n::label("deerflow.default_model.standalone"), vec![("legacy", "legacy")]),
            ]
        );
        assert!(supplier_groups(&json!({"models":[]})).is_empty());
    }
}
