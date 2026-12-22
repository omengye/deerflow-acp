use std::path::{Path, PathBuf};

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct TeamPaths {
    pub data_dir: PathBuf,
    pub config_path: PathBuf,
    pub tokens_path: PathBuf,
    pub default_workspace: PathBuf,
    pub database_path: PathBuf,
    pub template_config_path: Option<PathBuf>,
    pub agent_team_bin: Option<PathBuf>,
    pub deerflow_acp_bin: Option<PathBuf>,
    pub portable_root: Option<PathBuf>,
}

impl TeamPaths {
    pub fn presets_path(&self) -> PathBuf {
        self.data_dir.join("presets.json")
    }
    pub fn creation_path(&self) -> PathBuf {
        self.data_dir.join("pending-team.json")
    }
    pub fn discover() -> Self {
        let exe_dir = std::env::current_exe()
            .ok()
            .and_then(|exe| exe.parent().map(Path::to_path_buf));
        let cwd = std::env::current_dir().ok();
        Self::discover_from(exe_dir.as_deref(), cwd.as_deref())
    }

    pub fn discover_from(exe_dir: Option<&Path>, cwd: Option<&Path>) -> Self {
        let env_bin = std::env::var_os("AGENT_TEAM_BIN")
            .filter(|value| !value.is_empty())
            .map(PathBuf::from)
            .filter(|path| path.is_file());

        let env_acp_bin = std::env::var_os("DEERFLOW_ACP_BIN")
            .filter(|value| !value.is_empty())
            .map(PathBuf::from)
            .filter(|path| path.is_file());

        let portable_root = find_portable_root(exe_dir, cwd);

        let user_data_root = std::env::var_os("DEERFLOW_USER_DATA")
            .filter(|value| !value.is_empty())
            .map(PathBuf::from)
            .or_else(|| portable_root.as_ref().map(|root| root.join("user-data")))
            .or_else(|| find_repo_root(exe_dir, cwd).map(|repo| repo.join("user-data")))
            .or_else(|| exe_dir.map(|dir| dir.join("user-data")))
            .unwrap_or_else(|| std::env::temp_dir().join("deerflow-user-data"));

        let data_dir = user_data_root.join("agent-team");
        let config_path = std::env::var_os("AGENT_TEAM_CONFIG")
            .filter(|value| !value.is_empty())
            .map(PathBuf::from)
            .unwrap_or_else(|| data_dir.join("agent-team.toml"));
        let tokens_path = data_dir.join("tokens.json");
        let default_workspace = data_dir.join("workspace");
        let database_path = data_dir.join("team.sqlite3");

        let template_config_path = find_template_config(exe_dir, cwd, portable_root.as_deref());
        let agent_team_bin = env_bin.or_else(|| find_binary(exe_dir, cwd, "agent-team"));
        let deerflow_acp_bin = env_acp_bin.or_else(|| find_binary(exe_dir, cwd, "deerflow-acp"));

        Self {
            data_dir,
            config_path,
            tokens_path,
            default_workspace,
            database_path,
            template_config_path,
            agent_team_bin,
            deerflow_acp_bin,
            portable_root,
        }
    }

    /// Ensures `data_dir`, `default_workspace`, and an initial `agent-team.toml` exist.
    pub fn ensure_initialized(&self) -> anyhow::Result<()> {
        std::fs::create_dir_all(&self.data_dir)?;
        std::fs::create_dir_all(&self.default_workspace)?;
        if !self.config_path.try_exists()? {
            if let Some(parent) = self.config_path.parent() {
                std::fs::create_dir_all(parent)?;
            }
            // Another window may have initialized (or edited) the file since
            // try_exists. Publish a complete default without replacing it.
            let file =
                super::config_save::stage_file(&self.config_path, &self.initial_config_toml())?;
            if let Err(err) = file.persist_noclobber(&self.config_path)
                && err.error.kind() != std::io::ErrorKind::AlreadyExists
            {
                return Err(err.error.into());
            }
        }
        Ok(())
    }

    pub fn initial_config_toml(&self) -> String {
        let mut out = String::new();
        out.push_str("# DeerFlow Agent Team configuration (managed by Waku Desktop)\n");
        out.push_str(&format!(
            "database = {}\n",
            quote_toml_path(&self.database_path)
        ));
        out.push_str("max_active = 4\n");
        out.push_str("mcp_listen = \"127.0.0.1:19830\"\n\n");
        out.push_str("[profiles.desktop]\n");
        let description = toml_edit::Value::from(crate::i18n::label("deerflow.team.default_node"));
        out.push_str(&format!("description = {description}\n"));
        if let Some(root) = &self.portable_root {
            out.push_str(&format!("desktop_root = {}\n", quote_toml_path(root)));
        } else if let Some(acp) = &self.deerflow_acp_bin {
            out.push_str(&format!("bridge = {}\n", quote_toml_path(acp)));
        } else {
            out.push_str("bridge = \"deerflow-acp\"\n");
        }
        out.push_str(&format!(
            "workspace = {}\n",
            quote_toml_path(&self.default_workspace)
        ));
        out.push_str(&format!(
            "permission = \"{}\"\n",
            super::turn::DEFAULT_LOCAL_PERMISSION
        ));
        out
    }
}

fn quote_toml_path(path: &Path) -> String {
    let raw = path.to_string_lossy().replace('\\', "/");
    format!("\"{}\"", raw.replace('"', "\\\""))
}

fn exe_filename(stem: &str) -> String {
    if cfg!(windows) {
        format!("{stem}.exe")
    } else {
        stem.to_owned()
    }
}

fn find_portable_root(exe_dir: Option<&Path>, cwd: Option<&Path>) -> Option<PathBuf> {
    let candidates = exe_dir.into_iter().chain(cwd.into_iter());
    for start in candidates {
        for ancestor in start.ancestors().take(4) {
            if ancestor
                .join("resources")
                .join("agent-team-default.toml")
                .is_file()
                || ancestor.join("runtime-data.json").is_file()
            {
                return Some(ancestor.to_path_buf());
            }
        }
    }
    None
}

fn find_repo_root(exe_dir: Option<&Path>, cwd: Option<&Path>) -> Option<PathBuf> {
    let candidates = cwd.into_iter().chain(exe_dir.into_iter());
    for start in candidates {
        for ancestor in start.ancestors().take(6) {
            if ancestor.join("integrations").join("agent-team").is_dir() {
                return Some(ancestor.to_path_buf());
            }
        }
    }
    None
}

fn find_template_config(
    exe_dir: Option<&Path>,
    cwd: Option<&Path>,
    portable_root: Option<&Path>,
) -> Option<PathBuf> {
    if let Some(root) = portable_root {
        let p = root.join("resources").join("agent-team-default.toml");
        if p.is_file() {
            return Some(p);
        }
    }
    if let Some(repo) = find_repo_root(exe_dir, cwd) {
        let p = repo
            .join("integrations")
            .join("agent-team")
            .join("desktop-default.toml");
        if p.is_file() {
            return Some(p);
        }
    }
    None
}

fn find_binary(exe_dir: Option<&Path>, cwd: Option<&Path>, stem: &str) -> Option<PathBuf> {
    let file = exe_filename(stem);
    if let Some(dir) = exe_dir {
        for ancestor in dir.ancestors().take(4) {
            let direct = ancestor.join(&file);
            if direct.is_file() {
                return Some(direct);
            }
            let in_resources = ancestor.join("resources").join(&file);
            if in_resources.is_file() {
                return Some(in_resources);
            }
        }
    }
    if let Some(repo) = find_repo_root(exe_dir, cwd) {
        let candidates = match stem {
            "agent-team" => vec![
                repo.join("integrations").join("agent-team").join(&file),
                repo.join("integrations")
                    .join("agent-team")
                    .join("bin")
                    .join(&file),
            ],
            "deerflow-acp" => vec![
                repo.join("bridge")
                    .join("target")
                    .join("release")
                    .join(&file),
                repo.join("bridge").join("target").join("debug").join(&file),
            ],
            _ => vec![],
        };
        for candidate in candidates {
            if candidate.is_file() {
                return Some(candidate);
            }
        }
    }
    find_on_path(&file)
}

fn find_on_path(file: &str) -> Option<PathBuf> {
    let path_var = std::env::var_os("PATH")?;
    for dir in std::env::split_paths(&path_var) {
        let candidate = dir.join(file);
        if candidate.is_file() {
            return Some(candidate);
        }
    }
    None
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn discover_uses_portable_root_when_present() {
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path();
        std::fs::create_dir_all(root.join("resources")).unwrap();
        std::fs::write(
            root.join("resources").join("agent-team-default.toml"),
            "max_active = 4\n",
        )
        .unwrap();
        let bin = root.join(exe_filename("agent-team"));
        std::fs::write(&bin, b"stub").unwrap();

        let paths = TeamPaths::discover_from(Some(root), None);
        assert_eq!(paths.portable_root.as_deref(), Some(root));
        assert_eq!(
            paths.config_path,
            root.join("user-data")
                .join("agent-team")
                .join("agent-team.toml")
        );
        assert_eq!(paths.agent_team_bin.as_deref(), Some(bin.as_path()));
        assert!(paths.template_config_path.is_some());
    }

    #[test]
    fn ensure_initialized_writes_valid_default_toml() {
        let temp = tempfile::tempdir().unwrap();
        let root = temp.path();
        std::fs::create_dir_all(root.join("resources")).unwrap();
        std::fs::write(
            root.join("resources").join("agent-team-default.toml"),
            "max_active = 4\n",
        )
        .unwrap();
        let paths = TeamPaths::discover_from(Some(root), None);
        paths.ensure_initialized().unwrap();
        let written = std::fs::read_to_string(&paths.config_path).unwrap();
        assert!(written.contains("database = "));
        assert!(written.contains("mcp_listen = \"127.0.0.1:19830\""));
        assert!(written.contains("[profiles.desktop]"));
        assert!(written.contains("desktop_root = "));
        assert!(written.contains("permission = \"allow_always\""));
        let limited = written.replace("allow_always", "ask");
        std::fs::write(&paths.config_path, &limited).unwrap();
        paths.ensure_initialized().unwrap();
        assert_eq!(
            std::fs::read_to_string(&paths.config_path).unwrap(),
            limited
        );
    }
}
