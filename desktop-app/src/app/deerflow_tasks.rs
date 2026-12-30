//! Durable Go task state belongs to the attached conversation, not a chat turn.
//! Parsing, tree ordering and display strings are cached when responses arrive.
use super::*;
mod approvals;
mod attention;
mod artifacts;
mod chat_approvals;
mod chat_scan;
#[cfg(all(test, target_os = "windows"))]
mod chat_window_tests;
mod external;
mod result_history;
mod foreground;
mod receipts;
pub(super) mod runtime_view;
mod session_budget;
use crate::ui::ActivationExt;
use session_budget::BudgetLoadState;
use std::collections::BTreeMap;
use waku_protocol::deerflow_tasks::{
    Action, ApprovalDecision, Artifact, ArtifactPage, BackgroundDetail, CancelScope, Capabilities,
    Command, Decision, Event, Execution, Node, Resources, Response, StatusChange,
};

const PAGE_SIZE: u32 = 40;
const ARTIFACT_PAGE_SIZE: u32 = 32;
const MAX_NODES: usize = 2048;
const MAX_CACHE_BYTES: usize = 16 * 1024 * 1024;
type Key = (String, String);

pub(super) fn is_background_dispatch(item: &ActivityItem) -> bool {
    item.mcp_server.is_none()
        && item.tool_name.as_deref().unwrap_or(&item.title) == "background_agent"
}

fn chat_node(node: &Node) -> bool {
    node.external.is_some() || node.mode == "background" && !node.task_id.is_empty()
}

// A continuation can restart at version one on the same logical node.
fn superseded(current: &Node, incoming: &Node) -> bool {
    if current.task_id == incoming.task_id {
        return current.version > incoming.version;
    }
    !incoming.task_id.is_empty() && current.continuation_of == incoming.task_id
}

fn sync_task_rows<T: PartialEq>(list: &ListState, previous: &mut Vec<T>, next: Vec<T>) {
    if *previous == next {
        return;
    }
    let offset = list.logical_scroll_top();
    let anchor = previous.get(offset.item_ix);
    let anchored_index = anchor.and_then(|key| next.iter().position(|candidate| candidate == key));
    let prefix = previous
        .iter()
        .zip(&next)
        .take_while(|(a, b)| a == b)
        .count();
    let suffix = previous[prefix..]
        .iter()
        .rev()
        .zip(next[prefix..].iter().rev())
        .take_while(|(a, b)| a == b)
        .count();
    list.splice(
        prefix..previous.len() - suffix,
        next.len() - prefix - suffix,
    );
    // Keep the visible task and its pixel offset when other rows move around it.
    list.scroll_to(gpui::ListOffset {
        item_ix: anchored_index.unwrap_or_else(|| offset.item_ix.min(next.len().saturating_sub(1))),
        offset_in_item: if anchored_index.is_some() {
            offset.offset_in_item
        } else {
            px(0.0)
        },
    });
    *previous = next;
}

fn bounded(value: &str, max: usize) -> bool {
    !value.is_empty() && value.len() <= max && !value.chars().any(char::is_control)
}
fn digest(value: &str) -> bool {
    value.len() == 64
        && value
            .bytes()
            .all(|c| c.is_ascii_digit() || (b'a'..=b'f').contains(&c))
}
fn version(value: u64) -> bool {
    value <= i64::MAX as u64
}
fn describe_resources(resources: &Resources) -> anyhow::Result<SharedString> {
    let descriptor = &resources.descriptor;
    anyhow::ensure!(
        bounded(&resources.status, 64) && resources.reason.len() <= 4096,
        crate::i18n::label("deerflow.tasks.invalid_resources")
    );
    if resources.status == "unreconstructable" {
        anyhow::ensure!(
            !resources.can_authorize && resources.version == 0 && descriptor.version == 0
                && descriptor.config_digest.is_empty() && descriptor.schema_digest.is_empty()
                && descriptor.servers.as_deref().unwrap_or_default().is_empty()
                && descriptor.tools.as_deref().unwrap_or_default().is_empty(),
            crate::i18n::label("deerflow.tasks.invalid_resources")
        );
        return Ok(tr!("deerflow.tasks.resources_failed", reason = resources.reason).into());
    }
    let (Some(servers), Some(tools)) = (&descriptor.servers, &descriptor.tools) else {
        anyhow::bail!(crate::i18n::label("deerflow.tasks.invalid_resources"));
    };
    anyhow::ensure!(
        resources.version > 0 && version(resources.version) && matches!(descriptor.version, 1 | 2)
            && digest(&descriptor.config_digest) && digest(&descriptor.schema_digest)
            && servers.len() <= 128 && tools.len() <= 1024
            && servers.iter().chain(tools).all(|s| bounded(s, 512)),
        crate::i18n::label("deerflow.tasks.invalid_resources")
    );
    Ok(tr!(
            "deerflow.tasks.resources",
            state = resources.status,
            detail = resources.reason,
            services = servers.join(", "),
            tools = tools.join(", "),
            config = descriptor.config_digest,
            protocol = descriptor.schema_digest
        ).into())
}
fn key(node: &Node) -> Key {
    (node.root_id.clone(), node.id.clone())
}
fn background_id(node: &Node) -> Option<&str> {
    if !node.task_id.is_empty() {
        Some(&node.task_id)
    } else {
        node.background_execution
            .as_ref()
            .map(|reference| reference.task_id.as_str())
    }
}
fn background_version(node: &Node) -> u64 {
    if !node.task_id.is_empty() {
        node.version
    } else {
        node.background_execution
            .as_ref()
            .map_or(0, |reference| reference.version)
    }
}
fn status_label(status: &str) -> &str {
    match status {
        "queued" | "pending" => crate::i18n::label("deerflow.tasks.queued"),
        "cancelling" => crate::i18n::label("deerflow.tasks.cancelling"),
        "running" => crate::i18n::label("deerflow.tasks.running"),
        "waiting_input" => crate::i18n::label("deerflow.tasks.waiting"),
        "suspended" => crate::i18n::label("deerflow.tasks.paused"),
        "suspending" => crate::i18n::label("deerflow.tasks.pausing"),
        "resuming" => crate::i18n::label("deerflow.tasks.resuming"),
        "completed" => crate::i18n::label("deerflow.tasks.completed"),
        "failed" => crate::i18n::label("deerflow.tasks.failed"),
        "cancelled" | "canceled" => crate::i18n::label("deerflow.tasks.cancelled"),
        "needs_reconciliation" => crate::i18n::label("deerflow.tasks.interrupted"),
        "unavailable" => crate::i18n::label("deerflow.tasks.unavailable"),
        _ => status,
    }
}
fn is_terminal(status: &str) -> bool {
    matches!(
        status,
        "completed" | "failed" | "cancelled" | "canceled" | "unavailable" | "needs_reconciliation"
    )
}

#[cfg_attr(test, derive(Clone))]
struct CachedNode {
    card: Option<result_history::NativeCard>,
    bytes: usize,
    node: Node,
    title: SharedString,
    subtitle: SharedString,
    runtime_description: SharedString,
    progress: SharedString,
    runtime_metadata: SharedString,
    runtime_context: Option<(SharedString, SharedString)>,
    started_at: Option<u64>,
    details: SharedString,
    result: SharedString,
}
impl CachedNode {
    fn parse(node: Node, session: &str) -> anyhow::Result<Self> {
        anyhow::ensure!(
            bounded(&node.id, 4096)
                && bounded(&node.root_id, 4096)
                && node.root_session_id == session
                && bounded(&node.role, 256)
                && bounded(&node.status, 64)
                && version(node.version)
                && version(node.attempt)
                && node.depth <= 3
                && node.model.len() <= 256
                && node.description.len() <= 32768
                && node.blocked_reason.len() <= 4096
                && node.allowed_actions.len() <= 16
                && node.allowed_actions.iter().all(|a| bounded(a, 64))
                && matches!(node.mode.as_str(), "root" | "foreground" | "background")
                && node.task_id.len() <= 256
                && node.invocation_id.len() <= 4096
                && node.origin_tool_call_id.len() <= 4096
                && node.parent_id.len() <= 4096
                && node.parent_id != node.id
                && node.artifacts.len() <= 128,
            crate::i18n::label("deerflow.tasks.invalid_node")
        );
        if node.mode == "root" {
            anyhow::ensure!(
                node.id == format!("root/{}", node.root_id)
                    && node.parent_id.is_empty()
                    && node.depth == 0,
                crate::i18n::label("deerflow.tasks.invalid_root")
            );
        } else {
            anyhow::ensure!(
                node.id == node.invocation_id && !node.parent_id.is_empty() && node.depth > 0,
                crate::i18n::label("deerflow.tasks.invalid_child")
            );
        }
        if let Some(execution) = &node.execution {
            anyhow::ensure!(
                bounded(&execution.run_id, 256)
                    && bounded(&execution.status, 64)
                    && execution.version > 0
                    && version(execution.version),
                crate::i18n::label("deerflow.tasks.invalid_execution")
            );
        }
        if let Some(reference) = &node.background_execution {
            anyhow::ensure!(
                bounded(&reference.task_id, 256)
                    && reference.version > 0
                    && version(reference.version)
                    && reference.interaction_id.len() <= 256
                    && bounded(&reference.status, 64),
                crate::i18n::label("deerflow.tasks.invalid_background")
            );
        }
        for time in [&node.created_at, &node.updated_at].into_iter().flatten() {
            anyhow::ensure!(
                chrono::DateTime::parse_from_rfc3339(time).is_ok(),
                crate::i18n::label("deerflow.tasks.invalid_time")
            );
        }
        let mut lines = vec![tr!(
                "deerflow.tasks.metadata",
                role = node.role,
                mode = match node.mode.as_str() {
                "root" => crate::i18n::label("deerflow.tasks.root"),
                "foreground" => crate::i18n::label("deerflow.tasks.foreground"),
                _ => crate::i18n::label("deerflow.tasks.background"),
            },
                status = status_label(&node.status),
                model = if node.model.is_empty() {
                crate::i18n::label("deerflow.tasks.missing")
            } else {
                &node.model
            },
                attempt = node.attempt,
                version = node.version
            )];
        if !node.description.is_empty() {
            lines.push(node.description.clone());
        }
        if let Some(cmd) = &node.command {
            anyhow::ensure!(bounded(&cmd.state, 64) && cmd.tail.len() <= 4096, crate::i18n::label("deerflow.tasks.invalid_progress"));
            lines.push(tr!("deerflow.tasks.command", state = status_label(&cmd.state), time = cmd.started_at));
            if let Some(at) = &cmd.last_output_at {
                lines.push(tr!("deerflow.tasks.output", at = at, output = cmd.tail));
            }
            if let Some(code) = cmd.exit_code {
                lines.push(tr!("deerflow.tasks.exit_code", code = code));
            }
        }
        if let Some(external) = &node.external {
            external::validate(external)?;
            lines.push(tr!("deerflow.tasks.external_agent", agent = external.agent, workspace = external.workspace));
            if let Some(elapsed) = external::elapsed(&node) {
                lines.push(tr!("deerflow.tasks.elapsed", elapsed = elapsed));
            }
            if !external.last_activity.is_empty() {
                lines.push(tr!("deerflow.tasks.activity", activity = external.last_activity));
            }
        }
        let mut wait_label = String::new();
        if let Some(waiting) = &node.waiting {
            anyhow::ensure!(
                bounded(&waiting.kind, 64)
                    && waiting.task_ids.len() <= 128
                    && waiting.task_ids.iter().all(|s| bounded(s, 256))
                    && waiting.intent_count <= 128,
                crate::i18n::label("deerflow.tasks.invalid_wait")
            );
            wait_label = match waiting.kind.as_str() {
                "permission" => tr!("deerflow.tasks.approvals_pending", count = waiting.intent_count),
                "task_wait" => tr!("deerflow.tasks.children_pending", count = waiting.task_ids.len()),
                "mixed" => crate::i18n::label("deerflow.tasks.both_pending").into(),
                "suspended" => crate::i18n::label("deerflow.tasks.wait_resume").into(),
                _ => crate::i18n::label("deerflow.tasks.condition").into(),
            };
            lines.push(wait_label.clone());
        }
        if !node.blocked_reason.is_empty() {
            lines.push(tr!("deerflow.tasks.reason", reason = node.blocked_reason));
        }
        if let Some(usage) = &node.usage {
            anyhow::ensure!(
                matches!(usage.scope.as_str(), "root_total" | "invocation")
                    && (usage.scope == "root_total") == (node.mode == "root")
                    && [
                        usage.model_calls,
                        usage.tool_calls,
                        usage.input_tokens,
                        usage.output_tokens,
                        usage.total_tokens,
                        usage.held_tokens
                    ]
                    .into_iter()
                    .all(version),
                crate::i18n::label("deerflow.tasks.invalid_usage")
            );
            lines.push(tr!(
                    "deerflow.tasks.usage",
                    scope = if usage.scope == "root_total" {
                    crate::i18n::label("deerflow.tasks.root_usage")
                } else {
                    crate::i18n::label("deerflow.tasks.own_usage")
                },
                    models = usage.model_calls,
                    tools = usage.tool_calls,
                    input = usage.input_tokens,
                    output = usage.output_tokens,
                    total = usage.total_tokens,
                    reserved = usage.held_tokens,
                    estimate = if usage.estimated { crate::i18n::label("deerflow.tasks.estimated") } else { "" }
                ));
            if let Some(budget) = &node.budget {
                anyhow::ensure!(
                    node.mode == "root"
                        && [
                            budget.max_tokens,
                            budget.max_model_calls,
                            budget.max_tool_calls
                        ]
                        .into_iter()
                        .all(version)
                        && budget.stop_reason.len() <= 128,
                    crate::i18n::label("deerflow.tasks.invalid_budget")
                );
                for (label, limit, used, reserved) in [
                    (
                        "Token",
                        budget.max_tokens,
                        usage.total_tokens,
                        usage.held_tokens,
                    ),
                    (crate::i18n::label("deerflow.tasks.model_calls"), budget.max_model_calls, usage.model_calls, 0),
                    (crate::i18n::label("deerflow.memory.tool"), budget.max_tool_calls, usage.tool_calls, 0),
                ] {
                    lines.push(if limit == 0 {
                        tr!("deerflow.tasks.unlimited", label = label, used = used)
                    } else {
                        tr!(
                                "deerflow.tasks.remaining",
                                label = label,
                                used = used,
                                limit = limit,
                                remaining = limit.saturating_sub(used).saturating_sub(reserved),
                                reserved = if reserved > 0 {
                                crate::i18n::label("deerflow.tasks.reserved")
                            } else {
                                ""
                            }
                            )
                    });
                }
                if !budget.stop_reason.is_empty() {
                    let reason = match budget.stop_reason.as_str() {
                        "max_tokens" => crate::i18n::label("deerflow.tasks.tokens_exhausted"),
                        "max_turn_requests" => crate::i18n::label("deerflow.tasks.calls_exhausted"),
                        "cancelled" => crate::i18n::label("deerflow.tasks.cancelled_timeout"),
                        "end_turn" => crate::i18n::label("deerflow.tasks.turn_complete"),
                        other => other,
                    };
                    lines.push(tr!("deerflow.tasks.stop_reason", reason = reason));
                }
            }
        } else {
            lines.push(crate::i18n::label("deerflow.tasks.no_usage").into());
        }
        let runtime_context = node.context_usage.and_then(|usage| {
            let percent = usage_meter::context_percent(ContextUsage {
                tokens: usage.used,
                window: Some(usage.size),
                ..ContextUsage::default()
            })?;
            let label = tr!("deerflow.tasks.context", percent = format!("{:.1}", percent));
            let hint = tr!("deerflow.tasks.last_usage", used = usage.used, total = usage.size);
            lines.push(format!("{label} · {hint}"));
            Some((SharedString::from(label), SharedString::from(hint)))
        });
        for artifact in &node.artifacts {
            anyhow::ensure!(
                bounded(&artifact.id, 1024)
                    && bounded(&artifact.name, 1024)
                    && artifact.mime_type.len() <= 256
                    && version(artifact.size),
                crate::i18n::label("deerflow.tasks.invalid_artifact")
            );
            lines.push(tr!(
                    "deerflow.tasks.artifact",
                    name = artifact.name,
                    type_name = artifact.mime_type,
                    bytes = artifact.size,
                    id = artifact.id
                ));
        }
        if !node.artifacts.is_empty() {
            lines.push(crate::i18n::label("deerflow.tasks.artifact_hint").into());
        }
        let result = if let Some(result) = &node.result {
            anyhow::ensure!(result.text.len() <= 131072, crate::i18n::label("deerflow.tasks.oversize"));
            format!(
                "{}{}",
                result.text,
                if result.truncated {
                    crate::i18n::label("deerflow.tasks.truncated")
                } else {
                    ""
                }
            )
        } else {
            crate::i18n::label("deerflow.tasks.no_result").into()
        };
        lines.push(tr!(
                "deerflow.tasks.node",
                root = node.root_id,
                node = node.id,
                background = if node.task_id.is_empty() {
                String::new()
            } else {
                tr!("deerflow.tasks.background_id", id = node.task_id)
            }
            ));
        let display_role = node.external.as_ref().map_or(node.role.as_str(), |e| e.agent.as_str());
        let title = format!("{} · {}", display_role, status_label(&node.status)).into();
        let subtitle = format!(
            "{}{}",
            match node.mode.as_str() {
                "root" => crate::i18n::label("deerflow.tasks.root"),
                "foreground" => crate::i18n::label("deerflow.tasks.foreground"),
                _ => crate::i18n::label("deerflow.tasks.background"),
            },
            if wait_label.is_empty() {
                String::new()
            } else {
                format!(" · {wait_label}")
            }
        )
        .into();
        let bytes = serde_json::to_vec(&node)?.len() * 2
            + lines.iter().map(String::len).sum::<usize>()
            + result.len();
        let runtime_description: SharedString = if !node.blocked_reason.is_empty() {
            format!("{} · {}", node.description, node.blocked_reason)
        } else if node.description.is_empty() {
            crate::i18n::label("deerflow.tasks.no_description").into()
        } else {
            node.description.clone()
        }
        .into();
        let progress: SharedString = node
            .usage
            .as_ref()
            .map_or_else(
                || crate::i18n::label("deerflow.tasks.no_progress").to_owned(),
                |usage| {
                    tr!(
                            "deerflow.tasks.progress",
                            prefix = if node.mode == "root" {
                            crate::i18n::label("deerflow.tasks.includes_agents")
                        } else {
                            ""
                        },
                            models = usage.model_calls,
                            tools = usage.tool_calls,
                            tokens = usage.total_tokens,
                            suffix = if usage.estimated { crate::i18n::label("deerflow.tasks.estimated") } else { "" }
                        )
                },
            )
            .into();
        let progress = if let Some(external) = node.external.as_ref().filter(|e| !e.last_activity.is_empty()) {
            SharedString::from(format!("{} · {}", external.agent, external.last_activity))
        } else { progress };
        let mut runtime_metadata = format!(
            "{} · {}",
            subtitle,
            if node.model.is_empty() {
                crate::i18n::label("deerflow.tasks.no_model")
            } else {
                &node.model
            }
        );
        if node.external.is_some() && let Some(elapsed) = external::elapsed(&node) {
            runtime_metadata.push_str(&format!(" · {elapsed}"));
        }
        let runtime_metadata: SharedString = runtime_metadata.into();
        let started_at = node
            .created_at
            .as_ref()
            .and_then(|time| chrono::DateTime::parse_from_rfc3339(time).ok())
            .and_then(|time| u64::try_from(time.timestamp()).ok());
        let bytes = bytes
            + runtime_description.len()
            + progress.len()
            + runtime_metadata.len()
            + runtime_context
                .as_ref()
                .map_or(0, |(label, hint)| label.len() + hint.len());
        Ok(Self {
            card: result_history::NativeCard::for_node(&node),
            bytes,
            node,
            title,
            subtitle,
            runtime_description,
            progress,
            runtime_metadata,
            runtime_context,
            started_at,
            details: lines.join("\n\n").into(),
            result: result.into(),
        })
    }
}

fn validate_detail(session: &str, task_id: &str, detail: &BackgroundDetail) -> anyhow::Result<()> {
    anyhow::ensure!(
        detail.id == task_id && detail.version > 0 && version(detail.version)
            && (detail.root_session_id == session
                || (detail.root_session_id.is_empty() && detail.session_id == session)),
        crate::i18n::label("deerflow.tasks.background_mismatch")
    );
    if let Some(interaction) = &detail.interaction {
        anyhow::ensure!(
            bounded(&interaction.id, 256)
                && interaction.task_version == detail.version
                && interaction.inputs().len() <= 128,
            crate::i18n::label("deerflow.tasks.invalid_interaction")
        );
        let mut ids = HashSet::new();
        for intent in interaction.inputs() {
            anyhow::ensure!(
                bounded(&intent.id, 256)
                    && ids.insert(&intent.id)
                    && intent.version > 0
                    && version(intent.version)
                    && bounded(&intent.tool_call_id, 256)
                    && bounded(&intent.tool_name, 512)
                    && digest(&intent.arguments_digest)
                    && intent.arguments_summary.len() <= 16384,
                crate::i18n::label("deerflow.tasks.invalid_approval")
            );
        }
    }
    Ok(())
}

struct Preview {
    // Only cache the unmodified arguments. The header follows the UI locale.
    arguments: SharedString,
    command: Option<SharedString>,
    options: Option<SharedString>,
}
pub(super) struct TaskBrowser {
    budget: Option<waku_protocol::deerflow_tasks::SessionBudget>,
    budget_inputs: Option<[Entity<TextInput>; 3]>,
    budget_edit_version: u64,
    budget_retry: Option<Action>,
    budget_open_requested: bool,
    budget_state: BudgetLoadState,
    budget_request_started: Option<Instant>,
    budget_panel_visible: bool,
    connection: String,
    session: String,
    capabilities: Capabilities,
    pending: Option<Command>,
    next: Option<Action>,
    queued_action: Option<Action>,
    learning_recovery: Option<(String, Action)>,
    nodes: BTreeMap<Key, Rc<CachedNode>>,
    // Conversation activity survives inspector filters and page-window changes.
    chat_nodes: BTreeMap<Key, Rc<CachedNode>>,
    result_history: result_history::ResultHistory,
    attention: attention::Attention,
    task_index: HashMap<String, Key>,
    live_count: usize,
    detached_count: usize,
    live_chat_tasks: usize,
    child_active_count: usize,
    review: chat_approvals::ChatApprovals,
    external_updates: Vec<Key>,
    external_approval_count: usize,
    finished_turn_at: Option<Instant>,
    tree_scan_started: Option<Instant>,
    chat_scan: chat_scan::ChatScan,
    pub(super) runtime_view: runtime_view::RuntimeView,
    show_management: bool,
    show_receipts: bool,
    uncached_live: bool,
    uncached_detached: bool,
    partial_view: bool,
    refresh_needed: bool,
    status_revision: u64,
    panel_execution_requested: bool,
    rows: Vec<Key>,
    collapsed: HashSet<Key>,
    list: ListState,
    selected: Option<Key>,
    root_filter: Option<String>,
    cursor: String,
    has_more: bool,
    loaded: bool,
    stale: bool,
    seen: HashSet<Key>,
    traversing: bool,
    error: Option<String>,
    detail: Option<BackgroundDetail>,
    external_diff: Option<usize>,
    execution: Option<Execution>,
    foreground: foreground::ForegroundRecovery,
    foreground_queue_wait: bool,
    resource_summary: Option<SharedString>,
    confirmation: Option<(&'static str, Action)>,
    receipts: receipts::ReceiptBrowser,
    transfer: Option<artifacts::Transfer>,
    save_selecting: bool,
    artifact_notice: Option<SharedString>,
    saved_artifact: Option<PathBuf>,
    artifact_preview: Option<SharedString>,
    artifact_preview_generation: u64,
    artifact_page: Option<ArtifactPage>,
}
impl Default for TaskBrowser {
    fn default() -> Self {
        Self {
            budget: None,
            budget_inputs: None,
            budget_edit_version: 0,
            budget_retry: None,
            budget_open_requested: false,
            budget_state: BudgetLoadState::Idle,
            budget_request_started: None,
            budget_panel_visible: false,
            connection: String::new(),
            session: String::new(),
            capabilities: Capabilities::default(),
            pending: None,
            next: None,
            queued_action: None,
            learning_recovery: None,
            nodes: BTreeMap::new(),
            chat_nodes: BTreeMap::new(),
            result_history: Default::default(),
            attention: Default::default(),
            task_index: HashMap::new(),
            live_count: 0,
            detached_count: 0,
            live_chat_tasks: 0,
            child_active_count: 0,
            review: Default::default(),
            external_updates: Vec::new(),
            external_approval_count: 0,
            finished_turn_at: None,
            tree_scan_started: None,
            chat_scan: Default::default(),
            runtime_view: Default::default(),
            show_management: false,
            show_receipts: false,
            uncached_live: false,
            uncached_detached: false,
            partial_view: false,
            refresh_needed: false,
            status_revision: 0,
            panel_execution_requested: false,
            rows: vec![],
            collapsed: HashSet::new(),
            list: ListState::new(0, ListAlignment::Top, px(200.0)),
            selected: None,
            root_filter: None,
            cursor: String::new(),
            has_more: false,
            loaded: false,
            stale: true,
            seen: HashSet::new(),
            traversing: false,
            error: None,
            detail: None,
            external_diff: None,
            execution: None,
            foreground: Default::default(),
            foreground_queue_wait: false,
            resource_summary: None,
            confirmation: None,
            receipts: Default::default(),
            transfer: None,
            save_selecting: false,
            artifact_notice: None,
            saved_artifact: None,
            artifact_preview: None,
            artifact_preview_generation: 0,
            artifact_page: None,
        }
    }
}

impl TaskBrowser {
    pub(super) fn bot_pending_counts(&self) -> (usize, usize) {
        let approvals = self.nodes.values().filter(|n| approvals::needs_approval(&n.node)).count();
        (self.child_active_count, approvals)
    }

    fn ready(&mut self, connection_id: String, session_id: String, capabilities: Capabilities) {
        if !bounded(&connection_id, 128) || !bounded(&session_id, 256) {
            return;
        }
        if self.connection == connection_id && self.session == session_id {
            self.capabilities = capabilities;
            self.invalidate_status(true, true, false);
            self.panel_execution_requested = self.budget_panel_visible && self.capabilities.executions;
            self.budget_ready();
            return;
        }
        self.receipts.clear();
        self.transfer = None;
        self.save_selecting = false;
        self.artifact_page = None;
        self.review.invalidate();
        if self.review.locate.as_ref().is_some_and(|(expected, _)| expected != &session_id) {
            self.review.locate = None;
        }
        if self.session != session_id {
            self.finished_turn_at = None;
            self.budget = None;
            self.budget_inputs = None;
            self.budget_retry = None;
            self.nodes.clear();
            self.chat_nodes.clear();
            self.result_history.dirty = true;
            self.attention = Default::default();
            self.selected = None;
            self.root_filter = None;
            self.uncached_live = false;
            self.uncached_detached = false;
            self.partial_view = false;
            self.loaded = false;
            self.cursor.clear();
            self.has_more = false;
            self.rebuild();
        }
        self.pending = None;
        self.queued_action = None;
        self.next = None;
        self.clear_detail();
        self.chat_scan = Default::default();
        self.chat_scan.stale = true;
        self.stale = true;
        self.connection = connection_id;
        self.session = session_id;
        self.capabilities = capabilities;
        self.status_revision = 0;
        self.panel_execution_requested = self.budget_panel_visible && self.capabilities.executions;
        self.invalidate_status(true, false, false);
        self.foreground = foreground::ForegroundRecovery::connected(self.capabilities.executions);
        self.budget_ready();
        if self.show_receipts && self.capabilities.tool_receipts {
            self.next = Some(receipts::list_action(None, false));
        } else if self.capabilities.tree {
            self.next = Some(self.list_action(None));
        }
        if self
            .learning_recovery
            .as_ref()
            .is_some_and(|(native, _)| native != &self.session)
        {
            self.learning_recovery = None;
        }
    }

    /// A language switch is a one-shot UI action. Reformat the existing
    /// bounded snapshots in memory without resetting selections, pending
    /// approvals, scroll positions, cursors or the live request generation.
    pub(super) fn refresh_localized_text(&mut self) {
        if let Some(error) = &mut self.error {
            waku_client::Diagnostic::refresh_cached(error);
        }
        if let BudgetLoadState::Error(error) = &mut self.budget_state {
            waku_client::Diagnostic::refresh_cached(error);
        }
        self.foreground.refresh_localized_text();
        for (key, cached) in &mut self.nodes {
            if let Ok(next) = CachedNode::parse(cached.node.clone(), &cached.node.root_session_id) {
                let next = Rc::new(next);
                if let Some(external) = self.chat_nodes.get_mut(key)
                    && Rc::ptr_eq(cached, external)
                {
                    *external = next.clone();
                }
                *cached = next;
            }
        }
        for (key, cached) in &mut self.chat_nodes {
            if self.nodes.get(key).is_some_and(|node| Rc::ptr_eq(node, cached)) {
                continue;
            }
            if let Ok(next) = CachedNode::parse(cached.node.clone(), &cached.node.root_session_id) {
                *cached = Rc::new(next);
            }
        }
        self.runtime_view.refresh_localized_text(&self.nodes);
        self.receipts.refresh_localized_text();
        self.list.remeasure_items(0..self.rows.len());
        if let Some(resources) = self.detail.as_ref().and_then(|detail| detail.resources.as_ref()) {
            self.resource_summary = describe_resources(resources).ok();
        }
    }

    pub(super) fn sync_runtime(&mut self, session: &AgentSession) -> bool {
        if self.runtime_view.sync(session) {
            self.runtime_view.rebuild_agents(&self.nodes);
            true
        } else {
            false
        }
    }

    fn invalidate_status(&mut self, tree: bool, execution: bool, budget: bool) {
        if tree && self.capabilities.tree {
            self.refresh_needed = true;
            self.chat_scan.dirty = true;
        }
        self.foreground.refresh_needed |= execution && self.capabilities.executions;
        if budget && self.capabilities.session_budget && self.budget_panel_visible {
            self.budget_open_requested = true;
        }
    }

    fn apply_status_change(
        &mut self,
        connection: &str,
        session: &str,
        revision: u64,
        tree: bool,
        execution: bool,
        budget: bool,
    ) -> bool {
        if self.connection != connection
            || self.session != session
            || !self.capabilities.status_updates
            || revision <= self.status_revision
        {
            return false;
        }
        let gap = revision != self.status_revision + 1;
        self.status_revision = revision;
        // Executions also appear in the tree. A missing notification can affect any section.
        self.invalidate_status(tree || execution || gap, execution || gap, budget || gap);
        true
    }

    /// Apply the session scopes first. Only accepted notifications can
    /// invalidate the shared Bot overview, including a missed revision.
    fn apply_notification(&mut self, connection: &str, session: &str, change: &StatusChange) -> bool {
        let gap = change.revision != self.status_revision.saturating_add(1);
        self.apply_status_change(
            connection, session, change.revision, change.tree, change.execution, change.budget,
        ) && (gap || change.overview.unwrap_or(change.tree || change.execution))
    }

    fn queue_panel_snapshot(&mut self) {
        self.invalidate_status(true, true, true);
        self.panel_execution_requested = self.capabilities.executions;
    }

    fn panel_snapshot_pending(&self) -> bool {
        self.panel_execution_requested || self.budget_open_requested
            || self.pending.as_ref().is_some_and(|command| matches!(
                &command.action, Action::List { .. } | Action::BudgetGet
            ) || matches!(&command.action, Action::ExecutionGet { run_id } if run_id.is_empty()))
    }

    pub(super) fn has_live(&self) -> bool {
        self.live_count > 0 || self.uncached_live
    }
    pub(super) fn has_live_detached(&self) -> bool {
        self.detached_count > 0 || self.uncached_detached
    }
    pub(super) fn external_activity_label(&self) -> Option<String> {
        if self.review.len() > 0 {
            return Some(tr!("deerflow.approvals.waiting_tasks", count = self.review.len()));
        }
        let count = self.external_updates.len();
        if count == 0 && self.live_chat_tasks > 0 {
            return None;
        }
        if count == 0 {
            return self.finished_turn_at.map(|_| if self.activity_syncing() {
                crate::i18n::label("deerflow.tasks.syncing").into()
            } else { crate::i18n::label("deerflow.acp.working").into() });
        }
        if self.activity_syncing() {
            return Some(crate::i18n::label("deerflow.tasks.syncing").into());
        }
        Some(match (self.external_approval_count, count) {
            (0, 1) => crate::i18n::label("deerflow.acp.working").into(),
            (0, total) => tr!("deerflow.tasks.working", total = total),
            (pending, total) if pending < total => {
                tr!("deerflow.tasks.pending_summary", running = total - pending, pending = pending)
            }
            (1, _) => crate::i18n::label("deerflow.tasks.confirm_required").into(),
            (pending, _) => tr!("deerflow.tasks.pending_count", pending = pending),
        })
    }
    pub(super) fn defer_completion_notification(&mut self, chat: &AgentSession) -> bool {
        if !self.capabilities.tree || self.connection.is_empty() && self.live_chat_tasks == 0 {
            return false;
        }
        if self.live_chat_tasks == 0 && self.finished_turn_at.is_none()
            && !result_history::turn_dispatched_background(chat)
        {
            return false;
        }
        // Dispatch and TurnFinished can arrive before the first tree page
        // containing the child. Wait for a post-turn snapshot before notifying.
        self.finished_turn_at = Some(Instant::now());
        self.invalidate_status(true, false, false);
        true
    }
    fn disconnect(&mut self) {
        self.review.invalidate();
        self.attention.opening = None;
        self.chat_scan = Default::default();
        self.chat_scan.stale = true;
        self.foreground.disconnect();
        self.budget_request_started = None;
        if !matches!(self.budget_state, BudgetLoadState::Idle) {
            self.budget_open_requested = false;
            self.budget_state =
                BudgetLoadState::Error(crate::i18n::label("deerflow.tasks.limits_disconnected").into());
        }
        self.receipts.clear();
        self.connection.clear();
        self.pending = None;
        self.next = None;
        self.queued_action = None;
        self.learning_recovery = None;
        self.stale = true;
        self.clear_detail();
        self.transfer = None;
        self.save_selecting = false;
        self.artifact_page = None;
        self.error = Some(crate::i18n::label("deerflow.tasks.disconnected").into());
    }
    fn clear_detail(&mut self) {
        self.detail = None;
        self.external_diff = None;
        self.execution = None;
        self.resource_summary = None;
        self.confirmation = None;
    }
    fn drop_cached_nodes(&mut self) {
        // A bounded page window cannot prove evicted work completed. Retain
        // two aggregate facts, cleared only by a complete unfiltered refresh.
        self.uncached_live |= self.live_count > 0;
        self.uncached_detached |= self.detached_count > 0;
        self.nodes.clear();
        self.seen.clear();
        self.collapsed.clear();
        self.selected = None;
        self.stale = true;
        self.artifact_page = None;
        self.clear_detail();
        self.partial_view = true;
        self.rebuild();
    }
    fn list_action(&self, cursor: Option<String>) -> Action {
        Action::List {
            root_id: self.root_filter.clone(),
            cursor,
            limit: PAGE_SIZE,
            order: (self.root_filter.is_none() && self.capabilities.recent_order)
                .then(|| "recent".into()),
        }
    }
    fn queue_learning_recovery(
        &mut self,
        native_session: &str,
        run_id: Option<&str>,
        receipts: bool,
    ) -> bool {
        if run_id.is_some_and(|run| !bounded(run, 256)) {
            return false;
        }
        let action = if receipts {
            receipts::list_action(None, true)
        } else if let Some(run) = run_id {
            Action::Get {
                root_id: run.to_owned(),
                node_id: format!("root/{run}"),
            }
        } else {
            Action::List {
                root_id: None,
                cursor: None,
                limit: PAGE_SIZE,
                order: None,
            }
        };
        self.queue_task_navigation(native_session, action)
    }
    fn queue_task_navigation(&mut self, native_session: &str, action: Action) -> bool {
        if !bounded(native_session, 256)
            || self.learning_recovery.is_some()
            || self.queued_action.is_some()
            || self.pending.as_ref().is_some_and(|command| !matches!(command.action, Action::List { .. }))
            || self.transfer.is_some()
            || self.save_selecting
        {
            return false;
        }
        // A list response validates against its original filter and cursor.
        // Keep that view unchanged until the in-flight read has completed.
        self.learning_recovery = Some((native_session.to_owned(), action));
        true
    }
    fn take_learning_recovery(&mut self) -> Option<Action> {
        if self.connection.is_empty()
            || self.pending.is_some()
            || self.queued_action.is_some()
            || self.transfer.is_some()
            || self.save_selecting
        {
            return None;
        }
        let (native, action) = self.learning_recovery.take()?;
        if native != self.session {
            return None;
        }
        let receipts = matches!(action, Action::ReceiptList { .. });
        if if receipts {
            !self.capabilities.tool_receipts
        } else {
            !self.capabilities.tree
        } {
            self.error = Some(crate::i18n::label("deerflow.tasks.unsupported").into());
            return None;
        }
        self.show_management = true;
        self.show_receipts = receipts;
        self.clear_detail();
        self.next = None;
        self.refresh_needed = false;
        if receipts {
            return Some(action);
        }
        self.root_filter = match &action {
            Action::Get { root_id, .. } => Some(root_id.clone()),
            Action::List { .. } => None,
            _ => return None,
        };
        self.drop_cached_nodes();
        self.cursor.clear();
        self.has_more = false;
        self.loaded = false;
        self.partial_view = false;
        self.traversing = false;
        // Establish a filtered list before selecting the historical root. The
        // same filter then applies to updates and cannot evict that selection.
        if matches!(action, Action::Get { .. }) {
            self.next = Some(action);
        }
        Some(self.list_action(None))
    }
    fn runtime_page_action(&self) -> Option<Action> {
        (self.has_more
            && !self.show_management
            && !self.partial_view
            && self.root_filter.is_none()
            && self.error.is_none()
            && self.nodes.len() + PAGE_SIZE as usize <= MAX_NODES)
            .then(|| self.list_action(Some(self.cursor.clone())))
    }
    fn selected(&self) -> Option<&CachedNode> {
        self.nodes.get(self.selected.as_ref()?).map(Rc::as_ref)
    }
    fn stop_selected_agent(&self, node: &Node) -> Option<Action> {
        let selected = &self.selected()?.node;
        (self.capabilities.cancel
            && selected.id == node.id
            && selected.root_id == node.root_id
            && selected.version == node.version
            && node.mode != "root"
            && node.version > 0
            && !is_terminal(&node.status)
            && node.status != "cancelling"
            && node.allowed_actions.iter().any(|a| a == "cancel_subtree"))
        .then(|| Action::Cancel {
            root_id: node.root_id.clone(),
            node_id: node.id.clone(),
            scope: CancelScope::Subtree,
            expected_version: node.version,
        })
    }
    fn artifacts_for<'a>(&'a self, node: &'a Node) -> &'a [Artifact] {
        self.artifact_page
            .as_ref()
            .filter(|page| page.root_id == node.root_id && page.node_id == node.id)
            .map_or(&node.artifacts, |page| &page.artifacts)
    }
    fn rebuild(&mut self) {
        self.attention.rebuild(&self.chat_nodes);
        self.task_index.clear();
        self.live_count = 0;
        self.detached_count = 0;
        self.child_active_count = 0;
        self.review.sync(&self.chat_nodes);
        // An overview link can outlive its request. A complete, fresh snapshot
        // must retire an unmatched link so it cannot steal focus later.
        if !self.chat_scan.stale && !self.chat_scan.dirty && self.chat_scan.cursor.is_none()
            && self.review.locate.as_ref().is_some_and(|(native, _)| native == &self.session)
        {
            self.review.locate = None;
        }
        if self.result_history.dirty {
            self.result_history.update_summaries(&self.chat_nodes);
        }
        self.external_updates.clear();
        self.external_approval_count = 0;
        self.live_chat_tasks = 0;
        for (key, cached) in &self.chat_nodes {
            self.live_chat_tasks += usize::from(!is_terminal(&cached.node.status));
            if cached.node.external.is_some() && !is_terminal(&cached.node.status) {
                self.external_approval_count += usize::from(approvals::needs_approval(&cached.node));
                self.external_updates.push(key.clone());
            }
        }
        for (key, cached) in &self.nodes {
            if !cached.node.task_id.is_empty() {
                self.task_index
                    .insert(cached.node.task_id.clone(), key.clone());
            }
            if !is_terminal(&cached.node.status) {
                self.live_count += 1;
                if cached.node.mode == "background" {
                    self.detached_count += 1;
                }
                if cached.node.mode != "root" {
                    self.child_active_count += 1;
                }
            }
        }
        self.external_updates.sort_by_cached_key(|key| {
            let node = &self.chat_nodes[key].node;
            let updated = node.updated_at.as_deref()
                .and_then(|time| chrono::DateTime::parse_from_rfc3339(time).ok());
            std::cmp::Reverse((approvals::needs_approval(node), updated))
        });
        fn walk(
            key: &Key,
            nodes: &BTreeMap<Key, Rc<CachedNode>>,
            children: &BTreeMap<Key, Vec<Key>>,
            collapsed: &HashSet<Key>,
            seen: &mut HashSet<Key>,
            rows: &mut Vec<Key>,
        ) {
            if !seen.insert(key.clone()) {
                return;
            }
            rows.push(key.clone());
            if !collapsed.contains(key) {
                if let Some(items) = children.get(key) {
                    for child in items {
                        if nodes.contains_key(child) {
                            walk(child, nodes, children, collapsed, seen, rows);
                        }
                    }
                }
            }
        }
        let mut children: BTreeMap<Key, Vec<Key>> = BTreeMap::new();
        let mut roots = vec![];
        for (key, cached) in &self.nodes {
            let parent = (cached.node.root_id.clone(), cached.node.parent_id.clone());
            if cached.node.parent_id.is_empty() || !self.nodes.contains_key(&parent) {
                roots.push(key.clone());
            } else {
                children.entry(parent).or_default().push(key.clone());
            }
        }
        let mut seen = HashSet::new();
        let mut rows = vec![];
        for key in roots {
            walk(
                &key,
                &self.nodes,
                &children,
                &self.collapsed,
                &mut seen,
                &mut rows,
            );
        }
        sync_task_rows(&self.list, &mut self.rows, rows);
        self.runtime_view.rebuild_agents(&self.nodes);
    }
    fn refreshing(&self) -> bool {
        self.pending.as_ref().is_some_and(|command| self.is_chat_scan(command)) || self.loaded
            && !self.stale
            && self
                .pending
                .as_ref()
                .is_some_and(|command| matches!(command.action, Action::List { .. }))
    }
    fn controls_busy(&self) -> bool {
        self.learning_recovery.is_some()
            || self.queued_action.is_some()
            || self.pending.is_some() && !self.refreshing()
    }
    fn sync_status(&self) -> &'static str {
        if self.connection.is_empty() {
            crate::i18n::label("deerflow.tasks.offline")
        } else if self.stale && self.loaded {
            crate::i18n::label("deerflow.tasks.stale")
        } else if !self.loaded {
            crate::i18n::label("deerflow.tasks.loading")
        } else if self.refresh_needed || self.refreshing() {
            crate::i18n::label("deerflow.tasks.syncing_cached")
        } else if self.capabilities.status_updates {
            crate::i18n::label("deerflow.tasks.synced")
        } else {
            crate::i18n::label("deerflow.tasks.manual_sync")
        }
    }
    fn begin(&mut self, action: Action) -> Option<Command> {
        if matches!(&action, Action::Cancel { .. })
            && self.selected().and_then(|selected| self.stop_selected_agent(&selected.node)).as_ref() != Some(&action)
        {
            return None;
        }
        let supported = if matches!(action, Action::BudgetGet | Action::BudgetSet { .. }) {
            self.capabilities.session_budget
        } else if matches!(action, Action::ReceiptList { .. }) {
            self.capabilities.tool_receipts
        } else if matches!(action, Action::ExecutionCancel { .. }) {
            self.capabilities.execution_cancel
        } else if matches!(
            action,
            Action::ExecutionGet { .. } | Action::ExecutionResume { .. }
        ) {
            self.capabilities.executions
        } else {
            self.capabilities.tree
        };
        if self.connection.is_empty() || !supported || self.queued_action.is_some() {
            return None;
        }
        if self.transfer.is_some() && !matches!(action, Action::ArtifactRead { .. }) {
            return None;
        }
        if self.refreshing() && !matches!(action, Action::List { .. }) {
            // The ACP driver is serial. Retain the explicit, version-bound
            // action and send it after the read, never concurrently.
            if matches!(action, Action::BudgetSet { .. }) {
                self.budget_state = BudgetLoadState::QueuedSave;
            }
            if !matches!(action, Action::BudgetGet) {
                self.confirmation = None;
            }
            self.queued_action = Some(action);
            return None;
        }
        if self.pending.is_some() {
            return None;
        }
        if self.next.as_ref() == Some(&action) {
            self.next = None;
        }
        if matches!(&action,Action::List{cursor,..} if cursor.as_ref().is_none_or(String::is_empty))
        {
            self.refresh_needed = false;
            self.seen.clear();
            self.traversing = true;
            self.partial_view = false;
            self.tree_scan_started = Some(Instant::now());
        }
        let command = Command {
            request_id: Uuid::new_v4().to_string(),
            connection_id: self.connection.clone(),
            session_id: self.session.clone(),
            action,
        };
        if matches!(command.action, Action::ReceiptList { .. }) {
            self.receipts.invalidate();
        }
        self.pending = Some(command.clone());
        if matches!(&command.action, Action::ExecutionGet {run_id} if run_id.is_empty()) {
            return Some(command);
        }
        match command.action {
            Action::BudgetGet => {
                self.budget_open_requested = false;
                self.budget_state = BudgetLoadState::Loading;
                self.budget_request_started = Some(Instant::now());
            }
            Action::BudgetSet { .. } => {
                self.budget_state = BudgetLoadState::Saving;
                self.budget_request_started = Some(Instant::now());
            }
            _ => {}
        }
        if !matches!(command.action, Action::BudgetGet | Action::BudgetSet { .. }) {
            self.error = None;
        }
        if !matches!(command.action, Action::BudgetGet) {
            self.confirmation = None;
        }
        Some(command)
    }
    fn accepts(&self, command: &Command) -> bool {
        self.connection == command.connection_id
            && self.session == command.session_id
            && self
                .pending
                .as_ref()
                .is_some_and(|p| p.request_id == command.request_id && p.action == command.action)
    }
    fn insert(&mut self, node: Node) -> anyhow::Result<()> {
        let node = CachedNode::parse(node, &self.session)?;
        let key = key(&node.node);
        if let Some(parent) = self
            .nodes
            .get(&(node.node.root_id.clone(), node.node.parent_id.clone()))
        {
            anyhow::ensure!(
                parent.node.depth + 1 == node.node.depth,
                crate::i18n::label("deerflow.tasks.parent_mismatch")
            );
        }
        anyhow::ensure!(
            self.nodes
                .values()
                .filter(|child| child.node.root_id == node.node.root_id
                    && child.node.parent_id == node.node.id)
                .all(|child| child.node.depth == node.node.depth + 1),
            crate::i18n::label("deerflow.tasks.depth_mismatch")
        );
        if let Some(old) = self.nodes.get(&key) {
            anyhow::ensure!(
                old.node.root_session_id == node.node.root_session_id
                    && old.node.parent_id == node.node.parent_id,
                crate::i18n::label("deerflow.tasks.tree_changed")
            );
            if superseded(&old.node, &node.node) {
                return Ok(());
            }
        }
        anyhow::ensure!(
            self.nodes.contains_key(&key) || self.nodes.len() < MAX_NODES,
            crate::i18n::label("deerflow.tasks.cache_full")
        );
        let retained_bytes: usize = self
            .nodes
            .iter()
            .filter(|(existing, _)| **existing != key)
            .map(|(_, cached)| cached.bytes)
            .sum();
        anyhow::ensure!(
            retained_bytes + node.bytes <= MAX_CACHE_BYTES,
            crate::i18n::label("deerflow.tasks.result_cache_full")
        );
        let node = Rc::new(node);
        self.cache_chat_node(&key, &node);
        self.nodes.insert(key, node);
        Ok(())
    }
    fn cache_chat_node(&mut self, key: &Key, cached: &Rc<CachedNode>) {
        if !chat_node(&cached.node) {
            self.result_history.dirty |= self.chat_nodes.remove(key).is_some();
            return;
        }
        if let Some(old) = self.chat_nodes.get(key) {
            if superseded(&old.node, &cached.node) {
                return;
            }
            if old.node.task_id != cached.node.task_id
                || old.node.version != cached.node.version
                || old.node.origin_tool_call_id != cached.node.origin_tool_call_id
                || old.node.status != cached.node.status
                || old.node.artifacts.len() != cached.node.artifacts.len()
                || approvals::needs_approval(&old.node) != approvals::needs_approval(&cached.node)
                || old.progress != cached.progress
                || old.subtitle != cached.subtitle
                || old.node.blocked_reason != cached.node.blocked_reason
            {
                self.result_history.changed.insert(key.clone());
                self.result_history.dirty = true;
            }
        } else {
            self.result_history.dirty = true;
        }
        self.attention.observe(key, self.chat_nodes.get(key).map(|v| &v.node), &cached.node);
        self.chat_nodes.insert(key.clone(), cached.clone());
    }
    fn accept(&mut self, command: &Command, response: Response) -> anyhow::Result<()> {
        anyhow::ensure!(self.accepts(command), crate::i18n::label("deerflow.tasks.expired"));
        if self.chat_command(command) {
            return self.accept_review(command, response);
        }
        match (&command.action, response) {
            (Action::BudgetGet | Action::BudgetSet { .. }, Response::Budget(budget)) => {
                anyhow::ensure!(
                    budget.session_id == self.session
                        && budget.version > 0
                        && version(budget.version),
                    crate::i18n::label("deerflow.tasks.budget_mismatch")
                );
                self.budget = Some(budget);
                if matches!(command.action, Action::BudgetSet { .. }) {
                    self.budget_inputs = None;
                }
                self.budget_retry = None;
                self.budget_state = BudgetLoadState::Ready;
                self.budget_request_started = None;
            }
            (
                Action::ReceiptList {
                    cursor,
                    limit,
                    uncertain_only,
                },
                Response::Receipts(page),
            ) => {
                self.receipts.accept_page(
                    &self.session,
                    cursor.as_deref(),
                    *limit,
                    *uncertain_only,
                    page,
                )?;
            }
            (
                Action::ArtifactList {
                    root_id,
                    node_id,
                    cursor,
                    limit,
                },
                Response::Artifacts(page),
            ) => {
                anyhow::ensure!(
                    self.selected.as_ref() == Some(&(root_id.clone(), node_id.clone()))
                        && page.root_id == *root_id
                        && page.node_id == *node_id
                        && page.consistency == "live_keyset"
                        && page.artifacts.len() <= *limit as usize
                        && *limit <= ARTIFACT_PAGE_SIZE
                        && page.next_cursor.len() <= 16384
                        && page.has_more == !page.next_cursor.is_empty()
                        && (!page.has_more || page.artifacts.len() == *limit as usize)
                        && (cursor.as_deref().unwrap_or("").is_empty()
                            || self.artifact_page.as_ref().is_some_and(|old| old.root_id
                                == *root_id
                                && old.node_id == *node_id
                                && old.has_more
                                && Some(old.next_cursor.as_str()) == cursor.as_deref())),
                    crate::i18n::label("deerflow.tasks.artifact_mismatch")
                );
                let mut previous = if cursor.as_deref().unwrap_or("").is_empty() {
                    None
                } else {
                    self.artifact_page
                        .as_ref()
                        .and_then(|old| old.artifacts.last())
                        .map(|artifact| artifact.id.as_str())
                };
                for artifact in &page.artifacts {
                    anyhow::ensure!(
                        bounded(&artifact.id, 1024)
                            && bounded(&artifact.name, 1024)
                            && artifact.mime_type.len() <= 256
                            && version(artifact.size)
                            && previous.is_none_or(|id| id < artifact.id.as_str()),
                        crate::i18n::label("deerflow.tasks.invalid_page")
                    );
                    previous = Some(&artifact.id);
                }
                self.artifact_page = Some(page);
            }
            (Action::ArtifactRead { .. }, Response::Artifact(chunk)) => {
                self.transfer
                    .as_ref()
                    .ok_or_else(|| anyhow::anyhow!(crate::i18n::label("deerflow.tasks.save_cancelled")))?
                    .receive(command, chunk)?;
                self.pending = None;
                return Ok(());
            }
            (
                Action::List {
                    root_id,
                    cursor,
                    limit,
                    ..
                },
                Response::Page(page),
            ) => {
                anyhow::ensure!(
                    page.session_id == self.session
                        && page.consistency == "live_keyset"
                        && page.nodes.len() <= *limit as usize
                        && page.next_cursor.len() <= 16384
                        && page.has_more == !page.next_cursor.is_empty()
                        && root_id == &self.root_filter
                        && (cursor.as_deref().unwrap_or("").is_empty()
                            || cursor.as_deref() == Some(self.cursor.as_str())),
                    crate::i18n::label("deerflow.tasks.invalid_pagination")
                );
                let mut page_keys = HashSet::new();
                for node in &page.nodes {
                    anyhow::ensure!(
                        root_id.as_ref().is_none_or(|root| root == &node.root_id)
                            && page_keys.insert(key(node)),
                        crate::i18n::label("deerflow.tasks.invalid_origin")
                    );
                    CachedNode::parse(node.clone(), &self.session)?;
                }
                for node in page.nodes {
                    self.seen.insert(key(&node));
                    self.insert(node)?;
                }
                self.cursor = page.next_cursor;
                self.has_more = page.has_more;
                self.loaded = true;
                self.stale = false;
                if !self.has_more {
                    self.nodes.retain(|key, _| self.seen.contains(key));
                    self.traversing = false;
                    if self.root_filter.is_none() && !self.partial_view {
                        let before = self.chat_nodes.len();
                        self.chat_nodes.retain(|key, _| self.seen.contains(key));
                        self.result_history.dirty |= before != self.chat_nodes.len();
                        self.attention.baseline = true;
                        self.chat_scan.stale = false;
                        if !self.refresh_needed {
                            self.chat_scan.dirty = false;
                        }
                        self.uncached_live = false;
                        self.uncached_detached = false;
                    }
                }
                if self
                    .selected
                    .as_ref()
                    .is_some_and(|key| !self.nodes.contains_key(key))
                {
                    self.selected = None;
                    self.artifact_page = None;
                    self.clear_detail();
                }
                let refresh_external = self.selected().and_then(|selected| {
                    let report = selected.node.external.as_ref()?;
                    let task_id = background_id(&selected.node)?;
                    self.detail.as_ref().is_none_or(|detail| {
                        detail.id != task_id
                            || detail.version != background_version(&selected.node)
                            || detail.status != selected.node.status
                            || detail.external.as_ref().is_none_or(|old| old.finished != report.finished)
                    }).then(|| Action::BackgroundGet { task_id: task_id.to_owned() })
                });
                if refresh_external.is_some() || self.detail.as_ref().is_some_and(|detail| {
                    self.selected().is_none_or(|selected| {
                        background_id(&selected.node) != Some(detail.id.as_str())
                            || background_version(&selected.node) != detail.version
                    })
                }) {
                    self.clear_detail();
                }
                if self.next.is_none() && self.queued_action.is_none() {
                    self.next = refresh_external;
                }
                if self
                    .execution
                    .as_ref()
                    .is_some_and(|execution| !self.execution_matches(execution))
                {
                    self.execution = None;
                }
            }
            (Action::Get { root_id, node_id }, Response::Node(node))
            | (
                Action::Cancel {
                    root_id, node_id, ..
                },
                Response::Node(node),
            ) => {
                anyhow::ensure!(
                    node.root_id == *root_id && node.id == *node_id,
                    crate::i18n::label("deerflow.tasks.node_mismatch")
                );
                let task_id = background_id(&node).unwrap_or_default().to_owned();
                let execution = node.execution.clone();
                self.insert(node)?;
                self.stale = false;
                if self.selected.as_ref() != Some(&(root_id.clone(), node_id.clone())) {
                    self.artifact_page = None;
                }
                self.selected = Some((root_id.clone(), node_id.clone()));
                self.clear_detail();
                if !task_id.is_empty() {
                    self.next = Some(Action::BackgroundGet { task_id });
                } else if self.capabilities.executions
                    && let Some(execution) = execution
                {
                    self.next = Some(Action::ExecutionGet {
                        run_id: execution.run_id,
                    });
                }
            }
            (Action::ExecutionGet { run_id }, Response::Execution(execution))
                if run_id.is_empty() =>
            {
                self.foreground.update(&self.session, execution)?;
                self.pending = None;
                return Ok(());
            }
            (Action::ExecutionCancel { run_id, .. }, Response::Execution(execution)) => {
                anyhow::ensure!(&execution.run_id == run_id, crate::i18n::label("deerflow.tasks.cancel_mismatch"));
                self.foreground.update(&self.session, execution)?;
                self.foreground.refresh_needed = true;
                self.invalidate_status(true, false, false);
            }
            (Action::ExecutionGet { run_id }, Response::Execution(execution)) => {
                anyhow::ensure!(
                    execution.session_id == self.session
                        && execution.run_id == *run_id
                        && bounded(&execution.run_id, 256)
                        && execution.version > 0
                        && version(execution.version)
                        && bounded(&execution.status, 64)
                        && execution.blocked_reason.len() <= 4096
                        && self.execution_matches(&execution),
                    crate::i18n::label("deerflow.tasks.foreground_mismatch")
                );
                self.execution = Some(execution);
            }
            (Action::ExecutionResume { .. }, Response::ExecutionFinished) => {
                self.clear_detail();
                self.foreground.refresh_needed = true;
                self.next = Some(self.list_action(None));
            }
            (Action::SteerTask { .. }, Response::Steer(_)) => {
                self.next = Some(self.list_action(None));
            }
            (Action::BackgroundGet { task_id }, Response::Background(detail))
            | (Action::Resume { task_id, .. }, Response::Background(detail))
            | (Action::AuthorizeResources { task_id, .. }, Response::Background(detail)) => {
                validate_detail(&self.session, task_id, &detail)?;
                anyhow::ensure!(
                    self.selected().is_some_and(|n| background_id(&n.node) == Some(task_id.as_str())),
                    crate::i18n::label("deerflow.tasks.background_mismatch")
                );
                if matches!(command.action, Action::BackgroundGet { .. })
                    && let Some(reference) = self
                        .selected()
                        .and_then(|selected| selected.node.background_execution.as_ref())
                {
                    anyhow::ensure!(
                        reference.version == detail.version
                            && reference.interaction_id
                                == detail
                                    .interaction
                                    .as_ref()
                                    .map_or("", |interaction| interaction.id.as_str()),
                        crate::i18n::label("deerflow.tasks.interaction_changed")
                    );
                }
                self.clear_detail();
                if let Some(resources) = &detail.resources {
                    self.resource_summary = Some(describe_resources(resources)?);
                }
                if let Some(external) = &detail.external {
                    external::validate(external)?;
                }
                if let Some(pending) = &detail.external_pending {
                    anyhow::ensure!(bounded(&pending.session_id, 512) && bounded(&pending.prompt_id, 512)
                        && bounded(&pending.agent, 64), crate::i18n::label("deerflow.tasks.invalid_receipt"));
                }
                self.detail = Some(detail);
                if !matches!(command.action, Action::BackgroundGet { .. }) && let Some(node) = self.selected() {
                    self.next = Some(Action::Get {
                        root_id: node.node.root_id.clone(),
                        node_id: node.node.id.clone(),
                    });
                }
            }
            _ => anyhow::bail!(crate::i18n::label("deerflow.tasks.response_mismatch")),
        }
        self.pending = None;
        self.rebuild();
        Ok(())
    }
    fn selected_allows(&self, action: &str) -> bool {
        self.selected().is_some_and(|selected| {
            selected
                .node
                .allowed_actions
                .iter()
                .any(|allowed| allowed == action)
        })
    }
    fn resume_action(&self) -> Option<Action> {
        let detail = self.detail.as_ref()?;
        (!self.stale
            && self.capabilities.resume
            && self.selected_allows("resume")
            && (detail.status == "suspended"
                || (detail.status == "waiting_input"
                    && detail
                        .interaction
                        .as_ref()
                        .is_some_and(|interaction| interaction.kind == "cancelled_roles")))
            && detail
                .interaction
                .as_ref()
                .is_none_or(|interaction| interaction.resumable)
            && detail
                .resources
                .as_ref()
                .is_none_or(|resources| resources.status == "ready"))
        .then(|| Action::Resume {
            task_id: detail.id.clone(),
            version: detail.version,
        })
    }
    fn execution_resume_action(&self) -> Option<Action> {
        let execution = self.execution.as_ref()?;
        (!self.stale
            && self.capabilities.executions
            && execution.status == "waiting_input"
            && execution.resumable
            && self.execution_matches(execution))
        .then(|| Action::ExecutionResume {
            run_id: execution.run_id.clone(),
            expected_version: execution.version,
        })
    }
    fn execution_matches(&self, execution: &Execution) -> bool {
        self.selected().is_some_and(|selected| {
            selected.node.task_id.is_empty()
                && selected.node.execution.as_ref().is_some_and(|reference| {
                    reference.run_id == execution.run_id && reference.version == execution.version
                })
        })
    }
}

impl Waku {
    fn request_deerflow_task(&mut self, session: Uuid, action: Action, cx: &mut Context<Self>) {
        let Some(driver) = self
            .runtimes
            .get(&session)
            .map(|runtime| runtime.driver.clone())
        else {
            if matches!(action, Action::BudgetGet) {
                self.request_session_budget(session, cx);
            } else if matches!(action, Action::BudgetSet { .. }) {
                self.deerflow_tasks
                    .entry(session)
                    .or_default()
                    .fail_budget_request(
                        &action,
                        crate::i18n::label("deerflow.tasks.save_unknown").into(),
                    );
                cx.notify();
            }
            return;
        };
        let Some(command) = self
            .deerflow_tasks
            .entry(session)
            .or_default()
            .begin(action)
        else {
            cx.notify();
            return;
        };
        cx.background_executor()
            .spawn(async move {
                driver.deerflow_tasks(command);
            })
            .detach();
        cx.notify();
    }
    pub(super) fn handle_deerflow_task_event(&mut self, session: Uuid, event: Event, cx: &mut Context<Self>) {
        let viewing = self.state.selected_session == Some(session)
            && self.right_panel_visible && self.workspace_page == WorkspacePage::Chat
            && matches!(self.active_right_panel_surface(),Some(RightPanelSurface::DeerFlowTasks));
        let browser = self.deerflow_tasks.entry(session).or_default();
        match event {
            Event::Invalidated {
                connection_id,
                session_id,
                status,
                cleanup,
            } => {
                if let Some(status) = status {
                    // The event pump restores the driver and dispatches queued reads
                    // once after the batch, so multiple notices share one snapshot.
                    if browser.apply_notification(&connection_id, &session_id, &status) {
                        self.invalidate_bot_today(&session_id, cx);
                        self.poll_desktop_schedule_notifications(cx);
                        if self.viewing_schedules() {
                            self.schedule_refresh(true, cx);
                        }
                    }
                    return;
                }
                if browser.connection == connection_id && browser.session == session_id {
                    if let Some(target) = cleanup
                        && let Some(chat) = self.state.session_mut(session)
                        && chat.provider == ProviderKind::DeerFlow
                        && let Some(turn) = chat.turns.last_mut()
                        && turn.status == TurnStatus::Running
                    {
                        turn.pending_cleanup = Some(Box::new(target));
                    }
                    browser.invalidate_status(true, true, false);
                    // Local prompt completion also invalidates the inspector.
                    // A server with a status stream sends its own scoped notice.
                    if !browser.capabilities.status_updates {
                        self.invalidate_bot_today(&session_id, cx);
                    }
                }
            }
            Event::Ready {
                connection_id,
                session_id,
                capabilities,
            } => {
                let reconnected = browser.connection != connection_id || browser.session != session_id;
                browser.ready(connection_id, session_id.clone(), capabilities);
                if reconnected && browser.session == session_id {
                    self.invalidate_bot_today(&session_id, cx);
                }
            }
            Event::Reply { command, response } => {
                if !browser.accepts(&command) {
                    return;
                }
                let session_snapshot = matches!(&command.action, Action::List { root_id: None, .. })
                    && matches!(&response, Response::Page(page) if !page.has_more);
                // A saved pending notice can outlive its driver connection.
                let discovery = match (&command.action, &response) {
                    (Action::ExecutionGet { run_id }, Response::Execution(state))
                        if run_id.is_empty() && self.state.sessions.iter()
                            .find(|s| s.id == session)
                            .and_then(|s| s.turns.last()?.pending_cleanup.as_deref())
                            .is_some_and(|target| target.run_id == state.run_id) =>
                    {
                        Some(state.clone())
                    }
                    _ => None,
                };
                let chat_scan = browser.is_chat_scan(&command);
                let result = if chat_scan {
                    browser.accept_chat_page(response)
                } else {
                    browser.accept(&command, response)
                };
                if let Err(error) = result {
                    if browser.chat_command(&command) {
                        browser.fail_review(error.to_string());
                        return;
                    }
                    if chat_scan {
                        browser.fail_chat_scan();
                        return;
                    }
                    if matches!(command.action, Action::BudgetGet | Action::BudgetSet { .. }) {
                        browser.fail_budget_request(&command.action, error.to_string());
                        browser.pending = None;
                        return;
                    }
                    browser.chat_scan.stale |= matches!(command.action, Action::List { .. });
                    browser.foreground.failed(
                        &command.action,
                        "invalid_response",
                        &error.to_string(),
                    );
                    browser.fail_budget_request(&command.action, error.to_string());
                    if let Some(transfer) = &browser.transfer {
                        transfer.fail(error.to_string());
                    }
                    browser.pending = None;
                    browser.queued_action = None;
                    browser.stale = true;
                    browser.receipts.invalidate();
                    browser.clear_detail();
                    browser.error = Some(error.to_string());
                } else if let Action::Get{root_id,node_id}=&command.action {
                    // Only acknowledge an explicit click whose freshly queried
                    // result actually reached the active inspector.
                    if let Some(key)=browser.attention.opening.take()
                        && viewing && browser.show_management && !browser.show_receipts
                        && key.0==*root_id && key.1==*node_id
                        && let Some(cached)=browser.nodes.get(&key) {
                        browser.attention.viewed(&key,&cached.node);
                        browser.attention.rebuild(&browser.chat_nodes);
                    }
                } else if let Some(execution) = discovery {
                    if let Some(chat) = self.state.sessions.iter_mut().find(|s| s.id == session)
                        && foreground::settle_cleanup_notice(chat, &execution)
                    {
                        self.state.mark_session_dirty(session);
                        // A task lookup can be the last event after TurnFinished.
                        // Save its single change even when the stream pump is idle.
                        self.save();
                        if self.state.selected_session == Some(session) {
                            self.remeasure_transcript_tail();
                        }
                    }
                } else if session_snapshot
                    && browser.finished_turn_at.is_some()
                    && (if chat_scan { !browser.chat_scan.dirty } else { !browser.refresh_needed && !browser.partial_view })
                    && (if chat_scan { browser.chat_scan.started } else { browser.tree_scan_started }) >= browser.finished_turn_at
                    && browser.live_chat_tasks == 0
                    && let Some(chat) = self.state.sessions.iter().find(|s| s.id == session)
                    && !chat.is_busy()
                {
                    browser.finished_turn_at = None;
                    if cx.active_window().is_none() {
                        let title = if chat.display_title() == AgentSession::DEFAULT_TITLE {
                            tr!("session.new_task")
                        } else {
                            chat.display_title().to_owned()
                        };
                        crate::platform::show_task_notification(
                            &task_notification_tag(session), &title, crate::i18n::label("deerflow.tasks.finished"), cx,
                        );
                    }
                }
            }
            Event::Failed {
                command,
                code,
                message,
                diagnostic,
            } => {
                if !browser.accepts(&command) {
                    return;
                }
                if browser.is_chat_scan(&command) {
                    browser.fail_chat_scan();
                    return;
                }
                browser.chat_scan.stale |= matches!(command.action, Action::List { .. });
                let localized = match diagnostic {
                    Some(diagnostic) => std::borrow::Cow::Owned(diagnostic.localized()),
                    None => waku_client::Diagnostic::localize_legacy(&message),
                };
                let message = localized.as_ref();
                if browser.chat_command(&command) {
                    browser.fail_review(message.to_owned());
                    return;
                }
                if browser.foreground.failed(&command.action, &code, message) {
                    browser.pending = None;
                    return;
                }
                let error = tr!(
                    "deerflow.tasks.failure_with_code",
                    message = message.chars().take(4000).collect::<String>(),
                    code = code
                );
                browser.fail_budget_request(&command.action, error.clone());
                browser.pending = None;
                if matches!(command.action, Action::BudgetGet | Action::BudgetSet { .. }) {
                    return;
                }
                browser.queued_action = None;
                browser.next = None;
                if let Some(transfer) = &browser.transfer {
                    transfer.fail(message.to_owned());
                }
                browser.stale = true;
                browser.receipts.invalidate();
                browser.clear_detail();
                browser.error = Some(error);
            }
        }
        self.sync_task_result_history(session);
    }
    pub(super) fn disconnect_deerflow_tasks(&mut self, session: Uuid) {
        if let Some(browser) = self.deerflow_tasks.get_mut(&session) {
            browser.disconnect();
        }
    }
    // The maintenance clock only expires existing requests. A timeout can
    // unblock queued work, but never schedules a retry of the expired read.
    pub(super) fn expire_deerflow_requests(&mut self, cx: &mut Context<Self>) {
        for (session, browser) in &mut self.deerflow_tasks {
            if !self.runtimes.get(session).is_some_and(|r| r.driver.is_local_reconnecting())
                && (browser.expire_budget_connection() || browser.expire_budget_request())
            {
                signal_event_pump(&self.event_wake_tx);
                cx.notify();
            }
        }
    }

    pub(super) fn task_panel_changed(&mut self, cx: &mut Context<Self>) {
        if !self.selected_session().is_some_and(|s| s.provider == ProviderKind::DeerFlow) {
            return;
        }
        if self.right_panel_visible
            && self.active_right_panel_surface() == Some(&RightPanelSurface::BotToday)
        {
            self.refresh_visible_today(cx);
        }
        signal_event_pump(&self.event_wake_tx);
    }

    pub(super) fn maybe_refresh_deerflow_tasks(&mut self, cx: &mut Context<Self>) {
        if let Some(id) = self.state.selected_session && self.sync_task_result_history(id) {
            cx.notify();
        }
        if self.daemon.local_transport_unavailable() {
            return;
        }
        let mut attach = None;
        if let Some(session) = self.state.sessions.iter().find(|s| {
            Some(s.id) == self.state.selected_session && s.provider == ProviderKind::DeerFlow
        }) {
            let browser = self.deerflow_tasks.entry(session.id).or_default();
            if session.detail_loaded
                && session.provider_cursor.is_some()
                && !session.is_busy()
                && browser.connection.is_empty()
                && !browser.foreground.attach_requested
                && !self.runtimes.contains_key(&session.id)
                && !self.runtime_attach_pending.contains(&session.id)
            {
                browser.foreground.attach_requested = true;
                browser.foreground.refresh_needed = true;
                attach = Some(session.id);
            }
            if browser.sync_runtime(session) {
                browser.invalidate_status(!browser.connection.is_empty(), false, false);
                cx.notify();
            }
        }
        if let Some(id) = attach {
            self.start_idle_runtime(id, cx);
        }
        let selected = self.state.selected_session;
        let visible = self.right_panel_visible
            && matches!(
                self.active_right_panel_surface(),
                Some(RightPanelSurface::DeerFlowTasks)
            );
        let mut opened_panels = vec![];
        for (session, browser) in &mut self.deerflow_tasks {
            if self.runtimes.get(session).is_some_and(|runtime| runtime.driver.is_local_reconnecting()) {
                continue;
            }
            let panel_visible = visible && selected == Some(*session);
            let can_connect = self.runtimes.contains_key(session)
                || self.state.sessions.iter().any(|candidate| {
                    candidate.id == *session && candidate.provider_cursor.is_some()
                });
            if browser.observe_budget_panel(panel_visible, can_connect) {
                opened_panels.push(*session);
            }
        }
        for session in opened_panels {
            self.queue_deerflow_panel_snapshot(session, cx);
        }
        let mut requests = vec![];
        let mut chat_requests = vec![];
        let mut queue_drains = vec![];
        for (session, browser) in &mut self.deerflow_tasks {
            if self.runtimes.get(session).is_some_and(|runtime| runtime.driver.is_local_reconnecting()) {
                continue;
            }
            if browser.foreground_queue_wait && !browser.foreground_blocks_queue() {
                browser.foreground_queue_wait = false;
                queue_drains.push(*session);
            }
            if browser
                .learning_recovery
                .as_ref()
                .is_some_and(|(native, _)| {
                    !self.state.sessions.iter().any(|candidate| {
                        candidate.id == *session
                            && candidate.provider == ProviderKind::DeerFlow
                            && matches!(&candidate.provider_cursor,
                        Some(ProviderResumeCursor::DeerFlow { session_id }) if session_id == native)
                    })
                })
            {
                browser.learning_recovery = None;
            }
            if browser.pending.is_some()
                || browser.connection.is_empty()
                || browser.transfer.is_some() && browser.queued_action.is_none()
                || browser.save_selecting
            {
                continue;
            }
            // A chat review must not pin the inspector's page, selection or filters.
            let reviewing = browser.show_receipts || browser.confirmation.is_some();
            if let Some(action) = browser.take_learning_recovery() {
                requests.push((*session, action));
            } else if let Some(action) = browser.queued_action.take() {
                requests.push((*session, action));
            } else if browser.panel_execution_requested
                || browser.foreground_lookup_due(selected == Some(*session), || {
                    self.state
                        .sessions
                        .iter()
                        .find(|s| s.id == *session)
                        .is_some_and(|s| !s.is_busy())
                })
            {
                browser.foreground.refresh_needed = false;
                browser.panel_execution_requested = false;
                requests.push((
                    *session,
                    Action::ExecutionGet {
                        run_id: String::new(),
                    },
                ));
            } else if browser.budget_open_requested && browser.capabilities.session_budget {
                requests.push((*session, Action::BudgetGet));
            } else if let Some(action) = browser.next.take() {
                requests.push((*session, action));
            } else if selected == Some(*session) && self.workspace_page == WorkspacePage::Chat
                && self.settings_page.is_none()
                && let Some(runtime) = self.runtimes.get(session)
                && let Some(command) = browser.begin_chat_read()
            {
                chat_requests.push((runtime.driver.clone(), command));
            } else if browser.chat_scan_due(reviewing || browser.root_filter.is_some()
                || browser.partial_view || browser.has_more && browser.nodes.len() + PAGE_SIZE as usize > MAX_NODES)
                && let Some(runtime) = self.runtimes.get(session)
            {
                chat_requests.push((runtime.driver.clone(), browser.begin_chat_scan()));
            } else if browser.has_more
                && !browser.partial_view
                && browser.root_filter.is_none()
                && browser.error.is_none()
                && !reviewing
                && browser.nodes.len() + PAGE_SIZE as usize <= MAX_NODES
                && (browser.finished_turn_at.is_some()
                    || browser.live_chat_tasks > 0
                    || !browser.attention.baseline
                    || selected == Some(*session) && !browser.show_management)
            {
                // Chat needs the session's children even with the inspector closed.
                requests.push((*session, browser.list_action(Some(browser.cursor.clone()))));
            } else if browser.refresh_needed && !reviewing {
                requests.push((*session, browser.list_action(None)));
            } else if selected == Some(*session)
                && visible
                && browser.runtime_page_action().is_some()
                && !reviewing
            {
                // Only the visible runtime overview follows historical pages
                // automatically, until the bounded cache is full.
                requests.push((*session, browser.runtime_page_action().unwrap()));
            }
        }
        for (session, action) in requests {
            self.request_deerflow_task(session, action, cx);
        }
        for (driver, command) in chat_requests {
            cx.background_executor().spawn(async move { driver.deerflow_tasks(command); }).detach();
        }
        for session in queue_drains {
            self.drain_queued_message(session, cx);
        }
    }
    fn queue_deerflow_panel_snapshot(&mut self, id: Uuid, cx: &mut Context<Self>) {
        if self.runtimes.contains_key(&id)
            && let Some(browser) = self.deerflow_tasks.get_mut(&id)
            && !browser.connection.is_empty()
        {
            browser.queue_panel_snapshot();
        } else {
            self.request_session_budget(id, cx);
        }
    }
    pub(super) fn open_deerflow_tasks(&mut self, cx: &mut Context<Self>) {
        let Some(session) = self
            .state
            .sessions
            .iter()
            .find(|s| Some(s.id) == self.state.selected_session)
            .filter(|s| s.provider == ProviderKind::DeerFlow)
        else {
            return;
        };
        let id = session.id;
        let has_cursor = session.provider_cursor.is_some();
        self.deerflow_tasks
            .entry(id)
            .or_default()
            .sync_runtime(session);
        self.deerflow_tasks.entry(id).or_default().show_receipts = false;
        self.open_right_panel_surface(RightPanelSurface::DeerFlowTasks, cx);
        self.deerflow_tasks
            .entry(id)
            .or_default()
            .budget_panel_visible = true;
        if has_cursor || self.runtimes.contains_key(&id) {
            self.queue_deerflow_panel_snapshot(id, cx);
            self.maybe_refresh_deerflow_tasks(cx);
        }
    }

    pub(super) fn open_deerflow_learning_recovery(
        &mut self,
        native_session: &str,
        run_id: Option<&str>,
        receipts: bool,
        cx: &mut Context<Self>,
    ) {
        let Some(session) = self.selected_session().filter(|session| {
            session.provider == ProviderKind::DeerFlow
                && matches!(&session.provider_cursor,
                    Some(ProviderResumeCursor::DeerFlow { session_id }) if session_id == native_session)
        }) else {
            return;
        };
        let id = session.id;
        let browser = self.deerflow_tasks.entry(id).or_default();
        if !browser.queue_learning_recovery(native_session, run_id, receipts) {
            self.show_toast(crate::i18n::label("deerflow.tasks.busy"));
            cx.notify();
            return;
        }
        let connected = !browser.connection.is_empty() && browser.session == native_session;
        self.settings_page = None;
        self.open_right_panel_surface(RightPanelSurface::DeerFlowTasks, cx);
        if connected {
            self.maybe_refresh_deerflow_tasks(cx);
        } else if !self.runtimes.contains_key(&id) {
            self.start_idle_runtime(id, cx);
        }
        cx.notify();
    }
    pub(super) fn render_deerflow_task_chip(&self, cx: &mut Context<Self>) -> Option<AnyElement> {
        let session = self
            .selected_session()
            .filter(|s| s.provider == ProviderKind::DeerFlow)?;
        let count = self
            .deerflow_tasks
            .get(&session.id)
            .map(|b| b.child_active_count)
            .unwrap_or(0);
        Some(
            div()
                .flex()
                .flex_wrap()
                .gap(px(6.0))
                .child(task_button(
                    "deerflow-task-tree-chip",
                    tr!("deerflow.tasks.chip", count = count),
                    false,
                    cx,
                    |this, _, cx| this.open_deerflow_tasks(cx),
                ))
                .into_any_element(),
        )
    }
    pub(super) fn render_deerflow_runtime(&mut self, cx: &mut Context<Self>) -> AnyElement {
        let theme = Theme::current(cx);
        let header = self
            .selected_session()
            .filter(|s| s.provider == ProviderKind::DeerFlow)
            .map(|session| {
                let id = session.id;
                let browser = self.deerflow_tasks.get(&id);
                let disconnected = browser.is_none_or(|b| b.connection.is_empty());
                let connecting = self.idle_runtime_starts.contains(&id)
                    || self.runtime_attach_pending.contains(&id);
                let has_cursor = session.provider_cursor.is_some();
                let label = if connecting {
                    crate::i18n::label("deerflow.tasks.connecting")
                } else if disconnected {
                    crate::i18n::label("deerflow.tasks.reconnect")
                } else {
                    crate::i18n::label("deerflow.settings.refresh_status")
                };
                div()
                    .flex_none()
                    .flex()
                    .items_center()
                    .justify_between()
                    .px(px(12.0))
                    .py(px(6.0))
                    .child(task_text(crate::i18n::label("deerflow.tasks.title"), theme))
                    .child(task_button("df-runtime-refresh", label, false, cx, move |this, _, cx| {
                        // Recheck on click. Background I/O must not dim the button
                        // or enqueue another snapshot for every click.
                        if this.state.selected_session != Some(id)
                            || this.idle_runtime_starts.contains(&id)
                            || this.runtime_attach_pending.contains(&id)
                            || (!has_cursor && !this.runtimes.contains_key(&id))
                            || this.deerflow_tasks.get(&id).is_some_and(|b| {
                                !b.connection.is_empty() && b.panel_snapshot_pending()
                            })
                        {
                            return;
                        }
                        this.queue_deerflow_panel_snapshot(id, cx);
                        this.maybe_refresh_deerflow_tasks(cx);
                        cx.notify();
                    }))
            });
        let subpage = self
            .state
            .selected_session
            .and_then(|session| self.deerflow_tasks.get(&session))
            .is_some_and(|browser| browser.show_management || browser.show_receipts);
        let body = if subpage {
            self.render_deerflow_runtime_body(cx)
        } else {
            self.render_deerflow_runtime_view(cx)
        };
        div()
            .flex_1()
            .min_h_0()
            .w_full()
            .flex()
            .flex_col()
            .debug_selector(|| "df-task-inspector".into())
            .children(header)
            .when(subpage, |panel| {
                panel
                    .children(self.render_conversation_capability(cx))
                    .children(self.render_session_budget(cx))
            })
            .child(div().flex_1().min_h_0().overflow_hidden().child(body))
            .into_any_element()
    }
    fn render_deerflow_runtime_body(&self, cx: &mut Context<Self>) -> AnyElement {
        if self
            .state
            .selected_session
            .and_then(|session| self.deerflow_tasks.get(&session))
            .is_some_and(|browser| browser.show_receipts)
        {
            return self.render_deerflow_receipt_history(cx);
        }
        self.render_deerflow_task_tree(cx)
    }
    fn render_deerflow_task_tree(&self, cx: &mut Context<Self>) -> AnyElement {
        let theme = Theme::current(cx);
        let Some(session) = self
            .selected_session()
            .filter(|s| s.provider == ProviderKind::DeerFlow)
            .map(|s| s.id)
        else {
            return task_text(crate::i18n::label("deerflow.tasks.select_chat"), theme).into_any_element();
        };
        let mut panel = div()
            .id("deerflow-task-tree")
            .tab_group()
            .size_full()
            .flex()
            .flex_col()
            .gap(px(8.0))
            .p(px(12.0))
            .overflow_hidden()
            .child(task_button(
                "df-runtime-back",
                crate::i18n::label("deerflow.tasks.back"),
                false,
                cx,
                move |this, _, cx| {
                    this.deerflow_tasks
                        .entry(session)
                        .or_default()
                        .show_management = false;
                    cx.notify();
                },
            ));
        let Some(browser) = self.deerflow_tasks.get(&session) else {
            return panel
                .child(task_text(
                    crate::i18n::label("deerflow.tasks.select_hint"),
                    theme,
                ))
                .into_any_element();
        };
        let busy = browser.controls_busy() || browser.transfer.is_some() || browser.save_selecting;
        let unavailable = busy || browser.connection.is_empty() || !browser.capabilities.tree;
        if !browser.capabilities.tree && !browser.connection.is_empty() {
            panel = panel.child(task_text(crate::i18n::label("deerflow.tasks.no_tree"), theme));
        }
        if let Some(error) = &browser.error {
            panel = panel.child(task_text(error.clone(), theme));
        }
        panel = panel.child(
            task_text(browser.sync_status(), theme)
                .h(px(18.0))
                .flex_none()
                .truncate(),
        );
        if browser.has_more {
            let action = browser.list_action(Some(browser.cursor.clone()));
            panel = panel
                .child(task_button(
                    "df-task-more",
                    crate::i18n::label("deerflow.tasks.more"),
                    unavailable || browser.nodes.len() + PAGE_SIZE as usize > MAX_NODES,
                    cx,
                    move |this, _, cx| this.request_deerflow_task(session, action.clone(), cx),
                ))
                .child(task_button(
                    "df-task-next-window",
                    crate::i18n::label("deerflow.tasks.next"),
                    unavailable,
                    cx,
                    move |this, _, cx| {
                        let browser = this.deerflow_tasks.get_mut(&session).unwrap();
                        let action = browser.list_action(Some(browser.cursor.clone()));
                        browser.drop_cached_nodes();
                        this.request_deerflow_task(session, action, cx);
                    },
                ))
                .child(task_text(crate::i18n::label("deerflow.tasks.incomplete"), theme));
        }
        if browser.partial_view {
            panel = panel.child(task_text(crate::i18n::label("deerflow.tasks.partial"), theme));
        }
        if browser.root_filter.is_some() {
            panel = panel.child(task_button(
                "df-task-all-roots",
                crate::i18n::label("deerflow.tasks.all_roots"),
                unavailable,
                cx,
                move |this, _, cx| {
                    let b = this.deerflow_tasks.get_mut(&session).unwrap();
                    b.root_filter = None;
                    b.drop_cached_nodes();
                    let action = b.list_action(None);
                    this.request_deerflow_task(session, action, cx);
                },
            ));
        }
        if browser.loaded && browser.nodes.is_empty() {
            panel = panel.child(task_text(crate::i18n::label("deerflow.tasks.empty"), theme));
        }
        let weak = cx.entity().downgrade();
        panel = panel.child(
            div()
                .h(px((browser.rows.len() as f32 * 64.0).clamp(64.0, 192.0)))
                .flex_none()
                .border_1()
                .border_color(theme.border)
                .rounded(px(6.0))
                .overflow_hidden()
                .child(
                    list(browser.list.clone(), move |index, _, cx| {
                        weak.update(cx, |this, cx| {
                            this.render_deerflow_task_row(session, index, cx)
                        })
                        .unwrap_or_else(|_| div().into_any_element())
                    })
                    .size_full(),
                ),
        );
        let mut detail = div()
            .id("deerflow-task-detail")
            .flex_1()
            .min_h_0()
            .overflow_y_scroll()
            .flex()
            .flex_col()
            .gap(px(8.0));
        if browser.capabilities.tool_receipts {
            detail = detail.child(task_button(
                "df-task-execution-records",
                crate::i18n::label("deerflow.tasks.receipts"),
                false,
                cx,
                |this, _, cx| this.open_deerflow_receipts(cx),
            ));
        }
        if let Some(cached) = browser.selected() {
            let node = &cached.node;
            let get = Action::Get {
                root_id: node.root_id.clone(),
                node_id: node.id.clone(),
            };
            let root = node.root_id.clone();
            if let Some(message) = browser.dispatch_message(&key(node))
                && self.selected_session().is_some_and(|s|self.bot.hidden(s)) {
                detail = detail.child(task_button("df-task-locate",tr!("bot.locate"),false,cx,
                    move |this,_,cx|this.reveal_dispatch(session,message,cx)));
            }
            detail = detail
                .child(task_text(cached.details.clone(), theme))
                .child(task_button(
                    "df-task-node-refresh",
                    crate::i18n::label("deerflow.tasks.refresh_selected"),
                    unavailable,
                    cx,
                    move |this, _, cx| this.request_deerflow_task(session, get.clone(), cx),
                ))
                .child(task_button(
                    "df-task-filter-root",
                    crate::i18n::label("deerflow.tasks.filter_tree"),
                    unavailable,
                    cx,
                    move |this, _, cx| {
                        let b = this.deerflow_tasks.get_mut(&session).unwrap();
                        b.root_filter = Some(root.clone());
                        b.drop_cached_nodes();
                        let action = b.list_action(None);
                        this.request_deerflow_task(session, action, cx);
                    },
                ));
            if approvals::needs_approval(node) && node.mode == "background" {
                detail = detail.child(self.locate_approval_button(session, &key(node), "panel", cx));
            }
            if let Some(action) = browser.stop_selected_agent(node) {
                detail = detail.child(task_button(
                    "df-task-cancel",
                    crate::i18n::label("deerflow.tasks.stop_agent"),
                    unavailable || browser.stale,
                    cx,
                    move |this, _, cx| {
                        this.deerflow_tasks.get_mut(&session).unwrap().confirmation = Some((
                            "deerflow.tasks.stop_confirm",
                            action.clone(),
                        ));
                        cx.notify();
                    },
                ));
            }
            if let Some(waiting) = &node.waiting {
                for task in waiting.task_ids.iter().take(32) {
                    let target = browser
                        .task_index
                        .get(task)
                        .and_then(|key| browser.nodes.get(key));
                    if let Some(target) = target {
                        let action = Action::Get {
                            root_id: target.node.root_id.clone(),
                            node_id: target.node.id.clone(),
                        };
                        detail = detail.child(task_button(
                            SharedString::from(format!("df-task-dependency-{task}")),
                            tr!("deerflow.tasks.waiting_role", role = target.node.role),
                            unavailable,
                            cx,
                            move |this, _, cx| {
                                this.request_deerflow_task(session, action.clone(), cx)
                            },
                        ));
                    }
                }
            }
            if let Some(report) = browser.detail.as_ref()
                .filter(|d| d.id == node.task_id)
                .and_then(|d| d.external.as_ref())
            {
                detail = detail.child(self.external_task_delivery(session, report, cx));
            }
            if let Some(pending) = browser.detail.as_ref()
                .filter(|d| d.id == node.task_id)
                .and_then(|d| d.external_pending.as_ref()) {
                let remote = pending.session_id.clone();
                detail = detail.child(task_text(tr!("deerflow.tasks.verify_remote", agent = pending.agent, chat = remote, request = pending.prompt_id), theme))
                    .child(task_button("df-copy-external-session", crate::i18n::label("deerflow.tasks.copy_remote"), false, cx,
                        move |_, _, cx| cx.write_to_clipboard(ClipboardItem::new_string(remote.clone()))));
            }
            detail = detail
                .child(task_text(crate::i18n::label("deerflow.tasks.result"), theme))
                .child(task_text(cached.result.clone(), theme));
            if let Some(result) = &node.result {
                let text = result.text.clone();
                detail = detail.child(task_button(
                    "df-task-copy-result",
                    crate::i18n::label("deerflow.tasks.copy_result"),
                    false,
                    cx,
                    move |_, _, cx| cx.write_to_clipboard(ClipboardItem::new_string(text.clone())),
                ));
            }
            if browser.capabilities.artifact_list {
                let first = Action::ArtifactList {
                    root_id: node.root_id.clone(),
                    node_id: node.id.clone(),
                    cursor: None,
                    limit: ARTIFACT_PAGE_SIZE,
                };
                detail = detail
                    .child(task_text(
                        crate::i18n::label("deerflow.tasks.artifacts_hint"),
                        theme,
                    ))
                    .child(task_button(
                        "df-task-artifact-first",
                        crate::i18n::label("deerflow.tasks.all_artifacts"),
                        unavailable || browser.stale,
                        cx,
                        move |this, _, cx| this.request_deerflow_task(session, first.clone(), cx),
                    ));
                if let Some(page) = browser
                    .artifact_page
                    .as_ref()
                    .filter(|page| page.root_id == node.root_id && page.node_id == node.id)
                {
                    detail = detail.child(task_text(
                        tr!(
                                "deerflow.tasks.page_total",
                                count = page.artifacts.len(),
                                suffix = if page.has_more {
                                crate::i18n::label("deerflow.tasks.more_suffix")
                            } else {
                                crate::i18n::label("deerflow.tasks.last_suffix")
                            }
                            ),
                        theme,
                    ));
                    let next = Action::ArtifactList {
                        root_id: node.root_id.clone(),
                        node_id: node.id.clone(),
                        cursor: Some(page.next_cursor.clone()),
                        limit: ARTIFACT_PAGE_SIZE,
                    };
                    detail = detail.child(task_button(
                        "df-task-artifact-next",
                        crate::i18n::label("deerflow.tasks.next_artifacts"),
                        unavailable || browser.stale || !page.has_more,
                        cx,
                        move |this, _, cx| this.request_deerflow_task(session, next.clone(), cx),
                    ));
                }
            }
            for artifact in browser.artifacts_for(node) {
                let root = node.root_id.clone();
                let node_id = node.id.clone();
                let artifact = artifact.clone();
                detail = detail.child(task_button(
                    SharedString::from(format!("df-task-save-artifact-{}", artifact.id)),
                    tr!("deerflow.tasks.save_as", name = artifact.name, bytes = artifact.size),
                    unavailable || browser.stale || !browser.capabilities.artifact_read,
                    cx,
                    move |this, _, cx| {
                        this.save_deerflow_task_artifact(
                            session,
                            root.clone(),
                            node_id.clone(),
                            artifact.clone(),
                            cx,
                        )
                    },
                ));
            }
        } else {
            detail = detail.child(task_text(
                crate::i18n::label("deerflow.tasks.select_node"),
                theme,
            ));
        }
        detail = detail.child(self.render_deerflow_task_controls(
            session,
            browser,
            unavailable,
            theme,
            cx,
        ));
        panel.child(detail).into_any_element()
    }
    fn render_deerflow_task_row(
        &self,
        session: Uuid,
        index: usize,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let theme = Theme::current(cx);
        let Some(browser) = self.deerflow_tasks.get(&session) else {
            return div().into_any_element();
        };
        let Some(key) = browser.rows.get(index) else {
            return div().into_any_element();
        };
        let cached = &browser.nodes[key];
        let action = Action::Get {
            root_id: cached.node.root_id.clone(),
            node_id: cached.node.id.clone(),
        };
        let collapse_key = key.clone();
        let detail_key = key.clone();
        let selected = browser.selected.as_ref() == Some(key);
        let id = SharedString::from(format!("df-tree-row-{}-{}", key.0, key.1));
        div()
            .h(px(62.0))
            .w_full()
            .flex()
            .items_center()
            .gap(px(5.0))
            .pl(px(6.0 + cached.node.depth as f32 * 13.0))
            .pr(px(6.0))
            .bg(if selected {
                theme.overlay
            } else {
                theme.surface
            })
            .child(task_button(
                SharedString::from(format!("df-tree-expand-{}-{}", key.0, key.1)),
                if browser.collapsed.contains(key) {
                    "+"
                } else {
                    "−"
                },
                false,
                cx,
                move |this, _, cx| {
                    let b = this.deerflow_tasks.get_mut(&session).unwrap();
                    if !b.collapsed.remove(&collapse_key) {
                        b.collapsed.insert(collapse_key.clone());
                    }
                    b.rebuild();
                    cx.notify();
                },
            ))
            .child(
                div()
                    .min_w_0()
                    .flex_1()
                    .child(task_button(
                        id,
                        cached.title.clone(),
                        browser.controls_busy(),
                        cx,
                        move |this, _, cx| {
                            if let Some(b)=this.deerflow_tasks.get_mut(&session) {
                                b.attention.opening=Some(detail_key.clone());
                            }
                            this.request_deerflow_task(session, action.clone(), cx);
                        },
                    ))
                    .child(
                        div()
                            .text_size(sp(11.0))
                            .text_color(theme.text_secondary)
                            .truncate()
                            .child(cached.subtitle.clone()),
                    ),
            )
            .into_any_element()
    }
    fn render_deerflow_task_controls(
        &self,
        session: Uuid,
        browser: &TaskBrowser,
        unavailable: bool,
        theme: Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let mut group = div().flex().flex_col().gap(px(6.0));
        if let Some(notice) = &browser.artifact_notice {
            group = group.child(task_text(notice.clone(), theme));
        }
        if browser.transfer.is_some() {
            group = group.child(task_button(
                "df-task-save-cancel",
                crate::i18n::label("deerflow.tasks.cancel_save"),
                false,
                cx,
                move |this, _, cx| {
                    let browser = this.deerflow_tasks.get_mut(&session).unwrap();
                    if let Some(transfer) = &browser.transfer {
                        transfer.cancel();
                    }
                    browser.artifact_notice = Some(crate::i18n::label("deerflow.tasks.cancelling_save").into());
                    cx.notify();
                },
            ));
        }
        if let Some(path) = &browser.saved_artifact {
            let extension = path
                .extension()
                .and_then(|s| s.to_str())
                .unwrap_or("")
                .to_ascii_lowercase();
            if matches!(
                extension.as_str(),
                "txt"
                    | "md"
                    | "markdown"
                    | "csv"
                    | "tsv"
                    | "json"
                    | "yaml"
                    | "yml"
                    | "log"
                    | "pdf"
                    | "docx"
                    | "xlsx"
            ) {
                let preview = path.to_string_lossy().into_owned();
                group = group.child(task_button(
                    "df-task-save-preview",
                    crate::i18n::label("deerflow.tasks.preview_saved"),
                    false,
                    cx,
                    move |this, _, cx| {
                        this.preview_saved_deerflow_artifact(session, PathBuf::from(&preview), cx);
                    },
                ));
            }
            let path = path.clone();
            group = group.child(task_button(
                "df-task-save-reveal",
                crate::i18n::label("deerflow.tasks.reveal_saved"),
                false,
                cx,
                move |_, _, cx| crate::platform::reveal_in_file_manager(&path, cx),
            ));
        }
        if let Some(preview) = &browser.artifact_preview {
            group = group.child(task_text(preview.clone(), theme));
            group = group.child(task_button(
                "df-task-preview-close",
                crate::i18n::label("deerflow.tasks.close_preview"),
                false,
                cx,
                move |this, _, cx| {
                    if let Some(browser) = this.deerflow_tasks.get_mut(&session) {
                        browser.artifact_preview_generation += 1;
                        browser.artifact_preview = None;
                    }
                    cx.notify();
                },
            ));
        }
        if let Some(detail) = &browser.detail {
            if let Some(summary) = &browser.resource_summary {
                group = group.child(task_text(summary.clone(), theme));
            }
            if let Some(resources) = &detail.resources {
                if resources.can_authorize && browser.capabilities.resource_authorize {
                    let action = Action::AuthorizeResources {
                        task_id: detail.id.clone(),
                        task_version: detail.version,
                        resource_version: resources.version,
                    };
                    group=group.child(task_button("df-task-authorize-resources",crate::i18n::label("deerflow.tasks.reauthorize"),unavailable||browser.stale,cx,move|this,_,cx|{this.deerflow_tasks.get_mut(&session).unwrap().confirmation=Some(("deerflow.tasks.reauthorize_hint",action.clone()));cx.notify();}));
                }
            }
            if let Some(action) = browser.resume_action() {
                group = group.child(task_button(
                    "df-task-resume",
                    crate::i18n::label("deerflow.tasks.resume_task"),
                    unavailable || browser.stale,
                    cx,
                    move |this, _, cx| {
                        this.deerflow_tasks.get_mut(&session).unwrap().confirmation =
                            Some(("deerflow.tasks.resume_hint", action.clone()));
                        cx.notify();
                    },
                ));
            }
        }
        if let Some(detail) = &browser.detail
            && detail
                .interaction
                .as_ref()
                .is_some_and(|interaction| !interaction.inputs().is_empty())
            && !browser.selected_allows("approve")
        {
            group = group.child(task_text(
                crate::i18n::label("deerflow.tasks.other_roles"),
                theme,
            ));
            if let Some(target) = browser
                .task_index
                .get(&detail.id)
                .and_then(|key| browser.nodes.get(key))
            {
                group = group.child(self.locate_approval_button(session, &key(&target.node), "role", cx));
            }
        }
        if let Some(execution) = &browser.execution {
            group = group.child(task_text(
                tr!(
                        "deerflow.tasks.foreground_status",
                        state = status_label(&execution.status),
                        version = execution.version,
                        detail = execution.blocked_reason
                    ),
                theme,
            ));
            if let Some(action) = browser.execution_resume_action() {
                group = group.child(task_button("df-task-execution-resume", crate::i18n::label("deerflow.tasks.resume_review"), unavailable, cx, move |this, _, cx| {
                    this.deerflow_tasks.get_mut(&session).unwrap().confirmation = Some(("deerflow.tasks.resume_review_hint", action.clone()));
                    cx.notify();
                }));
            }
        }
        group.into_any_element()
    }
}

fn task_text(text: impl Into<SharedString>, theme: Theme) -> Div {
    div()
        .text_size(sp(12.5))
        .line_height(sp(18.0))
        .text_color(theme.text_secondary)
        .child(text.into())
}
pub(super) fn task_button(
    id: impl Into<gpui::ElementId>,
    label: impl Into<SharedString>,
    disabled: bool,
    cx: &mut Context<Waku>,
    action: impl Fn(&mut Waku, &mut Window, &mut Context<Waku>) + 'static,
) -> Stateful<Div> {
    let theme = Theme::current(cx);
    let button = div()
        .id(id)
        .tab_index(0)
        .flex_none()
        .min_h(px(29.0))
        .px(px(8.0))
        .py(px(4.0))
        .rounded(px(6.0))
        .border_1()
        .border_color(theme.border)
        .bg(theme.raised)
        .text_size(sp(12.0))
        .text_color(theme.text)
        .focus_visible(|s| s.border_color(theme.accent))
        .when(disabled, |s| s.opacity(0.5))
        .child(label.into());
    if disabled {
        button
    } else {
        button.on_activation(cx, action)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::{Value, json};
    use waku_protocol::deerflow_tasks::Page;

    #[test]
    fn legacy_server_reads_only_on_invalidation_even_with_live_tasks() {
        let mut b = browser();
        b.live_chat_tasks = 1;
        b.finished_turn_at = Some(Instant::now() - Duration::from_secs(60));
        assert!(!b.chat_scan_due(true));
        b.invalidate_status(true, false, false);
        assert!(b.chat_scan_due(true));
        b.begin_chat_scan();
        assert!(!b.chat_scan_due(true));
    }

    #[test]
    fn overview_ignores_usage_stale_and_duplicate_events_but_recovers_gaps() {
        let mut b = browser();
        b.capabilities.status_updates = true;
        let mut event = StatusChange {
            revision: 1, tree: true, execution: false, budget: true, overview: Some(false),
        };
        assert!(!b.apply_notification("connection", "session", &event));
        assert!(b.refresh_needed);
        event.overview = Some(true);
        assert!(!b.apply_notification("connection", "session", &event));
        event.revision = 2;
        assert!(!b.apply_notification("old", "session", &event));
        assert!(!b.apply_notification("connection", "foreign", &event));
        assert!(b.apply_notification("connection", "session", &event));
        event.revision = 3;
        event.overview = None;
        assert!(b.apply_notification("connection", "session", &event));
        event.revision = 5;
        event.overview = Some(false);
        assert!(b.apply_notification("connection", "session", &event));
    }

    #[test]
    fn status_push_reconciles_gaps() {
        let mut b = browser();
        b.capabilities.status_updates = true;
        b.capabilities.session_budget = true;
        b.budget_panel_visible = true;
        assert!(b.apply_status_change("connection", "session", 1, false, false, true));
        assert!(b.budget_open_requested && !b.refresh_needed && !b.foreground.refresh_needed);
        b.budget_open_requested = false;
        assert!(!b.apply_status_change("old", "session", 2, true, true, true));
        assert!(!b.apply_status_change("connection", "other", 2, true, true, true));
        assert!(!b.apply_status_change("connection", "session", 1, true, true, true));
        assert!(b.apply_status_change("connection", "session", 3, false, false, false));
        assert!(b.refresh_needed && b.foreground.refresh_needed && b.budget_open_requested);
        assert!(b.chat_scan_due(true));
        b.begin_chat_scan();
        assert!(!b.chat_scan_due(true));
    }

    #[test]
    fn manual_snapshot_and_changes_during_a_tree_read_use_the_serial_queue() {
        let mut b = browser();
        b.capabilities.status_updates = true;
        b.capabilities.session_budget = true;
        b.budget_panel_visible = true;
        assert!(!b.panel_snapshot_pending());
        b.queue_panel_snapshot();
        assert!(b.panel_snapshot_pending());
        assert!(b.panel_execution_requested && b.budget_open_requested && b.refresh_needed);
        let command = b.begin(b.list_action(None)).unwrap();
        assert!(!b.refresh_needed);
        assert!(b.apply_status_change("connection", "session", 1, true, false, false));
        b.accept(
            &command,
            Response::Page(Page {
                session_id: "session".into(),
                nodes: vec![],
                next_cursor: String::new(),
                has_more: false,
                consistency: "live_keyset".into(),
            }),
        )
        .unwrap();
        assert!(b.refresh_needed && b.chat_scan.dirty);
        b.panel_execution_requested = false;
        b.ready("connection".into(), "session".into(), b.capabilities.clone());
        assert!(b.refresh_needed && b.foreground.refresh_needed && b.budget_open_requested);
        assert!(b.panel_execution_requested);
    }

    pub(super) fn node(id: &str, parent: &str, mode: &str, depth: u32) -> Node {
        serde_json::from_value(json!({"id":id,"rootId":"run","rootSessionId":"session","parentId":parent,
            "invocationId":if mode=="root"{""}else{id},"taskId":if mode=="background"{"task"}else{""},"role":if mode=="root"{"lead"}else{"researcher"},"mode":mode,"depth":depth,
            "status":"running","version":4,"attempt":1,"allowedActions":["cancel_subtree"]})).unwrap()
    }
    pub(super) fn browser() -> TaskBrowser {
        TaskBrowser {
            connection: "connection".into(),
            session: "session".into(),
            capabilities: Capabilities {
                tree: true,
                cancel: true,
                permission: true,
                resume: true,
                resource_authorize: true,
                executions: true,
                artifact_read: true,
                ..Default::default()
            },
            ..Default::default()
        }
    }
    #[test]
    fn deerflow_live_language_switch_preserves_task_identity_and_navigation() {
        if !crate::app::tests::locale_test_child() {
            return;
        }
        use crate::i18n::{AppLanguage, set_language};
        let mut b = browser();
        let mut child = node("worker", "root/run", "foreground", 1);
        child.description = "用户输入 / user content".into();
        let key = key(&child);
        load(&mut b, vec![node("root/run", "", "root", 0), child]);
        b.selected = Some(key.clone());
        let rows = b.rows.clone();
        b.error = Some(tr!("deerflow.tasks.failure_with_code", message = waku_client::Diagnostic::Timeout.localized(), code = "timeout"));
        for (language, status, title) in [
            (AppLanguage::SimplifiedChinese, "执行中", "工具与权限"),
            (AppLanguage::English, "Running", "Tools and permissions"),
            (AppLanguage::SimplifiedChinese, "执行中", "工具与权限"),
        ] {
            set_language(language);
            b.refresh_localized_text();
            let timeout = "任务操作等待超时，实际结果尚未确认。请刷新状态后再操作。";
            let translated = crate::app::streaming::compact_driver_error(timeout);
            assert_eq!(translated.starts_with("The task request timed out"), language == AppLanguage::English);
            assert_eq!(b.error.as_ref().unwrap(), &tr!("deerflow.tasks.failure_with_code", message = translated, code = "timeout"));
            let raw = format!("provider: {timeout}");
            assert_eq!(crate::app::streaming::compact_driver_error(&raw), raw);
            let current = b.selected().unwrap();
            assert_eq!(current.node.id, "worker");
            assert_eq!(current.node.description, "用户输入 / user content");
            assert!(current.details.contains(status), "{}", current.details);
            assert_eq!(b.rows, rows);
            assert_eq!(crate::i18n::label("settings.deerflow_tools"), title);
            for (page, label, _) in crate::app::settings::visible_settings_pages("") {
                assert!(crate::app::settings::visible_settings_pages(&label.to_lowercase())
                    .any(|(found, _, _)| found == page), "{label}");
            }
        }
    }

    #[test]
    fn stop_targets_only_the_current_child_and_version() {
        let mut b = browser();
        let root = node("root/run", "", "root", 0);
        let child = node("worker", "root/run", "background", 1);
        let sibling = node("peer", "root/run", "background", 1);
        for n in [&root, &child, &sibling] {
            b.insert(n.clone()).unwrap();
        }
        b.selected = Some((root.root_id.clone(), root.id.clone()));
        assert!(b.stop_selected_agent(&root).is_none());
        b.selected = Some((child.root_id.clone(), child.id.clone()));
        assert!(b.stop_selected_agent(&sibling).is_none());
        let action = b.stop_selected_agent(&child).unwrap();
        assert!(matches!(&action, Action::Cancel { scope: CancelScope::Subtree, node_id, .. } if node_id == "worker"));
        b.selected = Some((sibling.root_id.clone(), sibling.id.clone()));
        assert!(b.begin(action.clone()).is_none());
        b.selected = Some((child.root_id.clone(), child.id.clone()));
        let mut updated = child.clone();
        updated.version += 1;
        b.insert(updated).unwrap();
        assert!(b.begin(action).is_none());
    }
    #[test]
    fn receipt_history_queries_do_not_schedule_execution_or_resume() {
        use waku_protocol::deerflow_tasks::ReceiptPage;
        let mut b = browser();
        b.capabilities.tool_receipts = true;
        let command = b.begin(receipts::list_action(None, false)).unwrap();
        b.accept(
            &command,
            Response::Receipts(ReceiptPage {
                receipts: vec![],
                next_cursor: String::new(),
                has_more: false,
                consistency: "live_keyset".into(),
            }),
        )
        .unwrap();
        assert!(b.next.is_none());
        let command = b.begin(receipts::list_action(None, true)).unwrap();
        b.accept(
            &command,
            Response::Receipts(ReceiptPage {
                receipts: vec![],
                next_cursor: String::new(),
                has_more: false,
                consistency: "live_keyset".into(),
            }),
        )
        .unwrap();
        assert!(
            b.next.is_none(),
            "reading receipts must not resume or replay anything"
        );
    }
    #[test]
    fn uncertain_receipt_history_does_not_open_or_gate_the_conversation() {
        use waku_protocol::deerflow_tasks::ReceiptPage;
        let mut b = browser();
        let other = browser();
        b.capabilities.tool_receipts = true;
        assert!(!b.show_receipts);
        let command = b.begin(receipts::list_action(None, true)).unwrap();
        let receipt = serde_json::from_value(json!({
            "sessionId": "session", "runId": "run", "toolCallId": "call",
            "toolName": "delete_path", "argumentsDigest": "a".repeat(64),
            "argumentsSummary": "{path:string}", "configVersion": 1,
            "state": "uncertain", "version": 3
        }))
        .unwrap();
        b.accept(
            &command,
            Response::Receipts(ReceiptPage {
                receipts: vec![receipt],
                next_cursor: String::new(),
                has_more: false,
                consistency: "live_keyset".into(),
            }),
        )
        .unwrap();
        assert!(
            !b.show_receipts,
            "reading uncertain evidence must not navigate away from chat"
        );
        assert!(
            b.next.is_none(),
            "history inspection must not schedule recovery work"
        );
        assert!(
            b.pending.is_none(),
            "a receipt query must not leave a control pending"
        );
        assert!(!b.controls_busy());
        assert!(!other.show_receipts);
        b.disconnect();
        assert!(!b.show_receipts);
    }
    fn page(nodes: Vec<Node>, cursor: &str) -> Response {
        Response::Page(Page {
            session_id: "session".into(),
            nodes,
            next_cursor: cursor.into(),
            has_more: !cursor.is_empty(),
            consistency: "live_keyset".into(),
        })
    }
    pub(super) fn load(browser: &mut TaskBrowser, nodes: Vec<Node>) {
        let command = browser.begin(browser.list_action(None)).unwrap();
        browser.accept(&command, page(nodes, "")).unwrap();
    }
    #[test]
    fn deerflow_tree_refreshes_selected_external_detail_on_completion() {
        let mut b = browser();
        let mut child = node("worker", "root/run", "background", 1);
        let report = serde_json::from_value(json!({"agent":"agy","workspace":"/repo"})).unwrap();
        child.external = Some(report);
        load(&mut b, vec![child.clone()]);
        b.selected = Some(key(&child));
        let mut detail = background();
        detail.status = "running".into();
        detail.external = child.external.clone();
        b.detail = Some(detail);
        load(&mut b, vec![child.clone()]);
        assert!(b.detail.is_some() && b.next.is_none());

        child.status = "completed".into();
        child.version += 1;
        child.external.as_mut().unwrap().finished = true;
        load(&mut b, vec![child]);
        assert!(b.detail.is_none());
        assert_eq!(b.next, Some(Action::BackgroundGet { task_id: "task".into() }));
    }
    #[test]
    fn learning_recovery_waits_for_list_then_pins_historical_root_through_updates() {
        let mut b = browser();
        b.root_filter = Some("run".into());
        let current = node("root/run", "", "root", 0);
        load(&mut b, vec![current.clone()]);
        let poll = b.begin(b.list_action(None)).unwrap();
        assert!(b.queue_learning_recovery("session", Some("older"), false));
        assert!(b.take_learning_recovery().is_none());
        assert_eq!(b.root_filter.as_deref(), Some("run"));
        assert!(b.accepts(&poll));
        b.accept(&poll, page(vec![current], "")).unwrap();

        let first = b.take_learning_recovery().unwrap();
        assert_eq!(
            first,
            Action::List {
                root_id: Some("older".into()),
                cursor: None,
                limit: PAGE_SIZE,
                order: None,
            }
        );
        assert_eq!(b.root_filter.as_deref(), Some("older"));
        assert!(!b.loaded);
        assert!(!b.has_more);
        assert!(b.cursor.is_empty());
        let mut old = node("root/older", "", "root", 0);
        old.root_id = "older".into();
        let command = b.begin(first).unwrap();
        b.accept(&command, page(vec![old.clone()], "")).unwrap();
        assert!(b.loaded);
        let get = b.next.take().unwrap();
        assert_eq!(
            get,
            Action::Get {
                root_id: "older".into(),
                node_id: "root/older".into()
            }
        );
        let command = b.begin(get).unwrap();
        b.accept(&command, Response::Node(old.clone())).unwrap();
        for _ in 0..2 {
            let command = b.begin(b.list_action(None)).unwrap();
            assert!(
                matches!(&command.action, Action::List { root_id: Some(root), .. } if root == "older")
            );
            b.accept(&command, page(vec![old.clone()], "")).unwrap();
            assert_eq!(b.selected, Some(key(&old)));
            assert!(b.loaded && !b.stale);
        }
    }

    #[test]
    fn learning_recovery_survives_initial_load_and_matching_ready_only() {
        let mut b = browser();
        let initial = b.begin(b.list_action(None)).unwrap();
        assert!(b.queue_learning_recovery("session", Some("run"), false));
        assert!(b.take_learning_recovery().is_none());
        b.accept(&initial, page(vec![], "")).unwrap();
        assert!(b.take_learning_recovery().is_some());

        let mut b = TaskBrowser::default();
        assert!(b.queue_learning_recovery("session", Some("run"), false));
        assert!(b.take_learning_recovery().is_none());
        b.ready("connected".into(), "session".into(), browser().capabilities);
        assert!(b.learning_recovery.is_some());
        assert!(
            matches!(b.take_learning_recovery(), Some(Action::List { root_id: Some(root), .. }) if root == "run")
        );
        assert!(matches!(b.next, Some(Action::Get { .. })));

        let mut b = TaskBrowser::default();
        assert!(b.queue_learning_recovery("session", Some("run"), false));
        b.ready(
            "connected".into(),
            "other-session".into(),
            browser().capabilities,
        );
        assert!(b.learning_recovery.is_none());
        assert!(b.take_learning_recovery().is_none());
        assert!(b.root_filter.is_none());
        assert!(matches!(b.next, Some(Action::List { root_id: None, .. })));
    }

    #[test]
    fn learning_recovery_cannot_replace_pending_or_queued_mutations() {
        let mut b = browser();
        load(&mut b, vec![node("root/run", "", "root", 0)]);
        let mutation = Action::ExecutionResume {
            run_id: "run".into(),
            expected_version: 4,
        };
        let command = b.begin(mutation.clone()).unwrap();
        assert!(!b.queue_learning_recovery("session", Some("older"), false));
        assert!(b.accepts(&command));
        assert!(b.learning_recovery.is_none());
        b.pending = None;
        let poll = b.begin(b.list_action(None)).unwrap();
        assert!(b.begin(mutation.clone()).is_none());
        assert!(!b.queue_learning_recovery("session", Some("older"), false));
        assert_eq!(b.queued_action.as_ref(), Some(&mutation));
        assert!(b.accepts(&poll));
        assert!(b.root_filter.is_none());
    }

    #[test]
    fn learning_recovery_receipt_navigation_is_read_only_and_keeps_tree_filter() {
        let mut b = browser();
        b.capabilities.tool_receipts = true;
        b.root_filter = Some("run".into());
        load(&mut b, vec![node("root/run", "", "root", 0)]);
        let poll = b.begin(b.list_action(None)).unwrap();
        assert!(b.queue_learning_recovery("session", Some("older"), true));
        assert!(b.take_learning_recovery().is_none());
        b.accept(&poll, page(vec![node("root/run", "", "root", 0)], ""))
            .unwrap();
        assert_eq!(
            b.take_learning_recovery(),
            Some(receipts::list_action(None, true))
        );
        assert!(b.show_management && b.show_receipts);
        assert_eq!(b.root_filter.as_deref(), Some("run"));
        assert!(b.next.is_none());
        assert!(b.pending.is_none());
    }
    pub(super) fn background() -> BackgroundDetail {
        serde_json::from_value(json!({"id":"task","sessionId":"session","rootSessionId":"session","childSessionId":"child","status":"waiting_input","version":4,
        "interaction":{"id":"batch","taskVersion":4,"kind":"permission","resumable":false,"waitingInputs":[{"id":"intent","kind":"tool_permission","version":1,"toolCallId":"call","toolName":"write_file","argumentsDigest":"a".repeat(64),"argumentsSummary":"path/content","configVersion":2}]}})).unwrap()
    }
    pub(super) fn waiting_node(id: &str, task: &str) -> Node {
        let mut child = node(id, "root/run", "background", 1);
        child.task_id = task.into();
        child.status = "waiting_input".into();
        child.waiting = Some(serde_json::from_value(json!({"kind":"permission","intentCount":1,"resumable":false})).unwrap());
        child.allowed_actions.push("approve".into());
        child
    }
    pub(super) fn approval_browser() -> TaskBrowser {
        let mut b = browser();
        load(&mut b, vec![node("root/run", "", "root", 0), waiting_node("worker","task")]);
        let command = b.begin_chat_read().unwrap();
        b.accept(&command, Response::Background(background())).unwrap();
        b.selected = Some(("run".into(), "worker".into()));
        b
    }

    #[test]
    fn refresh_keeps_visible_rows_selection_and_scroll_position() {
        let mut b = browser();
        let nodes = vec![
            node("root/run", "", "root", 0),
            node("worker-a", "root/run", "foreground", 1),
            node("worker-b", "root/run", "foreground", 1),
        ];
        load(&mut b, nodes.clone());
        b.selected = Some(key(&nodes[2]));
        b.list.scroll_to(gpui::ListOffset {
            item_ix: 2,
            offset_in_item: px(11.0),
        });
        let rows = b.rows.clone();
        for _ in 0..3 {
            let command = b.begin(b.list_action(None)).unwrap();
            assert!(b.refreshing());
            assert!(!b.stale);
            assert!(!b.controls_busy());
            assert_eq!(b.rows, rows);
            assert_eq!(b.list.logical_scroll_top().item_ix, 2);
            b.accept(&command, page(nodes.clone(), "")).unwrap();
            assert!(!b.refreshing());
            assert_eq!(b.list.logical_scroll_top().item_ix, 2);
            assert_eq!(b.list.logical_scroll_top().offset_in_item, px(11.0));
            assert_eq!(b.selected, Some(key(&nodes[2])));
        }
        let mut changed = nodes;
        changed[2].status = "completed".into();
        changed[2].version += 1;
        load(&mut b, changed);
        assert_eq!(b.list.logical_scroll_top().item_ix, 2);
        assert_eq!(b.list.logical_scroll_top().offset_in_item, px(11.0));
        assert_eq!(b.selected().unwrap().node.status, "completed");
    }

    #[test]
    fn refresh_queues_an_explicit_action_without_overlapping_driver_requests() {
        let mut b = browser();
        let root = node("root/run", "", "root", 0);
        load(&mut b, vec![root.clone()]);
        let poll = b.begin(b.list_action(None)).unwrap();
        let action = Action::Get {
            root_id: "run".into(),
            node_id: "root/run".into(),
        };
        assert!(b.begin(action.clone()).is_none());
        assert_eq!(b.queued_action.as_ref(), Some(&action));
        assert!(b.controls_busy());
        assert!(b.accepts(&poll));
        assert!(
            b.begin(Action::Get {
                root_id: "run".into(),
                node_id: "different".into()
            })
            .is_none()
        );
        assert_eq!(b.queued_action.as_ref(), Some(&action));
        b.accept(&poll, page(vec![root.clone()], "")).unwrap();
        let action = b.queued_action.take().unwrap();
        let command = b.begin(action).unwrap();
        assert!(b.accept(&poll, page(vec![], "")).is_err());
        assert!(b.begin(b.list_action(None)).is_none());
        b.accept(&command, Response::Node(root)).unwrap();
        assert_eq!(b.nodes.len(), 1);
        assert_eq!(b.selected.as_ref().unwrap().1, "root/run");
    }

    #[test]
    fn initial_load_and_reconnection_still_block_controls_until_fresh_data() {
        let mut b = browser();
        let initial = b.begin(b.list_action(None)).unwrap();
        assert!(!b.refreshing());
        assert!(b.controls_busy());
        assert!(b.stale);
        let root = node("root/run", "", "root", 0);
        b.accept(&initial, page(vec![root.clone()], "")).unwrap();
        b.begin(b.list_action(None)).unwrap();
        b.begin(Action::Get {
            root_id: "run".into(),
            node_id: "root/run".into(),
        });
        assert!(b.queued_action.is_some());
        b.disconnect();
        assert!(b.queued_action.is_none());
        b.connection = "new-connection".into();
        let reconnect = b.begin(b.list_action(None)).unwrap();
        assert!(!b.refreshing());
        assert!(b.controls_busy());
        assert!(b.stale);
        b.accept(&reconnect, page(vec![root], "")).unwrap();
        assert!(!b.stale);
        assert!(!b.controls_busy());
        b.drop_cached_nodes();
        assert_eq!(b.list.item_count(), 0);
        assert!(b.stale);
    }

    #[test]
    fn keyed_rows_preserve_the_visible_task_when_inserted_removed_or_reordered() {
        let row = |id: &str| ("run".to_owned(), id.to_owned());
        let mut rows = vec![row("a"), row("b"), row("c")];
        let list = ListState::new(rows.len(), ListAlignment::Top, px(100.0));
        list.scroll_to(gpui::ListOffset {
            item_ix: 1,
            offset_in_item: px(9.0),
        });
        sync_task_rows(
            &list,
            &mut rows,
            vec![row("new"), row("a"), row("b"), row("c")],
        );
        assert_eq!(list.logical_scroll_top().item_ix, 2);
        assert_eq!(list.logical_scroll_top().offset_in_item, px(9.0));
        sync_task_rows(&list, &mut rows, vec![row("b"), row("c"), row("a")]);
        assert_eq!(list.logical_scroll_top().item_ix, 0);
        assert_eq!(list.logical_scroll_top().offset_in_item, px(9.0));
        sync_task_rows(&list, &mut rows, vec![row("c"), row("a")]);
        assert_eq!(list.logical_scroll_top().item_ix, 0);
        assert_eq!(list.logical_scroll_top().offset_in_item, px(0.0));
        sync_task_rows(&list, &mut rows, vec![]);
        assert_eq!(list.item_count(), 0);
    }

    #[test]
    fn deerflow_tree_keeps_mixed_parentage_and_collapses_descendants_without_losing_records() {
        let mut b = browser();
        load(
            &mut b,
            vec![
                node("background", "foreground", "background", 2),
                node("foreground", "root/run", "foreground", 1),
                node("root/run", "", "root", 0),
            ],
        );
        assert_eq!(
            b.rows.iter().map(|(_, id)| id.as_str()).collect::<Vec<_>>(),
            ["root/run", "foreground", "background"]
        );
        b.collapsed.insert(("run".into(), "foreground".into()));
        b.rebuild();
        assert_eq!(b.rows.len(), 2);
        assert_eq!(b.nodes.len(), 3);
        assert!(b.has_live_detached());
        Rc::get_mut(b.nodes
            .get_mut(&("run".into(), "root/run".into()))
            .unwrap()).unwrap().node
            .status = "completed".into();
        assert!(b.has_live_detached());
        b.disconnect();
        assert!(b.has_live_detached());
        assert!(b.stale);
        assert!(b.pending.is_none());
    }
    #[test]
    fn runtime_overview_follows_pages_while_management_and_failed_pages_stay_manual() {
        let mut b = browser();
        let command = b.begin(b.list_action(None)).unwrap();
        b.accept(
            &command,
            page(vec![node("root/run", "", "root", 0)], "next"),
        )
        .unwrap();
        assert!(
            matches!(b.runtime_page_action(), Some(Action::List { cursor: Some(cursor), .. }) if cursor == "next")
        );
        b.show_management = true;
        assert!(b.runtime_page_action().is_none());
        b.show_management = false;
        b.error = Some("cache limit".into());
        assert!(b.runtime_page_action().is_none());
        b.error = None;
        b.root_filter = Some("run".into());
        assert!(b.runtime_page_action().is_none());
    }
    #[test]
    fn deerflow_tree_live_keyset_pages_preserve_unseen_nodes_until_traversal_finishes() {
        let mut b = browser();
        load(
            &mut b,
            vec![
                node("root/run", "", "root", 0),
                node("older", "root/run", "foreground", 1),
            ],
        );
        let command = b.begin(b.list_action(None)).unwrap();
        b.accept(
            &command,
            page(vec![node("root/run", "", "root", 0)], "cursor-next"),
        )
        .unwrap();
        assert_eq!(b.nodes.len(), 2);
        assert!(b.has_more);
        let wrong = b.begin(b.list_action(Some("unknown".into()))).unwrap();
        assert!(b.accept(&wrong, page(vec![], "")).is_err());
        b.pending = None;
        let command = b.begin(b.list_action(Some("cursor-next".into()))).unwrap();
        b.accept(
            &command,
            page(vec![node("new", "root/run", "foreground", 1)], ""),
        )
        .unwrap();
        assert_eq!(b.nodes.len(), 2);
        assert!(!b.nodes.contains_key(&("run".into(), "older".into())));
    }
    #[test]
    fn deerflow_tree_rejects_foreign_and_late_responses_and_preserves_newer_attempts() {
        let mut b = browser();
        let command = b.begin(b.list_action(None)).unwrap();
        b.disconnect();
        assert!(!b.accepts(&command));
        assert!(b.accept(&command, page(vec![], "")).is_err());
        let mut b = browser();
        let mut foreign = node("root/run", "", "root", 0);
        foreign.root_session_id = "other".into();
        let command = b.begin(b.list_action(None)).unwrap();
        assert!(b.accept(&command, page(vec![foreign], "")).is_err());
        assert!(b.nodes.is_empty());
        b.pending = None;
        load(
            &mut b,
            vec![
                node("root/run", "", "root", 0),
                node("worker", "root/run", "background", 1),
            ],
        );
        let mut stale = node("worker", "root/run", "background", 1);
        stale.version = 2;
        b.insert(stale.clone()).unwrap();
        assert_eq!(b.nodes[&key(&stale)].node.version, 4);
        stale.task_id = "continuation".into();
        stale.continuation_of = "task".into();
        b.insert(stale.clone()).unwrap();
        assert_eq!(b.nodes[&key(&stale)].node.task_id, "continuation");
        assert_eq!(b.nodes[&key(&stale)].node.version, 2);
    }
    #[test]
    fn deerflow_tree_unknown_history_does_not_invent_usage_results_or_terminal_transitions() {
        let mut legacy = node("worker", "root/run", "foreground", 1);
        legacy.status = "unavailable".into();
        legacy.version = 0;
        legacy.allowed_actions.clear();
        let cached = CachedNode::parse(legacy, "session").unwrap();
        assert!(cached.details.contains("No cumulative usage records"));
        assert_eq!(cached.result.as_ref(), crate::i18n::label("deerflow.tasks.no_result"));
        assert_eq!(cached.node.version, 0);
        assert!(!is_terminal("waiting_input"));
        assert!(!is_terminal("suspended"));
        assert!(!is_terminal("cancelling"));
        let mut b = browser();
        b.insert(node("root/run", "", "root", 0)).unwrap();
        assert!(b.insert(node("bad", "root/run", "foreground", 3)).is_err());
    }
    #[test]
    fn legacy_receipt_blocked_history_is_interrupted_without_claiming_a_tool_outcome() {
        let mut legacy = node("worker", "root/run", "background", 1);
        legacy.status = "needs_reconciliation".into();
        let mut b = browser();
        load(&mut b, vec![legacy]);
        assert_eq!(b.live_count, 0);
        assert_eq!(b.detached_count, 0);
        assert_eq!(b.child_active_count, 0);
        assert_eq!(
            b.nodes.values().next().unwrap().node.status,
            "needs_reconciliation"
        );
        assert_eq!(
            status_label("needs_reconciliation"),
            crate::i18n::label("deerflow.tasks.interrupted")
        );
        assert!(b.next.is_none());
    }
    #[test]
    fn deerflow_tree_permission_requires_exact_preview_and_explicit_decision() {
        let mut b = approval_browser();
        assert!(b.review.preview.is_none());
        let action = Action::Permission {
            task_id: "task".into(),
            interaction_id: "batch".into(),
            task_version: 4,
            intent_id: "intent".into(),
        };
        let command = b.begin(action.clone()).unwrap();
        let mut preview = json!({"sessionId":"wrong","toolCallId":"call","toolName":"write_file","configVersion":2,"arguments":{"path":"report.md","content":"hello"}});
        assert!(
            b.accept(&command, Response::Permission(preview.clone()))
                .is_err()
        );
        assert!(b.review.preview.is_none());
        b.pending = None;
        preview["sessionId"] = json!("child");
        let command = b.begin(action.clone()).unwrap();
        b.accept(&command, Response::Permission(preview)).unwrap();
        assert_eq!(b.review.intent_index(), 0);
        b.refresh_localized_text();
        assert!(b.review.preview.as_ref().unwrap().arguments.contains("report.md"));
        let Action::Approve {
            decisions,
            task_version,
            ..
        } = b.decide_intent(&action, Decision::RejectOnce).unwrap()
        else {
            panic!("expected approval");
        };
        assert_eq!(task_version, 4);
        assert_eq!(decisions[0].decision, Decision::RejectOnce);
        b.disconnect();
        assert!(b.current_permission_action().is_none());
        assert!(b.review.preview.is_none());
    }
    #[test]
    fn deerflow_tree_resource_v2_opens_completed_external_delivery() {
        let mut browser = approval_browser();
        let detail = serde_json::from_value(json!({
            "id": "task", "sessionId": "session", "rootSessionId": "session", "childSessionId": "child",
            "version": 14, "status": "completed",
            "resources": {"version": 1, "status": "ready", "canAuthorize": false,
                "descriptor": {"version": 2, "configDigest": "b".repeat(64), "schemaDigest": "c".repeat(64),
                    "servers": ["desktop-one", "desktop-two"], "tools": []}},
            "external": {"agent": "agy", "workspace": "/workspace", "finished": true,
                "changes": [{"path":"app.js","kind":"modified","diff":"+new"},
                            {"path":"app.test.js","kind":"modified","diff":"+test"}],
                "tests": [{"command":"node --test","status":"completed","exitCode":0}]}
        })).unwrap();
        let command = browser.begin(Action::BackgroundGet { task_id: "task".into() }).unwrap();
        browser.accept(&command, Response::Background(detail)).unwrap();
        let delivery = browser.detail.as_ref().unwrap().external.as_ref().unwrap();
        assert_eq!(delivery.changes[0].diff, "+new");
        assert_eq!(delivery.changes[1].diff, "+test");
        assert_eq!(delivery.tests[0].exit_code, Some(0));
        assert!(browser.resource_summary.as_ref().unwrap().contains("desktop-two"));
    }
    #[test]
    fn deerflow_tree_resources_handles_only_readonly_zero_descriptors_and_known_versions() {
        let mut resources: Resources = serde_json::from_value(json!({
            "version": 0, "status": "unreconstructable", "canAuthorize": false,
            "reason": "older checkpoint", "descriptor": {"version": 0, "configDigest": "",
                "schemaDigest": "", "servers": null, "tools": null}
        })).unwrap();
        assert!(describe_resources(&resources).unwrap().contains("older checkpoint"));
        resources.can_authorize = true;
        assert!(describe_resources(&resources).is_err());
        resources.can_authorize = false;
        resources.status = "ready".into();
        assert!(describe_resources(&resources).is_err());
        resources.version = 1;
        resources.descriptor.config_digest = "a".repeat(64);
        resources.descriptor.schema_digest = "c".repeat(64);
        resources.descriptor.servers = Some(vec!["local".into()]);
        resources.descriptor.tools = Some(vec![]);
        resources.descriptor.version = 3;
        assert!(describe_resources(&resources).is_err());
        resources.descriptor.version = 2;
        resources.descriptor.config_digest.clear();
        assert!(describe_resources(&resources).is_err());
    }
    #[test]
    fn deerflow_tree_resource_authorization_and_descendant_wait_never_approve_tools() {
        let mut b = browser();
        let task = node("worker", "root/run", "background", 1);
        b.selected = Some(key(&task));
        load(&mut b, vec![task]);
        let mut detail = background();
        detail.status = "suspended".into();
        detail.interaction = None;
        detail.resources=Some(serde_json::from_value(json!({"version":2,"status":"waiting_authorization","canAuthorize":true,"descriptor":{"version":1,"configDigest":"b".repeat(64),"schemaDigest":"c".repeat(64),"servers":["local"],"tools":["mcp/search"]}})).unwrap());
        let command = b
            .begin(Action::BackgroundGet {
                task_id: "task".into(),
            })
            .unwrap();
        b.accept(&command, Response::Background(detail)).unwrap();
        assert!(b.resource_summary.as_ref().unwrap().contains("mcp/search"));
        assert!(b.current_permission_action().is_none());
        Rc::make_mut(b.nodes
            .get_mut(b.selected.as_ref().unwrap())
            .unwrap()).node
            .allowed_actions
            .push("resume".into());
        assert!(
            b.resume_action().is_none(),
            "nonready resources block resume even if stale actions allow it"
        );
        b.detail
            .as_mut()
            .unwrap()
            .resources
            .as_mut()
            .unwrap()
            .status = "ready".into();
        assert!(matches!(
            b.resume_action(),
            Some(Action::Resume { version: 4, .. })
        ));
        Rc::make_mut(b.nodes
            .get_mut(b.selected.as_ref().unwrap())
            .unwrap()).node
            .allowed_actions
            .clear();
        assert!(
            b.resume_action().is_none(),
            "host action permission is required"
        );
        let mut waiting: Value = serde_json::to_value(background()).unwrap();
        waiting["interaction"]["kind"] = json!("task_wait");
        waiting["interaction"]["waitingInputs"] = Value::Null;
        let command = b
            .begin(Action::BackgroundGet {
                task_id: "task".into(),
            })
            .unwrap();
        b.accept(
            &command,
            Response::Background(serde_json::from_value(waiting).unwrap()),
        )
        .unwrap();
        assert!(b.current_permission_action().is_none());
    }
    #[test]
    fn deerflow_tree_preview_expires_when_a_fresh_tree_reports_new_task_version() {
        let mut b = approval_browser();
        b.review.preview = Some(Preview { arguments: "old".into(), command: None, options: None });
        let mut changed = node("worker", "root/run", "background", 1);
        changed.version = 5;
        load(&mut b, vec![node("root/run", "", "root", 0), changed]);
        assert!(b.review.detail.is_none());
        assert!(b.review.preview.is_none());
        assert!(b.current_permission_action().is_none());
    }
    #[test]
    fn deerflow_tree_execution_resume_requires_fresh_resumable_host_state() {
        let mut b = browser();
        load(&mut b, vec![node("root/run", "", "root", 0)]);
        b.selected = Some(("run".into(), "root/run".into()));
        Rc::get_mut(b.nodes
            .get_mut(b.selected.as_ref().unwrap())
            .unwrap()).unwrap().node
            .execution = Some(waku_protocol::deerflow_tasks::ExecutionReference {
            run_id: "continuation-run".into(),
            version: 4,
            status: "waiting_input".into(),
            resumable: true,
        });
        let command = b
            .begin(Action::ExecutionGet {
                run_id: "continuation-run".into(),
            })
            .unwrap();
        let mut execution = Execution {
            session_id: "other".into(),
            run_id: "continuation-run".into(),
            status: "waiting_input".into(),
            version: 4,
            resumable: true,
            blocked_reason: String::new(),
            waiting_tasks: vec![],
        };
        assert!(
            b.accept(&command, Response::Execution(execution.clone()))
                .is_err()
        );
        execution.session_id = "session".into();
        b.accept(&command, Response::Execution(execution)).unwrap();
        assert!(matches!(
            b.execution_resume_action(),
            Some(Action::ExecutionResume {
                expected_version: 4,
                ..
            })
        ));
        b.execution.as_mut().unwrap().resumable = false;
        assert!(b.execution_resume_action().is_none());
        b.execution.as_mut().unwrap().resumable = true;
        b.execution.as_mut().unwrap().status = "needs_reconciliation".into();
        assert!(b.execution_resume_action().is_none());
        b.disconnect();
        assert!(b.execution_resume_action().is_none());
    }
    #[test]
    fn deerflow_tree_page_window_is_bounded_and_never_finishes_evicted_work() {
        let mut b = browser();
        let command = b.begin(b.list_action(None)).unwrap();
        b.accept(
            &command,
            page(vec![node("worker", "root/run", "background", 1)], "next"),
        )
        .unwrap();
        b.drop_cached_nodes();
        assert!(b.nodes.is_empty());
        assert!(b.seen.is_empty());
        assert!(b.has_live_detached());
        assert!(b.partial_view);
        let command = b.begin(b.list_action(Some("next".into()))).unwrap();
        b.accept(&command, page(vec![], "")).unwrap();
        assert!(
            b.has_live_detached(),
            "partial last page cannot prove prior work finished"
        );
        load(&mut b, vec![]);
        assert!(
            !b.has_live_detached(),
            "complete unfiltered refresh supersedes evicted activity"
        );
        assert!(!b.partial_view);
    }
    #[test]
    fn deerflow_tree_stopped_foreground_role_resumes_its_exact_background_execution() {
        let mut b = browser();
        let mut role = node("role", "root/run", "foreground", 1);
        role.version = 90;
        role.allowed_actions = vec!["resume".into()];
        role.background_execution = Some(
            waku_protocol::deerflow_tasks::BackgroundExecutionReference {
                task_id: "task".into(),
                version: 4,
                status: "waiting_input".into(),
                interaction_id: "batch".into(),
                resumable: true,
            },
        );
        load(&mut b, vec![node("root/run", "", "root", 0), role]);
        b.selected = Some(("run".into(), "role".into()));
        let command = b
            .begin(Action::BackgroundGet {
                task_id: "task".into(),
            })
            .unwrap();
        let mut detail = background();
        let interaction = detail.interaction.as_mut().unwrap();
        interaction.kind = "cancelled_roles".into();
        interaction.waiting_inputs = Some(vec![]);
        interaction.resumable = true;
        let mut changed = detail.clone();
        changed.interaction.as_mut().unwrap().id = "stale-batch".into();
        assert!(b.accept(&command, Response::Background(changed)).is_err());
        b.accept(&command, Response::Background(detail)).unwrap();
        assert!(
            matches!(b.resume_action(),Some(Action::Resume {task_id,version:4}) if task_id=="task")
        );
        assert!(b.current_permission_action().is_none());
    }
}
