use super::*;
#[cfg(target_os = "windows")]
use crate::app::settings_test_daemon::fixture_daemon;
#[cfg(target_os = "windows")]
use gpui::{TestAppContext, WindowOptions};

fn envelope(state: &str, id: Option<&str>, revision: u64) -> Value {
    json!({"ok":true,"runtime":{"instance_id":"instance"},"data":{
        "state":state,"main_session_id":id,"revision":revision
    }})
}

#[test]
fn bot_rejects_unknown_or_incomplete_bindings() {
    for value in [
        Value::Null,
        json!({"ok":false,"code":"unsupported_operation"}),
        envelope("ready", None, 1),
        envelope("archived", Some("a"), 1),
        envelope("ready", Some(""), 2),
        envelope("future", None, 0),
    ] {
        assert!(Home::from_envelope(&value).is_none());
    }
    for state in ["unset", "unavailable", "archived"] {
        let h = Home::from_envelope(&envelope(state, None, 5)).unwrap();
        assert_eq!(
            h.topic_request("personal.topic.new"),
            json!({"operation":"personal.topic.new","expected_instance_id":"instance","expected_revision":5})
        );
    }
}

#[test]
fn bot_import_requires_the_original_directory_and_permission() {
    let entry = json!({"cwd":"workspace","approval_mode":"ask","title":"previous",
        "created_at":"2026-12-29T10:27:51+08:00","updated_at":"2026-12-29T03:02:39.123Z"});
    let (summary, mode) = import_target("native".into(), &entry).unwrap();
    assert_eq!(summary.created_at, 1798511271);
    assert_eq!(summary.updated_at, 1798513359);
    assert_eq!(mode, RuntimeMode::Ask);
    assert_eq!(summary.cwd, PathBuf::from("workspace"));
    assert_eq!(summary.title, "previous");
    assert!(import_target("native".into(), &json!({"approval_mode":"full_access"})).is_none());
    assert!(
        import_target(
            "native".into(),
            &json!({"cwd":"workspace","approval_mode":"team_tools"})
        )
        .is_none()
    );
}

#[test]
fn past_sessions_require_unique_native_ids_and_cannot_hide_the_current_chat() {
    let mut v = envelope("ready", Some("main"), 1);
    for items in [
        json!([{"session_id":"main"}]),
        json!([{"session_id":"a"},{"session_id":"a"}]),
        json!([{}]),
    ] {
        v["data"]["past_sessions"] = items;
        assert!(Home::from_envelope(&v).is_none());
    }
    v["data"]["past_sessions"] = json!([]);
    let home = Home::from_envelope(&v).unwrap();
    v["data"]["unused"] = json!(false);
    assert!(home.same_binding(&Home::from_envelope(&v).unwrap()));
}

#[test]
fn bot_prefers_latest_cold_copy_without_changing_transcripts() {
    let mut old = AgentSession::new(Uuid::new_v4(), ProviderKind::DeerFlow);
    old.provider_cursor = Some(ProviderResumeCursor::DeerFlow {
        session_id: "topic".into(),
    });
    old.last_reply_at = Some(100);
    old.updated_at = 400; // A rename on an older transcript.
    let mut latest = old.clone();
    latest.id = Uuid::new_v4();
    latest.last_reply_at = Some(200);
    latest.updated_at = 200;
    let copies = [old.list_projection(), latest.list_projection()];
    let empty_runtimes = HashSet::new();
    assert_eq!(
        preferred_native_session(&copies, "topic", &empty_runtimes, None),
        Some(latest.id)
    );
    assert_eq!(
        preferred_native_session(&copies, "other", &empty_runtimes, None),
        None
    );

    // An actively attached runtime copy must NEVER be displaced even if a stale
    // duplicate copy has a newer timestamp (prevents ErrAttachedElsewhere).
    let mut active_runtimes = HashSet::new();
    active_runtimes.insert(old.id);
    assert_eq!(
        preferred_native_session(&copies, "topic", &active_runtimes, Some(latest.id)),
        Some(old.id)
    );

    // Without an active runtime, the currently selected copy wins over a cold sibling.
    assert_eq!(
        preferred_native_session(&copies, "topic", &empty_runtimes, Some(old.id)),
        Some(old.id)
    );
}

#[test]
fn bot_identity_follows_only_the_native_cursor() {
    let mut bot = Bot::default();
    let mut a = AgentSession::new(Uuid::new_v4(), ProviderKind::DeerFlow);
    a.auto_title = Some("a".into());
    a.provider_cursor = Some(ProviderResumeCursor::DeerFlow {
        session_id: "a".into(),
    });
    assert!(!bot.available() && !bot.matches(&a));
    bot.home = Home::from_envelope(&envelope("ready", Some("a"), 1));
    assert!(!bot.topics());
    assert!(bot.matches(&a));
    a.provider_cursor = Some(ProviderResumeCursor::DeerFlow {
        session_id: "b".into(),
    });
    assert!(!bot.matches(&a));
    a.provider_cursor = Some(ProviderResumeCursor::Codex {
        thread_id: "a".into(),
    });
    assert!(!bot.matches(&a));
    a.provider_cursor = None;
    assert!(!bot.matches(&a));
}

// The native portable root is process-global. Never open the user's profile.
#[cfg(target_os = "windows")]
#[gpui::test]
fn bot_navigation_preserves_the_original_chat_and_drafts(cx: &mut TestAppContext) {
    const WORKER: &str = "DEERFLOW_BOT_TEST_ROOT";
    let Some(profile) = std::env::var_os(WORKER) else {
        let temp = tempfile::tempdir().unwrap();
        let test = std::thread::current().name().unwrap().to_owned();
        let output = std::process::Command::new(std::env::current_exe().unwrap())
            .args(["--exact", &test, "--nocapture"])
            .env(WORKER, temp.path())
            .env("DEER_FLOW_PORTABLE_ROOT", temp.path())
            .current_dir(temp.path())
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
    let mut revision = 0;
    let mut target = None::<String>;
    let workspace = tempfile::tempdir().unwrap();
    let path = workspace.path().to_owned();
    let mut past = Vec::<Value>::new();
    let metadata = json!({"cwd":path, "title":"Topic A","approval_mode":"auto","model":"fixture"});
    let approval = std::sync::Arc::new(std::sync::atomic::AtomicBool::new(false));
    let pending = approval.clone();
    // Resuming the first topic leaves the second attached until the desktop
    // closes its idle driver. Match the Go coordinator's session.list phases.
    let mut phases = [json!("attached"), json!("closing"), Value::Null].into_iter();
    let daemon = fixture_daemon(profile, move |request| {
        match request["operation"].as_str()? {
            "personal.home.get" => {}
            "personal.today" => {
                assert_eq!(request["expected_instance_id"], "instance");
                assert_eq!(request["expected_revision"], revision);
                assert!(target.is_some());
                if pending.load(std::sync::atomic::Ordering::SeqCst) {
                    assert_eq!(target.as_deref(), Some("second"));
                    return Some(
                        json!({"ok":true,"runtime":{"instance_id":"instance"},"data":{
                            "revision":revision,"day":"2026-12-27","generated_at":"2026-12-27T12:00:00Z","timezone":"UTC",
                            "partial":false,"reminder_key":"aaaaaaaaaaaaaaaaaaaaaaaa",
                            "items":[{"kind":"foreground","source_session_id":"second","root_id":"budget","node_id":"root/budget",
                               "group":"attention","status":"approval","at":"2026-12-27T11:00:00Z"}]
                        }}),
                    );
                }
                return Some(
                    json!({"ok":true,"runtime":{"instance_id":"instance"},"data":{
                        "revision":revision,"day":"2026-12-27","generated_at":"2026-12-27T12:00:00Z","timezone":"UTC",
                        "partial":false,"reminder_key":"012345678901234567890123",
                        "items":[{"kind":"background","source_session_id":"native","root_id":"budget","node_id":"child",
                           "group":"attention","status":"approval","at":"2026-12-27T11:00:00Z"}]
                    }}),
                );
            }
            "schedule.ack" | "schedule.desktop.ack" | "notifications/process" => {
                panic!("today changed delivery state")
            }
            "personal.topic.new" | "personal.topic.resume" => {
                assert_eq!(request["expected_instance_id"], "instance");
                assert_eq!(request["expected_revision"], revision);
                let new_id = if request["operation"] == "personal.topic.new" {
                    assert_eq!(request["cwd"], json!(path));
                    assert_eq!(request["approval_mode"], "auto");
                    assert!(request.get("session_id").is_none());
                    if revision == 0 { "native" } else { "second" }
                } else {
                    let id = request["session_id"].as_str().unwrap();
                    assert!(past.iter().any(|p| p["session_id"] == id));
                    id
                };
                revision += 1;
                if let Some(old) = target.take() {
                    past.insert(0,json!({"session_id":old,"session":metadata,"ended_at":"2026-12-24T01:00:00Z"}));
                }
                target = Some(new_id.into());
                past.retain(|e| e["session_id"] != new_id);
            }
            "personal.topic.rename" => {
                assert_eq!(request["expected_revision"], revision);
                let item = past
                    .iter_mut()
                    .find(|e| e["session_id"] == request["session_id"])
                    .unwrap();
                item["session"]["title"] = request["title"].clone();
                revision += 1;
            }
            "session.list" => {
                return Some(json!({"sessions":[
                    {"session_id":"native","phase":"attached"},
                    {"session_id":"second","phase":phases.next().unwrap()}
                ]}));
            }
            "personal.topic.delete" => {
                assert_eq!(phases.len(), 0, "delete attempted before detachment");
                assert_eq!(request["expected_revision"], revision);
                let native = &request["session_id"];
                assert_eq!(native, "second");
                assert!(past.iter().any(|e| e["session_id"] == *native));
                past.retain(|e| e["session_id"] != *native);
                revision += 1;
                return Some(json!({"ok":true,"data":{"deleted":[native]}}));
            }
            "personal.home.set" => panic!("obsolete binding operation"),
            _ => return None,
        }
        let mut reply = envelope(
            if target.is_some() { "ready" } else { "unset" },
            target.as_deref(),
            revision,
        );
        reply["data"]["past_sessions"] = json!(past);
        reply["data"]["today_supported"] = json!(true);
        if target.is_some() {
            reply["data"]["main_origin"] = json!("bot");
            reply["data"]["unused"] = json!(true);
            reply["data"]["session"] = metadata.clone();
        }
        Some(reply)
    });
    let window = cx.update(|cx| {
        crate::theme::init(cx);
        crate::input::init(cx);
        crate::ui::menu::init(cx);
        crate::app::settings::init(cx);
        crate::app::command_palette::init(cx);
        cx.open_window(WindowOptions::default(), |window, cx| {
            let (app, _) = Waku::build_window(window, cx, daemon);
            app.update(cx, |app, cx| {
                app.provider_detection_remaining = 1;
                app.probes.retain(|p| p.provider != ProviderKind::DeerFlow);
                app.probes.push(waku_protocol::model::ProviderProbe {
                    provider: ProviderKind::DeerFlow,
                    installed: true,
                    path: Some(PathBuf::from("deerflow-fixture")),
                    models: Vec::new(),
                    agent_presets: Vec::new(),
                });
                app.refresh_bot(cx);
            });
            app
        })
        .unwrap()
    });
    let app = window.root(cx).unwrap();
    cx.run_until_parked();
    let original = window
        .update(cx, |app, window, cx| {
            assert!(app.bot.available());
            let project = Project::from_path(workspace.path().to_path_buf());
            let project_id = project.id;
            app.state.projects.push(project);
            let original = app.state.new_session(project_id);
            let id = original.id;
            app.state.push_session(original);
            app.select_session(id, cx);
            app.composer
                .update(cx, |input, cx| input.set_content("local only", cx));
            app.team_workbench.default_approval = RuntimeMode::Auto;
            app.open_bot(window, cx);
            assert!(app.bot_blocks_input());
            assert!(app.submission_with_attachments("do not send", cx).is_none());
            id
        })
        .unwrap();
    cx.run_until_parked();
    let bot_id = window
        .update(cx, |app, window, cx| {
            let bot_id = app.bot.draft.unwrap();
            assert_ne!(original, bot_id);
            assert!(!app.bot_blocks_input());
            assert!(!app.selected_session().unwrap().has_started());
            assert_eq!(app.bot.home.as_ref().unwrap().revision, 0);
            let count = app.state.sessions.len();
            app.new_topic(window, cx);
            assert_eq!(count, app.state.sessions.len());
            let project_id = app.state.selected_project.unwrap();
            let other = Project::from_path(workspace.path().join("other"));
            let other_id = other.id;
            app.state.projects.push(other);
            app.composer
                .update(cx, |input, cx| input.set_content("pending", cx));
            app.composer_attachments.push(ComposerAttachment {
                path: workspace.path().join("notes.txt"),
                client_preview_image: None,
                mention: "notes.txt".into(),
                name: "notes.txt".into(),
                is_dir: false,
                is_image: false,
                blob_reference: None,
            });
            app.select_project_from_composer(other_id, cx);
            assert_eq!(app.editable_bot_draft(), Some(bot_id));
            assert_eq!(app.state.selected_project, Some(other_id));
            assert_eq!(app.composer.read(cx).content(cx), "pending");
            assert_eq!(app.composer_attachments.len(), 1);
            app.select_project_from_composer(project_id, cx);
            app.composer_attachments.clear();
            app.composer
                .update(cx, |input, cx| input.set_content("", cx));
            assert_eq!(app.selected_session().unwrap().id, bot_id);
            assert!(app.selected_session().unwrap().messages.is_empty());
            assert!(app.composer.read(cx).content(cx).is_empty());
            app.composer
                .update(cx, |input, cx| input.set_content("assistant only", cx));
            app.new_session_action(&NewSession, window, cx);
            assert_eq!(app.state.selected_session, Some(original));
            assert_eq!(app.composer.read(cx).content(cx), "local only");
            app.goto_bot(bot_id, cx);
            assert_eq!(app.composer.read(cx).content(cx), "assistant only");
            let req = app
                .bot_creation_request(app.selected_session().unwrap())
                .unwrap()
                .unwrap();
            let reply = create_topic(&app.daemon.client(), req, workspace.path()).unwrap();
            app.accept_created_topic(bot_id, reply, cx);
            bot_id
        })
        .unwrap();
    cx.run_until_parked();
    window
        .update(cx, |app, window, cx| {
            assert_eq!(app.bot_session(), Some(bot_id));
            for grouping in [SidebarGrouping::Project, SidebarGrouping::Updated] {
                app.state.sidebar_grouping = grouping;
                assert!(!app.local_history_contains(bot_id));
            }
            app.select_session(original, cx);
            app.open_bot(window, cx);
        })
        .unwrap();
    cx.run_until_parked();
    window
        .update(cx, |app, window, cx| {
            assert_eq!(app.state.selected_session, Some(bot_id));
            assert_eq!(app.composer.read(cx).content(cx), "assistant only");
            app.open_bot(window, cx);
            app.select_session(original, cx);
        })
        .unwrap();
    cx.run_until_parked();
    app.update(cx, |app, cx| {
        assert_eq!(
            app.state.selected_session,
            Some(original),
            "late Bot read stole selection"
        );
        assert!(!app.bot_blocks_input());
        app.goto_bot(bot_id, cx);
        app.state.session_mut(bot_id).unwrap().auto_title = Some("Topic A".into());
        app.state.session_mut(bot_id).unwrap().model = Some("fixture".into());
        app.state.session_mut(bot_id).unwrap().runtime_mode = RuntimeMode::Auto;
        app.team_workbench.default_approval = RuntimeMode::Auto;
    });
    let count = window
        .update(cx, |app, window, cx| {
            let count = app.state.sessions.len();
            app.composer
                .update(cx, |input, cx| input.set_content("keep me", cx));
            let instruction = crate::i18n::label("bot.delegate_draft");
            assert!(instruction.contains("background_agent"));
            for _ in 0..2 {
                app.add_bot_instruction(bot_id, instruction, window, cx);
            }
            assert_eq!(
                app.composer.read(cx).content(cx),
                format!("{instruction}\n\nkeep me")
            );
            assert!(app.selected_session().unwrap().turns.is_empty());
            app.state.session_mut(bot_id).unwrap().runtime_mode = RuntimeMode::FullAccess;
            app.state.last_model = Some("other-project".into());
            app.new_topic(window, cx);
            app.new_topic(window, cx);
            app.return_to_bot_topic(window, cx);
            count
        })
        .unwrap();
    cx.run_until_parked();
    window
        .update(cx, |app, window, cx| {
            assert_eq!(app.state.selected_session, Some(bot_id));
            assert_eq!(app.bot_history_items("").len(), 0);
            app.new_topic(window, cx);
        })
        .unwrap();
    cx.run_until_parked();
    let second = app.update(cx, |app, cx| {
        let second = app.bot.draft.unwrap();
        assert_ne!(second, bot_id);
        assert_eq!(app.state.sessions.len(), count + 1);
        assert_eq!(
            app.selected_session().unwrap().runtime_mode,
            RuntimeMode::Auto
        );
        assert_eq!(
            app.selected_session().unwrap().model.as_deref(),
            Some("fixture")
        );
        assert!(app.composer.read(cx).content(cx).is_empty());
        let submission = app
            .submission_with_attachments("another question", cx)
            .unwrap();
        app.submit_composer_submission(submission, cx);
        assert!(app.bot_blocks_input());
        second
    });
    cx.run_until_parked();
    window
        .update(cx, |app, _window, cx| {
            assert_eq!(app.bot_session(), Some(second));
            assert!(app.bot.draft.is_none());
            let sent = app.state.session_mut(second).unwrap();
            assert_eq!(sent.turns.len(), 1);
            assert_eq!(native_id(sent), Some("second"));
            // The fixture has no live provider. Deliver the foreground event
            // through the same handler as the runtime drain loop.
            sent.status = SessionStatus::Working;
            approval.store(true, std::sync::atomic::Ordering::SeqCst);
            let mut runtime = app.runtimes.remove(&second).unwrap();
            assert!(app.handle_driver_event(
                second,
                &mut runtime,
                DriverEvent::Permission {
                    request_id: "foreground".into(),
                    external_acp_parent_id: None,
                    title: "test".into(),
                    detail: Default::default(),
                    options: Vec::new(),
                },
                true,
                cx
            ));
            app.runtimes.insert(second, runtime);
            assert_eq!(app.visible_bot_approval(), Some("second"));
        })
        .unwrap();
    cx.run_until_parked();
    window
        .update(cx, |app, window, cx| {
            assert_eq!(app.bot.today_attention_count(None).0, 1);
            assert_eq!(
                app.bot.today_attention_count(app.visible_bot_approval()).0,
                0
            );
            assert!(app.bot_sidebar_badge(Some(second)).is_none());
            assert_eq!(app.bot_history_items("Topic A").len(), 1);
            assert!(app.bot_history_items("missing").is_empty());
            for grouping in [SidebarGrouping::Project, SidebarGrouping::Updated] {
                app.state.sidebar_grouping = grouping;
                assert!(!app.local_history_contains(bot_id));
                assert!(!app.local_history_contains(second));
            }
            app.open_bot_history("native".into(), window, cx);
        })
        .unwrap();
    cx.run_until_parked();
    window
        .update(cx, |app, window, cx| {
            assert_eq!(app.bot_session(), Some(second));
            assert_eq!(app.state.selected_session, Some(bot_id));
            assert!(app.visible_bot_approval().is_none());
            assert!(app.bot_sidebar_badge(Some(second)).is_some());
            assert_eq!(
                app.bot.today_attention_count(app.visible_bot_approval()).0,
                1
            );
            assert!(app.submission_with_attachments("do not send", cx).is_none());
            app.open_bot(window, cx);
        })
        .unwrap();
    cx.run_until_parked();
    window
        .update(cx, |app, _window, cx| {
            assert_eq!(app.state.selected_session, Some(second));
            assert_eq!(app.visible_bot_approval(), Some("second"));
            assert!(app.bot_sidebar_badge(Some(second)).is_none());
            approval.store(false, std::sync::atomic::Ordering::SeqCst);
            let mut runtime = app.runtimes.remove(&second).unwrap();
            assert!(app.handle_driver_event(
                second,
                &mut runtime,
                DriverEvent::PermissionResolved {
                    request_id: "foreground".into()
                },
                true,
                cx
            ));
            app.runtimes.insert(second, runtime);
            assert_eq!(
                app.bot.today_attention_count(None).0,
                0,
                "resolved card remained in the cache"
            );
            let sent = app.state.session_mut(second).unwrap();
            sent.finish_active_turn(TurnStatus::Completed);
            sent.status = SessionStatus::Idle;
        })
        .unwrap();
    cx.run_until_parked();
    window
        .update(cx, |app, _window, cx| {
            assert_eq!(
                app.bot.today_attention_count(app.visible_bot_approval()).0,
                1,
                "lost independent background approval"
            );
            assert!(app.bot_sidebar_badge(Some(second)).is_some());
            app.test_open_today(cx);
        })
        .unwrap();
    cx.run_until_parked();
    window
        .update(cx, |app, window, cx| {
            assert_eq!(
                app.active_right_panel_surface(),
                Some(&RightPanelSurface::BotToday)
            );
            app.test_navigate_today(window, cx);
        })
        .unwrap();
    cx.run_until_parked();
    window
        .update(cx, |app, window, cx| {
            assert_eq!(app.state.selected_session, Some(bot_id));
            assert_ne!(
                app.active_right_panel_surface(),
                Some(&RightPanelSurface::DeerFlowTasks),
                "approval navigation must stay in the source chat"
            );
            assert!(app.bot_blocks_input());
            assert_eq!(app.bot.home.as_ref().unwrap().revision, 2);
            app.resume_bot_topic("native".into(), window, cx);
        })
        .unwrap();
    cx.simulate_prompt_answer(crate::i18n::label("bot.resume"));
    cx.run_until_parked();
    app.update(cx, |app, cx| {
        assert_eq!(app.bot_session(), Some(bot_id));
        assert_eq!(app.bot_history_items("").len(), 1);
        let instruction = crate::i18n::label("bot.delegate_draft");
        assert_eq!(
            app.composer.read(cx).content(cx),
            format!("{instruction}\n\nkeep me")
        );
        assert!(!app.bot_blocks_input());
        assert!(app.valid_task_reference("normal question"));
        assert!(!app.valid_task_reference("[task_status missing rev=0]\nquestion"));
        assert!(
            app.submission_with_attachments("[task_status missing rev=0]", cx)
                .is_none()
        );
    });
    window
        .update(cx, |app, window, cx| app.open_history_palette(window, cx))
        .unwrap();
    cx.run_until_parked();
    // GPUI's TestWindow does not request frames. Mirror the focus that
    // the palette and menu assign in their on_next_frame callbacks.
    window
        .update(cx, |app, window, cx| {
            let search = app.command_palette.test_topic_input(None);
            window.focus(&search.read(cx).focus(), cx);
        })
        .unwrap();
    cx.run_until_parked();
    cx.simulate_keystrokes(window.into(), "shift-f10");
    window
        .update(cx, |app, window, cx| {
            let menu = app.menu_handle("bot-history-0", cx);
            assert!(menu.is_open());
            window.focus(menu.focus_handle(), cx);
        })
        .unwrap();
    cx.run_until_parked();
    cx.simulate_keystrokes(window.into(), "home down enter");
    app.update(cx, |app, cx| {
        app.command_palette
            .test_topic_input(Some("second"))
            .update(cx, |input, cx| input.set_content("Updated title", cx));
    });
    cx.run_until_parked();
    cx.simulate_keystrokes(window.into(), "enter");
    cx.run_until_parked();
    window
        .update(cx, |app, window, cx| {
            assert_eq!(app.bot_history_items("Updated title").len(), 1);
            app.delete_bot_topic("second".into(), window, cx);
        })
        .unwrap();
    cx.simulate_prompt_answer(crate::i18n::label("common.cancel"));
    cx.run_until_parked();
    window
        .update(cx, |app, window, cx| {
            assert_eq!(app.bot_history_items("Updated title").len(), 1);
            let search = app.command_palette.test_topic_input(None);
            window.focus(&search.read(cx).focus(), cx);
        })
        .unwrap();
    cx.run_until_parked();
    cx.simulate_keystrokes(window.into(), "shift-f10");
    window
        .update(cx, |app, window, cx| {
            let menu = app.menu_handle("bot-history-0", cx);
            assert!(menu.is_open());
            window.focus(menu.focus_handle(), cx);
        })
        .unwrap();
    cx.run_until_parked();
    cx.simulate_keystrokes(window.into(), "end enter");
    cx.simulate_prompt_answer(crate::i18n::label("bot.delete"));
    cx.run_until_parked();
    app.update(cx, |app, _cx| {
        assert_eq!(app.bot_session(), Some(bot_id));
        assert!(app.bot_history_items("").is_empty());
        assert!(!app.state.sessions.iter().any(|s| s.id == second));
        // Plan mode & disabled subagents block background delegation draft.
        let mut plan_home = envelope("ready", Some("native"), 5);
        plan_home["data"]["session"] =
            json!({"cwd":"workspace","approval_mode":"auto","mode":"plan","subagents":true});
        app.bot.home = Home::from_envelope(&plan_home);
        assert!(app.bot_delegation_block().is_some());
        plan_home["data"]["session"] =
            json!({"cwd":"workspace","approval_mode":"auto","mode":"default","subagents":false});
        app.bot.home = Home::from_envelope(&plan_home);
        assert!(app.bot_delegation_block().is_some());
        plan_home["data"]["session"] =
            json!({"cwd":"workspace","approval_mode":"auto","mode":"default","subagents":true});
        app.bot.home = Home::from_envelope(&plan_home);
        assert!(app.bot_delegation_block().is_none());
        // Shut down mock runtime forwarders while Waku still owns event_wake_tx.
        app.runtimes.clear();
    });
    std::thread::sleep(Duration::from_millis(50));
}
