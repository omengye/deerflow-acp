# DeerFlow native ACP bridge

The Rust Bridge keeps the Eino Go `deerflow-acpd` process running between ACP
connections. Its default stdio command selects ACP v2 Preview for clients
requesting v2 or newer and serves stable v1 for v1 clients. Use `--protocol v1`
or `--protocol v2` to pin the wire version. Use a matching Go daemon for v2.
A successful v2 prompt response identifies the inserted user message.
Clients can reuse an `idempotencyKey` after reconnecting to recover that ID.
The advertised `promptSubmission.lookupMethod` reads an admission by
`sessionId` and `idempotencyKey` on an attached session. It returns the
original `messageId`, or an empty object if the key has no admission.
The daemon owns sessions, tools, model execution and persistence.

For v1, `session/prompt` accepts an optional `messageId` such as a UUID or a
Paseo client ID. Use a nonempty string of at most 256 UTF-8 bytes without
leading or trailing whitespace or control characters. Once the input is
recorded, the prompt response echoes `userMessageId`. On `session/load`,
each `user_message_chunk` for that input carries the original `messageId`.
Omitting the field keeps the existing v1 response and generated replay IDs.
The client ID does not deduplicate submissions. V2 retains its own message
IDs and `idempotencyKey` behavior.

## Local Go daemon

Build `go-harness/cmd/deerflow-acpd-go` as `deerflow-acpd.exe` on Windows or
`deerflow-acpd` on Linux, then put it beside the Bridge. An unpacked Go portable
package already uses this layout. Configure a model as described in
[`docs/go-acp-portable.md`](../docs/go-acp-portable.md).

```powershell
.\deerflow-acp.exe --config C:\DeerFlow\config.yaml --runtime-dir C:\DeerFlow\runtime --start-daemon
.\deerflow-acp.exe --config C:\DeerFlow\config.yaml --runtime-dir C:\DeerFlow\runtime --status
# ACP stdio client command:
.\deerflow-acp.exe --config C:\DeerFlow\config.yaml --runtime-dir C:\DeerFlow\runtime
.\deerflow-acp.exe --runtime-dir C:\DeerFlow\runtime --stop-daemon
```

Startup selection is `--daemon PATH`, then `DEER_FLOW_ACP_DAEMON`, then the
Bridge's sibling daemon file. Explicit relative paths are resolved before
changing to the configuration directory. A missing override does not fall back
to another installation; a missing sibling gives an actionable startup error.
The Bridge does not search PATH, virtual environments or interpreter bundles.
`--python` is removed and returns a migration error; `DEER_FLOW_ACP_PYTHON` no
longer affects startup. A portable root is identified by its config/resources,
not an embedded interpreter. Windows daemon startup uses `CREATE_NO_WINDOW`.
Unix startup creates a separate process group so Ctrl+C in the launching
terminal does not stop the shared daemon.

Status and stop recognize stale endpoints as `DeerFlow ACP daemon is not
running`. Cleanup takes the daemon's runtime lock and checks the instance
identity before removing a file; an unreachable but still-owned runtime is
reported separately. STOP waits for that lock to be released after all daemon
cleanup, with a default deadline of 120 seconds. Set
`DEER_FLOW_ACP_DAEMON_STOP_TIMEOUT_MS` to override the wait. A deadline reports
an error without forcibly terminating the daemon or discarding its endpoint;
another stop can wait for cleanup to finish. Restart proceeds only after stop
succeeds or the previous instance is confirmed absent.

ACP live events use bounded backpressure: temporary frame/byte queue pressure
waits for the client to catch up, while a client stalled for 30 seconds is
disconnected. Prompt cancellation interrupts admission without closing other
requests on the connection. Admitted events remain ordered before replies.

For the local ACP v1 relay, closing stdin signals the end of client input.
The Bridge half-closes the connection to the daemon and allows up to three
seconds for the remaining output to reach stdout. Keep reading stdout until EOF
before waiting for the Bridge process. A stalled shutdown returns a nonzero
exit code and leaves the shared daemon running. This deadline only applies
after stdin EOF, so idle connections can remain open. Set
`DEER_FLOW_ACP_PROXY_TRACE=1` to log shutdown milestones and byte counts to
stderr without logging message contents.

`--manage` forwards one JSON request on stdin through authenticated DFACP/1
MANAGE. Host-approved MCP commands can be passed with repeated absolute
`--mcp-allow-command` paths, and host-approved streamable HTTP MCP servers can
be passed with repeated `--mcp-allow-url-prefix` URLs (useful for `--gateway`
team setups where a remote coordinator serves its own HTTP MCP endpoint). Config
validation, endpoint ownership and existing ACP/management payloads are preserved.

### Repository launch scripts

The root `acp-daemon.ps1` and `acp-service.ps1` accept `start`, `stop`, `restart`
and `status`. Set `-BridgePath`, `-DaemonPath`, `-ConfigPath` and `-RuntimeDir`
for a custom development layout. `start.bat` and `stop.bat` forward to these
PowerShell entry points. `stop.ps1` uses authenticated daemon shutdown;
the old `-Port` option returns a migration error.

On Linux, `daemon.sh` provides the same actions with `--bridge`, `--daemon`,
`--config` and `--runtime-dir`; `start.sh` and `stop.sh` are convenience aliases.
All root launchers default to `user-data/runtime/acp-go` for the endpoint and
`config.yaml` for configuration. Build the Go daemon beside the release Bridge
or pass its path explicitly. The scripts do not install dependencies or start
the former HTTP API, and no longer kill processes by port or PID files.

## Existing HTTP transport adapters

The existing `--gateway` (authenticated ACP HTTP + SSE to the local Go daemon)
and `--remote URL` (stdio to an ACP HTTP + SSE endpoint) transport adapters
remain available. The Eino harness migration adds no HTTP application API.

### Start the local gateway

For team clients that need simultaneous connections, start the gateway with
`--gateway-multi-session` and connect each Bridge with `--protocol v2 --remote URL`.
Each authenticated HTTP session then has an independent daemon connection and
approval callbacks. The default gateway continues to replace its previous external connection.

The v2 remote Bridge requests a connection lease with the
`deerflow-stream-lease: connection` header. Update both the Bridge and the
multi-session gateway to recover after a client process exits unexpectedly.
Once the gateway observes the connection-wide SSE stream closing, it allows
two seconds for a replacement stream. It then releases that client's daemon
connection, so a new Bridge can attach to the original session. Normal exit
still closes the connection with HTTP `DELETE`.

On Unix, the gateway handles `SIGTERM` and `SIGINT` directly, including when
it runs as PID 1 in a container. On Windows, use Ctrl+C. The gateway stops
accepting connections, ends persistent SSE streams and gives outstanding
HTTP requests up to five seconds to finish. If a request stalls, the gateway
logs the timeout and exits. Stopping the gateway leaves the shared Go daemon
running. Clients must reconnect when the gateway restarts.

Set one stable, random token in the gateway process environment. The external
token is independent from the random token stored in the daemon's local
`endpoint.json` file.

```powershell
$env:DEER_FLOW_ACP_GATEWAY_TOKEN = '<at-least-32-random-characters>'
deerflow-acp --gateway `
  --config D:\Tools\deerflow-api\config.yaml `
  --workspace D:\ACP\workspace `
  --listen 127.0.0.1:8787
```

Every `POST`, SSE `GET`, and `DELETE` request to `/acp` must include:

```http
Authorization: Bearer <token>
```

The gateway replaces the remote `cwd` in ACP session requests with the fixed
local `--workspace` path. It does not synchronize either filesystem.

### Connect from an ACP stdio client

Configure an ACP client to launch the Bridge in remote mode. The adapter owns
the HTTP/SSE routing and forwards the client's stdio protocol.

```powershell
$env:DEER_FLOW_ACP_GATEWAY_TOKEN = '<the-same-gateway-token>'
deerflow-acp --remote http://gateway-host:8787/acp
```

## Verification

```sh
cargo test --locked
```

The Bridge tests exercise literal MCP paths, daemon selection, missing Go
binaries in legacy layouts/PATH, removed flag diagnostics, MANAGE framing and
the existing transport adapter behavior. Legacy files in these negative tests
are inert fixtures; no interpreter is installed or invoked.

Set `DEERFLOW_TEST_BRIDGE` and `DEERFLOW_TEST_GO_DAEMON` to actual built binaries
and run `go test -run TestExistingRustBridge ./cmd/deerflow-acpd-go` from
`go-harness/` for real Go daemon startup, STATUS, MANAGE, ACP session and STOP
verification. CI runs this on Windows and Linux. This is separate from final
Waku packaging and desktop acceptance.
