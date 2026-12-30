# 定时任务可观测性与结果投递迭代方案

设计与实施记录 · 2026-12-30 · 本文档规划 DeerFlow 定时任务从“后台黑盒调度”演进为“过程实时可见、结果稳定直达、失败清晰可处理”的三阶段迭代路线，并详细定义第一阶段（桌面端与 Bot 本机闭环）的数据结构、管理接口与交互规范。

---

## 一、背景与现网根因诊断

DeerFlow 已在 Go 侧具备持久化日历调度器（`harness_schedules`、`harness_schedule_occurrences`）、工作区互斥、失败熔断与统一发件箱（`harness_channel_messages`），桌面端也提供了独立的定时任务页面与轮询收件箱。但在实际使用中仍存在“能创建，但看不到执行情况、也收不到 Agent 返回结果”的断链，具体根因如下：

| 痛点类别 | 现网代码表现 | 直接影响 |
| --- | --- | --- |
| **运行期黑盒** | 触发后仅向 `harness_schedule_occurrences` 写入 `status='running', text=''`；桌面端在 `status == "running"` 时显式禁用“打开会话”（`session_busy`） | 用户无法了解任务已跑多久、在调什么工具、有没有卡死，也无法中途停止 |
| **缺少调试与控制入口** | 后端已有 `schedule.run`，但桌面端卡片未暴露“立即运行”与“停止”按钮；历史摘要在列表/详情中被截断为 512 字符 | 创建后只能干等到点才能验证；看完整结果必须导入成独立聊天污染侧栏 |
| **Bot 话题切换后投递失联** | `schedule_manage` 将桌面通知静态写死在创建时的 `source.SessionID`；桌面 `fallback_deliveries` 匹配不到本地会话时直接 `ack` 并丢弃正文，仅增加内存计数器 `unread_fallback` | 在 Bot 中切过“新话题”或重启应用后，结果不会送达当前 Bot 聊天窗，且未读数重启即清零 |
| **轮询静默失败** | 桌面端 `schedule.desktop.poll` 出错或 `ok != true` 时静默 `return` | 守护进程或端点异常时用户零感知 |
| **权限与异常不透明** | `schedule_manage` 工具文案称默认 Full Access，实际 `defaultApproval()` 最高限流到 Auto（原会话为 Ask 时保留 Ask）；无人值守命中权限请求时挂起为 `needs_attention` 且正文常为空；`personal_today.go` 仅对 `completed` 与 `failed` 提取摘要，漏掉 `needs_attention` 和 `unknown` | 用户以为任务没跑或返回了空结果，实际是卡在某个工具权限或后台子任务等待 |

---

## 二、业界最佳实践提炼与 DeerFlow 定位

综合 **OpenAI Codex**、**Meta Muse（含 Muse Code）** 与 **Claude Code** 在定时/自主 Agent 上的核心设计：

| 参照对象 | 核心实践 | DeerFlow 吸收与取舍 |
| --- | --- | --- |
| **OpenAI Codex** | 独立隔离线程执行；运行期提供 **Live Progress Streaming** 并可随时停止/介入；结果统一汇入 **Triage 分诊收件箱**；无实质发现自动归档（**Inbox Zero**） | 坚持独立 `run_session_id` 隔离执行；引入**只读实时进度与事件日志流**（不抢占写租约）；逐步构建服务端持久化分诊收件箱与降噪归档 |
| **Meta Muse** | 个人定时任务结果**主动推送到当前活跃主对话**；敏感动作暂停并清晰回报卡点；支持条件告警防打扰 | Bot 来源或指定路由到 Bot 的定时任务采用**动态路由 `bot_current`**，始终投递到 `personal.home.v1` 当前活跃话题 |
| **Claude Code** | 每次触发对应完整可回放的独立 Session，可在历史列表中逐次检查完整步骤、工具调用与权限拦截 | 保留每次触发的独立执行会话与 `harness_events`，提供页面内直接只读回放与可选打开会话继续处理 |

---

## 三、三阶段演进路线

### Phase 1：桌面端与 Bot 本机闭环（已完成）
目标：不动跨进程 ACP 协议与外部渠道，用最小改动面解决“看不见运行、收不到结果、没法立刻试跑/停止、不知为何卡住”。
1. **立即运行与停止控制**：桌面端卡片暴露「立即运行」（对接已有 `schedule.run`），Go 侧新增 `schedule.cancel` 并在运行中卡片暴露「停止」按钮；用户手动停止标为 `cancelled`，不计入连续失败次数也不触发自动暂停。
2. **运行期实时进度 + 只读事件日志面板**：
   - 调度器在执行期实时上报轻量状态（`started_ms`、`progress_phase`、`current_tool`、`tool_calls`），随 `schedule.snapshot` 返回，运行期间桌面端轮询自动提速至 2 秒；
   - 新增只读管理接口 `schedule.occurrence.events`，按 `after_sequence` 增量读取 `harness_events`（不抢占 `Coordinator` 写租约），并返回未经 512 字符截断的完整 `occurrence`；
   - 桌面端卡片内嵌可展开的「实时日志 / 完整结果」面板，**运行中与结束后均可打开**，不污染侧栏会话列表。
3. **动态推送到 Bot 当前对话 + 服务端持久未读**：
   - 新增桌面路由目标 `conversation: "bot_current"`：Bot 会话中创建的定时任务默认采用 `bot_current`，也允许在定时任务详情中一键切换推送到 Bot 当前对话；
   - `schedule.desktop.poll` 在出队时动态解析 `personal.home.v1` 的最新 `MainSessionID`，即使 Bot 切换过新话题仍能送达当前窗口；
   - 修复 `fallback_deliveries` 静默 `ack` 丢正文问题：未匹配到本地会话时仅确认拉取（`mark_read: false`），保留服务端 `is_read=0` 未读计数并在 `schedule.snapshot` / `schedule.desktop.poll` 返回 `unread_count`，侧栏角标与服务端同步不丢失；
   - 修复结果为空时的兜底文案（纯附件结果生成产物清单，子角色文本纳入兜底缓冲）。
4. **权限与异常透明化**：
   - 修正 `schedule_manage` 工具说明与 `defaultApproval()` 行为一致；
   - 执行因权限挂起、等待后台子任务、被取消或报错结束时，记录结构化 `attention_reason`（如 `permission_required:bash`、`waiting_tasks`、`cancelled`、`error:...`）并写入可读说明；
   - 修复 `personal_today.go` 对 `needs_attention`、`unknown` 缺失摘要/失败归因，以及纳入 `bot_current` 路由任务。

### Phase 2：服务端原生事件、Triage 收件箱与上下文闭环（已完成）
1. **服务端原生 `schedule_result` 事件 + Bot 上下文感知**：
   - `enqueueScheduleNotification` 在投递桌面通知的同时，在同一事务内向目标会话（`bot_current` 动态解析的 `personal.home.v1` 主会话或 `origin`）幂等 upsert `kind="schedule_result"` 的 `harness_events` 行（`run_id="schedule-<occID>"`，无锁不占用前台会话租约）；
   - `internal/acp/agent/agent.go` 回放 `schedule_result` 时投影为标准 `agent_message_chunk`（带 `_meta.deerflow.event="schedule_result"` 与结构化 `schedule` 元数据），刷新或离线重启后 Bot 聊天窗直接恢复结果；
   - `recentBotSchedulePrompt` 在 Bot 主会话的 `ForegroundInstructionAppend` 注入最近 24 小时内最多 3 条脱敏定时结果摘要，使 Bot 具备真实上下文感知；桌面端提供「在 Bot 中继续追问」按钮自动填充草稿并跳转 Bot。
2. **Triage 分诊收件箱与 Inbox Zero**：
   - 为 `harness_schedule_occurrences` 幂等新增 `triage_state`（`""` / `needs_attention` / `unread` / `archived` / `auto_archived`），`notify_when=changed` 无变化或 `skipped` 自动归档；
   - 新增 `schedule.inbox` 与 `schedule.triage`（`archive` / `unread` / `archive_all_unread`），桌面端升级为「收件箱 | 任务计划」双 Tab，按运行中 / 待处理 / 未读结果 / 已归档分组，支持一键全部归档与 Inbox Zero 空态。
3. **内联审批恢复与子任务收敛**：
   - 新增只读审批富化（`PendingApprovals` + `ExecutionVersion`）与 `schedule.occurrence.approve`（严格限定 `allow_once` / `reject_once` 且仅作用域匹配的挂起 `intent_id`），通过 `Scheduler.ResumeOccurrence` 在原 occurrence 上原地续跑并刷新通知与 Bot 事件；
   - 定时执行接入 `awaitScheduledTasks` 收敛后台子任务（`ContinueTaskWait` + `phase="waiting_tasks"`），避免定时任务过早结束为 `needs_attention`。
4. **全链路事件推送流化与重复会话冲突修复（Plan B）**：
   - Go 调度器改为 `wake` 通道 + 精准 Next-Due 定时器（点「立即运行」零延迟拉起，空闲 0 轮询），`awaitScheduledTasks` 改为 `statusfeed.Watch.Wait` 事件唤醒；
   - 新增 `ScheduleEventBroker` 与 `DFACP/1 WATCH` 长连接推送流（独立 `MaxWatchers=8` 上限、30s 心跳保活、满队列自动降级 `resync_needed`），实时广播 `schedule_changed` / `occurrence_started` / `occurrence_progress` / `occurrence_event` / `occurrence_finished`；
   - `waku-protocol`（v13）新增 `ServerMessage::DeerFlowScheduleEvent`，`waku-core` 常驻监听 `WATCH` 流并广播至全部在线 `desktop-app`；桌面端实时更新角标、原地更新卡片进度、流式追加日志抽屉，并在 `occurrence_finished` / `status_changed` 到达时立即拉取 Bot 通知（原有 2s/3s/5s 轮询全部降级为 30s 兜底，运行耗时改为纯本地 1s UI 重绘）；
   - 修复本地历史重复 Bot 副本冲突：`preferred_native_session` 严格优先已有活跃 ACP `runtime` 的本地副本，`drain_pending_schedule_deliveries` 与 `schedule_open_session` 统一复用 `session_for_native`，杜绝向旧副本投递引发的 `ErrAttachedElsewhere`（「该会话正由其他客户端使用」）。

### Phase 3：飞书主动推送（规划）
1. **飞书 `Im.V1.Message.Create` 主动推送**：复用飞书已配对 `Auth.Owner`（`tenant_key:ou_xxx`）与现有 `im:message:send_as_bot` 权限，在无历史 `reply_to` / `contextToken`（如桌面/Bot 发起的定时任务或清理过历史）时改走 `Message.Create` 主动发私聊消息，彻底消除 `reply_unavailable`。
2. **微信渠道说明**：微信 iLink 协议在发消息接口上强制要求入站带回的 `context_token`，不支持无上下文的纯主动推送，因此**微信不做纯主动推送改造**，保持现有“复用最近上下文”行为不变。

---

## 四、Phase 1 详细技术规格

### 1. 数据表增量迁移（`harness_schedule_occurrences`）
在 `go-harness/internal/automation/management.go` 的 `migrateSchedules` 中幂等新增以下列（兼容已有 SQLite 库）：
- `started_ms INTEGER NOT NULL DEFAULT 0`：实际开始执行时间戳（毫秒）
- `finished_ms INTEGER NOT NULL DEFAULT 0`：终态落库时间戳（毫秒）
- `tool_calls INTEGER NOT NULL DEFAULT 0`：累计工具调用次数
- `attention_reason TEXT NOT NULL DEFAULT ''`：结构化异常/暂停原因（`permission_required:<tools>`、`waiting_tasks`、`cancelled`、`blocked:<reason>`、`error:<msg>`）

运行中活跃进度（`progress_phase`：`starting | thinking | tool | responding`，`current_tool` 与实时 `tool_calls`）保存于 `Scheduler` 内存态，避免高频 SQLite 写锁竞争，在读取 `List` / `Get` / `History` / `GetOccurrence` 时叠加到 `status == "running"` 的记录上。

### 2. 管理接口契约（`DFACP/1 MANAGE`）
- **`schedule.cancel`**：入参 `{"id": "<schedule_id>"}`，取消当前运行中的触发；返回 `{"cancelled": true|false, "id": "<schedule_id>"}`。
- **`schedule.occurrence.events`**：入参 `{"id": "<occurrence_id>", "after_sequence": 0, "limit": 100}`，只读读取该次运行会话的 `harness_events`（脱敏且有界投影），返回：
  ```json
  {
    "occurrence": { "...": "完整 Occurrence（含未截断 outcome.text 与 attention_reason）" },
    "events": [
      { "sequence": 12, "kind": "tool_start", "tool_name": "bash", "tool_call_id": "call_1", "summary": "..." }
    ],
    "next_sequence": 12,
    "has_more": false
  }
  ```
- **`schedule.snapshot` / `schedule.desktop.poll`**：新增返回 `unread_count`（服务端 `is_read=0` 且非 `suppressed` 的终态触发数）；`DesktopDelivery` 新增 `target_route`（`bot_current | origin | desktop`），`bot_current` 在 `schedule.desktop.poll` 中动态解析为当前 `personal.home.v1` 的 `MainSessionID`。

### 3. Bot 动态路由规则
- 桌面端在 Bot 会话中通过 `schedule_manage(action="create")` 创建定时任务时，默认 `Notify.Conversation = "bot_current"`；亦支持显式参数 `notify_target: "origin" | "bot_current"`。
- 桌面端定时任务详情页支持一键切换“推送到 Bot 当前对话”。
- 执行仍严格隔离在独立的 `run_session_id` 中，不写入 Bot 主会话到 `harness_schedule_occurrences.session_id`，保持 `personal_home.go` 的资格隔离不变。

### 4. Phase 1 & Phase 2 验收清单
- [x] Go 单测覆盖：实时进度叠加、`CancelRunning`（标 `cancelled` 且不增加 `failures` / 不自动暂停）、`GetOccurrence`、`UnreadCount`、新列迁移、`triage_state` 自动归档、`Inbox`、`SetTriage`、`ResumeOccurrence`、`RecentForBot`。
- [x] Go 集成测试覆盖：Bot 会话创建默认 `bot_current` 且切换新话题后 `schedule.desktop.poll` 动态解析到新 `MainSessionID`；`schedule.cancel` 中止活跃任务；`schedule.occurrence.events` 运行中无锁增量读与终态全文读取；服务端 `schedule_result` 事件入库、`recentBotSchedulePrompt` 上下文注入、`schedule.inbox` / `schedule.triage`；端到端 `schedule.occurrence.approve` 恢复挂起 `write_file` 至 `completed` 并原地更新 Bot 事件。
- [x] 桌面端测试与校验：`bun run check:i18n` 通过、`cargo test --lib schedules` 与 `cargo check` 通过。
