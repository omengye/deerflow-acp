use super::*;
use crate::ui::ActivationExt;
use waku_protocol::model::{ExternalAcpActivity, ExternalAcpOutcome};

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum CallState {
    Running,
    WaitingPermission,
    Returned,
    ReportedFailure,
    Failed,
    Unconfirmed,
}

impl CallState {
    fn from_activity(
        activity: &ActivityItem,
        call: &ExternalAcpActivity,
        live_turn: bool,
        permission_parent: Option<&str>,
    ) -> Self {
        match call.outcome.as_ref() {
            Some(ExternalAcpOutcome::Returned) => Self::Returned,
            Some(ExternalAcpOutcome::ReportedFailure) => Self::ReportedFailure,
            Some(ExternalAcpOutcome::Failed) => Self::Failed,
            None if activity.complete || !live_turn => Self::Unconfirmed,
            None if permission_parent.is_some()
                && permission_parent == activity.source_id.as_deref() =>
            {
                Self::WaitingPermission
            }
            None => Self::Running,
        }
    }

    fn is_live(self) -> bool {
        matches!(self, Self::Running | Self::WaitingPermission)
    }

    fn appearance(self, theme: &Theme) -> (String, &'static str, Hsla) {
        match self {
            Self::Running => (
                tr!("acp.foreground_running"),
                "icons/loader-circle.svg",
                theme.accent,
            ),
            Self::WaitingPermission => (
                tr!("acp.waiting_permission"),
                "icons/hourglass.svg",
                theme.warning,
            ),
            Self::Returned => (tr!("acp.returned"), "icons/check.svg", theme.success),
            Self::ReportedFailure => (tr!("acp.reported_failure"), "icons/alert.svg", theme.danger),
            Self::Failed => (tr!("acp.failed"), "icons/x.svg", theme.danger),
            Self::Unconfirmed => (
                tr!("acp.unconfirmed"),
                "icons/info.svg",
                theme.text_secondary,
            ),
        }
    }
}

impl Waku {
    pub(super) fn render_foreground_acp(
        &self,
        block_index: usize,
        theme: &Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let mut rows = div().w_full().min_w_0().flex().flex_col().gap(px(6.0));
        let Some(block) = self.selected_transcript_blocks().get(block_index) else {
            return rows.into_any_element();
        };
        let live_turn = self.selected_session().is_some_and(|session| {
            session.status.is_busy()
                && block.turn_id.is_some()
                && session.active_turn_id() == block.turn_id
        });
        let permission_parent = self
            .selected_runtime()
            .and_then(|runtime| runtime.pending_permission.as_ref())
            .and_then(|permission| permission.external_acp_parent_id.as_deref());
        for activity in &block.activities {
            if let Some(call) = &activity.external_acp {
                let state = CallState::from_activity(activity, call, live_turn, permission_parent);
                rows = rows.child(self.foreground_acp_call(activity, call, state, theme, cx));
            }
        }
        rows.into_any_element()
    }

    fn foreground_acp_call(
        &self,
        activity: &ActivityItem,
        call: &ExternalAcpActivity,
        state: CallState,
        theme: &Theme,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let id = activity.id;
        let expanded = self
            .expanded_activity_items
            .get(&id)
            .copied()
            .unwrap_or(false);
        let focus = self.transcript_control_focus(format!("foreground-acp-{id}"), cx);
        let (label, glyph, tint) = state.appearance(theme);
        let agent = if call.agent.eq_ignore_ascii_case("agy") {
            "AGY"
        } else if call.agent.is_empty() {
            "ACP"
        } else {
            &call.agent
        };
        let result = activity.output.as_deref().filter(|text| !text.is_empty());
        let progress = call
            .latest_activity
            .as_deref()
            .filter(|text| !text.is_empty());
        let task = activity
            .display_description
            .as_deref()
            .filter(|text| !text.is_empty());
        let summary = if state.is_live() {
            progress.or(task)
        } else {
            result.or(progress)
        };
        // The collapsed row reads only the first line, bounded even for single-line tool output.
        let preview = summary.map(|text| {
            text.trim_start()
                .chars()
                .take_while(|c| *c != '\n')
                .take(120)
                .collect::<String>()
        });
        let elapsed = call.started_at.filter(|_| state.is_live()).map(|start| {
            let duration = format_worked_duration(unix_time().saturating_sub(start));
            tr!("acp.waited", duration = duration)
        });
        let header = div()
            .id(SharedString::from(format!("foreground-acp-{id}")))
            .track_focus(&focus)
            .tab_index(0)
            .w_full()
            .min_w_0()
            .px(px(10.0))
            .py(px(8.0))
            .flex()
            .items_center()
            .gap(px(8.0))
            .cursor_default()
            .hover(|s| s.bg(theme.overlay))
            .focus_visible(|s| s.bg(theme.overlay_strong))
            .child(icon(glyph, 13.0, tint))
            .child(
                div()
                    .min_w_0()
                    .truncate()
                    .font_weight(FontWeight::SEMIBOLD)
                    .text_color(theme.text)
                    .child(agent.to_owned()),
            )
            .child(div().flex_none().text_color(tint).child(label))
            .child(
                div()
                    .flex_1()
                    .min_w_0()
                    .truncate()
                    .text_color(theme.text_secondary)
                    .children(preview),
            )
            .when_some(elapsed, |row, elapsed| {
                row.child(
                    div()
                        .flex_none()
                        .text_color(theme.text_tertiary)
                        .child(elapsed),
                )
            })
            .child(icon(
                if expanded {
                    "icons/chevron-down.svg"
                } else {
                    "icons/chevron-right.svg"
                },
                11.0,
                theme.text_tertiary,
            ))
            .on_activation(cx, move |this, _, cx| {
                this.toggle_activity_item(id, expanded, cx)
            });
        let mut row = div()
            .w_full()
            .min_w_0()
            .overflow_hidden()
            .rounded(px(8.0))
            .border_1()
            .border_color(theme.border)
            .bg(theme.surface)
            .text_size(sp(12.5))
            .line_height(sp(17.0))
            .child(header);
        if expanded {
            let palette = MarkdownPalette::from_theme(theme);
            let context = self.markdown_ctx(
                format!("foreground-acp-detail-{id}"),
                &palette,
                self.scaled_markdown_metrics(MarkdownMetrics::COMPACT),
                false,
            );
            let mut details = div()
                .id(SharedString::from(format!("foreground-acp-details-{id}")))
                .w_full()
                .min_w_0()
                .max_h(px(320.0))
                .overflow_y_scroll()
                .border_t_1()
                .border_color(theme.border)
                .px(px(12.0))
                .py(px(8.0))
                .flex()
                .flex_col()
                .gap(px(7.0));
            let output_label = match state {
                CallState::ReportedFailure | CallState::Failed => tr!("acp.error_text"),
                CallState::Returned => tr!("acp.result"),
                _ => tr!("acp.output"),
            };
            for (heading, text) in [
                (tr!("acp.task"), task),
                (tr!("acp.latest_activity"), progress),
                (output_label, result),
            ] {
                if let Some(text) = text {
                    details = details.child(
                        div()
                            .min_w_0()
                            .flex_none()
                            .flex()
                            .flex_col()
                            .gap(px(2.0))
                            .child(div().text_color(theme.text_tertiary).child(heading))
                            .child(md::render::plain_text(
                                text.to_owned(),
                                md::render::MONO_FAMILY,
                                FontWeight::NORMAL,
                                theme.text_secondary,
                                &context,
                            )),
                    );
                }
            }
            let note = match state {
                CallState::Running if progress.is_none() => Some(tr!("acp.waiting_update")),
                CallState::WaitingPermission => Some(tr!("acp.approval_note")),
                CallState::Unconfirmed => Some(tr!("acp.no_receipt")),
                CallState::Returned if result.is_none() => Some(tr!("acp.empty_result")),
                CallState::Failed | CallState::ReportedFailure if result.is_none() => {
                    Some(tr!("acp.empty_error"))
                }
                _ => None,
            };
            row = row.child(details.when_some(note, |detail, text| {
                detail.child(div().text_color(theme.text_secondary).child(text))
            }));
        }
        row.into_any_element()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn call() -> ActivityItem {
        let mut activity = ActivityItem::new(
            Some("outer-call".into()),
            ActivityKind::Tool,
            "invoke_acp_agent",
            None,
            false,
        );
        activity.arguments = Some(r#"{"agent":"agy","prompt":"Check the weather"}"#.into());
        activity.restore_external_acp();
        activity
    }

    #[test]
    fn foreground_acp_stays_visible_in_its_response_when_reasoning_folds() {
        use TranscriptRowKind::*;
        let mut session = AgentSession::new(Uuid::new_v4(), ProviderKind::DeerFlow);
        let turn = session.begin_turn("Check the weather");
        session.transcript_blocks.push(TranscriptBlock {
            after_message: 1,
            turn_id: Some(turn),
            activities: vec![
                ActivityItem::new(None, ActivityKind::Reasoning, "Reasoning", None, true),
                call(),
            ],
        });
        let live = folded_transcript_row_kinds(&session, &HashSet::new());
        assert!(live.contains(&TurnBlock(0)));
        assert_eq!(
            live.iter().filter(|row| **row == ForegroundAcp(0)).count(),
            1
        );
        session.push_message(MessageRole::Assistant, "Done");
        session.finish_active_turn(TurnStatus::Completed);
        assert_eq!(
            folded_transcript_row_kinds(&session, &HashSet::new()),
            [
                Message(0),
                TurnFold(turn),
                ForegroundAcp(0),
                Message(1),
                ResponseFooter(turn, 1)
            ]
        );
        assert_eq!(
            folded_transcript_row_kinds(&session, &HashSet::from([turn])),
            [
                Message(0),
                TurnFold(turn),
                TurnBlock(0),
                ForegroundAcp(0),
                Message(1),
                ResponseFooter(turn, 1)
            ]
        );
        session.transcript_blocks[0].activities.remove(0);
        assert_eq!(
            folded_transcript_row_kinds(&session, &HashSet::new()),
            [
                Message(0),
                ForegroundAcp(0),
                Message(1),
                ResponseFooter(turn, 1)
            ]
        );
    }

    #[test]
    fn foreground_acp_requires_matching_permission_and_a_confirmed_receipt() {
        let mut activity = call();
        let state = |item: &ActivityItem, live, pending| {
            CallState::from_activity(item, item.external_acp.as_ref().unwrap(), live, pending)
        };
        assert_eq!(state(&activity, true, None), CallState::Running);
        assert_eq!(
            state(&activity, true, Some("another-call")),
            CallState::Running
        );
        assert_eq!(
            state(&activity, true, Some("outer-call")),
            CallState::WaitingPermission
        );
        assert_eq!(
            state(&activity, false, Some("outer-call")),
            CallState::Unconfirmed
        );
        activity.complete = true;
        assert_eq!(
            state(&activity, true, Some("outer-call")),
            CallState::Unconfirmed
        );
        for (outcome, expected) in [
            (ExternalAcpOutcome::Failed, CallState::Failed),
            (
                ExternalAcpOutcome::ReportedFailure,
                CallState::ReportedFailure,
            ),
            (ExternalAcpOutcome::Returned, CallState::Returned),
        ] {
            activity.external_acp.as_mut().unwrap().outcome = Some(outcome);
            assert_eq!(state(&activity, false, None), expected);
        }
    }
}
