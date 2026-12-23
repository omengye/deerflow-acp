# DeerFlow Agent Team（Go，第一迭代）

参考 [bytedance/deer-flow](https://github.com/bytedance/deer-flow) 的 agent-teams 设计，把多个本地 DeerFlow Agent 组成一个团队。成员之间可以通过团队工具互相委托，结果以回执形式返回给发起者。每个请求都在新的、相互隔离的成员会话中执行。

协调器 `agent-team` 通过 Rust Bridge `deerflow-acp --protocol v2` 连接 Go daemon，按每个成员的配置处理工具审批。成员配置既支持本机 daemon 实例，也支持通过 `remote_url` + 内嵌 Streamable HTTP MCP（`mcp_listen` / `mcp_url`）连接不同主机上的 `--gateway --gateway-multi-session` 实例。原生回归测试同时验证本机直连、网关 stdio 和带鉴权的跨节点 HTTP MCP 传输。

## 工作方式

- **节点和角色**分别指定运行位置和职责。同一 profile 可承载多个成员，每个成员可单独绑定角色、模型和推理档位。
- **任务**包含一次 `send` 或 `task submit` 引发的委托和回执。`wait` 在发起成员处理完回执、仍有效的分支都结束后，返回该成员最后一轮的回答。超时分支可以继续核对取消结果，期间快照的 `unfinished` 仍大于零，文件写入租约保留，核对结束后即可验收。
- **隔离会话**在执行前确认节点、工作区、会话绑定和实际审批模式。回执回到发出委托的原会话。私密协调回合没有工具，正文不进入公开时间线。
- **工具权限**由执行节点根据子代理角色和宿主配置解析。节点和成员的审批上限以及宿主强制规则继续生效。
- **任务队列**按会话串行。等待审批、会话附加失败后的退避只影响当前会话。新提交和恢复执行共用全局及 profile 的 `max_active` 额度。等待人工审批时让出名额，批准后在有空位时继续。有空位时回执优先于普通新请求。作业使用入队时的 profile。
- **调度**每秒增量读取 `events`，唤醒相关 worker。有变更或名额释放时重新调度，空闲时定期兜底。委托超时检查按截止时间查索引，只为有到期委托的任务读取委托树。
- **幂等**：作业 ID 由团队、发送者（成员委托还包括其所在会话）和请求 ID 派生，并作为 ACP v2 `idempotencyKey` 提交。重试同一请求只会得到原作业；协调器在提交后崩溃，也不会让成员重复执行。
- **团队工具**：每个成员会话注入一个 MCP 服务器（`agent-team`），绑定到该成员和该会话，只在该会话的这一轮执行期间有效。本地 `stdio` 模式启动 `agent-team mcp`；当配置 `mcp_listen` / `remote_url` 时，`agent-team serve` 内嵌 Streamable HTTP MCP 端点（`<mcp_url>/<team>/<member>/<scope>`），并为每个会话作用域签发基于持久化密钥的确定性 Bearer Token：
  - `send_member` 仅供获得显式委托授权的普通任务使用。桌面协作统一由主持人分配步骤。
  - `submit_verdict` 仅供当前指定的独立复核人提交本次交付结论。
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
- `history_retention_days` 默认 90 天，设为 0 可永久保留。整条委托链结束并超过保留期后，协调器删除作业正文和答案，只保留请求 ID、去重指纹和整条链的最终状态。之后再用同一请求 ID 执行 `send --wait`，或用原请求 ID 执行 `wait`，会提示历史已过期，并返回原任务的退出码。

## 构建

```sh
cd integrations/agent-team
go build -o agent-team ./cmd/agent-team
```

需要 Rust Bridge `deerflow-acp`（ACP v2）和支持 `team_controlled` 审批模式的 Go daemon `deerflow-acpd`。直接运行 `deerflow-acp-go` 只支持 ACP v1，不能作为成员。

## 配置

复制 `agent-team.example.toml` 为 `agent-team.toml`，为每种成员配置一个 profile。要点：

1. 独立 daemon 分别配置各自的 `runtime_dir`。多个成员可以绑定同一个节点。共享存储域通过 `local_acp.storage_domain` 标识。无法排除重叠的写入需等待前一任务释放租约。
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

### 第三方 MCP

在节点的 `[profiles.<name>]` 中用 `external_mcp = { reports = "https://reports.example/mcp" }` 声明具名 Streamable HTTP 服务。服务名不能占用 `agent-team`，URL 不含凭据和查询参数。目标 daemon 必须独立允许该地址，本机可在节点的 `args` 中指定 `["--mcp-allow-url-prefix", "https://reports.example/mcp"]`。仅向信任的端点开放。协作任务按节点绑定的服务器和角色工具策略筛选，调用时再次核对服务名与原始工具名。服务目录随业务会话加载，协调回合不加载。修改端点会使原绑定失效。

### 工具审批

在「设置 → 子代理角色」中管理业务工具。桌面端团队成员选择执行节点上的角色。角色的 `tools: null` 继承宿主允许且节点可用的工具，`tools: []` 关闭业务工具，指定名称时只启用列表中的工具。禁用项优先。仅材料成员不绑定角色，审批为 `deny`，也不能读取工作区。普通成员缺少有效角色时预检失败。

### 权限模式

输入区可设置协作模式、工作目录和本次会话的审批模式。桌面本地会话和团队新会话都默认使用 **Auto**。本机节点上限为 `full_access`，新建成员继承所在节点。实际审批取当前会话、成员与节点中的最严格值。回复或重试沿用已核实的范围。角色、工作目录或模型路由变化后需要重新提交。

| 会话模式 | 配置值 | 范围内的工具调用 |
|---|---|---|
| Ask | `ask` | 尚未记住的操作需要确认，包括读取文件。 |
| Auto | `auto` | 常规操作直接执行。成员节点的独立 AI 审核器检查需要判断的操作，协调器按当前授权范围决定是否允许本次调用。敏感操作或审核依据不足时需要确认。 |
| Full Access | `full_access` | 授权范围内免确认。 |

本机团队的工作成员可以通过文件工具、Bash 或 PowerShell 读写明确指定的工作区外文档。读取需要工作区读取权限，写入需要完整的工作区写入权限（`writeDirectories` 包含 `.`）。只分配了特定文件或子目录的任务不能借此扩大写入范围。Auto 默认允许读写普通文档，敏感路径及其他高危操作仍需确认。文件工具使用本机绝对路径，修改已有文件需要版本匹配。命令中可识别的文件路径也受读写限制，任何单个文件的授权都不会同时批准一段脚本。

选择“本次允许”不会产生长期授权。团队可为符合条件的内置工具记住相同操作，匹配成员、执行节点、工作目录、角色权限、工具及参数，涉及文件版本时还须版本相同。授权可跨重启复用，在权限菜单选择“清除本团队记住的授权”或运行 `agent-team team clear-approvals TEAM` 可撤销。本地会话可选择按会话或按工作区记住，后者跨重启保留，可在权限设置中撤销。强制询问规则、敏感工作区和受保护凭据操作不提供长期授权。

节点或成员的内部限制 `deny` 只保留获准的基础读取与受控团队工具。所有模式均遵守宿主禁止规则、角色工具范围、文件目标和版本检查。协调步骤不使用工具。独立评审和事实核查保持只读，不能执行命令或再次委派。命令风险识别依赖规则匹配，无法识别任意脚本的所有副作用，工作目录也不能隔离本机命令。处理不可信项目时建议使用 Ask。

## 建队、授权与验收

先在独立空库上启动 `agent-team serve`。以下 PowerShell 示例使用节点 `researcher`。节点上需要有可编辑文本的 `implementer` 和只读的 `reviewer`。桌面端选择研发评审预设时可补齐本机缺失的角色。其他节点请先用 `profiles inspect` 确认角色和可用模型。

```powershell
agent-team profiles inspect researcher --json
$spec = @{
  completionPolicy = "implementation_review"
  members = @(
    @{ name="Developer"; profile="researcher"; role="implementer"; seat="lead"; slot="developer"; permission="ask" }
    @{ name="Reviewer"; profile="researcher"; role="reviewer"; seat="reviewer"; slot="reviewer"; permission="deny" }
  )
}
$team = $spec | ConvertTo-Json -Depth 8 -Compress |
  agent-team team create --name Reports --request-id reports-1 --members-json - --json |
  ConvertFrom-Json
$developer = $team.members[0].id
$reviewer = $team.members[1].id
$turn = @{
  body="更新报告并独立复核"
  memberIds=@($developer, $reviewer)
  expectedTeamRevision=$team.revision
  completionPolicy="implementation_review"
}
$plan = $turn | ConvertTo-Json -Depth 8 -Compress |
  agent-team task collaborate --request-id report-run-1 $team.teamId |
  ConvertFrom-Json
agent-team task timeline $plan.root
```

从时间线读取待审批 Job ID、`approvalVersion` 和单次批准选项 ID。核对实际工具、目标、版本和权限边界后，执行 `agent-team task approve JOB --version N --option ID` 或 `agent-team task approve JOB --version N --reject`。审批卡断线重建后必须使用新的版本。按原参数重试建队、提交协作均使用首次请求 ID。修改输入后使用新的 ID。

- **团队配置**通过 `member add --member-json -` 或 `member update --patch-json -` 提交，携带 `--expected-revision N`。变更 Lead 时对新主持人提交 `seat=lead` 和 `replaceLead=true`。轮次开始后成员、用途、模型路由和实际主持人固定。
- **协作请求**只提交正文、参与成员、完成策略、团队和节点版本，拒绝客户端传入授权范围或审批上限。独立命令行直派可通过 `send --grant-json -` 提交 `memberIds` 和 `grants`，委托还需要 `delegateTo`，可能转授的权限由 `delegable` 限定。
- **后台强制撤权**使用 `task restrict --run ID --expected-revision N --grant-json -`，从标准输入传入收紧后的单个成员授权。这里的修订是成员的策略修订，和团队修订、审批版本分别核验。
- **结果交付**按 `implementation_review`、`research_check`、`two_sides` 或 `free` 结算。研发与调研需由指定的独立成员通过 `submit_verdict` 复核最新交付版本。异机复核必须分享可读的完整变更内容和对应的产物修订。只有远端工具收据、无法重新核实文件版本时，不能认定预设通过。单人直派只交付该成员结果。

在研发与评审模式下，协调器在开发派单中用 `delivery=text` 指定查询、分析或建议等文字答复。服务端根据完整答复的摘要生成可复核版本。要求新增或修改文件时使用 `delivery=files`，未指定类型也按文件交付核验。实际发生的文件修改须有成功收据和可核验版本。返工不能把文件任务降为文字交付。两类交付都需要独立复核。提前派发复核或过早宣布完成时，协调器有一次根据缺项纠正的机会。

## 常用命令

```sh
export AGENT_TEAM_CONFIG=/path/to/agent-team.toml

# 保持运行的调度服务
agent-team serve

# 另一个终端使用前面创建的团队
agent-team send Reports Reviewer "阅读报告并总结" --request-id task-1 --wait
# 允许接单人修改工作区中的一个文件
agent-team send Reports "@Developer 更新调研报告" --edit reports/x.md --request-id task-2 --wait

agent-team wait <JOB>                  # 继续等待某个任务
agent-team watch [Reports]            # 实时查看变化
agent-team team show Reports [--all]  # 成员、未完成和最近的作业
agent-team result <JOB> [--json]       # 单个作业的完整回答
agent-team task approve <JOB> --version <N> --option <ID>   # 或 --reject
agent-team cancel <JOB>                # 取消 JOB 所属的整个任务
agent-team team update Reports --goal "新的目标"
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

`TEAM` 可以是团队名称或 ID，`JOB` 可以是至少 6 个字符的唯一 ID 前缀。

- 只填名称就能创建团队。即使还没配置运行节点，也可以查看团队、编辑名称和目标、查阅历史。添加成员需要可用节点，启动协调器前至少要配置一个节点。
- 在桌面端打开团队菜单，选择「编辑名称与目标」。清空目标后保存即可移除目标。变更从下一次任务开始生效。
- 继续历史会话时，如果原参与成员已离开，请点击「重新选择成员」或输入 `@成员名`，明确选择本轮参与者。历史记录保留原成员信息。
- 需要安全重试 `team create` 时请显式指定 `--request-id`。重放相同创建参数会返回团队当前资料，后续改名、修改目标或增减成员不会被撤销。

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
- 修改描述后，新轮次使用新描述，已提交的轮次继续使用原快照。
- 更换 profile 相当于换到另一个 daemon：成员必须没有未完成的作业。
- 移除成员前，发给该成员的作业（包括回执）必须已完成或取消。移除后，它不能再接收或发出请求；它此前发出、尚未完成的请求照常执行，结果保留在团队记录中，但不再作为回执送回。历史记录仍显示其名字，`team show` 会把它列在“Former members”中。
- 同名重新加入保留历史归属并生成新的成员代次。涉及原成员的待答问题需要重新确认身份。

## 停止与中断

- 取消已提交的作业时，协调器会核对原执行。若提交确认丢失，先通过 Bridge 的 `_deerflow/prompts/lookup` 按原会话和幂等键查询：已完成的执行会保留实际结果和工具记录，尚未受理的请求直接取消。无法确认执行状态时保留 `blocked` 和写租约。
- 第一次 Ctrl+C（或 SIGTERM）后，`serve` 不再启动新作业，等待已开始的成员作业结束，最多等待 `drain_timeout_seconds`（默认 600 秒）。排队的作业保留到下次启动。**正在等待用户审批的作业不会拖住退出**：它停在工具调用之前，daemon 保留检查点，下次启动时从检查点恢复并重新请求审批，不会重复提交。
- 重新启动后，协调器为团队会话重新挂上团队工具服务器。工具服务器的配置（`agent-team` 路径、数据库、团队、成员和会话）与原来相同时，daemon 允许 `team_controlled` 和 `team_tools` 会话中断的执行在新连接上继续。
- 第二次 Ctrl+C 或等待超时，会断开成员连接，正在执行的作业被中断。停在工具调用边界的执行可以按上一条恢复；在模型调用中途被中断的执行没有可恢复的检查点，下次启动时作业标记为失败并提示重新提交。绑定角色失效时，协调器取消原执行并读回终态。已确认中止的任务标记为失败，只有此时才释放写租约。
- 通过多会话 gateway 远程连接时，请同时更新网关和远程 v2 Bridge。正常退出会关闭 HTTP 连接。Bridge 异常退出时，网关检测到连接级 SSE 流结束后等待 2 秒重连，再释放该客户端的连接。协调器随后可接回停在工具检查点的原执行，并要求重新审批。
- 需要人工处理的执行（例如 `needs_reconciliation`）会标记为 `blocked`，原因写在作业中。处理后重启 `serve` 会再次检查。
- 同一数据库只能运行一个 `serve`。
- 一个会话同一时间只能被一个连接附加。作业执行期间不要在桌面端打开它的会话，否则作业会等待并重试。会话空闲时，协调器会断开与它的连接。

## 测试

```sh
go test -race ./...

# 使用真实 Bridge 和 daemon（本地假模型，不需要 API Key）
DEERFLOW_TEST_BRIDGE=/path/to/deerflow-acp DEERFLOW_TEST_GO_DAEMON=/path/to/deerflow-acpd \
  DEERFLOW_TEST_TEAM_MCP=/path/to/agent-team \
  go test -count=1 -run '^TestNativeTeam' -v -timeout=8m ./internal/service
```

`internal/fakeacp` 是脚本化的 ACP v2 daemon 替身，支持 `team_controlled` 审批模式，覆盖委托与回执、重复提交对账、审批、取消、按会话并行与回执优先的调度、变更流驱动的审批和取消、委托超时、停止时的收尾、等待审批的执行在重启后恢复，以及无法恢复的中断。`TestNativeTeamIntegration` 连接真实的 Bridge 和 daemon，验证单层与多级委托、会话隔离、团队工具的 MCP 来源、丢失提交确认后的取消核对、长回答、单文件写入审批，以及重启协调器后从审批检查点恢复执行。CI 在 Linux 和 Windows 上运行该测试。

## 桌面端任务接口

运行 `agent-team serve` 后，桌面客户端可以通过下列本地命令派单。`task show` 返回含 `schemaVersion: 1` 的 JSON。每次用户提交时生成一个 `--request-id`；网络或进程中断后，用相同参数重试即可。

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
