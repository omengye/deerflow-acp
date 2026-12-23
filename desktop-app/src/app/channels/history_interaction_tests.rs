use super::ChannelSettings;
use super::conversation_list::can_open_channel_task;
use gpui::TestAppContext;
use serde_json::json;

#[test]
fn long_workspace_keeps_the_identifying_suffix() {
    use super::channel_list::display_workspace;
    assert_eq!(display_workspace("D:/demo"), "D:/demo");
    assert_eq!(
        display_workspace(r"D:\Projects\long-install-dir\user-data\agent-team\workspace"),
        "D:/…/user-data/agent-team/workspace"
    );
}

#[gpui::test]
fn channel_polls_follow_the_active_surface_and_do_not_touch_credentials(cx: &mut TestAppContext) {
    use super::ChannelPage;
    cx.add_empty_window().update(|window, cx| {
        let mut s = ChannelSettings::new(window, cx);
        assert_eq!(s.poll_request(), Some(json!({"operation":"channel.list"})));
        s.selected = "wechat".into();
        s.page = ChannelPage::Editor;
        assert_eq!(
            s.poll_request(),
            Some(json!({"operation":"channel.status","id":"wechat"}))
        );
        for phase in ["pending", "scanned"] {
            s.login = json!({"id":"attempt","state":phase});
            assert_eq!(
                s.poll_request(),
                Some(json!({"operation":"channel.login.poll","id":"wechat","login_id":"attempt"}))
            );
        }
        s.login["state"] = json!("verification_required");
        assert!(s.poll_request().is_none());
        s.verify
            .update(cx, |input, cx| input.set_content("12345", cx));
        s.options[1].update(cx, |input, cx| input.set_content("fixture", cx));
        s.reset_detail(cx);
        assert!(
            s.verify.read(cx).content().is_empty() && s.options[1].read(cx).content().is_empty()
        );
        assert!(s.login.is_null() && s.selected.is_empty());
        assert_eq!(s.poll_request(), Some(json!({"operation":"channel.list"})));
    });
}

#[gpui::test]
fn overview_tracks_other_instances_without_rebinding_or_repainting_on_heartbeat(
    cx: &mut TestAppContext,
) {
    cx.add_empty_window().update(|window, cx| {
        let mut s = ChannelSettings::new(window, cx);
        let mut items = vec![
            json!({"id":"feishu","descriptor":{"id":"feishu"},"unknown":0}),
            json!({"id":"wechat","descriptor":{"id":"wechat"},"connected":false,"revision":1}),
        ];
        assert!(s.update_items(&items, cx));
        items[1]["last_success"] = json!("2026-12-15T15:00:00Z");
        assert!(!s.update_items(&items, cx));
        items[1]["revision"] = json!(2);
        assert!(!s.update_items(&items, cx));
        assert_eq!(s.items[1]["revision"], 2);
        items[1]["connected"] = json!(true);
        assert!(s.update_items(&items, cx));
        items[0]["unknown"] = json!(2);
        assert!(s.update_items(&items, cx));
        assert!(s.selected.is_empty() && s.form.is_null());
        assert!(s.update_items(&[], cx));
        assert!(s.items.is_empty());
    });
}

#[gpui::test]
fn review_shortcut_opens_correct_page_and_account_once(cx: &mut TestAppContext) {
    cx.add_empty_window().update(|window, cx| {
        let mut s = ChannelSettings::new(window, cx);
        s.items = vec![json!({"id":"feishu","account":"active"})];
        s.selected = "feishu".into();
        s.jump_to_review = true;
        s.history = vec![json!({"account":"older","review_message_id":"other"}); 8];
        s.history
            .push(json!({"account":"active","review_message_id":"pending"}));
        s.select_requested_review();
        assert_eq!(s.history_page, 1);
        assert_eq!(s.confirm_review, Some(("active".into(), "pending".into())));
        s.confirm_review = None;
        s.history_page = 0;
        s.select_requested_review();
        assert!(s.confirm_review.is_none() && s.history_page == 0);
    });
}

#[test]
fn binding_and_policy_are_independent_of_transport() {
    use super::channel_list::{binding, policy};
    let mut app = json!({"id":"feishu","descriptor":{"id":"feishu"},"enabled":true,"connected":true,"authenticated":true,"bound":false,"approval":"full_access"});
    assert_eq!(policy(&app), "—");
    assert_eq!(
        binding(&app),
        crate::i18n::label("deerflow.channels.to_pair")
    );
    app["connected"] = json!(false);
    app["bound"] = json!(true);
    assert_eq!(
        binding(&app),
        crate::i18n::label("deerflow.channels.linked")
    );
    assert_eq!(policy(&app), "Full Access");
    app["approval"] = json!("auto");
    assert_eq!(policy(&app), "Auto");
    app["approval"] = json!("ask");
    assert_eq!(policy(&app), "Ask");
}

#[gpui::test]
fn review_confirms_only_the_selected_pending_message_including_sessionless_rows(
    cx: &mut TestAppContext,
) {
    cx.add_empty_window().update(|window, cx| {
        let mut state = ChannelSettings::new(window, cx);
        state.selected = "feishu".into();
        state.history = vec![
            json!({"account":"first", "session_id":"", "delivery_status":"rate_limited", "review_message_id":"old"}),
            json!({"account":"other", "session_id":"task", "review_message_id":"old"}),
        ];
        assert!(state.review_request().is_none());
        state.confirm_review = Some(("first".into(), "old".into()));
        assert_eq!(state.review_request(), Some(json!({
            "operation":"channel.review", "id":"feishu", "account":"first", "message_id":"old"
        })));
        state.history[0]["review_message_id"] = json!("new");
        assert!(state.review_request().is_none());
        state.clear_history();
        assert!(state.confirm_review.is_none());
    });
}

#[test]
fn channel_tasks_open_for_existing_provider_sessions_and_retained_local_history() {
    for status in ["completed", "running", "waiting_approval", "idle"] {
        assert!(can_open_channel_task(
            &json!({"session_id": "task", "status": status})
        ));
    }
    assert!(can_open_channel_task(
        &json!({"session_id": "task", "status": "history_only", "local_history": true})
    ));
    assert!(!can_open_channel_task(
        &json!({"session_id": "task", "status": "history_only"})
    ));
    assert!(!can_open_channel_task(
        &json!({"session_id": "", "local_history": true})
    ));
    assert!(!can_open_channel_task(&json!({})));
}

#[gpui::test]
fn deleting_the_last_row_on_a_page_only_removes_the_selected_accounts_session(
    cx: &mut TestAppContext,
) {
    cx.add_empty_window().update(|window, cx| {
        let mut settings = ChannelSettings::new(window, cx);
        settings.history = (0..8)
            .map(|id| json!({"account": "first", "session_id": id.to_string()}))
            .collect();
        settings
            .history
            .push(json!({"account": "second", "session_id": "3", "status": "history_only"}));
        settings.history_page = 1;
        settings.remove_history_row(&json!("second"), &json!("3"));
        assert_eq!(settings.history.len(), 8);
        assert_eq!(settings.history[3]["session_id"], "3");
        assert_eq!(settings.history_page, 0);
    });
}

#[gpui::test]
fn refreshing_channel_history_keeps_the_current_page_in_bounds(cx: &mut TestAppContext) {
    cx.add_empty_window().update(|window, cx| {
        let mut settings = ChannelSettings::new(window, cx);
        settings.history = (0..9)
            .map(|id| json!({"session_id": id.to_string()}))
            .collect();
        settings.history_page = 1;
        settings.clamp_history_page();
        assert_eq!(settings.history_page, 1);

        settings.history.truncate(8);
        settings.clamp_history_page();
        assert_eq!(settings.history_page, 0);

        settings.history.clear();
        settings.clamp_history_page();
        assert_eq!(settings.history_page, 0);
    });
}
