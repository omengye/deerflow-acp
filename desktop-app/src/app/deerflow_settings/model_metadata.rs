//! Model metadata lookup and enrichment run on the background executor.
use super::model_metadata_logic::{self as logic, MetadataChange, RequestGuard};
use super::models_dev::CatalogSnapshot;
use super::*;
use std::collections::{HashMap, HashSet};
use std::time::Duration;

const PAGE_SIZE: usize = 8;

#[derive(Default)]
pub(super) struct MetadataState {
    generation: u64,
    revision: u64,
    pending: bool,
    automatic_requested: bool,
    snapshot: Option<CatalogSnapshot>,
    candidates: Vec<usize>,
    page: usize,
    selected: Option<usize>,
    changes: Vec<MetadataChange>,
    checked: HashSet<&'static str>,
    guard: Option<RequestGuard>,
    notice: Option<String>,
    query: String,
    new_models: HashMap<usize, HashSet<String>>,
    automatic_values: HashMap<usize, HashMap<&'static str, Value>>,
}

impl MetadataState {
    pub(super) fn invalidate(&mut self) {
        self.generation += 1;
        self.revision += 1;
        self.pending = false;
        self.automatic_requested = false;
        self.candidates.clear();
        self.page = 0;
        self.selected = None;
        self.changes.clear();
        self.checked.clear();
        self.guard = None;
        self.notice = None;
    }

    pub(super) fn reset_draft(&mut self) {
        self.invalidate();
        self.new_models.clear();
        self.automatic_values.clear();
    }

    fn replace_catalog(&mut self, snapshot: CatalogSnapshot, indices: Vec<usize>) {
        self.snapshot = Some(snapshot);
        self.candidates = indices;
        self.page = 0;
        self.selected = None;
        self.changes.clear();
        self.checked.clear();
    }

    fn finish_lookup(
        &mut self,
        snapshot: CatalogSnapshot,
        indices: Vec<usize>,
        matched: Option<usize>,
        automatic: bool,
    ) -> Option<(usize, bool)> {
        self.notice = Some(
            if indices.is_empty() {
                crate::i18n::label("deerflow.metadata.no_match")
            } else if matched.is_none() {
                crate::i18n::label("deerflow.metadata.verify_provider")
            } else if snapshot.stale {
                crate::i18n::label("deerflow.metadata.cached")
            } else {
                crate::i18n::label("deerflow.metadata.matched")
            }
            .into(),
        );
        self.replace_catalog(snapshot, indices);
        matched.map(|index| (index, automatic))
    }

    pub(super) fn added(&mut self, index: usize) {
        self.invalidate();
        self.new_models.insert(index, HashSet::new());
    }

    pub(super) fn removed(&mut self, index: usize) {
        self.invalidate();
        self.new_models = std::mem::take(&mut self.new_models)
            .into_iter()
            .filter(|(i, _)| *i != index)
            .map(|(i, fields)| (if i > index { i - 1 } else { i }, fields))
            .collect();
        self.automatic_values = std::mem::take(&mut self.automatic_values)
            .into_iter()
            .filter(|(i, _)| *i != index)
            .map(|(i, fields)| (if i > index { i - 1 } else { i }, fields))
            .collect();
    }

    pub(super) fn edited(&mut self, path: &str) -> Vec<(&'static str, Value)> {
        let Some(rest) = path.strip_prefix("/models/") else {
            return Vec::new();
        };
        self.invalidate();
        if let Some((index, field)) = rest.split_once('/')
            && let Ok(index) = index.parse::<usize>()
        {
            if let Some(edited) = self.new_models.get_mut(&index) {
                edited.insert(field.to_owned());
            }
            if matches!(field, "provider" | "model" | "base_url") {
                return self
                    .automatic_values
                    .remove(&index)
                    .unwrap_or_default()
                    .into_iter()
                    .collect();
            }
            if let Some(values) = self.automatic_values.get_mut(&index) {
                if field == "api" {
                    return values
                        .remove("supports_image_generation")
                        .map(|original| vec![("supports_image_generation", original)])
                        .unwrap_or_default();
                }
                values.remove(field);
            }
        }
        Vec::new()
    }
}

// All potentially large scans happen on the background executor, never render.
fn candidates(
    snapshot: &CatalogSnapshot,
    model: &Value,
    query: &str,
) -> (Vec<usize>, Option<usize>) {
    if query.trim().is_empty() {
        let matches = logic::match_candidates(&snapshot.catalog, model);
        return (matches.indices, matches.automatic);
    }
    let terms: Vec<_> = query.split_whitespace().map(str::to_lowercase).collect();
    let indices = snapshot
        .catalog
        .entries
        .iter()
        .enumerate()
        .filter_map(|(index, entry)| {
            let haystack = format!(
                "{} {} {} {}",
                entry.provider_id, entry.provider_name, entry.model_id, entry.name
            )
            .to_lowercase();
            terms
                .iter()
                .all(|term| haystack.contains(term))
                .then_some(index)
        })
        .collect();
    (indices, None)
}

impl Waku {
    pub(super) fn deerflow_metadata_edited(&mut self, path: &str, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings;
        let restored = state.model_metadata.edited(path);
        let Some((index, _)) = path
            .strip_prefix("/models/")
            .and_then(|rest| rest.split_once('/'))
        else {
            return;
        };
        let Ok(index) = index.parse::<usize>() else {
            return;
        };
        // A different endpoint/model must never inherit unreviewed values
        // inferred for the previous identity. Explicit edits are retained.
        for (field, original) in restored {
            let path = format!("/models/{index}/{field}");
            if let Some(document) = state.draft.as_mut() {
                set_value(document, &path, original.clone());
            }
            if let Some(field) = state.fields.iter().find(|field| field.path == path)
                && let Some(slot) = field.slot
            {
                let text = match &original {
                    Value::Null => String::new(),
                    Value::Array(items) => items
                        .iter()
                        .filter_map(Value::as_str)
                        .collect::<Vec<_>>()
                        .join("\n"),
                    _ => original.to_string(),
                };
                state.input_text[slot] = text.clone();
                state.inputs[slot].update(cx, |input, cx| input.set_content(text, cx));
            }
        }
    }

    pub(super) fn deerflow_schedule_model_metadata(&mut self, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings;
        if !state
            .model_metadata
            .new_models
            .contains_key(&state.selected_model)
        {
            return;
        }
        state.model_metadata.automatic_requested = true;
        let generation = state.model_metadata.generation;
        cx.spawn(async move |this, cx| {
            cx.background_executor()
                .timer(Duration::from_millis(500))
                .await;
            let _ = this.update(cx, |this, cx| {
                if this.deerflow_settings.model_metadata.generation == generation {
                    this.deerflow_lookup_model_metadata(true, false, cx);
                }
            });
        })
        .detach();
    }

    fn deerflow_lookup_model_metadata(
        &mut self,
        automatic: bool,
        force: bool,
        cx: &mut Context<Self>,
    ) {
        let state = &mut self.deerflow_settings;
        if !state.can_edit() || state.model_metadata.pending {
            return;
        }
        let Some(model) = state
            .draft
            .as_ref()
            .and_then(|d| d["models"].get(state.selected_model))
            .cloned()
        else {
            return;
        };
        if automatic
            && model["model"]
                .as_str()
                .is_none_or(|id| id.trim().is_empty())
        {
            return;
        }
        state.model_metadata.invalidate();
        state.model_metadata.automatic_requested = automatic;
        state.model_metadata.query.clear();
        state
            .model_metadata_search
            .update(cx, |input, cx| input.set_content(String::new(), cx));
        state.model_metadata.pending = true;
        state.model_metadata.notice = Some(crate::i18n::label("deerflow.metadata.loading").into());
        let generation = state.model_metadata.generation;
        let guard = RequestGuard::capture(&model, state.model_metadata.revision);
        state.model_metadata.guard = Some(guard.clone());
        let daemon = self.daemon.clone();
        cx.spawn(async move |this, cx| {
            let result = cx
                .background_executor()
                .spawn(async move {
                    let catalog = if force {
                        models_dev::refresh(true, &daemon)
                    } else {
                        models_dev::catalog_for_use(&daemon)
                    };
                    catalog.map(|snapshot| {
                        let found = candidates(&snapshot, &model, "");
                        (snapshot, found)
                    })
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                this.deerflow_model_metadata_result(generation, &guard, result, automatic, cx)
            });
        })
        .detach();
        cx.notify();
    }

    fn deerflow_model_metadata_result(
        &mut self,
        generation: u64,
        guard: &RequestGuard,
        result: Result<(CatalogSnapshot, (Vec<usize>, Option<usize>)), String>,
        automatic: bool,
        cx: &mut Context<Self>,
    ) {
        let state = &mut self.deerflow_settings;
        if state.model_metadata.generation != generation {
            if automatic && result.is_ok() && state.model_metadata.automatic_requested {
                self.deerflow_schedule_model_metadata(cx);
            }
            return;
        }
        state.model_metadata.pending = false;
        let Some(model) = state
            .draft
            .as_ref()
            .and_then(|d| d["models"].get(state.selected_model))
        else {
            return;
        };
        if !guard.matches(model, state.model_metadata.revision) || !state.can_edit() {
            return;
        }
        match result {
            Err(error) => {
                state.model_metadata.notice =
                    Some(tr!("deerflow.metadata.unavailable", error = error))
            }
            Ok((snapshot, (indices, matched))) => {
                // Do not auto-select an unknown host, even with only one candidate.
                if let Some((index, automatic)) = state
                    .model_metadata
                    .finish_lookup(snapshot, indices, matched, automatic)
                {
                    self.deerflow_select_model_metadata(index, automatic, cx);
                }
            }
        }
        cx.notify();
    }

    fn deerflow_select_model_metadata(
        &mut self,
        index: usize,
        automatic: bool,
        cx: &mut Context<Self>,
    ) {
        let state = &mut self.deerflow_settings;
        let Some(model) = state
            .draft
            .as_ref()
            .and_then(|d| d["models"].get(state.selected_model))
        else {
            return;
        };
        let Some(entry) = state
            .model_metadata
            .snapshot
            .as_ref()
            .and_then(|s| s.catalog.entries.get(index))
        else {
            return;
        };
        let changes = if automatic {
            let edited = state.model_metadata.new_models.get(&state.selected_model);
            logic::automatic_patch(
                entry,
                model,
                edited.is_some(),
                edited.unwrap_or(&HashSet::new()),
            )
        } else {
            logic::suggested_patch(entry, model)
        };
        state.model_metadata.selected = Some(index);
        state.model_metadata.guard =
            Some(RequestGuard::capture(model, state.model_metadata.revision));
        state.model_metadata.changes = changes;
        state.model_metadata.checked = state
            .model_metadata
            .changes
            .iter()
            .map(|change| change.field)
            .collect();
        if automatic && !state.model_metadata.changes.is_empty() {
            self.deerflow_apply_model_metadata(true, cx);
        }
        cx.notify();
    }

    fn deerflow_apply_model_metadata(&mut self, automatic: bool, cx: &mut Context<Self>) {
        let state = &self.deerflow_settings;
        let index = state.selected_model;
        let Some(model) = state.draft.as_ref().and_then(|d| d["models"].get(index)) else {
            return;
        };
        if !state.can_edit()
            || state
                .model_metadata
                .guard
                .as_ref()
                .is_none_or(|g| !g.matches(model, state.model_metadata.revision))
        {
            return;
        }
        let changes: Vec<_> = state
            .model_metadata
            .changes
            .iter()
            .filter(|change| {
                state.model_metadata.checked.contains(change.field)
                    && state.can_edit_field(&format!("/models/{index}/{}", change.field))
                    && !state
                        .invalid_text
                        .contains_key(&format!("/models/{index}/{}", change.field))
            })
            .map(|change| {
                (
                    change.field,
                    change.current.clone(),
                    change.suggested.clone(),
                )
            })
            .collect();
        if changes.is_empty() {
            return;
        }
        // Apply a reviewed, bounded patch atomically to the current draft. Avoid
        // individual field handlers, which would reschedule automatic lookups.
        let state = &mut self.deerflow_settings;
        for (field, original, value) in changes {
            let path = format!("/models/{index}/{field}");
            set_value(state.draft.as_mut().unwrap(), &path, value);
            state.errors.remove(&path);
            if automatic {
                state
                    .model_metadata
                    .automatic_values
                    .entry(index)
                    .or_default()
                    .entry(field)
                    .or_insert(original);
            } else {
                if let Some(edited) = state.model_metadata.new_models.get_mut(&index) {
                    edited.insert(field.into());
                }
                if let Some(values) = state.model_metadata.automatic_values.get_mut(&index) {
                    values.remove(field);
                }
            }
        }
        state.dirty = true;
        state.edit_generation += 1;
        state.confirm_reload = false;
        state.model_metadata.invalidate();
        state.model_metadata.notice =
            Some(crate::i18n::label("deerflow.metadata.filled").into());
        self.deerflow_rebind(cx);
        cx.notify();
    }

    pub(in crate::app) fn deerflow_model_metadata_search(&mut self, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings;
        let query = state.model_metadata_search.read(cx).content().to_owned();
        if query == state.model_metadata.query {
            return;
        }
        state.model_metadata.invalidate();
        state.model_metadata.query = query.clone();
        let Some(snapshot) = state.model_metadata.snapshot.clone() else {
            return;
        };
        let Some(model) = state
            .draft
            .as_ref()
            .and_then(|d| d["models"].get(state.selected_model))
            .cloned()
        else {
            return;
        };
        let generation = state.model_metadata.generation;
        let guard = RequestGuard::capture(&model, state.model_metadata.revision);
        state.model_metadata.guard = Some(guard.clone());
        let daemon = self.daemon.clone();
        cx.spawn(async move |this, cx| {
            cx.background_executor()
                .timer(Duration::from_millis(180))
                .await;
            let (snapshot, found) = cx
                .background_executor()
                .spawn(async move {
                    let snapshot = models_dev::load_cached().unwrap_or(snapshot);
                    let found = candidates(&snapshot, &model, &query);
                    (snapshot, found)
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let state = &mut this.deerflow_settings;
                if state.model_metadata.generation != generation {
                    return;
                }
                state.model_metadata.replace_catalog(snapshot, found.0);
                state.model_metadata.notice = Some(
                    crate::i18n::label("deerflow.metadata.choose").into(),
                );
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    pub(super) fn render_model_metadata(&self, theme: Theme, cx: &mut Context<Self>) -> Div {
        let state = &self.deerflow_settings;
        let metadata = &state.model_metadata;
        let mut group = df_group(theme)
            .child(df_label(
                crate::i18n::label("deerflow.metadata.title"),
                crate::i18n::label("deerflow.metadata.hint"),
                theme,
            ))
            .child(
                div()
                    .flex()
                    .flex_wrap()
                    .gap(px(6.0))
                    .child(df_button(
                        "df-metadata-lookup",
                        if metadata.pending {
                            crate::i18n::label("deerflow.metadata.querying")
                        } else {
                            crate::i18n::label("deerflow.metadata.fill")
                        },
                        metadata.pending || !state.can_edit(),
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.deerflow_lookup_model_metadata(false, false, cx),
                    ))
                    .child(df_button(
                        "df-metadata-refresh",
                        crate::i18n::label("deerflow.metadata.refresh"),
                        metadata.pending || !state.can_edit(),
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.deerflow_lookup_model_metadata(false, true, cx),
                    )),
            );
        if let Some(notice) = &metadata.notice {
            group = group.child(
                div()
                    .text_size(sp(12.5))
                    .text_color(theme.text_secondary)
                    .child(notice.clone()),
            );
        }
        if let Some(model) = state
            .draft
            .as_ref()
            .and_then(|doc| doc["models"].get(state.selected_model))
        {
            group = group.child(df_label(
                crate::i18n::label("deerflow.metadata.source"),
                image_generation_capability::setting_hint(model),
                theme,
            ));
        }
        if let Some(snapshot) = &metadata.snapshot {
            let fetched = chrono::DateTime::from_timestamp(snapshot.fetched_at as i64, 0)
                .map(|date| {
                    date.with_timezone(&chrono::Local)
                        .format("%Y-%m-%d %H:%M")
                        .to_string()
                })
                .unwrap_or_else(|| crate::i18n::label("common.unknown_value").into());
            group = group.child(df_label(
                tr!(
                        "deerflow.metadata.updated",
                        fetched = fetched,
                        suffix = if snapshot.stale { crate::i18n::label("deerflow.metadata.cache_suffix") } else { "" }
                    ),
                snapshot.warning.clone().unwrap_or_default(),
                theme,
            ));
            group = group.child(TextField::new(
                "df-metadata-search",
                state.model_metadata_search.clone(),
            ));
            let count = metadata.candidates.len();
            for &index in metadata
                .candidates
                .iter()
                .skip(metadata.page * PAGE_SIZE)
                .take(PAGE_SIZE)
            {
                let entry = &snapshot.catalog.entries[index];
                group = group.child(
                    df_button(
                        SharedString::from(format!("df-metadata-candidate-{index}")),
                        format!("{} · {}", entry.provider_name, entry.model_id),
                        !state.can_edit(),
                        metadata.selected == Some(index),
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.deerflow_settings.model_metadata.generation += 1;
                            this.deerflow_settings.model_metadata.pending = false;
                            this.deerflow_settings.model_metadata.automatic_requested = false;
                            this.deerflow_select_model_metadata(index, false, cx);
                        },
                    )
                    .w_full()
                    .justify_start(),
                );
            }
            if count > PAGE_SIZE {
                group = group.child(
                    div()
                        .flex()
                        .gap(px(6.0))
                        .child(df_button(
                            "df-metadata-previous",
                            crate::i18n::label("common.previous_page"),
                            metadata.page == 0,
                            false,
                            theme,
                            cx,
                            |this, _, cx| {
                                this.deerflow_settings.model_metadata.page =
                                    this.deerflow_settings.model_metadata.page.saturating_sub(1);
                                cx.notify();
                            },
                        ))
                        .child(df_button(
                            "df-metadata-next",
                            tr!("deerflow.metadata.next", count = count),
                            (metadata.page + 1) * PAGE_SIZE >= count,
                            false,
                            theme,
                            cx,
                            |this, _, cx| {
                                this.deerflow_settings.model_metadata.page += 1;
                                cx.notify();
                            },
                        )),
                );
            }
        }
        if metadata.selected.is_some() {
            if metadata.changes.is_empty() {
                group = group.child(df_label(
                    crate::i18n::label("deerflow.metadata.no_diff"),
                    crate::i18n::label("deerflow.metadata.no_diff_hint"),
                    theme,
                ));
            }
            for change in &metadata.changes {
                let field = change.field;
                let label = match field {
                    "context_window" => crate::i18n::label("deerflow.models.context"),
                    "max_supported_output_tokens" => crate::i18n::label("deerflow.models.service_limit"),
                    "supports_vision" => crate::i18n::label("deerflow.models.vision"),
                    "supports_image_generation" => crate::i18n::label("deerflow.metadata.enable_generation"),
                    _ => crate::i18n::label("deerflow.search_fields.effort"),
                };
                group = group.child(df_button(
                    SharedString::from(format!("df-metadata-field-{field}")),
                    format!(
                        "{} {label}：{} → {}",
                        if metadata.checked.contains(field) {
                            "☑"
                        } else {
                            "☐"
                        },
                        display_value(&change.current),
                        display_value(&change.suggested)
                    ),
                    !state.can_edit_field(&format!("/models/{}/{field}", state.selected_model)),
                    metadata.checked.contains(field),
                    theme,
                    cx,
                    move |this, _, cx| {
                        // Reviewing a cached suggestion takes ownership of the
                        // panel; a background refresh must not reset choices.
                        this.deerflow_settings.model_metadata.generation += 1;
                        this.deerflow_settings.model_metadata.pending = false;
                        this.deerflow_settings.model_metadata.automatic_requested = false;
                        let checked = &mut this.deerflow_settings.model_metadata.checked;
                        if !checked.remove(field) {
                            checked.insert(field);
                        }
                        cx.notify();
                    },
                ));
            }
            if !metadata.changes.is_empty() {
                group = group.child(df_button(
                    "df-metadata-apply",
                    crate::i18n::label("deerflow.metadata.fill_selected"),
                    metadata.checked.is_empty() || !state.can_edit(),
                    false,
                    theme,
                    cx,
                    |this, _, cx| this.deerflow_apply_model_metadata(false, cx),
                ));
            }
        }
        group
    }
}

fn display_value(value: &Value) -> String {
    match value {
        Value::Null => crate::i18n::label("common.unset_value").into(),
        Value::Bool(value) => if *value { crate::i18n::label("common.affirmative") } else { crate::i18n::label("common.negative") }.into(),
        Value::Array(values) => values
            .iter()
            .filter_map(Value::as_str)
            .collect::<Vec<_>>()
            .join(" / "),
        _ => value.to_string(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn offline_lookup_auto_fills_only_exact_untouched_model_fields() {
        let entry = models_dev::CatalogEntry {
            provider_id: "openai".into(),
            provider_name: "OpenAI".into(),
            model_id: "sample".into(),
            canonical_id: None,
            name: "Sample".into(),
            api: None,
            context_window: Some(128_000),
            max_supported_output_tokens: Some(8192),
            supports_vision: Some(true),
            reasoning_efforts: vec![],
        };
        let snapshot = CatalogSnapshot {
            catalog: std::sync::Arc::new(models_dev::Catalog {
                entries: vec![entry],
            }),
            fetched_at: 1,
            stale: true,
            warning: None,
        };
        let mut state = MetadataState::default();
        state.added(0);
        state.edited("/models/0/context_window");
        let model = json!({"provider":"openai","model":"sample","context_window":42});
        let (indices, matched) = candidates(&snapshot, &model, "");
        assert_eq!(
            state.finish_lookup(snapshot.clone(), indices, matched, true),
            Some((0, true))
        );
        let patch = logic::automatic_patch(
            &snapshot.catalog.entries[0],
            &model,
            true,
            &state.new_models[&0],
        );
        assert!(patch.iter().any(|change| change.field == "supports_vision"));
        assert!(!patch.iter().any(|change| change.field == "context_window"));
        let (indices, matched) = candidates(
            &snapshot,
            &json!({"model":"sample","base_url":"https://other.example/v1"}),
            "",
        );
        assert_eq!(state.finish_lookup(snapshot, indices, matched, true), None);
    }

    #[test]
    fn metadata_edits_and_saves_invalidate_pending_results() {
        let mut state = MetadataState::default();
        state.added(2);
        let generation = state.generation;
        state.pending = true;
        state.edited("/models/2/supports_vision");
        assert!(state.generation > generation);
        assert!(!state.pending);
        assert!(state.new_models[&2].contains("supports_vision"));
        state.reset_draft();
        assert!(state.new_models.is_empty());
    }

    #[test]
    fn metadata_removal_preserves_field_protection_at_shifted_indices() {
        let mut state = MetadataState::default();
        state.added(1);
        state.added(2);
        state.edited("/models/2/context_window");
        state.removed(1);
        assert_eq!(state.new_models.len(), 1);
        assert!(state.new_models[&1].contains("context_window"));
    }

    #[test]
    fn metadata_identity_edit_reverts_only_automatic_values() {
        let mut state = MetadataState::default();
        state.added(0);
        state.automatic_values.insert(
            0,
            HashMap::from([
                ("context_window", json!(0)),
                ("supports_vision", json!(false)),
            ]),
        );
        assert!(state.edited("/models/0/supports_vision").is_empty());
        let reverted = state.edited("/models/0/model");
        assert_eq!(reverted, vec![("context_window", json!(0))]);
        assert!(state.new_models[&0].contains("supports_vision"));
        assert!(!state.automatic_values.contains_key(&0));
    }

    #[test]
    fn protocol_changes_only_revert_unreviewed_image_generation_values() {
        let mut state = MetadataState::default();
        state.added(0);
        state.automatic_values.insert(
            0,
            HashMap::from([
                ("context_window", json!(0)),
                ("supports_vision", json!(false)),
                ("supports_image_generation", json!(false)),
            ]),
        );
        let generation = state.generation;
        assert_eq!(
            state.edited("/models/0/api"),
            vec![("supports_image_generation", json!(false))]
        );
        assert!(state.generation > generation);
        assert_eq!(state.automatic_values[&0].len(), 2);
        state
            .automatic_values
            .get_mut(&0)
            .unwrap()
            .insert("supports_image_generation", json!(false));
        state.edited("/models/0/supports_image_generation");
        assert!(state.edited("/models/0/api").is_empty());
        assert!(state.new_models[&0].contains("supports_image_generation"));
    }

    #[test]
    fn metadata_refresh_removes_suggestions_for_deleted_catalog_model() {
        let mut state = MetadataState::default();
        state.selected = Some(3);
        state.changes.push(MetadataChange {
            field: "context_window",
            current: json!(0),
            suggested: json!(128000),
        });
        state.checked.insert("context_window");
        state.replace_catalog(
            CatalogSnapshot {
                catalog: std::sync::Arc::new(models_dev::Catalog::default()),
                fetched_at: 1,
                stale: false,
                warning: None,
            },
            Vec::new(),
        );
        assert!(state.selected.is_none());
        assert!(state.changes.is_empty());
        assert!(state.checked.is_empty());
    }

    #[test]
    fn metadata_save_cancels_automatic_retry_and_preserves_adopted_values() {
        let mut state = MetadataState::default();
        state.added(0);
        state.automatic_requested = true;
        state
            .automatic_values
            .insert(0, HashMap::from([("context_window", json!(0))]));
        state.reset_draft();
        assert!(!state.automatic_requested);
        assert!(state.edited("/models/0/base_url").is_empty());
        assert!(state.new_models.is_empty());
    }
}
