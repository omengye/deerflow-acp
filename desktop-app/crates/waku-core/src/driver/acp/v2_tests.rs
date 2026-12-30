use std::time::Duration;

use agent_client_protocol::schema::{v1, v2};
use agent_client_protocol::{Channel, Client, ConnectTo, TransportFrame};
use futures::StreamExt as _;
use serde_json::{Value, json};

use super::DesktopAgent;

// Drive the same ConnectTo implementation used with the desktop subprocess.
// Both endpoints see JSON-RPC exactly as their respective SDK would receive it.
struct Peers {
    desktop: Channel,
    agent: Channel,
    _connection: smol::Task<agent_client_protocol::Result<()>>,
}

impl Peers {
    fn new() -> Self {
        let (agent_transport, agent) = Channel::duplex();
        let (desktop, connection) =
            ConnectTo::<Client>::into_channel_and_future(DesktopAgent::new(agent_transport));
        Self {
            desktop,
            agent,
            _connection: smol::spawn(connection),
        }
    }

    async fn offer(&mut self) -> Value {
        let initialize = request(
            1,
            "initialize",
            json!({
                "protocolVersion": 1,
                "clientCapabilities": {"_meta": {"deerflow": {"userInput": true}}},
                "clientInfo": {"name": "waku", "version": "0.1.0"}
            }),
        );
        send(&self.desktop, initialize.clone());
        let offer = receive(&mut self.agent).await;
        assert_eq!(offer["method"], "initialize");
        assert_eq!(offer["params"]["protocolVersion"], 2);
        assert_eq!(offer["params"]["info"], initialize["params"]["clientInfo"]);
        assert_eq!(
            offer["params"]["clientInfo"],
            initialize["params"]["clientInfo"]
        );
        assert_eq!(
            offer["params"]["clientCapabilities"],
            initialize["params"]["clientCapabilities"]
        );
        assert_eq!(
            offer["params"]["capabilities"]["_meta"],
            json!({"io.github.omengye.deerflow/extensions":{"userInput":true}})
        );
        let _: v2::InitializeRequest = serde_json::from_value(offer["params"].clone()).unwrap();
        initialize
    }

    async fn negotiate_v2(&mut self) {
        self.offer().await;
        send(
            &self.agent,
            result(
                1,
                json!({
                    "protocolVersion": 2, "info": {"name": "fixture", "version": "2"},
                    "capabilities": {"session": {"prompt": {"image": {}}, "delete": {}}},
                    "_meta": {"io.github.omengye.deerflow/extensions": {"testVersion": 2}}
                }),
            ),
        );
        let reply = receive(&mut self.desktop).await;
        assert_eq!(reply["id"], 1);
        let init: v1::InitializeResponse = serde_json::from_value(reply["result"].clone()).unwrap();
        assert_eq!(init.agent_info.unwrap().name, "fixture");
        assert!(init.agent_capabilities.prompt_capabilities.image);
        assert!(
            init.agent_capabilities
                .session_capabilities
                .resume
                .is_some()
        );
        assert_eq!(reply["result"]["_meta"]["deerflow"]["testVersion"], 2);
    }
}

fn request(id: i64, method: &str, params: Value) -> Value {
    json!({"jsonrpc":"2.0","id":id,"method":method,"params":params})
}

fn result(id: i64, body: Value) -> Value {
    json!({"jsonrpc":"2.0","id":id,"result":body})
}

fn update(session: &str, body: Value) -> Value {
    json!({"jsonrpc":"2.0","method":"session/update","params":{"sessionId":session,"update":body}})
}

fn send(peer: &Channel, frame: Value) {
    let message = serde_json::from_value(frame).unwrap();
    peer.tx
        .unbounded_send(TransportFrame::Single(message))
        .unwrap();
}

async fn receive(peer: &mut Channel) -> Value {
    let frame = peer
        .rx
        .next()
        .await
        .expect("peer closed before expected frame");
    let TransportFrame::Single(message) = frame else {
        panic!("expected a single JSON-RPC message, got {frame:?}");
    };
    serde_json::to_value(message).unwrap()
}

fn run(scenario: impl Future<Output = ()>) {
    smol::block_on(smol::future::or(scenario, async {
        smol::Timer::after(Duration::from_secs(5)).await;
        panic!("timed out waiting for a desktop ACP frame");
    }));
}

#[test]
fn v2_image_prompt_is_pending_through_text_and_permission_until_its_session_is_idle() {
    run(async {
        let mut peers = Peers::new();
        peers.negotiate_v2().await;
        send(
            &peers.desktop,
            request(
                2,
                "session/new",
                json!({"cwd":"/workspace","mcpServers":[]}),
            ),
        );
        let create = receive(&mut peers.agent).await;
        assert_eq!(create["method"], "session/new");
        let _: v2::NewSessionRequest = serde_json::from_value(create["params"].clone()).unwrap();
        send(
            &peers.agent,
            result(
                2,
                json!({"sessionId":"s","configOptions":[{
                    "configId":"model","name":"Model","type":"select","currentValue":"test",
                    "options":[{"value":"test","name":"Test"}]
                }]}),
            ),
        );
        let created = receive(&mut peers.desktop).await;
        let session: v1::NewSessionResponse =
            serde_json::from_value(created["result"].clone()).unwrap();
        assert_eq!(session.session_id.to_string(), "s");
        assert_eq!(session.config_options.unwrap()[0].id.to_string(), "model");

        let blocks = json!([{"type":"text","text":"inspect image"},
            {"type":"image","data":"AQID","mimeType":"image/png"}]);
        send(
            &peers.desktop,
            request(
                3,
                "session/prompt",
                json!({"sessionId":"s","prompt":blocks}),
            ),
        );
        let prompt = receive(&mut peers.agent).await;
        assert_eq!(prompt["params"]["prompt"], blocks);
        let _: v2::PromptRequest = serde_json::from_value(prompt["params"].clone()).unwrap();
        send(&peers.agent, result(3, json!({"messageId":"user-1"})));
        send(
            &peers.agent,
            update(
                "s",
                json!({"sessionUpdate":"state_update","state":"running"}),
            ),
        );
        send(
            &peers.agent,
            update(
                "other",
                json!({"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn"}),
            ),
        );
        send(
            &peers.agent,
            update(
                "s",
                json!({"sessionUpdate":"agent_message","messageId":"assistant-1",
            "content":[{"type":"text","text":"one"},{"type":"text","text":"two"}]}),
            ),
        );
        for expected in ["one", "two"] {
            let frame = receive(&mut peers.desktop).await;
            assert_eq!(frame["method"], "session/update", "{frame}");
            let _: v1::SessionNotification =
                serde_json::from_value(frame["params"].clone()).unwrap();
            assert_eq!(
                frame["params"]["update"]["sessionUpdate"],
                "agent_message_chunk"
            );
            assert_eq!(frame["params"]["update"]["content"]["text"], expected);
        }
        send(
            &peers.agent,
            request(
                99,
                "session/request_permission",
                json!({
                    "sessionId":"s","title":"Edit file",
                    "subject":{"type":"tool_call","toolCall":{"toolCallId":"edit-1","title":"Edit file"}},
                    "options":[{"kind":"allow_once","name":"Allow once","optionId":"allow"}]
                }),
            ),
        );
        let permission = receive(&mut peers.desktop).await;
        assert_eq!(permission["method"], "session/request_permission");
        assert_eq!(permission["id"], 99);
        let _: v1::RequestPermissionRequest =
            serde_json::from_value(permission["params"].clone()).unwrap();
        assert_eq!(permission["params"]["toolCall"]["toolCallId"], "edit-1");
        let decision = result(
            99,
            json!({"outcome":{"outcome":"selected","optionId":"allow"}}),
        );
        send(&peers.desktop, decision.clone());
        assert_eq!(receive(&mut peers.agent).await, decision);

        send(
            &peers.agent,
            update(
                "s",
                json!({"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn"}),
            ),
        );
        let done = receive(&mut peers.desktop).await;
        assert_eq!(done["id"], 3);
        assert_eq!(done["result"]["stopReason"], "end_turn");
    });
}

#[test]
fn resumed_session_snapshot_does_not_finish_the_next_prompt_and_cancel_waits_for_idle() {
    run(async {
        let mut peers = Peers::new();
        peers.negotiate_v2().await;
        send(
            &peers.desktop,
            request(
                2,
                "session/resume",
                json!({"sessionId":"stored","cwd":"/workspace","mcpServers":[]}),
            ),
        );
        let resume = receive(&mut peers.agent).await;
        assert_eq!(resume["method"], "session/resume");
        assert_eq!(resume["params"]["sessionId"], "stored");
        let _: v2::ResumeSessionRequest = serde_json::from_value(resume["params"].clone()).unwrap();
        send(
            &peers.agent,
            update(
                "stored",
                json!({"sessionUpdate":"state_update","state":"idle"}),
            ),
        );
        send(&peers.agent, result(2, json!({})));
        assert_eq!(receive(&mut peers.desktop).await["id"], 2);

        send(
            &peers.desktop,
            request(
                3,
                "session/prompt",
                json!({"sessionId":"stored","prompt":[{"type":"text","text":"retry"}]}),
            ),
        );
        assert_eq!(receive(&mut peers.agent).await["id"], 3);
        send(
            &peers.agent,
            result(3, json!({"messageId":"new-user-message"})),
        );
        send(
            &peers.agent,
            update(
                "stored",
                json!({"sessionUpdate":"state_update","state":"running"}),
            ),
        );
        let cancel =
            json!({"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"stored"}});
        send(&peers.desktop, cancel.clone());
        assert_eq!(receive(&mut peers.agent).await, cancel);
        send(
            &peers.agent,
            update(
                "stored",
                json!({"sessionUpdate":"state_update","state":"idle","stopReason":"cancelled"}),
            ),
        );
        let done = receive(&mut peers.desktop).await;
        assert_eq!(done["id"], 3);
        assert_eq!(done["result"]["stopReason"], "cancelled");
    });
}

#[test]
fn late_ack_after_cancel_preserves_the_successor_prompts_own_completion() {
    run(async {
        let mut peers = Peers::new();
        peers.negotiate_v2().await;
        let prompt = |id, text: &str| {
            request(
                id,
                "session/prompt",
                json!({"sessionId":"s","prompt":[{"type":"text","text":text}]}),
            )
        };
        let state = |name: &str| update("s", json!({"sessionUpdate":"state_update","state":name}));
        let idle = |reason: &str| {
            update(
                "s",
                json!({"sessionUpdate":"state_update","state":"idle","stopReason":reason}),
            )
        };

        send(&peers.desktop, prompt(2, "first"));
        assert_eq!(receive(&mut peers.agent).await["id"], 2);
        send(&peers.agent, result(2, json!({"messageId":"user-first"})));
        send(&peers.agent, state("running"));
        // A forwarded agent notification serves as a barrier between directions.
        send(
            &peers.agent,
            update(
                "s",
                json!({"sessionUpdate":"agent_message_chunk",
            "messageId":"assistant-first","content":{"type":"text","text":"starting"}}),
            ),
        );
        assert_eq!(
            receive(&mut peers.desktop).await["params"]["update"]["content"]["text"],
            "starting"
        );

        let cancel = json!({"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s"}});
        send(&peers.desktop, cancel.clone());
        assert_eq!(receive(&mut peers.agent).await, cancel);
        send(&peers.desktop, prompt(3, "second"));
        assert_eq!(receive(&mut peers.agent).await["id"], 3);
        send(
            &peers.agent,
            update(
                "s",
                json!({"sessionUpdate":"user_message",
            "messageId":"user-second","content":[{"type":"text","text":"second"}]}),
            ),
        );
        assert_eq!(
            receive(&mut peers.desktop).await["params"]["update"]["messageId"],
            "user-second"
        );
        send(&peers.agent, idle("cancelled"));
        let first = receive(&mut peers.desktop).await;
        assert_eq!(first["id"], 2);
        assert_eq!(first["result"]["stopReason"], "cancelled");
        send(&peers.agent, result(3, json!({"messageId":"user-second"})));
        send(&peers.agent, state("running"));
        send(
            &peers.agent,
            update(
                "s",
                json!({"sessionUpdate":"agent_message_chunk",
            "messageId":"assistant-second","content":{"type":"text","text":"ready"}}),
            ),
        );
        assert_eq!(
            receive(&mut peers.desktop).await["params"]["update"]["content"]["text"],
            "ready"
        );
        send(&peers.agent, idle("end_turn"));
        let second = receive(&mut peers.desktop).await;
        assert_eq!(second["id"], 3);
        assert_eq!(second["result"]["stopReason"], "end_turn");
    });
}

#[test]
fn disconnect_after_v2_ack_releases_the_desktop_waiter() {
    run(async {
        let mut peers = Peers::new();
        peers.negotiate_v2().await;
        send(
            &peers.desktop,
            request(
                2,
                "session/prompt",
                json!({"sessionId":"s","prompt":[{"type":"text","text":"work"}]}),
            ),
        );
        assert_eq!(receive(&mut peers.agent).await["id"], 2);
        send(&peers.agent, result(2, json!({"messageId":"accepted"})));
        drop(peers.agent);
        // An explicit RPC error or EOF both reject the SDK's pending request.
        if let Some(frame) = peers.desktop.rx.next().await {
            let TransportFrame::Single(message) = frame else {
                panic!("unexpected {frame:?}")
            };
            let reply = serde_json::to_value(message).unwrap();
            assert_eq!(reply["id"], 2);
            assert!(reply.get("error").is_some(), "{reply}");
        }
    });
}

#[test]
fn external_foreground_snapshot_and_late_ack_preserve_the_agents_error() {
    run(async {
        let mut peers = Peers::new();
        peers.negotiate_v2().await;
        for state in ["running", "requires_action", "idle"] {
            let event = update("s", json!({"sessionUpdate":"state_update","state":state}));
            send(&peers.agent, event.clone());
            let foreground = receive(&mut peers.desktop).await;
            assert_eq!(foreground["method"], "_waku/foreground");
            assert_eq!(foreground["params"], event["params"]);
        }
        send(
            &peers.desktop,
            request(
                2,
                "session/prompt",
                json!({"sessionId":"s","prompt":[{"type":"text","text":"fail"}]}),
            ),
        );
        assert_eq!(receive(&mut peers.agent).await["id"], 2);
        send(
            &peers.agent,
            update(
                "s",
                json!({"sessionUpdate":"state_update","state":"idle","stopReason":"end_turn"}),
            ),
        );
        send(
            &peers.agent,
            update(
                "s",
                json!({"sessionUpdate":"state_update","state":"running"}),
            ),
        );
        let error = json!({"code":-32603,"message":"model unavailable","data":{"model":"fixture"}});
        send(
            &peers.agent,
            update(
                "s",
                json!({"sessionUpdate":"state_update","state":"idle","stopReason":"error","error":error}),
            ),
        );
        send(&peers.agent, result(2, json!({"messageId":"accepted"})));
        let response = receive(&mut peers.desktop).await;
        assert_eq!(response["id"], 2);
        assert_eq!(response["error"], error);
    });
}

#[test]
fn v1_negotiation_accepts_a_selected_version_or_retries_an_explicit_rejection() {
    for rejection_code in [None, Some(-32602), Some(-32022)] {
        run(async {
            let mut peers = Peers::new();
            let initialize = peers.offer().await;
            if let Some(code) = rejection_code {
                send(
                    &peers.agent,
                    json!({"jsonrpc":"2.0","id":1,"error":{"code":code,"message":"expected v1 initialize"}}),
                );
                assert_eq!(receive(&mut peers.agent).await, initialize);
            }
            let accepted = result(
                1,
                json!({"protocolVersion":1,"agentCapabilities":{},
                "agentInfo":{"name":"legacy","version":"1"}}),
            );
            send(&peers.agent, accepted.clone());
            assert_eq!(receive(&mut peers.desktop).await, accepted);
            let prompt = request(
                2,
                "session/prompt",
                json!({"sessionId":"legacy","prompt":[{"type":"text","text":"hello"}]}),
            );
            send(&peers.desktop, prompt.clone());
            assert_eq!(receive(&mut peers.agent).await, prompt);
            let done = result(2, json!({"stopReason":"end_turn"}));
            send(&peers.agent, done.clone());
            assert_eq!(receive(&mut peers.desktop).await, done);
        });
    }
}

#[test]
fn repeated_message_snapshots_append_only_new_text_and_replay_applies_replacements() {
    run(async {
        let mut peers = Peers::new();
        peers.negotiate_v2().await;
        let chunk = |text: &str| {
            update(
                "s",
                json!({"sessionUpdate":"agent_message_chunk",
            "messageId":"a","content":{"type":"text","text":text}}),
            )
        };
        let snapshot = |id: &str, content: Value| {
            update(
                "s",
                json!({"sessionUpdate":"agent_message","messageId":id,"content":content}),
            )
        };
        let block = |text: &str| json!([{"type":"text","text":text}]);
        send(&peers.agent, chunk("a"));
        send(&peers.agent, snapshot("a", block("ab")));
        send(&peers.agent, snapshot("a", block("ab")));
        for suffix in ["a", "b"] {
            let next = receive(&mut peers.desktop).await;
            assert_eq!(next["params"]["update"]["content"]["text"], suffix);
        }
        for (content, expected) in [(block("replacement"), "replacement"), (json!([]), "")] {
            send(&peers.agent, snapshot("a", content));
            let changed = receive(&mut peers.desktop).await;
            assert_eq!(changed["method"], "session/update");
            assert_eq!(changed["params"]["_meta"]["_wakuMessageReplace"], true);
            assert_eq!(
                changed["params"]["update"]["sessionUpdate"],
                "agent_message_chunk"
            );
            assert_eq!(changed["params"]["update"]["content"]["text"], expected);
        }
        send(
            &peers.desktop,
            request(
                2,
                "session/load",
                json!({"sessionId":"s","cwd":"/workspace","mcpServers":[]}),
            ),
        );
        let resume = receive(&mut peers.agent).await;
        assert_eq!(resume["method"], "session/resume");
        assert_eq!(resume["params"]["replayFrom"]["type"], "start");
        send(&peers.agent, snapshot("a", block("original")));
        send(&peers.agent, snapshot("deleted", block("discard")));
        send(&peers.agent, snapshot("a", block("replacement")));
        send(&peers.agent, snapshot("deleted", Value::Null));
        send(
            &peers.agent,
            update("s", json!({"sessionUpdate":"replay_complete"})),
        );
        send(&peers.agent, result(2, json!({})));
        let restored = receive(&mut peers.desktop).await;
        assert_eq!(
            restored["params"]["update"]["content"]["text"],
            "replacement"
        );
        let cleared = receive(&mut peers.desktop).await;
        assert_eq!(cleared["params"]["update"]["messageId"], "deleted");
        assert_eq!(cleared["params"]["update"]["content"]["text"], "");
        assert_eq!(cleared["params"]["_meta"]["_wakuMessageReplace"], true);
        assert_eq!(receive(&mut peers.desktop).await["id"], 2);
    });
}

#[test]
fn replay_keeps_user_turn_times_after_the_bridge_resets_chunked_content() {
    run(async {
        let mut peers = Peers::new();
        peers.negotiate_v2().await;
        send(
            &peers.desktop,
            request(
                2,
                "session/load",
                json!({"sessionId":"s","cwd":"/workspace","mcpServers":[]}),
            ),
        );
        assert_eq!(receive(&mut peers.agent).await["method"], "session/resume");
        // The bridge clears the previous snapshot before sending real chunks.
        let times = json!({
            "turnStartedAt":"2026-12-29T02:27:51Z",
            "turnCompletedAt":"2026-12-29T03:02:39Z"
        });
        for item in [
            json!({"sessionUpdate":"user_message","messageId":"u","content":[],"_meta":null}),
            json!({"sessionUpdate":"user_message_chunk","messageId":"u",
                "content":{"type":"text","text":"hello"},
                "_meta":{"io.github.omengye.deerflow/extensions":times}}),
            json!({"sessionUpdate":"user_message_chunk","messageId":"u",
                "content":{"type":"text","text":" again"}}),
            json!({"sessionUpdate":"replay_complete"}),
        ] {
            send(&peers.agent, update("s", item));
        }
        send(&peers.agent, result(2, json!({})));
        for text in ["hello", " again"] {
            let event = receive(&mut peers.desktop).await;
            let update = &event["params"]["update"];
            assert_eq!(update["content"]["text"], text);
            assert_eq!(update["_meta"]["deerflow"], times);
        }
        assert_eq!(receive(&mut peers.desktop).await["id"], 2);
    });
}

#[test]
fn cancelled_uninserted_prompt_and_end_turn_race_do_not_swallow_next_cancel() {
    let prompt = |id, text: &str| {
        request(
            id,
            "session/prompt",
            json!({"sessionId":"s","prompt":[{"type":"text","text":text}]}),
        )
    };
    let cancel = json!({"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId":"s"}});
    let state = |name: &str| update("s", json!({"sessionUpdate":"state_update","state":name}));
    let idle = |reason: &str| {
        update(
            "s",
            json!({"sessionUpdate":"state_update","state":"idle","stopReason":reason}),
        )
    };

    // Path A: cancel while prompt 2 is awaiting insertion ACK, then cancel prompt 3.
    run(async {
        let mut peers = Peers::new();
        peers.negotiate_v2().await;
        send(&peers.desktop, prompt(2, "first"));
        assert_eq!(receive(&mut peers.agent).await["id"], 2);
        send(&peers.desktop, cancel.clone());
        assert_eq!(receive(&mut peers.agent).await, cancel);
        send(
            &peers.agent,
            json!({"jsonrpc":"2.0","id":2,"error":{"code":-32800,"message":"Request cancelled"}}),
        );
        let rejected = receive(&mut peers.desktop).await;
        assert_eq!(rejected["id"], 2);
        assert_eq!(rejected["error"]["code"], -32800);

        send(&peers.desktop, prompt(3, "second"));
        assert_eq!(receive(&mut peers.agent).await["id"], 3);
        send(&peers.agent, result(3, json!({"messageId":"user-second"})));
        send(&peers.agent, state("running"));
        send(&peers.desktop, cancel.clone());
        assert_eq!(receive(&mut peers.agent).await, cancel);
        send(&peers.agent, idle("cancelled"));
        let done = receive(&mut peers.desktop).await;
        assert_eq!(done["id"], 3);
        assert_eq!(done["result"]["stopReason"], "cancelled");
    });

    // Path B: cancel races with end_turn of prompt 2, then prompt 3 is cancelled.
    run(async {
        let mut peers = Peers::new();
        peers.negotiate_v2().await;
        send(&peers.desktop, prompt(2, "first"));
        assert_eq!(receive(&mut peers.agent).await["id"], 2);
        send(&peers.agent, result(2, json!({"messageId":"user-first"})));
        send(&peers.agent, state("running"));
        send(&peers.desktop, cancel.clone());
        assert_eq!(receive(&mut peers.agent).await, cancel);
        send(&peers.desktop, prompt(3, "second"));
        assert_eq!(receive(&mut peers.agent).await["id"], 3);
        send(&peers.agent, idle("end_turn"));
        let first = receive(&mut peers.desktop).await;
        assert_eq!(first["id"], 2);
        assert_eq!(first["result"]["stopReason"], "end_turn");

        send(&peers.agent, result(3, json!({"messageId":"user-second"})));
        send(&peers.agent, state("running"));
        send(&peers.desktop, cancel.clone());
        assert_eq!(receive(&mut peers.agent).await, cancel);
        send(&peers.agent, idle("cancelled"));
        let second = receive(&mut peers.desktop).await;
        assert_eq!(second["id"], 3);
        assert_eq!(second["result"]["stopReason"], "cancelled");
    });
}

#[test]
fn live_state_update_during_session_load_replay_preserves_error_and_settles_prompt() {
    run(async {
        let mut peers = Peers::new();
        peers.negotiate_v2().await;
        send(
            &peers.desktop,
            request(
                2,
                "session/prompt",
                json!({"sessionId":"s","prompt":[{"type":"text","text":"work"}]}),
            ),
        );
        assert_eq!(receive(&mut peers.agent).await["id"], 2);
        send(&peers.agent, result(2, json!({"messageId":"user-1"})));

        send(
            &peers.desktop,
            request(
                3,
                "session/load",
                json!({"sessionId":"s","cwd":"/workspace","mcpServers":[]}),
            ),
        );
        let resume = receive(&mut peers.agent).await;
        assert_eq!(resume["method"], "session/resume");

        // In-flight running + error idle arrive while self.replays is active.
        send(
            &peers.agent,
            update("s", json!({"sessionUpdate":"state_update","state":"running"})),
        );
        let error = json!({"code":-32603,"message":"provider failed"});
        send(
            &peers.agent,
            update(
                "s",
                json!({"sessionUpdate":"state_update","state":"idle","stopReason":"error","error":error}),
            ),
        );
        let prompt_reply = receive(&mut peers.desktop).await;
        assert_eq!(prompt_reply["id"], 2);
        assert_eq!(prompt_reply["error"], error);

        send(
            &peers.agent,
            update("s", json!({"sessionUpdate":"replay_complete"})),
        );
        send(
            &peers.agent,
            update("s", json!({"sessionUpdate":"state_update","state":"idle"})),
        );
        send(&peers.agent, result(3, json!({})));
        assert_eq!(receive(&mut peers.desktop).await["id"], 3);
    });
}

#[test]
fn permission_request_strips_null_tristate_tool_call_fields() {
    run(async {
        let mut peers = Peers::new();
        peers.negotiate_v2().await;
        send(
            &peers.agent,
            request(
                17,
                "session/request_permission",
                json!({
                    "sessionId": "s",
                    "title": "Run tool",
                    "subject": {
                        "type": "tool_call",
                        "toolCall": {
                            "toolCallId": "tc-1",
                            "kind": null,
                            "status": null,
                            "content": null,
                            "locations": null,
                            "rawInput": null,
                            "rawOutput": null,
                            "_meta": null
                        }
                    },
                    "options": [{"kind":"allow_once","name":"Allow once","optionId":"allow"}]
                }),
            ),
        );
        let permission = receive(&mut peers.desktop).await;
        assert_eq!(permission["method"], "session/request_permission");
        assert_eq!(permission["id"], 17);
        let parsed: v1::RequestPermissionRequest =
            serde_json::from_value(permission["params"].clone()).unwrap();
        assert_eq!(parsed.tool_call.tool_call_id.0.as_ref(), "tc-1");
    });
}

// The external fixture supplies an isolated, already running daemon with a
// deterministic model. This test starts a fresh default-stdio Bridge for each
// connection exactly as the desktop does, without an explicit protocol switch.
#[test]
#[ignore = "requires WAKU_TEST_BRIDGE, WAKU_TEST_BRIDGE_DATA, WAKU_TEST_BRIDGE_RUNTIME, WAKU_TEST_WORKSPACE and WAKU_TEST_REPLY"]
fn packaged_bridge_negotiates_v2_and_replays_the_completed_desktop_turn() {
    use agent_client_protocol::{AcpAgent, AcpAgentConfig, LineDirection};
    use std::sync::Arc;
    use std::sync::atomic::{AtomicBool, Ordering};

    let env = |key: &str| std::env::var(key).unwrap_or_else(|_| panic!("missing {key}"));
    let binary = env("WAKU_TEST_BRIDGE");
    let data = env("WAKU_TEST_BRIDGE_DATA");
    let runtime = env("WAKU_TEST_BRIDGE_RUNTIME");
    let cwd = std::path::PathBuf::from(env("WAKU_TEST_WORKSPACE"));
    let expected = env("WAKU_TEST_REPLY");
    assert!(!expected.is_empty());
    let initialized = Arc::new(AtomicBool::new(false));
    let connect = || {
        let observed = initialized.clone();
        observed.store(false, Ordering::SeqCst);
        let config = AcpAgentConfig::new(&binary).args([
            "--no-auto-start",
            "--data-dir",
            &data,
            "--runtime-dir",
            &runtime,
        ]);
        let agent = AcpAgent::new(config).with_debug(move |line, dir| {
            if dir == LineDirection::Stdout
                && let Ok(raw) = serde_json::from_str::<Value>(line)
                && raw.pointer("/result/protocolVersion") == Some(&json!(2))
            {
                observed.store(true, Ordering::SeqCst);
            }
        });
        DesktopAgent::new(agent)
    };
    smol::block_on(smol::future::or(
        async {
            let mut stored = None;
            for replay in [false, true] {
                let text = Arc::new(parking_lot::Mutex::new(String::new()));
                let received = text.clone();
                let client = Client.builder().on_receive_notification(
                    async move |notification: v1::SessionNotification, _connection| {
                        if let v1::SessionUpdate::AgentMessageChunk(chunk) = notification.update
                            && let v1::ContentBlock::Text(block) = chunk.content
                        {
                            received.lock().push_str(&block.text);
                        }
                        Ok(())
                    },
                    agent_client_protocol::on_receive_notification!(),
                );
                let previous: Option<v1::SessionId> = stored.take();
                let session_cwd = cwd.clone();
                let session = client
                    .connect_with(connect(), async move |connection| {
                        connection
                            .send_request(
                                v1::InitializeRequest::new(
                                    agent_client_protocol::schema::ProtocolVersion::V1,
                                )
                                .client_info(
                                    v1::Implementation::new("waku", env!("CARGO_PKG_VERSION")),
                                ),
                            )
                            .block_task()
                            .await?;
                        if let Some(session) = previous {
                            connection
                                .send_request(v1::LoadSessionRequest::new(
                                    session.clone(),
                                    &session_cwd,
                                ))
                                .block_task()
                                .await?;
                            Ok(session)
                        } else {
                            let session = connection
                                .send_request(v1::NewSessionRequest::new(&session_cwd))
                                .block_task()
                                .await?
                                .session_id;
                            let end = connection
                                .send_request(v1::PromptRequest::new(
                                    session.clone(),
                                    vec![v1::ContentBlock::Text(v1::TextContent::new(
                                        "hello from Waku",
                                    ))],
                                ))
                                .block_task()
                                .await?;
                            assert_eq!(end.stop_reason, v1::StopReason::EndTurn);
                            Ok(session)
                        }
                    })
                    .await
                    .expect("desktop client could not use the packaged Bridge");
                assert!(
                    initialized.load(Ordering::SeqCst),
                    "Bridge did not negotiate wire v2"
                );
                assert_eq!(text.lock().as_str(), expected, "replay={replay}");
                stored = Some(session);
            }
        },
        async {
            smol::Timer::after(Duration::from_secs(60)).await;
            panic!("packaged Bridge desktop session timed out");
        },
    ));
}
