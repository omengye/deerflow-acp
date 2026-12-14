//! Validate behavior evidence when a MANAGE response arrives, then render only
//! the cached, bounded presentation. The host remains publication authority.
use super::skills::digest;
use super::*;
use serde::Deserialize;
use std::collections::BTreeMap;

const MAX_COMPARISON_DETAILS: usize = 32;
const MAX_REPETITIONS: u64 = 3;
const MAX_REPORT_BYTES: usize = 64 << 10;

#[derive(Clone, Deserialize)]
pub(super) struct Selection {
    rule_version: String,
    pub(super) target_name: String,
    selected_name: String,
    catalog_digest: String,
}

impl Selection {
    pub(super) fn validate(&self) -> bool {
        let name = |value: &str| {
            !value.is_empty()
                && value.len() <= 64
                && !value.starts_with('-')
                && !value.ends_with('-')
                && !value.contains("--")
                && value
                    .bytes()
                    .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == b'-')
        };
        self.rule_version == "skill-trigger-selection-v1"
            && name(&self.target_name)
            && (self.selected_name.is_empty() || name(&self.selected_name))
            && digest(&self.catalog_digest)
    }

    fn target_selected(&self) -> bool {
        self.selected_name == self.target_name
    }

    pub(super) fn detail(&self) -> String {
        tr!(
            "deerflow.behavior.first_selection",
            selection = if self.selected_name.is_empty() {
                crate::i18n::label("deerflow.behavior.no_skill")
            } else {
                &self.selected_name
            },
            target = self.target_name,
            digest = &self.catalog_digest[..16]
        )
    }
}

#[derive(Clone, Deserialize)]
struct Comparison {
    case_id: String,
    kind: String,
    repetition: u64,
    base_passed: bool,
    candidate_passed: bool,
    base_output_digest: String,
    candidate_output_digest: String,
    #[serde(default)]
    base_error_code: String,
    #[serde(default)]
    candidate_error_code: String,
    #[serde(default)]
    base_selection: Option<Selection>,
    #[serde(default)]
    candidate_selection: Option<Selection>,
}

#[derive(Deserialize)]
struct Report {
    evaluation_id: String,
    evaluator_identity: String,
    suite_id: String,
    suite_digest: String,
    rule_version: String,
    base_version: String,
    candidate_version: String,
    state: String,
    #[serde(default)]
    total_comparisons: Option<u64>,
    #[serde(default)]
    candidate_failures: u64,
    #[serde(default)]
    measurement_errors: u64,
    targeted_cases: u64,
    regression_cases: u64,
    #[serde(default)]
    trigger_positive_cases: u64,
    #[serde(default)]
    trigger_negative_cases: u64,
    regressions: u64,
    improvements: u64,
    results: Vec<Comparison>,
    model_calls: u64,
    tool_calls: u64,
    input_tokens: u64,
    output_tokens: u64,
    usage_estimated: bool,
    elapsed_millis: u64,
}

fn bounded(value: &str, limit: usize) -> bool {
    !value.is_empty() && value.len() <= limit && !value.chars().any(char::is_control)
}

fn code(value: &str) -> bool {
    value.len() <= 128
        && value
            .bytes()
            .all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == b'_')
}

fn outcome(passed: bool, error: &str) -> String {
    if passed {
        return crate::i18n::label("deerflow.probe.passed").into();
    }
    let label = match error {
        "" | "assertion_failed" => crate::i18n::label("deerflow.behavior.assertion"),
        "timeout" | "deadline_exceeded" => crate::i18n::label("deerflow.behavior.timeout"),
        "deferred_capacity" => crate::i18n::label("deerflow.behavior.waiting"),
        "cancelled" => crate::i18n::label("deerflow.behavior.cancelled"),
        "model_error" => crate::i18n::label("deerflow.behavior.model_failed"),
        "step_limit" | "max_steps" => crate::i18n::label("deerflow.behavior.limit"),
        "fixture_mismatch" => crate::i18n::label("deerflow.behavior.fixture_mismatch"),
        "tool_error" => crate::i18n::label("deerflow.behavior.fixture_failed"),
        "isolation_unavailable" => crate::i18n::label("deerflow.behavior.isolation"),
        _ => return tr!("deerflow.behavior.failed", error = error),
    };
    label.into()
}

fn effect(comparison: &Comparison) -> &'static str {
    match (comparison.base_passed, comparison.candidate_passed) {
        (true, false) => crate::i18n::label("deerflow.behavior.regressed"),
        (false, true) => crate::i18n::label("deerflow.behavior.improved"),
        (true, true) => crate::i18n::label("deerflow.behavior.both_passed"),
        (false, false) => crate::i18n::label("deerflow.behavior.both_failed"),
    }
}

pub(super) struct BehaviorView {
    proposal_id: String,
    state_version: u64,
    title: String,
    summary: String,
    identity: String,
    usage: String,
    rows: Vec<(String, String)>,
}

impl BehaviorView {
    pub(super) fn parse(proposal: &Value) -> anyhow::Result<Option<Self>> {
        let evaluation = &proposal["evaluation"];
        let value = &evaluation["behavior_report"];
        if value.is_null() {
            anyhow::ensure!(
                evaluation["behavior_digest"].is_null() || evaluation["behavior_digest"] == "",
                crate::i18n::label("deerflow.behavior.missing_report")
            );
            return Ok(None);
        }
        // This is the same envelope budget as the persisted Go validation
        // report. Parse once on response, never while building a frame.
        anyhow::ensure!(
            serde_json::to_vec(evaluation)?.len() <= MAX_REPORT_BYTES,
            crate::i18n::label("deerflow.behavior.oversize")
        );
        let report: Report = serde_json::from_value(value.clone())?;
        anyhow::ensure!(
            bounded(&report.evaluation_id, 256)
                && bounded(&report.evaluator_identity, 256)
                && bounded(&report.suite_id, 128)
                && bounded(&report.rule_version, 128)
                && digest(&report.suite_digest)
                && evaluation["behavior_digest"].as_str().is_some_and(digest)
                && evaluation["base_version"] == report.base_version
                && evaluation["candidate_version"] == report.candidate_version
                && proposal["base"]["version"] == report.base_version
                && proposal["candidate_sha256"].as_str().unwrap_or("") == report.candidate_version
                && (report.base_version.is_empty() || digest(&report.base_version))
                && (report.candidate_version.is_empty() || digest(&report.candidate_version))
                && (!report.base_version.is_empty() || !report.candidate_version.is_empty())
                && matches!(report.state.as_str(), "passed" | "failed")
                && evaluation["behavior"] == report.state,
            crate::i18n::label("deerflow.behavior.identity_mismatch")
        );
        anyhow::ensure!(
            report.targeted_cases >= 1
                && !report.results.is_empty()
                && report.results.len() <= MAX_COMPARISON_DETAILS
                && report
                    .total_comparisons
                    .unwrap_or(report.results.len() as u64)
                    >= report.results.len() as u64
                && [
                    report.model_calls,
                    report.tool_calls,
                    report.input_tokens,
                    report.output_tokens,
                    report.elapsed_millis
                ]
                .iter()
                .all(|value| *value <= i64::MAX as u64),
            crate::i18n::label("deerflow.behavior.invalid_counts")
        );
        let mut cases: BTreeMap<&str, (&str, u64)> = BTreeMap::new();
        let mut regressions = 0;
        let mut improvements = 0;
        let mut all_targeted_passed = true;
        for result in &report.results {
            anyhow::ensure!(
                bounded(&result.case_id, 128)
                    && matches!(
                        result.kind.as_str(),
                        "targeted" | "regression" | "trigger_positive" | "trigger_negative"
                    )
                    && (1..=MAX_REPETITIONS).contains(&result.repetition)
                    && digest(&result.base_output_digest)
                    && digest(&result.candidate_output_digest)
                    && code(&result.base_error_code)
                    && code(&result.candidate_error_code)
                    && (!result.base_passed || result.base_error_code.is_empty())
                    && (!result.candidate_passed || result.candidate_error_code.is_empty()),
                crate::i18n::label("deerflow.behavior.invalid_case")
            );
            let trigger = matches!(
                result.kind.as_str(),
                "trigger_positive" | "trigger_negative"
            );
            for (selection, passed, error) in [
                (
                    &result.base_selection,
                    result.base_passed,
                    &result.base_error_code,
                ),
                (
                    &result.candidate_selection,
                    result.candidate_passed,
                    &result.candidate_error_code,
                ),
            ] {
                if let Some(selection) = selection {
                    let expected = result.kind == "trigger_positive";
                    anyhow::ensure!(
                        trigger
                            && selection.validate()
                            && proposal["target"]["name"]
                                .as_str()
                                .or_else(|| proposal["skill_name"].as_str())
                                == Some(selection.target_name.as_str())
                            && passed == (selection.target_selected() == expected)
                            && error == if passed { "" } else { "assertion_failed" },
                        crate::i18n::label("deerflow.behavior.trigger_mismatch")
                    );
                } else if trigger {
                    anyhow::ensure!(
                        !passed && !error.is_empty() && error != "assertion_failed",
                        crate::i18n::label("deerflow.behavior.missing_selection")
                    );
                }
            }
            let previous = cases.entry(&result.case_id).or_insert((&result.kind, 0));
            anyhow::ensure!(
                previous.0 == result.kind && result.repetition == previous.1 + 1,
                crate::i18n::label("deerflow.behavior.repeat_mismatch")
            );
            previous.1 = result.repetition;
            regressions += u64::from(result.base_passed && !result.candidate_passed);
            improvements += u64::from(!result.base_passed && result.candidate_passed);
            if result.kind != "regression" {
                all_targeted_passed &= result.candidate_passed;
            }
        }
        let targeted = cases
            .values()
            .filter(|(kind, _)| *kind == "targeted")
            .count() as u64;
        let regression = cases
            .values()
            .filter(|(kind, _)| *kind == "regression")
            .count() as u64;
        let positive = cases
            .values()
            .filter(|(kind, _)| *kind == "trigger_positive")
            .count() as u64;
        let negative = cases
            .values()
            .filter(|(kind, _)| *kind == "trigger_negative")
            .count() as u64;
        anyhow::ensure!(
            positive <= report.trigger_positive_cases
                && negative <= report.trigger_negative_cases
                && ((report.trigger_positive_cases == 0 && report.trigger_negative_cases == 0)
                    || (report.trigger_positive_cases > 0
                        && report.trigger_negative_cases > 0
                        && report.rule_version == "skill-behavior-comparison-v2")),
            crate::i18n::label("deerflow.behavior.trigger_incomplete")
        );
        let complete = report
            .total_comparisons
            .unwrap_or(report.results.len() as u64)
            == report.results.len() as u64;
        let passed = report.targeted_cases > 0
            && report.candidate_failures == 0
            && report.measurement_errors == 0
            && report.regressions == 0;
        anyhow::ensure!(
            targeted <= report.targeted_cases
                && regression <= report.regression_cases
                && regressions <= report.regressions
                && improvements <= report.improvements
                && (!complete
                    || (targeted == report.targeted_cases
                        && regression == report.regression_cases
                        && regressions == report.regressions
                        && improvements == report.improvements))
                && (if report.total_comparisons.is_some() {
                    passed
                } else {
                    targeted > 0 && all_targeted_passed && regressions == 0
                }) == (report.state == "passed"),
            crate::i18n::label("deerflow.behavior.summary_mismatch")
        );
        let rows = report
            .results
            .iter()
            .map(|result| {
                (
                    tr!(
                        "deerflow.behavior.case",
                        case_id = result.case_id,
                        kind = match result.kind.as_str() {
                            "targeted" => crate::i18n::label("deerflow.behavior.targeted"),
                            "trigger_positive" => crate::i18n::label("deerflow.behavior.positive"),
                            "trigger_negative" => crate::i18n::label("deerflow.behavior.negative"),
                            _ => crate::i18n::label("deerflow.behavior.regression"),
                        },
                        run = result.repetition,
                        status = effect(result)
                    ),
                    tr!(
                        "deerflow.behavior.comparison",
                        base = outcome(result.base_passed, &result.base_error_code),
                        candidate = outcome(result.candidate_passed, &result.candidate_error_code),
                        base_hash = &result.base_output_digest[..16],
                        candidate_hash = &result.candidate_output_digest[..16],
                        selection =
                            result
                                .base_selection
                                .as_ref()
                                .map_or(String::new(), |selection| tr!(
                                    "deerflow.behavior.base",
                                    value = selection.detail()
                                ))
                                + &result.candidate_selection.as_ref().map_or(
                                    String::new(),
                                    |selection| tr!(
                                        "deerflow.behavior.candidate",
                                        value = selection.detail()
                                    )
                                )
                    ),
                )
            })
            .collect();
        Ok(Some(Self {
            proposal_id: proposal["id"].as_str().unwrap_or("").to_owned(),
            state_version: proposal["state_version"].as_u64().unwrap_or(0),
            title: tr!(
                "deerflow.behavior.title",
                status = if passed {
                    crate::i18n::label("deerflow.probe.passed")
                } else {
                    crate::i18n::label("deerflow.probe.failed")
                }
            ),
            summary: tr!(
                "deerflow.behavior.summary",
                suite = report.suite_id,
                target = targeted,
                regressions = regression,
                positive = positive,
                negative = negative,
                total = report
                    .total_comparisons
                    .unwrap_or(report.results.len() as u64),
                improved = improvements,
                regressed = regressions
            ),
            identity: tr!(
                "deerflow.behavior.identity",
                evaluation = report.evaluation_id,
                suite = report.suite_digest,
                scoring = report.rule_version,
                runner = report.evaluator_identity,
                report = evaluation["behavior_digest"].as_str().unwrap_or("")
            ),
            usage: tr!(
                "deerflow.behavior.usage",
                models = report.model_calls,
                tools = report.tool_calls,
                elapsed = report.elapsed_millis,
                input = report.input_tokens,
                output = report.output_tokens,
                estimate = if report.usage_estimated {
                    crate::i18n::label("deerflow.tasks.estimated")
                } else {
                    ""
                }
            ),
            rows,
        }))
    }

    pub(super) fn matches(&self, proposal: &Value) -> bool {
        proposal["id"] == self.proposal_id
            && proposal["state_version"].as_u64() == Some(self.state_version)
    }

    pub(super) fn render(&self, theme: Theme) -> AnyElement {
        let mut group = div().flex().flex_col().gap(px(6.0))
            .child(df_label(self.title.clone(), self.summary.clone(), theme))
            .child(df_label(
                crate::i18n::label("deerflow.behavior.scoring"),
                self.identity.clone(),
                theme,
            ))
            .child(df_label(
                crate::i18n::label("deerflow.behavior.usage_title"),
                self.usage.clone(),
                theme,
            ))
            .child(df_label(
                crate::i18n::label("deerflow.behavior.cases"),
                crate::i18n::label("deerflow.behavior.hint"),
                theme,
            ));
        for (title, detail) in &self.rows {
            group = group.child(df_label(title.clone(), detail.clone(), theme));
        }
        group.into_any_element()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn comparison(id: &str, kind: &str, repetition: u64, base: bool, candidate: bool) -> Value {
        json!({"case_id":id,"kind":kind,"repetition":repetition,"base_passed":base,"candidate_passed":candidate,
            "base_output_digest":"a".repeat(64),"candidate_output_digest":"b".repeat(64)})
    }

    fn proposal() -> Value {
        json!({"id":"p-one","state_version":4,"base":{"version":"c".repeat(64)},"candidate_sha256":"d".repeat(64),
            "evaluation":{"base_version":"c".repeat(64),"candidate_version":"d".repeat(64),"behavior":"passed","behavior_digest":"e".repeat(64),
            "behavior_report":{"evaluation_id":"sbe-one","evaluator_identity":format!("eino-skill-behavior-v1/{}", "f".repeat(64)),
                "suite_id":"source-verification","suite_digest":"a".repeat(64),"rule_version":"fixture-rules-v1",
                "base_version":"c".repeat(64),"candidate_version":"d".repeat(64),"state":"passed",
                "targeted_cases":1,"regression_cases":1,"regressions":0,"improvements":2,
                "results":[comparison("dates","targeted",1,false,true),comparison("dates","targeted",2,false,true),comparison("format","regression",1,true,true)],
                "model_calls":6,"tool_calls":4,"input_tokens":600,"output_tokens":100,"usage_estimated":false,"elapsed_millis":2300}}})
    }

    #[test]
    fn deerflow_behavior_report_caches_repeated_case_comparisons_and_bound_identity() {
        let proposal = proposal();
        let view = BehaviorView::parse(&proposal).unwrap().unwrap();
        assert!(view.title.contains("Passed"));
        assert!(
            view.summary
                .contains("Targeted cases 1 · Regression cases 1")
        );
        assert!(view.summary.contains("Improvements 2 · Regressions 0"));
        assert!(view.identity.contains("fixture-rules-v1"));
        assert!(view.identity.contains("eino-skill-behavior-v1/"));
        assert!(view.usage.contains("Model calls 6"));
        assert_eq!(view.rows.len(), 3);
        assert!(
            view.rows[0]
                .1
                .contains("Base · Assertion failed · Candidate · Passed")
        );
        assert!(view.matches(&proposal));
        let mut changed = proposal.clone();
        changed["state_version"] = json!(5);
        assert!(!view.matches(&changed));
        changed["state_version"] = json!(4);
        changed["id"] = json!("p-other");
        assert!(!view.matches(&changed));
    }

    #[test]
    fn deerflow_behavior_absent_report_preserves_legacy_not_run_and_unavailable() {
        for state in ["not_run", "unavailable", "passed", "failed"] {
            assert!(
                BehaviorView::parse(&json!({"evaluation":{"behavior":state}}))
                    .unwrap()
                    .is_none()
            );
        }
        assert!(
            BehaviorView::parse(
                &json!({"evaluation":{"behavior":"passed","behavior_digest":"e".repeat(64)}})
            )
            .is_err()
        );
    }

    #[test]
    fn deerflow_behavior_report_rejects_rebound_versions_and_forged_summary() {
        for path in [
            "/evaluation/base_version",
            "/evaluation/candidate_version",
            "/base/version",
            "/candidate_sha256",
            "/evaluation/behavior_report/base_version",
            "/evaluation/behavior_report/candidate_version",
            "/evaluation/behavior_digest",
        ] {
            let mut changed = proposal();
            *changed.pointer_mut(path).unwrap() = json!("changed");
            assert!(BehaviorView::parse(&changed).is_err(), "{path}");
        }
        for field in [
            "targeted_cases",
            "regression_cases",
            "regressions",
            "improvements",
        ] {
            let mut changed = proposal();
            changed["evaluation"]["behavior_report"][field] = json!(999);
            assert!(BehaviorView::parse(&changed).is_err(), "{field}");
        }
        let mut changed = proposal();
        changed["evaluation"]["behavior_report"]["results"][0]["candidate_passed"] = json!(false);
        assert!(BehaviorView::parse(&changed).is_err());
    }

    #[test]
    fn deerflow_behavior_report_exposes_failures_and_regression_without_passing_them() {
        let mut failed = proposal();
        failed["evaluation"]["behavior"] = json!("failed");
        let report = &mut failed["evaluation"]["behavior_report"];
        report["state"] = json!("failed");
        report["regressions"] = json!(1);
        report["results"][2]["candidate_passed"] = json!(false);
        report["results"][2]["candidate_error_code"] = json!("fixture_mismatch");
        report["usage_estimated"] = json!(true);
        let view = BehaviorView::parse(&failed).unwrap().unwrap();
        assert!(view.title.contains("Failed"));
        assert!(view.summary.contains("Regressions 1"));
        assert!(view.rows[2].0.contains("Regression"));
        assert!(view.rows[2].1.contains("Unexpected fixture call"));
        assert!(view.usage.contains("estimated"));
        failed["evaluation"]["behavior"] = json!("passed");
        assert!(BehaviorView::parse(&failed).is_err());
    }

    #[test]
    fn deerflow_behavior_report_requires_contiguous_bounded_repetitions_and_counts() {
        for repetition in [0, 2, 4] {
            let mut changed = proposal();
            changed["evaluation"]["behavior_report"]["results"][0]["repetition"] =
                json!(repetition);
            assert!(BehaviorView::parse(&changed).is_err());
        }
        let mut changed = proposal();
        changed["evaluation"]["behavior_report"]["results"][1]["kind"] = json!("regression");
        assert!(BehaviorView::parse(&changed).is_err());
        changed = proposal();
        changed["evaluation"]["behavior_report"]["results"] = json!([]);
        assert!(BehaviorView::parse(&changed).is_err());
        changed["evaluation"]["behavior_report"]["results"] =
            json!(vec![comparison("repeat", "targeted", 1, false, true); 49]);
        assert!(BehaviorView::parse(&changed).is_err());
        changed = proposal();
        changed["evaluation"]["evidence"] = json!(["x".repeat(MAX_REPORT_BYTES)]);
        assert!(BehaviorView::parse(&changed).is_err());
    }

    #[test]
    fn deerflow_behavior_report_rejects_invalid_numbers_and_partial_digests() {
        for field in [
            "model_calls",
            "tool_calls",
            "input_tokens",
            "output_tokens",
            "elapsed_millis",
        ] {
            for invalid in [json!(-1), json!(1.5), json!(u64::MAX), Value::Null] {
                let mut changed = proposal();
                changed["evaluation"]["behavior_report"][field] = invalid;
                assert!(BehaviorView::parse(&changed).is_err(), "{field}");
            }
        }
        for field in ["base_output_digest", "candidate_output_digest"] {
            let mut changed = proposal();
            changed["evaluation"]["behavior_report"]["results"][0][field] = json!("short");
            assert!(BehaviorView::parse(&changed).is_err(), "{field}");
        }
        let mut changed = proposal();
        changed["evaluation"]["behavior_report"]["results"][0]["candidate_error_code"] =
            json!("timeout");
        assert!(BehaviorView::parse(&changed).is_err());
    }

    #[test]
    fn deerflow_behavior_report_supports_create_and_delete_no_skill_controls() {
        let mut created = proposal();
        created["base"]["version"] = json!("");
        created["evaluation"]["base_version"] = json!("");
        created["evaluation"]["behavior_report"]["base_version"] = json!("");
        assert!(BehaviorView::parse(&created).unwrap().is_some());
        let mut deleted = proposal();
        deleted.as_object_mut().unwrap().remove("candidate_sha256");
        deleted["evaluation"]["candidate_version"] = json!("");
        deleted["evaluation"]["behavior_report"]["candidate_version"] = json!("");
        assert!(BehaviorView::parse(&deleted).unwrap().is_some());
        deleted["base"]["version"] = json!("");
        deleted["evaluation"]["base_version"] = json!("");
        deleted["evaluation"]["behavior_report"]["base_version"] = json!("");
        assert!(BehaviorView::parse(&deleted).is_err());
    }

    fn trigger_proposal() -> Value {
        let mut value = proposal();
        value["skill_name"] = json!("json-check");
        let report = &mut value["evaluation"]["behavior_report"];
        report["rule_version"] = json!("skill-behavior-comparison-v2");
        report["trigger_positive_cases"] = json!(1);
        report["trigger_negative_cases"] = json!(1);
        report["improvements"] = json!(3);
        for (kind, base, selected) in [
            ("trigger_positive", false, "json-check"),
            ("trigger_negative", true, ""),
        ] {
            let mut row = comparison(kind, kind, 1, base, true);
            if !base {
                row["base_error_code"] = json!("assertion_failed");
            }
            row["base_selection"] = json!({"rule_version":"skill-trigger-selection-v1","target_name":"json-check","selected_name":"","catalog_digest":"a".repeat(64)});
            row["candidate_selection"] = json!({"rule_version":"skill-trigger-selection-v1","target_name":"json-check","selected_name":selected,"catalog_digest":"b".repeat(64)});
            report["results"].as_array_mut().unwrap().push(row);
        }
        value
    }

    #[test]
    fn skill_trigger_report_caches_positive_negative_and_nonexecution_evidence() {
        let value = trigger_proposal();
        let view = BehaviorView::parse(&value).unwrap().unwrap();
        assert!(
            view.summary
                .contains("Positive triggers 1 · Negative triggers 1")
        );
        assert!(view.rows[3].0.contains("Positive trigger"));
        assert!(view.rows[4].0.contains("Negative trigger"));
        assert!(
            view.rows[3]
                .1
                .contains("No skill content was loaded or tools run")
        );
        assert!(view.rows[3].1.contains("Quality is unconfirmed"));
    }

    #[test]
    fn skill_trigger_report_rejects_forged_coverage_labels_or_selection_identity() {
        for path in [
            "/evaluation/behavior_report/trigger_positive_cases",
            "/evaluation/behavior_report/trigger_negative_cases",
        ] {
            let mut changed = trigger_proposal();
            *changed.pointer_mut(path).unwrap() = json!(0);
            assert!(BehaviorView::parse(&changed).is_err(), "{path}");
        }
        for (field, value) in [
            ("target_name", json!("different-target")),
            ("selected_name", json!("csv-check")),
            ("rule_version", json!("quality-confirmed")),
            ("catalog_digest", json!("bad")),
        ] {
            let mut changed = trigger_proposal();
            changed["evaluation"]["behavior_report"]["results"][3]["candidate_selection"][field] =
                value;
            assert!(BehaviorView::parse(&changed).is_err(), "{field}");
        }
        let mut changed = trigger_proposal();
        changed["evaluation"]["behavior_report"]["results"][4]["candidate_selection"]["selected_name"] =
            json!("json-check");
        assert!(BehaviorView::parse(&changed).is_err());
        changed = trigger_proposal();
        changed["evaluation"]["behavior_report"]["results"][3]["base_selection"] = Value::Null;
        assert!(BehaviorView::parse(&changed).is_err());
        changed = trigger_proposal();
        changed["evaluation"]["behavior_report"]["rule_version"] =
            json!("skill-behavior-comparison-v1");
        assert!(BehaviorView::parse(&changed).is_err());
    }
}
