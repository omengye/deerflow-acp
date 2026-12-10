# DeerFlow Agent Team（Go，第一迭代）

参考 [bytedance/deer-flow](https://github.com/bytedance/deer-flow) 的 agent-teams 设计，把多个本地 DeerFlow Agent 组成一个团队。每个成员拥有独立、持久的会话，可以通过团队工具互相委托任务、共享公共状态，结果以回执形式返回给发起者。

协调器 `agent-team` 通过 Rust Bridge `deerflow-acp --protocol v2` 连接 Go daemon。独立复核使用配套 daemon 的 `team_controlled` 审批模式。成员配置支持本机实例，原生回归同时验证鉴权 HTTP/SSE 网关的多会话传输。

## 工作方式

- **成员与 profile**：每个 profile 是一个本地 `deerflow-acp`（独立的 config、runtime_dir、data_dir 和工作区），可以作为不同模型或人设的成员。一个 profile 可以被多个成员共用，每个成员仍有自己的会话。
- **任务**：用户的一次 `send` 是一个任务，包括它引发的所有委托和回执（同一条委托链）。链上所有任务结束后任务才算完成，答案是发起成员**最后一轮**的回答，通常是它读完同伴回执后的那一轮，而不是最初只说“已委托”的那一轮。
- **任务队列**：请求写入 SQLite 后才提交。同一成员的任务按顺序逐个执行；新提交的任务受全局 `max_active` 和 profile 的 `max_active` 限制。
- **幂等**：任务 ID 由团队、发送者和请求 ID 派生，并作为 ACP v2 `idempotencyKey` 提交。重试同一请求只会得到原任务；协调器在提交后崩溃也不会让成员重复执行。
- **团队工具**：每个成员会话注入一个 MCP 服务器（即 `agent-team mcp`），绑定到该成员：
  - `send_member`：委托另一名成员，结果完成后作为回执自动送回；
  - `read_team_context`：读取目标、成员名单、公共状态和最近 8 条消息（24 KB 以内）；
  - `publish_team_state`、`read_team_state`、`update_team_state`：带修订号的公共状态，过期修改会返回冲突而不会覆盖；
  - `read_team_result`：按 `offset` 分页读取某个任务的完整回答。
- **回执**随该次委托的最终结果一起入队。A 委托 B、B 再委托 C 时，B 先处理 C 的回执，再把汇总答案交给 A。同一请求发出的多个子委托都结束后才向上回传。回执的 `request_id` 指向原委托，`result_job_id` 可用于分页读取汇总全文。用户请求、已取消的请求，以及发起者已离队的请求不产生回执。
- **结果**：完整回答始终保存。回执、共享消息和列表中使用最多 6000 字节的摘录，并注明总长度；成员用 `read_team_result` 分页读取全文，用户用 `agent-team result` 查看全文。同伴发来的内容作为任务数据，而不是系统指令。

### 边界与保留

限制用于防止失控，而不是限制团队的寿命：

- 每队 2–8 名成员；
- 同一条委托链最多 12 个请求，防止成员互相无限委托（用户发起的 `retry` 不计入）；
- 全队成员发出、尚未完成的请求最多 16 个，超出时成员会被告知先等结果；用户的请求只排队，不受此限；
- `history_retention_days` 默认 90 天，设为 0 可永久保留。整条委托链结束并超过保留期后，协调器删除作业正文和答案，保留请求 ID、去重指纹及整条链的最终状态。再次用同一请求 ID 执行 `send --wait`，或用原请求 ID 执行 `wait`，会提示历史已过期，并返回原任务的退出码。升级前已经清理的历史使用退出码 8 表示最终状态不可查。

## 构建

```sh
cd integrations/agent-team
go build -o agent-team ./cmd/agent-team
```

需要 Rust Bridge `deerflow-acp`（ACP v2）和 Go daemon `deerflow-acpd`。直接运行 `deerflow-acp-go` 只支持 ACP v1，不能作为成员。

## 配置

复制 `agent-team.example.toml` 为 `agent-team.toml`，为每个成员类型配置一个 profile。要点：

1. **不同 profile 使用不同的 `runtime_dir`**，每个 profile 对应一个独立的 daemon。
2. **允许团队工具**：daemon 只启动被明确允许的 MCP 可执行文件。
   - 由 Bridge 启动 daemon 时，协调器会自动追加 `--mcp-allow-command <mcp_command>`，不需要修改 `config.yaml`。
   - 使用桌面的 daemon（`desktop_root`）时，由桌面启动 daemon，需要在**桌面的** `config.yaml` 中设置：
     ```yaml
     local_acp:
       accept_client_mcp_servers: true
       client_mcp_allowed_commands: ["/绝对路径/agent-team"]
     ```
     然后重启桌面。
   - 由 systemd 等其他方式启动的 daemon，需要自行在命令行加上 `--mcp-allow-command`。
   - daemon 在启动时确认该文件；**替换 `agent-team` 可执行文件后必须重启成员 daemon**，否则会出现 `mcp_launch_denied`，任务停在队列中并提示处理方法。
3. `workspace` 必须已存在，成员会话在其中工作。
4. 成员人设可写在各 profile 的 daemon 配置中（`local_acp.prompt_overlay` / `prompt_overlay_file`），创建团队时的描述也会出现在成员名单里。
5. **并发**：profile 的 `max_active` 应与该 daemon 的 `local_acp.max_active_runs`（默认 2）一致，这样多余的任务在协调器排队，而不是在 daemon 内部等待。
6. **使用桌面**：设置 `desktop_root` 后，Bridge、daemon、配置和数据目录都取自桌面安装目录，成员对话会出现在桌面中。不要在成员执行任务时在桌面打开它的会话（见下文）。

### 工具审批

daemon 在调用写文件、执行命令和**所有 MCP 工具**前都会请求审批。

- **团队工具**是协调器自己的工具，受上面的边界约束并绑定到当前成员，由协调器自动允许一次，不打扰用户。
- **其他工具**按 profile 的 `permission` 处理：

| 值 | 行为 |
|---|---|
| `ask`（默认） | 任务进入 `waiting_input`，等待 `agent-team approve` |
| `allow_once` | 自动允许一次，从不选择“始终允许” |
| `deny` | 拒绝；成员按拒绝结果继续或结束 |

daemon 自身的 `permission_mode` 决定哪些工具需要审批。

## 使用

```sh
export AGENT_TEAM_CONFIG=/path/to/agent-team.toml

# 保持运行的调度服务
agent-team serve

# 另一个终端
agent-team team create --name Research --goal "整理并核实资料" \
  --member Researcher=researcher:检索资料 --member Reviewer=reviewer:审阅结论

# 发送任务并等待答案（包括委托和回执）
agent-team send Research Researcher "调研 X，并请 Reviewer 核对结论" --request-id task-1 --wait

agent-team wait <JOB>                  # 继续等待某个任务
agent-team watch [Research]            # 实时查看变化
agent-team team show Research [--all]  # 成员、公共状态、未完成和最近的任务
agent-team result <JOB> [--json]       # 单个任务的完整回答
agent-team approve <JOB> --option <ID> # 或 --reject
agent-team retry <JOB> [--wait]        # 重新执行失败或取消的任务
agent-team cancel <JOB>
agent-team team update Research --goal "新的目标"
```

`--wait` 把任务进度输出到标准错误，答案输出到标准输出。退出码：

| 退出码 | 含义 |
|---|---|
| 0 | 完成 |
| 1 | 命令错误 |
| 3 | 失败（会提示 `retry` 命令） |
| 4 | 已取消 |
| 5 | 需要审批：执行 `approve` 后用 `agent-team wait` 继续 |
| 6 | 阻塞，需要人工处理 |
| 7 | 超过 `--timeout` 仍未完成 |
| 8 | 历史已由旧版本清理，整条链的最终状态不可查 |

`TEAM` 可以是团队名称或 ID，`JOB` 可以是至少 6 个字符的唯一 ID 前缀。`--request-id` 省略时随机生成；需要安全重试时请显式指定。修改团队目标后，成员从下一个任务开始看到新目标。

### 重试

`retry` 把失败或取消的任务在原委托链中重新排队，按当前团队上下文重新生成输入。对同一任务重复执行 `retry` 只会得到同一个重试任务；想再试一次，就对这个重试任务执行 `retry`。如果失败的那次执行已经开始调用工具，`retry` 会要求先核对其影响，再加 `--yes` 执行。协调器从不自动重试。

### 调整成员

```sh
agent-team member add Research "Writer=researcher:撰写报告"
agent-team member update Research Writer --description "撰写并润色报告"
agent-team member update Research Writer --profile reviewer
agent-team member remove Research Writer
```

- 团队始终保持 2–8 名成员。重复同样的 `member add` 不会产生变化；同名成员已存在而 profile 或描述不同时会被拒绝。
- 修改描述随时生效，从该成员的下一个任务开始出现在成员名单中。
- 更换 profile 相当于换到另一个 daemon：成员必须没有未完成任务，之后在新 profile 上开启新会话。
- 移除成员前，发给该成员的任务（包括回执）必须已完成或取消。移除后它不能再接收或发出请求，它的团队工具也随即失效；它此前发出、尚未完成的请求照常执行，结果保留在团队记录中，但不再作为回执送回。历史记录仍显示其名字，`team show` 会列在“Former members”中。
- 以同名重新加入的成员沿用原 ID（历史归属不变），但开启新会话。旧会话保留在原 daemon 中。

## 停止与中断

- 已提交的作业在取消时会核对原执行。若提交确认丢失，协调器先通过 Bridge 的 `_deerflow/prompts/lookup` 按原会话和幂等键查询。已完成的执行会保留实际结果和工具记录，尚未受理的请求可直接取消。旧 Bridge 缺少查询能力时，作业进入 `blocked`，更新 Bridge 并重启 `serve` 后继续核对。
- 第一次 Ctrl+C（或 SIGTERM）后，`serve` 不再启动新任务，等待已开始的成员任务结束，最多等待 `drain_timeout_seconds`（默认 600 秒）。排队任务保留到下次启动。等待期间仍可以审批，日志会列出等待审批的任务。
- 第二次 Ctrl+C 或超时会断开成员连接，正在执行的任务被中断。**daemon 不会恢复被中断的成员执行**：成员会话使用团队工具（客户端 MCP），连接断开后，daemon 不允许用新连接恢复原执行；在模型调用中途被中断的执行也没有可恢复的检查点。下次启动时，协调器会在 daemon 中取消这类执行（不重放任何工具），把任务标记为失败并给出 `retry` 命令，成员会话随即可以接收新任务。
- 需要人工处理的执行（例如 `needs_reconciliation`）标记为 `blocked`，原因写在任务中。处理后重启 `serve` 会再次检查。
- 同一数据库只能运行一个 `serve`。
- 一个会话同一时间只能被一个连接附加。成员任务执行期间不要在桌面端打开该成员的会话，否则任务会等待并重试。成员空闲时协调器会关闭会话连接。

## 测试

```sh
go test -race ./...

# 使用真实 Bridge 和 daemon（本地假模型，不需要 API Key）
DEERFLOW_TEST_BRIDGE=/path/to/deerflow-acp DEERFLOW_TEST_GO_DAEMON=/path/to/deerflow-acpd \
  go test -run TestNativeTeamIntegration -v ./internal/service
```

`internal/fakeacp` 是脚本化的 ACP v2 daemon 替身，覆盖委托与回执、重复提交对账、审批、取消、排队、停止时的收尾和无法恢复的中断。`TestNativeTeamIntegration` 连接真实 Bridge 和 daemon，验证单层与多级委托、丢失提交确认后的取消核对、长回答和工具审批。CI 在 Linux 和 Windows 上运行该测试。
## 桌面端任务接口

运行 `agent-team serve` 后，桌面客户端可通过下列本地命令派单。`task` 子命令返回含 `schemaVersion: 1` 的 JSON。每次用户提交生成一个 `--request-id`，网络或进程中断后用相同参数重试。

```powershell
agent-team task submit 发布组 "@Reviewer 请复核" --request-id review-001
agent-team task show ROOT
agent-team task events ROOT --after 0 --limit 100
agent-team task submit 发布组 "@Reviewer 更新发布报告" --request-id edit-001 --edit reports/release.md
agent-team task approve JOB --version 1 --option allow_once
agent-team task cancel ROOT
```

`task show` 返回一致的步骤树、回执、待审批请求、验收状态和游标。客户端从该游标读取后续事件，按 `seq` 去重。`delivered` 表示回执已投递到请求方队列，`processed` 表示请求方这一轮已处理完。任务取消会停止整个委托链，并核实已提交步骤在 daemon 中的结果。历史已清理时，按原提交键重试仍能找回结束状态。

默认派单创建独立的只读会话。成员能看到团队目标、名单、本次请求和投递给自己的回执。`--edit` 为原接单人保留一个本机工作区文件，写入需要当前 `approvalVersion` 的一次性审批。子委托保持只读。用户可用 `task policy ROOT --revision N` 收回编辑权。核验完成后使用 `task accept ROOT --revision N --evidence "核验依据"`，编辑任务另须提供已核验文件的 `--sha256`。成员回复和回执不能替用户验收。传统的 `send TEAM MEMBER TEXT` 保留已配置的成员会话及审批行为。
