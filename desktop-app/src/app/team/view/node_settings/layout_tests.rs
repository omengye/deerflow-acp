use super::*;
use crate::app::team::config_file::TeamConfigDoc;
use gpui::{TestAppContext, size};

struct NodeListHarness(Editor);

impl Render for NodeListHarness {
    fn render(&mut self, window: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
        let compact = window.viewport_size().width < px(560.);
        let viewport = div().id("test-list").child(
            list(self.0.list.clone(), move |index, _, _| {
                let cell = |name: &'static str| {
                    div()
                        .h(px(18.))
                        .when(index == 0, |d| d.debug_selector(|| name.into()))
                };
                node_columns(
                    div().child("desktop"),
                    (!compact).then(|| cell("row-permission")),
                    cell("row-actions"),
                )
                .h(px(ROW_HEIGHT))
                .into_any_element()
            })
            .size_full(),
        );
        let add = div()
            .w(px(108.))
            .h(px(31.))
            .debug_selector(|| "node-add".into());
        let card = node_list_panel(Theme::dark(), compact, &self.0, add, viewport, cx);
        // As in Team settings, the card must report its intrinsic height to
        // the scrolling page so that the next sibling clears the entire list.
        div().id("scroll").size_full().overflow_y_scroll().child(
            div().flex().flex_col().gap(px(14.)).child(card).child(
                node_save_bar()
                    .debug_selector(|| "save-bar".into())
                    .child(div().w(px(120.)).h(px(29.))),
            ),
        )
    }
}

#[gpui::test]
fn card_encloses_toolbar_and_rows_before_save_bar(cx: &mut TestAppContext) {
    let (view, cx) = cx.add_window_view(|window, cx| NodeListHarness(Editor::new(window, cx)));
    for width in [760., 560., 490., 360.] {
        cx.simulate_resize(size(px(width), px(840.)));
        for count in [0, 1, 2, 7, 12] {
            view.update(cx, |view, cx| {
                let profiles: String = (0..count)
                    .map(|i| format!("[profiles.node-{i}]\n"))
                    .collect();
                view.0.reset(&TeamConfigDoc::parse(&profiles).unwrap(), cx);
                cx.notify();
            });
            cx.run_until_parked();
            let card = cx.debug_bounds("node-card").unwrap();
            let toolbar = cx.debug_bounds("node-toolbar").unwrap();
            let add = cx.debug_bounds("node-add").unwrap();
            let save = cx.debug_bounds("save-bar").unwrap();
            assert!(toolbar.top() > card.top() && toolbar.bottom() < card.bottom());
            assert!(add.top() >= toolbar.top() && add.bottom() <= toolbar.bottom());
            assert!(add.right() < card.right());
            assert!(save.top() >= card.bottom() + px(14.));
            let body = cx
                .debug_bounds(if count == 0 {
                    "node-empty"
                } else {
                    "node-viewport"
                })
                .unwrap();
            assert!(body.top() >= toolbar.bottom());
            assert!(
                body.bottom() < card.bottom() && body.bottom() < save.top(),
                "width={width}, count={count}, card={card:?}, body={body:?}, save={save:?}"
            );
            if count == 0 {
                continue;
            }
            assert_eq!(body.size.height, px(ROW_HEIGHT * count.min(7) as f32));
            if count > 1 {
                let filter = cx.debug_bounds("node-filter").unwrap();
                if width >= 560. {
                    assert!(filter.right() < add.left());
                    assert!(filter.top() >= toolbar.top() && filter.bottom() <= toolbar.bottom());
                } else {
                    assert!(filter.top() > toolbar.bottom() && filter.bottom() < body.top());
                }
            }
            if width >= 560. {
                let headings = cx.debug_bounds("node-headings").unwrap();
                assert!(headings.top() > toolbar.bottom());
                assert_eq!(headings.bottom(), body.top());
                for (label, cell) in [
                    ("node-heading-permission", "row-permission"),
                    ("node-heading-actions", "row-actions"),
                ] {
                    let label = cx.debug_bounds(label).unwrap();
                    let cell = cx.debug_bounds(cell).unwrap();
                    assert_eq!((label.left(), label.right()), (cell.left(), cell.right()));
                }
            }
        }
    }
}
