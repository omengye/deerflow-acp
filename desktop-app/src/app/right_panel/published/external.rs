use super::*;
use crate::ui::ActivationExt;
use tempfile::TempPath;
use url::Url;

impl Published {
    /// Preserve the original directory for relative styles, scripts and images.
    /// Only a verified current output can stand in for a registered snapshot.
    fn local_html(&self, relative: &Path) -> anyhow::Result<PathBuf> {
        anyhow::ensure!(
            relative
                .components()
                .all(|part| matches!(part, std::path::Component::Normal(_)))
                && is_html(relative),
            "Invalid HTML path"
        );
        let path = self.root.join(relative).canonicalize()?;
        anyhow::ensure!(
            path.starts_with(self.root.canonicalize()?) && is_html(&path) && path.is_file(),
            "Invalid workspace HTML file"
        );
        if self.published.is_some() {
            self.copy_local(&path, std::io::sink())?;
        }
        Ok(path)
    }

    fn browser_document(
        &self,
        remote: bool,
        export: impl FnOnce(&mut std::fs::File) -> anyhow::Result<()>,
    ) -> anyhow::Result<(Url, Option<TempPath>)> {
        anyhow::ensure!(self.is_html(), "Expected an HTML file");
        let file_url = |path: &Path| {
            Url::from_file_path(path).map_err(|_| anyhow::anyhow!("Invalid HTML file URL"))
        };
        if !remote && let Some(relative) = &self.relative {
            match self.local_html(Path::new(relative)) {
                Ok(path) => return Ok((file_url(&path)?, None)),
                Err(error) if self.published.is_none() => return Err(error),
                Err(_) => {} // The original changed or disappeared. Export the snapshot.
            }
        }
        // Never pass a daemon path or .blob to the browser. Export the complete
        // file, not the possibly truncated text in the source viewer.
        let mut copy = tempfile::Builder::new()
            .prefix("deerflow-")
            .suffix(".html")
            .tempfile()?;
        export(copy.as_file_mut())?;
        let path = copy.into_temp_path();
        Ok((file_url(&path)?, Some(path)))
    }
}

impl Waku {
    pub(in crate::app::right_panel) fn html_browser_button(
        &self,
        name: &str,
        cx: &mut Context<Self>,
    ) -> Option<Stateful<Div>> {
        if !is_html(Path::new(name)) {
            return None;
        }
        let id = "file-open-in-browser";
        let theme = Theme::current(cx);
        Some(
            icon_button(id, "icons/external-link.svg", theme)
                .size(px(28.0))
                .flex_none()
                .track_focus(&self.transcript_control_focus(id, cx))
                .tab_index(0)
                .focus_visible(|style| style.border_1().border_color(theme.accent))
                .tooltip(|window, cx| Tooltip::new(tr!("browser.open_external")).build(window, cx))
                .on_activation(cx, |this, _, cx| this.open_html_in_browser(cx)),
        )
    }

    fn open_html_in_browser(&mut self, cx: &mut Context<Self>) {
        let file = match self.active_right_panel_surface() {
            Some(RightPanelSurface::Published(file)) => file.clone(),
            _ => {
                let (Some(root), Some(path)) = (
                    self.selected_workspace_path(),
                    self.visible_right_panel_file_path(),
                ) else {
                    return;
                };
                if self.right_panel_file_is_dirty(&path) {
                    self.show_toast(tr!(
                        "files.unsaved_changes",
                        shortcut = crate::platform::primary_shortcut("⌘S", "Ctrl+S")
                    ));
                    cx.notify();
                    return;
                }
                Published::workspace(root, path)
            }
        };
        let remote = self.daemon.is_remote();
        let workspace = waku_client::WorkspaceClient::new(self.daemon.client());
        let open = cx.background_executor().spawn(async move {
            let (url, copy) =
                file.browser_document(remote, |out| file.export(out, remote, &workspace))?;
            webbrowser::open(url.as_str())?;
            anyhow::Ok(copy)
        });
        cx.spawn(async move |this, cx| {
            let result = open.await;
            let _ = this.update(cx, |this, cx| match result {
                Ok(Some(copy)) => this.browser_html_copies.push(copy),
                Ok(None) => {}
                Err(error) => {
                    this.show_toast(tr!("files.browser_open_failed", error = error));
                    cx.notify();
                }
            });
        })
        .detach();
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::fs;

    #[test]
    fn local_html_keeps_the_original_directory_and_escapes_the_file_url() {
        let root = tempfile::tempdir().unwrap();
        let relative = "网页 #1 100%.HtM";
        let path = root.path().join(relative);
        fs::write(&path, b"<img src='images/cover.jpg'>").unwrap();
        let file = Published::workspace(root.path(), relative.into());
        let (url, copy) = file
            .browser_document(false, |_| panic!("unexpected copy"))
            .unwrap();
        assert!(copy.is_none());
        assert_eq!(url.scheme(), "file");
        assert!(url.fragment().is_none());
        assert_eq!(
            url.to_file_path().unwrap().canonicalize().unwrap(),
            path.canonicalize().unwrap()
        );
    }

    #[test]
    fn remote_html_never_opens_a_matching_desktop_path_and_cleans_up() {
        let root = tempfile::tempdir().unwrap();
        let path = root.path().join("index.HTML");
        fs::write(&path, b"desktop").unwrap();
        let mut file = Published::workspace(root.path(), "index.HTML".into());
        file.show_source = true;
        let bytes = vec![b'x'; large_file::PUBLISHED_HTML_MAX_BYTES + 1];
        let (url, copy) = file
            .browser_document(true, |out| Ok(out.write_all(&bytes)?))
            .unwrap();
        let exported = url.to_file_path().unwrap();
        assert!(is_html(&exported));
        assert_eq!(fs::read(&exported).unwrap(), bytes);
        drop(copy);
        assert!(!exported.exists());
        assert_eq!(fs::read(&path).unwrap(), b"desktop");
    }

    #[test]
    fn registered_html_rechecks_the_current_output_then_uses_the_verified_snapshot() {
        let root = tempfile::tempdir().unwrap();
        let original = root.path().join("chart.html");
        let snapshot = root.path().join("asset.blob");
        fs::write(&original, b"one").unwrap();
        fs::write(&snapshot, b"one").unwrap();
        let mut file = Published::registered(
            root.path().into(),
            PublishedFile {
                name: "chart.html".into(),
                current_path: Some("chart.html".into()),
                snapshot: snapshot.clone(),
                size: 3,
                sha256: format!("{:x}", Sha256::digest(b"one")),
            },
        );
        assert!(
            file.browser_document(false, |_| panic!("unexpected copy"))
                .unwrap()
                .1
                .is_none()
        );
        fs::write(&original, b"two").unwrap();
        for current in [Some("chart.html".into()), None] {
            file.relative = current;
            let (url, copy) = file
                .browser_document(false, |out| file.copy_local(&snapshot, out))
                .unwrap();
            assert!(copy.is_some());
            let path = url.to_file_path().unwrap();
            assert!(is_html(&path));
            assert_eq!(fs::read(path).unwrap(), b"one");
        }
        fs::write(&snapshot, b"two").unwrap();
        assert!(
            file.browser_document(false, |out| file.copy_local(&snapshot, out))
                .is_err()
        );
    }

    #[test]
    fn rejects_non_html_and_paths_outside_the_workspace() {
        let root = tempfile::tempdir().unwrap();
        let sub = root.path().join("sub");
        fs::create_dir(&sub).unwrap();
        fs::write(root.path().join("out.html"), b"outside").unwrap();
        for path in ["readme.md", "page.html.txt", "image.svg"] {
            fs::write(sub.join(path), b"not HTML").unwrap();
            let file = Published::workspace(&sub, path.into());
            assert!(!file.is_html());
            for remote in [false, true] {
                assert!(
                    file.browser_document(remote, |_| panic!("unexpected copy"))
                        .is_err()
                );
            }
        }
        for path in ["../out.html", "missing.html"] {
            let file = Published::workspace(&sub, path.into());
            assert!(
                file.browser_document(false, |_| panic!("unexpected copy"))
                    .is_err()
            );
        }
    }
}
