use super::*;
use gpui::{ScrollDelta, ScrollWheelEvent, TestAppContext, size};

fn session(id: u128) -> SidebarRow {
    SidebarRow::Session(Uuid::from_u128(id))
}

#[test]
fn refreshing_one_list_keeps_the_other_list_and_the_visible_session_in_place() {
    let lists = SidebarLists::default();
    lists.team.replace_tail(0, 20);
    lists.sync_history((1..=40).map(session).collect());
    lists.local.state.scroll_to(ListOffset {
        item_ix: 17,
        offset_in_item: px(13.0),
    });
    lists.team.replace_tail(20, 21);
    lists.team.reveal_task(15, px(156.0));
    assert_eq!(lists.local.state.logical_scroll_top().item_ix, 17);
    assert_eq!(lists.team.state.logical_scroll_top().item_ix, 13);
    lists.team.reveal_task(14, px(156.0));
    assert_eq!(lists.team.state.logical_scroll_top().item_ix, 13);

    lists.sync_history((0..=40).map(session).collect());
    let top = lists.local.state.logical_scroll_top();
    assert_eq!(lists.history.borrow().rows[top.item_ix], session(18));
    assert_eq!(top.offset_in_item, px(13.0));
    assert_eq!(lists.team.state.logical_scroll_top().item_ix, 13);
    lists.team.reveal_task(2, px(156.0));
    assert_eq!(lists.team.state.logical_scroll_top().item_ix, 2);
}

#[test]
fn local_height_includes_group_headers_spacers_and_show_more() {
    let lists = SidebarLists::default();
    let group = SidebarGroup::Updated(SessionDateGroup::Today);
    let mut rows = Vec::new();
    append_sidebar_group_rows(&mut rows, group, &[Uuid::new_v4()], false, true);
    lists.sync_history(rows);
    assert_eq!(lists.history.borrow().height, px(30.0 + 52.0 + 30.0 + 10.0));
    lists.sync_history(vec![SidebarRow::Header(group), SidebarRow::GroupSpacer]);
    assert_eq!(lists.history.borrow().height, px(40.0));
    lists.sync_history(Vec::new());
    assert_eq!(lists.history.borrow().height, Pixels::ZERO);
    assert_eq!(lists.local.state.item_count(), 0);
}

// Exercise the real GPUI lists, scrollbar overlays and wheel hit testing
// without starting a daemon or opening a user's workspace.
struct SidebarHarness {
    lists: SidebarLists,
    collapsed: Option<SidebarSection>,
}

impl Render for SidebarHarness {
    fn render(&mut self, window: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
        let theme = Theme::current(cx);
        let row = |_, _: &mut Window, _: &mut App| {
            div()
                .w_full()
                .h(px(SIDEBAR_SESSION_ROW_HEIGHT))
                .into_any_element()
        };
        let team = &self.lists.team;
        let local = &self.lists.local;
        let show_local = self.collapsed != Some(SidebarSection::Local);
        let height = sidebar_team_height(
            window.viewport_size().height,
            team.state.item_count(),
            if show_local {
                self.lists.history.borrow().height
            } else {
                Pixels::ZERO
            },
        );
        let fixed = |h| div().flex_none().h(px(h));
        div()
            .size_full()
            .flex()
            .flex_col()
            .child(fixed(SIDEBAR_TITLEBAR_HEIGHT))
            .child(fixed(
                2.0 * SIDEBAR_ACTION_ROW_HEIGHT + SIDEBAR_SECTION_HEIGHT,
            ))
            .when(self.collapsed != Some(SidebarSection::Team), |el| {
                el.child(team.render("team-list", row, &theme).h(height))
            })
            .child(fixed(SIDEBAR_ACTION_ROW_HEIGHT + SIDEBAR_SECTION_HEIGHT))
            .when(show_local, |el| {
                el.child(local.render("local-list", row, &theme).flex_1())
            })
            .child(fixed(SIDEBAR_FOOTER_HEIGHT))
    }
}

#[gpui::test]
fn wheel_is_local_to_each_viewport_and_collapse_preserves_offsets(cx: &mut TestAppContext) {
    let lists = SidebarLists::default();
    lists.team.replace_tail(0, 20);
    lists.sync_history((1..=200).map(session).collect());
    let team = lists.team.state.clone();
    let local = lists.local.state.clone();
    let (view, cx) = cx.add_window_view(|_, _| SidebarHarness {
        lists,
        collapsed: None,
    });
    cx.simulate_resize(size(px(240.0), px(680.0)));
    cx.run_until_parked();
    let offset = |list: &ListState| -list.scroll_px_offset_for_scrollbar().y;
    let wheel = |y, dy| ScrollWheelEvent {
        position: point(px(100.0), px(y)),
        delta: ScrollDelta::Pixels(point(px(0.0), px(dy))),
        ..Default::default()
    };
    assert_eq!(team.viewport_bounds().size.height, px(156.0));
    assert_eq!(local.viewport_bounds().size.height, px(256.0));
    assert_eq!(local.viewport_bounds().bottom(), px(640.0));
    assert_eq!(team.max_offset_for_scrollbar().y, px(884.0));
    assert_eq!(local.max_offset_for_scrollbar().y, px(10144.0));
    cx.simulate_event(wheel(500.0, -185.0));
    cx.run_until_parked();
    assert!(offset(&local) > Pixels::ZERO);
    assert_eq!(offset(&team), Pixels::ZERO);
    let local_top = offset(&local);
    cx.simulate_resize(size(px(300.0), px(680.0)));
    cx.run_until_parked();
    assert_eq!(local.max_offset_for_scrollbar().y, px(10144.0));
    assert_eq!(offset(&local), local_top);
    // Scrolling over the fixed schedule action must be inert.
    cx.simulate_event(wheel(325.0, -100.0));
    cx.run_until_parked();
    assert_eq!(offset(&team), Pixels::ZERO);
    assert_eq!(offset(&local), local_top);
    for delta in [-3000.0, -120.0] {
        cx.simulate_event(wheel(190.0, delta));
        cx.run_until_parked();
        assert_eq!(offset(&local), local_top);
    }
    let team_end = offset(&team);
    assert_eq!(team_end, px(20.0 * SIDEBAR_SESSION_ROW_HEIGHT - 156.0));
    for section in [SidebarSection::Team, SidebarSection::Local] {
        view.update(cx, |view, cx| {
            view.collapsed = Some(section);
            cx.notify();
        });
        cx.run_until_parked();
        let visible = if section == SidebarSection::Team {
            &local
        } else {
            &team
        };
        assert_eq!(visible.viewport_bounds().size.height, px(412.0));
        view.update(cx, |view, cx| {
            view.collapsed = None;
            cx.notify();
        });
        cx.run_until_parked();
        assert_eq!(offset(&local), local_top);
        if section == SidebarSection::Team {
            assert_eq!(offset(&team), team_end);
        }
    }
}
