//! ACP v2 facade for the stable DeerFlow ACP v1 daemon.
//!
//! DeerFlow's Eino Go agent remains the owner of sessions, persistence, tools,
//! and model execution.  This facade owns the version boundary: it exposes the
//! ACP v2 lifecycle on stdio and translates application-owned events to
//! the daemon's stable v1 connection.

use std::{
    collections::{HashMap, HashSet},
    sync::{
        Arc, Mutex,
        atomic::{AtomicU64, Ordering},
    },
};

use agent_client_protocol::schema::{ProtocolVersion, v1, v2 as schema_v2};
use agent_client_protocol::{
    Agent, Client, ConnectTo, ConnectionTo, Error, Handled, Responder, UntypedMessage,
};
use serde_json::json;
use tokio::sync::Notify;

use crate::Result;

mod extensions;
mod prompt;
mod replay;
mod transport;

#[derive(Clone, Default)]
struct FacadeState {
    inner: Arc<Mutex<FacadeStateInner>>,
    changed: Arc<Notify>,
    next_request_id: Arc<AtomicU64>,
}

#[derive(Default)]
struct FacadeStateInner {
    frontend: Option<ConnectionTo<Client>>,
    extension_methods: HashSet<String>,
    sessions: HashMap<String, SessionState>,
}

#[derive(Default)]
struct SessionState {
    prompts: prompt::SessionPrompts,
    // A close dismisses background interactions too, including permission and question forms.
    interactions: HashMap<v1::RequestId, bool>,
    closing: bool,
}

impl FacadeState {
    fn end_session<R: agent_client_protocol::JsonRpcResponse>(
        &self,
        backend: &ConnectionTo<Agent>,
        connection: ConnectionTo<Client>,
        session_id: String,
        delete: bool,
        responder: Responder<R>,
        response: R,
    ) -> agent_client_protocol::Result<()> {
        match self.cancel_held(&session_id, true) {
            Ok(true) => {
                backend.send_notification(v1::CancelNotification::new(session_id.clone()))?
            }
            Ok(false) => {}
            Err(error) if error.code == agent_client_protocol::ErrorCode::ResourceNotFound => {
                if !delete {
                    return responder.respond(response);
                }
                // A closed session may still be present in the daemon's durable listing.
            }
            Err(error) => return Err(error),
        }
        let state = self.clone();
        let backend = backend.clone();
        connection.spawn(async move {
            state.wait_until_idle(&session_id).await;
            let result = if delete {
                backend
                    .send_request(v1::DeleteSessionRequest::new(session_id.clone()))
                    .block_task()
                    .await
                    .map(|_| ())
            } else {
                backend
                    .send_request(v1::CloseSessionRequest::new(session_id.clone()))
                    .block_task()
                    .await
                    .map(|_| ())
            };
            if let Err(error) = result.map_err(|e| session_error(e, &session_id))
                && error.code != agent_client_protocol::ErrorCode::ResourceNotFound
            {
                state.reopen(&session_id);
                return responder.respond_with_error(error);
            }
            state.remove(&session_id);
            responder.respond(response)
        })
    }

    fn frontend(&self) -> Option<ConnectionTo<Client>> {
        self.inner
            .lock()
            .expect("v2 facade state poisoned")
            .frontend
            .clone()
    }

    fn attach(&self, session_id: &str) {
        let mut inner = self.inner.lock().expect("v2 facade state poisoned");
        let session = inner.sessions.entry(session_id.to_owned()).or_default();
        session.closing = false;
    }

    fn has_active_prompt(&self, session_id: &str) -> bool {
        self.inner
            .lock()
            .expect("v2 facade state poisoned")
            .sessions
            .get(session_id)
            .is_some_and(|session| session.prompts.is_active())
    }

    fn remove(&self, session_id: &str) {
        let mut inner = self.inner.lock().expect("v2 facade state poisoned");
        inner.sessions.remove(session_id);
        self.changed.notify_waiters();
    }

    async fn wait_until_idle(&self, session_id: &str) {
        let notified = self.changed.notified();
        tokio::pin!(notified);
        loop {
            notified.as_mut().enable();
            let foreground = self
                .inner
                .lock()
                .expect("v2 facade state poisoned")
                .sessions
                .get(session_id)
                .is_some_and(|session| session.prompts.is_active());
            if !foreground {
                return;
            }
            notified.as_mut().await;
            notified.set(self.changed.notified());
        }
    }
}

fn conversion_error(error: impl std::fmt::Display) -> Error {
    Error::invalid_params().data(error.to_string())
}

fn send_update(
    connection: &ConnectionTo<Client>,
    session_id: impl Into<schema_v2::SessionId>,
    update: schema_v2::SessionUpdate,
) -> agent_client_protocol::Result<()> {
    connection.send_notification(schema_v2::UpdateSessionNotification::new(
        session_id, update,
    ))
}

fn session_error(error: Error, session_id: &str) -> Error {
    match error
        .data
        .as_ref()
        .and_then(|data| data.get("kind"))
        .and_then(|kind| kind.as_str())
    {
        Some("not_found" | "not_attached") => prompt::unknown_session(session_id),
        _ => error,
    }
}

fn send_snapshot(state: &FacadeState, session_id: &str) -> agent_client_protocol::Result<()> {
    let inner = state.inner.lock().expect("v2 facade state poisoned");
    if let Some(frontend) = &inner.frontend {
        let activity = match inner.sessions.get(session_id) {
            Some(session)
                if session.prompts.is_running()
                    && session.interactions.values().any(|foreground| *foreground) =>
            {
                schema_v2::StateUpdate::RequiresAction(schema_v2::RequiresActionStateUpdate::new())
            }
            Some(session) if session.prompts.is_running() => {
                schema_v2::StateUpdate::Running(schema_v2::RunningStateUpdate::new())
            }
            _ => schema_v2::StateUpdate::Idle(schema_v2::IdleStateUpdate::new()),
        };
        send_update(
            frontend,
            session_id,
            schema_v2::SessionUpdate::StateUpdate(activity),
        )?;
    }
    Ok(())
}

async fn serve_frontend(
    state: FacadeState,
    backend: ConnectionTo<Agent>,
    first_frame: Vec<u8>,
) -> agent_client_protocol::Result<()> {
    Agent
        .v2()
        .name("deerflow-acp-v2")
        .on_receive_request(
            {
                let state = state.clone();
                let backend = backend.clone();
                async move |request: schema_v2::InitializeRequest,
                            responder: Responder<schema_v2::InitializeResponse>,
                            connection: ConnectionTo<Client>| {
                    let response =
                        extensions::initialize(&state, &backend, connection, request).await?;
                    responder.respond(response)
                }
            },
            agent_client_protocol::on_receive_request!(),
        )
        .on_receive_request(
            {
                let state = state.clone();
                let backend = backend.clone();
                async move |request: schema_v2::NewSessionRequest,
                            responder: Responder<schema_v2::NewSessionResponse>,
                            _connection: ConnectionTo<Client>| {
                    let request =
                        v1::NewSessionRequest::try_from(request).map_err(conversion_error)?;
                    let mut response = backend.send_request(request).block_task().await?;
                    let session_id = response.session_id.to_string();
                    // Modes are a v1-only field. Carry the daemon's actual config options to v2.
                    response.modes = None;
                    let response = schema_v2::NewSessionResponse::try_from(response)
                        .map_err(conversion_error)?;
                    state.attach(&session_id);
                    responder.respond(response)?;
                    send_snapshot(&state, &session_id)
                }
            },
            agent_client_protocol::on_receive_request!(),
        )
        .on_receive_request(
            {
                let backend = backend.clone();
                async move |request: schema_v2::ListSessionsRequest,
                            responder: Responder<schema_v2::ListSessionsResponse>,
                            _connection: ConnectionTo<Client>| {
                    let request =
                        v1::ListSessionsRequest::try_from(request).map_err(conversion_error)?;
                    let response = backend.send_request(request).block_task().await?;
                    let response = schema_v2::ListSessionsResponse::try_from(response)
                        .map_err(conversion_error)?;
                    responder.respond(response)
                }
            },
            agent_client_protocol::on_receive_request!(),
        )
        .on_receive_request(
            {
                let state = state.clone();
                let backend = backend.clone();
                async move |mut request: schema_v2::ResumeSessionRequest,
                            responder: Responder<schema_v2::ResumeSessionResponse>,
                            connection: ConnectionTo<Client>| {
                    if request
                        .replay_from
                        .as_ref()
                        .is_some_and(|value| !matches!(value, schema_v2::ReplayFrom::Start(_)))
                    {
                        return Err(Error::invalid_params().data("unsupported replay cursor"));
                    }
                    let session_id = request.session_id.to_string();
                    let replay = request.replay_from.is_some();
                    let mut response = if state.has_active_prompt(&session_id) {
                        // A normal v1 load acquires the execution lease. Synchronize an
                        // already running session without interrupting that lease.
                        request.replay_from = None;
                        let resume = v1::ResumeSessionRequest::try_from(request)
                            .map_err(conversion_error)?;
                        let mut params = serde_json::to_value(resume).map_err(conversion_error)?;
                        params["replay"] = json!(replay);
                        let raw = backend
                            .send_request(UntypedMessage::new("_deerflow/sync_session", params)?)
                            .block_task()
                            .await
                            .map_err(|e| session_error(e, &session_id))?;
                        let mut resumed: v1::ResumeSessionResponse =
                            serde_json::from_value(raw).map_err(conversion_error)?;
                        resumed.modes = None;
                        schema_v2::ResumeSessionResponse::try_from(resumed)
                            .map_err(conversion_error)?
                    } else if replay {
                        let load =
                            v1::LoadSessionRequest::try_from(request).map_err(conversion_error)?;
                        let mut loaded = backend
                            .send_request(load)
                            .block_task()
                            .await
                            .map_err(|e| session_error(e, &session_id))?;
                        loaded.modes = None;
                        schema_v2::ResumeSessionResponse::try_from(loaded)
                            .map_err(conversion_error)?
                    } else {
                        // Skip history at the source, including for very large sessions.
                        let resume = v1::ResumeSessionRequest::try_from(request)
                            .map_err(conversion_error)?;
                        let mut resumed = backend
                            .send_request(resume)
                            .block_task()
                            .await
                            .map_err(|e| session_error(e, &session_id))?;
                        resumed.modes = None;
                        schema_v2::ResumeSessionResponse::try_from(resumed)
                            .map_err(conversion_error)?
                    };
                    // The daemon returns current metadata out of band so history is fully
                    // delivered before clients replace their cached title and timestamp.
                    let mut internal = response
                        .meta
                        .as_mut()
                        .and_then(|meta| meta.remove("deerflow"))
                        .unwrap_or_default();
                    if response
                        .meta
                        .as_ref()
                        .is_some_and(serde_json::Map::is_empty)
                    {
                        response.meta = None;
                    }
                    if replay {
                        let marker =
                            schema_v2::SessionUpdate::Other(schema_v2::OtherSessionUpdate::new(
                                "replay_complete",
                                Default::default(),
                            ));
                        let mut notification =
                            schema_v2::UpdateSessionNotification::new(session_id.clone(), marker);
                        if let Some(through) = internal
                            .get("replayThrough")
                            .and_then(serde_json::Value::as_i64)
                        {
                            notification = notification.meta(serde_json::Map::from_iter([(
                                "deerflow".into(),
                                json!({"replayThrough": through}),
                            )]));
                        }
                        connection.send_notification(notification)?;
                    }
                    if let Some(info) = internal
                        .as_object_mut()
                        .and_then(|meta| meta.remove("sessionInfo"))
                    {
                        connection.send_notification(UntypedMessage::new(
                            "session/update",
                            json!({"sessionId": session_id, "update": info}),
                        )?)?;
                    }
                    state.attach(&session_id);
                    send_snapshot(&state, &session_id)?;
                    responder.respond(response)
                }
            },
            agent_client_protocol::on_receive_request!(),
        )
        .on_receive_request(
            {
                let backend = backend.clone();
                async move |request: schema_v2::SetSessionConfigOptionRequest,
                            responder: Responder<schema_v2::SetSessionConfigOptionResponse>,
                            _connection: ConnectionTo<Client>| {
                    let id = request.session_id.to_string();
                    let request = v1::SetSessionConfigOptionRequest::try_from(request)
                        .map_err(conversion_error)?;
                    let response = backend
                        .send_request(request)
                        .block_task()
                        .await
                        .map_err(|e| session_error(e, &id))?;
                    responder.respond(
                        schema_v2::SetSessionConfigOptionResponse::try_from(response)
                            .map_err(conversion_error)?,
                    )
                }
            },
            agent_client_protocol::on_receive_request!(),
        )
        .on_receive_request(
            {
                let state = state.clone();
                let backend = backend.clone();
                async move |request: schema_v2::CloseSessionRequest,
                            responder: Responder<schema_v2::CloseSessionResponse>,
                            connection: ConnectionTo<Client>| {
                    state.end_session(
                        &backend,
                        connection,
                        request.session_id.to_string(),
                        false,
                        responder,
                        schema_v2::CloseSessionResponse::new(),
                    )
                }
            },
            agent_client_protocol::on_receive_request!(),
        )
        .on_receive_request(
            {
                let state = state.clone();
                let backend = backend.clone();
                async move |request: schema_v2::DeleteSessionRequest,
                            responder: Responder<schema_v2::DeleteSessionResponse>,
                            connection: ConnectionTo<Client>| {
                    state.end_session(
                        &backend,
                        connection,
                        request.session_id.to_string(),
                        true,
                        responder,
                        schema_v2::DeleteSessionResponse::new(),
                    )
                }
            },
            agent_client_protocol::on_receive_request!(),
        )
        .on_receive_request(
            {
                let state = state.clone();
                let backend = backend.clone();
                async move |request: prompt::PreviewPrompt,
                            responder: Responder<serde_json::Value>,
                            _connection: ConnectionTo<Client>| {
                    state.submit(&backend, request, responder).await
                }
            },
            agent_client_protocol::on_receive_request!(),
        )
        .on_receive_request(
            {
                let state = state.clone();
                let backend = backend.clone();
                async move |request: UntypedMessage,
                            responder: Responder<serde_json::Value>,
                            _: ConnectionTo<Client>| {
                    if !state
                        .inner
                        .lock()
                        .expect("v2 facade state poisoned")
                        .extension_methods
                        .contains(request.method())
                    {
                        return Ok(Handled::No {
                            message: (request, responder),
                            retry: false,
                        });
                    }
                    let request = if request.method() == prompt::LOOKUP_METHOD {
                        UntypedMessage::new(prompt::BACKEND_LOOKUP, request.params())?
                    } else {
                        request
                    };
                    backend
                        .send_request(request)
                        .forward_cancellation_from(responder.cancellation())
                        .on_receiving_result(async move |result| {
                            responder.respond_with_result(result)
                        })?;
                    Ok(Handled::Yes)
                }
            },
            agent_client_protocol::on_receive_request!(),
        )
        .on_receive_notification(
            {
                let state = state.clone();
                let backend = backend.clone();
                async move |notification: schema_v2::CancelSessionNotification,
                            _connection: ConnectionTo<Client>| {
                    let session_id = notification.session_id.to_string();
                    if state.cancel_held(&session_id, false)? {
                        backend.send_notification(v1::CancelNotification::new(session_id))?;
                    }
                    Ok(())
                }
            },
            agent_client_protocol::on_receive_notification!(),
        )
        .connect_to(transport::PreviewStdio(first_frame))
        .await
}

pub(crate) async fn run(transport: impl ConnectTo<Client>, first_frame: Vec<u8>) -> Result<()> {
    let state = FacadeState::default();

    let updates_state = state.clone();
    let permissions_state = state.clone();
    let insertion_state = state.clone();
    let question_state = state.clone();
    let notices_state = state.clone();
    Client
        .builder()
        .name("deerflow-acp-v2-backend")
        .on_receive_notification(
            async move |inserted: prompt::Inserted, _connection: ConnectionTo<Agent>| {
                insertion_state.prompt_inserted(inserted)
            },
            agent_client_protocol::on_receive_notification!(),
        )
        .on_receive_notification(
            async move |notification: v1::SessionNotification, _connection: ConnectionTo<Agent>| {
                let session_id = notification.session_id.to_string();
                let Some(frontend) = updates_state.frontend() else {
                    return Ok(());
                };
                match schema_v2::SessionUpdate::try_from(notification.update) {
                    Ok(update) => frontend.send_notification(
                        schema_v2::UpdateSessionNotification::new(session_id, update)
                            .meta(notification.meta),
                    ),
                    Err(error) => {
                        eprintln!("deerflow-acp: skipped unrepresentable v1 update: {error}");
                        Ok(())
                    }
                }
            },
            agent_client_protocol::on_receive_notification!(),
        )
        .on_receive_request(
            async move |request: v1::RequestPermissionRequest,
                        responder: Responder<v1::RequestPermissionResponse>,
                        _connection: ConnectionTo<Agent>| {
                let request = match schema_v2::RequestPermissionRequest::try_from(request) {
                    Ok(request) => request,
                    Err(error) => {
                        eprintln!("deerflow-acp: could not convert permission request: {error}");
                        return responder.respond(v1::RequestPermissionResponse::new(
                            v1::RequestPermissionOutcome::Cancelled,
                        ));
                    }
                };
                let session_id = request.session_id.to_string();
                permissions_state.forward_interaction(
                    session_id,
                    request,
                    responder,
                    v1::RequestPermissionResponse::new(v1::RequestPermissionOutcome::Cancelled),
                    |response| {
                        v1::RequestPermissionResponse::try_from(response).map_err(conversion_error)
                    },
                )
            },
            agent_client_protocol::on_receive_request!(),
        )
        .on_receive_request(
            async move |request: UntypedMessage,
                        responder: Responder<serde_json::Value>,
                        _: ConnectionTo<Agent>| {
                question_state.forward_question(request, responder)
            },
            agent_client_protocol::on_receive_request!(),
        )
        .on_receive_notification(
            async move |notice: UntypedMessage, connection: ConnectionTo<Agent>| {
                if !matches!(
                    notice.method(),
                    "_deerflow/executions/updated"
                        | "_deerflow/runtime/status_changed"
                        | "_deerflow/model/retry"
                        | "_deerflow/steering/target"
                        | "_deerflow/steering/updated"
                ) {
                    return Ok(Handled::No {
                        message: (notice, connection),
                        retry: false,
                    });
                }
                if let Some(frontend) = notices_state.frontend() {
                    frontend.send_notification(notice)?;
                }
                Ok(Handled::Yes)
            },
            agent_client_protocol::on_receive_notification!(),
        )
        .connect_with(transport, async move |backend| {
            // A daemon restart invalidates every attachment on this connection.
            // End stdio as well so the desktop retires the old runtime.
            tokio::select! {
                biased;
                result = serve_frontend(state, backend.clone(), first_frame) => result,
                () = backend.incoming_closed() => Ok(()),
            }
        })
        .await?;
    Ok(())
}
