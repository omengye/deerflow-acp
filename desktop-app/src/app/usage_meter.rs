//! Context-window usage for the current DeerFlow session.
use gpui::{PathBuilder, relative};

use super::*;
use crate::usage::format_tokens;

const USAGE_METER_MENU_ID: &str = "usage-meter";

impl Waku {
    /// Whether the footer shows the gauge. Always true with a session
    /// selected — an empty ring is the honest "nothing measured yet" state,
    /// and hiding it would make the control feel intermittent.
    pub(super) fn usage_meter_available(&self) -> bool {
        self.selected_session().is_some()
    }

    /// Primary modifier + U: toggle the usage panel as if its footer trigger were clicked.
    pub(super) fn toggle_usage_panel_action(
        &mut self,
        _: &ToggleUsagePanel,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) {
        if self.settings_page.is_some() || !self.usage_meter_available() {
            return;
        }
        let menus = self.menus.borrow();
        let Some(handle) = menus.get(USAGE_METER_MENU_ID).cloned() else {
            return;
        };
        // A keyboard toggle produces no mouse-down for another open menu's
        // dismiss-on-down-out to see, so close the rest here.
        let other_open: Vec<_> = menus
            .iter()
            .filter(|(id, other)| id.as_ref() != USAGE_METER_MENU_ID && other.is_open())
            .map(|(_, other)| other.clone())
            .collect();
        drop(menus);
        window.defer(cx, move |window, cx| {
            for menu in other_open {
                menu.close(window, cx);
            }
            crate::ui::menu::toggle_popover(&handle, MenuAlign::AboveRight, window, cx);
        });
    }

    /// The footer's circular context gauge plus its anchored panel. `None`
    /// while there is nothing to show for the selected session's provider.
    pub(super) fn render_usage_meter(&self, cx: &mut Context<Self>) -> Option<AnyElement> {
        if !self.usage_meter_available() {
            return None;
        }
        let session = self.selected_session()?;
        let context = session.context_usage;
        let theme = Theme::current(cx);

        let weak = cx.entity().downgrade();
        let handle = self.menu_handle_with(USAGE_METER_MENU_ID, cx, move |open, window, cx| {
            if open {
                let mut card_focus = None;
                let _ = weak.update(cx, |this, cx| {
                    card_focus = this
                        .menus
                        .borrow()
                        .get(USAGE_METER_MENU_ID)
                        .map(|handle| handle.focus_handle().clone());
                    cx.notify();
                });
                // The card is deferred, so its focus handle joins the
                // dispatch tree only after the deferred draw — the same
                // two-frame wait the menus use. Focused, the card's menu
                // context is what lets `escape` dismiss it.
                if let Some(focus) = card_focus {
                    window.on_next_frame(move |window, _| {
                        window.on_next_frame(move |window, cx| window.focus(&focus, cx));
                    });
                }
            } else {
                let mut composer_focus = None;
                let _ = weak.update(cx, |this, cx| {
                    composer_focus = Some(this.composer.read(cx).focus());
                    cx.notify();
                });
                if let Some(focus) = composer_focus {
                    window.focus(&focus, cx);
                }
            }
        });

        let percent = context.and_then(context_percent);
        let fill = match percent {
            Some(percent) if percent >= 95.0 => theme.danger,
            Some(percent) if percent >= 80.0 => theme.warning,
            _ => theme.gauge,
        };
        let tooltip = match percent {
            Some(percent) => SharedString::from(tr!(
                "usage.context_used",
                percent = format!("{percent:.0}"),
                shortcut = crate::platform::primary_shortcut("⌘U", "Ctrl+U")
            )),
            None => SharedString::from(tr!(
                "usage.shortcut",
                shortcut = crate::platform::primary_shortcut("⌘U", "Ctrl+U")
            )),
        };

        let trigger = div()
            .id("usage-meter")
            .h(px(20.0))
            .px(px(5.0))
            .rounded(px(5.0))
            .flex()
            .items_center()
            .flex_none()
            .cursor_default()
            .hover(|element| element.bg(theme.overlay))
            .when(handle.is_open(), |element| element.bg(theme.overlay_strong))
            .tooltip(Tooltip::text(tooltip))
            .child(context_gauge(percent, theme.border_strong, fill));

        Some(popover(
            trigger,
            &handle,
            MenuAlign::AboveRight,
            move |handle, _, cx| {
                usage_panel(handle, context, cx)
            },
        ))
    }
}

/// Fraction of the window in use, capped at 100%. A provider (notably
/// OpenCode) can report a lifetime/cumulative token counter that exceeds the
/// model's window; the context can never be more than fully used, so anything
/// past the window reads as full rather than an impossible percentage.
pub(super) fn context_percent(usage: ContextUsage) -> Option<f64> {
    usage
        .window
        .filter(|window| *window > 0)
        .map(|window| (usage.tokens as f64 * 100.0 / window as f64).min(100.0))
}

/// The trigger glyph: a ring whose arc fills clockwise from 12 o'clock as the
/// context window does, over a faint full ring. An unknown fraction draws the
/// track alone. This is Zed's `CircularProgress` drawing sized for the footer
/// — `PathBuilder::stroke` arcs, which lyon tessellates correctly where a
/// hand-built annulus fill does not survive GPUI's fill rule.
fn context_gauge(percent: Option<f64>, track: Hsla, fill: Hsla) -> impl IntoElement {
    const SIZE: f32 = 13.0;
    const STROKE: f32 = 2.5;
    canvas(
        |_, _, _| (),
        move |bounds, _, window, _| {
            let center = bounds.center();
            let radius = px((SIZE - STROKE) / 2.0);

            // A full circle is two 180° arcs; lyon rejects a single
            // zero-length one.
            let full_circle = |builder: &mut PathBuilder| {
                builder.move_to(point(center.x + radius, center.y));
                builder.arc_to(
                    point(radius, radius),
                    px(0.0),
                    false,
                    true,
                    point(center.x - radius, center.y),
                );
                builder.arc_to(
                    point(radius, radius),
                    px(0.0),
                    false,
                    true,
                    point(center.x + radius, center.y),
                );
                builder.close();
            };

            let mut track_builder = PathBuilder::stroke(px(STROKE));
            full_circle(&mut track_builder);
            if let Ok(path) = track_builder.build() {
                window.paint_path(path, track);
            }

            let Some(percent) = percent else {
                return;
            };
            // Keep a visible sliver for a nearly-empty context.
            let fraction = ((percent / 100.0) as f32).clamp(0.0, 1.0).max(0.05);
            let mut arc_builder = PathBuilder::stroke(px(STROKE));
            if fraction >= 0.999 {
                full_circle(&mut arc_builder);
            } else {
                let start = -std::f32::consts::FRAC_PI_2;
                let angle = start + fraction * std::f32::consts::TAU;
                arc_builder.move_to(point(center.x, center.y - radius));
                arc_builder.arc_to(
                    point(radius, radius),
                    px(0.0),
                    fraction > 0.5,
                    true,
                    point(
                        center.x + radius * angle.cos(),
                        center.y + radius * angle.sin(),
                    ),
                );
            }
            if let Ok(path) = arc_builder.build() {
                window.paint_path(path, fill);
            }
        },
    )
    .w(px(SIZE))
    .h(px(SIZE))
    .flex_none()
}

fn usage_panel(
    handle: &ContextMenuHandle,
    context: Option<ContextUsage>,
    cx: &App,
) -> AnyElement {
    let theme = Theme::current(cx);
    let mut panel = div()
        // Focused on open so the surrounding menu context sees `escape`.
        .track_focus(handle.focus_handle())
        .w(px(320.0))
        .p(px(14.0))
        .rounded(px(10.0))
        .border_1()
        .border_color(theme.border_strong)
        .bg(theme.raised)
        .shadow_lg()
        .flex()
        .flex_col()
        .gap(px(12.0))
        .text_size(sp(12.5));

    // The context row always renders; a session with nothing measured yet
    // reads "0" over an empty track, exactly like the CLI's own panel.
    let usage = context.unwrap_or_default();
    let percent = context_percent(usage);
    let value = match (usage.window, percent) {
        (Some(window), Some(percent)) => format!(
            "{} / {} ({percent:.0}%)",
            format_tokens(usage.tokens.min(window)),
            format_tokens(window)
        ),
        // The transport reports occupancy but not the window size.
        _ => format_tokens(usage.tokens),
    };
    panel = panel.child(
        div()
            .flex()
            .flex_col()
            .gap(px(7.0))
            .child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(8.0))
                    .child(
                        div()
                            .text_color(theme.text)
                            .child(tr!("usage.context_window")),
                    )
                    .child(div().flex_1())
                    .child(
                        div()
                            .text_size(sp(12.5))
                            .text_color(theme.text_tertiary)
                            .child(SharedString::from(value)),
                    ),
            )
            .child(context_bar(&theme, usage, percent.unwrap_or(0.0))),
    );

    if let Some(breakdown) = usage.breakdown.filter(|item| item.total() > 0) {
        let rows = breakdown_rows(&theme, usage, breakdown);
        let mut section = div()
            .pt(px(8.0))
            .border_t_1()
            .border_color(theme.border)
            .flex()
            .flex_col()
            .gap(px(6.0))
            .child(
                div()
                    .text_size(sp(11.5))
                    .text_color(theme.text_tertiary)
                    .child(tr!("usage.breakdown_title")),
            );
        for row in &rows {
            section = section.child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(6.0))
                    .text_size(sp(12.0))
                    .child(div().w(px(7.0)).h(px(7.0)).rounded_full().flex_none().bg(row.color))
                    .child(div().text_color(theme.text_secondary).child(row.label.clone()))
                    .child(div().flex_1())
                    .child(
                        div()
                            .text_color(theme.text_tertiary)
                            .child(SharedString::from(format!(
                                "{} ({:.0}%)",
                                format_tokens(row.tokens),
                                row.share_percent
                            ))),
                    ),
            );
        }
        if let Some(reserve) = usage.output_reserve.filter(|value| *value > 0) {
            section = section.child(
                div()
                    .flex()
                    .items_center()
                    .gap(px(6.0))
                    .text_size(sp(11.5))
                    .child(div().w(px(7.0)).h(px(7.0)).rounded_full().flex_none().bg(theme.border_strong))
                    .child(div().text_color(theme.text_tertiary).child(tr!("usage.output_reserve")))
                    .child(div().flex_1())
                    .child(
                        div()
                            .text_color(theme.text_tertiary)
                            .child(SharedString::from(format_tokens(reserve))),
                    ),
            );
        }
        if let Some(mcp_percent) = mcp_overhead_percent(usage, breakdown) {
            section = section.child(
                div()
                    .mt(px(2.0))
                    .text_size(sp(11.5))
                    .text_color(theme.warning)
                    .child(SharedString::from(tr!(
                        "usage.mcp_hint",
                        percent = format!("{mcp_percent:.0}")
                    ))),
            );
        }
        panel = panel.child(section);
    }

    if let Some(threshold) = usage.compaction_threshold.filter(|value| *value > 0) {
        let effective_used = usage.tokens;
        let (label, color) = if effective_used >= threshold {
            (
                tr!("usage.compaction_due", threshold = format_tokens(threshold)),
                theme.warning,
            )
        } else {
            let remaining = threshold.saturating_sub(effective_used);
            let warn = remaining <= threshold / 5;
            (
                tr!(
                    "usage.compaction_headroom",
                    threshold = format_tokens(threshold),
                    remaining = format_tokens(remaining)
                ),
                if warn { theme.warning } else { theme.text_tertiary },
            )
        };
        panel = panel.child(
            div()
                .pt(px(6.0))
                .border_t_1()
                .border_color(theme.border)
                .flex()
                .flex_col()
                .gap(px(4.0))
                .child(div().text_size(sp(11.5)).text_color(color).child(SharedString::from(label)))
                .when_some(usage.estimate_scale.filter(|scale| *scale > 1.0), |el, scale| {
                    el.child(
                        div()
                            .text_size(sp(11.0))
                            .text_color(theme.text_tertiary)
                            .child(SharedString::from(tr!(
                                "usage.scale_note",
                                scale = format!("{scale:.2}")
                            ))),
                    )
                }),
        );
    }

    panel.into_any_element()
}

struct BreakdownRow {
    label: SharedString,
    tokens: u64,
    share_percent: f64,
    color: Hsla,
}

fn breakdown_rows(
    theme: &Theme,
    usage: ContextUsage,
    breakdown: waku_protocol::model::ContextBreakdown,
) -> Vec<BreakdownRow> {
    let total = breakdown.total().max(1);
    let denom = usage
        .window
        .filter(|window| *window > 0)
        .unwrap_or(total)
        .max(1);
    let palette = [
        (tr!("usage.bucket.system"), breakdown.system, theme.gauge),
        (tr!("usage.bucket.skills"), breakdown.skills, theme.accent),
        (tr!("usage.bucket.tools"), breakdown.tool_schemas, theme.success),
        (tr!("usage.bucket.mcp"), breakdown.mcp_tool_schemas, theme.warning),
        (tr!("usage.bucket.history"), breakdown.history, theme.code_text),
        (tr!("usage.bucket.tool_outputs"), breakdown.tool_outputs, theme.favorite),
        (tr!("usage.bucket.media"), breakdown.media, theme.danger),
    ];
    palette
        .into_iter()
        .filter(|(_, tokens, _)| *tokens > 0)
        .map(|(label, tokens, color)| BreakdownRow {
            label: SharedString::from(label),
            tokens,
            share_percent: (tokens as f64 * 100.0 / denom as f64).min(100.0),
            color,
        })
        .collect()
}

fn mcp_overhead_percent(
    usage: ContextUsage,
    breakdown: waku_protocol::model::ContextBreakdown,
) -> Option<f64> {
    if breakdown.mcp_tool_schemas == 0 {
        return None;
    }
    let total = breakdown.total().max(1);
    let share_of_input = breakdown.mcp_tool_schemas as f64 * 100.0 / total as f64;
    if let Some(window) = usage.window.filter(|window| *window > 0) {
        let share_of_window = breakdown.mcp_tool_schemas as f64 * 100.0 / window as f64;
        if share_of_window >= 10.0 || (usage.tokens * 2 >= window && share_of_input >= 20.0) {
            return Some(share_of_window.max(1.0).min(100.0));
        }
        return None;
    }
    if share_of_input >= 20.0 {
        Some(share_of_input.min(100.0))
    } else {
        None
    }
}

fn context_bar(theme: &Theme, usage: ContextUsage, percent: f64) -> Div {
    let Some(breakdown) = usage.breakdown.filter(|item| item.total() > 0) else {
        return meter_bar(theme, percent);
    };
    let rows = breakdown_rows(theme, usage, breakdown);
    if rows.is_empty() {
        return meter_bar(theme, percent);
    }
    let total_fraction = (percent / 100.0).clamp(0.0, 1.0) as f32;
    let total_fraction = if total_fraction > 0.0 {
        total_fraction.max(0.015)
    } else {
        0.0
    };
    let breakdown_total = breakdown.total().max(1) as f32;
    let mut track = div()
        .h(px(4.0))
        .w_full()
        .flex_none()
        .rounded_full()
        .overflow_hidden()
        .bg(theme.overlay_strong)
        .flex()
        .items_center();
    let mut remaining = total_fraction;
    for row in rows {
        if remaining <= 0.0 {
            break;
        }
        let seg_fraction = ((row.tokens as f32 / breakdown_total) * total_fraction)
            .max(0.008)
            .min(remaining);
        remaining = (remaining - seg_fraction).max(0.0);
        track = track.child(div().h_full().w(relative(seg_fraction)).bg(row.color));
    }
    track
}

fn meter_bar(theme: &Theme, percent: f64) -> Div {
    let fraction = (percent / 100.0).clamp(0.0, 1.0) as f32;
    let fraction = if fraction > 0.0 {
        fraction.max(0.015)
    } else {
        0.0
    };
    let fill = if percent >= 95.0 {
        theme.danger
    } else if percent >= 80.0 {
        theme.warning
    } else {
        theme.gauge
    };
    div()
        .h(px(3.0))
        .w_full()
        .flex_none()
        .rounded_full()
        .bg(theme.overlay_strong)
        .child(div().h_full().w(relative(fraction)).rounded_full().bg(fill))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn context_percent_caps_at_full_when_provider_over_reports() {
        // OpenCode reports lifetime/cumulative session counters that can run
        // far past the model's window; the meter must read "full", never an
        // impossible percentage like 472%.
        let usage = ContextUsage {
            tokens: 4_718_002,
            window: Some(1_000_000),
            ..ContextUsage::default()
        };
        assert_eq!(context_percent(usage), Some(100.0));
    }

    #[test]
    fn context_percent_reports_partial_usage_verbatim() {
        let usage = ContextUsage {
            tokens: 250_000,
            window: Some(1_000_000),
            ..ContextUsage::default()
        };
        assert_eq!(context_percent(usage), Some(25.0));
    }

    #[test]
    fn context_percent_is_none_without_a_positive_window() {
        assert_eq!(
            context_percent(ContextUsage {
                tokens: 4_718_002,
                window: None,
                ..ContextUsage::default()
            }),
            None
        );
        assert_eq!(
            context_percent(ContextUsage {
                tokens: 4_718_002,
                window: Some(0),
                ..ContextUsage::default()
            }),
            None
        );
    }

    #[test]
    fn deerflow_mcp_overhead_hint_triggers_when_mcp_schemas_dominate() {
        let breakdown = waku_protocol::model::ContextBreakdown {
            system: 1_000,
            skills: 500,
            tool_schemas: 1_000,
            mcp_tool_schemas: 15_000,
            history: 2_000,
            tool_outputs: 500,
            media: 0,
        };
        let usage = ContextUsage {
            tokens: 20_000,
            window: Some(100_000),
            breakdown: Some(breakdown),
            ..ContextUsage::default()
        };
        // 15_000 / 100_000 = 15% of context window -> triggers hint.
        assert_eq!(mcp_overhead_percent(usage, breakdown), Some(15.0));

        let small = waku_protocol::model::ContextBreakdown {
            mcp_tool_schemas: 4_000,
            ..breakdown
        };
        // 4_000 / 100_000 = 4% on an early turn -> does not false-alarm.
        assert!(mcp_overhead_percent(usage, small).is_none());
    }
}
