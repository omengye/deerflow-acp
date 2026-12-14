//! Bounded metadata for explaining learning progress; never contains transcript text.
use super::learning_state::Job;
use serde::Deserialize;
use serde_json::{Value, json};
use std::collections::HashSet;

pub(super) const LIMIT: usize = 50;

fn bounded(value: &str, max: usize, required: bool) -> bool {
    value.len() <= max && !value.chars().any(char::is_control) && (!required || !value.is_empty())
}

#[derive(Clone, Default, Deserialize)]
pub(super) struct Queue {
    pub(super) pending: u64,
    pub(super) queued: u64,
    pub(super) ready: u64,
    pub(super) blocked: u64,
    pub(super) skipped: u64,
    pub(super) failed: u64,
    pub(super) failed_jobs: u64,
    pub(super) capture_limited_sessions: u64,
    pub(super) reasons: Vec<Reason>,
}

#[derive(Clone, Deserialize)]
pub(super) struct Reason {
    pub(super) code: String,
    pub(super) count: u64,
}

impl Queue {
    pub(super) fn validate(&self) -> anyhow::Result<()> {
        let mut seen = HashSet::new();
        anyhow::ensure!(
            [
                self.pending,
                self.queued,
                self.ready,
                self.blocked,
                self.skipped,
                self.failed,
                self.failed_jobs,
                self.capture_limited_sessions
            ]
            .iter()
            .all(|n| *n <= i64::MAX as u64)
                && self.reasons.len() <= 64
                && self.reasons.iter().all(|r| bounded(&r.code, 128, true)
                    && r.count <= i64::MAX as u64
                    && seen.insert(&r.code)),
            crate::i18n::label("deerflow.learning_diagnostics.invalid_counts")
        );
        Ok(())
    }

    pub(super) fn summary(&self) -> String {
        tr!(
            "deerflow.learning_diagnostics.counts",
            pending = self.pending,
            queued = self.queued,
            eligible = self.ready,
            blocked = self.blocked,
            skipped = self.skipped,
            failed = self.failed,
            jobs = self.failed_jobs,
            chats = self.capture_limited_sessions
        )
    }

    pub(super) fn reasons_summary(&self) -> String {
        self.reasons
            .iter()
            .map(|r| {
                tr!(
                    "deerflow.learning_diagnostics.count",
                    count = r.count,
                    reason = reason(&r.code)
                )
            })
            .collect::<Vec<_>>()
            .join("\n")
    }
}

pub(super) fn reason(code: &str) -> String {
    let label = match code {
        "host_disabled" => crate::i18n::label("deerflow.learning_diagnostics.inactive"),
        "contribution_disabled" => crate::i18n::label("deerflow.learning_diagnostics.not_captured"),
        "consent_changed" => {
            crate::i18n::label("deerflow.learning_diagnostics.authorization_changed")
        }
        "tree_unsettled" => crate::i18n::label("deerflow.learning_diagnostics.unfinished"),
        "source_active" => crate::i18n::label("deerflow.learning_diagnostics.active"),
        "waiting_input" => crate::i18n::label("deerflow.learning_diagnostics.awaiting_input"),
        "needs_reconciliation" => crate::i18n::label("deerflow.learning_diagnostics.uncertain"),
        "idle_window" => crate::i18n::label("deerflow.learning_diagnostics.idle"),
        "extraction_active" => {
            crate::i18n::label("deerflow.learning_diagnostics.extracting_source")
        }
        "extracting" => crate::i18n::label("deerflow.learning_diagnostics.extracting"),
        "retry_backoff" => crate::i18n::label("deerflow.learning_diagnostics.retry_pending"),
        "awaiting_worker" => crate::i18n::label("deerflow.learning_diagnostics.queued"),
        "awaiting_cleanup" => crate::i18n::label("deerflow.learning_diagnostics.finishing"),
        "job_missing" => crate::i18n::label("deerflow.learning_diagnostics.job_missing"),
        "other" => crate::i18n::label("deerflow.learning_diagnostics.other"),
        "queue_backpressure" => crate::i18n::label("deerflow.learning_diagnostics.full"),
        "ready" => crate::i18n::label("deerflow.learning_diagnostics.eligible"),
        "unsafe_outcome" => crate::i18n::label("deerflow.learning_diagnostics.excluded"),
        "source_invalid" | "unsafe_root_evidence" => {
            crate::i18n::label("deerflow.learning_diagnostics.invalid_evidence")
        }
        "source_bounds" | "capture_limited" => {
            crate::i18n::label("deerflow.learning_diagnostics.capture_limit")
        }
        "deferred_capacity" => crate::i18n::label("deerflow.learning_diagnostics.resources"),
        "source_unavailable" => crate::i18n::label("deerflow.learning_diagnostics.source_gone"),
        "attempts_exhausted" => crate::i18n::label("deerflow.learning_diagnostics.attempts"),
        "deadline_expired" => crate::i18n::label("deerflow.learning_diagnostics.deadline"),
        "non_retryable_failure" => crate::i18n::label("deerflow.learning_diagnostics.unsafe_retry"),
        "result_committed" => crate::i18n::label("deerflow.learning_diagnostics.already_submitted"),
        "not_failed" => crate::i18n::label("deerflow.learning_diagnostics.no_retry"),
        "unsupported_kind" => crate::i18n::label("deerflow.learning_diagnostics.retry_type"),
        "cancelled" => crate::i18n::label("deerflow.learning_diagnostics.cancelled"),
        "" => crate::i18n::label("deerflow.learning_diagnostics.no_reason"),
        _ => return tr!("deerflow.learning_diagnostics.reason", code = code),
    };
    label.to_owned()
}

#[derive(Deserialize)]
pub(super) struct Input {
    pub(super) run_id: String,
    root_id: String,
    episode_id: String,
    pub(super) state: String,
    #[serde(default)]
    pub(super) reason: String,
    #[serde(default)]
    ended_at: String,
    #[serde(default)]
    job_id: String,
    #[serde(default)]
    run_status: String,
}

impl Input {
    pub(super) fn summary(&self) -> String {
        tr!(
            "deerflow.learning_diagnostics.run",
            run = self.run_id,
            status = self.run_status,
            learning = self.state,
            reason = reason(&self.reason),
            tree = self.root_id,
            episode = self.episode_id,
            job = self.job_id
        )
    }
}

#[derive(Deserialize)]
pub(super) struct DiagnosticJob {
    #[serde(flatten)]
    pub(super) job: Job,
    pub(super) retryable: bool,
    pub(super) retry_reason: String,
}

#[derive(Deserialize)]
pub(super) struct Diagnostics {
    pub(super) session_id: String,
    pub(super) consent_epoch: u64,
    pub(super) contribute: bool,
    pub(super) running: bool,
    pub(super) queue: Queue,
    pub(super) inputs: Vec<Input>,
    pub(super) jobs: Vec<DiagnosticJob>,
    pub(super) truncated: bool,
}

impl Diagnostics {
    pub(super) fn read(data: Value, session: &str) -> anyhow::Result<Self> {
        anyhow::ensure!(
            serde_json::to_vec(&data)?.len() <= 256 << 10,
            crate::i18n::label("deerflow.learning_diagnostics.too_large")
        );
        let parsed: Self = serde_json::from_value(data)?;
        parsed.queue.validate()?;
        let mut runs = HashSet::new();
        let mut jobs = HashSet::new();
        anyhow::ensure!(
            parsed.session_id == session
                && bounded(session, 256, true)
                && parsed.consent_epoch < i64::MAX as u64
                && parsed.inputs.len() <= LIMIT
                && parsed.jobs.len() <= LIMIT
                && parsed.inputs.iter().all(|i| bounded(&i.run_id, 256, true)
                    && runs.insert(&i.run_id)
                    && bounded(&i.root_id, 256, false)
                    && bounded(&i.episode_id, 256, false)
                    && bounded(&i.job_id, 256, false)
                    && bounded(&i.reason, 128, false)
                    && bounded(&i.run_status, 64, false)
                    && matches!(
                        i.state.as_str(),
                        "pending"
                            | "queued"
                            | "processed"
                            | "skipped"
                            | "cancelled"
                            | "awaiting_completion"
                    )
                    && (i.ended_at.is_empty()
                        || chrono::DateTime::parse_from_rfc3339(&i.ended_at).is_ok())),
            crate::i18n::label("deerflow.learning_diagnostics.invalid")
        );
        for item in &parsed.jobs {
            item.job.clone().row(session)?;
            anyhow::ensure!(
                jobs.insert(&item.job.id)
                    && bounded(&item.retry_reason, 128, false)
                    && (!item.retryable
                        || item.retry_reason.is_empty()
                            && item.job.kind == "experience_extract"
                            && item.job.state == "failed"
                            && parsed.contribute
                            && parsed.consent_epoch > 0),
                crate::i18n::label("deerflow.learning_diagnostics.invalid_retry")
            );
        }
        Ok(parsed)
    }

    pub(super) fn retry_request(&self, job_id: &str) -> Option<Value> {
        let item = self.jobs.iter().find(|j| j.job.id == job_id)?;
        (self.contribute && self.consent_epoch > 0 && item.retryable).then(|| {
            json!({
                "operation":"skill.learning.extraction.retry", "session_id":self.session_id,
                "job_id":job_id, "expected_epoch":self.consent_epoch,
                "expected_state_version":item.job.state_version
            })
        })
    }
}

pub(super) fn request(session: &str) -> Value {
    json!({"operation":"skill.learning.diagnostics", "session_id":session, "limit":LIMIT})
}
