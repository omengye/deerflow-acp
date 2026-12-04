//! Shared model choices for settings. Skill evolution inherits the primary model.
use super::*;
use model_metadata_logic::string_field;
use std::collections::HashMap;

fn model_labels(document: &Value) -> Vec<(&str, String)> {
    let providers: HashMap<_, _> = document["model_providers"]
        .as_array()
        .into_iter()
        .flatten()
        .map(|row| (string_field(row, "id"), string_field(row, "name")))
        .collect();
    let mut labels = Vec::new();
    let mut counts = HashMap::new();
    for model in document["models"].as_array().into_iter().flatten() {
        let Some(name) = model["name"].as_str() else {
            continue;
        };
        let remote = string_field(model, "model");
        let display = string_field(model, "display_name");
        let mut label = match (display, remote) {
            ("", "") => name.to_owned(),
            ("", id) => id.to_owned(),
            (title, id) if !id.is_empty() && title != id => format!("{title} ({id})"),
            (title, _) => title.to_owned(),
        };
        let provider_id = string_field(model, "provider_id");
        if !provider_id.is_empty() {
            let provider = providers
                .get(provider_id)
                .copied()
                .filter(|name| !name.is_empty())
                .unwrap_or(provider_id);
            label = format!("{provider} / {label}");
        }
        *counts.entry(label.clone()).or_insert(0) += 1;
        labels.push((name, label));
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
        return "未配置".into();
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
