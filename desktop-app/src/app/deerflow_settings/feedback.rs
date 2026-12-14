//! Operator judgments refer to observed reads. Cached pages never infer skill
//! quality from run outcomes and never authorize generation or publication.
use super::skills::{PAGE_SIZE, PageNav, Target, digest};
use super::*;
use serde::Deserialize;

#[derive(Clone, Debug, Deserialize)]
struct Signal {
    id: String,
    target: Target,
    version: String,
    root_id: String,
    root_session_id: String,
    state_version: u64,
    feedback_revision: u64,
    attribution: String,
    read_count: u64,
    run_count: u64,
    role_count: u64,
    completed_runs: u64,
    failed_runs: u64,
    cancelled_runs: u64,
    uncertain_runs: u64,
    collection_pending: bool,
    #[serde(default)]
    quality: Option<Quality>,
}

#[derive(Clone, Debug, Deserialize)]
struct Quality {
    kind: String,
    confidence: String,
    source: String,
    eligible: bool,
    #[serde(default)]
    feedback_revision: u64,
    #[serde(default)]
    evidence_read_ids: Vec<u64>,
}

fn bounded(value: &str, limit: usize) -> bool {
    !value.is_empty() && value.len() <= limit && !value.contains('\0')
}

impl Signal {
    fn validate(&self) -> anyhow::Result<()> {
        anyhow::ensure!(
            self.id.strip_prefix("sig_").is_some_and(digest)
                && bounded(&self.target.source_id, 64)
                && bounded(&self.target.name, 64)
                && digest(&self.target.source_identity)
                && digest(&self.version)
                && bounded(&self.root_id, 256)
                && bounded(&self.root_session_id, 256)
                && self.state_version > 0
                && self.state_version <= i64::MAX as u64
                && self.feedback_revision <= 1000
                && self.attribution == "unassessed"
                && matches!(self.target.scope.as_str(), "global" | "workspace")
                && if self.target.scope == "global" {
                    self.target.workspace.is_empty()
                } else {
                    bounded(&self.target.workspace, 32768)
                },
            crate::i18n::label("deerflow.feedback.invalid_signal")
        );
        anyhow::ensure!(
            self.read_count <= i64::MAX as u64
                && self.run_count <= self.read_count
                && self.role_count <= self.read_count
                && self.completed_runs <= self.run_count
                && self.failed_runs <= self.run_count
                && self.cancelled_runs <= self.run_count
                && self.uncertain_runs <= self.run_count,
            crate::i18n::label("deerflow.feedback.invalid_count")
        );
        if let Some(quality) = &self.quality {
            anyhow::ensure!(
                bounded(&quality.kind, 64)
                    && bounded(&quality.confidence, 32)
                    && bounded(&quality.source, 64)
                    && quality.feedback_revision <= self.feedback_revision
                    && quality.evidence_read_ids.len() <= 16
                    && quality
                        .evidence_read_ids
                        .iter()
                        .all(|id| *id > 0 && *id <= i64::MAX as u64)
                    && quality
                        .evidence_read_ids
                        .windows(2)
                        .all(|pair| pair[0] < pair[1]),
                crate::i18n::label("deerflow.feedback.invalid_attribution")
            );
            anyhow::ensure!(
                !quality.eligible
                    || (matches!(
                        quality.kind.as_str(),
                        "skill_quality_success" | "skill_quality_failure"
                    ) && quality.confidence == "high"
                        && quality.source == "operator_confirmed"
                        && quality.feedback_revision == self.feedback_revision
                        && quality.feedback_revision > 0
                        && !quality.evidence_read_ids.is_empty()),
                crate::i18n::label("deerflow.feedback.missing_evidence")
            );
        }
        Ok(())
    }

    fn same_identity(&self, other: &Self) -> bool {
        self.id == other.id
            && self.target == other.target
            && self.version == other.version
            && self.root_id == other.root_id
            && self.root_session_id == other.root_session_id
    }
}

#[derive(Clone, Deserialize)]
struct Read {
    id: u64,
    run_id: String,
    session_id: String,
    attempt_id: String,
    #[serde(default)]
    role_id: String,
    kind: String,
    path: String,
    hash: String,
    bytes: u64,
    observed_at: String,
    outcome: String,
    effects_uncertain: bool,
}

impl Read {
    fn validate(&self) -> anyhow::Result<()> {
        anyhow::ensure!(
            self.id > 0
                && self.id <= i64::MAX as u64
                && bounded(&self.run_id, 256)
                && bounded(&self.session_id, 256)
                && bounded(&self.attempt_id, 256)
                && self.role_id.len() <= 256
                && bounded(&self.kind, 64)
                && bounded(&self.path, 32768)
                && digest(&self.hash)
                && self.bytes <= i64::MAX as u64
                && chrono::DateTime::parse_from_rfc3339(&self.observed_at).is_ok()
                && matches!(self.outcome.as_str(), "completed" | "failed" | "cancelled"),
            crate::i18n::label("deerflow.feedback.invalid_read")
        );
        Ok(())
    }
}

#[derive(Clone, Deserialize)]
struct Feedback {
    signal_id: String,
    revision: u64,
    target: Target,
    skill_version: String,
    root_id: String,
    root_session_id: String,
    signal_state_version: u64,
    origin: String,
    kind: String,
    summary: String,
    summary_redacted: bool,
    read_ids: Vec<u64>,
    created_at: String,
}

const KINDS: [(&str, &str); 8] = [
    ("helpful", "deerflow.feedback.helpful"),
    ("correction", "deerflow.feedback.improve"),
    ("quality_failure", "deerflow.feedback.quality_failure"),
    ("network", "deerflow.feedback.network"),
    ("quota", "deerflow.feedback.quota"),
    ("permission", "deerflow.feedback.permissions"),
    ("cancelled", "deerflow.feedback.cancelled"),
    ("other", "deerflow.feedback.other"),
];

fn kind_label(kind: &str) -> &str {
    if kind == "withdrawn" {
        crate::i18n::label("deerflow.feedback.withdrawn")
    } else {
        KINDS
            .iter()
            .find(|(key, _)| *key == kind)
            .map_or(crate::i18n::label("common.unknown_value"), |(_, key)| {
                crate::i18n::label(key)
            })
    }
}

impl Feedback {
    fn validate(&self, signal: &Signal) -> anyhow::Result<()> {
        let withdrawn = self.kind == "withdrawn";
        anyhow::ensure!(
            self.signal_id == signal.id
                && self.target == signal.target
                && self.skill_version == signal.version
                && self.root_id == signal.root_id
                && self.root_session_id == signal.root_session_id
                && self.revision > 0
                && self.revision <= 1000
                && self.signal_state_version > 0
                && self.signal_state_version <= i64::MAX as u64
                && self.origin == "operator"
                && (withdrawn || KINDS.iter().any(|(kind, _)| *kind == self.kind))
                && self.summary.len() <= 2000
                && !self.summary.contains('\0')
                && if withdrawn {
                    self.summary.is_empty() && self.read_ids.is_empty()
                } else {
                    !self.summary.trim().is_empty()
                        && !self.read_ids.is_empty()
                        && self.read_ids.len() <= 16
                },
            crate::i18n::label("deerflow.feedback.invalid_feedback")
        );
        anyhow::ensure!(
            self.read_ids
                .iter()
                .all(|id| *id > 0 && *id <= i64::MAX as u64)
                && self.read_ids.windows(2).all(|pair| pair[0] < pair[1])
                && chrono::DateTime::parse_from_rfc3339(&self.created_at).is_ok(),
            crate::i18n::label("deerflow.feedback.invalid_reference")
        );
        Ok(())
    }
}

#[derive(Default)]
pub(super) struct FeedbackBrowser {
    signals: Vec<Signal>,
    signals_loaded: bool,
    signals_stale: bool,
    signals_nav: PageNav,
    selected: Option<Signal>,
    reads: Vec<Read>,
    reads_nav: PageNav,
    evidence_ready: bool,
    selected_reads: Vec<u64>,
    current: Option<Feedback>,
    snapshot_ready: bool,
    evidence_current: bool,
    history: Vec<Feedback>,
    history_nav: PageNav,
    history_loaded: bool,
    history_revision: u64,
    summary: String,
    kind: String,
    edit_generation: u64,
    requested_generation: Option<u64>,
    // Survives invalidation: the exact original operation may need replay even
    // after the operator has queried another signal.
    pending_submit: Option<Signal>,
    last_result: Option<String>,
}

impl FeedbackBrowser {
    fn revoke_evidence(&mut self) {
        self.reads.clear();
        self.reads_nav = PageNav::default();
        self.evidence_ready = false;
        self.selected_reads.clear();
        self.current = None;
        self.snapshot_ready = false;
        self.evidence_current = false;
        self.history.clear();
        self.history_nav = PageNav::default();
        self.history_loaded = false;
    }

    pub(super) fn invalidate(&mut self) {
        self.signals_stale = true;
        self.revoke_evidence();
        self.requested_generation = None;
        self.edit_generation += 1;
    }

    fn choose(&mut self, signal: Signal) {
        self.revoke_evidence();
        self.selected = Some(signal);
        self.edit_generation += 1;
        self.requested_generation = None;
    }

    pub(super) fn begin(&mut self, request: &Value) {
        if matches!(
            request["operation"].as_str(),
            Some("skill.signals.get" | "skill.feedback.get")
        ) {
            self.requested_generation = Some(self.edit_generation);
        }
        if request["operation"] == "skill.feedback.submit" && self.pending_submit.is_none() {
            if let Some(signal) = &self.selected {
                if request["signal_id"] == signal.id {
                    self.pending_submit = Some(signal.clone());
                }
            }
        }
    }

    pub(super) fn definitive_failure(&mut self, request: &Value) {
        if request["operation"] == "skill.feedback.submit" {
            self.pending_submit = None;
        }
    }

    fn observe(&mut self, signal: Signal, request: &Value) -> anyhow::Result<()> {
        signal.validate()?;
        let old = self
            .selected
            .as_ref()
            .ok_or_else(|| anyhow::anyhow!(crate::i18n::label("deerflow.feedback.select_skill")))?;
        anyhow::ensure!(
            request["signal_id"] == signal.id
                && old.same_identity(&signal)
                && signal.state_version >= old.state_version
                && signal.feedback_revision >= old.feedback_revision,
            crate::i18n::label("deerflow.feedback.selection_mismatch")
        );
        if old.state_version != signal.state_version
            || old.feedback_revision != signal.feedback_revision
        {
            self.revoke_evidence();
        }
        self.selected = Some(signal);
        Ok(())
    }

    fn toggle_read(&mut self, id: u64) {
        if !self.evidence_ready || !self.reads.iter().any(|read| read.id == id) {
            return;
        }
        if let Some(index) = self.selected_reads.iter().position(|value| *value == id) {
            self.selected_reads.remove(index);
        } else if self.selected_reads.len() < 16 {
            self.selected_reads.push(id);
            self.selected_reads.sort_unstable();
        }
        self.edit_generation += 1;
    }

    fn can_submit(&self, withdrawn: bool) -> bool {
        if !self.snapshot_ready || self.selected.is_none() {
            return false;
        }
        if withdrawn {
            self.current
                .as_ref()
                .is_some_and(|current| current.kind != "withdrawn")
        } else {
            self.evidence_ready
                && !self.selected_reads.is_empty()
                && self.selected_reads.len() <= 16
                && KINDS.iter().any(|(kind, _)| *kind == self.kind)
                && !self.summary.trim().is_empty()
                && self.summary.len() <= 2000
                && !self.summary.contains('\0')
        }
    }

    fn submit_request(&self, withdrawn: bool, request_key: &str) -> Option<Value> {
        if !self.can_submit(withdrawn) {
            return None;
        }
        let signal = self.selected.as_ref()?;
        let (kind, summary, reads) = if withdrawn {
            ("withdrawn", "", Vec::new())
        } else {
            (
                self.kind.as_str(),
                self.summary.trim(),
                self.selected_reads.clone(),
            )
        };
        Some(
            json!({"operation":"skill.feedback.submit", "signal_id":signal.id,
            "expected_signal_state_version":signal.state_version,
            "expected_feedback_version":signal.feedback_revision,
            "request_key":request_key, "kind":kind, "summary":summary, "read_ids":reads}),
        )
    }

    pub(super) fn accept(&mut self, request: &Value, data: Value) -> anyhow::Result<()> {
        match request["operation"].as_str().unwrap_or("") {
            "skill.signals.list" => {
                #[derive(Deserialize)]
                struct Page {
                    signals: Vec<Signal>,
                    catalog_version: u64,
                    #[serde(default)]
                    next_cursor: String,
                }
                let page: Page = serde_json::from_value(data)?;
                anyhow::ensure!(
                    page.signals.len() <= PAGE_SIZE && page.catalog_version <= i64::MAX as u64,
                    crate::i18n::label("deerflow.feedback.signal_limit")
                );
                for signal in &page.signals {
                    signal.validate()?;
                }
                anyhow::ensure!(
                    page.signals.windows(2).all(|rows| rows[0].id < rows[1].id),
                    crate::i18n::label("deerflow.feedback.invalid_order")
                );
                self.signals_nav
                    .accept(request, &page.next_cursor, "cursor")?;
                if let Some(selected) = &self.selected {
                    if let Some(updated) = page.signals.iter().find(|row| row.id == selected.id) {
                        anyhow::ensure!(
                            selected.same_identity(updated)
                                && updated.state_version >= selected.state_version
                                && updated.feedback_revision >= selected.feedback_revision,
                            crate::i18n::label("deerflow.feedback.changed")
                        );
                        if updated.state_version != selected.state_version
                            || updated.feedback_revision != selected.feedback_revision
                        {
                            self.revoke_evidence();
                            self.selected = Some(updated.clone());
                        }
                    }
                }
                self.signals = page.signals;
                self.signals_loaded = true;
                self.signals_stale = false;
            }
            "skill.signals.get" => {
                #[derive(Deserialize)]
                struct Page {
                    signal: Signal,
                    reads: Vec<Read>,
                    #[serde(default)]
                    next_cursor: String,
                }
                let page: Page = serde_json::from_value(data)?;
                anyhow::ensure!(
                    page.reads.len() <= PAGE_SIZE
                        && page.reads.len() as u64 <= page.signal.read_count,
                    crate::i18n::label("deerflow.feedback.read_limit")
                );
                for read in &page.reads {
                    read.validate()?;
                }
                anyhow::ensure!(
                    page.reads.windows(2).all(|rows| rows[0].id < rows[1].id),
                    crate::i18n::label("deerflow.feedback.read_order")
                );
                self.observe(page.signal, request)?;
                self.reads_nav
                    .accept(request, &page.next_cursor, "cursor")?;
                self.reads = page.reads;
                self.evidence_ready = self.requested_generation == Some(self.edit_generation);
                if !self.evidence_ready {
                    self.selected_reads.clear();
                }
            }
            "skill.feedback.get" => {
                #[derive(Deserialize)]
                struct Snapshot {
                    signal: Signal,
                    feedback: Option<Feedback>,
                    evidence_current: bool,
                }
                let snapshot: Snapshot = serde_json::from_value(data)?;
                if let Some(feedback) = &snapshot.feedback {
                    feedback.validate(&snapshot.signal)?;
                    anyhow::ensure!(
                        feedback.revision == snapshot.signal.feedback_revision
                            && feedback.signal_state_version <= snapshot.signal.state_version
                            && snapshot.evidence_current
                                == (feedback.kind != "withdrawn"
                                    && feedback.signal_state_version
                                        == snapshot.signal.state_version),
                        crate::i18n::label("deerflow.feedback.version_mismatch")
                    );
                } else {
                    anyhow::ensure!(
                        snapshot.signal.feedback_revision == 0 && !snapshot.evidence_current,
                        crate::i18n::label("deerflow.feedback.missing_revision")
                    );
                }
                self.observe(snapshot.signal, request)?;
                self.current = snapshot.feedback;
                self.evidence_current = snapshot.evidence_current;
                self.snapshot_ready = self.requested_generation == Some(self.edit_generation);
            }
            "skill.feedback.list" => {
                #[derive(Deserialize)]
                struct Page {
                    revisions: Vec<Feedback>,
                    current_revision: u64,
                    #[serde(default)]
                    next_cursor: String,
                }
                let page: Page = serde_json::from_value(data)?;
                let signal = self.selected.as_ref().ok_or_else(|| {
                    anyhow::anyhow!(crate::i18n::label("deerflow.feedback.select"))
                })?;
                anyhow::ensure!(
                    request["signal_id"] == signal.id
                        && page.revisions.len() <= PAGE_SIZE
                        && page.current_revision <= 1000,
                    crate::i18n::label("deerflow.feedback.invalid_history")
                );
                for revision in &page.revisions {
                    revision.validate(signal)?;
                    anyhow::ensure!(
                        revision.revision <= page.current_revision,
                        crate::i18n::label("deerflow.feedback.newer_revision")
                    );
                }
                anyhow::ensure!(
                    page.revisions
                        .windows(2)
                        .all(|rows| rows[0].revision < rows[1].revision),
                    crate::i18n::label("deerflow.feedback.revision_order")
                );
                self.history_nav
                    .accept(request, &page.next_cursor, "cursor")?;
                if page.current_revision != signal.feedback_revision {
                    self.snapshot_ready = false;
                }
                self.history = page.revisions;
                self.history_revision = page.current_revision;
                self.history_loaded = true;
            }
            "skill.feedback.submit" => {
                #[derive(Deserialize)]
                struct Result {
                    feedback: Feedback,
                    current_revision: u64,
                    replayed: bool,
                }
                let result: Result = serde_json::from_value(data)?;
                let signal = self.pending_submit.as_ref().ok_or_else(|| {
                    anyhow::anyhow!(crate::i18n::label("deerflow.feedback.missing_request"))
                })?;
                result.feedback.validate(signal)?;
                anyhow::ensure!(
                    request["signal_id"] == result.feedback.signal_id
                        && request["expected_signal_state_version"]
                            == result.feedback.signal_state_version
                        && request["expected_feedback_version"]
                            .as_u64()
                            .and_then(|v| v.checked_add(1))
                            == Some(result.feedback.revision)
                        && request["kind"] == result.feedback.kind
                        && request["read_ids"] == json!(result.feedback.read_ids)
                        && (result.feedback.summary_redacted
                            || request["summary"] == result.feedback.summary)
                        && result.current_revision >= result.feedback.revision
                        && result.current_revision <= 1000
                        && (result.replayed || result.current_revision == result.feedback.revision),
                    crate::i18n::label("deerflow.feedback.receipt_mismatch")
                );
                self.last_result = Some(tr!(
                    "deerflow.feedback.confirmed",
                    label = if result.replayed {
                        crate::i18n::label("deerflow.feedback.replayed")
                    } else {
                        crate::i18n::label("deerflow.feedback.feedback")
                    },
                    revision = result.feedback.revision,
                    current = result.current_revision
                ));
                self.pending_submit = None;
                self.signals_stale = true;
                // A replay can return an older revision. Only feedback.get may
                // install an authoritative current judgment.
                self.revoke_evidence();
            }
            _ => anyhow::bail!(crate::i18n::label("deerflow.feedback.unknown_action")),
        }
        Ok(())
    }
}

impl DeerFlowSettings {
    pub(super) fn feedback_editable(&self) -> bool {
        !self.busy()
            && !self.applying()
            && !self.dirty
            && !self.needs_apply
            && self.status["running"] == true
            && !self.skill_browser.mutations_pending()
            && self.skill_browser.feedback.selected.is_some()
    }
}

impl Waku {
    pub(in crate::app) fn deerflow_feedback_edited(&mut self, cx: &mut Context<Self>) {
        let value = self
            .deerflow_settings
            .feedback_input
            .read(cx)
            .content()
            .to_owned();
        let browser = &mut self.deerflow_settings.skill_browser.feedback;
        if browser.summary != value {
            browser.summary = value;
            browser.edit_generation += 1;
            self.deerflow_settings.confirm_manage = None;
            cx.notify();
        }
    }

    pub(super) fn render_deerflow_feedback(
        &self,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let state = &self.deerflow_settings;
        let browser = &state.skill_browser.feedback;
        let unavailable = state.busy() || state.applying() || state.status["running"] != true;
        let editable = state.feedback_editable();
        let mut group = df_group(theme).child(df_label(
            crate::i18n::label("deerflow.feedback.title"),
            crate::i18n::label("deerflow.feedback.hint"),
            theme,
        ));
        group = group.child(df_button(
            "df-signals-refresh",
            crate::i18n::label("deerflow.feedback.refresh_signals"),
            unavailable,
            false,
            theme,
            cx,
            |this, _, cx| {
                this.deerflow_request(
                    "manage",
                    json!({"operation":"skill.signals.list", "limit":PAGE_SIZE}),
                    cx,
                );
            },
        ));
        if browser.signals_stale {
            group = group.child(df_label(
                crate::i18n::label("deerflow.feedback.refresh_required"),
                crate::i18n::label("deerflow.feedback.changed_hint"),
                theme,
            ));
        }
        if browser.signals_loaded {
            if browser.signals.is_empty() {
                group = group.child(df_label(
                    crate::i18n::label("deerflow.feedback.empty"),
                    crate::i18n::label("deerflow.feedback.empty_hint"),
                    theme,
                ));
            }
            for signal in &browser.signals {
                let signal = signal.clone();
                group = group.child(df_button(SharedString::from(format!("df-signal-{}", signal.id)),
                    tr!(
                        "deerflow.feedback.signal",
                        source = signal.target.source_id,
                        name = signal.target.name,
                        root = signal.root_id,
                        reads = signal.read_count
                    ),
                    unavailable || browser.signals_stale, browser.selected.as_ref().is_some_and(|old| old.id == signal.id), theme, cx,
                    move |this, _, cx| {
                        if this.deerflow_settings.busy() { return; }
                        this.deerflow_settings.skill_browser.feedback.choose(signal.clone());
                        this.deerflow_settings.confirm_manage = None;
                        this.deerflow_request("manage", json!({"operation":"skill.signals.get", "signal_id":signal.id, "limit":PAGE_SIZE}), cx);
                    }));
            }
            group = group.child(self.render_skill_page_nav(
                "signals",
                &browser.signals_nav,
                unavailable || browser.signals_stale,
                theme,
                cx,
            ));
        }
        if let Some(result) = &browser.last_result {
            group = group.child(df_label(
                crate::i18n::label("deerflow.feedback.receipt"),
                result.clone(),
                theme,
            ));
        }
        let Some(signal) = &browser.selected else {
            return group.into_any_element();
        };
        group = group.child(df_label(format!("{} / {} · {}", signal.target.source_id, signal.target.name, signal.target.scope),
            tr!(
                "deerflow.feedback.details",
                root = signal.root_id,
                chat = signal.root_session_id,
                version = signal.version,
                state = signal.state_version,
                revision = signal.feedback_revision,
                reads = signal.read_count,
                tasks = signal.run_count,
                roles = signal.role_count,
                completed = signal.completed_runs,
                failed = signal.failed_runs,
                cancelled = signal.cancelled_runs,
                uncertain = signal.uncertain_runs,
                pending = if signal.collection_pending {
                    crate::i18n::label("deerflow.feedback.collecting_suffix")
                } else {
                    ""
                }
            ),
            theme,
        ));
        if let Some(quality) = &signal.quality {
            let label = match quality.kind.as_str() {
                "skill_quality_success" => crate::i18n::label("deerflow.feedback.positive"),
                "skill_quality_failure" => crate::i18n::label("deerflow.feedback.negative"),
                "pending" => crate::i18n::label("deerflow.feedback.collecting"),
                "uncertain_effect" | "uncertain" => {
                    crate::i18n::label("deerflow.feedback.uncertain")
                }
                "cancelled" => crate::i18n::label("deerflow.feedback.task_cancelled"),
                "budget" | "quota" => crate::i18n::label("deerflow.feedback.budget"),
                "network" => crate::i18n::label("deerflow.feedback.network_failure"),
                "permission" => crate::i18n::label("deerflow.feedback.permission"),
                "unknown_failure" => crate::i18n::label("deerflow.feedback.unknown_failure"),
                _ => crate::i18n::label("deerflow.feedback.unconfirmed"),
            };
            group = group.child(df_label(
                crate::i18n::label("deerflow.feedback.attribution"),
                tr!(
                    "deerflow.feedback.attribution_detail",
                    label = label,
                    confidence = quality.confidence,
                    source = quality.source,
                    revision = quality.feedback_revision,
                    reads = format!("{:?}", quality.evidence_read_ids),
                    detail = if quality.eligible {
                        crate::i18n::label("deerflow.feedback.counts")
                    } else {
                        crate::i18n::label("deerflow.feedback.excluded")
                    }
                ),
                theme,
            ));
        }
        let mut actions = div().flex().flex_wrap().gap(px(6.0));
        for (suffix, label, operation) in [
            (
                "reads",
                crate::i18n::label("deerflow.feedback.refresh_reads"),
                "skill.signals.get",
            ),
            (
                "current",
                crate::i18n::label("deerflow.feedback.refresh_current"),
                "skill.feedback.get",
            ),
            (
                "history",
                crate::i18n::label("deerflow.feedback.refresh_history"),
                "skill.feedback.list",
            ),
        ] {
            let id = signal.id.clone();
            actions = actions.child(df_button(
                SharedString::from(format!("df-feedback-{suffix}")),
                label,
                unavailable,
                false,
                theme,
                cx,
                move |this, _, cx| {
                    let mut request = json!({"operation":operation, "signal_id":id});
                    if operation != "skill.feedback.get" {
                        request["limit"] = json!(PAGE_SIZE);
                    }
                    this.deerflow_request("manage", request, cx);
                },
            ));
        }
        group = group.child(actions);
        for read in &browser.reads {
            let id = read.id;
            let selected = browser.selected_reads.contains(&id);
            group = group
                .child(df_label(
                    tr!(
                        "deerflow.feedback.read",
                        sequence = id,
                        path = read.kind,
                        bytes = read.bytes,
                        time = read.path
                    ),
                    tr!(
                        "deerflow.feedback.read_detail",
                        task = read.run_id,
                        session = read.session_id,
                        attempt = read.attempt_id,
                        role = if read.role_id.is_empty() {
                            crate::i18n::label("deerflow.feedback.main")
                        } else {
                            &read.role_id
                        },
                        details = read.observed_at,
                        hash = read.hash,
                        result = read.outcome,
                        effects = if read.effects_uncertain {
                            crate::i18n::label("deerflow.feedback.uncertain_suffix")
                        } else {
                            ""
                        }
                    ),
                    theme,
                ))
                .child(df_button(
                    SharedString::from(format!("df-feedback-read-{id}")),
                    if selected {
                        crate::i18n::label("deerflow.feedback.unreference")
                    } else {
                        crate::i18n::label("deerflow.feedback.reference")
                    },
                    !editable
                        || !browser.evidence_ready
                        || !selected && browser.selected_reads.len() >= 16,
                    selected,
                    theme,
                    cx,
                    move |this, _, cx| {
                        if this.deerflow_settings.feedback_editable() {
                            this.deerflow_settings
                                .skill_browser
                                .feedback
                                .toggle_read(id);
                            this.deerflow_settings.confirm_manage = None;
                            cx.notify();
                        }
                    },
                ));
        }
        group = group.child(self.render_skill_page_nav(
            "signal-reads",
            &browser.reads_nav,
            unavailable || !browser.evidence_ready,
            theme,
            cx,
        ));
        group = group.child(df_label(
            tr!(
                "deerflow.feedback.selected",
                count = browser.selected_reads.len()
            ),
            tr!(
                "deerflow.feedback.selection_hint",
                ids = format!("{:?}", browser.selected_reads)
            ),
            theme,
        ));
        if browser.snapshot_ready {
            if let Some(feedback) = &browser.current {
                group = group.child(render_feedback(
                    feedback,
                    if browser.evidence_current {
                        crate::i18n::label("deerflow.feedback.current")
                    } else {
                        crate::i18n::label("deerflow.feedback.outdated")
                    },
                    theme,
                ));
            } else {
                group = group.child(df_label(
                    crate::i18n::label("deerflow.feedback.none"),
                    crate::i18n::label("deerflow.feedback.none_hint"),
                    theme,
                ));
            }
        } else {
            group = group.child(df_label(
                crate::i18n::label("deerflow.feedback.refresh_before"),
                crate::i18n::label("deerflow.feedback.revision_hint"),
                theme,
            ));
        }
        let mut kinds = div().flex().flex_wrap().gap(px(6.0));
        for (kind, label_key) in KINDS {
            kinds = kinds.child(df_button(
                SharedString::from(format!("df-feedback-kind-{kind}")),
                crate::i18n::label(label_key),
                !editable,
                browser.kind == kind,
                theme,
                cx,
                move |this, _, cx| {
                    if this.deerflow_settings.feedback_editable() {
                        let browser = &mut this.deerflow_settings.skill_browser.feedback;
                        browser.kind = kind.to_owned();
                        browser.edit_generation += 1;
                        this.deerflow_settings.confirm_manage = None;
                        cx.notify();
                    }
                },
            ));
        }
        group = group
            .child(kinds)
            .child(df_label(
                crate::i18n::label("deerflow.feedback.description"),
                crate::i18n::label("deerflow.feedback.instructions"),
                theme,
            ))
            .child(
                div()
                    .id("df-feedback-summary")
                    .h(px(100.0))
                    .w_full()
                    .overflow_hidden()
                    .overflow_y_scroll()
                    .p(px(10.0))
                    .rounded(px(6.0))
                    .border_1()
                    .border_color(theme.border_strong)
                    .bg(theme.inset)
                    .child(state.feedback_input.clone()),
            );
        for (withdrawn, label) in [
            (false, crate::i18n::label("deerflow.feedback.submit")),
            (true, crate::i18n::label("deerflow.feedback.withdraw")),
        ] {
            group = group.child(df_button(
                SharedString::from(format!("df-feedback-submit-{withdrawn}")),
                label,
                !editable || !browser.can_submit(withdrawn),
                false,
                theme,
                cx,
                move |this, _, cx| {
                    if this.deerflow_settings.feedback_editable() {
                        if let Some(request) = this
                            .deerflow_settings
                            .skill_browser
                            .feedback
                            .submit_request(withdrawn, &Uuid::new_v4().to_string())
                        {
                            this.deerflow_settings.confirm_manage = None;
                            this.deerflow_request("manage", request, cx);
                        }
                    }
                },
            ));
        }
        if browser.summary.len() > 2000 {
            group = group.child(df_label(
                crate::i18n::label("deerflow.feedback.too_long"),
                tr!("deerflow.feedback.length", bytes = browser.summary.len()),
                theme,
            ));
        }
        if browser.history_loaded {
            group = group.child(df_label(
                crate::i18n::label("deerflow.feedback.history"),
                tr!(
                    "deerflow.feedback.history_hint",
                    revision = browser.history_revision
                ),
                theme,
            ));
            if browser.history.is_empty() {
                group = group.child(df_label(
                    crate::i18n::label("deerflow.feedback.no_revisions"),
                    crate::i18n::label("deerflow.feedback.no_history"),
                    theme,
                ));
            }
            for feedback in &browser.history {
                group = group.child(render_feedback(
                    feedback,
                    crate::i18n::label("deerflow.feedback.previous"),
                    theme,
                ));
            }
            group = group.child(self.render_skill_page_nav(
                "feedback-history",
                &browser.history_nav,
                unavailable,
                theme,
                cx,
            ));
        }
        group.into_any_element()
    }
}

fn render_feedback(feedback: &Feedback, title: &str, theme: Theme) -> AnyElement {
    df_label(
        tr!(
            "deerflow.feedback.revision",
            title = title,
            revision = feedback.revision,
            time = kind_label(&feedback.kind)
        ),
        tr!(
            "deerflow.feedback.record",
            details = feedback.summary,
            version = feedback.signal_state_version,
            reads = format!("{:?}", feedback.read_ids),
            summary = feedback.created_at,
            redacted = if feedback.summary_redacted {
                crate::i18n::label("deerflow.feedback.redacted")
            } else {
                ""
            }
        ),
        theme,
    )
    .into_any_element()
}

#[cfg(test)]
#[path = "feedback_tests.rs"]
mod tests;
