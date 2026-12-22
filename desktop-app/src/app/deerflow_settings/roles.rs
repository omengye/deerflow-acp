//! Role draft operations are in-memory and atomic. Selection never materializes
//! builtin overrides; unknown historical fields remain visible for migration.
use super::*;

pub(super) const NAME_PATH: &str = "/subagents/custom_agents";
const BUILTINS: &[&str] = &["general-purpose", "bash"];
const KEYS: &[&str] = &[
    "usage",
    "description",
    "system_prompt",
    "model",
    "tools",
    "disallowed_tools",
    "skills",
    "timeout_seconds",
    "model_settings",
    "reasoning_effort",
    "delegate_to",
];

#[derive(Clone, Debug, PartialEq, Eq)]
pub(super) struct RoleKey {
    pub(super) collection: &'static str,
    pub(super) name: String,
}
impl Default for RoleKey {
    fn default() -> Self {
        Self {
            collection: "agents",
            name: "general-purpose".into(),
        }
    }
}
impl RoleKey {
    pub(super) fn root(&self) -> String {
        format!(
            "/subagents/{}/{}",
            self.collection,
            self.name.replace('~', "~0").replace('/', "~1")
        )
    }
    pub(super) fn custom(&self) -> bool {
        self.collection == "custom_agents"
    }
    fn supported(&self) -> bool {
        valid_name(&self.name)
            && if self.custom() {
                !BUILTINS.contains(&self.name.as_str())
            } else {
                BUILTINS.contains(&self.name.as_str())
            }
    }
}

#[derive(Default)]
pub(super) struct RoleEditor {
    pub(super) selected: RoleKey,
    pub(super) pending_name: Option<String>,
    pub(super) choices: Vec<RoleKey>,
    pub(super) diagnostics: Vec<String>,
}
impl RoleEditor {
    pub(super) fn refresh(&mut self, document: &Value) {
        self.choices = BUILTINS
            .iter()
            .map(|name| RoleKey {
                collection: "agents",
                name: (*name).into(),
            })
            .collect();
        self.diagnostics.clear();
        for collection in ["agents", "custom_agents"] {
            let Some(roles) = document["subagents"][collection].as_object() else {
                self.diagnostics.push(tr!("deerflow.roles.collection_invalid", collection = collection));
                continue;
            };
            for (name, role) in roles {
                let key = RoleKey {
                    collection,
                    name: name.clone(),
                };
                if !self.choices.contains(&key) {
                    self.choices.push(key.clone());
                }
                if !key.supported() {
                    self.diagnostics.push(tr!("deerflow.roles.name_invalid", collection = collection, name = name));
                }
                let Some(fields) = role.as_object() else {
                    self.diagnostics.push(tr!("deerflow.roles.role_invalid", collection = collection, name = name));
                    continue;
                };
                for (field, value) in fields {
                    if !KEYS.contains(&field.as_str()) {
                        self.diagnostics.push(tr!("deerflow.roles.unsupported_field", collection = collection, name = name, field = field));
                    }
                    if field == "model_settings" && !value.is_null() {
                        if let Some(options) = value.as_object() {
                            for option in options.keys() {
                                if !["temperature", "max_tokens"]
                                    .contains(&option.as_str())
                                {
                                    self.diagnostics.push(tr!("deerflow.roles.unsupported_option", collection = collection, name = name, option = option));
                                }
                            }
                        } else {
                            self.diagnostics.push(tr!("deerflow.roles.invalid_options", collection = collection, name = name));
                        }
                    }
                }
            }
        }
        if !self.choices.contains(&self.selected) {
            self.selected = RoleKey::default();
            self.pending_name = None;
        }
    }

    pub(super) fn projected(&self, document: &Value) -> Result<Value, String> {
        match &self.pending_name {
            Some(name) => rename(document, &self.selected, name),
            None => Ok(document.clone()),
        }
    }

    pub(super) fn fields(&self, document: &Value) -> Vec<Field> {
        let key = &self.selected;
        if !key.supported()
            || document
                .pointer(&key.root())
                .is_some_and(|role| !role.is_object())
        {
            return vec![];
        }
        let mut fields = Vec::new();
        if key.custom() {
            fields.push(Field::new(NAME_PATH, crate::i18n::label("deerflow.roles.name"), crate::i18n::label("deerflow.roles.name_hint"), Kind::Text));
        }
        let mut add = |path: &str, label: &str, hint: &str, kind| {
            fields.push(Field::new(
                format!("{}/{path}", key.root()),
                label,
                hint,
                kind,
            ))
        };
        add(
            "description",
            crate::i18n::label("deerflow.roles.description"),
            if key.custom() {
                crate::i18n::label("deerflow.roles.description_required")
            } else {
                crate::i18n::label("deerflow.roles.description_default")
            },
            Kind::Text,
        );
        add(
            "system_prompt",
            crate::i18n::label("deerflow.search_fields.role_prompt"),
            if key.custom() {
                crate::i18n::label("deerflow.roles.instructions_required")
            } else {
                crate::i18n::label("deerflow.roles.instructions_default")
            },
            Kind::Multiline,
        );
        add(
            "usage",
            crate::i18n::label("deerflow.roles.usage"),
            crate::i18n::label("deerflow.roles.usage_hint"),
            Kind::OptionalChoice(&[
                ("", "common.inherit"),
                ("shared", "deerflow.roles.shared"),
                ("team_only", "deerflow.roles.team_only"),
                ("subagent_only", "deerflow.roles.subagent_only"),
            ]),
        );
        add(
            "model",
            crate::i18n::label("deerflow.roles.model"),
            crate::i18n::label("deerflow.roles.model_hint"),
            Kind::ModelReference,
        );
        add(
            "model_settings/temperature",
            "Temperature",
            crate::i18n::label("deerflow.roles.temperature_hint"),
            Kind::OptionalNumber,
        );
        add(
            "model_settings/max_tokens",
            crate::i18n::label("deerflow.effective.output"),
            crate::i18n::label("deerflow.roles.tokens_hint"),
            Kind::OptionalInteger,
        );
        add(
            "reasoning_effort",
            crate::i18n::label("deerflow.search_fields.effort"),
            crate::i18n::label("deerflow.roles.effort_hint"),
            Kind::OptionalChoice(&[
                ("", "common.inherit"),
                ("low", "deerflow.roles.low"),
                ("medium", "deerflow.roles.medium"),
                ("high", "deerflow.roles.high"),
                ("xhigh", "deerflow.roles.highest"),
            ]),
        );
        add(
            "tools",
            crate::i18n::label("deerflow.roles.allowed"),
            if key.name == "bash" && !key.custom() {
                crate::i18n::label("deerflow.roles.bash_hint")
            } else {
                crate::i18n::label("deerflow.roles.inherit_hint")
            },
            Kind::Names,
        );
        add(
            "disallowed_tools",
            crate::i18n::label("deerflow.roles.denied"),
            crate::i18n::label("deerflow.roles.denied_hint"),
            Kind::Names,
        );
        add(
            "skills",
            crate::i18n::label("deerflow.roles.skills"),
            crate::i18n::label("deerflow.roles.inherit_hint"),
            Kind::Names,
        );
        add(
            "delegate_to",
            crate::i18n::label("deerflow.effective.roles"),
            crate::i18n::label("deerflow.roles.delegates_hint"),
            Kind::Names,
        );
        add(
            "timeout_seconds",
            crate::i18n::label("deerflow.roles.timeout"),
            crate::i18n::label("deerflow.roles.timeout_hint"),
            Kind::OptionalNumber,
        );
        fields
    }
}

fn valid_name(name: &str) -> bool {
    !name.is_empty()
        && name.len() <= 64
        && name.as_bytes()[0].is_ascii_alphanumeric()
        && name
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b == b'_' || b == b'-')
}

fn applied_settings_summary(status: &Value) -> Option<String> {
    let settings = &status["subagent_settings"];
    if status["running"] != true || settings["version"] != "deerflow-subagent-settings-v1" {
        return None;
    }
    let enabled = settings["enabled"].as_bool()?;
    let concurrent = settings["max_concurrent"]
        .as_u64()
        .filter(|value| (1..=64).contains(value))?;
    let source = |value: &Value| match value.as_str() {
        Some("yaml") => crate::i18n::label("deerflow.roles.source_file"),
        Some("cli") => crate::i18n::label("deerflow.roles.source_cli"),
        Some("legacy") => crate::i18n::label("deerflow.roles.source_legacy"),
        Some("legacy_host_gate") => crate::i18n::label("deerflow.roles.source_limit"),
        Some("default") => crate::i18n::label("deerflow.roles.source_default"),
        _ => crate::i18n::label("deerflow.roles.source_unknown"),
    };
    let restriction = if settings["tool_policy_allows_task"] == false {
        crate::i18n::label("deerflow.roles.task_denied")
    } else {
        ""
    };
    Some(tr!(
            "deerflow.roles.active",
            enabled = if enabled { crate::i18n::label("common.enabled_option") } else { crate::i18n::label("common.disabled_option") },
            source = source(&settings["enabled_source"]),
            policy = restriction,
            count = concurrent,
            origin = source(&settings["concurrency_source"])
        ))
}

fn rename(document: &Value, key: &RoleKey, name: &str) -> Result<Value, String> {
    let name = name.trim();
    if !key.custom() {
        return Err(crate::i18n::label("deerflow.roles.builtin_rename").into());
    }
    if !valid_name(name) || BUILTINS.contains(&name) {
        return Err(crate::i18n::label("deerflow.roles.invalid_name").into());
    }
    let roles = document["subagents"]["custom_agents"]
        .as_object()
        .ok_or(crate::i18n::label("deerflow.roles.invalid_custom"))?;
    if !roles.contains_key(&key.name) {
        return Err(crate::i18n::label("deerflow.roles.changed").into());
    }
    if name != key.name && roles.contains_key(name) {
        return Err(crate::i18n::label("deerflow.roles.duplicate").into());
    }
    let mut updated = document.clone();
    let roles = updated["subagents"]["custom_agents"]
        .as_object_mut()
        .unwrap();
    let role = roles.remove(&key.name).unwrap();
    roles.insert(name.to_owned(), role);
    for collection in ["agents", "custom_agents"] {
        if let Some(roles) = updated["subagents"][collection].as_object_mut() {
            for role in roles.values_mut() {
                if let Some(references) = role.get_mut("delegate_to").and_then(Value::as_array_mut)
                {
                    for reference in references {
                        if reference.as_str() == Some(key.name.as_str()) {
                            *reference = json!(name);
                        }
                    }
                }
            }
        }
    }
    Ok(updated)
}

// Only an explicit field edit may create a sparse builtin override. Refuse to
// replace malformed historical values, even when their child cannot be addressed.
pub(super) fn set_field(document: &mut Value, path: &str, value: Value) -> Result<(), String> {
    let parts: Vec<_> = path.split('/').collect();
    if parts.len() < 5
        || parts[1] != "subagents"
        || !["agents", "custom_agents"].contains(&parts[2])
    {
        return Err(crate::i18n::label("deerflow.roles.invalid_field").into());
    }
    let mut updated = document.clone();
    let mut cursor = &mut updated;
    for part in &parts[1..parts.len() - 1] {
        let name = part.replace("~1", "/").replace("~0", "~");
        let object = cursor
            .as_object_mut()
            .ok_or(crate::i18n::label("deerflow.roles.incompatible"))?;
        cursor = object.entry(name).or_insert_with(|| json!({}));
        if cursor.is_null() && *part == "model_settings" {
            *cursor = json!({});
        }
    }
    let parent = cursor
        .as_object_mut()
        .ok_or(crate::i18n::label("deerflow.roles.incompatible"))?;
    parent.insert(parts.last().unwrap().to_string(), value);
    *document = updated;
    Ok(())
}

fn remove_role(document: &Value, key: &RoleKey) -> Result<Value, String> {
    if key.custom() {
        for collection in ["agents", "custom_agents"] {
            if document["subagents"][collection]
                .as_object()
                .is_some_and(|roles| {
                    roles.iter().any(|(name, role)| {
                        !(collection == key.collection && name == &key.name)
                            && role["delegate_to"]
                                .as_array()
                                .is_some_and(|items| items.iter().any(|item| item == &key.name))
                    })
                })
            {
                return Err(crate::i18n::label("deerflow.roles.referenced").into());
            }
        }
    }
    let mut updated = document.clone();
    let roles = updated["subagents"][key.collection]
        .as_object_mut()
        .ok_or(crate::i18n::label("deerflow.roles.invalid_list"))?;
    roles.remove(&key.name).ok_or(crate::i18n::label("deerflow.roles.changed"))?;
    Ok(updated)
}

fn create_role(document: &Value) -> Result<(Value, RoleKey), String> {
    let count: usize = ["agents", "custom_agents"]
        .iter()
        .map(|collection| {
            document["subagents"][*collection]
                .as_object()
                .map_or(0, |roles| roles.len())
        })
        .sum();
    if count >= 64 {
        return Err(crate::i18n::label("deerflow.roles.max").into());
    }
    let mut updated = document.clone();
    let roles = updated["subagents"]["custom_agents"]
        .as_object_mut()
        .ok_or(crate::i18n::label("deerflow.roles.invalid_custom"))?;
    let mut index = roles.len() + 1;
    while roles.contains_key(&format!("role-{index}")) {
        index += 1;
    }
    let name = format!("role-{index}");
    roles.insert(name.clone(), json!({"description":"", "system_prompt":""}));
    Ok((
        updated,
        RoleKey {
            collection: "custom_agents",
            name,
        },
    ))
}

impl Waku {
    pub(super) fn deerflow_role_mutation(&mut self, remove: bool, cx: &mut Context<Self>) {
        if !self.deerflow_settings.can_edit()
            || !self.deerflow_settings.errors.is_empty()
            || !self.deerflow_commit_names(cx)
        {
            return;
        }
        let state = &mut self.deerflow_settings;
        let key = state.roles.selected.clone();
        let path = if remove {
            format!("/subagents/{}", key.collection)
        } else {
            NAME_PATH.into()
        };
        if !state.can_edit_field(&path) {
            return;
        }
        let Some(document) = state.draft.as_ref() else {
            return;
        };
        let result = if remove {
            remove_role(document, &key).map(|doc| (doc, key.clone()))
        } else {
            create_role(document)
        };
        match result {
            Ok((doc, selected)) => {
                state.draft = Some(doc);
                state.roles.selected = selected;
            }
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

    pub(super) fn render_deerflow_roles(&self, theme: Theme, cx: &mut Context<Self>) -> AnyElement {
        let state = &self.deerflow_settings;
        let mut picker = div().flex().flex_col().gap(px(6.0));
        for key in &state.roles.choices {
            let selected = *key == state.roles.selected;
            let label = format!(
                "{} · {}",
                key.name,
                if key.custom() { crate::i18n::label("deerflow.roles.custom") } else { crate::i18n::label("deerflow.roles.builtin") }
            );
            let key = key.clone();
            picker = picker.child(
                df_button(
                    SharedString::from(format!("df-role-{}-{}", key.collection, key.name)),
                    label,
                    state.busy() || !state.errors.is_empty(),
                    selected,
                    theme,
                    cx,
                    move |this, _, cx| {
                        let same = this.deerflow_settings.roles.selected == key;
                        if !this.deerflow_commit_names(cx) {
                            return;
                        }
                        if !same {
                            this.deerflow_settings.roles.selected = key.clone();
                        }
                        this.deerflow_rebind(cx);
                        cx.notify();
                    },
                )
                .w_full()
                .justify_start(),
            );
        }
        let key = &state.roles.selected;
        let invalid = !state.errors.is_empty();
        let mut group = df_group(theme).child(picker).child(
            div()
                .flex()
                .flex_wrap()
                .gap(px(6.0))
                .child(df_button(
                    "df-role-add",
                    crate::i18n::label("deerflow.roles.add"),
                    !state.can_edit_field(NAME_PATH) || invalid,
                    false,
                    theme,
                    cx,
                    |this, _, cx| this.deerflow_role_mutation(false, cx),
                ))
                .child(df_button(
                    "df-role-remove",
                    if key.custom() {
                        crate::i18n::label("deerflow.roles.remove")
                    } else {
                        crate::i18n::label("deerflow.roles.reset")
                    },
                    !state.can_edit_field(&format!("/subagents/{}", key.collection))
                        || invalid
                        || state
                            .draft
                            .as_ref()
                            .is_none_or(|doc| doc.pointer(&key.root()).is_none()),
                    false,
                    theme,
                    cx,
                    |this, _, cx| this.deerflow_role_mutation(true, cx),
                )),
        );
        group = group.child(df_label(crate::i18n::label("deerflow.roles.title"), crate::i18n::label("deerflow.roles.hint"), theme));
        for diagnostic in &state.roles.diagnostics {
            group = group.child(df_label(crate::i18n::label("deerflow.roles.migration"), diagnostic.clone(), theme));
        }
        group.into_any_element()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn deerflow_applied_subagent_summary_requires_live_versioned_state() {
        let mut status = json!({"running":true,"subagent_settings":{"version":"deerflow-subagent-settings-v1","enabled":false,"max_concurrent":3,"enabled_source":"cli","concurrency_source":"yaml","tool_policy_allows_task":false}});
        let summary = applied_settings_summary(&status).unwrap();
        assert!(
            summary.contains("Explicit CLI arguments")
                && summary.contains("task blocked by tool policy")
                && summary.contains("Root task concurrency · 3")
        );
        status["running"] = json!(false);
        assert!(applied_settings_summary(&status).is_none());
        status["running"] = json!(true);
        status["subagent_settings"]["version"] = json!("future");
        assert!(applied_settings_summary(&status).is_none());
    }

    fn fixture() -> Value {
        json!({"subagents":{"agents":{"general-purpose":{"delegate_to":["writer"]}},"custom_agents":{
            "writer":{"description":"Write", "system_prompt":"Use evidence", "tools":null, "skills":[], "reasoning_effort":"high", "model_settings":{"temperature":0}},
            "coordinator":{"description":"Coordinate", "system_prompt":"Delegate", "delegate_to":["writer"]}
        }}})
    }
    fn writer() -> RoleKey {
        RoleKey {
            collection: "custom_agents",
            name: "writer".into(),
        }
    }

    #[test]
    fn deerflow_role_selection_and_fields_preserve_sparse_inheritance() {
        let doc = fixture();
        let original = doc.clone();
        let mut editor = RoleEditor::default();
        editor.refresh(&doc);
        editor.selected = RoleKey {
            collection: "agents",
            name: "bash".into(),
        };
        let fields = editor.fields(&doc);
        assert_eq!(fields.len(), 12);
        assert!(fields.iter().any(|field| {
            field.path == "/subagents/agents/bash/usage"
                && matches!(field.kind, Kind::OptionalChoice(_))
        }));
        assert!(fields.iter().all(|field| !field.path.ends_with("/max_turns")));
        assert!(!fields.iter().any(|field| matches!(field.kind, Kind::Json)));
        assert!(
            fields.iter().filter(|field| field.kind.multiline()).count()
                < FIELD_COUNT - SINGLE_FIELDS
        );
        assert_eq!(editor.projected(&doc).unwrap(), original);
        let mut edited = doc.clone();
        set_field(
            &mut edited,
            "/subagents/agents/bash/model_settings/temperature",
            json!(0),
        )
        .unwrap();
        assert_eq!(
            edited["subagents"]["agents"]["bash"],
            json!({"model_settings":{"temperature":0}})
        );
        assert!(edited["subagents"]["agents"]["bash"].get("tools").is_none());
        for value in [Value::Null, json!([]), json!(["read_file", "host_opencli"])] {
            assert_eq!(
                parse_field(&field_text(&value, Kind::Names), Kind::Names).unwrap(),
                value
            );
        }
        for value in [Value::Null, json!("low"), json!("high")] {
            set_field(
                &mut edited,
                "/subagents/agents/bash/reasoning_effort",
                value.clone(),
            )
            .unwrap();
            assert_eq!(
                edited["subagents"]["agents"]["bash"]["reasoning_effort"],
                value
            );
        }
    }

    #[test]
    fn deerflow_role_rename_updates_all_delegations_atomically() {
        let doc = fixture();
        let original = doc.clone();
        for invalid in ["", "bash", "coordinator", "bad/name", "名字", "_role"] {
            assert!(rename(&doc, &writer(), invalid).is_err());
            assert_eq!(doc, original);
        }
        let renamed = rename(&doc, &writer(), " author ").unwrap();
        assert_eq!(
            renamed["subagents"]["custom_agents"]["author"],
            doc["subagents"]["custom_agents"]["writer"]
        );
        assert!(
            renamed["subagents"]["custom_agents"]
                .get("writer")
                .is_none()
        );
        assert_eq!(
            renamed["subagents"]["agents"]["general-purpose"]["delegate_to"],
            json!(["author"])
        );
        assert_eq!(
            renamed["subagents"]["custom_agents"]["coordinator"]["delegate_to"],
            json!(["author"])
        );
        assert!(rename(&doc, &RoleKey::default(), "new").is_err());
    }

    #[test]
    fn deerflow_role_delete_reset_and_create_preserve_graph() {
        let doc = fixture();
        assert!(remove_role(&doc, &writer()).is_err());
        let reset = remove_role(&doc, &RoleKey::default()).unwrap();
        assert!(reset["subagents"]["agents"].as_object().unwrap().is_empty());
        let mut editor = RoleEditor::default();
        editor.refresh(&reset);
        assert!(editor.choices.contains(&RoleKey::default()));
        let (created, key) = create_role(&doc).unwrap();
        assert_eq!(
            created["subagents"]["custom_agents"][&key.name],
            json!({"description":"", "system_prompt":""})
        );
        assert_eq!(remove_role(&created, &key).unwrap(), doc);
    }

    #[test]
    fn deerflow_pending_role_rename_is_projected_before_add_or_remove() {
        let doc = fixture();
        let editor = RoleEditor {
            selected: writer(),
            pending_name: Some("author".into()),
            ..Default::default()
        };
        let renamed = editor.projected(&doc).unwrap();
        let (created, new_key) = create_role(&renamed).unwrap();
        assert_eq!(
            created["subagents"]["custom_agents"]["coordinator"]["delegate_to"],
            json!(["author"])
        );
        assert!(
            created["subagents"]["custom_agents"]
                .get("writer")
                .is_none()
        );
        assert_eq!(remove_role(&created, &new_key).unwrap(), renamed);
        let renamed_key = RoleKey {
            collection: "custom_agents",
            name: "author".into(),
        };
        assert!(remove_role(&renamed, &renamed_key).is_err());
        assert_eq!(doc, fixture());

        let editor = RoleEditor {
            selected: RoleKey {
                collection: "custom_agents",
                name: "coordinator".into(),
            },
            pending_name: Some("lead".into()),
            ..Default::default()
        };
        let renamed = editor.projected(&doc).unwrap();
        let removed = remove_role(
            &renamed,
            &RoleKey {
                collection: "custom_agents",
                name: "lead".into(),
            },
        )
        .unwrap();
        assert_eq!(
            removed["subagents"]["custom_agents"]
                .as_object()
                .unwrap()
                .len(),
            1
        );
        assert_eq!(
            removed["subagents"]["custom_agents"]["writer"],
            doc["subagents"]["custom_agents"]["writer"]
        );
    }

    #[test]
    fn deerflow_invalid_pending_role_name_blocks_structural_changes_without_mutation() {
        let doc = fixture();
        for invalid in ["", "bash", "coordinator", "bad/name"] {
            let editor = RoleEditor {
                selected: writer(),
                pending_name: Some(invalid.into()),
                ..Default::default()
            };
            assert!(
                editor
                    .projected(&doc)
                    .and_then(|draft| create_role(&draft))
                    .is_err()
            );
            assert!(
                editor
                    .projected(&doc)
                    .and_then(|draft| remove_role(&draft, &writer()))
                    .is_err()
            );
            assert_eq!(doc, fixture());
        }
    }

    #[test]
    fn deerflow_role_unknown_history_is_diagnosed_and_never_replaced_by_selection() {
        let mut doc = fixture();
        doc["subagents"]["custom_agents"]["writer"]["legacy_option"] = json!({"redacted":true});
        doc["subagents"]["custom_agents"]["writer"]["model_settings"] = json!("legacy");
        let original = doc.clone();
        let mut editor = RoleEditor::default();
        editor.selected = writer();
        editor.refresh(&doc);
        assert_eq!(editor.diagnostics.len(), 2);
        assert_eq!(editor.projected(&doc).unwrap(), original);
        assert!(
            set_field(
                &mut doc,
                "/subagents/custom_agents/writer/model_settings/temperature",
                json!(1)
            )
            .is_err()
        );
        assert_eq!(doc, original);
        assert_eq!(
            rename(&doc, &writer(), "author").unwrap()["subagents"]["custom_agents"]["author"]["legacy_option"],
            json!({"redacted":true})
        );
    }
}
