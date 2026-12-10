use std::collections::VecDeque;
use std::mem;

use agent_client_protocol::{JsonRpcNotification, JsonRpcRequest, UntypedMessage};
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};

use super::*;

// The public lookup only reads an admission. It never queues a prompt.
pub(super) const LOOKUP_METHOD: &str = "_deerflow/prompts/lookup";
pub(super) const BACKEND_LOOKUP: &str = "_deerflow/lookup_prompt";

#[derive(Debug, Clone, Serialize, Deserialize, JsonRpcRequest)]
#[serde(rename_all = "camelCase")]
#[request(method = "session/prompt", response = Value)]
pub(super) struct PreviewPrompt {
    #[serde(flatten)]
    prompt: schema_v2::PromptRequest,
    idempotency_key: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize, JsonRpcNotification)]
#[serde(rename_all = "camelCase")]
#[notification(method = "_deerflow/prompt_inserted")]
pub(super) struct Inserted {
    session_id: String,
    request_id: String,
    message_id: String,
    duplicate: bool,
    #[serde(default)]
    sequence: u64,
}

struct Submission {
    request_id: String,
    key: Option<String>,
    content: Vec<schema_v2::ContentBlock>,
    responders: Vec<Responder<Value>>,
}

struct Held {
    submission: Submission,
    request: v1::PromptRequest,
}

struct Active {
    submission: Submission,
    message_id: Option<String>,
    duplicate: bool,
}

#[derive(Default)]
pub(super) struct SessionPrompts {
    held: VecDeque<Held>,
    active: Option<Active>,
}

impl SessionPrompts {
    pub(super) fn is_active(&self) -> bool {
        self.active.is_some()
    }

    pub(super) fn is_running(&self) -> bool {
        self.active
            .as_ref()
            .is_some_and(|active| active.message_id.is_some() && !active.duplicate)
    }
}

pub(super) fn unknown_session(session_id: &str) -> Error {
    Error::new(-32002, "Session not found").data(json!({ "sessionId": session_id }))
}

fn answer(
    responders: Vec<Responder<Value>>,
    result: agent_client_protocol::Result<Value>,
) -> agent_client_protocol::Result<()> {
    for responder in responders {
        responder.respond_with_result(result.clone())?;
    }
    Ok(())
}

impl FacadeState {
    pub(super) async fn submit(
        &self,
        backend: &ConnectionTo<Agent>,
        request: PreviewPrompt,
        responder: Responder<Value>,
    ) -> agent_client_protocol::Result<()> {
        let session_id = request.prompt.session_id.to_string();
        let key = request.idempotency_key;
        {
            let inner = self.inner.lock().expect("v2 facade state poisoned");
            if !inner
                .sessions
                .get(&session_id)
                .is_some_and(|session| !session.closing)
            {
                return Err(unknown_session(&session_id));
            }
        }
        if let Some(key) = &key {
            if !(1..=255).contains(&key.chars().count()) {
                return Err(
                    Error::invalid_params().data("idempotencyKey must contain 1 to 255 characters")
                );
            }
            // A retained message may have been submitted on another connection.
            // Looking it up doesn't wait for this session's current model turn.
            let found = backend
                .send_request(UntypedMessage::new(
                    BACKEND_LOOKUP,
                    json!({ "sessionId": session_id, "idempotencyKey": key }),
                )?)
                .block_task()
                .await
                .map_err(|error| session_error(error, &session_id))?;
            if let Some(id) = found.get("messageId").and_then(Value::as_str) {
                return responder.respond(json!({ "messageId": id }));
            }
        }
        let request_id = self
            .next_request_id
            .fetch_add(1, Ordering::Relaxed)
            .to_string();
        let mut v1_request =
            v1::PromptRequest::try_from(request.prompt.clone()).map_err(conversion_error)?;
        let mut submission_meta = json!({ "requestId": request_id });
        if let Some(key) = &key {
            submission_meta["idempotencyKey"] = json!(key);
        }
        let meta = v1_request.meta.get_or_insert_with(Default::default);
        let deerflow = meta.entry("deerflow").or_insert_with(|| json!({}));
        let fields = deerflow
            .as_object_mut()
            .ok_or_else(|| Error::invalid_params().data("_meta.deerflow must be an object"))?;
        fields.insert("v2Submission".to_owned(), submission_meta);
        {
            let mut inner = self.inner.lock().expect("v2 facade state poisoned");
            let session = inner
                .sessions
                .get_mut(&session_id)
                .filter(|session| !session.closing)
                .ok_or_else(|| unknown_session(&session_id))?;
            let prompts = &mut session.prompts;
            if key.is_some() {
                if let Some(active) = prompts
                    .active
                    .as_mut()
                    .filter(|active| active.submission.key == key)
                {
                    if let Some(id) = &active.message_id {
                        return responder.respond(json!({ "messageId": id }));
                    }
                    active.submission.responders.push(responder);
                    return Ok(());
                }
                if let Some(held) = prompts
                    .held
                    .iter_mut()
                    .find(|held| held.submission.key == key)
                {
                    held.submission.responders.push(responder);
                    return Ok(());
                }
            }
            prompts.held.push_back(Held {
                submission: Submission {
                    request_id,
                    key,
                    content: request.prompt.prompt,
                    responders: vec![responder],
                },
                request: v1_request,
            });
        }
        self.start_next(backend, &session_id)
    }

    fn start_next(
        &self,
        backend: &ConnectionTo<Agent>,
        session_id: &str,
    ) -> agent_client_protocol::Result<()> {
        let mut inner = self.inner.lock().expect("v2 facade state poisoned");
        let Some(session) = inner.sessions.get_mut(session_id) else {
            return Ok(());
        };
        if session.closing || session.prompts.is_active() {
            return Ok(());
        }
        let Some(held) = session.prompts.held.pop_front() else {
            return Ok(());
        };
        session.prompts.active = Some(Active {
            submission: held.submission,
            message_id: None,
            duplicate: false,
        });
        // Enqueue before unlocking, so a racing session/cancel follows this request on the wire.
        let sent = backend.send_request(held.request);
        let state = self.clone();
        let id = session_id.to_owned();
        let backend = backend.clone();
        sent.on_receiving_result(async move |result| {
            state.prompt_finished(&id, result)?;
            state.start_next(&backend, &id)
        })
    }

    pub(super) fn prompt_inserted(&self, event: Inserted) -> agent_client_protocol::Result<()> {
        let mut inner = self.inner.lock().expect("v2 facade state poisoned");
        let Some(frontend) = inner.frontend.clone() else {
            return Ok(());
        };
        let Some(active) = inner
            .sessions
            .get_mut(&event.session_id)
            .and_then(|s| s.prompts.active.as_mut())
            .filter(|a| a.submission.request_id == event.request_id && a.message_id.is_none())
        else {
            return Ok(());
        };
        active.message_id = Some(event.message_id.clone());
        active.duplicate = event.duplicate;
        answer(
            mem::take(&mut active.submission.responders),
            Ok(json!({ "messageId": event.message_id })),
        )?;
        if !event.duplicate {
            let notification = schema_v2::UpdateSessionNotification::new(
                event.session_id.as_str(),
                schema_v2::SessionUpdate::UserMessage(
                    schema_v2::UserMessage::new(event.message_id)
                        .content(mem::take(&mut active.submission.content)),
                ),
            )
            .meta(serde_json::Map::from_iter([(
                "deerflow".to_owned(),
                json!({"sequence":event.sequence}),
            )]));
            frontend.send_notification(notification)?;
            send_update(
                &frontend,
                event.session_id,
                schema_v2::SessionUpdate::StateUpdate(schema_v2::StateUpdate::Running(
                    schema_v2::RunningStateUpdate::new(),
                )),
            )?;
        }
        Ok(())
    }

    fn prompt_finished(
        &self,
        session_id: &str,
        result: agent_client_protocol::Result<v1::PromptResponse>,
    ) -> agent_client_protocol::Result<()> {
        let mut inner = self.inner.lock().expect("v2 facade state poisoned");
        let frontend = inner.frontend.clone();
        let Some(session) = inner.sessions.get_mut(session_id) else {
            return Ok(());
        };
        let Some(active) = session.prompts.active.take() else {
            return Ok(());
        };
        if let Some(frontend) = &frontend {
            session.dismiss_interactions(frontend, false)?;
        }
        self.changed.notify_waiters();
        if active.message_id.is_none() {
            let error = match result {
                Err(error) => session_error(error, session_id),
                Ok(response) if response.stop_reason == v1::StopReason::Cancelled => {
                    Error::request_cancelled()
                }
                Ok(_) => Error::internal_error()
                    .data("daemon completed a prompt without confirming insertion"),
            };
            return answer(active.submission.responders, Err(error));
        }
        if active.duplicate {
            return Ok(());
        }
        if let Some(frontend) = &inner.frontend {
            let update = match result {
                Ok(response) => {
                    let mut update = json!({ "sessionUpdate": "state_update", "state": "idle",
                        "stopReason": response.stop_reason });
                    if let Some(meta) = response.meta {
                        update["_meta"] = serde_json::Value::Object(meta);
                    }
                    update
                }
                Err(error) => json!({ "sessionUpdate": "state_update", "state": "idle",
                    "stopReason": "error", "error": error }),
            };
            frontend.send_notification(UntypedMessage::new(
                "session/update",
                json!({"sessionId": session_id, "update": update}),
            )?)?;
        }
        Ok(())
    }

    pub(super) fn cancel_held(
        &self,
        session_id: &str,
        closing: bool,
    ) -> agent_client_protocol::Result<bool> {
        let mut inner = self.inner.lock().expect("v2 facade state poisoned");
        let frontend = inner.frontend.clone();
        let Some(session) = inner.sessions.get_mut(session_id) else {
            return if closing {
                Err(unknown_session(session_id))
            } else {
                Ok(false)
            };
        };
        if closing {
            session.closing = true;
        } else if session.closing {
            return Ok(false);
        }
        if let Some(frontend) = frontend {
            session.dismiss_interactions(&frontend, true)?;
        }
        for held in session.prompts.held.drain(..) {
            answer(held.submission.responders, Err(Error::request_cancelled()))?;
        }
        Ok(!closing || session.prompts.is_active())
    }

    pub(super) fn reopen(&self, session_id: &str) {
        let mut inner = self.inner.lock().expect("v2 facade state poisoned");
        if let Some(session) = inner.sessions.get_mut(session_id) {
            session.closing = false;
            self.changed.notify_waiters();
        }
    }
}

impl SessionState {
    fn dismiss_interactions(
        &mut self,
        frontend: &ConnectionTo<Client>,
        all: bool,
    ) -> agent_client_protocol::Result<()> {
        for (id, _) in self
            .interactions
            .extract_if(|_, foreground| all || *foreground)
        {
            frontend.send_notification(v1::CancelRequestNotification::new(id))?;
        }
        Ok(())
    }
}
