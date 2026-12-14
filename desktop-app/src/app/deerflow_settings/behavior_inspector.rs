//! Cached, read-only maintenance details. Proposal refresh remains the authority
//! for publication; completed rows in a partial run never imply a passing review.
use super::skills::{Head, PAGE_SIZE, Target, digest};
use super::*;
use serde::Deserialize;
use std::collections::HashSet;

fn id(value: &str) -> bool {
    !value.is_empty()
        && value.len() <= 128
        && value
            .bytes()
            .all(|c| c.is_ascii_alphanumeric() || c == b'_' || c == b'-')
}

fn timestamp(value: &str) -> bool {
    value.is_empty() || chrono::DateTime::parse_from_rfc3339(value).is_ok()
}

fn bounded_code(value: &str) -> bool {
    value.len() <= 128
        && value
            .bytes()
            .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == b'_')
}

#[derive(Deserialize)]
struct Check {
    id: String,
    passed: bool,
    actual_digest: String,
}

#[derive(Deserialize)]
struct ResultRow {
    case_id: String,
    variant: String,
    version: String,
    repetition: u64,
    passed: bool,
    stop_reason: String,
    #[serde(default)]
    error_code: String,
    output_digest: String,
    trace_digest: String,
    checks: Vec<Check>,
    model_calls: u64,
    tool_calls: u64,
    input_tokens: u64,
    output_tokens: u64,
    usage_estimated: bool,
    elapsed_millis: u64,
    #[serde(default)]
    selection: Option<behavior::Selection>,
}

#[derive(Deserialize)]
struct Evaluation {
    id: String,
    proposal_id: String,
    job_id: String,
    target: Target,
    base: Head,
    candidate_version: String,
    #[serde(default)]
    suite_id: String,
    #[serde(default)]
    suite_digest: String,
    evaluator_identity: String,
    state: String,
    state_version: u64,
    attempts: u64,
    #[serde(default)]
    error_code: String,
    #[serde(default)]
    deadline: String,
    #[serde(default)]
    retry_at: String,
    #[serde(default)]
    last_result_sequence: u64,
    #[serde(default)]
    has_more_results: bool,
    #[serde(default)]
    total_results: u64,
    content_reviewed: bool,
    #[serde(default)]
    report: Value,
}

#[derive(Deserialize)]
struct Receipt {
    sequence: u64,
    id: String,
    job_id: String,
    attempt: u64,
    day: String,
    stage: String,
    model_identity: String,
    input_digest: String,
    estimated_tokens: u64,
    actual_tokens: u64,
    input_tokens: u64,
    output_tokens: u64,
    state: String,
    estimated: bool,
}

struct Detail {
    evaluation: Evaluation,
    results: Vec<ResultRow>,
    title: String,
    identity: String,
    progress: String,
    rows: Vec<(String, String)>,
}

impl Detail {
    fn new(evaluation: Evaluation, results: Vec<ResultRow>) -> Self {
        let rows = Self::result_labels(&results);
        let (title, identity, progress) = Self::headers(&evaluation, rows.len());
        Self {
            evaluation,
            results,
            title,
            identity,
            progress,
            rows,
        }
    }

    fn result_labels(results: &[ResultRow]) -> Vec<(String, String)> {
        let mut rows = Vec::with_capacity(results.len());
        for result in results {
            let checks = result
                .checks
                .iter()
                .map(|check| {
                    format!(
                        "{} · {}",
                        check.id,
                        if check.passed {
                            crate::i18n::label("deerflow.probe.passed")
                        } else {
                            crate::i18n::label("deerflow.probe.failed")
                        }
                    )
                })
                .collect::<Vec<_>>()
                .join(" · ");
            rows.push((
                tr!(
                    "deerflow.inspector.case",
                    case_id = result.case_id,
                    version = if result.variant == "base" {
                        crate::i18n::label("deerflow.inspector.base")
                    } else {
                        crate::i18n::label("deerflow.inspector.candidate")
                    },
                    run = result.repetition,
                    status = if result.passed {
                        crate::i18n::label("deerflow.probe.passed")
                    } else {
                        crate::i18n::label("deerflow.probe.failed")
                    }
                ),
                tr!(
                    "deerflow.inspector.details",
                    status = result.stop_reason,
                    error = if result.error_code.is_empty() {
                        String::new()
                    } else {
                        format!(" · {}", result.error_code)
                    },
                    checks = checks,
                    models = result.model_calls,
                    tools = result.tool_calls,
                    input = result.input_tokens,
                    output = result.output_tokens,
                    estimate = if result.usage_estimated {
                        crate::i18n::label("deerflow.tasks.estimated")
                    } else {
                        ""
                    },
                    elapsed = result.elapsed_millis,
                    output_hash = &result.output_digest[..16],
                    trace_hash = &result.trace_digest[..16],
                    selection =
                        result
                            .selection
                            .as_ref()
                            .map_or(String::new(), |selection| format!(
                                "\n{}",
                                selection.detail()
                            ))
                ),
            ));
        }
        rows
    }

    fn headers(evaluation: &Evaluation, count: usize) -> (String, String, String) {
        let title = tr!(
            "deerflow.inspector.job",
            job = match evaluation.state.as_str() {
                "queued" => crate::i18n::label("deerflow.inspector.pending"),
                "running" => crate::i18n::label("deerflow.tasks.running"),
                "retry" => crate::i18n::label("deerflow.inspector.retry"),
                "waiting" => crate::i18n::label("deerflow.inspector.blocked"),
                "completed" => crate::i18n::label("deerflow.tasks.completed"),
                "failed" => crate::i18n::label("team.status.failed"),
                "cancelled" => crate::i18n::label("deerflow.tasks.cancelled"),
                _ => unreachable!(),
            },
            attempt = evaluation.attempts,
            version = evaluation.state_version
        );
        let identity = tr!(
            "deerflow.inspector.identity",
            evaluation = evaluation.id,
            job = evaluation.job_id,
            suite = if evaluation.suite_id.is_empty() {
                crate::i18n::label("deerflow.inspector.no_suite")
            } else {
                &evaluation.suite_id
            },
            runner = evaluation.evaluator_identity
        );
        let progress = tr!(
            "deerflow.inspector.summary",
            status = if evaluation.content_reviewed {
                crate::i18n::label("deerflow.tasks.completed")
            } else {
                crate::i18n::label("deerflow.inspector.incomplete")
            },
            count = evaluation.total_results.max(count as u64),
            result = if evaluation.report.is_null() {
                crate::i18n::label("deerflow.inspector.partial")
            } else {
                crate::i18n::label("deerflow.inspector.complete")
            },
            outcome = if evaluation.error_code.is_empty() {
                String::new()
            } else {
                tr!(
                    "deerflow.inspector.outcome",
                    outcome = evaluation.error_code
                )
            },
            next = if evaluation.state == "retry" {
                tr!("deerflow.inspector.next", time = evaluation.retry_at)
            } else {
                String::new()
            }
        );
        (title, identity, progress)
    }
}

#[derive(Default)]
pub(super) struct BehaviorInspector {
    proposal: Option<Value>,
    generation: u64,
    pending: Option<(u64, Value)>,
    detail: Option<Detail>,
    absent: bool,
    result_page: usize,
    result_after: u64,
    result_previous: Vec<u64>,
    receipts: Vec<Receipt>,
    receipt_rows: Vec<(String, String)>,
    receipts_loaded: bool,
    receipt_after: u64,
    receipt_previous: Vec<u64>,
    receipt_next: Option<u64>,
}

impl BehaviorInspector {
    pub(super) fn refresh_localized_text(&mut self) {
        if let Some(detail) = &mut self.detail {
            detail.rows = Detail::result_labels(&detail.results);
            (detail.title, detail.identity, detail.progress) =
                Detail::headers(&detail.evaluation, detail.rows.len());
        }
        self.receipt_rows = Self::receipt_labels(&self.receipts);
    }

    fn receipt_labels(receipts: &[Receipt]) -> Vec<(String, String)> {
        let mut rows = Vec::with_capacity(receipts.len());
        for receipt in receipts {
            rows.push((
                tr!(
                    "deerflow.inspector.receipt",
                    sequence = receipt.sequence,
                    stage = match receipt.stage.as_str() {
                        "generation" => crate::i18n::label("deerflow.inspector.generation"),
                        "security" => crate::i18n::label("deerflow.skill_center.safety"),
                        "quality" => crate::i18n::label("deerflow.inspector.review"),
                        _ => crate::i18n::label("deerflow.inspector.evaluation"),
                    },
                    attempt = receipt.attempt,
                    status = receipt.day
                ),
                tr!(
                    "deerflow.inspector.usage",
                    charged = receipt.actual_tokens,
                    estimate = receipt.estimated_tokens,
                    input = receipt.input_tokens,
                    output = receipt.output_tokens,
                    status = if receipt.state == "reserved" {
                        crate::i18n::label("deerflow.inspector.estimated")
                    } else {
                        crate::i18n::label("deerflow.inspector.settled")
                    },
                    source = if receipt.estimated {
                        crate::i18n::label("deerflow.inspector.conservative")
                    } else {
                        crate::i18n::label("deerflow.inspector.provider")
                    }
                ),
            ));
        }
        rows
    }

    pub(super) fn invalidate(&mut self) {
        self.generation = self.generation.wrapping_add(1);
        self.pending = None;
        self.proposal = None;
        self.detail = None;
        self.absent = false;
        self.result_page = 0;
        self.result_after = 0;
        self.result_previous.clear();
        self.clear_receipts();
    }

    pub(super) fn bind(&mut self, proposal: &Value) {
        self.invalidate();
        self.proposal = Some(
            json!({"id":proposal["id"],"state_version":proposal["state_version"],
            "target":proposal["target"],"base":proposal["base"],
            "candidate_sha256":proposal["candidate_sha256"],"behavior_job_id":proposal["behavior_job_id"],
            "evaluation":proposal["evaluation"]}),
        );
    }

    fn matches(&self, proposal: &Value) -> bool {
        self.proposal.as_ref().is_some_and(|bound| {
            bound["id"] == proposal["id"] && bound["state_version"] == proposal["state_version"]
        })
    }

    pub(super) fn begin(&mut self, request: &Value) {
        if request["operation"] == "proposal.get" {
            self.invalidate();
        } else if matches!(
            request["operation"].as_str(),
            Some("proposal.behavior" | "proposal.behavior.receipts")
        ) {
            self.pending = Some((self.generation, request.clone()));
        }
    }

    fn check_pending(&self, request: &Value) -> anyhow::Result<&Value> {
        let proposal = self
            .proposal
            .as_ref()
            .ok_or_else(|| anyhow::anyhow!(crate::i18n::label("deerflow.inspector.changed")))?;
        anyhow::ensure!(
            self.pending
                .as_ref()
                .is_some_and(
                    |(generation, pending)| *generation == self.generation && pending == request
                )
                && proposal["id"] == request["proposal_id"],
            crate::i18n::label("deerflow.inspector.expired")
        );
        Ok(proposal)
    }

    pub(super) fn accept_absent(&mut self, request: &Value) -> anyhow::Result<()> {
        self.check_pending(request)?;
        anyhow::ensure!(
            request["operation"] == "proposal.behavior",
            crate::i18n::label("deerflow.inspector.invalid_action")
        );
        self.pending = None;
        self.detail = None;
        self.absent = true;
        self.clear_receipts();
        Ok(())
    }

    fn clear_receipts(&mut self) {
        self.receipts.clear();
        self.receipt_rows.clear();
        self.receipts_loaded = false;
        self.receipt_after = 0;
        self.receipt_previous.clear();
        self.receipt_next = None;
    }

    pub(super) fn accept(&mut self, request: &Value, data: Value) -> anyhow::Result<()> {
        self.check_pending(request)?;
        match request["operation"].as_str() {
            Some("proposal.behavior") => self.accept_detail(request, data)?,
            Some("proposal.behavior.receipts") => self.accept_receipts(request, data)?,
            _ => anyhow::bail!(crate::i18n::label("deerflow.inspector.unknown_action")),
        }
        self.pending = None;
        Ok(())
    }

    fn accept_detail(&mut self, request: &Value, data: Value) -> anyhow::Result<()> {
        anyhow::ensure!(
            serde_json::to_vec(&data)?.len() <= 1 << 20,
            crate::i18n::label("deerflow.inspector.oversize")
        );
        let evaluation: Evaluation = serde_json::from_value(data.clone())?;
        let proposal = self.proposal.as_ref().unwrap();
        let target: Target = serde_json::from_value(proposal["target"].clone())?;
        let base: Head = serde_json::from_value(proposal["base"].clone())?;
        anyhow::ensure!(
            id(&evaluation.id)
                && evaluation.id.starts_with("sbe_")
                && id(&evaluation.job_id)
                && evaluation.job_id.starts_with("smj_")
                && proposal["id"] == evaluation.proposal_id
                && evaluation.target == target
                && evaluation.base == base
                && proposal["candidate_sha256"].as_str().unwrap_or("")
                    == evaluation.candidate_version
                && (evaluation.candidate_version.is_empty()
                    || digest(&evaluation.candidate_version))
                && proposal["behavior_job_id"]
                    .as_str()
                    .filter(|v| !v.is_empty())
                    .is_none_or(|v| v == evaluation.job_id)
                && (1..=i64::MAX as u64).contains(&evaluation.state_version)
                && evaluation.attempts <= 3
                && matches!(
                    evaluation.state.as_str(),
                    "queued"
                        | "running"
                        | "retry"
                        | "waiting"
                        | "completed"
                        | "failed"
                        | "cancelled"
                )
                && bounded_code(&evaluation.error_code)
                && timestamp(&evaluation.deadline)
                && timestamp(&evaluation.retry_at)
                && !evaluation.evaluator_identity.is_empty()
                && evaluation.evaluator_identity.len() <= 128
                && !evaluation.evaluator_identity.chars().any(char::is_control)
                && ((evaluation.suite_id.is_empty() && evaluation.suite_digest.is_empty())
                    || (id(&evaluation.suite_id) && digest(&evaluation.suite_digest))),
            crate::i18n::label("deerflow.inspector.invalid_identity")
        );
        if let Some(prior) = &self.detail {
            anyhow::ensure!(
                prior.evaluation.id == evaluation.id
                    && prior.evaluation.job_id == evaluation.job_id
                    && prior.evaluation.state_version <= evaluation.state_version,
                crate::i18n::label("deerflow.inspector.job_changed")
            );
        }
        let results: Vec<ResultRow> = if data["results"].is_null() {
            Vec::new()
        } else {
            serde_json::from_value(data["results"].clone())?
        };
        anyhow::ensure!(
            results.len() <= 100,
            crate::i18n::label("deerflow.inspector.limit")
        );
        let mut unique = HashSet::new();
        let mut cases = HashSet::new();
        for result in &results {
            let expected_version = match result.variant.as_str() {
                "base" => &evaluation.base.version,
                "candidate" => &evaluation.candidate_version,
                _ => anyhow::bail!(crate::i18n::label("deerflow.inspector.invalid_variant")),
            };
            anyhow::ensure!(
                id(&result.case_id)
                    && (1..=3).contains(&result.repetition)
                    && result.version == *expected_version
                    && digest(&result.output_digest)
                    && digest(&result.trace_digest)
                    && bounded_code(&result.error_code)
                    && matches!(result.stop_reason.as_str(), "completed" | "failed")
                    && !result.checks.is_empty()
                    && result.checks.len() <= 32
                    && result
                        .checks
                        .iter()
                        .all(|check| id(&check.id) && digest(&check.actual_digest))
                    && result
                        .checks
                        .iter()
                        .map(|check| &check.id)
                        .collect::<HashSet<_>>()
                        .len()
                        == result.checks.len()
                    && (!result.passed
                        || (result.error_code.is_empty()
                            && result.stop_reason == "completed"
                            && result.checks.iter().all(|check| check.passed)))
                    && [
                        result.model_calls,
                        result.tool_calls,
                        result.input_tokens,
                        result.output_tokens,
                        result.elapsed_millis
                    ]
                    .iter()
                    .all(|value| *value <= i64::MAX as u64)
                    && unique.insert((
                        result.case_id.clone(),
                        result.variant.clone(),
                        result.repetition
                    )),
                crate::i18n::label("deerflow.inspector.invalid_result")
            );
            cases.insert(result.case_id.clone());
            if let Some(selection) = &result.selection {
                anyhow::ensure!(
                    selection.validate()
                        && selection.target_name == evaluation.target.name
                        && result.tool_calls == 0
                        && result.model_calls > 0
                        && result.stop_reason == "completed"
                        && matches!(result.error_code.as_str(), "" | "assertion_failed"),
                    crate::i18n::label("deerflow.inspector.metadata")
                );
            }
        }

        if !evaluation.report.is_null() {
            let mut checked = proposal.clone();
            checked["evaluation"] = json!({"base_version":evaluation.base.version,"candidate_version":evaluation.candidate_version,
                "behavior":evaluation.report["state"],"behavior_report":evaluation.report,"behavior_digest":"a".repeat(64)});
            behavior::BehaviorView::parse(&checked)?;
            anyhow::ensure!(
                evaluation.report["evaluation_id"] == evaluation.id
                    && evaluation.report["evaluator_identity"] == evaluation.evaluator_identity
                    && evaluation.report["suite_id"] == evaluation.suite_id
                    && evaluation.report["suite_digest"] == evaluation.suite_digest,
                crate::i18n::label("deerflow.inspector.mismatch")
            );
        }
        let after = request["after_result"].as_u64().unwrap_or(0);
        if after == 0 {
            self.result_previous.clear();
        } else if self.result_previous.last() == Some(&after) {
            self.result_previous.pop();
        } else {
            self.result_previous.push(self.result_after);
        }
        self.result_after = after;
        self.detail = Some(Detail::new(evaluation, results));
        self.absent = false;
        self.result_page = 0;
        self.clear_receipts();
        Ok(())
    }

    fn accept_receipts(&mut self, request: &Value, data: Value) -> anyhow::Result<()> {
        let detail = self.detail.as_ref().ok_or_else(|| {
            anyhow::anyhow!(crate::i18n::label("deerflow.inspector.refresh_first"))
        })?;
        anyhow::ensure!(
            data["proposal_id"] == detail.evaluation.proposal_id && data.get("receipts").is_some(),
            crate::i18n::label("deerflow.inspector.receipt_mismatch")
        );
        let receipts: Vec<Receipt> = if data["receipts"].is_null() {
            Vec::new()
        } else {
            serde_json::from_value(data["receipts"].clone())?
        };
        anyhow::ensure!(
            request["limit"].as_u64() == Some(PAGE_SIZE as u64) && receipts.len() <= PAGE_SIZE,
            crate::i18n::label("deerflow.inspector.receipt_limit")
        );
        let after = request["after_sequence"].as_u64().unwrap_or(0);
        let mut last = after;
        let mut ids = HashSet::new();
        for receipt in &receipts {
            anyhow::ensure!(
                receipt.sequence > last
                    && receipt.sequence <= i64::MAX as u64
                    && receipt.job_id == detail.evaluation.job_id
                    && id(&receipt.id)
                    && ids.insert(&receipt.id)
                    && (1..=3).contains(&receipt.attempt)
                    && digest(&receipt.input_digest)
                    && !receipt.model_identity.is_empty()
                    && receipt.model_identity.len() <= 128
                    && !receipt.model_identity.chars().any(char::is_control)
                    && chrono::NaiveDate::parse_from_str(&receipt.day, "%Y-%m-%d").is_ok()
                    && matches!(
                        receipt.stage.as_str(),
                        "generation" | "security" | "quality" | "behavior"
                    )
                    && matches!(receipt.state.as_str(), "reserved" | "settled")
                    && [
                        receipt.estimated_tokens,
                        receipt.actual_tokens,
                        receipt.input_tokens,
                        receipt.output_tokens
                    ]
                    .iter()
                    .all(|v| *v <= i64::MAX as u64),
                crate::i18n::label("deerflow.inspector.invalid_receipt")
            );
            last = receipt.sequence;
        }
        anyhow::ensure!(
            data["last_sequence"].as_u64() == Some(last),
            crate::i18n::label("deerflow.inspector.cursor_mismatch")
        );
        if after == 0 {
            self.receipt_previous.clear();
        } else if self.receipt_next == Some(after) && after != self.receipt_after {
            anyhow::ensure!(
                self.receipt_previous.len() < 1000,
                crate::i18n::label("deerflow.inspector.page_limit")
            );
            self.receipt_previous.push(self.receipt_after);
        } else if self.receipt_previous.last() == Some(&after) {
            self.receipt_previous.pop();
        } else {
            anyhow::ensure!(
                after == self.receipt_after,
                crate::i18n::label("deerflow.inspector.cursor_changed")
            );
        }
        self.receipt_after = after;
        self.receipt_next = (receipts.len() == PAGE_SIZE).then_some(last);
        self.receipt_rows = Self::receipt_labels(&receipts);
        self.receipts = receipts;
        self.receipts_loaded = true;
        Ok(())
    }
}

impl Waku {
    pub(super) fn render_deerflow_behavior_inspector(
        &self,
        proposal: &Value,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let browser = &state.skill_browser.behavior_inspector;
        let bound = browser.matches(proposal);
        let unavailable = state.busy() || state.applying() || state.status["running"] != true;
        let mut group = div().flex().flex_col().gap(px(6.0));
        for (key, label, operation) in [
            (
                "detail",
                crate::i18n::label("deerflow.inspector.refresh"),
                "proposal.behavior",
            ),
            (
                "proposal",
                crate::i18n::label("deerflow.inspector.refresh_proposal"),
                "proposal.get",
            ),
        ] {
            let id = proposal["id"].clone();
            group = group.child(df_button(
                SharedString::from(format!("df-behavior-{key}")),
                label,
                unavailable
                    || (operation != "proposal.get"
                        && (!bound || state.skill_browser.review_stale)),
                false,
                theme,
                cx,
                move |this, _, cx| {
                    this.deerflow_request(
                        "manage",
                        json!({"operation":operation,"proposal_id":id}),
                        cx,
                    );
                },
            ));
        }
        if !bound {
            return group.into_any_element();
        }
        if browser.absent {
            group = group.child(df_label(
                crate::i18n::label("deerflow.inspector.no_record"),
                crate::i18n::label("deerflow.inspector.absent"),
                theme,
            ));
        }
        if let Some(detail) = &browser.detail {
            group = group
                .child(df_label(
                    detail.title.clone(),
                    detail.progress.clone(),
                    theme,
                ))
                .child(df_label(
                    crate::i18n::label("deerflow.inspector.job_identity"),
                    detail.identity.clone(),
                    theme,
                ));
            for (title, text) in &detail.rows {
                group = group.child(df_label(title.clone(), text.clone(), theme));
            }
            for (key, label, after) in [
                (
                    "previous",
                    crate::i18n::label("deerflow.inspector.previous_case"),
                    browser.result_previous.last().copied(),
                ),
                (
                    "next",
                    crate::i18n::label("deerflow.inspector.next_case"),
                    detail
                        .evaluation
                        .has_more_results
                        .then_some(detail.evaluation.last_result_sequence),
                ),
            ] {
                let proposal_id = detail.evaluation.proposal_id.clone();
                group=group.child(df_button(SharedString::from(format!("df-behavior-results-{key}")),label,unavailable || after.is_none(),false,theme,cx,move |this,_,cx| {
                    if let Some(after)=after {this.deerflow_request("manage",json!({"operation":"proposal.behavior","proposal_id":proposal_id,"after_result":after,"limit":32}),cx);}
                }));
            }
            group = group.child(df_label(
                crate::i18n::label("deerflow.inspector.receipts"),
                crate::i18n::label("deerflow.inspector.receipt_hint"),
                theme,
            ));
            for (key, label, after) in [
                (
                    "refresh",
                    crate::i18n::label("deerflow.inspector.refresh_receipts"),
                    Some(0),
                ),
                (
                    "previous",
                    crate::i18n::label("deerflow.inspector.previous_receipt"),
                    browser.receipt_previous.last().copied(),
                ),
                (
                    "next",
                    crate::i18n::label("deerflow.inspector.next_receipt"),
                    browser.receipt_next,
                ),
            ] {
                let id = proposal["id"].clone();
                group = group.child(df_button(SharedString::from(format!("df-behavior-receipts-{key}")),label,unavailable || after.is_none() || state.skill_browser.review_stale,false,theme,cx,move |this,_,cx| {
                    if let Some(after) = after { this.deerflow_request("manage",json!({"operation":"proposal.behavior.receipts","proposal_id":id,"after_sequence":after,"limit":PAGE_SIZE}),cx); }
                }));
            }
            if browser.receipts_loaded && browser.receipt_rows.is_empty() {
                group = group.child(df_label(
                    crate::i18n::label("deerflow.inspector.no_receipts"),
                    crate::i18n::label("deerflow.inspector.last_page"),
                    theme,
                ));
            }
            for (title, text) in &browser.receipt_rows {
                group = group.child(df_label(title.clone(), text.clone(), theme));
            }
        }
        group.into_any_element()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn proposal(name: &str) -> Value {
        json!({"id":name,"state_version":4,"target":{"source_id":"managed","source_identity":"a".repeat(64),"name":"source-check","scope":"global"},
            "base":{"version":"b".repeat(64),"state_version":2,"exists":true,"enabled":true,"managed":true},"candidate_sha256":"c".repeat(64),"behavior_job_id":"smj_manual"})
    }

    fn row() -> Value {
        json!({"case_id":"dates","variant":"candidate","version":"c".repeat(64),"repetition":1,"passed":false,"stop_reason":"completed","error_code":"assertion_failed",
            "output_digest":"d".repeat(64),"trace_digest":"e".repeat(64),"checks":[{"id":"references","passed":false,"actual_digest":"f".repeat(64)}],
            "model_calls":2,"tool_calls":1,"input_tokens":30,"output_tokens":10,"usage_estimated":true,"elapsed_millis":100})
    }

    fn detail(proposal: &Value) -> Value {
        json!({"id":"sbe_manual","proposal_id":proposal["id"],"job_id":"smj_manual","target":proposal["target"],"base":proposal["base"],
            "candidate_version":proposal["candidate_sha256"],"suite_id":"citations","suite_digest":"a".repeat(64),"evaluator_identity":"eino-skill-behavior-v1/fixture",
            "state":"failed","state_version":5,"attempts":1,"error_code":"deferred_capacity","content_reviewed":true,"results":[row()]})
    }

    fn request(proposal: &Value) -> Value {
        json!({"operation":"proposal.behavior","proposal_id":proposal["id"]})
    }

    fn loaded() -> (BehaviorInspector, Value) {
        let proposal = proposal("sp_a");
        let mut browser = BehaviorInspector::default();
        browser.bind(&proposal);
        let request = request(&proposal);
        browser.begin(&request);
        browser.accept(&request, detail(&proposal)).unwrap();
        (browser, proposal)
    }

    fn receipts(proposal: &Value, first: u64, count: usize) -> (Value, Value) {
        let request = json!({"operation":"proposal.behavior.receipts","proposal_id":proposal["id"],"after_sequence":first - 1,"limit":PAGE_SIZE});
        let rows: Vec<_> = (first..first + count as u64).map(|sequence| json!({"sequence":sequence,"id":format!("smr_{sequence}"),"job_id":"smj_manual","attempt":1,"day":"2026-10-02","stage":"behavior",
            "model_identity":"test-model","input_digest":"d".repeat(64),"estimated_tokens":100,"actual_tokens":40,"input_tokens":30,"output_tokens":10,"state":"settled","estimated":false})).collect();
        let data = json!({"proposal_id":proposal["id"],"receipts":rows,"last_sequence":first + count as u64 - 1});
        (request, data)
    }

    #[test]
    fn deerflow_inspector_language_switch_keeps_evidence_and_receipt_cursor() {
        use crate::i18n::{AppLanguage, set_language};
        if !crate::app::tests::locale_test_child() {
            return;
        }
        let (mut browser, proposal) = loaded();
        let (request, data) = receipts(&proposal, 1, PAGE_SIZE);
        browser.begin(&request);
        browser.accept(&request, data).unwrap();
        let (request, data) = receipts(&proposal, PAGE_SIZE as u64 + 1, 1);
        browser.begin(&request);
        browser.accept(&request, data).unwrap();
        for (language, case, label) in [
            (AppLanguage::SimplifiedChinese, "候选版本", "行为评测"),
            (
                AppLanguage::English,
                "Candidate version",
                "Behavior evaluation",
            ),
        ] {
            set_language(language);
            browser.refresh_localized_text();
            assert!(browser.matches(&proposal));
            assert!(browser.detail.as_ref().unwrap().rows[0].0.contains(case));
            assert!(browser.receipt_rows[0].0.contains(label));
            assert_eq!(browser.receipt_after, PAGE_SIZE as u64);
            assert_eq!(browser.receipt_previous, vec![0]);
            assert_eq!(browser.receipt_next, None);
        }
    }

    #[test]
    fn deerflow_behavior_inspector_partial_failure_keeps_evidence_without_passing_review() {
        let (browser, proposal) = loaded();
        let detail = browser.detail.as_ref().unwrap();
        assert!(browser.matches(&proposal));
        assert!(detail.title.contains("Failed"));
        assert!(
            detail
                .progress
                .contains("Partial results cannot establish a pass")
        );
        assert!(detail.progress.contains("deferred_capacity"));
        assert_eq!(detail.rows.len(), 1);
        assert!(detail.rows[0].0.contains("Candidate version"));
        assert!(detail.rows[0].1.contains("references · Failed"));
        assert!(detail.rows[0].1.contains("(estimated)"));
        assert!(browser.proposal.as_ref().unwrap()["evaluation"].is_null());
    }

    #[test]
    fn skill_trigger_inspector_keeps_selection_separate_from_execution() {
        let a = proposal("sp_a");
        let request = request(&a);
        for mode in [
            "valid",
            "tool-executed",
            "rebound-target",
            "quality-claim",
            "bad-digest",
        ] {
            let mut browser = BehaviorInspector::default();
            browser.bind(&a);
            browser.begin(&request);
            let mut data = detail(&a);
            data["results"][0]["tool_calls"] = json!(0);
            data["results"][0]["selection"] = json!({"rule_version":"skill-trigger-selection-v1","target_name":"source-check","selected_name":"","catalog_digest":"a".repeat(64)});
            match mode {
                "tool-executed" => data["results"][0]["tool_calls"] = json!(1),
                "rebound-target" => {
                    data["results"][0]["selection"]["target_name"] = json!("another-check")
                }
                "quality-claim" => {
                    data["results"][0]["selection"]["rule_version"] = json!("quality-confirmed")
                }
                "bad-digest" => data["results"][0]["selection"]["catalog_digest"] = json!("bad"),
                _ => {}
            }
            let outcome = browser.accept(&request, data);
            assert_eq!(outcome.is_ok(), mode == "valid", "{mode}");
            if mode == "valid" {
                let detail = browser.detail.as_ref().unwrap();
                assert!(
                    detail.rows[0]
                        .1
                        .contains("No skill content was loaded or tools run")
                );
                assert!(detail.rows[0].1.contains("Quality is unconfirmed"));
            }
        }
    }

    #[test]
    fn deerflow_behavior_inspector_rejects_late_response_after_proposal_or_service_change() {
        let a = proposal("sp_a");
        let request = request(&a);
        for change in 0..3 {
            let mut browser = BehaviorInspector::default();
            browser.bind(&a);
            browser.begin(&request);
            match change {
                0 => browser.invalidate(),
                1 => browser.bind(&proposal("sp_b")),
                _ => {
                    browser.bind(&proposal("sp_b"));
                    browser.bind(&a);
                }
            }
            assert!(browser.accept(&request, detail(&a)).is_err());
            assert!(browser.detail.is_none());
        }
    }

    #[test]
    fn deerflow_behavior_inspector_rejects_rebinding_duplicate_and_unbounded_results() {
        for path in [
            "/proposal_id",
            "/job_id",
            "/target/source_identity",
            "/base/version",
            "/candidate_version",
            "/results/0/version",
            "/results/0/output_digest",
            "/results/0/checks/0/actual_digest",
        ] {
            let a = proposal("sp_a");
            let request = request(&a);
            let mut browser = BehaviorInspector::default();
            browser.bind(&a);
            browser.begin(&request);
            let mut data = detail(&a);
            *data.pointer_mut(path).unwrap() = json!("different");
            assert!(browser.accept(&request, data).is_err(), "{path}");
        }
        for rows in [vec![row(); 2], vec![row(); 97]] {
            let (mut browser, a) = loaded();
            let request = request(&a);
            browser.begin(&request);
            let mut data = detail(&a);
            data["results"] = json!(rows);
            assert!(browser.accept(&request, data).is_err());
        }
        let (mut browser, a) = loaded();
        let request = request(&a);
        browser.begin(&request);
        let mut data = detail(&a);
        data["results"][0]["passed"] = json!(true);
        assert!(browser.accept(&request, data).is_err());
    }

    #[test]
    fn deerflow_behavior_inspector_receipts_bind_job_proposal_and_cursor() {
        for path in [
            "/proposal_id",
            "/receipts/0/job_id",
            "/receipts/0/input_digest",
            "/last_sequence",
        ] {
            let (mut browser, a) = loaded();
            let (request, mut data) = receipts(&a, 1, 1);
            browser.begin(&request);
            *data.pointer_mut(path).unwrap() = json!("changed");
            assert!(browser.accept(&request, data).is_err(), "{path}");
            assert!(!browser.receipts_loaded);
        }
        let (mut browser, a) = loaded();
        let (receipt_request, data) = receipts(&a, 1, PAGE_SIZE);
        browser.begin(&receipt_request);
        browser.accept(&receipt_request, data).unwrap();
        assert_eq!(browser.receipt_next, Some(PAGE_SIZE as u64));
        let (next, data) = receipts(&a, PAGE_SIZE as u64 + 1, 1);
        browser.begin(&next);
        browser.accept(&next, data).unwrap();
        assert_eq!(browser.receipt_previous, vec![0]);
        assert_eq!(browser.receipt_rows.len(), 1);
        assert_eq!(browser.receipt_next, None);
        let (jump, data) = receipts(&a, 300, 1);
        browser.begin(&jump);
        assert!(browser.accept(&jump, data).is_err());
        assert_eq!(browser.receipt_after, PAGE_SIZE as u64);
        let request = request(&a);
        browser.begin(&request);
        browser.accept(&request, detail(&a)).unwrap();
        assert!(!browser.receipts_loaded);
        assert!(browser.receipt_previous.is_empty());
    }

    #[test]
    fn deerflow_behavior_inspector_empty_and_missing_records_are_read_only() {
        let (mut browser, a) = loaded();
        let request = request(&a);
        browser.begin(&request);
        browser.accept_absent(&request).unwrap();
        assert!(browser.absent);
        assert!(browser.detail.is_none());
        assert!(browser.matches(&a));
        browser.begin(&request);
        let mut data = detail(&a);
        data["state"] = json!("queued");
        data["results"] = Value::Null;
        data["error_code"] = json!("");
        data["attempts"] = json!(0);
        data["content_reviewed"] = json!(false);
        data["suite_id"] = json!("");
        data["suite_digest"] = json!("");
        browser.accept(&request, data).unwrap();
        assert!(browser.detail.as_ref().unwrap().rows.is_empty());
        assert!(!browser.absent);
    }
}
