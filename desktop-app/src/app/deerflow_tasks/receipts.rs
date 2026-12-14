//! Read-only tool evidence is validated and cached once per bounded page.
use super::*;
use waku_protocol::deerflow_tasks::{ReceiptPage, ToolReceipt};

// Escaped evidence can exceed the raw 64 KiB budget. Four receipts fit the
// shared 4 MiB control response cap; only a bounded preview is rendered.
const RECEIPT_PAGE_SIZE: u32 = 4;
const EVIDENCE_PREVIEW_CHARS: usize = 8192;

pub(super) fn list_action(cursor: Option<String>, uncertain_only: bool) -> Action {
    Action::ReceiptList {
        cursor,
        limit: RECEIPT_PAGE_SIZE,
        uncertain_only,
    }
}

struct CachedReceipt {
    receipt: ToolReceipt,
    evidence: SharedString,
    preview: SharedString,
    summary: SharedString,
    expanded: bool,
}

#[derive(Default)]
pub(super) struct ReceiptBrowser {
    page: Option<ReceiptPage>,
    rows: Vec<CachedReceipt>,
    uncertain_only: bool,
    fresh: bool,
}

fn receipt_summary(receipt: &ToolReceipt) -> String {
    let operation = match receipt.tool_name.as_str() {
        "delete_path" => crate::i18n::label("deerflow.receipts.delete"),
        "write_file" => crate::i18n::label("deerflow.receipts.write"),
        "str_replace" => crate::i18n::label("deerflow.receipts.edit"),
        "move_path" => crate::i18n::label("deerflow.receipts.move"),
        "execute" => crate::i18n::label("deerflow.receipts.run"),
        _ => &receipt.tool_name,
    };
    let state = match receipt.state.as_str() {
        "uncertain" => crate::i18n::label("deerflow.receipts.uncertain"),
        "completed" => crate::i18n::label("deerflow.tasks.completed"),
        "failed" => crate::i18n::label("deerflow.external_tasks.failed"),
        "no_effect" => crate::i18n::label("deerflow.receipts.no_effect"),
        "not_executed" => crate::i18n::label("deerflow.receipts.not_executed"),
        "pending" => crate::i18n::label("deerflow.external_tasks.pending"),
        "started" => crate::i18n::label("deerflow.receipts.started"),
        _ => crate::i18n::label("deerflow.receipts.unknown"),
    };
    let permission_error = receipt.error.contains("Access is denied")
        || receipt.error.to_lowercase().contains("permission denied");
    let cause = if permission_error {
        crate::i18n::label("deerflow.receipts.denied").to_owned()
    } else if receipt.error.contains("context canceled") {
        crate::i18n::label("deerflow.receipts.interrupted").to_owned()
    } else if receipt.error.is_empty() {
        if receipt.state == "uncertain" {
            crate::i18n::label("deerflow.receipts.insufficient").to_owned()
        } else {
            String::new()
        }
    } else {
        tr!("deerflow.receipts.reported", message = receipt.error.chars().take(400).collect::<String>())
    };
    let detail = if permission_error {
        tr!("deerflow.receipts.raw", error = receipt.error.chars().take(400).collect::<String>())
    } else {
        String::new()
    };
    if cause.is_empty() {
        format!("{operation} · {state}")
    } else {
        format!("{operation} · {state}\n{cause}{detail}")
    }
}

fn validate(receipt: &ToolReceipt, session: &str) -> anyhow::Result<SharedString> {
    anyhow::ensure!(
        receipt.session_id == session
            && bounded(&receipt.run_id, 256)
            && bounded(&receipt.tool_call_id, 1024)
            && bounded(&receipt.tool_name, 256)
            && digest(&receipt.arguments_digest)
            && version(receipt.version)
            && receipt.version > 0
            && receipt.arguments_summary.len() <= 8192
            && receipt.error.len() <= 8192
            && matches!(
                receipt.state.as_str(),
                "pending"
                    | "started"
                    | "completed"
                    | "failed"
                    | "not_executed"
                    | "no_effect"
                    | "uncertain"
            ),
        crate::i18n::label("deerflow.receipts.invalid")
    );
    let evidence = serde_json::to_string_pretty(receipt)?;
    anyhow::ensure!(evidence.len() <= 1024 * 1024, crate::i18n::label("deerflow.receipts.limit"));
    Ok(evidence.into())
}

fn evidence_preview(evidence: &str) -> SharedString {
    let mut chars = evidence.chars();
    let mut preview = chars
        .by_ref()
        .take(EVIDENCE_PREVIEW_CHARS)
        .collect::<String>();
    if chars.next().is_some() {
        preview.push_str(crate::i18n::label("deerflow.receipts.truncated"));
    }
    preview.into()
}

impl ReceiptBrowser {
    pub(super) fn refresh_localized_text(&mut self) {
        for row in &mut self.rows {
            row.summary = receipt_summary(&row.receipt).into();
            row.preview = evidence_preview(&row.evidence);
        }
    }

    pub(super) fn invalidate(&mut self) {
        self.fresh = false;
    }
    pub(super) fn clear(&mut self) {
        *self = Self::default();
    }
    pub(super) fn accept_page(
        &mut self,
        session: &str,
        cursor: Option<&str>,
        limit: u32,
        uncertain_only: bool,
        page: ReceiptPage,
    ) -> anyhow::Result<()> {
        anyhow::ensure!(
            limit > 0
                && limit <= RECEIPT_PAGE_SIZE
                && page.receipts.len() <= limit as usize
                && page.consistency == "live_keyset"
                && page.next_cursor.len() <= 8192
                && page.has_more == !page.next_cursor.is_empty()
                && (!page.has_more || page.receipts.len() == limit as usize)
                && cursor
                    .filter(|c| !c.is_empty())
                    .is_none_or(|c| self.uncertain_only == uncertain_only
                        && self
                            .page
                            .as_ref()
                            .is_some_and(|p| p.has_more && p.next_cursor == c)),
            crate::i18n::label("deerflow.receipts.changed")
        );
        let mut rows = Vec::with_capacity(page.receipts.len());
        let mut previous = if cursor.filter(|c| !c.is_empty()).is_some() {
            self.rows
                .last()
                .map(|r| (&r.receipt.run_id, &r.receipt.tool_call_id))
        } else {
            None
        };
        for receipt in &page.receipts {
            let id = (&receipt.run_id, &receipt.tool_call_id);
            anyhow::ensure!(
                previous.is_none_or(|p| p < id)
                    && (!uncertain_only || receipt.state == "uncertain"),
                crate::i18n::label("deerflow.receipts.invalid_filter")
            );
            let evidence = validate(receipt, session)?;
            rows.push(CachedReceipt {
                receipt: receipt.clone(),
                preview: evidence_preview(&evidence),
                evidence,
                summary: receipt_summary(receipt).into(),
                expanded: false,
            });
            previous = Some(id);
        }
        // Retain only one page so even very long conversations stay bounded.
        self.rows = rows;
        self.uncertain_only = uncertain_only;
        self.page = Some(page);
        self.fresh = true;
        Ok(())
    }
}

impl Waku {
    pub(super) fn open_deerflow_receipts(&mut self, cx: &mut Context<Self>) {
        let Some(session) = self
            .selected_session()
            .filter(|s| s.provider == ProviderKind::DeerFlow)
        else {
            return;
        };
        let id = session.id;
        let has_cursor = session.provider_cursor.is_some();
        let browser = self.deerflow_tasks.entry(id).or_default();
        browser.show_receipts = true;
        browser.next = Some(list_action(None, false));
        self.open_right_panel_surface(RightPanelSurface::DeerFlowTasks, cx);
        if has_cursor && !self.runtimes.contains_key(&id) {
            self.start_idle_runtime(id, cx);
        }
        cx.notify();
    }

    pub(super) fn render_deerflow_receipt_history(&self, cx: &mut Context<Self>) -> AnyElement {
        let theme = Theme::current(cx);
        let Some(session) = self.selected_session() else {
            return task_text(crate::i18n::label("deerflow.receipts.select_chat"), theme).into_any_element();
        };
        let id = session.id;
        let mut panel = div()
            .id("df-receipt-history")
            .tab_group()
            .size_full()
            .overflow_y_scroll()
            .flex()
            .flex_col()
            .gap(px(10.0))
            .p(px(12.0))
            .child(task_button(
                "df-receipt-back",
                crate::i18n::label("deerflow.tasks.back"),
                false,
                cx,
                |this, _, cx| this.open_deerflow_tasks(cx),
            ));
        if let Some(browser) = self.deerflow_tasks.get(&id) {
            if browser.connection.is_empty() {
                panel = panel
                    .child(task_text(
                        crate::i18n::label("deerflow.receipts.connect_hint"),
                        theme,
                    ))
                    .child(task_button(
                        "df-receipt-connect",
                        crate::i18n::label("deerflow.receipts.connect"),
                        self.idle_runtime_starts.contains(&id) || session.provider_cursor.is_none(),
                        cx,
                        |this, _, cx| this.open_deerflow_receipts(cx),
                    ));
            }
            if let Some(error) = &browser.error {
                panel = panel.child(task_text(error.clone(), theme));
            }
            panel = panel.child(self.render_deerflow_receipts(id, browser, cx));
        }
        panel.into_any_element()
    }

    pub(super) fn render_deerflow_receipts(
        &self,
        session: Uuid,
        browser: &TaskBrowser,
        cx: &mut Context<Self>,
    ) -> AnyElement {
        let theme = Theme::current(cx);
        let disabled = browser.controls_busy()
            || browser.next.is_some()
            || browser.transfer.is_some()
            || browser.save_selecting
            || browser.connection.is_empty()
            || !browser.capabilities.tool_receipts;
        let mut panel = div()
            .id("df-tool-receipts")
            .tab_group()
            .flex()
            .flex_col()
            .gap(px(8.0))
            .child(task_text(crate::i18n::label("deerflow.receipts.title"), theme))
            .child(task_text(
                crate::i18n::label("deerflow.receipts.help"),
                theme,
            ))
            .child(
                div()
                    .flex()
                    .flex_wrap()
                    .gap(px(6.0))
                    .child(task_button(
                        "df-receipts-load",
                        crate::i18n::label("deerflow.receipts.refresh"),
                        disabled,
                        cx,
                        move |this, _, cx| {
                            this.request_deerflow_task(session, list_action(None, false), cx)
                        },
                    ))
                    .child(task_button(
                        "df-receipts-uncertain",
                        crate::i18n::label("deerflow.receipts.uncertain_only"),
                        disabled,
                        cx,
                        move |this, _, cx| {
                            this.request_deerflow_task(session, list_action(None, true), cx)
                        },
                    )),
            );
        if browser.pending.is_some()
            || browser.next.is_some()
                && !browser.connection.is_empty()
                && browser.capabilities.tool_receipts
        {
            panel = panel.child(task_text(crate::i18n::label("deerflow.receipts.loading"), theme));
        }
        if !browser.capabilities.tool_receipts && !browser.connection.is_empty() {
            panel = panel.child(task_text(crate::i18n::label("deerflow.receipts.unsupported"), theme));
        }
        if let Some(page) = &browser.receipts.page {
            if !browser.receipts.fresh {
                panel = panel.child(task_text(
                    crate::i18n::label("deerflow.receipts.stale"),
                    theme,
                ));
            }
            if page.receipts.is_empty() {
                panel = panel.child(task_text(
                    if browser.receipts.uncertain_only {
                        crate::i18n::label("deerflow.receipts.no_uncertain")
                    } else {
                        crate::i18n::label("deerflow.receipts.empty")
                    },
                    theme,
                ));
            }
            for (index, row) in browser.receipts.rows.iter().enumerate() {
                let evidence = row.evidence.clone();
                let target = (
                    row.receipt.run_id.clone(),
                    row.receipt.tool_call_id.clone(),
                    row.receipt.version,
                );
                let mut item = div()
                    .flex_none()
                    .flex()
                    .flex_col()
                    .gap(px(8.0))
                    .p(px(10.0))
                    .rounded(px(6.0))
                    .border_1()
                    .border_color(theme.border)
                    .bg(theme.raised)
                    .child(task_text(row.summary.clone(), theme).text_color(theme.text))
                    .child(task_button(
                        SharedString::from(format!("df-receipt-details-{index}")),
                        if row.expanded {
                            crate::i18n::label("deerflow.receipts.collapse")
                        } else {
                            crate::i18n::label("deerflow.receipts.expand")
                        },
                        false,
                        cx,
                        move |this, _, cx| {
                            if this.state.selected_session == Some(session)
                                && let Some(row) =
                                    this.deerflow_tasks.get_mut(&session).and_then(|b| {
                                        b.receipts.rows.iter_mut().find(|row| {
                                            row.receipt.run_id == target.0
                                                && row.receipt.tool_call_id == target.1
                                                && row.receipt.version == target.2
                                        })
                                    })
                            {
                                row.expanded = !row.expanded;
                                cx.notify();
                            }
                        },
                    ));
                if row.expanded {
                    item = item.child(
                        div()
                            .id(SharedString::from(format!("df-receipt-evidence-{index}")))
                            .max_h(px(240.0))
                            .overflow_y_scroll()
                            .child(task_text(row.preview.clone(), theme)),
                    );
                }
                item = item.child(task_button(
                    SharedString::from(format!("df-receipt-copy-{index}")),
                    crate::i18n::label("deerflow.receipts.copy"),
                    false,
                    cx,
                    move |_, _, cx| {
                        cx.write_to_clipboard(ClipboardItem::new_string(evidence.to_string()))
                    },
                ));
                panel = panel.child(item);
            }
            if page.has_more {
                let action = list_action(
                    Some(page.next_cursor.clone()),
                    browser.receipts.uncertain_only,
                );
                panel = panel.child(task_button(
                    "df-receipts-next",
                    crate::i18n::label("deerflow.receipts.next"),
                    disabled,
                    cx,
                    move |this, _, cx| this.request_deerflow_task(session, action.clone(), cx),
                ));
            }
        }
        panel.into_any_element()
    }
}

#[cfg(test)]
mod history_tests {
    use super::*;
    fn page(receipts: Vec<ToolReceipt>) -> ReceiptPage {
        ReceiptPage {
            receipts,
            next_cursor: String::new(),
            has_more: false,
            consistency: "live_keyset".into(),
        }
    }
    fn receipt() -> ToolReceipt {
        serde_json::from_value(serde_json::json!({
            "sessionId": "session", "runId": "run", "toolCallId": "call",
            "toolName": "delete_path", "argumentsDigest": "a".repeat(64),
            "argumentsSummary": "{path:string}", "configVersion": 1,
            "state": "uncertain", "version": 3, "error": "removeat server_key: Access is denied."
        }))
        .unwrap()
    }
    #[test]
    fn receipt_history_preserves_unknown_outcome_and_original_evidence() {
        let mut browser = ReceiptBrowser::default();
        let receipt = receipt();
        browser
            .accept_page("session", None, 4, false, page(vec![receipt.clone()]))
            .unwrap();
        let row = &browser.rows[0];
        assert_eq!(row.receipt.state, "uncertain");
        assert!(row.summary.contains("Outcome uncertain"));
        assert!(row.summary.contains("cannot rule out partial changes"));
        assert!(row.summary.contains("server_key"));
        assert_eq!(
            serde_json::from_str::<serde_json::Value>(&row.evidence).unwrap(),
            serde_json::to_value(receipt).unwrap()
        );
        browser.invalidate();
        assert!(!browser.fresh);
        assert_eq!(browser.rows[0].receipt.state, "uncertain");
    }
    #[test]
    fn receipt_history_does_not_invent_error_for_completed_operations() {
        let mut receipt = receipt();
        receipt.state = "completed".into();
        receipt.error.clear();
        assert_eq!(receipt_summary(&receipt), "Delete file or directory · Completed");
        receipt.state = "uncertain".into();
        assert!(receipt_summary(&receipt).contains("cannot establish the actual outcome"));
    }
    #[test]
    fn receipt_history_rejects_foreign_or_invalid_pages_without_replacing_evidence() {
        let mut browser = ReceiptBrowser::default();
        browser
            .accept_page("session", None, 4, false, page(vec![receipt()]))
            .unwrap();
        let mut foreign = receipt();
        foreign.session_id = "other-session".into();
        let mut wrong_state = receipt();
        wrong_state.state = "fabricated".into();
        for invalid in [
            page(vec![foreign]),
            page(vec![wrong_state]),
            page(vec![receipt(), receipt()]),
        ] {
            assert!(
                browser
                    .accept_page("session", None, 4, false, invalid)
                    .is_err()
            );
            assert_eq!(browser.rows.len(), 1);
            assert_eq!(browser.rows[0].receipt.state, "uncertain");
        }
        let mut completed = receipt();
        completed.state = "completed".into();
        assert!(
            browser
                .accept_page("session", None, 4, true, page(vec![completed]))
                .is_err()
        );
    }
    #[test]
    fn receipt_history_uses_a_bounded_page_and_validates_cursor_and_filter() {
        let mut browser = ReceiptBrowser::default();
        let first = ReceiptPage {
            next_cursor: "next".into(),
            has_more: true,
            ..page(vec![receipt()])
        };
        browser
            .accept_page("session", None, 1, true, first)
            .unwrap();
        let mut next = receipt();
        next.tool_call_id = "call-2".into();
        assert!(
            browser
                .accept_page("session", Some("wrong"), 1, true, page(vec![next.clone()]))
                .is_err()
        );
        assert!(
            browser
                .accept_page("session", Some("next"), 1, false, page(vec![next.clone()]))
                .is_err()
        );
        assert!(
            browser
                .accept_page("session", Some("next"), 1, true, page(vec![receipt()]))
                .is_err()
        );
        browser
            .accept_page("session", Some("next"), 1, true, page(vec![next]))
            .unwrap();
        assert_eq!(browser.rows.len(), 1);
        assert_eq!(browser.rows[0].receipt.tool_call_id, "call-2");
        assert!(
            browser
                .accept_page("session", None, 0, false, page(vec![]))
                .is_err()
        );
        assert!(
            browser
                .accept_page("session", None, 5, false, page(vec![]))
                .is_err()
        );
    }
    #[test]
    fn receipt_history_bounds_rendered_preview_without_truncating_copied_evidence() {
        let mut receipt = receipt();
        receipt.review = Some(serde_json::json!({"legacyEvidence": "核".repeat(20_000)}));
        let mut browser = ReceiptBrowser::default();
        browser
            .accept_page("session", None, 4, false, page(vec![receipt]))
            .unwrap();
        let row = &browser.rows[0];
        assert!(row.preview.chars().count() < EVIDENCE_PREVIEW_CHARS + 50);
        assert!(row.preview.contains("Copy technical details"));
        assert!(row.evidence.contains(&"核".repeat(20_000)));
    }
}
