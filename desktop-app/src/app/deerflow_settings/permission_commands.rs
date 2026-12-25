//! The host alone screens command text. Neither clipboard nor presentation
//! may fall back to tool arguments, review prose or a shortened list label.
use super::*;
use crate::i18n::label;

// Older hosts reject even include_commands=false. Retry only these reads,
// leaving the logical request (including the audit cursor) intact for the UI.
pub(super) fn request_with_previews(
    mut input: Value,
    mut send: impl FnMut(Value) -> anyhow::Result<Value>,
) -> anyhow::Result<Value> {
    let rejection = match input["operation"].as_str() {
        Some("permissions.remembered.list") => "permissions.remembered.list accepts only operation",
        Some("permissions.audit.list") => "unknown permission audit filter",
        _ => return send(input),
    };
    match send(input.clone()) {
        Err(error)
            if error
                .downcast_ref::<waku_client::RpcError>()
                .is_some_and(|rpc| rpc.message == rejection) =>
        {
            let Some(fields) = input.as_object_mut() else {
                return Err(error);
            };
            fields.remove("include_commands");
            send(input)
        }
        result => result,
    }
}

#[derive(Default)]
pub(super) struct Detail {
    request: Option<Uuid>,
    value: Value,
    scroll: gpui::ScrollHandle,
    copied: bool,
}

pub(super) fn command_tool(tool: &str) -> bool {
    matches!(tool, "execute" | "bash")
}

pub(super) fn visible(value: &Value) -> Option<&str> {
    if !matches!(value["status"].as_str(), Some("available" | "redacted")) {
        return None;
    }
    value["text"]
        .as_str()
        .filter(|t| !t.trim().is_empty() && t.len() <= 16 * 1024)
}

pub(super) fn summary(value: &Value) -> Option<String> {
    let text = visible(value)?;
    Some(text.lines().next()?.chars().take(121).collect())
}

fn slot(state: &mut DeerFlowSettings, audit: bool) -> &mut Detail {
    if audit {
        &mut state.audit.command
    } else {
        &mut state.remembered.command
    }
}

impl Waku {
    // Keep details independent of the settings save/load queue. A delayed
    // response cannot overwrite a new selection, a page refresh or a reset.
    pub(super) fn request_permission_command(
        &mut self,
        audit: bool,
        input: Option<Value>,
        cx: &mut Context<Self>,
    ) {
        let state = &mut self.deerflow_settings;
        let detail = slot(state, audit);
        *detail = Detail::default();
        let Some(input) = input else { return };
        let request = Uuid::new_v4();
        detail.request = Some(request);
        let instance = skills::service_identity(&state.status);
        let daemon = self.daemon.client();
        cx.spawn(async move |this, cx| {
            let result = cx
                .background_executor()
                .spawn(async move {
                    match daemon.request(
                        Uuid::nil(),
                        Uuid::nil(),
                        waku_client::Command::DeerFlow {
                            operation: "manage".into(),
                            input,
                        },
                    ) {
                        Ok(waku_client::ResponsePayload::DeerFlow { data }) => data,
                        _ => Value::Null,
                    }
                })
                .await;
            let _ = this.update(cx, |this, cx| {
                let state = &mut this.deerflow_settings;
                let valid = skills::service_identity(&state.status) == instance
                    && state.status["running"] == true;
                let detail = slot(state, audit);
                if detail.request != Some(request) {
                    return;
                }
                detail.request = None;
                detail.value = if valid { result } else { Value::Null };
                if !audit {
                    state.remembered.remeasure_command();
                }
                cx.notify();
            });
        })
        .detach();
    }
}

impl Detail {
    #[cfg(test)]
    pub(super) fn displayed(&self) -> Option<&str> {
        visible(&self.value)
    }

    pub(super) fn render(
        &self,
        id: String,
        heading: &'static str,
        preview: &Value,
        audit: bool,
        theme: Theme,
        cx: &mut Context<Waku>,
    ) -> Div {
        let mut block = div()
            .flex()
            .flex_col()
            .w_full()
            .min_w_0()
            .gap(px(5.))
            .text_size(sp(12.5))
            .text_color(theme.text_secondary);
        let mut header = div()
            .flex()
            .items_center()
            .gap(px(8.))
            .child(label(heading));
        let Some(text) = visible(&self.value) else {
            let hint = if self.request.is_some() {
                "common.loading_data"
            } else if preview["status"] == "hidden" || self.value["status"] == "hidden" {
                "deerflow.review.hidden_command"
            } else {
                "deerflow.review.missing_command"
            };
            return block.child(header.child(label(hint)));
        };
        if self.value["status"] == "redacted" {
            header = header.child(
                div()
                    .text_color(theme.warning)
                    .child(label("deerflow.review.masked")),
            );
        }
        let copy = text.to_owned();
        let button = df_button(
            SharedString::from(format!("df-command-copy-{id}")),
            label(if self.copied {
                "common.copied"
            } else {
                "common.copy"
            }),
            false,
            false,
            theme,
            cx,
            move |this, _, cx| {
                let current = slot(&mut this.deerflow_settings, audit);
                if visible(&current.value) == Some(copy.as_str()) {
                    cx.write_to_clipboard(gpui::ClipboardItem::new_string(copy.clone()));
                    current.copied = true;
                    cx.notify();
                }
            },
        );
        let scroll = self.scroll.clone();
        let code = div()
            .id(SharedString::from(format!("df-command-code-{id}")))
            .w_full()
            .min_w_0()
            .flex_none()
            .max_h(px(142.))
            .overflow_hidden()
            .overflow_y_scroll()
            .track_scroll(&self.scroll)
            .tab_index(0)
            .border_1()
            .border_color(theme.border)
            .rounded(px(6.))
            .focus_visible(|s| s.border_color(theme.accent))
            .bg(theme.inset)
            .px(px(10.))
            .py(px(8.))
            .font_family(md::render::MONO_FAMILY)
            .text_size(sp(12.5))
            .line_height(sp(18.))
            .text_color(theme.text)
            .whitespace_normal()
            .child(text.to_owned())
            .on_key_down(move |e, _, cx| {
                if e.keystroke.modifiers.modified() {
                    return;
                }
                let max = scroll.max_offset().y;
                if max <= px(0.) {
                    return;
                }
                let pos = scroll.offset();
                let page = scroll.bounds().size.height * 0.9;
                let next = match e.keystroke.key.as_str() {
                    "up" => pos.y + px(18.),
                    "down" => pos.y - px(18.),
                    "pageup" => pos.y + page,
                    "pagedown" => pos.y - page,
                    "home" => px(0.),
                    "end" => -max,
                    _ => return,
                }
                .clamp(-max, px(0.));
                scroll.set_offset(gpui::point(pos.x, next));
                cx.stop_propagation();
            });
        block = block.child(header.child(div().flex_1()).child(button));
        block.child(code)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn rejection(message: &str) -> anyhow::Error {
        waku_client::RpcError {
            message: message.into(),
            diagnostic: None,
        }
        .into()
    }

    #[test]
    fn deerflow_old_permission_lists_retry_once_without_changing_filters() {
        for (body, message) in [
            (
                json!({"operation":"permissions.remembered.list"}),
                "permissions.remembered.list accepts only operation",
            ),
            (
                json!({"operation":"permissions.audit.list","before":75,"source":"desktop",
                    "decision":"ALLOW","days":7,"ai_only":false}),
                "unknown permission audit filter",
            ),
        ] {
            let mut original = body.clone();
            original["include_commands"] = json!(true);
            let mut calls = vec![];
            let data = request_deerflow_with_draft("manage", original.clone(), None, |op, req| {
                assert_eq!(op, "manage");
                calls.push(req);
                if calls.len() == 1 {
                    Err(rejection(message))
                } else {
                    Ok(json!({"legacy":true}))
                }
            })
            .unwrap();
            assert_eq!(calls, [original, body]);
            assert_eq!(data["legacy"], true);
        }
    }

    #[test]
    fn deerflow_preview_compatibility_never_replays_writes_or_unrelated_errors() {
        for (op, message) in [
            (
                "permissions.remembered.delete",
                "permissions.remembered.delete requires only id",
            ),
            (
                "permissions.remembered.list",
                "unknown permission audit filter",
            ),
            ("permissions.audit.list", "permission denied"),
            ("permissions.audit.list", "connection lost"),
        ] {
            let body = json!({"operation":op,"include_commands":true});
            let mut calls = 0;
            let err = request_deerflow_with_draft("manage", body.clone(), None, |_, req| {
                calls += 1;
                assert_eq!(req, body);
                Err(rejection(message))
            })
            .unwrap_err();
            assert_eq!(calls, 1);
            assert_eq!(
                err.downcast_ref::<waku_client::RpcError>().unwrap().message,
                message
            );
        }
    }

    #[test]
    fn only_the_screened_field_can_be_shown_or_copied() {
        for status in ["hidden", "unavailable", "", "unknown"] {
            let row = json!({"status":status,"text":"private","arguments":{"script":"private"}});
            assert_eq!(visible(&row), None);
            assert_eq!(summary(&row), None);
        }
        let row = json!({"status":"redacted","text":"cli --token [REDACTED]\ngit status","arguments":"private"});
        assert_eq!(summary(&row).as_deref(), Some("cli --token [REDACTED]"));
        assert_eq!(visible(&row), Some("cli --token [REDACTED]\ngit status"));
    }
}
