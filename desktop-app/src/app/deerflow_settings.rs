//! DeerFlow configuration uses the same native controls and theme as the chat
//! workspace. The Go configuration service validates and persists the YAML.
use super::*;
use crate::ui::ActivationExt;
use serde_json::{Value, json};

mod auto_patch;
mod behavior;
mod behavior_inspector;
mod capability_probe;
mod default_model;
mod diagnostics;
mod discovery;
mod effective;
mod evolution;
mod external_agents;
mod feedback;
mod generation;
mod global_memory;
mod image_generation_capability;
mod learning;
mod learning_diagnostics;
mod learning_state;
mod mcp_editor;
mod memory_management;
mod chat_memory;
mod missing;
mod model_metadata;
mod model_metadata_logic;
mod models_dev;
mod provider_metadata;
mod network;
mod provider_editor;
pub(super) mod presentation;
mod publication_state;
mod readiness;
mod rebase;
#[cfg(test)]
mod rebase_request_tests;
mod roles;
mod settings_contract;
mod skill_sources;
mod skills;
mod skills_contract;
mod tools;
use skills::SkillBrowser;

const SINGLE_FIELDS: usize = 40;
const FIELD_COUNT: usize = 56;

/// One worker per desktop process, independent of the settings window's lifetime.
pub(crate) fn start_model_catalog_maintenance(daemon: waku_client::DaemonSupervisor, cx: &App) {
    let executor = cx.background_executor().clone();
    cx.background_executor()
        .spawn(async move {
            loop {
                let delay = models_dev::next_refresh_after();
                if delay.is_zero() {
                    let _ = models_dev::refresh(false, &daemon);
                } else {
                    // Recheck the wall clock after sleep or a system time change.
                    // A fresh cache only needs an in-memory timestamp check.
                    executor.timer(delay.min(Duration::from_secs(5 * 60))).await;
                }
            }
        })
        .detach();
}

// Local transcript IDs cannot identify native Go tasks. Only the provider
// cursor establishes the session used for reports and learning controls.
fn missing_session_context(session: Option<&AgentSession>) -> Option<(Uuid, String, String)> {
    let session = session.filter(|session| session.provider == ProviderKind::DeerFlow)?;
    let Some(ProviderResumeCursor::DeerFlow { session_id }) = &session.provider_cursor else {
        return None;
    };
    if session_id.is_empty() || session_id.len() > 256 || session_id.contains('\0') {
        return None;
    }
    Some((
        session.id,
        session_id.clone(),
        session.display_title().to_owned(),
    ))
}

#[derive(Clone, Copy, Default, PartialEq, Eq)]
pub(super) enum Section {
    #[default]
    Common,
    Advanced,
    SkillCenter,
    Sources,
    MCP,
    Overview,
    Models,
    Agents,
    Memory,
    Tools,
    Runtime,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub(super) enum DeerFlowServicePhase {
    Unknown,
    Starting,
    Warming,
    Ready,
    Applying,
    Stopping,
    Failed,
    Stopped,
}

fn deerflow_service_phase(
    status: &Value,
    request_pending: bool,
    startup_pending: bool,
    startup_error: bool,
    pending_operation: Option<&str>,
) -> DeerFlowServicePhase {
    if request_pending || pending_operation == Some("start") {
        return DeerFlowServicePhase::Starting;
    }
    if matches!(
        pending_operation,
        Some("apply" | "save-and-apply" | "cancel-apply")
    ) {
        return DeerFlowServicePhase::Applying;
    }
    if pending_operation == Some("stop") {
        return DeerFlowServicePhase::Stopping;
    }
    if startup_error {
        return DeerFlowServicePhase::Failed;
    }
    let applying = status["applying"].as_bool() == Some(true);
    if status["apply_error"].as_str().is_some() || status["warmup"] == "failed" {
        return DeerFlowServicePhase::Failed;
    }
    if !startup_pending && !applying && status["running"].as_bool() == Some(false) {
        return DeerFlowServicePhase::Stopped;
    }
    if applying {
        return if startup_pending {
            DeerFlowServicePhase::Starting
        } else {
            DeerFlowServicePhase::Applying
        };
    }
    if status["running"].as_bool() == Some(true) {
        return if status["warmup"] == "warming" {
            DeerFlowServicePhase::Warming
        } else {
            DeerFlowServicePhase::Ready
        };
    }
    if startup_pending && status["status_error"].as_str().is_some() {
        return DeerFlowServicePhase::Failed;
    }
    if startup_pending {
        return DeerFlowServicePhase::Starting;
    }
    if status.is_null() {
        DeerFlowServicePhase::Unknown
    } else {
        DeerFlowServicePhase::Stopped
    }
}

// Apply can fail asynchronously after a successful save. Older daemons
// report the same failures without the optional diagnostic.
pub(super) fn localized_apply_error(status: &Value) -> Option<String> {
    let message = status["apply_error"].as_str()?;
    Some(status.get("apply_diagnostic")
        .and_then(|value| serde_json::from_value::<waku_client::Diagnostic>(value.clone()).ok())
        .map(|diagnostic| diagnostic.localized())
        .unwrap_or_else(|| waku_client::Diagnostic::localize_legacy(message).into_owned()))
}

fn deerflow_editing_locked(status: &Value, pending_operation: Option<&str>) -> bool {
    pending_operation == Some("apply") || (status["applying"] == true && status["starting"] != true)
}
#[derive(Clone, Copy)]
enum Kind {
    Text,
    Integer,
    Number,
    OptionalInteger,
    OptionalNumber,
    Names,
    Arguments,
    OptionalBool,
    ModelReference,
    ConfiguredModelReference,
    InheritableConfiguredModelReference,
    OptionalChoice(&'static [(&'static str, &'static str)]),
    Multiline,
    Json,
    Bool,
    TrueOnly,
    Choice(&'static [(&'static str, &'static str)]),
}
impl Kind {
    fn multiline(self) -> bool {
        matches!(
            self,
            Self::Multiline | Self::Json | Self::Names | Self::Arguments
        )
    }
    fn input(self) -> bool {
        !matches!(
            self,
            Self::Bool
                | Self::TrueOnly
                | Self::OptionalBool
                | Self::Choice(_)
                | Self::OptionalChoice(_)
                | Self::ModelReference
                | Self::ConfiguredModelReference
                | Self::InheritableConfiguredModelReference
        )
    }
}
#[derive(Clone)]
struct Field {
    path: String,
    label: String,
    hint: String,
    kind: Kind,
    slot: Option<usize>,
}
impl Field {
    fn new(
        path: impl Into<String>,
        label: impl Into<String>,
        hint: impl Into<String>,
        kind: Kind,
    ) -> Self {
        Self {
            path: path.into(),
            label: label.into(),
            hint: hint.into(),
            kind,
            slot: None,
        }
    }
}

pub(super) struct DeerFlowSettings {
    pub(super) inputs: Vec<Entity<TextInput>>,
    pub(super) generation_inputs: [Entity<TextInput>; 2],
    pub(super) feedback_input: Entity<TextInput>,
    pub(super) missing_input: Entity<TextInput>,
    pub(super) model_metadata_search: Entity<TextInput>,
    pub(super) provider_model_filter: Entity<TextInput>,
    model_metadata: model_metadata::MetadataState,
    providers: provider_editor::Editor,
    skills_session_id: Option<String>,
    skills_local_session_id: Option<Uuid>,
    skills_session_title: String,
    draft: Option<Value>,
    saved_draft: Option<Value>,
    invalid_text: HashMap<String, String>,
    field_anchors: HashMap<String, gpui::ScrollAnchor>,
    search_target: Option<String>,
    focus_pending: Option<String>,
    pub(super) search_key: Option<String>,
    pub(super) search_catalogue: Vec<presentation::SearchTarget>,
    skill_center_tab: presentation::SkillCenterTab,
    skill_center_loads: std::collections::VecDeque<Value>,
    show_more: bool,
    readiness: Option<Value>,
    selected_mcp: usize,
    selected_external_agent: usize,
    selected_mcp_pair: usize,
    fields: Vec<Field>,
    input_text: Vec<String>,
    errors: HashMap<String, String>,
    section: Section,
    selected_model: usize,
    selected_tool: usize,
    selected_skill_source: usize,
    pending_model_names: HashMap<usize, String>,
    roles: roles::RoleEditor,
    advanced: bool,
    network_advanced: bool,
    network_probe: Option<String>,
    dirty: bool,
    needs_apply: bool,
    request_generation: u64,
    edit_generation: u64,
    pending: Option<String>,
    status_pending: bool,
    status_generation: u64,
    observed_applied_generation: Option<u64>,
    refresh_after_start: bool,
    startup_request_pending: bool,
    startup_completion_pending: bool,
    startup_error: Option<String>,
    model_refresh_queued: bool,
    model_refresh_retry_pending: bool,
    status: Value,
    applied_values: Vec<effective::Row>,
    error: Option<String>,
    notice: Option<String>,
    confirm_reload: bool,
    confirm_portable: bool,
    exit_requested: bool,
    exit_after_save: bool,
    exit_focus: FocusHandle,
    polling: bool,
    sessions: Vec<Value>,
    session_page: usize,
    memory_page: usize,
    memory_scope: String,
    selected_session: Option<String>,
    memory_data: Value,
    global_memory: global_memory::GlobalMemory,
    global_memory_input: Entity<TextInput>,
    pub(super) chat_memory: Option<chat_memory::ChatMemory>,
    chat_memory_input: Entity<TextInput>,
    diagnostic_data: Value,
    proposals: Vec<Value>,
    proposal: Option<Value>,
    revisions: Vec<Value>,
    proposal_diff: Entity<TextInput>,
    confirm_manage: Option<(String, Value)>,
    skill_browser: SkillBrowser,
    settings_contract: settings_contract::Capabilities,
}
impl DeerFlowSettings {
    pub(super) fn new(window: &mut Window, cx: &mut App) -> Self {
        let inputs = (0..FIELD_COUNT)
            .map(|index| {
                cx.new(|cx| {
                    let input = TextInput::new(window, cx);
                    if index >= SINGLE_FIELDS {
                        input.multi_line()
                    } else {
                        input
                    }
                })
            })
            .collect();
        let proposal_diff = cx.new(|cx| TextInput::new(window, cx).multi_line().read_only(true));
        let feedback_input = cx.new(|cx| TextInput::new(window, cx).multi_line().read_only(true));
        let missing_input = cx.new(|cx| TextInput::new(window, cx).multi_line().read_only(true));
        let model_metadata_search =
            cx.new(|cx| TextInput::new(window, cx).localized_placeholder("deerflow.settings.search_catalog"));
        let generation_inputs = [
            cx.new(|cx| TextInput::new(window, cx).read_only(true)),
            cx.new(|cx| TextInput::new(window, cx).multi_line().read_only(true)),
        ];
        Self {
            inputs,
            generation_inputs,
            feedback_input,
            missing_input,
            model_metadata_search,
            provider_model_filter: cx.new(|cx| TextInput::new(window, cx).localized_placeholder("deerflow.settings.search_models")),
            model_metadata: model_metadata::MetadataState::default(),
            providers: provider_editor::Editor::new(window, cx),
            skills_session_id: None,
            skills_local_session_id: None,
            skills_session_title: String::new(),
            draft: None,
            saved_draft: None,
            invalid_text: HashMap::new(),
            field_anchors: HashMap::new(),
            search_target: None,
            focus_pending: None,
            search_key: None,
            search_catalogue: Vec::new(),
            skill_center_tab: presentation::SkillCenterTab::default(),
            skill_center_loads: Default::default(),
            show_more: false,
            readiness: None,
            selected_mcp: 0,
            selected_external_agent: 0,
            selected_mcp_pair: 0,
            fields: Vec::new(),
            input_text: vec![String::new(); FIELD_COUNT],
            errors: HashMap::new(),
            section: Section::Common,
            selected_model: 0,
            selected_tool: 0,
            selected_skill_source: 0,
            pending_model_names: HashMap::new(),
            roles: roles::RoleEditor::default(),
            advanced: false,
            network_advanced: false,
            network_probe: None,
            dirty: false,
            needs_apply: false,
            request_generation: 0,
            edit_generation: 0,
            pending: None,
            status_pending: false,
            status_generation: 0,
            observed_applied_generation: None,
            refresh_after_start: false,
            startup_request_pending: false,
            startup_completion_pending: false,
            startup_error: None,
            model_refresh_queued: false,
            model_refresh_retry_pending: false,
            status: Value::Null,
            applied_values: Vec::new(),
            error: None,
            notice: None,
            confirm_reload: false,
            confirm_portable: false,
            exit_requested: false,
            exit_after_save: false,
            exit_focus: cx.focus_handle(),
            polling: false,
            sessions: Vec::new(),
            session_page: 0,
            memory_page: 0,
            memory_scope: "workspace".into(),
            selected_session: None,
            memory_data: Value::Null,
            global_memory: Default::default(),
            chat_memory: None,
            chat_memory_input: cx.new(|cx| TextInput::new(window, cx).multi_line().localized_placeholder("deerflow.settings.correct_memory")),
            global_memory_input: cx.new(|cx| TextInput::new(window, cx).multi_line().localized_placeholder("deerflow.settings.save_memory")),
            diagnostic_data: Value::Null,
            proposals: Vec::new(),
            proposal: None,
            revisions: Vec::new(),
            proposal_diff,
            confirm_manage: None,
            skill_browser: SkillBrowser::default(),
            settings_contract: settings_contract::Capabilities::default(),
        }
    }
    fn busy(&self) -> bool {
        self.pending.is_some()
    }
    fn applying(&self) -> bool {
        self.pending.as_deref() == Some("apply")
            || self.status["applying"].as_bool().unwrap_or(false)
    }
    fn can_edit(&self) -> bool {
        self.draft.is_some() && !self.busy() && !self.editing_locked()
    }

    fn editing_locked(&self) -> bool {
        deerflow_editing_locked(&self.status, self.pending.as_deref())
    }

    /// Recreate only the presentation of the draft. A full rebind calls
    /// set_content, which resets selections and can emit an edit event.
    pub(super) fn refresh_localized_text(&mut self, cx: &mut Context<Waku>) {
        for text in [&mut self.error, &mut self.startup_error, &mut self.network_probe].into_iter().flatten() {
            waku_client::Diagnostic::refresh_cached(text);
        }
        let localized: HashMap<_, _> = fields_for(self)
            .into_iter()
            .map(|field| (field.path, (field.label, field.hint)))
            .collect();
        for field in &mut self.fields {
            let Some((label, hint)) = localized.get(&field.path) else { continue };
            field.label.clone_from(label);
            field.hint.clone_from(hint);
            if let Some(slot) = field.slot {
                self.inputs[slot].update(cx, |input, cx| input.set_placeholder(hint.clone(), cx));
            }
            if let Some(invalid) = self.invalid_text.get(&field.path)
                && let Err(message) = parse_field(invalid, field.kind)
            {
                self.errors.insert(field.path.clone(), message);
            }
        }
        self.search_catalogue = presentation::search_catalogue(self);
        self.applied_values = effective::read(&self.status);
        let skills = &mut self.skill_browser;
        skills.auto_patch.refresh_localized_text();
        skills.discovery.refresh_localized_text();
        skills.learning.refresh_localized_text();
        skills.behavior_inspector.refresh_localized_text();
        if let Some(proposal) = &self.proposal
            && skills.behavior.as_ref().is_some_and(|view| view.matches(proposal))
            && let Ok(view) = behavior::BehaviorView::parse(proposal)
        {
            skills.behavior = view;
        }
    }

    fn can_edit_field(&self, path: &str) -> bool {
        self.can_edit()
            && self.settings_contract.allows(path)
            && (path != roles::NAME_PATH || self.settings_contract.allows("/subagents/agents"))
    }

    pub(super) fn service_phase(&self) -> DeerFlowServicePhase {
        deerflow_service_phase(
            &self.status,
            self.startup_request_pending,
            self.startup_completion_pending,
            self.startup_error.is_some(),
            self.pending.as_deref(),
        )
    }

    pub(super) fn startup_failed(&self) -> bool {
        self.startup_error.is_some() || self.status["warmup"] == "failed"
    }

    fn observe_saved_revision(&mut self) {
        if self.status["running"] == true
            && let Some(wanted) = self.draft.as_ref().and_then(|doc| doc["external_agents_effective_revision"].as_str())
            && wanted != self.status["acp_agents_revision"].as_str().unwrap_or("disabled")
        {
            self.needs_apply = true;
        }
        if let (Some(saved), Some(running)) = (
            self.draft
                .as_ref()
                .and_then(|doc| doc["config_revision"].as_str()),
            self.status["config_revision"].as_str(),
        ) {
            if saved != running {
                self.needs_apply = true;
            }
        }
    }
}

fn field_text(value: &Value, kind: Kind) -> String {
    match kind {
        Kind::Names | Kind::Arguments => match value {
            Value::Null => String::new(),
            Value::Array(items) if items.is_empty() => {
                if matches!(kind, Kind::Names) {
                    "[]".into()
                } else {
                    String::new()
                }
            }
            Value::Array(items) if items.iter().all(Value::is_string) => items
                .iter()
                .filter_map(Value::as_str)
                .collect::<Vec<_>>()
                .join("\n"),
            _ => value.to_string(),
        },
        Kind::Json => serde_json::to_string_pretty(value).unwrap_or_default(),
        _ => value.as_str().map(str::to_owned).unwrap_or_else(|| {
            if value.is_null() {
                String::new()
            } else {
                value.to_string()
            }
        }),
    }
}
fn parse_field(text: &str, kind: Kind) -> Result<Value, String> {
    match kind {
        Kind::Text | Kind::Multiline => Ok(Value::String(text.to_owned())),
        Kind::Integer => text
            .trim()
            .parse::<i64>()
            .map(Value::from)
            .map_err(|_| crate::i18n::label("deerflow.validation.integer").into()),
        Kind::Number => text
            .trim()
            .parse::<f64>()
            .ok()
            .filter(|v| v.is_finite())
            .map(Value::from)
            .ok_or_else(|| crate::i18n::label("deerflow.validation.number").into()),
        Kind::Json => serde_json::from_str(text).map_err(|e| tr!("deerflow.validation.json", e = e)),
        Kind::Arguments => Ok(json!(if text.is_empty() {
            vec![]
        } else {
            text.lines().map(str::to_owned).collect::<Vec<_>>()
        })),
        Kind::OptionalInteger | Kind::OptionalNumber if text.trim().is_empty() => Ok(Value::Null),
        Kind::OptionalInteger => parse_field(text, Kind::Integer),
        Kind::OptionalNumber => parse_field(text, Kind::Number),
        Kind::Names => {
            let text = text.trim();
            Ok(if text.is_empty() {
                Value::Null
            } else if text == "[]" {
                json!([])
            } else {
                json!(
                    text.lines()
                        .map(str::trim)
                        .filter(|line| !line.is_empty())
                        .collect::<Vec<_>>()
                )
            })
        }
        _ => Err(crate::i18n::label("deerflow.validation.text_unsupported").into()),
    }
}
fn migration_acknowledged(document: &Value) -> bool {
    let migration = &document["config_migration"];
    migration["required"] != true
        || (migration["source_revision"]
            .as_str()
            .is_some_and(|revision| !revision.is_empty())
            && document["config_migration_ack"] == migration["source_revision"]
            && document["config_revision"] == migration["source_revision"])
}

fn set_value(document: &mut Value, path: &str, value: Value) {
    if let Some((parent, key)) = path.rsplit_once('/') {
        if let Some(object) = document.pointer_mut(parent).and_then(Value::as_object_mut) {
            object.insert(key.to_owned(), value);
        }
    }
}
fn set_edit_value(document: &mut Value, path: &str, value: Value) -> Result<(), String> {
    if path.starts_with("/subagents/agents/") || path.starts_with("/subagents/custom_agents/") {
        roles::set_field(document, path, value)
    } else {
        set_value(document, path, value);
        Ok(())
    }
}
fn remap_model_references(document: &mut Value, names: &HashMap<String, String>) {
    fn replace(value: &mut Value, names: &HashMap<String, String>, allow_inherit: bool) {
        if let Some(current) = value.as_str() {
            if allow_inherit && current == "inherit" {
                return;
            }
            if let Some(replacement) = names.get(current) {
                *value = json!(replacement);
            }
        }
    }
    for path in ["/default_model", "/runtime/model_name"] {
        if let Some(value) = document.pointer_mut(path) {
            replace(value, names, false);
        }
    }
    for path in ["/subagents/agents", "/subagents/custom_agents"] {
        if let Some(agents) = document.pointer_mut(path).and_then(Value::as_object_mut) {
            for agent in agents.values_mut() {
                if let Some(model) = agent.get_mut("model") {
                    replace(model, names, true);
                }
            }
        }
    }
}
fn rename_model_references(document: &mut Value, old: &str, new: &str) {
    remap_model_references(document, &HashMap::from([(old.to_owned(), new.to_owned())]));
}
fn model_name_index(path: &str) -> Option<usize> {
    let pieces: Vec<_> = path.split('/').collect();
    if pieces.len() == 4 && pieces[1] == "models" && pieces[3] == "name" {
        pieces[2].parse().ok()
    } else {
        None
    }
}
fn document_with_model_names(
    document: &Value,
    pending: &HashMap<usize, String>,
) -> Result<Value, String> {
    let models = document["models"].as_array().ok_or(crate::i18n::label("deerflow.validation.invalid_models"))?;
    if pending.keys().any(|index| *index >= models.len()) {
        return Err(crate::i18n::label("deerflow.validation.models_changed").into());
    }
    let mut unique = HashSet::new();
    let mut names = Vec::new();
    let mut remap = HashMap::new();
    for (index, model) in models.iter().enumerate() {
        let old = model["name"].as_str().unwrap_or("");
        let new = pending
            .get(&index)
            .map(String::as_str)
            .unwrap_or(old)
            .trim();
        if new.is_empty() {
            return Err(crate::i18n::label("deerflow.validation.empty_model_name").into());
        }
        if !unique.insert(new.to_owned()) {
            return Err(tr!("deerflow.validation.duplicate_model_name", new = new));
        }
        names.push(new.to_owned());
        if old != new {
            remap.insert(old.to_owned(), new.to_owned());
        }
    }
    let mut result = document.clone();
    for (index, name) in names.into_iter().enumerate() {
        result["models"][index]["name"] = json!(name);
    }
    // One lookup per reference keeps renaming chains/swaps from cascading.
    remap_model_references(&mut result, &remap);
    Ok(result)
}

fn request_deerflow_with_draft(
    operation: &str,
    mut input: Value,
    base: Option<&Value>,
    mut request: impl FnMut(&str, Value) -> anyhow::Result<Value>,
) -> anyhow::Result<Value> {
    if matches!(operation, "validate" | "save" | "save-and-apply") {
        let base =
            base.ok_or_else(|| anyhow::anyhow!(crate::i18n::label("deerflow.validation.missing_snapshot")))?;
        let mut latest = request("snapshot", json!({}))?;
        input = rebase::rebase_document(base, &input, &latest).map_err(anyhow::Error::msg)?;
        if operation == "save-and-apply" && input["client_mcp_servers"] != latest["client_mcp_servers"] {
            let servers = input["client_mcp_servers"].take();
            input["client_mcp_servers"] = latest["client_mcp_servers"].clone();
            if input == latest {
                let saved = request("save-mcp", json!({
                    "client_mcp_servers": servers,
                    "client_mcp_servers_revision": latest["client_mcp_servers_revision"],
                }))?;
                latest["client_mcp_servers"] = saved["client_mcp_servers"].clone();
                latest["client_mcp_servers_revision"] = saved["client_mcp_servers_revision"].clone();
                return Ok(json!({"document": latest, "mcp_applied": true}));
            }
            input["client_mcp_servers"] = servers;
        }
    }
    // The backend still checks the merged revision; a later writer must not
    // cause an unconditional retry that could overwrite concurrent changes.
    request(operation, input)
}

impl Waku {
    pub(super) fn deerflow_sync_missing_session(&mut self, cx: &mut Context<Self>) {
        let context = missing_session_context(self.selected_session());
        let local = context.as_ref().map(|(local, _, _)| *local);
        let native = context.as_ref().map(|(_, native, _)| native.clone());
        let title = context.map(|(_, _, title)| title).unwrap_or_default();
        let state = &mut self.deerflow_settings;
        let changed = state.skills_local_session_id != local || state.skills_session_id != native;
        state.skills_session_title = title;
        if changed {
            state.skill_browser.missing.set_session(native.as_deref());
            // Local views may share a native session; switching views still
            // revokes the form's previously observed action state.
            state.skill_browser.missing.invalidate();
            state.skill_browser.set_learning_session(native.as_deref());
            state.skills_local_session_id = local;
            state.skills_session_id = native;
            if state.confirm_manage.as_ref().is_some_and(|(_, request)| {
                request["operation"]
                    .as_str()
                    .is_some_and(|op| op.starts_with("skill.missing."))
                    || learning_state::session_bound(request)
            }) {
                state.confirm_manage = None;
            }
            self.deerflow_freeze_inputs(cx);
            cx.notify();
        }
    }

    pub(super) fn auto_start_deerflow(&mut self, cx: &mut Context<Self>) {
        // A remote Waku daemon is managed outside this desktop process.
        if self.daemon.is_remote() {
            return;
        }
        self.deerflow_settings.startup_request_pending = true;
        self.deerflow_settings.startup_completion_pending = true;
        self.deerflow_settings.startup_error = None;
        cx.notify();
        let daemon = self.daemon.client();
        cx.spawn(async move |this, cx| {
            let result: anyhow::Result<Value> = cx
                .background_executor()
                .spawn(async move {
                    match daemon.request(
                        Uuid::nil(),
                        Uuid::nil(),
                        waku_client::Command::DeerFlow {
                            operation: "start".into(),
                            input: json!({}),
                        },
                    )? {
                        waku_client::ResponsePayload::DeerFlow { data } => Ok(data),
                        _ => anyhow::bail!(crate::i18n::label("deerflow.settings.invalid_response")),
                    }
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                this.deerflow_settings.startup_request_pending = false;
                match result {
                    Ok(status) => {
                        // A status read started before the start response must not
                        // overwrite the newer startup state when it returns.
                        this.deerflow_settings.status_generation += 1;
                        this.deerflow_settings.status_pending = false;
                        this.deerflow_settings.set_status(status);
                        this.deerflow_settings.error = None;
                        this.deerflow_settings.refresh_after_start = true;
                        this.deerflow_status(cx);
                        this.deerflow_poll_status(cx);
                    }
                    Err(error) => {
                        let message = redact_deerflow_message(
                            &tr!("deerflow.settings.auto_start_failed", error = error),
                            this.deerflow_settings.draft.as_ref(),
                        );
                        this.deerflow_settings.startup_completion_pending = false;
                        this.deerflow_settings.startup_error = Some(message.clone());
                        this.deerflow_settings.error = Some(message);
                        this.show_toast(crate::i18n::label("deerflow.settings.startup_failed"));
                    }
                }
                cx.notify();
            });
        })
        .detach();
    }

    pub(crate) fn has_unsaved_deerflow_settings(&self) -> bool {
        self.deerflow_settings.dirty || self.deerflow_settings.busy()
    }

    pub(crate) fn request_deerflow_exit(
        &mut self,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> bool {
        if !self.has_unsaved_deerflow_settings() {
            return false;
        }
        self.settings_page = Some(SettingsPage::DeerFlow);
        self.deerflow_select_section(Section::Common, cx);
        self.deerflow_settings.exit_requested = true;
        window.focus(&self.deerflow_settings.exit_focus, cx);
        window.activate_window();
        cx.notify();
        true
    }

    pub(super) fn close_window_with_deerflow_guard(
        &mut self,
        _: &CloseWindow,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if !self.request_deerflow_exit(window, cx) {
            crate::platform::hide_window(window);
        }
    }

    pub(super) fn ensure_deerflow_settings(&mut self, cx: &mut Context<Self>) {
        self.deerflow_sync_missing_session(cx);
        if !self.deerflow_settings.busy()
            && (self.deerflow_settings.draft.is_none()
                || !self.deerflow_settings.dirty && !self.deerflow_settings.editing_locked())
        {
            self.deerflow_request("snapshot", json!({}), cx);
        }
        self.deerflow_status(cx);
        if self.deerflow_settings.section == Section::SkillCenter {
            self.deerflow_queue_skill_center(cx);
        }
    }

    fn deerflow_queue_skill_center(&mut self, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings;
        state.skill_center_loads = skills::skill_center_load_requests(
            state.skill_center_tab,
            state.skills_session_id.as_deref(),
        );
        self.deerflow_flush_skill_center(cx);
    }

    // Entry and response callbacks only; render never schedules I/O.
    fn deerflow_flush_skill_center(&mut self, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings;
        if self.settings_page != Some(SettingsPage::DeerFlowSkillCenter) {
            state.skill_center_loads.clear();
            return;
        }
        if state.busy() || state.applying() || state.status["running"] != true {
            return;
        }
        if let Some(request) = state.skill_center_loads.pop_front() {
            self.deerflow_request("manage", request, cx);
        }
    }

    fn deerflow_freeze_inputs(&mut self, cx: &mut Context<Self>) {
        let state = &mut self.deerflow_settings;
        state.settings_contract = settings_contract::Capabilities::read(
            state.draft.as_ref().unwrap_or(&Value::Null),
            &state.status,
        );
        for (slot, input) in state.inputs.iter().enumerate() {
            let read_only = state
                .fields
                .iter()
                .find(|field| field.slot == Some(slot))
                .is_none_or(|field| !state.can_edit_field(&field.path));
            input.update(cx, |input, cx| {
                input.set_read_only(read_only);
                cx.notify();
            });
        }
        let read_only = !state.generation_editable();
        for input in &state.generation_inputs {
            input.update(cx, |input, cx| {
                input.set_read_only(read_only);
                cx.notify();
            });
        }
        let read_only = !state.feedback_editable();
        state.feedback_input.update(cx, |input, cx| {
            input.set_read_only(read_only);
            cx.notify();
        });
        let read_only = !state.missing_editable();
        state.missing_input.update(cx, |input, cx| {
            input.set_read_only(read_only);
            cx.notify();
        });
    }

    fn deerflow_request(&mut self, operation: &str, mut input: Value, cx: &mut Context<Self>) {
        if self.deerflow_settings.busy() {
            return;
        }
        if matches!(
            operation,
            "snapshot" | "validate" | "save" | "save-and-apply" | "apply"
        ) {
            self.deerflow_settings.model_metadata.invalidate();
        }
        if operation == "manage" {
            self.deerflow_settings
                .skill_browser
                .normalize_proposal_list(&mut input);
        }
        if operation == "manage"
            && (input["operation"]
                .as_str()
                .is_some_and(|op| op.starts_with("skill.missing."))
                || learning_state::session_bound(&input))
        {
            self.deerflow_sync_missing_session(cx);
            // Only an exact unresolved keyed mutation or read-only learning
            // reconciliation can refer to the previous session.
            if input["session_id"].as_str() != self.deerflow_settings.skills_session_id.as_deref()
                && !self
                    .deerflow_settings
                    .skill_browser
                    .is_original_retry(&input)
                && !self
                    .deerflow_settings
                    .skill_browser
                    .learning
                    .is_reconciliation(&input)
            {
                self.deerflow_settings.error =
                    Some(crate::i18n::label("deerflow.settings.session_changed").into());
                cx.notify();
                return;
            }
        }
        if operation == "manage"
            && skills::is_skill_operation(&input)
            && !self
                .deerflow_settings
                .skill_browser
                .can_begin_at(&input, &self.deerflow_settings.status)
        {
            self.deerflow_settings.error =
                Some(crate::i18n::label("deerflow.settings.skill_retry").into());
            cx.notify();
            return;
        }
        match operation {
            "start" => {
                self.deerflow_settings.startup_completion_pending = true;
                self.deerflow_settings.startup_error = None;
            }
            "stop" | "cancel-apply" | "apply" | "save-and-apply" => {
                self.deerflow_settings.startup_completion_pending = false;
                self.deerflow_settings.startup_error = None;
            }
            _ => {}
        }
        self.deerflow_settings.request_generation += 1;
        let generation = self.deerflow_settings.request_generation;
        let edits = self.deerflow_settings.edit_generation;
        self.deerflow_settings.pending = Some(operation.into());
        if matches!(
            operation,
            "apply" | "save-and-apply" | "start" | "stop" | "cancel-apply"
        ) {
            self.deerflow_settings.model_refresh_queued = false;
            self.deerflow_settings.skill_browser.invalidate();
            self.deerflow_settings.confirm_manage = None;
        }
        if matches!(operation, "apply" | "save-and-apply")
            && self.deerflow_settings.observed_applied_generation.is_none()
        {
            self.deerflow_settings.observed_applied_generation = Some(
                self.deerflow_settings.status["applied_generation"]
                    .as_u64()
                    .unwrap_or(0),
            );
        }
        if matches!(operation, "stop" | "cancel-apply") {
            self.deerflow_settings.refresh_after_start = false;
        }
        if matches!(
            operation,
            "apply" | "save-and-apply" | "start" | "stop" | "cancel-apply"
        ) {
            self.deerflow_settings.status_generation += 1;
            self.deerflow_settings.status_pending = false;
        }
        self.deerflow_settings.error = None;
        self.deerflow_settings.notice = None;
        self.deerflow_freeze_inputs(cx);
        let management_request = input.clone();
        let service_generation = self.deerflow_settings.status["applied_generation"].as_u64();
        let service_identity = skills::service_identity(&self.deerflow_settings.status);
        let structured_manage =
            operation == "manage" && skills::is_skill_operation(&management_request);
        if structured_manage {
            self.deerflow_settings
                .skill_browser
                .begin_at(&management_request, &self.deerflow_settings.status);
            if management_request["operation"] == "skill.learning.control.set" {
                self.deerflow_settings.proposals.clear();
                self.deerflow_settings.proposal = None;
                self.deerflow_settings
                    .proposal_diff
                    .update(cx, |input, cx| input.set_content(String::new(), cx));
            }
        }
        let operation = operation.to_owned();
        let saved_draft = if matches!(operation.as_str(), "validate" | "save" | "save-and-apply") {
            self.deerflow_settings.saved_draft.clone()
        } else {
            None
        };
        let daemon = self.daemon.client();
        cx.spawn(async move |this, cx| {
            let request_operation = if structured_manage {
                "manage-envelope".to_owned()
            } else {
                operation.clone()
            };
            let result: anyhow::Result<Value> = cx
                .background_executor()
                .spawn(async move {
                    request_deerflow_with_draft(
                        &request_operation,
                        input,
                        saved_draft.as_ref(),
                        |operation, input| match daemon.request(
                            Uuid::nil(),
                            Uuid::nil(),
                            waku_client::Command::DeerFlow {
                                operation: operation.to_owned(),
                                input,
                            },
                        )? {
                            waku_client::ResponsePayload::DeerFlow { data } => Ok(data),
                            _ => anyhow::bail!(crate::i18n::label("deerflow.settings.invalid_response")),
                        },
                    )
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                if this.deerflow_settings.request_generation != generation {
                    return;
                }
                this.deerflow_settings.pending = None;
                if operation == "check-readiness"
                    && (skills::service_identity(&this.deerflow_settings.status) != service_identity
                        || this.deerflow_settings.status["applied_generation"].as_u64() != service_generation)
                {
                    this.deerflow_settings.readiness = None;
                    this.deerflow_settings.notice = Some(crate::i18n::label("deerflow.settings.service_changed").into());
                    this.deerflow_freeze_inputs(cx);
                    cx.notify();
                    return;
                }
                if structured_manage
                    && (management_request["operation"]
                        .as_str()
                        .is_some_and(|op| op.starts_with("skill.missing."))
                        || learning_state::session_bound(&management_request))
                {
                    this.deerflow_sync_missing_session(cx);
                }
                if structured_manage
                    && (this.deerflow_settings.status["applied_generation"].as_u64()
                        != service_generation
                        || skills::service_identity(&this.deerflow_settings.status)
                            != service_identity
                        || this.deerflow_settings.status["running"].as_bool() == Some(false))
                {
                    this.deerflow_settings
                        .skill_browser
                        .transport_failed(&management_request);
                    this.deerflow_service_error(
                        crate::i18n::label("deerflow.settings.service_refresh"),
                        cx,
                    );
                    this.deerflow_freeze_inputs(cx);
                    cx.notify();
                    return;
                }
                if matches!(
                    operation.as_str(),
                    "apply" | "save-and-apply" | "start" | "stop" | "cancel-apply"
                ) {
                    // A poll launched while this command was in flight may
                    // return afterward with an older service state.
                    this.deerflow_settings.status_generation += 1;
                    this.deerflow_settings.status_pending = false;
                }
                if result.is_err() {
                    this.deerflow_settings.exit_after_save = false;
                }
                let saved_for_exit = result.is_ok()
                    && operation == "save"
                    && this.deerflow_settings.exit_after_save
                    && this.deerflow_settings.edit_generation == edits;
                match result {
                    Err(error) => {
                        this.deerflow_settings.skill_center_loads.clear();
                        if structured_manage {
                            this.deerflow_settings
                                .skill_browser
                                .transport_failed(&management_request);
                        }
                        let message = if operation == "apply" && this.deerflow_settings.needs_apply
                        {
                            tr!("deerflow.settings.apply_failed", error = error)
                        } else {
                            error.to_string()
                        };
                        if operation == "start" {
                            this.deerflow_settings.startup_completion_pending = false;
                            this.deerflow_settings.startup_error = Some(redact_deerflow_message(
                                &message,
                                this.deerflow_settings.draft.as_ref(),
                            ));
                        }
                        if operation == "test-network" && this.deerflow_settings.edit_generation == edits {
                            this.deerflow_settings.network_probe = Some(redact_deerflow_message(&message, this.deerflow_settings.draft.as_ref()));
                        }
                        this.deerflow_service_error(&message, cx);
                    }
                    Ok(data) => match operation.as_str() {
                        "snapshot" | "save" | "save-and-apply" => {
                            this.deerflow_settings.readiness = None;
                            this.deerflow_settings.network_probe = None;
                            let mcp_applied = data["mcp_applied"] == true;
                            let (document, application) = if operation == "save-and-apply" {
                                (data["document"].clone(), data.get("status").cloned())
                            } else {
                                (data, None)
                            };
                            let hot_reloaded = application
                                .as_ref()
                                .is_some_and(|status| status["hot_reloaded"] == true);
                            if this.deerflow_settings.edit_generation == edits {
                                this.deerflow_settings.model_metadata.reset_draft();
                                this.deerflow_settings.providers.reset_draft();
                                this.deerflow_settings.saved_draft = Some(document.clone());
                                this.deerflow_settings.invalid_text.clear();
                                this.deerflow_settings.draft = Some(document);
                                this.deerflow_settings.observe_saved_revision();
                                this.deerflow_settings.pending_model_names.clear();
                                if operation != "snapshot" {
                                    if let Some(name) = &this.deerflow_settings.roles.pending_name {
                                        this.deerflow_settings.roles.selected.name =
                                            name.trim().to_owned();
                                    }
                                }
                                this.deerflow_settings.roles.pending_name = None;
                                this.deerflow_settings.dirty = false;
                                this.deerflow_settings.errors.clear();
                                this.deerflow_settings.confirm_reload = false;
                                this.deerflow_rebind(cx);
                                if mcp_applied {
                                    this.deerflow_settings.notice = Some(crate::i18n::label("deerflow.settings.mcp_saved").into());
                                } else if hot_reloaded {
                                    this.deerflow_settings.needs_apply = false;
                                    this.deerflow_settings.observe_saved_revision();
                                    this.deerflow_settings.notice =
                                        Some(crate::i18n::label("deerflow.settings.models_saved").into());
                                } else if matches!(operation.as_str(), "save" | "save-and-apply") {
                                    this.deerflow_settings.needs_apply = true;
                                    this.deerflow_settings.notice =
                                        Some(crate::i18n::label("deerflow.settings.apply_pending").into());
                                } else {
                                    this.deerflow_settings.notice = Some(crate::i18n::label("deerflow.settings.loaded").into());
                                }
                            } else {
                                this.deerflow_settings.notice = Some(
                                    crate::i18n::label("deerflow.settings.new_draft").into(),
                                );
                            }
                            if let Some(status) = application {
                                this.deerflow_settings.set_status(status);
                                if hot_reloaded {
                                    this.deerflow_settings.needs_apply = false;
                                    this.deerflow_settings.observe_saved_revision();
                                    this.deerflow_settings.observed_applied_generation = Some(
                                        this.deerflow_settings.status["applied_generation"]
                                            .as_u64()
                                            .unwrap_or(0),
                                    );
                                    this.deerflow_settings.diagnostic_data = Value::Null;
                                    this.deerflow_settings.model_refresh_queued = true;
                                    this.deerflow_flush_model_refresh(cx);
                                } else {
                                    this.deerflow_status(cx);
                                    this.deerflow_poll_status(cx);
                                }
                            }
                        }
                        "manage" => {
                            if structured_manage {
                                this.deerflow_skill_response(&management_request, data, cx);
                            } else {
                                this.deerflow_managed(&management_request, data, cx);
                            }
                            if matches!(management_request["operation"].as_str(), Some("proposal.approve" | "proposal.publish_retry" | "proposal.reject" | "proposal.rollback" | "skill.set_enabled" | "skill.delete"))
                                && !this.deerflow_settings.skill_center_loads.iter().any(|request| request["operation"] == "skill.auto_patch.status")
                            {
                                this.deerflow_settings.skill_center_loads.push_back(json!({"operation":"skill.auto_patch.status"}));
                            }
                        }
                        "check-readiness" => {
                            this.deerflow_settings.readiness = Some(data);
                            this.deerflow_settings.notice = Some(crate::i18n::label("deerflow.settings.local_checked").into());
                        }
                        "validate" => this.deerflow_settings.notice = Some(crate::i18n::label("deerflow.settings.valid").into()),
                        "test-acp-agent" => {
                            this.deerflow_settings.notice = Some(tr!(
                                "deerflow.settings.handshake",
                                server = data["agentInfo"]["name"].as_str().unwrap_or("Agent"),
                                version = data["agentInfo"]["version"].as_str().unwrap_or(""),
                                protocol = data["protocolVersion"],
                                capabilities = if data["agentCapabilities"]["loadSession"] == true { crate::i18n::label("deerflow.settings.resume_supported") } else { crate::i18n::label("deerflow.settings.single_turn") }
                            ));
                        }
                        "list-provider-models" => {
                            if this.deerflow_settings.edit_generation == edits {
                                this.deerflow_receive_provider_models(&management_request["provider"], data, cx);
                            }
                        }
                        "test-network" => {
                            if this.deerflow_settings.edit_generation == edits {
                                this.deerflow_settings.network_probe = Some(network::probe_notice(&data));
                            }
                        }
                        "test-model" => {
                            if data["capabilities"].is_object() {
                                this.deerflow_settings.notice = Some(capability_probe::capability_notice(&data));
                            } else if data["ok"].as_bool() == Some(true) {
                                this.deerflow_settings.notice =
                                    Some(tr!("deerflow.settings.connection_ok", ms = data["latency_ms"]));
                            } else {
                                this.deerflow_settings.error = Some(tr!(
                                        "deerflow.settings.connection_failed",
                                        reason = data["error_type"]
                                        .as_str()
                                        .unwrap_or(crate::i18n::label("deerflow.settings.check_endpoint"))
                                    ));
                            }
                        }
                        "apply" | "start" | "stop" | "cancel-apply" => {
                            let hot_reloaded =
                                operation == "apply" && data["hot_reloaded"] == true;
                            this.deerflow_settings.set_status(data);
                            if hot_reloaded {
                                this.deerflow_settings.needs_apply = false;
                                this.deerflow_settings.observe_saved_revision();
                                this.deerflow_settings.observed_applied_generation = Some(
                                    this.deerflow_settings.status["applied_generation"]
                                        .as_u64()
                                        .unwrap_or(0),
                                );
                                this.deerflow_settings.diagnostic_data = Value::Null;
                                this.deerflow_settings.notice =
                                    Some(crate::i18n::label("deerflow.settings.hot_reload").into());
                                this.deerflow_settings.model_refresh_queued = true;
                                this.deerflow_flush_model_refresh(cx);
                            } else {
                                if operation == "start" {
                                    this.deerflow_settings.refresh_after_start = true;
                                }
                                this.deerflow_settings.notice = Some(
                                    match operation.as_str() {
                                        "apply" => crate::i18n::label("deerflow.settings.apply_pending"),
                                        "cancel-apply" => crate::i18n::label("deerflow.settings.wait_cancelled"),
                                        "start" => crate::i18n::label("deerflow.settings.start_requested"),
                                        _ => crate::i18n::label("deerflow.settings.stop_requested"),
                                    }
                                    .into(),
                                );
                                this.deerflow_status(cx);
                                this.deerflow_poll_status(cx);
                            }
                        }
                        _ => {}
                    },
                }
                this.deerflow_freeze_inputs(cx);
                if saved_for_exit {
                    this.deerflow_settings.exit_requested = false;
                    this.deerflow_settings.exit_after_save = false;
                    cx.quit();
                }
                if this.deerflow_settings.error.is_none() {
                    this.deerflow_flush_skill_center(cx);
                } else {
                    this.deerflow_settings.skill_center_loads.clear();
                }
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    fn deerflow_status(&mut self, cx: &mut Context<Self>) {
        if self.deerflow_settings.status_pending {
            return;
        }
        self.deerflow_settings.status_pending = true;
        self.deerflow_settings.status_generation += 1;
        let generation = self.deerflow_settings.status_generation;
        let daemon = self.daemon.client();
        cx.spawn(async move |this, cx| {
            let result: anyhow::Result<Value> = cx
                .background_executor()
                .spawn(async move {
                    match daemon.request(
                        Uuid::nil(),
                        Uuid::nil(),
                        waku_client::Command::DeerFlow {
                            operation: "status".into(),
                            input: json!({}),
                        },
                    )? {
                        waku_client::ResponsePayload::DeerFlow { data } => Ok(data),
                        _ => anyhow::bail!(crate::i18n::label("deerflow.settings.status_failed")),
                    }
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                if this.deerflow_settings.status_generation != generation {
                    return;
                }
                this.deerflow_settings.status_pending = false;
                match result {
                    Ok(status) => {
                        let was_applying = this.deerflow_settings.applying();
                        let applied_generation = status["applied_generation"].as_u64().unwrap_or(0);
                        let applied = this
                            .deerflow_settings
                            .observed_applied_generation
                            .is_some_and(|previous| applied_generation > previous);
                        let ready = model_refresh_ready(&status);
                        if ready && !this.search_plugins.loaded {
                            this.search_plugins_request("search-status", json!({}), cx);
                        }
                        if skills::service_identity(&status)
                            != skills::service_identity(&this.deerflow_settings.status)
                            || status["applied_generation"]
                                != this.deerflow_settings.status["applied_generation"]
                            || status["running"].as_bool() == Some(false)
                        {
                            this.deerflow_settings.skill_browser.invalidate();
                            this.deerflow_settings.confirm_manage = None;
                        }
                        this.deerflow_settings.set_status(status);
                        this.deerflow_settings.observe_saved_revision();
                        if ready
                            && this.deerflow_settings.status["warmup"] != "warming"
                            && this.deerflow_settings.startup_error.take().is_some()
                        {
                            this.deerflow_settings.error = None;
                        }
                        if let Some(error) = localized_apply_error(&this.deerflow_settings.status) {
                            let message = if this.deerflow_settings.needs_apply {
                                tr!("deerflow.settings.apply_failed", error = error)
                            } else {
                                error.to_owned()
                            };
                            this.deerflow_settings.error = Some(redact_deerflow_message(
                                &message,
                                this.deerflow_settings.draft.as_ref(),
                            ));
                            this.deerflow_settings.notice = None;
                        }
                        if ready && (applied || this.deerflow_settings.refresh_after_start) {
                            this.deerflow_settings.needs_apply = false;
                            this.deerflow_settings.observe_saved_revision();
                            this.deerflow_settings.error = None;
                            this.deerflow_settings.refresh_after_start = false;
                            this.deerflow_settings.notice = Some(
                                if this.deerflow_settings.needs_apply {
                                    crate::i18n::label("deerflow.settings.apply_mismatch")
                                } else if applied {
                                    crate::i18n::label("deerflow.settings.applied")
                                } else if this.deerflow_settings.status["warmup"] == "warming" {
                                    crate::i18n::label("deerflow.settings.connected")
                                } else {
                                    crate::i18n::label("deerflow.settings.started")
                                }
                                .into(),
                            );
                            this.deerflow_settings.model_refresh_queued = true;
                            this.deerflow_flush_model_refresh(cx);
                        } else if was_applying
                            && !this.deerflow_settings.applying()
                            && this.deerflow_settings.needs_apply
                            && this.deerflow_settings.status["apply_error"].is_null()
                        {
                            this.deerflow_settings.notice =
                                Some(crate::i18n::label("deerflow.settings.not_applied").into());
                        }
                        if !this.deerflow_settings.applying() {
                            if this.deerflow_settings.observed_applied_generation
                                != Some(applied_generation)
                            {
                                this.deerflow_settings.diagnostic_data = Value::Null;
                            }
                            this.deerflow_settings.observed_applied_generation =
                                Some(applied_generation);
                        }
                        let phase = this.deerflow_settings.service_phase();
                        if this.deerflow_settings.startup_completion_pending {
                            match phase {
                                DeerFlowServicePhase::Ready => {
                                    this.deerflow_settings.startup_completion_pending = false;
                                    this.deerflow_settings.notice =
                                        Some(crate::i18n::label("deerflow.settings.ready_notice").into());
                                    this.show_success_toast(crate::i18n::label("deerflow.settings.ready"));
                                }
                                DeerFlowServicePhase::Failed => {
                                    this.deerflow_settings.startup_completion_pending = false;
                                    if this.deerflow_settings.error.is_none() {
                                        this.deerflow_settings.error =
                                            Some(crate::i18n::label("deerflow.settings.startup_log").into());
                                    }
                                    this.deerflow_settings.startup_error =
                                        this.deerflow_settings.error.clone();
                                    this.show_toast(crate::i18n::label("deerflow.settings.startup_failed"));
                                }
                                _ => {}
                            }
                        }
                        if this.deerflow_settings.applying()
                            || phase == DeerFlowServicePhase::Warming
                            || this.deerflow_settings.startup_completion_pending
                        {
                            this.deerflow_poll_status(cx);
                        }
                    }
                    Err(error) => {
                        let message = redact_deerflow_message(
                            &error.to_string(),
                            this.deerflow_settings.draft.as_ref(),
                        );
                        this.deerflow_settings.error = Some(message.clone());
                        if this.deerflow_settings.startup_completion_pending
                            && !this.deerflow_settings.startup_request_pending
                        {
                            this.deerflow_settings.startup_completion_pending = false;
                            this.deerflow_settings.startup_error = Some(message);
                            this.show_toast(crate::i18n::label("deerflow.settings.status_request_failed"));
                        } else if this.deerflow_settings.applying() {
                            this.deerflow_poll_status(cx);
                        }
                    }
                }
                this.deerflow_freeze_inputs(cx);
                if this.deerflow_settings.error.is_none() {
                    this.deerflow_flush_skill_center(cx);
                }
                cx.notify();
            });
        })
        .detach();
    }

    fn deerflow_poll_status(&mut self, cx: &mut Context<Self>) {
        if self.deerflow_settings.polling {
            return;
        }
        self.deerflow_settings.polling = true;
        cx.spawn(async move |this, cx| {
            cx.background_executor().timer(Duration::from_secs(1)).await;
            let _ = this.update(cx, |this, cx| {
                this.deerflow_settings.polling = false;
                this.deerflow_status(cx);
            });
        })
        .detach();
    }

    pub(super) fn deerflow_field_edited(&mut self, slot: usize, cx: &mut Context<Self>) {
        let text = self.deerflow_settings.inputs[slot]
            .read(cx)
            .content()
            .to_owned();
        // Programmatic field hydration emits Edited too. Comparing the exact
        // hydrated text avoids dirtying a loaded draft or recursively rebinding.
        if self.deerflow_settings.input_text[slot] == text || !self.deerflow_settings.can_edit() {
            return;
        }
        let Some(field) = self
            .deerflow_settings
            .fields
            .iter()
            .find(|f| f.slot == Some(slot))
            .cloned()
        else {
            return;
        };
        if !self.deerflow_settings.can_edit_field(&field.path) {
            return;
        }
        self.deerflow_settings.input_text[slot] = text.clone();
        if field.path.starts_with("/network/") {
            self.deerflow_settings.network_probe = None;
        }
        self.deerflow_metadata_edited(&field.path, cx);
        self.deerflow_settings.dirty = true;
        self.deerflow_settings.edit_generation += 1;
        self.deerflow_settings.notice = None;
        self.deerflow_settings.confirm_reload = false;
        if field.path == roles::NAME_PATH {
            self.deerflow_settings.roles.pending_name = Some(text);
            self.deerflow_settings.errors.remove(&field.path);
            if let Some(document) = &self.deerflow_settings.draft {
                if let Err(error) = self.deerflow_settings.roles.projected(document) {
                    self.deerflow_settings.errors.insert(field.path, error);
                }
            }
            cx.notify();
            return;
        }
        if let Some(index) = model_name_index(&field.path) {
            self.deerflow_settings
                .pending_model_names
                .insert(index, text);
            self.deerflow_settings.errors.remove(&field.path);
            if let Some(document) = &self.deerflow_settings.draft {
                if let Err(error) =
                    document_with_model_names(document, &self.deerflow_settings.pending_model_names)
                {
                    self.deerflow_settings.errors.insert(field.path, error);
                }
            }
            if self.deerflow_settings.providers.selected.is_none() {
                self.deerflow_schedule_model_metadata(cx);
            }
            cx.notify();
            return;
        }
        let parsed = if field.path == "/network/proxy/no_proxy" && text.trim().is_empty() {
            Ok(json!([]))
        } else {
            parse_field(&text, field.kind)
        };
        match parsed {
            Ok(value) => {
                self.deerflow_settings.invalid_text.remove(&field.path);
                self.deerflow_settings.errors.retain(|path, _| {
                    path != &field.path && !path.starts_with(&(field.path.clone() + "/"))
                });
                if let Some(document) = self.deerflow_settings.draft.as_mut() {
                    if field.path == "/network/proxy/url" && !text.trim().is_empty() {
                        set_value(document, "/network/proxy/clear_url", json!(false));
                    }
                    if (field.path.starts_with("/models/") || field.path.starts_with("/model_providers/"))
                        && field.path.ends_with("/api_key")
                        && !text.trim().is_empty()
                    {
                        let clear_path =
                            field.path.trim_end_matches("api_key").to_owned() + "clear_api_key";
                        set_value(document, &clear_path, json!(false));
                    }
                    if field.path.starts_with("/tools/") && !text.is_empty() {
                        if let Some((root, key)) = field.path.rsplit_once('/') {
                            if matches!(key, "api_key" | "https_proxy") {
                                set_value(document, &format!("{root}/clear_{key}"), json!(false));
                            }
                        }
                    }
                    if let Err(error) = set_edit_value(document, &field.path, value) {
                        self.deerflow_settings
                            .errors
                            .insert(field.path.clone(), error);
                    } else {
                        provider_editor::field_changed(document, &field.path);
                    }
                }
            }
            Err(error) => {
                self.deerflow_settings
                    .invalid_text
                    .insert(field.path.clone(), text);
                self.deerflow_settings
                    .errors
                    .insert(field.path.clone(), error);
            }
        }
        if field.path.starts_with("/model_providers/") {
            self.deerflow_settings.providers.refresh_view();
            self.deerflow_settings.providers.field_edited(&field.path);
            if field.path.ends_with("/catalog") { self.schedule_provider_catalog(cx); }
        } else if field.path.ends_with("/catalog_model") || field.path.ends_with("/catalog_provider") {
            self.deerflow_settings.providers.refresh_view();
            self.schedule_provider_catalog(cx);
        } else if field.path.ends_with("/display_name") && self.deerflow_settings.providers.selected.is_some() {
            self.deerflow_settings.providers.refresh_view();
        } else if field.path.starts_with("/models/") && self.deerflow_settings.providers.selected.is_none() {
            self.deerflow_schedule_model_metadata(cx);
        }
        cx.notify();
    }

    fn deerflow_change(&mut self, path: &str, value: Value, cx: &mut Context<Self>) {
        if !self.deerflow_settings.can_edit_field(path) {
            return;
        }
        self.deerflow_metadata_edited(path, cx);
        if path.starts_with("/network/") {
            self.deerflow_settings.network_probe = None;
        }
        self.deerflow_settings.errors.remove(path);
        self.deerflow_settings.invalid_text.remove(path);
        if let Some(document) = self.deerflow_settings.draft.as_mut() {
            if let Err(error) = set_edit_value(document, path, value) {
                self.deerflow_settings.errors.insert(path.into(), error);
                cx.notify();
                return;
            }
            provider_editor::field_changed(document, path);
        }
        if path.starts_with("/model_providers/") {
            self.deerflow_settings.providers.field_edited(path);
        }
        self.deerflow_settings.dirty = true;
        self.deerflow_settings.edit_generation += 1;
        self.deerflow_settings.confirm_reload = false;
        self.deerflow_settings.notice = None;
        if self.deerflow_settings.section == Section::Common {
            self.deerflow_rebind(cx);
        }
        if path.starts_with("/models/") && self.deerflow_settings.providers.selected.is_none() {
            self.deerflow_schedule_model_metadata(cx);
        }
        cx.notify();
    }

    fn deerflow_rebind(&mut self, cx: &mut Context<Self>) {
        let scroll = self.settings_scroll.clone();
        let state = &mut self.deerflow_settings;
        let Some(doc) = state.draft.as_ref() else {
            return;
        };
        state.roles.refresh(doc);
        state.selected_skill_source = state.selected_skill_source.min(
            doc["skill_sources"]["managed"]
                .as_array()
                .map_or(0, |items| items.len().saturating_sub(1)),
        );
        state.selected_model = state.selected_model.min(
            doc["models"]
                .as_array()
                .map_or(0, |a| a.len().saturating_sub(1)),
        );
        if state.section == Section::Models {
            state.providers.refresh_view();
            state.providers.align_selection(doc, &mut state.selected_model);
        }
        state.selected_mcp = state.selected_mcp.min(
            doc["client_mcp_servers"]
                .as_array()
                .map_or(0, |items| items.len().saturating_sub(1)),
        );
        let server = &doc["client_mcp_servers"][state.selected_mcp];
        state.selected_mcp_pair = state.selected_mcp_pair.min(
            server[mcp_editor::pair_key(server)]
                .as_array()
                .map_or(0, |items| items.len().saturating_sub(1)),
        );
        state.selected_external_agent = state.selected_external_agent.min(
            doc["external_agents"].as_array().map_or(0, |rows| rows.len().saturating_sub(1)),
        );
        let mut fields = fields_for(state);
        let (mut single, mut multi) = (0, SINGLE_FIELDS);
        for field in &mut fields {
            if !field.kind.input() {
                continue;
            }
            let slot = if field.kind.multiline() {
                let n = multi;
                multi += 1;
                n
            } else {
                let n = single;
                single += 1;
                n
            };
            if slot >= FIELD_COUNT || (!field.kind.multiline() && slot >= SINGLE_FIELDS) {
                continue;
            }
            field.slot = Some(slot);
            let text = if field.path == roles::NAME_PATH {
                state
                    .roles
                    .pending_name
                    .clone()
                    .unwrap_or_else(|| state.roles.selected.name.clone())
            } else {
                model_name_index(&field.path)
                    .and_then(|index| state.pending_model_names.get(&index))
                    .cloned()
                    .or_else(|| state.invalid_text.get(&field.path).cloned())
                    .unwrap_or_else(|| {
                        field_text(doc.pointer(&field.path).unwrap_or(&Value::Null), field.kind)
                    })
            };
            state.input_text[slot] = text.clone();
            state.inputs[slot].update(cx, |input, cx| {
                input.set_masked(
                    (field.path.ends_with("/api_key") && !(field.path.starts_with("/model_providers/") && state.providers.show_key))
                        || field.path.starts_with("/client_mcp_servers/")
                            && field.path.ends_with("/value"),
                    cx,
                );
                input.set_placeholder(field.hint.clone(), cx);
                input.set_content(text, cx);
            });
        }
        state
            .field_anchors
            .retain(|path, _| fields.iter().any(|field| &field.path == path));
        for field in &fields {
            state
                .field_anchors
                .entry(field.path.clone())
                .or_insert_with(|| gpui::ScrollAnchor::for_handle(scroll.clone()));
        }
        if state.section == Section::Common {
            state.field_anchors.insert(
                "/skill_evolution/enabled".into(),
                gpui::ScrollAnchor::for_handle(scroll),
            );
        }
        state.fields = fields;
        state.search_catalogue = presentation::search_catalogue(state);
        self.deerflow_freeze_inputs(cx);
    }

    pub(super) fn open_deerflow_tools_settings(&mut self, cx: &mut Context<Self>) {
        self.open_settings_page(SettingsPage::DeerFlowTools, cx);
    }

    pub(super) fn open_deerflow_search_settings(&mut self, cx: &mut Context<Self>) {
        self.deerflow_settings.selected_tool = 0;
        self.open_deerflow_tools_settings(cx);
    }

    pub(super) fn open_deerflow_models_settings(&mut self, cx: &mut Context<Self>) {
        self.open_settings_page(SettingsPage::DeerFlowModels, cx);
    }

    fn deerflow_select_section(&mut self, section: Section, cx: &mut Context<Self>) {
        self.deerflow_settings.section = section;
        self.deerflow_settings.advanced = false;
        self.deerflow_settings.search_target = None;
        self.deerflow_settings.search_key = None;
        self.deerflow_rebind(cx);
        cx.notify();
    }

    fn deerflow_save_or_validate(&mut self, operation: &str, cx: &mut Context<Self>) {
        self.finish_provider_catalog_edits(cx);
        if self.deerflow_settings.providers.wait_to_save(operation, self.deerflow_settings.edit_generation) {
            self.deerflow_settings.notice = Some(crate::i18n::label("deerflow.settings.matching").into());
            cx.notify();
            return;
        }
        if operation != "validate"
            && self
                .deerflow_settings
                .draft
                .as_ref()
                .is_some_and(|doc| !migration_acknowledged(doc))
        {
            self.deerflow_settings.error =
                Some(crate::i18n::label("deerflow.settings.review_migration").into());
            cx.notify();
            return;
        }
        if self.deerflow_settings.roles.pending_name.is_some()
            && !self.deerflow_settings.can_edit_field(roles::NAME_PATH)
        {
            self.deerflow_settings.error =
                Some(crate::i18n::label("deerflow.settings.roles_locked").into());
            cx.notify();
            return;
        }
        if let Some(document) = &self.deerflow_settings.draft {
            if !self.deerflow_settings.settings_contract.can_save(document) {
                self.deerflow_settings.error =
                    Some(crate::i18n::label("deerflow.settings.fields_unmatched").into());
                cx.notify();
                return;
            }
        }
        if let Some(issue) = self
            .deerflow_settings
            .draft
            .as_ref()
            .and_then(portable_issue)
        {
            self.deerflow_settings.error = Some(issue);
            cx.notify();
            return;
        }
        if !self.deerflow_settings.errors.is_empty() {
            self.deerflow_settings.error = Some(crate::i18n::label("deerflow.settings.fix_errors").into());
            cx.notify();
            return;
        }
        if let Some(document) = &self.deerflow_settings.draft {
            match document_with_model_names(document, &self.deerflow_settings.pending_model_names)
                .and_then(|doc| self.deerflow_settings.roles.projected(&doc))
            {
                Ok(document) => {
                    let operation =
                        if operation == "save" && !self.deerflow_settings.exit_after_save {
                            "save-and-apply"
                        } else {
                            operation
                        };
                    self.deerflow_request(operation, document, cx);
                }
                Err(error) => {
                    self.deerflow_settings.error = Some(error);
                    cx.notify();
                }
            }
        }
    }

    fn deerflow_add_model(&mut self, cx: &mut Context<Self>) {
        if !self.deerflow_settings.can_edit_field("/models")
            || !self.deerflow_settings.errors.is_empty()
            || !self.deerflow_commit_names(cx)
        {
            return;
        }
        let Some(doc) = self.deerflow_settings.draft.as_mut() else {
            return;
        };
        let Some(items) = doc["models"].as_array_mut() else {
            return;
        };
        let mut number = items.len() + 1;
        while items
            .iter()
            .any(|item| item["name"].as_str() == Some(&format!("model-{number}")))
        {
            number += 1;
        }
        items.push(provider_editor::new_model(format!("model-{number}")));
        self.deerflow_settings.selected_model = items.len() - 1;
        self.deerflow_settings.model_metadata.added(items.len() - 1);
        self.deerflow_settings.dirty = true;
        self.deerflow_settings.edit_generation += 1;
        self.deerflow_rebind(cx);
        cx.notify();
    }

    fn deerflow_remove_model(&mut self, cx: &mut Context<Self>) {
        if !self.deerflow_settings.can_edit_field("/models")
            || !self.deerflow_settings.errors.is_empty()
            || !self.deerflow_commit_names(cx)
        {
            return;
        }
        let state = &mut self.deerflow_settings;
        let Some(doc) = state.draft.as_mut() else {
            return;
        };
        let Some(items) = doc["models"].as_array_mut() else {
            return;
        };
        if items.len() <= 1 || state.selected_model >= items.len() {
            return;
        }
        let removed = items.remove(state.selected_model);
        state.model_metadata.removed(state.selected_model);
        let next = items[0]["name"].as_str().unwrap_or("").to_owned();
        rename_model_references(doc, removed["name"].as_str().unwrap_or(""), &next);
        state.dirty = true;
        state.edit_generation += 1;
        self.deerflow_rebind(cx);
        cx.notify();
    }
}

fn fields_for(state: &DeerFlowSettings) -> Vec<Field> {
    let mut fields = fields_for_section(state, state.section);
    if state.section == Section::Models {
        state.providers.prepare_fields(state, &mut fields);
    }
    fields
}

fn fields_for_section(state: &DeerFlowSettings, section: Section) -> Vec<Field> {
    let mut fields = Vec::new();
    let mut add = |path: String, label: &str, hint: &str, kind| {
        fields.push(Field::new(path, label, hint, kind))
    };
    let doc = state.draft.as_ref().unwrap_or(&Value::Null);
    match section {
        Section::Common => fields.extend(presentation::common_fields(doc)),
        Section::MCP => fields.extend(mcp_editor::fields(state, doc)),
        Section::Sources => fields.extend(skill_sources::fields(doc, state.selected_skill_source)),
        Section::Models if doc["models"].as_array().is_some_and(|a| !a.is_empty()) => {
            let root = format!("/models/{}", state.selected_model);
            for (key, label, hint) in [
                ("name", crate::i18n::label("deerflow.models.config_name"), crate::i18n::label("deerflow.models.config_name_hint")),
                ("display_name", crate::i18n::label("deerflow.models.display_name"), crate::i18n::label("deerflow.models.display_name_hint")),
                ("description", crate::i18n::label("deerflow.models.description"), crate::i18n::label("deerflow.models.description_hint")),
                ("model", crate::i18n::label("deerflow.models.id"), crate::i18n::label("deerflow.models.id_hint")),
                ("base_url", crate::i18n::label("deerflow.models.api_url"), crate::i18n::label("deerflow.models.api_url_hint")),
                (
                    "api_key",
                    "API Key",
                    crate::i18n::label("deerflow.models.key_hint"),
                ),
            ] {
                add(format!("{root}/{key}"), label, hint, Kind::Text);
            }
            add(
                format!("{root}/clear_api_key"),
                crate::i18n::label("deerflow.models.clear_saved_key"),
                crate::i18n::label("deerflow.models.clear_key_hint"),
                Kind::Bool,
            );
            add(
                format!("{root}/provider"),
                crate::i18n::label("deerflow.models.provider"),
                crate::i18n::label("deerflow.models.provider_hint"),
                Kind::Choice(&[("openai", "deerflow.models.compatible")]),
            );
            add(
                format!("{root}/api"),
                crate::i18n::label("deerflow.models.protocol"),
                crate::i18n::label("deerflow.models.protocol_hint"),
                Kind::Choice(&[
                    ("auto", "deerflow.models.protocol_auto"),
                    ("chat_completions", "deerflow.models.api_chat_completions"),
                    ("responses", "deerflow.models.api_responses"),
                ]),
            );
            add(
                format!("{root}/supports_vision"),
                crate::i18n::label("deerflow.models.vision"),
                crate::i18n::label("deerflow.models.provider_capability_hint"),
                Kind::Bool,
            );
            add(
                format!("{root}/supports_audio"),
                crate::i18n::label("deerflow.models.audio"),
                crate::i18n::label("deerflow.models.audio_hint"),
                Kind::Bool,
            );
            add(
                format!("{root}/supports_image_generation"),
                crate::i18n::label("deerflow.models.image_generation"),
                &image_generation_capability::setting_hint(&doc["models"][state.selected_model]),
                Kind::Bool,
            );
            add(
                format!("{root}/context_window"),
                crate::i18n::label("deerflow.models.context"),
                crate::i18n::label("deerflow.models.context_hint"),
                Kind::Integer,
            );
            add(
                format!("{root}/max_output_tokens"),
                crate::i18n::label("deerflow.models.output_limit"),
                crate::i18n::label("deerflow.models.output_limit_hint"),
                Kind::Integer,
            );
            add(
                format!("{root}/max_supported_output_tokens"),
                crate::i18n::label("deerflow.models.service_limit"),
                crate::i18n::label("deerflow.models.service_limit_hint"),
                Kind::Integer,
            );
            add(
                format!("{root}/reasoning_efforts"),
                crate::i18n::label("deerflow.models.effort"),
                crate::i18n::label("deerflow.models.effort_hint"),
                Kind::Names,
            );
            add(
                format!("{root}/thinking_parameter"),
                crate::i18n::label("deerflow.models.thinking_api"),
                crate::i18n::label("deerflow.models.thinking_api_hint"),
                Kind::Choice(&[
                    ("", "deerflow.models.capability_unset"),
                    ("unsupported", "deerflow.models.capability_unsupported"),
                    ("enable_thinking", "deerflow.models.boolean"),
                    ("thinking_type", "deerflow.models.api_thinking_type"),
                    ("reasoning_effort", "deerflow.models.effort_none"),
                ]),
            );
            add(
                format!("{root}/output_token_parameter"),
                crate::i18n::label("deerflow.models.limit_parameter"),
                crate::i18n::label("deerflow.models.limit_parameter_hint"),
                Kind::Choice(&[
                    ("auto", "deerflow.models.automatic"),
                    ("max_tokens", "deerflow.models.api_max_tokens"),
                    ("max_completion_tokens", "deerflow.models.api_max_completion_tokens"),
                ]),
            );
        }
        Section::Agents => {
            add(
                "/subagents/enabled".into(),
                crate::i18n::label("deerflow.agents.enabled"),
                crate::i18n::label("deerflow.agents.enabled_hint"),
                Kind::Bool,
            );
            add(
                "/subagents/max_concurrent".into(),
                crate::i18n::label("deerflow.agents.concurrency"),
                crate::i18n::label("deerflow.agents.concurrency_hint"),
                Kind::Integer,
            );
            for (key, label, hint, kind) in [
                (
                    "timeout_seconds",
                    crate::i18n::label("deerflow.agents.role_timeout"),
                    crate::i18n::label("deerflow.agents.role_timeout_hint"),
                    Kind::OptionalNumber,
                ),
                (
                    "max_depth",
                    crate::i18n::label("deerflow.agents.depth"),
                    crate::i18n::label("deerflow.agents.depth_hint"),
                    Kind::OptionalInteger,
                ),
                (
                    "background_workers",
                    crate::i18n::label("deerflow.agents.slots"),
                    crate::i18n::label("deerflow.agents.slots_hint"),
                    Kind::OptionalInteger,
                ),
                (
                    "max_tasks_per_root",
                    crate::i18n::label("deerflow.agents.child_limit"),
                    crate::i18n::label("deerflow.agents.child_limit_hint"),
                    Kind::OptionalInteger,
                ),
                (
                    "auto_continue",
                    crate::i18n::label("deerflow.agents.auto_continue"),
                    crate::i18n::label("deerflow.agents.auto_continue_hint"),
                    Kind::Bool,
                ),
                (
                    "max_auto_continuations",
                    crate::i18n::label("deerflow.agents.resume_limit"),
                    crate::i18n::label("deerflow.agents.resume_limit_hint"),
                    Kind::OptionalInteger,
                ),
            ] {
                add(format!("/subagents/{key}"), label, hint, kind);
            }
            fields.extend(state.roles.fields(doc));
            fields.extend(external_agents::fields(state, doc));
        }
        Section::Memory => {
            add(
                "/runtime/memory_scope".into(),
                crate::i18n::label("deerflow.memory.scope"),
                crate::i18n::label("deerflow.memory.scope_hint"),
                Kind::Choice(&[
                    ("workspace", "deerflow.memory.project"),
                    ("session", "deerflow.memory.chat"),
                    ("global", "deerflow.memory.global_project"),
                ]),
            );
            for (key, label, hint, kind) in [
                (
                    "enabled",
                    crate::i18n::label("deerflow.memory.enable"),
                    crate::i18n::label("deerflow.memory.enable_hint"),
                    Kind::Bool,
                ),
                (
                    "include_global",
                    crate::i18n::label("deerflow.memory.read_global"),
                    crate::i18n::label("deerflow.memory.read_global_hint"),
                    Kind::Bool,
                ),
                (
                    "injection_enabled",
                    crate::i18n::label("deerflow.memory.inject"),
                    crate::i18n::label("deerflow.memory.inject_hint"),
                    Kind::Bool,
                ),
                (
                    "retrieval_enabled",
                    crate::i18n::label("deerflow.memory.retrieve"),
                    crate::i18n::label("deerflow.memory.retrieve_hint"),
                    Kind::Bool,
                ),
                (
                    "mode",
                    crate::i18n::label("deerflow.memory.mode"),
                    crate::i18n::label("deerflow.memory.mode_hint"),
                    Kind::Choice(&[("middleware", "deerflow.memory.middleware"), ("tool", "deerflow.memory.tool")]),
                ),
            ] {
                add(format!("/memory/{key}"), label, hint, kind);
            }
        }
        Section::Tools => {
            add(
                "/runtime/permission_mode".into(),
                crate::i18n::label("deerflow.tools.approval"),
                crate::i18n::label("deerflow.tools.approval_hint"),
                Kind::Choice(&[
                    ("all", "deerflow.tools.always"),
                    ("dangerous", "deerflow.tools.dangerous"),
                    ("off", "deerflow.tools.never"),
                ]),
            );
            for (path, label, hint) in [
                (
                    "/runtime/enable_bash",
                    crate::i18n::label("deerflow.tools.commands"),
                    crate::i18n::label("deerflow.tools.commands_hint"),
                ),
                (
                    "/sandbox/allow_host_bash",
                    crate::i18n::label("deerflow.tools.host_commands"),
                    crate::i18n::label("deerflow.tools.host_commands_hint"),
                ),
                (
                    "/sandbox/allow_host_tools",
                    crate::i18n::label("deerflow.tools.host_tools"),
                    crate::i18n::label("deerflow.tools.host_tools_hint"),
                ),
            ] {
                add(path.into(), label, hint, Kind::Bool);
            }

            add(
                "/runtime/tool_allowlist".into(),
                crate::i18n::label("deerflow.tools.allowlist"),
                crate::i18n::label("deerflow.tools.allowlist_hint"),
                Kind::Names,
            );
            add(
                "/runtime/tool_denylist".into(),
                crate::i18n::label("deerflow.tools.denylist"),
                crate::i18n::label("deerflow.tools.denylist_hint"),
                Kind::Names,
            );
            fields.extend(tools::fields(doc, state.selected_tool));
        }
        Section::Runtime => {
            for (key, label, hint, kind) in [
                (
                    "model_name",
                    crate::i18n::label("deerflow.runtime.override_model"),
                    crate::i18n::label("deerflow.runtime.override_model_hint"),
                    Kind::InheritableConfiguredModelReference,
                ),
                (
                    "max_active_connections",
                    crate::i18n::label("deerflow.runtime.max_connections"),
                    "1–128",
                    Kind::Integer,
                ),
                ("max_active_runs", crate::i18n::label("deerflow.runtime.max_tasks"), "1–128", Kind::Integer),
                (
                    "max_run_tokens",
                    crate::i18n::label("deerflow.runtime.token_limit"),
                    crate::i18n::label("deerflow.runtime.token_hint"),
                    Kind::Integer,
                ),
                (
                    "max_model_calls",
                    crate::i18n::label("deerflow.runtime.model_limit"),
                    crate::i18n::label("deerflow.runtime.model_hint"),
                    Kind::Integer,
                ),
                (
                    "max_tool_calls",
                    crate::i18n::label("deerflow.runtime.tool_limit"),
                    crate::i18n::label("deerflow.runtime.tool_hint"),
                    Kind::Integer,
                ),
                (
                    "run_timeout_seconds",
                    crate::i18n::label("deerflow.runtime.timeout"),
                    crate::i18n::label("deerflow.runtime.timeout_hint"),
                    Kind::Number,
                ),
                (
                    "queue_timeout_seconds",
                    crate::i18n::label("deerflow.runtime.queue_timeout"),
                    crate::i18n::label("deerflow.runtime.queue_timeout_hint"),
                    Kind::Number,
                ),
            ] {
                add(format!("/runtime/{key}"), label, hint, kind);
            }
            {
                add(
                    "/runtime/prompt_overlay".into(),
                    crate::i18n::label("deerflow.runtime.extra_instructions"),
                    crate::i18n::label("deerflow.runtime.extra_instructions_hint"),
                    Kind::Multiline,
                );
            }
        }
        _ => {}
    }
    fields
}

fn df_group(theme: Theme) -> Div {
    div()
        .mt(px(15.0))
        .w_full()
        .px(px(20.0))
        .py(px(16.0))
        .rounded(px(13.0))
        .bg(theme.raised)
        .flex()
        .flex_col()
        .gap(px(16.0))
}
pub(super) fn df_label(
    label: impl Into<SharedString>,
    hint: impl Into<SharedString>,
    theme: Theme,
) -> Div {
    let label: SharedString = label.into();
    let hint: SharedString = hint.into();
    div()
        .flex_1()
        .min_w_0()
        .child(
            div()
                .text_size(sp(13.5))
                .font_weight(FontWeight::MEDIUM)
                .text_color(theme.text)
                .child(label),
        )
        .child(
            div()
                .mt(px(4.0))
                .text_size(sp(12.5))
                .line_height(sp(18.0))
                .text_color(theme.text_secondary)
                .child(hint),
        )
}
#[derive(Clone, Copy)]
pub(super) enum SettingsButtonStyle {
    Standard { selected: bool },
    ModelAction,
    ModelEmphasis,
    ModelNavigation { selected: bool },
}

impl SettingsButtonStyle {
    fn model_choice(selected: bool) -> Self {
        if selected {
            Self::ModelEmphasis
        } else {
            Self::ModelAction
        }
    }
}

impl From<bool> for SettingsButtonStyle {
    fn from(selected: bool) -> Self {
        Self::Standard { selected }
    }
}

pub(super) fn df_button<E: 'static>(
    id: impl Into<gpui::ElementId>,
    label: impl IntoElement,
    disabled: bool,
    style: impl Into<SettingsButtonStyle>,
    theme: Theme,
    cx: &mut Context<E>,
    action: impl Fn(&mut E, &mut Window, &mut Context<E>) + 'static,
) -> Stateful<Div> {
    let style = style.into();
    let model_control = !matches!(style, SettingsButtonStyle::Standard { .. });
    let (background, border, text, hover) = match style {
        SettingsButtonStyle::Standard { selected: true } => {
            (theme.overlay, theme.accent, theme.text, theme.overlay)
        }
        SettingsButtonStyle::ModelEmphasis if !disabled => {
            (theme.overlay, theme.accent, theme.text, theme.overlay_strong)
        }
        SettingsButtonStyle::ModelNavigation { selected: true } => (
            theme.sidebar_item_background,
            gpui::transparent_black(),
            theme.text,
            theme.overlay_strong,
        ),
        SettingsButtonStyle::ModelNavigation { selected: false } => (
            gpui::transparent_black(),
            gpui::transparent_black(),
            theme.text_secondary,
            theme.sidebar_item_background,
        ),
        SettingsButtonStyle::Standard { selected: false }
        | SettingsButtonStyle::ModelAction
        | SettingsButtonStyle::ModelEmphasis => (
            theme.raised,
            theme.border_strong,
            theme.text_secondary,
            theme.overlay,
        ),
    };
    let button = div()
        .id(id)
        .when(!model_control || !disabled, |button| {
            button.tab_index(0).focus_visible(|style| {
                let style = style.border_color(theme.accent);
                if model_control { style.border_2() } else { style }
            })
        })
        .h(px(29.0))
        .px(px(10.0))
        .rounded(px(7.0))
        .border_1()
        .border_color(border)
        .bg(background)
        .flex()
        .flex_none()
        .items_center()
        .cursor_default()
        .text_size(sp(12.5))
        .text_color(text)
        .when(disabled, |el| el.opacity(0.5))
        .when(!disabled, |el| el.hover(|el| el.bg(hover)))
        .child(label);
    let button = if disabled {
        button
    } else {
        button.on_activation(cx, action)
    };
    #[cfg(all(test, target_os = "windows"))]
    let button = provider_editor::ui_tests::record_button(button);
    button
}

impl Waku {
    pub(super) fn render_deerflow_settings(&self, cx: &mut Context<Self>) -> AnyElement {
        let state = &self.deerflow_settings;
        let theme = Theme::current(cx);
        let busy = state.busy();
        let editable = state.can_edit();
        let invalid = !state.errors.is_empty();
        let loaded = state.draft.is_some();
        let running_text = match state.service_phase() {
            DeerFlowServicePhase::Unknown => crate::i18n::label("deerflow.settings.loading_status"),
            DeerFlowServicePhase::Starting => crate::i18n::label("deerflow.settings.starting_acp"),
            DeerFlowServicePhase::Warming => crate::i18n::label("deerflow.settings.warming_agent"),
            DeerFlowServicePhase::Ready => crate::i18n::label("deerflow.settings.service_ready"),
            DeerFlowServicePhase::Applying => crate::i18n::label("deerflow.settings.waiting_to_apply"),
            DeerFlowServicePhase::Stopping => crate::i18n::label("deerflow.settings.stopping_acp"),
            DeerFlowServicePhase::Failed => {
                if state.startup_failed() {
                    crate::i18n::label("deerflow.settings.service_failed")
                } else {
                    crate::i18n::label("deerflow.settings.apply_acp_failed")
                }
            }
            DeerFlowServicePhase::Stopped => crate::i18n::label("deerflow.settings.service_stopped"),
        };
        let edit_text = if let Some(operation) = state.pending.as_deref() {
            match operation {
                "save" | "save-and-apply" => crate::i18n::label("common.saving"),
                "snapshot" => crate::i18n::label("common.loading_data"),
                "validate" => crate::i18n::label("deerflow.settings.validating"),
                "test-model" => crate::i18n::label("deerflow.settings.testing_model"),
                "test-acp-agent" => crate::i18n::label("deerflow.settings.testing_acp"),
                "test-network" => crate::i18n::label("deerflow.settings.testing_proxy"),
                _ => crate::i18n::label("common.processing"),
            }
        } else if state.dirty {
            crate::i18n::label("deerflow.settings.unsaved")
        } else if state.needs_apply {
            crate::i18n::label("deerflow.settings.pending_apply")
        } else {
            crate::i18n::label("deerflow.settings.saved")
        };
        let mut body = div().child(
            div()
                .mt(px(12.0))
                .flex()
                .items_center()
                .gap(px(8.0))
                .child(
                    div()
                        .flex_1()
                        .text_size(sp(12.5))
                        .text_color(theme.text_secondary)
                        .child(format!("{running_text} · {edit_text}")),
                )
                .when(state.section == Section::Overview, |bar| {
                    bar.child(df_button(
                        "df-settings-more",
                        if state.show_more {
                            crate::i18n::label("deerflow.settings.less")
                        } else {
                            crate::i18n::label("deerflow.settings.more")
                        },
                        busy,
                        state.show_more,
                        theme,
                        cx,
                        |this, _, cx| {
                            this.deerflow_settings.show_more = !this.deerflow_settings.show_more;
                            cx.notify();
                        },
                    ))
                }),
        );
        if state.section == Section::Overview && state.show_more {
            body = body.child(
                df_group(theme).child(
                    div()
                        .flex()
                        .flex_wrap()
                        .gap(px(6.0))
                        .child(df_button(
                            "df-validate",
                            crate::i18n::label("deerflow.settings.validate"),
                            !editable || invalid,
                            false,
                            theme,
                            cx,
                            |this, _, cx| this.deerflow_save_or_validate("validate", cx),
                        ))
                        .child(df_button(
                            "df-reload",
                            crate::i18n::label("deerflow.settings.reload"),
                            busy || state.editing_locked(),
                            false,
                            theme,
                            cx,
                            |this, _, cx| {
                                if this.deerflow_settings.dirty {
                                    this.deerflow_settings.confirm_reload = true;
                                    cx.notify();
                                } else {
                                    this.deerflow_request("snapshot", json!({}), cx);
                                }
                            },
                        ))
                        .when(state.applying(), |actions| {
                            actions.child(df_button(
                                "df-cancel-apply",
                                crate::i18n::label("deerflow.settings.cancel_wait"),
                                busy,
                                false,
                                theme,
                                cx,
                                |this, _, cx| this.deerflow_request("cancel-apply", json!({}), cx),
                            ))
                        }),
                ),
            );
        }
        if let Some(issue) = &state.settings_contract.issue {
            body = body.child(df_group(theme).child(df_label(
                crate::i18n::label("deerflow.settings.read_only"),
                issue.clone(),
                theme,
            )));
        }
        if let Some(doc) = state
            .draft
            .as_ref()
            .filter(|doc| doc["config_migration"]["required"] == true)
        {
            let migration = &doc["config_migration"];
            let confirmed = migration_acknowledged(doc);
            let revision = migration["source_revision"]
                .as_str()
                .unwrap_or("")
                .to_owned();
            let summary = tr!(
                    "deerflow.settings.migration_summary",
                    acp = migration["legacy_local_enabled"],
                    roles = migration["legacy_role_enabled"],
                    enabled = migration["enabled"],
                    limit = migration["max_concurrent"]
                );
            body = body.child(
                df_group(theme)
                    .child(df_label(crate::i18n::label("deerflow.settings.migration_title"), summary, theme))
                    .child(df_label(
                        crate::i18n::label("deerflow.settings.cli_priority"),
                        migration["cli_note"]
                            .as_str()
                            .unwrap_or(crate::i18n::label("deerflow.settings.check_arguments")),
                        theme,
                    ))
                    .child(df_button(
                        "df-config-migration-ack",
                        if confirmed {
                            crate::i18n::label("deerflow.settings.migration_confirmed")
                        } else {
                            crate::i18n::label("deerflow.settings.confirm_migration")
                        },
                        !state.can_edit_field("/config_migration_ack")
                            || confirmed
                            || revision.is_empty(),
                        confirmed,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.deerflow_change("/config_migration_ack", json!(revision), cx)
                        },
                    )),
            );
        }
        if let Some(issue) = state.draft.as_ref().and_then(portable_issue) {
            let mut migration = df_group(theme)
                .child(df_label(crate::i18n::label("deerflow.settings.migration_required"), issue, theme))
                .child(df_label(
                    crate::i18n::label("deerflow.settings.original_unchanged"),
                    crate::i18n::label("deerflow.settings.convert_hint"),
                    theme,
                ));
            if state.confirm_portable {
                migration = migration.child(
                    div()
                        .flex()
                        .gap(px(6.0))
                        .child(df_button(
                            "df-portable-confirm",
                            crate::i18n::label("deerflow.settings.convert_confirm"),
                            busy,
                            false,
                            theme,
                            cx,
                            |this, _, cx| {
                                if let Some(doc) = this.deerflow_settings.draft.as_mut() {
                                    normalize_portable_document(doc);
                                }
                                this.deerflow_settings.confirm_portable = false;
                                this.deerflow_settings.dirty = true;
                                this.deerflow_settings.edit_generation += 1;
                                this.deerflow_settings.errors.clear();
                                this.deerflow_rebind(cx);
                                cx.notify();
                            },
                        ))
                        .child(df_button(
                            "df-portable-cancel",
                            crate::i18n::label("common.cancel"),
                            busy,
                            false,
                            theme,
                            cx,
                            |this, _, cx| {
                                this.deerflow_settings.confirm_portable = false;
                                cx.notify();
                            },
                        )),
                );
            } else {
                migration = migration.child(df_button(
                    "df-portable-review",
                    crate::i18n::label("deerflow.settings.convert"),
                    busy,
                    false,
                    theme,
                    cx,
                    |this, _, cx| {
                        this.deerflow_settings.confirm_portable = true;
                        cx.notify();
                    },
                ));
            }
            body = body.child(migration);
        }
        if state.confirm_reload {
            body = body.child(
                df_group(theme)
                    .child(df_label(
                        crate::i18n::label("deerflow.settings.discard_title"),
                        crate::i18n::label("deerflow.settings.discard_hint"),
                        theme,
                    ))
                    .child(
                        div()
                            .flex()
                            .gap(px(8.0))
                            .child(df_button(
                                "df-discard-confirm",
                                crate::i18n::label("deerflow.settings.discard_reload"),
                                busy,
                                false,
                                theme,
                                cx,
                                |this, _, cx| this.deerflow_request("snapshot", json!({}), cx),
                            ))
                            .child(df_button(
                                "df-discard-cancel",
                                crate::i18n::label("common.keep_editing"),
                                busy,
                                false,
                                theme,
                                cx,
                                |this, _, cx| {
                                    this.deerflow_settings.confirm_reload = false;
                                    cx.notify();
                                },
                            )),
                    ),
            );
        }
        let inline_source_confirmation = state.section == Section::SkillCenter
            && state.skill_center_tab == presentation::SkillCenterTab::Review
            && state.proposal.as_ref().is_some_and(|proposal| {
                state.confirm_manage.as_ref().is_some_and(|(_, request)| {
                    publication_state::source_confirmation(proposal, request)
                })
            });
        if let Some((description, request)) = state
            .confirm_manage
            .as_ref()
            .filter(|_| !inline_source_confirmation)
        {
            let request = request.clone();
            body = body.child(
                df_group(theme)
                    .child(df_label(crate::i18n::label("deerflow.settings.confirm_title"), description.clone(), theme))
                    .child(
                        div()
                            .flex()
                            .gap(px(6.0))
                            .child(df_button(
                                "df-manage-confirm",
                                crate::i18n::label("common.confirm_action"),
                                busy || state.applying(),
                                false,
                                theme,
                                cx,
                                move |this, _, cx| {
                                    if request["operation"] == "session.delete" {
                                        this.deerflow_delete_session(
                                            request["session_id"].as_str().unwrap_or("").to_owned(),
                                            cx,
                                        );
                                    } else {
                                        this.deerflow_request("manage", request.clone(), cx);
                                    }
                                },
                            ))
                            .child(df_button(
                                "df-manage-cancel",
                                crate::i18n::label("common.cancel"),
                                busy,
                                false,
                                theme,
                                cx,
                                |this, _, cx| {
                                    this.deerflow_settings.confirm_manage = None;
                                    cx.notify();
                                },
                            )),
                    ),
            );
        }
        if let Some(error) = &state.error {
            body = body.child(
                div()
                    .mt(px(12.0))
                    .p(px(12.0))
                    .rounded(px(8.0))
                    .bg(theme.danger_soft)
                    .text_size(sp(12.5))
                    .line_height(sp(18.0))
                    .text_color(theme.danger)
                    .child(error.clone()),
            );
        }
        if let Some(notice) = &state.notice {
            body = body.child(
                div()
                    .mt(px(12.0))
                    .text_size(sp(12.5))
                    .line_height(sp(18.0))
                    .text_color(theme.text_secondary)
                    .child(notice.clone()),
            );
        }
        if !loaded {
            return body.into_any_element();
        }
        let doc = state.draft.as_ref().unwrap();
        let mut content = div();
        let empty_model_page = state.section == Section::Models
            && doc["model_providers"].is_array()
            && state.providers.selected.is_none()
            && !state.providers.has_standalone_models;
        if state.section == Section::Overview && !state.applied_values.is_empty() {
            let mut effective = df_group(theme).child(df_label(
                crate::i18n::label("deerflow.settings.active_values"),
                crate::i18n::label("deerflow.settings.active_hint"),
                theme,
            ));
            for row in &state.applied_values {
                effective = effective.child(df_label(row.label.clone(), row.value.clone(), theme));
            }
            content = content.child(effective);
        }
        match state.section {
            Section::Common => content = content.child(self.render_deerflow_common(theme, cx)),
            Section::SkillCenter => {
                content = content.child(self.render_deerflow_skill_center(theme, cx))
            }
            Section::MCP => content = content.child(self.render_deerflow_mcp_editor(theme, cx)),
            Section::Sources => {
                content = content.child(self.render_deerflow_skill_sources(theme, cx))
            }
            Section::Overview => {
                let mut group = df_group(theme)
                    .child(df_label(
                        crate::i18n::label("deerflow.settings.service"),
                        crate::i18n::label("deerflow.settings.service_hint"),
                        theme,
                    ))
                    .child(
                        div()
                            .flex()
                            .flex_wrap()
                            .gap(px(6.0))
                            .child(df_button(
                                "df-start",
                                crate::i18n::label("deerflow.settings.start"),
                                busy || state.applying()
                                    || state.status["running"].as_bool() == Some(true),
                                false,
                                theme,
                                cx,
                                |this, _, cx| this.deerflow_request("start", json!({}), cx),
                            ))
                            .child(df_button(
                                "df-stop",
                                crate::i18n::label("deerflow.settings.stop"),
                                busy || state.applying()
                                    || state.status["running"].as_bool() != Some(true)
                                    || state.status["active_operations"].as_u64().unwrap_or(0) > 0,
                                false,
                                theme,
                                cx,
                                |this, _, cx| this.deerflow_request("stop", json!({}), cx),
                            ))
                            .child(df_button(
                                "df-status",
                                crate::i18n::label("deerflow.settings.refresh_status"),
                                state.status_pending,
                                false,
                                theme,
                                cx,
                                |this, _, cx| this.deerflow_status(cx),
                            )),
                    );
                for (label, value) in [
                    (
                        crate::i18n::label("deerflow.settings.logs"),
                        state.status["diagnostics_log"]["path"]
                            .as_str()
                            .or_else(|| state.status["diagnostics_directory"].as_str())
                            .unwrap_or(crate::i18n::label("deerflow.settings.folder_unknown"))
                            .to_owned(),
                    ),
                    (
                        crate::i18n::label("deerflow.settings.default_model"),
                        evolution::default_model_label(doc),
                    ),
                    (
                        crate::i18n::label("deerflow.settings.model"),
                        doc["models"].as_array().map_or(0, Vec::len).to_string(),
                    ),
                    (
                        crate::i18n::label("deerflow.settings.roles"),
                        doc["subagents"]["custom_agents"]
                            .as_object()
                            .map_or(2, |roles| 2 + roles.len())
                            .to_string(),
                    ),
                    (
                        crate::i18n::label("deerflow.settings.active"),
                        state.status["active_runs"]
                            .as_u64()
                            .unwrap_or(0)
                            .to_string(),
                    ),
                    (
                        crate::i18n::label("deerflow.settings.waiting"),
                        state.status["queued_runs"]
                            .as_u64()
                            .unwrap_or(0)
                            .to_string(),
                    ),
                ] {
                    group = group.child(df_label(label, value, theme));
                }
                content = content.child(group);
                let mut paths = df_group(theme).child(df_label(
                    crate::i18n::label("deerflow.settings.portable"),
                    crate::i18n::label("deerflow.settings.portable_hint"),
                    theme,
                ));
                if let Some(map) = doc["paths"].as_object() {
                    for key in ["user_data", "config", "skills"] {
                        if let Some(value) = map.get(key).and_then(Value::as_str) {
                            paths = paths.child(df_label(key, value.to_owned(), theme));
                        }
                    }
                }
                content = content.child(paths);
            }
            Section::Models if state.providers.selected.is_some() => {
                content = content.child(self.render_provider_models(theme, cx));
            }
            Section::Models if empty_model_page => {
                content = content.child(df_group(theme).child(df_label(
                    crate::i18n::label("deerflow.settings.no_provider"),
                    crate::i18n::label("deerflow.settings.add_provider_hint"),
                    theme,
                )));
            }
            Section::Models => {
                let key = "models";
                let items = doc[key].as_array().map(Vec::as_slice).unwrap_or(&[]);
                let selected = state.selected_model;
                let mut picker = div().flex().flex_col().gap(px(6.0));
                for (index, item) in items.iter().enumerate() {
                    if provider_editor::linked(item) { continue; }
                    let name = item["name"].as_str().unwrap_or(crate::i18n::label("common.unnamed"));
                    let label = format!(
                        "{}{} · {} · {}",
                        item["display_name"]
                            .as_str()
                            .filter(|value| !value.is_empty())
                            .unwrap_or(name),
                        if doc["default_model"].as_str() == Some(name) {
                            crate::i18n::label("deerflow.settings.default_suffix")
                        } else {
                            ""
                        },
                        item["provider"].as_str().unwrap_or(""),
                        item["model"].as_str().unwrap_or("")
                    );
                    picker = picker.child(
                        df_button(
                            SharedString::from(format!("df-item-{index}")),
                            label,
                            busy,
                            index == selected,
                            theme,
                            cx,
                            move |this, _, cx| {
                                if !this.deerflow_commit_names(cx) {
                                    return;
                                }
                                this.deerflow_settings.selected_model = index;
                                this.deerflow_settings.model_metadata.invalidate();
                                this.deerflow_rebind(cx);
                                cx.notify();
                            },
                        )
                        .w_full()
                        .justify_start(),
                    );
                }
                let mut actions = div()
                    .flex()
                    .flex_wrap()
                    .gap(px(6.0))
                    .child(df_button(
                        "df-add-item",
                        crate::i18n::label("deerflow.settings.add_model"),
                        !state.can_edit_field("/models") || invalid,
                        false,
                        theme,
                        cx,
                        move |this, _, cx| this.deerflow_add_model(cx),
                    ))
                    .child(df_button(
                        "df-remove-item",
                        crate::i18n::label("deerflow.settings.remove_draft"),
                        !state.can_edit_field("/models") || invalid || items.len() <= 1 || items.get(selected).is_none_or(provider_editor::linked),
                        false,
                        theme,
                        cx,
                        move |this, _, cx| this.deerflow_remove_model(cx),
                    ));
                if items.get(selected).is_some_and(|model| !provider_editor::linked(model)) {
                    actions = actions
                        .child(df_button(
                            "df-model-default",
                            crate::i18n::label("deerflow.settings.change_default"),
                            !state.can_edit_field("/default_model") || invalid,
                            false,
                            theme,
                            cx,
                            move |this, _, cx| this.open_settings_page(SettingsPage::DeerFlow, cx),
                        ))
                        .child(df_button(
                            "df-model-test",
                            crate::i18n::label("deerflow.settings.test_connection"),
                            !state.can_edit_field("/models") || invalid,
                            false,
                            theme,
                            cx,
                            |this, _, cx| {
                                if !this.deerflow_settings.can_edit_field("/models") {
                                    return;
                                }
                                let index = this.deerflow_settings.selected_model;
                                if let Some(document) = &this.deerflow_settings.draft {
                                    match document_with_model_names(
                                        document,
                                        &this.deerflow_settings.pending_model_names,
                                    ) {
                                        Ok(document) => this.deerflow_request(
                                            "test-model",
                                            json!({"model":document["models"][index],"network":document["network"]}),
                                            cx,
                                        ),
                                        Err(error) => {
                                            this.deerflow_settings.error = Some(error);
                                            cx.notify();
                                        }
                                    }
                                }
                            },
                        ));
                    actions = actions.child(df_button(
                        "df-model-agent-test", crate::i18n::label("deerflow.settings.test_agent"), !state.can_edit_field("/models") || invalid, false, theme, cx,
                        |this, _, cx| {
                            let index = this.deerflow_settings.selected_model;
                            if let Some(document) = &this.deerflow_settings.draft {
                                match document_with_model_names(document, &this.deerflow_settings.pending_model_names) {
                                    Ok(document) => this.deerflow_request("test-model", json!({"model":document["models"][index],"profile":"agent","network":document["network"]}), cx),
                                    Err(error) => { this.deerflow_settings.error = Some(error); cx.notify(); }
                                }
                            }
                        },
                    ));
                }
                content = content.child(
                    df_group(theme).child(picker).child(actions).child(
                        div()
                            .text_size(sp(12.5))
                            .text_color(theme.text_tertiary)
                            .child(crate::i18n::label("deerflow.settings.credentials_hint")),
                    ),
                );
                if items.get(selected).is_some_and(|model| !provider_editor::linked(model)) {
                    content = content.child(self.render_provider_transfer(theme, cx));
                    content = content.child(self.render_model_metadata(theme, cx));
                }
            }
            Section::Agents => {
                content = content.child(self.render_external_agents(theme, cx))
                    .child(self.render_deerflow_roles(theme, cx));
            }
            Section::Memory => {
                content = content.child(df_group(theme).child(df_label(
                    crate::i18n::label("deerflow.settings.local_memory"),
                    crate::i18n::label("deerflow.settings.local_hint"),
                    theme,
                )));
                content = content.child(self.render_deerflow_data(theme, cx));
            }
            Section::Tools => {
                content = content
                    .child(self.render_deerflow_tools(theme, cx))
                    .child(df_button(
                        "df-tools-mcp",
                        crate::i18n::label("deerflow.settings.manage_mcp"),
                        busy,
                        false,
                        theme,
                        cx,
                        |this, _, cx| this.deerflow_select_section(Section::MCP, cx),
                    ));
            }
            _ => {}
        }
        if !empty_model_page {
            content = presentation::compose_settings_content(state.section, content, || {
                self.render_deerflow_form_fields(theme, cx)
            });
        }
        if state.section == Section::Models && doc["model_providers"].is_array() {
            content = div().flex().items_start().gap(px(12.0))
                .child(self.render_provider_rail(theme, cx))
                .child(div().flex_1().min_w_0().child(content));
        }
        body = body.child(self.render_deerflow_panel(content, theme, cx));
        body.into_any_element()
    }

    fn render_deerflow_field(
        &self,
        field: &Field,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let current = state
            .draft
            .as_ref()
            .and_then(|doc| doc.pointer(&field.path))
            .unwrap_or(&Value::Null);
        let caption = if field.path.ends_with("/api_key") && (field.path.starts_with("/models/") || field.path.starts_with("/model_providers/")) {
            let model = field
                .path
                .rsplit_once('/')
                .and_then(|(root, _)| state.draft.as_ref().and_then(|doc| doc.pointer(root)));
            let credential_state = if model.is_some_and(|model| model["clear_api_key"] == true) {
                crate::i18n::label("deerflow.settings.pending_clear")
            } else if current.as_str().is_some_and(|key| !key.is_empty()) {
                crate::i18n::label("deerflow.settings.filled")
            } else if model.is_some_and(|model| model["api_key_configured"] == true) {
                crate::i18n::label("common.configured")
            } else {
                crate::i18n::label("common.unconfigured")
            };
            format!("{} · {credential_state}", field.label)
        } else {
            field.label.clone()
        };
        let label = df_label(caption, field.hint.clone(), theme);
        let path = field.path.clone();
        let mut row = div().w_full().flex().gap(px(24.0));
        match field.kind {
            Kind::Bool if path.starts_with("/models/") && path.ends_with("/clear_api_key") => {
                let clearing = current.as_bool().unwrap_or(false);
                row = row.items_center().child(label).child(df_button(
                    SharedString::from(format!("df-clear-key-{path}")),
                    if clearing {
                        crate::i18n::label("deerflow.settings.cancel_clear")
                    } else {
                        crate::i18n::label("deerflow.settings.clear_key")
                    },
                    !state.can_edit_field(&path),
                    clearing,
                    theme,
                    cx,
                    move |this, _, cx| this.deerflow_change(&path, json!(!clearing), cx),
                ));
                if clearing {
                    row = row.child(
                        div()
                            .text_size(sp(12.0))
                            .text_color(theme.text_secondary)
                            .child(crate::i18n::label("deerflow.settings.clear_on_save")),
                    );
                }
            }
            Kind::Bool | Kind::TrueOnly => {
                let checked = current.as_bool().unwrap_or(false);
                row = row.items_center().child(label).child(toggle_switch(
                    SharedString::from(format!("df-toggle-{path}")),
                    checked,
                    !state.can_edit_field(&path)
                        || (matches!(field.kind, Kind::TrueOnly) && checked)
                        || (!checked
                            && path.starts_with("/models/")
                            && path.ends_with("/supports_image_generation")
                            && !path
                                .rsplit_once('/')
                                .and_then(|(root, _)| state.draft.as_ref()?.pointer(root))
                                .is_some_and(image_generation_capability::protocol_eligible)),
                    theme,
                    cx,
                    move |this, _, cx| this.deerflow_change(&path, json!(!checked), cx),
                ));
            }
            Kind::Choice(choices) | Kind::OptionalChoice(choices) => {
                let mut options = div().flex().flex_wrap().gap(px(4.0));
                for (value, caption) in choices {
                    let optional = matches!(field.kind, Kind::OptionalChoice(_));
                    let selected = current.as_str() == Some(*value)
                        || (optional && value.is_empty() && current.is_null());
                    let path = path.clone();
                    let value = *value;
                    options = options.child(df_button(
                        SharedString::from(format!("df-choice-{path}-{value}")),
                        crate::i18n::label(caption),
                        !state.can_edit_field(&path),
                        selected,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.deerflow_change(
                                &path,
                                if optional && value.is_empty() {
                                    Value::Null
                                } else {
                                    json!(value)
                                },
                                cx,
                            )
                        },
                    ));
                }
                row = row.flex_col().gap(px(8.0)).child(label).child(options);
            }
            Kind::ConfiguredModelReference => {
                row = row
                    .flex_col()
                    .gap(px(8.0))
                    .child(label)
                    .child(default_model::DefaultModelPicker(cx.entity()));
            }
            Kind::OptionalBool | Kind::ModelReference | Kind::InheritableConfiguredModelReference => {
                let options: Vec<(Value, String)> = if matches!(field.kind, Kind::OptionalBool) {
                    vec![
                        (Value::Null, crate::i18n::label("common.inherit").into()),
                        (json!(true), crate::i18n::label("common.enabled_option").into()),
                        (json!(false), crate::i18n::label("common.disabled_option").into()),
                    ]
                } else {
                    let first = match field.kind {
                        Kind::InheritableConfiguredModelReference => (Value::Null, crate::i18n::label("deerflow.settings.inherit_default")),
                        _ => (Value::Null, crate::i18n::label("deerflow.settings.inherit_parent")),
                    };
                    evolution::model_options(state.draft.as_ref().unwrap_or(&Value::Null), first)
                };
                let mut choices = div().flex().flex_wrap().gap(px(4.0));
                for (index, (value, caption)) in options.into_iter().enumerate() {
                    let selected = &value == current
                        || (matches!(field.kind, Kind::InheritableConfiguredModelReference)
                            && value.is_null()
                            && current.as_str() == Some(""))
                        || (matches!(field.kind, Kind::ModelReference)
                            && value.is_null()
                            && matches!(current.as_str(), Some("" | "inherit")));
                    let path = path.clone();
                    choices = choices.child(df_button(
                        SharedString::from(format!("df-option-{path}-{index}")),
                        caption,
                        !state.can_edit_field(&path),
                        selected,
                        theme,
                        cx,
                        move |this, _, cx| this.deerflow_change(&path, value.clone(), cx),
                    ));
                }
                row = row.flex_col().gap(px(8.0)).child(label).child(choices);
            }
            kind => {
                if let Some(slot) = field.slot {
                    if kind.multiline() {
                        row = row.flex_col().gap(px(8.0)).child(label).child(
                            div()
                                .id(SharedString::from(format!("df-multiline-{path}")))
                                .h(px(if matches!(kind, Kind::Json) {
                                    160.0
                                } else {
                                    200.0
                                }))
                                .w_full()
                                .flex_none()
                                .overflow_hidden()
                                .overflow_y_scroll()
                                .p(px(10.0))
                                .rounded(px(6.0))
                                .border_1()
                                .border_color(theme.border_strong)
                                .bg(theme.inset)
                                .text_size(sp(12.5))
                                .line_height(sp(18.0))
                                .child(state.inputs[slot].clone()),
                        );
                    } else {
                        row = row.items_start().child(label).child(
                            TextField::new(
                                SharedString::from(format!("df-field-{path}")),
                                state.inputs[slot].clone(),
                            )
                            .w(px(300.0))
                            .flex_none(),
                        );
                    }
                }
            }
        }
        let mut wrapper = div()
            .id(SharedString::from(format!("df-anchor-{}", field.path)))
            .anchor_scroll(state.field_anchors.get(&field.path).cloned())
            .when(state.search_target.as_deref() == Some(&field.path), |el| {
                el.p(px(8.0))
                    .rounded(px(7.0))
                    .border_1()
                    .border_color(theme.accent)
            })
            .child(row);
        if let Some(status) = presentation::field_status(state, field) {
            wrapper = wrapper.child(
                div()
                    .mt(px(4.0))
                    .text_size(sp(12.0))
                    .text_color(theme.text_tertiary)
                    .child(status),
            );
        }
        if let Some(error) = state.errors.get(&field.path) {
            wrapper = wrapper.child(
                div()
                    .mt(px(4.0))
                    .text_size(sp(12.5))
                    .text_color(theme.danger)
                    .child(error.clone()),
            );
        }
        wrapper.into_any_element()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn deerflow_missing_context_requires_a_native_cursor_and_keeps_local_identity() {
        assert!(missing_session_context(None).is_none());
        let mut session = AgentSession::new(Uuid::new_v4(), ProviderKind::DeerFlow);
        session.title = "Task with no skill reads".into();
        assert!(missing_session_context(Some(&session)).is_none());
        session.provider_cursor = Some(ProviderResumeCursor::DeerFlow {
            session_id: "native-go-session".into(),
        });
        let (local, native, title) = missing_session_context(Some(&session)).unwrap();
        assert_eq!(local, session.id);
        assert_eq!(native, "native-go-session");
        assert_eq!(title, session.title);
        assert_ne!(native, local.to_string());
        let mut other_view = session.clone();
        other_view.id = Uuid::new_v4();
        assert_ne!(
            missing_session_context(Some(&session)),
            missing_session_context(Some(&other_view))
        );
        session.provider = ProviderKind::Codex;
        assert!(missing_session_context(Some(&session)).is_none());
        session.provider = ProviderKind::DeerFlow;
        session.provider_cursor = Some(ProviderResumeCursor::from_session_id(
            ProviderKind::Codex,
            "foreign".into(),
        ));
        assert!(missing_session_context(Some(&session)).is_none());
        for invalid in [String::new(), "x".repeat(257), "native\0invalid".into()] {
            session.provider_cursor = Some(ProviderResumeCursor::DeerFlow {
                session_id: invalid,
            });
            assert!(missing_session_context(Some(&session)).is_none());
        }
    }
    #[test]
    fn deerflow_migration_confirmation_is_bound_to_the_reviewed_revision() {
        let mut doc = json!({"config_revision":"original", "config_migration":{"required":true,"source_revision":"original"},"config_migration_ack":""});
        assert!(!migration_acknowledged(&doc));
        set_value(&mut doc, "/config_migration_ack", json!("original"));
        assert!(migration_acknowledged(&doc));
        doc["config_revision"] = json!("changed");
        assert!(!migration_acknowledged(&doc));
        doc["config_migration"]["source_revision"] = json!("changed");
        assert!(!migration_acknowledged(&doc));
        doc["config_migration"]["required"] = json!(false);
        assert!(migration_acknowledged(&doc));
    }
    #[test]
    fn parsing_keeps_null_inheritance_and_rejects_non_finite_numbers() {
        assert_eq!(parse_field("", Kind::OptionalInteger).unwrap(), Value::Null);
        assert_eq!(parse_field("0", Kind::OptionalInteger).unwrap(), json!(0));
        assert_eq!(parse_field(" ", Kind::OptionalNumber).unwrap(), Value::Null);
        assert_eq!(
            parse_field("0.5", Kind::OptionalNumber).unwrap(),
            json!(0.5)
        );
        assert!(parse_field("1.5", Kind::OptionalInteger).is_err());
        assert!(parse_field("NaN", Kind::Number).is_err());
        assert!(parse_field("1.5", Kind::Integer).is_err());
        assert_eq!(parse_field("[]", Kind::Json).unwrap(), json!([]));
    }
    #[test]
    fn model_rename_updates_references_without_changing_remote_model_ids() {
        let mut doc = json!({"default_model":"old","runtime":{"model_name":"old"},"memory":{"model_name":null},"models":[{"name":"old","model":"old"}]});
        rename_model_references(&mut doc, "old", "new");
        assert_eq!(doc["default_model"], "new");
        assert_eq!(doc["runtime"]["model_name"], "new");
        assert_eq!(doc["models"][0]["model"], "old");
        assert!(doc["memory"]["model_name"].is_null());
        assert!(doc.get("skill_evolution").is_none());
    }
}

const LOCAL_SANDBOX: &str = "local";

fn deletable_phase(phase: &Value) -> bool {
    phase.is_null() || phase.as_str() == Some("idle")
}

/// Runs entirely on a worker. Close only this desktop's matching drivers,
/// wait for the ACP coordinator to release ownership, and verify both
/// persistent stores before reporting success to the UI.
fn delete_deerflow_history(
    native_id: &str,
    local_ids: &[Uuid],
    owns_connection: bool,
    mut request: impl FnMut(Uuid, waku_client::Command) -> anyhow::Result<waku_client::ResponsePayload>,
    mut close: impl FnMut(),
    mut wait: impl FnMut(),
) -> anyhow::Result<()> {
    use waku_client::{Command, ResponsePayload};
    let manage = |request: &mut dyn FnMut(Uuid, Command) -> anyhow::Result<ResponsePayload>,
                  input| {
        match request(
            Uuid::nil(),
            Command::DeerFlow {
                operation: "manage".into(),
                input,
            },
        )? {
            ResponsePayload::DeerFlow { data } => Ok(data),
            _ => anyhow::bail!(crate::i18n::label("deerflow.history.invalid_response")),
        }
    };
    let phase = |data: &Value| -> anyhow::Result<Value> {
        let sessions = data["sessions"]
            .as_array()
            .ok_or_else(|| anyhow::anyhow!(crate::i18n::label("deerflow.history.incomplete_list")))?;
        Ok(sessions
            .iter()
            .find(|session| session["session_id"] == native_id)
            .map(|session| session["phase"].clone())
            .unwrap_or(Value::Null))
    };
    let current = phase(&manage(&mut request, json!({"operation":"session.list"}))?)?;
    if !deletable_phase(&current) {
        anyhow::bail!(crate::i18n::label("deerflow.history.busy_stop"));
    }
    if !current.is_null() {
        if !owns_connection {
            anyhow::bail!(crate::i18n::label("deerflow.history.other_client"));
        }
        close();
        let mut released = false;
        for _ in 0..40 {
            let current = phase(&manage(&mut request, json!({"operation":"session.list"}))?)?;
            if current.is_null() {
                released = true;
                break;
            }
            if !matches!(current.as_str(), Some("idle" | "disconnecting")) {
                anyhow::bail!(crate::i18n::label("deerflow.history.state_changed"));
            }
            wait();
        }
        if !released {
            anyhow::bail!(crate::i18n::label("deerflow.history.not_released"));
        }
    }
    let deleted = manage(
        &mut request,
        json!({"operation":"session.delete","session_id":native_id}),
    )?;
    if !deleted["deleted"]
        .as_array()
        .is_some_and(|ids| ids.iter().any(|id| id == native_id))
    {
        anyhow::bail!(crate::i18n::label("deerflow.history.delete_unconfirmed"));
    }
    for id in local_ids {
        match request(*id, Command::RemoveSession) {
            Ok(ResponsePayload::Ack) => {}
            Ok(_) => anyhow::bail!(crate::i18n::label("deerflow.history.cleanup_unconfirmed")),
            Err(error) => anyhow::bail!(tr!("deerflow.history.cleanup_failed", error = error)),
        }
    }
    Ok(())
}

#[cfg(test)]
mod deletion_tests {
    use super::*;
    use std::cell::RefCell;
    use waku_client::{Command, ResponsePayload};

    fn reply(data: Value) -> anyhow::Result<ResponsePayload> {
        Ok(ResponsePayload::DeerFlow { data })
    }

    #[test]
    fn idle_connection_is_released_before_both_stores_are_deleted() {
        let local = Uuid::new_v4();
        let events = RefCell::new(Vec::new());
        let mut phases = [json!("idle"), json!("disconnecting"), Value::Null].into_iter();
        delete_deerflow_history("native", &[local], true, |id, command| {
            match command {
                Command::DeerFlow { input, .. } if input["operation"] == "session.list" => {
                    events.borrow_mut().push("list");
                    reply(json!({"sessions":[{"session_id":"native","phase":phases.next().unwrap()}]}))
                }
                Command::DeerFlow { input, .. } => {
                    assert_eq!(input, json!({"operation":"session.delete","session_id":"native"}));
                    events.borrow_mut().push("delete-history");
                    reply(json!({"deleted":["native"]}))
                }
                Command::RemoveSession => {
                    assert_eq!(id, local);
                    events.borrow_mut().push("delete-desktop");
                    Ok(ResponsePayload::Ack)
                }
                _ => panic!("unexpected command"),
            }
        }, || events.borrow_mut().push("close"), || events.borrow_mut().push("wait")).unwrap();
        assert_eq!(
            *events.borrow(),
            [
                "list",
                "close",
                "list",
                "wait",
                "list",
                "delete-history",
                "delete-desktop"
            ]
        );
    }

    #[test]
    fn busy_or_foreign_connections_never_close_or_delete() {
        for (phase, owned) in [
            ("running", true),
            ("loading", true),
            ("mutating", true),
            ("disconnecting", true),
            ("idle", false),
        ] {
            let result = delete_deerflow_history(
                "native",
                &[],
                owned,
                |_, command| {
                    assert!(
                        matches!(command, Command::DeerFlow { ref input, .. } if input["operation"] == "session.list")
                    );
                    reply(json!({"sessions":[{"session_id":"native","phase":phase}]}))
                },
                || panic!("must not close"),
                || panic!("must not wait"),
            );
            assert!(result.is_err(), "{phase}");
        }
    }

    #[test]
    fn unconfirmed_purge_does_not_remove_desktop_record() {
        for deleted in [json!([]), json!(["another-session"]), Value::Null] {
            let result = delete_deerflow_history(
                "native",
                &[Uuid::new_v4()],
                false,
                |_, command| match command {
                    Command::DeerFlow { input, .. } if input["operation"] == "session.list" => {
                        reply(json!({"sessions":[]}))
                    }
                    Command::DeerFlow { .. } => reply(json!({"deleted":deleted})),
                    _ => panic!("must retain desktop row"),
                },
                || panic!("must not close"),
                || panic!("must not wait"),
            );
            assert!(result.is_err());
        }
    }

    #[test]
    fn connection_release_timeout_retains_history() {
        let waits = RefCell::new(0);
        let mut closes = 0;
        let result = delete_deerflow_history(
            "native",
            &[],
            true,
            |_, command| {
                assert!(
                    matches!(command, Command::DeerFlow { ref input, .. } if input["operation"] == "session.list")
                );
                reply(json!({"sessions":[{"session_id":"native","phase":"idle"}]}))
            },
            || closes += 1,
            || *waits.borrow_mut() += 1,
        );
        assert!(result.unwrap_err().to_string().contains("connection is still active"));
        assert_eq!(closes, 1);
        assert_eq!(*waits.borrow(), 40);
    }

    #[test]
    fn desktop_cleanup_failure_is_reported_for_retry() {
        let result = delete_deerflow_history(
            "native",
            &[Uuid::new_v4()],
            false,
            |_, command| match command {
                Command::DeerFlow { input, .. } if input["operation"] == "session.list" => {
                    reply(json!({"sessions":[]}))
                }
                Command::DeerFlow { .. } => {
                    reply(json!({"deleted":["native"],"already_deleted":true}))
                }
                Command::RemoveSession => anyhow::bail!("disk full"),
                _ => panic!("unexpected command"),
            },
            || panic!("must not close"),
            || panic!("must not wait"),
        );
        let error = result.unwrap_err().to_string();
        assert!(error.contains("Could not update the desktop list"));
        assert!(error.contains("disk full"));
    }
}

fn normalize_portable_document(document: &mut Value) -> bool {
    let previous = document.clone();
    document["sandbox"]["provider"] = json!(LOCAL_SANDBOX);

    previous != *document
}

impl Waku {
    pub(super) fn deerflow_local_sessions_for_deletion(
        &self,
        session_id: &str,
    ) -> Result<Vec<Uuid>, &'static str> {
        let sessions: Vec<_> = self.state.sessions.iter().filter(|session| {
            matches!(&session.provider_cursor, Some(ProviderResumeCursor::DeerFlow { session_id: native }) if native == session_id)
        }).collect();
        if sessions.iter().any(|session| {
            session.is_busy()
                || !session.queued_messages.is_empty()
                || self.submission_preparations.contains(&session.id)
                || self.idle_runtime_starts.contains(&session.id)
                || self.response_fork_preparations.contains_key(&session.id)
        }) {
            return Err(crate::i18n::label("deerflow.history.busy_queue"));
        }
        Ok(sessions.iter().map(|session| session.id).collect())
    }

    fn deerflow_delete_session(&mut self, session_id: String, cx: &mut Context<Self>) {
        if self.deerflow_settings.busy() || self.deerflow_settings.applying() {
            return;
        }
        let local_ids = match self.deerflow_local_sessions_for_deletion(&session_id) {
            Ok(ids) => ids,
            Err(message) => {
                self.deerflow_settings.error = Some(message.into());
                cx.notify();
                return;
            }
        };
        let drivers: Vec<_> = local_ids
            .iter()
            .filter_map(|id| self.runtimes.get(id).map(|runtime| runtime.driver.clone()))
            .collect();
        self.deerflow_settings.pending = Some("delete-session".into());
        self.deerflow_settings.confirm_manage = None;
        self.deerflow_settings.error = None;
        self.deerflow_settings.notice = Some(crate::i18n::label("deerflow.history.deleting").into());
        self.deerflow_freeze_inputs(cx);
        let daemon = self.daemon.client();
        cx.spawn(async move |this, cx| {
            let ids = local_ids.clone();
            let result = cx
                .background_executor()
                .spawn(async move {
                    delete_deerflow_history(
                        &session_id,
                        &ids,
                        !drivers.is_empty(),
                        |id, command| daemon.request(id, Uuid::nil(), command),
                        || {
                            for driver in &drivers {
                                driver.close();
                            }
                        },
                        || std::thread::sleep(Duration::from_millis(200)),
                    )
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                this.deerflow_settings.pending = None;
                match result {
                    Ok(()) => {
                        // The daemon acknowledged persistent removal before we
                        // remove the rows, so a failed RPC never looks successful.
                        for id in local_ids {
                            this.forget_session(id, cx);
                        }
                        this.deerflow_settings.selected_session = None;
                        this.deerflow_settings.memory_data = Value::Null;
                        this.deerflow_request("manage", json!({"operation":"session.list"}), cx);
                        this.deerflow_settings.notice =
                            Some(crate::i18n::label("deerflow.history.deleted").into());
                    }
                    Err(error) => {
                        this.deerflow_settings.notice = None;
                        this.deerflow_service_error(&format!("{error:#}"), cx);
                    }
                }
                this.deerflow_freeze_inputs(cx);
                cx.notify();
            });
        })
        .detach();
        cx.notify();
    }

    fn deerflow_managed(&mut self, request: &Value, data: Value, cx: &mut Context<Self>) {
        let operation = request["operation"].as_str().unwrap_or("");
        self.deerflow_settings.confirm_manage = None;
        match operation {
            "session.diagnostics" => {
                if data["session_id"] == request["session_id"] {
                    self.deerflow_settings.diagnostic_data = data;
                } else {
                    self.deerflow_settings.error = Some(crate::i18n::label("deerflow.history.diagnostic_changed").into());
                }
            }
            "session.list" => {
                self.deerflow_settings.sessions =
                    data["sessions"].as_array().cloned().unwrap_or_default();
                if !self.deerflow_settings.sessions.iter().any(|session| {
                    session["session_id"] == self.deerflow_settings.diagnostic_data["session_id"]
                }) {
                    self.deerflow_settings.diagnostic_data = Value::Null;
                }
                self.deerflow_settings.session_page = 0;
            }
            "memory.get" | "memory.delete" | "memory.promote" => {
                self.deerflow_settings.memory_data = data;
                self.deerflow_settings.memory_page = 0;
                if operation == "memory.delete" {
                    self.deerflow_settings.notice = Some(crate::i18n::label("deerflow.history.fact_deleted").into());
                } else if operation == "memory.promote" {
                    self.deerflow_settings.notice =
                        Some(crate::i18n::label("deerflow.history.promoted").into());
                }
            }
            "proposal.list" | "proposal.history" => {
                match self
                    .deerflow_settings
                    .skill_browser
                    .accept_review_page(request, &data)
                {
                    Ok(rows) => {
                        self.deerflow_settings.proposal = None;
                        if operation == "proposal.list" {
                            self.deerflow_settings.proposals = rows;
                        } else {
                            self.deerflow_settings.revisions = rows;
                        }
                    }
                    Err(error) => {
                        self.deerflow_settings.skill_browser.review_stale = true;
                        if operation == "proposal.list" {
                            self.deerflow_settings.skill_browser.proposal_list_stale = true;
                        } else {
                            self.deerflow_settings.skill_browser.history_list_stale = true;
                        }
                        self.deerflow_service_error(&error.to_string(), cx);
                    }
                }
            }
            "proposal.get" => {
                let behavior = match skills::validate_proposal(request, &data) {
                    Ok(behavior) => behavior,
                    Err(error) => {
                        self.deerflow_settings.skill_browser.review_stale = true;
                        self.deerflow_service_error(&error.to_string(), cx);
                        return;
                    }
                };
                let diff = data["diff"].as_str().unwrap_or(crate::i18n::label("deerflow.settings.no_diff")).to_owned();
                self.deerflow_settings
                    .proposal_diff
                    .update(cx, |input, cx| input.set_content(diff, cx));
                self.deerflow_settings
                    .skill_browser
                    .behavior_inspector
                    .bind(&data);
                self.deerflow_settings.proposal = Some(data);
                self.deerflow_settings.skill_browser.behavior = behavior;
                self.deerflow_settings.skill_browser.review_stale = false;
            }
            "proposal.source_review" | "proposal.review_retry" => {
                self.deerflow_settings
                    .skill_browser
                    .complete_mutation(request);
                self.deerflow_settings.skill_browser.source_review_feedback = None;
                let proposal = &data["proposal"];
                self.deerflow_settings.proposal = Some(proposal.clone());
                self.deerflow_settings
                    .proposal_diff
                    .update(cx, |input, cx| {
                        input.set_content(proposal["diff"].as_str().unwrap_or("").to_owned(), cx);
                    });
                self.deerflow_request(
                    "manage",
                    json!({"operation":"proposal.get","proposal_id":proposal["id"]}),
                    cx,
                );
                self.deerflow_settings.notice = Some(if operation == "proposal.review_retry" {
                    crate::i18n::label("deerflow.settings.skill_retry_created")
                } else { crate::i18n::label("deerflow.settings.skill_resubmitted") }.into());
            }
            "proposal.approve"
            | "proposal.publish_retry"
            | "proposal.reject"
            | "proposal.rollback" => {
                self.deerflow_settings
                    .skill_browser
                    .complete_mutation(request);
                if matches!(operation, "proposal.approve" | "proposal.publish_retry")
                    && data["proposal"]["status"] != "published"
                {
                    self.deerflow_settings.proposal = Some(data["proposal"].clone());
                    self.deerflow_settings.notice =
                        Some(publication_state::notice(&data["proposal"]).into());
                    return;
                }
                self.deerflow_settings.proposal = None;
                let refresh = self
                    .deerflow_settings
                    .skill_browser
                    .review_refresh_requests(request, self.deerflow_settings.show_more);
                self.deerflow_settings.skill_center_loads.extend(refresh);
                self.deerflow_settings.notice = Some(
                    match operation {
                        "proposal.approve" | "proposal.publish_retry" => {
                            publication_state::notice(&data["proposal"])
                        }
                        "proposal.reject" => crate::i18n::label("deerflow.settings.skill_rejected"),
                        _ => crate::i18n::label("deerflow.settings.skill_rolled_back"),
                    }
                    .into(),
                );
            }
            _ => self.deerflow_settings.notice = Some(crate::i18n::label("common.completed_action").into()),
        }
    }

    fn deerflow_load_memory(&mut self, cx: &mut Context<Self>) {
        if self.deerflow_settings.busy() {
            return;
        }
        self.deerflow_settings.memory_data = Value::Null;
        self.deerflow_settings.memory_page = 0;
        self.deerflow_settings.confirm_manage = None;
        if let Some(request) = memory_management::get_request(
            &self.deerflow_settings.memory_scope,
            self.deerflow_settings.selected_session.as_deref(),
        ) {
            self.deerflow_request("manage", request, cx);
        } else {
            self.deerflow_settings.notice =
                Some(crate::i18n::label("deerflow.history.select_history").into());
            cx.notify();
        }
    }

    fn deerflow_select_memory(&mut self, session: String, cx: &mut Context<Self>) {
        if self.deerflow_settings.busy() {
            return;
        }
        self.deerflow_settings.selected_session = Some(session);
        if self.deerflow_settings.memory_scope == "global" {
            self.deerflow_settings.memory_scope = "workspace".into();
        }
        self.deerflow_load_memory(cx);
    }

    fn deerflow_select_memory_scope(&mut self, scope: &str, cx: &mut Context<Self>) {
        if self.deerflow_settings.busy() {
            return;
        }
        self.deerflow_settings.memory_scope = scope.into();
        self.deerflow_load_memory(cx);
    }

    fn render_deerflow_data(&self, theme: Theme, cx: &mut Context<Self>) -> AnyElement {
        let state = &self.deerflow_settings;
        let unavailable =
            state.busy() || state.applying() || state.status["running"].as_bool() != Some(true);
        let mut group = df_group(theme)
            .child(df_label(
                crate::i18n::label("deerflow.history.history_title"),
                crate::i18n::label("deerflow.history.history_hint"),
                theme,
            ))
            .child(div().flex().flex_wrap().gap(px(6.0)).child(df_button(
                "df-sessions-load",
                crate::i18n::label("deerflow.history.load_chats"),
                unavailable,
                false,
                theme,
                cx,
                |this, _, cx| {
                    this.deerflow_request("manage", json!({"operation":"session.list"}), cx)
                },
            )));
        let mut scope_controls = div().flex().flex_wrap().gap(px(6.0));
        for (scope, label) in [
            ("global", crate::i18n::label("deerflow.history.global")),
            ("workspace", crate::i18n::label("deerflow.memory.project")),
            ("session", crate::i18n::label("deerflow.history.chat_scope")),
        ] {
            scope_controls = scope_controls.child(df_button(
                SharedString::from(format!("df-memory-scope-{scope}")),
                label,
                unavailable,
                state.memory_scope == scope,
                theme,
                cx,
                move |this, _, cx| this.deerflow_select_memory_scope(scope, cx),
            ));
        }
        scope_controls = scope_controls.child(df_button(
            "df-memory-refresh",
            crate::i18n::label("deerflow.history.refresh"),
            unavailable,
            false,
            theme,
            cx,
            |this, _, cx| this.deerflow_load_memory(cx),
        ));
        group = group.child(scope_controls);
        if state.diagnostic_data.is_object() {
            group = group.child(diagnostics::render(&state.diagnostic_data, theme));
        }
        let page_size = 12;
        let count = state.sessions.len();
        let offset = state.session_page * page_size;
        if count > 0 {
            group = group.child(df_label(
                crate::i18n::label("deerflow.history.history"),
                tr!("deerflow.history.page_count", count = count, page = state.session_page + 1),
                theme,
            ));
            for session in state.sessions.iter().skip(offset).take(page_size) {
                let id = session["session_id"].as_str().unwrap_or("").to_owned();
                let title = session["title"].as_str().unwrap_or(crate::i18n::label("deerflow.history.untitled"));
                let cwd = session["cwd"].as_str().unwrap_or("");
                let status = if session["cleanup_eligible"].as_bool() == Some(true) {
                    crate::i18n::label("deerflow.history.expired")
                } else if session["phase"] == "idle" {
                    crate::i18n::label("deerflow.history.idle")
                } else if !session["phase"].is_null() {
                    crate::i18n::label("deerflow.history.busy")
                } else {
                    crate::i18n::label("deerflow.history.keep")
                };
                let memory_id = id.clone();
                let diagnostic_id = id.clone();
                let delete_id = id.clone();
                group = group.child(div().flex().flex_col().gap(px(8.0))
                    .child(df_label(title.to_owned(), format!("{cwd}\n{status}"), theme))
                    .child(div().flex().flex_wrap().gap(px(6.0))
                        .child(df_button(SharedString::from(format!("df-memory-{id}")), crate::i18n::label("deerflow.history.view"), unavailable,
                            state.selected_session.as_deref() == Some(id.as_str()), theme, cx,
                            move |this, _, cx| this.deerflow_select_memory(memory_id.clone(), cx)))
                        .child(df_button(SharedString::from(format!("df-diagnostics-{id}")), crate::i18n::label("deerflow.history.view_diagnostics"), unavailable, false, theme, cx,
                            move |this, _, cx| this.deerflow_request("manage", json!({"operation":"session.diagnostics","session_id":diagnostic_id}), cx)))
                        .child(df_button(SharedString::from(format!("df-session-delete-{id}")), crate::i18n::label("deerflow.history.delete_chat"), unavailable || !deletable_phase(&session["phase"]), false, theme, cx,
                            move |this, _, cx| {
                                this.deerflow_settings.confirm_manage = Some((
                                    tr!("deerflow.history.confirm_delete_chat", delete_id = delete_id),
                                    json!({"operation":"session.delete","session_id":delete_id}),
                                ));
                                this.settings_scroll.set_offset(gpui::point(px(0.0), px(0.0)));
                                cx.notify();
                            }))));
            }
            group = group.child(
                div()
                    .flex()
                    .gap(px(6.0))
                    .child(df_button(
                        "df-session-prev",
                        crate::i18n::label("common.previous_page"),
                        state.session_page == 0 || state.busy(),
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            this.deerflow_settings.session_page =
                                this.deerflow_settings.session_page.saturating_sub(1);
                            cx.notify();
                        },
                    ))
                    .child(df_button(
                        "df-session-next",
                        crate::i18n::label("common.next_page"),
                        offset + page_size >= count || state.busy(),
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            this.deerflow_settings.session_page += 1;
                            cx.notify();
                        },
                    )),
            );
        }
        if !state.memory_data.is_null() {
            group = group.child(df_label(
                crate::i18n::label("deerflow.history.selected_scope"),
                format!(
                    "{} · {}",
                    state.memory_data["workspace"].as_str().unwrap_or(""),
                    memory_management::scope_label(
                        state.memory_data["scope"].as_str().unwrap_or("")
                    )
                ),
                theme,
            ));
            if let Some(facts) = state.memory_data["memory"]["facts"].as_array() {
                let offset = state.memory_page * page_size;
                if facts.is_empty() {
                    group = group.child(df_label(crate::i18n::label("deerflow.history.empty"), crate::i18n::label("deerflow.history.empty_hint"), theme));
                }
                for fact in facts.iter().skip(offset).take(page_size) {
                    let id = fact["id"].as_str().unwrap_or("").to_owned();
                    let scope = fact["scope"].as_str().unwrap_or("");
                    let revision = fact["revision"].as_i64().unwrap_or(0);
                    let disabled =
                        unavailable || state.status["active_operations"].as_u64().unwrap_or(0) > 0;
                    let mut actions = div().flex().flex_wrap().gap(px(6.0));
                    if let Some(request) = memory_management::mutation_request(
                        "memory.delete",
                        scope,
                        state.selected_session.as_deref(),
                        &id,
                        revision,
                    ) {
                        let confirmation = if scope == "global" {
                            tr!("deerflow.history.confirm_global_delete", id = id)
                        } else {
                            tr!("deerflow.history.confirm_scope_delete", id = id)
                        };
                        actions = actions.child(df_button(
                            SharedString::from(format!("df-fact-delete-{id}")),
                            crate::i18n::label("common.delete_prompt"),
                            disabled,
                            false,
                            theme,
                            cx,
                            move |this, _, cx| {
                                this.deerflow_settings.confirm_manage =
                                    Some((confirmation.clone(), request.clone()));
                                cx.notify();
                            },
                        ));
                    }
                    if let Some(request) = memory_management::mutation_request(
                        "memory.promote",
                        scope,
                        state.selected_session.as_deref(),
                        &id,
                        revision,
                    ) {
                        actions = actions.child(df_button(
                            SharedString::from(format!("df-fact-promote-{id}")), crate::i18n::label("deerflow.history.promote"), disabled, false, theme, cx,
                            move |this, _, cx| {
                                this.deerflow_settings.confirm_manage = Some((
                                    crate::i18n::label("deerflow.history.promote_hint").into(), request.clone(),
                                ));
                                cx.notify();
                            },
                        ));
                    }
                    group = group.child(
                        div()
                            .flex()
                            .flex_col()
                            .gap(px(8.0))
                            .child(df_label(
                                fact["content"].as_str().unwrap_or("").to_owned(),
                                format!(
                                    "{} · v{revision} · {id}",
                                    memory_management::scope_label(scope)
                                ),
                                theme,
                            ))
                            .child(actions),
                    );
                }
                if facts.len() > page_size {
                    group = group.child(
                        div()
                            .flex()
                            .gap(px(6.0))
                            .child(df_button(
                                "df-memory-prev",
                                crate::i18n::label("deerflow.history.previous"),
                                state.memory_page == 0 || state.busy(),
                                false,
                                theme,
                                cx,
                                |this, _, cx| {
                                    this.deerflow_settings.memory_page =
                                        this.deerflow_settings.memory_page.saturating_sub(1);
                                    cx.notify();
                                },
                            ))
                            .child(df_button(
                                "df-memory-next",
                                crate::i18n::label("deerflow.history.next"),
                                offset + page_size >= facts.len() || state.busy(),
                                false,
                                theme,
                                cx,
                                |this, _, cx| {
                                    this.deerflow_settings.memory_page += 1;
                                    cx.notify();
                                },
                            )),
                    );
                }
            }
        }
        group.into_any_element()
    }

    fn render_deerflow_proposals(&self, theme: Theme, cx: &mut Context<Self>) -> AnyElement {
        let state = &self.deerflow_settings;
        let unavailable =
            state.busy() || state.applying() || state.status["running"].as_bool() != Some(true);
        let history_only = state.skill_center_tab == presentation::SkillCenterTab::History;
        let mut group = df_group(theme).child(df_label(
            if history_only {
                crate::i18n::label("deerflow.review.history")
            } else {
                crate::i18n::label("deerflow.review.needs_action")
            },
            if history_only {
                crate::i18n::label("deerflow.review.history_hint")
            } else {
                crate::i18n::label("deerflow.review.filter_hint")
            },
            theme,
        ));
        let query = if history_only {
            json!({"operation":"proposal.history","limit":20})
        } else {
            if state.show_more {
                json!({"operation":"proposal.list","limit":20})
            } else {
                json!({"operation":"proposal.list","status":"pending_review","needs_attention":true,"limit":20})
            }
        };
        group = group.child(df_button(
            "df-review-refresh",
            crate::i18n::label("deerflow.review.refresh"),
            unavailable,
            false,
            theme,
            cx,
            move |this, _, cx| this.deerflow_request("manage", query.clone(), cx),
        ));
        if !history_only {
            group = group.child(df_button("df-review-waiting", if state.show_more { crate::i18n::label("deerflow.review.action_only") } else { crate::i18n::label("deerflow.review.show_all") }, unavailable, state.show_more, theme, cx, |this, _, cx| {
                this.deerflow_settings.show_more = !this.deerflow_settings.show_more;
                let query = if this.deerflow_settings.show_more { json!({"operation":"proposal.list","limit":20}) }
                    else { json!({"operation":"proposal.list","status":"pending_review","needs_attention":true,"limit":20}) };
                this.deerflow_request("manage", query, cx);
                cx.notify();
            }));
            let mut visible = 0;
            for proposal in &state.proposals {
                if proposal["disposition"]["needs_attention"] == false && !state.show_more {
                    continue;
                }
                visible += 1;
                let id = proposal["id"].as_str().unwrap_or("").to_owned();
                let title = format!(
                    "{} / {} · {} · {}",
                    proposal["target"]["source_id"]
                        .as_str()
                        .unwrap_or(crate::i18n::label("deerflow.review.unknown_source")),
                    proposal["skill_name"].as_str().unwrap_or(crate::i18n::label("deerflow.review.skill")),
                    proposal["action"].as_str().unwrap_or(""),
                    skills::proposal_disposition_label(proposal)
                );
                group = group.child(df_button(
                    SharedString::from(format!("df-proposal-{id}")),
                    title,
                    unavailable,
                    state
                        .proposal
                        .as_ref()
                        .is_some_and(|p| p["id"].as_str() == Some(id.as_str())),
                    theme,
                    cx,
                    move |this, _, cx| {
                        this.deerflow_settings.proposal = None;
                        this.deerflow_settings.confirm_manage = None;
                        this.deerflow_request(
                            "manage",
                            json!({"operation":"proposal.get","proposal_id":id}),
                            cx,
                        );
                    },
                ));
            }
            if visible == 0 {
                group = group.child(df_label(
                    if state.skill_browser.auto_patch.needs_attention.is_none() { crate::i18n::label("deerflow.review.status_unknown") } else { crate::i18n::label("deerflow.review.empty") },
                    crate::i18n::label("deerflow.review.empty_hint"), theme));
            }
            group = group.child(self.render_skill_page_nav(
                "proposals",
                &state.skill_browser.proposal_nav,
                unavailable || state.skill_browser.proposal_list_stale,
                theme,
                cx,
            ));
            if let Some(proposal) = &state.proposal {
                let id = proposal["id"].as_str().unwrap_or("").to_owned();
                let observed_state = proposal["state_version"].clone();
                let reject_state = observed_state.clone();
                let approval = publication_state::approval_action(proposal);
                group = group
                    .child(df_label(
                        proposal["skill_name"].as_str().unwrap_or(crate::i18n::label("deerflow.review.proposal")).to_owned(),
                        proposal["reason"].as_str().unwrap_or("").to_owned(),
                        theme,
                    ))
                    .child(
                        div()
                            .id(SharedString::from(format!("df-proposal-diff-{id}")))
                            .h(px(300.0))
                            .w_full()
                            .flex_none()
                            // Keep long diff text and its mouse hit area inside the
                            // viewport, above the separate review action row.
                            .overflow_hidden()
                            .overflow_y_scroll()
                            .p(px(10.0))
                            .rounded(px(6.0))
                            .border_1()
                            .border_color(theme.border_strong)
                            .bg(theme.inset)
                            .text_size(sp(12.5))
                            .line_height(sp(18.0))
                            .child(state.proposal_diff.clone()),
                    );
                group = group.child(self.render_deerflow_skill_evaluation(proposal, theme));
                if proposal["publication_policy"] != "security_only" {
                    group =
                        group.child(self.render_deerflow_behavior_inspector(proposal, theme, cx));
                }
                let disabled = unavailable
                    || state.dirty
                    || state.skill_browser.review_stale
                    || state.skill_browser.mutations_pending()
                    || observed_state.as_u64().is_none_or(|v| v == 0);
                let (_, can_reject) = publication_state::review_actions(proposal);
                let reject_disabled = disabled || !can_reject;
                group = group.child(df_label(
                    crate::i18n::label("deerflow.review.current"),
                    publication_state::review_hint(proposal),
                    theme,
                ));
                if let Some((feedback_id, code)) = &state.skill_browser.source_review_feedback {
                    if feedback_id == &id {
                        group = group.child(df_label(
                            crate::i18n::label("deerflow.review.incomplete"),
                            publication_state::source_review_error(code),
                            theme,
                        ));
                    }
                }
                let refresh_id = id.clone();
                group = group.child(df_button(
                    "df-proposal-refresh-detail",
                    crate::i18n::label("deerflow.review.refresh_proposal"),
                    unavailable,
                    false,
                    theme,
                    cx,
                    move |this, _, cx| {
                        this.deerflow_request(
                            "manage",
                            json!({"operation":"proposal.get","proposal_id":refresh_id}),
                            cx,
                        );
                    },
                ));
                if !proposal["approval"].is_null() {
                    group = group.child(df_label(
                        crate::i18n::label("deerflow.review.approve"),
                        publication_state::notice(proposal),
                        theme,
                    ));
                }
                if let Some(retry) = publication_state::retry_request(proposal) {
                    group = group.child(df_button(
                        "df-proposal-resume",
                        crate::i18n::label("deerflow.review.retry"),
                        disabled,
                        false,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.deerflow_request("manage", retry.clone(), cx);
                        },
                    ));
                }
                if proposal["review_retry_available"] == true {
                    let retry_review = json!({"operation":"proposal.review_retry","proposal_id":proposal["id"],"expected_state_version":observed_state});
                    group = group.child(df_button("df-proposal-review-retry", crate::i18n::label("deerflow.review.review_original"), disabled, false, theme, cx,
                        move |this, _, cx| {
                            this.deerflow_settings.confirm_manage = Some((crate::i18n::label("deerflow.review.review_hint").into(), retry_review.clone()));
                            this.settings_scroll.set_offset(gpui::point(px(0.0), px(0.0)));
                            cx.notify();
                        }));
                }
                if publication_state::can_review_source(proposal) {
                    let source_review = json!({"operation":"proposal.source_review","proposal_id":proposal["id"],
                        "expected_state_version":observed_state,"request_key":Uuid::new_v4().to_string()});
                    group = group.child(df_button("df-proposal-source-review", crate::i18n::label("deerflow.review.review_folder"), disabled, false, theme, cx,
                        move |this, _, cx| {
                            this.deerflow_settings.confirm_manage = Some((crate::i18n::label("deerflow.review.folder_hint").into(), source_review.clone()));
                            cx.notify();
                        }));
                }
                if let Some((description, request)) =
                    state.confirm_manage.as_ref().filter(|(_, request)| {
                        publication_state::source_confirmation(proposal, request)
                    })
                {
                    let request = request.clone();
                    group = group.child(
                        df_group(theme)
                            .child(df_label(crate::i18n::label("deerflow.review.create"), description.clone(), theme))
                            .child(df_label(
                                crate::i18n::label("deerflow.review.submit"),
                                crate::i18n::label("deerflow.review.submit_hint"),
                                theme,
                            ))
                            .child(
                                div()
                                    .flex()
                                    .flex_wrap()
                                    .gap(px(6.0))
                                    .child(df_button(
                                        "df-source-review-confirm",
                                        crate::i18n::label("deerflow.review.confirm"),
                                        disabled,
                                        false,
                                        theme,
                                        cx,
                                        move |this, _, cx| {
                                            this.deerflow_request("manage", request.clone(), cx);
                                        },
                                    ))
                                    .child(df_button(
                                        "df-source-review-cancel",
                                        crate::i18n::label("deerflow.review.cancel"),
                                        unavailable,
                                        false,
                                        theme,
                                        cx,
                                        |this, _, cx| {
                                            this.deerflow_settings.confirm_manage = None;
                                            cx.notify();
                                        },
                                    )),
                            ),
                    );
                }
                if let Some(warning) = approval.as_ref().and_then(|action| action.warning) {
                    group = group.child(df_label(crate::i18n::label("deerflow.review.risk"), warning, theme));
                }
                let mut actions = div().flex().flex_none().flex_wrap().gap(px(6.0));
                if let Some(action) = approval {
                    actions = actions.child(df_button(
                        "df-proposal-approve",
                        action.label,
                        disabled,
                        false,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.deerflow_settings.confirm_manage = None;
                            this.deerflow_request("manage", action.request.clone(), cx);
                        },
                    ));
                }
                group = group.child(actions.child(df_button("df-proposal-reject", crate::i18n::label("deerflow.review.reject"), reject_disabled, false, theme, cx,
                    move |this, _, cx| {
                        this.deerflow_settings.confirm_manage = Some((tr!("deerflow.review.reject_confirm", id = id), json!({"operation":"proposal.reject","proposal_id":id,"expected_state_version":reject_state})));
                        this.settings_scroll.set_offset(gpui::point(px(0.0), px(0.0)));
                        cx.notify();
                    })));
                if state.dirty {
                    group = group.child(df_label(
                        crate::i18n::label("deerflow.review.unsaved"),
                        crate::i18n::label("deerflow.review.resolve"),
                        theme,
                    ));
                }
            }
        }
        if history_only {
            for revision in &state.revisions {
                let name = revision["name"].as_str().unwrap_or("").to_owned();
                let version = revision["version"].as_u64().unwrap_or(0);
                let source = revision["target"]["source_id"]
                    .as_str()
                    .unwrap_or(crate::i18n::label("deerflow.review.unknown_source"));
                let identity = revision["target"]["source_identity"].as_str().unwrap_or("");
                let revision = revision.clone();
                group = group.child(
                    div()
                        .flex()
                        .items_center()
                        .gap(px(16.0))
                        .child(df_label(
                            tr!("deerflow.review.revision", source = source, name = name, version = version),
                            crate::i18n::label("deerflow.review.revision_hint"),
                            theme,
                        ))
                        .child(df_button(
                            SharedString::from(format!("df-revision-{identity}-{name}-{version}")),
                            crate::i18n::label("deerflow.review.restore"),
                            unavailable
                                || state.dirty
                                || state.skill_browser.mutations_pending()
                                || version == 0,
                            false,
                            theme,
                            cx,
                            move |this, _, cx| {
                                this.deerflow_prepare_skill_rollback(revision.clone(), cx);
                            },
                        )),
                );
            }
            group = group.child(self.render_skill_page_nav(
                "history",
                &state.skill_browser.history_nav,
                unavailable || state.skill_browser.history_list_stale,
                theme,
                cx,
            ));
        }
        group.into_any_element()
    }
}

fn portable_issue(document: &Value) -> Option<String> {
    if document["sandbox"]["provider"].as_str() != Some(LOCAL_SANDBOX) {
        return Some(
            crate::i18n::label("deerflow.settings.unsupported_executor").into(),
        );
    }

    None
}

fn redact_deerflow_message(message: &str, document: Option<&Value>) -> String {
    fn collect(value: &Value, sensitive: bool, secrets: &mut Vec<String>) {
        match value {
            Value::Object(object) => {
                for (key, value) in object {
                    let key = key.to_ascii_lowercase();
                    let sensitive = sensitive
                        || [
                            "api_key",
                            "api-key",
                            "token",
                            "secret",
                            "password",
                            "authorization",
                            "credential",
                            "https_proxy",
                            "proxy",
                        ]
                        .iter()
                        .any(|part| key.contains(part));
                    collect(value, sensitive, secrets);
                }
            }
            Value::Array(items) => {
                for value in items {
                    collect(value, sensitive, secrets);
                }
            }
            Value::String(secret)
                if sensitive && !secret.is_empty() && secret != "__DEERFLOW_REDACTED__" =>
            {
                secrets.push(secret.clone())
            }
            _ => {}
        }
    }
    let mut secrets = Vec::new();
    if let Some(document) = document {
        collect(document, false, &mut secrets);
        for server in document["client_mcp_servers"]
            .as_array()
            .into_iter()
            .flatten()
        {
            if let Some(url) = server["url"].as_str().filter(|url| url.contains('?')) {
                secrets.push(url.to_owned());
            }
            for key in ["env", "headers"] {
                for entry in server[key].as_array().into_iter().flatten() {
                    collect(&entry["value"], true, &mut secrets);
                }
            }
        }
    }
    secrets.sort_by_key(|secret| std::cmp::Reverse(secret.len()));
    secrets.dedup();
    let mut redacted = message.to_owned();
    for secret in secrets {
        redacted = redacted.replace(&secret, "[REDACTED]");
    }
    redacted
}

impl Waku {
    pub(super) fn render_deerflow_exit_dialog(&self, cx: &mut Context<Self>) -> Option<AnyElement> {
        let state = &self.deerflow_settings;
        if !state.exit_requested {
            return None;
        }
        let theme = Theme::current(cx);
        let busy = state.busy();
        let mut card = div()
            .id("deerflow-exit-dialog-card")
            .track_focus(&state.exit_focus)
            .tab_group()
            .tab_stop(false)
            .w_full()
            .max_w(px(500.0))
            .p(px(24.0))
            .rounded(px(18.0))
            .bg(theme.composer)
            .shadow_xl()
            .flex()
            .flex_col()
            .gap(px(16.0))
            .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
            .on_key_down(cx.listener(|this, event: &KeyDownEvent, window, cx| {
                if event.keystroke.key == "escape" {
                    this.deerflow_settings.exit_requested = false;
                    this.deerflow_settings.exit_after_save = false;
                    window.focus(&this.settings_focus, cx);
                    cx.stop_propagation();
                    cx.notify();
                }
            }))
            .child(df_label(
                crate::i18n::label("deerflow.settings.exit_title"),
                if busy {
                    crate::i18n::label("deerflow.settings.exit_busy")
                } else {
                    crate::i18n::label("deerflow.settings.exit_unsaved")
                },
                theme,
            ));
        if let Some(error) = &state.error {
            card = card.child(
                div()
                    .text_size(sp(12.5))
                    .line_height(sp(18.0))
                    .text_color(theme.danger)
                    .child(error.clone()),
            );
        }
        card = card.child(
            div()
                .flex()
                .flex_wrap()
                .gap(px(8.0))
                .child(df_button(
                    "df-exit-save",
                    crate::i18n::label("deerflow.settings.save_exit"),
                    busy || !state.dirty,
                    false,
                    theme,
                    cx,
                    |this, _, cx| {
                        if !this.deerflow_settings.errors.is_empty() {
                            this.deerflow_settings.error =
                                Some(crate::i18n::label("deerflow.settings.exit_invalid").into());
                        } else if let Some(issue) = this
                            .deerflow_settings
                            .draft
                            .as_ref()
                            .and_then(portable_issue)
                        {
                            this.deerflow_settings.error = Some(issue);
                        } else {
                            this.deerflow_settings.exit_after_save = true;
                            this.deerflow_save_or_validate("save", cx);
                        }
                        cx.notify();
                    },
                ))
                .child(df_button(
                    "df-exit-discard",
                    if busy {
                        crate::i18n::label("deerflow.settings.exit_now")
                    } else {
                        crate::i18n::label("deerflow.settings.discard_exit")
                    },
                    false,
                    false,
                    theme,
                    cx,
                    |this, _, cx| {
                        this.deerflow_settings.exit_requested = false;
                        this.deerflow_settings.exit_after_save = false;
                        cx.quit();
                    },
                ))
                .child(df_button(
                    "df-exit-cancel",
                    crate::i18n::label("common.keep_editing"),
                    false,
                    false,
                    theme,
                    cx,
                    |this, window, cx| {
                        this.deerflow_settings.exit_requested = false;
                        this.deerflow_settings.exit_after_save = false;
                        window.focus(&this.settings_focus, cx);
                        cx.notify();
                    },
                )),
        );
        let scrim = gpui::hsla(0.0, 0.0, 0.0, if theme.is_dark { 0.34 } else { 0.16 });
        let layer = div()
            .id("deerflow-exit-dialog-layer")
            .absolute()
            .inset_0()
            .occlude()
            .bg(scrim)
            .p(px(24.0))
            .flex()
            .items_center()
            .justify_center()
            .on_mouse_down(MouseButton::Left, |_, _, cx| cx.stop_propagation())
            .child(card);
        Some(gpui::deferred(layer).with_priority(5).into_any_element())
    }
}

fn model_refresh_ready(status: &Value) -> bool {
    status["running"].as_bool() == Some(true)
        && status["applying"].as_bool() != Some(true)
        && status["apply_error"].as_str().is_none()
        && status["warmup"] != "failed"
}

#[cfg(test)]
mod integrity_tests {
    use super::*;
    #[test]
    fn unsupported_configuration_is_detected_without_mutation() {
        let mut doc = json!({"sandbox":{"provider":"docker:Provider","allow_host_bash":false,"allow_host_tools":false},"tool_diagnostics":["sandbox.image：原数据保留"],"memory":{"manager_class":"remote"}});
        let original = doc.clone();
        assert!(portable_issue(&doc).is_some());
        assert_eq!(doc, original);
        assert!(normalize_portable_document(&mut doc));
        assert!(portable_issue(&doc).is_none());
        assert_eq!(doc["sandbox"]["provider"], "local");
        assert_eq!(doc["tool_diagnostics"], original["tool_diagnostics"]);
    }
    #[test]
    fn service_errors_hide_unsaved_and_nested_secrets() {
        let doc = json!({
            "models":[{"api_key":"sk-test-private"}],
            "tools":[{"https_proxy":"http://fixture:proxy-secret@localhost:11808","headers":{"authorization":"Bearer local-secret"}}],
            "client_mcp_servers":[
                {"name":"fixture","env":[{"name":"MCP_KEY","value":"mcp-private"}]},
                {"name":"remote","type":"http","url":"https://example.test/mcp?key=query-secret","headers":[{"name":"X-Foo","value":"header-secret"}]}
            ]
        });
        let text = redact_deerflow_message(
            "request sk-test-private failed: Bearer local-secret mcp-private http://fixture:proxy-secret@localhost:11808 https://example.test/mcp?key=query-secret header-secret",
            Some(&doc),
        );
        assert!(!text.contains("sk-test-private"));
        assert!(!text.contains("local-secret"));
        assert!(!text.contains("mcp-private"));
        assert!(!text.contains("proxy-secret"));
        assert!(!text.contains("query-secret"));
        assert!(!text.contains("header-secret"));
        assert!(text.contains("[REDACTED]"));
    }
    #[test]
    fn stopped_or_applying_service_never_refreshes_models() {
        assert!(!model_refresh_ready(
            &json!({"running":false,"applying":false})
        ));
        assert!(!model_refresh_ready(
            &json!({"running":true,"applying":true})
        ));
        assert!(!model_refresh_ready(
            &json!({"running":true,"applying":false,"apply_error":"failure"})
        ));
        assert!(!model_refresh_ready(
            &json!({"running":true,"applying":false,"warmup":"failed"})
        ));
        assert!(model_refresh_ready(
            &json!({"running":true,"applying":false,"apply_error":null})
        ));
    }
    #[test]
    fn service_phase_waits_for_agent_warmup() {
        let phase = |status: Value, request_pending, startup_pending| {
            deerflow_service_phase(&status, request_pending, startup_pending, false, None)
        };
        assert_eq!(
            phase(Value::Null, true, true),
            DeerFlowServicePhase::Starting
        );
        assert_eq!(
            phase(Value::Null, false, true),
            DeerFlowServicePhase::Starting
        );
        assert_eq!(
            phase(json!({"running":false,"applying":true}), false, true),
            DeerFlowServicePhase::Starting
        );
        assert_eq!(
            phase(json!({"running":true,"warmup":"warming"}), false, true),
            DeerFlowServicePhase::Warming
        );
        assert_eq!(
            phase(json!({"running":true,"warmup":"ready"}), false, true),
            DeerFlowServicePhase::Ready
        );
    }
    #[test]
    fn service_phase_reports_startup_failures() {
        assert_eq!(
            deerflow_service_phase(
                &json!({"running":false,"applying":false,"apply_error":"configuration failed"}),
                false,
                false,
                false,
                None
            ),
            DeerFlowServicePhase::Failed
        );
        assert_eq!(
            deerflow_service_phase(
                &json!({"running":true,"warmup":"failed"}),
                false,
                true,
                false,
                None
            ),
            DeerFlowServicePhase::Failed
        );
        assert_eq!(
            deerflow_service_phase(
                &json!({"running":false,"apply_error":"failed"}),
                false,
                true,
                false,
                None
            ),
            DeerFlowServicePhase::Failed
        );
        assert_eq!(
            deerflow_service_phase(
                &json!({"running":false,"status_error":"disconnected"}),
                false,
                true,
                false,
                None
            ),
            DeerFlowServicePhase::Failed
        );
        assert_eq!(
            deerflow_service_phase(
                &json!({"running":false,"status_error":"not running"}),
                false,
                false,
                false,
                None
            ),
            DeerFlowServicePhase::Stopped
        );
        assert_eq!(
            deerflow_service_phase(&Value::Null, false, false, true, None),
            DeerFlowServicePhase::Failed
        );
        assert_eq!(
            deerflow_service_phase(&json!({"running":true}), false, false, false, Some("apply")),
            DeerFlowServicePhase::Applying
        );
        assert_eq!(
            deerflow_service_phase(&json!({"running":true}), false, false, false, Some("stop")),
            DeerFlowServicePhase::Stopping
        );
    }

    #[test]
    fn startup_keeps_configuration_editable_and_failure_releases_it() {
        assert!(!deerflow_editing_locked(
            &json!({"running":false,"applying":true,"starting":true}),
            None
        ));
        assert!(!deerflow_editing_locked(
            &json!({"running":false,"applying":false,"starting":false,"apply_error":"failed"}),
            None
        ));
        assert!(deerflow_editing_locked(
            &json!({"applying":true,"starting":false}),
            None
        ));
        assert!(deerflow_editing_locked(&json!({"applying":true}), None));
        assert!(deerflow_editing_locked(
            &json!({"applying":true,"starting":true}),
            Some("apply")
        ));
    }
}

impl Waku {
    fn deerflow_commit_names(&mut self, cx: &mut Context<Self>) -> bool {
        if self.deerflow_settings.pending_model_names.is_empty()
            && self.deerflow_settings.roles.pending_name.is_none()
        {
            return true;
        }
        if !self.deerflow_settings.can_edit()
            || (self.deerflow_settings.roles.pending_name.is_some()
                && !self.deerflow_settings.can_edit_field(roles::NAME_PATH))
            || self
                .deerflow_settings
                .pending_model_names
                .keys()
                .any(|index| {
                    !self
                        .deerflow_settings
                        .can_edit_field(&format!("/models/{index}/name"))
                })
        {
            self.deerflow_settings.error = Some(crate::i18n::label("deerflow.settings.references_locked").into());
            cx.notify();
            return false;
        }
        let Some(document) = &self.deerflow_settings.draft else {
            return false;
        };
        match document_with_model_names(document, &self.deerflow_settings.pending_model_names)
            .and_then(|doc| self.deerflow_settings.roles.projected(&doc))
        {
            Ok(document) => {
                self.deerflow_settings.draft = Some(document);
                self.deerflow_settings.pending_model_names.clear();
                if let Some(name) = self.deerflow_settings.roles.pending_name.take() {
                    self.deerflow_settings.roles.selected.name = name.trim().to_owned();
                }
                self.deerflow_rebind(cx);
                cx.notify();
                true
            }
            Err(error) => {
                self.deerflow_settings.error = Some(error);
                cx.notify();
                false
            }
        }
    }

    fn deerflow_flush_model_refresh(&mut self, cx: &mut Context<Self>) {
        if !self.deerflow_settings.model_refresh_queued
            || !model_refresh_ready(&self.deerflow_settings.status)
        {
            return;
        }
        // Let the previous result be consumed before requesting the new catalog;
        // otherwise refresh_provider_model_discovery intentionally skips it.
        if self
            .provider_model_discoveries_pending
            .contains(&ProviderKind::DeerFlow)
            || self.provider_detection_remaining > 0
        {
            if self.deerflow_settings.model_refresh_retry_pending {
                return;
            }
            self.deerflow_settings.model_refresh_retry_pending = true;
            cx.spawn(async move |this, cx| {
                cx.background_executor()
                    .timer(Duration::from_millis(250))
                    .await;
                let _ = this.update(cx, |this, cx| {
                    this.deerflow_settings.model_refresh_retry_pending = false;
                    this.deerflow_flush_model_refresh(cx);
                });
            })
            .detach();
            return;
        }
        self.deerflow_settings.model_refresh_queued = false;
        // The restarted Go daemon may expose a different model set. Do not
        // keep rendering choices from the daemon that was just replaced.
        if let Some(probe) = self
            .probes
            .iter_mut()
            .find(|probe| probe.provider == ProviderKind::DeerFlow)
        {
            probe.models.clear();
        }
        self.refresh_provider_model_discovery(ProviderKind::DeerFlow);
        self.refresh_composer_sources(cx);
    }
}

#[cfg(test)]
mod model_name_tests {
    use super::*;
    fn document() -> Value {
        json!({"models":[{"name":"gpt","original_name":"gpt","model":"remote-a"},{"name":"gpt4","original_name":"gpt4","model":"remote-b"}],"default_model":"gpt","runtime":{"model_name":"gpt4"},"memory":{"model_name":"gpt"},"subagents":{"agents":{"general":{"model":"gpt4"}},"custom_agents":{"writer":{"model":"gpt4"},"reader":{"model":"inherit"}}}})
    }
    #[test]
    fn temporary_name_collision_cannot_steal_another_models_references() {
        let draft = document();
        assert!(document_with_model_names(&draft, &HashMap::from([(1, "gpt".into())])).is_err());
        assert_eq!(draft["default_model"], "gpt");
        let saved =
            document_with_model_names(&draft, &HashMap::from([(1, "gpt5".into())])).unwrap();
        assert_eq!(saved["default_model"], "gpt");
        assert_eq!(saved["memory"]["model_name"], "gpt");
        assert_eq!(saved["runtime"]["model_name"], "gpt5");
        assert_eq!(saved["models"][1]["original_name"], "gpt4");
        assert_eq!(saved["models"][1]["model"], "remote-b");
    }
    #[test]
    fn simultaneous_name_mapping_does_not_cascade() {
        let saved = document_with_model_names(
            &document(),
            &HashMap::from([(0, "gpt4".into()), (1, "gpt5".into())]),
        )
        .unwrap();
        assert_eq!(saved["default_model"], "gpt4");
        assert_eq!(saved["runtime"]["model_name"], "gpt5");
        let swapped = document_with_model_names(
            &document(),
            &HashMap::from([(0, "gpt4".into()), (1, "gpt".into())]),
        )
        .unwrap();
        assert_eq!(swapped["default_model"], "gpt4");
        assert_eq!(swapped["runtime"]["model_name"], "gpt");
    }
    #[test]
    fn pending_model_and_role_names_project_together_without_changing_the_saved_document() {
        let saved = document();
        let editor = roles::RoleEditor {
            selected: roles::RoleKey {
                collection: "custom_agents",
                name: "writer".into(),
            },
            pending_name: Some("author".into()),
            ..Default::default()
        };
        let project = |name: &str| {
            document_with_model_names(&saved, &HashMap::from([(1, name.into())]))
                .and_then(|doc| editor.projected(&doc))
        };
        assert!(project("gpt").is_err());
        assert_eq!(saved, document());
        let projected = project(" gpt5 ").unwrap();
        assert_eq!(projected["runtime"]["model_name"], "gpt5");
        assert_eq!(
            projected["subagents"]["custom_agents"]["author"]["model"],
            "gpt5"
        );
        assert!(
            projected["subagents"]["custom_agents"]
                .get("writer")
                .is_none()
        );
        assert_eq!(projected["models"][1]["original_name"], "gpt4");
        assert_eq!(saved, document());
    }

    #[test]
    fn renaming_and_deleting_cover_builtin_and_custom_subagents() {
        let mut saved =
            document_with_model_names(&document(), &HashMap::from([(1, "gpt5".into())])).unwrap();
        assert_eq!(saved["subagents"]["agents"]["general"]["model"], "gpt5");
        assert_eq!(
            saved["subagents"]["custom_agents"]["writer"]["model"],
            "gpt5"
        );

        rename_model_references(&mut saved, "gpt5", "gpt");
        assert_eq!(saved["subagents"]["agents"]["general"]["model"], "gpt");
        assert_eq!(
            saved["subagents"]["custom_agents"]["writer"]["model"],
            "gpt"
        );
        assert_eq!(
            saved["subagents"]["custom_agents"]["reader"]["model"],
            "inherit"
        );
    }
}

fn validation_error_items(message: &str) -> Vec<(String, String)> {
    let Some(start) = message.find('[') else {
        return Vec::new();
    };
    let Some(end) = message.rfind(']') else {
        return Vec::new();
    };
    if end < start {
        return Vec::new();
    }
    let Ok(Value::Array(errors)) = serde_json::from_str::<Value>(&message[start..=end]) else {
        return Vec::new();
    };
    errors
        .iter()
        .filter_map(|error| {
            let loc = error["loc"].as_array()?;
            let parts: Vec<_> = loc
                .iter()
                .map(|part| {
                    part.as_str()
                        .map(str::to_owned)
                        .unwrap_or_else(|| part.to_string())
                })
                .collect();
            let path = format!("/{}", parts.join("/"));
            // Prefer the validator's stable issue type and bounds. Older
            // services provide only a message, so accept their exact prefixes.
            let raw = error["msg"].as_str()?;
            let message = match error["type"].as_str() {
                Some("missing") => tr!("deerflow.validation.required"),
                Some("less_than_equal") if error["ctx"]["le"].is_number() =>
                    tr!("deerflow.validation.max", limit = error["ctx"]["le"]),
                Some("greater_than_equal") if error["ctx"]["ge"].is_number() =>
                    tr!("deerflow.validation.min", limit = error["ctx"]["ge"]),
                Some("greater_than") if error["ctx"]["gt"].is_number() =>
                    tr!("deerflow.validation.greater", limit = error["ctx"]["gt"]),
                _ if raw == "Field required" => tr!("deerflow.validation.required"),
                _ => if let Some(limit) = raw.strip_prefix("Input should be less than or equal to ") {
                    tr!("deerflow.validation.max", limit = limit)
                } else if let Some(limit) = raw.strip_prefix("Input should be greater than or equal to ") {
                    tr!("deerflow.validation.min", limit = limit)
                } else if let Some(limit) = raw.strip_prefix("Input should be greater than ") {
                    tr!("deerflow.validation.greater", limit = limit)
                } else {
                    raw.strip_prefix("Value error, ").unwrap_or(raw).to_owned()
                },
            };
            Some((path, message))
        })
        .collect()
}
impl Waku {
    fn deerflow_service_error(&mut self, message: &str, cx: &mut Context<Self>) {
        let safe = redact_deerflow_message(message, self.deerflow_settings.draft.as_ref());
        let items = validation_error_items(&safe);
        let Some((path, first_message)) = items.first() else {
            self.deerflow_settings.error = Some(safe);
            return;
        };
        self.deerflow_settings.error = Some(tr!(
                "deerflow.validation.invalid",
                errors = items
                .iter()
                .map(|(path, message)| format!(
                    "{} · {message}",
                    path.trim_start_matches('/').replace('/', " · ")
                ))
                .collect::<Vec<_>>()
                .join("\n")
            ));
        // Focus the first editable failure. Additional failures stay in the
        // summary and are revalidated after the current field is corrected.
        let top = path.split('/').nth(1).unwrap_or("");
        let section = match top {
            "models" | "model_providers" => Section::Models,
            "default_model" => Section::Common,
            "network" => Section::Common,
            "subagents" | "external_agents" => Section::Agents,
            "memory" => Section::Memory,
            "skills_enabled" => Section::Common,
            "skill_sources" => Section::Sources,
            "skills" => Section::Sources,
            "client_mcp_servers" => Section::MCP,
            "sandbox" | "tools" | "tool_groups" => Section::Tools,
            "runtime"
                if [
                    "/runtime/permission_mode",
                    "/runtime/tool_allowlist",
                    "/runtime/tool_denylist",
                    "/runtime/enable_bash",
                ]
                .iter()
                .any(|prefix| path.starts_with(*prefix)) =>
            {
                Section::Tools
            }
            "runtime" if path == "/runtime/memory_scope" => Section::Memory,
            "runtime" => Section::Runtime,
            _ => return,
        };
        self.settings_page = Some(presentation::page_for_section(section));
        self.deerflow_settings.section = section;
        self.deerflow_settings.search_target = Some(path.clone());
        self.deerflow_settings.focus_pending = Some(path.clone());
        self.deerflow_settings.advanced = section != Section::MCP;
        if let Some(index) = path
            .strip_prefix("/skill_sources/managed/")
            .and_then(|path| path.split('/').next())
            .and_then(|index| index.parse::<usize>().ok())
        {
            self.deerflow_settings.selected_skill_source = index;
        }
        if path.starts_with("/subagents/agents/") || path.starts_with("/subagents/custom_agents/") {
            if let Some(key) = self
                .deerflow_settings
                .roles
                .choices
                .iter()
                .find(|key| path.starts_with(&(key.root() + "/")))
                .cloned()
            {
                if self.deerflow_settings.roles.pending_name.is_none() {
                    self.deerflow_settings.roles.selected = key;
                }
            }
        }
        let index = path
            .split('/')
            .nth(2)
            .and_then(|part| part.parse::<usize>().ok());
        if let Some(index) = index {
            if matches!(top, "models" | "model_providers")
                && let Some(doc) = self.deerflow_settings.draft.as_ref() {
                self.deerflow_settings.providers.reveal_field(doc, path, index);
            }
            if top == "models" {
                self.deerflow_settings.selected_model = index;
                self.deerflow_settings.model_metadata.invalidate();
            } else if top == "tools" {
                if let Some(name) = self
                    .deerflow_settings
                    .draft
                    .as_ref()
                    .and_then(|doc| doc["tools"][index]["name"].as_str())
                {
                    if let Some(selected) = tools::NAMES.iter().position(|tool| *tool == name) {
                        self.deerflow_settings.selected_tool = selected;
                    }
                }
            } else if top == "client_mcp_servers" {
                self.deerflow_settings.selected_mcp = index;
                if let Some(pair_index) = path
                    .split('/')
                    .nth(4)
                    .and_then(|item| item.parse::<usize>().ok())
                {
                    self.deerflow_settings.selected_mcp_pair = pair_index;
                }
            }
        }
        self.deerflow_rebind(cx);
        if let Some(field) = self
            .deerflow_settings
            .fields
            .iter()
            .filter(|field| path == &field.path || path.starts_with(&(field.path.clone() + "/")))
            .max_by_key(|field| field.path.len())
        {
            self.deerflow_settings.search_target = Some(field.path.clone());
            self.deerflow_settings.focus_pending = Some(field.path.clone());
            self.deerflow_settings
                .errors
                .insert(field.path.clone(), first_message.clone());
        }
    }
}
#[cfg(test)]
mod validation_error_tests {
    use super::*;
    #[test]
    fn validation_details_display_paths_without_schema_dump() {
        let items = validation_error_items(
            r#"service failed: [{"type":"less_than_equal","loc":["runtime","max_active_runs"],"msg":"Input should be less than or equal to 128","ctx":{"le":128}}]"#,
        );
        assert_eq!(
            items,
            vec![("/runtime/max_active_runs".into(), "Must be at most 128".into())]
        );
        assert!(validation_error_items("connection closed").is_empty());
    }
}
