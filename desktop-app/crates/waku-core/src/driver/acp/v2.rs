//! Adapt Waku's turn-oriented client to the ACP v2 Preview wire lifecycle.
use std::collections::{HashMap, HashSet, VecDeque};
use std::fmt::Display;

use agent_client_protocol::schema::{v1, v2};
use agent_client_protocol::{
    AcpAgent, Agent, Channel, Client, ConnectTo, Error, RawJsonRpcMessage as Message,
    RawJsonRpcParams as Params, TransportBatch, TransportBatchEntry, TransportFrame,
};
use futures::channel::mpsc::UnboundedSender;
use futures::{FutureExt, StreamExt};
use serde::{Serialize, de::DeserializeOwned};
use serde_json::{Value, json};
use v1::{Notification, Request, RequestId, Response};

#[path = "v2_messages.rs"]
mod messages;
#[path = "v2_meta.rs"]
mod metadata;
use messages::{Projection, Replay, Transcript};

type Tx = UnboundedSender<TransportFrame>;
type Result<T> = agent_client_protocol::Result<T>;

pub(crate) struct DesktopAgent<A = AcpAgent>(A);

impl<A> DesktopAgent<A> {
    pub(crate) fn new(agent: A) -> Self {
        Self(agent)
    }
}

impl<A: ConnectTo<Client>> ConnectTo<Client> for DesktopAgent<A> {
    async fn connect_to(self, client: impl ConnectTo<Agent>) -> Result<()> {
        let (client, client_task) = client.into_channel_and_future();
        let (agent, agent_task) = self.0.into_channel_and_future();
        futures::try_join!(relay(client, agent), client_task, agent_task)?;
        Ok(())
    }
}

async fn relay(mut client: Channel, mut agent: Channel) -> Result<()> {
    let mut state = WireState::default();
    loop {
        futures::select! {
            frame = client.rx.next().fuse() => match frame {
                Some(frame) => state.outgoing(frame, &agent.tx, &client.tx)?,
                None => break,
            },
            frame = agent.rx.next().fuse() => match frame {
                Some(frame) => state.incoming(frame, &agent.tx, &client.tx)?,
                None => return Ok(()),
            },
        }
    }
    // Half-close the process input after forwarding all client requests. Its final replies
    // still belong to a client that stopped writing but is waiting for output.
    agent.tx.close_channel();
    while let Some(frame) = agent.rx.next().await {
        if !client.tx.is_closed() {
            state.incoming(frame, &agent.tx, &client.tx)?;
        }
    }
    Ok(())
}

fn send(tx: &Tx, message: Message) -> Result<()> {
    tx.unbounded_send(TransportFrame::Single(message))
        .map_err(Error::into_internal_error)
}

fn answer(tx: &Tx, id: RequestId, result: Result<Value>) -> Result<()> {
    send(tx, Message::Response(Response::new(id, result)))
}

fn invalid(error: impl Display) -> Error {
    Error::invalid_params().data(error.to_string())
}

fn convert<From, To>(value: Value) -> Result<Value>
where
    From: DeserializeOwned,
    To: TryFrom<From> + Serialize,
    To::Error: Display,
{
    let from: From = serde_json::from_value(value).map_err(invalid)?;
    serde_json::to_value(To::try_from(from).map_err(invalid)?).map_err(invalid)
}

fn params(value: Option<Params>) -> Value {
    value.map(Params::into_value).unwrap_or_default()
}

fn strip_local_projection(message: &mut Message) {
    if let Message::Notification(n) = message
        && n.method.as_ref() == "session/update"
        && let Some(Params::Object(params)) = &mut n.params
        && let Some(meta) = params.get_mut("_meta").and_then(Value::as_object_mut)
    {
        meta.remove("_wakuMessageReplace");
        meta.remove("_wakuMessageLegacyDelta");
    }
}

#[derive(Default, PartialEq)]
enum Version {
    #[default]
    Negotiating,
    V1,
    V2,
}

enum Pending {
    Initialize {
        original: Request<Params>,
        retry: bool,
    },
    Setup,
    Resume(Option<String>),
    Config,
    List,
    Prompt(String),
    Close(String),
}

#[derive(Default)]
struct WireState {
    version: Version,
    requests: HashMap<RequestId, Pending>,
    permissions: HashSet<RequestId>,
    turns: HashMap<String, Turns>,
    replays: HashMap<String, Replay>,
    transcripts: HashMap<String, Transcript>,
}

#[derive(Default)]
struct Turns {
    activity: Option<String>,
    external_activity: bool,
    cancelling: bool,
    // Only needed when an insertion echo races its RPC acceptance.
    echoes: HashMap<String, Option<Result<Value>>>,
    pending: VecDeque<Turn>,
}

struct Turn {
    id: RequestId,
    accepted: bool,
    after_cancel: bool,
    passed_cancel: bool,
    started_from_idle: bool,
    // An agent may notify idle before its acceptance response reaches the client.
    finished: Option<Result<Value>>,
}

impl WireState {
    fn outgoing(&mut self, frame: TransportFrame, agent: &Tx, client: &Tx) -> Result<()> {
        if self.version == Version::V1 {
            return agent
                .unbounded_send(frame)
                .map_err(Error::into_internal_error);
        }
        let mut message = match frame {
            TransportFrame::Single(Message::Notification(notification))
                if notification.method.as_ref() == "session/cancel" =>
            {
                if let Some(Params::Object(fields)) = &notification.params
                    && let Some(turns) = fields
                        .get("sessionId")
                        .and_then(Value::as_str)
                        .and_then(|s| self.turns.get_mut(s))
                {
                    turns.cancelling = turns.active() || !turns.pending.is_empty();
                }
                Message::Notification(notification)
            }
            TransportFrame::Single(Message::Request(request)) => {
                let id = request.id.clone();
                match self.request(request) {
                    Ok(request) => Message::Request(request),
                    Err(error) => return answer(client, id, Err(error)),
                }
            }
            TransportFrame::Single(Message::Response(Response::Result { id, result }))
                if self.permissions.remove(&id) =>
            {
                let result =
                    convert::<v1::RequestPermissionResponse, v2::RequestPermissionResponse>(result);
                Message::Response(Response::new(id, result))
            }
            TransportFrame::Single(Message::Response(Response::Error { id, error })) => {
                self.permissions.remove(&id);
                return answer(agent, id, Err(error));
            }
            TransportFrame::Single(message) => message,
            other => {
                return agent
                    .unbounded_send(other)
                    .map_err(Error::into_internal_error);
            }
        };
        metadata::to_wire(&mut message);
        send(agent, message)
    }

    fn request(&mut self, mut request: Request<Params>) -> Result<Request<Params>> {
        if request.method.as_ref() == "initialize" {
            let original = request.clone();
            let value = params(request.params.take());
            let mut offer = convert::<v1::InitializeRequest, v2::InitializeRequest>(value.clone())?;
            offer["protocolVersion"] = json!(2);
            // A v1 peer may select its supported version immediately and reject a second
            // initialize. Include its capability and identity spellings in that same offer.
            for key in ["clientCapabilities", "clientInfo"] {
                if let Some(field) = value.get(key) {
                    offer[key] = field.clone()
                }
            }
            request.params = Params::from_value(offer)?;
            self.requests.insert(
                request.id.clone(),
                Pending::Initialize {
                    original,
                    retry: false,
                },
            );
            return Ok(request);
        }
        let value = params(request.params.take());
        let (pending, converted) = match request.method.as_ref() {
            "session/new" => (
                Pending::Setup,
                convert::<v1::NewSessionRequest, v2::NewSessionRequest>(value)?,
            ),
            "session/load" => {
                request.method = "session/resume".into();
                let value = convert::<v1::LoadSessionRequest, v2::ResumeSessionRequest>(value)?;
                let session = value["sessionId"]
                    .as_str()
                    .ok_or_else(Error::invalid_params)?
                    .to_owned();
                if self.replays.contains_key(&session) {
                    return Err(invalid("a replay is already in progress for this session"));
                }
                self.replays.insert(session.clone(), Replay::default());
                (Pending::Resume(Some(session)), value)
            }
            "session/resume" => (
                Pending::Resume(None),
                convert::<v1::ResumeSessionRequest, v2::ResumeSessionRequest>(value)?,
            ),
            "session/set_config_option" => (
                Pending::Config,
                convert::<v1::SetSessionConfigOptionRequest, v2::SetSessionConfigOptionRequest>(
                    value,
                )?,
            ),
            "session/list" => (
                Pending::List,
                convert::<v1::ListSessionsRequest, v2::ListSessionsRequest>(value)?,
            ),
            "session/prompt" => {
                let mut value = convert::<v1::PromptRequest, v2::PromptRequest>(value)?;
                let session = value["sessionId"]
                    .as_str()
                    .ok_or_else(Error::invalid_params)?
                    .to_owned();
                value["idempotencyKey"] = json!(uuid::Uuid::new_v4());
                let turns = self.turns.entry(session.clone()).or_default();
                turns.pending.push_back(Turn {
                    id: request.id.clone(),
                    accepted: false,
                    after_cancel: turns.cancelling && (turns.active() || !turns.pending.is_empty()),
                    passed_cancel: false,
                    started_from_idle: !turns.active() && turns.pending.is_empty(),
                    finished: None,
                });
                (Pending::Prompt(session), value)
            }
            "session/close" | "session/delete" => (
                Pending::Close(value["sessionId"].as_str().unwrap_or_default().into()),
                value,
            ),
            _ => {
                request.params = Params::from_value(value)?;
                return Ok(request);
            }
        };
        request.params = Params::from_value(converted)?;
        self.requests.insert(request.id.clone(), pending);
        Ok(request)
    }

    fn incoming(&mut self, mut frame: TransportFrame, agent: &Tx, client: &Tx) -> Result<()> {
        if let TransportFrame::Single(message) = &mut frame {
            strip_local_projection(message)
        }
        if matches!(&frame, TransportFrame::Single(Message::Notification(n)) if n.method.as_ref() == "_waku/foreground")
        {
            return Ok(());
        }
        if let TransportFrame::Batch(mut batch) = frame {
            if self.version != Version::V1 {
                return answer(agent, RequestId::Null, Err(Error::invalid_request()));
            }
            for entry in batch.entries_mut() {
                if let TransportBatchEntry::Message(message) = entry {
                    strip_local_projection(message)
                }
            }
            let allowed = batch.into_entries().filter(|entry| !matches!(entry,
                TransportBatchEntry::Message(Message::Notification(n)) if n.method.as_ref() == "_waku/foreground"));
            if let Some(batch) = TransportBatch::from_entries(allowed) {
                client
                    .unbounded_send(TransportFrame::Batch(batch))
                    .map_err(Error::into_internal_error)?;
            }
            return Ok(());
        }
        if self.version == Version::V1 {
            return client
                .unbounded_send(frame)
                .map_err(Error::into_internal_error);
        }
        if let TransportFrame::Single(message) = &mut frame {
            metadata::from_wire(message);
        }
        match frame {
            TransportFrame::Single(Message::Response(response)) => {
                let (id, result) = match response {
                    Response::Result { id, result } => (id, Ok(result)),
                    Response::Error { id, error } => (id, Err(error)),
                };
                self.response(id, result, agent, client)
            }
            TransportFrame::Single(Message::Notification(notification))
                if notification.method.as_ref() == "session/update" =>
            {
                self.update(params(notification.params), client)
            }
            TransportFrame::Single(Message::Request(mut request))
                if request.method.as_ref() == "session/request_permission" =>
            {
                let value = params(request.params.take());
                let value = match permission(value, &request.id) {
                    Ok(value) => value,
                    Err(error) => return answer(agent, request.id, Err(error)),
                };
                request.params = Params::from_value(value)?;
                self.permissions.insert(request.id.clone());
                send(client, Message::Request(request))
            }
            other => client
                .unbounded_send(other)
                .map_err(Error::into_internal_error),
        }
    }

    fn response(
        &mut self,
        id: RequestId,
        result: Result<Value>,
        agent: &Tx,
        client: &Tx,
    ) -> Result<()> {
        let Some(pending) = self.requests.remove(&id) else {
            return answer(client, id, result);
        };
        let result = match pending {
            Pending::Initialize { original, retry } => {
                let version = result
                    .as_ref()
                    .ok()
                    .and_then(|v| v["protocolVersion"].as_u64());
                let legacy_error = result
                    .as_ref()
                    .is_err_and(|e| matches!(i32::from(e.code), -32022 | -32602));
                if !retry && legacy_error {
                    self.requests.insert(
                        id,
                        Pending::Initialize {
                            original: original.clone(),
                            retry: true,
                        },
                    );
                    return send(agent, Message::Request(original));
                }
                match version {
                    Some(1) => {
                        self.version = Version::V1;
                        result
                    }
                    Some(2) if !retry => {
                        self.version = Version::V2;
                        result.and_then(|v| {
                            let mut v =
                                convert::<v2::InitializeResponse, v1::InitializeResponse>(v)?;
                            v["protocolVersion"] = json!(1);
                            Ok(v)
                        })
                    }
                    _ => result.and_then(|_| {
                        Err(invalid(
                            "unexpected ACP protocolVersion in initialize response",
                        ))
                    }),
                }
            }
            Pending::Setup => {
                result.and_then(convert::<v2::NewSessionResponse, v1::NewSessionResponse>)
            }
            Pending::Resume(replay) => {
                if let Some(session) = replay
                    && self.replays.remove(&session).is_some()
                    && result.is_ok()
                {
                    return answer(
                        client,
                        id,
                        Err(invalid("session/resume finished without replay_complete")),
                    );
                }
                result.and_then(convert::<v2::ResumeSessionResponse, v1::ResumeSessionResponse>)
            }
            Pending::Config => result.and_then(
                convert::<v2::SetSessionConfigOptionResponse, v1::SetSessionConfigOptionResponse>,
            ),
            Pending::List => {
                result.and_then(convert::<v2::ListSessionsResponse, v1::ListSessionsResponse>)
            }
            Pending::Close(session) => {
                if result.is_ok() {
                    self.replays.remove(&session);
                    self.transcripts.remove(&session);
                }
                if result.is_ok()
                    && let Some(turns) = self.turns.remove(&session)
                {
                    for turn in turns.pending {
                        self.requests.remove(&turn.id);
                        answer(client, turn.id, Err(Error::request_cancelled()))?;
                    }
                }
                result
            }
            Pending::Prompt(session) => {
                let turns = self.turns.get_mut(&session).expect("registered prompt");
                let index = turns
                    .pending
                    .iter()
                    .position(|t| t.id == id)
                    .expect("pending acceptance");
                let accepted = result.and_then(|v| {
                    v["messageId"]
                        .as_str()
                        .filter(|s| !s.is_empty())
                        .map(str::to_owned)
                        .ok_or_else(|| invalid("missing messageId in session/prompt response"))
                });
                match accepted {
                    Ok(message_id) => {
                        let echoed = turns.echoes.remove(&message_id).flatten();
                        let turn = &mut turns.pending[index];
                        turn.accepted = true;
                        // Its echo may have arrived while the previous work was cancelling.
                        // An eventual ACK still belongs to the later submission.
                        let echoed = echoed.filter(|outcome| {
                            !turn.passed_cancel
                                || !outcome
                                    .as_ref()
                                    .is_ok_and(|value| value["stopReason"] == "cancelled")
                        });
                        let Some(finished) = turn.finished.take().or(echoed) else {
                            return Ok(());
                        };
                        turns.pending.remove(index);
                        finished
                    }
                    Err(error) => {
                        turns.pending.remove(index);
                        if !turns.active() && turns.pending.is_empty() {
                            turns.cancelling = false;
                        }
                        Err(error)
                    }
                }
            }
        };
        answer(client, id, result)
    }

    fn update(&mut self, value: Value, client: &Tx) -> Result<()> {
        let session = value["sessionId"]
            .as_str()
            .ok_or_else(Error::invalid_params)?;
        if value["update"]["sessionUpdate"] == "replay_complete" {
            if let Some(replay) = self.replays.remove(session) {
                self.transcripts.remove(session);
                for value in replay.updates {
                    self.display(value, client, true)?;
                }
                if let Some(state) = replay.latest_state {
                    self.display(state, client, false)?;
                }
            }
            return Ok(());
        }
        if let Some(replay) = self.replays.get_mut(session) {
            if value["update"]["sessionUpdate"] == "state_update" {
                if self.turns.get(session).is_some_and(|t| !t.pending.is_empty()) {
                    self.turns
                        .entry(session.to_owned())
                        .or_default()
                        .observe(&value, client)?;
                } else {
                    replay.latest_state = Some(value);
                }
            } else {
                replay.push(value)?;
            }
            return Ok(());
        }
        self.display(value, client, false)
    }

    fn display(&mut self, mut value: Value, client: &Tx, replay: bool) -> Result<()> {
        let update = &value["update"];
        let session = value["sessionId"]
            .as_str()
            .ok_or_else(Error::invalid_params)?
            .to_owned();
        if update["sessionUpdate"] == "state_update" {
            let turns = self.turns.entry(session).or_default();
            turns.observe(&value, client)?;
            return Ok(());
        }
        let mut turns = self.turns.get_mut(&session);
        if !replay
            && let Some(turns) = turns.as_deref_mut()
            && matches!(
                update["sessionUpdate"].as_str(),
                Some("user_message" | "user_message_chunk")
            )
            && turns.pending.iter().any(|turn| !turn.accepted)
            && let Some(id) = update["messageId"].as_str()
        {
            turns.echoes.entry(id.to_owned()).or_insert(None);
        }
        let projection = self
            .transcripts
            .entry(session)
            .or_default()
            .apply(&mut value);
        if projection == Projection::Skip {
            return Ok(());
        }
        let keyed = matches!(
            value["update"]["sessionUpdate"].as_str(),
            Some("agent_message" | "agent_message_chunk" | "agent_thought" | "agent_thought_chunk")
        );
        let update: v2::UpdateSessionNotification =
            serde_json::from_value(value).map_err(invalid)?;
        // Unknown future variants, replay markers, or updates without a displayable v1 payload
        // need no UI event. They must not interrupt the rest of a live session.
        if let Ok(notifications) = Vec::<v1::SessionNotification>::try_from(update) {
            for (index, notification) in notifications.into_iter().enumerate() {
                let mut value = serde_json::to_value(notification).map_err(invalid)?;
                if keyed {
                    value["_meta"]["_wakuMessageReplace"] = json!(
                        index == 0
                            && matches!(projection, Projection::Replace | Projection::Snapshot)
                    );
                    value["_meta"]["_wakuMessageLegacyDelta"] =
                        json!(projection != Projection::Replace);
                }
                send(
                    client,
                    Message::Notification(Notification {
                        method: "session/update".into(),
                        params: Params::from_value(value)?,
                    }),
                )?;
            }
        }
        Ok(())
    }
}

impl Turns {
    fn active(&self) -> bool {
        matches!(
            self.activity.as_deref(),
            Some("running" | "requires_action")
        )
    }

    fn observe(&mut self, value: &Value, client: &Tx) -> Result<()> {
        let update = &value["update"];
        let Some(state) = update["state"].as_str() else {
            return Ok(());
        };
        if self.activity.as_deref() == Some(state) {
            return Ok(());
        }
        let was_active = self.active();
        self.activity = Some(state.to_owned());
        if self.external_activity || (self.pending.is_empty() && self.active()) {
            send(
                client,
                Message::Notification(Notification {
                    method: "_waku/foreground".into(),
                    params: Params::from_value(value.clone())?,
                }),
            )?;
            self.external_activity = self.active();
        }
        if state != "idle" || !was_active {
            return Ok(());
        }
        let reason = update["stopReason"].as_str();
        self.cancelling = false;
        let result =
            foreground_result(update).and_then(|v| serde_json::to_value(v).map_err(invalid));
        for finished in self.echoes.values_mut() {
            finished.get_or_insert_with(|| result.clone());
        }
        let mut waiting = VecDeque::new();
        for mut turn in self.pending.drain(..) {
            // A new prompt can be inserted before the previous cancellation completes.
            if turn.after_cancel {
                turn.after_cancel = false;
                if reason == Some("cancelled") {
                    turn.passed_cancel = true;
                }
                turn.started_from_idle = true;
            } else if turn.accepted {
                answer(client, turn.id, result.clone())?;
                continue;
            } else if turn.started_from_idle {
                turn.finished.get_or_insert_with(|| result.clone());
            }
            waiting.push_back(turn);
        }
        self.pending = waiting;
        if self.pending.iter().all(|t| t.accepted) {
            self.echoes.clear()
        }
        Ok(())
    }
}

pub(super) fn foreground_result(update: &Value) -> Result<v1::PromptResponse> {
    let reason = match update["stopReason"].as_str() {
        Some("error") => {
            return Err(serde_json::from_value::<Error>(update["error"].clone())
                .unwrap_or_else(|_| Error::internal_error().data("agent stopped with an error")));
        }
        Some(value @ ("max_tokens" | "max_turn_requests" | "refusal" | "cancelled")) => value,
        _ => "end_turn",
    };
    let mut response = json!({"stopReason": reason});
    for key in ["usage", "_meta"] {
        if let Some(value) = update.get(key) {
            response[key] = value.clone()
        }
    }
    serde_json::from_value(response).map_err(invalid)
}

fn permission(mut value: Value, id: &RequestId) -> Result<Value> {
    // v2 allows a stand-alone title/description or a command subject. Present those to the
    // existing approval UI too, keeping the choices and their wire identifiers unchanged.
    let mut tool = value
        .pointer("/subject/toolCall")
        .cloned()
        .unwrap_or_else(|| {
            json!({
                "toolCallId": format!("permission-{id}"), "kind": "other"
            })
        });
    if tool.get("content").is_some_and(Value::is_null) {
        tool["content"] = json!([]);
    }
    if tool.get("locations").is_some_and(Value::is_null) {
        tool["locations"] = json!([]);
    }
    if let Some(fields) = tool.as_object_mut() {
        fields.retain(|_, v| !v.is_null());
    }
    let title = value["title"].as_str().ok_or_else(Error::invalid_params)?;
    tool["title"] = json!(title);
    let mut detail = Vec::new();
    if value.pointer("/subject/type") == Some(&json!("command")) {
        tool["kind"] = json!("execute");
        tool["rawInput"] = value["subject"].clone();
        let cwd = value["subject"]["cwd"]
            .as_str()
            .ok_or_else(Error::invalid_params)?;
        let command = value["subject"]["command"]
            .as_str()
            .ok_or_else(Error::invalid_params)?;
        detail.push(format!("{cwd}\n{command}"));
        if let Some(tool_id) = value["subject"]["toolCallId"].as_str() {
            tool["toolCallId"] = json!(tool_id)
        }
    }
    if let Some(description) = value["description"].as_str() {
        detail.push(description.to_owned())
    }
    if !detail.is_empty() {
        let mut content = tool["content"].as_array().cloned().unwrap_or_default();
        content.insert(
            0,
            json!({"type":"content","content":{"type":"text","text":detail.join("\n")}}),
        );
        tool["content"] = Value::Array(content);
    }
    let object = value.as_object_mut().ok_or_else(Error::invalid_params)?;
    object.remove("description");
    if object.get("_meta").is_some_and(Value::is_null) {
        object.remove("_meta");
    }
    object.insert(
        "subject".into(),
        json!({"type":"tool_call","toolCall":tool}),
    );
    convert::<v2::RequestPermissionRequest, v1::RequestPermissionRequest>(value)
}

#[cfg(test)]
#[path = "v2_tests.rs"]
mod tests;
