use std::path::PathBuf;

use serde::{Deserialize, Serialize};
use serde_json::Value;
use uuid::Uuid;

use crate::attachments::{AttachmentUpload, StoredAttachment};
use crate::computer_use::ComputerPermissions;
use crate::model::{
    AgentSession, Project, ProviderKind, ProviderProbe, ProviderResumeCursor,
    ProviderSessionHistory, ProviderSessionSummary, UserInputAnswer,
};
use crate::persistence::{ComposerDraftChange, ComposerDrafts, SessionMessageMatch};
use crate::settings::DaemonSettings;
use crate::skills::SkillsCatalog;
use crate::workspace::{WorkspaceOperation, WorkspaceResult};

pub const PROTOCOL_VERSION: u32 = 13;
pub const MAX_WIRE_MESSAGE_BYTES: usize = 48 * 1024 * 1024;
pub const DAEMON_TOKEN_ENV: &str = "WAKU_DAEMON_TOKEN";
pub const DAEMON_ADDRESS_ENV: &str = "WAKU_DAEMON_ADDRESS";
pub const APP_EXECUTABLE_ENV: &str = "WAKU_APP_EXECUTABLE";

/// The only history action a client may retry while native outcome recovery is pending.
#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct PendingHistoryOperation {
    pub kind: String,
    pub turn_count: usize,
    pub operation_id: Uuid,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct DaemonReady {
    pub address: String,
    pub protocol_version: u32,
    pub pid: u32,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(
    tag = "type",
    rename_all = "camelCase",
    rename_all_fields = "camelCase"
)]
pub enum ClientMessage {
    Hello {
        protocol_version: u32,
        token: String,
        client_id: Uuid,
        #[serde(default)]
        resume_from: Vec<ReplayCursor>,
    },
    Request(Request),
    Shutdown,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct Request {
    pub request_id: Uuid,
    pub session_id: Uuid,
    pub runtime_id: Uuid,
    pub command: Command,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct ReplayCursor {
    pub session_id: Uuid,
    pub runtime_id: Uuid,
    /// Identifies the daemon process that assigned `sequence`.
    pub epoch: Uuid,
    pub sequence: u64,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(
    tag = "type",
    rename_all = "camelCase",
    rename_all_fields = "camelCase"
)]
pub enum Command {
    /// Resolve the daemon-owned provider runtime for an existing task.
    ///
    /// Clients use this after reconnecting or opening the same daemon from a
    /// second app. It observes the session actor without starting, replacing,
    /// or otherwise mutating the provider process.
    AttachSession,
    /// Read a stable page of the runtime's complete event journal. A new
    /// subscription catches up before consuming live events; this never
    /// executes provider work. Ephemeral events may leave sequence gaps.
    ReplayEvents {
        epoch: Option<Uuid>,
        after_sequence: u64,
        through_sequence: Option<u64>,
        limit: usize,
    },
    Start {
        options: WireDriverStartOptions,
    },
    Prompt {
        prompt: String,
        /// The ids the submitting client already gave this turn and its user
        /// message. The daemon republishes them with the submission so every
        /// other client attached to the runtime mirrors the same rows instead
        /// of minting its own; older clients omit them and the daemon mints.
        #[serde(default, skip_serializing_if = "Option::is_none")]
        turn_id: Option<Uuid>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        message_id: Option<Uuid>,
    },
    PromptWithAttachments {
        prompt: String,
        turn_id: Option<Uuid>,
        message_id: Option<Uuid>,
        attachments: Vec<crate::model::MessageAttachment>,
    },
    Steer {
        prompt: String,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        run_id: Option<String>,
    },
    Cancel,
    CancelComputerUse,
    RefreshBackgroundWork,
    DeerFlowTasks {
        command: crate::deerflow_tasks::Command,
    },
    StopBackgroundWork {
        key: Value,
        control_id: String,
    },
    Respond {
        request_id: String,
        option_id: String,
    },
    RespondCredential {
        request_id: String,
        sealed: crate::model::SealedCredential,
    },
    RespondUserInput {
        request_id: String,
        answers: Vec<UserInputAnswer>,
        #[serde(default, skip_serializing_if = "std::ops::Not::not")]
        confirm_delivery: bool,
    },
    RunComputerTool {
        request: WireComputerToolRequest,
    },
    RejectComputerTool {
        request: WireComputerToolRequest,
        reason: String,
    },
    ApplyOptions {
        options: WireSessionOptions,
    },
    SetToolApproval {
        mode: String,
    },
    GetSettings,
    /// DeerFlow configuration and lifecycle operations on the daemon host.
    /// Operation names are allowlisted by the backend, never shell commands.
    DeerFlow {
        operation: String,
        input: Value,
    },
    UpdateSettings {
        settings: DaemonSettings,
    },
    ProbeProvider {
        provider: ProviderKind,
        binary_override: Option<String>,
        discover_models: bool,
        probe_version: bool,
    },
    ProbeComputerPermissions {
        prompt: bool,
    },
    LoadSkills {
        projects: Vec<(String, PathBuf)>,
    },
    SetSkillsEnabled {
        dirs: Vec<PathBuf>,
        enabled: bool,
    },
    TrashSkills {
        dirs: Vec<PathBuf>,
    },
    LoadTaskState,
    SaveTaskState {
        projects: Vec<Project>,
        live_session_ids: Vec<Uuid>,
        sessions: Vec<AgentSession>,
    },
    /// Explicitly remove one daemon-owned task. Ordinary state saves are
    /// merge-only so a stale client snapshot cannot delete tasks another
    /// client just created.
    RemoveSession,
    HydrateSession {
        session_id: Uuid,
    },
    SearchSessionMessages {
        query: String,
        limit: usize,
    },
    /// List one provider's resumable CLI conversations on the daemon host.
    ListProviderSessions {
        provider: ProviderKind,
        limit: usize,
    },
    /// Load the user-visible transcript for one provider-native conversation.
    LoadProviderSession {
        cursor: ProviderResumeCursor,
        cwd: PathBuf,
    },
    LoadComposerDrafts,
    SaveComposerDrafts {
        drafts: ComposerDrafts,
        generation: u64,
    },
    ApplyComposerDraftChanges {
        changes: Vec<ComposerDraftChange>,
    },
    StoreBlob {
        mime_type: String,
        #[serde(with = "base64_bytes")]
        bytes: Vec<u8>,
    },
    ImportAttachment {
        name: String,
        upload: AttachmentUpload,
    },
    ImportPathAttachment {
        path: PathBuf,
    },
    ReadBlob {
        reference: String,
    },
    /// Optional, request/response only. Older v12 clients never send this.
    ResolveDeerFlowArtifact {
        native_id: String,
        asset_id: String,
    },
    ReadAttachment {
        reference: String,
        path: PathBuf,
    },
    SweepBlobs,
    /// Fork a persisted task through one completed provider turn.
    ///
    /// This is intentionally a daemon-owned operation: provider-native
    /// conversation state, Git checkpoint refs, and SQLite all live on the
    /// daemon host and must move together for remote clients.
    ForkSessionFromResponse {
        turn_count: usize,
        #[serde(default)]
        operation_id: Option<Uuid>,
    },
    /// Restore a task and its provider conversation to immediately before a
    /// prior user message. The client can then submit the edited replacement
    /// as an ordinary new turn.
    RewindSessionToMessage {
        turn_count: usize,
        #[serde(default)]
        operation_id: Option<Uuid>,
    },
    Workspace {
        operation: WorkspaceOperation,
    },
    OpenTerminal {
        cwd: PathBuf,
        cols: u16,
        rows: u16,
    },
    WriteTerminal {
        #[serde(with = "base64_bytes")]
        data: Vec<u8>,
    },
    ResizeTerminal {
        cols: u16,
        rows: u16,
    },
    CloseTerminal,
    CloseSession,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct WireDriverStartOptions {
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub additional_directories: Vec<PathBuf>,
    pub provider: String,
    pub binary: PathBuf,
    pub cwd: PathBuf,
    pub mode: String,
    pub model: Option<String>,
    pub reasoning_effort: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub thinking_mode: Option<String>,
    pub service_tier: Option<String>,
    pub context_window: Option<String>,
    pub agent_preset: Option<String>,
    pub computer_use_enabled: bool,
    pub provider_cursor: Option<Value>,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct WireSessionOptions {
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub additional_directories: Option<Vec<PathBuf>>,
    pub mode: String,
    pub model: Option<String>,
    pub reasoning_effort: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub thinking_mode: Option<String>,
    pub service_tier: Option<String>,
    pub context_window: Option<String>,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct WireComputerToolRequest {
    pub call_id: String,
    pub tool: String,
    pub arguments: Value,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct WireDriverEvent {
    pub kind: String,
    #[serde(default)]
    pub payload: Value,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub acp_message: Option<WireMessagePatch>,
    #[serde(default, skip_serializing_if = "Option::is_none", deserialize_with = "crate::diagnostic::optional")]
    pub diagnostic: Option<crate::Diagnostic>,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct WireMessagePatch {
    pub message_id: String,
    pub replace: bool,
    /// Content of an in-place edit that an append-only older client cannot apply.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub text: Option<String>,
}

impl WireDriverEvent {
    pub fn new(kind: impl Into<String>, payload: Value) -> Self {
        Self {
            kind: kind.into(),
            payload,
            acp_message: None,
            diagnostic: None,
        }
    }
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct SequencedEvent {
    pub session_id: Uuid,
    pub runtime_id: Uuid,
    /// Changes whenever the daemon restarts, so a reused runtime id can begin
    /// again at sequence one without being mistaken for an old event.
    pub epoch: Uuid,
    pub sequence: u64,
    /// Live terminal output is never journaled or acknowledged as transcript
    /// history. Consumers must deliver it without advancing replay cursors.
    pub replayable: bool,
    pub event: WireDriverEvent,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(
    tag = "type",
    rename_all = "camelCase",
    rename_all_fields = "camelCase"
)]
pub enum ServerMessage {
    Hello {
        protocol_version: u32,
        daemon_version: String,
    },
    Rejected {
        message: String,
    },
    Response {
        request_id: Uuid,
        outcome: ResponseOutcome,
    },
    Event(SequencedEvent),
    /// The daemon-owned project/task catalog changed through another client.
    /// Clients should invalidate their lightweight task-state snapshot; live
    /// runtime events continue through [`Self::Event`].
    TaskStateChanged {
        revision: u64,
    },
    /// Sanitized, read-only schedule lifecycle, progress, or live execution
    /// event forwarded from the local DeerFlow daemon WATCH stream.
    DeerFlowScheduleEvent {
        event: Value,
    },
    ShuttingDown,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(
    tag = "status",
    rename_all = "camelCase",
    rename_all_fields = "camelCase"
)]
pub enum ResponseOutcome {
    Ok { payload: ResponsePayload },
    Error { error: RpcError },
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(
    tag = "type",
    rename_all = "camelCase",
    rename_all_fields = "camelCase"
)]
pub enum ResponsePayload {
    ReplayEvents {
        epoch: Uuid,
        events: Vec<SequencedEvent>,
        through_sequence: u64,
        next_sequence: u64,
        has_more: bool,
    },
    Ack,
    /// Returned only when RespondUserInput explicitly asks for delivery confirmation.
    UserInputReceipt { result: crate::model::LocalUserInputResult },
    DeerFlow {
        data: Value,
    },
    SessionRuntime {
        runtime_id: Option<Uuid>,
        supports_steer: bool,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        steering_run_id: Option<String>,
        #[serde(default)]
        conversation_capability: Option<bool>,
        #[serde(default)]
        deerflow_ready: Option<crate::deerflow_tasks::Event>,
        pending_history: Option<PendingHistoryOperation>,
    },
    Started {
        supports_steer: bool,
    },
    OptionsApplied {
        applied: bool,
    },
    ToolApproval {
        mode: String,
    },
    Settings {
        settings: DaemonSettings,
    },
    ProviderProbe {
        probe: ProviderProbe,
        version: Option<String>,
    },
    ComputerPermissions {
        permissions: ComputerPermissions,
    },
    SkillsCatalog {
        catalog: SkillsCatalog,
    },
    TaskState {
        projects: Vec<Project>,
        sessions: Vec<AgentSession>,
        default_cwd: PathBuf,
        projectless_root: Option<PathBuf>,
    },
    TaskStateSaved {
        sessions: Vec<AgentSession>,
    },
    Session {
        session: Option<AgentSession>,
    },
    SessionMessageMatches {
        matches: Vec<SessionMessageMatch>,
    },
    ProviderSessions {
        sessions: Vec<ProviderSessionSummary>,
    },
    ProviderSessionHistory {
        history: ProviderSessionHistory,
    },
    ComposerDrafts {
        drafts: ComposerDrafts,
    },
    BlobStored {
        reference: String,
        path: PathBuf,
    },
    AttachmentStored {
        attachment: StoredAttachment,
    },
    BlobData {
        #[serde(with = "base64_bytes")]
        bytes: Vec<u8>,
    },
    DeerFlowArtifact {
        file: crate::workspace::PublishedFile,
    },
    SessionForked {
        session: AgentSession,
        checkpoint_warning: Option<String>,
    },
    SessionRewound {
        session: AgentSession,
        cleanup_warning: Option<String>,
    },
    Workspace {
        result: WorkspaceResult,
    },
}

#[derive(Clone, Debug, Deserialize, Serialize)]
pub struct RpcError {
    pub message: String,
    #[serde(default, skip_serializing_if = "Option::is_none", deserialize_with = "crate::diagnostic::optional")]
    pub diagnostic: Option<crate::Diagnostic>,
}

impl std::fmt::Display for RpcError {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        match &self.diagnostic {
            Some(diagnostic) => f.write_str(&diagnostic.localized()),
            None => f.write_str(&crate::Diagnostic::localize_legacy(&self.message)),
        }
    }
}

impl std::error::Error for RpcError {}

impl From<anyhow::Error> for RpcError {
    fn from(error: anyhow::Error) -> Self {
        Self {
            message: error.to_string(),
            diagnostic: error.downcast_ref::<crate::Diagnostic>().cloned(),
        }
    }
}

pub(crate) mod base64_bytes {
    use base64::Engine as _;
    use serde::{Deserialize as _, Deserializer, Serializer};

    pub fn serialize<S>(bytes: &[u8], serializer: S) -> Result<S::Ok, S::Error>
    where
        S: Serializer,
    {
        serializer.serialize_str(&base64::engine::general_purpose::STANDARD.encode(bytes))
    }

    pub fn deserialize<'de, D>(deserializer: D) -> Result<Vec<u8>, D::Error>
    where
        D: Deserializer<'de>,
    {
        let encoded = String::deserialize(deserializer)?;
        base64::engine::general_purpose::STANDARD
            .decode(encoded)
            .map_err(serde::de::Error::custom)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn checked_user_input_is_opt_in_for_older_clients() {
        let old = serde_json::json!({"type": "respondUserInput", "requestId": "req", "answers": []});
        let command: Command = serde_json::from_value(old.clone()).unwrap();
        assert!(matches!(command, Command::RespondUserInput { confirm_delivery: false, .. }));
        assert_eq!(serde_json::to_value(command).unwrap(), old);
        let receipt = ResponsePayload::UserInputReceipt { result: crate::model::LocalUserInputResult::Delivered };
        assert_eq!(serde_json::to_value(receipt).unwrap(), serde_json::json!({"type":"userInputReceipt","result":"delivered"}));
    }

    #[test]
    fn replay_pages_round_trip_with_explicit_event_delivery_mode() {
        let epoch = Uuid::from_u128(3);
        let command = Command::ReplayEvents {
            epoch: Some(epoch),
            after_sequence: 7,
            through_sequence: Some(10),
            limit: 256,
        };
        let json = serde_json::to_value(command).unwrap();
        assert_eq!(json["type"], "replayEvents");
        assert_eq!(json["afterSequence"], 7);
        assert_eq!(json["throughSequence"], 10);
        assert!(matches!(
            serde_json::from_value::<Command>(json).unwrap(),
            Command::ReplayEvents {
                after_sequence: 7,
                ..
            }
        ));
        let payload = ResponsePayload::ReplayEvents {
            epoch,
            events: vec![SequencedEvent {
                session_id: Uuid::nil(),
                runtime_id: Uuid::from_u128(1),
                epoch,
                sequence: 8,
                replayable: true,
                event: WireDriverEvent::new("textDelta", serde_json::json!("recovered")),
            }],
            through_sequence: 10,
            next_sequence: 10,
            has_more: false,
        };
        let json = serde_json::to_value(payload).unwrap();
        assert_eq!(json["events"][0]["replayable"], true);
        assert_eq!(json["nextSequence"], 10);
        assert_eq!(json["hasMore"], false);
        assert!(matches!(
            serde_json::from_value::<ResponsePayload>(json).unwrap(),
            ResponsePayload::ReplayEvents {
                next_sequence: 10,
                has_more: false,
                ..
            }
        ));
    }

    #[test]
    fn thinking_mode_is_independent_and_optional_on_the_wire() {
        let legacy = serde_json::json!({"mode":"ask", "model":"fixture", "reasoningEffort":"high", "serviceTier":null, "contextWindow":null});
        let mut options: WireSessionOptions = serde_json::from_value(legacy).unwrap();
        assert!(options.thinking_mode.is_none());
        options.thinking_mode = Some("off".into());
        let value = serde_json::to_value(&options).unwrap();
        assert_eq!(value["thinkingMode"], "off");
        assert_eq!(value["reasoningEffort"], "high");
        let decoded: WireSessionOptions = serde_json::from_value(value).unwrap();
        assert_eq!(decoded.thinking_mode.as_deref(), Some("off"));
    }

    #[test]
    fn binary_payloads_use_base64_json_strings() {
        let payload = ResponsePayload::BlobData {
            bytes: vec![0, 1, 2, 255],
        };
        let json = serde_json::to_value(&payload).unwrap();

        assert_eq!(json["bytes"], "AAEC/w==");
        let ResponsePayload::BlobData { bytes } = serde_json::from_value(json).unwrap() else {
            panic!("unexpected payload variant");
        };
        assert_eq!(bytes, vec![0, 1, 2, 255]);

        let command = Command::WriteTerminal {
            data: vec![0, 1, 2, 255],
        };
        let json = serde_json::to_value(&command).unwrap();
        assert_eq!(json["type"], "writeTerminal");
        assert_eq!(json["data"], "AAEC/w==");
        let Command::WriteTerminal { data } = serde_json::from_value(json).unwrap() else {
            panic!("unexpected command variant");
        };
        assert_eq!(data, vec![0, 1, 2, 255]);
    }

    #[test]
    fn v12_android_media_and_task_commands_remain_separate_from_desktop_previews() {
        use serde_json::json;
        assert_eq!(PROTOCOL_VERSION, 13);
        let task = |action| json!({"type":"deerFlowTasks","command":{
            "requestId":"request","connectionId":"connection","sessionId":"SESSION","action":action
        }});
        for value in [
            json!({"type":"readBlob","reference":"waku-blob:img.png"}),
            json!({"type":"readAttachment","reference":"waku-attachment:file","path":"image.jpg"}),
            task(json!({"kind":"artifactList","rootId":"r","nodeId":"n","limit":32,"cursor":null})),
            task(json!({"kind":"artifactRead","rootId":"r","nodeId":"n","artifactId":"a",
                "offset":0,"limit":65536,"expectedSha256":null})),
            json!({"type":"resolveDeerFlowArtifact","nativeId":"SESSION","assetId":"ARTIFACT"}),
        ] {
            let request: Command = serde_json::from_value(value.clone()).unwrap();
            assert_eq!(serde_json::to_value(request).unwrap(), value);
        }
        assert_eq!(serde_json::to_value(ResponsePayload::BlobData { bytes: vec![1, 2, 3] }).unwrap(),
            json!({"type":"blobData","bytes":"AQID"}));
    }

    #[test]
    fn response_fork_command_uses_stable_camel_case_fields() {
        let json = serde_json::to_value(Command::ForkSessionFromResponse {
            turn_count: 7,
            operation_id: Some(Uuid::new_v4()),
        })
        .unwrap();

        assert_eq!(json["type"], "forkSessionFromResponse");
        assert_eq!(json["turnCount"], 7);
        assert_eq!(PROTOCOL_VERSION, 13);
    }

    #[test]
    fn tool_approval_round_trips_as_a_confirmed_request_response() {
        let command =
            serde_json::to_value(Command::SetToolApproval { mode: "ask".into() }).unwrap();
        assert_eq!(
            command,
            serde_json::json!({"type":"setToolApproval", "mode":"ask"})
        );
        assert!(
            matches!(serde_json::from_value::<Command>(command).unwrap(), Command::SetToolApproval { mode } if mode == "ask")
        );
        let response = serde_json::to_value(ResponsePayload::ToolApproval {
            mode: "full_access".into(),
        })
        .unwrap();
        assert_eq!(
            response,
            serde_json::json!({"type":"toolApproval", "mode":"full_access"})
        );
        assert!(
            matches!(serde_json::from_value::<ResponsePayload>(response).unwrap(), ResponsePayload::ToolApproval { mode } if mode == "full_access")
        );
    }

    #[test]
    fn message_rewind_command_uses_stable_camel_case_fields() {
        let json = serde_json::to_value(Command::RewindSessionToMessage {
            turn_count: 4,
            operation_id: Some(Uuid::new_v4()),
        })
        .unwrap();

        assert_eq!(json["type"], "rewindSessionToMessage");
        assert_eq!(json["turnCount"], 4);
        assert_eq!(PROTOCOL_VERSION, 13);
    }

    #[test]
    fn deerflow_schedule_event_server_message_round_trips() {
        let payload = serde_json::json!({
            "kind": "occurrence_progress",
            "schedule_id": "s1",
            "occurrence_id": "o1",
            "phase": "tool",
            "current_tool": "bash",
            "tool_calls": 2,
        });
        let encoded = serde_json::to_value(ServerMessage::DeerFlowScheduleEvent {
            event: payload.clone(),
        })
        .unwrap();
        assert_eq!(encoded["type"], "deerFlowScheduleEvent");
        assert_eq!(encoded["event"], payload);
        match serde_json::from_value::<ServerMessage>(encoded).unwrap() {
            ServerMessage::DeerFlowScheduleEvent { event } => assert_eq!(event, payload),
            other => panic!("unexpected server message: {other:?}"),
        }
    }

    #[test]
    fn provider_session_commands_use_stable_wire_fields() {
        let list = serde_json::to_value(Command::ListProviderSessions {
            provider: ProviderKind::Codex,
            limit: 250,
        })
        .unwrap();
        assert_eq!(list["type"], "listProviderSessions");
        assert_eq!(list["provider"], "codex");
        assert_eq!(list["limit"], 250);

        let load = serde_json::to_value(Command::LoadProviderSession {
            cursor: ProviderResumeCursor::Codex {
                thread_id: "01900000-0000-7000-8000-000000000001".into(),
            },
            cwd: PathBuf::from("/tmp/project"),
        })
        .unwrap();
        assert_eq!(load["type"], "loadProviderSession");
        assert_eq!(load["cursor"]["provider"], "codex");
        assert_eq!(
            load["cursor"]["threadId"],
            "01900000-0000-7000-8000-000000000001"
        );
        assert_eq!(load["cwd"], "/tmp/project");
    }

    #[test]
    fn handshake_and_replay_field_names_are_stable() {
        let session_id = Uuid::nil();
        let runtime_id = Uuid::from_u128(1);
        let message = ClientMessage::Hello {
            protocol_version: PROTOCOL_VERSION,
            token: "secret".into(),
            client_id: Uuid::from_u128(2),
            resume_from: vec![ReplayCursor {
                session_id,
                runtime_id,
                epoch: Uuid::from_u128(3),
                sequence: 9,
            }],
        };
        let json = serde_json::to_value(message).unwrap();

        assert_eq!(json["type"], "hello");
        assert_eq!(json["protocolVersion"], PROTOCOL_VERSION);
        assert_eq!(json["resumeFrom"][0]["sessionId"], session_id.to_string());
        assert_eq!(json["resumeFrom"][0]["runtimeId"], runtime_id.to_string());
        assert_eq!(
            json["resumeFrom"][0]["epoch"],
            Uuid::from_u128(3).to_string()
        );
        assert!(json.get("protocol_version").is_none());
    }

    #[test]
    fn composer_draft_changes_have_stable_wire_keys() {
        let project_id = Uuid::from_u128(7);
        let command = Command::ApplyComposerDraftChanges {
            changes: vec![ComposerDraftChange {
                target: crate::persistence::ComposerDraftTarget::NewSession { project_id },
                draft: Some(crate::persistence::ComposerDraft {
                    text: "unfinished".into(),
                    attachments: Vec::new(),
                }),
            }],
        };
        let json = serde_json::to_value(command).unwrap();

        assert_eq!(json["type"], "applyComposerDraftChanges");
        assert_eq!(json["changes"][0]["target"]["type"], "newSession");
        assert_eq!(
            json["changes"][0]["target"]["projectId"],
            project_id.to_string()
        );
        assert_eq!(json["changes"][0]["draft"]["text"], "unfinished");
    }
}
