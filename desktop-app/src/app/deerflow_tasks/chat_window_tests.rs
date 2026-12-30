//! Exercise the chat, composer and inspector together in a private GPUI test window.
use super::tests::approval_browser;
use super::*;
use crate::app::settings_test_daemon::fixture_daemon;
use gpui::{Modifiers, TestAppContext, VisualTestContext, WindowOptions};
use serde_json::json;

fn draw(view: &mut VisualTestContext) {
    view.run_until_parked();
    view.update(|window, cx| window.draw(cx).clear(cx));
}

fn click(view: &mut VisualTestContext, selector: &'static str) {
    let button = view
        .debug_bounds(selector)
        .unwrap_or_else(|| panic!("missing {selector}"));
    view.simulate_click(button.center(), Modifiers::none());
    draw(view);
}

#[gpui::test]
fn chat_owns_the_decision_and_preserves_the_draft_with_inspector_open(cx: &mut TestAppContext) {
    // Portable roots are process-global. The local test daemon never contacts a provider.
    const WORKER: &str = "DEERFLOW_TEST_CHILD_APPROVAL_WINDOW";
    let Some(profile) = std::env::var_os(WORKER) else {
        let profile = tempfile::tempdir().unwrap();
        let name = std::thread::current().name().unwrap().to_owned();
        let output = std::process::Command::new(std::env::current_exe().unwrap())
            .args(["--exact", &name, "--nocapture"])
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
    let daemon = fixture_daemon(profile, |_| None);
    let workspace = tempfile::tempdir().unwrap();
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
                let project = Project::from_path(workspace.path().to_owned());
                let mut chat = AgentSession::new(project.id, ProviderKind::DeerFlow);
                chat.workspace = SessionWorkspace::Local;
                chat.provider_cursor = Some(ProviderResumeCursor::DeerFlow {
                    session_id: "session".into(),
                });
                let id = chat.id;
                app.state.projects.push(project);
                app.state.push_session(chat);
                app.select_session(id, cx);
                app.start_idle_runtime(id, cx);
            });
            app
        })
        .unwrap()
    });
    let app = window.root(cx).unwrap();
    cx.run_until_parked();
    let id = app.update(cx, |app, cx| {
        let chat = app.selected_session().unwrap();
        let id = chat.id;
        assert!(app.runtimes.contains_key(&id));
        let mut b = approval_browser();
        b.sync_runtime(chat);
        b.capabilities.status_updates = true;
        b.capabilities.executions = false;
        b.show_management = true;
        let req = b.begin_chat_read().unwrap();
        b.accept(
            &req,
            Response::Permission(json!({
                "sessionId":"child", "toolCallId":"call", "toolName":"write_file",
                "configVersion":2, "arguments":{"path":"report.md","content":"hello"}
            })),
        )
        .unwrap();
        app.deerflow_tasks.insert(id, b);
        app.composer
            .update(cx, |input, cx| input.set_content("unfinished draft", cx));
        cx.notify();
        id
    });
    let mut view = VisualTestContext::from_window(window.into(), cx);
    for (w, h) in [(700., 650.), (1440., 980.)] {
        view.simulate_resize(gpui::size(px(w), px(h)));
        draw(&mut view);
        let card = view.debug_bounds("df-chat-approval").unwrap();
        let input = view.debug_bounds("chat-composer").unwrap();
        assert!(card.bottom() <= input.top() && input.bottom() <= px(h));
        assert!(card.size.height <= px(h * 0.48 + 1.0));
        assert!(view.debug_bounds("df-chat-allow").is_some());
    }
    app.update(cx, |app, cx| {
        app.open_right_panel_surface(RightPanelSurface::DeerFlowTasks, cx);
        // The inspector lays out at its final width from the very first frame,
        // but only its animated clip participates in the chat width calculation.
        // Measure the fully open layout, independent of the host's clock.
        app.right_panel_slide = None;
        app.maybe_refresh_deerflow_tasks(cx);
    });
    draw(&mut view);
    // The test daemon acknowledges the panel poll. Feed it the same snapshot
    // a second time and confirm this neither duplicates nor consumes the card.
    app.update(cx, |app, cx| {
        let b = app.deerflow_tasks.get_mut(&id).unwrap();
        let cmd = b.pending.clone().unwrap();
        assert!(matches!(cmd.action, Action::List { .. }));
        let nodes = b.nodes.values().map(|n| n.node.clone()).collect();
        b.accept(
            &cmd,
            Response::Page(waku_protocol::deerflow_tasks::Page {
                session_id: "session".into(),
                nodes,
                next_cursor: String::new(),
                has_more: false,
                consistency: "live_keyset".into(),
            }),
        )
        .unwrap();
        assert!(b.current_permission_action().is_some());
        cx.notify();
    });
    draw(&mut view);
    // A cached pane does not emit debug selectors on every redraw. The root
    // publishes the width it actually reserved for this frame in either case.
    let panel_left = app.update(cx, |app, _| {
        assert_eq!(
            app.active_right_panel_surface(),
            Some(&RightPanelSurface::DeerFlowTasks)
        );
        assert!(app.right_panel_visible && app.right_panel_rendered_width > 0.);
        px(1440. - app.right_panel_rendered_width)
    });
    let panel_left = view
        .debug_bounds("df-task-inspector")
        .map_or(panel_left, |panel| panel.left());
    for control in [
        "df-chat-approval",
        "df-chat-allow",
        "df-chat-reject",
        "chat-composer",
    ] {
        let bounds = view.debug_bounds(control).unwrap();
        assert!(
            bounds.right() <= panel_left + px(1.),
            "{control} {bounds:?} overlaps the task pane starting at {panel_left:?}"
        );
    }
    click(&mut view, "df-chat-collapse");
    assert!(view.debug_bounds("df-chat-allow").is_none());
    assert!(view.debug_bounds("df-chat-reject").is_none());
    app.update(cx, |app, _| {
        assert!(app.right_panel_visible && app.right_panel_rendered_width > 0.);
        assert!(app.deerflow_tasks[&id].review.collapsed);
    });
    click(&mut view, "df-chat-collapse");
    app.update(cx, |app, _| {
        let b = &app.deerflow_tasks[&id];
        assert!(!b.review.collapsed && b.review.preview.is_some());
        assert!(
            b.current_permission_action().is_some() && b.pending.is_none(),
            "unexpected request: {:?}",
            b.pending
        );
    });
    click(&mut view, "df-chat-reject");
    app.update(cx, |app, cx| {
        assert_eq!(app.composer.read(cx).content(cx), "unfinished draft");
        let b = &app.deerflow_tasks[&id];
        let Action::Approve {
            task_id, decisions, ..
        } = &b
            .pending
            .as_ref()
            .expect("click submits an explicit decision")
            .action
        else {
            panic!("wrong action")
        };
        assert_eq!(task_id, "task");
        assert_eq!(decisions.len(), 1);
        assert_eq!(decisions[0].decision, Decision::RejectOnce);

        // End the mock event pump on the GPUI test thread. Otherwise the last
        // sender can drop on the driver's OS thread during window teardown.
        app.event_wake_tx.close();
        app.runtimes.clear();
    });
}
