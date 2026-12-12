use std::collections::BTreeMap;
use std::path::{Path, PathBuf};

use anyhow::{Context as _, anyhow, bail};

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
    pub extra_top_lines: Vec<String>,
    pub profiles: BTreeMap<String, ProfileDoc>,
}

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
    pub env: BTreeMap<String, String>,
    pub workspace: String,
    pub permission: String,
    pub start_timeout_seconds: Option<i64>,
    pub bridge_log: String,
    pub extra_lines: Vec<String>,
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
            env: BTreeMap::new(),
            workspace: String::new(),
            permission: "ask".to_owned(),
            start_timeout_seconds: None,
            bridge_log: String::new(),
            extra_lines: Vec::new(),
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
            bail!("请填写远程 Gateway URL");
        }
        if self.bridge.trim().is_empty() {
            let bridge = default_bridge.context("未找到本机 deerflow-acp，请填写 Bridge 路径")?;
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
            bail!("节点名称不能为空");
        }
        if name.contains(['=', '[', ']', '\n', '\r']) {
            bail!("节点名称不能包含 =、[、] 或换行符");
        }
        if !matches!(
            self.permission.trim(),
            "" | "ask" | "allow_always" | "deny"
        ) {
            bail!("权限策略必须为 ask / allow_always / deny 之一");
        }
        if self.is_remote() {
            let url = self.remote_url.trim();
            if !url.starts_with("http://")
                && !url.starts_with("https://")
                && !url.starts_with("ws://")
                && !url.starts_with("wss://")
            {
                bail!("远程节点地址 remote_url 必须以 http://、https://、ws:// 或 wss:// 开头");
            }
            if !self.token_env.trim().is_empty()
                && !self
                    .token_env
                    .trim()
                    .chars()
                    .all(|ch| ch.is_ascii_alphanumeric() || ch == '_')
            {
                bail!("token_env 只能包含字母、数字和下划线");
            }
        }
        Ok(())
    }
}

impl TeamConfigDoc {
    pub fn load(path: &Path) -> anyhow::Result<Self> {
        let text = std::fs::read_to_string(path)
            .with_context(|| format!("读取配置失败: {}", path.display()))?;
        Self::parse(&text)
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
        let mut doc = Self::default();
        let mut current_profile: Option<String> = None;

        for (line_idx, raw_line) in input.lines().enumerate() {
            let stripped = strip_toml_comment(raw_line).trim();
            if stripped.is_empty() {
                continue;
            }
            if stripped.starts_with('[') && stripped.ends_with(']') {
                let section = stripped[1..stripped.len() - 1].trim();
                if let Some(rest) = section.strip_prefix("profiles.") {
                    let name = unquote_toml_key(rest.trim())
                        .ok_or_else(|| anyhow!("第 {} 行节点标题格式无效: {stripped}", line_idx + 1))?;
                    doc.profiles
                        .entry(name.clone())
                        .or_insert_with(|| ProfileDoc {
                            name: name.clone(),
                            ..Default::default()
                        });
                    current_profile = Some(name);
                } else {
                    current_profile = None;
                    doc.extra_top_lines.push(stripped.to_owned());
                }
                continue;
            }

            let Some((key, value)) = split_key_value(stripped) else {
                if let Some(name) = current_profile.as_ref() {
                    if let Some(profile) = doc.profiles.get_mut(name) {
                        profile.extra_lines.push(stripped.to_owned());
                    }
                } else {
                    doc.extra_top_lines.push(stripped.to_owned());
                }
                continue;
            };

            if let Some(name) = current_profile.as_ref() {
                let profile = doc
                    .profiles
                    .entry(name.clone())
                    .or_insert_with(|| ProfileDoc {
                        name: name.clone(),
                        ..Default::default()
                    });
                apply_profile_kv(profile, key, value, stripped)?;
            } else {
                apply_top_kv(&mut doc, key, value, stripped)?;
            }
        }
        Ok(doc)
    }

    pub fn to_toml_string(&self) -> String {
        let mut out = String::new();
        out.push_str("# DeerFlow Agent Team configuration (managed by Waku Desktop)\n");
        if !self.database.trim().is_empty() {
            out.push_str(&format!("database = {}\n", quote_toml_string(&self.database)));
        }
        if let Some(max_active) = self.max_active {
            out.push_str(&format!("max_active = {max_active}\n"));
        }
        if !self.mcp_command.trim().is_empty() {
            out.push_str(&format!(
                "mcp_command = {}\n",
                quote_toml_string(&self.mcp_command)
            ));
        }
        if !self.mcp_listen.trim().is_empty() {
            out.push_str(&format!(
                "mcp_listen = {}\n",
                quote_toml_string(&self.mcp_listen)
            ));
        }
        if !self.mcp_url.trim().is_empty() {
            out.push_str(&format!("mcp_url = {}\n", quote_toml_string(&self.mcp_url)));
        }
        if let Some(drain) = self.drain_timeout_seconds {
            out.push_str(&format!("drain_timeout_seconds = {drain}\n"));
        }
        if let Some(retention) = self.history_retention_days {
            out.push_str(&format!("history_retention_days = {retention}\n"));
        }
        if let Some(handoff) = self.handoff_timeout_minutes {
            out.push_str(&format!("handoff_timeout_minutes = {handoff}\n"));
        }
        if !self.log.trim().is_empty() {
            out.push_str(&format!("log = {}\n", quote_toml_string(&self.log)));
        }
        for line in &self.extra_top_lines {
            out.push_str(line);
            out.push('\n');
        }

        for profile in self.profiles.values() {
            out.push('\n');
            out.push_str(&format!("[profiles.{}]\n", format_toml_key(&profile.name)));
            if !profile.description.trim().is_empty() {
                out.push_str(&format!(
                    "description = {}\n",
                    quote_toml_string(&profile.description)
                ));
            }
            if !profile.desktop_root.trim().is_empty() {
                out.push_str(&format!(
                    "desktop_root = {}\n",
                    quote_toml_string(&profile.desktop_root)
                ));
            }
            if let Some(max_active) = profile.max_active {
                out.push_str(&format!("max_active = {max_active}\n"));
            }
            if !profile.bridge.trim().is_empty() {
                out.push_str(&format!("bridge = {}\n", quote_toml_string(&profile.bridge)));
            }
            if !profile.remote_url.trim().is_empty() {
                out.push_str(&format!(
                    "remote_url = {}\n",
                    quote_toml_string(&profile.remote_url)
                ));
            }
            if !profile.token_env.trim().is_empty() {
                out.push_str(&format!(
                    "token_env = {}\n",
                    quote_toml_string(&profile.token_env)
                ));
            }
            if !profile.mcp_url.trim().is_empty() {
                out.push_str(&format!(
                    "mcp_url = {}\n",
                    quote_toml_string(&profile.mcp_url)
                ));
            }
            if !profile.config.trim().is_empty() {
                out.push_str(&format!("config = {}\n", quote_toml_string(&profile.config)));
            }
            if !profile.runtime_dir.trim().is_empty() {
                out.push_str(&format!(
                    "runtime_dir = {}\n",
                    quote_toml_string(&profile.runtime_dir)
                ));
            }
            if !profile.data_dir.trim().is_empty() {
                out.push_str(&format!(
                    "data_dir = {}\n",
                    quote_toml_string(&profile.data_dir)
                ));
            }
            if !profile.daemon.trim().is_empty() {
                out.push_str(&format!("daemon = {}\n", quote_toml_string(&profile.daemon)));
            }
            if !profile.args.is_empty() {
                let items = profile
                    .args
                    .iter()
                    .map(|item| quote_toml_string(item))
                    .collect::<Vec<_>>()
                    .join(", ");
                out.push_str(&format!("args = [{items}]\n"));
            }
            if !profile.env.is_empty() {
                let entries = profile
                    .env
                    .iter()
                    .map(|(k, v)| format!("{} = {}", format_toml_key(k), quote_toml_string(v)))
                    .collect::<Vec<_>>()
                    .join(", ");
                out.push_str(&format!("env = {{ {entries} }}\n"));
            }
            if !profile.workspace.trim().is_empty() {
                out.push_str(&format!(
                    "workspace = {}\n",
                    quote_toml_string(&profile.workspace)
                ));
            }
            if !profile.permission.trim().is_empty() {
                out.push_str(&format!(
                    "permission = {}\n",
                    quote_toml_string(&profile.permission)
                ));
            }
            if let Some(timeout) = profile.start_timeout_seconds {
                out.push_str(&format!("start_timeout_seconds = {timeout}\n"));
            }
            if !profile.bridge_log.trim().is_empty() {
                out.push_str(&format!(
                    "bridge_log = {}\n",
                    quote_toml_string(&profile.bridge_log)
                ));
            }
            for line in &profile.extra_lines {
                out.push_str(line);
                out.push('\n');
            }
        }
        out
    }
}

pub fn load_tokens(path: &Path) -> anyhow::Result<BTreeMap<String, String>> {
    if !path.is_file() {
        return Ok(BTreeMap::new());
    }
    let raw = std::fs::read_to_string(path)
        .with_context(|| format!("读取节点 Token 存储失败: {}", path.display()))?;
    if raw.trim().is_empty() {
        return Ok(BTreeMap::new());
    }
    serde_json::from_str(&raw)
        .with_context(|| format!("解析节点 Token 存储失败: {}", path.display()))
}

pub fn save_tokens(path: &Path, tokens: &BTreeMap<String, String>) -> anyhow::Result<()> {
    if let Some(parent) = path.parent() {
        std::fs::create_dir_all(parent)?;
    }
    let body = serde_json::to_string_pretty(tokens)?;
    std::fs::write(path, body)?;
    Ok(())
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

fn apply_top_kv(
    doc: &mut TeamConfigDoc,
    key: &str,
    value: &str,
    raw_line: &str,
) -> anyhow::Result<()> {
    match key {
        "database" => doc.database = parse_toml_string(value)?,
        "max_active" => doc.max_active = Some(value.trim().parse()?),
        "mcp_command" => doc.mcp_command = parse_toml_string(value)?,
        "mcp_listen" => doc.mcp_listen = parse_toml_string(value)?,
        "mcp_url" => doc.mcp_url = parse_toml_string(value)?,
        "drain_timeout_seconds" => doc.drain_timeout_seconds = Some(value.trim().parse()?),
        "history_retention_days" => doc.history_retention_days = Some(value.trim().parse()?),
        "handoff_timeout_minutes" => doc.handoff_timeout_minutes = Some(value.trim().parse()?),
        "log" => doc.log = parse_toml_string(value)?,
        _ => doc.extra_top_lines.push(raw_line.to_owned()),
    }
    Ok(())
}

fn apply_profile_kv(
    profile: &mut ProfileDoc,
    key: &str,
    value: &str,
    raw_line: &str,
) -> anyhow::Result<()> {
    match key {
        "description" => profile.description = parse_toml_string(value)?,
        "desktop_root" => profile.desktop_root = parse_toml_string(value)?,
        "max_active" => profile.max_active = Some(value.trim().parse()?),
        "bridge" => profile.bridge = parse_toml_string(value)?,
        "remote_url" => profile.remote_url = parse_toml_string(value)?,
        "token_env" => profile.token_env = parse_toml_string(value)?,
        "mcp_url" => profile.mcp_url = parse_toml_string(value)?,
        "config" => profile.config = parse_toml_string(value)?,
        "runtime_dir" => profile.runtime_dir = parse_toml_string(value)?,
        "data_dir" => profile.data_dir = parse_toml_string(value)?,
        "daemon" => profile.daemon = parse_toml_string(value)?,
        "args" => profile.args = parse_toml_string_array(value)?,
        "env" => profile.env = parse_toml_inline_table(value)?,
        "workspace" => profile.workspace = parse_toml_string(value)?,
        "permission" => profile.permission = parse_toml_string(value)?,
        "start_timeout_seconds" => profile.start_timeout_seconds = Some(value.trim().parse()?),
        "bridge_log" => profile.bridge_log = parse_toml_string(value)?,
        _ => profile.extra_lines.push(raw_line.to_owned()),
    }
    Ok(())
}

fn strip_toml_comment(line: &str) -> &str {
    let mut in_double = false;
    let mut in_single = false;
    let mut escaped = false;
    for (idx, ch) in line.char_indices() {
        if in_double {
            if escaped {
                escaped = false;
            } else if ch == '\\' {
                escaped = true;
            } else if ch == '"' {
                in_double = false;
            }
            continue;
        }
        if in_single {
            if ch == '\'' {
                in_single = false;
            }
            continue;
        }
        match ch {
            '"' => in_double = true,
            '\'' => in_single = true,
            '#' => return &line[..idx],
            _ => {}
        }
    }
    line
}

fn split_key_value(line: &str) -> Option<(&str, &str)> {
    let eq = line.find('=')?;
    Some((line[..eq].trim(), line[eq + 1..].trim()))
}

fn unquote_toml_key(raw: &str) -> Option<String> {
    if raw.is_empty() {
        return None;
    }
    if raw.starts_with('"') || raw.starts_with('\'') {
        parse_toml_string(raw).ok()
    } else {
        Some(raw.to_owned())
    }
}

fn format_toml_key(key: &str) -> String {
    if key
        .chars()
        .all(|ch| ch.is_ascii_alphanumeric() || ch == '-' || ch == '_')
    {
        key.to_owned()
    } else {
        quote_toml_string(key)
    }
}

fn quote_toml_string(raw: &str) -> String {
    let escaped = raw
        .replace('\\', "\\\\")
        .replace('"', "\\\"")
        .replace('\n', "\\n")
        .replace('\r', "\\r")
        .replace('\t', "\\t");
    format!("\"{escaped}\"")
}

fn parse_toml_string(raw: &str) -> anyhow::Result<String> {
    let trimmed = raw.trim();
    if let Some(inner) = trimmed.strip_prefix('\'').and_then(|s| s.strip_suffix('\'')) {
        return Ok(inner.to_owned());
    }
    let Some(inner) = trimmed.strip_prefix('"').and_then(|s| s.strip_suffix('"')) else {
        bail!("需要 TOML 字符串，收到: {trimmed}");
    };
    let mut out = String::with_capacity(inner.len());
    let mut chars = inner.chars();
    while let Some(ch) = chars.next() {
        if ch != '\\' {
            out.push(ch);
            continue;
        }
        match chars.next() {
            Some('\\') => out.push('\\'),
            Some('"') => out.push('"'),
            Some('n') => out.push('\n'),
            Some('r') => out.push('\r'),
            Some('t') => out.push('\t'),
            Some(other) => out.push(other),
            None => bail!("未闭合的转义字符"),
        }
    }
    Ok(out)
}

fn parse_toml_string_array(raw: &str) -> anyhow::Result<Vec<String>> {
    let trimmed = raw.trim();
    let inner = trimmed
        .strip_prefix('[')
        .and_then(|s| s.strip_suffix(']'))
        .ok_or_else(|| anyhow!("需要 TOML 数组: {trimmed}"))?;
    let mut items = Vec::new();
    for part in split_top_level_commas(inner) {
        let part = part.trim();
        if !part.is_empty() {
            items.push(parse_toml_string(part)?);
        }
    }
    Ok(items)
}

fn parse_toml_inline_table(raw: &str) -> anyhow::Result<BTreeMap<String, String>> {
    let trimmed = raw.trim();
    let inner = trimmed
        .strip_prefix('{')
        .and_then(|s| s.strip_suffix('}'))
        .ok_or_else(|| anyhow!("需要 TOML 内联表: {trimmed}"))?;
    let mut map = BTreeMap::new();
    for part in split_top_level_commas(inner) {
        let part = part.trim();
        if part.is_empty() {
            continue;
        }
        let (k, v) = split_key_value(part)
            .ok_or_else(|| anyhow!("TOML 内联表项无效: {part}"))?;
        let key = unquote_toml_key(k)
            .ok_or_else(|| anyhow!("TOML 键名无效: {k}"))?;
        map.insert(key, parse_toml_string(v)?);
    }
    Ok(map)
}

fn split_top_level_commas(input: &str) -> Vec<&str> {
    let mut parts = Vec::new();
    let mut start = 0;
    let mut in_double = false;
    let mut in_single = false;
    let mut escaped = false;
    for (idx, ch) in input.char_indices() {
        if in_double {
            if escaped {
                escaped = false;
            } else if ch == '\\' {
                escaped = true;
            } else if ch == '"' {
                in_double = false;
            }
            continue;
        }
        if in_single {
            if ch == '\'' {
                in_single = false;
            }
            continue;
        }
        match ch {
            '"' => in_double = true,
            '\'' => in_single = true,
            ',' => {
                parts.push(&input[start..idx]);
                start = idx + 1;
            }
            _ => {}
        }
    }
    if start <= input.len() {
        parts.push(&input[start..]);
    }
    parts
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
        profile.permission = "allow_always".into();
        profile
            .configure_remote("https://gentoo/acp", Some(default))
            .unwrap();
        profile.validate().unwrap();
        let saved = TeamConfigDoc::parse(&doc.to_toml_string()).unwrap();
        assert_eq!(
            saved.profiles["gentoo"].bridge,
            "D:/Custom Bridge/deerflow-acp.exe"
        );
        assert_eq!(saved.profiles["gentoo"].permission, "allow_always");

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
env = { HTTP_PROXY = "http://127.0.0.1:7890" }
permission = "allow_always"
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
        assert_eq!(gpu.env.get("HTTP_PROXY").map(String::as_str), Some("http://127.0.0.1:7890"));

        let serialized = parsed.to_toml_string();
        let reparsed = TeamConfigDoc::parse(&serialized).unwrap();
        assert_eq!(parsed, reparsed);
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
