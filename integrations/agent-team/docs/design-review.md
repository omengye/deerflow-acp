# Agent Team 设计问题与风险清单

> 范围：`integrations/agent-team`（基于提交 `2099765`）。
> 已排除：MCP 进程持有 SQLite 路径带来的信任边界问题（按要求不考虑）。
> 状态：全部 8 项已处理。下文保留每项的原问题，并说明处理方式、涉及的代码和测试。

## 总览

| # | 问题 | 类别 | 状态 |
|---|---|---|---|
| 1 | 同一成员严格串行，`blocked`/`waiting_input` 堵住整个成员队列 | 调度 / 可用性 | 已解决 |
| 2 | 回执排在发起者队尾，整条链被无关任务拖慢 | 调度 / 延迟 | 已解决 |
| 3 | 扇入没有超时，子请求卡住时父链无限等待 | 可用性 | 已解决 |
| 4 | 团队工具的自动放行依赖复刻 daemon 的工具命名规则 | 耦合 / 健壮性 | 已解决（保留兼容回退） |
| 5 | 旧模式和隔离模式两套语义散落在各层 | 可维护性 | 已解决 |
| 6 | 旧模式的成员持久会话跨任务共用，上下文互相污染 | 正确性 / 质量 | 已解决 |
| 7 | 调度和状态跟踪全部靠轮询加全表扫描 | 性能 / 扩展性 | 已解决 |
| 8 | 客户端 MCP 断开后执行无法恢复 | 架构约束 | 已解决（模型调用中途中断仍无法恢复） |

---

## 1. 同一成员严格串行，阻塞会堵住整个成员队列（已解决）

**原问题**：`Plan` 按 `(team, member)` 选队首，同一成员同一时间只执行一个作业；`blocked` 或 `waiting_input` 的作业一直占着队首，拖住这个成员参与的所有其他任务。

**处理**
- 队列键改为 `(team, member, scope)`（`internal/service/service.go` 的 `queueKey`）。同一会话里的请求和回到它的回执仍然逐个执行，不同会话各自并行，并发总量仍受全局和 profile 的 `max_active` 约束。
- `Store.Executing(team, member, scope)` 按会话取队首，团队工具用它确认自己的会话仍在执行；`Enqueue` 按发送者的会话（`SourceScope`）确定父作业。同一成员同时执行两个任务时，各自的委托归属不会混淆。
- `release` 改用 `Store.ScopeBusy` 只检查这个会话。
- 新增部分索引 `jobs_scope(team_id, member_id, scope_id, seq)`，只覆盖未完成的作业。

**测试**：`TestTasksOfOneMemberRunInParallel`（等待审批的任务不挡住同一成员的其他任务）、`TestConcurrentTasksOfAMemberDelegateSeparately`。

## 2. 回执排在发起者队尾（已解决）

**原问题**：回执作为普通 `queued` 作业按 `seq` 排队，整条委托链的收尾要等发起者其他排队任务执行完。

**处理**
- 按会话分队列后，回执进入自己所在会话的队列，不再排在同一成员其他任务之后。
- 分配并发空位时按优先级排序：已提交的作业（不占新额度）先恢复，其次是回执，最后才是新请求。正在执行的作业不会被抢占。

**测试**：`TestReceiptsGoBeforeNewRequests`（`max_active = 1` 时，回执先于更早排队的无关任务执行）。

## 3. 扇入没有超时（已解决）

**原问题**：子请求长期停在 `blocked`、`waiting_input` 或 `hold` 时，整条链无限等待，父成员也拿不到部分结果。

**处理**
- 配置项 `handoff_timeout_minutes`（默认 120，0 不限时）；`send_member` 新增可选参数 `timeout_minutes`（1–1440），保存在 `jobs.timeout_minutes`。
- `serve` 定期运行 `Store.ExpireHandoffs`（`internal/store/timeouts.go`）。成员委托从创建起超过等待时间、且其子树仍未结束时：
  - 先向委托方会话投递 `status: "timed_out"` 的回执（ID 为 `Identity(request, "timeout")`），附上被委托方最近一轮的部分回答（`partial_result`，全文可用 `read_team_result` 读取）；
  - 把该委托标记为 `timed_out`，并取消它和它发出的下级委托中未结束的作业。已提交的作业走现有的 `cancelling` 核对流程，不直接标记终态。
- `settleHandoffs` 重构为共用的 `handoffs` 树：超时的委托不再让父链保持“未完成”，超时子树里后续结束的作业也不会再投递迟到的回执。
- 回执提示词说明了 `timed_out` 的含义，由委托方决定降级还是重新委托。

**测试**：`TestOverdueHandoffsTimeOut`（store 层，含嵌套委托、部分回答和不再重复超时）、`TestOverdueHandoffReturnsATimeoutReceipt`（服务层，卡住的运行被取消，委托方继续作答）。

## 4. 团队工具的自动放行依赖复刻 daemon 的命名规则（已解决）

**原问题**：协调器重新实现 daemon 的 MCP 工具命名规则，只按审批请求的 `Title` 判断是否为团队工具；daemon 改动命名后会静默退回人工审批或直接拒绝。

**处理**
- daemon 在审批请求的 `_meta` 中给出工具的 MCP 来源：`mcpServer`（配置中的服务器名）和 `mcpTool`（服务器自己的工具名）。来源从绑定的工具本身获取（`leasedTool.MCPOrigin`），按需发现的工具从租约目录获取。这两个字段只用于描述，不参与审批检查点的身份哈希，旧检查点不受影响（`go-harness`：`harness.PermissionRequest`、`internal/engine/eino`、`internal/acp/agent`）。
- 经 v2 Bridge 转发后，这些字段位于 `_meta["io.github.omengye.deerflow/extensions"]`。协调器优先按来源判断（`isTeamTool`）：来源存在时只认 `agent-team` 服务器上的三个团队工具，名字碰巧相同的其他服务器工具不会被放行。
- 旧版 daemon 不提供来源时，仍按命名规则匹配，并在日志中警告。

**测试**：`TestPermissionRequestCarriesTheMCPOrigin`、`TestPermissionHashIgnoresTheMCPOrigin`、`TestLeasedToolsReportTheirMCPOrigin`（daemon）；`TestTeamToolsAreRecognizedByMCPOrigin`（协调器）；`TestNativeTeamIntegration` 断言真实链路中没有触发按名字匹配的回退。

## 5. 两套任务模式的分支散落在各层（已解决）

旧的持久会话模式已移除：所有请求都在新的 `team_controlled` 会话中执行，`ScopeID` 始终存在，审批只剩“授权文件的一次性审批”，公共状态工具和 `approve`、`retry` 命令已删除；升级时旧模式下未完成的作业标记为失败并提示重新提交。

## 6. 旧模式的上下文跨任务污染（已解决）

成员不再有持久会话。每个请求使用新会话，回执回到发出委托的那个会话，上下文不会跨任务累积。

## 7. 调度和状态跟踪全靠轮询（已解决）

**原问题**：`Serve` 每秒全量读取未完成作业；每个 worker 每秒重读自己的作业；`release` 每次全量读取未完成作业。

**处理**
- `Serve` 每个 `Tick` 只读取 `events` 表中游标之后的新事件（主键范围扫描）。有新事件、worker 结束（进程内通知）或重试退避到期时才做完整调度；否则每 `PlanEvery`（默认 30 秒）兜底一次。
- 新事件按作业 ID 和任务 ID 唤醒对应 worker（`internal/service/events.go`），审批决定、取消和策略变更（包括 CLI、团队工具进程写入的）在一个 `Tick` 内生效。worker 的定期重读降为兜底（`Poll` 默认 15 秒）；未观察到的执行按 `ExecPoll` 定时核对，恢复执行的结果直接唤醒 worker。
- `release` 改为按会话的 `EXISTS` 查询；新增 `jobs_scope` 部分索引。

**测试**：`TestChangesArriveThroughTheChangeFeed`（`Poll` 和 `PlanEvery` 设为 1 小时，新任务、审批和取消仍及时生效）。

## 8. 客户端 MCP 断开后执行无法恢复（已解决）

**原问题**：团队工具是客户端注入的 MCP。连接断开后，daemon 把执行钉在旧连接的资源代上，不允许用新连接恢复；停止 `serve` 时只能等待（包括等待用户审批的作业），超时就中断并判为失败。

**处理**
- **daemon**（`go-harness/background_resources.go`）：`team_controlled` 会话的执行恢复时，如果钉住的客户端 MCP 资源代已经不在，但同一会话当前绑定的资源与原来完全一致（工作目录、命令、参数、环境的指纹相同，工具 schema 也一致），就在新资源代上继续。只适用于客户端提供的服务器（非桌面托管、非主机配方），其他会话仍需要用户明确授权。
- **协调器**：重启后用相同参数重新挂上 `agent-team mcp`，于是 daemon 可以在新连接上恢复停在工具边界的执行。停止 `serve` 时，等待用户审批的作业不再拖住退出：worker 不回答该审批就退出，连接关闭后执行停在检查点，下次启动时恢复并重新请求审批，不会重复提交。
- **Bridge**（`bridge/src/remote.rs`）：远程（gateway）模式下，Bridge 退出前会等待 HTTP 传输发出 `DELETE`，结束它在 gateway 上的连接。否则 gateway 会一直保留旧的 daemon 连接，会话停留在旧连接上，重启后的协调器无法重新附加（`Session is attached to another connection`）。

**仍有的限制**：在模型调用中途被中断的执行没有检查点，依旧标记为失败并提示重新提交。正常停止时 `serve` 会等这类执行结束（`drain_timeout_seconds`），只有第二次中断或等待超时才会发生。

**测试**：`TestTeamSessionCheckpointAdoptsAnIdenticalReconnectedClientMCP`（daemon：普通会话不接管新连接，团队会话接管配置相同的新连接，配置变化时拒绝）；`TestStopLeavesApprovalsForTheNextStart`（协调器）；`TestNativeTeamIntegration` 和 `TestNativeTeamGatewayIntegration` 在真实 Bridge 和 daemon 上执行“等待审批 → 停止协调器 → 重启 → 恢复 → 审批 → 完成”。临时关闭 daemon 的接管逻辑后，该集成测试失败（“it cannot resume (MCP resources are unavailable …)”），说明测试确实覆盖了这条路径。
