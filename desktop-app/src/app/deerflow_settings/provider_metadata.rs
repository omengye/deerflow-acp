//! Field-level metadata for a provider import. The remote ID remains the routing ID.
use super::model_metadata_logic::{
    adapter, can_import_reasoning_efforts, matches_endpoint, provider_endpoint, string_field,
    supported_reasoning_efforts,
};
use super::models_dev::{Catalog, CatalogEntry};
use serde_json::Value;

const FIELDS: [&str; 4] = [
    "display_name",
    "context_window",
    "max_supported_output_tokens",
    "reasoning_efforts",
];

fn catalog_source(source: &str) -> bool {
    source == "models.dev" || source.starts_with("models.dev:")
}

pub(super) fn source_label(model: &Value, field: &str) -> String {
    let source = model["metadata_sources"][field].as_str().unwrap_or("");
    match source {
        "provider" => crate::i18n::label("deerflow.provider.source_provider").into(),
        "manual" => crate::i18n::label("deerflow.provider.source_manual").into(),
        "models.dev" => "models.dev".into(),
        _ if source.starts_with("models.dev:") => format!("models.dev · {}", &source[11..]),
        _ if field_value(model, field).is_some() => crate::i18n::label("deerflow.provider.source_config").into(),
        _ => "—".into(),
    }
}

pub(super) fn mark_manual(model: &mut Value, field: &str) {
    if string_field(model, "provider_id").is_empty() {
        return;
    }
    if FIELDS.contains(&field) {
        model["metadata_sources"][field] = "manual".into();
    } else if field == "thinking_parameter"
        && string_field(model, field) == "reasoning_effort"
        && model["reasoning_efforts"]
            .as_array()
            .is_some_and(|v| !v.is_empty())
    {
        model["metadata_sources"]["reasoning_efforts"] = "manual".into();
    }
}

fn clear_value(model: &mut Value, field: &str) {
    model[field] = match field {
        "display_name" => "".into(),
        "reasoning_efforts" => Value::Null,
        _ => 0.into(),
    };
    model["metadata_sources"]
        .as_object_mut()
        .unwrap()
        .remove(field);
}

/// Selecting another catalog association invalidates only catalog-owned facts.
pub(super) fn reset_catalog_values(model: &mut Value) {
    reset_values(model, catalog_source);
}

pub(super) fn reset_provider_values(model: &mut Value) {
    reset_values(model, |source| source == "provider");
}

fn reset_values(model: &mut Value, matches_source: impl Fn(&str) -> bool) {
    for field in FIELDS {
        if model["metadata_sources"][field]
            .as_str()
            .is_some_and(&matches_source)
        {
            if field == "reasoning_efforts" && model["thinking_parameter"] == "reasoning_effort" {
                model["metadata_sources"][field] = "manual".into();
            } else {
                clear_value(model, field);
            }
        }
    }
}

fn field_value(row: &Value, field: &str) -> Option<Value> {
    if field == "reasoning_efforts" {
        let levels = row[field].as_array()?;
        return Some(Value::Array(supported_reasoning_efforts(
            levels.iter().filter_map(Value::as_str),
        )));
    }
    if field == "display_name" {
        let name = row[field].as_str()?.trim();
        return (!name.is_empty()).then(|| name.into());
    }
    row[field]
        .as_u64()
        .filter(|n| (1..=1 << 30).contains(n))
        .map(Value::from)
}

fn from_entry(entry: &CatalogEntry, field: &str) -> Option<Value> {
    match field {
        "context_window" => entry.context_window.map(Value::from),
        "max_supported_output_tokens" => entry.max_supported_output_tokens.map(Value::from),
        "display_name" if entry.name != entry.model_id => Some(entry.name.clone().into()),
        "reasoning_efforts" => {
            let levels =
                supported_reasoning_efforts(entry.reasoning_efforts.iter().map(String::as_str));
            (!levels.is_empty()).then_some(Value::Array(levels))
        }
        _ => None,
    }
}

fn catalog_value(entries: &[&CatalogEntry], field: &str) -> Option<Value> {
    let mut values = entries.iter().map(|entry| from_entry(entry, field));
    // For selectable wire parameters each candidate must explicitly agree.
    if field == "reasoning_efforts" {
        let first = values.next()??;
        return values
            .all(|value| value.as_ref() == Some(&first))
            .then_some(first);
    }
    let mut known = values.flatten();
    let first = known.next()?;
    known.all(|value| value == first).then_some(first)
}

/// Only an exact routing ID or a persisted explicit association is eligible.
/// A private gateway using the OpenAI wire protocol may serve any model family.
fn entries_for<'a>(catalog: &'a Catalog, model: &Value, provider: &Value) -> Vec<&'a CatalogEntry> {
    let alias = string_field(model, "catalog_model");
    let id = if alias.is_empty() {
        string_field(model, "model")
    } else {
        alias
    };
    if id.is_empty() {
        return Vec::new();
    }
    let model_hint = string_field(model, "catalog_provider");
    let hint = if model_hint.is_empty() {
        string_field(provider, "catalog")
    } else {
        model_hint
    };
    let exact = catalog.by_id(id);
    if !hint.is_empty() {
        if let Some(row) = exact.iter().find(|row| row.provider_id == hint) {
            return vec![row];
        }
    } else {
        let wire = adapter(provider);
        let raw = string_field(provider, "base_url");
        let normalized = provider_endpoint(raw, wire);
        if let Some(row) = exact
            .iter()
            .find(|row| matches_endpoint(row, normalized.as_deref().unwrap_or(raw), wire))
        {
            return vec![row];
        }
    }
    // An explicit provider-qualified catalog name may point to an unqualified
    // row in the original vendor's catalog (e.g. openai/<id> on a relay).
    if let Some((owner, short)) = id.split_once('/')
        && (hint.is_empty() || hint == owner)
        && let Some(original) = catalog
            .by_id(short)
            .iter()
            .find(|row| row.provider_id == owner)
    {
        return vec![original];
    }
    if !hint.is_empty() {
        return Vec::new();
    }
    // A canonical ID explicitly published by the catalog, never a guess from
    // the model's spelling. Conflicting references fall through to consensus.
    let mut origins = exact.iter().filter_map(|row| row.canonical_id.as_deref());
    if let Some(canonical) = origins.next()
        && origins.all(|id| id == canonical)
        && let Some((owner, short)) = canonical.split_once('/')
        && let Some(origin) = catalog
            .by_id(short)
            .iter()
            .find(|row| row.provider_id == owner)
    {
        return vec![origin];
    }
    exact.iter().collect()
}

pub(super) fn enrich(
    model: &mut Value,
    provider: &Value,
    remote: Option<&Value>,
    catalog: Option<&Catalog>,
) {
    let id = string_field(model, "model").to_owned();
    let remote = remote.filter(|row| string_field(row, "id") == id);
    let entries = catalog
        .map(|catalog| entries_for(catalog, model, provider))
        .unwrap_or_default();
    for field in FIELDS {
        let previous_source = model["metadata_sources"][field].as_str().unwrap_or("");
        let is_effort = field == "reasoning_efforts";
        // Existing presets can predate provenance. Treat their explicit values
        // as user-owned, including an explicit setting equal to a catalog value.
        if previous_source == "manual"
            || (previous_source.is_empty() && field_value(model, field).is_some())
            || (is_effort && !can_import_reasoning_efforts(adapter(provider), model))
        {
            continue;
        }
        if let Some(value) = remote
            .and_then(|row| field_value(row, field))
            .filter(|value| field != "display_name" || value.as_str() != Some(&id))
        {
            model[field] = value;
            model["metadata_sources"][field] = "provider".into();
            continue;
        }
        if previous_source == "provider" && !(is_effort && remote.is_some()) {
            continue;
        }
        if let Some(value) = catalog_value(&entries, field) {
            model[field] = value;
            model["metadata_sources"][field] = if entries.len() == 1 {
                format!("models.dev:{}", entries[0].provider_id).into()
            } else {
                "models.dev".into()
            };
        } else if is_effort
            && (previous_source == "provider"
                || (catalog.is_some() && catalog_source(previous_source)))
        {
            // A fresh listing or catalog can withdraw previously advertised levels.
            // An offline refresh supplies neither and retains the last known evidence.
            clear_value(model, field);
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    fn record(provider: &str, output: u64) -> CatalogEntry {
        CatalogEntry {
            provider_id: provider.into(),
            provider_name: provider.into(),
            model_id: "shared".into(),
            canonical_id: None,
            name: "Shared".into(),
            api: None,
            context_window: Some(128_000),
            max_supported_output_tokens: Some(output),
            supports_vision: None,
            reasoning_efforts: vec![],
        }
    }

    #[test]
    fn provider_efforts_override_catalog_and_follow_new_evidence() {
        let mut entry = record("vendor", 4096);
        entry.reasoning_efforts = vec!["xhigh".into(), "high".into()];
        let catalog = Catalog {
            entries: vec![entry],
        };
        let provider = json!({"id":"gw", "catalog":"vendor", "provider":"openai"});
        let mut model = json!({"model":"shared", "provider_id":"gw"});
        enrich(&mut model, &provider, None, Some(&catalog));
        assert_eq!(model["reasoning_efforts"], json!(["high", "xhigh"]));
        assert_eq!(
            model["metadata_sources"]["reasoning_efforts"],
            "models.dev:vendor"
        );

        let live = json!({"id":"shared", "reasoning_efforts":["max","high","high","minimal"]});
        enrich(&mut model, &provider, Some(&live), Some(&catalog));
        assert_eq!(model["reasoning_efforts"], json!(["high", "max"]));
        assert_eq!(model["metadata_sources"]["reasoning_efforts"], "provider");
        enrich(&mut model, &provider, None, Some(&catalog));
        assert_eq!(model["reasoning_efforts"], json!(["high", "max"]));
        let none_supported = json!({"id":"shared", "reasoning_efforts":[]});
        enrich(&mut model, &provider, Some(&none_supported), Some(&catalog));
        assert_eq!(model["reasoning_efforts"], json!([]));
        enrich(
            &mut model,
            &provider,
            Some(&json!({"id":"shared"})),
            Some(&catalog),
        );
        assert_eq!(model["reasoning_efforts"], json!(["high", "xhigh"]));
        enrich(&mut model, &provider, None, None);
        assert_eq!(model["reasoning_efforts"], json!(["high", "xhigh"]));
        enrich(
            &mut model,
            &provider,
            None,
            Some(&Catalog { entries: vec![] }),
        );
        assert!(model["reasoning_efforts"].is_null());
    }

    #[test]
    fn ambiguous_catalog_efforts_need_positive_consensus_and_respect_the_wire_adapter() {
        let mut a = record("a", 4096);
        a.reasoning_efforts = vec!["max".into(), "high".into()];
        let mut catalog = Catalog {
            entries: vec![a, record("b", 4096)],
        };
        let provider = json!({"id":"gw","provider":"openai"});
        let mut model = json!({"model":"shared","provider_id":"gw"});
        enrich(&mut model, &provider, None, Some(&catalog));
        assert!(model["reasoning_efforts"].is_null());
        catalog.entries[1].reasoning_efforts = vec!["high".into(), "max".into()];
        enrich(&mut model, &provider, None, Some(&catalog));
        assert_eq!(model["reasoning_efforts"], json!(["high", "max"]));
        catalog.entries[1].reasoning_efforts = vec!["low".into()];
        enrich(&mut model, &provider, None, Some(&catalog));
        assert!(model["reasoning_efforts"].is_null());
        let live = json!({"id":"shared", "reasoning_efforts":["high"]});
        let claude = json!({"id":"gw","provider":"claude","catalog":"a"});
        enrich(&mut model, &claude, Some(&live), Some(&catalog));
        assert!(model["reasoning_efforts"].is_null());
    }

    #[test]
    fn persisted_and_manually_cleared_efforts_survive_rediscovery_and_rebinding() {
        let provider = json!({"id":"gw", "provider":"openai"});
        let live = json!({"id":"shared", "reasoning_efforts":["high","max"]});
        for original in [json!(["xhigh"]), json!([])] {
            let mut model =
                json!({"model":"shared","provider_id":"gw","reasoning_efforts":original});
            enrich(&mut model, &provider, Some(&live), None);
            assert_eq!(model["reasoning_efforts"], original);
        }
        let mut model = json!({"model":"shared","provider_id":"gw"});
        enrich(&mut model, &provider, Some(&live), None);
        model["thinking_parameter"] = "reasoning_effort".into();
        mark_manual(&mut model, "thinking_parameter");
        reset_provider_values(&mut model);
        enrich(
            &mut model,
            &provider,
            Some(&json!({"id":"shared","reasoning_efforts":["low"]})),
            None,
        );
        assert_eq!(model["reasoning_efforts"], json!(["high", "max"]));
        assert_eq!(model["metadata_sources"]["reasoning_efforts"], "manual");
        model["thinking_parameter"] = "".into();
        model["reasoning_efforts"] = Value::Null;
        mark_manual(&mut model, "reasoning_efforts");
        reset_catalog_values(&mut model);
        enrich(&mut model, &provider, Some(&live), None);
        assert!(model["reasoning_efforts"].is_null());
        assert_eq!(model["metadata_sources"]["reasoning_efforts"], "manual");
    }

    #[test]
    fn combines_live_and_catalog_per_field_and_preserves_overrides_on_refresh() {
        let catalog = Catalog {
            entries: vec![record("vendor", 8192)],
        };
        let provider = json!({"id":"gateway","base_url":"https://gw.example/v1"});
        let mut model = json!({"provider_id":"gateway","model":"shared","max_output_tokens":4096});
        let live = json!({"id":"shared","display_name":"Team chat","context_window":64000});
        enrich(&mut model, &provider, Some(&live), Some(&catalog));
        assert_eq!(model["context_window"], 64000);
        assert_eq!(model["max_supported_output_tokens"], 8192);
        assert_eq!(model["metadata_sources"]["context_window"], "provider");
        assert_eq!(
            model["metadata_sources"]["max_supported_output_tokens"],
            "models.dev:vendor"
        );
        assert_eq!(
            source_label(&model, "max_supported_output_tokens"),
            "models.dev · vendor"
        );
        assert_eq!(model["display_name"], "Team chat");
        mark_manual(&mut model, "context_window");
        model["context_window"] = 0.into();
        enrich(&mut model, &provider, Some(&live), Some(&catalog));
        assert_eq!(model["context_window"], 0);
        assert_eq!(model["max_output_tokens"], 4096);
    }

    #[test]
    fn ambiguous_limits_remain_unknown_and_explicit_alias_keeps_the_route_id() {
        let catalog = Catalog {
            entries: vec![record("a", 8000), record("b", 16000)],
        };
        let provider = json!({"base_url":"https://gw.example/v1"});
        let mut model =
            json!({"model":"internal-prod","provider_id":"gw","catalog_model":"shared"});
        enrich(&mut model, &provider, None, Some(&catalog));
        assert_eq!(model["context_window"], 128000);
        assert!(model["max_supported_output_tokens"].is_null());
        assert_eq!(model["metadata_sources"]["context_window"], "models.dev");
        model["catalog_provider"] = "b".into();
        reset_catalog_values(&mut model);
        enrich(&mut model, &provider, None, Some(&catalog));
        assert_eq!(model["model"], "internal-prod");
        assert_eq!(model["max_supported_output_tokens"], 16000);
        model["catalog_model"] = "missing".into();
        reset_catalog_values(&mut model);
        enrich(&mut model, &provider, None, Some(&catalog));
        assert_eq!(model["context_window"], 0);
    }

    #[test]
    fn exact_host_wins_over_canonical_and_unknown_names_stay_unassociated() {
        let mut hosted = record("relay", 4096);
        hosted.api = Some("https://relay.example/tenant/v1".into());
        hosted.canonical_id = Some("lab/shared".into());
        let catalog = Catalog {
            entries: vec![hosted, record("lab", 8192)],
        };
        let provider =
            json!({"provider":"openai", "base_url":"https://relay.example/tenant/v1/responses/"});
        let mut local = json!({"model":"shared","provider_id":"relay"});
        enrich(&mut local, &provider, None, Some(&catalog));
        assert_eq!(local["max_supported_output_tokens"], 4096);
        let other = json!({"provider":"openai", "base_url":"https://elsewhere.example/v1"});
        let mut forwarded = json!({"model":"shared","provider_id":"other"});
        enrich(&mut forwarded, &other, None, Some(&catalog));
        assert_eq!(forwarded["max_supported_output_tokens"], 8192);
        let mut private = json!({"model":"team-shared","provider_id":"other"});
        enrich(&mut private, &other, None, Some(&catalog));
        assert!(private.get("metadata_sources").is_none());
        private["catalog_model"] = "lab/shared".into();
        enrich(&mut private, &other, None, Some(&catalog));
        assert_eq!(private["max_supported_output_tokens"], 8192);
        assert_eq!(private["model"], "team-shared");
    }
}
