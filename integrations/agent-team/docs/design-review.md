# Agent Team 设计问题与风险清单

> 本文跟踪 `integrations/agent-team`、Bridge 和 daemon 中影响团队任务的设计问题。初次评审基于 `2099765`，本轮修复基于 `cc8f4b74`。
> 已排除：MCP 进程持有 SQLite 路径带来的信任边界问题（按要求不考虑）。
> 本文第 8 项对应原图第 9 项。针对 `cc8f4b74` 复现的六个问题，回归覆盖超时答复交付、网关异常断线、审批恢复并发、会话退避、MCP 工具改名和到期查询。第 8 节列出执行恢复所需的检查点。

Windows 上的 Agent Team 全套测试共 73 项（含子测试），全部通过。原生集成用例通过真实 Bridge 和 daemon 验证了直连和多会话网关，后者还验证了强制终止 Bridge 后重新审批并写入文件。Bridge 的 34 项 Rust 测试、daemon `internal/runtime` 包的全部 335 个顶层测试（分两批运行），以及工具来源传递和检查点重绑的定向测试均已通过。

## 总览

| # | 问题 | 类别 | 状态 |
|---|---|---|---|
| 1 | 同一成员严格串行，`blocked`/`waiting_input` 堵住整个成员队列 | 调度 / 可用性 | 已解决 |
| 2 | 回执排在发起者队尾，整条链被无关任务拖慢 | 调度 / 延迟 | 已解决 |
| 3 | 扇入没有超时，子请求卡住时父链无限等待 | 可用性 | 已解决 |
| 4 | 团队工具的自动放行依赖复刻 daemon 的工具命名规则 | 耦合 / 健壮性 | 已解决，daemon 和协调器均按 MCP 来源判断 |
| 5 | 旧模式和隔离模式两套语义散落在各层 | 可维护性 | 已解决 |
| 6 | 旧模式的成员持久会话跨任务共用，上下文互相污染 | 正确性 / 质量 | 已解决 |
| 7 | 调度和状态跟踪全部靠轮询加全表扫描 | 性能 / 扩展性 | 已解决 |
| 8 | 客户端 MCP 断开后执行无法恢复 | 架构约束 | 工具检查点可在正常重启和 Bridge 异常退出后恢复 |

---

## 1. 同一成员严格串行，阻塞会堵住整个成员队列（已解决）

**原问题**：`Plan` 按 `(team, member)` 选队首，同一成员同一时间只执行一个作业；`blocked` 或 `waiting_input` 的作业一直占着队首，拖住这个成员参与的所有其他任务。

**处理**
- 队列键改为 `(team, member, scope)`（`internal/service/service.go` 的 `queueKey`）。同一会话里的请求和回到它的回执仍然逐个执行，不同会话各自并行，并发总量仍受全局和 profile 的 `max_active` 约束。
- `Store.Executing(team, member, scope)` 按会话取队首，团队工具用它确认自己的会话仍在执行；`Enqueue` 按发送者的会话（`SourceScope`）确定父作业。同一成员同时执行两个任务时，各自的委托归属不会混淆。
- `release` 改用 `Store.ScopeBusy` 只检查这个会话。
- 新增部分索引 `jobs_scope(team_id, member_id, scope_id, seq)`，只覆盖未完成的作业。
- 会话附加失败后，只有同一 `(team, member, scope)` 进入退避。另一个会话成功连接也只清除自己的退避。
- 新作业提交、审批决定送回 daemon、从检查点恢复执行，都从同一组全局和 profile 额度取得执行名额。作业进入 `waiting_input` 时归还名额。额度已满时，审批决定保存在数据库，等有名额后再按当前审批版本和文件授权校验。

`TestApprovalResumeWaitsForExecutionCapacity` 分别将全局和 profile 上限设为 1，验证批准第一项后须等第二项结束才能恢复。`TestSessionAttachBackoffOnlyDelaysItsOwnConversation` 在一个会话被占用时让同一成员完成另外两个任务。`TestTasksOfOneMemberRunInParallel` 和 `TestConcurrentTasksOfAMemberDelegateSeparately` 覆盖不同会话的并行和委托归属。

## 2. 回执排在发起者队尾（已解决）

**原问题**：回执作为普通 `queued` 作业按 `seq` 排队，整条委托链的收尾要等发起者其他排队任务执行完。

**处理**
- 按会话分队列后，回执进入自己所在会话的队列，不再排在同一成员其他任务之后。
- 调度器先核对已提交作业。分配剩余名额时，回执优先于新请求。正在执行的作业继续运行。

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
- 父成员处理完回执、其他有效分支也已结束时，任务快照和 CLI 的 `wait` 就能交付父成员最后一轮的答复。快照的 `unfinished` 仍包含正在核对取消结果的作业。这些作业全部结束后才释放文件写入租约并允许用户验收。

`TestWaitDeliversTimeoutAnswerBeforeReconciliation` 验证 `wait` 交付答复时写入租约仍有效，并在取消核对结束后验收。`TestOverdueHandoffsTimeOut` 覆盖嵌套委托、等待另一条回执及迟到结果。`TestOverdueHandoffReturnsATimeoutReceipt` 在服务层验证委托方收到回执后继续作答。

## 4. 团队工具的自动放行依赖复刻 daemon 的命名规则（已解决）

**原问题**：协调器重新实现 daemon 的 MCP 工具命名规则，只按审批请求的 `Title` 判断是否为团队工具；daemon 改动命名后会静默退回人工审批或直接拒绝。

**处理**
- daemon 从已绑定工具或租约目录取得 `mcpServer` 和 `mcpTool`。`team_controlled` 审批按这两个字段把 `agent-team` 的 `send_member`、`read_team_context`、`read_team_result` 交给协调器。计划模式继续禁止委托。
- v2 Bridge 通过 `_meta["io.github.omengye.deerflow/extensions"]` 将来源交给协调器再次校验。两端均可识别改名后的工具，缺少来源或来自其他服务器的同名工具无法获得团队工具的一次性放行。恢复审批时重新核对绑定、授权修订和当前工具来源。

`TestTeamPermissionUsesTheBoundMCPOrigin` 和 `TestTeamToolsAreRecognizedByMCPOrigin` 覆盖改名、同名异源及缺少来源。`TestPermissionRequestCarriesTheMCPOrigin`、`TestPermissionHashIgnoresTheMCPOrigin` 和 `TestLeasedToolsReportTheirMCPOrigin` 覆盖来源传递及检查点身份。原生集成测试通过真实 daemon 完成委托。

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
- 只有仍在等待结果的成员委托保留 `jobs.handoff_clock_ns`。显式超时由 `handoff_deadline` 索引截止时间，继承配置的委托由 `handoff_default` 索引创建时间。每次到期检查只读取两个到期范围，对命中的根任务去重后，才开事务核对委托树。默认超时为 0 时，显式截止时间仍然生效。
- 委托结算、超时或整条任务取消时，在同一事务中清除相应时钟。升级已有数据库时一次性重建索引数据，包括自身一轮已经结束、仍在等待下级的委托。

`TestTimeoutSweepUsesTwoBoundedIndexSearches` 通过 SQLite 的 `EXPLAIN QUERY PLAN` 检查两个索引搜索。`TestOpenIndexesOnlyUnsettledHandoffDeadlines` 验证存量升级、嵌套委托和无委托积压。`TestChangesArriveThroughTheChangeFeed` 验证通过增量事件唤醒 worker。

## 8. 客户端 MCP 断开后的执行恢复（支持工具检查点）

**原问题**：团队工具是客户端注入的 MCP。连接断开后，daemon 把执行钉在旧连接的资源代上，不允许用新连接恢复；停止 `serve` 时只能等待（包括等待用户审批的作业），超时就中断并判为失败。

**处理**
- **daemon**（`go-harness/background_resources.go`）：`team_controlled` 会话的执行恢复时，如果钉住的客户端 MCP 资源代已经不在，但同一会话当前绑定的资源与原来完全一致（工作目录、命令、参数、环境的指纹相同，工具 schema 也一致），就在新资源代上继续。只适用于客户端提供的服务器（非桌面托管、非主机配方），其他会话仍需要用户明确授权。
- **协调器**：重启后用相同参数重新挂上 `agent-team mcp`，于是 daemon 可以在新连接上恢复停在工具边界的执行。停止 `serve` 时，等待用户审批的作业不再拖住退出：worker 不回答该审批就退出，连接关闭后执行停在检查点，下次启动时恢复并重新请求审批，不会重复提交。
- v2 远程 Bridge 正常退出时发送 HTTP `DELETE`。在多会话网关上，新版 Bridge 通过 `deerflow-stream-lease: connection` 将自己的 daemon 连接绑定到连接级 SSE 流。若 Bridge 异常退出，网关检测到流结束后给同一连接 2 秒重新打开流，随后通过 SDK 释放旧连接。刚初始化的客户端有 30 秒打开首条流。其他客户端及会话级 SSE 流各自独立。
- 异常断线回收需要同时更新远程 Bridge 和网关。协调器重新附加后沿用原会话和执行 ID，重新请求审批。用户须批准新版本的审批。

**仍有的限制**：在模型调用中途被中断的执行没有检查点，依旧标记为失败并提示重新提交。正常停止时 `serve` 会等这类执行结束（`drain_timeout_seconds`），只有第二次中断或等待超时才会发生。

`TestNativeTeamIntegration` 与 `TestNativeTeamGatewayIntegration` 验证等待审批时正常重启。网关用例还强制终止远程 Bridge 子进程，检查原会话和执行 ID、旧审批失效，以及新审批通过后的实际文件内容。`only_the_last_connection_stream_releases_its_own_transport` 验证旧流不能释放替代它的新流或其他客户端的连接。`TestTeamSessionCheckpointAdoptsAnIdenticalReconnectedClientMCP` 和 `TestStopLeavesApprovalsForTheNextStart` 分别覆盖 daemon 的接管条件与协调器的停机行为。
