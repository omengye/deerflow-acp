//! Read-only discovery inventory. Keep one bounded page and format evidence
//! when replies arrive, so render only reads cached rows and selection.
use super::skills::{Head, PAGE_SIZE, PageNav, Target, digest};
use super::*;
use serde::Deserialize;

#[derive(Deserialize)]
struct Record {
    id: String,
    target: Target,
    base: Head,
    generation_id: String,
    created_at: String,
    kind: String,
    evidence: Vec<Evidence>,
    state: String,
    #[serde(default)]
    proposal_id: String,
    #[serde(default)]
    host_adjudicated: bool,
    #[serde(default)]
    review_draft: bool,
    #[serde(default)]
    creation_retry: Option<CreationRetry>,
    #[serde(default)]
    previous_proposal_id: String,
}

#[derive(Deserialize)]
struct CreationRetry {
    previous_generation_id: String,
    evidence_reservation_id: String,
    retry_number: u64,
}

#[derive(Deserialize)]
struct Evidence {
    root_id: String,
    #[serde(default)]
    signal_id: String,
    #[serde(default)]
    signal_state_version: u64,
    #[serde(default)]
    feedback_revision: u64,
    read_ids: Option<Vec<u64>>,
    #[serde(default)]
    missing_report_id: String,
    #[serde(default)]
    report_revision: u64,
    #[serde(default)]
    workflow_digest: String,
    #[serde(default)]
    receipts: Vec<Receipt>,
    #[serde(default)]
    episode_key: String,
    #[serde(default)]
    experience: Option<Experience>,
}

#[derive(Deserialize)]
struct Experience {
    match_id: String,
    pattern_id: String,
    pattern_revision: u64,
    match_input_sha256: String,
    match_result_sha256: String,
    pattern_sha256: String,
    policy_identity: String,
    episode_id: String,
    independence_key: String,
}

#[derive(Deserialize)]
struct Receipt {
    run_id: String,
    tool_call_id: String,
    version: u64,
}

struct Row {
    id: String,
    title: String,
    details: String,
    generation_id: String,
    evidence: Vec<(String, String)>,
}

#[derive(Deserialize)]
struct Status {
    version: String,
    enabled: bool,
    running: bool,
    triggers: Vec<String>,
    today: String,
    daily_reservations: u64,
    pending: u64,
    failed_signals: u64,
    #[serde(default)]
    last_error_code: String,
}

#[derive(Default)]
pub(super) struct DiscoveryBrowser {
    status_data: Option<Status>,
    discoveries: Vec<Record>,
    status: Option<String>,
    rows: Vec<Row>,
    loaded: bool,
    selected: Option<String>,
    selected_evidence: usize,
    nav: PageNav,
}

fn bounded(value: &str, max: usize) -> bool {
    !value.is_empty() && value.len() <= max && !value.contains('\0')
}

fn label(kind: &str) -> Option<&'static str> {
    match kind {
        "operator_corrections" => Some(crate::i18n::label("deerflow.discovery.correction")),
        "missing_skill" => Some(crate::i18n::label("deerflow.discovery.missing")),
        "repeated_workflow" => Some(crate::i18n::label("deerflow.discovery.success")),
        "experience_pattern" => Some(crate::i18n::label("deerflow.discovery.experience")),
        _ => None,
    }
}

impl DiscoveryBrowser {
    pub(super) fn refresh_localized_text(&mut self) {
        if let Some(status) = self.status_data.take() {
            // This snapshot passed validation on receipt. Never advance the page
            // cursor or clear the selected evidence when only the locale changes.
            let _ = self.show_status(&status);
            self.status_data = Some(status);
        }
        if let Ok(rows) = Self::display_rows(&self.discoveries) {
            self.rows = rows;
        }
    }

    fn show_status(&mut self, status: &Status) -> anyhow::Result<()> {
        anyhow::ensure!(
            status.version == "skill-discovery-v1"
                && status.triggers.len() <= 4
                && status.triggers.iter().all(|kind| label(kind).is_some())
                && chrono::NaiveDate::parse_from_str(&status.today, "%Y-%m-%d").is_ok()
                && [
                    status.daily_reservations,
                    status.pending,
                    status.failed_signals
                ]
                .iter()
                .all(|v| *v <= i64::MAX as u64)
                && status.last_error_code.len() <= 128,
            crate::i18n::label("deerflow.discovery.invalid_status")
        );
        self.status = Some(tr!(
            "deerflow.discovery.status",
            enabled = if status.enabled {
                crate::i18n::label("deerflow.schedules.enabled")
            } else {
                crate::i18n::label("deerflow.auto_patch.disabled")
            },
            worker = if status.running {
                crate::i18n::label("deerflow.auto_patch.running")
            } else {
                crate::i18n::label("deerflow.auto_patch.stopped")
            },
            supported = status
                .triggers
                .iter()
                .filter_map(|kind| label(kind))
                .collect::<Vec<_>>()
                .join(crate::i18n::label("deerflow.list_separator")),
            day = status.today,
            reserved = status.daily_reservations,
            pending = status.pending,
            invalid = status.failed_signals,
            error = if status.last_error_code.is_empty() {
                String::new()
            } else {
                tr!("deerflow.discovery.error", error = status.last_error_code)
            }
        ));
        Ok(())
    }

    fn display_rows(discoveries: &[Record]) -> anyhow::Result<Vec<Row>> {
        let mut rows = Vec::with_capacity(discoveries.len());
        let mut seen = std::collections::HashSet::new();
        for record in discoveries {
            let kind = label(&record.kind).ok_or_else(|| {
                anyhow::anyhow!(crate::i18n::label("deerflow.discovery.unknown_type"))
            })?;
            anyhow::ensure!(
                bounded(&record.id, 128)
                    && seen.insert(record.id.clone())
                    && bounded(&record.generation_id, 128)
                    && record.generation_id.starts_with("smj_")
                    && bounded(&record.target.source_id, 64)
                    && bounded(&record.target.name, 64)
                    && digest(&record.target.source_identity)
                    && matches!(record.target.scope.as_str(), "global" | "workspace")
                    && (record.proposal_id.is_empty() || bounded(&record.proposal_id, 128))
                    && matches!(
                        record.state.as_str(),
                        "queued" | "running" | "retry" | "completed" | "failed" | "cancelled"
                    )
                    && chrono::DateTime::parse_from_rfc3339(&record.created_at).is_ok()
                    && !record.evidence.is_empty()
                    && record.evidence.len() <= 16
                    && record.base.state_version <= i64::MAX as u64
                    && if record.base.exists {
                        digest(&record.base.version)
                    } else {
                        record.base.version.is_empty()
                    },
                crate::i18n::label("deerflow.discovery.invalid_record")
            );
            let independent_count = record.evidence.len();
            anyhow::ensure!(
                !record.review_draft
                    || record.kind == "experience_pattern" && record.creation_retry.is_none(),
                crate::i18n::label("deerflow.discovery.draft_invalid")
            );
            let mut evidence = Vec::with_capacity(
                independent_count + usize::from(record.creation_retry.is_some()),
            );
            if let Some(retry) = &record.creation_retry {
                anyhow::ensure!(
                    record.kind == "experience_pattern"
                        && !record.host_adjudicated
                        && !record.base.exists
                        && record.base.state_version == 0
                        && record.base.version.is_empty()
                        && bounded(&retry.previous_generation_id, 128)
                        && retry.previous_generation_id.starts_with("smj_")
                        && bounded(&retry.evidence_reservation_id, 128)
                        && retry.evidence_reservation_id.starts_with("sd_")
                        && retry.evidence_reservation_id != record.id
                        && (1..=3).contains(&retry.retry_number),
                    crate::i18n::label("deerflow.discovery.invalid_retry")
                );
                evidence.push((
                    crate::i18n::label("deerflow.discovery.retry_authorization").into(),
                    tr!(
                        "deerflow.discovery.retry",
                        count = retry.retry_number,
                        job = retry.previous_generation_id,
                        reservation = retry.evidence_reservation_id
                    ),
                ));
            }
            let mut roots = std::collections::HashSet::new();
            if !record.previous_proposal_id.is_empty() {
                anyhow::ensure!(
                    bounded(&record.previous_proposal_id, 131)
                        && record.previous_proposal_id.starts_with("p_")
                        && !record.review_draft
                        && record.base.exists,
                    crate::i18n::label("deerflow.discovery.invalid_successor")
                );
                evidence.push((
                    crate::i18n::label("deerflow.discovery.successor").into(),
                    tr!(
                        "deerflow.discovery.supersedes",
                        draft = record.previous_proposal_id
                    ),
                ));
            }
            for item in &record.evidence {
                anyhow::ensure!(
                    bounded(&item.root_id, 256) && roots.insert(item.root_id.clone()),
                    crate::i18n::label("deerflow.discovery.invalid_root")
                );
                let detail = match record.kind.as_str() {
                    "operator_corrections" => {
                        let reads = item.read_ids.as_deref().unwrap_or_default();
                        anyhow::ensure!(
                            bounded(&item.signal_id, 128)
                                && item.signal_state_version > 0
                                && item.feedback_revision > 0
                                && !reads.is_empty()
                                && reads.len() <= 16
                                && reads.iter().all(|v| *v > 0 && *v <= i64::MAX as u64),
                            crate::i18n::label("deerflow.discovery.invalid_correction")
                        );
                        tr!(
                            "deerflow.discovery.signal",
                            signal = item.signal_id,
                            version = item.signal_state_version,
                            revision = item.feedback_revision,
                            reads = format!("{:?}", reads)
                        )
                    }
                    "missing_skill" => {
                        anyhow::ensure!(
                            bounded(&item.missing_report_id, 128) && item.report_revision > 0,
                            crate::i18n::label("deerflow.discovery.invalid_report")
                        );
                        tr!(
                            "deerflow.discovery.report",
                            id = item.missing_report_id,
                            revision = item.report_revision
                        )
                    }
                    "experience_pattern" => {
                        let experience = item.experience.as_ref().ok_or_else(|| {
                            anyhow::anyhow!(crate::i18n::label("deerflow.discovery.source_missing"))
                        })?;
                        anyhow::ensure!(
                            bounded(&experience.match_id, 128)
                                && bounded(&experience.pattern_id, 128)
                                && experience.pattern_revision > 0
                                && experience.pattern_revision <= i64::MAX as u64
                                && digest(&experience.match_input_sha256)
                                && digest(&experience.match_result_sha256)
                                && digest(&experience.pattern_sha256)
                                && digest(&experience.policy_identity)
                                && bounded(&experience.episode_id, 256)
                                && digest(&experience.independence_key)
                                && item.episode_key == experience.independence_key,
                            crate::i18n::label("deerflow.discovery.source_invalid")
                        );
                        tr!(
                            "deerflow.discovery.source",
                            pattern = experience.pattern_id,
                            revision = experience.pattern_revision,
                            match_id = experience.match_id,
                            episode = experience.episode_id,
                            key = experience.independence_key,
                            input = experience.match_input_sha256,
                            result = experience.match_result_sha256,
                            digest = experience.pattern_sha256,
                            policy = experience.policy_identity,
                            detail = if record.host_adjudicated {
                                crate::i18n::label("deerflow.discovery.corrected")
                            } else {
                                crate::i18n::label("deerflow.discovery.publication")
                            }
                        )
                    }
                    _ => {
                        anyhow::ensure!(
                            digest(&item.workflow_digest)
                                && (3..=32).contains(&item.receipts.len()),
                            crate::i18n::label("deerflow.discovery.invalid_success")
                        );
                        let mut receipt_lines = Vec::with_capacity(item.receipts.len());
                        for receipt in &item.receipts {
                            anyhow::ensure!(
                                bounded(&receipt.run_id, 256)
                                    && bounded(&receipt.tool_call_id, 256)
                                    && receipt.version > 0
                                    && receipt.version <= i64::MAX as u64,
                                crate::i18n::label("deerflow.discovery.invalid_tool")
                            );
                            receipt_lines.push(format!(
                                "{} / {} · v{}",
                                receipt.run_id, receipt.tool_call_id, receipt.version
                            ));
                        }
                        tr!(
                            "deerflow.discovery.workflow",
                            digest = item.workflow_digest,
                            receipts = receipt_lines.join("\n")
                        )
                    }
                };
                evidence.push((tr!("deerflow.discovery.root", id = item.root_id), detail));
            }
            rows.push(Row {
                title: format!(
                    "{kind} · {} / {}",
                    record.target.source_id, record.target.name
                ),
                details: tr!(
                    "deerflow.discovery.record",
                    id = record.id,
                    trigger = record.created_at,
                    job = record.generation_id,
                    status = record.state,
                    proposal = if record.proposal_id.is_empty() {
                        crate::i18n::label("deerflow.discovery.not_generated")
                    } else {
                        &record.proposal_id
                    },
                    version = record.base.state_version,
                    count = independent_count,
                    detail = if record.review_draft {
                        crate::i18n::label("deerflow.discovery.legacy")
                    } else {
                        crate::i18n::label("deerflow.discovery.automatic")
                    }
                ),
                id: record.id.clone(),
                generation_id: record.generation_id.clone(),
                evidence,
            });
        }
        Ok(rows)
    }

    pub(super) fn status_summary(&self) -> Option<&str> {
        self.status.as_deref()
    }

    pub(super) fn invalidate(&mut self) {
        *self = Self::default();
    }

    pub(super) fn accept(&mut self, request: &Value, data: Value) -> anyhow::Result<()> {
        match request["operation"].as_str() {
            Some("skill.discovery.status") => {
                let status: Status = serde_json::from_value(data)?;
                self.show_status(&status)?;
                self.status_data = Some(status);
            }
            Some("skill.discovery.list") => {
                #[derive(Deserialize)]
                struct Page {
                    discoveries: Vec<Record>,
                    #[serde(default)]
                    next_cursor: String,
                }
                let page: Page = serde_json::from_value(data)?;
                anyhow::ensure!(
                    page.discoveries.len() <= PAGE_SIZE,
                    crate::i18n::label("deerflow.discovery.limit")
                );
                let rows = Self::display_rows(&page.discoveries)?;
                self.nav.accept(request, &page.next_cursor, "cursor")?;
                self.discoveries = page.discoveries;
                self.rows = rows;
                self.loaded = true;
                self.selected = None;
                self.selected_evidence = 0;
            }
            _ => anyhow::bail!(crate::i18n::label("deerflow.discovery.unknown_query")),
        }
        Ok(())
    }
}

impl Waku {
    pub(super) fn render_deerflow_discovery(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let browser = &state.skill_browser.discovery;
        let supported = true;
        let unavailable =
            !supported || state.busy() || state.applying() || state.status["running"] != true;
        let mut group = df_group(theme).child(df_label(
            crate::i18n::label("deerflow.discovery.records"),
            crate::i18n::label("deerflow.discovery.hint"),
            theme,
        ));
        if !supported {
            return group
                .child(df_label(
                    crate::i18n::label("deerflow.auto_patch.unsupported"),
                    crate::i18n::label("deerflow.discovery.update"),
                    theme,
                ))
                .into_any_element();
        }
        let mut actions = div().flex().flex_wrap().gap(px(6.0));
        for (suffix, caption, operation) in [
            (
                "status",
                crate::i18n::label("deerflow.discovery.refresh_status"),
                "skill.discovery.status",
            ),
            (
                "list",
                crate::i18n::label("deerflow.discovery.refresh_records"),
                "skill.discovery.list",
            ),
        ] {
            actions = actions.child(df_button(
                SharedString::from(format!("df-discovery-{suffix}")),
                caption,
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
        if let Some(status) = &browser.status {
            group = group.child(df_label(
                crate::i18n::label("deerflow.tasks.title"),
                status.clone(),
                theme,
            ));
        }
        if browser.loaded && browser.rows.is_empty() {
            group = group.child(df_label(
                crate::i18n::label("deerflow.discovery.empty"),
                crate::i18n::label("deerflow.discovery.trigger_hint"),
                theme,
            ));
        }
        for row in &browser.rows {
            let id = row.id.clone();
            group = group.child(df_button(
                SharedString::from(format!("df-discovery-{id}")),
                row.title.clone(),
                unavailable,
                browser.selected.as_ref() == Some(&id),
                theme,
                cx,
                move |this, _, cx| {
                    this.deerflow_settings.skill_browser.discovery.selected = Some(id.clone());
                    this.deerflow_settings
                        .skill_browser
                        .discovery
                        .selected_evidence = 0;
                    cx.notify();
                },
            ));
        }
        group = group.child(self.render_skill_page_nav(
            "discovery",
            &browser.nav,
            unavailable,
            theme,
            cx,
        ));
        if let Some(row) = browser
            .rows
            .iter()
            .find(|row| Some(&row.id) == browser.selected.as_ref())
        {
            group = group.child(df_label(row.title.clone(), row.details.clone(), theme));
            let job = row.generation_id.clone();
            group = group.child(df_button(
                "df-discovery-job",
                crate::i18n::label("deerflow.discovery.view_job"),
                unavailable,
                false,
                theme,
                cx,
                move |this, _, cx| {
                    this.deerflow_request(
                        "manage",
                        json!({"operation":"skill.generation.get","job_id":job}),
                        cx,
                    );
                },
            ));
            let mut choices = div().flex().flex_wrap().gap(px(6.0));
            for index in 0..row.evidence.len() {
                choices = choices.child(df_button(
                    SharedString::from(format!("df-discovery-evidence-{index}")),
                    tr!("deerflow.discovery.evidence", number = index + 1),
                    false,
                    browser.selected_evidence == index,
                    theme,
                    cx,
                    move |this, _, cx| {
                        this.deerflow_settings
                            .skill_browser
                            .discovery
                            .selected_evidence = index;
                        cx.notify();
                    },
                ));
            }
            group = group.child(choices);
            if let Some((title, detail)) = row.evidence.get(browser.selected_evidence) {
                group = group.child(df_label(title.clone(), detail.clone(), theme));
            }
        }
        group.into_any_element()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn retry_record() -> Value {
        let reference = json!({"match_id":"lmatch_original", "pattern_id":"lpat_original", "pattern_revision":2,
            "match_input_sha256":"a".repeat(64), "match_result_sha256":"b".repeat(64), "pattern_sha256":"c".repeat(64),
            "policy_identity":"d".repeat(64), "episode_id":"lep_first", "independence_key":"e".repeat(64)});
        let mut second = reference.clone();
        second["episode_id"] = json!("lep_second");
        second["independence_key"] = json!("f".repeat(64));
        json!({"id":"sd_retry","target":{"source_id":"project","source_identity":"a".repeat(64),"name":"json-audit","scope":"global"},
            "base":{"version":"","state_version":0,"exists":false,"enabled":false,"managed":false},"generation_id":"smj_retry",
            "created_at":"2026-10-09T08:20:00Z","kind":"experience_pattern","state":"queued","host_adjudicated":false,
            "creation_retry":{"previous_generation_id":"smj_previous","evidence_reservation_id":"sd_original","retry_number":1},
            "evidence":[{"root_id":"root_first","episode_key":"e".repeat(64),"experience":reference},
                {"root_id":"root_second","episode_key":"f".repeat(64),"experience":second}]})
    }

    #[test]
    fn learning_review_draft_is_system_generated_and_never_displayed_as_auto_publishable() {
        let mut record = retry_record();
        record.as_object_mut().unwrap().remove("creation_retry");
        record["review_draft"] = json!(true);
        record["evidence"].as_array_mut().unwrap().truncate(1);
        let mut browser = DiscoveryBrowser::default();
        let query = json!({"operation":"skill.discovery.list","limit":PAGE_SIZE});
        browser
            .accept(&query, json!({"discoveries":[record.clone()]}))
            .unwrap();
        assert!(
            browser.rows[0]
                .details
                .contains("Independent task sources 1")
        );
        assert!(
            browser.rows[0]
                .details
                .contains("Only the original drafting authorization remains")
        );
        assert_eq!(browser.rows[0].evidence.len(), 1);
        record["creation_retry"] = retry_record()["creation_retry"].clone();
        assert!(
            browser
                .accept(&query, json!({"discoveries":[record]}))
                .is_err()
        );
    }

    #[test]
    fn learning_creation_retry_discovery_does_not_count_authorization_as_an_episode() {
        let mut browser = DiscoveryBrowser::default();
        let query = json!({"operation":"skill.discovery.list","limit":PAGE_SIZE});
        browser
            .accept(&query, json!({"discoveries":[retry_record()]}))
            .unwrap();
        assert!(
            browser.rows[0]
                .details
                .contains("Independent task sources 2")
        );
        assert_eq!(browser.rows[0].evidence.len(), 3);
        assert!(
            browser.rows[0].evidence[0]
                .1
                .contains("adds no independent votes")
        );
        for number in [0, 4] {
            let mut wrong = retry_record();
            wrong["creation_retry"]["retry_number"] = json!(number);
            assert!(
                browser
                    .accept(&query, json!({"discoveries":[wrong]}))
                    .is_err()
            );
        }
        let mut wrong = retry_record();
        wrong["creation_retry"]["evidence_reservation_id"] = json!("sd_retry");
        assert!(
            browser
                .accept(&query, json!({"discoveries":[wrong]}))
                .is_err()
        );
    }
}
