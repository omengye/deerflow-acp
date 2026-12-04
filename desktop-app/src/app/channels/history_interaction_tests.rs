use super::ChannelSettings;
use super::conversation_list::can_open_channel_task;
use gpui::TestAppContext;
use serde_json::json;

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
