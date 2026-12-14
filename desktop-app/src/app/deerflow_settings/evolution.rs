//! Shared model choices for settings. Skill evolution inherits the primary model.
use super::*;
use model_metadata_logic::string_field;
use std::collections::HashMap;

pub(super) struct ConfiguredModel<'a> {
    pub key: &'a str,
    pub title: &'a str,
    pub model_id: &'a str,
    pub provider_id: &'a str,
    pub provider_name: &'a str,
}

impl ConfiguredModel<'_> {
    pub(super) fn detailed_title(&self) -> String {
        if !self.model_id.is_empty() && self.model_id != self.title {
            format!("{} ({})", self.title, self.model_id)
        } else {
            self.title.to_owned()
        }
    }
}

pub(super) fn configured_models(document: &Value) -> impl Iterator<Item = ConfiguredModel<'_>> {
    let providers: HashMap<_, _> = document["model_providers"]
        .as_array()
        .into_iter()
        .flatten()
        .map(|row| (string_field(row, "id"), string_field(row, "name")))
        .collect();
    document["models"]
        .as_array()
        .into_iter()
        .flatten()
        .filter_map(move |model| {
            let key = model["name"].as_str()?;
            let model_id = string_field(model, "model");
            let title = match string_field(model, "display_name") {
                "" if model_id.is_empty() => key,
                "" => model_id,
                title => title,
            };
            let provider_id = string_field(model, "provider_id");
            Some(ConfiguredModel {
                key,
                title,
                model_id,
                provider_id,
                provider_name: providers
                    .get(provider_id)
                    .copied()
                    .filter(|label| !label.is_empty())
                    .unwrap_or(provider_id),
            })
        })
}

fn model_labels(document: &Value) -> Vec<(&str, String)> {
    let mut labels = Vec::new();
    let mut counts = HashMap::new();
    for model in configured_models(document) {
        let mut label = model.detailed_title();
        if !model.provider_id.is_empty() {
            label = format!("{} / {label}", model.provider_name);
        }
        *counts.entry(label.clone()).or_insert(0) += 1;
        labels.push((model.key, label));
    }
    for (name, label) in &mut labels {
        if counts[label.as_str()] > 1 {
            *label = format!("{label} · {name}");
        }
    }
    labels
}

pub(super) fn model_options(document: &Value, first: (Value, &str)) -> Vec<(Value, String)> {
    std::iter::once((first.0, first.1.to_owned()))
        .chain(
            model_labels(document)
                .into_iter()
                .map(|(name, label)| (json!(name), label)),
        )
        .collect()
}

pub(super) fn default_model_label(document: &Value) -> String {
    let name = string_field(document, "default_model");
    if name.is_empty() {
        return crate::i18n::label("common.unconfigured").into();
    }
    model_labels(document)
        .into_iter()
        .find(|(key, _)| *key == name)
        .map(|(_, label)| label)
        .unwrap_or_else(|| name.to_owned())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn provider_choices_show_the_model_and_keep_the_saved_reference() {
        let mut document = json!({
            "default_model": "model-7",
            "model_providers": [{"id":"primary","name":"主供应商"}, {"id":"backup","name":"备用供应商"}],
            "models": [
                {"name":"model-7","provider_id":"primary","model":"shared","display_name":"聊天模型"},
                {"name":"model-8","provider_id":"backup","model":"shared","display_name":"  "}
            ]
        });
        let options = model_options(&document, (json!(""), "未选择"));
        assert_eq!(
            options,
            [
                (json!(""), "未选择".into()),
                (json!("model-7"), "主供应商 / 聊天模型 (shared)".into()),
                (json!("model-8"), "备用供应商 / shared".into()),
            ]
        );
        assert_eq!(default_model_label(&document), options[1].1);
        document["default_model"] = options[2].0.clone();
        let reloaded: Value = serde_json::from_str(&document.to_string()).unwrap();
        assert_eq!(default_model_label(&reloaded), options[2].1);
    }

    #[test]
    fn standalone_choices_with_the_same_caption_remain_distinguishable() {
        let document = json!({"models":[
            {"name":"fast","model":"local"}, {"name":"careful","model":"local"},
            {"name":"draft"}
        ]});
        assert_eq!(
            model_options(&document, (Value::Null, "继承父模型")),
            [
                (Value::Null, "继承父模型".into()),
                (json!("fast"), "local · fast".into()),
                (json!("careful"), "local · careful".into()),
                (json!("draft"), "draft".into()),
            ]
        );
    }
}
