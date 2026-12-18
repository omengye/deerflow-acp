use super::*;
use std::io::{Read, Write};

enum LoadedPreview {
    Image(Arc<gpui::RenderImage>),
    Text {
        snapshot: Arc<large_file::LargeFileSnapshot>,
        script: Option<Arc<str>>,
        html_too_large: bool,
    },
    Binary(Option<u64>),
}

enum Preview {
    Loading,
    Image(Arc<gpui::RenderImage>),
    Text {
        snapshot: Arc<large_file::LargeFileSnapshot>,
        script: Option<Arc<str>>,
        html_too_large: bool,
        list_state: ListState,
        scrollbar: Rc<ScrollbarState>,
    },
    Binary(Option<u64>),
    Failed(String),
}

/// Never navigate the browser to a file: URL. The payload is a JSON string
/// assigned to a sandboxed, opaque-origin document. For JS-built galleries a
/// trusted control outside the frame can opt into inline scripts for this
/// document only. It replaces the frame, never granting same-origin access.
fn html_preview(html: &str) -> anyhow::Result<Arc<str>> {
    let shell = serde_json::to_string(crate::browser::PREVIEW_URL)?;
    let document = serde_json::to_string(html)?;
    let label = serde_json::to_string(&tr!("files.published_interactive"))?;
    let hint = serde_json::to_string(&tr!("files.published_trust"))?;
    Ok(format!(r#"(() => {{
        if (window.location.href !== {shell}) return false;
        const source = {document};
        const policy = "default-src 'none'; base-uri 'none'; form-action 'none'; style-src 'unsafe-inline'; img-src data:; font-src data:; frame-src 'none';";
        const guard = document.createElement('meta');
        guard.httpEquiv = 'Content-Security-Policy';
        guard.content = policy + "script-src 'unsafe-inline'";
        document.head.append(guard);
        const body = document.body;
        body.style.cssText = 'margin:0;height:100vh;display:flex;flex-direction:column;background:white';
        function display(interactive) {{
            const frame = document.createElement('iframe');
            frame.setAttribute('sandbox', interactive ? 'allow-scripts' : '');
            frame.referrerPolicy = 'no-referrer';
            frame.title = 'HTML';
            frame.style.cssText = 'border:0;width:100%;min-height:0;flex:1';
            const csp = policy + (interactive ? "script-src 'unsafe-inline'" : "script-src 'none'");
            frame.srcdoc = '<!doctype html><meta http-equiv="Content-Security-Policy" content="' + csp + '">' + source;
            body.replaceChildren(frame);
        }}
        display(false);
        if (/<script\b/i.test(source)) {{
            const bar = document.createElement('div');
            bar.style.cssText = 'display:flex;align-items:center;gap:8px;padding:7px 10px;font:12px system-ui;color:#475569;background:#f1f5f9';
            const button = document.createElement('button');
            button.style.cssText = 'font:inherit;flex:none;border:1px solid #94a3b8;border-radius:5px;background:white;padding:4px 9px;color:#164e63;cursor:pointer';
            button.textContent = {label};
            button.onclick = event => {{ if (event.isTrusted) display(true); }};
            bar.append(button, {hint});
            body.prepend(bar);
        }}
        return true;
    }})()"#).into())
}

impl Published {
    fn preview(
        &self,
        workspace: &waku_client::WorkspaceClient,
        svg: gpui::SvgRenderer,
    ) -> anyhow::Result<LoadedPreview> {
        if binary(&self.name)
            || self
                .published
                .as_ref()
                .is_some_and(|f| f.size > MAX_PREVIEW)
        {
            return Ok(LoadedPreview::Binary(
                self.published.as_ref().map(|f| f.size),
            ));
        }
        let bytes = self.read(workspace)?;
        let total_bytes = self
            .published
            .as_ref()
            .map(|f| f.size)
            .unwrap_or(bytes.len() as u64);
        if let Some(format) = workspace_image::Format::for_path(&self.name) {
            return Ok(LoadedPreview::Image(format.decode(bytes, svg)?));
        }
        let sniff_len = bytes.len().min(8 * 1024);
        if bytes[..sniff_len].contains(&0) {
            return Ok(LoadedPreview::Binary(Some(total_bytes)));
        }
        let (mut slice, truncated) = if bytes.len() > large_file::FULL_PREVIEW_MAX_BYTES {
            (bytes[..large_file::TRUNCATED_PREVIEW_BYTES].to_vec(), true)
        } else {
            (bytes, false)
        };
        if truncated {
            match std::str::from_utf8(&slice) {
                Ok(_) => {}
                Err(error) if error.error_len().is_none() => {
                    slice.truncate(error.valid_up_to());
                }
                Err(_) => return Ok(LoadedPreview::Binary(Some(total_bytes))),
            }
        }
        let Ok(text) = String::from_utf8(slice) else {
            return Ok(LoadedPreview::Binary(Some(total_bytes)));
        };
        let html_too_large = self.is_html()
            && (truncated || total_bytes > large_file::PUBLISHED_HTML_MAX_BYTES as u64);
        let script = (self.is_html() && !html_too_large)
            .then(|| html_preview(&text))
            .transpose()?;
        let reason = large_file::classify_text_file(&text, truncated)
            .unwrap_or(large_file::LargeFileReason::ReadOnlySource);
        let lang = crate::md::highlight::lang_for_tag(file_highlighter_language(&self.name));
        let snapshot = Arc::new(large_file::LargeFileSnapshot::from_text(
            text,
            total_bytes,
            truncated,
            lang,
            reason,
        ));
        Ok(LoadedPreview::Text {
            snapshot,
            script,
            html_too_large,
        })
    }

    fn save(
        &self,
        destination: &Path,
        remote: bool,
        workspace: &waku_client::WorkspaceClient,
    ) -> anyhow::Result<()> {
        let dir = destination
            .parent()
            .ok_or_else(|| anyhow::anyhow!("Invalid destination"))?;
        let mut temp = tempfile::NamedTempFile::new_in(dir)?;
        if remote {
            temp.write_all(&self.read(workspace)?)?;
        } else {
            let (root, name) = self.location()?;
            let source = root.join(name);
            let mut input = std::fs::File::open(&source)?;
            anyhow::ensure!(input.metadata()?.is_file(), "Invalid source");
            let mut hash = Sha256::new();
            let mut buf = vec![0; 128 * 1024];
            let mut written = 0u64;
            loop {
                let n = input.read(&mut buf)?;
                if n == 0 {
                    break;
                }
                temp.write_all(&buf[..n])?;
                hash.update(&buf[..n]);
                written += n as u64;
            }
            if let Some(info) = &self.published {
                anyhow::ensure!(
                    written == info.size && format!("{:x}", hash.finalize()) == info.sha256,
                    "Published file changed"
                );
            }
        }
        temp.as_file().sync_all()?;
        temp.persist(destination)?;
        Ok(())
    }
}

#[derive(Clone, Copy)]
enum Action {
    Toggle,
    Save,
    Open,
}

#[cfg(test)]
mod tests {
    use super::*;

    #[cfg(target_os = "windows")]
    #[test]
    #[ignore = "requires an installed WebView2 runtime and a Windows desktop session"]
    fn webview2_preview_navigates_and_injects_the_sandbox() {
        let script = html_preview("<h1>预览</h1><script>window.untrusted = true</script>").unwrap();
        crate::browser::check_webview2_preview(&script);
    }

    #[test]
    fn html_preview_rejects_an_unexpected_document_before_accessing_the_dom() {
        let script = html_preview("<p>private file</p>").unwrap();
        let runtime = rquickjs::Runtime::new().unwrap();
        let context = rquickjs::Context::full(&runtime).unwrap();
        context.with(|ctx| {
            ctx.eval::<(), _>("globalThis.window = { location: { href: 'about:blank' } };")
                .unwrap();
            assert!(!ctx.eval::<bool, _>(script.as_ref()).unwrap());
        });
    }

    #[test]
    fn html_is_data_inside_an_offline_sandbox() {
        let page = "<h1>图</h1><script>alert(\"x\")</script><img src='data:image/png;base64,AA=='>";
        let js = html_preview(page).unwrap();
        assert!(js.contains("setAttribute('sandbox', interactive ? 'allow-scripts' : '')"));
        assert!(js.contains("display(false)"));
        assert!(js.contains("if (event.isTrusted) display(true)"));
        assert!(!js.contains("allow-same-origin"));
        let encoded = js
            .split_once("const source = ")
            .unwrap()
            .1
            .split_once(";\n")
            .unwrap()
            .0;
        let decoded: String = serde_json::from_str(encoded).unwrap();
        assert!(js.contains("default-src 'none'"));
        assert!(js.contains("img-src data:"));
        assert_eq!(decoded, page);
    }

    #[test]
    fn historical_preview_keeps_name_checks_bytes_and_has_no_workspace_selection() {
        let file = PublishedFile {
            snapshot: "assets/opaque.blob".into(),
            name: "图 #1.png".into(),
            size: 3,
            sha256: format!("{:x}", Sha256::digest(b"one")),
            current_path: None,
        };
        assert!(verify(b"one", &file).is_ok());
        assert!(verify(b"two", &file).is_err());
        let item = Published::registered("workspace".into(), file);
        assert!(item.relative.is_none());
        assert_eq!(
            item.location().unwrap(),
            (Path::new("assets"), Path::new("opaque.blob"))
        );
        assert!(workspace_image::Format::for_path(&item.name).is_some());
    }
}

impl Waku {
    fn published_action(&mut self, action: Action, cx: &mut Context<Self>) {
        let Some(index) = self.right_panel_active_surface else {
            return;
        };
        let Some(RightPanelSurface::Published(file)) = self.right_panel_surfaces.get_mut(index)
        else {
            return;
        };
        match action {
            Action::Toggle => {
                file.show_source = !file.show_source;
                self.retain_right_panel_browsers();
                cx.notify();
            }
            Action::Open => {
                if !self.daemon.is_remote()
                    && let Some(path) = &file.relative
                {
                    crate::platform::open_with_default_app(&file.root.join(path), cx);
                }
            }
            Action::Save => {
                let file = file.clone();
                let dir = dirs::download_dir()
                    .or_else(dirs::home_dir)
                    .unwrap_or_else(|| ".".into());
                let chooser = cx.prompt_for_new_path(&dir, Some(&file.name));
                let workspace = waku_client::WorkspaceClient::new(self.daemon.client());
                let remote = self.daemon.is_remote();
                cx.spawn(async move |this, cx| {
                    let (success, message) = match chooser.await {
                        Ok(Ok(None)) => return,
                        Ok(Ok(Some(path))) => {
                            let target = path.clone();
                            let result = cx
                                .background_executor()
                                .spawn(async move { file.save(&target, remote, &workspace) })
                                .await;
                            match result {
                                Ok(()) => {
                                    (true, tr!("deerflow.artifacts.saved", path = path.display()))
                                }
                                Err(error) => (
                                    false,
                                    tr!(
                                        "files.could_not_save",
                                        path = path.display(),
                                        error = error
                                    ),
                                ),
                            }
                        }
                        _ => (false, tr!("deerflow.artifacts.dialog_failed")),
                    };
                    let _ = this.update(cx, |this, cx| {
                        if success {
                            this.show_success_toast(message);
                        } else {
                            this.show_toast(message);
                        }
                        cx.notify();
                    });
                })
                .detach();
            }
        }
    }

    fn published_button(
        &self,
        id: &'static str,
        label: String,
        action: Action,
        cx: &mut Context<Self>,
    ) -> Stateful<Div> {
        let theme = Theme::current(cx);
        div()
            .id(id)
            .track_focus(&self.transcript_control_focus(id, cx))
            .tab_index(0)
            .flex_none()
            .h(px(28.0))
            .px(px(9.0))
            .flex()
            .items_center()
            .rounded(px(6.0))
            .bg(theme.overlay)
            .text_size(sp(12.0))
            .text_color(theme.text)
            .hover(|s| s.bg(theme.overlay_strong))
            .focus_visible(|s| s.border_1().border_color(theme.accent))
            .child(label)
            .on_click(cx.listener(move |this, _, _, cx| this.published_action(action, cx)))
            .on_key_down(cx.listener(move |this, event: &KeyDownEvent, _, cx| {
                if matches!(event.keystroke.key.as_str(), "enter" | "space") {
                    this.published_action(action, cx);
                    cx.stop_propagation();
                }
            }))
    }

    pub(in crate::app::right_panel) fn render_published_file(
        &mut self,
        file: Published,
        width: f32,
        window: &mut Window,
        cx: &mut Context<Self>,
    ) -> Div {
        let theme = Theme::current(cx);
        let tree = fitted_file_tree_width(width, self.right_panel_file_tree_width);
        self.close_file_search(window, cx);
        let key = SharedString::from(format!("published-{}", file.id));
        let state = window.use_keyed_state(key, cx, |_, cx: &mut Context<Preview>| {
            let workspace = waku_client::WorkspaceClient::new(self.daemon.client());
            let source = file.clone();
            let svg = cx.svg_renderer();
            let load = cx
                .background_executor()
                .spawn(async move { source.preview(&workspace, svg) });
            cx.spawn(async move |view, cx| {
                let result = match load.await {
                    Ok(LoadedPreview::Image(image)) => Preview::Image(image),
                    Ok(LoadedPreview::Binary(size)) => Preview::Binary(size),
                    Ok(LoadedPreview::Text {
                        snapshot,
                        script,
                        html_too_large,
                    }) => {
                        let row_count = snapshot.rows.len();
                        Preview::Text {
                            snapshot,
                            script,
                            html_too_large,
                            list_state: ListState::new(row_count, ListAlignment::Top, px(512.0)),
                            scrollbar: ScrollbarState::new(),
                        }
                    }
                    Err(error) => Preview::Failed(error.to_string()),
                };
                let _ = view.update(cx, |state, cx| {
                    *state = result;
                    cx.notify();
                });
            })
            .detach();
            cx.on_release(|state, cx| {
                if let Preview::Image(image) = state {
                    let image = image.clone();
                    cx.defer(move |cx| cx.drop_image(image, None));
                }
            })
            .detach();
            Preview::Loading
        });
        let center = div()
            .flex_1()
            .min_w_0()
            .min_h_0()
            .flex()
            .flex_col()
            .gap(px(10.0))
            .items_center()
            .justify_center()
            .p(px(16.0))
            .text_size(sp(12.5))
            .text_color(theme.text_secondary);
        let markdown = file_highlighter_language(&file.name) == "markdown";
        let mut toggle = false;
        let body = match state.read(cx) {
            Preview::Loading => center.child(tr!("files.loading")),
            Preview::Image(image) => center.child(
                img(image.clone())
                    .size_full()
                    .object_fit(ObjectFit::Contain),
            ),
            Preview::Failed(error) => center
                .child(tr!("attachments.preview_unavailable"))
                .child(error.clone()),
            Preview::Binary(size) => {
                let mut contents = center
                    .child(file_icon(file_icon_for_path(&file.name), 38.0))
                    .child(file.name.clone());
                if let Some(bytes) = size.or_else(|| file.published.as_ref().map(|info| info.size))
                {
                    contents = contents.child(large_file::format_byte_size(bytes));
                }
                if !self.daemon.is_remote() && file.relative.is_some() {
                    contents = contents.child(self.published_button(
                        "published-open",
                        tr!("files.published_open"),
                        Action::Open,
                        cx,
                    ));
                }
                contents
            }
            Preview::Text {
                snapshot,
                script,
                html_too_large,
                list_state,
                scrollbar,
            } => {
                let snapshot = snapshot.clone();
                let script = script.clone();
                let html_too_large = *html_too_large;
                let list_state = list_state.clone();
                let scrollbar = scrollbar.clone();
                let markdown_preview_allowed = markdown
                    && !snapshot.truncated
                    && snapshot.content.len() <= large_file::MARKDOWN_PREVIEW_MAX_BYTES;
                toggle = markdown_preview_allowed || script.is_some() || html_too_large;
                if !file.show_source
                    && let Some(script) = script
                {
                    let new = !self.right_panel_browsers.contains_key(&file.id);
                    let browser = self.ensure_right_panel_browser(file.id, window, cx);
                    if new {
                        browser.update(cx, |view, cx| view.load_preview(script, cx));
                    }
                    div().flex_1().min_h_0().min_w_0().child(browser)
                } else if !file.show_source && html_too_large {
                    let mut notice = center
                        .child(file_icon(file_icon_for_path(&file.name), 36.0))
                        .child(tr!(
                            "files.published_html_too_large",
                            size = large_file::format_byte_size(snapshot.total_bytes)
                        ));
                    if !self.daemon.is_remote() && file.relative.is_some() {
                        notice = notice.child(self.published_button(
                            "published-open",
                            tr!("files.published_open"),
                            Action::Open,
                            cx,
                        ));
                    }
                    notice
                } else if markdown_preview_allowed && !file.show_source {
                    self.render_file_markdown_preview(
                        &format!("published-{}", file.id),
                        &snapshot.content,
                        1,
                        cx,
                    )
                } else {
                    let local_path = (!self.daemon.is_remote())
                        .then(|| file.relative.as_ref().map(|rel| file.root.join(rel)))
                        .flatten();
                    let banner = self.render_large_file_banner(&snapshot, local_path, cx);
                    div()
                        .flex_1()
                        .min_h_0()
                        .min_w_0()
                        .flex()
                        .flex_col()
                        .bg(theme.surface)
                        .children(banner)
                        .child(self.render_virtualized_text_list(
                            format!("published-source-{}", file.id),
                            snapshot,
                            list_state,
                            scrollbar,
                            None,
                            cx,
                        ))
                }
            }
        };
        let mut header = div()
            .flex()
            .items_center()
            .h(px(42.0))
            .flex_none()
            .px(px(10.0))
            .gap(px(8.0))
            .border_b_1()
            .border_color(theme.border)
            .text_size(sp(12.5))
            .text_color(theme.text_secondary)
            .child(file_icon(file_icon_for_path(&file.name), 14.0))
            .child(
                div()
                    .min_w_0()
                    .flex_1()
                    .truncate()
                    .child(file.relative.clone().unwrap_or_else(|| file.name.clone())),
            );
        if file.relative.is_none() {
            header = header.child(
                div()
                    .flex_none()
                    .text_color(theme.warning)
                    .child(tr!("files.published_snapshot")),
            );
        }
        if toggle {
            let label = if file.show_source {
                tr!("files.published_preview")
            } else {
                tr!("files.published_source")
            };
            header =
                header.child(self.published_button("published-toggle", label, Action::Toggle, cx));
        }
        let header = header.child(self.published_button(
            "published-save",
            tr!("files.published_save"),
            Action::Save,
            cx,
        ));
        let viewer = div()
            .flex_1()
            .min_w_0()
            .min_h_0()
            .flex()
            .flex_col()
            .child(header)
            .child(body);
        self.file_with_tree(viewer, file.relative.as_deref(), tree, cx)
    }
}
