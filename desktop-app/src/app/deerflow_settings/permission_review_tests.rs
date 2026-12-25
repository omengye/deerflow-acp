//! Exercise the real settings request lifecycle and confirmation dialogs with
//! a private profile and a mock local service. No user's approvals are touched.
use super::*;
use crate::app::settings_test_daemon::fixture_daemon;
use gpui::{TestAppContext, WindowOptions};

#[gpui::test]
fn review_shortcuts_tabs_and_confirmations(cx: &mut TestAppContext) {
    const WORKER: &str = "DEERFLOW_TEST_PERMISSION_REVIEW_WINDOW";
    let Some(profile) = std::env::var_os(WORKER) else {
        // The portable root is process-wide, so isolate it from other tests.
        let profile = tempfile::tempdir().unwrap();
        let test = std::thread::current().name().unwrap().to_owned();
        let output = std::process::Command::new(std::env::current_exe().unwrap())
            .args(["--exact", &test, "--nocapture"])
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
    let profile = Path::new(&profile);
    assert_eq!(waku_protocol::identity::portable_root(), profile);
    let mut rules: Vec<Value> = (0..10).map(|i| json!({
        "id":format!("samehead-{i}"), "tool":"execute", "workspace":"D:/example", "scope":"exact",
        "command":{"status":"available","text":"git status…"}
    })).collect();
    let daemon = fixture_daemon(profile, move |req| {
        match req["operation"].as_str()? {
            "permissions.remembered.list" => assert_eq!(req["include_commands"], true),
            "permissions.remembered.command" => {
                return Some(
                    json!({"status":"available","text":format!("git status -- {}",req["id"].as_str()?)}),
                );
            }
            "permissions.audit.command" => {
                return Some(
                    json!({"status":"redacted","text":format!("cmd {} [REDACTED]",req["seq"])}),
                );
            }
            "permissions.remembered.delete" => rules.retain(|row| row["id"] != req["id"]),
            "permissions.remembered.clear" => rules.clear(),
            "permissions.audit.list" => {
                assert_eq!(req["include_commands"], true);
                return Some(
                    json!({"next":0,"tasks":[{"run_id":"task","entries":[{"seq":17,"tool":"execute","command":{"status":"redacted","text":"cmd…"}}]}]}),
                );
            }
            _ => return None,
        }
        Some(json!({"rules":rules}))
    });
    let window = cx.update(|cx| {
        crate::theme::init(cx);
        crate::input::init(cx);
        crate::ui::menu::init(cx);
        crate::app::settings::init(cx);
        cx.open_window(WindowOptions::default(), |window, cx| {
            let (app, _) = Waku::build_window(window, cx, daemon);
            app.update(cx, |app, cx| {
                app.provider_detection_remaining = 1;
                app.settings_page = Some(SettingsPage::DeerFlowTools);
                let state = &mut app.deerflow_settings;
                state.status = json!({"running":true,"applied_generation":1});
                state.draft = Some(json!({}));
                state.dirty = true;
                state.status_pending = true;
                app.deerflow_select_section(Section::Tools, cx);
                assert!(!app.deerflow_settings.busy());
                // A settings search can switch tabs before the log request returns.
                app.open_permission_tab(Section::Audit, window, cx);
                assert!(app.deerflow_settings.busy());
                app.open_permission_tab(Section::Remembered, window, cx);
            });
            app
        })
        .unwrap()
    });
    cx.run_until_parked();
    window
        .update(cx, |app, window, cx| {
            let state = &mut app.deerflow_settings;
            assert_eq!(state.section, Section::Remembered);
            assert_eq!(state.remembered.rows.len(), 10, "{:?}", state.error);
            assert_eq!(state.remembered.rows[7].title(), "git status…");
            state.remembered.toggle(7);
            app.load_approval_command(cx);
            app.open_permission_tab(Section::Audit, window, cx);
        })
        .unwrap();
    cx.run_until_parked();
    window
        .update(cx, |app, _, cx| {
            assert!(app.audit_settings_active());
            assert_eq!(app.deerflow_settings.audit.page["next"], 0);
            app.toggle_audit_entry(16, true, cx);
            app.toggle_audit_entry(17, true, cx);
        })
        .unwrap();
    cx.run_until_parked();
    window
        .update(cx, |app, window, cx| {
            assert_eq!(
                app.deerflow_settings.audit.command.displayed(),
                Some("cmd 17 [REDACTED]")
            );
            app.open_permission_tab(Section::Remembered, window, cx);
        })
        .unwrap();
    cx.run_until_parked();
    window
        .update(cx, |app, window, cx| {
            assert_eq!(app.deerflow_settings.remembered.expanded, Some(7));
            assert_eq!(
                app.deerflow_settings.remembered.command.displayed(),
                Some("git status -- samehead-7")
            );
            app.confirm_approval_removal(Some("samehead-7"), window, cx);
        })
        .unwrap();
    assert!(cx.has_pending_prompt());
    cx.simulate_prompt_answer(label("common.cancel"));
    cx.run_until_parked();
    window
        .update(cx, |app, window, cx| {
            assert_eq!(app.deerflow_settings.remembered.rows.len(), 10);
            app.confirm_approval_removal(Some("samehead-7"), window, cx);
        })
        .unwrap();
    cx.simulate_prompt_answer(label("deerflow.perm_rules.revoke"));
    cx.run_until_parked();
    window
        .update(cx, |app, window, cx| {
            let view = &app.deerflow_settings.remembered;
            assert_eq!(view.rows.len(), 9);
            assert!(view.rows.iter().all(|row| row.id != "samehead-7"));
            assert_eq!(view.expanded, None);
            app.confirm_approval_removal(None, window, cx);
        })
        .unwrap();
    cx.simulate_prompt_answer(label("deerflow.perm_rules.clear_all"));
    cx.run_until_parked();
    window
        .update(cx, |app, _, cx| {
            let state = &app.deerflow_settings;
            assert!(state.dirty && state.remembered.loaded && state.remembered.rows.is_empty());
            assert_eq!(state.audit.page["next"], 0);
            app.deerflow_select_section(Section::Advanced, cx);
            assert!(!app.deerflow_settings.remembered.loaded);
            assert!(app.deerflow_settings.audit.page.is_null());
        })
        .unwrap();
}
