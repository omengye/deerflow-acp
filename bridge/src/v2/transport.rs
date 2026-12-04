use super::replay::{Replays, send};
use agent_client_protocol::schema::v1::{RequestId, Response};
use agent_client_protocol::{
    Agent, Channel, Client, ConnectTo, Error, RawJsonRpcMessage, RawJsonRpcParams, TransportFrame,
};
use futures::StreamExt;
use serde_json::json;

/// Enforce Preview framing and negotiate before the version-specific SDK decodes a request.
pub(super) struct PreviewStdio(pub(super) Vec<u8>);

impl ConnectTo<Agent> for PreviewStdio {
    async fn connect_to(self, agent: impl ConnectTo<Client>) -> Result<(), Error> {
        let (stdio, stdio_task) =
            ConnectTo::<Agent>::into_channel_and_future(crate::stdio::streams(self.0));
        let (agent, agent_task) = agent.into_channel_and_future();
        futures::try_join!(relay(stdio, agent), stdio_task, agent_task)?;
        Ok(())
    }
}

#[derive(Default)]
struct Handshake {
    pending: Option<RequestId>,
    initialized: bool,
    used: bool,
    additional_directories: bool,
    audio: bool,
}

impl Handshake {
    fn validate(&mut self, frame: &mut TransportFrame) -> Result<(), (RequestId, Error)> {
        match frame {
            TransportFrame::Batch(_) => Err((RequestId::Null, Error::invalid_request())),
            TransportFrame::Single(RawJsonRpcMessage::Request(request)) => {
                let reject = |err| (request.id.clone(), err);
                if request.id == RequestId::Null {
                    return Err(reject(Error::invalid_request()));
                }
                if request.method.as_ref() != "initialize" {
                    if !self.initialized {
                        return Err(reject(Error::invalid_request()));
                    }
                    self.used = true;
                    if !self.audio && request.method.as_ref() == "session/prompt"
                        && let Some(RawJsonRpcParams::Object(params)) = &request.params
                        && params.get("prompt").and_then(|v| v.as_array()).is_some_and(|parts| parts.iter().any(|part| part["type"] == "audio"))
                    {
                        return Err(reject(Error::invalid_params().data("No configured model supports audio input")));
                    }
                    if matches!(request.method.as_ref(), "session/new" | "session/resume")
                        && let Some(RawJsonRpcParams::Object(params)) = &mut request.params
                    {
                        if params
                            .get("systemPrompt")
                            .is_some_and(|prompt| !prompt.is_null())
                        {
                            return Err(reject(
                                Error::invalid_params().data("systemPrompt is not supported"),
                            ));
                        }
                        if self.additional_directories {
                            if let Some(roots) = params.get("additionalDirectories")
                                && !roots.as_array().is_some_and(|paths| paths.iter().all(|v| {
                                    v.as_str().is_some_and(|path| std::path::Path::new(path).is_absolute())
                                }))
                            {
                                return Err(reject(Error::invalid_params().data("additionalDirectories requires absolute directory paths")));
                            }
                        } else {
                            params.remove("additionalDirectories");
                        }
                        if request.method.as_ref() == "session/resume"
                            && let Some(cursor) =
                                params.get("replayFrom").filter(|cursor| !cursor.is_null())
                            && cursor.get("type").and_then(|value| value.as_str()) != Some("start")
                        {
                            return Err(reject(
                                Error::invalid_params().data("unsupported or malformed replayFrom"),
                            ));
                        }
                    }
                    return Ok(());
                }
                if self.used || self.pending.is_some() {
                    return Err(reject(Error::invalid_request()));
                }
                let Some(RawJsonRpcParams::Object(params)) = &mut request.params else {
                    return Err(reject(Error::invalid_params()));
                };
                let requested = params
                    .get("protocolVersion")
                    .and_then(|v| v.as_u64())
                    .and_then(|n| u16::try_from(n).ok())
                    .ok_or_else(|| reject(Error::invalid_params()))?;
                if requested < 2 {
                    return Err(reject(
                        Error::new(-32022, "Unsupported protocol version")
                            .data(json!({"requested": requested, "supported": [2]})),
                    ));
                }
                if requested > 2 {
                    // A future client may use a different shape for every other field.
                    if params.get("capabilities").is_some_and(|capabilities| {
                        serde_json::from_value::<
                            agent_client_protocol::schema::v2::ClientCapabilities,
                        >(capabilities.clone())
                        .is_err()
                    }) {
                        params.remove("capabilities");
                    }
                    if params.get("_meta").is_some_and(|meta| !meta.is_object()) {
                        params.remove("_meta");
                    }
                    if !params.get("info").is_some_and(|info| {
                        serde_json::from_value::<agent_client_protocol::schema::v2::Implementation>(
                            info.clone(),
                        )
                        .is_ok()
                    }) {
                        params.insert(
                            "info".into(),
                            json!({"name": "unknown", "version": "unknown"}),
                        );
                    }
                    params.insert("protocolVersion".into(), json!(2));
                }
                self.pending = Some(request.id.clone());
                Ok(())
            }
            _ => Ok(()),
        }
    }

    fn observe(&mut self, frame: &TransportFrame) {
        if let TransportFrame::Single(RawJsonRpcMessage::Response(response)) = frame {
            let (id, success) = match response {
                Response::Result { id, .. } => (id, true),
                Response::Error { id, .. } => (id, false),
            };
            if self.pending.as_ref() == Some(id) {
                self.pending = None;
                self.initialized |= success;
                if let Response::Result { result, .. } = response {
                    let session = &result["capabilities"]["session"];
                    self.additional_directories = session["additionalDirectories"].is_object();
                    self.audio = session["prompt"]["audio"].is_object();
                }
            }
        }
    }
}

async fn relay(mut stdio: Channel, agent: Channel) -> Result<(), Error> {
    let Channel { mut rx, tx } = agent;
    let mut handshake = Handshake::default();
    let mut replays = Replays::default();
    loop {
        tokio::select! {
            biased;
            outgoing = rx.next() => {
                let Some(frame) = outgoing else { return Ok(()) };
                handshake.observe(&frame);
                replays.outgoing(frame, &stdio.tx, Some(&tx))?;
            }
            incoming = stdio.rx.next() => {
                let Some(mut frame) = incoming else { break };
                super::extensions::wire_metadata(&mut frame, false);
                if !handshake.initialized && matches!(frame, TransportFrame::Single(RawJsonRpcMessage::Notification(_))) {
                    continue;
                }
                match handshake.validate(&mut frame) {
                    Ok(()) => replays.incoming(frame, &tx)?,
                    Err((id, error)) => {
                        let response = RawJsonRpcMessage::Response(Response::Error { id, error });
                        send(&stdio.tx, TransportFrame::Single(response))?;
                    }
                }
            }
        }
    }
    replays.end_input(&stdio.tx)?;
    drop(tx);
    while let Some(frame) = rx.next().await {
        replays.outgoing(frame, &stdio.tx, None)?;
    }
    Ok(())
}
