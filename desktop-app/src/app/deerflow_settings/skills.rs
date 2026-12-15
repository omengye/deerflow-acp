//! Cached projections and bounded pages for the Go skill management service.
//! All requests use the parent's background executor and generation guard.
pub(super) use super::skills_contract::{Head, PageNav, Target, digest};
use super::skills_contract::{first_timestamp, sort_recent_first};
use super::*;
use serde::Deserialize;

pub(super) const PAGE_SIZE: usize = 20;

mod activity;
mod center;
use activity::ActivityBrowser;
use presentation::SkillCenterTab;

pub(super) fn catalog_request(status: &str, search: &str) -> Value {
    let mut request = json!({"operation":"skill.list","limit":PAGE_SIZE,
        "status":if status.is_empty() { "current" } else { status }});
    let search = search.trim();
    if !search.is_empty() {
        request["name_contains"] = json!(search);
    }
    request
}

#[derive(Clone, Debug, Deserialize)]
struct CatalogSkill {
    target: Target,
    head: Head,
    builtin: bool,
    managed_source: bool,
    can_refresh_import: bool,
    #[serde(default)]
    record: Value,
    #[serde(default)]
    overlay_base: Value,
    #[serde(default)]
    import_observation: Value,
    #[serde(default)]
    export: Value,
}

impl CatalogSkill {
    fn timestamp(&self) -> Option<chrono::DateTime<chrono::FixedOffset>> {
        // installedAt reflects the current publication/install update. Export
        // retries are advisory progress and must not move a skill to the top.
        first_timestamp([&self.record["installedAt"]])
    }

    fn validate(&self) -> anyhow::Result<()> {
        anyhow::ensure!(
            !self.target.source_id.is_empty()
                && !self.target.name.is_empty()
                && digest(&self.target.source_identity)
                && matches!(self.target.scope.as_str(), "global" | "workspace")
                && (self.target.scope != "workspace" || !self.target.workspace.is_empty())
                && self.head.state_version > 0
                && self.head.state_version <= i64::MAX as u64
                && (if self.head.exists {
                    digest(&self.head.version)
                } else {
                    self.head.version.is_empty() && !self.head.enabled
                }),
            crate::i18n::label("deerflow.skill_center.invalid_source")
        );
        anyhow::ensure!(
            self.record.is_object() == self.head.exists,
            crate::i18n::label("deerflow.skill_center.inconsistent")
        );
        if !self.export.is_null() {
            let export_head: Head = serde_json::from_value(self.export["head"].clone())?;
            let export_target: Target = serde_json::from_value(self.export["target"].clone())?;
            anyhow::ensure!(
                export_head == self.head
                    && export_target == self.target
                    && self.export["stateToken"].as_str().is_some_and(digest),
                crate::i18n::label("deerflow.skill_center.export_mismatch")
            );
        }
        Ok(())
    }

    fn request(&self, operation: &str) -> Value {
        json!({"operation":operation,"target":self.target,"expected_head":self.head})
    }

    fn enable_request(&self) -> Value {
        let mut request = self.request("skill.set_enabled");
        request["enabled"] = json!(!self.head.enabled);
        request["request_key"] = json!(Uuid::new_v4().to_string());
        request
    }

    fn delete_request(&self) -> Value {
        let mut request = self.request("skill.delete");
        request["request_key"] = json!(Uuid::new_v4().to_string());
        request
    }

    fn export_request(&self) -> Value {
        let mut request = self.request("skill.export.retry");
        request["expected_export_token"] = self.export["stateToken"].clone();
        request["request_key"] = json!(Uuid::new_v4().to_string());
        request
    }
}

#[derive(Clone, Debug, Deserialize)]
struct CatalogPage {
    skills: Vec<CatalogSkill>,
    sources: Vec<Value>,
    catalog_version: u64,
    #[serde(default)]
    next_cursor: String,
}

#[derive(Clone, Debug, Deserialize)]
struct CatalogDetail {
    skill: CatalogSkill,
    catalog_version: u64,
}

#[derive(Default)]
pub(super) struct SkillBrowser {
    activity: ActivityBrowser,
    pub(super) generation: generation::GenerationBrowser,
    pub(super) discovery: discovery::DiscoveryBrowser,
    pub(super) feedback: feedback::FeedbackBrowser,
    pub(super) missing: missing::MissingBrowser,
    pub(super) learning: learning_state::LearningBrowser,
    catalog: Option<CatalogPage>,
    catalog_nav: PageNav,
    selected: Option<CatalogDetail>,
    pub(super) catalog_stale: bool,
    retry: Option<Value>,
    retry_service: Option<Value>,
    learning_acknowledgment: bool,
}

pub(super) fn is_skill_operation(request: &Value) -> bool {
    request["operation"]
        .as_str()
        .is_some_and(|op| op.starts_with("skill."))
}

// Applied generation may change on restart, but request-key reconciliation
// belongs to the original persistent service data. Never transfer a pending
// mutation to another configured store just because its counters match.
pub(super) fn service_identity(status: &Value) -> Value {
    json!({"config_path": status["config_path"], "user_data": status["user_data"]})
}

fn mutation(request: &Value) -> bool {
    learning_state::mutation(request)
        || matches!(
            request["operation"].as_str(),
            Some(
                "skill.set_enabled"
                    | "skill.delete"
                    | "skill.generation.enqueue"
                    | "skill.generation.cancel"
                    | "skill.feedback.submit"
                    | "skill.missing.submit"
                    | "skill.export.retry"
            )
        )
}

impl SkillBrowser {
    pub(super) fn load_requests(
        &self,
        tab: SkillCenterTab,
        diagnostics: bool,
        session: Option<&str>,
    ) -> std::collections::VecDeque<Value> {
        let mut requests = std::collections::VecDeque::new();
        if tab == SkillCenterTab::History && diagnostics {
            // Reading a changed consent revokes derived views. Fetch those last.
            if let Some(session) = session {
                requests.push_back(
                    json!({"operation":"skill.learning.control.get","session_id":session}),
                );
                requests.push_back(learning_diagnostics::request(session));
            }
            requests.push_back(json!({"operation":"skill.discovery.status"}));
            requests.push_back(json!({"operation":"skill.generation.status"}));
        }
        requests.push_back(self.first_page(tab));
        requests.push_back(json!({"operation":"skill.learning.status"}));
        requests
    }

    fn first_page(&self, tab: SkillCenterTab) -> Value {
        match tab {
            SkillCenterTab::Catalog => self.catalog_refresh_request(),
            SkillCenterTab::History => self.activity.first_page(),
        }
    }

    fn catalog_refresh_request(&self) -> Value {
        let mut query = self
            .catalog_nav
            .current_request()
            .unwrap_or_else(|| catalog_request("", ""));
        query.as_object_mut().unwrap().remove("cursor");
        query
    }

    pub(super) fn set_learning_session(&mut self, session: Option<&str>) {
        self.learning.set_session(session);
        self.learning.invalidate();
        self.learning_acknowledgment = false;
    }

    pub(super) fn can_begin_at(&self, request: &Value, status: &Value) -> bool {
        self.can_begin(request)
            && (!(mutation(request) || self.learning.is_reconciliation(request))
                || self
                    .retry_service
                    .as_ref()
                    .is_none_or(|original| *original == service_identity(status)))
    }

    pub(super) fn begin_at(&mut self, request: &Value, status: &Value) {
        if mutation(request) && self.retry.is_none() {
            self.retry_service = Some(service_identity(status));
        }
        self.begin(request);
    }

    pub(super) fn is_original_retry(&self, request: &Value) -> bool {
        self.retry.as_ref() == Some(request)
    }

    pub(super) fn can_begin(&self, request: &Value) -> bool {
        self.learning.can_begin(request)
            && (request["operation"] != "skill.learning.creation_retry.prepare"
                || self
                    .generation
                    .creation_retry_previous()
                    .is_some_and(|(id, _)| request["retry"]["previous_generation_id"] == id))
            && (self.is_original_retry(request)
                || request["operation"] != "skill.learning.creation_retry.enqueue"
                || self
                    .generation
                    .creation_retry_previous()
                    .is_some_and(|(id, _)| request["retry"]["previous_generation_id"] == id))
            && (self.is_original_retry(request)
                || !learning_state::review_mutation(request)
                || request["operation"] != "skill.learning.pattern.adjudicate"
                || self.selected.as_ref().is_some_and(|detail| {
                    !self.catalog_stale
                        && request["review"]["target"] == json!(detail.skill.target)
                        && request["review"]["expected_head"] == json!(detail.skill.head)
                        && request["review"]["overlay_base"] == detail.skill.overlay_base
                }))
            && (!mutation(request)
                || self.retry.as_ref().map_or_else(
                    || self.missing.can_begin(request),
                    |original| original == request,
                ))
    }

    pub(super) fn begin(&mut self, request: &Value) {
        self.generation.begin(request);
        self.feedback.begin(request);
        self.missing.begin(request);
        self.learning.begin(request);
        if learning_state::sources_changed(request) {
            self.revoke_learning_sources();
        }
        if mutation(request) {
            self.retry = Some(request.clone());
        }
    }

    pub(super) fn transport_failed(&mut self, request: &Value) {
        if mutation(request) {
            self.retry = Some(request.clone());
        }
        self.invalidate();
    }

    fn revoke_learning_sources(&mut self) {
        self.generation.invalidate_learning_sources();
        self.discovery.invalidate();
        self.activity.clear();
    }

    pub(super) fn invalidate(&mut self) {
        self.activity.clear();
        self.generation.invalidate();
        self.discovery.invalidate();
        self.feedback.invalidate();
        self.missing.invalidate();
        self.learning.invalidate();
        self.learning_acknowledgment = false;
        self.catalog_stale = true;
        self.selected = None;
        if self.learning.pending_sources_changed() {
            self.revoke_learning_sources();
        }
    }

    fn backend_failed(&mut self, request: &Value, code: &str) {
        self.invalidate();
        if self.retry.as_ref() == Some(request)
            && matches!(
                code,
                "conflict"
                    | "permission_denied"
                    | "not_found"
                    | "invalid_request"
                    | "unsupported"
                    | "unsupported_operation"
                    | "validation_failed"
                    | "resource_limit"
                    | "target_content_differs"
                    | "source_invalid_or_unavailable"
                    | "source_unavailable"
                    | "source_changed_while_reading"
                    | "source_credentials_require_local_handling"
            )
        {
            self.retry = None;
            self.retry_service = None;
            self.feedback.definitive_failure(request);
            self.missing.definitive_failure(request);
            self.learning.definitive_failure(request);
        }
    }

    fn accept_catalog(&mut self, request: &Value, data: Value) -> anyhow::Result<()> {
        let mut page: CatalogPage = serde_json::from_value(data)?;
        anyhow::ensure!(
            page.skills.len() <= PAGE_SIZE && page.sources.len() <= 32,
            crate::i18n::label("deerflow.skill_center.catalog_limit")
        );
        for skill in &page.skills {
            skill.validate()?;
            anyhow::ensure!(
                skill.head.exists,
                crate::i18n::label("deerflow.skill_center.inconsistent")
            );
        }
        sort_recent_first(&mut page.skills, CatalogSkill::timestamp);
        self.catalog_nav
            .accept(request, &page.next_cursor, "cursor")?;
        if let Some(selected) = self.selected.as_mut() {
            if let Some(skill) = page
                .skills
                .iter()
                .find(|skill| skill.target == selected.skill.target)
            {
                selected.skill = skill.clone();
                selected.catalog_version = page.catalog_version;
            } else {
                self.selected = None;
            }
        }
        self.catalog = Some(page);
        self.catalog_stale = false;
        Ok(())
    }

    fn accept_detail(&mut self, request: &Value, data: Value) -> anyhow::Result<()> {
        if mutation(request) {
            let mut expected: Head = serde_json::from_value(request["expected_head"].clone())?;
            if request["operation"] == "skill.set_enabled" {
                let enabled = request["enabled"].as_bool().ok_or_else(|| {
                    anyhow::anyhow!(crate::i18n::label("deerflow.skill_center.toggle_invalid"))
                })?;
                if !expected.managed || expected.enabled != enabled {
                    expected.state_version += 1;
                    expected.managed = true;
                    expected.enabled = enabled;
                }
            }
            if request["operation"] == "skill.delete" {
                expected.version.clear();
                expected.state_version += 1;
                expected.exists = false;
                expected.enabled = false;
                expected.managed = true;
            }
            let applied: Head = serde_json::from_value(data["applied_head"].clone())?;
            anyhow::ensure!(
                applied == expected && data["replayed"].is_boolean(),
                crate::i18n::label("deerflow.skill_center.missing_result")
            );
        }
        let detail: CatalogDetail = serde_json::from_value(data)?;
        detail.skill.validate()?;
        let target: Target = serde_json::from_value(request["target"].clone())?;
        anyhow::ensure!(
            target == detail.skill.target,
            crate::i18n::label("deerflow.skill_center.source_mismatch")
        );
        let removed = request["operation"] == "skill.delete" && !detail.skill.head.exists;
        if let Some(page) = self.catalog.as_mut() {
            if page.catalog_version != detail.catalog_version {
                self.catalog_stale = true;
            }
            if removed {
                page.skills
                    .retain(|skill| skill.target != detail.skill.target);
            } else if let Some(skill) = page
                .skills
                .iter_mut()
                .find(|skill| skill.target == detail.skill.target)
            {
                *skill = detail.skill.clone();
                sort_recent_first(&mut page.skills, CatalogSkill::timestamp);
            }
        }
        if removed
            || request["operation"] != "skill.set_enabled"
            || self.catalog.is_none()
            || self
                .selected
                .as_ref()
                .is_some_and(|v| v.skill.target == detail.skill.target)
        {
            self.selected = if removed { None } else { Some(detail) };
        }
        if self.retry.as_ref() == Some(request) {
            self.retry = None;
            self.retry_service = None;
        }
        Ok(())
    }

    pub(super) fn mutations_pending(&self) -> bool {
        self.retry.is_some()
    }

    pub(super) fn abandon_retry(&mut self) {
        self.retry_service = None;
        if let Some(request) = self.retry.take() {
            self.feedback.definitive_failure(&request);
            self.missing.definitive_failure(&request);
            self.learning.definitive_failure(&request);
        }
        self.invalidate();
    }

    pub(super) fn generation_mutation_completed(&mut self, request: &Value) {
        if self.retry.as_ref() == Some(request) {
            self.retry = None;
            self.retry_service = None;
        }
    }

    pub(super) fn accept_learning(&mut self, request: &Value, data: Value) -> anyhow::Result<bool> {
        let before = self.learning.control.clone();
        self.learning.accept(request, data)?;
        if learning_state::mutation(request) {
            self.generation_mutation_completed(request);
            self.learning_acknowledgment = false;
        }
        let sources_changed =
            learning_state::sources_changed(request) || before != self.learning.control;
        if sources_changed {
            self.revoke_learning_sources();
        }
        Ok(sources_changed)
    }

    pub(super) fn learning_adjudication_request(&self, relation: &str) -> Option<Value> {
        let detail = self.selected.as_ref()?;
        if self.catalog_stale || !detail.skill.head.exists || !detail.skill.head.enabled {
            return None;
        }
        self.learning.adjudication_request(
            json!(detail.skill.target),
            json!(detail.skill.head),
            detail.skill.overlay_base.clone(),
            relation,
        )
    }

    pub(super) fn learning_target_caption(&self) -> Option<String> {
        let detail = self.selected.as_ref()?;
        (!self.catalog_stale).then(|| {
            tr!(
                "deerflow.skill_center.version",
                source = detail.skill.target.source_id,
                name = detail.skill.target.name,
                head = detail.skill.head.version,
                version = detail.skill.head.state_version
            )
        })
    }
}

impl Waku {
    pub(super) fn render_deerflow_skill_pending(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let browser = &state.skill_browser;
        let Some(request) = &browser.retry else {
            return div().into_any_element();
        };
        let unavailable = state.busy() || state.applying() || state.status["running"] != true;
        let learning = learning_state::mutation(request);
        let review = learning_state::review_mutation(request);
        let mut group = df_group(theme).child(df_label(
            crate::i18n::label("deerflow.skill_center.pending"),
            if review {
                tr!(
                    "deerflow.skill_center.manual_receipt",
                    chat = request["session_id"].as_str().unwrap_or(""),
                    action = request["operation"].as_str().unwrap_or(""),
                    conditions = if request["operation"] == "skill.learning.creation_retry.enqueue"
                    {
                        &request["retry"]
                    } else {
                        &request["review"]
                    }
                )
            } else if learning {
                tr!(
                    "deerflow.skill_center.learning_receipt",
                    chat = request["session_id"].as_str().unwrap_or(""),
                    action = request["operation"].as_str().unwrap_or(""),
                    conditions = if request["operation"] == "skill.learning.control.set" {
                        request["control"].to_string()
                    } else {
                        request["expected_state_version"].to_string()
                    }
                )
            } else {
                crate::i18n::label("deerflow.skill_center.retry_hint").to_owned()
            },
            theme,
        ));
        if learning {
            if review {
                let retry = request.clone();
                group = group.child(df_button(
                    "df-learning-review-retry",
                    crate::i18n::label("deerflow.skill_center.retry_manual"),
                    unavailable || !browser.can_begin_at(&retry, &state.status),
                    false,
                    theme,
                    cx,
                    move |this, _, cx| this.deerflow_request("manage", retry.clone(), cx),
                ));
            } else if let Some(query) = browser.learning.reconciliation_request() {
                group = group.child(df_button(
                    "df-learning-reconcile",
                    crate::i18n::label("deerflow.skill_center.check_chat"),
                    unavailable || !browser.can_begin_at(&query, &state.status),
                    false,
                    theme,
                    cx,
                    move |this, _, cx| this.deerflow_request("manage", query.clone(), cx),
                ));
            } else {
                group = group.child(df_label(
                    crate::i18n::label("deerflow.skill_center.boundary_unknown"),
                    crate::i18n::label("deerflow.skill_center.boundary_hint"),
                    theme,
                ));
            }
            if let Some(result) = &browser.learning.reconciliation {
                group = group.child(df_label(
                    crate::i18n::label("deerflow.skill_center.check_state"),
                    result.clone(),
                    theme,
                ));
            }
            group = group.child(df_button(
                "df-learning-end-unresolved",
                if browser.learning_acknowledgment {
                    crate::i18n::label("deerflow.skill_center.confirm_clear")
                } else {
                    crate::i18n::label("deerflow.skill_center.clear")
                },
                unavailable,
                browser.learning_acknowledgment,
                theme,
                cx,
                |this, _, cx| {
                    if this.deerflow_settings.skill_browser.learning_acknowledgment {
                        this.deerflow_settings.skill_browser.abandon_retry();
                        this.deerflow_settings.confirm_manage = None;
                        this.deerflow_settings.notice =
                            Some(crate::i18n::label("deerflow.skill_center.cleared").into());
                    } else {
                        this.deerflow_settings.skill_browser.learning_acknowledgment = true;
                    }
                    cx.notify();
                },
            ));
        } else {
            let retry = request.clone();
            group = group
                .child(df_button(
                    "df-skill-retry",
                    crate::i18n::label("deerflow.skill_center.retry"),
                    unavailable || !browser.can_begin_at(&retry, &state.status),
                    false,
                    theme,
                    cx,
                    move |this, _, cx| this.deerflow_request("manage", retry.clone(), cx),
                ))
                .child(df_button(
                    "df-skill-dismiss-retry",
                    crate::i18n::label("deerflow.skill_center.end_retry"),
                    unavailable,
                    false,
                    theme,
                    cx,
                    |this, _, cx| {
                        this.deerflow_settings.skill_browser.abandon_retry();
                        this.deerflow_queue_skill_center(cx);
                    },
                ));
        }
        group.into_any_element()
    }

    pub(super) fn deerflow_skill_response(
        &mut self,
        request: &Value,
        envelope: Value,
        cx: &mut Context<Self>,
    ) {
        if envelope["ok"] != true {
            self.deerflow_settings.confirm_manage = None;
            let code = envelope["code"].as_str().unwrap_or("");
            self.deerflow_settings
                .skill_browser
                .backend_failed(request, code);
            let missing = request["operation"]
                .as_str()
                .is_some_and(|op| op.starts_with("skill.missing."));
            let learning = learning_state::is_operation(request);
            let message = match code {
                "conflict" if learning => {
                    crate::i18n::label("deerflow.skill_center.learning_changed")
                }
                "permission_denied" if learning => {
                    crate::i18n::label("deerflow.skill_center.learning_unavailable")
                }
                "not_found" if learning => crate::i18n::label("deerflow.skill_center.chat_gone"),
                "conflict" if missing => crate::i18n::label("deerflow.skill_center.report_changed"),
                "permission_denied" if missing => {
                    crate::i18n::label("deerflow.skill_center.task_unavailable")
                }
                "not_found" if missing => crate::i18n::label("deerflow.skill_center.task_gone"),
                "conflict" => crate::i18n::label("deerflow.skill_center.skill_changed"),
                "permission_denied" => crate::i18n::label("deerflow.skill_center.source_changed"),
                "unsupported" | "unsupported_operation" => {
                    crate::i18n::label("deerflow.skill_center.unsupported")
                }
                "not_found" => crate::i18n::label("deerflow.skill_center.gone"),
                "target_content_differs" => {
                    crate::i18n::label("deerflow.skill_center.directory_conflict")
                }
                "source_invalid_or_unavailable" | "source_unavailable" => {
                    crate::i18n::label("deerflow.skill_center.source_unsafe")
                }
                "source_changed_while_reading" => {
                    crate::i18n::label("deerflow.skill_center.files_changed")
                }
                "source_credentials_require_local_handling" => {
                    crate::i18n::label("deerflow.skill_center.credentials")
                }
                _ => envelope["error"]
                    .as_str()
                    .unwrap_or(crate::i18n::label("deerflow.skill_center.operation_failed")),
            };
            self.deerflow_service_error(message, cx);
            return;
        }
        let data = envelope["data"].clone();
        let operation = request["operation"].as_str().unwrap_or("");
        let result = match operation {
            op if op.starts_with("skill.learning.") => {
                let result = self
                    .deerflow_settings
                    .skill_browser
                    .accept_learning(request, data);
                if result.as_ref().is_ok_and(|changed| *changed) {
                    self.deerflow_settings
                        .proposal_diff
                        .update(cx, |input, cx| input.set_content(String::new(), cx));
                }
                result.map(|_| ())
            }
            "skill.discovery.status" | "skill.discovery.list" => self
                .deerflow_settings
                .skill_browser
                .discovery
                .accept(request, data),
            "skill.activity.list" | "skill.activity.get" => {
                let state = &mut self.deerflow_settings;
                let result = state.skill_browser.activity.accept(request, data);
                if result.is_ok() {
                    let diff = state
                        .skill_browser
                        .activity
                        .detail
                        .as_ref()
                        .map(|row| row.diff.clone())
                        .unwrap_or_default();
                    state
                        .proposal_diff
                        .update(cx, |input, cx| input.set_content(diff, cx));
                }
                result
            }
            op if op.starts_with("skill.missing.") => {
                let result = self
                    .deerflow_settings
                    .skill_browser
                    .missing
                    .accept(request, data);
                if result.is_ok() {
                    self.deerflow_settings
                        .skill_browser
                        .generation_mutation_completed(request);
                }
                result
            }
            op if op.starts_with("skill.signals.") || op.starts_with("skill.feedback.") => {
                let result = self
                    .deerflow_settings
                    .skill_browser
                    .feedback
                    .accept(request, data);
                if result.is_ok() {
                    self.deerflow_settings
                        .skill_browser
                        .generation_mutation_completed(request);
                }
                result
            }
            op if op.starts_with("skill.generation.") => {
                let result = self
                    .deerflow_settings
                    .skill_browser
                    .generation
                    .accept(request, data);
                if result.is_ok() {
                    self.deerflow_settings
                        .skill_browser
                        .generation_mutation_completed(request);
                }
                result
            }
            "skill.list" => self
                .deerflow_settings
                .skill_browser
                .accept_catalog(request, data),
            "skill.get"
            | "skill.set_enabled"
            | "skill.delete"
            | "skill.imports.refresh"
            | "skill.export.retry" => self
                .deerflow_settings
                .skill_browser
                .accept_detail(request, data),
            _ => {
                self.deerflow_managed(request, data, cx);
                return;
            }
        };
        if let Err(error) = result {
            self.deerflow_settings
                .skill_browser
                .transport_failed(request);
            self.deerflow_service_error(
                &tr!("deerflow.skill_center.invalid_response", error = error),
                cx,
            );
            return;
        }
        self.deerflow_settings.confirm_manage = None;
        if operation == "skill.activity.list" {
            self.schedule_activity_refresh(cx);
        }
        if matches!(operation, "skill.delete" | "skill.set_enabled") {
            let query = self
                .deerflow_settings
                .skill_browser
                .catalog_refresh_request();
            self.deerflow_settings.skill_center_loads.push_front(query);
        } else if matches!(
            operation,
            "skill.generation.cancel" | "skill.generation.enqueue"
        ) && self.deerflow_settings.skill_center_tab == SkillCenterTab::History
        {
            let query = self.deerflow_settings.skill_browser.activity.first_page();
            self.deerflow_settings.skill_center_loads.push_front(query);
        }
        if operation == "skill.learning.extraction.retry" {
            if let Some(query) = self
                .deerflow_settings
                .skill_browser
                .learning
                .diagnostics_request()
            {
                self.deerflow_settings
                    .skill_center_loads
                    .push_back(json!({"operation":"skill.learning.status"}));
                self.deerflow_settings.skill_center_loads.push_back(query);
            }
        }
        self.deerflow_settings.notice = Some(
            match operation {
                "skill.set_enabled" => crate::i18n::label("deerflow.skill_center.toggled"),
                "skill.delete" => crate::i18n::label("deerflow.skill_center.removed"),
                "skill.imports.refresh" => crate::i18n::label("deerflow.skill_center.checked"),
                "skill.export.retry" => crate::i18n::label("deerflow.skill_center.export_retry"),
                "skill.generation.enqueue" => crate::i18n::label("deerflow.skill_center.queued"),
                "skill.generation.cancel" => crate::i18n::label("deerflow.skill_center.cancelled"),
                "skill.feedback.submit" => {
                    crate::i18n::label("deerflow.skill_center.feedback_done")
                }
                "skill.missing.submit" => crate::i18n::label("deerflow.skill_center.missing_done"),
                "skill.learning.control.set" => {
                    crate::i18n::label("deerflow.skill_center.sharing_updated")
                }
                "skill.learning.episode.start" => {
                    crate::i18n::label("deerflow.skill_center.boundary_done")
                }
                "skill.learning.cancel" => {
                    crate::i18n::label("deerflow.skill_center.learning_cancelled")
                }
                "skill.learning.extraction.retry" => {
                    crate::i18n::label("deerflow.skill_center.retry_extraction")
                }
                _ => return,
            }
            .into(),
        );
    }

    pub(super) fn render_skill_page_nav(
        &self,
        kind: &str,
        nav: &PageNav,
        disabled: bool,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        if nav.request(false).is_none() && nav.request(true).is_none() {
            return div().into_any_element();
        }
        let mut row = div().flex().flex_wrap().items_center().gap(px(6.0)).child(
            div()
                .text_size(sp(12.0))
                .text_color(theme.text_secondary)
                .child(tr!("deerflow.skills.page", page = nav.page_number())),
        );
        for (next, label) in [
            (false, crate::i18n::label("common.previous_page")),
            (true, crate::i18n::label("common.next_page")),
        ] {
            let request = nav.request(next);
            row = row.child(df_button(
                SharedString::from(format!("df-page-{kind}-{next}")),
                label,
                disabled || request.is_none(),
                false,
                theme,
                cx,
                move |this, _, cx| {
                    if let Some(request) = &request {
                        this.deerflow_request("manage", request.clone(), cx);
                    }
                },
            ));
        }
        row.into_any_element()
    }
}

#[cfg(test)]
#[path = "skills_learning_tests.rs"]
mod learning_transport_tests;

fn text(value: &Value) -> String {
    value.as_str().unwrap_or("—").to_owned()
}

fn status_label(value: &Value) -> &str {
    match value.as_str().unwrap_or("") {
        "unchanged" => crate::i18n::label("deerflow.skill_center.unchanged"),
        "changed" => crate::i18n::label("deerflow.skill_center.modified"),
        "missing" => crate::i18n::label("deerflow.skill_center.missing"),
        "invalid" => crate::i18n::label("deerflow.skill_center.invalid"),
        "unavailable" => crate::i18n::label("deerflow.skill_center.unreadable"),
        "pending" => crate::i18n::label("deerflow.skill_center.pending_sync"),
        "synced" => crate::i18n::label("deerflow.skill_center.synced"),
        "failed" => crate::i18n::label("deerflow.skill_center.sync_failed"),
        _ => crate::i18n::label("deerflow.channels.unknown_status"),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn deerflow_generation_transport_failure_retains_original_mutation() {
        for request in [
            json!({"operation":"skill.generation.enqueue","target":{"source_id":"project"},"request_key":"stable-key","reason":"original intent","expected_head":{"state_version":0}}),
            json!({"operation":"skill.generation.cancel","job_id":"smj_one","expected_state_version":7}),
            json!({"operation":"skill.missing.submit","session_id":"native-session","run_id":"root-run","expected_report_version":0,"request_key":"stable-key","kind":"missing_skill","summary":"Need a reusable workflow"}),
        ] {
            let mut browser = SkillBrowser::default();
            browser.begin(&request);
            browser.transport_failed(&request);
            assert!(browser.mutations_pending());
            assert!(browser.can_begin(&request));
            let mut changed = request.clone();
            changed["request_key"] = json!("new-key");
            assert!(!browser.can_begin(&changed));
            assert!(
                browser.can_begin(&json!({"operation":"skill.generation.get","job_id":"smj_one"}))
            );
            browser.generation_mutation_completed(&json!({"operation":"skill.generation.status"}));
            assert_eq!(browser.retry.as_ref(), Some(&request));
            browser.generation_mutation_completed(&request);
            assert!(!browser.mutations_pending());
            browser.begin(&request);
            browser.backend_failed(&request, "resource_limit");
            assert!(!browser.mutations_pending());
        }
    }

    fn skill() -> Value {
        json!({
            "target":{"source_id":"project","source_identity":"a".repeat(64),"name":"research","scope":"global"},
            "head":{"version":"b".repeat(64),"state_version":2,"exists":true,"enabled":true,"managed":false},
            "record":{"description":"Research sources","enabled":true},
            "builtin":true,"managed_source":false,"can_refresh_import":false
        })
    }

    #[test]
    fn skill_lists_recent_first_catalog_refresh_uses_install_time() {
        let mut old = skill();
        old["target"]["name"] = json!("old");
        old["record"]["installedAt"] = json!("2026-10-29T08:00:00Z");
        let mut recent = skill();
        recent["target"]["name"] = json!("recent");
        recent["record"]["installedAt"] = json!("2026-10-30T08:00:00Z");
        let mut unknown = skill();
        unknown["target"]["name"] = json!("unknown");
        let mut browser = SkillBrowser::default();
        browser
            .accept_catalog(
                &catalog_request("", ""),
                json!({"skills":[unknown,old,recent],"sources":[],"catalog_version":3}),
            )
            .unwrap();
        assert_eq!(
            browser
                .catalog
                .as_ref()
                .unwrap()
                .skills
                .iter()
                .map(|skill| skill.target.name.as_str())
                .collect::<Vec<_>>(),
            ["recent", "old", "unknown"]
        );
        old["record"]["installedAt"] = json!("2026-10-31T08:00:00Z");
        browser
            .accept_detail(
                &json!({"operation":"skill.get","target":old["target"]}),
                json!({"skill":old,"catalog_version":3}),
            )
            .unwrap();
        assert_eq!(
            browser.catalog.as_ref().unwrap().skills[0].target.name,
            "old"
        );
    }

    #[test]
    fn direct_skill_delete_removes_the_row_and_retries_the_same_request() {
        let mut browser = SkillBrowser::default();
        let entry = skill();
        let query = catalog_request("current", "res");
        browser
            .accept_catalog(
                &query,
                json!({"skills":[entry],"sources":[],"catalog_version":3,"next_cursor":"after"}),
            )
            .unwrap();
        let next = browser.catalog_nav.request(true).unwrap();
        browser
            .accept_catalog(
                &next,
                json!({"skills":[entry],"sources":[],"catalog_version":3}),
            )
            .unwrap();
        let parsed: CatalogSkill = serde_json::from_value(entry.clone()).unwrap();
        let request = parsed.delete_request();
        assert_eq!(request["operation"], "skill.delete");
        assert_eq!(request["target"], entry["target"]);
        assert_eq!(request["expected_head"], entry["head"]);
        browser.begin(&request);
        browser.transport_failed(&request);
        assert!(browser.is_original_retry(&request));
        assert!(!browser.can_begin(&parsed.delete_request()));
        let applied =
            json!({"version":"","state_version":3,"exists":false,"enabled":false,"managed":true});
        let mut removed = entry.clone();
        removed["head"] = applied.clone();
        removed["record"] = Value::Null;
        // A missing or forged mutation receipt must not remove the row.
        assert!(
            browser
                .accept_detail(&request, json!({"skill":removed,"catalog_version":4}))
                .is_err()
        );
        assert_eq!(browser.catalog.as_ref().unwrap().skills.len(), 1);
        browser
            .accept_detail(
                &request,
                json!({"skill":removed,"catalog_version":4,"applied_head":applied,"replayed":true}),
            )
            .unwrap();
        assert!(browser.catalog.as_ref().unwrap().skills.is_empty());
        assert!(browser.selected.is_none());
        assert!(!browser.mutations_pending());
        assert!(browser.catalog_stale);
        assert_eq!(browser.catalog_refresh_request(), query);
    }

    #[test]
    fn direct_skill_delete_replay_does_not_hide_a_later_installation() {
        let mut browser = SkillBrowser::default();
        let mut entry = skill();
        let query = catalog_request("current", "");
        browser
            .accept_catalog(
                &query,
                json!({"skills":[entry],"sources":[],"catalog_version":3}),
            )
            .unwrap();
        let parsed: CatalogSkill = serde_json::from_value(entry.clone()).unwrap();
        let request = parsed.delete_request();
        entry["head"]["state_version"] = json!(4);
        entry["head"]["managed"] = json!(true);
        let applied =
            json!({"version":"","state_version":3,"exists":false,"enabled":false,"managed":true});
        browser
            .accept_detail(
                &request,
                json!({"skill":entry,"catalog_version":5,"applied_head":applied,"replayed":true}),
            )
            .unwrap();
        assert_eq!(browser.catalog.as_ref().unwrap().skills.len(), 1);
        assert!(browser.selected.as_ref().unwrap().skill.head.exists);
    }

    #[test]
    fn catalog_partial_name_search_excludes_deleted_history_and_keeps_pagination() {
        let current = catalog_request("", "");
        assert_eq!(
            current,
            json!({"operation":"skill.list","status":"current","limit":20})
        );
        assert_eq!(catalog_request("current", ""), current);
        assert_eq!(catalog_request("", " \t\n "), current);
        for search in ["inst", "insta", "INST", "box-exec"] {
            let request = catalog_request("", &format!(" {search} "));
            assert_eq!(request["status"], "current");
            assert_eq!(request["name_contains"], search);
            assert!(request.get("name").is_none());
        }
        for status in ["current", "enabled", "disabled"] {
            let request = catalog_request(status, "inst");
            let mut nav = PageNav::default();
            nav.accept(&request, "next", "cursor").unwrap();
            let next = nav.request(true).unwrap();
            assert_eq!(next["status"], status);
            assert_eq!(next["name_contains"], "inst");
            nav.accept(&next, "", "cursor").unwrap();
            assert_eq!(nav.request(false).unwrap(), request);
            let mut wrong_search = next.clone();
            wrong_search["name_contains"] = json!("other");
            assert!(nav.accept(&wrong_search, "", "cursor").is_err());
            let fresh_search = catalog_request(status, "box");
            nav.accept(&fresh_search, "", "cursor").unwrap();
            assert_eq!(nav.page_number(), 1);
            assert!(nav.request(false).is_none());
        }
    }

    #[test]
    fn navigation_keeps_pages_bounded_and_filters_bound() {
        let first = json!({"operation":"skill.list","status":"disabled","limit":20});
        let mut nav = PageNav::default();
        nav.accept(&first, "next-one", "cursor").unwrap();
        assert!(nav.request(false).is_none());
        let second = nav.request(true).unwrap();
        assert_eq!(second["status"], "disabled");
        nav.accept(&second, "next-two", "cursor").unwrap();
        let third = nav.request(true).unwrap();
        nav.accept(&third, "", "cursor").unwrap();
        assert!(nav.request(true).is_none());
        assert_eq!(nav.request(false).unwrap(), second);
        nav.accept(&second, "next-two", "cursor").unwrap();
        assert_eq!(nav.request(false).unwrap(), first);
        let mut wrong_filter = third.clone();
        wrong_filter["status"] = json!("enabled");
        assert!(nav.accept(&wrong_filter, "", "cursor").is_err());
        assert_eq!(nav.request(false).unwrap(), first);
        nav.accept(&first, "next-one", "cursor").unwrap();
        assert!(nav.request(false).is_none());
    }

    #[test]
    fn catalog_requires_full_state_and_rejects_rebound_detail() {
        let mut browser = SkillBrowser::default();
        let entry = skill();
        let list = json!({"operation":"skill.list","limit":20});
        browser
            .accept_catalog(
                &list,
                json!({"skills":[entry.clone()],"sources":[],"catalog_version":3}),
            )
            .unwrap();
        let get = json!({"operation":"skill.get","target":entry["target"]});
        browser
            .accept_detail(&get, json!({"skill":entry.clone(),"catalog_version":3}))
            .unwrap();
        let mut rebound = entry.clone();
        rebound["target"]["source_identity"] = json!("c".repeat(64));
        assert!(
            browser
                .accept_detail(&get, json!({"skill":rebound,"catalog_version":3}))
                .is_err()
        );
        for key in ["state_version", "enabled", "managed"] {
            let mut incomplete = entry.clone();
            incomplete["head"].as_object_mut().unwrap().remove(key);
            assert!(
                browser
                    .accept_catalog(
                        &list,
                        json!({"skills":[incomplete],"sources":[],"catalog_version":3})
                    )
                    .is_err()
            );
        }
        let overflow = vec![entry; PAGE_SIZE + 1];
        assert!(
            browser
                .accept_catalog(
                    &list,
                    json!({"skills":overflow,"sources":[],"catalog_version":3})
                )
                .is_err()
        );
        assert_eq!(browser.catalog.as_ref().unwrap().skills.len(), 1);
        assert_eq!(browser.catalog.as_ref().unwrap().catalog_version, 3);
    }

    #[test]
    fn interrupted_mutation_keeps_original_key_and_applied_head() {
        let mut browser = SkillBrowser::default();
        let mut entry = skill();
        let parsed: CatalogSkill = serde_json::from_value(entry.clone()).unwrap();
        let request = parsed.enable_request();
        assert_eq!(request["target"], entry["target"]);
        assert_eq!(request["expected_head"], entry["head"]);
        browser.begin(&request);
        browser.transport_failed(&request);
        assert_eq!(browser.retry.as_ref(), Some(&request));
        assert!(browser.can_begin(&request));
        let mut different = request.clone();
        different["request_key"] = json!("different-request");
        assert!(!browser.can_begin(&different));
        let read = json!({"operation":"skill.list","limit":20});
        assert!(browser.can_begin(&read));
        browser.backend_failed(&read, "conflict");
        assert_eq!(browser.retry.as_ref(), Some(&request));
        entry["head"]["managed"] = json!(true);
        entry["head"]["enabled"] = json!(false);
        entry["head"]["state_version"] = json!(3);
        let applied = entry["head"].clone();
        // A later operator already changed the current skill. Replaying must
        // report that current state while retaining the original applied head.
        entry["head"]["enabled"] = json!(true);
        entry["head"]["state_version"] = json!(4);
        assert!(
            browser
                .accept_detail(&request, json!({"skill":entry,"catalog_version":5}))
                .is_err()
        );
        assert!(browser.mutations_pending());
        browser
            .accept_detail(
                &request,
                json!({"skill":entry,"catalog_version":5,"applied_head":applied,"replayed":true}),
            )
            .unwrap();
        assert!(!browser.mutations_pending());
        assert!(browser.selected.as_ref().unwrap().skill.head.enabled);
        assert_eq!(
            browser.selected.as_ref().unwrap().skill.head.state_version,
            4
        );
    }

    #[test]
    fn exporter_refresh_does_not_expire_catalog_but_head_change_does() {
        let mut browser = SkillBrowser::default();
        let mut entry = skill();
        entry["head"]["managed"] = json!(true);
        entry["export"] = json!({"target":entry["target"],"head":entry["head"],"status":"pending","stateToken":"c".repeat(64)});
        browser.accept_catalog(&json!({"operation":"skill.list","limit":20}), json!({"skills":[entry.clone()],"sources":[],"catalog_version":5,"next_cursor":"next"})).unwrap();
        entry["export"]["stateToken"] = json!("d".repeat(64));
        entry["export"]["status"] = json!("synced");
        let get = json!({"operation":"skill.get","target":entry["target"]});
        browser
            .accept_detail(&get, json!({"skill":entry.clone(),"catalog_version":5}))
            .unwrap();
        assert!(!browser.catalog_stale);
        let retry = browser.selected.as_ref().unwrap().skill.export_request();
        assert_eq!(
            retry["expected_export_token"],
            entry["export"]["stateToken"]
        );
        entry["head"]["state_version"] = json!(4);
        entry["export"]["head"] = entry["head"].clone();
        browser
            .accept_detail(&get, json!({"skill":entry,"catalog_version":6}))
            .unwrap();
        assert!(browser.catalog_stale);
        browser.invalidate();
        assert!(browser.selected.is_none());
    }

    #[test]
    fn missing_retry_stays_bound_to_original_service_store() {
        let mut browser = SkillBrowser::default();
        let status = json!({"config_path":"C:/bundle-a/config.yaml", "user_data":"C:/bundle-a/user-data", "applied_generation":8});
        let original = json!({"operation":"skill.missing.submit", "session_id":"session-a", "run_id":"run-a", "expected_report_version":0, "request_key":"stable-key", "kind":"missing_skill", "summary":"Missing export capability"});
        // Install an already-sent operation to isolate shared transport state;
        // fresh report authority is covered by MissingBrowser's own tests.
        assert!(!browser.can_begin_at(&original, &status));
        browser.begin_at(&original, &status);
        browser.transport_failed(&original);
        assert!(browser.is_original_retry(&original));
        assert!(browser.can_begin_at(&original, &status));

        let mut new_request = original.clone();
        new_request["request_key"] = json!("new-key");
        assert!(!browser.can_begin_at(&new_request, &status));
        for field in ["config_path", "user_data"] {
            let mut another_store = status.clone();
            another_store[field] = json!("C:/bundle-b/another-path");
            assert!(!browser.can_begin_at(&original, &another_store));
            let read =
                json!({"operation":"skill.missing.targets", "session_id":"session-b", "limit":20});
            assert!(browser.can_begin_at(&read, &another_store));
            browser.begin_at(&read, &another_store);
            assert_eq!(browser.retry.as_ref(), Some(&original));
            assert_eq!(browser.retry_service, Some(service_identity(&status)));
        }
    }

    #[test]
    fn service_restart_preserves_original_retry_and_completion_clears_binding() {
        let mut browser = SkillBrowser::default();
        let original = json!({"operation":"skill.missing.submit", "session_id":"session-a", "run_id":"run-a", "expected_report_version":0, "request_key":"stable-key", "kind":"missing_skill", "summary":"Missing export capability"});
        let initial = json!({"config_path":"C:/bundle/config.yaml", "user_data":"C:/bundle/user-data", "applied_generation":8});
        browser.begin_at(&original, &initial);
        browser.transport_failed(&original);
        for generation in [0, 9] {
            let mut restarted = initial.clone();
            restarted["applied_generation"] = json!(generation);
            browser.invalidate();
            assert!(browser.can_begin_at(&original, &restarted));
            browser.begin_at(&original, &restarted);
            assert_eq!(browser.retry.as_ref(), Some(&original));
            assert_eq!(browser.retry_service, Some(service_identity(&initial)));
        }
        let read =
            json!({"operation":"skill.missing.get", "session_id":"session-a", "run_id":"run-a"});
        browser.generation_mutation_completed(&read);
        assert!(browser.mutations_pending());
        assert!(browser.retry_service.is_some());
        browser.generation_mutation_completed(&original);
        assert!(!browser.mutations_pending());
        assert!(browser.retry_service.is_none());
    }

    #[test]
    fn definitive_missing_failure_or_abandon_releases_service_binding() {
        let original = json!({"operation":"skill.missing.submit", "session_id":"session-a", "run_id":"run-a", "expected_report_version":0, "request_key":"stable-key", "kind":"missing_skill", "summary":"Missing export capability"});
        let next_mutation = json!({"operation":"skill.generation.cancel", "job_id":"smj-next", "expected_state_version":1});
        let first_store =
            json!({"config_path":"C:/first/config.yaml", "user_data":"C:/first/user-data"});
        let second_store =
            json!({"config_path":"C:/second/config.yaml", "user_data":"C:/second/user-data"});
        for code in [
            "conflict",
            "permission_denied",
            "not_found",
            "invalid_request",
            "unsupported",
            "unsupported_operation",
            "validation_failed",
            "resource_limit",
        ] {
            let mut browser = SkillBrowser::default();
            browser.begin_at(&original, &first_store);
            browser.backend_failed(&original, code);
            assert!(!browser.mutations_pending(), "{code}");
            assert!(browser.retry_service.is_none(), "{code}");
            assert!(!browser.can_begin_at(&original, &second_store), "{code}");
            assert!(
                browser.can_begin_at(&next_mutation, &second_store),
                "{code}"
            );
        }

        let mut browser = SkillBrowser::default();
        browser.begin_at(&original, &first_store);
        browser.backend_failed(&original, "internal_error");
        let read =
            json!({"operation":"skill.missing.get", "session_id":"session-a", "run_id":"run-a"});
        browser.backend_failed(&read, "conflict");
        assert_eq!(browser.retry.as_ref(), Some(&original));
        assert_eq!(browser.retry_service, Some(service_identity(&first_store)));
        assert!(!browser.can_begin_at(&original, &second_store));
        browser.abandon_retry();
        assert!(!browser.mutations_pending());
        assert!(browser.retry_service.is_none());
        assert!(!browser.can_begin_at(&original, &second_store));
        assert!(browser.can_begin_at(&next_mutation, &second_store));
    }
}
