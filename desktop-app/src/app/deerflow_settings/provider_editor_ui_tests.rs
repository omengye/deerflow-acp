use super::*;
use gpui::{Modifiers, TestAppContext, VisualTestContext, WindowOptions};
use std::net::TcpListener;
use waku_protocol::{ClientMessage, Command, ResponseOutcome, ResponsePayload, ServerMessage};

#[path = "provider_editor_style_tests.rs"]
mod control_styles;
pub(in crate::app::deerflow_settings) use control_styles::{
    observe_protocol, record_button, record_style,
};

// Waku starts with its daemon's preferences, projects and drafts. The test
// daemon has no sessions and never forwards requests to a real service.
fn fixture_daemon(profile: &std::path::Path) -> waku_client::DaemonSupervisor {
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

fn draft() -> Value {
    let provider = json!({"id":"fixture","name":"Fixture","provider":"openai","api":"chat_completions","base_url":""});
    let mut names = HashSet::new();
    let models =
        ["primary", "secondary", "tertiary"].map(|id| fresh_model(&provider, id, &mut names));
    let mut fields = vec![
        ("/default_model".to_owned(), "string"),
        ("/models".to_owned(), "model_catalog"),
        ("/models/*/display_name".to_owned(), "string"),
        ("/model_providers".to_owned(), "provider_catalog"),
    ];
    for key in [
        "id",
        "name",
        "base_url",
        "api_key",
        "clear_api_key",
        "provider",
        "api",
        "catalog",
    ] {
        let kind = if key == "clear_api_key" {
            "boolean"
        } else {
            "string"
        };
        fields.push((format!("/model_providers/*/{key}"), kind));
    }
    let fields: Vec<_> = fields.into_iter().map(|(path, kind)| {
        json!({"path":path,"type":kind,"apply":"restart","operations":["validate","save"],"hash":"fixture"})
    }).collect();
    json!({
        "models": models, "model_providers": [provider], "default_model": "primary",
        "config_schema": {"version":"deerflow-settings-v2","hash":"fixture","sections":["runtime","memory"],"fields":fields}
    })
}

fn assert_model_control_layout(visual: &mut VisualTestContext) {
    let expected = gpui::size(px(104.0), px(30.0));
    for selector in [
        "df-provider-proto-chat_completions",
        "df-provider-proto-responses",
        "df-provider-manual",
        "df-provider-fetch",
        "df-provider-batch",
        "df-provider-action-secondary",
        "df-provider-status-primary",
    ] {
        let bounds = visual
            .debug_bounds(selector)
            .unwrap_or_else(|| panic!("missing model settings control: {selector}"));
        assert_eq!(bounds.size, expected, "{selector}");
    }

    assert!(visual.debug_bounds("df-provider-proto-auto").is_none());
    let heading = visual.debug_bounds("df-provider-action-heading").unwrap();
    for selector in [
        "df-provider-fetch",
        "df-provider-batch",
        "df-provider-action-secondary",
        "df-provider-status-primary",
    ] {
        let bounds = visual.debug_bounds(selector).unwrap();
        let offset = (bounds.center().x - heading.center().x).abs();
        assert!(offset <= px(1.0), "{selector} is off-center by {offset:?}");
    }
}

#[gpui::test]
fn model_settings_row_and_batch_removal(cx: &mut TestAppContext) {
    const WORKER: &str = "DEERFLOW_TEST_MODEL_SETTINGS_WINDOW";
    let Some(profile) = std::env::var_os(WORKER) else {
        // A separate process gives portable_root's OnceLock a private profile
        // without racing other tests or reading the user's desktop settings.
        let profile = tempfile::tempdir().unwrap();
        let test_name = std::thread::current().name().unwrap().to_owned();
        let output = std::process::Command::new(std::env::current_exe().unwrap())
            .args(["--exact", &test_name, "--nocapture"])
            .env(WORKER, profile.path())
            .env("DEER_FLOW_PORTABLE_ROOT", profile.path())
            .current_dir(profile.path())
            .output()
            .unwrap();
        let stdout = String::from_utf8_lossy(&output.stdout);
        assert!(
            output.status.success() && stdout.contains("1 passed"),
            "{stdout}\n{}",
            String::from_utf8_lossy(&output.stderr)
        );
        return;
    };

    let profile = std::path::Path::new(&profile);
    assert_eq!(waku_protocol::identity::portable_root(), profile);
    let daemon = fixture_daemon(profile);
    let window = cx.update(|cx| {
        crate::theme::init(cx);
        crate::input::init(cx);
        crate::ui::menu::init(cx);
        crate::app::settings::init(cx);
        cx.open_window(WindowOptions::default(), |window, cx| {
            let (app, _) = Waku::build_window(window, cx, daemon);
            app.update(cx, |app, cx| {
                let doc = draft();
                app.settings_page = Some(SettingsPage::DeerFlowModels);
                let state = &mut app.deerflow_settings;
                state.section = Section::Models;
                // Model metadata is already in flight, so selecting a row cannot access the network.
                state.providers.worker = true;
                state.providers.loading = true;
                state.settings_contract = settings_contract::Capabilities::read(&doc, &Value::Null);
                state.saved_draft = Some(doc.clone());
                state.draft = Some(doc);
                app.deerflow_rebind(cx);
                // This fixture already has a private process and profile. Exercise
                // the real language action with an unsaved draft in the editor.
                use crate::i18n::AppLanguage;
                let state = &mut app.deerflow_settings;
                let path = "/model_providers/0/name";
                let slot = state.fields.iter().find(|f| f.path == path).unwrap().slot.unwrap();
                let input = state.inputs[slot].clone();
                let original = state.draft.clone();
                state.dirty = true;
                for (language, label, query) in [
                    (AppLanguage::English, "Name", "default chat model"),
                    (AppLanguage::SimplifiedChinese, "名称", "默认聊天模型"),
                ] {
                    app.set_language(language, window, cx);
                    let state = &app.deerflow_settings;
                    let field = state.fields.iter().find(|f| f.path == path).unwrap();
                    assert_eq!(field.label, label);
                    assert_eq!(field.slot, Some(slot));
                    assert_eq!(input.entity_id(), state.inputs[slot].entity_id());
                    assert_eq!(input.read(cx).content(), "Fixture");
                    assert_eq!(state.draft, original);
                    assert!(state.dirty);
                    assert!(presentation::search(query, state).iter().any(|item| item.path == "/default_model"));
                }
                app.deerflow_settings.dirty = false;
                cx.notify();
            });
            app
        })
        .unwrap()
    });
    let app = window.root(cx).unwrap();
    let mut visual = VisualTestContext::from_window(window.into(), cx);
    visual.simulate_resize(gpui::size(px(1440.0), px(1200.0)));
    visual.run_until_parked();
    control_styles::check_themes(&app, &mut visual);
    assert_model_control_layout(&mut visual);
    assert!(visual.debug_bounds("df-provider-standalone").is_none());
    assert!(visual.debug_bounds("df-provider-action-primary").is_none());
    let remove = visual.debug_bounds("df-provider-action-secondary").unwrap();
    visual.simulate_click(remove.center(), Modifiers::none());
    visual.run_until_parked();
    visual.update(|window, cx| {
        let state = &app.read(cx).deerflow_settings;
        assert!(state.providers.excluded.contains_key("secondary"));
        assert!(state.can_edit_field("/models") && state.errors.is_empty());
        // The simulated platform has no compositor to advance a frame between clicks.
        window.draw(cx).clear(cx);
    });
    let select = visual.debug_bounds("df-provider-action-secondary").unwrap();
    assert_eq!(select.size, remove.size);
    assert_eq!(select.center().x, remove.center().x);
    visual.simulate_click(select.center(), Modifiers::none());
    visual.run_until_parked();
    let menu = visual.update(|_, cx| {
        let state = &app.read(cx).deerflow_settings;
        assert!(
            !state.providers.excluded.contains_key("secondary"),
            "row selection did not restore the model: {:?}, {:?}",
            state.errors,
            state.error
        );
        let inventory = state.providers.inventory.get().unwrap();
        assert_eq!(inventory.removable.len(), 2);
        inventory.batch_menu.get().unwrap().clone()
    });
    visual.update(|window, cx| window.focus(menu.trigger_focus_handle(), cx));
    visual.simulate_keystrokes("enter");
    assert!(menu.is_open());
    // A native menu attaches its deferred card and moves focus on the following frame.
    for _ in 0..2 {
        visual.update(|window, cx| {
            window.simulate_next_frame(cx);
            window.draw(cx).clear(cx);
        });
    }
    visual.update(|window, _| assert!(menu.focus_handle().is_focused(window)));
    visual.simulate_keystrokes("end enter");
    visual.run_until_parked();
    assert!(!menu.is_open());
    visual.update(|_, cx| {
        let state = &app.read(cx).deerflow_settings;
        let models = state.draft.as_ref().unwrap()["models"].as_array().unwrap();
        assert_eq!(models.len(), 1);
        assert_eq!(models[0]["model"], "primary");
        assert!(state.providers.excluded.contains_key("tertiary"));
    });

    // Older drafts may have a model with its own connection and no provider_id.
    app.update(cx, |app, cx| {
        let mut model = new_model("legacy-config".into());
        model["model"] = "legacy-endpoint".into();
        model["display_name"] = "Legacy model".into();
        let state = &mut app.deerflow_settings;
        state.draft.as_mut().unwrap()["models"]
            .as_array_mut()
            .unwrap()
            .push(model);
        app.deerflow_rebind(cx);
        cx.notify();
    });
    visual.update(|window, cx| window.draw(cx).clear(cx));
    let legacy = visual.debug_bounds("df-provider-standalone").unwrap();
    visual.simulate_click(legacy.center(), Modifiers::none());
    visual.update(|_, cx| {
        let state = &app.read(cx).deerflow_settings;
        assert!(state.providers.selected.is_none());
        assert_eq!(
            state.draft.as_ref().unwrap()["models"][state.selected_model]["name"],
            "legacy-config"
        );
        let display_name = state
            .fields
            .iter()
            .find(|field| field.path == format!("/models/{}/display_name", state.selected_model))
            .unwrap();
        assert!(state.can_edit_field(&display_name.path));
        assert_eq!(
            state.inputs[display_name.slot.unwrap()].read(cx).content(),
            "Legacy model"
        );
    });

    // The same standalone model can be chosen as the default from Common settings.
    app.update(cx, |app, cx| {
        app.settings_page = Some(SettingsPage::DeerFlow);
        app.deerflow_select_section(Section::Common, cx);
    });
    visual.update(|window, cx| window.draw(cx).clear(cx));
    let legacy = visual
        .debug_bounds("df-default-model-legacy-config")
        .unwrap();
    visual.simulate_click(legacy.center(), Modifiers::none());
    visual.update(|window, cx| {
        let state = &app.read(cx).deerflow_settings;
        let projected = document_with_model_names(
            state.draft.as_ref().unwrap(),
            &state.pending_model_names,
        )
        .unwrap();
        assert_eq!(projected["default_model"], "legacy-config");
        assert_eq!(
            state.saved_draft.as_ref().unwrap()["default_model"],
            "primary"
        );
        window.draw(cx).clear(cx);
    });
    let clear = visual.debug_bounds("df-default-clear").unwrap();
    visual.simulate_click(clear.center(), Modifiers::none());
    visual.update(|_, cx| {
        let state = &app.read(cx).deerflow_settings;
        assert_eq!(state.draft.as_ref().unwrap()["default_model"], "");
    });
}
