//! Shared model connections and the selectable model inventory for one connection.
use super::*;
use std::cell::OnceCell;
use std::collections::{BTreeMap, HashSet};
use std::rc::Rc;

const PAGE_SIZE: usize = 10;
const LIMIT_FIELDS: [&str; 2] = ["context_window", "max_supported_output_tokens"];
const MODEL_ACTION_WIDTH: f32 = 104.0;
const MODEL_ACTION_HEIGHT: f32 = 30.0;
const MODEL_TABLE_PADDING: f32 = 12.0;

fn model_action_button(button: Stateful<Div>) -> Stateful<Div> {
    button
        .w(px(MODEL_ACTION_WIDTH))
        .h(px(MODEL_ACTION_HEIGHT))
        .flex_none()
        .justify_center()
}

// The Windows regression uses GPUI's simulated window and no native window handles.
#[cfg(all(test, target_os = "windows"))]
#[path = "provider_editor_ui_tests.rs"]
pub(super) mod ui_tests;

struct Inventory {
    selected: BTreeMap<String, usize>,
    visible: Vec<String>,
    selectable: Rc<[String]>,
    removable: Rc<[String]>,
    batch_menu: OnceCell<ContextMenuHandle>,
}

impl Inventory {
    fn page_for(&self, model_id: &str) -> Option<usize> {
        self.visible
            .binary_search_by(|id| id.as_str().cmp(model_id))
            .ok()
            .map(|index| index / PAGE_SIZE)
    }

    fn new(
        doc: &Value,
        provider_id: &str,
        discovered: &BTreeMap<String, Value>,
        excluded: &BTreeMap<String, Value>,
        filter: &str,
    ) -> Self {
        let selected: BTreeMap<_, _> = doc["models"]
            .as_array()
            .into_iter()
            .flatten()
            .enumerate()
            .filter(|(_, row)| owner(row) == Some(provider_id))
            .filter_map(|(index, row)| Some((row["model"].as_str()?.to_owned(), index)))
            .collect();
        let mut visible: Vec<_> = selected
            .keys()
            .chain(discovered.keys())
            .chain(excluded.keys())
            .cloned()
            .collect();
        visible.sort_unstable();
        visible.dedup();
        if !filter.is_empty() {
            visible.retain(|id| {
                let name = selected
                    .get(id)
                    .map(|i| &doc["models"][*i])
                    .or_else(|| excluded.get(id))
                    .or_else(|| discovered.get(id))
                    .and_then(|model| model["display_name"].as_str())
                    .unwrap_or("");
                id.to_lowercase().contains(filter) || name.to_lowercase().contains(filter)
            });
        }
        let selectable = visible
            .iter()
            .filter(|id| !selected.contains_key(*id))
            .cloned()
            .collect();
        let removable = removable_model_indices(doc, provider_id, &visible)
            .iter()
            .map(|index| doc["models"][*index]["model"].as_str().unwrap().to_owned())
            .collect();
        Self {
            selected,
            visible,
            selectable,
            removable,
            batch_menu: OnceCell::new(),
        }
    }
}

pub(super) struct Editor {
    pub(super) selected: Option<String>,
    pub(super) has_standalone_models: bool,
    initialized: bool,
    pub(super) details: bool,
    preview_model: Option<String>,
    choose_alias: bool,
    advanced: bool,
    pub(super) show_key: bool,
    manual: Entity<TextInput>,
    manual_open: bool,
    discovered: BTreeMap<String, Value>,
    excluded: BTreeMap<String, Value>,
    catalog: Option<models_dev::CatalogSnapshot>,
    worker: bool,
    loading: bool,
    pending_save: Option<(String, u64)>,
    pending_catalogs: HashSet<String>,
    notice: String,
    page: usize,
    inventory: OnceCell<Inventory>,
    aliases: OnceCell<Vec<(String, String)>>,
}

impl Editor {
    pub(super) fn new(window: &mut Window, cx: &mut App) -> Self {
        Self {
            selected: None,
            has_standalone_models: false,
            initialized: false,
            details: false,
            preview_model: None,
            choose_alias: false,
            advanced: false,
            show_key: false,
            manual: cx.new(|cx| {
                TextInput::new(window, cx)
                    .multi_line()
                    .localized_placeholder("deerflow.provider.ids_placeholder")
            }),
            manual_open: false,
            discovered: BTreeMap::new(),
            excluded: BTreeMap::new(),
            catalog: None,
            worker: false,
            loading: false,
            pending_save: None,
            pending_catalogs: HashSet::new(),
            notice: String::new(),
            page: 0,
            inventory: OnceCell::new(),
            aliases: OnceCell::new(),
        }
    }

    pub(super) fn invalidate(&mut self) {
        self.refresh_view();
        self.discovered.clear();
        self.excluded.clear();
        self.notice.clear();
        self.loading = self.worker && !self.pending_catalogs.is_empty();
        self.pending_save = None;
        self.page = 0;
        self.details = false;
        self.preview_model = None;
        self.choose_alias = false;
        self.manual_open = false;
        self.show_key = false;
    }
    pub(super) fn refresh_view(&mut self) {
        self.inventory.take();
        self.aliases.take();
    }

    fn inventory(&self, doc: &Value, filter: &str) -> &Inventory {
        self.inventory.get_or_init(|| {
            Inventory::new(
                doc,
                self.selected.as_deref().unwrap_or(""),
                &self.discovered,
                &self.excluded,
                filter,
            )
        })
    }

    fn navigate_inventory(
        &mut self,
        doc: &Value,
        filter: &str,
        page: Option<usize>,
        selected_index: usize,
        model_error: bool,
    ) {
        if page.is_none() {
            self.inventory.take();
        }
        let inventory = self.inventory(doc, filter);
        let detail_page = doc["models"][selected_index]["model"]
            .as_str()
            .and_then(|id| inventory.page_for(id));
        let preview_page = self
            .preview_model
            .as_deref()
            .and_then(|id| inventory.page_for(id));
        let requested = page.unwrap_or_else(|| {
            if model_error && filter.is_empty() {
                detail_page.unwrap_or(0)
            } else {
                0
            }
        });
        self.page = requested.min(inventory.visible.len().saturating_sub(1) / PAGE_SIZE);
        if !model_error && detail_page != Some(self.page) {
            self.details = false;
            self.choose_alias = false;
        }
        if preview_page != Some(self.page) {
            self.preview_model = None;
        }
    }

    pub(super) fn field_edited(&mut self, path: &str) {
        let show_key = self.show_key;
        if !path.ends_with("/catalog") && !path.ends_with("/name") {
            if let Some(id) = &self.selected {
                self.pending_catalogs.remove(id);
            }
            self.invalidate();
        }
        self.show_key = show_key;
    }
    pub(super) fn reset_draft(&mut self) {
        self.pending_catalogs.clear();
        self.invalidate();
    }

    fn provider<'a>(&self, doc: &'a Value) -> Option<(usize, &'a Value)> {
        let id = self.selected.as_deref()?;
        doc["model_providers"]
            .as_array()?
            .iter()
            .enumerate()
            .find(|(_, p)| p["id"].as_str() == Some(id))
    }
    fn catalog(&self) -> Option<&models_dev::Catalog> {
        self.catalog
            .as_ref()
            .map(|snapshot| snapshot.catalog.as_ref())
    }

    pub(super) fn align_selection(&mut self, doc: &Value, index: &mut usize) {
        let models = doc["models"].as_array().map(Vec::as_slice).unwrap_or(&[]);
        self.has_standalone_models = models.iter().any(|row| !linked(row));
        let needs_fallback = match self.selected.as_ref() {
            Some(_) => self.provider(doc).is_none(),
            None => !self.initialized || !self.has_standalone_models,
        };
        self.initialized = true;
        if needs_fallback {
            let first = doc["model_providers"]
                .as_array()
                .into_iter()
                .flatten()
                .find_map(|provider| provider["id"].as_str().filter(|id| !id.is_empty()));
            if self.selected.as_deref() != first {
                self.invalidate();
                self.selected = first.map(str::to_owned);
            }
        }
        if models
            .get(*index)
            .is_none_or(|row| owner(row) != self.selected.as_deref())
        {
            self.details = false;
            self.choose_alias = false;
            if let Some(i) = models
                .iter()
                .position(|row| owner(row) == self.selected.as_deref())
            {
                *index = i;
            }
        }
    }

    pub(super) fn wait_to_save(&mut self, operation: &str, generation: u64) -> bool {
        if self.loading {
            self.pending_save = Some((operation.into(), generation));
        }
        self.loading
    }

    fn toggle_model_details(&mut self, doc: &Value, id: &str, selected_index: &mut usize) {
        let index = doc["models"].as_array().and_then(|models| {
            models
                .iter()
                .position(|model| owner(model) == self.selected.as_deref() && model["model"] == id)
        });
        self.choose_alias = false;
        if let Some(index) = index {
            self.details = index != *selected_index || !self.details;
            *selected_index = index;
            self.preview_model = None;
        } else {
            self.details = false;
            self.preview_model = (self.preview_model.as_deref() != Some(id)).then(|| id.to_owned());
        }
    }

    pub(super) fn reveal_field(&mut self, doc: &Value, path: &str, index: usize) {
        let provider = if path.starts_with("/model_providers/") {
            doc["model_providers"][index]["id"].as_str()
        } else {
            owner(&doc["models"][index])
        };
        if self.selected.as_deref() != provider {
            self.invalidate();
            self.selected = provider.map(str::to_owned);
        }
        self.initialized = true;
        self.advanced = true;
        self.preview_model = None;
        self.choose_alias = path.ends_with("/catalog_model") || path.ends_with("/catalog_provider");
        self.details = path.starts_with("/models/");
    }

    pub(super) fn connection_field(&self, doc: &Value, target: &str) -> Option<String> {
        let field = target.rsplit('/').next()?;
        if !matches!(
            field,
            "base_url" | "api_key" | "provider" | "api" | "clear_api_key"
        ) {
            return None;
        }
        Some(format!(
            "/model_providers/{}/{field}",
            self.provider(doc)?.0
        ))
    }

    pub(super) fn prepare_fields(&self, state: &DeerFlowSettings, fields: &mut Vec<Field>) {
        let Some(doc) = state.draft.as_ref() else {
            return;
        };
        let selected_model = &doc["models"][state.selected_model];
        if owner(selected_model) != self.selected.as_deref() {
            fields.clear();
        }
        let Some((index, _)) = self.provider(doc) else {
            return;
        };
        fields.retain(|f| {
            !matches!(
                f.path.rsplit('/').next(),
                Some("model" | "provider" | "api" | "api_key" | "clear_api_key" | "base_url")
            )
        });
        for (key, label, hint) in [
            ("name", crate::i18n::label("deerflow.provider.name"), crate::i18n::label("deerflow.provider.provider_name")),
            ("base_url", "Base URL", "https://api.example.com/v1"),
            (
                "api_key",
                "API Key",
                crate::i18n::label("deerflow.provider.key_hint"),
            ),
            (
                "catalog",
                crate::i18n::label("deerflow.provider.catalog"),
                crate::i18n::label("deerflow.provider.catalog_hint"),
            ),
        ] {
            fields.push(Field::new(
                format!("/model_providers/{index}/{key}"),
                label,
                hint,
                Kind::Text,
            ));
        }
        if owner(selected_model) == self.selected.as_deref() {
            for (key, label, hint) in [
                ("catalog_model", crate::i18n::label("deerflow.provider.standard_id"), crate::i18n::label("deerflow.provider.id_hint")),
                ("catalog_provider", crate::i18n::label("deerflow.provider.catalog_id"), crate::i18n::label("deerflow.provider.optional_hint")),
            ] {
                fields.push(Field::new(
                    format!("/models/{}/{key}", state.selected_model),
                    label,
                    hint,
                    Kind::Text,
                ));
            }
        }
    }
}

fn owner(row: &Value) -> Option<&str> {
    row["provider_id"].as_str().filter(|id| !id.is_empty())
}

fn selected_model_has_error(state: &DeerFlowSettings) -> bool {
    if state.errors.is_empty() {
        return false;
    }
    let prefix = format!("/models/{}/", state.selected_model);
    state.errors.keys().any(|path| path.starts_with(&prefix))
}

pub(super) fn linked(row: &Value) -> bool {
    owner(row).is_some()
}

pub(super) fn new_model(name: String) -> Value {
    json!({"original_name":"", "name":name, "display_name":"", "description":"", "provider":"openai", "api":"auto", "model":"", "base_url":"", "api_key":"", "api_key_configured":false, "api_key_literal":false, "clear_api_key":false, "supports_vision":false, "supports_audio":false, "supports_image_generation":false, "context_window":0, "max_output_tokens":0, "max_supported_output_tokens":0, "output_token_parameter":"auto"})
}

pub(super) fn field_changed(doc: &mut Value, path: &str) {
    let Some((root, field)) = path.rsplit_once('/') else {
        return;
    };
    if root.starts_with("/models/") {
        if let Some(model) = doc.pointer_mut(root).filter(|model| linked(model)) {
            if matches!(field, "catalog_model" | "catalog_provider") {
                provider_metadata::reset_catalog_values(model);
            } else {
                provider_metadata::mark_manual(model, field);
            }
        }
    } else if root.starts_with("/model_providers/")
        && matches!(field, "catalog" | "base_url" | "provider" | "api")
    {
        let Some(id) = doc
            .pointer(root)
            .and_then(|p| p["id"].as_str())
            .map(str::to_owned)
        else {
            return;
        };
        if let Some(models) = doc["models"].as_array_mut() {
            for model in models.iter_mut().filter(|row| owner(row) == Some(&id)) {
                provider_metadata::reset_catalog_values(model);
                if field != "catalog" {
                    provider_metadata::reset_provider_values(model);
                }
            }
        }
    }
}

fn parse_ids(text: &str) -> Result<Vec<String>, String> {
    let mut seen = HashSet::new();
    let mut ids = Vec::new();
    for id in text
        .split([',', '，', '\r', '\n'])
        .map(str::trim)
        .filter(|id| !id.is_empty())
    {
        if id.chars().count() > 256 || id.chars().any(char::is_control) {
            return Err(crate::i18n::label("deerflow.provider.invalid_id").into());
        }
        if seen.insert(id) {
            ids.push(id.to_owned());
        }
    }
    if ids.is_empty() {
        return Err(crate::i18n::label("deerflow.provider.id_required").into());
    }
    Ok(ids)
}

fn fresh_model(provider: &Value, remote_id: &str, names: &mut HashSet<String>) -> Value {
    let mut number = names.len() + 1;
    let mut name = remote_id.to_owned();
    while !names.insert(name.clone()) {
        name = format!("model-{number}");
        number += 1;
    }
    let mut model = new_model(name);
    model["provider_id"] = provider["id"].clone();
    model["model"] = remote_id.into();
    model["provider"] = provider["provider"].clone();
    model["api"] = provider["api"].clone();
    model
}

fn remote_index(data: &Value) -> BTreeMap<String, Value> {
    data["models"]
        .as_array()
        .into_iter()
        .flatten()
        .filter_map(|row| {
            let id = row["id"].as_str()?.trim();
            (!id.is_empty()).then(|| (id.to_owned(), row.clone()))
        })
        .collect()
}

fn model_removal_guard(doc: &Value, model: &Value) -> Option<&'static str> {
    let name = model["name"].as_str()?;
    if doc["default_model"] == name {
        return Some(crate::i18n::label("deerflow.provider.default"));
    }
    if ["model_name", "auxiliary_model", "permission_review_model"]
        .iter()
        .any(|key| doc["runtime"][*key] == name)
    {
        return Some(crate::i18n::label("deerflow.provider.in_runtime"));
    }
    if name != "inherit"
        && ["agents", "custom_agents"].iter().any(|key| {
            doc["subagents"][*key]
                .as_object()
                .into_iter()
                .flat_map(|v| v.values())
                .any(|role| role["model"] == name)
        })
    {
        return Some(crate::i18n::label("deerflow.provider.in_role"));
    }
    (doc["models"].as_array()?.len() <= 1).then_some(crate::i18n::label("deerflow.provider.keep_one"))
}

// Follow configuration order so removing all eligible rows always keeps the
// same final model, independently of the current filter, sort or page.
fn removable_model_indices(doc: &Value, provider_id: &str, ids: &[String]) -> Vec<usize> {
    let Some(models) = doc["models"].as_array() else {
        return Vec::new();
    };
    let targets: HashSet<&str> = ids.iter().map(String::as_str).collect();
    models
        .iter()
        .enumerate()
        .filter(|(_, row)| {
            owner(row) == Some(provider_id)
                && row["model"].as_str().is_some_and(|id| targets.contains(id))
                && model_removal_guard(doc, row).is_none()
        })
        .take(models.len().saturating_sub(1))
        .map(|(index, _)| index)
        .collect()
}

fn quantity(model: &Value, key: &str) -> String {
    let Some(n) = model[key].as_u64().filter(|n| *n > 0) else {
        return "—".into();
    };
    let raw = n.to_string();
    let mut formatted = String::new();
    for (i, digit) in raw.chars().enumerate() {
        if i > 0 && (raw.len() - i) % 3 == 0 {
            formatted.push(',');
        }
        formatted.push(digit);
    }
    formatted
}

fn provider_field_row(left: Div, right: Div) -> Div {
    let column = |cell: Div| cell.flex_1().flex_basis(px(234.0)).min_w_0();
    div()
        .w_full()
        .flex()
        .flex_wrap()
        .items_start()
        .gap(px(10.0))
        .child(column(left))
        .child(column(right))
}

fn section_title(text: impl Into<SharedString>, theme: Theme) -> Div {
    div()
        .text_size(sp(16.0))
        .font_weight(FontWeight::SEMIBOLD)
        .text_color(theme.text)
        .child(text.into())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[gpui::test]
    fn provider_form_fields_align_and_wrap_together(cx: &mut gpui::TestAppContext) {
        struct Form;
        impl Render for Form {
            fn render(&mut self, _: &mut Window, _: &mut Context<Self>) -> impl IntoElement {
                let field =
                    |name: &'static str| div().h(px(28.0)).debug_selector(move || name.into());
                div()
                    .w_full()
                    .flex()
                    .flex_col()
                    .child(provider_field_row(field("name"), field("protocol")))
                    .child(provider_field_row(field("url"), field("key")))
            }
        }
        let (_, cx) = cx.add_window_view(|_, _| Form);
        for (width, two_columns) in [(760.0, true), (400.0, false)] {
            cx.simulate_resize(gpui::size(px(width), px(300.0)));
            cx.run_until_parked();
            let name = cx.debug_bounds("name").unwrap();
            let url = cx.debug_bounds("url").unwrap();
            let protocol = cx.debug_bounds("protocol").unwrap();
            let key = cx.debug_bounds("key").unwrap();
            assert_eq!((name.left(), name.right()), (url.left(), url.right()));
            assert_eq!(
                (protocol.left(), protocol.right()),
                (key.left(), key.right())
            );
            if two_columns {
                assert!(name.right() < protocol.left());
                assert_eq!(url.top(), key.top());
            } else {
                assert_eq!(name.size.width, px(width));
                assert!(name.bottom() <= protocol.top() && url.bottom() <= key.top());
            }
        }
    }

    #[test]
    fn provider_batch_keeps_remote_ids_and_assigns_unique_local_names() {
        let ids = parse_ids(" custom/v1, other\r\ncustom/v1，last").unwrap();
        assert_eq!(ids, ["custom/v1", "other", "last"]);
        let provider = json!({"id":"relay","provider":"openai","api":"responses"});
        let mut occupied = HashSet::from(["custom/v1".into(), "model-3".into()]);
        let model = fresh_model(&provider, &ids[0], &mut occupied);
        assert_eq!(model["model"], "custom/v1");
        assert_eq!(model["name"], "model-4");
        assert_eq!(owner(&model), Some("relay"));
        assert!(parse_ids("   , ").is_err());
    }

    #[test]
    fn changing_relay_metadata_keeps_manual_overrides_and_other_connections() {
        let mut doc = json!({"model_providers":[{"id":"relay"}],"models":[
            {"provider_id":"relay", "context_window":128000, "max_supported_output_tokens":8192,
             "display_name":"Mine", "metadata_sources":{"context_window":"provider","max_supported_output_tokens":"models.dev:openai","display_name":"manual"}},
            {"provider_id":"other", "context_window":100,"metadata_sources":{"context_window":"provider"}}]});
        field_changed(&mut doc, "/model_providers/0/catalog");
        assert_eq!(doc["models"][0]["context_window"], 128000);
        assert_eq!(doc["models"][0]["max_supported_output_tokens"], 0);
        field_changed(&mut doc, "/model_providers/0/base_url");
        assert_eq!(doc["models"][0]["context_window"], 0);
        assert_eq!(doc["models"][0]["display_name"], "Mine");
        assert_eq!(doc["models"][1]["context_window"], 100);
        field_changed(&mut doc, "/models/0/context_window");
        assert_eq!(
            doc["models"][0]["metadata_sources"]["context_window"],
            "manual"
        );
    }

    #[test]
    fn permission_reviewer_protects_only_the_selected_configuration() {
        let mut doc = json!({
            "models": [{"name": "main", "model": "same"}, {"name": "judge", "model": "same"}],
            "runtime": {"permission_review_model": "judge"}
        });
        assert_eq!(model_removal_guard(&doc, &doc["models"][0]), None);
        assert!(model_removal_guard(&doc, &doc["models"][1]).is_some());
        doc["runtime"]["permission_review_model"] = json!("");
        assert_eq!(model_removal_guard(&doc, &doc["models"][1]), None);
        doc["runtime"]["auxiliary_model"] = json!("judge");
        assert!(model_removal_guard(&doc, &doc["models"][1]).is_some());
        assert_eq!(model_removal_guard(&doc, &doc["models"][0]), None);
        doc["runtime"]["auxiliary_model"] = json!("");
        assert_eq!(model_removal_guard(&doc, &doc["models"][1]), None);
    }

    #[test]
    fn provider_rows_distinguish_protected_routes_by_configuration_name() {
        let mut doc = json!({
            "models": [{"name":"main","model":"shared","provider_id":"a"},
                       {"name":"other","model":"shared","provider_id":"b"}],
            "default_model":"main", "runtime":{"model_name":"fast"},
            "subagents":{"agents":{"lead":{"model":"lead-model"}},"custom_agents":{"author":{"model":"writer"}}}
        });
        for (name, expected) in [
            ("main", Some(crate::i18n::label("deerflow.provider.default"))),
            ("fast", Some(crate::i18n::label("deerflow.provider.in_runtime"))),
            ("lead-model", Some(crate::i18n::label("deerflow.provider.in_role"))),
            ("writer", Some(crate::i18n::label("deerflow.provider.in_role"))),
            ("other", None),
        ] {
            assert_eq!(model_removal_guard(&doc, &json!({"name":name})), expected);
        }
        doc["default_model"] = "other".into();
        assert_eq!(model_removal_guard(&doc, &doc["models"][0]), None);
        assert_eq!(
            model_removal_guard(&doc, &doc["models"][1]),
            Some(crate::i18n::label("deerflow.provider.default"))
        );
        doc["models"] = json!([{"name":"last"}]);
        assert_eq!(
            model_removal_guard(&doc, &doc["models"][0]),
            Some(crate::i18n::label("deerflow.provider.keep_one"))
        );
    }

    #[test]
    fn batch_actions_count_only_changes_across_all_filtered_pages() {
        let models: Vec<_> = (0..=PAGE_SIZE)
            .map(|n| json!({"name":format!("route-{n}"), "model":format!("match-{n}"), "provider_id":"a"}))
            .collect();
        let mut doc = json!({"models":models, "default_model":"route-0"});
        let discovered = BTreeMap::from([
            ("new".into(), json!({"display_name":"Match by title"})),
            ("unrelated".into(), json!({})),
        ]);
        let excluded =
            BTreeMap::from([("restored".into(), json!({"display_name":"Match removed"}))]);
        let view = Inventory::new(&doc, "a", &discovered, &excluded, "match");
        assert!(view.visible.len() > PAGE_SIZE);
        assert_eq!(view.selectable.as_ref(), ["new", "restored"]);
        assert_eq!(view.removable.len(), PAGE_SIZE);
        let indices = removable_model_indices(&doc, "a", &view.removable);
        assert_eq!(indices, (1..=PAGE_SIZE).collect::<Vec<_>>());
        assert!(removable_model_indices(&doc, "b", &view.removable).is_empty());

        // A draft can have no explicit default. Bulk removal still leaves one row.
        doc["default_model"] = "".into();
        let view = Inventory::new(&doc, "a", &discovered, &excluded, "match");
        assert_eq!(view.removable.len(), PAGE_SIZE);
        assert_eq!(
            removable_model_indices(&doc, "a", &view.removable),
            (0..PAGE_SIZE).collect::<Vec<_>>()
        );
    }

    #[gpui::test]
    fn hidden_details_close_unless_the_model_needs_a_validation_fix(cx: &mut gpui::TestAppContext) {
        cx.add_empty_window().update(|window, cx| {
            let mut editor = Editor::new(window, cx);
            editor.selected = Some("relay".into());
            let mut doc = json!({"models":[]});
            for n in 0..=PAGE_SIZE {
                doc["models"].as_array_mut().unwrap().push(
                    json!({"provider_id":"relay","name":format!("alias-{n}"),"model":format!("m-{n:02}")}),
                );
            }
            let mut index = 0;
            editor.toggle_model_details(&doc, "m-10", &mut index);
            editor.navigate_inventory(&doc, "", Some(1), index, false);
            assert!(editor.details);
            editor.navigate_inventory(&doc, "", Some(0), index, false);
            assert!(!editor.details);
            editor.toggle_model_details(&doc, "m-10", &mut index);
            editor.navigate_inventory(&doc, "m-01", None, index, true);
            assert!(editor.details);
            assert_eq!(editor.page, 0);
            editor.navigate_inventory(&doc, "", None, index, true);
            assert!(editor.details);
            assert_eq!(editor.page, 1);
            editor.navigate_inventory(&doc, "m-01", None, index, false);
            assert!(!editor.details);
        });
    }

    #[gpui::test]
    fn model_name_previews_unselected_rows_and_opens_details_for_the_selected_provider(
        cx: &mut gpui::TestAppContext,
    ) {
        cx.add_empty_window().update(|window, cx| {
            let mut editor = Editor::new(window, cx);
            editor.selected = Some("relay".into());
            let doc = json!({"models":[
                {"provider_id":"other","model":"shared"},
                {"provider_id":"relay","model":"shared"},
                {"provider_id":"other","model":"new"}
            ]});
            let mut index = 0;
            editor.toggle_model_details(&doc, "new", &mut index);
            assert_eq!(editor.preview_model.as_deref(), Some("new"));
            assert!(!editor.details);
            assert_eq!(index, 0);
            editor.toggle_model_details(&doc, "new", &mut index);
            assert!(editor.preview_model.is_none());
            editor.toggle_model_details(&doc, "shared", &mut index);
            assert!(editor.details);
            assert_eq!(index, 1);
            editor.toggle_model_details(&doc, "new", &mut index);
            assert!(!editor.details);
            assert_eq!(index, 1);
            editor.invalidate();
            assert!(editor.preview_model.is_none());
        });
    }

    #[gpui::test]
    fn provider_uses_offline_catalog_and_adopts_a_new_snapshot_without_overwriting_manual_limits(
        cx: &mut gpui::TestAppContext,
    ) {
        cx.add_empty_window().update(|window, cx| {
            let mut editor = Editor::new(window, cx);
            let mut model = json!({"provider_id":"relay","model":"sample","context_window":42,
                "metadata_sources":{"context_window":"manual"}});
            for (limit, stale) in [(8192, true), (16384, false)] {
                let entry = models_dev::CatalogEntry {
                    provider_id: "vendor".into(),
                    provider_name: "Vendor".into(),
                    model_id: "sample".into(),
                    canonical_id: None,
                    name: "Sample".into(),
                    api: None,
                    context_window: Some(128_000),
                    max_supported_output_tokens: Some(limit),
                    supports_vision: None,
                    reasoning_efforts: vec![],
                };
                editor.catalog = Some(models_dev::CatalogSnapshot {
                    catalog: std::sync::Arc::new(models_dev::Catalog {
                        entries: vec![entry],
                    }),
                    fetched_at: 1,
                    stale,
                    warning: None,
                });
                provider_metadata::enrich(
                    &mut model,
                    &json!({"id":"relay","catalog":"vendor"}),
                    None,
                    editor.catalog(),
                );
                assert_eq!(model["max_supported_output_tokens"], limit);
                assert_eq!(model["context_window"], 42);
            }
        });
    }
}

impl Waku {
    fn provider_changed(&mut self, cx: &mut Context<Self>) {
        self.deerflow_settings.dirty = true;
        self.deerflow_settings.edit_generation += 1;
        self.deerflow_settings.confirm_reload = false;
        self.deerflow_settings.error = None;
        self.deerflow_rebind(cx);
        cx.notify();
    }

    fn select_provider(&mut self, id: Option<String>, cx: &mut Context<Self>) {
        if !self.deerflow_settings.errors.is_empty() || !self.deerflow_commit_names(cx) {
            return;
        }
        self.deerflow_settings.providers.selected = id;
        self.deerflow_settings
            .provider_model_filter
            .update(cx, |input, cx| input.set_content(String::new(), cx));
        self.deerflow_settings.providers.invalidate();
        self.deerflow_settings
            .providers
            .manual
            .update(cx, |input, cx| input.set_content(String::new(), cx));
        self.deerflow_settings.model_metadata.invalidate();
        self.deerflow_rebind(cx);
        cx.notify();
    }

    pub(in crate::app) fn deerflow_provider_filter_changed(&mut self, cx: &mut Context<Self>) {
        self.navigate_provider_inventory(None, cx);
    }

    fn navigate_provider_inventory(&mut self, page: Option<usize>, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings;
        if let Some(doc) = state.draft.as_ref() {
            let model_error = selected_model_has_error(state);
            let filter = state
                .provider_model_filter
                .read(cx)
                .content()
                .trim()
                .to_lowercase();
            state.providers.navigate_inventory(
                doc,
                &filter,
                page,
                state.selected_model,
                model_error,
            );
        }
        cx.notify();
    }

    pub(super) fn schedule_provider_catalog(&mut self, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings;
        if let Some(id) = &state.providers.selected {
            state.providers.pending_catalogs.insert(id.clone());
        }
        let edits = state.edit_generation;
        let provider = state.providers.selected.clone();
        cx.spawn(async move |this, cx| {
            cx.background_executor()
                .timer(Duration::from_millis(350))
                .await;
            let _ = this.update(cx, |this, cx| {
                let state = &this.deerflow_settings;
                if state.dirty
                    && state.edit_generation == edits
                    && state.providers.selected == provider
                    && state.can_edit_field("/model_providers")
                {
                    this.enrich_provider_models(cx);
                }
            });
        })
        .detach();
    }

    pub(super) fn finish_provider_catalog_edits(&mut self, cx: &mut Context<Self>) {
        if !self.deerflow_settings.providers.pending_catalogs.is_empty() {
            self.enrich_provider_models(cx);
        }
    }

    fn add_provider(&mut self, cx: &mut Context<Self>) {
        if !self.deerflow_settings.can_edit_field("/model_providers")
            || !self.deerflow_settings.errors.is_empty()
            || !self.deerflow_commit_names(cx)
        {
            return;
        }
        let doc = self.deerflow_settings.draft.as_mut().unwrap();
        let Some(items) = doc["model_providers"].as_array_mut() else {
            return;
        };
        let id = Uuid::new_v4().to_string();
        items.push(json!({"id":id, "name":crate::i18n::label("deerflow.provider.new"), "provider":"openai", "api":"auto",
            "base_url":"", "api_key":"", "clear_api_key":false,"api_key_configured":false,"catalog":""}));
        self.select_provider(Some(id), cx);
        self.provider_changed(cx);
    }

    fn fetch_provider_models(&mut self, cx: &mut Context<Self>) {
        let state = &self.deerflow_settings;
        if !state.can_edit_field("/model_providers") {
            return;
        }
        let doc = state.draft.as_ref().unwrap();
        let Some((_, provider)) = state.providers.provider(doc) else {
            return;
        };
        self.deerflow_request(
            "list-provider-models",
            json!({"provider":provider, "network":doc["network"]}),
            cx,
        );
    }

    pub(super) fn deerflow_receive_provider_models(
        &mut self,
        sent: &Value,
        data: Value,
        cx: &mut Context<Self>,
    ) {
        let state = &mut self.deerflow_settings;
        let Some((_, provider)) = state
            .draft
            .as_ref()
            .and_then(|d| state.providers.provider(d))
        else {
            return;
        };
        if sent != provider {
            return;
        }
        state.providers.discovered = remote_index(&data);
        state.providers.refresh_view();
        state.providers.page = 0;
        state.providers.notice = tr!("deerflow.provider.fetched", count = state.providers.discovered.len());
        if data["truncated"] == true {
            state
                .providers
                .notice
                .push_str(crate::i18n::label("deerflow.provider.truncated"));
        }
        self.enrich_provider_models(cx);
    }

    fn enrich_provider_models(&mut self, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings.providers;
        if let Some(id) = state.selected.as_ref() {
            state.pending_catalogs.insert(id.clone());
        }
        if state.pending_catalogs.is_empty() {
            return;
        }
        let editor = &mut self.deerflow_settings.providers;
        if editor.loading {
            cx.notify();
            return;
        }
        editor.loading = true;
        if editor.worker {
            cx.notify();
            return;
        }
        editor.worker = true;
        let daemon = self.daemon.clone();
        cx.spawn(async move |this, cx| {
            let catalog = cx
                .background_executor()
                .spawn(async move { models_dev::catalog_for_use(&daemon) })
                .await;
            let _ = this.update(cx, |this, cx| {
                let state = &mut this.deerflow_settings;
                state.providers.worker = false;
                state.providers.aliases.take();
                // The worker only obtains a public snapshot. A newer import on
                // this page may share it; undo, save or a switch with no import
                // cancels the request to change the draft.
                let requested = std::mem::take(&mut state.providers.loading);
                let save = state
                    .providers
                    .pending_save
                    .take()
                    .filter(|(_, edits)| *edits == state.edit_generation);
                if let Ok(snapshot) = catalog {
                    state.providers.catalog = Some(snapshot);
                } else if requested && state.providers.catalog.is_none() {
                    state.providers.notice =
                        crate::i18n::label("deerflow.provider.unavailable").into();
                }
                if requested && state.can_edit_field("/model_providers") {
                    this.apply_provider_metadata(cx);
                    this.deerflow_settings.providers.pending_catalogs.clear();
                    if let Some((operation, _)) = save {
                        this.deerflow_save_or_validate(&operation, cx);
                    }
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    fn apply_provider_metadata(&mut self, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings;
        let Some(doc) = state.draft.as_mut() else {
            return;
        };
        let providers: BTreeMap<_, _> = doc["model_providers"]
            .as_array()
            .into_iter()
            .flatten()
            .filter_map(|p| {
                let id = p["id"].as_str()?;
                state
                    .providers
                    .pending_catalogs
                    .contains(id)
                    .then(|| (id.to_owned(), p.clone()))
            })
            .collect();
        let Some(models) = doc["models"].as_array_mut() else {
            return;
        };
        let mut changed = false;
        for model in models.iter_mut() {
            let Some(id) = owner(model) else { continue };
            let Some(provider) = providers.get(id) else {
                continue;
            };
            let remote = model["model"]
                .as_str()
                .filter(|_| state.providers.selected.as_deref() == Some(id))
                .and_then(|key| state.providers.discovered.get(key));
            let before = model.clone();
            provider_metadata::enrich(model, provider, remote, state.providers.catalog());
            changed |= *model != before;
        }
        if changed {
            self.provider_changed(cx);
        }
    }

    fn include_provider_models(&mut self, ids: &[String], cx: &mut Context<Self>) {
        if !self.deerflow_settings.can_edit_field("/models")
            || !self.deerflow_settings.can_edit_field("/model_providers")
            || !self.deerflow_settings.errors.is_empty()
            || !self.deerflow_commit_names(cx)
        {
            return;
        }
        let state = &mut self.deerflow_settings;
        let doc = state.draft.as_mut().unwrap();
        let Some((_, provider)) = state.providers.provider(doc) else {
            return;
        };
        let provider = provider.clone();
        let Some(models) = doc["models"].as_array_mut() else {
            return;
        };
        let mut existing: HashSet<_> = models
            .iter()
            .filter(|m| m["provider_id"] == provider["id"])
            .filter_map(|m| m["model"].as_str().map(str::to_owned))
            .collect();
        let mut names: HashSet<_> = models
            .iter()
            .filter_map(|m| m["name"].as_str().map(str::to_owned))
            .collect();
        let mut changed = false;
        for id in ids.iter().filter(|id| existing.insert((*id).clone())) {
            let mut model = if let Some(row) = state.providers.excluded.remove(id) {
                let mut row = row;
                if let Some(old_name) = row["name"].as_str()
                    && !names.insert(old_name.to_owned())
                {
                    row["name"] = fresh_model(&provider, id, &mut names)["name"].clone();
                }
                row
            } else {
                fresh_model(&provider, id, &mut names)
            };
            provider_metadata::enrich(
                &mut model,
                &provider,
                state.providers.discovered.get(id),
                None,
            );
            models.push(model);
            if state.providers.preview_model.as_deref() == Some(id.as_str()) {
                state.providers.preview_model = None;
            }
            changed = true;
        }
        if changed {
            self.provider_changed(cx);
            self.enrich_provider_models(cx);
        }
    }

    fn add_manual_provider_models(&mut self, cx: &mut Context<Self>) {
        if !self.deerflow_settings.errors.is_empty()
            || !self.deerflow_settings.can_edit_field("/models")
        {
            return;
        }
        match parse_ids(self.deerflow_settings.providers.manual.read(cx).content()) {
            Ok(ids) => {
                self.include_provider_models(&ids, cx);
                self.deerflow_settings
                    .providers
                    .manual
                    .update(cx, |input, cx| input.set_content(String::new(), cx));
                self.deerflow_settings.providers.manual_open = false;
            }
            Err(error) => {
                self.deerflow_settings.providers.notice = error;
                cx.notify();
            }
        }
    }

    fn exclude_provider_models(&mut self, ids: &[String], cx: &mut Context<Self>) {
        if !self.deerflow_settings.can_edit_field("/models")
            || !self.deerflow_settings.can_edit_field("/model_providers")
            || !self.deerflow_settings.errors.is_empty()
            || !self.deerflow_commit_names(cx)
        {
            return;
        }
        let state = &mut self.deerflow_settings;
        let doc = state.draft.as_mut().unwrap();
        let Some(provider_id) = state.providers.selected.as_deref() else {
            return;
        };
        let indices = removable_model_indices(doc, provider_id, ids);
        if indices.len() < ids.len() {
            state.providers.notice = crate::i18n::label("deerflow.provider.retained").into();
        }
        if indices.is_empty() {
            cx.notify();
            return;
        }
        for index in indices.into_iter().rev() {
            let model = doc["models"].as_array_mut().unwrap().remove(index);
            state
                .providers
                .excluded
                .insert(model["model"].as_str().unwrap_or("").to_owned(), model);
            state.model_metadata.removed(index);
            if state.selected_model > index {
                state.selected_model -= 1;
            }
        }
        state.providers.details = false;
        state.providers.choose_alias = false;
        self.provider_changed(cx);
    }

    fn show_provider_model(&mut self, id: &str, cx: &mut Context<Self>) {
        if !self.deerflow_settings.errors.is_empty() || !self.deerflow_commit_names(cx) {
            return;
        }
        let state = &mut self.deerflow_settings;
        let Some(doc) = &state.draft else { return };
        state
            .providers
            .toggle_model_details(doc, id, &mut state.selected_model);
        self.deerflow_rebind(cx);
        cx.notify();
    }

    fn set_provider_protocol(&mut self, api: &str, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings;
        if !state.can_edit_field("/model_providers") {
            return;
        }
        let doc = state.draft.as_mut().unwrap();
        let Some((index, provider)) = state.providers.provider(doc) else {
            return;
        };
        if provider["api"] == api {
            return;
        }
        let id = provider["id"].clone();
        let provider = &mut doc["model_providers"][index];
        provider["api"] = api.into();
        if let Some(models) = doc["models"].as_array_mut() {
            for model in models.iter_mut().filter(|row| row["provider_id"] == id) {
                model["api"] = api.into();
            }
        }
        field_changed(doc, &format!("/model_providers/{index}/api"));
        state.providers.invalidate();
        self.provider_changed(cx);
    }

    pub(super) fn render_provider_rail(&self, theme: Theme, cx: &mut Context<Self>) -> Div {
        let state = &self.deerflow_settings;
        let doc = state.draft.as_ref().unwrap();
        let can_edit = state.can_edit_field("/model_providers");
        let mut rail = df_group(theme)
            .w(px(150.0))
            .flex_none()
            .px(px(8.0))
            .child(section_title(crate::i18n::label("deerflow.provider.title"), theme));
        for provider in doc["model_providers"].as_array().into_iter().flatten() {
            let Some(id) = provider["id"].as_str() else {
                continue;
            };
            let selected = state.providers.selected.as_deref() == Some(id);
            let button_id = SharedString::from(format!("df-provider-{id}"));
            let id = id.to_owned();
            rail = rail.child(
                df_button(
                    button_id.clone(),
                    provider["name"]
                        .as_str()
                        .filter(|n| !n.is_empty())
                        .unwrap_or(crate::i18n::label("deerflow.provider.untitled"))
                        .to_owned(),
                    state.busy(),
                    SettingsButtonStyle::ModelNavigation { selected },
                    theme,
                    cx,
                    move |this, _, cx| this.select_provider(Some(id.clone()), cx),
                )
                .debug_selector(|| button_id.to_string())
                .justify_start()
                .overflow_hidden(),
            );
        }
        if state.providers.has_standalone_models {
            rail = rail.child(
                df_button(
                    "df-provider-standalone",
                    crate::i18n::label("deerflow.default_model.standalone"),
                    state.busy(),
                    SettingsButtonStyle::ModelNavigation {
                        selected: state.providers.selected.is_none(),
                    },
                    theme,
                    cx,
                    |this, _, cx| this.select_provider(None, cx),
                )
                .debug_selector(|| "df-provider-standalone".into())
                .justify_start(),
            );
        }
        rail.child(
            df_button(
                "df-provider-add",
                crate::i18n::label("deerflow.provider.add"),
                !can_edit || !state.errors.is_empty(),
                SettingsButtonStyle::ModelAction,
                theme,
                cx,
                |this, _, cx| this.add_provider(cx),
            )
            .justify_start(),
        )
    }

    fn provider_input(&self, path: String, title: &str, theme: Theme) -> Div {
        self.provider_input_with_action(path, title, theme, None)
    }

    fn provider_input_with_action(
        &self,
        path: String,
        title: &str,
        theme: Theme,
        action: Option<Stateful<Div>>,
    ) -> Div {
        let state = &self.deerflow_settings;
        let mut cell = div()
            .flex_1()
            .min_w(px(124.0))
            .flex()
            .flex_col()
            .gap(px(4.0))
            .text_size(sp(12.5))
            .text_color(theme.text_secondary)
            .child(title.to_owned());
        if let Some(slot) = state
            .fields
            .iter()
            .find(|field| field.path == path)
            .and_then(|field| field.slot)
        {
            let field = TextField::new(
                SharedString::from(format!("df-provider-input-{path}")),
                state.inputs[slot].clone(),
            )
            .w_full();
            cell = cell.child(field.when_some(action, |field, action| {
                field.flex_row_reverse().child(action)
            }));
        }
        if let Some(error) = state.errors.get(&path) {
            cell = cell.child(div().text_color(theme.danger).child(error.clone()));
        }
        cell
    }

    pub(super) fn render_provider_transfer(&self, theme: Theme, cx: &mut Context<Self>) -> Div {
        let state = &self.deerflow_settings;
        let doc = state.draft.as_ref().unwrap();
        let mut controls = div().flex().flex_wrap().gap(px(6.0));
        let model = &doc["models"][state.selected_model];
        let Some(providers) = doc["model_providers"]
            .as_array()
            .filter(|items| !items.is_empty())
        else {
            return controls;
        };
        if linked(model) {
            return controls;
        }
        controls = controls.child(df_label(
            crate::i18n::label("deerflow.provider.assign"),
            crate::i18n::label("deerflow.provider.assign_hint"),
            theme,
        ));
        for (index, provider) in providers.iter().enumerate() {
            let Some(id) = provider["id"].as_str().map(str::to_owned) else {
                continue;
            };
            controls = controls.child(df_button(
                SharedString::from(format!("df-model-transfer-{index}")),
                provider["name"].as_str().unwrap_or(crate::i18n::label("deerflow.provider.title")).to_owned(),
                !state.can_edit_field("/model_providers")
                    || !state.can_edit_field("/models")
                    || !state.errors.is_empty(),
                SettingsButtonStyle::ModelAction,
                theme,
                cx,
                move |this, _, cx| this.transfer_to_provider(&id, cx),
            ));
        }
        controls
    }

    fn transfer_to_provider(&mut self, id: &str, cx: &mut Context<Self>) {
        if !self.deerflow_settings.can_edit_field("/model_providers")
            || !self.deerflow_settings.can_edit_field("/models")
            || !self.deerflow_settings.errors.is_empty()
            || !self.deerflow_commit_names(cx)
        {
            return;
        }
        let state = &mut self.deerflow_settings;
        let doc = state.draft.as_mut().unwrap();
        let Some(provider) = doc["model_providers"]
            .as_array()
            .and_then(|ps| ps.iter().find(|p| p["id"] == id))
            .cloned()
        else {
            return;
        };
        let Some(models) = doc["models"].as_array_mut() else {
            return;
        };
        let Some(row) = models.get(state.selected_model).filter(|row| !linked(row)) else {
            return;
        };
        if row["model"].as_str().is_none_or(|m| m.trim().is_empty()) {
            state.error = Some(crate::i18n::label("deerflow.provider.id_required").into());
            cx.notify();
            return;
        }
        if models
            .iter()
            .any(|m| m["provider_id"] == id && m["model"] == row["model"])
        {
            state.error = Some(crate::i18n::label("deerflow.provider.duplicate").into());
            cx.notify();
            return;
        }
        let row = &mut models[state.selected_model];
        row["provider_id"] = id.into();
        row["provider"] = provider["provider"].clone();
        row["api"] = provider["api"].clone();
        row["base_url"] = "".into();
        row["api_key"] = "".into();
        row["api_key_configured"] = false.into();
        row["api_key_literal"] = false.into();
        row["clear_api_key"] = false.into();
        for field in [
            "display_name",
            "context_window",
            "max_supported_output_tokens",
            "reasoning_efforts",
        ] {
            if row[field].as_u64().is_some_and(|n| n > 0)
                || row[field].as_str().is_some_and(|s| !s.is_empty())
                || row[field].is_array()
            {
                provider_metadata::mark_manual(row, field);
            }
        }
        self.select_provider(Some(id.into()), cx);
        self.provider_changed(cx);
        self.enrich_provider_models(cx);
    }

    fn remove_empty_provider(&mut self, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings;
        if !state.can_edit_field("/model_providers") || !state.errors.is_empty() {
            return;
        }
        let doc = state.draft.as_mut().unwrap();
        let Some((index, provider)) = state.providers.provider(doc) else {
            return;
        };
        if doc["models"]
            .as_array()
            .into_iter()
            .flatten()
            .any(|row| row["provider_id"] == provider["id"])
        {
            state.providers.notice = crate::i18n::label("deerflow.provider.remove_models").into();
            cx.notify();
            return;
        }
        doc["model_providers"].as_array_mut().unwrap().remove(index);
        self.provider_changed(cx);
    }

    pub(super) fn render_provider_models(&self, theme: Theme, cx: &mut Context<Self>) -> Div {
        let state = &self.deerflow_settings;
        let doc = state.draft.as_ref().unwrap();
        let Some((index, provider)) = state.providers.provider(doc) else {
            return div();
        };
        let busy = !state.can_edit_field("/model_providers");
        let invalid = !state.errors.is_empty();
        let prefix = format!("/model_providers/{index}");
        let mut protocols = div().flex().flex_wrap().gap(px(4.0));
        for (label, api) in [(crate::i18n::label("deerflow.models.compatible"), "chat_completions"), ("Responses", "responses")] {
            let selected = provider["api"] == api || (api == "chat_completions" && provider["api"] == "auto");
            let button = model_action_button(df_button(
                SharedString::from(format!("df-provider-proto-{api}")),
                label,
                busy,
                SettingsButtonStyle::model_choice(selected),
                theme,
                cx,
                move |this, _, cx| this.set_provider_protocol(api, cx),
            ))
            .debug_selector(|| format!("df-provider-proto-{api}"));
            #[cfg(all(test, target_os = "windows"))]
            let button = ui_tests::observe_protocol(button);
            protocols = protocols.child(button);
        }
        let retained = state
            .saved_draft
            .as_ref()
            .and_then(|doc| state.providers.provider(doc))
            .is_some_and(|(_, old)| {
                old["provider"] == provider["provider"] && old["base_url"] == provider["base_url"]
            });
        let key_label = if provider["clear_api_key"] == true {
            crate::i18n::label("deerflow.provider.key_pending")
        } else if provider["api_key_configured"] == true && !retained {
            crate::i18n::label("deerflow.provider.key_changed")
        } else if provider["api_key_configured"] == true {
            crate::i18n::label("deerflow.provider.key_configured")
        } else {
            "API Key"
        };
        let (key_icon, key_tooltip) = if state.providers.show_key {
            ("icons/eye-off.svg", crate::i18n::label("deerflow.provider.hide_key"))
        } else {
            ("icons/eye.svg", crate::i18n::label("deerflow.provider.show_key"))
        };
        let reveal_key = if busy {
            div()
                .id("df-provider-show-key")
                .size(px(22.0))
                .flex()
                .items_center()
                .justify_center()
                .opacity(0.5)
                .child(icon(key_icon, 13.0, theme.text_tertiary))
        } else {
            icon_button("df-provider-show-key", key_icon, theme)
                .tab_index(0)
                .focus_visible(|style| style.border_2().border_color(theme.accent))
                .tooltip(Tooltip::text(key_tooltip))
                .on_activation(cx, |this, _, cx| {
                    this.deerflow_settings.providers.show_key =
                        !this.deerflow_settings.providers.show_key;
                    this.deerflow_rebind(cx);
                    cx.notify();
                })
        }
        .flex_none();
        let mut group = df_group(theme)
            .child(section_title(
                provider["name"].as_str().unwrap_or(crate::i18n::label("deerflow.provider.title")).to_owned(),
                theme,
            ))
            .child(provider_field_row(
                self.provider_input(format!("{prefix}/name"), crate::i18n::label("deerflow.provider.provider_name"), theme),
                div()
                    .flex()
                    .flex_col()
                    .gap(px(4.0))
                    .text_size(sp(12.5))
                    .text_color(theme.text_secondary)
                    .child(crate::i18n::label("deerflow.provider.protocol"))
                    .child(protocols),
            ))
            .child(provider_field_row(
                self.provider_input(format!("{prefix}/base_url"), "Base URL", theme),
                self.provider_input_with_action(
                    format!("{prefix}/api_key"),
                    key_label,
                    theme,
                    Some(reveal_key),
                ),
            ))
            .child(df_button(
                "df-provider-advanced",
                if state.providers.advanced {
                    crate::i18n::label("deerflow.provider.collapse")
                } else {
                    crate::i18n::label("deerflow.provider.expand")
                },
                state.busy(),
                SettingsButtonStyle::ModelAction,
                theme,
                cx,
                |this, _, cx| {
                    this.deerflow_settings.providers.advanced =
                        !this.deerflow_settings.providers.advanced;
                    cx.notify();
                },
            ));
        if state.providers.advanced {
            group = group.child(df_button(
                "df-provider-remove",
                crate::i18n::label("deerflow.provider.remove"),
                busy || invalid,
                SettingsButtonStyle::ModelAction,
                theme,
                cx,
                |this, _, cx| this.remove_empty_provider(cx),
            ));
            let clearing = provider["clear_api_key"] == true;
            group = group
                .child(self.provider_input(
                    format!("{prefix}/catalog"),
                    crate::i18n::label("deerflow.provider.catalog_optional"),
                    theme,
                ))
                .child(df_button(
                    "df-provider-clear-key",
                    if clearing {
                        crate::i18n::label("deerflow.provider.keep_key")
                    } else {
                        crate::i18n::label("deerflow.provider.clear_key")
                    },
                    busy,
                    SettingsButtonStyle::model_choice(clearing),
                    theme,
                    cx,
                    move |this, _, cx| {
                        this.deerflow_change(
                            &format!("/model_providers/{index}/clear_api_key"),
                            json!(!clearing),
                            cx,
                        )
                    },
                ));
        }
        group = group.child(
            div()
                .flex()
                .flex_wrap()
                .items_center()
                .gap(px(6.0))
                .pr(px(MODEL_TABLE_PADDING + 1.0))
                .child(div().flex_1().child(section_title(crate::i18n::label("deerflow.settings.model"), theme)))
                .child(
                    model_action_button(df_button(
                        "df-provider-manual",
                        crate::i18n::label("deerflow.provider.manual"),
                        busy || invalid,
                        SettingsButtonStyle::model_choice(state.providers.manual_open),
                        theme,
                        cx,
                        |this, _, cx| {
                            this.deerflow_settings.providers.manual_open =
                                !this.deerflow_settings.providers.manual_open;
                            cx.notify();
                        },
                    ))
                    .debug_selector(|| "df-provider-manual".into()),
                )
                .child(
                    model_action_button(df_button(
                        "df-provider-fetch",
                        if state.pending.as_deref() == Some("list-provider-models") {
                            crate::i18n::label("deerflow.provider.fetching")
                        } else {
                            crate::i18n::label("deerflow.provider.fetch")
                        },
                        busy || invalid,
                        SettingsButtonStyle::ModelAction,
                        theme,
                        cx,
                        |this, _, cx| this.fetch_provider_models(cx),
                    ))
                    .debug_selector(|| "df-provider-fetch".into()),
                ),
        );
        if state.providers.manual_open {
            group = group
                .child(
                    div()
                        .h(px(68.0))
                        .overflow_hidden()
                        .p(px(8.0))
                        .rounded(px(6.0))
                        .border_1()
                        .border_color(theme.border_strong)
                        .bg(theme.inset)
                        .child(state.providers.manual.clone()),
                )
                .child(df_button(
                    "df-provider-add-ids",
                    crate::i18n::label("deerflow.provider.add_models"),
                    busy || invalid,
                    SettingsButtonStyle::ModelAction,
                    theme,
                    cx,
                    |this, _, cx| this.add_manual_provider_models(cx),
                ));
        }
        if !state.providers.notice.is_empty() || state.providers.loading {
            let text = format!(
                "{}{}",
                state.providers.notice,
                if state.providers.loading {
                    crate::i18n::label("deerflow.provider.matching")
                } else {
                    ""
                }
            );
            group = group.child(
                div()
                    .text_size(sp(12.5))
                    .text_color(theme.text_secondary)
                    .child(text),
            );
        }
        if let Some(snapshot) = &state.providers.catalog
            && snapshot.stale
        {
            group = group.child(
                div()
                    .text_size(sp(12.5))
                    .text_color(theme.text_secondary)
                    .child(
                        snapshot
                            .warning
                            .clone()
                            .unwrap_or_else(|| crate::i18n::label("deerflow.provider.cached").into()),
                    ),
            );
        }
        self.render_provider_inventory(group, provider, theme, cx)
    }

    fn render_provider_inventory(
        &self,
        mut group: Div,
        provider: &Value,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Div {
        let state = &self.deerflow_settings;
        let doc = state.draft.as_ref().unwrap();
        let editor = &state.providers;
        let editable = state.can_edit_field("/models")
            && state.can_edit_field("/model_providers")
            && state.errors.is_empty();
        let filter = state
            .provider_model_filter
            .read(cx)
            .content()
            .trim()
            .to_lowercase();
        let inventory = editor.inventory(doc, &filter);
        let selected = &inventory.selected;
        let ids = &inventory.visible;
        let menu_handle = inventory
            .batch_menu
            .get_or_init(|| ContextMenuHandle::new(cx));
        let chip = MenuChip::new("df-provider-batch")
            .label(crate::i18n::label("deerflow.provider.bulk"))
            .height(px(MODEL_ACTION_HEIGHT))
            .w(px(MODEL_ACTION_WIDTH))
            .flex_none()
            .justify_center()
            .debug_selector(|| "df-provider-batch".into())
            .outlined()
            .selected(menu_handle.is_open());
        let menu = if editable {
            let weak = cx.entity().downgrade();
            let selectable = inventory.selectable.clone();
            let removable = inventory.removable.clone();
            dropdown_menu(
                chip,
                "df-provider-batch-menu",
                menu_handle,
                MenuAlign::BelowRight,
                move |_| {
                    [
                        (true, crate::i18n::label("deerflow.provider.select_all"), &selectable),
                        (false, crate::i18n::label("deerflow.provider.remove_filtered"), &removable),
                    ]
                    .into_iter()
                    .map(|(select, label, ids)| {
                        let weak = weak.clone();
                        let ids = ids.clone();
                        let count = ids.len();
                        MenuItem::new(format!("{label}（{count}）"), move |_, cx| {
                            let _ = weak.update(cx, |this, cx| {
                                let state = &this.deerflow_settings;
                                let Some(view) = state.providers.inventory.get() else {
                                    return;
                                };
                                let current = if select {
                                    &view.selectable
                                } else {
                                    &view.removable
                                };
                                if state.section != Section::Models || !Rc::ptr_eq(&ids, current) {
                                    return;
                                }
                                if select {
                                    this.include_provider_models(&ids, cx);
                                } else {
                                    this.exclude_provider_models(&ids, cx);
                                }
                            });
                        })
                        .disabled(count == 0)
                    })
                    .collect()
                },
            )
        } else {
            chip.disabled(true).into_any_element()
        };
        group = group.child(
            div()
                .w_full()
                .flex()
                .items_center()
                .gap(px(8.0))
                .pr(px(MODEL_TABLE_PADDING + 1.0))
                .child(
                    TextField::new(
                        "df-provider-model-filter",
                        state.provider_model_filter.clone(),
                    )
                    .flex_1()
                    .min_w_0(),
                )
                .child(menu),
        );
        let pages = ids.len().div_ceil(PAGE_SIZE);
        let page = editor.page.min(pages.saturating_sub(1));
        let selected_id = doc["models"][state.selected_model]["model"].as_str();
        if editor.details
            && let Some(id) = selected_id
            && inventory.page_for(id) != Some(page)
            && selected_model_has_error(state)
        {
            group = group.child(df_button(
                "df-provider-locate-error",
                tr!("deerflow.provider.back_to_error", id = id),
                false,
                SettingsButtonStyle::ModelAction,
                theme,
                cx,
                |this, _, cx| {
                    this.deerflow_settings
                        .provider_model_filter
                        .update(cx, |input, cx| {
                            input.set_content(String::new(), cx);
                        });
                    this.deerflow_provider_filter_changed(cx);
                },
            ));
        }
        let mut table = div()
            .w_full()
            .flex()
            .flex_col()
            .border_1()
            .border_color(theme.border)
            .rounded(px(8.0));
        let header = div()
            .flex()
            .items_center()
            .gap(px(6.0))
            .px(px(MODEL_TABLE_PADDING))
            .py(px(9.0))
            .rounded_t(px(8.0))
            .bg(theme.inset)
            .text_size(sp(12.0))
            .text_color(theme.text_secondary);
        let action_cell = || {
            div()
                .w(px(MODEL_ACTION_WIDTH))
                .h(px(MODEL_ACTION_HEIGHT))
                .flex_none()
                .flex()
                .items_center()
                .justify_center()
                .text_center()
        };
        table = table.child(
            header
                .child(div().flex_1().min_w_0().child(crate::i18n::label("deerflow.settings.model")))
                .child(div().w(px(100.0)).flex_none().child(crate::i18n::label("deerflow.models.context")))
                .child(div().w(px(100.0)).flex_none().child(crate::i18n::label("deerflow.provider.output")))
                .child(
                    action_cell()
                        .debug_selector(|| "df-provider-action-heading".into())
                        .child(crate::i18n::label("deerflow.provider.actions")),
                ),
        );
        if ids.is_empty() {
            table = table.child(
                div()
                    .p(px(12.0))
                    .text_size(sp(12.5))
                    .text_color(theme.text_secondary)
                    .child(if filter.is_empty() {
                        crate::i18n::label("deerflow.provider.empty")
                    } else {
                        crate::i18n::label("deerflow.provider.no_results")
                    }),
            );
        }
        for id in ids.iter().skip(page * PAGE_SIZE).take(PAGE_SIZE) {
            let id = id.as_str();
            let current = selected
                .get(id)
                .map(|index| (*index, &doc["models"][*index]));
            let checked = current.is_some();
            let preview;
            let model = if let Some((_, row)) = current {
                row
            } else {
                preview = {
                    let mut row = editor.excluded.get(id).cloned().unwrap_or_else(|| {
                        let mut row = json!({"model":id, "provider_id":provider["id"]});
                        row["provider"] = provider["provider"].clone();
                        row
                    });
                    provider_metadata::enrich(
                        &mut row,
                        provider,
                        editor.discovered.get(id),
                        editor.catalog(),
                    );
                    row
                };
                &preview
            };
            let expanded =
                editor.details && current.is_some_and(|(index, _)| index == state.selected_model);
            let previewing = !checked && editor.preview_model.as_deref() == Some(id);
            let details_id = id.to_owned();
            let name = model["display_name"]
                .as_str()
                .map(str::trim)
                .filter(|name| !name.is_empty())
                .unwrap_or(id);
            let mut id_cell = div()
                .flex_1()
                .min_w_0()
                .flex()
                .flex_col()
                .items_start()
                .gap(px(3.0))
                .child(
                    df_button(
                        SharedString::from(format!("df-provider-model-{id}")),
                        name.to_owned(),
                        state.busy() || !state.errors.is_empty(),
                        SettingsButtonStyle::ModelAction,
                        theme,
                        cx,
                        move |this, _, cx| this.show_provider_model(&details_id, cx),
                    )
                    .px(px(2.0))
                    .h(px(23.0))
                    .font_weight(FontWeight::SEMIBOLD)
                    .text_color(theme.text)
                    .border_color(gpui::transparent_black())
                    .bg(gpui::transparent_black())
                    .max_w_full()
                    .overflow_hidden(),
                );
            if name != id {
                id_cell = id_cell.child(
                    div()
                        .text_size(sp(11.0))
                        .text_color(theme.text_secondary)
                        .child(id.to_owned()),
                );
            }
            if (checked || previewing) && provider["provider"] == "openai" {
                let efforts = model["reasoning_efforts"]
                    .as_array()
                    .into_iter()
                    .flatten()
                    .filter_map(Value::as_str)
                    .collect::<Vec<_>>()
                    .join("、");
                let efforts = if efforts.is_empty() {
                    crate::i18n::label("common.unconfigured")
                } else {
                    &efforts
                };
                id_cell = id_cell.child(
                    div()
                        .text_size(sp(11.0))
                        .text_color(theme.text_secondary)
                        .child(tr!("deerflow.provider.efforts", efforts = efforts)),
                );
            }
            let mut row = div()
                .border_t_1()
                .border_color(theme.border)
                .flex()
                .items_center()
                .gap(px(6.0))
                .px(px(MODEL_TABLE_PADDING))
                .py(px(9.0))
                .child(id_cell);
            for key in LIMIT_FIELDS {
                let mut cell = div()
                    .w(px(100.0))
                    .flex_none()
                    .text_size(sp(13.0))
                    .text_color(theme.text);
                if expanded {
                    let path = format!("/models/{}/{key}", state.selected_model);
                    if let Some(slot) = state
                        .fields
                        .iter()
                        .find(|f| f.path == path)
                        .and_then(|f| f.slot)
                    {
                        cell = cell.child(
                            TextField::new(
                                SharedString::from(format!("df-limit-{key}")),
                                state.inputs[slot].clone(),
                            )
                            .w_full(),
                        );
                    }
                    if let Some(error) = state.errors.get(&path) {
                        cell = cell.child(div().text_color(theme.danger).child(error.clone()));
                    }
                } else {
                    cell = cell.child(quantity(model, key));
                }
                if expanded || previewing {
                    let source = provider_metadata::source_label(model, key);
                    if source != "—" {
                        cell = cell.child(
                            div()
                                .text_size(sp(10.5))
                                .text_color(theme.text_secondary)
                                .child(source),
                        );
                    }
                }
                row = row.child(cell);
            }
            row = if let Some(reason) =
                current.and_then(|(_, model)| model_removal_guard(doc, model))
            {
                let is_default = doc["default_model"] == model["name"];
                let status = action_cell()
                    .debug_selector(|| format!("df-provider-status-{id}"))
                    .text_size(sp(12.5))
                    .text_color(theme.text_secondary)
                    .when(is_default, |cell| {
                        cell.text_color(theme.text).font_weight(FontWeight::MEDIUM)
                    })
                    .child(reason);
                #[cfg(all(test, target_os = "windows"))]
                let status = if is_default {
                    ui_tests::record_style("df-provider-default-status", status)
                } else {
                    status
                };
                row.child(status)
            } else {
                let toggle_id = id.to_owned();
                row.child(
                    model_action_button(df_button(
                        SharedString::from(format!("df-provider-action-{id}")),
                        if checked { crate::i18n::label("common.remove") } else { crate::i18n::label("deerflow.provider.select") },
                        !editable,
                        SettingsButtonStyle::ModelAction,
                        theme,
                        cx,
                        move |this, _, cx| {
                            if checked {
                                this.exclude_provider_models(std::slice::from_ref(&toggle_id), cx);
                            } else {
                                this.include_provider_models(std::slice::from_ref(&toggle_id), cx);
                            }
                        },
                    ))
                    .debug_selector(|| format!("df-provider-action-{id}")),
                )
            };
            table = table.child(row);
            if previewing {
                let protocol = match provider["api"].as_str() {
                    Some("responses") => "Responses",
                    Some("chat_completions") => "Chat Completions",
                    _ => crate::i18n::label("deerflow.models.compatible"),
                };
                let provider_name = provider["name"].as_str().unwrap_or_default();
                table = table.child(
                    div()
                        .px(px(12.0))
                        .pb(px(9.0))
                        .text_size(sp(12.0))
                        .text_color(theme.text_secondary)
                        .child(tr!("deerflow.provider.summary", provider_name = provider_name, protocol = protocol)),
                );
            }
            if expanded {
                let test_buttons = div()
                    .px(px(8.0))
                    .pb(px(8.0))
                    .flex()
                    .flex_wrap()
                    .gap(px(6.0));
                table = table.child(
                    test_buttons
                        .child(df_button(
                            "df-provider-test",
                            crate::i18n::label("deerflow.settings.test_connection"),
                            !editable,
                            SettingsButtonStyle::ModelAction,
                            theme,
                            cx,
                            |this, _, cx| this.test_linked_model(false, cx),
                        ))
                        .child(df_button(
                            "df-provider-test-agent",
                            crate::i18n::label("deerflow.settings.test_agent"),
                            !editable,
                            SettingsButtonStyle::ModelAction,
                            theme,
                            cx,
                            |this, _, cx| this.test_linked_model(true, cx),
                        )),
                );
            }
        }
        group = group.child(table);
        if pages > 1 {
            group = group.child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(6.0))
                    .child(df_button(
                        "df-provider-prev",
                        crate::i18n::label("common.previous_page"),
                        page == 0,
                        SettingsButtonStyle::ModelAction,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.navigate_provider_inventory(Some(page.saturating_sub(1)), cx)
                        },
                    ))
                    .child(format!("{} / {pages}", page + 1))
                    .child(df_button(
                        "df-provider-next",
                        crate::i18n::label("common.next_page"),
                        page + 1 >= pages,
                        SettingsButtonStyle::ModelAction,
                        theme,
                        cx,
                        move |this, _, cx| this.navigate_provider_inventory(Some(page + 1), cx),
                    )),
            );
        }
        group
    }

    fn test_linked_model(&mut self, agent: bool, cx: &mut Context<Self>) {
        let state = &self.deerflow_settings;
        if !state.can_edit_field("/models") || !state.errors.is_empty() {
            return;
        }
        let doc = state.draft.as_ref().unwrap();
        let Some((_, provider)) = state.providers.provider(doc) else {
            return;
        };
        let model = &doc["models"][state.selected_model];
        if model["provider_id"] != provider["id"] {
            return;
        }
        let mut input = json!({"model":model, "provider":provider, "network":doc["network"]});
        if agent {
            input["profile"] = "agent".into();
        }
        self.deerflow_request("test-model", input, cx);
    }

    pub(super) fn render_provider_model_advanced(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Div {
        let state = &self.deerflow_settings;
        let expanded = state.providers.choose_alias;
        let mut panel = div().child(df_button(
            "df-provider-model-advanced",
            if expanded {
                crate::i18n::label("deerflow.provider.model_collapse")
            } else {
                crate::i18n::label("deerflow.provider.model_expand")
            },
            state.busy(),
            SettingsButtonStyle::model_choice(expanded),
            theme,
            cx,
            |this, _, cx| {
                let editor = &mut this.deerflow_settings.providers;
                editor.choose_alias = !editor.choose_alias;
                if editor.choose_alias {
                    this.enrich_provider_models(cx);
                }
                cx.notify();
            },
        ));
        if expanded
            && let Some(doc) = &state.draft
            && let Some((_, provider)) = state.providers.provider(doc)
        {
            panel = panel.child(self.render_provider_alias(
                provider,
                &doc["models"][state.selected_model],
                theme,
                cx,
            ));
        }
        panel
    }

    fn render_provider_alias(
        &self,
        provider: &Value,
        model: &Value,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> Div {
        let state = &self.deerflow_settings;
        let index = state.selected_model;
        let query = model["catalog_model"]
            .as_str()
            .unwrap_or("")
            .trim()
            .to_lowercase();
        let hint = model["catalog_provider"]
            .as_str()
            .filter(|v| !v.trim().is_empty())
            .or_else(|| provider["catalog"].as_str().filter(|v| !v.is_empty()));
        let busy = !state.can_edit_field("/model_providers") || !state.errors.is_empty();
        let mut panel = div()
            .bg(theme.inset)
            .p(px(10.0))
            .flex()
            .flex_col()
            .gap(px(6.0))
            .child(
                div()
                    .flex()
                    .flex_wrap()
                    .gap(px(8.0))
                    .child(self.provider_input(
                        format!("/models/{index}/catalog_model"),
                        crate::i18n::label("deerflow.provider.standard_id"),
                        theme,
                    ))
                    .child(self.provider_input(
                        format!("/models/{index}/catalog_provider"),
                        crate::i18n::label("deerflow.provider.catalog_id_optional"),
                        theme,
                    )),
            );
        if !query.is_empty()
            && let Some(catalog) = state.providers.catalog()
        {
            let mut choices = div().flex().flex_wrap().gap(px(4.0));
            let candidates = state.providers.aliases.get_or_init(|| {
                catalog
                    .entries
                    .iter()
                    .filter(|entry| {
                        hint.is_none_or(|h| h == entry.provider_id)
                            && (entry.model_id.to_lowercase().contains(&query)
                                || entry.name.to_lowercase().contains(&query))
                    })
                    .take(8)
                    .map(|entry| (entry.provider_id.clone(), entry.model_id.clone()))
                    .collect()
            });
            for (choice, (owner, id)) in candidates.iter().cloned().enumerate() {
                choices = choices.child(df_button(
                    SharedString::from(format!("df-provider-alias-{choice}")),
                    format!("{owner} · {id}"),
                    busy,
                    SettingsButtonStyle::ModelAction,
                    theme,
                    cx,
                    move |this, _, cx| {
                        this.deerflow_change(
                            &format!("/models/{index}/catalog_provider"),
                            json!(owner),
                            cx,
                        );
                        this.deerflow_change(
                            &format!("/models/{index}/catalog_model"),
                            json!(id),
                            cx,
                        );
                        this.enrich_provider_models(cx);
                        this.deerflow_rebind(cx);
                    },
                ));
            }
            panel = panel.child(choices);
        }
        panel.child(df_button(
            "df-provider-resolve-alias",
            crate::i18n::label("deerflow.provider.link"),
            busy,
            SettingsButtonStyle::ModelAction,
            theme,
            cx,
            |this, _, cx| this.enrich_provider_models(cx),
        ))
    }
}
