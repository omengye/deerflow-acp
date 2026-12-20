use super::*;
use sha2::{Digest, Sha256};
use std::io::{Read, Write};
use waku_protocol::workspace::PublishedFile;

mod external;
mod view;

const MAX_PREVIEW: u64 = waku_protocol::attachments::MAX_ATTACHMENT_BYTES as u64;

/// The host is a case-sensitive native session ID, not a DNS name. Parse the
/// literal IDs without URL normalization, percent decoding or dot resolution.
pub(super) fn asset_route(
    target: &str,
    session: Option<&AgentSession>,
) -> Option<TranscriptLinkRoute> {
    let (scheme, rest) = target.trim().split_once(':')?;
    if !scheme.eq_ignore_ascii_case("deerflow-asset") {
        return None;
    }
    let invalid = Some(TranscriptLinkRoute::InvalidAsset);
    let Some((native, id)) = rest.strip_prefix("//").and_then(|s| s.split_once('/')) else {
        return invalid;
    };
    let valid = |s: &str| {
        (1..=256).contains(&s.len())
            && s.bytes()
                .all(|b| b.is_ascii_alphanumeric() || matches!(b, b'_' | b'-'))
    };
    if !valid(native) || !valid(id) || !session.is_some_and(|s| {
        s.provider == ProviderKind::DeerFlow
            && matches!(&s.provider_cursor, Some(ProviderResumeCursor::DeerFlow { session_id }) if session_id == native)
    }) {
        return invalid;
    }
    Some(TranscriptLinkRoute::Asset {
        native_id: native.into(),
        asset_id: id.into(),
    })
}

fn extension(path: &str) -> String {
    Path::new(path)
        .extension()
        .and_then(|s| s.to_str())
        .unwrap_or("")
        .to_ascii_lowercase()
}

fn binary(name: &str) -> bool {
    matches!(
        extension(name).as_str(),
        "zip"
            | "7z"
            | "gz"
            | "rar"
            | "tar"
            | "xz"
            | "pdf"
            | "doc"
            | "docx"
            | "xls"
            | "xlsx"
            | "ppt"
            | "pptx"
            | "mp3"
            | "mp4"
            | "mov"
            | "wav"
            | "avi"
    )
}

fn is_html(path: &Path) -> bool {
    path.extension()
        .is_some_and(|ext| ext.eq_ignore_ascii_case("html") || ext.eq_ignore_ascii_case("htm"))
}

pub(super) fn needs_viewer(path: &str) -> bool {
    path.replace('\\', "/").starts_with(".deerflow/outputs/")
        && (is_html(Path::new(path)) || binary(path))
}

/// The panel never hands a .blob path to the workspace editor. A snapshot
/// retains the original extension for the renderer and the Save As dialog.
#[derive(Clone, Debug, Eq, PartialEq)]
pub(in crate::app) struct Published {
    pub(super) id: Uuid,
    root: PathBuf,
    pub(super) name: String,
    relative: Option<String>,
    published: Option<PublishedFile>,
    pub(super) show_source: bool,
}

impl Published {
    pub(super) fn workspace(root: &Path, relative: String) -> Self {
        let name = relative
            .rsplit(['/', '\\'])
            .next()
            .unwrap_or_default()
            .to_owned();
        Self {
            id: Uuid::new_v4(),
            root: root.into(),
            name,
            relative: Some(relative),
            published: None,
            show_source: false,
        }
    }

    fn registered(root: PathBuf, file: PublishedFile) -> Self {
        Self {
            id: Uuid::new_v4(),
            root,
            name: file.name.clone(),
            relative: file.current_path.clone(),
            published: Some(file),
            show_source: false,
        }
    }

    pub(super) fn is_html(&self) -> bool {
        is_html(Path::new(&self.name))
    }

    fn location(&self) -> anyhow::Result<(&Path, &Path)> {
        if let Some(file) = &self.published {
            let parent = file
                .snapshot
                .parent()
                .ok_or_else(|| anyhow::anyhow!("Invalid snapshot"))?;
            return Ok((parent, file.snapshot.strip_prefix(parent)?));
        }
        Ok((
            &self.root,
            Path::new(
                self.relative
                    .as_deref()
                    .ok_or_else(|| anyhow::anyhow!("Missing file"))?,
            ),
        ))
    }

    fn read(&self, workspace: &waku_client::WorkspaceClient) -> anyhow::Result<Vec<u8>> {
        let (root, relative) = self.location()?;
        let waku_client::WorkspaceResult::BinaryFile { bytes } =
            workspace.request(waku_client::WorkspaceOperation::ReadFile {
                root: root.into(),
                relative_path: relative.into(),
                binary: true,
                max_bytes: None,
                preview_bytes: None,
            })?
        else {
            anyhow::bail!("Missing published file")
        };
        if let Some(file) = &self.published {
            verify(&bytes, file)?;
        }
        Ok(bytes)
    }

    /// Stream local files without the daemon's transfer limit. A registered
    /// output must still match the snapshot, even if it changed since lookup.
    fn copy_local(&self, path: &Path, mut output: impl Write) -> anyhow::Result<()> {
        let mut input = std::fs::File::open(path)?;
        let metadata = input.metadata()?;
        anyhow::ensure!(metadata.is_file(), "Invalid source");
        let Some(info) = &self.published else {
            std::io::copy(&mut input, &mut output)?;
            return Ok(());
        };
        anyhow::ensure!(metadata.len() == info.size, "Published file changed");
        let mut hash = Sha256::new();
        let mut buf = vec![0; 128 * 1024];
        let mut written = 0u64;
        loop {
            let n = input.read(&mut buf)?;
            if n == 0 {
                break;
            }
            output.write_all(&buf[..n])?;
            hash.update(&buf[..n]);
            written += n as u64;
        }
        anyhow::ensure!(
            written == info.size && format!("{:x}", hash.finalize()) == info.sha256,
            "Published file changed"
        );
        Ok(())
    }

    fn export(
        &self,
        mut output: impl Write,
        remote: bool,
        workspace: &waku_client::WorkspaceClient,
    ) -> anyhow::Result<()> {
        if remote {
            output.write_all(&self.read(workspace)?)?;
        } else {
            let (root, name) = self.location()?;
            self.copy_local(&root.join(name), output)?;
        }
        Ok(())
    }
}

fn verify(bytes: &[u8], file: &PublishedFile) -> anyhow::Result<()> {
    anyhow::ensure!(
        bytes.len() as u64 == file.size && format!("{:x}", Sha256::digest(bytes)) == file.sha256,
        "Published file changed"
    );
    Ok(())
}

/// ListTree expects absolute daemon-host directory names. In particular a
/// Windows UI must not join a remote POSIX root with backslashes.
fn parents(root: &Path, relative: &str, remote: bool) -> Vec<PathBuf> {
    if PosixWorkspace::remote(remote, Some(root)).is_some() {
        return relative
            .match_indices('/')
            .map(|(i, _)| {
                PathBuf::from(format!(
                    "{}/{}",
                    root.to_string_lossy().trim_end_matches('/'),
                    &relative[..i]
                ))
            })
            .collect();
    }
    Path::new(relative)
        .ancestors()
        .skip(1)
        .filter(|p| !p.as_os_str().is_empty())
        .map(|p| root.join(p))
        .collect()
}

impl Waku {
    fn reveal_in_tree(&mut self, relative: &str) {
        if let Some(root) = self.selected_workspace_path() {
            let paths = parents(root, relative, self.daemon.is_remote());
            self.right_panel_expanded_paths.extend(paths);
            self.pending_tree_reveal = Some(relative.into());
        }
    }

    pub(super) fn reveal_project_file(&mut self, relative: String, cx: &mut Context<Self>) {
        self.reveal_in_tree(&relative);
        if !needs_viewer(&relative) {
            self.open_right_panel_surface(RightPanelSurface::Files, cx);
        }
        self.open_right_panel_file(relative, cx);
    }

    pub(super) fn open_published_asset(
        &mut self,
        native_id: String,
        asset_id: String,
        cx: &mut Context<Self>,
    ) {
        let (Some(session), Some(root)) = (
            self.state.selected_session,
            self.selected_workspace_path().map(Path::to_owned),
        ) else {
            return;
        };
        let ticket = Uuid::new_v4();
        self.published_request = Some(ticket);
        let client = self.daemon.client();
        let request = cx.background_executor().spawn(async move {
            client.request_with_timeout(
                session,
                Uuid::nil(),
                waku_client::Command::ResolveDeerFlowArtifact {
                    native_id,
                    asset_id,
                },
                Duration::from_secs(40),
            )
        });
        cx.spawn(async move |this, cx| {
            let result = request.await;
            let _ = this.update(cx, |this, cx| {
                if this.published_request != Some(ticket)
                    || this.state.selected_session != Some(session)
                    || this.selected_workspace_path() != Some(root.as_path())
                {
                    return;
                }
                this.published_request = None;
                let Ok(waku_client::ResponsePayload::DeerFlowArtifact { file }) = result else {
                    this.show_toast(tr!("files.asset_unavailable"));
                    cx.notify();
                    return;
                };
                if let Some(relative) = &file.current_path {
                    this.reveal_in_tree(relative);
                }
                this.open_right_panel_surface(
                    RightPanelSurface::Published(Published::registered(root, file)),
                    cx,
                );
            });
        })
        .detach();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_routes_literal_ids_owned_by_the_active_native_session() {
        let mut session = AgentSession::new(Uuid::new_v4(), ProviderKind::DeerFlow);
        session.provider_cursor = Some(ProviderResumeCursor::DeerFlow {
            session_id: "ABC".into(),
        });
        for remote in [false, true] {
            let route = |s: &str| {
                transcript_link_route(s, Some(Path::new("/work")), remote, Some(&session))
            };
            assert_eq!(
                route("deerflow-asset://ABC/DEF"),
                TranscriptLinkRoute::Asset {
                    native_id: "ABC".into(),
                    asset_id: "DEF".into(),
                }
            );
            for invalid in [
                "//abc/DEF",
                "//ABC/a/b",
                "//ABC/..",
                "//ABC/id?x",
                "//ABC/%2e",
                "//ABC/id#fragment",
                "//USER@ABC/id",
                "//ABC/",
                "id",
                "//wrong/id",
                "//ABC/a\\b",
            ] {
                assert_eq!(
                    route(&format!("deerflow-asset:{invalid}")),
                    TranscriptLinkRoute::InvalidAsset
                );
            }
        }
        assert_eq!(
            asset_route("deerflow-asset://ABC/DEF", None),
            Some(TranscriptLinkRoute::InvalidAsset)
        );
        assert_eq!(asset_route("waku-blob:abc.png", Some(&session)), None);
    }

    #[test]
    fn tree_reveal_expands_every_ancestor_and_keeps_remote_separators() {
        let relative = ".deerflow/outputs/目录/图.png";
        assert_eq!(
            parents(Path::new("/work"), relative, true),
            [
                "/work/.deerflow",
                "/work/.deerflow/outputs",
                "/work/.deerflow/outputs/目录"
            ]
            .map(PathBuf::from)
        );
        let local = Path::new(env!("CARGO_MANIFEST_DIR"));
        let dirs = parents(local, relative, false);
        assert_eq!(dirs.len(), 3);
        assert!(dirs.contains(&local.join(".deerflow/outputs/目录")));
        assert!(needs_viewer(".deerflow\\outputs\\nested\\index.HTML"));
        assert!(needs_viewer(".deerflow/outputs/包.zip"));
        assert!(!needs_viewer("src/template.html"));
    }
}
