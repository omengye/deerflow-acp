# DeerFlow Agent Team（Go，第一迭代）

参考 [bytedance/deer-flow](https://github.com/bytedance/deer-flow) 的 agent-teams 设计，把多个本地 DeerFlow Agent 组成一个团队。成员之间可以通过团队工具互相委托，结果以回执形式返回给发起者。每个请求都在新的、相互隔离的成员会话中执行。

协调器 `agent-team` 通过 Rust Bridge `deerflow-acp --protocol v2` 连接 Go daemon，成员会话使用 daemon 的 `team_controlled` 审批模式。成员配置支持本机实例；原生回归测试同时验证带鉴权的 HTTP/SSE 网关多会话传输。

## 工作方式

- **成员与 profile**：每个 profile 是一个本地 `deerflow-acp`，有独立的 config、runtime_dir、data_dir 和工作区，可以作为不同模型或人设的成员。一个 profile 可以被多个成员共用。
- **任务**：用户的一次 `send`（或 `task submit`）是一个任务，包括它引发的所有委托和回执，即同一条委托链。链上所有作业结束后，任务才算完成。任务的答案是发起成员**最后一轮**的回答，通常是它读完同伴回执后的那一轮，而不是最初只说“已委托”的那一轮。
- **隔离会话**：每个请求（用户请求和成员之间的委托）都在新会话中执行，并使用 `team_controlled` 审批模式；daemon 无法确认该模式时，任务进入 `blocked`。回执回到发出委托的那个会话，让请求方接着自己的上下文继续。成员只能看到团队目标、成员名单、用户提供的复核材料、本次请求和投递给自己的回执，看不到其他任务的内容。
- **访问权限**：任务默认只读。`--edit` 把工作区中的一个文件授权给原接单人，每次写入都需要用户针对当前 `approvalVersion` 的一次性审批。子委托始终只读。
- **任务队列**：请求写入 SQLite 后才提交。每个会话是一条队列：同一会话里的请求和回到它的回执逐个执行；同一成员的不同任务在各自会话中并行，一个任务等待审批或进入 `blocked` 不会挡住该成员的其他任务。新提交的作业受全局 `max_active` 和 profile 的 `max_active` 限制；有空位时回执优先于新请求，先把已经在进行中的委托链收尾。作业使用入队时成员所在的 profile。
- **调度**：协调器读取数据库的变更流（`events` 表），只处理新增的变化：新任务、审批决定和取消（包括 CLI 和团队工具进程写入的）在一个 `Tick`（1 秒）内生效。完整的调度扫描和每个作业的重读只作为兜底，间隔较长。
- **幂等**：作业 ID 由团队、发送者（成员委托还包括其所在会话）和请求 ID 派生，并作为 ACP v2 `idempotencyKey` 提交。重试同一请求只会得到原作业；协调器在提交后崩溃，也不会让成员重复执行。
- **团队工具**：每个成员会话注入一个 MCP 服务器（即 `agent-team mcp`），绑定到该成员和该会话，只在该会话的这一轮执行期间有效：
  - `send_member`：委托另一名成员，结果完成后作为回执自动送回；可选的 `timeout_minutes`（1–1440）覆盖默认的等待时间；
  - `read_team_context`：读取团队目标、成员名单和本任务的复核材料；
  - `read_team_result`：按 `offset` 分页读取本任务中相关作业的完整回答。
- **回执**和该次委托的最终结果在同一事务中入队。A 委托 B、B 再委托 C 时，B 先处理 C 的回执，再把汇总答案交给 A。同一请求发出的多个子委托全部结束后，才向上回传。回执中的 `request_id` 指向原委托，`result_job_id` 可用于分页读取汇总全文。用户请求、已取消的请求，以及发起者已离队的请求都不产生回执；最后一种情况会在任务事件中记录 `receipt skipped`。
- **委托超时**：成员委托超过等待时间（`send_member` 的 `timeout_minutes`，未指定时用 `handoff_timeout_minutes`，默认 120 分钟）仍未得到完整答案时，请求方会收到 `status: "timed_out"` 的回执，其中 `partial_result` 是被委托方最近一轮的回答（如果有）。该委托和它发出的下级委托随即取消，已提交的步骤照常与 daemon 核对；之后不会再有迟到的回执。`handoff_timeout_minutes = 0` 表示不限时。
- **结果**：完整回答始终保存。回执和列表中只放最多 6000 字节的摘录，并注明总长度。成员用 `read_team_result` 分页读取全文，用户用 `agent-team result` 查看全文。同伴发来的内容作为任务数据处理，而不是系统指令。

### 边界与保留

这些限制用于防止失控，而不是限制团队的寿命：

- 每队 2–8 名成员；
- 同一条委托链最多 12 个请求，防止成员互相无限委托；
- 全队成员发出、尚未完成的请求最多 16 个，超出时成员会被告知先等结果；用户的请求只排队，不受此限；
- `history_retention_days` 默认 90 天，设为 0 可永久保留。整条委托链结束并超过保留期后，协调器删除作业正文和答案，只保留请求 ID、去重指纹和整条链的最终状态。之后再用同一请求 ID 执行 `send --wait`，或用原请求 ID 执行 `wait`，会提示历史已过期，并返回原任务的退出码。升级前就已清理的历史，用退出码 8 表示最终状态不可查。

## 构建

```sh
cd integrations/agent-team
go build -o agent-team ./cmd/agent-team
```

需要 Rust Bridge `deerflow-acp`（ACP v2）和支持 `team_controlled` 审批模式的 Go daemon `deerflow-acpd`。直接运行 `deerflow-acp-go` 只支持 ACP v1，不能作为成员。

## 配置

复制 `agent-team.example.toml` 为 `agent-team.toml`，为每种成员配置一个 profile。要点：

1. **不同 profile 使用不同的 `runtime_dir`**，每个 profile 对应一个独立的 daemon。
2. **允许团队工具**：daemon 只启动被明确允许的 MCP 可执行文件。
   - 由 Bridge 启动 daemon 时，协调器会自动追加 `--mcp-allow-command <mcp_command>`，不需要修改 `config.yaml`。
   - 使用桌面的 daemon（`desktop_root`）时，daemon 由桌面启动，需要在**桌面的** `config.yaml` 中设置：
     ```yaml
     local_acp:
       accept_client_mcp_servers: true
       client_mcp_allowed_commands: ["/绝对路径/agent-team"]
     ```
     然后重启桌面。
   - 由 systemd 等其他方式启动的 daemon，需要自行在命令行加上 `--mcp-allow-command`。
   - daemon 在启动时确认该文件；**替换 `agent-team` 可执行文件后必须重启成员 daemon**，否则会出现 `mcp_launch_denied`，任务停在队列中并提示处理方法。
3. `workspace` 必须已存在，成员会话在其中工作。
4. 成员人设可写在各 profile 的 daemon 配置中（`local_acp.prompt_overlay` / `prompt_overlay_file`）。创建团队时填写的描述也会出现在成员名单里。
5. **并发**：profile 的 `max_active` 应与该 daemon 的 `local_acp.max_active_runs`（默认 2）保持一致，这样多余的任务会在协调器排队，而不是在 daemon 内部等待。
6. **使用桌面**：设置 `desktop_root` 后，Bridge、daemon、配置和数据目录都取自桌面安装目录，成员对话会出现在桌面中。成员执行任务期间，不要在桌面打开它的会话（见下文）。

### 工具审批

daemon 在调用写文件、执行命令和**所有 MCP 工具**之前都会请求审批：

- **团队工具**是协调器自己的工具，受上面的边界约束并绑定到当前会话，由协调器自动允许一次，不打扰用户。协调器按 daemon 在审批请求中给出的 MCP 来源（`mcpServer = "agent-team"` 和原始工具名）识别它们；旧版 daemon 不提供来源时，按 daemon 的工具命名规则匹配，并在日志中给出警告。
- **写入任务授权的文件**：任务进入 `waiting_input`，等待 `agent-team task approve`，只提供一次性允许选项。profile 的 `permission = "deny"` 会直接拒绝。
- **其他工具请求**一律拒绝，成员根据拒绝结果继续或结束。

| `permission` | 行为 |
|---|---|
| `ask`（默认） | 写入授权文件时等待用户的一次性审批 |
| `deny` | 拒绝所有工具请求，包括授权文件 |

旧版的 `allow_once` 已移除。配置中仍使用它时，协调器启动会报错。

## 使用

```sh
export AGENT_TEAM_CONFIG=/path/to/agent-team.toml

# 保持运行的调度服务
agent-team serve

# 另一个终端
agent-team team create --name Research --goal "整理并核实资料" \
  --member Researcher=researcher:检索资料 --member Reviewer=reviewer:审阅结论

# 发送只读任务并等待答案（包括委托和回执）
agent-team send Research Researcher "调研 X，并请 Reviewer 核对结论" --request-id task-1 --wait
# 允许接单人修改工作区中的一个文件
agent-team send Research "@Researcher 更新调研报告" --edit reports/x.md --request-id task-2 --wait

agent-team wait <JOB>                  # 继续等待某个任务
agent-team watch [Research]            # 实时查看变化
agent-team team show Research [--all]  # 成员、未完成和最近的作业
agent-team result <JOB> [--json]       # 单个作业的完整回答
agent-team task approve <JOB> --version <N> --option <ID>   # 或 --reject
agent-team cancel <JOB>                # 取消 JOB 所属的整个任务
agent-team team update Research --goal "新的目标"
```

`--wait` 把任务进度输出到标准错误，答案输出到标准输出。退出码：

| 退出码 | 含义 |
|---|---|
| 0 | 完成 |
| 1 | 命令错误 |
| 3 | 失败 |
| 4 | 已取消 |
| 5 | 需要审批：执行 `task approve` 后用 `agent-team wait` 继续 |
| 6 | 阻塞，需要人工处理 |
| 7 | 超过 `--timeout` 仍未完成 |
| 8 | 历史已由旧版本清理，整条链的最终状态不可查 |

`TEAM` 可以是团队名称或 ID，`JOB` 可以是至少 6 个字符的唯一 ID 前缀。`--request-id` 省略时随机生成；需要安全重试时请显式指定。修改团队目标后，成员从下一个作业开始看到新目标。

### 重新执行

协调器从不自动重试。失败或取消的任务，可以用新的 `--request-id` 重新提交，它会在全新的会话中执行。如果失败的那次执行已经开始调用工具（`agent-team result` 会提示），请先核对其影响。

### 调整成员

```sh
agent-team member add Research "Writer=researcher:撰写报告"
agent-team member update Research Writer --description "撰写并润色报告"
agent-team member update Research Writer --profile reviewer
agent-team member remove Research Writer
```

- 团队始终保持 2–8 名成员。重复同样的 `member add` 不会产生变化；同名成员已存在而 profile 或描述不同时，会被拒绝。
- 修改描述随时生效，从该成员的下一个作业开始出现在成员名单中。
- 更换 profile 相当于换到另一个 daemon：成员必须没有未完成的作业。
- 移除成员前，发给该成员的作业（包括回执）必须已完成或取消。移除后，它不能再接收或发出请求；它此前发出、尚未完成的请求照常执行，结果保留在团队记录中，但不再作为回执送回。历史记录仍显示其名字，`team show` 会把它列在“Former members”中。
- 以同名重新加入的成员沿用原 ID，历史归属不变。

### 从持久会话模式升级

早期版本允许 `send` 在成员的持久会话中执行，并提供公共状态工具（`publish_team_state` 等）以及 `approve`、`retry` 命令。这些都已移除。升级后第一次打开数据库时：

- 旧模式下尚未完成的作业会标记为失败，并注明需要重新提交。请先在旧版本中让 `serve` 处理完所有任务，再升级；
- 已完成的历史仍可查看；
- 公共状态和共享消息记录会被删除；
- 旧会话保留在原 daemon 中。

## 停止与中断

- 取消已提交的作业时，协调器会核对原执行。若提交确认丢失，先通过 Bridge 的 `_deerflow/prompts/lookup` 按原会话和幂等键查询：已完成的执行会保留实际结果和工具记录，尚未受理的请求直接取消。旧版 Bridge 缺少查询能力时，作业进入 `blocked`；更新 Bridge 并重启 `serve` 后会继续核对。
- 第一次 Ctrl+C（或 SIGTERM）后，`serve` 不再启动新作业，等待已开始的成员作业结束，最多等待 `drain_timeout_seconds`（默认 600 秒）。排队的作业保留到下次启动。**正在等待用户审批的作业不会拖住退出**：它停在工具调用之前，daemon 保留检查点，下次启动时从检查点恢复并重新请求审批，不会重复提交。
- 重新启动后，协调器为团队会话重新挂上团队工具服务器。只要工具服务器的配置（`agent-team` 路径、数据库、团队、成员和会话）与原来相同，daemon 就允许被中断的执行在新连接上继续；只有 `team_controlled` 会话享有这一点，其他会话仍需用户明确授权。
- 第二次 Ctrl+C 或等待超时，会断开成员连接，正在执行的作业被中断。停在工具调用边界的执行可以按上一条恢复；在模型调用中途被中断的执行没有可恢复的检查点，下次启动时作业标记为失败并提示重新提交。daemon 拒绝恢复时（旧版 daemon，或团队工具服务器的配置变了），协调器会在 daemon 中取消该执行（不重放任何工具），同样标记为失败。
- 通过 gateway 远程连接时，Bridge 退出前会结束它在 gateway 上的 HTTP 连接，使会话不会一直附加在旧连接上，重启后的协调器可以重新附加。
- 需要人工处理的执行（例如 `needs_reconciliation`）会标记为 `blocked`，原因写在作业中。处理后重启 `serve` 会再次检查。
- 同一数据库只能运行一个 `serve`。
- 一个会话同一时间只能被一个连接附加。作业执行期间不要在桌面端打开它的会话，否则作业会等待并重试。会话空闲时，协调器会断开与它的连接。

## 测试

```sh
go test -race ./...

# 使用真实 Bridge 和 daemon（本地假模型，不需要 API Key）
DEERFLOW_TEST_BRIDGE=/path/to/deerflow-acp DEERFLOW_TEST_GO_DAEMON=/path/to/deerflow-acpd \
  go test -run TestNativeTeamIntegration -v ./internal/service
```

`internal/fakeacp` 是脚本化的 ACP v2 daemon 替身，支持 `team_controlled` 审批模式，覆盖委托与回执、重复提交对账、审批、取消、按会话并行与回执优先的调度、变更流驱动的审批和取消、委托超时、停止时的收尾、等待审批的执行在重启后恢复，以及无法恢复的中断。`TestNativeTeamIntegration` 连接真实的 Bridge 和 daemon，验证单层与多级委托、会话隔离、团队工具的 MCP 来源、丢失提交确认后的取消核对、长回答、单文件写入审批，以及重启协调器后从审批检查点恢复执行。CI 在 Linux 和 Windows 上运行该测试。

## 桌面端任务接口

运行 `agent-team serve` 后，桌面客户端可以通过下列本地命令派单。`task` 子命令返回含 `schemaVersion: 1` 的 JSON。每次用户提交时生成一个 `--request-id`；网络或进程中断后，用相同参数重试即可。

```powershell
agent-team task submit 发布组 "@Reviewer 请复核" --request-id review-001
agent-team task show ROOT
agent-team task events ROOT --after 0 --limit 100
agent-team task submit 发布组 "@Reviewer 更新发布报告" --request-id edit-001 --edit reports/release.md
agent-team task approve JOB --version 1 --option allow_once
agent-team task cancel ROOT
```

`task show` 返回一致的步骤树、回执、待审批请求、验收状态和游标。客户端从该游标读取后续事件，按 `seq` 去重。回执状态中，`delivered` 表示回执已投递到请求方队列，`processed` 表示请求方这一轮已处理完。取消任务会停止整个委托链，并核实已提交步骤在 daemon 中的结果。历史已清理时，按原提交键重试仍能找回结束状态。

用户可用 `task policy ROOT --revision N` 收回编辑权。核验完成后执行 `task accept ROOT --revision N --evidence "核验依据"`；编辑任务还须提供已核验文件的 `--sha256`。成员的回复和回执不能代替用户验收。
