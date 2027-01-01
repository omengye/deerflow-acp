//! Host-side adapter for the Go DeerFlow configuration JSON service.
//! No YAML or credentials are interpreted by the GPUI client.

use std::collections::{HashMap, HashSet};
use std::io::{BufRead, BufReader, Read, Write};
use std::net::{IpAddr, SocketAddr, TcpStream};
use std::path::{Path, PathBuf};
use std::process::{Command, Stdio};
use std::sync::atomic::{AtomicBool, AtomicU64, Ordering};
use std::sync::{Arc, OnceLock};
use std::time::{Duration, Instant};
use waku_protocol::Diagnostic;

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
    runtime_data_directory_with_timeout(user_data, Duration::from_secs(3))
}

fn runtime_data_directory_with_timeout(user_data: &Path, wait: Duration) -> Result<PathBuf> {
    let binding_path = user_data.join("config/runtime-data.json");
    let mut binding = std::fs::File::open(&binding_path);
    let missing = |err: &std::io::Error| err.kind() == std::io::ErrorKind::NotFound;
    if binding.as_ref().is_err_and(missing) {
        let canonical = user_data.join("config/go-harness-state");
        let database = canonical.join("harness.db");
        let legacy = user_data.join("data/go-harness/harness.db");
        if legacy.try_exists()? {
            bail!(Diagnostic::BindingMissing);
        }
        if !database.try_exists()? {
            return Ok(canonical);
        }
        // First launch initializes SQLite before atomically publishing the
        // binding. A status request can observe that gap under load. Once a
        // database is visible, never return to the fresh-install path.
        let deadline = Instant::now() + wait;
        while binding.as_ref().is_err_and(missing) {
            let remaining = deadline.saturating_duration_since(Instant::now());
            std::thread::sleep(remaining.min(Duration::from_millis(20)));
            if Instant::now() >= deadline || legacy.try_exists()? || !database.is_file() {
                bail!(Diagnostic::BindingMissing);
            }
            binding = std::fs::File::open(&binding_path);
        }
    }
    let file = binding.context(Diagnostic::BindingRead)?;
    let mut bytes = Vec::new();
    file.take(8193).read_to_end(&mut bytes)?;
    if bytes.len() > 8192 {
        bail!(Diagnostic::BindingSize);
    }
    let binding: DataDirectoryBinding =
        serde_json::from_slice(&bytes).context(Diagnostic::BindingInvalid)?;
    if binding.data_dir.as_os_str().is_empty()
        || binding
            .data_dir
            .components()
            .any(|part| !matches!(part, std::path::Component::Normal(_)))
    {
        bail!(Diagnostic::BindingRelative);
    }
    let data_dir = user_data.join(&binding.data_dir);
    if !data_dir.join("harness.db").is_file() {
        bail!(Diagnostic::DatabaseMissing {
            path: data_dir.display().to_string()
        });
    }
    if !std::fs::canonicalize(&data_dir)?.starts_with(std::fs::canonicalize(user_data)?) {
        bail!(Diagnostic::BindingOutside);
    }
    for relative in ["config/go-harness-state", "data/go-harness"] {
        let other = user_data.join(relative);
        if other.join("harness.db").is_file()
            && std::fs::canonicalize(&other)? != std::fs::canonicalize(&data_dir)?
        {
            bail!(Diagnostic::DatabaseConflict);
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
                bail!(Diagnostic::McpSize);
            }
            bytes
        }
        Err(error) if error.kind() == std::io::ErrorKind::NotFound => {
            return Ok((vec![], String::new()));
        }
        Err(error) => return Err(error).context(Diagnostic::McpRead),
    };
    let servers = serde_json::from_slice(&bytes).map_err(|_| anyhow!(Diagnostic::McpJson))?;
    Ok((servers, mcp_config_revision(&bytes)))
}

fn parse_client_mcp_config(
    value: &Value,
    previous: &[ClientMcpServer],
) -> Result<Vec<ClientMcpServer>> {
    let mut servers: Vec<ClientMcpServer> =
        serde_json::from_value(value.clone()).map_err(|_| anyhow!(Diagnostic::McpFields))?;
    restore_client_mcp_secrets(&mut servers, previous)?;
    validate_client_mcp_servers(&servers)?;
    Ok(servers)
}

fn validate_client_mcp_servers(servers: &[ClientMcpServer]) -> Result<()> {
    let mut names = HashSet::with_capacity(servers.len());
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
            bail!(Diagnostic::McpName);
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
            bail!(Diagnostic::McpCommand {
                server: self.name.to_string()
            });
        }
        if self.args.len() > 256
            || self.env.len() > 128
            || self
                .args
                .iter()
                .any(|arg| arg.len() > 64 * 1024 || arg.contains('\0'))
        {
            bail!(Diagnostic::McpArgs {
                server: self.name.to_string()
            });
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
                bail!(Diagnostic::McpEnv {
                    server: self.name.to_string()
                });
            }
        }
        Ok(())
    }
}

impl RemoteMcpServer {
    fn validate(&self) -> Result<()> {
        let invalid_url = || {
            anyhow!(Diagnostic::McpUrl {
                server: self.name.to_string()
            })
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
            bail!(Diagnostic::McpHeaderCount {
                server: self.name.to_string()
            });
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
                bail!(Diagnostic::McpHeaders {
                    server: self.name.to_string()
                });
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
    // Match by unique name, then check the entire connection identity before
    // restoring any redacted value. Reordering a large list stays linear.
    let by_name: HashMap<_, _> = previous
        .iter()
        .map(|server| {
            let name = match server {
                ClientMcpServer::Stdio(s) => &s.name,
                ClientMcpServer::Remote(s) => &s.name,
            };
            (name, server)
        })
        .collect();
    for server in servers {
        let (name, values, saved_values, header) = match server {
            ClientMcpServer::Stdio(s) => {
                let saved = by_name.get(&s.name).and_then(|old| match old {
                    ClientMcpServer::Stdio(old)
                        if old.command == s.command && old.args == s.args =>
                    {
                        Some(old.env.as_slice())
                    }
                    _ => None,
                });
                (&s.name, &mut s.env, saved, false)
            }
            ClientMcpServer::Remote(s) => {
                let saved = by_name.get(&s.name).and_then(|old| match old {
                    ClientMcpServer::Remote(old) if old.transport == s.transport => Some(old),
                    _ => None,
                });
                if s.url == REDACTED_VALUE {
                    let old = saved.filter(|old| old.url.contains('?')).ok_or_else(|| {
                        anyhow!(Diagnostic::McpIdentity {
                            server: s.name.to_string()
                        })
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
                    anyhow!(Diagnostic::McpCredentials {
                        server: name.to_string()
                    })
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
    let parent = path.parent().ok_or_else(|| anyhow!(Diagnostic::McpPath))?;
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
    result.context(Diagnostic::McpSave)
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
            bail!(Diagnostic::ConfigMissing {
                path: self.config_cli.display().to_string()
            });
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
                bail!(Diagnostic::AcpConfig);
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
            bail!(Diagnostic::McpRevisionMissing);
        }
        // Share the revision check and commit across desktop hosts using this profile.
        let _lock = if operation != "validate" {
            let lock = std::fs::OpenOptions::new()
                .read(true)
                .write(true)
                .create(true)
                .truncate(false)
                .open(self.client_mcp_config.with_extension("lock"))?;
            lock.lock()?;
            Some(lock)
        } else {
            None
        };
        let (previous, revision) = read_client_mcp_config(&self.client_mcp_config)?;
        if input["client_mcp_servers_revision"].as_str() != Some(revision.as_str()) {
            bail!(Diagnostic::McpConflict);
        }
        let servers = parse_client_mcp_config(&input["client_mcp_servers"], &previous)?;
        let saved_commands: HashSet<_> = previous
            .iter()
            .filter_map(|server| match server {
                ClientMcpServer::Stdio(s) => Some((&s.name, &s.command)),
                ClientMcpServer::Remote(_) => None,
            })
            .collect();
        for server in &servers {
            if let ClientMcpServer::Stdio(s) = server
                && !saved_commands.contains(&(&s.name, &s.command))
                && !s.command.is_file()
            {
                bail!(Diagnostic::McpExecutable {
                    server: s.name.to_string()
                });
            }
        }
        let mut serialized = serde_json::to_vec_pretty(&servers)?;
        serialized.push(b'\n');
        if serialized.len() as u64 > MAX_CLIENT_MCP_CONFIG {
            bail!(Diagnostic::McpSize);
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
            .context(Diagnostic::McpPartialSave)?;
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
            bail!(Diagnostic::BridgeMissing {
                path: self.bridge.display().to_string()
            });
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
            .ok_or_else(|| anyhow!(Diagnostic::DataDirMissing))?;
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
            bail!(Diagnostic::DataDirMismatch {
                actual: actual.to_owned(),
                expected: self.data_dir.display().to_string()
            });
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
            bail!(Diagnostic::DataDirUnknown);
        }
        self.validate_runtime_data_directory(&envelope)
    }

    fn manage(&self, input: &Value) -> Result<Value> {
        decode_envelope(&self.bridge_command("--manage", Some(input))?)
    }

    fn read_validated_endpoint(&self) -> Result<Option<(DaemonEndpoint, IpAddr)>> {
        const MAX_ENDPOINT_BYTES: usize = 16 * 1024;
        let endpoint_path = self.runtime.join("endpoint.json");
        let file = match std::fs::File::open(&endpoint_path) {
            Ok(file) => file,
            Err(error) if error.kind() == std::io::ErrorKind::NotFound => return Ok(None),
            Err(error) => return Err(error).context(Diagnostic::EndpointRead),
        };
        let mut raw = Vec::new();
        file.take((MAX_ENDPOINT_BYTES + 1) as u64)
            .read_to_end(&mut raw)?;
        if raw.len() > MAX_ENDPOINT_BYTES {
            bail!(Diagnostic::EndpointSize);
        }
        let endpoint: DaemonEndpoint =
            serde_json::from_slice(&raw).context(Diagnostic::EndpointFormat)?;
        let ip: IpAddr = match endpoint.host.as_str() {
            "127.0.0.1" => "127.0.0.1".parse()?,
            "::1" => "::1".parse()?,
            _ => bail!(Diagnostic::EndpointLoopback),
        };
        if endpoint.port == 0
            || endpoint.token.len() < 32
            || endpoint.token.len() > 256
            || endpoint.token.chars().any(char::is_whitespace)
        {
            bail!(Diagnostic::EndpointParameters);
        }
        if !endpoint.config_path.is_empty()
            && !same_local_path(Path::new(&endpoint.config_path), &self.config)
        {
            bail!(Diagnostic::RuntimeConfig);
        }
        if !endpoint.data_dir.is_empty()
            && !same_local_path(Path::new(&endpoint.data_dir), &self.data_dir)
        {
            bail!(Diagnostic::RuntimeDirectory);
        }
        Ok(Some((endpoint, ip)))
    }

    fn direct_manage_envelope(&self, input: &Value) -> Result<Option<Value>> {
        const MAX_REQUEST_BYTES: usize = 64 * 1024;
        const MAX_RESPONSE_BYTES: usize = 4 * 1024 * 1024;
        let Some((endpoint, ip)) = self.read_validated_endpoint()? else {
            return Ok(None);
        };
        let mut request = input.clone();
        let Some(object) = request.as_object_mut() else {
            bail!(Diagnostic::ManageJson);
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
            bail!(Diagnostic::ManageSize);
        }
        encoded.push(b'\n');

        let addr = SocketAddr::new(ip, endpoint.port);
        let mut stream = TcpStream::connect_timeout(&addr, Duration::from_secs(2))
            .context(Diagnostic::ManageConnect)?;
        stream.set_read_timeout(Some(Duration::from_secs(15)))?;
        stream.set_write_timeout(Some(Duration::from_secs(15)))?;
        write!(stream, "DFACP/1 {} MANAGE\n", endpoint.token)?;
        stream.flush()?;

        let mut reader = BufReader::new(stream.try_clone()?);
        let handshake = read_bounded_line(&mut reader, 4096)?;
        if handshake != "OK" {
            bail!(Diagnostic::ManageHandshake);
        }
        stream.write_all(&encoded)?;
        stream.flush()?;

        let response = read_bounded_line(&mut reader, MAX_RESPONSE_BYTES)?;
        let envelope: Value = serde_json::from_str(&response).context(Diagnostic::InvalidJson)?;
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
            serde_json::from_str(output.trim()).context(Diagnostic::InvalidJson)?;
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
    let path =
        waku_protocol::identity::portable_root().join("user-data/config/client-mcp-servers.json");
    read_client_mcp_config(&path)
        .and_then(|(servers, revision)| {
            validate_client_mcp_servers(&servers)?;
            Ok((
                servers.into_iter().map(ClientMcpServer::into_acp).collect(),
                revision,
            ))
        })
        .unwrap_or_else(|error| {
            eprintln!(
                "{}",
                Diagnostic::McpUnavailable {
                    error: error.to_string()
                }
            );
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
    apply_error: Mutex<Option<waku_protocol::RpcError>>,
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

    /// Starts a lightweight background watcher that subscribes to the local
    /// DeerFlow daemon's DFACP/1 WATCH stream and forwards sanitized schedule
    /// lifecycle, progress, and live execution events to `publish`.
    pub fn start_schedule_watcher(
        &self,
        shutdown: Arc<AtomicBool>,
        publish: Arc<dyn Fn(Value) + Send + Sync>,
    ) {
        let state = self.state.clone();
        let _ = std::thread::Builder::new()
            .name("waku-deerflow-schedule-watcher".into())
            .spawn(move || {
                const MAX_EVENT_BYTES: usize = 256 * 1024;
                const READ_POLL_TIMEOUT: Duration = Duration::from_secs(2);
                const HEARTBEAT_TIMEOUT: Duration = Duration::from_secs(75);
                let stopped = || {
                    shutdown.load(Ordering::Acquire) || state.cancel.load(Ordering::Acquire)
                };
                let mut backoff_ms: u64 = 500;
                let mut ever_connected = false;
                while !stopped() {
                    let connected_once = (|| -> Result<bool> {
                        let paths = Paths::discover()?;
                        let Some((endpoint, ip)) = paths.read_validated_endpoint()? else {
                            return Ok(false);
                        };
                        let addr = SocketAddr::new(ip, endpoint.port);
                        let mut stream = TcpStream::connect_timeout(&addr, Duration::from_secs(2))?;
                        let _ = stream.set_nodelay(true);
                        stream.set_write_timeout(Some(Duration::from_secs(5)))?;
                        stream.set_read_timeout(Some(Duration::from_secs(5)))?;
                        write!(stream, "DFACP/1 {} WATCH\n", endpoint.token)?;
                        stream.flush()?;

                        let mut reader = BufReader::new(stream);
                        let handshake = read_bounded_line(&mut reader, 4096)?;
                        if handshake != "OK" {
                            bail!("unexpected WATCH handshake: {handshake}");
                        }
                        reader.get_ref().set_read_timeout(Some(READ_POLL_TIMEOUT))?;
                        let mut last_activity = Instant::now();
                        backoff_ms = 500;
                        let was_reconnect = ever_connected;
                        ever_connected = true;
                        let mut sent_resync = false;

                        while !stopped() {
                            match read_bounded_line(&mut reader, MAX_EVENT_BYTES) {
                                Ok(line) => {
                                    last_activity = Instant::now();
                                    if line.is_empty() {
                                        continue;
                                    }
                                    if let Ok(mut ev) = serde_json::from_str::<Value>(&line) {
                                        let kind = ev["kind"].as_str().unwrap_or("");
                                        if kind == "heartbeat" {
                                            continue;
                                        }
                                        if kind == "connected" {
                                            if was_reconnect && !sent_resync {
                                                sent_resync = true;
                                                let mut resync = json!({"kind": "resync_needed"});
                                                if let Some(unread) = ev.get("unread_count") {
                                                    resync["unread_count"] = unread.clone();
                                                }
                                                publish(resync);
                                            } else if ev.get("unread_count").is_some() {
                                                ev["kind"] = json!("schedule_changed");
                                                publish(ev);
                                            }
                                            continue;
                                        }
                                        publish(ev);
                                    }
                                }
                                Err(error) => {
                                    if let Some(io_err) = error.downcast_ref::<std::io::Error>()
                                        && matches!(
                                            io_err.kind(),
                                            std::io::ErrorKind::WouldBlock
                                                | std::io::ErrorKind::TimedOut
                                        )
                                    {
                                        if last_activity.elapsed() > HEARTBEAT_TIMEOUT {
                                            break;
                                        }
                                        continue;
                                    }
                                    break;
                                }
                            }
                        }
                        Ok(true)
                    })();
                    if stopped() {
                        break;
                    }
                    let wait = if matches!(connected_once, Ok(true)) {
                        backoff_ms = 500;
                        500
                    } else {
                        let d = backoff_ms;
                        backoff_ms = (backoff_ms * 2).min(5_000);
                        d
                    };
                    let mut slept = 0u64;
                    while slept < wait && !stopped() {
                        let step = (wait - slept).min(250);
                        std::thread::sleep(Duration::from_millis(step));
                        slept += step;
                    }
                }
            });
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
            "test-model"
            | "test-network"
            | "test-acp-agent"
            | "check-readiness"
            | "search-select"
            | "search-configure"
            | "list-provider-models"
            | "download-models-dev" => paths.config_command(operation, &input),
            "save" | "save-and-apply" | "save-mcp" => {
                let _guard = self.state.mutation.lock();
                if operation == "save-mcp" {
                    return paths.save_config_document(operation, &input);
                }
                if self.state.applying.load(Ordering::Acquire)
                    && !self.state.starting.load(Ordering::Acquire)
                {
                    bail!(Diagnostic::Applying);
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
            "roles.reload" => {
                let _guard = self.state.mutation.lock();
                paths.verify_running_data_directory(true)?;
                let mut payload = input;
                payload["operation"] = json!("roles.reload");
                let result = paths.manage_envelope(&payload)?;
                if result["ok"] == true {
                    self.state.applied_generation.fetch_add(1, Ordering::AcqRel);
                    *self.state.apply_error.lock() = None;
                }
                Ok(result)
            }
            "manage-envelope" => paths.manage_envelope(&input),
            "status" => Ok(self.status(&paths)),
            "apply" => {
                let _guard = self.state.mutation.lock();
                let expected_acp_revision = paths.config_snapshot().ok().and_then(|doc| {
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
                    bail!(Diagnostic::CancelApply);
                }
                let value = paths.manage(&json!({"operation":"daemon.drain"}))?;
                if value["active_operations"].as_u64().unwrap_or(1) != 0 {
                    let _ = paths.manage(&json!({"operation":"daemon.resume"}));
                    bail!(Diagnostic::StopTasks);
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
        let failure = self.state.apply_error.lock().clone();
        value["apply_error"] = json!(failure.as_ref().map(|error| &error.message));
        if let Some(diagnostic) = failure.and_then(|error| error.diagnostic) {
            value["apply_diagnostic"] = json!(diagnostic);
        }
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
                        *service.state.apply_error.lock() = Some(error.into());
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
            *self.state.apply_error.lock() = Some(waku_protocol::RpcError {
                message: error.to_string(),
                diagnostic: None,
            });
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
            // A role-only save can be applied without interrupting ordinary runs.
            // The daemon checks both revisions and rejects mixed changes.
            let current = paths.manage(&json!({"operation":"daemon.status"}))?;
            let saved = paths.config_snapshot()?;
            let Some(payload) = role_reload_payload(&current, &saved) else {
                return Ok(None);
            };
            let roles = paths.manage_envelope(&payload)?;
            if !classify_models_reload_envelope(&roles)? {
                return Ok(None);
            }
        }
        self.state.applied_generation.fetch_add(1, Ordering::AcqRel);
        *self.state.apply_error.lock() = None;
        let mut status = self.status(paths);
        status["hot_reloaded"] = json!(true);
        Ok(Some(status))
    }
}

fn role_reload_payload(current: &Value, saved: &Value) -> Option<Value> {
    let before = current["config_revision"].as_str()?;
    let after = saved["config_revision"].as_str()?;
    if before.is_empty() || after.is_empty() || before == after {
        return None;
    }
    let mut payload =
        json!({"operation":"roles.reload","expectedAppliedRevision":before,"savedRevision":after});
    if let Some(acp) = saved["external_agents_effective_revision"].as_str() {
        payload["expected_acp_agents_revision"] = json!(acp);
    }
    Some(payload)
}

#[test]
fn role_publication_requires_two_distinct_revisions() {
    let current = json!({"config_revision":"a"});
    assert!(role_reload_payload(&current, &current).is_none());
    assert!(role_reload_payload(&Value::Null, &current).is_none());
    let request = role_reload_payload(&current, &json!({"config_revision":"b"})).unwrap();
    assert_eq!(
        request,
        json!({"operation":"roles.reload","expectedAppliedRevision":"a","savedRevision":"b"})
    );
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
    if let Some(error) = envelope["error"].as_str() {
        bail!("{error}");
    }
    bail!(Diagnostic::ReloadFailed);
}

fn save_and_apply(
    save: impl FnOnce() -> Result<Value>,
    apply: impl FnOnce(&Value) -> Result<Value>,
) -> Result<Value> {
    let document = save()?;
    // A failed restart must never disguise a successful save. Return the new
    // revision so the user can retry application without resaving a stale draft.
    let status = apply(&document).unwrap_or_else(|error| {
        let error = waku_protocol::RpcError::from(error);
        json!({"applying":false, "apply_error":error.message, "apply_diagnostic":error.diagnostic})
    });
    Ok(json!({"document":document,"status":status}))
}

fn ensure_operation(operation: &str) -> Result<()> {
    if !matches!(
        operation,
        "snapshot"
            | "save"
            | "save-mcp"
            | "roles.reload"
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
        bail!(Diagnostic::UnsupportedOperation {
            operation: operation.to_owned()
        });
    }
    Ok(())
}

fn decode_envelope(output: &str) -> Result<Value> {
    let mut envelope: Value =
        serde_json::from_str(output.trim()).context(Diagnostic::InvalidJson)?;
    if envelope["ok"] != true {
        if let Some(error) = envelope["error"].as_str() {
            bail!("{error}");
        }
        bail!(Diagnostic::OperationFailed);
    }
    envelope
        .get_mut("data")
        .map(Value::take)
        .ok_or_else(|| anyhow!(Diagnostic::ResponseEmpty))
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
        _ => bail!(Diagnostic::ManageResponse),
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
        bail!(Diagnostic::ManageClosed);
    }
    if bytes.len() > max_bytes {
        bail!(Diagnostic::ManageLimit);
    }
    while bytes
        .last()
        .is_some_and(|byte| *byte == b'\n' || *byte == b'\r')
    {
        bytes.pop();
    }
    String::from_utf8(bytes).context(Diagnostic::ManageEncoding)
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
    let mut child = command.spawn().context(Diagnostic::StartFailed)?;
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
            bail!(Diagnostic::TimedOut);
        }
        std::thread::sleep(Duration::from_millis(25));
    };
    let output = out.join().map_err(|_| anyhow!(Diagnostic::OutputRead))??;
    let errors = err.join().map_err(|_| anyhow!(Diagnostic::StderrRead))??;
    if output.len() as u64 > stdout_limit || errors.len() as u64 > MAX_OUTPUT {
        bail!(Diagnostic::OutputSize);
    }
    let output = String::from_utf8(output).context(Diagnostic::OutputEncoding)?;
    if !status.success() {
        if let Ok(envelope) = serde_json::from_str::<Value>(&output) {
            if let Some(error) = envelope["error"].as_str() {
                bail!("{error}");
            }
        }
        let error = String::from_utf8_lossy(&errors);
        if error.trim().is_empty() {
            bail!(Diagnostic::ServiceFailed);
        }
        bail!("{}", error.trim());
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
        let error = paths.save_config_document("save-mcp", &draft).unwrap_err();
        assert_eq!(
            waku_protocol::RpcError::from(error).diagnostic,
            Some(Diagnostic::McpConflict)
        );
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
        let wire = serde_json::to_value(
            edited
                .into_iter()
                .map(ClientMcpServer::into_acp)
                .collect::<Vec<_>>(),
        )
        .unwrap();
        assert_eq!(wire[0]["name"], "workspace");
        assert_eq!(wire[0]["env"][0]["value"], "private-token");
        std::fs::remove_file(&executable).unwrap();
        validate_client_mcp_servers(&saved).unwrap();
        let mut unavailable = visible.clone();
        unavailable[0]["command"] = json!(root.join("not-installed"));
        assert!(
            paths
                .save_config_document(
                    "save-mcp",
                    &json!({
                        "client_mcp_servers": unavailable, "client_mcp_servers_revision": revision,
                    })
                )
                .is_err()
        );
        paths
            .save_config_document(
                "save-mcp",
                &json!({
                    "client_mcp_servers": visible, "client_mcp_servers_revision": revision,
                }),
            )
            .unwrap();
        paths
            .save_config_document(
                "save-mcp",
                &json!({"client_mcp_servers":[], "client_mcp_servers_revision":revision}),
            )
            .unwrap();
        assert!(read_client_mcp_config(path).unwrap().0.is_empty());
        std::fs::remove_dir_all(root).unwrap();
    }

    #[test]
    fn desktop_mcp_many_servers_round_trip_reorder_and_check_duplicates() {
        let root = std::env::temp_dir().join(format!("deerflow-many-mcp-{}", uuid::Uuid::new_v4()));
        let paths = Paths::from_root(root.clone()).unwrap();
        std::fs::create_dir_all(paths.client_mcp_config.parent().unwrap()).unwrap();
        let servers: Vec<_> = (0..100)
            .map(|i| {
                json!({
                    "name": format!("service-{i}"), "type": if i % 2 == 0 { "http" } else { "sse" },
                    "url": format!("https://example.invalid/{i}"),
                    "headers": [{"name":"X-Key","value":format!("private-{i}")}]
                })
            })
            .collect();
        let mut draft = paths
            .save_config_document(
                "save-mcp",
                &json!({
                    "client_mcp_servers": servers, "client_mcp_servers_revision": ""
                }),
            )
            .unwrap();
        let rows = draft["client_mcp_servers"].as_array_mut().unwrap();
        assert_eq!(rows.len(), 100);
        assert_eq!(rows[99]["headers"][0]["value"], REDACTED_VALUE);
        rows.reverse();
        let mut saved = paths.save_config_document("save-mcp", &draft).unwrap();
        let (loaded, _) = read_client_mcp_config(&paths.client_mcp_config).unwrap();
        validate_client_mcp_servers(&loaded).unwrap();
        let wire = serde_json::to_value(
            loaded
                .into_iter()
                .map(ClientMcpServer::into_acp)
                .collect::<Vec<_>>(),
        )
        .unwrap();
        assert_eq!(wire[0]["headers"][0]["value"], "private-99");
        assert_eq!(wire[99]["headers"][0]["value"], "private-0");
        saved["client_mcp_servers"][99] = saved["client_mcp_servers"][0].clone();
        let error = paths.save_config_document("save-mcp", &saved).unwrap_err();
        assert_eq!(
            error.downcast_ref::<Diagnostic>(),
            Some(&Diagnostic::McpName)
        );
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
    fn first_launch_waits_for_delayed_valid_binding() {
        let root = std::env::temp_dir().join(format!("deerflow-bind-{}", uuid::Uuid::new_v4()));
        let store = root.join("config/go-harness-state");
        std::fs::create_dir_all(&store).unwrap();
        std::fs::write(store.join("harness.db"), b"history").unwrap();
        let binding = root.join("config/runtime-data.json");
        let staged = root.join("config/pending");
        std::fs::write(&staged, br#"{"data_dir":"config/go-harness-state"}"#).unwrap();
        std::thread::scope(|scope| {
            scope.spawn(|| {
                // The first SQLite migration can take longer than 500 ms.
                std::thread::sleep(Duration::from_millis(900));
                std::fs::rename(&staged, &binding).unwrap();
            });
            assert_eq!(runtime_data_directory(&root).unwrap(), store);
            assert!(binding.is_file());
        });
        assert_eq!(std::fs::read(store.join("harness.db")).unwrap(), b"history");
        std::fs::remove_dir_all(root).unwrap();
    }

    #[test]
    fn first_launch_times_out_without_selecting_unbound_data() {
        let root = std::env::temp_dir().join(format!("deerflow-bind-{}", uuid::Uuid::new_v4()));
        let store = root.join("config/go-harness-state");
        std::fs::create_dir_all(&store).unwrap();
        std::fs::write(store.join("harness.db"), b"history").unwrap();
        let started = Instant::now();
        let timeout = Duration::from_millis(70);
        let err = runtime_data_directory_with_timeout(&root, timeout).unwrap_err();
        assert!(started.elapsed() >= timeout);
        assert!(err.to_string().contains("runtime-data.json"));
        assert!(!root.join("config/runtime-data.json").exists());
        assert_eq!(std::fs::read(store.join("harness.db")).unwrap(), b"history");
        std::fs::remove_dir_all(root).unwrap();
    }

    #[test]
    fn first_launch_rejects_delayed_conflicts_and_invalid_bindings() {
        for conflict in [false, true] {
            let root = std::env::temp_dir().join(format!("deerflow-bind-{}", uuid::Uuid::new_v4()));
            let store = root.join("config/go-harness-state");
            std::fs::create_dir_all(&store).unwrap();
            std::fs::write(store.join("harness.db"), b"history").unwrap();
            let staged = root.join("config/pending");
            let binding = root.join("config/runtime-data.json");
            let contents = if conflict {
                r#"{"data_dir":"config/go-harness-state"}"#
            } else {
                r#"{"data_dir":"../outside"}"#
            };
            std::fs::write(&staged, contents).unwrap();
            std::thread::scope(|scope| {
                scope.spawn(|| {
                    std::thread::sleep(Duration::from_millis(40));
                    if conflict {
                        let legacy = root.join("data/go-harness");
                        std::fs::create_dir_all(&legacy).unwrap();
                        std::fs::write(legacy.join("harness.db"), b"other history").unwrap();
                    }
                    std::fs::rename(&staged, &binding).unwrap();
                });
                assert!(runtime_data_directory(&root).is_err());
            });
            assert_eq!(std::fs::read_to_string(binding).unwrap(), contents);
            assert_eq!(std::fs::read(store.join("harness.db")).unwrap(), b"history");
            std::fs::remove_dir_all(root).unwrap();
        }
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
        let root =
            std::env::temp_dir().join(format!("deerflow-direct-manage-{}", uuid::Uuid::new_v4()));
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
