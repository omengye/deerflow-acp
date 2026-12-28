use std::net::TcpListener;
use waku_protocol::{ClientMessage, Command, ResponseOutcome, ResponsePayload, ServerMessage};

// Waku starts with its daemon's preferences, projects and drafts. The test
// daemon has no sessions and never forwards requests to a real service.
pub(super) fn fixture_daemon(
    profile: &std::path::Path,
    mut manage: impl FnMut(&serde_json::Value) -> Option<serde_json::Value> + Send + 'static,
) -> waku_client::DaemonSupervisor {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let address = listener.local_addr().unwrap().to_string();
    let root = profile.to_owned();
    std::thread::spawn(move || {
        let (stream, _) = listener.accept().unwrap();
        let mut socket = tungstenite::accept(stream).unwrap();
        while let Ok(frame) = socket.read() {
            if !frame.is_text() {
                break;
            }
            let message = serde_json::from_str(frame.to_text().unwrap()).unwrap();
            let response = match message {
                ClientMessage::Shutdown => break,
                ClientMessage::Hello { .. } => ServerMessage::Hello {
                    protocol_version: waku_protocol::PROTOCOL_VERSION,
                    daemon_version: "settings-fixture".into(),
                },
                ClientMessage::Request(request) => {
                    let payload = match request.command {
                        Command::GetSettings => ResponsePayload::Settings {
                            settings: Default::default(),
                        },
                        Command::LoadComposerDrafts => ResponsePayload::ComposerDrafts {
                            drafts: Default::default(),
                        },
                        Command::LoadTaskState => ResponsePayload::TaskState {
                            projects: Vec::new(),
                            sessions: Vec::new(),
                            default_cwd: root.clone(),
                            projectless_root: Some(root.clone()),
                        },
                        Command::HydrateSession { .. } => {
                            ResponsePayload::Session { session: None }
                        }
                        Command::Start { .. } => ResponsePayload::Started {
                            supports_steer: false,
                        },
                        Command::ReplayEvents { .. } => ResponsePayload::ReplayEvents {
                            epoch: uuid::Uuid::nil(),
                            events: Vec::new(),
                            through_sequence: 0,
                            next_sequence: 0,
                            has_more: false,
                        },
                        Command::DeerFlow { operation, input }
                            if matches!(operation.as_str(), "manage" | "manage-envelope") => {
                            manage(&input)
                                .map(|data| ResponsePayload::DeerFlow { data })
                                .unwrap_or(ResponsePayload::Ack)
                        }
                        _ => ResponsePayload::Ack,
                    };
                    ServerMessage::Response {
                        request_id: request.request_id,
                        outcome: ResponseOutcome::Ok { payload },
                    }
                }
            };
            if socket
                .send(tungstenite::Message::Text(
                    serde_json::to_string(&response).unwrap().into(),
                ))
                .is_err()
            {
                break;
            }
        }
    });
    waku_client::DaemonSupervisor::connect(&address, "fixture".into()).unwrap()
}
