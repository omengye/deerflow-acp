//! Host-side adapter for the Go DeerFlow configuration JSON service.
//! No YAML or credentials are interpreted by the GPUI client.

use std::collections::HashSet;
use std::io::{BufRead, BufReader, Read, Write};
use std::net::{IpAddr, SocketAddr, TcpStream};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, OnceLock};
use std::time::{Duration, Instant};

use agent_client_protocol::schema::v1::{
    EnvVariable, HttpHeader, McpServer, McpServerHttp, McpServerSse, McpServerStdio,
};
use anyhow::{Context, Result, anyhow, bail};
use parking_lot::Mutex;
use serde::{Deserialize, Serialize};
use serde_json::{Value, json};
use sha2::{Digest, Sha256};

const DEFAULT_CONFIG: &str = include_str!("../../../resources/deerflow/default-config.yaml");
const MAX_OUTPUT: u64 = 16 * 1024 * 1024;
const MAX_CLIENT_MCP_CONFIG: u64 = 1024 * 1024;
const REDACTED_VALUE: &str = "__DEERFLOW_REDACTED__";
static BOOTSTRAP: OnceLock<Mutex<()>> = OnceLock::new();

#[derive(Clone, Debug)]
struct Paths {
    root: PathBuf,
    user_data: PathBuf,
    data_dir: PathBuf,
    config: PathBuf,
    client_mcp_config: PathBuf,
    resources: PathBuf,
    config_cli: PathBuf,
    daemon: PathBuf,
    bridge: PathBuf,
    runtime: PathBuf,
}

/// An installation can contain more than one historical store. Selection is
/// explicit and portable; never move databases or guess from their timestamps.
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct DataDirectoryBinding {
    data_dir: PathBuf,
}

fn runtime_data_directory(user_data: &Path) -> Result<PathBuf> {
    let binding_path = user_data.join("config/runtime-data.json");
    let mut binding = std::fs::File::open(&binding_path);
    let missing = |err: &std::io::Error| err.kind() == std::io::ErrorKind::NotFound;
    if binding.as_ref().is_err_and(missing) {
        let canonical = user_data.join("config/go-harness-state");
        let legacy = user_data.join("data/go-harness/harness.db").is_file();
        if !legacy && !canonical.join("harness.db").is_file() {
            return Ok(canonical);
        }
        // First launch creates the canonical DB before publishing its binding
        // atomically. A concurrent status poll can see the DB in that gap.
        // Once a DB exists, only a fully validated binding may select it.
        let deadline = Instant::now() + Duration::from_millis(500);
        while !legacy && binding.as_ref().is_err_and(missing) && Instant::now() < deadline {
            std::thread::sleep(Duration::from_millis(20));
            binding = std::fs::File::open(&binding_path);
        }
        if binding.as_ref().is_err_and(missing) {
            bail!(
                "DeerFlow 数据目录绑定缺失，但历史数据库仍存在；为保护历史会话，已停止启动，请恢复 runtime-data.json"
            );
        }
    }
    let file = binding.context("无法读取 DeerFlow 数据目录绑定")?;
    let mut bytes = Vec::new();
    file.take(8193).read_to_end(&mut bytes)?;
    if bytes.len() > 8192 {
        bail!("DeerFlow 数据目录绑定超过大小限制");
    }
    let binding: DataDirectoryBinding =
        serde_json::from_slice(&bytes).context("DeerFlow 数据目录绑定格式无效")?;
    if binding.data_dir.as_os_str().is_empty()
        || binding
            .data_dir
            .components()
            .any(|part| !matches!(part, std::path::Component::Normal(_)))
    {
        bail!("DeerFlow 数据目录必须是 user-data 内的相对路径");
    }
    let data_dir = user_data.join(&binding.data_dir);
    if !data_dir.join("harness.db").is_file() {
        bail!(
            "绑定的 DeerFlow 数据库不存在：{}；为保护历史会话，已停止启动",
            data_dir.display()
        );
    }
    if !std::fs::canonicalize(&data_dir)?.starts_with(std::fs::canonicalize(user_data)?) {
        bail!("绑定的 DeerFlow 数据目录不能指向 user-data 之外");
    }
    for relative in ["config/go-harness-state", "data/go-harness"] {
        let other = user_data.join(relative);
        if other.join("harness.db").is_file()
            && std::fs::canonicalize(&other)? != std::fs::canonicalize(&data_dir)?
        {
            bail!(
                "发现第二份运行数据库；请先将非活动库归档到运行目录之外，再启动并使用归档恢复技能登记"
            );
        }
    }
    Ok(data_dir)
}

/// The profile authorizes the exact connection saved by the desktop user.
#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(untagged)]
enum ClientMcpServer {
    Stdio(StdioMcpServer),
    Remote(RemoteMcpServer),
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct StdioMcpServer {
    name: String,
    command: PathBuf,
    #[serde(default)]
    args: Vec<String>,
    #[serde(default)]
    env: Vec<McpNameValue>,
    #[serde(default, rename = "type", skip_serializing_if = "Option::is_none")]
    transport: Option<StdioTransport>,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(rename_all = "lowercase")]
enum StdioTransport {
    Stdio,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct RemoteMcpServer {
    name: String,
    #[serde(rename = "type")]
    transport: RemoteTransport,
    url: String,
    #[serde(default)]
    headers: Vec<McpNameValue>,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize, Serialize)]
#[serde(rename_all = "lowercase")]
enum RemoteTransport {
    Http,
    Sse,
}

#[derive(Clone, Debug, Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct McpNameValue {
    name: String,
    value: String,
}

fn mcp_config_revision(bytes: &[u8]) -> String {
    format!("{:x}", Sha256::digest(bytes))
}

fn read_client_mcp_config(path: &Path) -> Result<(Vec<ClientMcpServer>, String)> {
    let bytes = match std::fs::File::open(path) {
        Ok(file) => {
            let mut bytes = Vec::new();
            file.take(MAX_CLIENT_MCP_CONFIG + 1)
                .read_to_end(&mut bytes)?;
            if bytes.len() as u64 > MAX_CLIENT_MCP_CONFIG {
                bail!("桌面 MCP 服务器配置超过大小限制");
            }
            bytes
        }
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => {
            return Ok((vec![], String::new()));
        }
        Err(error) => return Err(error).context("无法读取桌面 MCP 服务器配置"),
    };
    let servers = serde_json::from_slice(&bytes)
        .map_err(|_| anyhow!("桌面 MCP 服务器配置不是有效的 JSON 数组"))?;
    Ok((servers, mcp_config_revision(&bytes)))
}

fn parse_client_mcp_config(
    value: &Value,
    previous: &[ClientMcpServer],
) -> Result<Vec<ClientMcpServer>> {
    let mut servers: Vec<ClientMcpServer> = serde_json::from_value(value.clone())
        .map_err(|_| anyhow!("会话 MCP 服务器字段结构无效，请检查传输类型及其对应字段"))?;
    restore_client_mcp_secrets(&mut servers, previous)?;
    validate_client_mcp_servers(&servers)?;
    Ok(servers)
}

fn validate_client_mcp_servers(servers: &[ClientMcpServer]) -> Result<()> {
    if servers.len() > 8 {
        bail!("会话 MCP 服务器最多配置 8 个");
    }
    let mut names = HashSet::new();
    for server in servers {
        let name = match server {
            ClientMcpServer::Stdio(s) => &s.name,
            ClientMcpServer::Remote(s) => &s.name,
        };
        if name.trim().is_empty()
            || name.len() > 128
            || name.chars().any(char::is_control)
            || !names.insert(name)
        {
            bail!("会话 MCP 服务器名称为空、重复或无效");
        }
        match server {
            ClientMcpServer::Remote(s) => s.validate()?,
            ClientMcpServer::Stdio(s) => s.validate()?,
        }
    }
    Ok(())
}

impl StdioMcpServer {
    fn validate(&self) -> Result<()> {
        if !self.command.is_absolute() {
            bail!(
                "会话 MCP 服务器 {} 的 command 必须是绝对文件路径",
                self.name
            );
        }
        if self.args.len() > 256
            || self.env.len() > 128
            || self
                .args
                .iter()
                .any(|arg| arg.len() > 64 * 1024 || arg.contains('\0'))
        {
            bail!("会话 MCP 服务器 {} 的参数超过限制", self.name);
        }
        let mut env_names = HashSet::new();
        for env in &self.env {
            let key = if cfg!(windows) {
                env.name.to_ascii_uppercase()
            } else {
                env.name.clone()
            };
            if env.name.is_empty()
                || env.name.len() > 256
                || env.name.contains(['=', '\0'])
                || env.value.len() > 64 * 1024
                || env.value.contains('\0')
                || !env_names.insert(key)
            {
                bail!("会话 MCP 服务器 {} 的环境变量名称或值无效", self.name);
            }
        }
        Ok(())
    }
}

impl RemoteMcpServer {
    fn validate(&self) -> Result<()> {
        let invalid_url = || {
            anyhow!(
                "会话 MCP 服务器 {} 需要不含用户信息或片段的 HTTP(S) 绝对地址",
                self.name
            )
        };
        let (scheme, remainder) = self.url.split_once("://").ok_or_else(invalid_url)?;
        let authority = remainder.split(['/', '?', '#']).next().unwrap_or_default();
        let parsed = url::Url::parse(&self.url).map_err(|_| invalid_url())?;
        if !matches!(scheme, "http" | "https")
            || !parsed.has_host()
            || authority.is_empty()
            || authority.contains('@')
            || parsed.fragment().is_some()
            || self.url.contains('\\')
            || self
                .url
                .chars()
                .any(|c| c.is_whitespace() || c.is_control())
        {
            return Err(invalid_url());
        }
        if self.headers.len() > 64 {
            bail!("会话 MCP 服务器 {} 最多配置 64 个请求头", self.name);
        }
        let mut names = HashSet::new();
        for entry in &self.headers {
            let name = entry.name.to_ascii_lowercase();
            if name.len() > 256
                || tungstenite::http::HeaderName::from_bytes(name.as_bytes()).is_err()
                || entry.value.len() > 64 * 1024
                || tungstenite::http::HeaderValue::from_bytes(entry.value.as_bytes()).is_err()
                || matches!(
                    name.as_str(),
                    "host"
                        | "content-length"
                        | "connection"
                        | "transfer-encoding"
                        | "upgrade"
                        | "mcp-session-id"
                        | "mcp-protocol-version"
                )
                || !names.insert(name)
            {
                bail!(
                    "会话 MCP 服务器 {} 的请求头重复、被协议保留或格式无效",
                    self.name
                );
            }
        }
        Ok(())
    }
}

fn redacted_client_mcp_config(servers: &[ClientMcpServer]) -> Result<Value> {
    let mut visible = servers.to_vec();
    for server in &mut visible {
        let values = match server {
            ClientMcpServer::Stdio(s) => &mut s.env,
            ClientMcpServer::Remote(s) => {
                if s.url.contains('?') {
                    s.url = REDACTED_VALUE.to_owned();
                }
                &mut s.headers
            }
        };
        for entry in values {
            if !entry.value.is_empty() {
                entry.value = REDACTED_VALUE.to_owned();
            }
        }
    }
    Ok(serde_json::to_value(visible)?)
}

fn restore_client_mcp_secrets(
    servers: &mut [ClientMcpServer],
    previous: &[ClientMcpServer],
) -> Result<()> {
    for server in servers {
        let (name, values, saved_values, header) = match server {
            ClientMcpServer::Stdio(s) => {
                let saved = previous.iter().find_map(|old| match old {
                    ClientMcpServer::Stdio(old)
                        if old.name == s.name && old.command == s.command && old.args == s.args =>
                    {
                        Some(old.env.as_slice())
                    }
                    _ => None,
                });
                (&s.name, &mut s.env, saved, false)
            }
            ClientMcpServer::Remote(s) => {
                let saved = previous.iter().find_map(|old| match old {
                    ClientMcpServer::Remote(old)
                        if old.name == s.name && old.transport == s.transport =>
                    {
                        Some(old)
                    }
                    _ => None,
                });
                if s.url == REDACTED_VALUE {
                    let old = saved.filter(|old| old.url.contains('?')).ok_or_else(|| {
                        anyhow!("会话 MCP 服务器 {} 的身份已变化，请重新输入地址", s.name)
                    })?;
                    s.url.clone_from(&old.url);
                }
                let saved = saved
                    .filter(|old| old.url == s.url)
                    .map(|old| old.headers.as_slice());
                (&s.name, &mut s.headers, saved, true)
            }
        };
        for entry in values
            .iter_mut()
            .filter(|entry| entry.value == REDACTED_VALUE)
        {
            let old = saved_values
                .unwrap_or_default()
                .iter()
                .find(|old| {
                    if header {
                        old.name.eq_ignore_ascii_case(&entry.name)
                    } else {
                        old.name == entry.name
                    }
                })
                .filter(|old| !old.value.is_empty())
                .ok_or_else(|| {
                    anyhow!(
                        "会话 MCP 服务器 {} 的连接或凭据名称已变化，请重新输入值",
                        name
                    )
                })?;
            entry.value.clone_from(&old.value);
        }
    }
    Ok(())
}

impl ClientMcpServer {
    fn into_acp(self) -> McpServer {
        match self {
            ClientMcpServer::Stdio(s) => {
                let env = s
                    .env
                    .into_iter()
                    .map(|entry| EnvVariable::new(entry.name, entry.value))
                    .collect();
                McpServer::Stdio(McpServerStdio::new(s.name, s.command).args(s.args).env(env))
            }
            ClientMcpServer::Remote(s) => {
                let headers = s
                    .headers
                    .into_iter()
                    .map(|entry| HttpHeader::new(entry.name, entry.value))
                    .collect();
                match s.transport {
                    RemoteTransport::Http => {
                        McpServer::Http(McpServerHttp::new(s.name, s.url).headers(headers))
                    }
                    RemoteTransport::Sse => {
                        McpServer::Sse(McpServerSse::new(s.name, s.url).headers(headers))
                    }
                }
            }
        }
    }
}

fn write_client_mcp_config(path: &Path, bytes: &[u8]) -> Result<()> {
    let parent = path
        .parent()
        .ok_or_else(|| anyhow!("桌面 MCP 服务器配置路径无效"))?;
    std::fs::create_dir_all(parent)?;
    let temporary = parent.join(format!(".client-mcp-servers-{}.tmp", uuid::Uuid::new_v4()));
    let result = (|| {
        let mut options = std::fs::OpenOptions::new();
        options.write(true).create_new(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            options.mode(0o600);
        }
        let mut file = options.open(&temporary)?;
        file.write_all(bytes)?;
        file.sync_all()?;
        std::fs::rename(&temporary, path)?;
        Ok::<_, std::io::Error>(())
    })();
    if result.is_err() {
        let _ = std::fs::remove_file(&temporary);
    }
    result.context("无法保存桌面 MCP 服务器配置")
}

fn mcp_bridge_arguments(policy: &Value) -> Result<Vec<String>> {
    let enabled = policy["enabled"]
        .as_bool()
        .ok_or_else(|| anyhow!("DeerFlow MCP host policy is missing its enabled flag"))?;
    if !enabled {
        return Ok(Vec::new());
    }
    let commands = policy["allowed_commands"]
        .as_array()
        .ok_or_else(|| anyhow!("DeerFlow MCP host policy has no command list"))?;
    if commands.is_empty() || commands.len() > 32 {
        bail!("DeerFlow MCP host policy requires 1..32 executable commands");
    }
    let mut arguments = Vec::with_capacity(commands.len() * 2);
    for command in commands {
        let path = command
            .as_str()
            .map(Path::new)
            .ok_or_else(|| anyhow!("DeerFlow MCP host policy contains a non-path command"))?;
        if !path.is_absolute() || !path.is_file() {
            bail!("DeerFlow MCP host policy requires an existing absolute executable path");
        }
        arguments.push("--mcp-allow-command".to_owned());
        arguments.push(path.to_string_lossy().into_owned());
    }
    Ok(arguments)
}

impl Paths {
    fn discover() -> Result<Self> {
        let root = waku_protocol::identity::portable_root();
        Self::from_root(root)
    }

    fn from_root(root: PathBuf) -> Result<Self> {
        let config_cli = root.join(if cfg!(windows) {
            "deerflow-config-go.exe"
        } else {
            "deerflow-config-go"
        });
        let daemon = root.join(if cfg!(windows) {
            "deerflow-acpd.exe"
        } else {
            "deerflow-acpd"
        });
        let bridge = waku_protocol::identity::bundled_acp_binary().unwrap_or_else(|| {
            root.join(if cfg!(windows) {
                "deerflow-acp.exe"
            } else {
                "deerflow-acp"
            })
        });
        let user_data = root.join("user-data");
        let runtime = user_data.join("runtime/acp-go");
        Ok(Self {
            data_dir: runtime_data_directory(&user_data)?,
            config: user_data.join("config/config.yaml"),
            client_mcp_config: user_data.join("config/client-mcp-servers.json"),
            resources: root.join("resources"),
            runtime,
            root,
            user_data,
            config_cli,
            daemon,
            bridge,
        })
    }

    fn bootstrap(&self) -> Result<()> {
        let _guard = BOOTSTRAP.get_or_init(|| Mutex::new(())).lock();
        if !self.config_cli.is_file() {
            bail!("找不到 DeerFlow Go 配置服务：{}", self.config_cli.display());
        }
        let template = self.resources.join("default-config.yaml");
        if !template.is_file() {
            std::fs::create_dir_all(&self.resources)?;
            // Create-new protects a package template provided by another launcher.
            match std::fs::OpenOptions::new()
                .write(true)
                .create_new(true)
                .open(&template)
            {
                Ok(mut file) => file.write_all(DEFAULT_CONFIG.as_bytes())?,
                Err(error) if error.kind() == std::io::ErrorKind::AlreadyExists => {}
                Err(error) => return Err(error.into()),
            }
        }
        if !self.config.is_file() {
            self.config_command("init", &Value::Null)?;
        }
        Ok(())
    }

    fn environment(&self) -> Vec<(String, String)> {
        let log_dir = self.user_data.join("logs");
        [
            ("DEER_FLOW_PORTABLE_ROOT", &self.root),
            ("DEER_FLOW_CONFIG_PATH", &self.config),
            ("DEER_FLOW_ACP_RUNTIME_DIR", &self.runtime),
            ("DEERFLOW_GO_DATA_DIR", &self.data_dir),
            ("DEERFLOW_GO_LOG_DIR", &log_dir),
        ]
        .into_iter()
        .map(|(key, value)| (key.into(), value.to_string_lossy().into_owned()))
        .collect()
    }

    fn backend_arguments(&self) -> Vec<String> {
        vec![
            "--daemon".into(),
            self.daemon.to_string_lossy().into_owned(),
        ]
    }

    fn host_agent_arguments(&self) -> Result<Vec<String>> {
        let policy = self.config_command("bridge-policy", &Value::Null)?;
        let mut args = mcp_bridge_arguments(&policy)?;
        if let Some(file) = policy["acp_agents_config"].as_str() {
            let expected = self.user_data.join("config/acp-agents.json");
            if Path::new(file) != expected || !expected.is_file() {
                bail!("外部 ACP 配置文件与当前桌面配置目录不匹配");
            }
            args.extend(["--acp-agents-config".to_owned(), file.to_owned()]);
        }
        Ok(args)
    }

    fn config_snapshot(&self) -> Result<Value> {
        let document = self.config_command("snapshot", &Value::Null)?;
        self.with_client_mcp_document(document)
    }

    fn with_client_mcp_document(&self, mut document: Value) -> Result<Value> {
        let (servers, revision) = read_client_mcp_config(&self.client_mcp_config)?;
        document["client_mcp_servers"] = redacted_client_mcp_config(&servers)?;
        document["client_mcp_servers_revision"] = json!(revision);
        Ok(document)
    }

    fn save_config_document(&self, operation: &str, input: &Value) -> Result<Value> {
        // Older Waku clients do not send the MCP fields. Preserve the sidecar
        // verbatim rather than interpreting their absence as a request to clear it.
        let has_servers = input.get("client_mcp_servers").is_some();
        let has_revision = input.get("client_mcp_servers_revision").is_some();
        if !has_servers && !has_revision && operation != "save-mcp" {
            let document = self.config_command(operation, input)?;
            return if operation == "validate" {
                Ok(document)
            } else {
                self.with_client_mcp_document(document)
            };
        }
        if !has_servers || !has_revision {
            bail!("桌面 MCP 服务器配置缺少列表或版本，请重新加载");
        }
        // Share the revision check and commit across desktop hosts using this profile.
        let _lock = if operation != "validate" {
            let lock = std::fs::OpenOptions::new().read(true).write(true).create(true)
                .truncate(false).open(self.client_mcp_config.with_extension("lock"))?;
            lock.lock()?;
            Some(lock)
        } else {
            None
        };
        let (previous, revision) = read_client_mcp_config(&self.client_mcp_config)?;
        if input["client_mcp_servers_revision"].as_str() != Some(revision.as_str()) {
            bail!("桌面 MCP 服务器配置已变化，请重新加载后保存");
        }
        let servers = parse_client_mcp_config(&input["client_mcp_servers"], &previous)?;
        for server in &servers {
            if let ClientMcpServer::Stdio(s) = server {
                let already_saved = previous.iter().any(|old|
                    matches!(old, ClientMcpServer::Stdio(old) if old.name == s.name && old.command == s.command)
                );
                if !already_saved && !s.command.is_file() {
                    bail!("会话 MCP 服务器 {} 的程序文件不存在", s.name);
                }
            }
        }
        let mut serialized = serde_json::to_vec_pretty(&servers)?;
        serialized.push(b'\n');
        if serialized.len() as u64 > MAX_CLIENT_MCP_CONFIG {
            bail!("桌面 MCP 服务器配置超过大小限制");
        }
        if operation == "save-mcp" {
            let saved = json!({
                "client_mcp_servers": redacted_client_mcp_config(&servers)?,
                "client_mcp_servers_revision": mcp_config_revision(&serialized),
            });
            write_client_mcp_config(&self.client_mcp_config, &serialized)?;
            return Ok(saved);
        }
        // Keep desktop MCP credentials out of the Go YAML configuration service.
        // Waku owns this separate file and sends the values only on ACP session setup.
        let mut config_input = input.clone();
        if let Some(object) = config_input.as_object_mut() {
            object.remove("client_mcp_servers");
            object.remove("client_mcp_servers_revision");
        }
        let document = self.config_command(operation, &config_input)?;
        if operation == "validate" {
            return Ok(document);
        }
        write_client_mcp_config(&self.client_mcp_config, &serialized)
            .context("主配置已保存，但桌面 MCP 服务器配置写入失败")?;
        self.with_client_mcp_document(document)
    }

    fn config_command(&self, operation: &str, input: &Value) -> Result<Value> {
        let mut command = hidden_command(&self.config_cli);
        command
            .arg("--config")
            .arg(&self.config)
            .arg("--user-data")
            .arg(&self.user_data)
            .arg("--resources")
            .arg(&self.resources)
            .arg(operation)
            .envs(self.environment());
        // A 20 MiB catalog encoded as base64 fits in 28 MiB, below the
        // daemon's 48 MiB frame limit. Other commands retain their usual cap.
        let stdout_limit = if operation == "download-models-dev" {
            28 << 20
        } else {
            MAX_OUTPUT
        };
        decode_envelope(&run(
            command,
            Some(input),
            Duration::from_secs(100),
            stdout_limit,
        )?)
    }

    fn bridge_command(&self, mode: &str, input: Option<&Value>) -> Result<String> {
        if !self.bridge.is_file() {
            bail!("找不到 ACP Bridge：{}", self.bridge.display());
        }
        let mcp_arguments = if mode == "--start-daemon" {
            self.verify_running_data_directory(false)?;
            self.host_agent_arguments()?
        } else {
            Vec::new()
        };
        let mut command = hidden_command(&self.bridge);
        command
            .arg(mode)
            .arg("--config")
            .arg(&self.config)
            .args(self.backend_arguments())
            .args(mcp_arguments)
            .arg("--runtime-dir")
            .arg(&self.runtime)
            .envs(self.environment());
        let output = run(command, input, bridge_command_timeout(mode), MAX_OUTPUT)?;
        if mode == "--start-daemon" {
            self.verify_running_data_directory(true)?;
        }
        Ok(output)
    }

    fn validate_runtime_data_directory(&self, envelope: &Value) -> Result<()> {
        let actual = envelope["runtime"]["data_dir"]
            .as_str()
            .filter(|path| !path.is_empty())
            .ok_or_else(|| anyhow!("DeerFlow 未返回正在使用的数据目录"))?;
        let expected_path = std::fs::canonicalize(&self.data_dir)?;
        let actual_path = std::fs::canonicalize(actual)?;
        let matches = if cfg!(windows) {
            expected_path
                .to_string_lossy()
                .eq_ignore_ascii_case(&actual_path.to_string_lossy())
        } else {
            expected_path == actual_path
        };
        if !matches {
            bail!(
                "DeerFlow 数据目录不一致：正在使用 {}，桌面绑定 {}。请核对历史数据库后重启服务",
                actual,
                self.data_dir.display()
            );
        }
        Ok(())
    }

    fn verify_running_data_directory(&self, required: bool) -> Result<()> {
        let output = self.bridge_command("--manage", Some(&json!({"operation":"daemon.status"})));
        let output = match output {
            Ok(output) => output,
            Err(_) if !required && self.bridge_command("--status", None).is_err() => return Ok(()),
            Err(error) => return Err(error),
        };
        let envelope: Value = serde_json::from_str(output.trim())?;
        if envelope["ok"] != true {
            bail!("无法确认 DeerFlow 正在使用的数据目录");
        }
        self.validate_runtime_data_directory(&envelope)
    }

    fn manage(&self, input: &Value) -> Result<Value> {
        decode_envelope(&self.bridge_command("--manage", Some(input))?)
    }

    fn direct_manage_envelope(&self, input: &Value) -> Result<Option<Value>> {
        const MAX_ENDPOINT_BYTES: usize = 16 * 1024;
        const MAX_REQUEST_BYTES: usize = 64 * 1024;
        const MAX_RESPONSE_BYTES: usize = 4 * 1024 * 1024;
        let endpoint_path = self.runtime.join("endpoint.json");
        let file = match std::fs::File::open(&endpoint_path) {
            Ok(file) => file,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(None),
            Err(error) => return Err(error).context("无法读取 DeerFlow 运行端点"),
        };
        let mut raw = Vec::new();
        file.take((MAX_ENDPOINT_BYTES + 1) as u64)
            .read_to_end(&mut raw)?;
        if raw.len() > MAX_ENDPOINT_BYTES {
            bail!("DeerFlow 运行端点文件超过大小限制");
        }
        let endpoint: DaemonEndpoint =
            serde_json::from_slice(&raw).context("DeerFlow 运行端点格式无效")?;
        let ip: IpAddr = match endpoint.host.as_str() {
            "127.0.0.1" => "127.0.0.1".parse()?,
            "::1" => "::1".parse()?,
            _ => bail!("DeerFlow 运行端点仅允许本机回环地址"),
        };
        if endpoint.port == 0
            || endpoint.token.len() < 32
            || endpoint.token.len() > 256
            || endpoint.token.chars().any(char::is_whitespace)
        {
            bail!("DeerFlow 运行端点参数无效");
        }
        if !endpoint.config_path.is_empty()
            && !same_local_path(Path::new(&endpoint.config_path), &self.config)
        {
            bail!("DeerFlow 运行配置路径不一致");
        }
        if !endpoint.data_dir.is_empty()
            && !same_local_path(Path::new(&endpoint.data_dir), &self.data_dir)
        {
            bail!("DeerFlow 运行数据目录不一致");
        }
        let mut request = input.clone();
        let Some(object) = request.as_object_mut() else {
            bail!("DeerFlow 管理请求必须是 JSON 对象");
        };
        if !endpoint.instance_id.is_empty() {
            if let Some(expected) = object.get("expected_instance_id")
                && expected.as_str() != Some(endpoint.instance_id.as_str())
            {
                bail!("daemon instance changed; no operation was sent");
            }
            object.insert(
                "expected_instance_id".into(),
                Value::String(endpoint.instance_id.clone()),
            );
        }
        let mut encoded = serde_json::to_vec(&request)?;
        if encoded.len() > MAX_REQUEST_BYTES {
            bail!("DeerFlow 管理请求超过 64 KiB 限制");
        }
        encoded.push(b'\n');

        let addr = SocketAddr::new(ip, endpoint.port);
        let mut stream = TcpStream::connect_timeout(&addr, Duration::from_secs(2))
            .context("无法连接本机 DeerFlow 后台服务")?;
        stream.set_read_timeout(Some(Duration::from_secs(15)))?;
        stream.set_write_timeout(Some(Duration::from_secs(15)))?;
        write!(stream, "DFACP/1 {} MANAGE\n", endpoint.token)?;
        stream.flush()?;

        let mut reader = BufReader::new(stream.try_clone()?);
        let handshake = read_bounded_line(&mut reader, 4096)?;
        if handshake != "OK" {
            bail!("DeerFlow 后台服务拒绝本地管理握手");
        }
        stream.write_all(&encoded)?;
        stream.flush()?;

        let response = read_bounded_line(&mut reader, MAX_RESPONSE_BYTES)?;
        let envelope: Value =
            serde_json::from_str(&response).context("DeerFlow 返回了无效 JSON")?;
        if !endpoint.instance_id.is_empty()
            && envelope["runtime"]["instance_id"].as_str() != Some(endpoint.instance_id.as_str())
        {
            bail!("management response came from a different daemon instance");
        }
        Ok(Some(validate_management_envelope(envelope)?))
    }

    fn manage_envelope(&self, input: &Value) -> Result<Value> {
        if let Some(envelope) = self.direct_manage_envelope(input)? {
            return Ok(envelope);
        }
        if matches!(
            input["operation"].as_str(),
            Some("schedule.desktop.poll" | "schedule.desktop.ack")
        ) {
            bail!("DeerFlow ACP daemon is not running");
        }
        let output = self.bridge_command("--manage", Some(input))?;
        let envelope: Value =
            serde_json::from_str(output.trim()).context("DeerFlow 返回了无效 JSON")?;
        validate_management_envelope(envelope)
    }

    fn live_status(&self) -> Value {
        match self.manage(&json!({"operation":"daemon.status"})) {
            Ok(mut value) => {
                value["running"] = json!(true);
                value
            }
            Err(error) => json!({"running":false,"status_error":error.to_string()}),
        }
    }
}

/// Called from provider workers before launching the ACP bridge. Development
/// must never attach to the unrelated API server's configuration or daemon.
pub fn launch_environment() -> Result<Vec<(String, String)>> {
    let paths = Paths::discover()?;
    paths.bootstrap()?;
    paths.verify_running_data_directory(false)?;
    Ok(paths.environment())
}

/// The bridge selects its own configuration and daemon before spawning it, so
/// env overrides alone are insufficient when using a bridge from another bundle.
pub fn launch_arguments() -> Result<Vec<String>> {
    let paths = Paths::discover()?;
    paths.bootstrap()?;
    let mut arguments = vec![
        "--config".into(),
        paths.config.to_string_lossy().into_owned(),
    ];
    arguments.extend(paths.backend_arguments());
    arguments.extend(paths.host_agent_arguments()?);
    arguments.extend([
        "--runtime-dir".into(),
        paths.runtime.to_string_lossy().into_owned(),
    ]);
    Ok(arguments)
}

/// Read one atomic desktop profile revision on the ACP worker, including removals.
pub(crate) fn client_mcp_servers() -> (Vec<McpServer>, String) {
    let path = waku_protocol::identity::portable_root().join("user-data/config/client-mcp-servers.json");
    read_client_mcp_config(&path).and_then(|(servers, revision)| {
        validate_client_mcp_servers(&servers)?;
        Ok((servers.into_iter().map(ClientMcpServer::into_acp).collect(), revision))
    }).unwrap_or_else(|error| {
        eprintln!("DeerFlow 会话 MCP 暂不可用：{error}");
        Default::default()
    })
}

#[derive(Default)]
struct ServiceState {
    applying: AtomicBool,
    starting: AtomicBool,
    pending_restart: AtomicBool,
    applied_generation: AtomicU64,
    cancel: AtomicBool,
    apply_error: Mutex<Option<String>>,
    // Serializes config writes against the final restart, not against polling.
    mutation: Mutex<()>,
}

#[derive(Clone, Default)]
pub struct DeerFlowService {
    state: Arc<ServiceState>,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum ApplyIntent {
    EnsureRunning,
    Restart,
}

impl DeerFlowService {
    pub fn shutdown(&self) {
        self.state.cancel.store(true, Ordering::Release);
    }

    pub fn request(&self, operation: &str, input: Value) -> Result<Value> {
        ensure_operation(operation)?;
        let paths = Paths::discover()?;
        if !matches!(
            operation,
            "check-readiness"
                | "list-provider-models"
                | "download-models-dev"
                | "search-status"
                | "search-select"
                | "search-configure"
        ) || (operation.starts_with("search-") || operation == "download-models-dev")
            && !paths.config.is_file()
        {
            paths.bootstrap()?;
        }
        match operation {
            "snapshot" => paths.config_snapshot(),
            "validate" => paths.save_config_document(operation, &input),
            "search-status" => paths
                .manage(&json!({"operation":"search.status"}))
                .or_else(|_| paths.config_command(operation, &input)),
            "test-model" | "test-network" | "test-acp-agent" | "check-readiness" | "search-select"
            | "search-configure" | "list-provider-models" | "download-models-dev" => {
                paths.config_command(operation, &input)
            }
            "save" | "save-and-apply" | "save-mcp" => {
                let _guard = self.state.mutation.lock();
                if operation == "save-mcp" {
                    return paths.save_config_document(operation, &input);
                }
                if self.state.applying.load(Ordering::Acquire)
                    && !self.state.starting.load(Ordering::Acquire)
                {
                    bail!("正在应用配置，请先等待或取消应用");
                }
                if operation == "save-and-apply" {
                    save_and_apply(
                        || paths.save_config_document("save", &input),
                        |document| {
                            self.apply_or_hot_reload(
                                &paths,
                                document["external_agents_effective_revision"].as_str(),
                            )
                        },
                    )
                } else {
                    paths.save_config_document("save", &input)
                }
            }
            "manage" => paths.manage(&input),
            "manage-envelope" => paths.manage_envelope(&input),
            "status" => Ok(self.status(&paths)),
            "apply" => {
                let _guard = self.state.mutation.lock();
                let expected_acp_revision = paths
                    .config_snapshot()
                    .ok()
                    .and_then(|doc| {
                        doc["external_agents_effective_revision"]
                            .as_str()
                            .map(str::to_owned)
                    });
                self.apply_or_hot_reload(&paths, expected_acp_revision.as_deref())
            }
            "cancel-apply" => {
                self.state.cancel.store(true, Ordering::Release);
                self.state.pending_restart.store(false, Ordering::Release);
                Ok(self.status(&paths))
            }
            "start" => {
                // Use the same background workflow so cold starts cannot time out the RPC.
                let _guard = self.state.mutation.lock();
                if paths.live_status()["running"] == true {
                    paths.verify_running_data_directory(true)?;
                    return Ok(self.status(&paths));
                }
                self.begin_apply(&paths, ApplyIntent::EnsureRunning)
            }
            "stop" => {
                let _guard = self.state.mutation.lock();
                if self.state.applying.load(Ordering::Acquire) {
                    bail!("请先取消正在进行的配置应用");
                }
                let value = paths.manage(&json!({"operation":"daemon.drain"}))?;
                if value["active_operations"].as_u64().unwrap_or(1) != 0 {
                    let _ = paths.manage(&json!({"operation":"daemon.resume"}));
                    bail!("仍有正在运行或排队的任务，请先停止任务再关闭服务");
                }
                if let Err(error) = paths.bridge_command("--stop-daemon", None) {
                    let _ = paths.manage(&json!({"operation":"daemon.resume"}));
                    return Err(error);
                }
                *self.state.apply_error.lock() = None;
                Ok(self.status(&paths))
            }
            _ => unreachable!("operation allowlist"),
        }
    }

    fn status(&self, paths: &Paths) -> Value {
        let mut value = paths.live_status();
        value["applying"] = json!(self.state.applying.load(Ordering::Acquire));
        value["starting"] = json!(self.state.starting.load(Ordering::Acquire));
        value["applied_generation"] = json!(self.state.applied_generation.load(Ordering::Acquire));
        value["apply_error"] = json!(*self.state.apply_error.lock());
        value["acp_backend"] = json!("go");
        value["config_path"] = json!(paths.config);
        value["user_data"] = json!(paths.user_data);
        value["diagnostics_directory"] = json!(paths.user_data.join("logs"));
        value
    }

    /// Caller holds mutation: the saved revision and scheduled restart cannot
    /// be interleaved with another config write.
    fn begin_apply(&self, paths: &Paths, intent: ApplyIntent) -> Result<Value> {
        if self.state.applying.swap(true, Ordering::AcqRel) {
            // An explicit apply must still run if it arrives during automatic startup.
            // Repeated apply requests during an ordinary restart are redundant.
            if intent == ApplyIntent::Restart && self.state.starting.load(Ordering::Acquire) {
                self.state.cancel.store(false, Ordering::Release);
                self.state.pending_restart.store(true, Ordering::Release);
            }
            return Ok(self.status(paths));
        }
        self.state
            .starting
            .store(intent == ApplyIntent::EnsureRunning, Ordering::Release);
        self.state.cancel.store(false, Ordering::Release);
        *self.state.apply_error.lock() = None;
        let service = self.clone();
        let worker_paths = paths.clone();
        if let Err(error) = std::thread::Builder::new()
            .name("deerflow-apply".into())
            .spawn(move || {
                let mut intent = intent;
                loop {
                    if let Err(error) = service.apply(&worker_paths, intent) {
                        let _ = worker_paths.manage(&json!({"operation":"daemon.resume"}));
                        *service.state.apply_error.lock() = Some(error.to_string());
                    }
                    // begin_apply is called under mutation. Holding it here makes
                    // checking the queued restart and clearing applying atomic
                    // with respect to the next explicit apply request.
                    let _guard = service.state.mutation.lock();
                    if intent == ApplyIntent::EnsureRunning
                        && service.state.pending_restart.swap(false, Ordering::AcqRel)
                    {
                        *service.state.apply_error.lock() = None;
                        service.state.starting.store(false, Ordering::Release);
                        intent = ApplyIntent::Restart;
                        continue;
                    }
                    service.state.starting.store(false, Ordering::Release);
                    service.state.applying.store(false, Ordering::Release);
                    break;
                }
            })
        {
            *self.state.apply_error.lock() = Some(error.to_string());
            self.state.starting.store(false, Ordering::Release);
            self.state.applying.store(false, Ordering::Release);
            return Err(error.into());
        }
        Ok(self.status(paths))
    }

    fn apply(&self, paths: &Paths, intent: ApplyIntent) -> Result<()> {
        if intent == ApplyIntent::EnsureRunning {
            if self.state.cancel.load(Ordering::Acquire) {
                return Ok(());
            }
            // The bridge's --start-daemon is idempotent. Another ACP client may
            // have started the service since request("start") checked status;
            // never drain or stop that process for a startup request.
            paths.bridge_command("--start-daemon", None)?;
            self.state.applied_generation.fetch_add(1, Ordering::AcqRel);
            return Ok(());
        }
        if paths.bridge_command("--status", None).is_ok() {
            paths.verify_running_data_directory(true)?;
            paths.manage(&json!({"operation":"daemon.drain"}))?;
            loop {
                if self.state.cancel.load(Ordering::Acquire) {
                    paths.manage(&json!({"operation":"daemon.resume"}))?;
                    return Ok(());
                }
                let live = paths.manage(&json!({"operation":"daemon.status"}))?;
                if live["active_operations"].as_u64() == Some(0) {
                    break;
                }
                std::thread::sleep(Duration::from_millis(500));
            }
            let _guard = self.state.mutation.lock();
            if self.state.cancel.load(Ordering::Acquire) {
                paths.manage(&json!({"operation":"daemon.resume"}))?;
                return Ok(());
            }
            paths.bridge_command("--stop-daemon", None)?;
        }
        if !self.state.cancel.load(Ordering::Acquire) {
            paths.bridge_command("--start-daemon", None)?;
            self.state.applied_generation.fetch_add(1, Ordering::AcqRel);
        }
        Ok(())
    }

    fn apply_or_hot_reload(
        &self,
        paths: &Paths,
        expected_acp_revision: Option<&str>,
    ) -> Result<Value> {
        if let Some(status) = self.try_reload_models(paths, expected_acp_revision)? {
            return Ok(status);
        }
        self.begin_apply(paths, ApplyIntent::Restart)
    }

    fn try_reload_models(
        &self,
        paths: &Paths,
        expected_acp_revision: Option<&str>,
    ) -> Result<Option<Value>> {
        if self.state.applying.load(Ordering::Acquire) {
            return Ok(None);
        }
        if paths.bridge_command("--status", None).is_err() {
            return Ok(None);
        }
        paths.verify_running_data_directory(true)?;
        let mut payload = json!({"operation": "models.reload"});
        if let Some(revision) = expected_acp_revision.filter(|s| !s.trim().is_empty()) {
            payload["expected_acp_agents_revision"] = json!(revision);
        }
        let envelope = paths.manage_envelope(&payload)?;
        if !classify_models_reload_envelope(&envelope)? {
            return Ok(None);
        }
        self.state.applied_generation.fetch_add(1, Ordering::AcqRel);
        *self.state.apply_error.lock() = None;
        let mut status = self.status(paths);
        status["hot_reloaded"] = json!(true);
        Ok(Some(status))
    }
}

fn classify_models_reload_envelope(envelope: &Value) -> Result<bool> {
    if envelope["ok"] == true {
        return Ok(true);
    }
    if matches!(
        envelope["code"].as_str(),
        Some("restart_required" | "unsupported_operation")
    ) {
        return Ok(false);
    }
    bail!(
        "{}",
        envelope["error"].as_str().unwrap_or("模型热更新失败")
    );
}

fn save_and_apply(
    save: impl FnOnce() -> Result<Value>,
    apply: impl FnOnce(&Value) -> Result<Value>,
) -> Result<Value> {
    let document = save()?;
    // A failed restart must never disguise a successful save. Return the new
    // revision so the user can retry application without resaving a stale draft.
    let status = apply(&document)
        .unwrap_or_else(|error| json!({"applying":false,"apply_error":error.to_string()}));
    Ok(json!({"document":document,"status":status}))
}

fn ensure_operation(operation: &str) -> Result<()> {
    if !matches!(
        operation,
        "snapshot"
            | "save"
            | "save-mcp"
            | "save-and-apply"
            | "validate"
            | "test-model"
            | "list-provider-models"
            | "download-models-dev"
            | "test-acp-agent"
            | "test-network"
            | "check-readiness"
            | "search-status"
            | "search-select"
            | "search-configure"
            | "manage"
            | "manage-envelope"
            | "status"
            | "start"
            | "stop"
            | "apply"
            | "cancel-apply"
    ) {
        bail!("不支持的 DeerFlow 操作：{operation}");
    }
    Ok(())
}

fn decode_envelope(output: &str) -> Result<Value> {
    let mut envelope: Value =
        serde_json::from_str(output.trim()).context("DeerFlow 返回了无效 JSON")?;
    if envelope["ok"] != true {
        bail!(
            "{}",
            envelope["error"].as_str().unwrap_or("DeerFlow 操作失败")
        );
    }
    envelope
        .get_mut("data")
        .map(Value::take)
        .ok_or_else(|| anyhow!("DeerFlow 响应缺少数据"))
}

// Preserve structured MANAGE errors for clients that must distinguish stale
// state from a transport failure with an unknown mutation outcome.
fn validate_management_envelope(envelope: Value) -> Result<Value> {
    match envelope["ok"].as_bool() {
        Some(true) if envelope.get("data").is_some() => Ok(envelope),
        Some(false)
            if envelope["code"].as_str().is_some() && envelope["error"].as_str().is_some() =>
        {
            Ok(envelope)
        }
        _ => bail!("DeerFlow 管理响应格式无效"),
    }
}

#[derive(Deserialize)]
struct DaemonEndpoint {
    host: String,
    port: u16,
    token: String,
    #[serde(default)]
    config_path: String,
    #[serde(default)]
    data_dir: String,
    #[serde(default)]
    instance_id: String,
}

fn same_local_path(left: &Path, right: &Path) -> bool {
    let left = std::fs::canonicalize(left).unwrap_or_else(|_| left.to_path_buf());
    let right = std::fs::canonicalize(right).unwrap_or_else(|_| right.to_path_buf());
    if cfg!(windows) {
        left.to_string_lossy()
            .eq_ignore_ascii_case(&right.to_string_lossy())
    } else {
        left == right
    }
}

fn read_bounded_line(reader: &mut impl BufRead, max_bytes: usize) -> Result<String> {
    let mut bytes = Vec::new();
    let mut limited = reader.take((max_bytes + 1) as u64);
    let read = limited.read_until(b'\n', &mut bytes)?;
    if read == 0 {
        bail!("DeerFlow 后台服务提前关闭了管理连接");
    }
    if bytes.len() > max_bytes {
        bail!("DeerFlow 管理响应超过大小限制");
    }
    while bytes
        .last()
        .is_some_and(|byte| *byte == b'\n' || *byte == b'\r')
    {
        bytes.pop();
    }
    String::from_utf8(bytes).context("DeerFlow 管理响应不是有效的 UTF-8")
}

fn bridge_command_timeout(mode: &str) -> Duration {
    let variable = match mode {
        "--start-daemon" => "DEER_FLOW_ACP_DAEMON_START_TIMEOUT_MS",
        "--stop-daemon" => "DEER_FLOW_ACP_DAEMON_STOP_TIMEOUT_MS",
        _ => return Duration::from_secs(30),
    };
    lifecycle_command_timeout(std::env::var(variable).ok().as_deref())
}

fn lifecycle_command_timeout(configured: Option<&str>) -> Duration {
    let timeout = configured
        .and_then(|value| value.parse::<u64>().ok())
        .map(Duration::from_millis)
        .unwrap_or(Duration::from_secs(120));
    // The bridge owns its lifecycle deadline and should report its own error.
    timeout.saturating_add(Duration::from_secs(10))
}

fn hidden_command(program: &Path) -> Command {
    let mut command = Command::new(program);
    #[cfg(windows)]
    {
        use std::os::windows::process::CommandExt;
        command.creation_flags(0x0800_0000);
    }
    command
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped());
    command
}

fn run(
    mut command: Command,
    input: Option<&Value>,
    timeout: Duration,
    stdout_limit: u64,
) -> Result<String> {
    let mut child = command.spawn().context("无法启动 DeerFlow 服务进程")?;
    let stdout = child.stdout.take().expect("piped stdout");
    let stderr = child.stderr.take().expect("piped stderr");
    let out = std::thread::spawn(move || {
        let mut bytes = Vec::new();
        stdout
            .take(stdout_limit + 1)
            .read_to_end(&mut bytes)
            .map(|_| bytes)
    });
    let err = std::thread::spawn(move || {
        let mut bytes = Vec::new();
        stderr
            .take(MAX_OUTPUT + 1)
            .read_to_end(&mut bytes)
            .map(|_| bytes)
    });
    if let Some(mut stdin) = child.stdin.take() {
        if let Some(input) = input {
            if let Err(error) = stdin.write_all(&serde_json::to_vec(input)?) {
                let _ = child.kill();
                let _ = child.wait();
                return Err(error.into());
            }
        }
    }
    let deadline = Instant::now() + timeout;
    let status = loop {
        if let Some(status) = child.try_wait()? {
            break status;
        }
        if Instant::now() >= deadline {
            let _ = child.kill();
            let _ = child.wait();
            bail!("DeerFlow 操作超时，请稍后重试");
        }
        std::thread::sleep(Duration::from_millis(25));
    };
    let output = out
        .join()
        .map_err(|_| anyhow!("读取 DeerFlow 输出失败"))??;
    let errors = err
        .join()
        .map_err(|_| anyhow!("读取 DeerFlow 错误输出失败"))??;
    if output.len() as u64 > stdout_limit || errors.len() as u64 > MAX_OUTPUT {
        bail!("DeerFlow 响应超过大小限制");
    }
    let output = String::from_utf8(output).context("DeerFlow 输出不是 UTF-8")?;
    if !status.success() {
        if let Ok(envelope) = serde_json::from_str::<Value>(&output) {
            if let Some(error) = envelope["error"].as_str() {
                bail!("{error}");
            }
        }
        let error = String::from_utf8_lossy(&errors);
        bail!(
            "{}",
            if error.trim().is_empty() {
                "DeerFlow 服务操作失败"
            } else {
                error.trim()
            }
        );
    }
    Ok(output)
}

#[cfg(test)]
mod tests {
    #[test]
    fn lifecycle_wait_allows_the_bridge_to_report_its_deadline() {
        use super::lifecycle_command_timeout;
        use std::time::Duration;
        assert_eq!(lifecycle_command_timeout(None), Duration::from_secs(130));
        assert_eq!(
            lifecycle_command_timeout(Some("invalid")),
            Duration::from_secs(130)
        );
        assert_eq!(
            lifecycle_command_timeout(Some("180000")),
            Duration::from_secs(190)
        );
        assert_eq!(
            lifecycle_command_timeout(Some("0")),
            Duration::from_secs(10)
        );
    }

    use super::*;
    #[test]
    fn desktop_mcp_save_authorizes_saved_launch_and_redacts_env() {
        let root =
            std::env::temp_dir().join(format!("deerflow-client-mcp-{}", uuid::Uuid::new_v4()));
        std::fs::create_dir_all(&root).unwrap();
        let executable = root.join(if cfg!(windows) {
            "server.exe"
        } else {
            "server"
        });
        std::fs::write(&executable, b"fixture").unwrap();
        let paths = Paths::from_root(root.clone()).unwrap();
        let path = &paths.client_mcp_config;
        std::fs::create_dir_all(path.parent().unwrap()).unwrap();
        let input = json!([{
            "name":"workspace", "type":"stdio", "command":executable,
            "args":["serve"], "env":[{"name":"MCP_TOKEN","value":"private-token"}]
        }]);
        let draft = json!({"client_mcp_servers":input, "client_mcp_servers_revision":""});
        let result = paths.save_config_document("save-mcp", &draft).unwrap();
        let (saved, revision) = read_client_mcp_config(path).unwrap();
        assert!(!revision.is_empty());
        assert_eq!(result["client_mcp_servers_revision"], revision);
        assert!(paths.save_config_document("save-mcp", &draft).is_err());
        assert!(!paths.config.exists());
        let visible = redacted_client_mcp_config(&saved).unwrap();
        assert_eq!(visible[0]["env"][0]["value"], REDACTED_VALUE);
        assert!(!visible.to_string().contains("private-token"));
        let edited = parse_client_mcp_config(&visible, &saved).unwrap();
        let mut retargeted = visible.clone();
        retargeted[0]["args"] = json!(["different"]);
        assert!(parse_client_mcp_config(&retargeted, &saved).is_err());
        let mut retargeted = visible.clone();
        retargeted[0]["command"] = json!(root.join("other-executable"));
        assert!(parse_client_mcp_config(&retargeted, &saved).is_err());
        let wire = serde_json::to_value(edited.into_iter().map(ClientMcpServer::into_acp).collect::<Vec<_>>()).unwrap();
        assert_eq!(wire[0]["name"], "workspace");
        assert_eq!(wire[0]["env"][0]["value"], "private-token");
        std::fs::remove_file(&executable).unwrap();
        validate_client_mcp_servers(&saved).unwrap();
        let mut unavailable = visible.clone();
        unavailable[0]["command"] = json!(root.join("not-installed"));
        assert!(paths.save_config_document("save-mcp", &json!({
            "client_mcp_servers": unavailable, "client_mcp_servers_revision": revision,
        })).is_err());
        paths.save_config_document("save-mcp", &json!({
            "client_mcp_servers": visible, "client_mcp_servers_revision": revision,
        })).unwrap();
        paths.save_config_document("save-mcp", &json!({"client_mcp_servers":[], "client_mcp_servers_revision":revision})).unwrap();
        assert!(read_client_mcp_config(path).unwrap().0.is_empty());
        std::fs::remove_dir_all(root).unwrap();
    }

    #[test]
    fn client_mcp_config_rejects_invalid_variants_and_headers_without_echoing_secrets() {
        for server in [
            json!({"type":"http","name":"remote","url":"https://example.invalid","command":"fixture-secret"}),
            json!({"name":"remote","url":"https://example.invalid"}),
            json!({"name":"local","command":"relative"}),
            json!({"type":"sse","name":"remote","url":"https://fixture-secret@example.invalid"}),
            json!({"type":"http","name":"remote","url":"file:///fixture-secret"}),
            json!({"type":"http","name":"remote","url":"https://example.invalid/#fixture-secret"}),
            json!({"type":"sse","name":"remote","url":"https://example.invalid","unknown":"fixture-secret"}),
            json!({"type":"http","name":"remote","url":"https://example.invalid","headers":[{"name":"X-Key","value":"1"},{"name":"x-key","value":"fixture-secret"}]}),
            json!({"type":"http","name":"remote","url":"https://example.invalid","headers":[{"name":"Host","value":"fixture-secret"}]}),
            json!({"type":"http","name":"remote","url":"https://example.invalid","headers":[{"name":"X-Key","value":"fixture-secret\r\nBad: yes"}]}),
        ] {
            let error = parse_client_mcp_config(&json!([server]), &[])
                .unwrap_err()
                .to_string();
            assert!(!error.contains("fixture-secret"));
        }
    }

    #[test]
    fn desktop_mcp_saves_remote_servers_and_binds_hidden_headers_to_the_exact_endpoint() {
        let root =
            std::env::temp_dir().join(format!("deerflow-remote-mcp-{}", uuid::Uuid::new_v4()));
        let paths = Paths::from_root(root.clone()).unwrap();
        std::fs::create_dir_all(paths.client_mcp_config.parent().unwrap()).unwrap();
        let servers = json!([
            {"name":"local","command":std::env::current_exe().unwrap()},
            {"name":"remote","type":"http","url":"https://example.invalid/mcp?tenant=fixture-query","headers":[{"name":"X-Key","value":"fixture-value"}]},
            {"name":"events","type":"sse","url":"https://example.invalid/events"}
        ]);
        let saved = paths
            .save_config_document(
                "save-mcp",
                &json!({
                    "client_mcp_servers":servers,"client_mcp_servers_revision":""
                }),
            )
            .unwrap();
        let mut visible = saved["client_mcp_servers"].clone();
        assert_eq!(visible[1]["url"], REDACTED_VALUE);
        assert_eq!(visible[1]["headers"][0]["value"], REDACTED_VALUE);
        assert!(!saved.to_string().contains("fixture-query"));
        assert!(!saved.to_string().contains("fixture-value"));
        assert_eq!(visible[2]["url"], servers[2]["url"]);
        visible[1]["headers"][0]["name"] = json!("x-key");
        let (stored, revision) = read_client_mcp_config(&paths.client_mcp_config).unwrap();
        let wire = parse_client_mcp_config(&visible, &stored)
            .unwrap()
            .into_iter()
            .map(|s| serde_json::to_value(s.into_acp()).unwrap())
            .collect::<Vec<_>>();
        assert_eq!(wire[1]["type"], "http");
        assert_eq!(wire[1]["url"], servers[1]["url"]);
        assert_eq!(wire[1]["headers"][0]["value"], "fixture-value");
        assert_eq!(wire[2]["type"], "sse");
        assert_eq!(wire[2]["headers"], json!([]));
        for (field, replacement) in [
            ("type", "sse"),
            ("name", "renamed"),
            ("url", "https://example.invalid/mcp?tenant=other"),
            ("url", "https://example.invalid/other"),
            ("url", "https://other.invalid/mcp"),
        ] {
            let mut changed = visible.clone();
            changed[1][field] = json!(replacement);
            assert!(parse_client_mcp_config(&changed, &stored).is_err());
        }
        visible[1]["headers"][0]["value"] = json!("fixture-rotated");
        let rotated = paths
            .save_config_document(
                "save-mcp",
                &json!({
                    "client_mcp_servers":visible,"client_mcp_servers_revision":revision
                }),
            )
            .unwrap();
        assert_ne!(rotated["client_mcp_servers_revision"], revision);
        std::fs::remove_dir_all(root).unwrap();
    }

    #[test]
    fn client_mcp_config_second_save_replaces_existing_file() {
        let root =
            std::env::temp_dir().join(format!("deerflow-client-mcp-save-{}", uuid::Uuid::new_v4()));
        let path = root.join("config/client-mcp-servers.json");
        write_client_mcp_config(&path, b"[]\n").unwrap();
        write_client_mcp_config(&path, b"[{\"name\":\"updated\"}]\n").unwrap();
        assert_eq!(std::fs::read(&path).unwrap(), b"[{\"name\":\"updated\"}]\n");
        std::fs::remove_dir_all(root).unwrap();
    }

    #[test]
    fn go_mcp_policy_passes_only_host_allowed_absolute_commands() {
        let root =
            std::env::temp_dir().join(format!("deerflow-mcp-policy-{}", uuid::Uuid::new_v4()));
        std::fs::create_dir_all(&root).unwrap();
        let executable = root.join(if cfg!(windows) { "mcp.exe" } else { "mcp" });
        std::fs::write(&executable, b"fixture").unwrap();
        let enabled = json!({"enabled":true,"allowed_commands":[executable.to_string_lossy()]});
        assert_eq!(
            mcp_bridge_arguments(&enabled).unwrap(),
            vec!["--mcp-allow-command", executable.to_str().unwrap()]
        );
        assert!(mcp_bridge_arguments(&json!({"enabled":true,"allowed_commands":[]})).is_err());
        assert!(
            mcp_bridge_arguments(&json!({"enabled":true,"allowed_commands":["relative-command"]}))
                .is_err()
        );
        assert!(
            mcp_bridge_arguments(
                &json!({"enabled":true,"allowed_commands":[root.join("missing")]})
            )
            .is_err()
        );
        assert!(
            mcp_bridge_arguments(&json!({"enabled":false,"allowed_commands":[executable]}))
                .unwrap()
                .is_empty()
        );
        std::fs::remove_dir_all(root).unwrap();
    }
    #[test]
    fn data_directory_binding_rejects_second_store_and_survives_archive() {
        let root =
            std::env::temp_dir().join(format!("deerflow-data-root-{}", uuid::Uuid::new_v4()));
        let user_data = root.join("user-data");
        for relative in ["config/go-harness-state", "data/go-harness"] {
            std::fs::create_dir_all(user_data.join(relative)).unwrap();
            std::fs::write(user_data.join(relative).join("harness.db"), relative).unwrap();
        }
        assert!(runtime_data_directory(&user_data).is_err());
        std::fs::write(
            user_data.join("config/runtime-data.json"),
            br#"{"data_dir":"config/go-harness-state"}"#,
        )
        .unwrap();
        assert!(runtime_data_directory(&user_data).is_err());
        std::fs::rename(
            user_data.join("data/go-harness/harness.db"),
            root.join("archived.db"),
        )
        .unwrap();
        // Independent discoveries model startup, config apply and a later restart.
        for _ in 0..3 {
            let paths = Paths::from_root(root.clone()).unwrap();
            assert_eq!(paths.data_dir, user_data.join("config/go-harness-state"));
            assert!(paths.environment().iter().any(|(key, value)| {
                key == "DEERFLOW_GO_DATA_DIR" && Path::new(value) == paths.data_dir
            }));
        }
        assert_eq!(
            std::fs::read_to_string(user_data.join("config/go-harness-state/harness.db")).unwrap(),
            "config/go-harness-state"
        );
        assert_eq!(
            std::fs::read_to_string(root.join("archived.db")).unwrap(),
            "data/go-harness"
        );
        std::fs::remove_dir_all(root).unwrap();
    }

    #[test]
    fn data_directory_binding_is_relative_to_the_portable_profile() {
        let root =
            std::env::temp_dir().join(format!("deerflow-data-move-{}", uuid::Uuid::new_v4()));
        let before = root.join("before");
        let after = root.join("after");
        std::fs::create_dir_all(before.join("config/go-harness-state")).unwrap();
        std::fs::write(
            before.join("config/go-harness-state/harness.db"),
            b"history",
        )
        .unwrap();
        std::fs::write(
            before.join("config/runtime-data.json"),
            br#"{"data_dir":"config/go-harness-state"}"#,
        )
        .unwrap();
        std::fs::rename(&before, &after).unwrap();
        assert_eq!(
            runtime_data_directory(&after).unwrap(),
            after.join("config/go-harness-state")
        );
        std::fs::remove_dir_all(root).unwrap();
    }

    #[test]
    fn invalid_or_missing_bound_database_never_falls_back_to_another_store() {
        let root =
            std::env::temp_dir().join(format!("deerflow-data-invalid-{}", uuid::Uuid::new_v4()));
        std::fs::create_dir_all(root.join("config")).unwrap();
        std::fs::create_dir_all(root.join("data/go-harness")).unwrap();
        std::fs::write(root.join("data/go-harness/harness.db"), b"other history").unwrap();
        for binding in [
            "not json",
            r#"{"data_dir":"config/missing"}"#,
            r#"{"data_dir":"../elsewhere"}"#,
            r#"{"data_dir":""}"#,
            r#"{"data_dir":"data/go-harness","unknown":true}"#,
        ] {
            std::fs::write(root.join("config/runtime-data.json"), binding).unwrap();
            assert!(runtime_data_directory(&root).is_err(), "{binding}");
        }
        std::fs::write(
            root.join("config/runtime-data.json"),
            serde_json::to_vec(&json!({"data_dir":root.join("data/go-harness")})).unwrap(),
        )
        .unwrap();
        assert!(runtime_data_directory(&root).is_err());
        std::fs::remove_dir_all(root).unwrap();
    }

    #[test]
    fn first_start_waits_for_the_binding_without_adopting_an_unbound_database() {
        let root = std::env::temp_dir().join(format!("deerflow-bind-{}", uuid::Uuid::new_v4()));
        let store = root.join("config/go-harness-state");
        std::fs::create_dir_all(&store).unwrap();
        std::fs::write(store.join("harness.db"), b"history").unwrap();
        let binding = root.join("config/runtime-data.json");
        let staged = root.join("config/new-binding");
        std::fs::write(&staged, br#"{"data_dir":"config/go-harness-state"}"#).unwrap();
        std::thread::scope(|scope| {
            scope.spawn(|| {
                std::thread::sleep(Duration::from_millis(40));
                std::fs::rename(&staged, &binding).unwrap();
            });
            assert_eq!(runtime_data_directory(&root).unwrap(), store);
        });
        std::fs::remove_file(&binding).unwrap();
        let err = runtime_data_directory(&root).unwrap_err();
        assert!(err.to_string().contains("runtime-data.json"));
        assert!(!binding.exists());
        assert_eq!(std::fs::read(store.join("harness.db")).unwrap(), b"history");
        std::fs::remove_dir_all(root).unwrap();
    }

    #[test]
    fn fresh_install_keeps_the_default_data_directory() {
        let root =
            std::env::temp_dir().join(format!("deerflow-data-fresh-{}", uuid::Uuid::new_v4()));
        assert_eq!(
            runtime_data_directory(&root).unwrap(),
            root.join("config/go-harness-state")
        );
        assert!(!root.exists());
    }

    #[test]
    fn live_backend_with_the_same_config_but_another_database_is_rejected() {
        let root =
            std::env::temp_dir().join(format!("deerflow-data-live-{}", uuid::Uuid::new_v4()));
        let paths = Paths::from_root(root.clone()).unwrap();
        std::fs::create_dir_all(&paths.data_dir).unwrap();
        let alternate = paths.user_data.join("data/go-harness");
        std::fs::create_dir_all(&alternate).unwrap();
        assert!(
            paths
                .validate_runtime_data_directory(&json!({
                    "runtime":{"config_path":paths.config,"data_dir":paths.data_dir}
                }))
                .is_ok()
        );
        let error = paths
            .validate_runtime_data_directory(&json!({
                "runtime":{"config_path":paths.config,"data_dir":alternate}
            }))
            .unwrap_err();
        assert!(error.to_string().contains("数据目录不一致"));
        assert!(
            paths
                .validate_runtime_data_directory(&json!({"runtime":{}}))
                .is_err()
        );
        std::fs::remove_dir_all(root).unwrap();
    }

    #[test]
    fn go_only_paths_use_the_bundled_config_cli_and_daemon() {
        let root = std::env::temp_dir().join(format!("deerflow-go-paths-{}", uuid::Uuid::new_v4()));
        let paths = Paths {
            config_cli: root.join(if cfg!(windows) {
                "deerflow-config-go.exe"
            } else {
                "deerflow-config-go"
            }),
            daemon: root.join(if cfg!(windows) {
                "deerflow-acpd.exe"
            } else {
                "deerflow-acpd"
            }),
            bridge: root.join(if cfg!(windows) {
                "deerflow-acp.exe"
            } else {
                "deerflow-acp"
            }),
            config: root.join("user-data/config/config.yaml"),
            client_mcp_config: root.join("user-data/config/client-mcp-servers.json"),
            user_data: root.join("user-data"),
            data_dir: root.join("user-data/data/go-harness"),
            resources: root.join("resources"),
            runtime: root.join("user-data/runtime/acp-go"),
            root,
        };
        assert_eq!(
            paths.backend_arguments(),
            vec!["--daemon", paths.daemon.to_str().unwrap()]
        );
        assert!(
            paths
                .environment()
                .iter()
                .any(|(key, value)| key == "DEERFLOW_GO_DATA_DIR" && value.ends_with("go-harness"))
        );
        assert!(
            !paths
                .environment()
                .iter()
                .any(|(key, _)| key.contains("PYTHON"))
        );
    }
    #[test]
    fn invalid_save_never_applies() {
        let result = save_and_apply(
            || bail!("invalid model"),
            |_| panic!("must not restart on invalid save"),
        );
        assert_eq!(result.unwrap_err().to_string(), "invalid model");
    }

    #[test]
    fn saved_revision_is_returned_even_when_application_fails() {
        let result = save_and_apply(
            || Ok(json!({"config_revision":"saved","models":[]})),
            |_| bail!("restart failed"),
        )
        .unwrap();
        assert_eq!(result["document"]["config_revision"], "saved");
        assert_eq!(result["status"]["apply_error"], "restart failed");
        assert_eq!(result["status"]["applying"], false);
    }

    #[test]
    fn application_starts_only_after_save_completes() {
        let saved = std::cell::Cell::new(false);
        let result = save_and_apply(
            || {
                saved.set(true);
                Ok(json!({"config_revision":"new"}))
            },
            |_| {
                assert!(saved.get());
                Ok(json!({"applying":true}))
            },
        )
        .unwrap();
        assert_eq!(result["document"]["config_revision"], "new");
        assert_eq!(result["status"]["applying"], true);
    }

    #[test]
    fn models_reload_envelope_classifies_hot_reload_restart_and_errors() {
        assert!(classify_models_reload_envelope(&json!({"ok":true,"data":{}})).unwrap());
        assert!(
            !classify_models_reload_envelope(&json!({
                "ok":false,
                "code":"restart_required",
                "error":"non-model config changed"
            }))
            .unwrap()
        );
        assert!(
            !classify_models_reload_envelope(&json!({
                "ok":false,
                "code":"unsupported_operation",
                "error":"unknown manage operation"
            }))
            .unwrap()
        );
        let err = classify_models_reload_envelope(&json!({
            "ok":false,
            "code":"invalid_config",
            "error":"missing api_key"
        }))
        .unwrap_err();
        assert_eq!(err.to_string(), "missing api_key");
    }

    #[test]
    fn save_and_apply_returns_hot_reloaded_status_immediately() {
        let result = save_and_apply(
            || Ok(json!({"config_revision":"rev-2","external_agents_effective_revision":"acp-1"})),
            |document| {
                assert_eq!(document["external_agents_effective_revision"], "acp-1");
                Ok(json!({"running":true,"applying":false,"hot_reloaded":true,"config_revision":"rev-2"}))
            },
        )
        .unwrap();
        assert_eq!(result["document"]["config_revision"], "rev-2");
        assert_eq!(result["status"]["hot_reloaded"], true);
        assert_eq!(result["status"]["applying"], false);
    }

    #[test]
    fn config_errors_preserve_validation_feedback_without_echoing_input() {
        let error = decode_envelope(r#"{"ok":false,"error":"configuration changed"}"#).unwrap_err();
        assert_eq!(error.to_string(), "configuration changed");
        assert_eq!(
            decode_envelope(r#"{"ok":true,"data":{"models":[]}}"#).unwrap()["models"],
            json!([])
        );
    }
    #[test]
    fn arbitrary_operations_never_reach_a_subprocess() {
        for operation in [
            "powershell",
            "--gateway",
            "save && echo secret",
            "",
            "inspect",
            "restore",
            "legacy-agent-preview",
            "legacy-history-import",
            "legacy-history-list",
            "legacy-history-get",
        ] {
            assert!(ensure_operation(operation).is_err());
        }
        assert!(ensure_operation("validate").is_ok());
        assert!(ensure_operation("list-provider-models").is_ok());
        assert!(ensure_operation("download-models-dev").is_ok());
        assert!(ensure_operation("manage-envelope").is_ok());
    }

    #[test]
    fn management_envelopes_preserve_conflicts_for_client_recovery() {
        let conflict = json!({"ok":false,"code":"conflict","error":"Skill state changed"});
        assert_eq!(
            validate_management_envelope(conflict.clone()).unwrap(),
            conflict
        );
        let success = json!({"ok":true,"data":{"catalog_version":3,"skills":[]}});
        assert_eq!(
            validate_management_envelope(success.clone()).unwrap(),
            success
        );
        for invalid in [
            json!(null),
            json!({"ok":true}),
            json!({"ok":false,"error":"missing code"}),
            json!({"ok":"false","code":"conflict","error":"wrong type"}),
        ] {
            assert!(validate_management_envelope(invalid).is_err());
        }
    }

    #[test]
    fn direct_manage_envelope_roundtrips_over_loopback_and_fast_fails_without_endpoint() {
        let root = std::env::temp_dir().join(format!(
            "deerflow-direct-manage-{}",
            uuid::Uuid::new_v4()
        ));
        let runtime = root.join("runtime");
        let data_dir = root.join("data");
        std::fs::create_dir_all(&runtime).unwrap();
        std::fs::create_dir_all(&data_dir).unwrap();
        let config = root.join("config.yaml");
        std::fs::write(&config, "models: []\n").unwrap();

        let paths = Paths {
            root: root.clone(),
            user_data: root.clone(),
            data_dir: data_dir.clone(),
            config: config.clone(),
            client_mcp_config: root.join("mcp.json"),
            resources: root.clone(),
            config_cli: root.join("missing-config-cli"),
            daemon: root.join("missing-daemon"),
            bridge: root.join("missing-bridge"),
            runtime: runtime.clone(),
        };

        // Missing endpoint.json returns None directly and fast-fails desktop schedule poll.
        assert!(
            paths
                .direct_manage_envelope(&json!({"operation":"schedule.desktop.poll"}))
                .unwrap()
                .is_none()
        );
        let err = paths
            .manage_envelope(&json!({"operation":"schedule.desktop.poll"}))
            .unwrap_err();
        assert!(err.to_string().contains("not running"), "{err}");

        // Live loopback DFACP/1 server succeeds without invoking the bridge binary.
        let token = "a".repeat(40);
        let expected_token = token.clone();
        let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
        let port = listener.local_addr().unwrap().port();
        let server = std::thread::spawn(move || {
            let (mut stream, _) = listener.accept().unwrap();
            let mut reader = BufReader::new(stream.try_clone().unwrap());
            let handshake = read_bounded_line(&mut reader, 4096).unwrap();
            assert_eq!(handshake, format!("DFACP/1 {expected_token} MANAGE"));
            stream.write_all(b"OK\n").unwrap();
            let request = read_bounded_line(&mut reader, 64 * 1024).unwrap();
            let parsed: Value = serde_json::from_str(&request).unwrap();
            assert_eq!(parsed["operation"], "schedule.desktop.poll");
            assert_eq!(parsed["expected_instance_id"], "inst-1");
            let reply = json!({
                "ok": true,
                "data": {"items": []},
                "runtime": {"instance_id": "inst-1"}
            });
            writeln!(stream, "{reply}").unwrap();
        });
        std::fs::write(
            runtime.join("endpoint.json"),
            serde_json::to_vec(&json!({
                "host": "127.0.0.1",
                "port": port,
                "token": token,
                "config_path": config,
                "data_dir": data_dir,
                "instance_id": "inst-1"
            }))
            .unwrap(),
        )
        .unwrap();

        let response = paths
            .manage_envelope(&json!({"operation":"schedule.desktop.poll"}))
            .unwrap();
        assert_eq!(response["ok"], true);
        assert_eq!(response["data"]["items"], json!([]));
        server.join().unwrap();
        let _ = std::fs::remove_dir_all(&root);
    }
}
