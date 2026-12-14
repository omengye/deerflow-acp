//! Read-only, bounded projections of automatic publication and observation.
//! Host workers own publication, quality attribution and rollback decisions.
use super::skills::{Head, PAGE_SIZE, PageNav, Target, digest};
use super::*;
use serde::Deserialize;

#[derive(Deserialize)]
struct Options {
    max_changed_lines: u64,
    observation_hours: u64,
    min_observations: u64,
    rollback_failure_threshold: u64,
}

impl Options {
    fn validate(&self) -> anyhow::Result<()> {
        anyhow::ensure!(
            (1..=200).contains(&self.max_changed_lines)
                && (1..=720).contains(&self.observation_hours)
                && (1..=100).contains(&self.min_observations)
                && (1..=100).contains(&self.rollback_failure_threshold),
            crate::i18n::label("deerflow.auto_patch.invalid_options")
        );
        Ok(())
    }

    fn summary(&self) -> String {
        tr!(
            "deerflow.auto_patch.policy",
            lines = self.max_changed_lines,
            hours = self.observation_hours,
            samples = self.min_observations,
            failures = self.rollback_failure_threshold
        )
    }
}

#[derive(Deserialize)]
struct Status {
    #[serde(default)]
    publication_policy: String,
    enabled: bool,
    running: bool,
    options: Option<Options>,
    today: String,
    published_today: u64,
    observing: u64,
    #[serde(default)]
    last_error_code: String,
    #[serde(default)]
    readiness: Option<Readiness>,
}

#[derive(Deserialize)]
struct Readiness {
    state: String,
    catalog_version: u64,
    policy_identity: String,
    installed: u64,
    eligible_targets: u64,
    missing_suite: u64,
    pending_review: u64,
    #[serde(default)]
    needs_attention: Option<u64>,
    #[serde(default)]
    waiting_candidates: Option<u64>,
    reasons: Vec<String>,
}

impl Readiness {
    fn summary(&self) -> anyhow::Result<String> {
        anyhow::ensure!(
            matches!(self.state.as_str(), "disabled" | "partial" | "ready")
                && digest(&self.policy_identity)
                && self.eligible_targets <= self.installed
                && self.missing_suite <= self.installed
                && self.pending_review <= i64::MAX as u64
                && self.needs_attention.is_some() == self.waiting_candidates.is_some()
                && self
                    .needs_attention
                    .zip(self.waiting_candidates)
                    .is_none_or(|(a, w)| a <= self.pending_review && w == self.pending_review - a)
                && self.reasons.len() <= 8
                && self
                    .reasons
                    .iter()
                    .all(|r| bounded(r, 128) && !r.chars().any(char::is_control)),
            crate::i18n::label("deerflow.auto_patch.receipt_invalid")
        );
        let state = match self.state.as_str() {
            "ready" => crate::i18n::label("deerflow.auto_patch.ready"),
            "partial" => crate::i18n::label("deerflow.auto_patch.partial"),
            _ => crate::i18n::label("deerflow.auto_patch.unavailable"),
        };
        Ok(tr!(
            "deerflow.auto_patch.readiness",
            state = state,
            version = self.catalog_version,
            ready = self.eligible_targets,
            total = self.installed,
            uncovered = self.missing_suite,
            pending = self.pending_review,
            counts = self
                .needs_attention
                .zip(self.waiting_candidates)
                .map(|(a, w)| tr!("deerflow.auto_patch.counts", a = a, w = w))
                .unwrap_or_default(),
            policy = crate::i18n::label("deerflow.auto_patch.both"),
            reason = self
                .reasons
                .iter()
                .map(|code| format!(
                    "\n{}",
                    match code.as_str() {
                        "automatic_publication_disabled" =>
                            crate::i18n::label("deerflow.auto_patch.not_ready").to_owned(),
                        "trusted_suite_missing" =>
                            crate::i18n::label("deerflow.auto_patch.coverage").to_owned(),
                        "some_targets_require_review" =>
                            crate::i18n::label("deerflow.auto_patch.waiting").to_owned(),
                        "no_eligible_targets" =>
                            crate::i18n::label("deerflow.auto_patch.none").to_owned(),
                        _ => tr!("deerflow.auto_patch.reason", code = code),
                    }
                ))
                .collect::<String>()
        ))
    }
}

#[derive(Deserialize)]
struct Observation {
    proposal_id: String,
    target: Target,
    publication_revision: u64,
    baseline_revision: u64,
    head: Head,
    options: Options,
    status: String,
    started_at: String,
    deadline: String,
    updated_at: String,
    successes: u64,
    failures: u64,
    consecutive_failures: u64,
    ignored: u64,
    #[serde(default)]
    rollback_revision: u64,
    #[serde(default)]
    reason: String,
    #[serde(default)]
    learning_source: Option<LearningSource>,
    #[serde(default)]
    verification_state: String,
    #[serde(default)]
    verification_identity: String,
}

#[derive(Deserialize)]
struct LearningSource {
    generation_id: String,
    discovery_id: String,
    discovery_sha256: String,
    pattern_id: String,
    pattern_revision: u64,
    match_id: String,
    policy_identity: String,
    evidence_sha256: String,
    source_state: String,
}

impl LearningSource {
    fn summary(&self) -> anyhow::Result<String> {
        anyhow::ensure!(
            bounded(&self.generation_id, 128)
                && self.generation_id.starts_with("smj_")
                && bounded(&self.discovery_id, 128)
                && self.discovery_id.starts_with("sd_")
                && bounded(&self.pattern_id, 128)
                && bounded(&self.match_id, 128)
                && (1..=i64::MAX as u64).contains(&self.pattern_revision)
                && digest(&self.discovery_sha256)
                && digest(&self.policy_identity)
                && digest(&self.evidence_sha256),
            crate::i18n::label("deerflow.auto_patch.source_invalid")
        );
        let state = match self.source_state.as_str() {
            "valid_at_publication" => crate::i18n::label("deerflow.auto_patch.verified_at_publish"),
            "withdrawn" => crate::i18n::label("deerflow.auto_patch.revoked"),
            "unavailable" => crate::i18n::label("deerflow.auto_patch.source_unavailable"),
            _ => anyhow::bail!(crate::i18n::label("deerflow.auto_patch.unknown_source")),
        };
        Ok(tr!(
            "deerflow.auto_patch.learning",
            state = state,
            discovery = self.discovery_id,
            job = self.generation_id,
            pattern = self.pattern_id,
            revision = self.pattern_revision,
            match_id = self.match_id,
            digest = self.evidence_sha256
        ))
    }
}

#[derive(Default)]
pub(super) struct AutoPatchBrowser {
    status_data: Option<Status>,
    observations: Vec<Observation>,
    status: Option<(String, String)>,
    pub(super) readiness_label: Option<String>,
    pub(super) needs_attention: Option<u64>,
    rows: Vec<(String, String)>,
    loaded: bool,
    nav: PageNav,
}

fn bounded(value: &str, max: usize) -> bool {
    !value.is_empty() && value.len() <= max && !value.contains('\0')
}

impl AutoPatchBrowser {
    pub(super) fn refresh_localized_text(&mut self) {
        if let Some(status) = self.status_data.take() {
            // This snapshot passed validation on receipt. Never advance the page
            // cursor or clear the selected evidence when only the locale changes.
            let _ = self.show_status(&status);
            self.status_data = Some(status);
        }
        if let Ok(rows) = Self::display_rows(&self.observations) {
            self.rows = rows;
        }
    }

    fn show_status(&mut self, status: &Status) -> anyhow::Result<()> {
        anyhow::ensure!(
            chrono::NaiveDate::parse_from_str(&status.today, "%Y-%m-%d").is_ok()
                && status.published_today <= i64::MAX as u64
                && status.observing <= i64::MAX as u64
                && status.last_error_code.len() <= 128
                && (!status.enabled
                    || status.publication_policy == "security_only"
                    || status.options.is_some()),
            crate::i18n::label("deerflow.auto_patch.invalid_status")
        );
        if status.publication_policy == "security_only" {
            self.needs_attention = None;
            self.readiness_label =
                Some(crate::i18n::label("deerflow.auto_patch.auto_publish").into());
            self.status = Some((
                if status.running {
                    crate::i18n::label("deerflow.auto_patch.online")
                } else {
                    crate::i18n::label("deerflow.auto_patch.offline")
                }
                .into(),
                tr!(
                    "deerflow.auto_patch.daily",
                    day = status.today,
                    publications = status.published_today
                ),
            ));
            return Ok(());
        }
        if let Some(options) = &status.options {
            options.validate()?;
        }
        let readiness = status
            .readiness
            .as_ref()
            .map(Readiness::summary)
            .transpose()?;
        self.needs_attention = status.readiness.as_ref().and_then(|r| r.needs_attention);
        self.readiness_label = status.readiness.as_ref().map(|r| {
            match r.state.as_str() {
                "ready" => crate::i18n::label("deerflow.auto_patch.adoption_ready"),
                "partial" => crate::i18n::label("deerflow.auto_patch.adoption_partial"),
                _ => crate::i18n::label("deerflow.auto_patch.unavailable"),
            }
            .to_owned()
        });
        self.status = Some((
            tr!(
                "deerflow.auto_patch.workers",
                enabled = if status.enabled {
                    crate::i18n::label("deerflow.schedules.enabled")
                } else {
                    crate::i18n::label("deerflow.auto_patch.disabled")
                },
                worker = if status.running {
                    crate::i18n::label("deerflow.auto_patch.running")
                } else {
                    crate::i18n::label("deerflow.auto_patch.stopped")
                }
            ),
            tr!(
                "deerflow.auto_patch.summary",
                day = status.today,
                publications = status.published_today,
                count = status.observing,
                policy = status
                    .options
                    .as_ref()
                    .map(Options::summary)
                    .unwrap_or_else(|| crate::i18n::label("deerflow.auto_patch.no_policy").into()),
                maintenance = if !status.running && status.observing > 0 {
                    crate::i18n::label("deerflow.auto_patch.maintenance_off")
                } else {
                    ""
                },
                error = if status.last_error_code.is_empty() {
                    String::new()
                } else {
                    tr!(
                        "deerflow.auto_patch.last_error",
                        error = status.last_error_code
                    )
                },
                coverage = readiness.unwrap_or_else(|| {
                    crate::i18n::label("deerflow.auto_patch.no_coverage").into()
                })
            ),
        ));
        Ok(())
    }

    fn display_rows(observations: &[Observation]) -> anyhow::Result<Vec<(String, String)>> {
        let mut rows = Vec::with_capacity(observations.len());
        let mut seen = std::collections::HashSet::new();
        for observation in observations {
            observation.options.validate()?;
            let learning = observation
                .learning_source
                .as_ref()
                .map(|source| source.summary())
                .transpose()?
                .unwrap_or_default();
            anyhow::ensure!(
                bounded(&observation.proposal_id, 128)
                    && seen.insert(observation.proposal_id.clone())
                    && bounded(&observation.target.source_id, 64)
                    && bounded(&observation.target.name, 64)
                    && digest(&observation.target.source_identity)
                    && matches!(observation.target.scope.as_str(), "global" | "workspace")
                    && if observation.target.scope == "workspace" {
                        bounded(&observation.target.workspace, 32768)
                    } else {
                        observation.target.workspace.is_empty()
                    },
                crate::i18n::label("deerflow.auto_patch.invalid_observation")
            );
            anyhow::ensure!(
                observation.publication_revision > observation.baseline_revision
                    && observation.baseline_revision > 0
                    && observation.head.exists
                    && observation.head.managed
                    && digest(&observation.head.version)
                    && observation.head.state_version > 0
                    && [
                        observation.publication_revision,
                        observation.head.state_version,
                        observation.rollback_revision,
                        observation.successes,
                        observation.failures,
                        observation.ignored
                    ]
                    .iter()
                    .all(|value| *value <= i64::MAX as u64)
                    && observation.consecutive_failures <= observation.failures
                    && observation.reason.len() <= 512
                    && [
                        &observation.started_at,
                        &observation.deadline,
                        &observation.updated_at
                    ]
                    .iter()
                    .all(|time| chrono::DateTime::parse_from_rfc3339(time).is_ok()),
                crate::i18n::label("deerflow.auto_patch.invalid_counts")
            );
            let state = match observation.status.as_str() {
                "observing" => crate::i18n::label("deerflow.auto_patch.observing"),
                "stable" => crate::i18n::label("deerflow.auto_patch.stable"),
                "passed" => crate::i18n::label("deerflow.auto_patch.passed"),
                "withdrawn" => crate::i18n::label("deerflow.auto_patch.withdrawn"),
                "insufficient_evidence" => crate::i18n::label("deerflow.auto_patch.insufficient"),
                "rolled_back" => crate::i18n::label("deerflow.auto_patch.rolled_back"),
                "superseded" => crate::i18n::label("deerflow.auto_patch.superseded"),
                _ => anyhow::bail!(crate::i18n::label("deerflow.auto_patch.unknown_status")),
            };
            let verification = match observation.verification_state.as_str() {
                "current" => crate::i18n::label("deerflow.auto_patch.valid"),
                "stale" => crate::i18n::label("deerflow.auto_patch.environment_changed"),
                "rechecking" => crate::i18n::label("deerflow.auto_patch.rechecking"),
                "blocked_evidence" => crate::i18n::label("deerflow.auto_patch.awaiting"),
                "unavailable" => crate::i18n::label("deerflow.auto_patch.validation_down"),
                "historical" | "" => crate::i18n::label("deerflow.auto_patch.history"),
                _ => anyhow::bail!(crate::i18n::label(
                    "deerflow.auto_patch.unknown_environment"
                )),
            };
            anyhow::ensure!(
                observation.verification_identity.is_empty()
                    || digest(&observation.verification_identity),
                crate::i18n::label("deerflow.auto_patch.invalid_environment")
            );
            rows.push((
                format!(
                    "{} / {} · {state}",
                    observation.target.source_id, observation.target.name
                ),
                tr!(
                    "deerflow.auto_patch.observation",
                    proposal = observation.proposal_id,
                    revision = observation.publication_revision,
                    base = observation.baseline_revision,
                    head = observation.head.version,
                    version = observation.head.state_version,
                    verification = verification,
                    start = observation.started_at,
                    end = observation.deadline,
                    updated = observation.updated_at,
                    successes = observation.successes,
                    failures = observation.failures,
                    consecutive = observation.consecutive_failures,
                    excluded = observation.ignored,
                    source = observation.options.summary(),
                    rollback = if observation.rollback_revision > 0 {
                        tr!(
                            "deerflow.auto_patch.rollback",
                            revision = observation.rollback_revision
                        )
                    } else {
                        String::new()
                    },
                    reason = if observation.reason.is_empty() {
                        String::new()
                    } else {
                        tr!("deerflow.auto_patch.details", reason = observation.reason)
                    },
                    detail = learning
                ),
            ));
        }
        Ok(rows)
    }

    pub(super) fn invalidate(&mut self) {
        *self = Self::default();
    }

    pub(super) fn accept(&mut self, request: &Value, data: Value) -> anyhow::Result<()> {
        match request["operation"].as_str() {
            Some("skill.auto_patch.status") => {
                let status: Status = serde_json::from_value(data)?;
                self.show_status(&status)?;
                self.status_data = Some(status);
            }
            Some("skill.auto_patch.list") => {
                #[derive(Deserialize)]
                struct Page {
                    observations: Vec<Observation>,
                    #[serde(default)]
                    next_cursor: String,
                }
                let page: Page = serde_json::from_value(data)?;
                anyhow::ensure!(
                    page.observations.len() <= PAGE_SIZE,
                    crate::i18n::label("deerflow.auto_patch.page_limit")
                );
                let rows = Self::display_rows(&page.observations)?;
                self.nav.accept(request, &page.next_cursor, "cursor")?;
                self.observations = page.observations;
                self.rows = rows;
                self.loaded = true;
            }
            _ => anyhow::bail!(crate::i18n::label("deerflow.auto_patch.unknown_query")),
        }
        Ok(())
    }
}

#[cfg(test)]
#[path = "auto_patch_learning_tests.rs"]
mod learning_tests;

impl Waku {
    pub(super) fn render_deerflow_auto_patch(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let browser = &state.skill_browser.auto_patch;
        let supported = true;
        let unavailable =
            !supported || state.busy() || state.applying() || state.status["running"] != true;
        let mut group = df_group(theme).child(df_label(
            crate::i18n::label("deerflow.auto_patch.publication"),
            crate::i18n::label("deerflow.auto_patch.policy_hint"),
            theme,
        ));
        if !supported {
            return group
                .child(df_label(
                    crate::i18n::label("deerflow.auto_patch.unsupported"),
                    crate::i18n::label("deerflow.auto_patch.upgrade"),
                    theme,
                ))
                .into_any_element();
        }
        let mut actions = div().flex().flex_wrap().gap(px(6.0));
        for (suffix, label, operation) in [
            (
                "status",
                crate::i18n::label("deerflow.auto_patch.refresh"),
                "skill.auto_patch.status",
            ),
            (
                "list",
                crate::i18n::label("deerflow.auto_patch.refresh_history"),
                "skill.auto_patch.list",
            ),
        ] {
            actions = actions.child(df_button(
                SharedString::from(format!("df-auto-patch-{suffix}")),
                label,
                unavailable,
                false,
                theme,
                cx,
                move |this, _, cx| {
                    let mut request = json!({"operation":operation});
                    if suffix == "list" {
                        request["limit"] = json!(PAGE_SIZE);
                    }
                    this.deerflow_request("manage", request, cx);
                },
            ));
        }
        group = group.child(actions);
        if let Some((title, details)) = &browser.status {
            group = group.child(df_label(title.clone(), details.clone(), theme));
        }
        if browser.loaded && browser.rows.is_empty() {
            group = group.child(df_label(
                crate::i18n::label("deerflow.auto_patch.empty"),
                crate::i18n::label("deerflow.auto_patch.legacy"),
                theme,
            ));
        }
        for (title, details) in &browser.rows {
            group = group.child(df_label(title.clone(), details.clone(), theme));
        }
        group
            .child(self.render_skill_page_nav("auto-patch", &browser.nav, unavailable, theme, cx))
            .into_any_element()
    }
}
