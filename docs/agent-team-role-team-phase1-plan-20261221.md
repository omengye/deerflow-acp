# Agent Team 阶段 1 实施方案 · 角色与节点解耦及多角色协作

**更新日期** 2026-12-22　　**状态** 一期已实施，桌面协作已采用角色工具继承　　**范围** Go Harness、Eino、ACP Bridge、Agent Team、Waku 桌面端

用户在默认 `desktop` 节点创建研发评审队，为成员绑定子代理角色并选择工作目录。开发人员按角色权限交付，独立评审人读取实际结果并复核。调研角色可只开放联网检索。修改角色并成功应用后，下一轮重新解析工具，成员不必重新绑定。

文中的字段、接口和状态规则是目标契约。源码链接用于定位实施入口，验收表描述必须取得的证据。文档中的 ID、摘要和模型名均为示例值。

## 1. 范围与架构决策

### 1.1 交付边界

- 阶段 1 只实现本方案定义的一套数据结构、请求格式和执行协议。以空库建队为起点，验证同一版本的重启、续问、断线恢复和幂等重试。
- 同一 Profile 支持多个成员。每名成员指定节点、角色、席位、模型和推理强度。新成员继承节点审批方式，已保存的更严上限继续生效。每个新请求拥有独立 ACP 会话，回执回到发出委托的会话。
- 复用宿主 `AgentConfig`、模型路由、Eino、持久化执行、工具审批和现有 Team 波次调度。角色可以在 `subagents.enabled=false` 时使用。Team 会话内关闭递归子代理。
- 本机、独立本地节点、远程网关共用同一执行契约。节点负责解析角色和实际工具，协调服务负责用户授权、成员调度、结果可见性和审计。
- 提供研发评审、深度调研写作、多视角评审三套预设，以及角色补齐、另存模板、成员编辑、显式 Lead 和按 `@` 限定参与者。
- 依赖关系使用现有波次和少量完成条件表达。通用 DAG、异构 Agent 直连、Git Worktree 自动隔离与自动合并留给独立项目。

### 1.2 分层与职责

| 对象 | 决定的内容 | 约束 |
|---|---|---|
| Profile 运行节点 | 连接、工作区、节点审批上限、并发额度 | 由用户配置，模型不能选择连接或凭据 |
| Role 专业角色 | 系统指令、模型默认值、工具和技能上限 | 宿主解析，成员仅引用角色名 |
| Seat 团队席位 | `lead`、`worker`、`reviewer` 的分工 | 主持人没有额外操作权限。桌面协作中的独立评审和事实核查禁止修改工作区，普通工作步骤继承角色权限 |
| Team Definition 团队定义 | 有序成员、目标、预设、完成条件 | 用户编辑，具有并发修改检测 |
| Team Run 一轮协作 | 参与者、Lead、配置与授权上限、完成条件 | 提交后固定，多波共享 |
| Job 执行步骤 | 任务正文、执行用途、波次、尝试号、授权子集 | 由调度器从本轮快照派生 |
| Session Binding 会话绑定 | 节点确认的实际模型、角色修订、工具策略和审批模式 | 首次提交前持久化，断线后逐项核实 |

```mermaid
flowchart TD
    UI["TeamWorkbench · 预设 / 成员 / 协作请求"] --> CLI["agent-team CLI"]
    CLI --> DB[("Team SQLite · 定义 / 快照 / 步骤 / 审批 / 结果")]
    DB <--> S["agent-team serve · 调度及审批"]
    CLI -->|只读预检| B["ACP v2 Bridge · 本地或网关"]
    S <-->|绑定 / 提交 / 查询 / 恢复| B
    B <--> H["Go Harness · 角色目录 / 配置 / 持久化执行"]
    H --> E["Eino · 工具发现 / 调用 / 检查点"]
    E <-->|按会话绑定| T["团队 MCP · stdio 或 HTTP"]
    T --> DB
    UI -->|本机角色编辑| CFG["受版本控制的宿主配置"]
    CFG --> H
```

### 1.3 跨模块约束

| 当前实现入口 | 阶段 1 决策 | 验收 |
|---|---|---|
| [桌面提交](../desktop-app/src/app/team/workflows.rs) 与 [分步入队](../integrations/agent-team/internal/store/plans.go) | 客户端提交任务和参与者，执行节点按角色和当前工作目录生成授权，执行时逐项复核 | A01–A06 |
| [任务策略](../integrations/agent-team/internal/team/model.go#L281) 可将初始只读任务开放为全工具 | 审批策略只能决定已获授权操作的批准方式 | A03、A07 |
| [动态 MCP](../go-harness/internal/engine/eino/prepared.go#L450) 与静态工具分别装配 | 复用一份可执行的权限策略，检查发现、调用及恢复 | B01–B06 |
| [检查点恢复](../go-harness/internal/engine/eino/engine.go#L455) 会重建已保存的角色目录 | 恢复前独立读取当前生效定义，并在授权提交时复核 | C01–C05 |
| [审批拒绝](../integrations/agent-team/internal/acp/turn.go#L71) 发出 `cancelled` | 明确拒绝使用 `reject_once`，按持久化执行状态结算 | C06–C10 |
| [分步调度](../integrations/agent-team/internal/store/collaboration.go#L112) 动态创建任务，[共享上下文](../integrations/agent-team/internal/store/context.go#L12) 实时读取成员 | 一轮一份参与者快照，协调回合与业务回合分离 | D01–D08 |
| [非模型配置摘要](../go-harness/internal/launch/config.go#L738) 包含角色定义 | 新增角色目录原子发布路径，确认节点已生效再建队 | F01–F05 |

## 2. 工具能力、资源范围与审批

### 2.1 三次判断，顺序固定

1. **角色能否使用该工具**。先核对宿主工具身份与策略，再叠加执行节点上的角色配置、技能子集和具体步骤限制。硬性拒绝优先。
2. **本次任务能否操作该资源**。对工具的真实来源、操作类别、规范路径或网络能力做参数级校验。没有授权的操作不进入审批队列。模型生成的任务内容、工具参数和团队消息不能产生授权。
3. **谁可以批准这一次操作**。依照节点与已保存的成员审批上限、运行期间的撤权及宿主强制规则决定拒绝、人工确认或单次自动批准。每次调用独立审计。

从工具目录到实际执行都使用同一判定。模型可以看到工具的必要条件是该工具存在至少一类允许的参数。具体参数必须在执行前再次校验。

### 2.2 资源授权契约

桌面协作只提交任务意图、参与者、完成条件和预期版本。协调器按节点批量预检，由执行节点基于 `team_only` 或 `shared` 角色生成 `roleGrant`。`tools: null` 继承可用业务工具，空列表关闭业务工具，非空列表按精确名称匹配，禁用项优先。协调器保存授权、策略修订和计划摘要。回复与重试复用已有边界。独立 CLI `send` 仍可指定范围。

| 字段 | 范围及约束 | 默认值 |
|---|---|---|
| `readWorkspace` | 节点工作区内的内置读取工具，调用时仍逐个核实角色允许的工具名称 | 依角色解析，协调及仅材料关闭 |
| `writeFiles` | 明确的工作区相对文件列表，仅对允许的创建、写入、文本替换生效 | 空列表 |
| `writeDirectories` | 可编辑角色使用 `["."]`，覆盖节点当前工作目录与子目录。校验目标和版本 | 按步骤与角色生成 |
| `webTools` | 节点仅纳入已就绪且角色允许的 `web_search`、`web_fetch` | 按节点解析 |
| `extraTools` | 宿主与角色允许的其他业务工具，包含符合条件的命令与技能 | 按节点解析 |
| `mcpServers` | 绑定节点配置声明的外部 MCP 服务，执行时再次校验实际工具身份和来源 | 协调和独立复核禁用 |
| `delegateTo` | 普通成员委托模式允许的目标成员 ID 集合。可选 `delegable` 按目标列出可转授的资源子集。桌面集中调度两项固定为空 | 空列表 |

**文件约束**

- 使用 [工作区文件工具](../go-harness/internal/tools/workspace.go) 和 [桌面文件工具装配](../go-harness/internal/tools/workspace_migration.go#L176) 的真实名称。`write_file`、`edit_file`、`str_replace` 走相同的目标检查，当前[桌面默认工具配置](../resources/desktop-default-config.yaml#L141) 包含 `str_replace`；`go-harness` 侧 [运行时 Team 权限判定](../go-harness/internal/runtime/config.go#L203) 同步补齐 `str_replace`，并默认拒绝未授权的 `move_path`、`delete_path`。
- 由 daemon 对照实际工作区解析工具参数，返回规范相对路径和工作区标识。拒绝越界、路径别名绕过、指向授权范围外的链接以及无法可靠验证的路径。Windows 按实际文件系统处理盘符、大小写和目录联接。检查与打开文件使用相同安全根。
- 创建文件使用仅创建语义。修改已有文件绑定 `expected_version`，版本不符需重新读取并形成新请求；[workspace_migration.go](../go-harness/internal/tools/workspace_migration.go#L186) 的 `write_file` 在 `append=true` 且目标已存在时同样强制校验 `expected_version`。改名、移动、删除和覆盖其他目标不从文本编辑授权推导。
- 命令、脚本和第三方 MCP 可能产生超出文件范围的效果。`extraTools` 不能重复声明文件、检索、委托等已有专门规则的工具。授权内的本机命令和技能脚本遵循节点与成员的审批设置。宿主禁止、强制确认、敏感工作区及凭据规则优先。`bash` 与 `execute` 共同遵守两者的禁止和询问规则。继承的外部 MCP 调用如无宿主显式允许规则，需要单次确认。无法界定副作用的工具参与写租约竞争。独立复核禁止这些操作。
- 远程节点由远端 daemon 校验实际工作区，协调器核对返回的节点和工作区身份。远端路径不能在本机计算租约。节点无法证明目标范围时，该节点不可领取对应修改任务。

**并发写入**

`nodeId` 由 daemon 首次启动时生成，写入 `harness.db` 新建的 `meta` 表，跨重启稳定。宿主按 `sha256(storageDomain + "\x00" + canonicalWorkspacePath)` 生成 `workspaceKey`，不使用 Profile 名、会话 ID 或连接别名。`storageDomain` 缺省取 `nodeId`。同一 daemon 的多个 Profile 指向同一规范目录时得到相同的键。不同数据目录下的 daemon 可拥有不同的 `nodeId`，仅凭键不同不能断定存储互相独立。

- 同一协调库在一个写事务内检查所有活跃写租约并登记持有者。`workspaceKey` 相同必冲突。本机多个 daemon 还要按已核实的本机规范根检查相同目录和父子目录。比较依据随租约持久化，服务重启后仍可判定。
- 跨主机共享存储通过宿主 `local_acp.storage_domain` 声明同一存储域。同域挂载根不同且无法对齐时按整个域串行。未声明域且无法证明存储互相独立时也禁止并行写入。远端只返回判定所需的域标识及可比性，不让协调器推测远端物理路径。
- 租约覆盖不同 Profile、团队、线程和并发进程。具备写能力的步骤在提交前取得租约。无冲突的只读任务可以并行，依赖写入结果的评审必须等写入结算。冲突步骤排队并让出执行名额。

租约记录 `workspaceKey / jobId / attempt / generation`。等待审批或结果待核对期间保留租约。收到终态且副作用已核对后按持有者和代次释放，再开始下一步骤。回执需要写入时重新竞争租约。服务重启先核对执行状态，禁止仅凭超时抢占。独立协调库或外部编辑器不共享此锁，文件版本检查始终有效。

### 2.3 审批上限及运行期间变更

`deny < ask < allow_always`。桌面新建本机节点默认自动批准。配置缺省为 `ask`，成员留空继承节点。未知值拒绝保存。成员设置页不提供单独的工具或权限编辑入口。

- 本轮初始上限为提交时节点权限与成员权限的较低者。任务可进一步收紧。
- 每次准备步骤、收到工具请求、消费人工决定、恢复执行时重新检查节点身份和权限。有效上限取初始上限、已记录的最严格上限、当前节点上限中的最低值。已观察到的收紧持久化并递增策略修订。
- `task restrict` 和工具授权消费在同一协调库内按 `policyRevision` 串行判定。Team 受管会话对可撤销的工作区读取也通过 `session/request_permission` 逐次核实，不走[节点本地直接允许](../go-harness/internal/runtime/config.go#L201)。符合条件的基础读取由协调器单次应答，无需弹窗。宿主强制人工确认时仍按下表审批。断线期间不凭缓存执行。撤权先提交则该次调用拒绝，已消费的调用按实际收据核对。
- 节点缺失、配置读取失败、身份变更时停止自动放行。节点换址、换工作区必须重新预检。提升权限只影响下一轮，当前轮需要扩大授权时由用户重新提交。撤销操作立即使未消费的决定失效。
- 宿主强制人工确认的操作必须携带 `requiresHuman` 标记。Team 自动应答不得覆盖该标记。凭据填写等专用交互缺少受支持通道时拒绝执行，禁止通用批准代替。

| 调用类别 | `deny` | `ask` | `allow_always` |
|---|---|---|---|
| 已允许的基础读取、团队上下文与结果读取 | 允许 | 允许 | 允许 |
| 仅向本步指定产物提交复核结论，且通过第 5.2 节校验 | 允许 | 允许 | 允许 |
| 已授权的写入、网络检索、额外工具或委托 | 拒绝 | 逐次人工确认 | 逐次自动批准并审计 |
| 宿主明确要求人工确认 | 拒绝 | 人工确认 | 人工确认 |
| 超出范围、身份不明、硬性禁止 | 拒绝 | 拒绝 | 拒绝 |

`deny` 只允许获准的基础读取与必要的团队证据操作。宿主禁止或强制确认优先。`review` 和 `fact_check` 只允许获准的读取、检索与证据操作，禁止写入、命令、技能执行和委托。普通协作和直接指派按角色执行，不因成员担任评审席位而永久只读。

### 2.4 对现有授权代码的调整

- [worker.go](../integrations/agent-team/internal/service/worker.go) 的 `freeze`、等待审批、消费决定与 `permission` 使用一套决策函数。移除节点提权后直接代答待审批项的行为。
- [policy.go](../integrations/agent-team/internal/store/policy.go)、[lifecycle.go](../integrations/agent-team/internal/store/lifecycle.go) 与 [配置与连接身份](../integrations/agent-team/internal/config/config.go) 分别处理范围、审批和连接校验。禁止根据 `revision == 1` 放开工具，禁止 `FreezeWithTools` 扩大只读任务。`task policy`、审批接口及桌面撤权统一使用相同的子集校验，不能从旁路重新授予权限。
- [CLI 授权入口](../integrations/agent-team/cmd/agent-team/desktop.go) 和 [任务派发](../integrations/agent-team/internal/store/plans.go) 使用成员快照与执行节点生成的授权，不再只传 Profile 和单个 Target。审批摘要由 daemon 提供可信工具身份和规范目标，协调器不能仅凭标题或模型填写的描述批准。
- [worker.permission](../integrations/agent-team/internal/service/worker.go#L554) 对本机和网关使用同一套授权与绑定检查。删除单文件自动审批旁路和[单文件授权专用的 GatewayKey](../integrations/agent-team/internal/config/config.go#L353)。本机、网关和 HTTP MCP 的正常审批与恢复都要通过验证。

## 3. 数据模型与一致性

### 3.1 身份和快照边界

一次用户提交生成一个 `teamRunId`，同一侧栏线程可以包含多轮。每个分派步骤生成独立的 `root`，每个请求拥有一个 `scopeId`。回执引用请求方的 `scopeId`。一次 ACP prompt 对应一个 `executionRunId`。禁止把 Team 轮次 ID 与 daemon 执行 ID 混用。

| 落点 | 目标字段或对象 | 写入与读取规则 |
|---|---|---|
| `teams` | `id, name, goal, revision, presetId, completionPolicy, creationFingerprint` | 修改成员、席位、团队目标或完成条件时同步递增 `revision` |
| `members` | `id, incarnation, name, profile, role, seat, permission, model, reasoningEffort, description, seq, removedAt` | 重新加入同名成员分配新 `incarnation`，既有请求不可引用新身份 |
| `task_runs.data` | `RunSnapshot`、步骤进展、完成条件证据、当前产物修订 | 将固定快照和变动进度分开序列化。仅进度可更新，写入时检查快照摘要和进度修订 |
| `run_roots` | `root → teamRunId` | 每次尝试的根任务都关联本轮，拒绝跨团队引用 |
| `jobs` | `root, scopeId, memberId, kind, executionKind, stepPurpose, artifactRevision, wave, attempt, snapshotId, grantId, bindingId, sessionId, messageId, executionRunId` | 请求冻结执行用途与授权引用。普通、超时回执引用请求方绑定。`jobs.permission` 仅存待审内容 |
| `task_policies` 与成员授权记录 | `grantId, snapshotId, memberId, incarnation, resources, initialCeiling, currentCeiling, policyRevision, revokedAt` | 按本轮成员隔离，步骤只能取子集。撤权、审批失效及审计在同一事务内发生 |
| `session_bindings` | `scopeId, sessionId, nodeId, workspaceKey, bindingId, planDigest, bindingDigest, effectiveConfig, state` | `scopeId` 唯一，节点与会话组合唯一。绑定成功后禁止原地替换 |
| `workspace_leases` | `workspaceKey, storageDomain, jobId, attempt, generation` | 工作区唯一，同步保存第 2.2 节所需的冲突判据。精确文件租约仍可用于目标校验 |
| `job_outputs` 与结果共享记录 | `resultJobId, teamRunId, wave, visibility, attempt, artifactRevision, totalBytes` | 完整正文与可见范围分开。发布与步骤终态一起提交 |
| `events` 与审批记录 | 任务、会话、执行、工具调用、授权修订、决策来源、结果、原因 | 每项批准可追溯。日志只保留脱敏信息，不写入凭据、完整系统指令或未脱敏工具参数 |

字段名以接口语义表示，SQLite 使用项目的下划线命名。沿用 [Team 存储](../integrations/agent-team/internal/store/store.go) 的事务和 WAL。声明成员与授权、绑定与 scope、结果与任务的关联约束。为待运行步骤、工作区等待者、同轮结果和未消费审批建立索引。活跃成员的 Lead 使用条件唯一索引约束 `team_id`，条件为 `seat='lead' AND removed_at=''`。

[Team 建库入口](../integrations/agent-team/internal/store/store.go#L29) 直接创建完整表和索引。把仍需使用的 scope、审批、超时字段、`jobs_scope` 和[委托时钟及两个到期索引](../integrations/agent-team/internal/store/timeouts.go#L38)纳入初始定义，再移除启动时的补列、数据重建和删表分支。重复打开同一库不改写任务、租约或时钟。遇到无法识别的库结构时停止打开并给出诊断，禁止自动删库、重置或覆盖。Harness 的角色、绑定和节点字段同样由建库流程直接创建。

普通 `send` / `task submit` 没有桌面波次时，也为请求树建立一次执行快照，根请求和允许委托的目标使用同一参与者集合。不得把它误判为桌面集中调度。快照独立于可变的成员记录，保存期限覆盖所有关联执行、回执及结果核对。

### 3.2 成员校验与编辑

- 使用 [Team 领域限制](../integrations/agent-team/internal/team/team.go) 与 [成员校验](../integrations/agent-team/internal/store/teams.go)。最多 8 人，允许空白团队，执行时至少 1 人。成员名去首尾空格，按大小写折叠后队内唯一。描述最多 500 个 UTF-8 字节。
- 集中协作必须绑定有效角色。仅材料成员可留空，固定 `permission=deny` 和 `readWorkspace=false`。非空使用 [ValidAgentName](../go-harness/harness/agents.go#L49) 的规则 `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`，且必须在所选节点可用于 Team。`seat` 缺省 `worker`。权限只接受第 2 节的枚举或继承。
- `model` 使用节点公开的 ACP 选择值，单行且不超过 256 个字符。显式 `reasoningEffort` 必须在最终模型公布的选项内。禁止在 Team 存储供应商地址、密钥或模型调用凭据。
- `member update` 使用 `expectedTeamRevision`。字段缺省为不修改，可选覆盖传空串为清除。`replaceLead=true` 在同一事务内将原 Lead 降为 Worker，再指定新 Lead。并发修改返回冲突和最新修订。
- 编辑后的配置作用于后续新轮次。运行中的步骤、协调提示和 `read_team_context` 全部基于本轮快照。移除参与中的成员或更换其节点前，必须先停止并结算相关执行，检查范围覆盖波次间隙、回执及待核对任务。紧急撤权经后台 `task restrict` 执行，无需修改成员。
- 每次编辑以最终序列化内容复核共享上下文预算。成员列表和能力摘要过大时在提交前报错。

### 3.3 三个冻结点

| 时机 | 冻结内容 | 事务及竞态处理 |
|---|---|---|
| 本轮提交 | 目标、参与成员及顺序、身份代次、Lead、角色修订、模型选择与来源、初始审批上限、授权、预设完成条件、节点身份、预检摘要 | 先在数据库事务外批量预检，再在同一事务内检查团队修订、写快照、首步、映射和事件。节点配置在会话绑定时再次比对 |
| 步骤入队 | 本轮快照引用、回合类型、步骤用途、复核目标修订、任务正文、可见前序结果、有效范围、波次、尝试号 | 在消费协调决定的同一事务内生成整波任务。`startStep` 从快照取值，重查撤权与身份，不读取可变配置代替快照 |
| 会话首次提交前 | 节点实际返回的最终配置、角色与模型修订、工具及技能约束、审批模式、会话和作用域 | 先记录待绑定状态。收到确认后，在单一事务中写绑定、冻结输入并进入 `submitting`。禁止在 SQLite 写事务中等待网络调用 |

普通回执和超时回执均从发起委托的请求查找 scope 所有者。校验 `teamId + root + scopeId + memberId + incarnation` 后继承该会话绑定与当前收紧后的授权。回执拥有独立 Job ID 和执行 ID，不复制接单人的权限。委托完成、结果发布和回执入队具备事务唯一性，超时后迟到的结果不能重复回传。实施入口见 [jobs.go](../integrations/agent-team/internal/store/jobs.go)、[receipts.go](../integrations/agent-team/internal/store/receipts.go)、[context.go](../integrations/agent-team/internal/store/context.go)。

### 3.4 幂等、重试与故障边界

1. 建队以 `requestId` 唯一。对规范化后的团队名、目标、成员顺序和全部选项、完成条件、节点映射生成单一请求指纹。相同键和相同输入返回原团队，不同输入返回 `request_conflict`。无需因节点暂时离线重新创建已成功的团队。删除[按当前成员反推空指纹](../integrations/agent-team/internal/store/teams.go#L58)的分支。即使成员已被编辑，重试仍依首次持久化的指纹判断。
2. 发起协作按 `teamId + requestId` 去重。指纹包含线程、正文、参与顺序、授权、执行方式和回复目标。先查重，再执行预检和修订校验，提交事务中再次查重。不能把重试时才产生的动态值写入请求指纹。
3. 派发键由 `teamRunId + stepIndex + attempt` 确定。网络重试、进程重启复用原 Job 和 `idempotencyKey=jobId`。人工重新尝试产生新 attempt，保留原步骤与审计。已有外部效果或结果不明时必须先核对，不允许静默重做。
4. 会话提交响应丢失后，用 [LookupPrompt](../integrations/agent-team/internal/acp/client.go#L344) 查询原会话和原键。已接收则附加原执行，确认未接收才可在相同绑定上重发。查询失败进入待核对，严禁另开会话重复提交。
5. 清理结果时先检查活动引用和待核对执行。已清理的结果返回 `result_expired`，不能以截断摘要冒充全文。请求去重记录独立保留。

## 4. Go Harness 与 ACP 会话绑定

### 4.1 角色目录与会话字段

复用 [AgentConfig](../go-harness/harness/agents.go)、[角色注册表](../go-harness/internal/agents/registry.go) 与 [模型目录](../go-harness/internal/engine/eino/model_catalog.go)。注册表始终构建。增加 `usage` 属性，值为 `shared`、`team_only`、`subagent_only`（YAML 省略时默认 `shared`）；同步更新三处强白名单校验：[configschema](../go-harness/internal/configschema/models_agents.go#L83)、[agents 解码器](../go-harness/internal/agents/config.go#L17)（`KnownFields(true)`）及 [桌面角色设置](../desktop-app/src/app/deerflow_settings/roles.rs#L7)（`KEYS` 与编辑表单）。自动创建的预设角色使用 `team_only`，普通子代理枚举与后台委派必须过滤它们。内置角色仅按宿主允许的用途出现。

| 宿主落点 | 实施内容 |
|---|---|
| [会话类型](../go-harness/harness/types.go) 与 [会话存储](../go-harness/internal/runtime/store.go) | `harness_session_configs` 保存角色名、角色修订、显式模型与推理覆盖、最终选择、来源、绑定引用和配置修订。统一列清单与扫描顺序 |
| [运行时配置](../go-harness/internal/runtime/config.go) 与 [服务](../go-harness/internal/runtime/service.go) | 配置选项、选择校验、重新解析与一次提交共用同一目录快照。普通会话修改时检查会话所有者、空闲状态与待恢复执行 |
| [执行读取](../go-harness/internal/runtime/executions.go#L175)、[后台读取](../go-harness/internal/runtime/background_store.go#L522)、[技能学习读取](../go-harness/internal/runtime/skill_learning_roots.go#L98) | 对齐所有独立查询与 `scanSession`。新建、列表、加载、BeginExecution、后台会话、技能学习各有往返测试 |
| [执行配置摘要](../go-harness/internal/runtime/executions.go#L95) 与 [turnItem](../go-harness/internal/engine/eino/turn_loop.go#L27) | 将角色身份、修订、绑定摘要和最终配置纳入执行身份，校验覆盖直接执行与恢复 |
| [模型装配](../go-harness/deerflow.go)、[扩展装配](../go-harness/extensions.go) 与 [记忆采集](../go-harness/memory_source.go#L14) | 共享目录、解析器和受限技能快照。Team 不注入、不提取个人记忆。`memoryInputCapture` 必须排除 `req.Session.TeamControlled()`（防止桌面默认 `single_user=true` 异步入队）。[输入采样](../go-harness/internal/runtime/store.go#L301)、[常规结算](../go-harness/internal/runtime/store.go#L420)和[执行生命周期结算](../go-harness/internal/runtime/executions_lifecycle.go#L123)都要跳过 Team 的 `s.Learning` 与 `CaptureSkillOracle` |

普通会话通过 `session/set_config_option` 的 `configId=role` 选择允许的通用角色，选项类型 `select`，清除值采用 `@none`，与合法角色名分离。角色名 `default` 可以正常绑定。`reasoning_effort` 与 `thinking_enabled` 的默认选项值为 `"default"`。`roleMeta` 仅公开说明、用途、内置标记、模型与推理默认值、修订和能力摘要。Team 受管会话由下述原子绑定接口配置，绑定后外部配置修改、切换模式或启用子代理均拒绝。

### 4.2 选择优先级与修订

- 最终模型取 **成员显式选择 > 角色默认 > 节点默认**。`inherit` 表示该层未选。记录 `member / role / profile` 来源，不能用 `Session.Model` 是否为空推断显式选择。清除角色或覆盖时从原始选择重新解析，禁止残留上一角色的默认值。
- 按 [配置模型路由](../go-harness/internal/launch/config.go#L607) 将 YAML 名称映射到节点公布的 `choice.value`。同一供应商模型 ID 可以对应多条路由。预检和绑定比对稳定路由标识与修订，防止默认路由切换后用相同字符串选错供应商。
- 确定最终模型后再校验 `thinkingMode`、`reasoningEffort`、Temperature 与 MaxTokens。显式无效直接拒绝。角色推理默认与成员覆盖模型不相容时，预检明确列出冲突，要求用户清除或改选。温度和输出上限进入 [modelLifecycle.settings](../go-harness/internal/engine/eino/lifecycle.go#L182)，推理配置走 [sessionTuningWith](../go-harness/internal/engine/eino/session_thinking.go#L15)。输出上限取全部已设置限制的最低值，并受本次预算约束。
- `catalogRevision` 用于缓存与并发发布。`roleRevision` 由该角色规范化定义、用途及实际继承的角色级默认项生成，保留空集合与继承的区别。无绑定采用明确的无角色标识。
- `planDigest` 表示节点解析出的角色修订、有效模型路由及调优、能力上限、技能选择、工作区、回合用途和初始策略。将预检时允许的步骤用途集合纳入该摘要。`bindingDigest` 再绑定实际会话、scope、服务端确定的 `stepPurpose`、复核目标 `artifactRevision`、已确认的团队工具来源和审批模式。动态工具实例由调用时的工具标识与固定资源记录核验。
- 修订依据稳定的语义字段生成。集合排序去重，有业务意义的顺序保留。排除凭据、时间戳及无关角色。摘要用于一致性检查，授权仍由节点与协调器独立执行。

### 4.3 节点能力查询和绑定接口

在 daemon 的 ACP 初始化元数据 `team` 下公布下列目标方法。Bridge 已提供[已声明扩展方法收集](../bridge/src/v2/extensions.rs#L60)和[请求转发](../bridge/src/v2.rs#L442)；但远程网关 [gateway.rs](../bridge/src/gateway.rs#L277) 的 `rewrite_message_workspace` 目前仅改写 5 个 `session/*` 方法的 `cwd`，**必须同步扩展为 `_deerflow/team/capabilities` 与 `_deerflow/team/resolve` 改写 `cwd` 为网关工作区**（`_deerflow/team/bind` 直接以已创建受管会话持久化后的 `session.CWD` 为准，不信任客户端另传路径）。实现时验证初始化、响应、错误及嵌套元数据经过 stdio 与网关的实际形态。Team 读取 v2 命名空间 `io.github.omengye.deerflow/extensions`。通道缺少必需的 `team` 扩展方法时，预检列出缺失方法并阻止该节点接收任务。

| 能力字段与方法 | 请求要点 | 响应与副作用 |
|---|---|---|
| `capabilitiesMethod` · `_deerflow/team/capabilities` | 节点工作区引用 | 只读返回节点身份、工作区标识与存储域判据、目录修订、角色、模型、推理选项、支持的授权类型、可用与缺失能力。禁止创建临时会话、调用模型或执行工具 |
| `resolveMethod` · `_deerflow/team/resolve` | 批量成员选择、步骤用途、`inheritRole`、审批上限和工作区 | 继承时返回 `roleGrant`、`effectiveConfig` 与 `planDigest`。绑定时重新核对规范化范围、角色修订与摘要 |
| `bindMethod` · `_deerflow/team/bind` | `sessionId, scopeId, bindRequestId, expectedConfigVersion, expectedPlanDigest, stepPurpose, artifactRevision` 及完整选择与授权上限 | 校验连接所有者、空会话、实际 MCP 身份和工作区。原子持久化最终配置与绑定，返回 `bindingId, bindingDigest, effectiveConfig, configVersion` |
| `bindingMethod` · `_deerflow/team/binding` | `scopeId` 及 `sessionId` 或 `bindRequestId` | 验证调用方对该作用域的访问权，只读返回待绑定会话或持久绑定、当前角色有效性和执行可恢复性。用于超时查证、回执或重连 |

`effectiveConfig` 至少包含 `nodeId, workspaceKey, executionKind, role, roleRevision, model, modelSource, routeRevision, reasoningEffort, effortSource, thinkingMode, modelSettings, toolPolicyDigest, skillPolicyDigest, approvalMode, subagents`。预检确定可授权上限。绑定时在 `effectiveConfig` 中写入实际 `stepPurpose` 和复核目标 `artifactRevision`。步骤用途必须在预检允许集合内，协调和自由协作无指定用途时留空。`review` 和 `fact_check` 必须指向已交付的修订，其他步骤不传复核目标。执行时复核实际工具和目标。`planDigest` 固定初始上限，收紧记录单独按 `policyRevision` 生效。后续绑定即使复用原摘要也要取当前更小的范围。远端不可用时不得从本机配置推算远端结果。

### 4.4 会话初始化与再次附加

```mermaid
sequenceDiagram
    participant S as Team 服务
    participant B as ACP v2 Bridge
    participant D as Go daemon
    S->>S: 持久化 scope 与 bindRequestId
    S->>B: session/new（受管标记、工作区与所需 MCP）
    B->>D: 创建会话
    D-->>S: sessionId、configVersion、configOptions（经 Bridge）
    S->>S: 关联待绑定会话
    S->>B: _deerflow/team/bind（选择、授权、预检摘要）
    B->>D: 校验身份并原子绑定
    D-->>S: bindingId、bindingDigest、effectiveConfig（经 Bridge）
    S->>S: 核对各项并持久化绑定、冻结输入
    S->>B: session/prompt（idempotencyKey = jobId）
    B->>D: 持久化接收后执行
    D-->>S: messageId、执行状态、工具审批及结果（经 Bridge）
```

1. 每个请求由 scope 所有者创建会话。在 `session/new` 的 v2 扩展元数据 `_meta["io.github.omengye.deerflow/extensions"]["teamSession"]` 传入 `scopeId, executionKind, bindRequestId`（经 [wire_metadata](../bridge/src/v2/extensions.rs#L39) 映射为 daemon 侧 `_meta["deerflow"]["teamSession"]`，并确认 [bridge/src/v2.rs](../bridge/src/v2.rs#L233) 的请求/响应类型转换保留顶层 `meta`）。[daemon 创建入口](../go-harness/internal/acp/agent/agent.go#L384) 从原始 `raw` 解析 `_meta.deerflow.teamSession`，核验调用方和工作区并持久化受管标记；[sessionResponse](../go-harness/internal/acp/agent/agent.go#L594) 在 `includeID=true` 分支回显 `_meta.deerflow.teamSession`（含 `configVersion` 和受管状态）。未确认受管或未完成绑定前禁止执行。协调回合不挂业务 MCP。绑定时一次处理角色、模型、推理强度、回合、范围、子代理开关和审批模式，避免多个配置调用之间产生半配置状态。
2. 只读与协调回合使用 `team_controlled`。需要文件审批、联网或扩展操作的业务回合使用 `team_tools`，包括 `ask`。两者都保持 Team 隔离。`team_tools` 仅代表把请求交给协调服务裁决，绝不代表自动同意。绑定失败不切换到普通会话模式。
3. 每个请求在创建会话前持久化 `bindRequestId`，节点按调用方、scope 和该标识约束唯一待绑定会话。重复同一请求返回相同结果，参数变化报冲突。响应丢失先查询绑定。无法确认的会话不可提交。针对创建成功但尚未写入本地会话 ID 就崩溃的情况，使用预先持久化的 `bindRequestId` 从当前节点查回待绑定会话。仅可清理确定由本次创建且从未接收 prompt 的会话。`session/close` 只是分离，清理使用明确删除操作。
4. [Service.session](../integrations/agent-team/internal/service/service.go#L527) 和 [ResumeSession](../integrations/agent-team/internal/acp/client.go#L305) 对新建、已打开、断线附加、回执都验证实际绑定。核对节点、工作区、scope、角色修订、最终模型、推理、工具摘要和审批模式。调用方身份来自宿主已认证的连接和受管的会话归属，重连时重新验证。Profile 名、scope ID、`bindRequestId` 或客户端计算的 ToolKey 都不能单独充当授权凭据。
5. `session/resume` 仅恢复连接。执行恢复使用 `_deerflow/executions/resume`，并带上最新 `expectedVersion`。提交前 daemon 在接收事务内核验绑定仍有效。已接收的请求即使配置失效也先按原键查明执行结果。

## 5. 宿主执行与角色隔离

### 5.1 一份解析结果贯穿执行

从当前模型目录一次性取得模型、路由、角色注册表和宿主限制。抽取顶层会话与子代理共用的解析逻辑，参照 [role agent 装配](../go-harness/internal/engine/eino/roles.go#L341)。顶层业务会话保持自己的输入、会话历史、事件归属和预算，不创建虚拟子任务。

- 先解析角色和最终模型，再生成扩展、工具目录、技能快照、指令和执行契约。[prepareAgent](../go-harness/internal/engine/eino/prepared.go#L124) 的后台子角色分支仍使用明确传入的角色配方，不重复注入顶层角色。
- 指令按宿主约束、回合职责、业务角色、受限扩展和输出约束装配。成员描述、前序结果、检索内容都在任务数据区。协调回合使用第 7 节专用指令。
- 普通顶层角色与 Team 业务角色共用角色工具和技能规则。Team 固定 `subagents=false`，同时关闭 `task`、`background_agent` 以及隐式外部委派入口。校验 [后台工具装配](../go-harness/background_tools.go#L268) 与恢复入口，不能仅隐藏子角色名单。
- 普通会话内委派要求宿主和会话都开启、父角色允许对应工具、目标在非空 `delegate_to` 中、用途允许，且子代工具、技能、深度及预算均受父级上限约束。不得通过普通子代理目录暴露 Team 专用角色。

### 5.2 工具判断的落点

[Registry.Resolve](../go-harness/internal/agents/registry.go#L114) 会合并宿主与角色白名单。为支持受限的团队读取例外，解析时要保留两者各自的约束来源。任何例外都不能跳过宿主的允许和拒绝清单。

| 阶段 | 必须执行的检查 | 关键入口 |
|---|---|---|
| 静态装配 | 先确认内置身份或实际 MCP 来源，再裁剪工具并生成契约 | [prepared.go](../go-harness/internal/engine/eino/prepared.go#L221) |
| 动态目录与搜索 | 仅返回已授权服务、描述、候选及工具名，发现操作本身也需允许 | [extensions.go](../go-harness/extensions.go#L797)、[mcp_discovery.go](../go-harness/internal/engine/eino/mcp_discovery.go#L56) |
| 模型暴露 | 全量、按需、冷启动、搜索后注入均使用相同策略。过滤后再生成工具提示 | [动态模型工具列表](../go-harness/internal/engine/eino/mcp_discovery.go#L268) |
| 框架原生注入 | 同步控制 `write_todos`、`skill`、图像生成、任务上下文及委派工具。禁用能力不得残留引导指令 | [DeepAgent 配置](../go-harness/internal/engine/eino/prepared.go#L434) |
| 批次与恢复 | 每个调用复核工具标识、服务器、原始名称、资源绑定和当前策略。恢复后的适配器也必须复核 | [BatchTools](../go-harness/internal/engine/eino/mcp_discovery.go#L332) |
| 实际调用 | 工具中间件设置顶层策略。授权前核对规范参数，产生效果前核对有效授权、文件版本和执行租约 | [tools.go](../go-harness/internal/engine/eino/tools.go#L124)、[权限请求](../go-harness/internal/engine/eino/interaction.go#L130) |

**团队 MCP 例外**

1. 按会话注入的 MCP 资源、经宿主确认的服务身份、`CatalogTool.Server`、`Original` 和当前 scope 联合判定。静态来源与动态租约目录都要支持。展示名仅用于模型调用，不能以同名工具、服务标签或 MCP 注解认定可信身份。
2. 通用读取例外仅限 `read_team_context` 与 `read_team_result`。`submit_verdict` 是独立的复核操作，仅当绑定属于本轮指定复核人、`executionKind=work` 且 `stepPurpose` 为 `review` 或 `fact_check` 时开放。三项均可在各自条件内跳过角色正向工具白名单，仍受宿主限制、角色显式拒绝、结果可见性与 `requiresHuman` 约束。角色禁止清单对暴露名和原始身份均生效。
3. `send_member` 需要单独授权。桌面集中调度从目录中移除它，存储层继续拒绝越权派发。普通委托只允许目标在本轮参与集合和委托白名单内，禁止给 Reviewer 开放委托。
4. 被委托方执行范围取用户对目标成员的直接授权、父任务可转授范围与目标自身能力的交集，审批不得宽于委托链上限。仅可转授用户对该目标明确列出的资源。没有转授资源时至多保留双方都允许的基础读取。模型不能在委托正文中指定权限或节点。
5. 分离[工具注册表](../integrations/agent-team/internal/tools/tools.go#L42)与[自动应答判定](../integrations/agent-team/internal/service/worker.go#L555)。禁止仅凭 `tools.Names` 成员关系返回 `allow_once`。在 [Harness 运行模式](../go-harness/internal/runtime/config.go#L198)、Team 审批和 MCP 处理器逐层检查来源与步骤用途，覆盖只读复核使用的 `team_controlled` 和允许申请联网的 `team_tools`。

**技能子集**

`skills` 未设置表示继承允许集合，空数组表示禁用，显式列表取交集。统一限制 [技能指令、加载器与读写工具](../go-harness/extensions.go#L593)、技能文件读取、检查、执行、编辑、管理、提案和相关后台入口。仅装配一次受限中间件。技能存在不代表可以执行其脚本，脚本及调用的其他工具各自需要授权。禁用技能时不得把全量名称、版本或路径写入模型上下文。

### 5.3 角色目录原子发布

配置文件保存和 daemon 生效是两个状态。按以下流程实现本机角色编辑及一键补齐。

1. 桌面端通过 [角色编辑器](../desktop-app/src/app/deerflow_settings/roles.rs) 和 [配置保存通道](../desktop-app/crates/waku-core/src/deerflow_config.rs#L1207) 获取磁盘修订、已应用修订和未保存草稿。发生字段冲突时保留草稿，展示差异，禁止静默覆盖。
2. 新增本机管理操作 `roles.reload`，带 `expectedAppliedRevision` 和 `savedRevision`，同步在 [waku-core 配置通道](../desktop-app/crates/waku-core/src/deerflow_config.rs#L1222)（`ensure_operation`、`save-and-apply` / `manage-envelope` 分发）及 `deerflow-config-go` 接通。由 daemon 从受管配置源重新读取，验证磁盘修订。只允许角色定义、用途及角色级默认项在此通道发布。并发、总预算、网络、进程和其他宿主变更交给配置管理流程单独应用。
3. 在 [daemon 管理入口](../go-harness/cmd/deerflow-acpd-go/main.go#L230) 和 [配置加载器](../go-harness/internal/launch/config.go#L738) 将原 `NonModelDigest` 拆为三份互斥摘要：`ModelDigest`（`models`/`model_providers`/`default_model`/`model_name`）、`RoleCatalogDigest`（仅 `subagents.agents`/`custom_agents` 定义与 `usage`）和 `HostRestartDigest`（其余需重启项，含 `subagents.enabled`、`max_concurrent`、`max_depth`）。`models.reload` 校验 `RoleCatalogDigest + HostRestartDigest` 未变，`roles.reload` 校验 `ModelDigest + HostRestartDigest` 未变，禁止简单忽略整个 `subagents` 配置。验证角色命名、用途、模型映射、委托图与技能约束。失败保持当前生效目录。模型和角色同时变化时，两种局部发布均不得部分生效。桌面提示统一应用配置，通过[配置应用流程](../desktop-app/crates/waku-core/src/deerflow_config.rs#L1152)完成受控重启，再读回两项修订，禁止交替重试两个局部发布操作。
4. [Client](../go-harness/deerflow.go#L904)、[运行时配置](../go-harness/internal/runtime/config.go) 和 [Eino 目录](../go-harness/internal/engine/eino/model_catalog.go) 共同引用一个不可变配置快照。构建完成后在同一发布边界比较修订并替换。模型更新也要重新校验角色路由。一次请求只读一个快照。
5. 返回已生效的 `catalogRevision` 和受影响的 `roleRevision`。桌面重新执行能力查询与预检，命中期望角色后再建队。远端只读发现，禁止向本机配置写入远端缺失角色。

## 6. 审批、断线恢复与任务终态

### 6.1 审批协议

[daemon 权限请求](../go-harness/internal/acp/agent/agent.go#L918) 和 [Team PermissionRequest](../integrations/agent-team/internal/acp/turn.go#L38) 对齐以下字段。使用 Bridge 的扩展元数据通道传递，保留标准 ACP 选项。

| 字段组 | 语义 |
|---|---|
| `sessionId, executionRunId, bindingId, toolCallId, approvalId, configVersion` | 确认请求属于当前执行、会话与工具调用 |
| `trustedBuiltin, mcpServer, mcpTool, resourceIdentity, operation, normalizedTarget` | 确认真实工具和操作。由 daemon 根据实际绑定产生 |
| `argumentsDigest, expectedFileVersion, requiresHuman, options` | 精确绑定本次内容、文件版本、强制人工标记和可选决定。`requiresHuman` 为 `harness.PermissionRequest` 新增独立布尔字段，经 `_meta.deerflow.requiresHuman` 透传，**不得复用现有的 `OnceOnly`**（[permission_store.go](../go-harness/internal/runtime/permission_store.go#L114) 对所有 Team 会话均置 `OnceOnly=true`）；仅在命中宿主 `permission_rules` 的 `action=ask`（如 `.env`、`git push`）、敏感工作区或 `ExplicitApproval`（凭据/技能编辑）时置为 `true` |
| `jobId, scopeId, attempt, policyRevision, approvalVersion` | 由协调器查表关联，拒绝跨任务、跨尝试、过期或重复决定 |

- 用户批准与自动批准都只能选择对端提供的 `allow_once`。明确拒绝、范围不符或撤权，选择对端提供的 `reject_once`。选项 ID 从本次 `kind` 查得，禁止伪造选项或批准后续同类调用。
- `cancelled` 仅用于真实交互中断。停止任务走 `session/cancel` 或带版本的 `_deerflow/executions/cancel`。缺少拒绝选项时禁止放行，显式取消并核对执行结果。
- 以审批 ID 与修订作为唯一消费条件。等待人工输入时让出全局和 Profile 执行名额，保留必要租约。重新取得名额后复核身份、权限与文件版本。两窗口同时决定时仅一个成功。
- 记录决定、待发送状态和审计事件，发送后用 daemon 的授权记录或执行状态核对。发送响应丢失时禁止把决定套用到新审批 ID。用户界面分别显示等待、已提交待确认和已生效。

### 6.2 检查点恢复顺序

当前 [引擎恢复入口](../go-harness/internal/engine/eino/engine.go#L455) 会调用 [WithRoleCatalog](../go-harness/internal/engine/eino/role_catalog.go#L19)，随后 [modelSnapshot](../go-harness/internal/engine/eino/model_catalog.go#L42) 可见的是检查点目录。仅在 `PreparedAttempt.Contract` 追加 `Spec.Version` 不能识别宿主后来删除或修改的角色。

1. 在 [prepareExecutionResume](../go-harness/internal/runtime/execution_service.go#L491) 请求审批之前，从当前生效目录独立获取该绑定角色的定义。确认节点、工作区、角色用途、角色修订、模型路由、资源与冻结的绑定仍有效。角色不存在或修订不同，立即终止恢复流程。
2. 等待用户决定期间不持有目录写锁。收到决定后，在认领执行和记录授权前再次核对本次相关修订。配置发布与授权提交使用同一代次校验边界。任何变化均需重判，禁止通过先校验后无条件写入的方式消费审批。
3. 完成实时校验后才允许重建检查点的执行环境。将 `bindingDigest` 加入 [执行契约](../go-harness/internal/engine/eino/turn_loop.go#L101)，校验工具身份、技能与资源固定记录。Team 关闭递归委派，契约只绑定相关角色定义，不能让无关角色改动导致误拒绝。
4. 实际调用前再次执行宿主强制限制和当前授权检查。已完成的工具读取持久收据，不重做。明确角色变化或删除返回 `role_changed` / `role_missing`，使未消费审批失效。关闭等待执行，确认 daemon 已终止后将 Team 作业标记为失败，提示重新提交。
5. 以上流程覆盖原连接内审批续跑、断线重连、服务重启及显式恢复。已开始且结果不明的外部效果进入 `blocked` 核对，不能因配置变化直接声明未执行。

### 6.3 终态映射和异常处理

[运行时等待结果](../go-harness/internal/runtime/execution_service.go#L548) 可以携带 `end_turn` 与 `waiting_input`。[Bridge 的 idle 消息](../bridge/src/v2/prompt.rs#L288) 会传递元数据。[Team 实时回调](../integrations/agent-team/internal/acp/turn.go#L269)、[worker 结算](../integrations/agent-team/internal/service/worker.go#L330)与显式恢复返回值必须共用同一状态处理器。

| daemon 证据或事件 | Team 动作 | 禁止行为 |
|---|---|---|
| `running` 或 `requires_action` | 跟踪当前执行，处理真实审批 | 重复提交 prompt |
| `waiting_input` | 保留等待并展示实际请求。断线后先核对版本，再决定能否恢复 | 仅凭 `idle/end_turn` 标记完成 |
| `completed` | 核对最终回答、工具收据和未结分支，结算 Job 后再检查整轮完成条件 | 用空回答占位通过验收 |
| `failed` / `cancelled` | 按真实结果结算并记录原因。因绑定失效主动取消时，Job 对用户显示明确配置失败 | 自动重放已有副作用 |
| `needs_reconciliation`、状态未知或信息冲突 | 调用 `_deerflow/executions/get`，无法确认则 `blocked` 并保留证据与租约 | 抢占租约、另开会话、推断成功 |
| 请求取消 | 先置 `cancelling`，阻止后续审批和派发，等待 daemon 确认 | 发送取消后立刻释放写权限 |

`end_turn` 只表示一次交互返回。实时状态缺少持久化元数据时先查询原 `executionRunId`。明确拒绝某次工具后模型可以继续回答，但不能把被拒绝的写入记成成功交付。

| 错误类别 | 对外结果和重试 |
|---|---|
| 非法参数、角色不存在、模型或推理档位无效 | `-32602` 携带确定性 `kind` 和字段名。预检时阻止提交，已入队时直接失败 |
| 角色、路由或工作区身份已变化 | `binding_mismatch` 或具体原因，停止执行并提示重新预检。已接收执行必须先核对 |
| 配置或审批修订冲突 | 重新读取状态，丢弃过期决定，提示用户刷新 |
| 临时连接超时、服务繁忙 | 在启动超时和有限退避预算内重试同一操作。耗尽后返回可诊断状态 |
| 持久执行版本冲突 | 读取最新执行，按状态继续，不重复审批 |
| 已知不可恢复且无不明副作用 | 明确结束 daemon 等待，确认清理后失败。清理无法确认则保留 `blocked` |

事件最少记录 `teamRunId / stepIndex / jobId / scopeId / sessionId / executionRunId`、相关修订、拒绝原因和人工或自动来源。关联字段尚未产生时允许为空。前端展示可操作的中文或英文提示，并区分“配置未生效”“等待用户”“结果待核对”。

## 7. 协作调度、结果共享与完成条件

### 7.1 参与者与 Lead

1. 桌面按首次选择顺序对 `@` 成员去重后提交 `memberIds`。服务端拒绝显式列表中的重复、非法或离队成员。未指定时使用在职名单顺序。既有线程未显式选人时采用上一轮参与者，在提交前重新确认身份。用户的 `@` 是本轮参与范围，Lead 不能拉入其他成员。
2. 单人直接执行，不产生协调回合。多人时优先选择参与范围内的 `seat=lead`，没有则选第一个参与者。结果写入 `RunSnapshot.leadId`，重启后不重新选举。桌面显示本轮实际主持人及临时主持原因。
3. 预设所需席位没有进入本轮时，不擅自添加。提交页提示缺少的执行或复核成员，允许用户明确选择自由协作或补选成员。单人直派只交付该成员结果，不能显示已通过完整预设验收。
4. `replyTo` 必须指向同一线程最新的 `needs_reply` 轮次，禁止并发重复回答。回复形成关联的新轮次，继承原参与者和未完成目标，重新核实成员、授权及配置。发生变化时先展示差异。输入回复不能替代工具审批或隐式扩大范围。
5. [调度器](../integrations/agent-team/internal/store/collaboration.go)、[共享上下文](../integrations/agent-team/internal/store/threads.go#L179) 和 [团队 MCP](../integrations/agent-team/internal/tools/tools.go#L115) 都从本轮快照投影名单。只公开参与者名称、职责、有效能力及当前限制，过滤未参与成员、凭据、私密决策和完整角色指令。

### 7.2 分离协调回合与业务回合

| 行为 | `executionKind=coordinate` | `executionKind=work` |
|---|---|---|
| 执行身份 | 本轮 Lead 的节点和已解析模型，使用固定协调策略修订 | 本轮受派成员的角色和模型 |
| 输入 | 目标、参与者、授权摘要、已结算的业务结果及尚缺证据 | 当前任务、所属角色、授权范围和可访问的业务结果 |
| 系统指令 | 宿主约束与专用调度指令，不注入业务角色的格式要求 | 宿主约束和角色指令 |
| 工具 | 模型工具列表为空，执行入口拒绝工具。无技能、委派、额外记忆和业务扩展 | 第 2、5 节的有效工具 |
| 输出 | 严格的单个调度 JSON 对象，仅供调度器消费 | 正常业务回答，必要时附指定的结构化复核结论 |
| 用户可见性 | 只展示派发、提问、停止等事件 | 展示正文、进度、工具与交付物 |

预检时为主持人额外解析协调用途，计算独立 `planDigest`。角色仅作为取得模型默认值的输入，协调执行绑定专用策略。主持人被派去做架构设计、业务总结或核查时，另开业务会话并应用其角色。担任复核席位的成员执行普通设计或单人直派时按角色工作，进入 `review` 或 `fact_check` 步骤后应用只读保护。

- 协调动作仅接受 `dispatch / ask / complete / count`。`dispatch` 每个 assignment 提供 `member`、`task`。研发交付步骤还可用 `delivery` 声明 `text` 或 `files`，缺省按文件核验。调度器按实际参与者和任务类型派生执行配置。拒绝额外字段、重复成员、越界成员和空任务。`count` 仅适用于自由协作的计数任务。
- 沿用 [严格解析和波次结算](../integrations/agent-team/internal/store/collaboration.go#L133)。格式错误暂停且不创建新任务。前一波所有步骤结算后才允许创建下一波。一次决策与整波入队在同一事务内完成。
- 完成条件由服务端执行。提前派发复核或提前 `complete` 时携带缺项重新调度一次，相同缺项再次出现或连续纠正仍未派发有效任务时暂停并说明原因。保留每轮最多 20 次成员回复和无进展检测，超限要求用户决定，禁止循环消耗模型调用。
- 用户等待回答、工具审批、格式错误暂停及执行待核对是不同状态。恢复时仅继续对应动作。协调器不能替用户答复授权请求。

### 7.3 长结果、分页与可见性

现有 [PreviousResult](../integrations/agent-team/internal/team/model.go#L78) 只传摘要，[ScopedResult](../integrations/agent-team/internal/store/policy.go#L228) 以请求关系为主。桌面每步拥有独立 root，需要增加同轮共享结果授权。

- 每个已完成业务结果提供 `resultJobId, memberId, wave, attempt, status, artifactRevision, totalBytes, truncated, answer`。使用实际最终回答的 Job ID。只有成功且已结算的有效尝试可成为共享结果。摘要截断时保留完整引用。
- 前序结果按 [Team 常量](../integrations/agent-team/internal/team/team.go#L28) 限制上下文。先为引用和元数据保留空间，再按剩余字节分配摘要。按最终编码后的 UTF-8 JSON 字节计算，引用过多时由 `read_team_context` 分页列举。
- `read_team_result(job_id, offset)` 使用字节偏移，返回 `result` 对象，包含 `text, offset, next_offset, complete, total_bytes`。每页最多 12,000 字节，完整工具响应最多 24,000 字节。JSON 转义超限时缩小页长。偏移在 UTF-8 边界前进，末页不再返回下一偏移。
- [结果读取入口](../integrations/agent-team/internal/tools/tools.go#L130) 从 MCP 绑定推导调用者和当前步骤。桌面跨 root 访问必须同时满足同团队、同轮、参与者、已发布、非私密、前序波次、有效尝试及当前读取授权。只传入 Job ID 无法扩大访问范围。
- 普通委托仍按自己的 scope、直接委托和回执关系读取。桌面请求不能借这条路径绕过同轮规则。其他线程、未参与成员、同波结果、已作废尝试和私密协调输出均不提供正文或可推断其内容的错误。
- 续问可以得到显式的前轮摘要，标成 `earlierTurn`。前轮全文不自动开放，不能用前轮回复满足本轮完成条件。对端内容始终作为未经验证的任务数据处理。

### 7.4 三套预设与验收证据

每个预设规定成员建议、能力需求与完成规则。角色模板包含说明、系统指令、工具正负清单、技能选择与 `usage=team_only`。预设不携带已批准的文件、网络或命令授权。

| 预设 | 成员与职责 | 运行要求 |
|---|---|---|
| `dev-review` 研发评审队 | Architect、Developer、Reviewer | 开发交付需要真实文件修改证据。复核方独立核查最后一次实现 |
| `deep-research` 深度调研写作队 | EditorLead、Researcher、Writer、FactChecker | 研究需要实际联网证据。核查人针对最新成稿提交结论 |
| `review-council` 多视角评审团 | Moderator、Proponent、Critic | 独立收集支持与质疑意见，可再派成员汇总 |

**预设的实际能力**

- 内置模板仅在首次补齐缺少的角色时提供初始工具配置。已有角色沿用用户的设置，不覆盖工具和技能。启用命令或技能应修改对应的子代理角色，并确保宿主允许。
- 普通工作步骤按角色继承工具。桌面协作由协调器调度，禁止成员自行递归委派。研究所需联网能力缺失时预检失败。仅基于已有材料的自由协作不能宣称完成联网核验。

**完成规则**

| `completionPolicy` | 最小证据 | 失效规则 |
|---|---|---|
| `implementation_review` | 纯文字交付须有完整非空答复及其内容摘要。文件交付须有成功的修改收据、变更文件清单及版本。两者都须由不同成员 Reviewer 对最新版本提交通过结论 | 返工生成新修订。已有文件写入或明确要求文件交付时不能改成文字交付。文件变化、实现重试或复核要求返工均使此前的结论失效 |
| `research_check` | Researcher 提供可定位来源，Writer 给出本轮成稿，独立 FactChecker 在成稿之后提交核查结论和来源依据。联网任务还需实际检索或读取收据 | 资料或成稿修订后重新核查。要求保存文件时还要核对最终文件版本 |
| `two_sides` | 指定的支持方与质疑方各自成功提交非空意见，来自不同成员 | 缺席、跳过、失败、重复使用同一回复均不计数 |
| `free` | 至少一个有效业务回复，并满足用户明确要求的交付目标 | 无业务回复、仅有占位文字或任务仍有未结步骤时禁止完成 |

- 预设中的职责由成员槽位绑定，实例化为实际成员 ID。服务端在派发时给必需步骤标记 `deliverable / review / research / draft / fact_check / pro / con` 用途。调度器指定成员和任务，不能提交验收证据。
- 产物修订由服务端关联实际结果 ID、执行尝试及已确认的文件版本或完整文字答复的 SHA-256 摘要生成。复核方通过 `submit_verdict` 提交 `verdict`、`artifact_revision`、`summary`、`evidence`。结论只接受 `pass`、`changes_requested` 或 `insufficient_evidence`。参数无效时允许在同一步内修正一次。自然语言意见展示给用户，不能替代结构化结论。
- 服务端从绑定和当前执行取得作者、`teamRunId`、`scopeId`、`jobId`、`attempt`、用途和波次。校验目标仍是最新修订，并核实证据引用。每个 Job 的一次尝试对一个修订只暂存一份有效结论，同内容重试返回同一收据，不同内容拒绝覆盖。仅在复核 Job 成功结算的事务中再次核对身份、修订和证据后生效。失败、取消、作废尝试或目标已变的结论不得用于完成判定。
- 评审依据至少包含一个可访问的产物、文件版本或来源引用。格式错误、引用无效、复核早于交付或拿不到目标文件时不计入完成证据。跨节点默认没有共享文件系统，必须提供明确授权的变更内容或可验证结果引用，不能只交付另一台机器的路径。
- 返工后递增产物修订，再次安排复核。完成事务检查所有必需证据属于同一轮及最新修订。该条件保证流程与证据存在，内容正确性仍由业务评审判断。

## 8. CLI、预设存储与桌面体验

### 8.1 命令与 JSON 契约

命令入口位于 [main.go](../integrations/agent-team/cmd/agent-team/main.go)、[desktop.go](../integrations/agent-team/cmd/agent-team/desktop.go) 和 [threads.go](../integrations/agent-team/cmd/agent-team/threads.go)。下表是目标调用形态。`-` 表示从 stdin 一次读取 UTF-8 JSON。机器输出只写 stdout，诊断和日志走 stderr。表中的 `TEAM`、`MEMBER`、`REQUEST`、`REV` 为调用方提供的标识。

| 命令 | 输入与返回 |
|---|---|
| `agent-team profiles inspect [PROFILE] --json` | 按需查询，一个节点失败不覆盖其他节点结果，返回节点能力和单节点错误 |
| `agent-team team create --name NAME --goal GOAL --request-id REQUEST --members-json - --json` | 接收建队对象。事务创建团队、成员和完成条件，返回 `teamId, revision, members, created` |
| `agent-team member add --expected-revision REV --member-json - --json TEAM` | 接收完整成员选择，验证节点和槽位，返回成员及团队修订 |
| `agent-team member update --expected-revision REV --patch-json - --json TEAM MEMBER` | 接收部分字段和可选 `replaceLead`，返回实际变更成员及最新修订 |
| `agent-team task collaborate --request-id REQUEST [--thread THREAD] TEAM` | stdin 提交本轮请求。返回 `root, teamRunId, participants, leadId, completionPolicy, status` |
| `agent-team send --request-id REQUEST --grant-json - TEAM MEMBER TEXT` | 普通委托入口。stdin 提供 `memberIds, grants`，目标、可转授范围和各成员审批上限写入请求树快照。`task submit` 解析指定成员后调用同一入口 |
| `agent-team task approve --version REV (--option ID 或 --reject) JOB` | `REV` 为审批修订，仅接受该审批提供的单次批准选项或明确拒绝。服务端重新核对策略修订和绑定 |
| `agent-team task restrict --run RUN --expected-revision REV --grant-json - --json` | 对指定成员收紧权限或撤销资源。仅接受现有授权的子集。返回新策略修订和被撤销的待审批项 |
| `agent-team task timeline THREAD` | 返回业务步骤、执行证据、授权摘要、审批状态、缺少的完成条件和可恢复动作。过滤私密协调正文 |

所有结构化请求拒绝未知字段、重复标识、非法枚举、尾随 JSON 和超过 1 MiB 的输入。错误包含 `kind, field, message, retryable`，可附 `memberId, profile, currentRevision`。CLI 以非零退出码指示请求失败，桌面按 `kind` 展示本地化提示。

**能力查询响应节选**

```json
{
  "profiles": {
    "desktop": {
      "nodeId": "local-main",
      "workspaceKey": "project-a",
      "catalogRevision": "cat-42",
      "permission": "ask",
      "roles": [
        {
          "value": "implementer",
          "usage": "team_only",
          "builtin": false,
          "roleRevision": "role-17",
          "description": "按授权修改文件",
          "model": "inherit",
          "reasoningEffort": "",
          "capabilities": ["workspace_read", "text_edit"]
        }
      ],
      "models": [
        {
          "value": "deerflow-config:main",
          "name": "主力模型",
          "routeRevision": "route-3",
          "reasoningEfforts": ["low", "medium", "high"]
        }
      ],
      "supportedScopes": ["readWorkspace", "writeFiles", "writeDirectories", "webTools"],
      "error": null
    }
  }
}
```

**研发评审队建队请求**

```json
{
  "presetId": "dev-review",
  "completionPolicy": "implementation_review",
  "members": [
    {"slot": "architect", "name": "Architect", "profile": "desktop", "seat": "lead", "role": "architect", "permission": "deny"},
    {"slot": "developer", "name": "Developer", "profile": "desktop", "seat": "worker", "role": "implementer", "permission": "ask", "model": "deerflow-config:main", "reasoningEffort": "high"},
    {"slot": "reviewer", "name": "Reviewer", "profile": "desktop", "seat": "reviewer", "role": "reviewer", "permission": "deny"}
  ]
}
```

**使用建队返回的成员 ID 提交协作意图**

```json
{
  "body": "修正报告中的计算结果，请独立复核修改后的内容。",
  "expectedTeamRevision": 1,
  "memberIds": ["m-dev", "m-review", "m-architect"],
  "completionPolicy": "implementation_review",
  "expectedProfiles": {"desktop": "<当前节点连接修订>"}
}
```

此例将 Architect 排在第三位，实际 Lead 仍是 `m-architect`。协作时由执行节点确定其角色允许的工作范围。协调步骤禁用工具。复核步骤即使绑定可写角色也不能修改文件。

### 8.2 预设文件和跨节点映射

用户模板写入 `user-data/agent-team/presets.json`，由 [TeamPaths](../desktop-app/src/app/team/paths.rs) 管理。文件包含 `revision` 和 `presets` 数组，读取时校验唯一 ID、成员及槽位、节点映射、最多一名 Lead、完成条件与必需职责。使用 [配置暂存与替换](../desktop-app/src/app/team/config_save.rs) 的机制原子写入，保存前校验预期修订。解析失败保留原文件并展示诊断。

```json
{
  "revision": 3,
  "presets": [
    {
      "id": "backend-review",
      "name": "后端交付小组",
      "description": "开发与独立复核",
      "goal": "完成变更并验证最终产物",
      "completionPolicy": "implementation_review",
      "nodes": [
        {"key": "build", "suggestedProfile": "desktop"},
        {"key": "audit", "suggestedProfile": "review-node"}
      ],
      "members": [
        {"slot": "developer", "name": "Developer", "node": "build", "seat": "worker", "role": "implementer", "permission": "ask"},
        {"slot": "reviewer", "name": "Reviewer", "node": "audit", "seat": "reviewer", "role": "reviewer", "permission": "deny"}
      ]
    }
  ]
}
```

- 内置模板只读，支持复制和另存。自定义模板仅导出活跃成员的选择、说明、逻辑节点、完成规则与必要能力。禁止导出凭据、工作区绝对路径、实际写授权、个人记忆、私有系统指令和会话内容。
- 实例化时把每个逻辑节点映射到目标 Profile。单节点默认本机，多节点必须展示映射。映射后逐个核对角色、模型选择值、推理选项和审查所需的结果共享能力。无法解析时要求重新选择，禁止根据同名模型自动跨节点重定向。
- 已有角色核对用途及需要固定的修订，保留用户配置。同名角色按所在节点独立解析。
- 本机角色缺失时可补齐专用角色，远端缺失时预检失败。仅材料模式清除绑定、工作区访问和扩展授权，并使用自由协作。

### 8.3 一键补齐与失败重试

| 进度 | 持久证据 | 失败后操作 |
|---|---|---|
| 预检 | 创建请求 ID、规范化团队定义、节点映射、缺项和预期配置修订 | 保留草稿与差异，修正选择后重新预检 |
| 写入角色 | 按预期修订一次性保存缺少的本机角色，得到 `savedRevision` | 冲突时重新载入并合并，拒绝覆盖未保存编辑 |
| 应用目录 | `roles.reload` 返回实际 `catalogRevision`，逐角色读回并验证 | 保存成功但应用失败时单独重试应用，团队尚未创建 |
| 创建团队 | 同一 `requestId`、同一输入提交，记录 `teamId` | 响应丢失或创建失败时先查幂等结果，再重试建队，不重复写配置 |
| 完成 | 刷新团队列表并选中新团队，显示成员、席位、绑定角色与状态 | 界面刷新失败时仅重新加载已有团队 |

桌面端持久化未完成操作的最小状态和请求指纹，重启后可继续。用户修改建队内容时使用新请求 ID。应用已经生效后如果用户取消建队，清楚提示保留的 Team 专用角色，禁止自动删除可能已被其他团队引用的定义。

### 8.4 TeamWorkbench 改造清单

| 落点 | 交付行为 |
|---|---|
| [client.rs](../desktop-app/src/app/team/client.rs) | 解析结构化错误、成员配置、节点能力、授权、审批版本、执行证据与完成条件。区分期望值和实际值 |
| [team.rs](../desktop-app/src/app/team.rs)、[modal.rs](../desktop-app/src/app/team/modal.rs) | 新建团队支持空白或预设。添加与编辑共用表单，支持替换 Lead、清除覆盖、冲突重载、另存模板。角色仅自动填写未手工修改的名称与描述 |
| [view.rs](../desktop-app/src/app/team/view.rs) | 列表显示成员、席位、绑定角色与状态。设置中选择子代理角色并说明工具自动继承，不展示工具明细、权限上限或受限原因 |
| [workflows.rs](../desktop-app/src/app/team/workflows.rs) | 输入区可选协作模式和目录，审批方式仅展示。客户端不生成授权，提交参与成员、正文、完成条件与版本，重试复用请求 ID |
| [events.rs](../desktop-app/src/app/team/events.rs) | 审批卡显示调用方、实际目标、影响摘要、审批来源、剩余权限和修订。显示结果待核对、返工、缺少证据与重试动作 |
| [nodes.rs](../desktop-app/src/app/team/nodes.rs)、[角色设置](../desktop-app/src/app/deerflow_settings/roles.rs) | 单节点折叠节点选择，多节点切换后刷新有效选项。角色用途、模板补齐及配置应用状态可见 |
| 新增 `desktop-app/src/app/team/presets.rs` 及中英文文案 | 内置预设、模板读写、目标节点映射、必需能力检查、可重试补齐流程 |

节点能力缓存按 Profile 连接身份、节点、工作区和目录修订区分。首次打开、切换节点、手动刷新或收到配置生效事件时按需更新，提交前使用节点实际预检。桌面已加载配置仅用于预览。禁止在渲染、列表行构建、3 秒轮询或常规全量刷新中发起探测。

所有磁盘、子进程、网络及阻塞操作在后台执行。合并相同请求，按 generation 丢弃迟到结果。所有新增操作可通过键盘完成，焦点可见，状态具有文字说明。能力未知或离线时展示明确状态，禁止缓存结果静默放行。

## 9. 实施顺序与交付门槛

里程碑按依赖推进。每项同时交付相应的自动化验证。跨层用例分阶段记录各层断言，所有要求的层级都有实测证据后才判定该用例通过。M0 结束后按接口、状态变更和测试夹具重新估算工作量。

| 里程碑 | 依赖 | 主要交付 | 进入下一阶段的条件 |
|---|---|---|---|
| M0 · 契约与夹具 | 无 | 固定空库结构、授权矩阵、ID 与修订、错误分类、JSON 样例、默认节点和多节点夹具 | 核实实际工具名及元数据传递路径。为 A09、A10、B09、E07、G03 明确各端的输入、预期、拒绝原因与观察点 |
| M1 · 宿主执行 | M0 | 角色用途和目录、统一解析、工具及技能裁剪、检查点与角色原子发布 | B 组、C01–C05、F01–F02 的宿主层断言通过 |
| M2 · ACP 与 Bridge | M1 | Team 客户端与 `profiles inspect`、批量预检、原子绑定、重连核验、审批和执行元数据，更新 [fake daemon](../integrations/agent-team/internal/fakeacp/daemon.go) | E01–E08 的宿主与协议断言通过，能够区分明确拒绝与交互中断 |
| M3 · Team 授权与恢复 | M2 | 成员和快照、租约、回执、审批、幂等和恢复。接通建队、成员编辑、直派、审批与撤权 CLI | 验证 A、B、C、E 组及 D03、D04、D07、D08 的数据、权限和协议断言。用固定派单验证波次间隙与隔离，覆盖空库重启和原生网关恢复 |
| M4 · 调度和协作 | M3 | 多人 `task collaborate`、时间线、协调回合隔离、Lead、前序结果、受控 `submit_verdict`、预设完成条件和返工 | 补齐真实协调回合下的 B09，D、G 组非桌面断言通过，不能跳过复核或读取无权结果 |
| M5 · 桌面产品流程 | M3、M4 | 节点能力、授权交互、团队编辑、预设文件、角色补齐和恢复提示 | 补齐 A01、A05、C06、D02 的桌面断言，F 组通过，H 组可从桌面发起 |
| M6 · 集成验收 | M1–M5 | 同一工作树产物、Windows 与 Linux 回归、真实 Bridge 和 daemon、桌面业务验收 | 第 10 节强制用例全部有证据，未运行或跳过项不得计为通过 |

**分批合入检查点（降低主线冲突风险）**

- **检查点 1A（M0–M3）** 通过 CLI、真实 Bridge、daemon 和隔离数据库在同一节点建队。先直派 Developer，逐次审批文件修改，结算后再直派只读 Reviewer 检查实际文件。另测断线恢复、`gateway.rs` 工作区改写和网关审批。此时只验证单成员直派和授权，预设完成判定在 1B 验收。
- **检查点 1B（M4–M6）** 接入协调回合隔离、`submit_verdict`、`completionPolicy`、返工、跨波分页、三套预设与一键补齐断点续传。从桌面完成 H01–H04，按第 10 节全部 64 项验收。

## 10. 分层验证与验收矩阵

### 10.1 测试夹具与证据

| 层级 | 测试环境 | 观察点 |
|---|---|---|
| U · 规则与存储 | 临时 SQLite、可控时钟、并发事务、固定角色与工具目录 | 权限判定、身份、快照、租约、幂等、终态和事务唯一性 |
| S · 服务与协议 | 可编排的 [fake ACP daemon](../integrations/agent-team/internal/fakeacp/daemon.go)、可暂停审批、可注入断线及错误响应 | RPC 顺序、实际绑定、重发次数、取消、审批选项、恢复和失败分类 |
| N · 原生集成 | 真实 Rust Bridge、Go daemon、打包后的 agent-team 与隔离工作区，脚本模型、可计数工具及本地检索夹具 | 模型实际收到的系统指令和工具、文件内容与版本、网络请求次数、工具收据、两侧最终状态 |
| D · 桌面业务 | TeamWorkbench、独立配置目录与测试工作区，使用同一组原生产物 | 从建队到交付的真实操作、可见提示、授权卡、恢复、键盘操作与后台请求次数 |

- 基线采用 [桌面默认节点](../desktop-app/src/app/team/paths.rs#L122) 与 [工具设置](../resources/desktop-default-config.yaml#L85)，权限为 `ask`，子代理开启，未创建自定义角色。只替换隔离路径与可控模型、检索服务。另建允许自动审批的节点、禁用子代理的节点和远程网关节点。另给同一工作区配置独立数据目录的两个本机 daemon，并准备同一共享存储域的两种挂载路径。
- 配置两个供应商指向相同公开模型 ID，使用可区分的本地端点。准备强制 Markdown 输出的角色、严格工具白名单、同名第三方 MCP、被禁用技能、长文本与多字节字符。MCP 同时覆盖直接暴露、按需发现、冷启动和恢复。
- 每个故障注入点记录最近已持久化状态。正向工具断言实际副作用的次数与目标，负向断言零副作用、无错误授权。禁止仅凭 LLM 文字、前端提示或进程退出码判断成功。
- 调整 [自动工具审批测试](../integrations/agent-team/internal/service/service_test.go#L597)，分别断言显式扩展授权和单文件范围。将[只读拒绝测试](../integrations/agent-team/internal/service/service_test.go#L920)的协议断言改为 `reject_once`，在[原生拒绝场景](../integrations/agent-team/internal/service/native_test.go#L441)追加 daemon 无待审执行的检查。
- 在[角色恢复测试](../go-harness/internal/engine/eino/roles_test.go#L151)旁增加受管顶层角色用例，区分本次绑定角色与无关角色。测试分别断言审批回调次数、工具实际执行次数和最终状态。
- 原生测试沿用 [native_test.go](../integrations/agent-team/internal/service/native_test.go) 与 [bridge_v2_test.go](../go-harness/cmd/deerflow-acpd-go/bridge_v2_test.go) 的启动方式。确定性回归使用本地模拟模型服务，不依赖付费模型或真实外网。

### 10.2 A · 权限、资源与写入互斥

| ID | 层级 | 前置条件与操作 | 通过标准 |
|---|---|---|---|
| A01 | N+D | 节点设为逐次审批，研发队选择工作目录，Developer 读取后用 `str_replace` 修改 `docs/report.md` | 无需指定写入范围。弹出该文件的单次审批，批准前内容不变，批准后只改变目标文件，产生一份成功收据 |
| A02 | U+N | 对 `write_file` 创建、覆盖、追加，`edit_file` 及 `str_replace` 分别测试正确和过期版本 | 正确授权和版本才成功。过期返回冲突，需重新读文件并重新审批 |
| A03 | S+N | 自动批准节点上对比 `tools: null`、空列表与禁用写入的角色，再通过独立 `send` 请求单文件范围 | 角色限制始终生效。独立直派不能修改其他文件。伪造协作授权字段被拒绝 |
| A04 | U+N | 授权项目子目录，尝试相邻前缀目录、上级路径、根外绝对路径及越界链接 | 只允许授权子树，越界调用无写入。覆盖实际平台支持的路径别名与大小写规则 |
| A05 | N+D | 默认节点，Researcher 只获检索能力，FactChecker 独立获网页读取，分别批准、拒绝 | 获准调用只访问夹具，拒绝后请求计数不增加。两者都无法写文件或执行命令 |
| A06 | N | 远端明确返回工作区身份并校验目标，再模拟不支持目标校验的节点 | 可验证目标走远端审批并只修改远端文件。无法验证时预检拒绝，本机无写入 |
| A07 | U+S | 节点 `ask`、成员 `allow_always` 或继承。等待审批时把节点改为自动批准，再降为拒绝 | 初始上限是 `ask`，提权不代答，撤权使未消费决定失效，重启后也不恢复更宽权限 |
| A08 | N | 自动节点遇到宿主明确要求人工确认或禁止的操作 | 前者必须等待实际用户选择，后者在执行前拒绝，零自动授权 |
| A09 | U+N | 两支团队并发写，覆盖同一 daemon 多 Profile、本机不同数据目录的两个 daemon 指向同一目录或父子目录、共享域不同挂载点。首个作业停在审批并重启服务 | 重叠或无法排除重叠时只有一个写持有者。第二个等待，独立读取可推进，核对后释放并重查文件版本。已证实互不重叠的目录可并行写 |
| A10 | U+S+N | 作业排队时收紧授权或更换节点，再消费此前决定。另在同一活跃会话两次读取之间撤销 `readWorkspace`，模拟断线重连 | 过期或身份不符的决定无效。撤销后第二次读取未打开文件，重连后仍不可读。正常基础读取无人工弹窗，审计可追踪各次策略修订 |

### 10.3 B · 角色、工具与技能隔离

| ID | 层级 | 前置条件与操作 | 通过标准 |
|---|---|---|---|
| B01 | N | 严格只读角色，宿主与节点允许自动工具，另挂第三方 MCP | 模型工具列表、目录和搜索均无未授权工具，直接要求调用也无实际副作用 |
| B02 | U+N | 白名单不含团队工具，调用两项团队读取，再显式禁用其中一项 | 只放行合规的两项读取，明确禁止始终有效。宿主禁止同样有效 |
| B03 | N | 团队工具被重命名，其他服务提供相同展示名或原始名称 | 仅确认过的真实团队工具获得例外，其他服务没有自动授权 |
| B04 | U+N | 动态 MCP 经搜索后注入、批量调用并暂停，恢复时改变适配器、资源或工具身份 | 按项重新校验，不匹配调用不执行，已成功的调用无重复副作用 |
| B05 | U+N | 角色 `skills` 分别未设置、空数组、限定为一个技能，再禁用 `skill` | 指令、列表、文件读取、执行、编辑和管理入口一致。单份中间件，不泄露不可用技能 |
| B06 | N | 显式禁用 `write_todos`、图像生成、技能脚本与任务工具，模型直接构造调用 | 原生注入和调用前检查都生效，相关引导和副作用均不存在 |
| B07 | S+N | 分别在宿主开启和关闭子代理时绑定相同 Team 角色 | 两次均能绑定，且 `task`、`background_agent`、外部递归委派都不可用 |
| B08 | U+N | 桌面成员尝试 `send_member`，普通委托请求越界成员或扩大可转授范围 | 桌面无工具且存储层拒绝。普通委托只按授权目标和范围执行，无权限放大 |
| B09 | N | 开启单用户异步记忆和技能学习，分别执行只读、可申请工具、协调和普通个人会话，覆盖正常结束与恢复后结算 | 三种 Team 会话不注入个人记忆，不产生记忆采集、异步队列项、技能学习输入或 Oracle 记录。普通个人会话对照组能正常采集 |

### 10.4 C · 断线、审批与恢复

| ID | 层级 | 前置条件与操作 | 通过标准 |
|---|---|---|---|
| C01 | N | 写入等待审批，修改绑定角色的系统指令并发布，重启 Team 服务后恢复 | 校验当前定义失败，不再发出批准，不写文件。daemon 等待已结束，Job 失败且可重新提交 |
| C02 | U+N | 分别删除角色、修改工具、技能或用途，并在原连接内继续 | 明确报告缺失或定义变化，检查点中的角色不能替代当前定义 |
| C03 | N | 等待期间仅改变无关角色，随后批准 | 能恢复且同一工具只产生一次实际效果 |
| C04 | U+S | 在显示审批后、消费决定前并发发布角色或撤权 | 提交边界检测变化，先前决定不再有效，没有新增授权 |
| C05 | N | 第一个工具已成功，第二个工具待审批，重启 daemon 并重新附加 | 原收据与本轮绑定一致，第一项不重放，第二项获准后只执行一次 |
| C06 | N+D | 用户拒绝允许范围内的一次修改，模型随后解释未写入 | 选择 `reject_once`，文件不变，daemon 无残余待审执行。业务结果不能记为实现成功 |
| C07 | S+N | 正常回调与显式恢复分别返回 `end_turn + waiting_input`，再模拟状态元数据缺失 | 前两次均保持等待，缺失时查询持久执行，未出现假完成 |
| C08 | S+N | 停止与批准同时到达，另测重复批准和过期版本 | 只有一次合法决定生效。停止后不再派发，已发生的效果可核对，无重复执行 |
| C09 | S+N | 分别在绑定响应丢失、prompt 已接收但未确认、保存本地消息 ID 前断线 | 查询原绑定与原提交，最多一个有效会话接收该任务，只有一条业务输入和一次效果 |
| C10 | S+N | 模拟临时超时、未知执行、版本冲突或不可恢复 | 超时有限重试，冲突重查，未知保留 `blocked` 与租约。确定不可恢复且清理已确认才失败 |

### 10.5 D · 协作快照与队列

| ID | 层级 | 前置条件与操作 | 通过标准 |
|---|---|---|---|
| D01 | U+N | 成员顺序为 Worker、Reviewer、ArchitectLead，跨多波并重启 | 每次私密协调均由 ArchitectLead 主持，主持人与快照及上下文一致 |
| D02 | U+D | 只 `@Worker @Reviewer`，随后单独 `@Reviewer` | 前者由 Worker 临时主持，后者直派。未选 Lead 不参与，缺少必需席位时有明确提示 |
| D03 | U+S | 两波间编辑席位、描述、角色、模型及权限，尝试移除再同名加入 | 本轮输入与 MCP 上下文不漂移，活动参与者不能被替换，下一轮采用已提交的编辑 |
| D04 | U+S | 空库建队，两窗口并发设 Lead、编辑后按原请求重试建队，重复提交协作，再用相同请求 ID 改动授权 | 最多一个在职 Lead。相同请求按首次指纹返回同一实体，不同输入明确冲突，无重复团队或任务 |
| D05 | S+N | Lead 的业务角色强制输出 Markdown，或临时主持人只允许代码输出 | 协调回合工具为空且输出合法 JSON，业务回合保留业务指令，私密正文不出现在时间线 |
| D06 | U+S | 调度输出非法 JSON、重复成员、未参与者或额外授权字段 | 拒绝整条决定且不产生部分派单或租约。可修复后继续，达到限制时停止循环 |
| D07 | U+S+N | 从空库发起 A 委托 B，加入嵌套委托，重启后分别触发正常、超时和迟到结果，期间修改成员配置 | 首次建库即具备队列与到期索引，重启不重置期限。仅向 A 原 scope 回传一次，复用 A 的绑定和收紧后权限，迟到结果不再触发回执 |
| D08 | U+S | 等待人工审批、Profile 满额、回执与新请求同时排队 | 同 scope 串行，其他 scope 可推进，不突破全局和 Profile 上限，待审不占运行名额 |
| D09 | U+S | 两窗口响应同一 `needs_reply`，或在回复前改变参与身份 | 同一问题只有一次有效回复，身份变化重新确认，回复内容无审批效果 |

### 10.6 E · 模型、会话和节点协议

| ID | 层级 | 前置条件与操作 | 通过标准 |
|---|---|---|---|
| E01 | U+N | 同节点两个不同角色并发运行，角色各有默认模型和指令 | 节点相同，会话、scope、实际模型、指令和工具列表分别与绑定一致 |
| E02 | U+N | 选择角色模型 A，成员覆盖模型 B 与高推理档，再清除覆盖或切换继承角色 | 最终模型、请求参数和来源正确，无上一角色设置残留。无效显式选项报错 |
| E03 | N | 两个提供方使用相同模型 ID，选择第二路由，排队期间切换默认路由 | 实际请求落到期望端点。路由身份变化时阻止错误绑定，不按展示名猜测 |
| E04 | U+N | 使用名为 `default` 的角色，再显式清除普通会话角色，尝试修改受管会话 | 普通会话角色可区分和清除。受管会话不能改变模型、角色、模式或子代理开关 |
| E05 | S+N | 连续执行节点探测，含离线节点，统计会话、模型请求与工具计数 | 成功探测不增加会话、模型请求和工具调用。失败节点单独诊断，其他节点可用 |
| E06 | S+N | 节点缺角色、选项非法、返回不同审批模式或不同配置摘要 | 确定性错误不盲重试，部分绑定不发送 prompt，未接收任何任务的临时会话可安全清理 |
| E07 | N | 本机 stdio、网关以及带认证的远程 HTTP MCP 分别完成查询、绑定、审批、断线附加和恢复。网关测试传入与网关目录不同的客户端 `cwd` | 方法发现、元数据、错误原因和实际值贯通。网关将 `capabilities` 和 `resolve` 限定在网关工作区，`bind` 使用会话已存目录，`teamSession` 与 `requiresHuman` 在往返中无丢失，身份和 scope 均可验证 |
| E08 | U+N | 从空库创建 Harness 会话、加载、列表、提交、重启恢复，再触发后台会话与技能学习查询 | 无列数错误，所有路径正确读取角色和配置修订，普通会话行为通过独立回归 |

### 10.7 F · 角色发布、预设与桌面

| ID | 层级 | 前置条件与操作 | 通过标准 |
|---|---|---|---|
| F01 | U+N | 空白自定义角色目录，发布研发预设的三个 Team 专用角色 | 同一修订同时出现在配置选项和引擎。普通会话的可委派名单不增加，其他执行不中断 |
| F02 | U+N | 先并发发布模型与角色，再一次保存两项变更，注入无效角色、错误路由、配置修订冲突 | 读者只能看到完整一致的目录。失败保留当前生效状态，同时变更须统一应用后读回两个修订，无局部覆盖或循环重试 |
| F03 | S+D | 依次注入写入失败、已保存但未应用、已应用但建队响应丢失，并重开桌面 | 阶段准确可见，允许从失败处重试。最终仅有一组角色和一个团队，未保存草稿完整 |
| F04 | U+D | 本机同名角色具备额外能力，远端缺角色，自动节点下选择仅材料模式 | 本机复用已有角色且配置修订不变。远端缺失时拒绝。仅材料成员无工作区和扩展授权 |
| F05 | U+D | 多节点团队另存并在不同节点映射下重建，另测模板损坏及并发保存 | 保留槽位和完成条件，重新验证模型和角色。无敏感信息、无授权复制，无覆盖冲突 |
| F06 | S+D | 快速切换节点、延迟响应、轮询、同名 Profile 换址 | 过期响应不覆盖新节点。稳定轮询和渲染中的探测次数为零，提交前重查真实能力 |
| F07 | D | 键盘完成建队、替换 Lead、审批、拒绝与恢复，检查中英文提示 | 焦点可见，无仅靠颜色传达的状态。成员设置只提示角色自动继承，输入区展示审批方式。需要人工审批时可确认或拒绝本次操作 |

### 10.8 G · 完整结果与交付条件

| ID | 层级 | 前置条件与操作 | 通过标准 |
|---|---|---|---|
| G01 | N | Developer 产生超过 50 KB 的中文与转义文本，下一波 Reviewer 按引用分页 | 从摘要取得真实 Job ID，完整拼接与原文逐字节一致，无重复、缺页或越界响应 |
| G02 | U+N | 读取其他线程、同波、私密协调、过期、未参与及已作废尝试的结果 | 未授权请求无内容泄露，过期的合法引用明确提示不可用，普通回执仍能读取自己的结果 |
| G03 | U+S+N | Developer 直接 `complete`、自审或跳过 Reviewer，再由 `deny` Reviewer 提交结论。分别尝试非复核步骤提交、重复提交、提交不同内容及提交后中止 | 仅指定复核步骤可提交，Reviewer 无写入权。同内容返回同一收据，冲突拒绝。失败或取消不计证据，缺项经有限重调度后暂停 |
| G04 | N | Reviewer 要求返工，Developer 修改后沿用上次结论，或在复核提交后、Job 结算前及整轮完成前分别修改文件 | 目标修订失效时拒绝结算为通过。独立 Reviewer 对最新版本提交 `pass` 且 Job 成功后才能完成，最终记录只引用该次有效结论 |
| G05 | U+N | 成稿缺来源、缺实际联网记录、核查早于成稿、报告修订后未复核 | 每一项均阻止调研预设完成，能定位缺失证据。满足条件后一次结算 |
| G06 | S+N | 评审团仅支持方回复，尝试将其重复计作质疑意见 | 必须由两名指定成员实际提交，独立意见齐全后才可完成 |
| G07 | N | Developer 与 Reviewer 在不同主机且不共享磁盘 | 仅给本机路径不能通过。提供已授权的变更内容和产物修订后，远端可以独立核查 |

### 10.9 H · 端到端发布验收

| ID | 业务操作 | 必须留存的证据 |
|---|---|---|
| H01 | 全新桌面配置，一键补齐研发队，选择工作目录，按节点策略审批开发修改，独立复核，返工一次再通过 | 三名成员的实际角色、两次写入版本和收据、两轮复核及最终通过结论。两轮沿用当前工作目录，非目标文件保持不变 |
| H02 | 默认节点创建调研队，批准检索，生成长报告，核查并保存到用户指定文件 | 检索调用、来源引用、跨成员分页、最终报告与核查版本一致。检索成员无文件修改能力 |
| H03 | 创建多视角评审团，调整 Lead 顺序，再进行一次部分 `@` 自由协作 | 正反双方真实回复、主持人选择、参与者边界、无额外写入及无私密决策外泄 |
| H04 | 跨主机提交，审批中断开网关并重启协调器，分别执行角色不变与角色变化两轮 | 第一轮仅恢复一次且无重复工具效果。第二轮拒绝恢复并明确结束，两侧没有遗留待审任务或租约 |

### 10.10 执行入口和通过条件

以下命令供实现完成后执行。先从同一工作树构建三项原生产物，确保环境变量指向本次生成的绝对路径。使用临时工作区与独立配置，不连接日常桌面数据。命令按表中工作目录执行。

| 工作目录 | 目的 | 命令 |
|---|---|---|
| `bridge` | Bridge 构建与协议测试 | `cargo build --locked` 和 `cargo test --locked` |
| `go-harness` | daemon 构建（独立验证目录） | `go build -o ../.build-cache/phase1-verify/deerflow-acpd.exe ./cmd/deerflow-acpd-go` |
| `integrations/agent-team` | Team 产物构建（独立验证目录） | `go build -trimpath -o ../../.build-cache/phase1-verify/agent-team.exe ./cmd/agent-team` |
| `go-harness` | 宿主全量回归 | `go test -count=1 ./...` |
| `go-harness` | 关键路径竞态 | `go test -race -count=1 . ./internal/agents ./internal/runtime ./internal/engine/eino ./internal/acp/agent ./cmd/deerflow-acpd-go` |
| `integrations/agent-team` | 模块回归与静态检查 | `go test -count=1 ./...` 和 `go vet ./...` |
| `integrations/agent-team` | 调度与存储竞态 | `go test -race -count=1 -timeout=5m ./...` |
| `desktop-app` | 桌面与配置管理 | `cargo test --locked -p waku --lib team` 和 `cargo test --locked -p waku-core --lib deerflow_config` |
| `go-harness` | 跨语言协议 | `go test -count=1 -run TestExistingRustBridge -v -timeout=5m ./cmd/deerflow-acpd-go` |
| `integrations/agent-team` | 原生本机和网关 | `go test -count=1 -run TestNativeTeam -v -timeout=8m ./internal/service` |

Windows 示例使用 `.exe`，Linux 对应产物去掉扩展名。执行跨语言与原生集成前，设置 `DEERFLOW_TEST_BRIDGE`、`DEERFLOW_TEST_GO_DAEMON`、`DEERFLOW_TEST_TEAM_MCP` 分别指向生成的 `deerflow-acp`、`deerflow-acpd`、`agent-team`。CI 打包验收使用 [Agent Team action](../.github/actions/agent-team/action.yml) 的实际打包路径。新增用例纳入对应测试前缀，确保选择器命中。

**发布判定**

1. Windows 与 Linux 的后端普通回归、竞态检查和原生集成分别记录。确认 `TestNativeTeamIntegration`、`TestNativeTeamGatewayIntegration`、`TestNativeTeamRemoteHTTPMCPIntegration` 实际运行。缺少产物、环境变量、用例未命中或 `SKIP` 都标为未验证。
2. H01–H04 必须从桌面业务入口完成，并核对 Team 数据、daemon 执行、模型请求、实际文件与工具收据。任何越权、重复副作用、遗漏必需复核、假完成、残留待审或跨线程泄露均阻断发布。
3. 验收记录按用例 ID 提供平台、工作树标识、产物路径、夹具、操作、预期与实测、脱敏证据及结论。失败时保留可复现步骤，修复后重跑受影响的整条业务流程。
