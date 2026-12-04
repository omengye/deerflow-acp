# DeerFlow Go ACP package

Aggregate task token spending is unlimited by default. Set host YAML
`local_acp.max_run_tokens` to a positive value to opt into a shared cost budget;
`0` disables it. Direct Go executables also accept `--max-tokens`. Per-request
output caps, tool timeouts, cancellation and concurrency limits remain enforced.
Task, native child-role and foreground queue deadlines default to `0` (unlimited),
so multi-day work is not cut off by an implicit lifetime limit. Explicit positive
deadlines remain supported; existing configured and persisted limits are not
silently overwritten. Iteration, model-call and tool-call quotas are disabled by default.
Tasks run until the agent finishes or an explicit resource policy stops them.
To opt into count quotas, set `local_acp.max_iterations`,
`local_acp.max_model_calls` and `local_acp.max_tool_calls` in the host YAML and
restart the daemon. For example, use 250, 300 and 600 respectively. All three
accept `0` to disable. Child roles also run without a default turn quota;
explicit `subagents.max_turns` or role-specific `max_turns` still apply, and a
child cannot exceed an explicit parent bound.
Direct Go executables accept `--max-iterations`, `--max-model-calls` and
`--max-tool-calls`, which take precedence over YAML. When an iteration limit
is reached, the response explains the limit; a follow-up message starts a new
run using the existing conversation and tool results. Changing these limits
does not change the immutable policy of a paused run.
Automatic context compaction follows each agent's selected model window, using
75% after reserving output tokens and a 2% estimate margin. Only models without
a configured window use a 32,000-token fallback. Explicit thresholds still work.
Set `summarization.enabled: false` to opt out. Complete tool output remains in
private snapshots; bounded previews and recent complete exchanges enter model
context. Existing paused tasks retain their original immutable budget policy.

This package contains five executables and, on Windows, an optional Linux WSL helper:

- `deerflow-acp` is the stdio Bridge for ACP clients. It discovers and starts
  the sibling `deerflow-acpd` when needed. Add `.exe` to these names on Windows.
- `deerflow-acpd` owns the Go harness state and serves the Bridge through
  authenticated loopback IPC.
- `deerflow-acp-go` runs the Go ACP agent directly over stdio without a daemon.
- `deerflow-skill-go` initializes, validates and packages native skill content.
- `deerflow-control-go` manages durable schedules and WeChat iLink through the
  authenticated local daemon endpoint. It also provides passive document preview.
  Use the same `--runtime-dir` as the Bridge; see `deerflow-capabilities.md`.
- Runtime backup/restore is not included. Session persistence, execution recovery
  and skill version rollback remain supported.

The Bridge starts the Eino Go daemon from `--daemon PATH`, then
`DEER_FLOW_ACP_DAEMON`, or the sibling `deerflow-acpd` file, in that order.
Explicit relative paths are resolved against the Bridge invocation directory.
A missing selected file fails immediately; there is no PATH or interpreter
fallback. `--python` is rejected with migration guidance, and the obsolete
`DEER_FLOW_ACP_PYTHON` environment variable has no effect.

The Windows x64 package also includes the standalone Linux executable
`deerflow-wsl-helper-linux-amd64`, its `.sha256` checksum and `.json` build
manifest. It is used only by the explicitly selected WSL2 command provider.
The helper requires WSL2 with pidfd, subreaper and `/proc` support; it does not
require Python or Go installed inside the distribution. Normal local command
execution does not require WSL.

Configure a model before starting the Bridge. For an OpenAI-compatible model,
set `DEERFLOW_MODEL`, `DEERFLOW_MODEL_API_KEY`, and optionally
`DEERFLOW_MODEL_BASE_URL`. `DEERFLOW_MODEL_PROVIDER` defaults to `openai`. Set `DEERFLOW_GO_DATA_DIR` to a private directory
dedicated to this Go implementation. Keep it separate from Python DeerFlow
state. The Bridge and daemon must use the same dedicated `--runtime-dir`.

Windows PowerShell example:

```powershell
$env:DEERFLOW_MODEL = "your-model-id"
$env:DEERFLOW_MODEL_API_KEY = "your-api-key"
$env:DEERFLOW_GO_DATA_DIR = Join-Path $env:LOCALAPPDATA "DeerFlow\go-acp-state"
$runtime = Join-Path $env:LOCALAPPDATA "DeerFlow\go-acp-runtime"
.\deerflow-acp.exe --runtime-dir $runtime --start-daemon
.\deerflow-acp.exe --runtime-dir $runtime --status
# Configure the editor's ACP stdio command as:
# .\deerflow-acp.exe --runtime-dir $runtime
.\deerflow-acp.exe --runtime-dir $runtime --stop-daemon
```

Linux example:

```sh
export DEERFLOW_MODEL=your-model-id
export DEERFLOW_MODEL_API_KEY=your-api-key
export DEERFLOW_GO_DATA_DIR="${XDG_DATA_HOME:-$HOME/.local/share}/deerflow/go-acp"
runtime="${XDG_RUNTIME_DIR:-$HOME/.cache}/deerflow-go-acp"
./deerflow-acp --runtime-dir "$runtime" --start-daemon
./deerflow-acp --runtime-dir "$runtime" --status
# Configure the editor's ACP stdio command as:
# ./deerflow-acp --runtime-dir "$runtime"
./deerflow-acp --runtime-dir "$runtime" --stop-daemon
```

Both packaged stdio commands select ACP v2 Preview when the client requests v2
or newer and serve stable v1 for clients requesting v1. Waku starts with v2.
Use `--protocol v1` or `--protocol v2` to pin the version. Package the Bridge,
Go daemon and direct Go agent from the same build. The direct Go command uses
the sibling Bridge for negotiation and v2 translation and runs its own Go runtime
over pipes. A standalone copy of the Go binary supports native v1.

Both packaged commands accept WAV and MP3 audio blocks when the selected
model supports audio input. The desktop template includes an optional
`OpenAI Audio` model. For another compatible Chat Completions endpoint, set
`supports_audio: true` on its model entry, or use `--audio-model` with the
model ID when configuring models on the command line. Send the original file
as base64 in an ACP `audio` block with MIME type `audio/wav` or `audio/mpeg`.

Pass absolute paths in `additionalDirectories` when creating or resuming a
session. File tools resolve relative paths against the primary `cwd` and
accept absolute paths inside the additional directories. Resume replaces the
list for the connection. Omitting the field or sending an empty list revokes
the extra access. Relative directory entries are rejected.

Model requests and configured MCP servers may
make outbound network requests; this package does not expose an HTTP API.

Legacy Python sessions and checkpoints cannot be resumed by Go. Supported legacy
configuration and data use explicit Go importers; retain the source data until
its conversion has been checked. Package builds are described in
`scripts/build-go-acp-portable.ps1` and `scripts/build-go-acp-portable.sh` in the
source tree.

## Lifecycle logs

The daemon records startup stages, readiness, retention cleanup errors and
shutdown in JSON Lines. With Waku, files are under `user-data/logs` and the
settings overview displays the active path. Standalone daemons accept
`--log-dir` or `DEERFLOW_GO_LOG_DIR`; without either, logs default to
`<runtime-dir>/logs` (or the Go data directory when no runtime path is given).

Each launch owns `deerflow-acpd-<pid>-<unique>.jsonl`, with two 2 MiB rotations.
Records include known error categories, not raw error text, credentials, model
content or tool payloads. Configuration validation returns detailed field errors
through the config service. Logging failure does not prevent daemon operation;
`daemon.status` reports current log availability.

## Desktop builds and corresponding source

The Windows Waku desktop builder is `scripts/build-deerflow-desktop-go.ps1`.
To create a Release directory and corresponding binary/source ZIPs from a clean
committed checkout, run:

```powershell
.\scripts\build-deerflow-desktop-go.ps1 -Configuration Release -CreateZip
```

`-CreateZip` checks tracked files and non-ignored untracked files before
compiling, pins the current commit, and checks source identity again before
copying artifacts and around archiving. Source changes or a changed commit fail
the package operation. The source archive uses that pinned commit, also recorded
in the binary package's `BUILD_COMMIT.txt`. `-SkipBuild -CreateZip` is rejected
because existing binaries have no verified correspondence to the current source.

For local development, omit `-CreateZip`. Dirty-source builds and builds that
reuse existing binaries receive explicit development or unverified labels in
`BUILD_COMMIT.txt` and `BUILD_SOURCE.json`; those labels must not be interpreted
as an exact source commit for distribution. A source change between the initial
and final checks is also recorded.

Source identity is one release check. Legacy Python source removal and building
and running in an environment without Python, uv or pip are still separate
acceptance requirements. `BUILD_SOURCE.json` currently reports
`python_free_source_acceptance: not_verified`; successfully creating matching
archives does not mark those requirements complete. See the implementation plan
in `docs/eino-subagents-skill-evolution-plan.md` for the complete release gates.

## WSL command helper

The Windows PowerShell builders cross-compile the helper with CGO disabled.
For development, build only the helper from the repository root:

```powershell
.\scripts\build-wsl-helper.ps1 -OutputDirectory .build-cache\wsl-go-helper
```

Select the distribution explicitly with `--sandbox-wsl-distribution`. The Go
daemon and direct ACP entry point accept `--sandbox-wsl-helper` for an absolute
host helper path and `--sandbox-wsl-helper-sha256` for its expected digest.
Without overrides, they use the sibling helper and its checksum file. The
backend verifies the helper at startup and before each command; missing or
incompatible helpers fail with a sandbox error. See
`go-harness/internal/launch/sandbox.md` for provider, command allowlist and
permission flags.

Cancellation and timeout wait for guest process cleanup. Malformed or missing
terminal receipts remain uncertain and require explicit reconciliation.

## Desktop ACP client MCP

In desktop Settings, open **Tools → Manage MCP servers** and add a server.
Choose **stdio** for a local executable and enter its arguments and environment.
Choose **Streamable HTTP** or **SSE** for a remote server and enter its MCP
endpoint URL and any required request headers. For a service that uses an API
key, enter the header name and value supplied by that service.

Save Changes authorizes that server definition in the current desktop profile.
An existing chat picks up edits on its next message. Targeted discovery or a
tool call connects to the selected service. Other tools remain available when
that service is offline. Saving a removal withdraws authorization for future
calls, including calls waiting for approval.

Program upgrades at the saved path retain authorization. If a program is
temporarily missing or its MCP handshake fails, the chat can use its other
tools. A later turn picks up the restored server automatically.

External ACP clients can also use a separately configured executable policy in
`user-data/config/config.yaml` for programs whose arguments they may choose.

```yaml
local_acp:
  accept_client_mcp_servers: true
  client_mcp_allowed_commands:
    - 'C:/absolute/path/to/mcp-server.exe'
```

Use an existing absolute executable path for each entry. The desktop config
service validates this list before saving or applying the config; the bridge
passes it to the Go daemon at startup. An ACP client can choose arguments and
per-session environment values for an authorized command but cannot add a new
executable to the host list. The default is disabled. Standalone ACP clients
can receive broader outbound network access through the daemon flags
`--mcp-allow-http` and `--mcp-allow-sse`. Saving a desktop endpoint grants
access to that individual definition.

The desktop editor stores its server definitions in
`user-data/config/client-mcp-servers.json` and sends it with ACP session/new,
session/load, and session/resume. For example:

```json
[
  {
    "name": "workspace",
    "type": "stdio",
    "command": "C:/absolute/path/to/mcp-server.exe",
    "args": ["serve"],
    "env": []
  },
  {
    "name": "docs",
    "type": "http",
    "url": "https://mcp.example.com/mcp",
    "headers": [{"name": "X-API-Key", "value": "your-api-key"}]
  }
]
```

For a remote service the runtime matches the saved name, transport, full URL
and headers. Settings snapshots mask header values. Re-enter them after
changing the service name, transport or endpoint. A local definition that omits
`type` continues to use stdio.
