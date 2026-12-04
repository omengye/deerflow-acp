use std::collections::{HashMap, HashSet, VecDeque};
use std::io::{self, Write};

use agent_client_protocol::schema::v1::{RequestId, Response};
use agent_client_protocol::{Error, RawJsonRpcMessage, RawJsonRpcParams, TransportFrame};
use futures::channel::mpsc::UnboundedSender;
use serde_json::{Map, Value};

type Tx = UnboundedSender<TransportFrame>;

pub(super) fn send(tx: &Tx, frame: TransportFrame) -> Result<(), Error> {
    tx.unbounded_send(frame).map_err(Error::into_internal_error)
}

fn send_client(client: &Tx, mut frame: TransportFrame) -> Result<(), Error> {
    super::extensions::wire_metadata(&mut frame, true);
    send(client, frame)
}

// Account IO bytes plus per-frame overhead for both held updates and queued resumes.
// Disconnecting on overflow leaves the client free to resume from its durable history.
const BUFFER_LIMIT: usize = 64 * 1024 * 1024;

struct Size(usize);
impl Write for Size {
    fn write(&mut self, bytes: &[u8]) -> io::Result<usize> {
        self.0 += bytes.len();
        Ok(bytes.len())
    }
    fn flush(&mut self) -> io::Result<()> {
        Ok(())
    }
}

struct Buffered {
    frame: TransportFrame,
    cost: usize,
    sequence: Option<u64>,
}

impl Buffered {
    fn charge(
        frame: TransportFrame,
        sequence: Option<u64>,
        used: &mut usize,
    ) -> Result<Self, Error> {
        let mut cost = Size(256);
        if let TransportFrame::Single(message) = &frame {
            serde_json::to_writer(&mut cost, message).map_err(Error::into_internal_error)?;
        }
        if cost.0 > BUFFER_LIMIT.saturating_sub(*used) {
            return Err(Error::internal_error().data("ACP replay buffer limit exceeded"));
        }
        *used += cost.0;
        Ok(Self {
            frame,
            cost: cost.0,
            sequence,
        })
    }
}

#[derive(Default)]
struct Resume {
    replaying: bool,
    initialized: HashSet<(&'static str, String)>,
    entity_bytes: usize,
    held: Vec<Buffered>,
    waiting: VecDeque<Buffered>,
}

#[derive(Default)]
pub(super) struct Replays {
    sessions: HashMap<String, Resume>,
    requests: HashMap<RequestId, String>,
    close_requests: HashMap<RequestId, String>,
    // A committed event may already be in replay before its live notification is read.
    through: HashMap<String, u64>,
    used: usize,
}

impl Replays {
    pub(super) fn end_input(&mut self, client: &Tx) -> Result<(), Error> {
        // The SDK only knows about requests already forwarded. Answer the queued
        // resumes before dropping its input channel, then drain its final output.
        for resume in self.sessions.values_mut() {
            for queued in resume.waiting.drain(..) {
                self.used -= queued.cost;
                if let TransportFrame::Single(RawJsonRpcMessage::Request(request)) = queued.frame {
                    send_client(
                        client,
                        TransportFrame::Single(RawJsonRpcMessage::Response(Response::Error {
                            id: request.id,
                            error: Error::request_cancelled(),
                        })),
                    )?;
                }
            }
        }
        Ok(())
    }

    pub(super) fn incoming(&mut self, frame: TransportFrame, agent: &Tx) -> Result<(), Error> {
        if let TransportFrame::Single(RawJsonRpcMessage::Request(request)) = &frame
            && let Some(RawJsonRpcParams::Object(params)) = &request.params
            && let Some(id) = params.get("sessionId").and_then(Value::as_str)
        {
            match request.method.as_ref() {
                "session/resume" | "session/close" | "session/delete" => {
                    let id = id.to_owned();
                    if let Some(active) = self.sessions.get_mut(&id) {
                        active
                            .waiting
                            .push_back(Buffered::charge(frame, None, &mut self.used)?);
                        return Ok(());
                    }
                    let is_close =
                        matches!(request.method.as_ref(), "session/close" | "session/delete");
                    let replaying = !is_close
                        && params
                            .get("replayFrom")
                            .and_then(|v| v.get("type"))
                            .and_then(Value::as_str)
                            == Some("start");
                    if is_close {
                        self.close_requests.insert(request.id.clone(), id.clone());
                    }
                    self.requests.insert(request.id.clone(), id.clone());
                    self.sessions.insert(
                        id,
                        Resume {
                            replaying,
                            ..Default::default()
                        },
                    );
                }
                _ => {}
            }
        }
        send(agent, frame)
    }

    pub(super) fn outgoing(
        &mut self,
        mut frame: TransportFrame,
        client: &Tx,
        agent: Option<&Tx>,
    ) -> Result<(), Error> {
        let TransportFrame::Single(message) = &mut frame else {
            return send_client(client, frame);
        };
        let (method, params) = match message {
            RawJsonRpcMessage::Response(response) => {
                let (id, success) = match response {
                    Response::Result { id, .. } => (id, true),
                    Response::Error { id, .. } => (id, false),
                };
                if let Some(session) = self.close_requests.remove(id)
                    && success
                {
                    self.through.remove(&session);
                }
                let finished = self.requests.remove(id);
                send_client(client, frame)?;
                if let Some(id) = finished {
                    let mut resume = self.sessions.remove(&id).expect("tracked resume");
                    self.used -= resume.entity_bytes;
                    // Failure before the marker: the stream stays live and no new cutoff applies.
                    self.flush(&mut resume.held, &id, client)?;
                    if let Some(agent) = agent
                        && let Some(next) = resume.waiting.pop_front()
                    {
                        self.used -= next.cost;
                        self.incoming(next.frame, agent)?;
                        self.sessions.get_mut(&id).expect("queued resume").waiting = resume.waiting;
                    }
                }
                return Ok(());
            }
            RawJsonRpcMessage::Request(r) => (r.method.as_ref(), &mut r.params),
            RawJsonRpcMessage::Notification(n) => (n.method.as_ref(), &mut n.params),
        };
        let Some(RawJsonRpcParams::Object(params)) = params else {
            return send_client(client, frame);
        };
        if method == "$/cancel_request" {
            // Its permission request can still be behind the replay fence.
            let id = params
                .get("requestId")
                .and_then(|id| serde_json::from_value::<RequestId>(id.clone()).ok());
            if let Some(resume) = self.sessions.values_mut().find(|resume| resume.held.iter().any(|held|
                matches!(&held.frame, TransportFrame::Single(RawJsonRpcMessage::Request(request)) if Some(&request.id) == id.as_ref()))) {
                resume.held.push(Buffered::charge(frame, None, &mut self.used)?);
                return Ok(());
            }
            return send_client(client, frame);
        }
        let Some(id) = params
            .get("sessionId")
            .and_then(Value::as_str)
            .map(str::to_owned)
        else {
            return send_client(client, frame);
        };
        let mut sequence = None;
        if method == "session/update" {
            let (history, seq, through) = take_replay_metadata(params);
            sequence = seq;
            if history {
                if let Some(resume) = self.sessions.get_mut(&id)
                    && let Some(update) = params.get("update")
                    && let Some(reset) = resume.initialize_chunks(&id, update, &mut self.used)?
                {
                    send_client(client, reset)?;
                }
                return send_client(client, frame);
            }
            if params
                .get("update")
                .and_then(|u| u.get("sessionUpdate"))
                .and_then(Value::as_str)
                == Some("replay_complete")
            {
                if let Some(cutoff) = through {
                    self.through.insert(id.clone(), cutoff);
                }
                send_client(client, frame)?;
                if let Some(resume) = self.sessions.get_mut(&id) {
                    resume.replaying = false;
                    let mut held = std::mem::take(&mut resume.held);
                    self.flush(&mut held, &id, client)?;
                }
                return Ok(());
            }
            if already_replayed(sequence, self.through.get(&id)) {
                return Ok(());
            }
        }
        if let Some(resume) = self.sessions.get_mut(&id).filter(|s| s.replaying) {
            resume
                .held
                .push(Buffered::charge(frame, sequence, &mut self.used)?);
            return Ok(());
        }
        send_client(client, frame)
    }

    fn flush(&mut self, held: &mut Vec<Buffered>, session: &str, client: &Tx) -> Result<(), Error> {
        for event in held.drain(..) {
            self.used -= event.cost;
            if !already_replayed(event.sequence, self.through.get(session)) {
                send_client(client, event.frame)?;
            }
        }
        Ok(())
    }
}

impl Resume {
    /// A client can retain the same entity across reconnects. Reset the chunked field
    /// exactly once per replay before appending to it, unless a full value arrived first.
    fn initialize_chunks(
        &mut self,
        session: &str,
        update: &Value,
        used: &mut usize,
    ) -> Result<Option<TransportFrame>, Error> {
        let Some(kind) = update.get("sessionUpdate").and_then(Value::as_str) else {
            return Ok(None);
        };
        let (whole, id_field, field) = match kind {
            "user_message_chunk" | "user_message" => ("user_message", "messageId", "content"),
            "agent_message_chunk" | "agent_message" => ("agent_message", "messageId", "content"),
            "agent_thought_chunk" | "agent_thought" => ("agent_thought", "messageId", "content"),
            "session_message_chunk" | "session_message" => {
                ("session_message", "messageId", "content")
            }
            "tool_call_content_chunk" | "tool_call_update" => {
                ("tool_call_update", "toolCallId", "content")
            }
            "terminal_output_chunk" | "terminal_update" => {
                ("terminal_update", "terminalId", "output")
            }
            "compaction_summary_chunk" | "compaction_update" => {
                ("compaction_update", "compactionId", "summary")
            }
            _ => return Ok(None),
        };
        let Some(id) = update.get(id_field).and_then(Value::as_str) else {
            return Ok(None);
        };
        if kind == whole {
            if update.get(field).is_some_and(|v| {
                if field == "output" {
                    v.is_object()
                } else {
                    v.is_array()
                }
            }) {
                self.remember_entity(whole, id, used)?;
            }
            return Ok(None);
        }
        if !self.remember_entity(whole, id, used)? {
            return Ok(None);
        }
        let empty = if field == "output" {
            serde_json::json!({"data": ""})
        } else {
            serde_json::json!([])
        };
        let message = serde_json::json!({"jsonrpc":"2.0","method":"session/update","params":{
            "sessionId": session, "update":{"sessionUpdate": whole, id_field: id, field: empty, "_meta":null}
        }});
        Ok(Some(TransportFrame::Single(
            serde_json::from_value(message).map_err(Error::into_internal_error)?,
        )))
    }

    fn remember_entity(
        &mut self,
        kind: &'static str,
        id: &str,
        used: &mut usize,
    ) -> Result<bool, Error> {
        if !self.initialized.insert((kind, id.to_owned())) {
            return Ok(false);
        }
        let cost = 128 + id.len();
        if cost > BUFFER_LIMIT.saturating_sub(*used) {
            return Err(Error::internal_error().data("ACP replay entity limit exceeded"));
        }
        self.entity_bytes += cost;
        *used += cost;
        Ok(true)
    }
}

fn already_replayed(sequence: Option<u64>, through: Option<&u64>) -> bool {
    sequence
        .zip(through)
        .is_some_and(|(seq, cutoff)| seq > 0 && seq <= *cutoff)
}

// The sequencing envelope is private to the daemon/Bridge connection.
fn take_replay_metadata(params: &mut Map<String, Value>) -> (bool, Option<u64>, Option<u64>) {
    let Some(meta) = params.get_mut("_meta").and_then(Value::as_object_mut) else {
        return (false, None, None);
    };
    let Some(fields) = meta.get_mut("deerflow").and_then(Value::as_object_mut) else {
        return (false, None, None);
    };
    let history = fields
        .remove("replay")
        .and_then(|v| v.as_bool())
        .unwrap_or(false);
    let sequence = fields.remove("sequence").and_then(|v| v.as_u64());
    let through = fields.remove("replayThrough").and_then(|v| v.as_u64());
    if fields.is_empty() {
        meta.remove("deerflow");
    }
    if meta.is_empty() {
        params.remove("_meta");
    }
    (history, sequence, through)
}

#[cfg(test)]
mod tests {
    use super::*;
    use futures::channel::mpsc::{UnboundedReceiver, unbounded};
    use serde_json::json;

    fn frame(value: Value) -> TransportFrame {
        TransportFrame::Single(serde_json::from_value(value).unwrap())
    }

    fn resume(id: i64) -> TransportFrame {
        frame(
            json!({"jsonrpc":"2.0","method":"session/resume","id":id,"params":{
                "sessionId":"s", "cwd":"/", "replayFrom":{"type":"start"}
            }}),
        )
    }

    fn update(session: &str, kind: &str, private: Value) -> TransportFrame {
        frame(json!({"jsonrpc":"2.0","method":"session/update","params":{
            "sessionId":session, "update":{"sessionUpdate":kind},
            "_meta":{"deerflow":private, "example.com":true}
        }}))
    }

    fn take(rx: &mut UnboundedReceiver<TransportFrame>) -> Value {
        let TransportFrame::Single(message) = rx.try_recv().unwrap() else {
            panic!("single message expected")
        };
        serde_json::to_value(message).unwrap()
    }

    #[test]
    fn replay_separates_retained_output_and_live_updates_for_each_session() {
        let mut fence = Replays::default();
        let (to_agent, mut agent) = unbounded();
        let (to_client, mut client) = unbounded();
        fence.incoming(resume(1), &to_agent).unwrap();
        assert_eq!(take(&mut agent)["id"], 1);
        for event in [
            update("s", "agent_message_chunk", json!({"sequence":4})),
            update("s", "usage_update", json!({})),
            update("s", "agent_message_chunk", json!({"sequence":8})),
            update("other", "state_update", json!({})),
            update(
                "s",
                "agent_message_chunk",
                json!({"replay":true,"sequence":4}),
            ),
        ] {
            fence.outgoing(event, &to_client, Some(&to_agent)).unwrap();
        }
        assert_eq!(take(&mut client)["params"]["sessionId"], "other");
        let history = take(&mut client);
        assert_eq!(history["params"]["_meta"], json!({"example.com":true}));
        assert!(client.try_recv().is_err());

        fence
            .outgoing(
                update("s", "replay_complete", json!({"replayThrough":5})),
                &to_client,
                Some(&to_agent),
            )
            .unwrap();
        for kind in ["replay_complete", "usage_update", "agent_message_chunk"] {
            let event = take(&mut client);
            assert_eq!(event["params"]["update"]["sessionUpdate"], kind);
            assert_eq!(event["params"]["_meta"], json!({"example.com":true}));
        }
        fence
            .outgoing(
                update("s", "user_message", json!({"sequence":5})),
                &to_client,
                Some(&to_agent),
            )
            .unwrap();
        assert!(
            client.try_recv().is_err(),
            "late delivery must not append replayed content twice"
        );
        assert_eq!(fence.used, 0);
    }

    #[test]
    fn replay_initializes_each_chunked_entity_once_without_resetting_a_whole_value() {
        let mut resume = Resume::default();
        let mut used = 0;
        let chunk = json!({"sessionUpdate":"agent_message_chunk","messageId":"m","content":{"type":"text","text":"Hi"}});
        let first = resume
            .initialize_chunks("s", &chunk, &mut used)
            .unwrap()
            .unwrap();
        let TransportFrame::Single(message) = first else {
            panic!("single message expected")
        };
        let raw = serde_json::to_value(message).unwrap();
        assert_eq!(
            raw["params"]["update"],
            json!({"sessionUpdate":"agent_message","messageId":"m","content":[],"_meta":null})
        );
        assert!(
            resume
                .initialize_chunks("s", &chunk, &mut used)
                .unwrap()
                .is_none()
        );
        let terminal =
            json!({"sessionUpdate":"terminal_update","terminalId":"t","output":{"data":"cA=="}});
        assert!(
            resume
                .initialize_chunks("s", &terminal, &mut used)
                .unwrap()
                .is_none()
        );
        let append =
            json!({"sessionUpdate":"terminal_output_chunk","terminalId":"t","data":"cQ=="});
        assert!(
            resume
                .initialize_chunks("s", &append, &mut used)
                .unwrap()
                .is_none()
        );
    }

    #[test]
    fn eof_cancels_queued_resumes_and_releases_their_budget() {
        let mut fence = Replays::default();
        let (to_agent, mut agent) = unbounded();
        let (to_client, mut client) = unbounded();
        fence.incoming(resume(1), &to_agent).unwrap();
        fence.incoming(resume(2), &to_agent).unwrap();
        fence.end_input(&to_client).unwrap();
        let cancelled = take(&mut client);
        assert_eq!(cancelled["id"], 2);
        assert_eq!(cancelled["error"]["code"], -32800);
        assert_eq!(take(&mut agent)["id"], 1);
        assert_eq!(fence.used, 0);
        assert!(agent.try_recv().is_err());
    }

    #[test]
    fn replay_budget_includes_held_frames_and_entity_id_state() {
        let mut used = BUFFER_LIMIT;
        assert!(Buffered::charge(resume(1), None, &mut used).is_err());
        let mut resume = Resume::default();
        assert!(
            resume
                .remember_entity("agent_message", "m", &mut used)
                .is_err()
        );
        assert_eq!(used, BUFFER_LIMIT);
    }

    #[test]
    fn failed_replay_releases_live_requests_and_serializes_overlapping_resumes() {
        let mut fence = Replays::default();
        let (to_agent, mut agent) = unbounded();
        let (to_client, mut client) = unbounded();
        for id in [1, 2, 3] {
            fence.incoming(resume(id), &to_agent).unwrap();
        }
        assert_eq!(take(&mut agent)["id"], 1);
        assert!(agent.try_recv().is_err());
        let permission = frame(
            json!({"jsonrpc":"2.0","id":"p","method":"session/request_permission","params":{"sessionId":"s"}}),
        );
        let cancel = frame(
            json!({"jsonrpc":"2.0","method":"$/cancel_request","params":{"requestId":"p"}}),
        );
        for event in [permission, cancel] {
            fence.outgoing(event, &to_client, Some(&to_agent)).unwrap();
        }
        assert!(client.try_recv().is_err());
        let error = |id| {
            frame(
                json!({"jsonrpc":"2.0","id":id,"error":{"code":-32602,"message":"invalid cursor"}}),
            )
        };
        fence
            .outgoing(error(1), &to_client, Some(&to_agent))
            .unwrap();
        assert_eq!(take(&mut client)["id"], 1);
        assert_eq!(take(&mut client)["method"], "session/request_permission");
        assert_eq!(take(&mut client)["method"], "$/cancel_request");
        assert_eq!(take(&mut agent)["id"], 2);
        assert!(agent.try_recv().is_err());
        for id in [2, 3] {
            fence
                .outgoing(error(id), &to_client, Some(&to_agent))
                .unwrap();
        }
        assert_eq!(take(&mut agent)["id"], 3);
        assert_eq!(fence.used, 0);
    }

    #[test]
    fn close_and_resume_are_serialized_per_session() {
        let mut fence = Replays::default();
        let (to_agent, mut agent) = unbounded();
        let (to_client, mut client) = unbounded();
        let close = |id| {
            frame(json!({"jsonrpc":"2.0","method":"session/close","id":id,"params":{"sessionId":"s"}}))
        };
        let ok = |id| frame(json!({"jsonrpc":"2.0","id":id,"result":{}}));

        fence.incoming(close(10), &to_agent).unwrap();
        fence.incoming(resume(11), &to_agent).unwrap();
        fence.incoming(close(12), &to_agent).unwrap();
        assert_eq!(take(&mut agent)["id"], 10);
        assert!(agent.try_recv().is_err());

        // Live update while close is in flight is not held (replaying == false).
        fence
            .outgoing(update("s", "state_update", json!({})), &to_client, Some(&to_agent))
            .unwrap();
        assert_eq!(take(&mut client)["params"]["update"]["sessionUpdate"], "state_update");

        fence.outgoing(ok(10), &to_client, Some(&to_agent)).unwrap();
        assert_eq!(take(&mut client)["id"], 10);
        assert_eq!(take(&mut agent)["id"], 11);
        assert!(agent.try_recv().is_err());

        fence
            .outgoing(
                update("s", "replay_complete", json!({"replayThrough": 7})),
                &to_client,
                Some(&to_agent),
            )
            .unwrap();
        assert_eq!(
            take(&mut client)["params"]["update"]["sessionUpdate"],
            "replay_complete"
        );
        fence.outgoing(ok(11), &to_client, Some(&to_agent)).unwrap();
        assert_eq!(take(&mut client)["id"], 11);
        assert_eq!(take(&mut agent)["id"], 12);
        fence.outgoing(ok(12), &to_client, Some(&to_agent)).unwrap();
        assert_eq!(take(&mut client)["id"], 12);
        assert_eq!(fence.used, 0);
    }
}
