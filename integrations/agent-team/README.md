# DeerFlow Agent Team（Go，第一迭代）

参考 [bytedance/deer-flow](https://github.com/bytedance/deer-flow) 的 agent-teams 设计，把多个本地 DeerFlow Agent 组成一个团队。成员之间可以通过团队工具互相委托，结果以回执形式返回给发起者。每个请求都在新的、相互隔离的成员会话中执行。

协调器 `agent-team` 通过 Rust Bridge `deerflow-acp --protocol v2` 连接 Go daemon，按每个成员的配置处理工具审批。成员配置既支持本机 daemon 实例，也支持通过 `remote_url` + 内嵌 Streamable HTTP MCP（`mcp_listen` / `mcp_url`）连接不同主机上的 `--gateway --gateway-multi-session` 实例。原生回归测试同时验证本机直连、网关 stdio 和带鉴权的跨节点 HTTP MCP 传输。

## 工作方式

- **成员与 profile**：每个 profile 是一个本地 `deerflow-acp`，有独立的 config、runtime_dir、data_dir 和工作区，可以作为不同模型或人设的成员。一个 profile 可以被多个成员共用。
- **任务**包含一次 `send` 或 `task submit` 引发的委托和回执。`wait` 在发起成员处理完回执、仍有效的分支都结束后，返回该成员最后一轮的回答。超时分支可以继续核对取消结果，期间快照的 `unfinished` 仍大于零，文件写入租约保留，核对结束后即可验收。
- **隔离会话**。每个请求（用户请求和成员之间的委托）都在新会话中执行，建立时先确认 `team_controlled` 审批模式。daemon 无法确认时，任务进入 `blocked`。回执回到发出委托的那个会话，让请求方接着自己的上下文继续。
- **访问权限**由节点和任务共同决定。本地或远程成员设置 `permission = "allow_always"` 后，可自动使用该节点提供的全部工具。转交任务时，接单成员按自己的配置执行。
- **任务队列**按会话串行。等待审批、会话附加失败后的退避只影响当前会话。新提交和恢复执行共用全局及 profile 的 `max_active` 额度。等待人工审批时让出名额，批准后在有空位时继续。有空位时回执优先于普通新请求。作业使用入队时的 profile。
- **调度**每秒增量读取 `events`，唤醒相关 worker。有变更或名额释放时重新调度，空闲时定期兜底。委托超时检查按截止时间查索引，只为有到期委托的任务读取委托树。
- **幂等**：作业 ID 由团队、发送者（成员委托还包括其所在会话）和请求 ID 派生，并作为 ACP v2 `idempotencyKey` 提交。重试同一请求只会得到原作业；协调器在提交后崩溃，也不会让成员重复执行。
- **团队工具**：每个成员会话注入一个 MCP 服务器（`agent-team`），绑定到该成员和该会话，只在该会话的这一轮执行期间有效。本地 `stdio` 模式启动 `agent-team mcp`；当配置 `mcp_listen` / `remote_url` 时，`agent-team serve` 内嵌 Streamable HTTP MCP 端点（`<mcp_url>/<team>/<member>/<scope>`），并为每个会话作用域签发基于持久化密钥的确定性 Bearer Token：
  - `send_member`：委托另一名成员，结果完成后作为回执自动送回；可选的 `timeout_minutes`（1–1440）覆盖默认的等待时间；
  - `read_team_context`：读取团队目标、成员名单和本任务的复核材料；
  - `read_team_result`：按 `offset` 分页读取本任务中相关作业的完整回答。
- **回执**和该次委托的最终结果在同一事务中入队。A 委托 B、B 再委托 C 时，B 先处理 C 的回执，再把汇总答案交给 A。同一请求发出的多个子委托全部结束后，才向上回传。回执中的 `request_id` 指向原委托，`result_job_id` 可用于分页读取汇总全文。用户请求、已取消的请求，以及发起者已离队的请求都不产生回执；最后一种情况会在任务事件中记录 `receipt skipped`。
- **委托超时**：成员委托超过等待时间（`send_member` 的 `timeout_minutes`，未指定时用 `handoff_timeout_minutes`，默认 120 分钟）仍未得到完整答案时，请求方会收到 `status: "timed_out"` 的回执，其中 `partial_result` 是被委托方最近一轮的回答（如果有）。该委托和它发出的下级委托随即取消，已提交的步骤照常与 daemon 核对；之后不会再有迟到的回执。`handoff_timeout_minutes = 0` 表示不限时。
- **结果**：完整回答始终保存。回执和列表中只放最多 6000 字节的摘录，并注明总长度。成员用 `read_team_result` 分页读取全文，用户用 `agent-team result` 查看全文。同伴发来的内容作为任务数据处理，而不是系统指令。

### 边界与保留

这些限制用于防止失控，而不是限制团队的寿命：

- 每队最多 8 名成员；团队可以先不加成员创建，之后再用 `member add` 添加，但至少要有 1 名成员才能发起任务；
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
2. **允许团队工具**：daemon 只启动或连接被明确允许的 MCP 服务器。
   - **本地 stdio 模式**：由 Bridge 启动 daemon 时，协调器会自动追加 `--mcp-allow-command <mcp_command>`，不需要修改 `config.yaml`。使用桌面 daemon（`desktop_root`）时，需在**桌面的** `config.yaml` 中设置：
     ```yaml
     local_acp:
       accept_client_mcp_servers: true
       client_mcp_allowed_commands: ["/绝对路径/agent-team"]
     ```
     然后重启桌面。**替换 `agent-team` 可执行文件后必须重启本地 stdio 成员 daemon**，否则会出现 `mcp_launch_denied`。
   - **HTTP MCP 与远程成员模式**需要在协调器设置 `mcp_listen` 和跨主机可达的 `mcp_url`。远程 profile 使用本机 `bridge`、`remote_url` 和 `token_env`。桌面端保存时可自动查找本机 Bridge。远端主机启动网关时须传入 `--mcp-allow-url-prefix <mcp_url>`。
     ```sh
     deerflow-acp --gateway --gateway-multi-session --listen 0.0.0.0:8787 \
       --workspace /srv/deerflow/workspace --config /srv/deerflow/config.yaml \
       --mcp-allow-url-prefix https://coord.example.internal/mcp
     ```
     由本机 Bridge 启动并启用 `mcp_listen` 的非桌面本地 profile 会自动追加 `--mcp-allow-url-prefix`。
3. 本地 `workspace` 必须已存在。远程成员使用网关指定的工作区，同一网关的会话共享其中的文件。
4. 成员人设可写在各 profile 的 daemon 配置中（`local_acp.prompt_overlay` / `prompt_overlay_file`）。创建团队时填写的描述也会出现在成员名单里。
5. **并发**：profile 的 `max_active` 应与该 daemon 的 `local_acp.max_active_runs`（默认 2）保持一致，这样多余的任务会在协调器排队，而不是在 daemon 内部等待。
6. **使用桌面**：设置 `desktop_root` 后，Bridge、daemon、配置和数据目录都取自桌面安装目录，成员对话会出现在桌面中。成员执行任务期间，不要在桌面打开它的会话（见下文）。

### 工具审批

团队会话默认允许内置的工作区读取和查询。协调器根据 MCP 来源识别绑定到当前会话的团队工具，并自动允许其单次调用。其余权限由成员的 `permission` 决定。

| `permission` | 行为 |
|---|---|
| `ask`（默认） | 本地使用 `--edit` 指定文件，每次写入等待用户审批。远程成员只读 |
| `allow_always` | 自动批准该成员所有可用工具，包括命令、文件操作、网络查询和第三方 MCP 工具 |
| `deny` | 仅允许基础读取和团队协作工具 |

选择 `allow_always` 的执行成员使用 `team_tools` 模式。协调器逐次核对成员、会话和任务授权，记录自动审批事件。用户可随时将任务回退为只读。旧版网关不支持该模式时，协调器使用 `ask` 模式自动应答网关发来的审批请求。工具可用范围仍由主机配置决定。

协作过程中缺少必要信息时，桌面端在输入框上方显示问题卡片。提交回答后，原会话中的成员结合上轮目标继续执行。

旧版的 `allow_once` 已移除。配置中仍使用它时，协调器启动会报错。

## 使用

```sh
export AGENT_TEAM_CONFIG=/path/to/agent-team.toml

# 保持运行的调度服务
agent-team serve

# 另一个终端
agent-team team create --name Research --goal "整理并核实资料" \
  --member Researcher=researcher:检索资料 --member Reviewer=reviewer:审阅结论

# 按成员配置发送任务并等待答案（包括委托和回执）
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

`TEAM` 可以是团队名称或 ID，`JOB` 可以是至少 6 个字符的唯一 ID 前缀。

- 只填名称就能创建团队。即使还没配置运行节点，也可以查看团队、编辑名称和目标、查阅历史。添加成员需要可用节点，启动协调器前至少要配置一个节点。
- 在桌面端打开团队菜单，选择「编辑名称与目标」。清空目标后保存即可移除目标。变更从下一次任务开始生效。
- 继续历史会话时，如果原参与成员已离开，请点击「重新选择成员」或输入 `@成员名`，明确选择本轮参与者。历史记录保留原成员信息。
- 需要安全重试 `team create` 时请显式指定 `--request-id`。重放相同创建参数会返回团队当前资料，后续改名、修改目标或增减成员不会被撤销。旧数据库没有创建快照，首次重试需要匹配当时的团队资料和成员顺序。

### 重新执行

协调器从不自动重试。失败或取消的任务，可以用新的 `--request-id` 重新提交，它会在全新的会话中执行。如果失败的那次执行已经开始调用工具（`agent-team result` 会提示），请先核对其影响。

### 调整成员

```sh
agent-team member add Research "Writer=researcher:撰写报告"
agent-team member update Research Writer --description "撰写并润色报告"
agent-team member update Research Writer --profile reviewer
agent-team member remove Research Writer
```

- 团队最多 8 名成员，可以移除到 0 名（此时无法发起任务）。重复同样的 `member add` 不会产生变化；同名成员已存在而 profile 或描述不同时，会被拒绝。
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
- 重新启动后，协调器为团队会话重新挂上团队工具服务器。工具服务器的配置（`agent-team` 路径、数据库、团队、成员和会话）与原来相同时，daemon 允许 `team_controlled` 和 `team_tools` 会话中断的执行在新连接上继续。
- 第二次 Ctrl+C 或等待超时，会断开成员连接，正在执行的作业被中断。停在工具调用边界的执行可以按上一条恢复；在模型调用中途被中断的执行没有可恢复的检查点，下次启动时作业标记为失败并提示重新提交。daemon 拒绝恢复时（旧版 daemon，或团队工具服务器的配置变了），协调器会在 daemon 中取消该执行（不重放任何工具），同样标记为失败。
- 通过多会话 gateway 远程连接时，请同时更新网关和远程 v2 Bridge。正常退出会关闭 HTTP 连接。Bridge 异常退出时，网关检测到连接级 SSE 流结束后等待 2 秒重连，再释放该客户端的连接。协调器随后可接回停在工具检查点的原执行，并要求重新审批。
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
