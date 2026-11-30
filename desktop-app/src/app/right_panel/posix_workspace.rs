use std::path::{Path, PathBuf};

use super::{TranscriptLinkRoute, percent_decode_file_path, strip_file_location};

/// Paths in workspace RPCs use the daemon's separators, including when the
/// desktop runs on Windows. Keep them as POSIX strings until serialization.
#[derive(Clone, Copy)]
pub(super) struct PosixWorkspace<'a>(&'a str);

impl<'a> PosixWorkspace<'a> {
    pub(super) fn remote(remote: bool, workspace: Option<&'a Path>) -> Option<Self> {
        let root = workspace?.to_str()?;
        (remote && root.starts_with('/') && !root.starts_with("//")).then_some(Self(root))
    }

    pub(super) fn route_link(self, target: &str) -> TranscriptLinkRoute {
        let target = strip_file_location(target.trim());
        if target
            .get(..5)
            .is_some_and(|s| s.eq_ignore_ascii_case("file:"))
        {
            let Ok(url) = url::Url::parse(target) else {
                return TranscriptLinkRoute::RemotePathUnavailable;
            };
            if url.host().is_some()
                || url.query().is_some()
                || url
                    .path()
                    .as_bytes()
                    .windows(3)
                    .any(|w| w.eq_ignore_ascii_case(b"%2f"))
            {
                return TranscriptLinkRoute::RemotePathUnavailable;
            }
            return self.route_path(&percent_decode_file_path(url.path()));
        }
        if target.is_empty()
            || target.starts_with(['#', '?'])
            || target.starts_with("//")
            || url::Url::parse(target).is_ok()
        {
            return TranscriptLinkRoute::External;
        }
        self.route_path(&percent_decode_file_path(target))
    }

    pub(super) fn route_path(self, path: &str) -> TranscriptLinkRoute {
        let root = absolute("/", self.0);
        let path = absolute(&root, path);
        match child_path(&root, &path) {
            Some(relative) if !relative.contains('\0') => {
                TranscriptLinkRoute::ProjectFile(relative.to_owned())
            }
            _ => TranscriptLinkRoute::RemotePathUnavailable,
        }
    }

    /// Reconstruct a legacy present_files argument using the same output
    /// aliases as the host. Cached receipts contain literal paths, not URLs.
    pub(super) fn presented_path(self, path: &str) -> Option<PathBuf> {
        let outputs = absolute(self.0, ".deerflow/outputs");
        let path = if let Some(relative) = path.strip_prefix("/mnt/user-data/outputs/") {
            absolute(&outputs, relative)
        } else if path.starts_with(".deerflow/outputs/") {
            absolute(self.0, path)
        } else {
            absolute(&outputs, path)
        };
        child_path(&outputs, &path)?;
        Some(PathBuf::from(path))
    }
}

fn absolute(base: &str, path: &str) -> String {
    let mut parts = Vec::new();
    let base = if path.starts_with('/') { "" } else { base };
    for part in base.split('/').chain(path.split('/')) {
        match part {
            "" | "." => {}
            ".." => {
                parts.pop();
            }
            part => parts.push(part),
        }
    }
    format!("/{}", parts.join("/"))
}

fn child_path<'a>(base: &str, path: &'a str) -> Option<&'a str> {
    let relative = path
        .strip_prefix(base.trim_end_matches('/'))?
        .strip_prefix('/')?;
    (!relative.is_empty()).then_some(relative)
}
