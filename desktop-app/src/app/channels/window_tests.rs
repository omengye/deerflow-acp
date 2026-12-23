//! Real settings controls in a simulated GPUI window with a private profile.
use super::*;
use crate::app::settings_test_daemon::fixture_daemon;
use gpui::{Modifiers, TestAppContext, VisualTestContext, WindowOptions};

fn demo_channels() -> Value {
    json!({"channels":[
        {"id":"feishu","descriptor":{"id":"feishu","name":"Feishu","login":["token"],"fields":[
            {"key":"app_id","label":"App ID","login":true,"required":true},
            {"key":"app_secret","label":"App Secret","login":true,"required":true,"secret":true}
        ]},"workspace":"D:/demo/one","revision":1,"enabled":true,"authenticated":true,
        "bound":true,"connected":true,"account":"test-app","phase":"connected",
        "approval":"auto","command_review":true,"unknown":1},
        {"id":"wechat","descriptor":{"id":"wechat","name":"WeChat","login":["qr"],"fields":[]},
        "workspace":"D:/demo/two","revision":2,"enabled":true,"authenticated":false,
        "bound":false,"connected":false,"phase":"login_required","approval":"auto"}
    ]})
}

fn click(v: &mut VisualTestContext, id: &'static str) {
    let button = v
        .debug_bounds(id)
        .unwrap_or_else(|| panic!("missing control {id}"));
    v.simulate_click(button.center(), Modifiers::none());
    v.run_until_parked();
    v.update(|window, cx| window.draw(cx).clear(cx));
}

#[gpui::test]
fn overview_is_separate_from_login_and_conversations(cx: &mut TestAppContext) {
    // The portable root is process-wide. Keep this fixture out of the user's profile.
    const WORKER: &str = "DEERFLOW_TEST_CHANNEL_WINDOW";
    let Some(profile) = std::env::var_os(WORKER) else {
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
    let profile = std::path::Path::new(&profile);
    assert_eq!(waku_protocol::identity::portable_root(), profile);
    let daemon = fixture_daemon(profile, |request| {
        let op = request["operation"].as_str()?;
        match op {
            "channel.list" => Some(demo_channels()),
            "channel.sessions" if request["id"] == "feishu" => Some(json!([
                {"account":"other","session_id":"old","review_message_id":"previous"},
                {"account":"test-app","session_id":"session","review_message_id":"pending","title":"Test"}
            ])),
            "channel.sessions" if request["id"] == "wechat" => Some(json!([])),
            "channel.login.start" if request["id"] == "wechat" => {
                Some(json!({"state":"pending","id":"example"}))
            }
            "channel.login.cancel" if request["id"] == "wechat" => Some(json!({"cancelled":true})),
            _ => None,
        }
    });
    let window = cx.update(|cx| {
        crate::theme::init(cx);
        crate::input::init(cx);
        crate::ui::menu::init(cx);
        crate::app::settings::init(cx);
        cx.open_window(WindowOptions::default(), |window, cx| {
            let (app, _) = Waku::build_window(window, cx, daemon);
            app.update(cx, |app, cx| {
                // Keep CLI discovery pending during the language change. A real
                // provider thread cannot signal the GPUI test scheduler.
                app.provider_detection_remaining = 1;
                app.set_language(crate::i18n::AppLanguage::SimplifiedChinese, window, cx);
                app.open_settings_page(SettingsPage::Channels, cx);
            });
            app
        })
        .unwrap()
    });
    let app = window.root(cx).unwrap();
    let mut v = VisualTestContext::from_window(window.into(), cx);
    for (width, compact) in [(1440., false), (705., true), (1440., false)] {
        v.simulate_resize(gpui::size(px(width), px(1040.)));
        v.run_until_parked();
        v.update(|window, cx| window.draw(cx).clear(cx));
        let card = v.debug_bounds("channel-card").unwrap();
        let table = v.debug_bounds("channel-viewport").unwrap();
        assert_eq!(v.debug_bounds("channel-headings").is_none(), compact);
        assert_eq!(table.size.height, px(if compact { 176. } else { 132. }));
        assert!(table.bottom() < card.bottom());
        let first = v.debug_bounds("channel-configure-feishu").unwrap();
        let second = v.debug_bounds("channel-configure-wechat").unwrap();
        let chats = v.debug_bounds("channel-chats-feishu").unwrap();
        assert_eq!(first.left(), second.left());
        assert!(first.right() < chats.left() && chats.right() <= table.right());
        assert!(second.bottom() < table.bottom() && second.top() > first.bottom());
        assert!(v.debug_bounds("channel-filter").is_some());
        assert!(v.debug_bounds("channel-workspace").is_none());
    }
    click(&mut v, "channel-configure-feishu");
    assert!(v.debug_bounds("channel-card").is_none());
    assert!(v.debug_bounds("channel-workspace").is_some());
    assert!(
        v.debug_bounds("channel-login").is_none(),
        "verified credentials must be collapsed"
    );
    app.update(cx, |app, cx| {
        app.channel_settings
            .workspace
            .update(cx, |input, cx| input.set_content("D:/draft", cx))
    });
    v.run_until_parked();
    click(&mut v, "channel-back");
    v.update(|_, cx| {
        assert_eq!(
            app.read(cx).channel_settings.confirm,
            Some(Confirmation::Discard)
        )
    });
    click(&mut v, "channel-confirm");
    v.update(|_, cx| assert_eq!(app.read(cx).channel_settings.page, ChannelPage::List));
    click(&mut v, "channel-review-link-feishu");
    v.update(|_, cx| {
        let s = &app.read(cx).channel_settings;
        assert_eq!(s.page, ChannelPage::Conversations);
        assert_eq!(
            s.confirm_review,
            Some(("test-app".into(), "pending".into()))
        );
    });
    assert!(v.debug_bounds("channel-workspace").is_none());
    click(&mut v, "channel-back");
    click(&mut v, "channel-chats-wechat");
    v.update(|_, cx| {
        let s = &app.read(cx).channel_settings;
        assert!(s.history_loaded && s.history.is_empty() && s.confirm_review.is_none());
    });
    click(&mut v, "channel-back");
    click(&mut v, "channel-configure-wechat");
    click(&mut v, "channel-login");
    v.update(|_, cx| assert!(app.read(cx).channel_settings.login_pending()));
    click(&mut v, "channel-back");
    v.update(|_, cx| {
        assert_eq!(
            app.read(cx).channel_settings.confirm,
            Some(Confirmation::CancelLogin)
        )
    });
    click(&mut v, "channel-confirm");
    v.update(|_, cx| {
        let s = &app.read(cx).channel_settings;
        assert_eq!(s.page, ChannelPage::List);
        assert!(!s.login_pending());
    });
    assert!(v.debug_bounds("channel-card").is_some());
    click(&mut v, "channel-filter");
    v.simulate_keystrokes("t w o");
    v.run_until_parked();
    v.update(|window, cx| window.draw(cx).clear(cx));
    assert!(v.debug_bounds("channel-configure-feishu").is_none());
    assert!(v.debug_bounds("channel-configure-wechat").is_some());
}
