use super::*;
use agent_client_protocol::{
    JsonRpcRequest, JsonRpcResponse, RawJsonRpcMessage, RawJsonRpcParams, TransportFrame,
};
use serde_json::{Map, Value};

const ASK_USER: &str = "_deerflow/ask_user_question";

// ACP v2 reserves unqualified _meta keys. Only translate DeerFlow's protocol
// metadata at its known locations; content blocks and tool data belong to their producer.
pub(super) fn wire_metadata(frame: &mut TransportFrame, to_v2: bool) {
    let TransportFrame::Single(message) = frame else {
        return;
    };
    let (method, params) = match message {
        RawJsonRpcMessage::Request(request) => (&request.method, &mut request.params),
        RawJsonRpcMessage::Notification(notice) => (&notice.method, &mut notice.params),
        RawJsonRpcMessage::Response(v1::Response::Result { result, .. }) => {
            if let Some(fields) = result.as_object_mut() {
                map_meta(fields, to_v2);
            }
            return;
        }
        RawJsonRpcMessage::Response(_) => return,
    };
    if let Some(RawJsonRpcParams::Object(fields)) = params {
        map_meta(fields, to_v2);
        let nested = match method.as_ref() {
            "initialize" => fields.get_mut("capabilities"),
            "session/update" => fields.get_mut("update"),
            _ => None,
        };
        if let Some(object) = nested.and_then(Value::as_object_mut) {
            map_meta(object, to_v2);
        }
    }
}

fn map_meta(fields: &mut Map<String, Value>, to_v2: bool) {
    let Some(meta) = fields.get_mut("_meta").and_then(Value::as_object_mut) else {
        return;
    };
    for (old, qualified) in [
        ("deerflow", "io.github.omengye.deerflow/extensions"),
        (
            "sealedCredential",
            "io.github.omengye.deerflow/sealedCredential",
        ),
    ] {
        if to_v2 {
            if let Some(value) = meta.remove(old) {
                meta.entry(qualified).or_insert(value);
            }
        } else if let Some(value) = meta.remove(qualified) {
            meta.insert(old.into(), value);
        }
    }
}

// The daemon advertises each enabled public RPC by name, including methods in
// nested feature objects. Internal submission and replay RPCs are never advertised.
fn collect_methods(value: &Value, methods: &mut HashSet<String>) {
    if let Some(fields) = value.as_object() {
        for (key, value) in fields {
            if let Some(method) = value.as_str() {
                if key.ends_with("Method") && method.starts_with("_deerflow/") {
                    methods.insert(method.to_owned());
                }
            } else {
                collect_methods(value, methods);
            }
        }
    }
}

pub(super) async fn initialize(
    state: &FacadeState,
    backend: &ConnectionTo<Agent>,
    frontend: ConnectionTo<Client>,
    request: schema_v2::InitializeRequest,
) -> agent_client_protocol::Result<schema_v2::InitializeResponse> {
    let mut client_meta = request.capabilities.meta;
    if let Some(fields) = client_meta
        .as_mut()
        .and_then(|meta| meta.get_mut("deerflow"))
        .and_then(Value::as_object_mut)
        && fields.get("runtimeStatus").and_then(Value::as_u64) == Some(1)
    {
        fields.insert("runtimeStatusBridge".into(), Value::Bool(true));
    }
    let initialize = v1::InitializeRequest::new(ProtocolVersion::V1)
        .client_info(v1::Implementation::new(
            "deerflow-acp-v2-backend",
            env!("CARGO_PKG_VERSION"),
        ))
        .client_capabilities(v1::ClientCapabilities::new().meta(client_meta))
        .meta(request.meta);
    let mut initialized = backend.send_request(initialize).block_task().await?;
    if initialized.protocol_version != ProtocolVersion::V1 {
        return Err(Error::internal_error().data(format!(
            "DeerFlow daemon selected unexpected protocol {}",
            initialized.protocol_version
        )));
    }
    let unsupported = || {
        Error::internal_error().data(
            "ACP v2 requires a matching DeerFlow daemon with durable prompt submission support",
        )
    };
    let deerflow = initialized
        .meta
        .as_mut()
        .and_then(|meta| meta.get_mut("deerflow"))
        .and_then(Value::as_object_mut)
        .ok_or_else(unsupported)?;
    let submission = deerflow.remove("v2Submission");
    if submission
        .as_ref()
        .and_then(|s| s.get("version"))
        .and_then(Value::as_u64)
        != Some(1)
    {
        return Err(unsupported());
    }
    deerflow.insert(
        "promptSubmission".to_owned(),
        json!({"version":1,"lookupMethod":prompt::LOOKUP_METHOD}),
    );
    let mut methods = HashSet::new();
    if let Some(public) = initialized
        .meta
        .as_ref()
        .and_then(|meta| meta.get("deerflow"))
    {
        collect_methods(public, &mut methods);
    }
    let prompt =
        schema_v2::PromptCapabilities::try_from(initialized.agent_capabilities.prompt_capabilities)
            .map_err(conversion_error)?;
    let mut mcp = schema_v2::McpCapabilities::new().stdio(schema_v2::McpStdioCapabilities::new());
    if initialized.agent_capabilities.mcp_capabilities.http {
        mcp = mcp.http(schema_v2::McpHttpCapabilities::new());
    }
    let mut session = schema_v2::SessionCapabilities::new()
        .prompt(prompt)
        .mcp(mcp);
    if initialized
        .agent_capabilities
        .session_capabilities
        .delete
        .is_some()
    {
        session = session.delete(schema_v2::SessionDeleteCapabilities::new());
    }
    if initialized.agent_capabilities.session_capabilities.additional_directories.is_some() {
        session = session.additional_directories(schema_v2::SessionAdditionalDirectoriesCapabilities::new());
    }
    let mut inner = state.inner.lock().expect("v2 facade state poisoned");
    inner.frontend = Some(frontend);
    inner.extension_methods = methods;
    Ok(schema_v2::InitializeResponse::new(
        request.protocol_version,
        schema_v2::Implementation::new("deerflow-acp-v2", env!("CARGO_PKG_VERSION"))
            .title("DeerFlow Portable"),
    )
    .capabilities(schema_v2::AgentCapabilities::new().session(session))
    .meta(initialized.meta))
}

impl FacadeState {
    pub(super) fn forward_question(
        &self,
        request: UntypedMessage,
        responder: Responder<Value>,
    ) -> agent_client_protocol::Result<Handled<(UntypedMessage, Responder<Value>)>> {
        if request.method() != ASK_USER {
            return Ok(Handled::No {
                message: (request, responder),
                retry: false,
            });
        }
        let session_id = request
            .params()
            .get("sessionId")
            .and_then(Value::as_str)
            .ok_or_else(|| Error::invalid_params().data("missing question sessionId"))?
            .to_owned();
        self.forward_interaction(
            session_id,
            request,
            responder,
            json!({"outcome": "cancelled"}),
            Ok,
        )?;
        Ok(Handled::Yes)
    }

    pub(super) fn forward_interaction<Req: JsonRpcRequest, R: JsonRpcResponse>(
        &self,
        session_id: String,
        request: Req,
        responder: Responder<R>,
        cancelled: R,
        convert: impl FnOnce(Req::Response) -> agent_client_protocol::Result<R> + Send + 'static,
    ) -> agent_client_protocol::Result<()> {
        let mut inner = self.inner.lock().expect("v2 facade state poisoned");
        let Some(frontend) = inner.frontend.clone() else {
            return responder.respond(cancelled);
        };
        let Some(session) = inner.sessions.get_mut(&session_id).filter(|s| !s.closing) else {
            return responder.respond(cancelled);
        };
        let pending = frontend
            .send_request(request)
            .forward_cancellation_from(responder.cancellation());
        let id = pending.id().clone();
        let foreground = session.prompts.is_running();
        session.interactions.insert(id.clone(), foreground);
        if foreground {
            send_update(
                &frontend,
                session_id.as_str(),
                schema_v2::SessionUpdate::StateUpdate(schema_v2::StateUpdate::RequiresAction(
                    schema_v2::RequiresActionStateUpdate::new(),
                )),
            )?;
        }
        let state = self.clone();
        pending.on_receiving_result(async move |response| {
            let mut inner = state.inner.lock().expect("v2 facade state poisoned");
            let Some(session) = inner.sessions.get_mut(&session_id) else {
                return responder.respond(cancelled);
            };
            let Some(foreground) = session.interactions.remove(&id) else {
                return responder.respond(cancelled);
            };
            if foreground
                && !session.interactions.values().any(|active| *active)
                && session.prompts.is_running()
                && !session.closing
            {
                send_update(
                    &frontend,
                    session_id.as_str(),
                    schema_v2::SessionUpdate::StateUpdate(schema_v2::StateUpdate::Running(
                        schema_v2::RunningStateUpdate::new(),
                    )),
                )?;
            }
            responder.respond_with_result(response.and_then(convert))
        })
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn permission_result_translates_only_its_protocol_metadata() {
        let mut frame = TransportFrame::Single(RawJsonRpcMessage::Response(v1::Response::Result {
            id: v1::RequestId::Number(7),
            result: json!({
                "_meta": {"io.github.omengye.deerflow/sealedCredential":{"ciphertext":"opaque"}, "other/example": 3},
                "outcome": {"_meta": {"deerflow": "tool-owned"}}
            }),
        }));
        wire_metadata(&mut frame, false);
        let TransportFrame::Single(RawJsonRpcMessage::Response(v1::Response::Result {
            result,
            ..
        })) = frame
        else {
            unreachable!()
        };
        assert_eq!(
            result["_meta"],
            json!({"sealedCredential":{"ciphertext":"opaque"}, "other/example":3})
        );
        assert_eq!(result["outcome"]["_meta"], json!({"deerflow":"tool-owned"}));
    }
}
