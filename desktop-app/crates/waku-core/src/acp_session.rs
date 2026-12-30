//! Provider-neutral ACP session discovery and transcript replay.
//!
//! ACP agents own their storage migrations and visible-history projection. A
//! one-shot `session/list` or `session/load` therefore stays more accurate than
//! reading their private stores, while typed updates let Waku discard private
//! reasoning and provider-only tool records by construction.

use waku_protocol::Diagnostic;
use std::collections::HashSet;
use std::fs;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::Duration;

use agent_client_protocol::schema::ProtocolVersion;
use agent_client_protocol::schema::v1::{
    ClientCapabilities, Implementation, InitializeRequest, ListSessionsRequest, LoadSessionRequest,
    ResumeSessionRequest, SessionNotification,
};
use agent_client_protocol::{Agent, Client, ConnectionTo, UntypedMessage};
use anyhow::{Context as _, anyhow};
use base64::Engine as _;
use parking_lot::Mutex;
use serde_json::Value;
use uuid::Uuid;
use waku_protocol::workspace::DEERFLOW_OUTPUT_FRAGMENT;

use crate::model::{
    ActivityItem, ActivityKind, AgentTurn, Message, MessageRole, ProviderKind,
    ProviderResumeCursor, ProviderSessionHistory, ProviderSessionSummary, TranscriptBlock,
    TurnStatus,
};

const MAX_CATALOG_PAGES: usize = 20;
const MAX_CATALOG_WORKSPACES: usize = 100;
const ACP_REQUEST_TIMEOUT: Duration = Duration::from_secs(20);

pub(crate) const LIST_ARTIFACTS: &str = "_deerflow/artifacts/list";

pub(crate) fn supports_artifacts(initialize: &Value) -> bool {
    let capability = &initialize["_meta"]["deerflow"]["artifacts"];
    capability["version"] == 1 && capability["listMethod"] == LIST_ARTIFACTS
}

/// A saved conversation can be opened before a driver is running (e.g. after
/// restart). Resume it without replaying the chat or applying driver options.
pub(crate) fn saved_artifacts(
    binary: &Path,
    cwd: &Path,
    additional: Vec<PathBuf>,
    session_id: String,
) -> anyhow::Result<Value> {
    let agent = crate::driver::catalog_agent(ProviderKind::DeerFlow, binary, cwd, true)?;
    let cwd = cwd.to_owned();
    let request = Client.builder().name("waku-published-files").connect_with(
        agent,
        async move |connection: ConnectionTo<Agent>| {
            let init = connection
                .send_request(initialize_request(ClientCapabilities::new().terminal(false)))
                .block_task().await?;
            if !supports_artifacts(&serde_json::to_value(init)?) {
                return Err(agent_client_protocol::Error::new(
                    agent_client_protocol::ErrorCode::MethodNotFound.into(),
                    "DeerFlow artifact listing is unavailable",
                ));
            }
            connection.send_request(
                ResumeSessionRequest::new(session_id.clone(), cwd).additional_directories(additional)
            ).block_task().await?;
            connection.send_request(UntypedMessage::new(
                LIST_ARTIFACTS, serde_json::json!({"sessionId": session_id}),
            )?).block_task().await
        },
    );
    smol::block_on(smol::future::race(
        async move { request.await.map_err(anyhow::Error::new) },
        async move {
            smol::Timer::after(ACP_REQUEST_TIMEOUT).await;
            Err(anyhow!("DeerFlow artifact listing timed out"))
        },
    ))
}

/// Empty, app-owned cwd for provider catalog subprocesses.
///
/// Agent CLIs may index their process cwd during startup. Launching a catalog
/// from `$HOME` therefore makes a harmless session-list request recursively
/// touch Desktop, Documents, Downloads, Photos, and other macOS TCC locations.
/// Keeping discovery in an isolated temp directory prevents that implicit
/// workspace scan; actual session loading still receives the selected cwd.
pub(crate) fn catalog_working_directory() -> anyhow::Result<PathBuf> {
    let directory = std::env::temp_dir().join(format!(
        "waku-provider-session-catalog-{}",
        std::process::id()
    ));
    fs::create_dir_all(&directory).with_context(|| {
        format!(
            "could not create provider-session catalog directory {}",
            directory.display()
        )
    })?;
    Ok(directory)
}

/// The desktop driver uses the SDK's v1 types internally. DesktopAgent turns
/// this request into the v2 offer and handles negotiation for every stdio caller.
pub(crate) fn initialize_request(capabilities: ClientCapabilities) -> InitializeRequest {
    InitializeRequest::new(ProtocolVersion::V1)
        .client_capabilities(capabilities)
        .client_info(Implementation::new("waku", env!("CARGO_PKG_VERSION")))
}

fn timestamp(value: Option<&str>) -> u64 {
    value
        .and_then(|value| chrono::DateTime::parse_from_rfc3339(value).ok())
        .and_then(|value| u64::try_from(value.timestamp()).ok())
        .unwrap_or_default()
}

pub(crate) fn session_title(
    provider: ProviderKind,
    title: Option<&str>,
    session_id: &str,
) -> String {
    title
        .map(str::trim)
        .filter(|title| !title.is_empty())
        .map(str::to_owned)
        .unwrap_or_else(|| {
            let short_id = session_id.chars().take(8).collect::<String>();
            format!("{} session {short_id}", provider.short_name())
        })
}

/// Lists every session exposed by an ACP agent. An empty `cwd_filters` list
/// requests the provider's global catalog; providers such as Kimi that require
/// a cwd pass their native workspace index here instead.
pub fn list_provider_sessions(
    provider: ProviderKind,
    binary: &Path,
    cwd_filters: &[PathBuf],
    limit: usize,
) -> anyhow::Result<Vec<ProviderSessionSummary>> {
    if limit == 0 {
        return Ok(Vec::new());
    }
    let agent =
        crate::driver::catalog_agent(provider, binary, &catalog_working_directory()?, true)?;
    let filters = if cwd_filters.is_empty() {
        vec![None]
    } else {
        cwd_filters
            .iter()
            .take(MAX_CATALOG_WORKSPACES)
            .cloned()
            .map(Some)
            .collect()
    };

    let request = Client.builder().name("waku-session-catalog").connect_with(
        agent,
        async move |connection: ConnectionTo<Agent>| {
            let initialize = connection
                .send_request(initialize_request(ClientCapabilities::new().terminal(false)))
                .block_task()
                .await?;
            if initialize
                .agent_capabilities
                .session_capabilities
                .list
                .is_none()
            {
                return Ok(Vec::new());
            }

            let mut found = Vec::new();
            let mut seen = HashSet::new();
            for cwd in filters {
                let mut cursor = None;
                let mut seen_cursors = HashSet::new();
                for _ in 0..MAX_CATALOG_PAGES {
                    let mut request = ListSessionsRequest::new().cursor(cursor.clone());
                    if let Some(cwd) = cwd.clone() {
                        request = request.cwd(cwd);
                    }
                    let response = connection.send_request(request).block_task().await?;
                    for session in response.sessions {
                        let session_id = session.session_id.to_string();
                        if session_id.trim().is_empty()
                            || !session.cwd.is_absolute()
                            || !seen.insert(session_id.clone())
                        {
                            continue;
                        }
                        let updated_at = timestamp(session.updated_at.as_deref());
                        found.push(ProviderSessionSummary {
                            cursor: ProviderResumeCursor::from_session_id(
                                provider,
                                session_id.clone(),
                            ),
                            title: session_title(provider, session.title.as_deref(), &session_id),
                            cwd: session.cwd,
                            created_at: updated_at,
                            updated_at,
                        });
                    }
                    if found.len() >= limit {
                        break;
                    }
                    let Some(next) = response.next_cursor.filter(|next| !next.is_empty()) else {
                        break;
                    };
                    if !seen_cursors.insert(next.clone()) {
                        break;
                    }
                    cursor = Some(next);
                }
                if found.len() >= limit {
                    break;
                }
            }
            found.sort_by(|a, b| b.updated_at.cmp(&a.updated_at));
            found.truncate(limit);
            Ok(found)
        },
    );
    smol::block_on(smol::future::race(
        async move { request.await.map_err(anyhow::Error::new) },
        async move {
            smol::Timer::after(ACP_REQUEST_TIMEOUT).await;
            Err(anyhow!(
                "{} ACP session catalog timed out",
                provider.display_name()
            ))
        },
    ))
    .with_context(|| format!("{} could not list ACP sessions", provider.display_name()))
}

/// Replays the provider's user-visible transcript through ACP `session/load`.
pub fn provider_session_history(
    provider: ProviderKind,
    binary: &Path,
    cwd: &Path,
    session_id: &str,
    visible_turn_limit: usize,
    blobs: &crate::blob_store::BlobStore,
) -> anyhow::Result<ProviderSessionHistory> {
    if session_id.trim().is_empty() || visible_turn_limit == 0 {
        return Ok(ProviderSessionHistory::default());
    }
    let agent = crate::driver::catalog_agent(provider, binary, cwd, true)?;
    let updates = Arc::new(Mutex::new(Vec::<Value>::new()));
    let captured = Arc::clone(&updates);
    let cwd = cwd.to_path_buf();
    let session_id = session_id.to_owned();

    let request = Client
        .builder()
        .name("waku-session-import")
        .on_receive_notification(
            async move |notification: SessionNotification, _connection| {
                if let Ok(update) = serde_json::to_value(notification.update) {
                    captured.lock().push(update);
                }
                Ok(())
            },
            agent_client_protocol::on_receive_notification!(),
        )
        .connect_with(agent, async move |connection: ConnectionTo<Agent>| {
            let initialize = connection
                .send_request(initialize_request(ClientCapabilities::new().terminal(false)))
                .block_task()
                .await?;
            if !initialize.agent_capabilities.load_session {
                return Err(agent_client_protocol::Error::new(
                    agent_client_protocol::ErrorCode::MethodNotFound.into(),
                    "the agent does not support session/load",
                ));
            }
            let mut load = LoadSessionRequest::new(session_id, cwd);
            if provider == ProviderKind::DeerFlow && visible_turn_limit > 0 {
                load = load.meta(serde_json::Map::from_iter([(
                    "deerflow".into(),
                    serde_json::json!({ "tailTurns": visible_turn_limit }),
                )]));
            }
            connection.send_request(load).block_task().await?;
            // ACP ordering places replay before the load response. A short
            // grace still covers providers that flush their final queued
            // notification immediately after that response.
            smol::Timer::after(Duration::from_millis(50)).await;
            Ok(())
        });
    smol::block_on(smol::future::race(
        async move { request.await.map_err(anyhow::Error::new) },
        async move {
            smol::Timer::after(ACP_REQUEST_TIMEOUT).await;
            Err(anyhow!(
                "{} ACP session replay timed out",
                provider.display_name()
            ))
        },
    ))
    .with_context(|| format!("{} could not replay the session", provider.display_name()))?;

    let updates = std::mem::take(&mut *updates.lock());
    let mut history = history_from_updates_with_images(&updates, Some(blobs));
    retain_recent_messages(&mut history, visible_turn_limit);
    Ok(history)
}

#[cfg(test)]
fn history_from_updates(updates: &[Value]) -> ProviderSessionHistory {
    history_from_updates_with_images(updates, None)
}

fn history_from_updates_with_images(
    updates: &[Value],
    blobs: Option<&crate::blob_store::BlobStore>,
) -> ProviderSessionHistory {
    let mut history = ProviderSessionHistory::default();
    let mut saw_agent_activity = true;

    for update in updates {
        let kind = update.get("sessionUpdate").and_then(Value::as_str);
        if kind == Some("user_message_chunk") {
            let Some(text) = update
                .get("content")
                .and_then(|content| content_markdown(content, blobs))
            else {
                continue;
            };
            let media = matches!(update["content"]["type"].as_str(), Some("audio" | "image"));
            let len = text.len();
            if history.turns.is_empty() || saw_agent_activity {
                let turn_id = Uuid::new_v4();
                // The run belongs to the user message. Its metadata survives
                // chunking, tool calls and tail-only replays.
                let meta = &update["_meta"];
                let times = meta
                    .get("deerflow")
                    .unwrap_or(&meta["io.github.omengye.deerflow/extensions"]);
                let started_at = timestamp(times["turnStartedAt"].as_str());
                let end = timestamp(times["turnCompletedAt"].as_str());
                let completed_at = (end > 0 && end >= started_at).then_some(end);
                history.turns.push(AgentTurn {
                    id: turn_id,
                    turn_count: history.turns.len() + 1,
                    status: TurnStatus::Completed,
                    pending_cleanup: None,
                    provider_turn_started: true,
                    provider_resume_at: None,
                    started_at,
                    completed_at,
                    checkpoint: None,
                });
                let mut message = Message::new_for_turn(MessageRole::User, text, turn_id);
                message.created_at = started_at;
                history.messages.push(message);
                saw_agent_activity = false;
            } else if let Some(message) = history.messages.last_mut().filter(|message| {
                message.role == MessageRole::User
                    && message.turn_id == history.turns.last().map(|turn| turn.id)
            }) {
                message.content.push_str(&text);
            } else {
                continue;
            }
            // Only generated media blocks may be translated inside a user prompt.
            if media && let Some(message) = history.messages.last() {
                history.media_offsets.entry(message.id).or_default().push(message.content.len() - len);
            }
            continue;
        }

        if matches!(
            kind,
            Some(
                "agent_message_chunk"
                    | "agent_thought_chunk"
                    | "tool_call"
                    | "tool_call_update"
                    | "plan"
            )
        ) {
            saw_agent_activity = true;
        }
        if matches!(kind, Some("tool_call" | "tool_call_update")) {
            let Some(turn_id) = history.turns.last().map(|turn| turn.id) else {
                continue;
            };
            record_replayed_tool_activity(&mut history, turn_id, update);
            continue;
        }
        if kind != Some("agent_message_chunk") {
            continue;
        }
        let Some(text) = update
            .get("content")
            .and_then(|content| content_markdown(content, blobs))
        else {
            continue;
        };
        let Some(turn) = history.turns.last() else {
            continue;
        };
        let turn_id = turn.id;
        if let Some(message) = history.messages.last_mut().filter(|message| {
            message.role == MessageRole::Assistant && message.turn_id == Some(turn_id)
        }) {
            message.content.push_str(&text);
        } else {
            let mut message = Message::new_for_turn(MessageRole::Assistant, text, turn_id);
            message.created_at = turn.completed_at.unwrap_or_default();
            history.messages.push(message);
        }
    }
    history
}

/// Preserve user-openable ACP artifact links in live replies and replay.
pub(crate) fn content_text(content: &Value) -> Option<String> {
    match content.get("type").and_then(Value::as_str) {
        Some("audio") => Some(Diagnostic::AudioAttachment {
            format: match content["mimeType"].as_str() {
                Some("audio/mpeg" | "audio/mp3") => "MP3",
                Some("audio/wav" | "audio/x-wav") => "WAV",
                _ => "Audio",
            }
            .into(),
        }
        .to_string()),
        Some("resource_link") => {
            let mut uri = url::Url::parse(content.get("uri")?.as_str()?).ok()?;
            if !matches!(uri.scheme(), "file" | "http" | "https") {
                return None;
            }
            if uri.scheme() == "file"
                && let Some(mut output) = content
                    .pointer("/_meta/deerflow/outputUri")
                    .and_then(Value::as_str)
                    .and_then(|value| url::Url::parse(value).ok())
                    .filter(|url| {
                        url.scheme() == "file"
                            && url.query().is_none()
                            && url.fragment().is_none()
                            && url.to_file_path().is_ok()
                    })
            {
                output.set_fragment(Some(DEERFLOW_OUTPUT_FRAGMENT));
                uri = output;
            }
            let label = content
                .get("title")
                .or_else(|| content.get("name"))
                .and_then(Value::as_str)
                .unwrap_or("Artifact")
                .replace('\\', "\\\\")
                .replace('[', "\\[")
                .replace(']', "\\]")
                .replace(['\n', '\r'], " ");
            Some(format!("\n\n[{label}](<{uri}>)\n\n"))
        }
        Some("resource") => content
            .pointer("/resource/text")
            .and_then(Value::as_str)
            .filter(|text| !text.is_empty())
            .map(str::to_owned),
        _ => content
            .get("text")
            .and_then(Value::as_str)
            .filter(|text| !text.is_empty())
            .map(str::to_owned),
    }
}

/// Called only by ACP/background workers. Image bytes never enter the UI
/// event stream or persisted message text; both live and replay use one blob.
pub(crate) fn content_markdown(
    content: &Value,
    blobs: Option<&crate::blob_store::BlobStore>,
) -> Option<String> {
    if content.get("type").and_then(Value::as_str) != Some("image") {
        return content_text(content);
    }
    Some(match store_image_content(content, blobs) {
        Ok(reference) => format!("\n\n![]({reference})\n\n"),
        Err(_) => format!("\n\n{}\n\n", Diagnostic::ImageUnavailable),
    })
}

fn store_image_content(
    content: &Value,
    blobs: Option<&crate::blob_store::BlobStore>,
) -> anyhow::Result<String> {
    const MAX_IMAGE_BYTES: usize = 20 * 1024 * 1024;
    let mime = content
        .get("mimeType")
        .and_then(Value::as_str)
        .unwrap_or_default();
    anyhow::ensure!(
        matches!(
            mime,
            "image/png" | "image/jpeg" | "image/gif" | "image/webp"
        ),
        "unsupported image type"
    );
    let data = content
        .get("data")
        .and_then(Value::as_str)
        .unwrap_or_default();
    anyhow::ensure!(
        !data.is_empty() && data.len() <= MAX_IMAGE_BYTES.div_ceil(3) * 4,
        "invalid image size"
    );
    let bytes = base64::engine::general_purpose::STANDARD.decode(data)?;
    anyhow::ensure!(bytes.len() <= MAX_IMAGE_BYTES, "image is too large");
    let valid = match mime {
        "image/png" => bytes.starts_with(b"\x89PNG\r\n\x1a\n"),
        "image/jpeg" => bytes.starts_with(&[0xff, 0xd8, 0xff]),
        "image/gif" => bytes.starts_with(b"GIF87a") || bytes.starts_with(b"GIF89a"),
        "image/webp" => bytes.starts_with(b"RIFF") && bytes.get(8..12) == Some(b"WEBP".as_slice()),
        _ => false,
    };
    anyhow::ensure!(valid, "image type does not match its bytes");
    Ok(blobs
        .ok_or_else(|| anyhow!("image store unavailable"))?
        .store_image_bytes(mime, &bytes)?)
}

fn replayed_tool_output(update: &Value) -> Option<String> {
    if let Some(raw) = update.get("rawOutput").filter(|v| !v.is_null()) {
        return Some(
            raw.as_str()
                .map(str::to_owned)
                .unwrap_or_else(|| raw.to_string()),
        );
    }
    let items = update.get("content").and_then(Value::as_array)?;
    for item in items {
        if let Some(text) = item.pointer("/content/text").and_then(Value::as_str)
            && !text.is_empty()
        {
            return Some(text.to_owned());
        }
        if let Some(text) = item.get("text").and_then(Value::as_str)
            && !text.is_empty()
        {
            return Some(text.to_owned());
        }
    }
    None
}

fn record_replayed_tool_activity(
    history: &mut ProviderSessionHistory,
    turn_id: Uuid,
    update: &Value,
) {
    let source_id = update
        .get("toolCallId")
        .and_then(Value::as_str)
        .filter(|s| !s.is_empty())
        .map(str::to_owned);
    let title = update
        .get("title")
        .and_then(Value::as_str)
        .map(str::trim)
        .filter(|s| !s.is_empty());
    let status = update.get("status").and_then(Value::as_str);
    let complete = matches!(status, Some("completed" | "failed"));
    let failed = status == Some("failed");
    let tool_name = update
        .pointer("/_meta/deerflow/toolName")
        .and_then(Value::as_str)
        .or_else(|| {
            update
                .pointer("/_meta/deerflow/tool_name")
                .and_then(Value::as_str)
        });
    let mcp_server = update
        .pointer("/_meta/deerflow/mcpServer")
        .and_then(Value::as_str)
        .or_else(|| {
            update
                .pointer("/_meta/deerflow/mcp_server")
                .and_then(Value::as_str)
        });
    let output = replayed_tool_output(update);
    if let Some(ref call_id) = source_id {
        for block in history
            .transcript_blocks
            .iter_mut()
            .rev()
            .filter(|b| b.turn_id == Some(turn_id))
        {
            if let Some(existing) = block
                .activities
                .iter_mut()
                .rev()
                .find(|item| item.source_id.as_deref() == Some(call_id.as_str()))
            {
                if let Some(name) = title {
                    existing.title = name.to_owned();
                }
                if let Some(name) = tool_name {
                    existing.tool_name = Some(name.to_owned());
                }
                if let Some(server) = mcp_server {
                    existing.mcp_server = Some(server.to_owned());
                }
                if complete {
                    existing.complete = true;
                }
                if failed {
                    existing.failed = true;
                }
                if let Some(text) = output {
                    existing.output = Some(text);
                }
                return;
            }
        }
    }
    let label = title.or(tool_name).unwrap_or("Tool");
    let mut item = ActivityItem::new(source_id, ActivityKind::Tool, label, None, complete)
        .with_tool_name(tool_name)
        .with_failed(failed)
        .with_output(output);
    if let Some(server) = mcp_server {
        item.mcp_server = Some(server.to_owned());
    }
    let after_message = history.messages.len();
    if let Some(block) = history
        .transcript_blocks
        .last_mut()
        .filter(|b| b.turn_id == Some(turn_id) && b.after_message == after_message)
    {
        block.activities.push(item);
    } else {
        history.transcript_blocks.push(TranscriptBlock {
            after_message,
            turn_id: Some(turn_id),
            activities: vec![item],
        });
    }
}

fn retain_recent_messages(history: &mut ProviderSessionHistory, limit: usize) {
    let retained = history
        .turns
        .iter()
        .rev()
        .take(limit)
        .map(|turn| turn.id)
        .collect::<HashSet<_>>();
    let before = history.messages.len();
    history
        .messages
        .retain(|message| message.turn_id.is_some_and(|id| retained.contains(&id)));
    let removed = before.saturating_sub(history.messages.len());
    history
        .transcript_blocks
        .retain(|block| block.turn_id.is_some_and(|id| retained.contains(&id)));
    for block in &mut history.transcript_blocks {
        block.after_message = block.after_message.saturating_sub(removed);
    }
}

#[cfg(test)]
mod tests {
    const PNG: &str = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+jQ1sAAAAASUVORK5CYII=";

    #[test]
    fn acp_images_survive_replay_in_order_without_inline_payloads() {
        let root = std::env::temp_dir().join(format!("waku-acp-images-{}", Uuid::new_v4()));
        let blobs = crate::blob_store::BlobStore::new(root.clone());
        let image = json!({"type":"image","mimeType":"image/png","data":PNG});
        let history = history_from_updates_with_images(
            &[
                json!({"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"draw"}}),
                json!({"sessionUpdate":"agent_message_chunk","content":image}),
                json!({"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"edit"}}),
                json!({"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"before"}}),
                json!({"sessionUpdate":"agent_message_chunk","content":image}),
                json!({"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"after"}}),
            ],
            Some(&blobs),
        );
        assert_eq!(history.turns.len(), 2);
        assert_eq!(history.messages.len(), 4);
        let first = &history.messages[1].content;
        assert!(first.starts_with("\n\n![](waku-blob:"));
        assert!(!first.contains(PNG));
        assert_eq!(history.messages[3].content, format!("before{first}after"));
        let reference = waku_protocol::blob::references(first).next().unwrap();
        assert_eq!(
            fs::read(blobs.path_for(reference).unwrap()).unwrap(),
            base64::engine::general_purpose::STANDARD
                .decode(PNG)
                .unwrap()
        );
        let reopened = crate::blob_store::BlobStore::new(root.clone());
        assert_eq!(
            content_markdown(&image, Some(&reopened)).as_deref(),
            Some(first.as_str())
        );
        fs::remove_dir_all(root).unwrap();
    }

    #[test]
    fn acp_invalid_images_show_a_visible_failure() {
        for image in [
            json!({"type":"image","mimeType":"image/png","data":"invalid"}),
            json!({"type":"image","mimeType":"image/png","uri":"file:///private/file"}),
            json!({"type":"image","mimeType":"image/svg+xml","data":PNG}),
            json!({"type":"image","mimeType":"image/jpeg","data":PNG}),
        ] {
            let text = content_markdown(&image, None).unwrap();
            assert!(text.contains("图片无法显示"));
            assert!(!text.contains("file:///"));
        }
    }

    #[test]
    fn deerflow_artifact_links_survive_history_replay() {
        let history = history_from_updates(
            &[
                json!({"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"Make a report"}}),
                json!({"sessionUpdate":"agent_message_chunk","content":{"type":"resource_link","name":"Report [final].pdf","uri":"file:///C:/reports/report.pdf"}}),
            ],
        );
        assert_eq!(history.messages.len(), 2);
        assert!(
            history.messages[1]
                .content
                .contains("Report \\[final\\].pdf")
        );
        assert!(
            history.messages[1]
                .content
                .contains("file:///C:/reports/report.pdf")
        );
        assert!(
            content_text(&json!({"type":"resource_link","name":"bad","uri":"javascript:alert(1)"}))
                .is_none()
        );
    }

    #[test]
    fn replay_turn_times_survive_typed_acp_chunks_and_tail_selection() {
        let updates = ["deerflow", "io.github.omengye.deerflow/extensions"]
            .iter()
            .flat_map(|key| {
                let user = json!({
                    "sessionId":"s",
                    "update":{
                        "sessionUpdate":"user_message_chunk",
                        "_meta":{(*key):{
                            "turnStartedAt":"2026-12-29T10:27:51.120+08:00",
                            "turnCompletedAt":"2026-12-29T03:02:39.3281407Z"
                        }},
                        "content":{"type":"text","text":"report"}
                    }
                });
                let notification: SessionNotification = serde_json::from_value(user).unwrap();
                [
                    serde_json::to_value(notification.update).unwrap(),
                    json!({"sessionUpdate":"user_message_chunk","content":{"type":"text","text":" today"}}),
                    json!({"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"ready"}}),
                ]
            }).collect::<Vec<_>>();
        let mut history = history_from_updates(&updates);
        assert_eq!(history.turns.len(), 2);
        for turn in &history.turns {
            assert_eq!(turn.started_at, 1798511271);
            assert_eq!(turn.completed_at, Some(1798513359));
        }
        retain_recent_messages(&mut history, 1);
        assert_eq!(history.messages.len(), 2);
        assert_eq!(history.messages[0].content, "report today");
        assert_eq!(history.messages[0].created_at, 1798511271);
        assert_eq!(history.messages[1].created_at, 1798513359);
    }

    #[test]
    fn replay_never_substitutes_import_time_or_epoch_for_missing_history() {
        for times in [
            Value::Null,
            json!({"turnStartedAt":"invalid","turnCompletedAt":"1970-01-01T00:00:00Z"}),
            json!({"turnStartedAt":"2026-12-29T03:02:39Z","turnCompletedAt":"2026-12-29T02:00:00Z"}),
        ] {
            let history = history_from_updates(&[
                json!({"sessionUpdate":"user_message_chunk","_meta":{"deerflow":times},"content":{"type":"text","text":"ask"}}),
                json!({"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"reply"}}),
            ]);
            assert_eq!(history.turns[0].completed_at, None);
            assert_eq!(history.messages[1].created_at, 0);
            assert_eq!(history.messages[0].created_at, history.turns[0].started_at);
        }
    }

    #[test]
    fn deerflow_output_uri_survives_acp_notification_and_replay() {
        let output = "file:///D:/workspace/.deerflow/outputs/nested/%E5%9B%BE%20%231.png";
        let notification: SessionNotification = serde_json::from_value(json!({
            "sessionId": "s",
            "update": {
                "sessionUpdate": "agent_message_chunk",
                "content": {
                    "type": "resource_link", "name": "图 #1.png",
                    "uri": "file:///C:/state/assets/snapshot.blob",
                    "_meta": {"deerflow": {"outputUri": output}}
                }
            }
        }))
        .unwrap();
        let update = serde_json::to_value(notification.update).unwrap();
        let expected = format!("\n\n[图 #1.png](<{output}#deerflow-output>)\n\n");
        assert_eq!(
            content_markdown(&update["content"], None).unwrap(),
            expected
        );
        let history = history_from_updates(&[
            json!({"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"show image"}}),
            update,
        ]);
        assert_eq!(history.messages[1].content, expected);
    }

    #[test]
    fn replayed_background_dispatch_receipts_survive_import_and_trimming() {
        let mut history = history_from_updates(&[
            json!({"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"old turn"}}),
            json!({"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"old answer"}}),
            json!({"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"run background"}}),
            json!({"sessionUpdate":"tool_call","toolCallId":"call-bg","title":"background_agent","status":"pending","_meta":{"deerflow":{"toolName":"background_agent"}}}),
            json!({"sessionUpdate":"tool_call_update","toolCallId":"call-bg","status":"completed","content":[{"type":"content","content":{"type":"text","text":"{\"id\":\"task-42\"}"}}]}),
            json!({"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"Dispatched task-42"}}),
        ]);
        assert_eq!(history.transcript_blocks.len(), 1);
        let item = &history.transcript_blocks[0].activities[0];
        assert_eq!(item.source_id.as_deref(), Some("call-bg"));
        assert_eq!(item.tool_name.as_deref(), Some("background_agent"));
        assert!(item.complete && !item.failed);
        assert_eq!(item.output.as_deref(), Some("{\"id\":\"task-42\"}"));
        assert_eq!(history.transcript_blocks[0].after_message, 3);
        retain_recent_messages(&mut history, 1);
        assert_eq!(history.messages.len(), 2);
        assert_eq!(history.transcript_blocks.len(), 1);
        assert_eq!(history.transcript_blocks[0].after_message, 1);
    }

    #[test]
    fn invalid_deerflow_output_metadata_preserves_resource_link_handling() {
        let mut resource = json!({
            "type": "resource_link", "name": "report",
            "uri": "file:///C:/state/assets/snapshot.blob"
        });
        let fallback = content_text(&resource);
        for invalid in [
            "https://example.com/r.pdf",
            "javascript:alert(1)",
            "relative.pdf",
            "file:///C:/out/file.pdf#part",
            "file:///C:/out/file.pdf?query",
        ] {
            resource["_meta"] = json!({"deerflow": {"outputUri": invalid}});
            assert_eq!(content_text(&resource), fallback);
        }
        resource["_meta"] = json!({"deerflow": {"outputUri": "file:///C:/output.pdf"}});
        resource["uri"] = json!("https://example.com/r.pdf");
        assert_eq!(
            content_text(&resource).unwrap(),
            "\n\n[report](<https://example.com/r.pdf>)\n\n"
        );
        resource["uri"] = json!("javascript:alert(1)");
        assert_eq!(content_text(&resource), None);
    }

    use serde_json::json;

    use super::*;

    #[test]
    fn catalog_processes_use_an_isolated_temp_working_directory() {
        let directory = catalog_working_directory().unwrap();
        assert!(directory.starts_with(std::env::temp_dir()));
        assert!(directory.is_dir());
        if let Some(home) = dirs::home_dir() {
            assert_ne!(directory, home);
            for protected in [
                "Desktop",
                "Documents",
                "Downloads",
                "Movies",
                "Music",
                "Pictures",
            ] {
                assert!(!directory.starts_with(home.join(protected)));
            }
        }
    }

    #[test]
    fn imports_only_visible_acp_chunks_and_preserves_empty_turn_shells() {
        let history = history_from_updates(
            &[
                json!({"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"one"}}),
                json!({"sessionUpdate":"agent_thought_chunk","content":{"type":"text","text":"private"}}),
                json!({"sessionUpdate":"tool_call","toolCallId":"call-1","title":"read"}),
                json!({"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"done"}}),
                json!({"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"two"}}),
                json!({"sessionUpdate":"tool_call","toolCallId":"call-2","title":"bash"}),
            ],
        );

        assert_eq!(history.turns.len(), 2);
        assert_eq!(history.messages.len(), 3);
        assert_eq!(history.messages[0].content, "one");
        assert_eq!(history.messages[1].content, "done");
        assert_eq!(history.messages[2].content, "two");
        assert!(
            history
                .messages
                .iter()
                .all(|message| !message.content.contains("private"))
        );
    }

    #[test]
    fn joins_consecutive_content_blocks_without_inventing_turns() {
        let history = history_from_updates(
            &[
                json!({"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"hello "}}),
                json!({"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"world"}}),
                json!({"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"part 1"}}),
                json!({"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":" + part 2"}}),
            ],
        );

        assert_eq!(history.turns.len(), 1);
        assert_eq!(history.messages[0].content, "hello world");
        assert_eq!(history.messages[1].content, "part 1 + part 2");
    }

    #[test]
    fn only_provider_media_blocks_are_marked_in_user_history() {
        let history = history_from_updates(&[
            json!({"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"[音频 · MP3]"}}),
            json!({"sessionUpdate":"user_message_chunk","content":{"type":"audio","mimeType":"audio/mp3"}}),
        ]);
        let msg = &history.messages[0];
        assert_eq!(history.media_offsets[&msg.id], vec!["[音频 · MP3]".len()]);
        assert_eq!(msg.content, "[音频 · MP3][音频 · MP3]");
    }
}
