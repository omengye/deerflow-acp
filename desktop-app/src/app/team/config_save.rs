use std::collections::BTreeMap;
use std::fs;
use std::io::{ErrorKind, Write};
use std::path::Path;

use anyhow::{Context, Result, bail};
use tempfile::NamedTempFile;

use super::config_file::{TeamConfigDoc, load_token_file};
use super::paths::TeamPaths;

/// Keep relative paths valid during CLI validation and stage on the same
/// filesystem as the destination so readers never see a partial document.
pub(super) fn stage_file(path: &Path, text: &str) -> Result<NamedTempFile> {
    let dir = path
        .parent()
        .context(crate::i18n::label("deerflow.team.directory_missing"))?;
    let mut file = tempfile::Builder::new()
        .prefix(".agent-team-")
        .suffix(".toml")
        .tempfile_in(dir)?;
    file.write_all(text.as_bytes())?;
    file.as_file().sync_all()?;
    Ok(file)
}

fn check_revision(path: &Path, expected: Option<&str>) -> Result<()> {
    match fs::read(path) {
        Ok(bytes) if Some(bytes.as_slice()) == expected.map(str::as_bytes) => Ok(()),
        Err(err) if err.kind() == ErrorKind::NotFound && expected.is_none() => Ok(()),
        Err(err) if err.kind() != ErrorKind::NotFound => Err(err.into()),
        _ => bail!(tr!("deerflow.team.external_change", path = path.display())),
    }
}

fn replace(path: &Path, file: NamedTempFile, expected: Option<&str>) -> Result<()> {
    if expected.is_some() {
        // Replace the target rather than detaching a user-supplied symlink.
        let target = path.canonicalize()?;
        file.as_file()
            .set_permissions(target.metadata()?.permissions())?;
        check_revision(path, expected)?;
        file.persist(target)?;
    } else {
        file.persist_noclobber(path)?;
    }
    Ok(())
}

/// Roll back only our write. A manual edit during readback or restart belongs
/// to the user even when restarting the service fails.
fn restore(path: &Path, written: &str, previous: Option<&str>) -> Result<()> {
    if let Some(text) = previous {
        replace(path, stage_file(path, text)?, Some(written))
    } else {
        check_revision(path, Some(written))?;
        fs::remove_file(path)?;
        Ok(())
    }
}

pub(super) fn save_checked<T: PartialEq>(
    paths: &TeamPaths,
    doc: &TeamConfigDoc,
    original_tokens: &BTreeMap<String, String>,
    tokens: &BTreeMap<String, String>,
    validate: impl Fn(&Path) -> Result<T>,
    restart: impl FnOnce() -> Result<()>,
) -> Result<(TeamConfigDoc, T)> {
    let path = &paths.config_path;
    let original = doc
        .original_text()
        .context(crate::i18n::label("deerflow.team.not_loaded"))?;
    let text = doc.to_toml_string();
    // A second save must compare against the just-saved bytes and use the
    // edited table names, not the document originally opened in the editor.
    let saved = TeamConfigDoc::parse(&text)?;
    let candidate = stage_file(path, &text)?;
    let validated = validate(candidate.path())
        .context(crate::i18n::label("deerflow.team.validation_failed"))?;

    // Serialize desktop writers across windows and processes. External editors
    // do not take this lock, so compare actual contents after CLI validation.
    let lock = fs::OpenOptions::new()
        .create(true)
        .truncate(false)
        .write(true)
        .open(path.with_added_extension("lock"))?;
    lock.try_lock()
        .context(crate::i18n::label("deerflow.team.save_busy"))?;
    check_revision(path, Some(original))?;
    let (old_token_text, current_tokens) = load_token_file(&paths.tokens_path)?;
    if &current_tokens != original_tokens {
        bail!(crate::i18n::label("deerflow.team.tokens_changed"));
    }
    let token_text = (tokens != original_tokens)
        .then(|| serde_json::to_string_pretty(tokens))
        .transpose()?;
    if let Some(body) = &token_text {
        replace(
            &paths.tokens_path,
            stage_file(&paths.tokens_path, body)?,
            old_token_text.as_deref(),
        )?;
    }
    let mut wrote_config = false;
    let result = (|| {
        if text != original {
            replace(path, candidate, Some(original))?;
            wrote_config = true;
        }
        if validate(path)? != validated {
            bail!(crate::i18n::label("deerflow.team.readback_mismatch"));
        }
        check_revision(path, Some(&text))?;
        check_revision(
            &paths.tokens_path,
            token_text.as_deref().or(old_token_text.as_deref()),
        )?;
        restart()
    })();
    if let Err(err) = result {
        let config_rollback = if wrote_config {
            restore(path, &text, Some(original))
        } else {
            Ok(())
        };
        let token_rollback = if let Some(body) = &token_text {
            restore(&paths.tokens_path, body, old_token_text.as_deref())
        } else {
            Ok(())
        };
        config_rollback
            .and(token_rollback)
            .with_context(|| tr!("deerflow.team.rollback_failed", err = format!("{:#}", err)))?;
        return Err(err);
    }
    Ok((saved, validated))
}

#[cfg(test)]
mod tests {
    use super::*;

    const ORIGINAL: &str = "# original\r\nmax_active = 4\r\n[profiles.a]\r\nenv = []\r\n";

    fn fixture(root: &Path) -> (TeamPaths, TeamConfigDoc) {
        let paths = TeamPaths {
            data_dir: root.to_owned(),
            config_path: root.join("agent-team.toml"),
            tokens_path: root.join("tokens.json"),
            default_workspace: root.join("workspace"),
            database_path: root.join("team.sqlite3"),
            template_config_path: None,
            agent_team_bin: None,
            deerflow_acp_bin: None,
            portable_root: None,
        };
        fs::write(&paths.config_path, ORIGINAL).unwrap();
        let mut doc = TeamConfigDoc::load(&paths.config_path).unwrap();
        doc.max_active = Some(5);
        (paths, doc)
    }

    #[test]
    fn second_save_uses_the_last_saved_revision() {
        let dir = tempfile::tempdir().unwrap();
        let (paths, doc) = fixture(dir.path());
        let tokens = BTreeMap::new();
        let check = |path: &Path| {
            assert_eq!(path.parent(), paths.config_path.parent());
            TeamConfigDoc::load(path)
        };
        let (mut saved, _) =
            save_checked(&paths, &doc, &tokens, &tokens, check, || Ok(())).unwrap();
        saved.max_active = Some(6);
        save_checked(&paths, &saved, &tokens, &tokens, check, || Ok(())).unwrap();
        assert_eq!(
            fs::read_to_string(&paths.config_path).unwrap(),
            ORIGINAL.replace('4', "6")
        );
        assert!(!paths.tokens_path.exists());
    }

    #[test]
    fn change_or_deletion_during_validation_does_not_write_either_file() {
        let dir = tempfile::tempdir().unwrap();
        let (paths, doc) = fixture(dir.path());
        let updated = BTreeMap::from([("KEY".to_owned(), "value".to_owned())]);
        for external in [Some("# changed outside\nmax_active = 4\n"), None] {
            fs::write(&paths.config_path, ORIGINAL).unwrap();
            let result = save_checked(
                &paths,
                &doc,
                &BTreeMap::new(),
                &updated,
                |_| {
                    match external {
                        Some(text) => fs::write(&paths.config_path, text)?,
                        None => fs::remove_file(&paths.config_path)?,
                    }
                    Ok(())
                },
                || panic!("must not restart"),
            );
            assert!(
                result
                    .unwrap_err()
                    .to_string()
                    .contains("Reload before saving")
            );
            assert_eq!(
                fs::read_to_string(&paths.config_path).ok().as_deref(),
                external
            );
            assert!(!paths.tokens_path.exists());
        }
    }

    #[test]
    fn unreadable_or_updated_tokens_block_both_writes() {
        let dir = tempfile::tempdir().unwrap();
        let (paths, doc) = fixture(dir.path());
        for raw in ["{", r#"{"NODE":"new"}"#] {
            fs::write(&paths.tokens_path, raw).unwrap();
            let empty = BTreeMap::new();
            let result = save_checked(&paths, &doc, &empty, &empty, |_| Ok(()), || panic!());
            assert!(result.is_err());
            assert_eq!(fs::read_to_string(&paths.config_path).unwrap(), ORIGINAL);
            assert_eq!(fs::read_to_string(&paths.tokens_path).unwrap(), raw);
        }
    }

    #[test]
    fn token_edit_during_readback_is_preserved_and_prevents_restart() {
        let dir = tempfile::tempdir().unwrap();
        let (paths, doc) = fixture(dir.path());
        let external = r#"{"KEY":"changed outside"}"#;
        let updated = BTreeMap::from([("KEY".to_owned(), "edited".to_owned())]);
        let result = save_checked(
            &paths,
            &doc,
            &BTreeMap::new(),
            &updated,
            |path| {
                if path == paths.config_path {
                    fs::write(&paths.tokens_path, external)?;
                }
                Ok(())
            },
            || panic!("must not restart with stale tokens"),
        );
        assert!(result.is_err());
        assert_eq!(fs::read_to_string(&paths.config_path).unwrap(), ORIGINAL);
        assert_eq!(fs::read_to_string(&paths.tokens_path).unwrap(), external);
    }

    #[test]
    fn concurrent_save_is_rejected_until_the_first_save_finishes() {
        let dir = tempfile::tempdir().unwrap();
        let (paths, doc) = fixture(dir.path());
        let tokens = BTreeMap::new();
        let (saved, _) = save_checked(&paths, &doc, &tokens, &tokens, TeamConfigDoc::load, || {
            let mut concurrent = TeamConfigDoc::load(&paths.config_path)?;
            concurrent.max_active = Some(6);
            let result = save_checked(
                &paths,
                &concurrent,
                &tokens,
                &tokens,
                TeamConfigDoc::load,
                || panic!("must not restart twice"),
            );
            assert_eq!(
                result.unwrap_err().to_string(),
                crate::i18n::label("deerflow.team.save_busy")
            );
            Ok(())
        })
        .unwrap();
        assert_eq!(TeamConfigDoc::load(&paths.config_path).unwrap(), saved);
    }

    #[test]
    fn restart_failure_restores_exact_bytes_but_never_clobbers_a_later_edit() {
        let dir = tempfile::tempdir().unwrap();
        let (paths, doc) = fixture(dir.path());
        let previous = BTreeMap::from([("A".to_owned(), "old".to_owned())]);
        let updated = BTreeMap::from([("A".to_owned(), "new".to_owned())]);
        let raw = "{ \"A\": \"old\" }\r\n";
        fs::write(&paths.tokens_path, raw).unwrap();
        for external in [false, true] {
            let result = save_checked(
                &paths,
                &doc,
                &previous,
                &updated,
                TeamConfigDoc::load,
                || {
                    assert_eq!(
                        fs::read_to_string(&paths.config_path)?,
                        ORIGINAL.replace('4', "5")
                    );
                    assert_eq!(load_token_file(&paths.tokens_path)?.1, updated);
                    if external {
                        fs::write(&paths.config_path, "# newer")?;
                    }
                    bail!("restart failed")
                },
            );
            assert!(result.is_err());
            assert_eq!(fs::read_to_string(&paths.tokens_path).unwrap(), raw);
            assert_eq!(
                fs::read_to_string(&paths.config_path).unwrap(),
                if external { "# newer" } else { ORIGINAL }
            );
        }
    }
}
