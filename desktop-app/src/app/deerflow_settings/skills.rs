//! Cached projections and bounded pages for the Go skill management service.
//! All requests use the parent's background executor and generation guard.
pub(super) use super::skills_contract::{Head, PageNav, Target, digest};
use super::skills_contract::{first_timestamp, sort_recent_first};
use super::*;
use serde::Deserialize;

pub(super) const PAGE_SIZE: usize = 20;

pub(super) fn skill_center_load_requests(
    tab: presentation::SkillCenterTab,
    session: Option<&str>,
) -> std::collections::VecDeque<Value> {
    use presentation::SkillCenterTab;
    let mut requests =
        std::collections::VecDeque::from([json!({"operation":"skill.auto_patch.status"})]);
    if tab == SkillCenterTab::History {
        requests.push_back(json!({"operation":"skill.learning.status"}));
        if let Some(session) = session {
            // A first or changed consent response invalidates derived views.
            // Read it before loading the discovery, generation and history
            // snapshots, so that fresh results survive the complete refresh.
            requests.push_back(json!({
                "operation":"skill.learning.control.get", "session_id":session
            }));
            requests.push_back(learning_diagnostics::request(session));
        }
        requests.extend([
            json!({"operation":"skill.discovery.status"}),
            json!({"operation":"skill.generation.status"}),
            json!({"operation":"proposal.history","limit":PAGE_SIZE}),
            json!({"operation":"skill.auto_patch.list","limit":PAGE_SIZE}),
        ]);
    } else if tab == SkillCenterTab::Catalog {
        requests.push_back(catalog_request("", ""));
    } else if tab == SkillCenterTab::Review {
        requests.push_back(json!({"operation":"proposal.list","status":"pending_review","needs_attention":true,"limit":PAGE_SIZE}));
    }
    requests
}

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
    pub(super) behavior: Option<behavior::BehaviorView>,
    pub(super) behavior_inspector: behavior_inspector::BehaviorInspector,
    pub(super) generation: generation::GenerationBrowser,
    pub(super) auto_patch: auto_patch::AutoPatchBrowser,
    pub(super) discovery: discovery::DiscoveryBrowser,
    pub(super) feedback: feedback::FeedbackBrowser,
    pub(super) missing: missing::MissingBrowser,
    pub(super) learning: learning_state::LearningBrowser,
    catalog: Option<CatalogPage>,
    catalog_nav: PageNav,
    selected: Option<CatalogDetail>,
    pub(super) catalog_stale: bool,
    pub(super) review_stale: bool,
    pub(super) proposal_list_stale: bool,
    pub(super) history_list_stale: bool,
    pub(super) source_review_feedback: Option<(String, String)>,
    pub(super) proposal_nav: PageNav,
    pub(super) history_nav: PageNav,
    retry: Option<Value>,
    retry_service: Option<Value>,
    rollback: Option<Value>,
    learning_acknowledgment: bool,
}

pub(super) fn is_skill_operation(request: &Value) -> bool {
    request["operation"]
        .as_str()
        .is_some_and(|op| op.starts_with("skill.") || op.starts_with("proposal."))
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
                    | "proposal.approve"
                    | "proposal.reject"
                    | "proposal.rollback"
                    | "proposal.source_review"
                    | "proposal.review_retry"
                    | "proposal.publish_retry"
            )
        )
}

impl SkillBrowser {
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
        if request["operation"] == "proposal.source_review" {
            self.source_review_feedback = None;
        }
        self.behavior_inspector.begin(request);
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
        self.record_source_review_failure(request, "transport_unknown");
        if mutation(request) {
            self.retry = Some(request.clone());
        }
        self.invalidate();
    }

    fn revoke_learning_sources(&mut self) {
        self.generation.invalidate_learning_sources();
        self.discovery.invalidate();
        self.behavior = None;
        self.behavior_inspector.invalidate();
        self.review_stale = true;
        self.proposal_list_stale = true;
        self.history_list_stale = true;
    }

    pub(super) fn invalidate(&mut self) {
        self.behavior = None;
        self.behavior_inspector.invalidate();
        self.generation.invalidate();
        self.auto_patch.invalidate();
        self.discovery.invalidate();
        self.feedback.invalidate();
        self.missing.invalidate();
        self.learning.invalidate();
        self.learning_acknowledgment = false;
        self.catalog_stale = true;
        self.review_stale = true;
        self.proposal_list_stale = true;
        self.history_list_stale = true;
        self.selected = None;
        self.rollback = None;
        if self.learning.pending_sources_changed() {
            self.revoke_learning_sources();
        }
    }

    fn backend_failed(&mut self, request: &Value, code: &str) {
        self.record_source_review_failure(request, code);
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
        let show_deleted = self
            .catalog_nav
            .current_request()
            .is_some_and(|query| query["status"] == "deleted");
        if let Some(page) = self.catalog.as_mut() {
            if page.catalog_version != detail.catalog_version {
                self.catalog_stale = true;
            }
            if removed && !show_deleted {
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
        self.selected = if removed { None } else { Some(detail) };
        if self.retry.as_ref() == Some(request) {
            self.retry = None;
            self.retry_service = None;
        }
        Ok(())
    }

    pub(super) fn mutations_pending(&self) -> bool {
        self.retry.is_some()
    }

    fn record_source_review_failure(&mut self, request: &Value, code: &str) {
        if request["operation"] == "proposal.source_review" {
            if let Some(id) = request["proposal_id"].as_str() {
                self.source_review_feedback = Some((id.to_owned(), code.to_owned()));
            }
        }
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

    pub(super) fn accept_review_page(
        &mut self,
        request: &Value,
        data: &Value,
    ) -> anyhow::Result<Vec<Value>> {
        let history = request["operation"] == "proposal.history";
        let rows = data[if history { "revisions" } else { "proposals" }]
            .as_array()
            .ok_or_else(|| {
                anyhow::anyhow!(crate::i18n::label("deerflow.skill_center.missing_items"))
            })?;
        anyhow::ensure!(
            rows.len() <= PAGE_SIZE,
            crate::i18n::label("deerflow.skill_center.page_limit")
        );
        for row in rows {
            let target: Target = serde_json::from_value(row["target"].clone())?;
            anyhow::ensure!(
                !target.name.is_empty() && digest(&target.source_identity),
                crate::i18n::label("deerflow.skill_center.source_invalid")
            );
            if history {
                anyhow::ensure!(
                    row["version"].as_u64().is_some_and(|v| v > 0),
                    crate::i18n::label("deerflow.skill_center.revision_invalid")
                );
            } else {
                if !row["disposition"].is_null() {
                    anyhow::ensure!(
                        row["disposition"]["needs_attention"].is_boolean()
                            && row["disposition"]["reason"]
                                .as_str()
                                .is_some_and(|r| !r.is_empty() && r.len() <= 128),
                        crate::i18n::label("deerflow.skill_center.candidate_invalid")
                    );
                }
                anyhow::ensure!(
                    row["id"].as_str().is_some_and(|v| !v.is_empty())
                        && row["state_version"].as_u64().is_some_and(|v| v > 0),
                    crate::i18n::label("deerflow.skill_center.proposal_invalid")
                );
            }
        }
        let (nav, next, field) = if history {
            (
                &mut self.history_nav,
                &data["revision_next_cursor"],
                "revision_cursor",
            )
        } else {
            (&mut self.proposal_nav, &data["next_cursor"], "cursor")
        };
        nav.accept(request, next.as_str().unwrap_or(""), field)?;
        if history {
            self.history_list_stale = false;
        } else {
            self.proposal_list_stale = false;
        }
        let mut rows = rows.clone();
        sort_recent_first(&mut rows, |row| {
            if history {
                first_timestamp([&row["created_at"]])
            } else {
                first_timestamp([&row["updated_at"], &row["created_at"]])
            }
        });
        Ok(rows)
    }

    pub(super) fn normalize_proposal_list(&self, request: &mut Value) {
        if request["operation"] == "proposal.list" && self.auto_patch.needs_attention.is_none() {
            if let Some(fields) = request.as_object_mut() {
                fields.remove("needs_attention");
            }
        }
    }

    pub(super) fn review_refresh_requests(&self, request: &Value, show_more: bool) -> [Value; 2] {
        // Completing a mutation invalidates the attention count and capability.
        // Reload status before normalizing a list request, or its cursor-bound
        // attention filter would be removed as though this were an older host.
        [
            json!({"operation":"skill.auto_patch.status"}),
            self.review_refresh_request(request, show_more),
        ]
    }

    fn review_refresh_request(&self, request: &Value, show_more: bool) -> Value {
        if request["operation"] == "proposal.rollback" {
            return self
                .history_nav
                .current_request()
                .unwrap_or_else(|| json!({"operation":"proposal.history","limit":PAGE_SIZE}));
        }
        self.proposal_nav.current_request().unwrap_or_else(|| {
            if show_more {
                json!({"operation":"proposal.list","limit":PAGE_SIZE})
            } else {
                json!({"operation":"proposal.list","status":"pending_review","needs_attention":true,"limit":PAGE_SIZE})
            }
        })
    }

    pub(super) fn complete_mutation(&mut self, request: &Value) {
        self.invalidate();
        if self.retry.as_ref() == Some(request) {
            self.retry = None;
            self.retry_service = None;
        }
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

pub(super) fn proposal_disposition_label(proposal: &Value) -> &str {
    match proposal["publication"]["state"].as_str() {
        Some("blocked") => return crate::i18n::label("deerflow.skill_center.approved_blocked"),
        Some("approved_pending") => {
            return crate::i18n::label("deerflow.skill_center.approved_pending");
        }
        Some("needs_reconciliation" | "publishing") => {
            return crate::i18n::label("deerflow.skill_center.approved_resume");
        }
        Some("published") => return crate::i18n::label("deerflow.skill_center.published"),
        _ => {}
    }
    match proposal["status"].as_str() {
        Some("stale") => return crate::i18n::label("deerflow.skill_center.conflict"),
        Some("failed") => return crate::i18n::label("deerflow.skill_center.failed"),
        Some("rejected") => return crate::i18n::label("deerflow.skill_center.rejected"),
        _ => {}
    }
    if proposal["publication_policy"] == "security_only" {
        return match proposal["status"].as_str() {
            Some("validating") => crate::i18n::label("deerflow.skill_center.reviewing"),
            Some("pending_review" | "publishing") => {
                crate::i18n::label("deerflow.skill_center.publishing")
            }
            Some("published") => crate::i18n::label("deerflow.skill_center.published"),
            _ => crate::i18n::label("deerflow.skill_center.waiting_host"),
        };
    }
    match proposal["disposition"]["reason"].as_str() {
        Some("waiting_evidence") => crate::i18n::label("deerflow.skill_center.waiting_evidence"),
        Some("automatic_checks") => crate::i18n::label("deerflow.skill_center.checking"),
        Some("waiting_observation") => crate::i18n::label("deerflow.skill_center.observing"),
        Some("waiting_quota") => crate::i18n::label("deerflow.skill_center.waiting_quota"),
        Some("learning_authorization_required") => {
            crate::i18n::label("deerflow.skill_center.experience_permission")
        }
        Some("blocked_scope_or_coverage") => {
            crate::i18n::label("deerflow.skill_center.scope_confirmation")
        }
        Some("script_package_requires_review") => {
            crate::i18n::label("deerflow.skill_center.script_confirmation")
        }
        Some("improvement_not_proven") => crate::i18n::label("deerflow.skill_center.improvement"),
        Some("change_size_exceeded") => crate::i18n::label("deerflow.skill_center.change_size"),
        Some("configuration_requires_review") => {
            crate::i18n::label("deerflow.skill_center.configuration_changed")
        }
        Some("source_authorization_required") => {
            crate::i18n::label("deerflow.skill_center.confirm_source")
        }
        Some("validation_requires_review") => {
            crate::i18n::label("deerflow.skill_center.validation")
        }
        Some("manual_review") => crate::i18n::label("deerflow.skill_center.manual"),
        Some(_) => crate::i18n::label("deerflow.skill_center.verify_evidence"),
        None => crate::i18n::label("deerflow.skill_center.unclassified"),
    }
}

pub(super) fn validate_proposal(
    request: &Value,
    proposal: &Value,
) -> anyhow::Result<Option<behavior::BehaviorView>> {
    let target: Target = serde_json::from_value(proposal["target"].clone())?;
    let _: Head = serde_json::from_value(proposal["base"].clone())?;
    let _: Head = serde_json::from_value(proposal["current_head"].clone())?;
    anyhow::ensure!(
        proposal["id"] == request["proposal_id"]
            && proposal["state_version"].as_u64().is_some_and(|v| v > 0)
            && digest(&target.source_identity),
        crate::i18n::label("deerflow.skill_center.missing_version")
    );
    behavior::BehaviorView::parse(proposal)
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
            }, theme));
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
                }));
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
                        this.deerflow_request("manage", catalog_request("", ""), cx);
                    },
                ));
        }
        group.into_any_element()
    }

    pub(super) fn deerflow_prepare_skill_rollback(
        &mut self,
        revision: Value,
        cx: &mut Context<Self>,
    ) {
        if self.deerflow_settings.busy() || self.deerflow_settings.skill_browser.mutations_pending()
        {
            return;
        }
        let target = revision["target"].clone();
        self.deerflow_settings.confirm_manage = None;
        self.deerflow_settings.skill_browser.rollback = Some(revision);
        self.deerflow_request(
            "manage",
            json!({"operation":"skill.get","target":target}),
            cx,
        );
    }

    pub(super) fn render_deerflow_skill_evaluation(
        &self,
        proposal: &Value,
        theme: Theme,
    ) -> AnyElement {
        let evaluation = &proposal["evaluation"];
        let security_only = proposal["publication_policy"] == "security_only";
        let check = |value: &Value| match value.as_str().unwrap_or("") {
            "passed" => crate::i18n::label("deerflow.probe.passed"),
            "failed" => crate::i18n::label("deerflow.probe.failed"),
            "not_run" => crate::i18n::label("deerflow.receipts.not_executed"),
            "unavailable" => crate::i18n::label("deerflow.skill_center.incomplete"),
            _ => crate::i18n::label("deerflow.skill_center.unfinished"),
        };
        let mut group = div()
            .flex()
            .flex_col()
            .gap(px(6.0))
            .child(df_label(
                crate::i18n::label("deerflow.skill_center.proposal_status"),
                tr!(
                    "deerflow.skill_center.updated",
                    status = text(&proposal["status"]),
                    version = proposal["state_version"],
                    time = text(&proposal["updated_at"])
                ),
                theme,
            ))
            .child(df_label(
                if security_only {
                    crate::i18n::label("deerflow.skill_center.safety")
                } else {
                    crate::i18n::label("deerflow.skill_center.past_report")
                },
                if security_only {
                    format!(
                        "{} · {}",
                        check(&evaluation["security"]),
                        text(&evaluation["validator_version"])
                    )
                } else {
                    tr!(
                        "deerflow.skill_center.checks",
                        content = check(&evaluation["security"]),
                        behavior = check(&evaluation["behavior"]),
                        version = text(&evaluation["validator_version"])
                    )
                },
                theme,
            ));
        if let Some(reviewer) = proposal["reviewed_by"].as_str().filter(|s| !s.is_empty()) {
            group = group.child(df_label(
                crate::i18n::label("deerflow.skill_center.review_history"),
                format!(
                    "{reviewer} · {}\n{}",
                    text(&proposal["reviewed_at"]),
                    text(&proposal["review_note"])
                ),
                theme,
            ));
        }
        if proposal["script_review_required"] == true {
            group = group.child(df_label(
                crate::i18n::label("deerflow.skill_center.scripts_pending"),
                crate::i18n::label("deerflow.skill_center.scripts_hint"),
                theme,
            ));
        }
        if proposal["validation_failure"].is_object() {
            let failure = &proposal["validation_failure"];
            group = group.child(df_label(
                crate::i18n::label("deerflow.skill_center.review_failure"),
                tr!(
                    "deerflow.skill_center.failure_detail",
                    stage = text(&failure["stage"]),
                    reason = text(&failure["code"]),
                    detail = text(&failure["detail_code"]),
                    bytes = failure["response_bytes"]
                ),
                theme,
            ));
        }
        group = group.child(df_label(
            crate::i18n::label("deerflow.skill_center.versions"),
            tr!(
                "deerflow.skill_center.comparison",
                base = text(&proposal["base"]["version"]),
                candidate = text(&proposal["candidate_sha256"])
            ),
            theme,
        ));
        if let Some(overlay) = proposal["overlay_base"]["version"].as_str() {
            group = group.child(df_label(
                crate::i18n::label("deerflow.skill_center.builtin_source"),
                overlay.to_owned(),
                theme,
            ));
        }
        if let Some(checks) = evaluation["model_checks"].as_array() {
            for model in checks.iter().take(16) {
                group = group.child(df_label(
                    format!(
                        "{} · {} / {} · {}",
                        text(&model["stage"]),
                        text(&model["provider"]),
                        text(&model["model"]),
                        if model["passed"] == true {
                            crate::i18n::label("deerflow.probe.passed")
                        } else {
                            crate::i18n::label("deerflow.probe.failed")
                        }
                    ),
                    tr!(
                        "deerflow.skill_center.usage",
                        details = text(&model["reason"]),
                        input = model["input_tokens"],
                        output = model["output_tokens"],
                        estimate = if model["usage_estimated"] == true {
                            crate::i18n::label("deerflow.tasks.estimated")
                        } else {
                            ""
                        }
                    ),
                    theme,
                ));
            }
        }
        if let Some(evidence) = evaluation["evidence"].as_array() {
            for item in evidence.iter().take(32) {
                group = group.child(df_label(
                    crate::i18n::label("deerflow.skill_center.evidence"),
                    text(item),
                    theme,
                ));
            }
        }
        if let Some(behavior) = self
            .deerflow_settings
            .skill_browser
            .behavior
            .as_ref()
            .filter(|behavior| behavior.matches(proposal))
        {
            group = group.child(behavior.render(theme));
        } else if evaluation["behavior_report"].is_object() {
            group = group.child(df_label(
                crate::i18n::label("deerflow.skill_center.refresh_report"),
                crate::i18n::label("deerflow.skill_center.refresh_hint"),
                theme,
            ));
        } else if evaluation["behavior"] == "passed" {
            group = group.child(df_label(
                crate::i18n::label("deerflow.skill_center.no_report"),
                crate::i18n::label("deerflow.skill_center.no_comparison"),
                theme,
            ));
        } else if evaluation["behavior"] == "unavailable" {
            group = group.child(df_label(
                crate::i18n::label("deerflow.skill_center.evaluation_incomplete"),
                crate::i18n::label("deerflow.skill_center.compare_hint"),
                theme,
            ));
        }
        if let Some(error) = proposal["error"].as_str().filter(|s| !s.is_empty()) {
            group = group.child(df_label(
                crate::i18n::label("deerflow.skill_center.outcome"),
                error.to_owned(),
                theme,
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
            let saved = &envelope["data"]["proposal"];
            let approval_version = if request["operation"] == "proposal.publish_retry" {
                &request["expected_approval_version"]
            } else {
                &request["expected_state_version"]
            };
            if matches!(
                request["operation"].as_str(),
                Some("proposal.approve" | "proposal.publish_retry")
            ) && saved["id"] == request["proposal_id"]
                && saved["state_version"].as_u64().is_some_and(|v| v > 0)
                && saved["approval"]["review"]["ExpectedStateVersion"] == *approval_version
                && saved["publication"]["state"].is_string()
            {
                let mut updated = saved.clone();
                if let Some(old) = &self.deerflow_settings.proposal {
                    if old["id"] == saved["id"] {
                        updated["diff"] = old["diff"].clone();
                    }
                }
                self.deerflow_settings
                    .skill_browser
                    .complete_mutation(request);
                self.deerflow_settings.notice = Some(publication_state::notice(&updated).into());
                self.deerflow_settings.proposal = Some(updated);
                self.deerflow_request(
                    "manage",
                    json!({"operation":"proposal.get","proposal_id":saved["id"]}),
                    cx,
                );
                return;
            }
            if request["operation"] == "proposal.behavior" && code == "not_found" {
                match self
                    .deerflow_settings
                    .skill_browser
                    .behavior_inspector
                    .accept_absent(request)
                {
                    Ok(()) => {
                        self.deerflow_settings.notice =
                            Some(crate::i18n::label("deerflow.skill_center.no_evaluation").into())
                    }
                    Err(error) => self.deerflow_service_error(&error.to_string(), cx),
                }
                return;
            }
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
                    self.deerflow_settings.proposals.clear();
                    self.deerflow_settings.proposal = None;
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
            "skill.auto_patch.status" | "skill.auto_patch.list" => self
                .deerflow_settings
                .skill_browser
                .auto_patch
                .accept(request, data),
            "proposal.behavior" | "proposal.behavior.receipts" => self
                .deerflow_settings
                .skill_browser
                .behavior_inspector
                .accept(request, data),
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
                if mutation(request) {
                    if let Err(error) = validate_review_result(request, &data) {
                        self.deerflow_settings
                            .skill_browser
                            .transport_failed(request);
                        self.deerflow_service_error(&error.to_string(), cx);
                        return;
                    }
                }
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
        if operation == "skill.delete" {
            // A mutation expires keyset cursors. Refresh the first page under
            // the same search/filter after immediately removing the row.
            let query = self
                .deerflow_settings
                .skill_browser
                .catalog_refresh_request();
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
        if operation == "skill.get" {
            if let Some(revision) = self.deerflow_settings.skill_browser.rollback.take() {
                let skill = &self
                    .deerflow_settings
                    .skill_browser
                    .selected
                    .as_ref()
                    .unwrap()
                    .skill;
                if revision["target"] == request["target"] {
                    let command = json!({"operation":"proposal.rollback", "target":skill.target,
                        "source_id":skill.target.source_id,"name":skill.target.name,"version":revision["version"],
                        "expected_head":skill.head,"request_key":Uuid::new_v4().to_string()});
                    self.deerflow_settings.confirm_manage = Some((
                        tr!(
                            "deerflow.skill_center.rollback",
                            source = skill.target.source_id,
                            name = skill.target.name,
                            version = skill.head.state_version,
                            revision = revision["version"]
                        ),
                        command,
                    ));
                }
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
                _ => crate::i18n::label("deerflow.skill_center.refreshed"),
            }
            .into(),
        );
    }

    pub(super) fn render_deerflow_skill_catalog(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let browser = &state.skill_browser;
        let unavailable =
            state.busy() || state.applying() || state.status["running"].as_bool() != Some(true);
        let mut group = df_group(theme).child(df_label(
            crate::i18n::label("deerflow.skill_center.installed"),
            crate::i18n::label("deerflow.skill_center.installed_hint"),
            theme,
        ));
        let mut filters = div().flex().flex_wrap().gap(px(6.0));
        for (status, label) in [
            (
                "current",
                crate::i18n::label("deerflow.skill_center.refresh"),
            ),
            ("enabled", crate::i18n::label("deerflow.schedules.enabled")),
            ("disabled", crate::i18n::label("deerflow.channels.disabled")),
            (
                "deleted",
                crate::i18n::label("deerflow.skill_center.deleted_history"),
            ),
        ] {
            filters = filters.child(df_button(
                SharedString::from(format!("df-skills-{status}")),
                label,
                unavailable,
                false,
                theme,
                cx,
                move |this, _, cx| {
                    let query = catalog_request(status, "");
                    this.deerflow_settings.skill_browser.rollback = None;
                    this.deerflow_request("manage", query, cx);
                },
            ));
        }
        group = group.child(filters);
        group = group
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(8.0))
                    .child(
                        TextField::new("df-catalog-search", self.skills_search.clone())
                            .w(px(260.0)),
                    )
                    .child(df_button(
                        "df-catalog-search-submit",
                        crate::i18n::label("deerflow.skill_center.search"),
                        unavailable,
                        false,
                        theme,
                        cx,
                        |this, _, cx| {
                            let search = this.skills_search.read(cx).content().to_owned();
                            let request = catalog_request("", &search);
                            this.deerflow_request("manage", request, cx);
                        },
                    )),
            )
            .child(
                div()
                    .text_size(sp(12.0))
                    .text_color(theme.text_tertiary)
                    .child(crate::i18n::label("deerflow.skill_center.search_hint")),
            );
        if browser.catalog_stale {
            group = group.child(df_label(
                crate::i18n::label("deerflow.skill_center.refresh_catalog"),
                crate::i18n::label("deerflow.skill_center.catalog_changed"),
                theme,
            ));
        }
        let mut list = div()
            .flex()
            .flex_col()
            .gap(px(8.0))
            .flex_1()
            .flex_basis(px(290.0))
            .min_w(px(0.0));
        if let Some(page) = &browser.catalog {
            list = list.child(df_label(
                tr!(
                    "deerflow.skill_center.page",
                    version = page.catalog_version,
                    page = browser.catalog_nav.page_number()
                ),
                tr!(
                    "deerflow.skill_center.sources",
                    count = page.skills.len(),
                    sources = page.sources.len()
                ),
                theme,
            ));
            for skill in &page.skills {
                let target = serde_json::to_value(&skill.target).unwrap();
                let key = format!("{}-{}", skill.target.source_identity, skill.target.name);
                let status = if !skill.head.exists {
                    crate::i18n::label("deerflow.skill_center.deleted")
                } else if skill.head.enabled {
                    crate::i18n::label("deerflow.skill_center.enabled")
                } else {
                    crate::i18n::label("deerflow.skill_center.disabled")
                };
                let name = div().flex_1().min_w_0().truncate().child(format!(
                    "{} / {}",
                    skill.target.source_id, skill.target.name
                ));
                let mut row = div().flex().items_center().gap(px(6.0)).child(
                    df_button(
                        SharedString::from(format!("df-skill-{key}")),
                        name,
                        unavailable,
                        browser
                            .selected
                            .as_ref()
                            .is_some_and(|detail| detail.skill.target == skill.target),
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.deerflow_settings.skill_browser.rollback = None;
                            this.deerflow_request(
                                "manage",
                                json!({"operation":"skill.get","target":target}),
                                cx,
                            );
                        },
                    )
                    .flex_1()
                    .min_w_0()
                    .gap(px(4.0))
                    .child(div().flex_none().whitespace_nowrap().child(status)),
                );
                if skill.head.exists {
                    let observed = skill.clone();
                    row = row.child(df_button(
                        SharedString::from(format!("df-skill-delete-{key}")),
                        crate::i18n::label("deerflow.channels.delete"),
                        unavailable
                            || state.dirty
                            || browser.mutations_pending()
                            || browser.catalog_stale,
                        false,
                        theme,
                        cx,
                        move |this, _, cx| {
                            this.deerflow_request("manage", observed.delete_request(), cx);
                        },
                    ));
                }
                list = list.child(row);
            }
            list = list.child(self.render_skill_page_nav(
                "catalog",
                &browser.catalog_nav,
                unavailable || browser.catalog_stale,
                theme,
                cx,
            ));
        } else {
            list = list.child(df_label(
                crate::i18n::label("deerflow.skill_center.not_loaded"),
                crate::i18n::label("deerflow.skill_center.load_hint"),
                theme,
            ));
        }
        let header = group;
        let mut group = div()
            .flex()
            .flex_col()
            .gap(px(10.0))
            .flex_grow(2.0)
            .flex_basis(px(440.0))
            .min_w(px(0.0));
        if let Some(detail) = &browser.selected {
            group = group.child(df_button(
                "df-skill-detail-close",
                crate::i18n::label("deerflow.skill_center.back"),
                unavailable,
                false,
                theme,
                cx,
                |this, _, cx| {
                    this.deerflow_settings.skill_browser.selected = None;
                    cx.notify();
                },
            ));
            let skill = &detail.skill;
            let disabled = unavailable || state.dirty || browser.mutations_pending();
            group = group.child(df_label(
                format!("{} / {}", skill.target.source_id, skill.target.name),
                tr!(
                    "deerflow.skill_center.metadata",
                    name = skill.target.scope,
                    version = skill.head.state_version,
                    kind = if skill.builtin {
                        crate::i18n::label("deerflow.skill_center.builtin")
                    } else {
                        crate::i18n::label("skills.section_user_skills")
                    },
                    source = if skill.managed_source {
                        crate::i18n::label("deerflow.skill_center.managed")
                    } else {
                        ""
                    }
                ),
                theme,
            ));
            if let Some(description) = skill.record["description"].as_str() {
                group = group.child(df_label(
                    crate::i18n::label("deerflow.skill_center.description"),
                    description.to_owned(),
                    theme,
                ));
            }
            if skill.head.exists {
                group = group.child(df_label(
                    crate::i18n::label("deerflow.skill_center.current"),
                    skill.head.version.clone(),
                    theme,
                ));
            }
            if let Some(base) = skill.overlay_base["version"].as_str() {
                group = group.child(df_label(
                    crate::i18n::label("deerflow.skill_center.override"),
                    tr!("deerflow.skill_center.base_revision", base = base),
                    theme,
                ));
            }
            let mut actions = div().flex().flex_wrap().gap(px(6.0));
            let history_source = skill.target.source_id.clone();
            let history_name = skill.target.name.clone();
            actions = actions.child(df_button("df-skill-history", crate::i18n::label("deerflow.skill_center.history"), unavailable, false, theme, cx, move |this, _, cx| {
                this.deerflow_settings.skill_center_tab = presentation::SkillCenterTab::History;
                this.deerflow_settings.show_more = false;
                this.deerflow_rebind(cx);
                this.deerflow_request("manage", json!({"operation":"proposal.history","source_id":history_source,"name":history_name,"limit":20}), cx);
            }));
            let target = serde_json::to_value(&skill.target).unwrap();
            actions = actions.child(df_button(
                "df-skill-refresh",
                crate::i18n::label("deerflow.skill_center.refresh_details"),
                unavailable,
                false,
                theme,
                cx,
                move |this, _, cx| {
                    this.deerflow_request(
                        "manage",
                        json!({"operation":"skill.get","target":target}),
                        cx,
                    );
                },
            ));
            if skill.head.exists {
                let observed = skill.clone();
                actions = actions.child(df_button(
                    "df-skill-toggle",
                    if skill.head.enabled {
                        crate::i18n::label("deerflow.skill_center.disable")
                    } else {
                        crate::i18n::label("deerflow.skill_center.enable")
                    },
                    disabled,
                    false,
                    theme,
                    cx,
                    move |this, _, cx| {
                        this.deerflow_request("manage", observed.enable_request(), cx);
                    },
                ));
                let observed = skill.clone();
                actions = actions.child(df_button(
                    "df-skill-detail-delete",
                    crate::i18n::label("deerflow.skill_center.delete"),
                    disabled || browser.catalog_stale,
                    false,
                    theme,
                    cx,
                    move |this, _, cx| {
                        this.deerflow_request("manage", observed.delete_request(), cx);
                    },
                ));
            }
            if skill.can_refresh_import {
                let request = skill.request("skill.imports.refresh");
                actions = actions.child(df_button(
                    "df-skill-import-refresh",
                    crate::i18n::label("deerflow.skill_center.check_source"),
                    unavailable,
                    false,
                    theme,
                    cx,
                    move |this, _, cx| {
                        this.deerflow_request("manage", request.clone(), cx);
                    },
                ));
            }
            if !skill.export.is_null() {
                let observed = skill.clone();
                actions = actions.child(df_button(
                    "df-skill-export-retry",
                    crate::i18n::label("deerflow.skill_center.export_again"),
                    disabled,
                    false,
                    theme,
                    cx,
                    move |this, _, cx| {
                        this.deerflow_request("manage", observed.export_request(), cx);
                    },
                ));
            }
            group = group.child(actions);
            if state.dirty {
                group = group.child(df_label(
                    crate::i18n::label("deerflow.review.unsaved"),
                    crate::i18n::label("deerflow.skill_center.draft_hint"),
                    theme,
                ));
            }
            if !skill.import_observation.is_null() {
                group = group.child(df_label(
                    crate::i18n::label("deerflow.skill_center.source_check"),
                    format!(
                        "{} · {}",
                        status_label(&skill.import_observation["status"]),
                        text(&skill.import_observation["checkedAt"])
                    ),
                    theme,
                ));
                if let Some(changes) = skill.import_observation["changes"].as_array() {
                    for change in changes.iter().take(100) {
                        group = group.child(df_label(
                            text(&change["path"]),
                            text(&change["change"]),
                            theme,
                        ));
                    }
                }
                if skill.import_observation["truncated"] == true {
                    group = group.child(df_label(
                        crate::i18n::label("deerflow.skill_center.truncated"),
                        crate::i18n::label("deerflow.skill_center.truncated_hint"),
                        theme,
                    ));
                }
            }
            if !skill.export.is_null() {
                group = group.child(df_label(
                    crate::i18n::label("deerflow.skill_center.export_status"),
                    tr!(
                        "deerflow.skill_center.attempts",
                        status = status_label(&skill.export["status"]),
                        count = skill.export["attempts"],
                        detail = text(&skill.export["updatedAt"])
                    ),
                    theme,
                ));
                if let Some(directory) = skill.export["directory"].as_str() {
                    group = group.child(df_label(
                        crate::i18n::label("deerflow.skill_center.export_view"),
                        directory.to_owned(),
                        theme,
                    ));
                }
                if skill.export["errorCode"] == "filesystem_unavailable" {
                    group = group.child(df_label(
                        crate::i18n::label("deerflow.skill_center.unwritable"),
                        crate::i18n::label("deerflow.skill_center.retry_export"),
                        theme,
                    ));
                }
            }
        } else {
            group = group.child(df_label(
                crate::i18n::label("deerflow.skill_center.select"),
                crate::i18n::label("deerflow.skill_center.storage_hint"),
                theme,
            ));
        }
        header
            .child(
                div()
                    .flex()
                    .flex_wrap()
                    .gap(px(20.0))
                    .child(list)
                    .child(group),
            )
            .into_any_element()
    }

    pub(super) fn render_skill_page_nav(
        &self,
        kind: &str,
        nav: &PageNav,
        disabled: bool,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let mut row = div().flex().flex_wrap().gap(px(6.0));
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

fn validate_review_result(request: &Value, data: &Value) -> anyhow::Result<()> {
    anyhow::ensure!(
        data["catalog_version"].is_u64(),
        crate::i18n::label("deerflow.skill_center.no_catalog_version")
    );
    if request["operation"] == "proposal.rollback" {
        anyhow::ensure!(
            data["revision"]["target"] == request["target"]
                && data["revision"]["rollback_of"] == request["version"]
                && data["revision"]["version"].as_u64().is_some_and(|v| v > 0),
            crate::i18n::label("deerflow.skill_center.rollback_mismatch")
        );
    } else if request["operation"] == "proposal.review_retry" {
        anyhow::ensure!(
            data["proposal"]["id"]
                .as_str()
                .is_some_and(|id| !id.is_empty())
                && data["proposal"]["id"] != request["proposal_id"]
                && data["proposal"]["review_retry_of"] == request["proposal_id"]
                && data["proposal"]["state_version"]
                    .as_u64()
                    .is_some_and(|v| v > 0),
            crate::i18n::label("deerflow.skill_center.review_mismatch")
        );
    } else if request["operation"] == "proposal.source_review" {
        anyhow::ensure!(
            data["proposal"]["id"]
                .as_str()
                .is_some_and(|id| !id.is_empty())
                && data["proposal"]["action"] == "create"
                && data["proposal"]["state_version"]
                    .as_u64()
                    .is_some_and(|v| v > 0),
            crate::i18n::label("deerflow.skill_center.directory_invalid")
        );
    } else {
        let publishing = matches!(
            request["operation"].as_str(),
            Some("proposal.approve" | "proposal.publish_retry")
        );
        if request["operation"] == "proposal.publish_retry" {
            anyhow::ensure!(
                data["proposal"]["approval"]["review"]["ExpectedStateVersion"]
                    == request["expected_approval_version"],
                crate::i18n::label("deerflow.skill_center.publish_mismatch")
            );
        }
        let expected_status = if publishing { "published" } else { "rejected" };
        anyhow::ensure!(
            data["proposal"]["id"] == request["proposal_id"]
                && (data["proposal"]["status"] == expected_status
                    || (publishing
                        && data["proposal"]["status"] == "publishing"
                        && data["proposal"]["file_publication_pending"] == true))
                && data["proposal"]["state_version"]
                    .as_u64()
                    .is_some_and(|v| v > 0),
            crate::i18n::label("deerflow.skill_center.request_mismatch")
        );
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn review_retry_requires_a_distinct_linked_candidate() {
        let request = json!({"operation":"proposal.review_retry","proposal_id":"old","expected_state_version":2});
        assert!(mutation(&request));
        let mut result = json!({"catalog_version":3,"proposal":{"id":"new","review_retry_of":"old","state_version":1}});
        validate_review_result(&request, &result).unwrap();
        result["proposal"]["id"] = json!("old");
        assert!(validate_review_result(&request, &result).is_err());
        result["proposal"]["id"] = json!("new");
        result["proposal"]["review_retry_of"] = json!("other");
        assert!(validate_review_result(&request, &result).is_err());
    }

    #[test]
    fn source_review_failure_stays_local_without_enabling_old_proposal() {
        let request = json!({"operation":"proposal.source_review","proposal_id":"p_old","expected_state_version":3,"request_key":"one"});
        let mut browser = SkillBrowser::default();
        browser.begin(&request);
        browser.backend_failed(&request, "source_credentials_require_local_handling");
        assert!(!browser.mutations_pending());
        assert!(browser.review_stale);
        let (id, code) = browser.source_review_feedback.as_ref().unwrap();
        let message = publication_state::source_review_error(code);
        assert_eq!(id, "p_old");
        assert!(message.contains("No new candidate created"));
        assert!(message.contains("credentials"));
        browser.begin(&json!({"operation":"proposal.get","proposal_id":"p_old"}));
        assert!(browser.source_review_feedback.is_some());
        browser.begin(&request);
        assert!(browser.source_review_feedback.is_none());
        browser.transport_failed(&request);
        assert!(browser.mutations_pending());
        let (_, code) = browser.source_review_feedback.as_ref().unwrap();
        assert!(publication_state::source_review_error(code).contains("original request"));
    }

    #[test]
    fn publication_results_separate_pending_from_completed() {
        let request = json!({"operation":"proposal.publish_retry","proposal_id":"p_one","expected_approval_version":2});
        let mut result = json!({"catalog_version":5,"proposal":{"id":"p_one","status":"publishing","state_version":3,"file_publication_pending":true,"approval":{"review":{"ExpectedStateVersion":2}}}});
        validate_review_result(&request, &result).unwrap();
        result["proposal"]["file_publication_pending"] = json!(false);
        assert!(validate_review_result(&request, &result).is_err());
        result["proposal"]["status"] = json!("published");
        validate_review_result(&request, &result).unwrap();
        result["proposal"]["approval"]["review"]["ExpectedStateVersion"] = json!(3);
        assert!(validate_review_result(&request, &result).is_err());
        let source = json!({"operation":"proposal.source_review","proposal_id":"p_old"});
        result["proposal"]["action"] = json!("create");
        validate_review_result(&source, &result).unwrap();
        assert!(mutation(&source));
        assert!(mutation(&request));
    }

    #[test]
    fn explicit_publication_retry_preserves_the_exact_decision() {
        let proposal = json!({"id":"p_script","status":"pending_review","state_version":2,
            "base_sha256":null,"script_review_required":false});
        let request = publication_state::approval_action(&proposal)
            .unwrap()
            .request;
        let mut browser = SkillBrowser::default();
        assert!(browser.can_begin(&request));
        browser.begin(&request);
        browser.transport_failed(&request);
        assert!(browser.mutations_pending());
        assert_eq!(browser.retry.as_ref(), Some(&request));
        assert!(browser.can_begin(&request));
        for (field, value) in [
            ("proposal_id", json!("p_other")),
            ("expected_state_version", json!(3)),
            ("expected_base_sha256", json!("a".repeat(64))),
        ] {
            let mut changed = request.clone();
            changed[field] = value;
            assert!(!browser.can_begin(&changed), "{field}");
        }
        browser.backend_failed(&request, "conflict");
        assert!(!browser.mutations_pending());
        assert!(browser.review_stale);
    }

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
    fn skill_lists_recent_first_review_and_history_use_their_own_times() {
        let target = skill()["target"].clone();
        let mut browser = SkillBrowser::default();
        let rows = browser.accept_review_page(
            &json!({"operation":"proposal.list","limit":20}),
            &json!({"proposals":[
                {"id":"old","state_version":1,"target":target,"updated_at":"2026-10-28T00:00:00Z","created_at":"2026-10-27T00:00:00Z"},
                {"id":"unknown","state_version":1,"target":target},
                {"id":"updated","state_version":1,"target":target,"updated_at":"2026-10-30T00:00:00Z","created_at":"2026-10-20T00:00:00Z"},
                {"id":"created","state_version":1,"target":target,"created_at":"2026-10-29T00:00:00Z"}
            ]}),
        ).unwrap();
        assert_eq!(
            rows.iter()
                .map(|row| row["id"].as_str().unwrap())
                .collect::<Vec<_>>(),
            ["updated", "created", "old", "unknown"]
        );
        let rows = browser.accept_review_page(
            &json!({"operation":"proposal.history","limit":20}),
            &json!({"revisions":[
                {"version":1,"target":target,"created_at":"2026-10-28T00:00:00Z","updated_at":"2026-10-31T00:00:00Z"},
                {"version":2,"target":target,"created_at":"2026-10-30T00:00:00Z"}
            ]}),
        ).unwrap();
        assert_eq!(rows[0]["version"], 2);
        assert_eq!(rows[1]["version"], 1);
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
        for status in ["current", "enabled", "disabled", "deleted"] {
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
    fn proposal_and_history_pagination_are_independent() {
        let target = skill()["target"].clone();
        let proposal = json!({"id":"p1","target":target,"state_version":2});
        let revision = json!({"version":1,"target":target});
        let mut browser = SkillBrowser::default();
        let list = json!({"operation":"proposal.list","status":"pending_review","limit":20});
        browser
            .accept_review_page(
                &list,
                &json!({"proposals":[proposal],"next_cursor":"proposal-next"}),
            )
            .unwrap();
        let history = json!({"operation":"proposal.history","limit":20});
        browser.accept_review_page(&history, &json!({"revisions":[revision],"revision_next_cursor":"history-next","next_cursor":"must-not-use"})).unwrap();
        assert_eq!(
            browser.proposal_nav.request(true).unwrap()["cursor"],
            "proposal-next"
        );
        let next = browser.history_nav.request(true).unwrap();
        assert_eq!(next["revision_cursor"], "history-next");
        assert!(next.get("cursor").is_none());
        assert_eq!(
            browser.proposal_nav.request(true).unwrap()["status"],
            "pending_review"
        );
    }

    #[test]
    fn completed_reviews_refresh_the_current_proposal_page() {
        let proposal = json!({"id":"p1","target":skill()["target"],"state_version":2});
        let first = json!({"operation":"proposal.list","status":"pending_review","needs_attention":true,"source_id":"local","limit":20});
        for operation in [
            "proposal.approve",
            "proposal.publish_retry",
            "proposal.reject",
        ] {
            let mut browser = SkillBrowser::default();
            browser
                .accept_review_page(
                    &first,
                    &json!({"proposals":[proposal],"next_cursor":"page-two"}),
                )
                .unwrap();
            let second = browser.proposal_nav.request(true).unwrap();
            browser
                .accept_review_page(
                    &second,
                    &json!({"proposals":[proposal],"next_cursor":"page-three"}),
                )
                .unwrap();
            let mutation =
                json!({"operation":operation,"proposal_id":"p1","request_key":"original-key"});
            browser.begin(&mutation);
            browser.complete_mutation(&mutation);
            assert!(!browser.mutations_pending());
            assert!(browser.proposal_list_stale);
            assert!(browser.auto_patch.needs_attention.is_none());
            let [status, mut refresh] = browser.review_refresh_requests(&mutation, false);
            assert_eq!(status, json!({"operation":"skill.auto_patch.status"}));
            browser.auto_patch.accept(&status, json!({
                "enabled":false,"running":true,"today":"2026-10-25","published_today":0,"observing":0,
                "readiness":{"state":"disabled","catalog_version":2,"policy_identity":"a".repeat(64),"installed":1,"eligible_targets":0,"missing_suite":0,"pending_review":0,"needs_attention":0,"waiting_candidates":0,"new_skills_require_review":true,"reasons":[]}
            })).unwrap();
            browser.normalize_proposal_list(&mut refresh);
            assert_eq!(refresh, second);
            let rows = browser
                .accept_review_page(&refresh, &json!({"proposals":[],"next_cursor":""}))
                .unwrap();
            assert!(rows.is_empty());
            assert!(!browser.proposal_list_stale);
            assert!(browser.history_list_stale);
            assert!(browser.review_stale);
            assert_eq!(browser.proposal_nav.page_number(), 2);
            assert_eq!(browser.proposal_nav.request(false), Some(first.clone()));
        }
    }

    #[test]
    fn history_refresh_does_not_validate_stale_proposals() {
        let mut browser = SkillBrowser::default();
        let history =
            json!({"operation":"proposal.history","source_id":"local","name":"test","limit":20});
        let revision = json!({"version":1,"target":skill()["target"]});
        browser
            .accept_review_page(
                &history,
                &json!({"revisions":[revision],"revision_next_cursor":"revision-two"}),
            )
            .unwrap();
        let second = browser.history_nav.request(true).unwrap();
        browser
            .accept_review_page(&second, &json!({"revisions":[revision]}))
            .unwrap();
        let rollback = json!({"operation":"proposal.rollback","request_key":"rollback-key"});
        browser.begin(&rollback);
        browser.complete_mutation(&rollback);
        let refresh = browser.review_refresh_request(&rollback, false);
        assert_eq!(refresh, second);
        browser
            .accept_review_page(&refresh, &json!({"revisions":[revision]}))
            .unwrap();
        assert!(!browser.history_list_stale);
        assert!(browser.proposal_list_stale);
        assert!(browser.review_stale);
    }

    #[test]
    fn proposal_refresh_preserves_all_and_legacy_filters() {
        let mutation = json!({"operation":"proposal.approve"});
        let mut browser = SkillBrowser::default();
        assert_eq!(
            browser.review_refresh_request(&mutation, true),
            json!({"operation":"proposal.list","limit":20})
        );
        assert_eq!(
            browser.review_refresh_request(&mutation, false),
            json!({"operation":"proposal.list","status":"pending_review","needs_attention":true,"limit":20})
        );
        for query in [
            json!({"operation":"proposal.list","limit":20}),
            json!({"operation":"proposal.list","status":"pending_review","limit":20}),
        ] {
            browser
                .accept_review_page(&query, &json!({"proposals":[]}))
                .unwrap();
            assert_eq!(browser.review_refresh_request(&mutation, true), query);
        }
    }

    #[test]
    fn review_details_and_results_require_observed_identity_and_state() {
        let entry = skill();
        let request = json!({"operation":"proposal.get","proposal_id":"p1"});
        let mut detail = json!({"id":"p1","target":entry["target"],"base":entry["head"],"current_head":entry["head"],"state_version":2});
        validate_proposal(&request, &detail).unwrap();
        detail["id"] = json!("p2");
        assert!(validate_proposal(&request, &detail).is_err());
        let rollback =
            json!({"operation":"proposal.rollback","target":entry["target"],"version":1});
        let result = json!({"catalog_version":4,"revision":{"version":3,"target":entry["target"],"rollback_of":1}});
        validate_review_result(&rollback, &result).unwrap();
        let mut wrong = result.clone();
        wrong["revision"]["target"]["source_identity"] = json!("e".repeat(64));
        assert!(validate_review_result(&rollback, &wrong).is_err());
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
