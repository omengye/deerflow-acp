use super::*;
use gpui::{
    Bounds, Element, ElementId, GlobalElementId, Hitbox, Hsla, InspectorElementId, LayoutId,
    Pixels, Refineable, Style,
};
use std::cell::RefCell;

const CHAT: &str = "df-provider-proto-chat_completions";
const RESPONSES: &str = "df-provider-proto-responses";
const SAVE: &str = "df-provider-save";

thread_local! {
    static STYLES: RefCell<BTreeMap<String, Style>> = RefCell::default();
}

pub(in crate::app::deerflow_settings) fn record_style<E: Styled>(id: &str, mut element: E) -> E {
    let mut style = Style::default();
    style.refine(element.style());
    STYLES.with_borrow_mut(|styles| styles.insert(id.into(), style));
    element
}

pub(in crate::app::deerflow_settings) fn record_button(button: Stateful<Div>) -> Stateful<Div> {
    if let Some(ElementId::Name(id)) = Element::id(&button)
        && matches!(
            id.as_ref(),
            "df-save"
                | "df-provider-fetch"
                | "df-provider-fixture"
                | "df-provider-action-secondary"
        )
    {
        return record_style(&id, button);
    }
    button
}

// Windows TestWindow has no screenshot backend. Observe the real element at paint time
// with the same hitbox and focus identity that GPUI passes to Div::paint.
pub(in crate::app::deerflow_settings) fn observe_protocol(
    button: Stateful<Div>,
) -> impl IntoElement {
    ProtocolPaint(button)
}

struct ProtocolPaint(Stateful<Div>);

impl IntoElement for ProtocolPaint {
    type Element = Self;
    fn into_element(self) -> Self {
        self
    }
}

impl Element for ProtocolPaint {
    type RequestLayoutState = <Stateful<Div> as Element>::RequestLayoutState;
    type PrepaintState = Option<Hitbox>;
    fn id(&self) -> Option<ElementId> {
        Element::id(&self.0)
    }
    fn source_location(&self) -> Option<&'static std::panic::Location<'static>> {
        self.0.source_location()
    }
    fn request_layout(
        &mut self,
        id: Option<&GlobalElementId>,
        inspector: Option<&InspectorElementId>,
        window: &mut Window,
        cx: &mut App,
    ) -> (LayoutId, Self::RequestLayoutState) {
        self.0.request_layout(id, inspector, window, cx)
    }
    fn prepaint(
        &mut self,
        id: Option<&GlobalElementId>,
        inspector: Option<&InspectorElementId>,
        bounds: Bounds<Pixels>,
        layout: &mut Self::RequestLayoutState,
        window: &mut Window,
        cx: &mut App,
    ) -> Self::PrepaintState {
        self.0.prepaint(id, inspector, bounds, layout, window, cx)
    }
    fn paint(
        &mut self,
        id: Option<&GlobalElementId>,
        inspector: Option<&InspectorElementId>,
        bounds: Bounds<Pixels>,
        layout: &mut Self::RequestLayoutState,
        hitbox: &mut Self::PrepaintState,
        window: &mut Window,
        cx: &mut App,
    ) {
        let name = self.id().unwrap().to_string();
        let style = self
            .0
            .interactivity()
            .compute_style(id, hitbox.as_ref(), window, cx);
        STYLES.with_borrow_mut(|styles| styles.insert(name, style));
        self.0
            .paint(id, inspector, bounds, layout, hitbox, window, cx);
    }
}

fn style(id: &str) -> Style {
    STYLES.with_borrow(|styles| {
        styles
            .get(id)
            .unwrap_or_else(|| panic!("missing style for {id}"))
            .clone()
    })
}

fn assert_colors(id: &str, fill: Hsla, border: Hsla, text: Hsla) {
    let style = style(id);
    assert_eq!(style.background, Some(fill.into()), "{id} fill");
    assert_eq!(style.border_color, Some(border), "{id} border");
    assert_eq!(style.text.color, Some(text), "{id} text");
}

fn draw(visual: &mut VisualTestContext) {
    visual.update(|window, cx| window.draw(cx).clear(cx));
}

fn click(visual: &mut VisualTestContext, selector: &'static str) {
    let center = visual.debug_bounds(selector).unwrap().center();
    visual.simulate_click(center, Modifiers::none());
    draw(visual);
}

fn hover(visual: &mut VisualTestContext, selector: &'static str) {
    let center = visual.debug_bounds(selector).unwrap().center();
    visual.simulate_mouse_move(center, None, Modifiers::none());
    draw(visual);
}

pub(super) fn check_themes(app: &Entity<Waku>, visual: &mut VisualTestContext) {
    use crate::theme::{ThemePreference, apply_theme_preference};
    for preference in [ThemePreference::Light, ThemePreference::Dark] {
        visual.simulate_mouse_move(gpui::point(px(1.0), px(1.0)), None, Modifiers::none());
        let theme = visual.update(|window, cx| {
            apply_theme_preference(preference, window, cx);
            window.draw(cx).clear(cx);
            Theme::current(cx)
        });
        assert_eq!(theme.is_dark, preference == ThemePreference::Dark);
        assert_colors(CHAT, theme.overlay, theme.accent, theme.text);
        assert_colors(
            RESPONSES,
            theme.raised,
            theme.border_strong,
            theme.text_secondary,
        );
        for id in [
            "df-provider-fetch",
            "df-provider-action-secondary",
            "df-save",
        ] {
            assert_colors(id, theme.raised, theme.border_strong, theme.text_secondary);
        }
        assert_colors(
            "df-provider-fixture",
            theme.sidebar_item_background,
            gpui::transparent_black(),
            theme.text,
        );
        let default = style("df-provider-default-status");
        assert_eq!(default.text.color, Some(theme.text));
        assert_eq!(default.text.font_weight, Some(FontWeight::MEDIUM));
        assert!(default.background.is_none() && default.border_color.is_none());
        assert_eq!(style("df-save").opacity, Some(0.5));
        click(visual, SAVE);
        visual.update(|_, cx| {
            assert!(
                app.read(cx)
                    .deerflow_settings
                    .providers
                    .pending_save
                    .is_none()
            )
        });

        hover(visual, RESPONSES);
        assert_colors(
            RESPONSES,
            theme.overlay,
            theme.border_strong,
            theme.text_secondary,
        );
        hover(visual, CHAT);
        assert_colors(CHAT, theme.overlay_strong, theme.accent, theme.text);
        click(visual, CHAT);
        assert_eq!(style(CHAT).border_widths.top, px(1.0).into());
        visual.simulate_keystrokes("tab");
        draw(visual);
        assert_eq!(style(RESPONSES).border_widths.top, px(2.0).into());
        assert_eq!(style(RESPONSES).border_color, Some(theme.accent));
        visual.simulate_keystrokes("enter");
        draw(visual);
        visual.update(|_, cx| {
            let state = &app.read(cx).deerflow_settings;
            assert!(state.dirty);
            assert_eq!(
                state.draft.as_ref().unwrap()["model_providers"][0]["api"],
                "responses"
            );
        });
        assert_colors("df-save", theme.overlay, theme.accent, theme.text);
        assert_ne!(style("df-save").opacity, Some(0.5));

        visual.update(|_, cx| {
            app.update(cx, |app, cx| {
                app.deerflow_settings.providers.loading = true;
                cx.notify();
            })
        });
        draw(visual);
        click(visual, SAVE);
        visual.update(|_, cx| {
            app.update(cx, |app, cx| {
                let state = &mut app.deerflow_settings;
                assert_eq!(
                    state.providers.pending_save.take(),
                    Some(("save".into(), state.edit_generation))
                );
                state.pending = Some("snapshot".into());
                cx.notify();
            })
        });
        draw(visual);
        hover(visual, CHAT);
        assert_colors(
            CHAT,
            theme.raised,
            theme.border_strong,
            theme.text_secondary,
        );
        assert_eq!(style(CHAT).opacity, Some(0.5));
        click(visual, CHAT);
        click(visual, SAVE);
        visual.update(|_, cx| {
            app.update(cx, |app, cx| {
                let state = &mut app.deerflow_settings;
                assert!(state.providers.pending_save.is_none());
                assert_eq!(
                    state.draft.as_ref().unwrap()["model_providers"][0]["api"],
                    "responses"
                );
                state.draft = state.saved_draft.clone();
                state.pending = None;
                state.dirty = false;
                state.providers.loading = true;
                app.deerflow_rebind(cx);
                cx.notify();
            })
        });
        draw(visual);
    }
}
