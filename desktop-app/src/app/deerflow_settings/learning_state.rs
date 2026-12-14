//! Bounded learning projections and session-bound action authority, without GPUI or I/O.
use super::learning_diagnostics::{self, Diagnostics, Queue};
use super::skills_contract::{Head, PageNav, Target, digest};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use std::collections::HashSet;

#[path = "learning_source_state.rs"]
mod source_state;
use source_state::{SourceDetail, SourceSelection};

pub(super) const PAGE_SIZE: usize = 20;

pub(super) fn is_operation(request: &Value) -> bool {
    request["operation"]
        .as_str()
        .is_some_and(|op| op.starts_with("skill.learning."))
}

pub(super) fn session_bound(request: &Value) -> bool {
    is_operation(request) && request["operation"] != "skill.learning.status"
}

pub(super) fn mutation(request: &Value) -> bool {
    matches!(
        request["operation"].as_str(),
        Some(
            "skill.learning.control.set"
                | "skill.learning.episode.start"
                | "skill.learning.cancel"
                | "skill.learning.extraction.retry"
                | "skill.learning.pattern.ignore"
                | "skill.learning.pattern.adjudicate"
                | "skill.learning.creation_retry.enqueue"
        )
    )
}

pub(super) fn review_mutation(request: &Value) -> bool {
    matches!(
        request["operation"].as_str(),
        Some(
            "skill.learning.pattern.ignore"
                | "skill.learning.pattern.adjudicate"
                | "skill.learning.creation_retry.enqueue"
        )
    )
}

pub(super) fn sources_changed(request: &Value) -> bool {
    request["operation"] == "skill.learning.control.set" || review_mutation(request)
}

fn identity(value: &str) -> bool {
    !value.is_empty() && value.len() <= 256 && !value.contains('\0')
}

fn text(value: &str, max: usize, required: bool) -> bool {
    value.len() <= max && !value.contains('\0') && (!required || !value.trim().is_empty())
}

fn named_digest(value: &str, prefix: &str) -> bool {
    value.strip_prefix(prefix).is_some_and(digest)
}

fn time(value: &str) -> bool {
    chrono::DateTime::parse_from_rfc3339(value).is_ok()
}

fn version(value: u64) -> bool {
    value > 0 && value < i64::MAX as u64
}

fn validate_experience_policy(version: &str) -> anyhow::Result<()> {
    anyhow::ensure!(
        matches!(
            version,
            "procedural-experience-v1" | "procedural-experience-v2"
        ),
        crate::i18n::label("deerflow.learning_state.unsupported")
    );
    Ok(())
}

fn row_title(value: &str) -> String {
    let mut chars = value
        .chars()
        .map(|c| if c.is_whitespace() { ' ' } else { c });
    let mut result = chars.by_ref().take(80).collect::<String>();
    if chars.next().is_some() {
        result.push_str("...");
    }
    result
}

fn evidence_label(value: &str) -> Option<&'static str> {
    Some(match value {
        "observed_execution" => crate::i18n::label("deerflow.learning_state.receipt"),
        "insufficient_evidence" => crate::i18n::label("deerflow.learning_state.insufficient"),
        "unresolved" => crate::i18n::label("deerflow.learning_state.unresolved"),
        "ambiguous" => crate::i18n::label("deerflow.learning_state.ambiguous"),
        "conflicting" => crate::i18n::label("deerflow.learning_state.conflict"),
        _ => return None,
    })
}

#[derive(Clone, Copy, Default, Debug, PartialEq, Eq)]
pub(super) enum Pane {
    #[default]
    Experiences,
    Patterns,
    Matches,
    Jobs,
}

impl Pane {
    pub(super) fn label(self) -> &'static str {
        match self {
            Self::Experiences => crate::i18n::label("deerflow.learning_state.experience"),
            Self::Patterns => crate::i18n::label("deerflow.learning_state.patterns"),
            Self::Matches => crate::i18n::label("deerflow.learning_state.matches"),
            Self::Jobs => crate::i18n::label("deerflow.learning_state.jobs"),
        }
    }

    fn suffix(self) -> &'static str {
        match self {
            Self::Experiences => "experiences",
            Self::Patterns => "patterns",
            Self::Matches => "matches",
            Self::Jobs => "jobs",
        }
    }

    pub(super) fn supports_workspace(self) -> bool {
        matches!(self, Self::Patterns | Self::Matches)
    }
}

#[derive(Clone, Copy, Default, Debug, PartialEq, Eq)]
pub(super) enum Scope {
    #[default]
    Session,
    Workspace,
}

#[derive(Deserialize)]
pub(super) struct Status {
    version: String,
    pub(super) enabled: bool,
    mode: String,
    idle_seconds: u64,
    pending_inputs: u64,
    experiences: u64,
    pub(super) consolidation_enabled: bool,
    patterns: u64,
    pub(super) matching_enabled: bool,
    pub(super) cross_session_enabled: bool,
    matches: u64,
    proposal_discovery_enabled: bool,
    #[serde(default)]
    auto_patch_enabled: bool,
    #[serde(default)]
    running: Option<bool>,
    #[serde(default)]
    pub(super) queue: Option<Queue>,
}

impl Status {
    fn validate(&self) -> anyhow::Result<()> {
        validate_experience_policy(&self.version)?;
        if let Some(queue) = &self.queue {
            queue.validate()?;
        }
        anyhow::ensure!(
            self.mode == "automatic"
                && (!self.auto_patch_enabled || self.proposal_discovery_enabled)
                && (!self.proposal_discovery_enabled || self.matching_enabled)
                && (!self.enabled || self.idle_seconds > 0)
                && (!self.consolidation_enabled || self.enabled)
                && (!self.matching_enabled || self.consolidation_enabled)
                && (!self.cross_session_enabled || self.consolidation_enabled)
                && [
                    self.idle_seconds,
                    self.pending_inputs,
                    self.experiences,
                    self.patterns,
                    self.matches
                ]
                .iter()
                .all(|n| *n <= i64::MAX as u64),
            crate::i18n::label("deerflow.learning_state.invalid_status")
        );
        Ok(())
    }

    fn summary(&self) -> String {
        let on = |enabled| {
            if enabled {
                crate::i18n::label("deerflow.schedules.enabled")
            } else {
                crate::i18n::label("deerflow.team.close")
            }
        };
        tr!(
            "deerflow.learning_state.summary",
            contribution = if self.enabled {
                crate::i18n::label("deerflow.learning_state.active")
            } else {
                crate::i18n::label("deerflow.learning_state.disabled")
            },
            extract = on(self.enabled),
            group = on(self.consolidation_enabled),
            match_status = on(self.matching_enabled),
            shared = on(self.cross_session_enabled),
            mode = crate::i18n::label("deerflow.auto_patch.auto_publish"),
            idle = self.idle_seconds,
            pending = self.pending_inputs,
            experiences = self.experiences,
            patterns = self.patterns,
            matches = self.matches,
            worker = match self.running {
                Some(true) => crate::i18n::label("deerflow.auto_patch.running"),
                Some(false) => crate::i18n::label("deerflow.learning.offline"),
                None => crate::i18n::label("deerflow.learning_state.unknown"),
            }
        )
    }
}

#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
pub(super) struct Control {
    pub(super) session_id: String,
    pub(super) contribute: bool,
    pub(super) workspace_shared: bool,
    pub(super) consent_epoch: u64,
}

impl Control {
    fn validate(&self, session: &str) -> anyhow::Result<()> {
        anyhow::ensure!(
            self.session_id == session
                && identity(session)
                && self.consent_epoch < i64::MAX as u64
                && (!self.workspace_shared || self.contribute),
            crate::i18n::label("deerflow.learning_state.invalid_control")
        );
        Ok(())
    }
}

#[derive(Deserialize)]
struct Recipe {
    kind: String,
    goal: String,
    applicability: String,
    #[serde(default)]
    problem: String,
    resolution: String,
    steps: Vec<String>,
    verification: String,
    outcome: String,
    references: Vec<String>,
}

impl Recipe {
    fn validate(&self) -> anyhow::Result<()> {
        anyhow::ensure!(
            matches!(
                self.kind.as_str(),
                "correction_chain" | "proven_recipe" | "capability_gap" | "trigger_mismatch"
            ) && text(&self.goal, 1000, true)
                && text(&self.applicability, 2000, true)
                && text(&self.problem, 2000, self.kind == "correction_chain")
                && text(&self.resolution, 4000, true)
                && text(&self.verification, 2000, true)
                && (1..=12).contains(&self.steps.len())
                && self.steps.iter().all(|s| text(s, 1000, true))
                && (1..=32).contains(&self.references.len())
                && self.references.iter().all(|r| text(r, 2048, true))
                && self.references.iter().collect::<HashSet<_>>().len() == self.references.len()
                && matches!(
                    self.outcome.as_str(),
                    "observed_execution" | "user_reported" | "unresolved"
                )
                && (self.kind != "proven_recipe" || self.outcome == "observed_execution"),
            crate::i18n::label("deerflow.learning_state.invalid_experience")
        );
        Ok(())
    }

    fn detail(&self) -> String {
        let kind = match self.kind.as_str() {
            "correction_chain" => crate::i18n::label("deerflow.learning_state.correction"),
            "proven_recipe" => crate::i18n::label("deerflow.learning_state.recipe"),
            "capability_gap" => crate::i18n::label("deerflow.learning_state.gap"),
            _ => crate::i18n::label("deerflow.learning_state.trigger"),
        };
        let outcome = match self.outcome.as_str() {
            "observed_execution" => crate::i18n::label("deerflow.learning_state.completed"),
            "user_reported" => crate::i18n::label("deerflow.learning_state.reported"),
            _ => crate::i18n::label("deerflow.learning_state.unresolved_sample"),
        };
        let steps = self
            .steps
            .iter()
            .enumerate()
            .map(|(i, step)| format!("{}. {step}", i + 1))
            .collect::<Vec<_>>()
            .join("\n");
        tr!(
            "deerflow.learning_state.recipe_detail",
            kind = kind,
            goal = self.goal,
            conditions = self.applicability,
            problem = self.problem,
            method = self.resolution,
            steps = steps,
            verification = self.verification,
            outcome = outcome,
            refs = self.references.join("\n")
        )
    }
}

#[derive(Deserialize)]
struct Experience {
    id: String,
    session_id: String,
    episode_id: String,
    revision: u64,
    origin: String,
    quality: String,
    experience: Recipe,
    created_at: String,
}

#[derive(Deserialize)]
struct Pattern {
    id: String,
    session_id: String,
    revision: u64,
    origin: String,
    quality: String,
    representative_id: String,
    experience: Recipe,
    experience_ids: Vec<String>,
    episode_ids: Vec<String>,
    support_episodes: usize,
    observed_episodes: usize,
    evidence_state: String,
    source_state: String,
    conflicts_with: Vec<String>,
    updated_at: String,
    #[serde(default)]
    review: Option<PatternReview>,
}

#[derive(Clone, Deserialize)]
pub(super) struct PatternReview {
    pattern_id: String,
    pattern_revision: u64,
    state_version: u64,
    ignored: bool,
    adjudication_revision: u64,
    adjudication_id: String,
}

impl PatternReview {
    fn validate(&self, id: &str) -> anyhow::Result<()> {
        anyhow::ensure!(
            self.pattern_id == id
                && named_digest(id, "lpat_")
                && version(self.pattern_revision)
                && self.state_version < i64::MAX as u64
                && self.adjudication_revision <= self.pattern_revision
                && (self.adjudication_revision == 0) == self.adjudication_id.is_empty()
                && (self.adjudication_id.is_empty()
                    || named_digest(&self.adjudication_id, "ladj_")),
            crate::i18n::label("deerflow.learning_state.invalid_review")
        );
        Ok(())
    }

    fn detail(&self) -> String {
        tr!(
            "deerflow.learning_state.review",
            version = self.state_version,
            control = if self.ignored {
                crate::i18n::label("deerflow.learning_state.ignored")
            } else {
                crate::i18n::label("deerflow.learning_state.allowed")
            },
            assessment = self.adjudication_id,
            revision = self.adjudication_revision
        )
    }
}

#[derive(Deserialize, Serialize)]
struct SkillRef {
    #[serde(rename = "sourceId")]
    source_id: String,
    #[serde(rename = "sourceIdentity")]
    source_identity: String,
    name: String,
    version: String,
    hash: String,
}

impl SkillRef {
    fn validate(&self) -> bool {
        identity(&self.source_id)
            && identity(&self.name)
            && digest(&self.source_identity)
            && digest(&self.version)
            && self.hash == self.version
    }

    fn detail(&self) -> String {
        format!(
            "{} / {}\nsource {}\nversion {}",
            self.source_id, self.name, self.source_identity, self.version
        )
    }
}

#[derive(Deserialize)]
struct Match {
    id: String,
    session_id: String,
    origin: String,
    quality: String,
    pattern_id: String,
    pattern_revision: u64,
    relation: String,
    reason: String,
    #[serde(default)]
    suggested_name: String,
    target: Option<Target>,
    head: Option<Head>,
    overlay_base: Option<SkillRef>,
    actual_reads: Vec<SkillRef>,
    evidence_state: String,
    source_state: String,
    created_at: String,
    #[serde(default)]
    review: Option<PatternReview>,
}

#[derive(Clone, Deserialize)]
pub(super) struct Job {
    pub(super) id: String,
    episode_id: String,
    #[serde(default)]
    pattern_id: String,
    #[serde(default)]
    pattern_revision: u64,
    pub(super) kind: String,
    pub(super) state: String,
    pub(super) state_version: u64,
    attempts: u64,
    #[serde(default)]
    pub(super) error_code: String,
    #[serde(default)]
    deadline: String,
}

// Retain only the typed, validated page for language changes. A switch
// must never replay a request or change an action's version conditions.
enum LearningItem {
    Experience(Experience),
    Pattern(Pattern),
    Match(Match),
    Job(Job),
}

impl LearningItem {
    fn row(&self, session: &str, shared: bool) -> anyhow::Result<Row> {
        match self {
            Self::Experience(item) => item.row(session),
            Self::Pattern(item) => item.row(session, shared),
            Self::Match(item) => item.row(session, shared),
            Self::Job(item) => item.row(session),
        }
    }
}

pub(super) struct Row {
    pub(super) id: String,
    pub(super) title: String,
    pub(super) detail: String,
    pub(super) cancel: Option<Value>,
    review: Option<PatternReview>,
    adjudication_allowed: bool,
    source: Option<SourceSelection>,
}

impl Experience {
    fn row(&self, session: &str) -> anyhow::Result<Row> {
        self.experience.validate()?;
        anyhow::ensure!(
            named_digest(&self.id, "lexp_")
                && self.session_id == session
                && identity(&self.episode_id)
                && self.episode_id.starts_with("lep_")
                && self.revision == 1
                && self.origin == "model_extracted"
                && self.quality == "unassessed"
                && time(&self.created_at),
            crate::i18n::label("deerflow.learning_state.invalid_identity")
        );
        Ok(Row {
            title: row_title(&self.experience.goal),
            detail: tr!(
                "deerflow.learning_state.experience_detail",
                id = self.id,
                revision = self.revision,
                session = self.session_id,
                episode = self.episode_id,
                time = self.created_at,
                detail = self.experience.detail()
            ),
            source: Some(SourceSelection {
                kind: "experience",
                id: self.id.clone(),
                revision: self.revision,
                members: vec![self.id.clone()],
            }),
            id: self.id.clone(),
            cancel: None,
            review: None,
            adjudication_allowed: false,
        })
    }
}

impl Pattern {
    fn row(&self, session: &str, shared: bool) -> anyhow::Result<Row> {
        self.experience.validate()?;
        anyhow::ensure!(
            named_digest(&self.id, "lpat_")
                && identity(&self.session_id)
                && (shared || self.session_id == session)
                && version(self.revision)
                && self.origin == "model_extracted"
                && self.quality == "unassessed"
                && self.source_state == "not_revalidated"
                && time(&self.updated_at)
                && (1..=32).contains(&self.experience_ids.len())
                && self
                    .experience_ids
                    .iter()
                    .all(|id| named_digest(id, "lexp_"))
                && self.experience_ids.windows(2).all(|ids| ids[0] < ids[1])
                && self.experience_ids.contains(&self.representative_id)
                && !self.episode_ids.is_empty()
                && self.episode_ids.len() <= self.experience_ids.len()
                && self
                    .episode_ids
                    .iter()
                    .all(|id| identity(id) && id.starts_with("lep_"))
                && self.episode_ids.windows(2).all(|ids| ids[0] < ids[1])
                && self.support_episodes > 0
                && self.support_episodes <= self.episode_ids.len()
                && self.observed_episodes <= self.support_episodes
                && self.conflicts_with.len() <= 16
                && self
                    .conflicts_with
                    .iter()
                    .all(|id| named_digest(id, "lpat_") && *id != self.id)
                && self.conflicts_with.windows(2).all(|ids| ids[0] < ids[1])
                && evidence_label(&self.evidence_state).is_some()
                && (self.evidence_state != "observed_execution" || self.observed_episodes >= 2)
                && (self.evidence_state == "conflicting") == !self.conflicts_with.is_empty(),
            crate::i18n::label("deerflow.learning_state.invalid_pattern")
        );
        if let Some(review) = &self.review {
            review.validate(&self.id)?;
            anyhow::ensure!(
                review.pattern_revision == self.revision,
                crate::i18n::label("deerflow.learning_state.control_mismatch")
            );
        }
        let mut row = Row {
            title: row_title(&tr!(
                "deerflow.learning_state.pattern",
                name = self.experience.goal,
                count = self.support_episodes,
                status = evidence_label(&self.evidence_state).unwrap()
            )),
            detail: tr!(
                "deerflow.learning_state.pattern_detail",
                id = self.id,
                revision = self.revision,
                session = self.session_id,
                updated = self.updated_at,
                independent = self.support_episodes,
                receipts = self.observed_episodes,
                representative = self.representative_id,
                members = self.experience_ids.join("\n"),
                boundaries = self.episode_ids.join("\n"),
                conflicts = self.conflicts_with.join("\n"),
                detail = self.experience.detail()
            ),
            source: Some(SourceSelection {
                kind: "pattern",
                id: self.id.clone(),
                revision: self.revision,
                members: self.experience_ids.clone(),
            }),
            id: self.id.clone(),
            cancel: None,
            review: self.review.clone(),
            adjudication_allowed: matches!(
                self.evidence_state.as_str(),
                "observed_execution" | "insufficient_evidence"
            ),
        };
        if let Some(review) = &row.review {
            row.detail.push_str(&format!("\n\n{}", review.detail()));
        }
        Ok(row)
    }
}

fn capability_name(name: &str) -> bool {
    if name.is_empty() || name.len() > 56 {
        return false;
    }
    let parts = name.split('-').collect::<Vec<_>>();
    parts.len() >= 2
        && parts.iter().all(|part| {
            !part.is_empty()
                && part
                    .bytes()
                    .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit())
                && part.bytes().any(|c| c.is_ascii_lowercase())
                && !(part.len() >= 12
                    && part
                        .bytes()
                        .all(|c| c.is_ascii_digit() || (b'a'..=b'f').contains(&c)))
        })
}

impl Match {
    fn row(&self, session: &str, shared: bool) -> anyhow::Result<Row> {
        let (caption, targeted) = match self.relation.as_str() {
            "body_gap" => (
                crate::i18n::label("deerflow.learning_state.content_gap"),
                true,
            ),
            "trigger_mismatch" => (
                crate::i18n::label("deerflow.learning_state.trigger_gap"),
                true,
            ),
            "already_covered" => (crate::i18n::label("deerflow.learning_state.covered"), true),
            "new_capability" => (
                crate::i18n::label("deerflow.learning_state.new_capability"),
                false,
            ),
            "ambiguous" => (
                crate::i18n::label("deerflow.learning_state.undecided"),
                false,
            ),
            "irrelevant" => (
                crate::i18n::label("deerflow.learning_state.irrelevant"),
                false,
            ),
            _ => anyhow::bail!(crate::i18n::label("deerflow.learning_state.unknown_match")),
        };
        anyhow::ensure!(
            (named_digest(&self.id, "lmatch_") && self.origin == "model_matched"
                || named_digest(&self.id, "ladj_")
                    && self.origin == "host_adjudicated"
                    && targeted)
                && identity(&self.session_id)
                && (shared || self.session_id == session)
                && named_digest(&self.pattern_id, "lpat_")
                && version(self.pattern_revision)
                && self.quality == "unassessed"
                && text(&self.reason, 2000, true)
                && self.source_state == "not_revalidated"
                && evidence_label(&self.evidence_state).is_some()
                && time(&self.created_at)
                && self.target.is_some() == targeted
                && self.head.is_some() == targeted
                && (self.suggested_name.is_empty()
                    || self.relation == "new_capability" && capability_name(&self.suggested_name))
                && self.actual_reads.len() <= 32
                && self.actual_reads.iter().all(SkillRef::validate)
                && (targeted || self.actual_reads.is_empty() && self.overlay_base.is_none()),
            crate::i18n::label("deerflow.learning_state.invalid_match")
        );
        let mut target_text = crate::i18n::label("deerflow.learning_state.no_target").to_owned();
        if let (Some(target), Some(head)) = (&self.target, &self.head) {
            anyhow::ensure!(
                identity(&target.source_id)
                    && identity(&target.name)
                    && digest(&target.source_identity)
                    && matches!(target.scope.as_str(), "workspace" | "global")
                    && (target.scope != "workspace" || text(&target.workspace, 32768, true))
                    && head.exists
                    && head.enabled
                    && digest(&head.version)
                    && version(head.state_version)
                    && self
                        .actual_reads
                        .iter()
                        .all(|r| r.source_id == target.source_id
                            && r.source_identity == target.source_identity
                            && r.name == target.name),
                crate::i18n::label("deerflow.learning_state.invalid_target")
            );
            target_text = tr!(
                "deerflow.learning_state.target",
                source = target.source_id,
                skill = target.name,
                name = target.scope,
                source_id = target.source_identity,
                workspace = target.workspace,
                head = head.version,
                version = head.state_version,
                managed = if head.managed {
                    crate::i18n::label("deerflow.learning_state.managed")
                } else {
                    crate::i18n::label("deerflow.learning_state.unmanaged")
                }
            );
            if let Some(base) = &self.overlay_base {
                anyhow::ensure!(
                    base.validate()
                        && head.managed
                        && base.source_id == target.source_id
                        && base.source_identity == target.source_identity
                        && base.name == target.name,
                    crate::i18n::label("deerflow.learning_state.invalid_override")
                );
                target_text.push_str(&tr!(
                    "deerflow.learning_state.override_base",
                    base = base.version
                ));
            }
        }
        let reads = if self.actual_reads.is_empty() {
            crate::i18n::label("deerflow.learning_state.no_read").to_owned()
        } else {
            self.actual_reads
                .iter()
                .map(SkillRef::detail)
                .collect::<Vec<_>>()
                .join("\n\n")
        };
        if let Some(review) = &self.review {
            review.validate(&self.pattern_id)?;
            anyhow::ensure!(
                review.pattern_revision >= self.pattern_revision,
                crate::i18n::label("deerflow.learning_state.revision_ahead")
            );
        }
        let mut row = Row {
            title: row_title(&format!(
                "{caption} · {}",
                self.target
                    .as_ref()
                    .map(|t| t.name.as_str())
                    .unwrap_or(&self.suggested_name)
            )),
            detail: tr!(
                "deerflow.learning_state.match_detail",
                id = self.id,
                session = self.session_id,
                pattern = self.pattern_id,
                revision = self.pattern_revision,
                recorded = self.created_at,
                origin = if self.origin == "host_adjudicated" {
                    crate::i18n::label("deerflow.learning_state.manual")
                } else {
                    crate::i18n::label("deerflow.learning_state.model")
                },
                evidence = evidence_label(&self.evidence_state).unwrap(),
                rationale = self.reason,
                target_text = target_text,
                name = self.suggested_name,
                reads = reads
            ),
            id: self.id.clone(),
            cancel: None,
            review: self.review.clone(),
            adjudication_allowed: false,
            source: None,
        };
        if let Some(review) = &row.review {
            row.detail.push_str(&format!("\n\n{}", review.detail()));
        }
        if row
            .review
            .as_ref()
            .is_some_and(|review| review.pattern_revision != self.pattern_revision)
        {
            row.review = None;
        }
        Ok(row)
    }
}

impl Job {
    pub(super) fn row(&self, session: &str) -> anyhow::Result<Row> {
        let kind = match self.kind.as_str() {
            "experience_extract" => crate::i18n::label("deerflow.learning_state.extract"),
            "experience_consolidate" => crate::i18n::label("deerflow.learning_state.group"),
            "skill_match" => crate::i18n::label("deerflow.learning_state.matches"),
            _ => anyhow::bail!(crate::i18n::label("deerflow.learning_state.unknown_job")),
        };
        let state = match self.state.as_str() {
            "queued" => crate::i18n::label("deerflow.inspector.pending"),
            "retry" => crate::i18n::label("deerflow.learning_state.waiting"),
            "running" => crate::i18n::label("deerflow.tasks.running"),
            "completed" => crate::i18n::label("deerflow.tasks.completed"),
            "failed" => crate::i18n::label("team.status.failed"),
            "cancelled" => crate::i18n::label("deerflow.tasks.cancelled"),
            _ => anyhow::bail!(crate::i18n::label("deerflow.learning_state.unknown_state")),
        };
        let matching = self.kind == "skill_match";
        anyhow::ensure!(
            identity(&self.id)
                && self.id.starts_with("smj_")
                && version(self.state_version)
                && self.attempts <= i64::MAX as u64
                && text(&self.error_code, 128, false)
                && (self.deadline.is_empty() || time(&self.deadline))
                && if matching {
                    self.episode_id.is_empty()
                        && named_digest(&self.pattern_id, "lpat_")
                        && version(self.pattern_revision)
                } else {
                    identity(&self.episode_id)
                        && self.episode_id.starts_with("lep_")
                        && self.pattern_id.is_empty()
                        && self.pattern_revision == 0
                },
            crate::i18n::label("deerflow.learning_state.invalid_job")
        );
        let cancel = matches!(self.state.as_str(), "queued" | "retry" | "running").then(|| json!({
            "operation":"skill.learning.cancel", "session_id":session, "job_id":self.id, "expected_state_version":self.state_version
        }));
        Ok(Row {
            title: format!("{kind} · {state} · {}", self.id),
            detail: tr!(
                "deerflow.learning_state.job_detail",
                id = self.id,
                kind = kind,
                state = state,
                version = self.state_version,
                attempts = self.attempts,
                episode = self.episode_id,
                pattern = self.pattern_id,
                revision = self.pattern_revision,
                code = self.error_code,
                deadline = self.deadline
            ),
            id: self.id.clone(),
            cancel,
            review: None,
            adjudication_allowed: false,
            source: None,
        })
    }
}

#[derive(Default)]
pub(super) struct LearningBrowser {
    pub(super) session_id: Option<String>,
    pub(super) status: Option<Status>,
    pub(super) status_summary: Option<String>,
    pub(super) control: Option<Control>,
    pub(super) diagnostics: Option<Diagnostics>,
    pub(super) diagnostics_expanded: bool,
    pub(super) pane: Pane,
    pub(super) scope: Scope,
    pub(super) rows: Vec<Row>,
    items: Vec<LearningItem>,
    pub(super) loaded: bool,
    pub(super) selected: Option<String>,
    pub(super) nav: PageNav,
    pub(super) last_result: Option<String>,
    pub(super) reconciliation: Option<String>,
    selection_generation: u64,
    requested_generation: Option<u64>,
    pending: Option<Value>,
    pending_generation: Option<u64>,
    creation_retry: Option<Value>,
    source_detail: Option<(Value, SourceDetail, String)>,
    source_requested: Option<Value>,
}

impl LearningBrowser {
    pub(super) fn refresh_localized_text(&mut self) {
        self.status_summary = self.status.as_ref().map(Status::summary);
        let Some(session) = self.session_id.as_deref() else {
            return;
        };
        let shared = self.scope == Scope::Workspace;
        for (row, item) in self.rows.iter_mut().zip(&self.items) {
            if let Ok(localized) = item.row(session, shared)
                && row.id == localized.id
            {
                row.title = localized.title;
                row.detail = localized.detail;
            }
        }
        if let Some((request, source, text)) = &mut self.source_detail
            && let Ok(localized) = source.detail(request)
        {
            *text = localized;
        }
    }

    fn clear_page(&mut self) {
        self.rows.clear();
        self.items.clear();
        self.nav = PageNav::default();
        self.loaded = false;
        self.selected = None;
        self.requested_generation = None;
        self.creation_retry = None;
        self.source_detail = None;
        self.source_requested = None;
        self.selection_generation += 1;
    }

    pub(super) fn invalidate(&mut self) {
        self.status = None;
        self.status_summary = None;
        self.control = None;
        self.diagnostics = None;
        self.diagnostics_expanded = false;
        self.scope = Scope::Session;
        self.last_result = None;
        self.reconciliation = None;
        self.clear_page();
        // Preserve sent action identity even when its session or service is no
        // longer selected. A late receipt cannot authorize the new selection.
    }

    pub(super) fn set_session(&mut self, session: Option<&str>) {
        let session = session.filter(|s| identity(s));
        if self.session_id.as_deref() != session {
            self.invalidate();
            self.session_id = session.map(str::to_owned);
        }
    }

    pub(super) fn workspace_available(&self) -> bool {
        self.status
            .as_ref()
            .is_some_and(|s| s.cross_session_enabled)
            && self.control.as_ref().is_some_and(|c| {
                c.contribute
                    && c.workspace_shared
                    && self.session_id.as_deref() == Some(&c.session_id)
            })
    }

    pub(super) fn choose_pane(&mut self, pane: Pane) {
        if self.pane != pane {
            self.pane = pane;
            if !pane.supports_workspace() {
                self.scope = Scope::Session;
            }
            self.clear_page();
        }
    }

    pub(super) fn choose_scope(&mut self, scope: Scope) -> bool {
        if scope == Scope::Workspace
            && (!self.pane.supports_workspace() || !self.workspace_available())
        {
            return false;
        }
        if self.scope != scope {
            self.scope = scope;
            self.clear_page();
        }
        true
    }

    pub(super) fn page_request(&self) -> Option<Value> {
        let session = self.session_id.as_ref()?;
        let scope = if self.scope == Scope::Workspace {
            if !self.pane.supports_workspace() || !self.workspace_available() {
                return None;
            }
            "workspace."
        } else {
            ""
        };
        Some(
            json!({"operation":format!("skill.learning.{scope}{}", self.pane.suffix()), "session_id":session, "limit":PAGE_SIZE}),
        )
    }

    pub(super) fn diagnostics_request(&self) -> Option<Value> {
        self.session_id
            .as_deref()
            .map(learning_diagnostics::request)
    }

    pub(super) fn extraction_retry_request(&self, job_id: &str) -> Option<Value> {
        let diagnostics = self.diagnostics.as_ref()?;
        let control = self.control.as_ref()?;
        if self.session_id.as_deref() != Some(&diagnostics.session_id)
            || !control.contribute
            || control.consent_epoch != diagnostics.consent_epoch
            || control.session_id != diagnostics.session_id
            || !self.status.as_ref().is_some_and(|s| s.enabled)
        {
            return None;
        }
        diagnostics.retry_request(job_id)
    }

    pub(super) fn select_row(&mut self, id: &str) {
        if self.selected.as_deref() != Some(id) && self.rows.iter().any(|row| row.id == id) {
            self.selected = Some(id.to_owned());
            self.source_detail = None;
            self.source_requested = None;
            self.creation_retry = None;
            self.selection_generation += 1;
        }
    }

    pub(super) fn source_members(&self) -> &[String] {
        if !self.loaded || self.scope == Scope::Workspace && !self.workspace_available() {
            return &[];
        }
        self.rows
            .iter()
            .find(|row| self.selected.as_ref() == Some(&row.id))
            .and_then(|row| row.source.as_ref())
            .map_or(&[], |source| source.members.as_slice())
    }

    pub(super) fn source_request(&self, member: &str) -> Option<Value> {
        if self.pending.is_some() || !self.source_members().iter().any(|id| id == member) {
            return None;
        }
        let source = self
            .rows
            .iter()
            .find(|row| self.selected.as_ref() == Some(&row.id))?
            .source
            .as_ref()?;
        Some(
            json!({"operation":"skill.learning.source.get", "session_id":self.session_id.as_ref()?,
            "source":{"kind":source.kind, "id":source.id, "expected_revision":source.revision,
                "scope":if self.scope == Scope::Workspace { "workspace" } else { "session" }, "experience_id":member}}),
        )
    }

    pub(super) fn source_detail(&self) -> Option<&str> {
        let (request, _, detail) = self.source_detail.as_ref()?;
        let member = request["source"]["experience_id"].as_str()?;
        (self.source_request(member).as_ref() == Some(request)).then_some(detail.as_str())
    }

    pub(super) fn source_selected(&self, member: &str) -> bool {
        self.source_detail
            .as_ref()
            .is_some_and(|(request, _, _)| request["source"]["experience_id"] == member)
    }

    pub(super) fn sharing_request(&self, shared: bool) -> Option<Value> {
        let control = self.control.as_ref()?;
        if self.pending.is_some()
            || self.session_id.as_deref() != Some(&control.session_id)
            || control.consent_epoch >= i64::MAX as u64 - 1
            || shared == control.workspace_shared
            || shared
                && (!control.contribute
                    || !self
                        .status
                        .as_ref()
                        .is_some_and(|s| s.cross_session_enabled))
        {
            return None;
        }
        Some(
            json!({"operation":"skill.learning.control.set", "session_id":control.session_id,
            "control":{"contribute":true, "workspace_shared":shared, "expected_epoch":control.consent_epoch}}),
        )
    }

    pub(super) fn episode_request(&self) -> Option<Value> {
        let control = self.control.as_ref()?;
        if self.pending.is_some()
            || !control.contribute
            || self.session_id.as_deref() != Some(&control.session_id)
            || !self.status.as_ref().is_some_and(|s| s.enabled)
        {
            return None;
        }
        Some(json!({"operation":"skill.learning.episode.start", "session_id":control.session_id}))
    }

    fn selected_review(&self) -> Option<(&Row, &PatternReview)> {
        if self.pending.is_some()
            || !self.loaded
            || !matches!(self.pane, Pane::Patterns | Pane::Matches)
            || self.scope == Scope::Workspace && !self.workspace_available()
        {
            return None;
        }
        let row = self
            .rows
            .iter()
            .find(|row| self.selected.as_ref() == Some(&row.id))?;
        let review = row.review.as_ref()?;
        (review.state_version < i64::MAX as u64 - 1).then_some((row, review))
    }

    fn review_fields(&self) -> Option<Value> {
        let (_, review) = self.selected_review()?;
        Some(
            json!({"pattern_id":review.pattern_id, "expected_pattern_revision":review.pattern_revision,
            "expected_state_version":review.state_version, "scope":if self.scope == Scope::Workspace { "workspace" } else { "session" }}),
        )
    }

    pub(super) fn creation_retry_prepare_request(&self, previous: &str) -> Option<Value> {
        let (row, review) = self.selected_review()?;
        if self.pane != Pane::Patterns
            || !row.adjudication_allowed
            || review.ignored
            || !self
                .status
                .as_ref()
                .is_some_and(|s| s.matching_enabled && s.proposal_discovery_enabled)
            || !identity(previous)
            || !previous.starts_with("smj_")
        {
            return None;
        }
        let mut fields = self.review_fields()?;
        fields["previous_generation_id"] = json!(previous);
        Some(
            json!({"operation":"skill.learning.creation_retry.prepare", "session_id":self.session_id.as_ref()?, "retry":fields}),
        )
    }

    fn creation_retry_request_with_key(&self, key: &str) -> Option<Value> {
        let prepared = self.creation_retry.as_ref()?;
        let mut fields = prepared["request"].clone();
        let previous = fields["previous_generation_id"].as_str()?;
        let observation = self.creation_retry_prepare_request(previous)?;
        for key in [
            "pattern_id",
            "expected_pattern_revision",
            "expected_state_version",
            "scope",
            "previous_generation_id",
        ] {
            if observation["retry"][key] != fields[key] {
                return None;
            }
        }
        fields["request_key"] = json!(key);
        Some(
            json!({"operation":"skill.learning.creation_retry.enqueue", "session_id":self.session_id.as_ref()?, "retry":fields}),
        )
    }

    pub(super) fn creation_retry_request(&self) -> Option<Value> {
        self.creation_retry_request_with_key(&uuid::Uuid::new_v4().to_string())
    }

    pub(super) fn creation_retry_caption(&self) -> Option<String> {
        let prepared = self.creation_retry.as_ref()?;
        Some(tr!(
            "deerflow.learning_state.retry",
            job = prepared["request"]["previous_generation_id"],
            state = prepared["previous_generation_state"],
            proposal = prepared["request"]["previous_proposal_id"],
            status = prepared["previous_proposal_status"],
            source = prepared["request"]["target"]["source_id"],
            skill = prepared["request"]["target"]["name"],
            source_id = prepared["request"]["target"]["source_identity"],
            retries = prepared["retry"]["retry_number"],
            limit = prepared["max_retries"],
            reservation = prepared["retry"]["evidence_reservation_id"]
        ))
    }

    fn can_creation_retry(&self, request: &Value) -> bool {
        let Some(key) = request["retry"]["request_key"].as_str() else {
            return false;
        };
        if uuid::Uuid::parse_str(key).is_err() {
            return false;
        }
        self.creation_retry_request_with_key(key).as_ref() == Some(request)
    }

    pub(super) fn ignore_request(&self) -> Option<Value> {
        let (_, review) = self.selected_review()?;
        let mut fields = self.review_fields()?;
        fields["ignored"] = json!(!review.ignored);
        fields["request_key"] = json!(uuid::Uuid::new_v4().to_string());
        Some(
            json!({"operation":"skill.learning.pattern.ignore", "session_id":self.session_id.as_ref()?, "review":fields}),
        )
    }

    pub(super) fn adjudication_request(
        &self,
        target: Value,
        head: Value,
        overlay: Value,
        relation: &str,
    ) -> Option<Value> {
        let (row, review) = self.selected_review()?;
        if self.pane != Pane::Patterns
            || !row.adjudication_allowed
            || review.ignored
            || !self.status.as_ref().is_some_and(|s| s.matching_enabled)
            || !matches!(
                relation,
                "body_gap" | "trigger_mismatch" | "already_covered"
            )
        {
            return None;
        }
        let mut fields = self.review_fields()?;
        fields["request_key"] = json!(uuid::Uuid::new_v4().to_string());
        fields["target"] = target;
        fields["expected_head"] = head;
        fields["overlay_base"] = overlay;
        fields["relation"] = json!(relation);
        fields["reason"] = json!(
            "User explicitly selects this existing skill and relation in the learning review UI. Quality remains unassessed."
        );
        Some(
            json!({"operation":"skill.learning.pattern.adjudicate", "session_id":self.session_id.as_ref()?, "review":fields}),
        )
    }

    fn can_review(&self, request: &Value) -> bool {
        if request["session_id"].as_str() != self.session_id.as_deref() {
            return false;
        }
        let (Some(fields), Some((row, review))) = (self.review_fields(), self.selected_review())
        else {
            return false;
        };
        if [
            "pattern_id",
            "expected_pattern_revision",
            "expected_state_version",
            "scope",
        ]
        .iter()
        .any(|key| request["review"][key] != fields[key])
            || !request["review"]["request_key"]
                .as_str()
                .is_some_and(|k| text(k, 128, true))
        {
            return false;
        }
        if request["operation"] == "skill.learning.pattern.ignore" {
            return request["review"]["ignored"].as_bool() == Some(!review.ignored);
        }
        self.pane == Pane::Patterns
            && row.adjudication_allowed
            && !review.ignored
            && self.status.as_ref().is_some_and(|s| s.matching_enabled)
            && matches!(
                request["review"]["relation"].as_str(),
                Some("body_gap" | "trigger_mismatch" | "already_covered")
            )
            && request["review"]["target"].is_object()
            && request["review"]["expected_head"]["exists"] == true
            && request["review"]["expected_head"]["enabled"] == true
    }

    pub(super) fn can_begin(&self, request: &Value) -> bool {
        if !is_operation(request) {
            return true;
        }
        if mutation(request) {
            if self.pending.is_some() {
                return review_mutation(request) && self.pending.as_ref() == Some(request);
            }
            return match request["operation"].as_str() {
                Some("skill.learning.control.set") => request["control"]["workspace_shared"]
                    .as_bool()
                    .is_some_and(|shared| self.sharing_request(shared).as_ref() == Some(request)),
                Some("skill.learning.episode.start") => {
                    self.episode_request().as_ref() == Some(request)
                }
                Some("skill.learning.cancel") => {
                    self.loaded
                        && self.scope == Scope::Session
                        && self.pane == Pane::Jobs
                        && self
                            .rows
                            .iter()
                            .any(|row| row.cancel.as_ref() == Some(request))
                }
                Some("skill.learning.extraction.retry") => {
                    request["job_id"]
                        .as_str()
                        .and_then(|id| self.extraction_retry_request(id))
                        .as_ref()
                        == Some(request)
                }
                Some("skill.learning.pattern.ignore" | "skill.learning.pattern.adjudicate") => {
                    self.can_review(request)
                }
                Some("skill.learning.creation_retry.enqueue") => self.can_creation_retry(request),
                _ => false,
            };
        }
        if self.is_reconciliation(request) {
            return true;
        }
        if request["operation"] == "skill.learning.status" {
            return true;
        }
        if request["session_id"].as_str() != self.session_id.as_deref() || self.session_id.is_none()
        {
            return false;
        }
        if request["operation"] == "skill.learning.control.get" {
            return true;
        }
        if request["operation"] == "skill.learning.diagnostics" {
            return self.diagnostics_request().as_ref() == Some(request);
        }
        if request["operation"] == "skill.learning.creation_retry.prepare" {
            return request["retry"]["previous_generation_id"]
                .as_str()
                .and_then(|id| self.creation_retry_prepare_request(id))
                .as_ref()
                == Some(request);
        }
        if request["operation"] == "skill.learning.source.get" {
            return request["source"]["experience_id"]
                .as_str()
                .and_then(|id| self.source_request(id))
                .as_ref()
                == Some(request);
        }
        self.page_request().is_some_and(|page| {
            page["operation"] == request["operation"]
                && request["limit"].as_u64() == Some(PAGE_SIZE as u64)
        })
    }

    pub(super) fn begin(&mut self, request: &Value) {
        if is_operation(request) {
            if sources_changed(request)
                || self
                    .page_request()
                    .is_some_and(|page| page["operation"] == request["operation"])
            {
                self.source_detail = None;
                self.source_requested = None;
            }
            if request["operation"] == "skill.learning.creation_retry.prepare" {
                self.creation_retry = None;
            }
            if request["operation"] == "skill.learning.source.get" {
                self.source_detail = None;
                self.source_requested = Some(request.clone());
            }
            self.requested_generation = Some(self.selection_generation);
            if mutation(request) && self.pending.is_none() {
                self.pending = Some(request.clone());
                self.pending_generation = Some(self.selection_generation);
            }
        }
    }

    pub(super) fn definitive_failure(&mut self, request: &Value) {
        if self.pending.as_ref() == Some(request) {
            self.pending = None;
            self.pending_generation = None;
            self.reconciliation = None;
        }
    }

    pub(super) fn pending_request(&self) -> Option<&Value> {
        self.pending.as_ref()
    }

    pub(super) fn pending_sources_changed(&self) -> bool {
        self.pending.as_ref().is_some_and(sources_changed)
    }

    pub(super) fn reconciliation_request(&self) -> Option<Value> {
        let pending = self.pending.as_ref()?;
        let operation = match pending["operation"].as_str()? {
            "skill.learning.control.set" => "skill.learning.control.get",
            "skill.learning.cancel" => "skill.learning.jobs",
            "skill.learning.extraction.retry" => {
                return Some(learning_diagnostics::request(
                    pending["session_id"].as_str()?,
                ));
            }
            // There is no current-boundary query or replay receipt. Never
            // claim that a different read proves episode.start did not run.
            _ => return None,
        };
        let mut request = json!({"operation":operation, "session_id":pending["session_id"]});
        if operation == "skill.learning.jobs" {
            request["limit"] = json!(PAGE_SIZE);
        }
        Some(request)
    }

    pub(super) fn is_reconciliation(&self, request: &Value) -> bool {
        self.reconciliation_request().as_ref() == Some(request)
    }

    fn current_response(&self, request: &Value) -> bool {
        self.requested_generation == Some(self.selection_generation)
            && (!session_bound(request)
                || request["session_id"].as_str() == self.session_id.as_deref())
    }

    pub(super) fn accept(&mut self, request: &Value, data: Value) -> anyhow::Result<()> {
        if mutation(request) {
            return self.accept_mutation(request, data);
        }
        if self.is_reconciliation(request) {
            self.accept_reconciliation(request, &data)?;
            if matches!(
                request["operation"].as_str(),
                Some("skill.learning.jobs" | "skill.learning.diagnostics")
            ) {
                return Ok(());
            }
        }
        if !self.current_response(request) {
            return Ok(());
        }
        match request["operation"].as_str() {
            Some("skill.learning.diagnostics") => {
                let session = self.session_id.as_deref().ok_or_else(|| {
                    anyhow::anyhow!(crate::i18n::label("deerflow.learning_state.select_chat"))
                })?;
                let diagnostics = Diagnostics::read(data, session)?;
                self.diagnostics = Some(diagnostics);
            }
            Some("skill.learning.source.get") => {
                if self.source_requested.as_ref() != Some(request) || !self.can_begin(request) {
                    return Ok(());
                }
                anyhow::ensure!(
                    serde_json::to_vec(&data)?.len() <= 512 << 10,
                    crate::i18n::label("deerflow.learning_state.source_limit")
                );
                let source: SourceDetail = serde_json::from_value(data)?;
                let detail = source.detail(request)?;
                self.source_detail = Some((request.clone(), source, detail));
                self.source_requested = None;
            }
            Some("skill.learning.status") => {
                let status: Status = serde_json::from_value(data)?;
                status.validate()?;
                self.status_summary = Some(status.summary());
                self.status = Some(status);
                if self.scope == Scope::Workspace && !self.workspace_available() {
                    self.scope = Scope::Session;
                    self.clear_page();
                }
            }
            Some("skill.learning.control.get") => {
                let session = self.session_id.as_deref().ok_or_else(|| {
                    anyhow::anyhow!(crate::i18n::label("deerflow.learning_state.select_chat"))
                })?;
                let control: Control = serde_json::from_value(data)?;
                control.validate(session)?;
                if self.control.as_ref() != Some(&control) {
                    self.clear_page();
                    self.diagnostics = None;
                }
                self.control = Some(control);
                if self.scope == Scope::Workspace && !self.workspace_available() {
                    self.scope = Scope::Session;
                    self.clear_page();
                }
            }
            Some("skill.learning.creation_retry.prepare") => {
                anyhow::ensure!(
                    self.can_begin(request),
                    crate::i18n::label("deerflow.learning_state.retry_expired")
                );
                let fixed = &data["request"];
                for key in [
                    "pattern_id",
                    "expected_pattern_revision",
                    "expected_state_version",
                    "scope",
                    "previous_generation_id",
                ] {
                    anyhow::ensure!(
                        fixed[key] == request["retry"][key],
                        crate::i18n::label("deerflow.learning_state.retry_mismatch")
                    );
                }
                let target: Target = serde_json::from_value(fixed["target"].clone())?;
                let head: Head = serde_json::from_value(fixed["expected_head"].clone())?;
                let proposal = fixed["previous_proposal_id"].as_str().ok_or_else(|| {
                    anyhow::anyhow!(crate::i18n::label(
                        "deerflow.learning_state.missing_proposal"
                    ))
                })?;
                anyhow::ensure!(
                    identity(&target.source_id)
                        && digest(&target.source_identity)
                        && capability_name(&target.name)
                        && matches!(target.scope.as_str(), "global" | "workspace")
                        && (if target.scope == "workspace" {
                            !target.workspace.is_empty()
                                && target.workspace.len() <= 32768
                                && !target.workspace.contains('\0')
                        } else {
                            target.workspace.is_empty()
                        })
                        && head.version.is_empty()
                        && head.state_version == 0
                        && !head.exists
                        && !head.enabled
                        && !head.managed
                        && fixed["overlay_base"].is_null()
                        && fixed["request_key"] == ""
                        && fixed["expected_generation_state_version"]
                            .as_u64()
                            .is_some_and(version)
                        && fixed["expected_proposal_state_version"]
                            .as_u64()
                            .is_some_and(|v| v < i64::MAX as u64 && (v == 0) == proposal.is_empty())
                        && (proposal.is_empty() || identity(proposal))
                        && matches!(
                            data["previous_generation_state"].as_str(),
                            Some("failed" | "cancelled" | "completed")
                        )
                        && matches!(
                            data["previous_proposal_status"].as_str(),
                            Some("" | "failed" | "rejected")
                        )
                        && (proposal.is_empty() == (data["previous_proposal_status"] == ""))
                        && (data["previous_generation_state"] != "completed"
                            || !proposal.is_empty())
                        && data["retry"]["previous_generation_id"]
                            == fixed["previous_generation_id"]
                        && data["retry"]["evidence_reservation_id"]
                            == fixed["evidence_reservation_id"]
                        && data["retry"]["retry_number"] == fixed["expected_retry_number"]
                        && data["retry"]["evidence_reservation_id"]
                            .as_str()
                            .is_some_and(|id| identity(id) && id.starts_with("sd_"))
                        && data["retry"]["retry_number"]
                            .as_u64()
                            .is_some_and(|v| (1..=3).contains(&v))
                        && data["max_retries"] == 3,
                    crate::i18n::label("deerflow.learning_state.invalid_retry")
                );
                self.creation_retry = Some(data);
            }
            _ => self.accept_page(request, data)?,
        }
        Ok(())
    }

    fn accept_reconciliation(&mut self, request: &Value, data: &Value) -> anyhow::Result<()> {
        let pending = self
            .pending
            .as_ref()
            .ok_or_else(|| anyhow::anyhow!(crate::i18n::label("deerflow.learning_state.ended")))?;
        let session = pending["session_id"].as_str().ok_or_else(|| {
            anyhow::anyhow!(crate::i18n::label(
                "deerflow.learning_state.invalid_session"
            ))
        })?;
        let summary = if request["operation"] == "skill.learning.diagnostics" {
            let diagnostics = Diagnostics::read(data.clone(), session)?;
            let found = diagnostics
                .jobs
                .into_iter()
                .find(|j| pending["job_id"] == j.job.id)
                .map(|j| j.job.row(session).map(|r| r.detail))
                .transpose()?;
            tr!(
                "deerflow.learning_state.reconcile_retry",
                session = session,
                details = found.unwrap_or_else(|| crate::i18n::label(
                    "deerflow.learning_state.job_not_listed"
                )
                .into())
            )
        } else if request["operation"] == "skill.learning.control.get" {
            let control: Control = serde_json::from_value(data.clone())?;
            control.validate(session)?;
            tr!(
                "deerflow.learning_state.reconcile_sharing",
                session = session,
                version = control.consent_epoch,
                sharing = control.workspace_shared,
                original = pending["control"]["expected_epoch"]
            )
        } else {
            let values = data["jobs"].as_array().ok_or_else(|| {
                anyhow::anyhow!(crate::i18n::label("deerflow.learning_state.missing_jobs"))
            })?;
            anyhow::ensure!(
                values.len() <= PAGE_SIZE,
                crate::i18n::label("deerflow.learning_state.job_limit")
            );
            let mut found = None;
            for value in values {
                let job: Job = serde_json::from_value(value.clone())?;
                let row = job.row(session)?;
                if value["id"] == pending["job_id"] {
                    found = Some(row.detail);
                }
            }
            tr!(
                "deerflow.learning_state.reconcile_job",
                session = session,
                details = found.unwrap_or_else(|| {
                    crate::i18n::label("deerflow.learning_state.check_pages").into()
                })
            )
        };
        self.reconciliation = Some(summary);
        Ok(())
    }

    fn accept_mutation(&mut self, request: &Value, data: Value) -> anyhow::Result<()> {
        anyhow::ensure!(
            self.pending.as_ref() == Some(request),
            crate::i18n::label("deerflow.learning_state.request_mismatch")
        );
        let current = self.current_response(request)
            && self.pending_generation == Some(self.selection_generation);
        let session = request["session_id"].as_str().ok_or_else(|| {
            anyhow::anyhow!(crate::i18n::label(
                "deerflow.learning_state.session_missing"
            ))
        })?;
        let (control, result) = match request["operation"].as_str() {
            Some("skill.learning.control.set") => {
                let control: Control = serde_json::from_value(data)?;
                control.validate(session)?;
                let expected = request["control"]["expected_epoch"]
                    .as_u64()
                    .ok_or_else(|| {
                        anyhow::anyhow!(crate::i18n::label(
                            "deerflow.learning_state.authorization_missing"
                        ))
                    })?;
                anyhow::ensure!(
                    expected.checked_add(1) == Some(control.consent_epoch)
                        && control.contribute
                        && request["control"]["workspace_shared"] == control.workspace_shared,
                    crate::i18n::label("deerflow.learning_state.sharing_mismatch")
                );
                (
                    Some(control),
                    crate::i18n::label("deerflow.learning_state.sharing_saved").to_owned(),
                )
            }
            Some("skill.learning.episode.start") => {
                let episode = data["episode_id"].as_str().ok_or_else(|| {
                    anyhow::anyhow!(crate::i18n::label(
                        "deerflow.learning_state.boundary_missing"
                    ))
                })?;
                anyhow::ensure!(
                    identity(episode) && episode.starts_with("lep_"),
                    crate::i18n::label("deerflow.learning_state.invalid_boundary")
                );
                (
                    None,
                    tr!(
                        "deerflow.learning_state.boundary_confirmed",
                        episode = episode
                    ),
                )
            }
            Some("skill.learning.cancel") => {
                anyhow::ensure!(
                    data["cancelled"] == true,
                    crate::i18n::label("deerflow.learning_state.cancel_unconfirmed")
                );
                (
                    None,
                    crate::i18n::label("deerflow.learning_state.cancelled").to_owned(),
                )
            }
            Some("skill.learning.extraction.retry") => {
                let job: Job = serde_json::from_value(data["job"].clone())?;
                job.clone().row(session)?;
                anyhow::ensure!(
                    request["job_id"] == job.id
                        && job.kind == "experience_extract"
                        && job.state == "queued"
                        && request["expected_state_version"]
                            .as_u64()
                            .and_then(|v| v.checked_add(1))
                            == Some(job.state_version),
                    crate::i18n::label("deerflow.learning_state.retry_receipt")
                );
                (None, tr!("deerflow.learning_state.requeued", id = job.id))
            }
            Some("skill.learning.pattern.ignore" | "skill.learning.pattern.adjudicate") => {
                let review: PatternReview = serde_json::from_value(data["review"].clone())?;
                let original = &request["review"];
                review.validate(original["pattern_id"].as_str().ok_or_else(|| {
                    anyhow::anyhow!(crate::i18n::label(
                        "deerflow.learning_state.pattern_missing"
                    ))
                })?)?;
                anyhow::ensure!(
                    original["expected_state_version"]
                        .as_u64()
                        .and_then(|v| v.checked_add(1))
                        == Some(review.state_version)
                        && original["expected_pattern_revision"].as_u64()
                            == Some(review.pattern_revision),
                    crate::i18n::label("deerflow.learning_state.receipt_mismatch")
                );
                if request["operation"] == "skill.learning.pattern.ignore" {
                    anyhow::ensure!(
                        original["ignored"] == review.ignored && review.adjudication_id.is_empty(),
                        crate::i18n::label("deerflow.learning_state.ignore_mismatch")
                    );
                } else {
                    anyhow::ensure!(
                        !review.ignored
                            && data["match"]["id"] == review.adjudication_id
                            && data["match"]["origin"] == "host_adjudicated"
                            && data["match"]["quality"] == "unassessed"
                            && data["match"]["pattern_id"] == review.pattern_id
                            && data["match"]["pattern_revision"] == review.pattern_revision
                            && data["match"]["target"] == original["target"]
                            && data["match"]["head"] == original["expected_head"]
                            && data["match"]["overlay_base"] == original["overlay_base"]
                            && data["match"]["source_state"] == "checked_at_adjudication"
                            && review.adjudication_revision == review.pattern_revision
                            && data["match"]["relation"] == original["relation"],
                        crate::i18n::label("deerflow.learning_state.manual_mismatch")
                    );
                }
                (
                    None,
                    tr!(
                        "deerflow.learning_state.confirmed",
                        version = review.state_version
                    ),
                )
            }
            Some("skill.learning.creation_retry.enqueue") => {
                let original = &request["retry"];
                let review: PatternReview = serde_json::from_value(data["review"].clone())?;
                review.validate(original["pattern_id"].as_str().ok_or_else(|| {
                    anyhow::anyhow!(crate::i18n::label(
                        "deerflow.learning_state.pattern_missing"
                    ))
                })?)?;
                anyhow::ensure!(
                    data["id"]
                        .as_str()
                        .is_some_and(|id| named_digest(id, "lretry_"))
                        && original["expected_state_version"]
                            .as_u64()
                            .and_then(|v| v.checked_add(1))
                            == Some(review.state_version)
                        && original["expected_pattern_revision"] == review.pattern_revision
                        && !review.ignored
                        && data["generation_id"]
                            .as_str()
                            .is_some_and(|id| identity(id) && id.starts_with("smj_"))
                        && data["generation_id"] != original["previous_generation_id"]
                        && data["discovery_id"]
                            .as_str()
                            .is_some_and(|id| identity(id) && id.starts_with("sd_"))
                        && data["discovery_id"] != original["evidence_reservation_id"]
                        && data["retry"]["previous_generation_id"]
                            == original["previous_generation_id"]
                        && data["retry"]["evidence_reservation_id"]
                            == original["evidence_reservation_id"]
                        && data["retry"]["retry_number"] == original["expected_retry_number"]
                        && data["retry"]["evidence_reservation_id"]
                            .as_str()
                            .is_some_and(|id| identity(id) && id.starts_with("sd_"))
                        && data["retry"]["retry_number"]
                            .as_u64()
                            .is_some_and(|v| (1..=3).contains(&v)),
                    crate::i18n::label("deerflow.learning_state.creation_mismatch")
                );
                (
                    None,
                    tr!(
                        "deerflow.learning_state.creation_queued",
                        job = data["generation_id"]
                    ),
                )
            }
            _ => anyhow::bail!(crate::i18n::label("deerflow.learning_state.unknown_action")),
        };
        self.pending = None;
        self.pending_generation = None;
        if current {
            self.clear_page();
            self.diagnostics = None;
            if let Some(control) = control {
                self.control = Some(control);
            }
            if self.scope == Scope::Workspace && !self.workspace_available() {
                self.scope = Scope::Session;
            }
            self.last_result = Some(result);
        }
        Ok(())
    }

    fn accept_page(&mut self, request: &Value, data: Value) -> anyhow::Result<()> {
        anyhow::ensure!(
            self.can_begin(request),
            crate::i18n::label("deerflow.learning_state.query_changed")
        );
        let session = self.session_id.as_deref().ok_or_else(|| {
            anyhow::anyhow!(crate::i18n::label("deerflow.learning_state.select_chat"))
        })?;
        let shared = self.scope == Scope::Workspace;
        let values = data[self.pane.suffix()].as_array().ok_or_else(|| {
            anyhow::anyhow!(crate::i18n::label("deerflow.learning_state.missing_items"))
        })?;
        anyhow::ensure!(
            values.len() <= PAGE_SIZE,
            crate::i18n::label("deerflow.learning_state.page_limit")
        );
        let mut rows = Vec::with_capacity(values.len());
        let mut items = Vec::with_capacity(values.len());
        for value in values {
            let max_bytes = match self.pane {
                Pane::Experiences => 64 << 10,
                Pane::Patterns => 128 << 10,
                Pane::Matches => 32 << 10,
                Pane::Jobs => 4 << 10,
            };
            anyhow::ensure!(
                serde_json::to_vec(value)?.len() <= max_bytes,
                crate::i18n::label("deerflow.learning_state.item_limit")
            );
            let item = match self.pane {
                Pane::Experiences => {
                    LearningItem::Experience(serde_json::from_value(value.clone())?)
                }
                Pane::Patterns => LearningItem::Pattern(serde_json::from_value(value.clone())?),
                Pane::Matches => LearningItem::Match(serde_json::from_value(value.clone())?),
                Pane::Jobs => LearningItem::Job(serde_json::from_value(value.clone())?),
            };
            rows.push(item.row(session, shared)?);
            items.push(item);
        }
        let cursor = request["cursor"].as_str().unwrap_or("");
        let next = data
            .get("next_cursor")
            .map(|v| {
                v.as_str().ok_or_else(|| {
                    anyhow::anyhow!(crate::i18n::label("deerflow.learning_state.invalid_cursor"))
                })
            })
            .transpose()?
            .unwrap_or("");
        anyhow::ensure!(
            cursor.len() <= 128
                && next.len() <= 128
                && rows.windows(2).all(|rows| rows[0].id < rows[1].id)
                && rows.first().is_none_or(|row| row.id.as_str() > cursor)
                && (next.is_empty()
                    || rows.len() == PAGE_SIZE && rows.last().is_some_and(|row| row.id == next)),
            crate::i18n::label("deerflow.learning_state.invalid_order")
        );
        self.nav.accept(request, next, "cursor")?;
        self.rows = rows;
        self.items = items;
        self.loaded = true;
        self.selected = None;
        self.source_detail = None;
        self.source_requested = None;
        self.creation_retry = None;
        Ok(())
    }
}

#[cfg(test)]
#[path = "learning_state_tests.rs"]
mod tests;
