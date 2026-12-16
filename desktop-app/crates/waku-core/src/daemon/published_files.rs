//! Resolve model-written links only against the owning ACP session's registry.
//! No path supplied by Markdown is ever opened here.
use super::*;
use anyhow::ensure;
use sha2::{Digest, Sha256};
use std::{fs, io};
use waku_protocol::workspace::PublishedFile;

impl WakuBackend {
    pub(super) fn resolve_published_file(
        &self,
        session_id: Uuid,
        native_id: &str,
        asset_id: &str,
    ) -> anyhow::Result<PublishedFile> {
        ensure!(
            valid_id(asset_id) && valid_id(native_id),
            "Invalid artifact ID"
        );
        let (cwd, additional) = {
            let mut state = self.task_state.lock();
            let session = state
                .sessions
                .iter_mut()
                .find(|s| s.id == session_id)
                .context("Conversation unavailable")?;
            self.task_store.hydrate(session)?;
            ensure!(
                owns_artifact_session(session, native_id),
                "Artifact session mismatch"
            );
            let project_id = session.project_id;
            let additional = session.additional_directories.clone();
            let workspace = session.workspace.path().map(Path::to_owned);
            let cwd = workspace
                .or_else(|| {
                    state
                        .projects
                        .iter()
                        .find(|project| project.id == project_id)
                        .map(|project| project.path.clone())
                })
                .context("Workspace unavailable")?;
            (cwd, additional)
        };
        // Do not hold the sessions or task-state lock across an ACP request.
        let driver = self
            .sessions
            .lock()
            .get(&session_id)
            .map(|(_, d)| d.clone());
        let response = match driver {
            Some(driver) => driver.published_files(native_id)?,
            None => crate::acp_session::saved_artifacts(
                &self.provider_binary(ProviderKind::DeerFlow)?,
                &cwd,
                additional,
                native_id.into(),
            )?,
        };
        resolve(&response, &cwd, asset_id)
    }
}

fn owns_artifact_session(session: &AgentSession, native_id: &str) -> bool {
    session.provider == ProviderKind::DeerFlow
        && matches!(&session.provider_cursor, Some(ProviderResumeCursor::DeerFlow { session_id }) if session_id == native_id)
}

fn valid_id(value: &str) -> bool {
    (1..=256).contains(&value.len())
        && value
            .bytes()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'-' | b'_'))
}

fn local_file(value: &Value) -> Option<PathBuf> {
    let url = url::Url::parse(value.as_str()?).ok()?;
    if url.scheme() != "file"
        || url.host().is_some()
        || url.fragment().is_some()
        || url.query().is_some()
    {
        return None;
    }
    let path = url.to_file_path().ok()?;
    path.is_absolute().then_some(path)
}

fn file_digest(path: &Path, size: u64) -> anyhow::Result<String> {
    use std::io::Read;
    let meta = fs::symlink_metadata(path)?;
    ensure!(
        meta.is_file() && meta.len() == size,
        "Published file changed"
    );
    let mut file = fs::File::open(path)?.take(size.saturating_add(1));
    let mut digest = Sha256::new();
    ensure!(
        io::copy(&mut file, &mut digest)? == size,
        "Incomplete published file"
    );
    Ok(format!("{:x}", digest.finalize()))
}

fn current_output(
    root: &Path,
    output: &Value,
    name: &str,
    size: u64,
    digest: &str,
) -> Option<String> {
    let path = local_file(output)?;
    let outputs = root.join(".deerflow").join("outputs");
    let relative = path.strip_prefix(&outputs).ok()?;
    if relative.file_name()?.to_str()? != name
        || !relative
            .components()
            .all(|c| matches!(c, std::path::Component::Normal(_)))
        || fs::canonicalize(&path).ok()?
            != fs::canonicalize(root)
                .ok()?
                .join(path.strip_prefix(root).ok()?)
        || file_digest(&path, size).ok()? != digest
    {
        return None;
    }
    Some(path.strip_prefix(root).ok()?.to_str()?.to_owned())
}

fn resolve(response: &Value, root: &Path, asset_id: &str) -> anyhow::Result<PublishedFile> {
    // ACP returns the verified snapshot as file:///…/<asset-id>.blob, plus
    // an optional workspace URI. Labels and display order are not identities.
    let expected = format!("{asset_id}.blob");
    let mut matches = response["artifacts"]
        .as_array()
        .context("Invalid artifact list")?
        .iter()
        .filter_map(|entry| {
            let path = local_file(&entry["uri"])?;
            (entry["type"] == "resource_link" && path.file_name()?.to_str()? == expected)
                .then_some((entry, path))
        });
    let (entry, snapshot) = matches
        .next()
        .context("Artifact not published in this session")?;
    ensure!(matches.next().is_none(), "Ambiguous artifact ID");
    let name = entry["name"].as_str().context("Missing artifact name")?;
    ensure!(
        !name.is_empty() && !name.contains(['/', '\\', ':', '\0']) && !matches!(name, "." | ".."),
        "Invalid artifact name"
    );
    let size = entry["size"].as_u64().context("Missing artifact size")?;
    let sha256 = file_digest(&snapshot, size)?;
    let current_path = current_output(
        root,
        &entry["_meta"]["deerflow"]["outputUri"],
        name,
        size,
        &sha256,
    );
    Ok(PublishedFile {
        name: name.into(),
        snapshot,
        size,
        sha256,
        current_path,
    })
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::ProviderResumeCursor;

    #[test]
    fn published_file_identity_is_native_and_case_sensitive() {
        let mut s = AgentSession::new(Uuid::new_v4(), ProviderKind::DeerFlow);
        assert!(!owns_artifact_session(&s, "SID"));
        s.provider_cursor = Some(ProviderResumeCursor::DeerFlow {
            session_id: "SID".into(),
        });
        assert!(owns_artifact_session(&s, "SID"));
        assert!(!owns_artifact_session(&s, "sid"));
        for id in ["", "id%2f", "../x", "id#here", "a:b", "a\\b"] {
            assert!(!valid_id(id));
        }
        let capability = json!({"_meta":{"deerflow":{"artifacts":{"version":1,"listMethod":"_deerflow/artifacts/list"}}}});
        assert!(crate::acp_session::supports_artifacts(&capability));
        assert!(!crate::acp_session::supports_artifacts(&json!({})));
    }

    #[test]
    fn published_file_selects_matching_bytes_or_the_original_snapshot() {
        let root = std::env::temp_dir().join(Uuid::new_v4().to_string());
        let output = root.join(".deerflow/outputs/deep/图 #1.png");
        fs::create_dir_all(output.parent().unwrap()).unwrap();
        let snapshot = root.join("ASSET.blob");
        fs::write(&output, b"one").unwrap();
        fs::write(&snapshot, b"one").unwrap();
        let item = json!({"type":"resource_link", "uri":url::Url::from_file_path(&snapshot).unwrap().as_str(),
            "name":"图 #1.png", "size":3, "_meta":{"deerflow":{"outputUri":url::Url::from_file_path(&output).unwrap().as_str()}}});
        let registry = json!({"artifacts":[item]});
        assert!(resolve(&registry, &root, "asset").is_err());
        assert!(resolve(&json!({"artifacts":[item, item]}), &root, "ASSET").is_err());
        let get = || resolve(&registry, &root, "ASSET").unwrap();
        assert_eq!(
            Path::new(&get().current_path.unwrap()),
            output.strip_prefix(&root).unwrap()
        );
        fs::write(&output, b"two").unwrap();
        assert!(get().current_path.is_none());
        fs::remove_file(&output).unwrap();
        assert_eq!(get().snapshot, snapshot);
        let mut forged = registry.clone();
        forged["artifacts"][0]["_meta"]["deerflow"]["outputUri"] = json!("https://example.org/a");
        assert!(
            resolve(&forged, &root, "ASSET")
                .unwrap()
                .current_path
                .is_none()
        );
        fs::remove_dir_all(root).unwrap();
    }
}
