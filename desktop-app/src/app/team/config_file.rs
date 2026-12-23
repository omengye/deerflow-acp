use std::collections::BTreeMap;
use std::path::{Path, PathBuf};
use std::sync::Arc;

use anyhow::{Context as _, anyhow, bail};
use toml_edit::{Array, DocumentMut, Item, Key, Table, TableLike, Value};

const MANAGED_HEADER: &str = "# DeerFlow Agent Team configuration (managed by Waku Desktop)\n";

#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct TeamConfigDoc {
    pub database: String,
    pub max_active: Option<i64>,
    pub mcp_command: String,
    pub mcp_listen: String,
    pub mcp_url: String,
    pub drain_timeout_seconds: Option<i64>,
    pub history_retention_days: Option<i64>,
    pub handoff_timeout_minutes: Option<i64>,
    pub log: String,
    pub profiles: BTreeMap<String, ProfileDoc>,
    /// The document this config was parsed from. Saving edits it in place so
    /// comments, formatting and keys the editor does not model survive.
    source: SourceDocument,
}

/// Wrapper that keeps the parsed document out of equality checks: two configs
/// are equal when their modeled values are equal, regardless of formatting.
#[derive(Clone, Debug, Default)]
struct SourceDocument {
    // Keep the actual bytes for conflict detection. Formatting a DocumentMut
    // normalizes line endings, so its rendering is not a file revision.
    original: Option<Arc<str>>,
    document: Arc<DocumentMut>,
}

impl PartialEq for SourceDocument {
    fn eq(&self, _: &Self) -> bool {
        true
    }
}

impl Eq for SourceDocument {}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ProfileDoc {
    pub name: String,
    pub description: String,
    pub desktop_root: String,
    pub max_active: Option<i64>,
    pub bridge: String,
    pub remote_url: String,
    pub token_env: String,
    pub mcp_url: String,
    pub config: String,
    pub runtime_dir: String,
    pub data_dir: String,
    pub daemon: String,
    pub args: Vec<String>,
    /// `KEY=VALUE` entries, matching agent-team's `env = ["KEY=VALUE"]`.
    pub env: Vec<String>,
    pub workspace: String,
    pub permission: String,
    pub start_timeout_seconds: Option<i64>,
    pub bridge_log: String,
}

impl Default for ProfileDoc {
    fn default() -> Self {
        Self {
            name: String::new(),
            description: String::new(),
            desktop_root: String::new(),
            max_active: None,
            bridge: String::new(),
            remote_url: String::new(),
            token_env: String::new(),
            mcp_url: String::new(),
            config: String::new(),
            runtime_dir: String::new(),
            data_dir: String::new(),
            daemon: String::new(),
            args: Vec::new(),
            env: Vec::new(),
            workspace: String::new(),
            permission: "ask".to_owned(),
            start_timeout_seconds: None,
            bridge_log: String::new(),
        }
    }
}

impl ProfileDoc {
    pub fn is_remote(&self) -> bool {
        !self.remote_url.trim().is_empty()
    }

    pub fn configure_remote(
        &mut self,
        url: &str,
        default_bridge: Option<&Path>,
    ) -> anyhow::Result<()> {
        if url.trim().is_empty() {
            bail!(crate::i18n::label("deerflow.team.gateway_required"));
        }
        if self.bridge.trim().is_empty() {
            let bridge =
                default_bridge.context(crate::i18n::label("deerflow.team.bridge_required"))?;
            self.bridge = bridge.to_string_lossy().replace('\\', "/");
        }
        if !self.is_remote() {
            self.workspace.clear();
        }
        self.remote_url = url.trim().to_owned();
        self.desktop_root.clear();
        self.config.clear();
        self.daemon.clear();
        self.runtime_dir.clear();
        self.data_dir.clear();
        Ok(())
    }

    pub fn validate(&self) -> anyhow::Result<()> {
        let name = self.name.trim();
        if name.is_empty() {
            bail!(crate::i18n::label("deerflow.team.node_required"));
        }
        // Match the coordinator's profileName rule before leaving the form.
        if name.len() > 64
            || !name.as_bytes()[0].is_ascii_alphanumeric()
            || !name
                .bytes()
                .all(|c| c.is_ascii_alphanumeric() || matches!(c, b'.' | b'_' | b'-'))
        {
            bail!(crate::i18n::label("deerflow.team.node_invalid"));
        }
        if !matches!(
            self.permission.trim(),
            "" | "ask" | "auto" | "full_access" | "deny"
        ) {
            bail!(crate::i18n::label("deerflow.team.policy_invalid"));
        }
        if self.is_remote() {
            let url = self.remote_url.trim();
            if url.contains([' ', '\t', '\r', '\n', '\0', '#'])
                || !url
                    .split_once("://")
                    .is_some_and(|(_, rest)| !rest.starts_with('/'))
                || !url::Url::parse(url).is_ok_and(|parsed| {
                    matches!(parsed.scheme(), "http" | "https")
                        && parsed.has_host()
                        && parsed.username().is_empty()
                        && parsed.password().is_none()
                })
            {
                bail!(crate::i18n::label("deerflow.team.url_invalid"));
            }
            if !self.token_env.trim().is_empty()
                && !self
                    .token_env
                    .trim()
                    .chars()
                    .all(|ch| ch.is_ascii_alphanumeric() || ch == '_')
            {
                bail!(crate::i18n::label("deerflow.team.env_invalid"));
            }
        }
        Ok(())
    }
}

impl TeamConfigDoc {
    pub fn load(path: &Path) -> anyhow::Result<Self> {
        let text = std::fs::read_to_string(path)
            .with_context(|| tr!("deerflow.team.read_config", path = path.display()))?;
        Self::parse(&text).with_context(|| tr!("deerflow.team.parse_config", path = path.display()))
    }

    /// Loads the config for editing. A missing file is an empty config, but an
    /// unreadable or unparsable file is an error: editing a blank stand-in and
    /// saving it would overwrite the user's real configuration.
    pub fn load_for_editor(path: &Path) -> anyhow::Result<Self> {
        match std::fs::metadata(path) {
            Err(err) if err.kind() == std::io::ErrorKind::NotFound => Ok(Self::default()),
            _ => Self::load(path),
        }
    }

    /// Resolves the database path using the same rules as `agent-team`'s `Config.normalize()`.
    pub fn resolved_database_path(&self, config_path: &Path, fallback: &Path) -> PathBuf {
        let raw = self.database.trim();
        let base_dir = config_path.parent();
        if raw.is_empty() {
            if config_path.is_file()
                && let Some(dir) = base_dir
            {
                return dir.join("data").join("agent-team.sqlite3");
            }
            return fallback.to_path_buf();
        }
        let candidate = PathBuf::from(raw);
        if candidate.is_absolute() {
            candidate
        } else if let Some(dir) = base_dir {
            dir.join(candidate)
        } else {
            candidate
        }
    }

    pub fn parse(input: &str) -> anyhow::Result<Self> {
        let source: DocumentMut = input
            .parse()
            .map_err(|err| anyhow!(tr!("deerflow.team.toml_invalid", err = err)))?;
        let top = source.as_table();
        let mut doc = Self {
            database: read_string(top, "database")?,
            max_active: read_int(top, "max_active")?,
            mcp_command: read_string(top, "mcp_command")?,
            mcp_listen: read_string(top, "mcp_listen")?,
            mcp_url: read_string(top, "mcp_url")?,
            drain_timeout_seconds: read_int(top, "drain_timeout_seconds")?,
            history_retention_days: read_int(top, "history_retention_days")?,
            handoff_timeout_minutes: read_int(top, "handoff_timeout_minutes")?,
            log: read_string(top, "log")?,
            profiles: BTreeMap::new(),
            source: SourceDocument::default(),
        };
        if let Some(item) = top.get("profiles") {
            let profiles = item
                .as_table_like()
                .ok_or_else(|| anyhow!(crate::i18n::label("deerflow.team.profiles_table")))?;
            for (name, item) in profiles.iter() {
                let table = item
                    .as_table_like()
                    .ok_or_else(|| anyhow!(tr!("deerflow.team.node_table", name = name)))?;
                let profile = parse_profile(name, table)
                    .with_context(|| tr!("deerflow.team.node_config", name = name))?;
                doc.profiles.insert(name.to_owned(), profile);
            }
        }
        doc.source = SourceDocument {
            original: Some(Arc::from(input)),
            document: Arc::new(source),
        };
        Ok(doc)
    }

    pub(super) fn original_text(&self) -> Option<&str> {
        self.source.original.as_deref()
    }

    /// Move the existing TOML table on rename, including its position, comments
    /// and fields that have no controls in the settings page.
    pub(super) fn put_profile(
        &mut self,
        previous: Option<&str>,
        profile: ProfileDoc,
    ) -> anyhow::Result<()> {
        profile.validate()?;
        let name = profile.name.as_str();
        if previous != Some(name) && self.profiles.contains_key(name) {
            bail!(tr!("deerflow.team.node_duplicate", name = name));
        }
        if let Some(old) = previous.filter(|old| *old != name) {
            self.profiles.remove(old);
            let top = Arc::make_mut(&mut self.source.document).as_table_mut();
            if let Some(profiles) = top.get_mut("profiles").and_then(Item::as_table_like_mut)
                && let Some(key) = profiles.key(old)
            {
                let renamed = Key::new(name)
                    .with_leaf_decor(key.leaf_decor().clone())
                    .with_dotted_decor(key.dotted_decor().clone());
                if let Some(item) = profiles.remove(old) {
                    // A deleted profile may still be in the source document.
                    profiles.remove(name);
                    profiles.entry_format(&renamed).or_insert(item);
                }
            }
        }
        self.profiles.insert(profile.name.clone(), profile);
        Ok(())
    }

    /// Serializes the config. When it was parsed from a file, only the modeled
    /// keys that changed are rewritten; everything else is kept verbatim.
    pub fn to_toml_string(&self) -> String {
        let mut document = (*self.source.document).clone();
        let top = document.as_table_mut();
        set_string(top, "database", &self.database);
        set_int(top, "max_active", self.max_active);
        set_string(top, "mcp_command", &self.mcp_command);
        set_string(top, "mcp_listen", &self.mcp_listen);
        set_string(top, "mcp_url", &self.mcp_url);
        set_int(top, "drain_timeout_seconds", self.drain_timeout_seconds);
        set_int(top, "history_retention_days", self.history_retention_days);
        set_int(top, "handoff_timeout_minutes", self.handoff_timeout_minutes);
        set_string(top, "log", &self.log);

        if !self.profiles.is_empty() || top.contains_key("profiles") {
            let profiles = top
                .entry("profiles")
                .or_insert_with(|| {
                    let mut table = Table::new();
                    table.set_implicit(true);
                    Item::Table(table)
                })
                .as_table_like_mut()
                .expect("profiles was validated as a table when parsed");
            let stale: Vec<String> = profiles
                .iter()
                .map(|(name, _)| name.to_owned())
                .filter(|name| !self.profiles.contains_key(name))
                .collect();
            for name in stale {
                profiles.remove(&name);
            }
            for (name, profile) in &self.profiles {
                if !profiles.get(name).is_some_and(Item::is_table_like) {
                    profiles.insert(name, Item::Table(Table::new()));
                }
                let table = profiles
                    .get_mut(name)
                    .and_then(Item::as_table_like_mut)
                    .expect("profile table was just ensured");
                write_profile(table, profile);
            }
        }

        let mut body = document.to_string();
        let Some(original) = self.original_text() else {
            return format!("{MANAGED_HEADER}{body}");
        };
        if !original.ends_with('\n') && body.ends_with('\n') {
            body.pop();
        }
        if original.starts_with('\u{feff}') && !body.starts_with('\u{feff}') {
            body.insert(0, '\u{feff}');
        }
        if original
            .split_once('\n')
            .is_some_and(|(line, _)| line.ends_with('\r'))
        {
            body = body.replace("\r\n", "\n").replace('\n', "\r\n");
        }
        body
    }
}

fn parse_profile(name: &str, table: &dyn TableLike) -> anyhow::Result<ProfileDoc> {
    Ok(ProfileDoc {
        name: name.to_owned(),
        description: read_string(table, "description")?,
        desktop_root: read_string(table, "desktop_root")?,
        max_active: read_int(table, "max_active")?,
        bridge: read_string(table, "bridge")?,
        remote_url: read_string(table, "remote_url")?,
        token_env: read_string(table, "token_env")?,
        mcp_url: read_string(table, "mcp_url")?,
        config: read_string(table, "config")?,
        runtime_dir: read_string(table, "runtime_dir")?,
        data_dir: read_string(table, "data_dir")?,
        daemon: read_string(table, "daemon")?,
        args: read_string_array(table, "args")?,
        env: read_string_array(table, "env")?,
        workspace: read_string(table, "workspace")?,
        permission: match table.get("permission") {
            Some(_) => read_string(table, "permission")?,
            None => ProfileDoc::default().permission,
        },
        start_timeout_seconds: read_int(table, "start_timeout_seconds")?,
        bridge_log: read_string(table, "bridge_log")?,
    })
}

fn write_profile(table: &mut dyn TableLike, profile: &ProfileDoc) {
    set_string(table, "description", &profile.description);
    set_string(table, "desktop_root", &profile.desktop_root);
    set_int(table, "max_active", profile.max_active);
    set_string(table, "bridge", &profile.bridge);
    set_string(table, "remote_url", &profile.remote_url);
    set_string(table, "token_env", &profile.token_env);
    set_string(table, "mcp_url", &profile.mcp_url);
    set_string(table, "config", &profile.config);
    set_string(table, "runtime_dir", &profile.runtime_dir);
    set_string(table, "data_dir", &profile.data_dir);
    set_string(table, "daemon", &profile.daemon);
    set_string_array(table, "args", &profile.args);
    set_string_array(table, "env", &profile.env);
    set_string(table, "workspace", &profile.workspace);
    // agent-team treats an omitted permission as `ask`; don't add the key just
    // because the editor filled in that default.
    if profile.permission != "ask"
        || table
            .get("permission")
            .and_then(Item::as_str)
            .is_some_and(|p| !p.is_empty())
    {
        set_string(table, "permission", &profile.permission);
    }
    set_int(table, "start_timeout_seconds", profile.start_timeout_seconds);
    set_string(table, "bridge_log", &profile.bridge_log);
}

fn read_string(table: &dyn TableLike, key: &str) -> anyhow::Result<String> {
    match table.get(key) {
        None => Ok(String::new()),
        Some(item) => item
            .as_str()
            .map(str::to_owned)
            .ok_or_else(|| anyhow!(tr!("deerflow.team.string_required", key = key))),
    }
}

fn read_int(table: &dyn TableLike, key: &str) -> anyhow::Result<Option<i64>> {
    match table.get(key) {
        None => Ok(None),
        Some(item) => item
            .as_integer()
            .map(Some)
            .ok_or_else(|| anyhow!(tr!("deerflow.team.integer_required", key = key))),
    }
}

fn read_string_array(table: &dyn TableLike, key: &str) -> anyhow::Result<Vec<String>> {
    let Some(item) = table.get(key) else {
        return Ok(Vec::new());
    };
    let array = item
        .as_array()
        .ok_or_else(|| anyhow!(tr!("deerflow.team.array_required", key = key)))?;
    array
        .iter()
        .map(|value| {
            value
                .as_str()
                .map(str::to_owned)
                .ok_or_else(|| anyhow!(tr!("deerflow.team.array_required", key = key)))
        })
        .collect()
}

/// Replaces a value in place, keeping the key and the comments and whitespace
/// around both (comments above a key belong to the key's decor).
fn replace_value(table: &mut dyn TableLike, key: &str, mut value: Value) {
    if let Some(Item::Value(existing)) = table.get_mut(key) {
        *value.decor_mut() = existing.decor().clone();
        *existing = value;
    } else {
        table.insert(key, Item::Value(value));
    }
}

/// An explicit empty value can carry a comment. Only remove a key on an edit.
fn set_string(table: &mut dyn TableLike, key: &str, value: &str) {
    if table.get(key).and_then(Item::as_str) == Some(value) {
        return;
    }
    if value.is_empty() {
        table.remove(key);
    } else {
        replace_value(table, key, Value::from(value));
    }
}

fn set_int(table: &mut dyn TableLike, key: &str, value: Option<i64>) {
    match value {
        None => {
            table.remove(key);
        }
        Some(value) if table.get(key).and_then(Item::as_integer) != Some(value) => {
            replace_value(table, key, Value::from(value));
        }
        Some(_) => {}
    }
}

fn set_string_array(table: &mut dyn TableLike, key: &str, values: &[String]) {
    let unchanged = table.get(key).and_then(Item::as_array).is_some_and(|array| {
        array.len() == values.len()
            && array
                .iter()
                .zip(values)
                .all(|(current, wanted)| current.as_str() == Some(wanted.as_str()))
    });
    if unchanged {
        return;
    }
    if values.is_empty() {
        table.remove(key);
    } else {
        let array: Array = values.iter().map(String::as_str).collect();
        replace_value(table, key, Value::Array(array));
    }
}

pub fn load_tokens(path: &Path) -> anyhow::Result<BTreeMap<String, String>> {
    Ok(load_token_file(path)?.1)
}

pub(super) fn load_token_file(
    path: &Path,
) -> anyhow::Result<(Option<String>, BTreeMap<String, String>)> {
    let raw = match std::fs::read_to_string(path) {
        Ok(raw) => raw,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => return Ok((None, BTreeMap::new())),
        Err(err) => {
            return Err(err)
                .with_context(|| tr!("deerflow.team.read_tokens", path = path.display()));
        }
    };
    let tokens = if raw.trim().is_empty() {
        BTreeMap::new()
    } else {
        serde_json::from_str(&raw)
            .with_context(|| tr!("deerflow.team.parse_tokens", path = path.display()))?
    };
    Ok((Some(raw), tokens))
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum CommandShell {
    PowerShell,
    Bash,
}

/// Builds a copy-ready remote gateway startup command matching `bridge` + `go-harness` flags.
pub fn gateway_command_preview(
    remote_url: &str,
    token_env: &str,
    mcp_url: &str,
    shell: CommandShell,
) -> String {
    let bind_addr = extract_host_port(remote_url).unwrap_or_else(|| "0.0.0.0:8765".to_owned());
    let env_name = if token_env.trim().is_empty() {
        "TEAM_NODE_TOKEN"
    } else {
        token_env.trim()
    };
    let mcp_prefix = if mcp_url.trim().is_empty() {
        "http://127.0.0.1:19830/mcp"
    } else {
        mcp_url.trim()
    };
    let workspace = if shell == CommandShell::PowerShell {
        "D:\\workspace"
    } else {
        "/srv/workspace"
    };
    match shell {
        CommandShell::PowerShell => format!(
            "$env:{env_name}=\"<YOUR_TOKEN>\"\n\
             deerflow-acp --gateway \\\n  \
             --gateway-listen {bind_addr} \\\n  \
             --gateway-token-env {env_name} \\\n  \
             --gateway-workspace {workspace} \\\n  \
             --mcp-allow-url-prefix {mcp_prefix}"
        ),
        CommandShell::Bash => format!(
            "export {env_name}=\"<YOUR_TOKEN>\"\n\
             deerflow-acp --gateway \\\n  \
             --gateway-listen {bind_addr} \\\n  \
             --gateway-token-env {env_name} \\\n  \
             --gateway-workspace {workspace} \\\n  \
             --mcp-allow-url-prefix {mcp_prefix}"
        ),
    }
}

fn extract_host_port(url: &str) -> Option<String> {
    let trimmed = url.trim();
    let without_scheme = trimmed
        .strip_prefix("http://")
        .or_else(|| trimmed.strip_prefix("https://"))
        .or_else(|| trimmed.strip_prefix("ws://"))
        .or_else(|| trimmed.strip_prefix("wss://"))?;
    let authority = without_scheme.split('/').next()?.trim();
    if authority.is_empty() {
        return None;
    }
    if let Some((_, port)) = authority.rsplit_once(':') {
        Some(format!("0.0.0.0:{port}"))
    } else {
        Some("0.0.0.0:8765".to_owned())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn saving_remote_permissions_preserves_or_discovers_the_local_bridge() {
        let mut doc = TeamConfigDoc::parse(
            r#"[profiles.gentoo]
bridge = "D:/Custom Bridge/deerflow-acp.exe"
remote_url = "https://gentoo/acp"
permission = "ask"
"#,
        )
        .unwrap();
        let default = Path::new("D:/Desktop/deerflow-acp.exe");
        let profile = doc.profiles.get_mut("gentoo").unwrap();
        profile.permission = "full_access".into();
        profile
            .configure_remote("https://gentoo/acp", Some(default))
            .unwrap();
        profile.validate().unwrap();
        let saved = TeamConfigDoc::parse(&doc.to_toml_string()).unwrap();
        assert_eq!(
            saved.profiles["gentoo"].bridge,
            "D:/Custom Bridge/deerflow-acp.exe"
        );
        assert_eq!(saved.profiles["gentoo"].permission, "full_access");

        let mut new = ProfileDoc::default();
        assert!(new.configure_remote("https://gentoo/acp", None).is_err());
        new.configure_remote("https://gentoo/acp", Some(default))
            .unwrap();
        assert_eq!(new.bridge, "D:/Desktop/deerflow-acp.exe");
        assert!(new.configure_remote("", Some(default)).is_err());
    }

    #[test]
    fn roundtrip_toml_with_local_and_remote_profiles() {
        let input = r#"
# Header comment
database = "../user-data/agent-team/team.sqlite3"
max_active = 4
mcp_listen = "0.0.0.0:19830"
mcp_url = "http://192.168.1.10:19830/mcp"

[profiles.desktop]
description = "本地主节点"
desktop_root = ".."
workspace = "workspace"
permission = "ask"

[profiles."worker-gpu"]
description = "远程 GPU 节点"
remote_url = "http://192.168.1.50:8765"
token_env = "GPU_NODE_TOKEN"
mcp_url = "http://192.168.1.10:19830/mcp"
args = ["--mcp-allow-url-prefix", "http://192.168.1.10:19830/mcp"]
env = ["HTTP_PROXY=http://127.0.0.1:7890"]
permission = "full_access"
"#;

        let parsed = TeamConfigDoc::parse(input).unwrap();
        assert_eq!(parsed.max_active, Some(4));
        assert_eq!(parsed.mcp_listen, "0.0.0.0:19830");
        assert_eq!(parsed.mcp_url, "http://192.168.1.10:19830/mcp");
        assert!(parsed.profiles.contains_key("desktop"));
        let gpu = &parsed.profiles["worker-gpu"];
        assert_eq!(gpu.remote_url, "http://192.168.1.50:8765");
        assert_eq!(gpu.token_env, "GPU_NODE_TOKEN");
        assert_eq!(gpu.args, vec!["--mcp-allow-url-prefix", "http://192.168.1.10:19830/mcp"]);
        assert_eq!(gpu.env, vec!["HTTP_PROXY=http://127.0.0.1:7890"]);

        let serialized = parsed.to_toml_string();
        assert_eq!(serialized, input, "an unchanged config must be written back verbatim");
        let reparsed = TeamConfigDoc::parse(&serialized).unwrap();
        assert_eq!(parsed, reparsed);
    }

    #[test]
    fn accepts_valid_toml_the_old_line_parser_rejected() {
        let input = r#"max_active = 2

[profiles.local]
args = [
  "--flag",  # trailing comment
  "value",
]
env = [
  "A=1",
]
description = "caf\u00e9 ☕"
"#;
        let parsed = TeamConfigDoc::parse(input).unwrap();
        let local = &parsed.profiles["local"];
        assert_eq!(local.args, vec!["--flag", "value"]);
        assert_eq!(local.env, vec!["A=1"]);
        assert_eq!(local.description, "café ☕");
        assert_eq!(parsed.to_toml_string(), input);
    }

    #[test]
    fn editing_preserves_comments_unicode_and_unmodeled_content() {
        let input = r#"# Team config written by hand
database = "team.sqlite3" # keep this database

# Total execution slots across profiles.
max_active = 4

[profiles.a]
# Primary node
description = "café"
workspace = "ws" # shared workspace
permission = "ask"

[profiles.b]
description = "secondary"
"#;
        let mut doc = TeamConfigDoc::parse(input).unwrap();
        doc.max_active = Some(6);
        doc.profiles.get_mut("a").unwrap().workspace = "ws2".into();
        doc.profiles.remove("b");
        let mut added = ProfileDoc {
            name: "c".into(),
            description: "新节点".into(),
            ..Default::default()
        };
        added.workspace = "w".into();
        doc.profiles.insert("c".into(), added);

        let out = doc.to_toml_string();
        assert!(out.starts_with("# Team config written by hand\n"), "{out}");
        assert!(out.contains("database = \"team.sqlite3\" # keep this database"), "{out}");
        assert!(
            out.contains("\n\n# Total execution slots across profiles.\nmax_active = 6\n"),
            "{out}"
        );
        assert!(out.contains("# Primary node\ndescription = \"café\""), "{out}");
        assert!(out.contains("workspace = \"ws2\" # shared workspace"), "{out}");
        assert!(!out.contains("[profiles.b]"), "{out}");
        assert!(out.contains("[profiles.c]"), "{out}");
        assert!(!out.contains("u00e9"), "{out}");

        let reparsed = TeamConfigDoc::parse(&out).unwrap();
        assert_eq!(reparsed.database, "team.sqlite3");
        assert_eq!(reparsed.profiles["c"].description, "新节点");
        assert_eq!(reparsed.profiles["a"].workspace, "ws2");
        assert_eq!(reparsed.profiles.len(), 2);
    }

    #[test]
    fn preserve_empty_values_comments_and_windows_line_endings() {
        let input = concat!(
            "max_active = 4 # limit\r\n",
            "\r\n[profiles.a]\r\n",
            "description = '' # intentionally empty\r\n",
            "permission = \"\" # defaults to ask\r\n",
            "args = [\r\n  # no extra flags\r\n]\r\n",
            "env = [] # no overrides"
        );
        let mut doc = TeamConfigDoc::parse(input).unwrap();
        assert_eq!(doc.to_toml_string(), input);
        doc.profiles.get_mut("a").unwrap().permission = "ask".into();
        doc.max_active = Some(6);
        assert_eq!(doc.to_toml_string(), input.replace("4 #", "6 #"));
    }

    #[test]
    fn profile_rename_moves_the_original_table_without_rebuilding_it() {
        let input = concat!(
            "# first profile\n[profiles.a] # primary\n",
            "# preserve escapes\ndescription = \"caf\\u00e9\"\n",
            "args = [\n  '--debug', # flag\n]\n",
            "env = [] # keep me\n",
            "future_setting = true\n",
            "\n[profiles.b]\npermission = 'deny'\n",
        );
        let mut doc = TeamConfigDoc::parse(input).unwrap();
        let mut profile = doc.profiles["a"].clone();
        profile.name = "a.b".into();
        doc.put_profile(Some("a"), profile).unwrap();
        let out = doc.to_toml_string();
        assert_eq!(out, input.replace("[profiles.a]", "[profiles.\"a.b\"]"));
        assert_eq!(TeamConfigDoc::parse(&out).unwrap(), doc);
        assert_eq!(doc.original_text(), Some(input));
    }

    #[test]
    fn duplicate_profile_never_replaces_a_different_node() {
        let input = "[profiles.a]\npermission = 'ask'\n[profiles.b]\npermission = 'deny'\n";
        let mut doc = TeamConfigDoc::parse(input).unwrap();
        let mut collision = doc.profiles["a"].clone();
        collision.name = "b".into();
        assert!(doc.put_profile(Some("a"), collision.clone()).is_err());
        assert!(doc.put_profile(None, collision).is_err());
        assert_eq!(doc.to_toml_string(), input);
    }

    #[test]
    fn rejects_invalid_configs_instead_of_returning_an_empty_one() {
        assert!(TeamConfigDoc::parse("max_active = \"four\"").is_err());
        assert!(TeamConfigDoc::parse("[profiles.a]\nargs = \"--x\"").is_err());
        assert!(TeamConfigDoc::parse("[profiles.a\n").is_err());
    }

    #[test]
    fn load_for_editor_only_defaults_when_the_file_is_missing() {
        let dir = tempfile::tempdir().unwrap();
        let path = dir.path().join("agent-team.toml");
        assert_eq!(
            TeamConfigDoc::load_for_editor(&path).unwrap(),
            TeamConfigDoc::default()
        );
        std::fs::write(&path, "max_active = [\n").unwrap();
        assert!(TeamConfigDoc::load_for_editor(&path).is_err());
    }

    #[test]
    fn new_config_gets_the_managed_header() {
        let mut doc = TeamConfigDoc::default();
        doc.max_active = Some(4);
        doc.profiles.insert(
            "desktop".into(),
            ProfileDoc {
                name: "desktop".into(),
                ..Default::default()
            },
        );
        let out = doc.to_toml_string();
        assert!(out.starts_with(MANAGED_HEADER), "{out}");
        let reparsed = TeamConfigDoc::parse(&out).unwrap();
        assert_eq!(reparsed.max_active, Some(4));
        assert_eq!(reparsed.profiles["desktop"].permission, "ask");
    }

    #[test]
    fn generates_remote_gateway_command_preview() {
        let ps = gateway_command_preview(
            "http://192.168.1.50:8765",
            "GPU_TOKEN",
            "http://192.168.1.10:19830/mcp",
            CommandShell::PowerShell,
        );
        assert!(ps.contains("$env:GPU_TOKEN="));
        assert!(ps.contains("--gateway-listen 0.0.0.0:8765"));
        assert!(ps.contains("--mcp-allow-url-prefix http://192.168.1.10:19830/mcp"));

        let sh = gateway_command_preview(
            "https://gpu.internal:9443/acp",
            "",
            "",
            CommandShell::Bash,
        );
        assert!(sh.contains("export TEAM_NODE_TOKEN="));
        assert!(sh.contains("--gateway-listen 0.0.0.0:9443"));
    }

    #[test]
    fn resolves_database_path_matching_agent_team_rules() {
        let dir = tempfile::tempdir().unwrap();
        let cfg = dir.path().join("agent-team.toml");
        let fallback = dir.path().join("team.sqlite3");

        // Absolute database path stays unchanged.
        let abs = dir.path().join("custom.sqlite3");
        let doc = TeamConfigDoc {
            database: abs.to_string_lossy().into_owned(),
            ..Default::default()
        };
        assert_eq!(doc.resolved_database_path(&cfg, &fallback), abs);

        // Relative database path resolves against config directory.
        let rel_doc = TeamConfigDoc {
            database: "nested/team.db".into(),
            ..Default::default()
        };
        assert_eq!(
            rel_doc.resolved_database_path(&cfg, &fallback),
            dir.path().join("nested/team.db")
        );

        // Empty database without config file falls back to TeamPaths default.
        let empty = TeamConfigDoc::default();
        assert_eq!(empty.resolved_database_path(&cfg, &fallback), fallback);

        // Empty database when config file exists matches Go Config.normalize default.
        std::fs::write(&cfg, "max_active = 4\n").unwrap();
        assert_eq!(
            empty.resolved_database_path(&cfg, &fallback),
            dir.path().join("data").join("agent-team.sqlite3")
        );
    }
}
