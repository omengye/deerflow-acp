use anyhow::{Context as _, anyhow, bail};
use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use uuid::Uuid;

use crate::WireDriverEvent;
use crate::computer_use::{ComputerTarget, ComputerUsePhase, ComputerUseState};
use crate::model::{ActivityKind, DriverEvent, PermissionOption, UserInputQuestion};

pub fn decode_enum<T: DeserializeOwned>(value: &str) -> anyhow::Result<T> {
    serde_json::from_value(Value::String(value.to_owned()))
        .with_context(|| format!("invalid protocol enum value {value:?}"))
}

pub fn encode_enum<T: Serialize>(value: T) -> anyhow::Result<String> {
    serde_json::to_value(value)?
        .as_str()
        .map(str::to_owned)
        .ok_or_else(|| anyhow!("protocol enum did not serialize as a string"))
}

pub fn event_to_wire(event: DriverEvent) -> anyhow::Result<WireDriverEvent> {
    let (kind, payload) = match event {
        DriverEvent::RuntimeEventCursorAdvanced(_) => {
            bail!("client-only runtime cursors cannot be sent by the daemon")
        }
        DriverEvent::LocalSessionAttachmentFailed(_) => {
            bail!("local session attachment failures cannot be sent by the daemon")
        }
        DriverEvent::LocalUserInputResult { .. } => bail!("local answer receipts cannot be broadcast"),
        DriverEvent::Connected { provider_cursor } => {
            ("connected", serde_json::to_value(provider_cursor)?)
        }
        DriverEvent::AgentPresetSelected(preset) => {
            ("agentPresetSelected", serde_json::to_value(preset)?)
        }
        DriverEvent::ToolApprovalChanged(mode) => ("toolApprovalChanged", Value::String(mode)),
        DriverEvent::DeerFlowModelsChanged {
            models,
            model,
            reasoning_effort,
            thinking_mode,
        } => (
            "deerflowModelsChanged",
            json!({"models": models, "model": model, "reasoningEffort": reasoning_effort, "thinkingMode": thinking_mode}),
        ),
        DriverEvent::AutoTitleUpdated(title) => ("autoTitleUpdated", serde_json::to_value(title)?),
        DriverEvent::AvailableCommands(commands) => {
            ("availableCommands", serde_json::to_value(commands)?)
        }
        DriverEvent::TurnStarted => ("turnStarted", Value::Null),
        DriverEvent::TurnParked => ("turnParked", Value::Null),
        DriverEvent::TextDelta(text) => ("textDelta", Value::String(text)),
        DriverEvent::AcpMessage(patch) => {
            let kind = if patch.reasoning { "reasoningDelta" } else { "textDelta" };
            let (delta, edit) = if patch.legacy_delta { (patch.text, None) } else { (String::new(), Some(patch.text)) };
            let mut wire = WireDriverEvent::new(kind, Value::String(delta));
            wire.acp_message = Some(crate::protocol::WireMessagePatch {
                message_id: patch.message_id, replace: patch.replace, text: edit,
            });
            return Ok(wire);
        }
        DriverEvent::ReasoningDelta(text) => ("reasoningDelta", Value::String(text)),
        DriverEvent::Activity {
            id,
            kind,
            title,
            detail,
            complete,
        } => (
            "activity",
            json!({
                "id": id,
                "kind": kind,
                "title": title,
                "detail": detail,
                "complete": complete,
            }),
        ),
        DriverEvent::RichActivity(activity) => ("richActivity", serde_json::to_value(activity)?),
        DriverEvent::BackgroundWork(work) => ("backgroundWork", serde_json::to_value(work)?),
        DriverEvent::DeerFlowTasks(event) => ("deerflowTasks", serde_json::to_value(event)?),
        DriverEvent::Permission {
            request_id,
            external_acp_parent_id,
            title,
            detail,
            options,
        } => (
            "permission",
            json!({
                "requestId": request_id,
                "externalAcpParentId": external_acp_parent_id,
                "title": title,
                "detail": detail,
                "options": options,
            }),
        ),
        DriverEvent::PermissionResolved { request_id } => (
            "permissionResolved",
            json!({ "requestId": request_id }),
        ),
        DriverEvent::UserInputRequested {
            request_id,
            questions,
        } => (
            "userInputRequested",
            json!({
                "requestId": request_id,
                "questions": questions,
            }),
        ),
        DriverEvent::ComputerUseUpdated(state) => (
            "computerUseUpdated",
            serde_json::to_value(ComputerUseWire {
                target: state.target,
                phase: state.phase,
                visible: state.visible,
                image_url: state.image_url,
            })?,
        ),
        DriverEvent::PromptSubmitted {
            message,
            turn_id,
            message_id,
        } => (
            "promptSubmitted",
            json!({ "message": message, "turnId": turn_id, "messageId": message_id }),
        ),
        DriverEvent::SteeringCapability { supported, run_id } => (
            "steeringCapability",
            json!({ "supported": supported, "runId": run_id }),
        ),
        DriverEvent::ConversationCapability { supported } => {
            ("conversationCapability", json!({ "supported": supported }))
        }
        DriverEvent::ModelRetry(retry) => ("modelRetry", serde_json::to_value(retry)?),
        DriverEvent::SteeringUpdated(update) => ("steeringUpdated", serde_json::to_value(update)?),
        DriverEvent::SteerAccepted { message } => ("steerAccepted", json!({ "message": message })),
        DriverEvent::SteerRejected { message, reason } => (
            "steerRejected",
            json!({ "message": message, "reason": reason }),
        ),
        DriverEvent::UsageUpdated {
            context_tokens,
            context_window,
            compaction_threshold,
            output_reserve,
            estimate_scale,
            breakdown,
        } => (
            "usageUpdated",
            json!({
                "contextTokens": context_tokens,
                "contextWindow": context_window,
                "compactionThreshold": compaction_threshold,
                "outputReserve": output_reserve,
                "estimateScale": estimate_scale,
                "breakdown": breakdown,
            }),
        ),
        DriverEvent::TurnCancelled => ("turnFinished", json!({"success": true, "cancelled": true})),
        DriverEvent::TurnFinished { success, summary } => (
            "turnFinished",
            json!({ "success": success, "summary": summary }),
        ),
        DriverEvent::Diagnostic(diagnostic) => {
            let mut wire = WireDriverEvent::new("error", Value::String(diagnostic.to_string()));
            wire.diagnostic = Some(diagnostic);
            return Ok(wire);
        }
        DriverEvent::Error(error) => ("error", Value::String(error)),
        DriverEvent::ProcessExited => ("processExited", Value::Null),
    };
    Ok(WireDriverEvent::new(kind, payload))
}

pub fn event_from_wire(event: WireDriverEvent) -> anyhow::Result<DriverEvent> {
    if let Some(patch) = event.acp_message && matches!(event.kind.as_str(), "textDelta" | "reasoningDelta") {
        let legacy_delta = patch.text.is_none();
        let text = match patch.text { Some(edit) => edit, None => serde_json::from_value(event.payload)? };
        return Ok(DriverEvent::AcpMessage(crate::model::AcpMessage {
            message_id: patch.message_id, replace: patch.replace, reasoning: event.kind == "reasoningDelta", text, legacy_delta,
        }));
    }
    let payload = event.payload;
    Ok(match event.kind.as_str() {
        "connected" => DriverEvent::Connected {
            provider_cursor: serde_json::from_value(payload)?,
        },
        "agentPresetSelected" => DriverEvent::AgentPresetSelected(serde_json::from_value(payload)?),
        "toolApprovalChanged" => DriverEvent::ToolApprovalChanged(serde_json::from_value(payload)?),
        "deerflowModelsChanged" => DriverEvent::DeerFlowModelsChanged {
            models: serde_json::from_value(payload["models"].clone())?,
            model: serde_json::from_value(payload["model"].clone())?,
            reasoning_effort: serde_json::from_value(payload["reasoningEffort"].clone())?,
            thinking_mode: serde_json::from_value(payload["thinkingMode"].clone())?,
        },
        "autoTitleUpdated" => DriverEvent::AutoTitleUpdated(serde_json::from_value(payload)?),
        "availableCommands" => DriverEvent::AvailableCommands(serde_json::from_value(payload)?),
        "turnStarted" => DriverEvent::TurnStarted,
        "turnParked" => DriverEvent::TurnParked,
        "textDelta" => DriverEvent::TextDelta(serde_json::from_value(payload)?),
        "reasoningDelta" => DriverEvent::ReasoningDelta(serde_json::from_value(payload)?),
        "activity" => {
            let activity: ActivityWire = serde_json::from_value(payload)?;
            DriverEvent::Activity {
                id: activity.id,
                kind: activity.kind,
                title: activity.title,
                detail: activity.detail,
                complete: activity.complete,
            }
        }
        "richActivity" => DriverEvent::RichActivity(serde_json::from_value(payload)?),
        "backgroundWork" => DriverEvent::BackgroundWork(serde_json::from_value(payload)?),
        "deerflowTasks" => DriverEvent::DeerFlowTasks(serde_json::from_value(payload)?),
        "permission" => {
            let permission: PermissionWire = serde_json::from_value(payload)?;
            DriverEvent::Permission {
                request_id: permission.request_id,
                external_acp_parent_id: permission.external_acp_parent_id,
                title: permission.title,
                detail: permission.detail,
                options: permission.options,
            }
        }
        "permissionResolved" => DriverEvent::PermissionResolved {
            request_id: serde_json::from_value(payload["requestId"].clone())?,
        },
        "userInputRequested" => {
            let request: UserInputWire = serde_json::from_value(payload)?;
            DriverEvent::UserInputRequested {
                request_id: request.request_id,
                questions: request.questions,
            }
        }
        "computerUseUpdated" => {
            let state: ComputerUseWire = serde_json::from_value(payload)?;
            DriverEvent::ComputerUseUpdated(ComputerUseState {
                target: state.target,
                phase: state.phase,
                visible: state.visible,
                image_url: state.image_url,
            })
        }
        "promptSubmitted" => {
            let submitted: SubmittedPromptWire = serde_json::from_value(payload)?;
            DriverEvent::PromptSubmitted {
                message: submitted.message,
                turn_id: submitted.turn_id,
                message_id: submitted.message_id,
            }
        }
        "steeringCapability" => DriverEvent::SteeringCapability {
            supported: payload["supported"].as_bool().unwrap_or(false),
            run_id: payload["runId"].as_str().map(str::to_owned),
        },
        "conversationCapability" => DriverEvent::ConversationCapability {
            supported: payload["supported"].as_bool().unwrap_or(false),
        },
        "modelRetry" => DriverEvent::ModelRetry(serde_json::from_value(payload)?),
        "steeringUpdated" => DriverEvent::SteeringUpdated(serde_json::from_value(payload)?),
        "steerAccepted" => {
            let steer: AcceptedSteerWire = serde_json::from_value(payload)?;
            DriverEvent::SteerAccepted {
                message: steer.message,
            }
        }
        "steerRejected" => {
            let steer: RejectedSteerWire = serde_json::from_value(payload)?;
            DriverEvent::SteerRejected {
                message: steer.message,
                reason: steer.reason,
            }
        }
        "usageUpdated" => {
            let usage: UsageWire = serde_json::from_value(payload)?;
            DriverEvent::UsageUpdated {
                context_tokens: usage.context_tokens,
                context_window: usage.context_window,
                compaction_threshold: usage.compaction_threshold,
                output_reserve: usage.output_reserve,
                estimate_scale: usage.estimate_scale,
                breakdown: usage.breakdown,
            }
        }
        "turnFinished" => {
            let finished: TurnFinishedWire = serde_json::from_value(payload)?;
            if finished.cancelled && finished.success {
                DriverEvent::TurnCancelled
            } else {
                DriverEvent::TurnFinished { success: finished.success, summary: finished.summary }
            }
        }
        "error" => match event.diagnostic {
            Some(diagnostic) => DriverEvent::Diagnostic(diagnostic),
            None => DriverEvent::Error(serde_json::from_value(payload)?),
        },
        "processExited" => DriverEvent::ProcessExited,
        kind => bail!("daemon sent an unsupported driver event {kind:?}"),
    })
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct SubmittedPromptWire {
    message: String,
    turn_id: Uuid,
    message_id: Uuid,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct ActivityWire {
    id: Option<String>,
    kind: ActivityKind,
    title: String,
    detail: Option<String>,
    complete: bool,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct PermissionWire {
    request_id: String,
    external_acp_parent_id: Option<String>,
    title: String,
    detail: String,
    options: Vec<PermissionOption>,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct UserInputWire {
    request_id: String,
    questions: Vec<UserInputQuestion>,
}

#[derive(Deserialize, Serialize)]
#[serde(rename_all = "camelCase")]
struct ComputerUseWire {
    target: Option<ComputerTarget>,
    phase: ComputerUsePhase,
    visible: bool,
    image_url: Option<String>,
}

#[derive(Deserialize)]
struct AcceptedSteerWire {
    message: String,
}

#[derive(Deserialize)]
struct RejectedSteerWire {
    message: String,
    reason: String,
}

#[derive(Deserialize)]
#[serde(rename_all = "camelCase")]
struct UsageWire {
    context_tokens: Option<u64>,
    context_window: Option<u64>,
    #[serde(default)]
    compaction_threshold: Option<u64>,
    #[serde(default)]
    output_reserve: Option<u64>,
    #[serde(default)]
    estimate_scale: Option<f64>,
    #[serde(default)]
    breakdown: Option<crate::model::ContextBreakdown>,
}

#[derive(Deserialize)]
struct TurnFinishedWire {
    success: bool,
    #[serde(default)]
    cancelled: bool,
    summary: Option<String>,
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn model_retry_wire_and_expiry() {
        let event = DriverEvent::ModelRetry(crate::model::ModelRetry {
            attempt: 2,
            limit: 6,
            status_code: 503,
            retry_at_ms: 10_300,
        });
        let wire = event_to_wire(event).unwrap();
        assert_eq!(wire.kind, "modelRetry");
        assert_eq!(wire.payload["retryAtMs"], 10_300);
        let DriverEvent::ModelRetry(mut retry) = event_from_wire(wire).unwrap() else {
            panic!("retry event changed type")
        };
        assert_eq!(retry.status_code, 503);
        assert_eq!(retry.seconds_left(8000), Some(3));
        assert_eq!(retry.seconds_left(10_300), None);
        assert_eq!(retry.seconds_left(10_299), Some(1));
        retry.attempt = 0;
        assert_eq!(retry.seconds_left(8000), None);
        retry.attempt = 7;
        assert_eq!(retry.seconds_left(8000), None);
        retry.attempt = 1;
        retry.retry_at_ms = u64::MAX;
        assert_eq!(retry.seconds_left(0), None);
    }

    #[test]
    fn acp_patches_preserve_legacy_delta_payloads() {
        for (reasoning, replace, legacy_delta, text) in [
            (false, false, true, "hello"),
            (false, true, true, "initial snapshot"),
            (true, true, false, "corrected"),
            (true, true, false, ""),
            (false, false, false, "second block of a correction"),
        ] {
            let event = DriverEvent::AcpMessage(crate::model::AcpMessage {
                message_id: "one".into(), reasoning, replace, legacy_delta, text: text.into(),
            });
            let wire = event_to_wire(event).unwrap();
            assert_eq!(wire.kind, if reasoning {"reasoningDelta"} else {"textDelta"});
            assert_eq!(wire.payload, json!(if legacy_delta {text} else {""}));
            let mut plain = serde_json::to_value(&wire).unwrap();
            plain.as_object_mut().unwrap().remove("acpMessage");
            let legacy = event_from_wire(serde_json::from_value(plain).unwrap()).unwrap();
            assert!(matches!(legacy, DriverEvent::ReasoningDelta(s) | DriverEvent::TextDelta(s)
                if s == if legacy_delta {text} else {""}));
            assert!(matches!(event_from_wire(wire).unwrap(), DriverEvent::AcpMessage(p)
                if p.message_id == "one" && p.text == text && p.reasoning == reasoning && p.replace == replace && p.legacy_delta == legacy_delta));
        }
    }

    #[test]
    fn cancelled_turn_round_trips_without_changing_an_older_completion() {
        let wire = event_to_wire(DriverEvent::TurnCancelled).unwrap();
        assert_eq!(wire.kind, "turnFinished");
        assert_eq!(wire.payload["success"], true);
        assert!(matches!(event_from_wire(wire).unwrap(), DriverEvent::TurnCancelled));
        let legacy = WireDriverEvent::new("turnFinished", json!({"success":true}));
        assert!(matches!(event_from_wire(legacy).unwrap(), DriverEvent::TurnFinished { success: true, .. }));
    }

    #[test]
    fn external_acp_permission_keeps_parent_identity_separate_from_approval_id() {
        let permission = DriverEvent::Permission {
            request_id: "approval".into(),
            external_acp_parent_id: Some("parent/one".into()),
            title: "external_acp/agy/read".into(),
            detail: String::new(),
            options: Vec::new(),
        };
        let mut wire = event_to_wire(permission).unwrap();
        assert!(matches!(event_from_wire(wire.clone()).unwrap(),
            DriverEvent::Permission { request_id, external_acp_parent_id: Some(parent), .. }
            if request_id == "approval" && parent == "parent/one"));
        wire.payload.as_object_mut().unwrap().remove("externalAcpParentId");
        assert!(matches!(event_from_wire(wire).unwrap(),
            DriverEvent::Permission { external_acp_parent_id: None, .. }));
    }

    #[test]
    fn resolved_permission_round_trips_with_only_its_request_identity() {
        let event = DriverEvent::PermissionResolved { request_id: "enrollment-id".into() };
        let wire = event_to_wire(event).unwrap();
        assert_eq!(wire.kind, "permissionResolved");
        assert_eq!(wire.payload, json!({"requestId":"enrollment-id"}));
        assert!(matches!(event_from_wire(wire).unwrap(),
            DriverEvent::PermissionResolved { request_id } if request_id == "enrollment-id"));
    }

    #[test]
    fn session_reasoning_authority_survives_wire_round_trip() {
        let event = DriverEvent::DeerFlowModelsChanged {
            models: vec![crate::model::ProviderModel::new("a", "A")],
            model: Some("a".into()),
            reasoning_effort: Some("high".into()),
            thinking_mode: Some("off".into()),
        };
        let wire = event_to_wire(event).unwrap();
        assert!(
            matches!(event_from_wire(wire).unwrap(), DriverEvent::DeerFlowModelsChanged { models, model, reasoning_effort, thinking_mode }
            if models.len() == 1 && model.as_deref() == Some("a") && reasoning_effort.as_deref() == Some("high") && thinking_mode.as_deref() == Some("off"))
        );
    }

    #[test]
    fn tool_approval_authority_survives_wire_round_trip() {
        for mode in ["ask", "auto", "full_access", "off"] {
            let wire = event_to_wire(DriverEvent::ToolApprovalChanged(mode.into())).unwrap();
            assert_eq!(wire.kind, "toolApprovalChanged");
            assert!(
                matches!(event_from_wire(wire).unwrap(), DriverEvent::ToolApprovalChanged(actual) if actual == mode)
            );
        }
    }

    #[test]
    fn conversation_capability_round_trip_preserves_refusal() {
        for supported in [false, true] {
            let wire = event_to_wire(DriverEvent::ConversationCapability { supported }).unwrap();
            assert_eq!(wire.kind, "conversationCapability");
            assert!(
                matches!(event_from_wire(wire).unwrap(), DriverEvent::ConversationCapability { supported: actual } if actual == supported)
            );
        }
    }
    use crate::model::{UserInputOption, UserInputQuestion};

    #[test]
    fn structured_user_input_round_trips_through_the_daemon_wire() {
        let wire = event_to_wire(DriverEvent::UserInputRequested {
            request_id: "request-1".into(),
            questions: vec![UserInputQuestion {
                id: "deployment".into(),
                header: "Environment".into(),
                question: "Where should this deploy?".into(),
                options: vec![UserInputOption {
                    label: "Preview".into(),
                    description: Some("Create a preview deployment".into()),
                }],
                multi_select: false,
            }],
        })
        .unwrap();
        assert_eq!(wire.kind, "userInputRequested");

        let DriverEvent::UserInputRequested {
            request_id,
            questions,
        } = event_from_wire(wire).unwrap()
        else {
            panic!("the event changed variants during its wire round trip");
        };
        assert_eq!(request_id, "request-1");
        assert_eq!(questions[0].id, "deployment");
        assert_eq!(questions[0].options[0].label, "Preview");
    }

    #[test]
    fn deerflow_context_usage_breakdown_survives_wire_round_trip() {
        let breakdown = crate::model::ContextBreakdown {
            system: 1200,
            skills: 3400,
            tool_schemas: 2100,
            mcp_tool_schemas: 5600,
            history: 18000,
            tool_outputs: 7500,
            media: 4096,
        };
        let wire = event_to_wire(DriverEvent::UsageUpdated {
            context_tokens: Some(42000),
            context_window: Some(128000),
            compaction_threshold: Some(90000),
            output_reserve: Some(8000),
            estimate_scale: Some(1.25),
            breakdown: Some(breakdown),
        })
        .unwrap();
        assert_eq!(wire.kind, "usageUpdated");
        assert!(matches!(
            event_from_wire(wire).unwrap(),
            DriverEvent::UsageUpdated {
                context_tokens: Some(42000),
                context_window: Some(128000),
                compaction_threshold: Some(90000),
                output_reserve: Some(8000),
                estimate_scale: Some(scale),
                breakdown: Some(actual),
            } if (scale - 1.25).abs() < f64::EPSILON && actual == breakdown
        ));
    }
}
