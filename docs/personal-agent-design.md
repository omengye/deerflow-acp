# DeerFlow Personal Agent 详细设计与分阶段实施方案

设计与实施记录 · 2026-12-28 · 桌面与 Go 已实现 6.1 至 6.3、7.1、8.1 及四阶段 Bot 能力升级（阶段 A–D：任务概览摘要/失败归因/多日回看与跨任务每日主动预算账本、飞书/微信已配对私聊接入 Bot 当前话题、运行中原生子任务纠偏与可选完成简短汇报、忙时辅助模型即时回应）。7.2 Android Bot 暂缓，保留设计。

设计基线为 `codex/eino-alpha10-upgrade` 的 `6faff5d7`，承接 [Harness 前三阶段](harness-three-stage-plan.md) 与 [第四、第五阶段](harness-stages-4-5.md)。6.1 的实现见[桌面 Bot 入口](../desktop-app/src/app/bot.rs)和[当前话题引用](../go-harness/internal/runtime/personal_home.go)。桌面端连接支持 `personal.home.get` 的 Go 服务后才显示入口。

## 产品定位与交付顺序

**一个固定的 Bot，一条当前话题，多段相互独立的历史对话，始终共用同一套聊天界面。** 桌面侧栏的 **Bot** 与“本地会话”同级。点击 Bot 回到当前话题，换一件事时可以主动开新话题，想接着之前的工作时可以找回原对话。项目开发和临时分析仍可在普通本地会话中独立进行。

每个单人运行库保留一个当前 Bot 话题和最近 50 条 Bot 历史引用。本地会话与 Bot 话题分别管理。消息、草稿、工具回执和执行上下文按会话隔离，长期记忆继续按原有范围召回。

| 里程碑 | 用户能做什么 | 交付边界 |
| --- | --- | --- |
| **6.1 Bot 独立入口** | 点击即聊，首条发送前可选择工作目录 | 复用本地会话布局、输入框、模型和权限控件 |
| **6.1.1 新话题与历史对话** | 单击开启新话题，查看、继续、重命名或删除历史 | 复用未发送的草稿，保留最近 50 条引用，新话题不带入旧消息或摘要 |
| 6.2 后台办事 | 交办后继续聊天，查看进度和审批 | 复用 `background_agent`，验证前台及时结束，按真实回执展示任务卡 |
| 6.3 结果跟进 | 看到未读结果、跳回原任务、继续追问 | 原卡片更新、菜单角标和任务定位。复用子会话需经服务端校验 |
| 7.1 任务概览 | 查看待确认、进行中、已有结果的工作 | 汇总当前对话及 Bot 近期历史内仍需关注的事项，按原会话定位 |
| 7.2 Android Bot | 在手机继续当前话题、查阅历史和任务概览 | 复用手机的会话恢复和控制能力，历史与任务概览共用桌面端的可见范围 |
| 8.1 主动提醒 | 收到有变化且需要关注的提示 | 复用已有通知和定时投递，先做应用内摘要、去重与免打扰 |

**会话连续性。** 从 Bot 切到项目再返回，已发送消息及各自的草稿都应保持原样。复用现有模型、根预算和权限模式，打开 Bot、查看历史或查看任务概览均不触发模型调用。

### 从进入 Bot 到跟进任务

| 用户动作或事件 | 用户应看到的反馈 | 运行时的真实行为 |
| --- | --- | --- |
| 首次点击 Bot | 直接聚焦本地新会话同款输入框，可在下方选择工作目录 | 单独保存 Bot 草稿，首次发送时再向服务端申请新话题 |
| 写一半切到项目 B，再点 Bot | 回到 A 的当前话题和刚才的草稿，B 的内容留在 B | 按会话保存和恢复输入、面板及工作区，切换本身不发消息 |
| 在 A 中点“新话题” | 进入相同工作区的空白聊天，原草稿留在 A | 开始使用新话题后，A 进入 Bot 历史，原任务与审批继续留在 A |
| 再次点击“新话题” | 光标回到未发送的草稿 | 不创建空的原生会话或历史记录 |
| 新话题还没发送，想回到 A | 在菜单点“返回当前话题”，可继续在 A 中聊天 | 暂存未发送的草稿，下次点“新话题”时恢复 |
| “后台查一下昨天的构建为什么失败，只分析，别改文件。” | 收到真实任务编号后出现一张“排查构建失败”卡片 | 主模型通过现有工具派发，携带目标、只读要求和验收项。派发回执确认后结束本次前台回复 |
| “顺便解释一下缓存为什么会影响构建。” | 当前话题照常回答，排查任务仍在运行 | 上个前台回合已经结束，可以开始新回合。两个前台回合不会并发写同一会话 |
| 点“进度” | 显示最新状态、可见的步骤及等待原因 | 读任务树，零模型调用。不会给任务追加新指令 |
| 后台申请权限 | 卡片变成“需要你确认”，点击进入原有审批详情 | 核对这一次真实请求和参数。摘要、自然语言“可以”及卡片本身均不提供授权 |
| 排查完成 | 原卡片显示摘要、产物数量和详情入口 | 从逻辑节点更新。默认无需再让主模型读一遍结果 |
| “按刚才的结果，再比较上周同一分支。” | 从原卡片继续，显示新的执行记录，旧结果仍能查看 | 当前话题先核对原任务。符合条件时沿用子会话上下文，新任务单独记录用量 |
| 开启新话题后，从“历史对话”查看刚才的排查结果 | 原对话保留任务和审批，点击侧栏 Bot 可返回当前话题 | 查看不切换话题。旧通知按来源定位，原会话的临时要求、草稿和工具结果不进入新话题 |

“只分析”应进入交接约束。如需强制只读，交办前应确认现有角色和工具策略足以限制写入。文本约束本身没有隔离能力。当前计划或只读会话不能直接创建后台任务，界面应说明限制并保留用户输入。

## Alma 的哪些行为值得移植

对照了本地 Alma 源码快照 [`4282635e`](https://github.com/yetone/alma/tree/4282635e525dac03b2cd927fd8801a5b0abd495e) 的 Go 实现，也核对了上游使用说明和复盘。以下按用户行为选取参考，DeerFlow 的持久化、身份和执行语义以本项目为准。

| Alma 的做法 | 具体依据 | DeerFlow 取舍 |
| --- | --- | --- |
| Bot 可以开启新对话，保留身份和工作区，复用空对话 | [newBotChat](https://github.com/yetone/alma/blob/4282635e525dac03b2cd927fd8801a5b0abd495e/server-go/internal/server/botnewchat.go#L15-L99) 和 [Succeed](https://github.com/yetone/alma/blob/4282635e525dac03b2cd927fd8801a5b0abd495e/server-go/internal/threadshttp/succeed.go#L13-L89) | 复用 DeerFlow 新建与绑定流程，权限取新会话默认值。旧会话只调整展示位置，避免正式归档阻止重新绑定 |
| 默认个人助理保存最近 50 条历史当前话题引用，查询时补标题 | [SetMainThread 与 PastMainThreads](https://github.com/yetone/alma/blob/4282635e525dac03b2cd927fd8801a5b0abd495e/server-go/internal/personal/agent.go#L292-L367) | 仅记录 Bot 创建的对话，手工选入的普通会话更换后回本地。超限只移除最早引用 |
| 重活独立执行，结果回到原对话 | [内置 Personal Agent 使用说明](https://raw.githubusercontent.com/yetone/alma/main/electron/skills/bundled/personal-agent/SKILL.md) 和 [路由](https://raw.githubusercontent.com/yetone/alma/main/server-go/internal/personal/routes.go) | 后台派发、查看、停止走原工具和任务面板，结果按来源关联 |
| 对同一件事追加指令，已结束的工作也可继续 | [Dispatch、Send、Stop](https://github.com/yetone/alma/blob/4282635e525dac03b2cd927fd8801a5b0abd495e/server-go/internal/personal/turns.go#L823-L1234) | 保留“从原任务继续”的交互。沿用子会话上下文时仍创建新任务，保留每次执行的预算和回执 |
| 按工作而非聊天气泡汇总今日动态 | [BuildToday](https://raw.githubusercontent.com/yetone/alma/main/server-go/internal/personal/today.go) | 按顶层委派或定时触发归并，先显示需要处理的事项。首版无需模型生成日报 |
| 忙时区分普通问题、工作和原任务纠正 | [忙时处理](https://raw.githubusercontent.com/yetone/alma/main/server-go/internal/server/g249_personalbusy.go) | 先复用进度问答和当前回合干预。跨任务用明确引用，不让分类模型直接决定发给哪个执行 |
| 综合用户偏好、任务、日历判断是否主动联系 | [CheckInPrompt 和 BuildTriagePrompt](https://raw.githubusercontent.com/yetone/alma/main/server-go/internal/personal/texts.go) | 先用确定的等待、异常、到期和变化触发。未来需要语义判断时再用辅助模型 |
| 后台动作分类与每日费用限制 | [个人助理策略](https://raw.githubusercontent.com/yetone/alma/main/server-go/internal/personal/policy.go) | 沿用已有权限、来源复核和预算账本。保留人工确认，暂不增加独立美元计费体系 |

三个事故直接转成验收用例。Alma 的 [PM-327](https://raw.githubusercontent.com/yetone/alma/main/postmortem/327-personal-agent-reply-handling.md) 记录了整段主历史污染委派任务，[PM-333](https://raw.githubusercontent.com/yetone/alma/main/postmortem/333-personal-chat-machine-text-and-double-replies.md) 记录了补跑导致重复回复和推送，[PM-336](https://raw.githubusercontent.com/yetone/alma/main/postmortem/336-personal-agent-conversation-correctness.md) 记录了插话时回复错位和执行路径越界。对应措施是最小交接、同一结果只提示一次、按实际任务身份定位回复并由宿主执行权限检查。

## 当前项目的实现和缺口

### 从入口到执行

1. 桌面和 Android 用 Waku 访问服务端。Waku 的会话 UUID 标识界面记录，`ProviderResumeCursor::DeerFlow.session_id` 指向 Go 原生会话。`runtime_id`、`connection_id` 和 Go daemon 的 `instance_id` 分别标识不同生命周期，不能作为当前话题的长期主键。
2. 执行路径经 Waku 的 ACP 驱动与 Rust Bridge 到 Go。Go 的 [Coordinator](../go-harness/internal/session/coordinator.go#L174) 约束当前连接所有权和前台执行并发。[执行存储](../go-harness/internal/runtime/executions.go#L37) 还限制同一会话的存活执行。等待输入会释放部分执行资源，仍有持久执行占用该会话。`task_wait` 后不能马上再开一个独立前台回合。
3. 管理路径可复用桌面 [schedules.rs](../desktop-app/src/app/schedules.rs#L980) 的 `Command::DeerFlow`、[Waku daemon](../desktop-app/crates/waku-core/src/daemon.rs#L325)、[manage-envelope](../desktop-app/crates/waku-core/src/deerflow_config.rs#L868) 和 [ManageLocal](../go-harness/management.go#L144)。管理操作由已认证的控制入口调用。它适合维护当前话题引用及读取受限概览，不代表客户端已持有某条 ACP 会话。
4. [Go 宿主](../go-harness/deerflow.go#L788) 按回合装配记忆、技能、后台工具、定时工具等。团队会话有单独限制。保留 [个人记忆](../go-harness/personal_memory.go) 的全局偏好与工作区事实边界，以及 [记忆写入规则](memory-write-policy.md)。不把任务状态写成用户画像，不从工具输出推断新的持久授权。

### 可以直接利用的行为

| 已有能力 | 重要限制 | 设计影响 |
| --- | --- | --- |
| [后台工具](../go-harness/background_tools.go#L231) 与 [BindTx](../go-harness/internal/runtime/background_store.go#L304) | 创建绑定真实的发起回合、工具调用回执、角色、工作区、资源和根预算。计划模式、只读、角色策略、子代理开关或资源条件可能使工具不可用 | 保留唯一派发入口。页面不能自行构造后台任务，不能伪造一条成功工具消息 |
| [结构化交接](../go-harness/harness/delegation.go) | `handoff` 可以表达目标、约束、验收项和产物引用。报告和引用均不能代替真实回执或访问权 | 只传本次工作必需的信息，不复制当前话题或写入整段历史文件 |
| [任务树](../go-harness/internal/runtime/task_tree.go#L51) 与 [Waku 控制协议](../desktop-app/crates/waku-protocol/src/deerflow_tasks.rs#L51) | 已有逻辑节点、物理任务、等待、取消、审批、资源恢复和产物。读取要求附着原根会话。分页是实时游标 | 直接复用现有详情和操作。“任务概览”只做摘要与导航 |
| [前台干预](../go-harness/internal/runtime/steering.go#L66) 与 [进度问答](../go-harness/internal/runtime/task_progress.go#L32) | 目标是当前前台根执行。等待后代任务、客户端声明支持且问题是纯进度问句时可直接回答。其他追加要求在后续模型请求才可能生效 | 已具备一部分忙时交互。不能把父回合收到消息解释成正在运行的子任务已改变行为 |
| [后台收件箱](../go-harness/internal/background/inbox.go) 与 [自动续跑](../go-harness/internal/runtime/automatic_executions.go#L206) | 原生出站确认、界面已读、父模型消费是三个不同动作。自动续跑依赖原策略与当前连接 | 卡片展示不触发模型、不自动确认已读。没有连接仍可保存已提交结果，重新连接后按现状恢复 |
| [定时任务](../go-harness/internal/automation/scheduler.go#L90) 与 [通知投递](../go-harness/schedule_delivery.go) | 一张计划有多次触发。执行、已读、通知状态分开保存。桌面已有轮询、幂等插入和确认 | 复用触发记录，不为同一结果再建一条主聊天消息 |
| [工具回执](../go-harness/internal/acp/receipts.md)、[承诺续写](../go-harness/internal/engine/eino/action_continuation.go)、[Goal](deerflow-capabilities.md) | 仅在满足既有条件时进行补跑或目标验收，实际执行结果可能未知 | 不引入第二个反思循环。用户显式要求验收的任务继续走原 Goal 路径 |

### 四个会改变实现方式的细节

- **后台完成可以展示，不一定会主动生成文字。** [ContinuationPolicy](../go-harness/internal/runtime/background_store.go#L64) 的 `subagents.auto_continue` 默认关闭，启用时默认上限为 10，策略在派发时固定。[自动通知选择](../go-harness/internal/runtime/automatic_continuations.go#L101) 还会检查是否停止、已消费、等待原角色或受限。外部 ACP 后台任务在 [提交时](../go-harness/background_tools.go#L386) 清空该自动策略。不能承诺关掉所有客户端后主模型始终会继续回答。
- **有后端接口，不等于当前客户端支持。** Go 已有 `_deerflow/notifications/process`，[处理入口](../go-harness/continuations.go) 会给父模型创建受约束的新输入。现有 [Waku 任务 Action](../desktop-app/crates/waku-protocol/src/deerflow_tasks.rs#L51) 没有对应按钮操作。首版不增加该入口。当前源码和 [ACP 后台说明](../go-harness/internal/acp/background.md) 比[早期通知设计](eino-notification-continuation-design.md)更完整。
- **查询同一个任务的方式会影响后续处理。** UI 查询任务树只读取状态。模型通过 [task_status 等工具](../go-harness/background_tools.go#L494) 观察到终态时，同一根执行中符合条件的结果会登记交付。[后续回合查询早期任务](../go-harness/internal/runtime/automatic_continuations.go#L59)不会消耗原执行的通知。不要用模型工具替代 UI 刷新，也不要把卡片可见等同于主模型已读。
- **自然语言创建定时任务的权限要看执行逻辑。** [schedule_tools.go](../go-harness/schedule_tools.go#L71) 的工具说明提到默认 Full Access，但 [defaultApproval](../go-harness/schedule_tools.go#L180) 会取宿主默认值并限制到 Auto，原会话 Ask 则保留 Ask。手动创建还有自己的入口。展示以实际保存的计划和授权为准，实施时为文案与行为补一致性测试。

## 第 6 阶段 · 在 Bot 中完成当前话题和任务跟进

### 6.1 Bot 一级入口与共用聊天界面

[侧栏](../desktop-app/src/app/sidebar.rs)中的 Bot 和本地会话是独立入口。点击 Bot 读取当前话题，有现成会话时按原生 ID 找回，缺少本机副本时按原权限与目录加载。当前话题已归档时恢复原话题。没有话题时直接显示[标准聊天界面](../desktop-app/src/app/render.rs)，包括空白布局、输入框、附件、模型和权限选择、工作目录栏。首次进入无需欢迎页、目录弹窗或手动设置。

- 沿用本地新会话的项目选择逻辑。无项目时使用独立的临时工作区。选择已有项目、添加目录或切至“不使用项目”只改变未发送的 Bot 草稿，文字和附件保留，普通本地草稿不被覆盖。
- [新话题](../desktop-app/src/app/bot.rs)是单击菜单项。悬停只高亮，不展开子菜单。默认沿用当前 Bot 的工作目录、模型和仍可用的推理设置，权限按新会话默认值初始化。草稿和附件跟随原话题。普通“新会话”快捷键仍创建本地会话。
- [发送准备](../desktop-app/src/app/runtime.rs)在后台确定实际工作目录和工作树，随后创建原生话题，以返回的原生 ID 启动会话并按正常流程发送。重复点击、选择目录、查看任务面板都不会提前创建会话。失败时保留未发送内容，禁止静默降级到普通会话。
- 已开始的会话保持目录锁定。切换话题不会取消旧任务、转移审批或复制临时授权。侧栏仅显示一个 Bot，已确认的当前及近期历史话题在本地列表去重。

### 6.1.1 新话题、历史对话与数据迁移

[历史对话](../desktop-app/src/app/command_palette.rs)复用命令面板，支持日期分组、标题搜索和工作目录提示。点击条目只查看，仍可处理来源会话的审批。“继续此对话”经确认后恢复原上下文，前一个当前话题进入历史。新话题与继续对话都不会复制另一段聊天的消息、压缩摘要、工具调用或单次授权。

通过每行的省略号、右键或 Shift+F10 操作。重命名同步更新标题。删除前显示标题、目录和不可撤销提示，确认后仅释放本机持有的空闲连接。运行中、待审批、存在未决回执或由其他连接占用时保留记录。后端在删除事务内再次核对历史身份和版本，清除原生会话、已结束的关联任务及历史引用。桌面端收到删除确认后清理本地副本并刷新列表及任务概览。工作区文件保留。

#### 管理接口

[Go 管理入口](../go-harness/management.go)沿用实例标识和版本校验。[话题存储](../go-harness/internal/runtime/personal_home.go)在写事务中完成身份校验和更新。写操作都需提供 expected_instance_id 和 expected_revision，版本冲突后重新读取，不自动重放写请求。

| 操作 | 用途 |
| --- | --- |
| personal.home.get | 返回当前话题、可见历史、版本和任务概览能力 |
| personal.topic.new | 接受最终工作目录与合法的权限模式，由服务端创建会话 ID、配置及话题引用 |
| personal.topic.resume | 仅允许恢复当前可见历史中的 Bot 话题 |
| personal.topic.rename | 校验历史归属并修改标题，禁止空白、控制字符和超过 256 字符的标题 |
| personal.topic.delete | 在[会话删除事务](../go-harness/internal/runtime/session_delete.go)中检查目标仍为历史话题，阻止并发误删 |
| personal.home.restore | 恢复原生当前话题的归档状态 |
| personal.today | 读取任务概览，保留已有时间范围、提醒去重与来源校验 |

服务启动时仅清除原先手动选入的普通会话引用，缺少来源标记的旧记录按普通会话处理。原聊天、配置、任务和历史引用保留，无需用户操作。旧的 personal.home.set 管理操作已移除，客户端提供来源字段不能把本地会话转换成 Bot 话题。

### 6.2 后台办事与前台释放

在 Bot 当前话题标题栏点 **“···” → “后台处理”**，共用输入框会在现有草稿前加上可编辑的交办要求。重复点击只加一次，用户确认发送后才进入对话历史。也可以直接说“请交给后台任务处理，创建成功后告诉我，不用等它跑完”。原生交办需要开启子 Agent 并允许当前角色使用 `background_agent`。快捷动作只引导本轮模型调用，不改权限、系统提示或自动续跑设置。

| 场景 | 行为 |
| --- | --- |
| 普通闲聊、简单分析、必须看完结果才能回答 | 现有主 Agent 直接处理，需要等待时沿用现有工具语义 |
| 用户明确要求后台独立完成 | 请求主 Agent 调用 `background_agent`，使用简短标题和自包含的 `instruction`。必要时附 `handoff.goal / constraints / acceptanceCriteria / artifactRefs` |
| 用户要求“执行完检查并告诉我”，且主回合依赖结果 | 允许 `task_wait` 与原执行自动唤醒。界面明确显示“等待子任务”，保留进度、追加和停止操作 |
| 要求后台做，同时希望继续聊天 | 派发后结束当前主回合，避免 `task_wait` 或循环轮询占住会话。收到有效任务回执才能说“已交办” |
| 存在显式 Goal、审批、权限限制或待确认操作 | 保留原约束。派发成功不能标为目标已完成。用户要求的结果性验收仍由原任务路径完成 |
| 工具不存在、角色不允许、资源不兼容、预算耗尽 | 说明限制，允许保留草稿或由用户选择普通处理。不能偷偷换到更高权限或改用系统后台命令 |

**话题与任务的交接边界。** 独立工作只传本次目标、约束、验收条件和必要的产物引用。工具输出和中间日志留在任务会话，当前话题优先展示状态、简短结论、阻塞原因和产物入口。查看全文沿用原任务详情，卡片刷新不把报告重新写进聊天。新话题不接管旧话题的结果、预算、连接或审批。

优先验证现有模型能否稳定遵循显式交办。若经测试仍频繁派发后立刻等待，再在 [扩展装配](../go-harness/deerflow.go#L788) 为新当前话题的前台根回合补一段短提示，使用 [ForegroundInstructionAppend](../go-harness/internal/engine/eino/prepared.go#L457)。提示只描述可用工具和交互约定，不能把工作区、权限或当前任务清单写入系统提示。角色执行、定时、渠道、自动通知和旧检查点不得因切换当前话题改变行为。若需持久化提示版本，单独验证 [严格检查点解码](../go-harness/extensions.go#L394) 和新旧版本兼容，首版无需更改该格式。

**回执决定展示。** 派发提交有可能先写库，随后通知环节出错。[工具返回逻辑](../go-harness/background_tools.go#L552) 会尝试保留已接受的任务 ID。遇到这类错误先核对任务树，不能因工具返回错误重复派发。找不到可靠回执时显示“尚未确认是否已创建”，保留原消息供核对。模型自述“已开始”不能创建卡片。

**验证前台释放。** [桌面联调](../go-harness/cmd/deerflow-desktop-smoke/bot_background.go)在隔离环境把后台写文件停在审批处，核对派发回执与任务树。第二个问题必须在同一 Bot 收到回答，文件仍未写入。仅允许一次后，原任务完成写入，根节点和任务编号保持不变。[Go 回归](../go-harness/background_regression_test.go)另用 `detached_topic` 验证父会话的无关输入不会传给子任务，切换话题再返回仍能查到原结果。两项验证使用脚本模型，真实模型遵循交办要求的稳定性需单独评估。

#### 桌面任务卡

6.2 先在原派发消息处放一张卡，能看进度、进入审批、打开详情，任务结束时显示终态。6.3 补充结果摘要、未读提示、回到原任务和追问。用户切到别的会话时，后台进度不得抢焦点、切换会话、改写草稿或追加一条相同结果的聊天消息。

[回执与消息匹配](../desktop-app/src/app/deerflow_tasks/result_history.rs#L377)和[聊天任务缓存](../desktop-app/src/app/deerflow_tasks.rs#L1343)由原生和外部 Agent 共用。Bot 的当前话题及历史对话可显示原生直接委派的进度、等待原因和终态。外部结果保留原有测试结论、代码变更和详情样式。

- **归属**。原生会话内按 `(rootId, node.id)` 识别逻辑节点。优先用持久化派发回执的任务编号匹配任务树，即使跨轮复用工具调用 ID，也保留各轮的原始回执。旧记录缺少任务编号时，仅在 `originToolCallId` 对应唯一一条派发记录和唯一一个任务节点时回退匹配。同轮多任务分别展示。无法唯一定位原消息的任务只留在任务面板。
- **展示**。标题来自任务描述的短首行，显示状态、最近更新时间、必要的等待原因、简短结果和“查看详情”。任务仍在进行时不显示虚构百分比。结果为空、截断或仅为模型自述时明确标注。已完成只描述该次执行，不能推断构建通过、目标验收通过或文件已送达。产物数量若只有首批数据就显示“至少 N 项”或仅给入口。
- **更新**。复用 [TaskBrowser](../desktop-app/src/app/deerflow_tasks.rs) 和 [聊天任务扫描](../desktop-app/src/app/deerflow_tasks/chat_scan.rs)。`_deerflow/runtime/status_changed` 只让相关缓存失效。运行状态和任务概览在打开、重连和手动刷新时读取快照，平时按变更通知合并读取，旧服务也不定时轮询。概览通过 `overview` 区分任务变化和普通模型、工具用量更新。读取期间保留原按钮和已有内容。任务面板筛选了历史根时，聊天仍用未筛选视图。页面未齐或刷新失败时显示部分数据，不据此移除任务。
- **去重**。同一物理 `taskId` 只接收匹配连接和请求代次的最新版本。物理任务因续跑切换时，依据服务器返回的逻辑节点、当前 `taskId` 与 `continuationOf` 更新，不能跨物理任务比较版本数字。重连、回退和加载旧会话后按回执与任务树重建，不把 UI 卡片写成新的用户或助手消息。
- **交互**。复用 [原有审批详情](../desktop-app/src/app/deerflow_tasks/approvals.rs)、[产物](../desktop-app/src/app/deerflow_tasks/artifacts.rs) 和子树停止。点击前重新读取目标节点，按能力、`allowedActions` 和当前版本决定可用操作。卡片只提供导航和明确操作入口。所有查询在后台执行，列表复用已有虚拟化，刷新时只更新受影响行和无障碍标签。

| 场景 | 使用哪条现有路径 | 严禁混用的行为 |
| --- | --- | --- |
| 原前台已在 `task_wait` | 有连接且依赖满足时恢复原 `runId / inputId`，预算不变 | 不另发 prompt，不再处理一次终态通知 |
| 主回合已结束，未启用自动续跑 | 卡片显示结果，用户可以主动追问 | 不把打开卡片或查看任务概览视为请求模型总结 |
| 原任务明确允许自动续跑 | 由 [现有调度器](../go-harness/internal/runtime/automatic_continuations.go) 选择，按通知唯一性创建续跑，沿用原根预算和原接收角色 | 不因绑定 Bot 而打开全局开关，不从桌面再补发请求 |
| 客户端断线或服务重启 | 重连后恢复已持久化的状态。等待资源、暂停、未知结果分别处理 | 不承诺客户端离线时一定有模型汇报。不能自动重新授权或重放已开始的工具 |

卡片和模型汇报可能同时存在。卡片负责事实状态，已有回复负责解释。沿用 [桌面完成通知延后逻辑](../desktop-app/src/app/streaming.rs#L806)，避免把“主回合已派发”提示成“整个任务已完成”。不要按回复文本相似度删除消息。

### 6.3 结果跟进、未读提醒与追问

#### Bot 菜单角标

标题栏的[运行状态按钮](../desktop-app/src/app/deerflow_tasks.rs#L2267)沿用 `child_active_count`，表示活跃子 Agent 数。**侧栏 Bot 的数字回答“有几件事等我看或处理”。** 两处数字独立，点击 Bot 仍直达当前话题，用户从卡片或原任务面板查看详情。 历史话题中的待办留在原对话，7.1 再从“任务概览”汇总。

- 只统计当前话题中已确认的待处理事项和本机未读的新结果。按顶层委派归并，同一工作有多个待批子项或同时有结果时计一次。普通运行、排队和依赖等待不计数。全部处理完就隐藏数字。
- 待审批持续到实际解决或撤销。未读结果按当前任务及终态版本去重，用户主动打开详情且返回的数据与当前会话、任务、终态版本匹配时才清除本机提示。仅打开 Bot、后台刷新或展示卡片均不代表批准、投递确认或模型已消费。
- 6.1 起就将原本属于该会话的[定时投递未读提示](../desktop-app/src/app/schedules.rs#L830)随入口移到 Bot，沿用原有清除语义。只有会话级布尔值时沿用圆点，不推算条数。6.3 若数据不全且有已知未读或待办，也只显示圆点。切换话题时提示跟随原会话。6.1.1 起，已在本机确认的历史未读圆点随该条目显示在“历史对话”中，不加到新当前话题的数字上。
- 复用现有任务刷新和[本机界面状态](../desktop-app/src/app/deerflow_tasks/attention.rs)，首次完整加载建立基线，旧终态不集中报未读。未读状态随本机任务面板保留，桌面进程重启后重新建立基线。未连接时不为统计主动附着，不承诺跨设备同步已读，不新增收件箱或后台扫描。任务事实保留在原会话和任务树中。

#### 追问、改要求和停止

| 用户意图 | 6.3 的行为 |
| --- | --- |
| 只看进度或结果 | 卡片直接读取。若在等待任务的回合中输入“进度呢”，沿用 `progressReplies` 和 `answered` 记录 |
| 纠正正在进行的前台工作 | 复用 [Steering 协议](../go-harness/internal/acp/agent/steering.go)，携带目标 `runId`、`expectedVersion` 和稳定 `requestId`。区分已接收、已应用、已拒绝。不会打断已执行的工具 |
| 修改还在运行的独立后台任务 | 只能确认宿主实际接受的操作。可查看详情、停止这棵子树或保留补充草稿。如果要求立即停止，走已有取消流程，等终态确认后再由用户决定是否重新交办 |
| 询问已完成任务的内容 | [“追问”](../desktop-app/src/app/deerflow_tasks/result_history.rs#L458)将可见标题、原任务编号及历史修订号带入来源会话的草稿，用户发送后由原父会话读取 `task_status`。在 Bot 历史中先提示“继续此对话”，用户确认前不切换话题、不发送 |
| 让已完成的任务再做一步 | 仅从原父会话发起新的正常回合，先验证归属、终态和可复用性。复用成功时保留原上下文，新任务有新编号和本轮根预算。界面显示来源和新回执 |
| 同时有两项任务，用户只说“那个继续” | 若没有唯一可靠引用，显示候选标题让用户选。禁止按最近完成时间猜测、停止或批准 |

**用户可以直接打字追问。** 主模型能从当前会话的真实回执唯一确定目标时，直接查询该任务。长对话压缩丢失编号时，用户可从原卡片补充引用，无需记住 ID。引用只包含可见标题和有限的定位信息，不自动拼入结果全文。切换会话、历史修订变化或目标已被删除时，失效引用不能随草稿发送到新位置。新话题里只有“接着昨天那个做”且没有可确认的本话题回执时，提示用户从“历史对话”或“任务概览”定位来源。不能仅凭最近完成时间将旧任务改派给当前对话。

**已完成后的复用有两套现成契约。**

1. 原生任务支持 [`background_agent.childSessionId`](../go-harness/background_tools.go#L37)。模型经 `task_status` 获取本会话已授权的任务信息，沿用其子会话引用。客户端不额外保存子会话内容，也不能直接打开私有子会话。[Eino 提交语义](../go-harness/third_party/eino/adk/backgroundtask/subagent/subagent.go#L955) 支持复用，宿主 [BindTx](../go-harness/internal/runtime/background_store.go#L304) 还要核对原父会话、工作区、模型、模式、权限和配置版本。对显式提供的子会话引用，在[提交前](../go-harness/background_host.go#L332)和[创建事务内](../go-harness/internal/runtime/background_store.go#L253)均检查，确认属于当前父会话、角色相符、之前的工作已完成且没有并发占用，防止把不认识的 ID 当作新子会话。
2. 外部 ACP 任务使用 [`externalAgent + followupTaskId`](../go-harness/background_external.go#L22)，沿用原代理、会话和工作目录。现有宿主要求同一父会话、相同工作区、已完成且无阻塞。不混入原生 `childSessionId`。

追问中的 ID 只用于定位。**6.3 先交付从原卡片继续提问。** [脚本模型测试](../go-harness/background_regression_test.go)覆盖同一子会话读回上轮标记、独立根预算和回执，以及未知编号、跨会话、角色变化和并发占用的拒绝路径。目标已变、用户已停止、仍有等待项、结果不明或历史失效时拒绝沿用。不能静默创建重复工作。若需要全新任务，说明将沿用哪些可见结论，用户选择后再发起。旧任务记录与花费保持不变。

## 第 7 阶段 · 任务概览与跨端查看

### 7.1 任务概览

**现在有什么需要我决定？哪些工作还在进行？今天得到了什么结果？** 从 Bot 标题栏打开“任务概览”，复用右侧面板区域。默认进入 Bot 仍然显示当前话题。汇总当前话题和 6.1.1 可见的近期历史中尚未完成、待处理的工作及当天结果，包含已核对来源的定时任务。普通问答、每次模型调用、每条日志和每一级子 Agent 不单独占一行。

示例为界面文案草图，数据仅用于说明。

| 分组 | 条目 | 点击后的去向 |
| --- | --- | --- |
| 需要你处理 | 构建排查 · 1 个工具请求待确认 | 原会话 → 对应任务 → 审批详情 |
| 需要你处理 | 每日巡检 · 运行中断，结果未知 | 该次计划记录及原执行会话，先核对回执 |
| 进行中 | 整理周报 · 等待 2 个子任务 | 原任务树，展开对应分支 |
| 今日结果 | 昨日构建失败原因 · 有结果可查看 | 原派发消息或任务详情 |
| 已折叠 | 4 次无变化或已跳过的检查 | 对应计划历史 |

#### 数据来源、归并和权限

| 事项 | 定位与归并 | 展示和过滤 |
| --- | --- | --- |
| 前台执行 | 原会话加 `runId`，关联 `root_budget_id` | 仅纳入还需要处理的执行或真实长等待。纯依赖等待与对应后台条目合并，普通成功回合不计入 |
| 后台工作 | `(rootSessionId, rootId, nodeId)`。同一轮里两个直接委派保留两行，重试和逻辑续跑沿用同一行 | 子孙的实际审批、失败或阻塞上提到所属项，点击定位到真实节点。父节点结束而子孙仍在进行时不能显示全树完成 |
| 定时任务 | `occurrence.id`。同一 `schedule_id` 的不同触发保留各自结果，复用执行会话也不合并 | 用 `Spec.Source.Kind == desktop`、`Source.SessionID` 与工作区一起核对。`Outcome.SessionID` 指向执行会话，不能用它猜发起者。无可信来源的计划仍在原计划页 |
| 投递 | 附属于原事项的状态 | `suppressed`、`enqueue_failed`、`delivered` 等只解释通知。投递失败时可以显示“结果已生成，通知未送达”，不能把原工作算作失败或重新启动 |

**优先规则**按真实等待与阻塞、进行中、有结果、安静记录的顺序选一个主分组，其他信息作为标签。`waiting_input` 需要看等待类型。`permission` 和带待批项的 `mixed` 才提示审批，`task_wait` 显示等待，`cancelled_roles` 不索要批准。`suspended`、资源不兼容、`needs_reconciliation`、`unknown` 等按事实显示“已暂停”“检查连接”或“结果待核对”。终态失败当日可见，不把每次历史失败永久挂成未处理。缺数据时显示“状态待刷新”。

**前台审批的提醒边界**

- 普通前台对话、工具调用和 Auto 策略或模型审核都不提示用户。权限请求先进入 `suspending`，此时请求可能由系统直接处理。只有前台执行进入 `waiting_input` 且仍有待批准的权限请求，才显示“有操作需要确认”。有明确阻塞原因时保留阻塞信息。
- 聊天区已展示当前 Bot 话题的审批卡片时，标题栏、概览列表和侧栏角标过滤这条重复审批。切到其他话题或新草稿后，按实际待处理状态重新展示。后台任务、历史话题、定时任务和独立阻塞项不受影响。
- 审批结束后，桌面移除对应缓存条目，忽略早于审批事件的响应，立即查询并在状态提交后再核对一次。新审批会取消旧请求的短暂等待。保留其他事项的提醒标识，避免重新弹出当天已关闭的相同提醒。
- 计划因失败自动暂停并标记为 `needs_attention` 时，保留最近一次相关失败供处理。恢复计划后，普通失败回到当日结果。正常运行的计划只显示进度。

时间范围按客户端指定的 IANA 时区计算当地今天的起止，使用半开区间，按日历跨天，覆盖夏令时和跨午夜。客户端不传时用宿主默认时区并返回实际使用值。正在运行和仍待用户处理的事项跨日保留。已结束的后台工作按可核对的终态更新时间归日，定时触发按 `due_ms` 归日并标明计划时间。对于同一触发，投递重试不改变归日。首版不提供任意历史报表，旧记录从原入口查看。

#### 查询实现

[桌面入口和面板](../desktop-app/src/app/bot/today.rs)通过 `personal.home.get` 返回的 `today_supported` 识别能力。旧服务不显示入口。桌面在后台获取本机 IANA 时区，无法识别时由宿主选用默认值。[只读查询](../go-harness/internal/runtime/personal_today.go)在一个 SQLite 事务内核对绑定及可见来源，前台、后台、计划各限制 200 个候选，合并后最多展示 50 项。投递回执通过已有的 `ScheduleDeliveryStates` 批量核对。计划跳转沿用原计划历史范围，记录已超出范围时给出提示。

新增一个只读 `personal.today` 管理操作。请求带 `timezone`、`expected_revision`，并沿用实例检查。返回当前话题版本、时区、生成时间、`items` 和 `partial`。条目只提供 `kind`、稳定键、来源会话、标题、分组、状态、时间、等待原因枚举、必要的导航 ID 和可选投递状态。**不返回原始工具参数、子会话正文、模型推理、完整任务指令、凭据、文件路径或产物正文。** 标题使用受限长度的展示名并脱敏，无可靠标题时使用“后台任务”等通用名称。完整结果只在原会话按现有授权读取。

1. 没有当前话题时保留历史入口，暂停“任务概览”汇总和主动提示。已有当前话题时从同一版本取当前话题及仍可见的 Bot 历史引用，去重后最多 51 个来源。复用资格校验，按原会话查询。已回到本地的普通会话及超出历史上限的旧会话仍从本地、通知或原任务面板进入。管理凭据用于限定范围的摘要读取，不能伪造 `TaskActor.OwnerID`，也不调用需要在线所有者的 `TaskTreeNodeTx`。打开具体任务时才复用原会话加载与审批路径。
2. 使用 [`harness_executions`](../go-harness/internal/runtime/executions.go#L37)、[`harness_background_tree`](../go-harness/internal/background/tree.go#L25)、[绑定记录](../go-harness/internal/background/store.go#L24)、[原生任务状态](../go-harness/internal/storage/sqlite/store.go#L130) 和 `harness_runs` 做有界读取。使用与 [任务树](../go-harness/internal/runtime/task_tree.go#L274) 相同的逻辑身份和等待分类，能抽取纯函数就共用。不要从标题、消息顺序、运行总耗时或最近一次根回复推测状态。例如 [CommitAttemptTx](../go-harness/internal/runtime/background_store.go#L658) 会把暂停、待执行和等待输入都投影为业务运行表的 `waiting_input`，这些值不能直接转成“需要审批”。
3. 用 [automation.Source](../go-harness/internal/automation/source.go) 校验计划范围。定时任务只查匹配的计划和触发记录。`Scheduler.History` 有 100 条上限，不能先把全库最近 100 条取回再按来源筛选。沿用已有保留期，计划或会话已删除时不从旧通知还原详情。
4. 先取未解决项，再取当天终态。建议首次返回最多 50 行，候选和文本长度也要有界。超过上限、数据缺失或某类读取超时时标明 `partial`，保留原任务面板和定时任务入口。不能显示“全部完成”或把部分计数当总数。首版不加历史分页、物化视图或新索引，先看查询计划和压测结果。
5. 只在打开、手动刷新、回到前台或已知来源变化时合并刷新。复用现有通知使快照失效，未附着会话只在下一次刷新核对。展示最后更新时间。禁止逐会话自动 attach、全表读取对话、在管理锁中等模型或逐条向子任务发请求。

#### 桌面导航

桌面沿用 6.1 的会话定位和[任务导航](../desktop-app/src/app/deerflow_tasks.rs#L976)。点击“任务概览”条目时，先回到来源会话，等待正确连接的 Ready，再重新读取节点。被其他连接占用时显示“请回原会话处理”，不抢占或关闭别人的连接。来源修订发生变化时丢弃过期的异步结果。 来自历史对话的条目标明来源，查看或处理原审批不切换话题。需要发起新回合时按 6.3 的“继续此对话”流程执行。

### 7.2 Android Bot（暂缓）

Android 端保留后续设计，使用同一份运行库的当前话题和历史。可按连接档案隔离缓存并查看任务概览。桌面端此次变更不修改 Android。

手机“任务概览”只提供查看和跳转。原聊天能力按当前连接支持范围开放，未支持的后台操作提示回桌面。前台审批走原已验证交互卡，不能通过“任务概览”绕开控制历史、`pendingHistory` 或 `history_revision`。不需要为此升级 Waku 主协议。手机进程被系统终止时不承诺实时送达。

### 后续按需扩展跨项目关注

若当前话题及 Bot 历史仍经常漏掉其他项目的待办，再允许用户在其他普通会话菜单选择“在任务概览关注”。复用当前话题资格检查和同一个版本化偏好，显式保存少量原生会话引用，允许随时移除。只向客户端汇总状态与导航信息，跨工作区条目默认用通用标题。不会把其他项目会话交给主模型检索，不能用当前话题审批另一个项目。团队、渠道和他人身份不自动加入。

## 第 8 阶段 · 有节制的主动提醒

### 8.1 基于已有事件的主动提醒

桌面打开 Bot 后，标题栏的“任务概览”只在有待处理事项时显示简短提醒。关闭后沿用本机偏好目录和原子写入方法，在 `bot-reminder.json` 保存日期与短摘要。摘要包含服务节点、当前话题、话题版本和未解决事项的身份及版本，不含消息正文。单纯刷新、投递重试与进度变化不生成另一条提醒。没有当前话题、离开 Bot 或切换连接时不展示上一份提醒。首版没有新增锁屏通知、定时轮询、模型调用或独立的免打扰设置。

用户说“每天早上九点帮我检查构建，有问题再告诉我”时，沿用 [schedule_read / schedule_manage](../go-harness/schedule_tools.go)。创建前确认请求确实涉及未来执行，创建后展示实际时区、下次运行、工作区、权限和投递位置。修改计划使用最新 `expected_revision`，同一创建请求复用原请求键，网络结果不明时先查询。计划的结果回到创建时的来源，不跟随当前话题切换。

| 事件 | 默认行为 | 费用与打扰边界 |
| --- | --- | --- |
| 后台派发、排队、普通进度、依赖等待 | 只更新卡片 | 不新增通知或模型调用 |
| 出现新的人工审批请求 | 复用原确认卡与已有提醒，任务概览置顶 | 锁屏仅显示“有一项操作需要确认”，不展示命令、参数或结果正文 |
| 明确失败、资源丢失、结果未知 | 任务概览展示原因类别与原入口，用户可选择提醒 | 不自动重试有外部影响的操作，不为“解释失败”自动调用模型 |
| 已有定时任务完成 | 遵守原计划的 `always / failure / changed` 和实际投递状态 | 原计划本身可能付费。汇总、显示和去重不额外推理 |
| 用户主动打开 Bot，仍有未解决事项 | 复用标题栏“任务概览”入口提供可关闭的简短提示，不在聊天上方叠加待办卡片 | 先做应用内提示，无待办不显示。不开启固定次数的每日问候 |

[shouldNotify](../go-harness/internal/automation/scheduler.go#L1144) 的 `changed` 比较去掉首尾空白后的结果文本，首次成功以及非成功结果也可触发。包含动态时间戳的报告容易每次都不同。仅关心异常时优先用 `failure`，但它依据执行状态，模型成功返回“构建红了”仍可能是一次成功执行。**业务异常和 Agent 执行失败要分开。** 对这类巡检可让用户选择稳定格式的 `changed` 报告，说明首次会通知。若明确要求“构建异常才推送”，现有过滤器无法严格表达时直接说明，不把 `failure` 误配成业务告警。后续需要精确判断时只接可信结构化业务状态。

#### 如何避免重报与漏报

1. 以原生事件为依据。审批按互动和有效意图版本识别，后台完成按逻辑节点、当前物理任务和终态版本识别，定时按 `occurrence.id` 识别。不同来源的 ID 不互换。已有通知的事件只更新任务概览，避免重复通知。
2. 桌面继续使用 [原定时投递链路](../desktop-app/src/app/schedules.rs#L701)。先将应接收的结果持久化，再确认投递。投递确认与用户已读分离。查看任务概览、展开摘要、刷新、断线恢复都不调用 `schedule.ack`、`notifications/process` 或任何审批接口。
3. 新增的主动摘要默认只在应用内显示。关闭一次后，本机只记录当前未解决事项集合的短摘要和本地日期，集合不变当天不重现。切换服务端或当前话题隔离该状态。重连首屏只重建现状，不能逐条重放历史通知。若后续增加系统提醒，默认关闭，可设静默时段，恢复时最多一次合并提醒。用户明确约定的定时提醒沿用原设置。
4. 离开 Bot 或更换话题不会删除已有计划。原计划页仍可暂停或删除。服务停止期间沿用已有过期和补偿规则。

### 暂缓的能力和启用条件

| 能力 | 何时值得做 | 最小可行边界 |
| --- | --- | --- |
| 给运行中子任务追加文本 | 观察到“停止再交办”频繁造成重复成本 | 只支持当前所有者、一个明确的原生目标与稳定请求 ID。在子任务下一次模型请求前消化，返回已接收、已应用、过期、拒绝。先证明与审批、切换物理任务、取消和重启不冲突，再开放。现有前台 Steering 不能直接套用 |
| 跨项目自动派发 | 用户确有集中交办多个独立仓库的需求 | 先提供“去目标会话交办”的可见草稿，展示目的地、工作区与权限，由用户发送。禁止当前话题静默借用其他会话连接、MCP 或凭据 |
| 语义关怀、承诺追踪 | 规则提醒覆盖不了真实漏项，且用户愿意启用 | 只读用户明确关注的事项和相关记忆，先输出可忽略的建议。新增模型工作须有限次、每日总量约束和真实计量，预算不足时退回规则。不能从闲聊自动建立永久计划 |
| 邮件、飞书、微信、语音设备等事件分流 | 已选择可信来源和具体处理目标 | 从一种来源开始，用来源账号、会话、事件 ID 去重。先只做忽略或提示，再评估发起新工作。外部正文绝不等价于本人命令。保留[渠道绑定](channel-plugins.md)和[来源复核](../go-harness/schedule_sources.go)，身份关联须由用户明确建立 |
| 独立手机推送、外部多 Agent 工作台 | 已量化的离线漏报或外部代理管理需求 | 单独评审。现有 Android 后台连接、定时补查、外部 ACP 和 Agent Team 继续使用 |

避免在首版做第二套记忆或人格文件、自动扫描所有历史、通用事件总线、个人 Agent 专属模型路由、独立审批中心和日历服务。既有根预算只能约束一棵任务树，不能当成全天所有主动工作的总额度，因此本方案不引入隐式周期性模型调用。

## 实施拆分与交付标准

**6.1 至 6.3 共用现有会话和后台执行器。** 话题回归见[话题与生命周期](../go-harness/internal/runtime/personal_home_test.go)、[管理接口](../go-harness/management_home_test.go)、[模型请求隔离](../go-harness/personal_topics_test.go)和[桌面交互](../desktop-app/src/app/bot/tests.rs)。后台回归见[前台释放与子会话续办](../go-harness/background_regression_test.go)、[消息定位](../desktop-app/src/app/deerflow_tasks/result_history.rs)和[角标去重](../desktop-app/src/app/deerflow_tasks/attention.rs)。脚本模型用于验证执行路径，不代表真实模型一定会遵循交办方式。下表为发布验收目标，仍需实机检验。

### 后续交付与依赖

| 顺序 | 建议落点 | 实施内容与退出条件 |
| --- | --- | --- |
| 6.2 后台办事 | [后台回归](../go-harness/background_regression_test.go)、[等待与进度](../go-harness/background_build_progress_test.go)、[自动通知](../go-harness/automatic_continuations_test.go)、[任务面板](../desktop-app/src/app/deerflow_tasks.rs) | 先用隔离库和脚本模型验证“派发后前台结束 → 第二个问题 → 后台终态 → 再查结果”。对比 `task_wait`，验证 [foreground_blocks_queue](../desktop-app/src/app/deerflow_tasks/foreground.rs#L132) 对原生任务的处理。再接交办草稿、原消息任务卡和审批详情。验证子任务未收到无关话题，切换话题后原报告仍归来源会话。保留退出保护、停止语义和已有外部卡片 |
| 6.3 结果跟进 | [结果定位](../desktop-app/src/app/deerflow_tasks/result_history.rs#L296)、[聊天任务扫描](../desktop-app/src/app/deerflow_tasks/chat_scan.rs)、[完成通知](../desktop-app/src/app/streaming.rs#L800)、侧栏与后台工具 | 交付结果摘要、未读角标、点击定位和追问。同一结果只提示一次。验证历史任务先回到原父会话，无法唯一定位时不派发。另测同一子会话第二次执行能读取上轮标记，新任务编号、预算和回执独立。验证不通过时仅保留查结果和追问 |
| 7.1 任务概览 | `go-harness/management.go`、`internal/runtime`、`internal/automation`、Bot 标题栏和右侧面板 | 只读汇总当前与近期历史内的事项，按来源归并，点击返回原会话且不切换话题。通过分页不完整、跨日、失效权限及重复触发测试后再考虑关注其他会话 |
| 7.2 Android Bot | `deerflow-app` 的 `data/waku`、`data/schedule` 和 Compose 会话入口 | 手机和桌面共享当前话题和近期历史，查看旧话题不切换话题，使用相同时区时看到同一批事项。旧客户端仍能聊天，换档案后不显示上一档案的缓存 |
| 8.1 主动提醒 | [已有定时页面](../desktop-app/src/app/schedules.rs)、[投递实现](../go-harness/schedule_delivery.go)、Bot 的“任务概览”入口 | 复用原通知，增加应用内待办摘要、去重与免打扰。无新模型请求或外发渠道。验证启用、关闭、重启与原计划独立 |

### 必须覆盖的回归场景

#### 桌面 Bot 入口、话题隔离与历史对话

| 编号 | 操作 | 预期 |
| --- | --- | --- |
| T1 | 初次进入、反复点新话题、切换目录并发送 | 共用聊天布局，菜单无悬停位移，最终目录只产生一个原生 ID |
| T2 | 同项目本地草稿与 Bot 草稿交替输入，添加附件后切换目录 | 草稿隔离，附件保留，切换不发送，权限取新会话默认值 |
| T3 | 在 A 留下仅本次有效的限制、工具输出和唯一测试标记，压缩后开启 B，向 B 发送首条消息 | 用隔离的脚本模型检查实际请求。B 不含 A 的消息、摘要、工具结果或临时约束。另设符合范围的长期偏好验证能正常召回 |
| T4 | 从历史查看 A、返回 B，再选择“继续此对话”恢复 A | 查看和返回不更改当前话题。确认后才切换话题一次，A 恢复原草稿与历史，B 只出现一次。查看、切换和标题筛选均不调用模型 |
| T5 | 旧本地关联升级后重启，再尝试通过旧接口关联普通会话 | 普通会话仍可用，旧关联清除一次，旧接口无法重新关联 |
| T6 | 生成 51 条历史，恢复其中一条，再归档、删除或撤销目标资格 | 首次超限后保留最近 50 条，倒序去重，当前不重复。最早一条仍可在本地找到。失效项不泄露正文，删除不破坏其他引用 |
| T7 | 两端同时切换话题，模拟写响应丢失、重连、导入迟到和历史目标超出会话目录上限 | 只有同一版本的一次写生效。历史与当前话题一致，重读不重复新建。缺本地记录时按原生 ID 和原权限恢复，迟到结果不抢焦点 |
| T8 | 历史改名、取消删除、删除正在审批的会话、另一端恢复后尝试删除、正常删除 | 标题可搜索，未确认、仍忙碌或已变更的记录不会丢失。成功时列表与任务概览同步更新 |

#### 运行时、结果和跨端

| 编号 | 操作或注入的故障 | 通过标准 |
| --- | --- | --- |
| A1 | 未设置当前话题，新建普通聊天、团队任务和渠道消息 | 原流程、工具范围、模型调用数和权限不变，无个人提醒 |
| A2 | 两端用同一版本把当前话题分别改为 A、B，写响应丢失或 daemon 重启 | 只有一次生效，另一端刷新。旧实例请求失效，不能把旧选择改回去 |
| A3 | 当前话题派发两件事，用户连续插话，两个任务反序完成，调用 ID 跨轮复用 | 结果始终属于原派发轮次。没有重复气泡、重复任务或当前输入框被重置 |
| A4 | 父回合已结束、子任务完成，但孙任务仍在工作或等授权 | 不报告整树完成。进入详情能看到真实等待对象，条件满足后只唤醒一次 |
| A5 | 分别使用原执行等待、默认不续跑和显式自动续跑。中途断线、已读或重启 | 等待恢复原执行，默认不额外调用模型，自动续跑按原通知唯一入账。已读不改变执行次数 |
| A6 | 到达根预算上限、工具结果未知、审批已撤销、MCP 重连不兼容 | 展示真实限制，无自动扩预算、授权、资源借用或危险重放 |
| A7 | 用户对已完成任务追问、同角色续办，再尝试跨父会话、变更角色、使用旧版本和并发续办 | 追问不启动重复工作。符合条件的续办能使用正确历史，不合法请求拒绝且不泄露子会话 |
| A8 | 同一计划手动触发两次、使用复用会话、通知失败并重复投递，期间切换当前话题 | 每个触发一个事项，最终投递只进入原目的地一次。通知失败不会重跑工作 |
| A9 | 回退、分支、删除、归档、跨项目、换手机档案、渠道发送同名任务 | 旧缓存不恢复已隐藏内容。无团队、渠道或其他用户的私有结果进入当前话题 |
| A10 | 任务概览跨午夜、夏令时切换、历史超过查询上限、一次刷新期间产生新任务 | 活动项不丢失或明确提示不完整，终态归日稳定，下次完整刷新可收敛 |
| A11 | 日常巡检无变化、静默时间、关闭提醒、离线后批量重连 | 不新增模型调用，不重发旧提醒，不改变既有定时任务及投递设置 |
| A12 | 同一工作有多个待批项，另一个任务仅在运行。重复推送终态，先打开 Bot 再查看结果 | 6.3 菜单按待处理或未读工作去重。仅运行不计入菜单数字。查看结果消除对应未读，未处理的审批仍保留，标题栏继续显示活跃数 |
| A13 | 手机查看 Bot 历史，桌面更换当前话题，另一连接占用旧会话，随后在手机重连 | 7.2 手机查看不切换话题、不创建新会话或抢占连接。按最新状态展示当前话题和历史。仍属 Bot 历史的待办可从“任务概览”回原会话，查看不触发执行 |

优先扩展 [自动唤醒和权限测试](../go-harness/automatic_updates_test.go)、[通知续跑测试](../go-harness/continuations_test.go)、[定时来源和投递测试](../go-harness/schedule_tools_test.go)、[定时可靠性测试](../go-harness/internal/automation/reliability_test.go) 与 [桌面结果定位测试](../desktop-app/src/app/deerflow_tasks/result_history.rs#L27)。脚本模型用不同的受控标记验证实际模型输入、工具调用次数、账本和最终结果，不能只检查界面文案。

### 后续验证与回退

- **功能验收**。在独立临时目录运行 Go daemon、Bridge 和 Waku，使用模拟模型和自建测试任务。覆盖发布版与上一版客户端兼容。手机端验证重连、双端处理同一审批和切换连接档案。涉及真实模型质量、手机系统通知或第三方渠道时单列结果，不用脚本测试替代。
- **开销验收**。未启用时不新增定时查询。卡片刷新、任务概览、导航和提醒新增模型调用数应为 0。建议以 1,000 条历史后台任务、100 个活动或待处理事项和跨日计划为第一组压测数据。记录首屏耗时、返回字节、SQLite 锁等待及前台消息准入时延，对比同机基线。若前台出现明显退化，先限制查询和合并刷新，不引入第二套存储。
- **回归命令**。在 `go-harness` 运行 `go test -mod=readonly -p 4 -count=1 -timeout 40m ./...` 和 `go vet -mod=readonly ./...`。在 `desktop-app` 运行 `cargo test --offline --locked -p waku -p waku-core -p waku-protocol --lib`。桌面自动化使用隔离的 GPUI 测试窗口和模拟服务。真实环境联调及手机验收单列。
- **回退顺序**。停止新版本后从本次备份恢复整套原程序，保留当前用户数据。旧版手动关联不会自动恢复。
- **发布判断**。重复外部操作、错会话回复、跨权限显示、已停止任务被唤醒，任何一项出现都暂停对应功能。6.1 可单独验收和发布。后续阶段各自用测试工作区、临时数据库、可控时钟和模拟通知端验证。

## Bot 四阶段能力升级实施记录（阶段 A–D）

围绕与 Alma 对照后筛选出的高价值用户体感差距，在保持 DeerFlow 单写者会话安全、零多余模型调用、脱敏与真实授权边界不变的前提下，完成以下四个阶段：

| 阶段 | 核心能力 | 关键落点 | 默认值与安全边界 |
| --- | --- | --- | --- |
| **A. 概览可读性 + 每日主动预算账本** | `TodayItem` 纯规则首句摘要（`summary`）、失败归因与重试次数（`failureKind` / `retries`）、1/3/7 天多日窗口（`personal.today` 的 `days` 参数）；跨任务本地自然日用量账本 `budget_daily_usage`（按 `bot_all` / `proactive_auto` 分桶）；桌面端静默时段与失败提醒开关 | [daily.go](../go-harness/internal/budget/daily.go)、[personal_today_gist.go](../go-harness/internal/runtime/personal_today_gist.go)、[today.rs](../desktop-app/src/app/bot/today.rs)、[persistence.rs](../desktop-app/crates/waku-client/src/persistence.rs) | `local_acp.daily_proactive_tokens = 0`、`local_acp.daily_proactive_calls = 0`（**默认不设限**，仍持续落盘统计；配置正数后自动生效）。打开 Today 保持 0 次模型调用，脱敏规则禁止泄露密钥/路径/URL |
| **B. 飞书/微信私聊接入 Bot 当前话题** | 已配对单人私聊绑定到 Bot 当前话题（`harness_bot_channel_bindings` + `personal.channel.list/bind/unbind`）；空闲时通过 `Coordinator.ReleaseIdle` 安全交接并反向推送 `_deerflow/runtime/status_changed`，桌面忙碌时不抢占；历史 Bot 话题待审批定位；待审批与失败主动推送到已开启提醒的渠道；桌面渠道设置页开关 | [personal_channels.go](../go-harness/internal/runtime/personal_channels.go)、[bot_bridge.go](../go-harness/internal/channels/bot_bridge.go)、[bot_channel_alerts.go](../go-harness/bot_channel_alerts.go)、[coordinator.go](../go-harness/internal/session/coordinator.go)、[editor.rs](../desktop-app/src/app/channels/editor.rs) | 每次执行记录话题原权限、渠道权限上限和已认证绑定，按较严格的模式执行。恢复、后台派发和执行前复核原配置与绑定。桌面话题设置保持不变，渠道不复用桌面工作区授权。详见[审核边界](permission-review.md#一次操作如何决定) |
| **C. 运行中原生子任务纠偏 + 可选完成简短汇报** | 新增 `harness_background_steering` 表、`task_send` 工具、ACP `_deerflow/tasks/steer` 与桌面任务卡「补充指令」按钮，通过租约保护的 `TaskSteeringFeed` 在子任务下一次模型决策安全点注入纠偏；新增 Bot 偏好 `personal.prefs.get/set`（`completion_report: "card_only" \| "brief_summary"`），开启简短汇报时按每日主动预算限流自动汇总一次 | [background_steering.go](../go-harness/internal/runtime/background_steering.go)、[personal_prefs.go](../go-harness/internal/runtime/personal_prefs.go)、[background_tools.go](../go-harness/background_tools.go)、[task_tree.go](../go-harness/internal/acp/agent/task_tree.go)、[result_history.rs](../desktop-app/src/app/deerflow_tasks/result_history.rs)、[bot.rs](../desktop-app/src/app/bot.rs) | 仅允许原生运行中/挂起中的后台子任务接收纠偏；子角色禁用 `task_send`；`completion_report` 默认 `"card_only"` |
| **D. 忙时辅助模型即时回应** | Bot 主会话忙碌且用户开启 `busy_side_reply` 时，先走确定性进度问答快路径，否则在 SQLite 写事务之外调用无工具单次辅助模型 `AuxiliaryTextGenerate` 分类为 `CHAT` / `STEER` / `NEW_WORK`；`CHAT` 附带 `side_reply` 徽章直接回答，`NEW_WORK` 附带 `queued_ack` 徽章并由桌面端自动排入下一回合队列，`STEER` 或异常/超时/超预算无感回退现有 `accepted` 干预链路 | [busy_classifier.go](../go-harness/internal/runtime/busy_classifier.go)、[steering.go](../go-harness/internal/runtime/steering.go)、[auxiliary.go](../go-harness/internal/engine/eino/auxiliary.go)、[deerflow_steering.rs](../desktop-app/crates/waku-core/src/driver/acp/deerflow_steering.rs)、[streaming.rs](../desktop-app/src/app/streaming.rs) | `busy_side_reply` 默认关闭；辅助模型严禁回退主付费模型、零工具权限、带 3.5s 超时并计入 `proactive_auto` 每日统计 |

阶段 A–D 专项回归测试：[daily_test.go](../go-harness/internal/budget/daily_test.go)、[personal_today_test.go](../go-harness/internal/runtime/personal_today_test.go)、[bot_channel_bridge_test.go](../go-harness/bot_channel_bridge_test.go)、[background_steering_test.go](../go-harness/background_steering_test.go)、[busy_side_reply_test.go](../go-harness/busy_side_reply_test.go)。
