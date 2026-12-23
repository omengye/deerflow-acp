# 飞书渠道插件功能设计

首版设计 · 2026-12-01 · 设计基线 `9abba0fb`。已实现的配置和使用步骤见[渠道使用说明](channel-plugins.md#feishu)。

建议将 `deerflow-channel-feishu` 作为第二个内置 Go 渠道插件，默认关闭。首版面向一个明确场景：用户离开电脑后，仍能在飞书私聊里给自己的 DeerFlow 工作区派任务、确认一次工具调用、停止任务并收到结果；回到桌面可以打开同一会话。机器人身份来自企业自建应用，执行权限来自本机配对和宿主策略。

## 选型依据

| 参照 | 已验证的实践 | 本项目的选择 |
| --- | --- | --- |
| 飞书开放平台 | 自建应用支持官方 Go SDK 出站 WebSocket 和 HTTP 事件回调。长连接适合能出网的内网设备，事件处理有 3 秒响应要求。同一应用有多个连接时，一次事件只交给其中一个。[Go 事件指南](https://open.feishu.cn/document/server-side-sdk/golang-sdk-guide/handle-events.md) | 桌面或常驻 Go 宿主使用出站长连接。HTTP 回调需要可达的入口和验签，留给将来有集中部署需求的版本。群自定义机器人 Webhook 适合固定群单向通知，无法覆盖私聊派任务。[自定义机器人指南](https://open.feishu.cn/document/client-docs/bot-v3/add-custom-bot?lang=zh-CN) |
| 飞书 Go Channel SDK | 高阶 SDK 的默认接收流程包含内存去重和按聊天合并，默认窗口为 600 毫秒。合并后的标量消息 ID 取最后一条。[SDK 事件处理说明](https://github.com/larksuite/channel-sdk-go/blob/main/docs/zh-CN/events.md) | 使用官方底层 `oapi-sdk-go/v3` 的 WebSocket、类型化事件和 IM 客户端。保留每条原消息的身份，让连续发来的任务和 `/stop` 分别进入宿主。 |
| OpenClaw | 飞书消息持久化后再调度 Agent。可重试事件在网关重启后恢复，WebSocket 入站持久化失败有明确的错误路径。[入站持久化设计](https://docs.openclaw.ai/channels/feishu/setup#inbound-durability) | 复用已有渠道 SQLite 收件箱。按飞书对 IM 的专门说明使用 `message_id` 做业务去重，`event_id` 仅供事件追踪。[飞书接收消息](https://open.feishu.cn/document/server-docs/im-v1/message/events/receive.md) |
| 字节跳动 DeerFlow 上游 | 同一会话的连续提问按序执行。每条来源消息关联自己的运行卡片，排队、运行和完成时更新同一张卡。[上游 IM 渠道说明](https://github.com/bytedance/deer-flow/blob/main/backend/README.md#im-channels) | 首版保留逐条回复、同会话有序的体验；卡片版沿用同一条“来源消息 → 运行 → 回件”关联。现有 Go 原生会话继续承载执行和桌面历史。 |

本分支已有私有 stdio JSON-RPC、独立收件进程、配对、审批、会话映射和发件箱。宿主当前在准入时跳过所有群消息。仓库中的旧 Python 飞书实现已列入移除清单，`channels.feishu.app_secret` 也是当前 Go 配置不读取的遗留项。接入入口应放在“设置 → 渠道”，历史用户从这里重新绑定。[现有渠道约定](channel-plugins.md) · [准入与事务](../go-harness/internal/channels/delivery.go) · [移除清单](eino-python-removal-inventory.json) · [配置凭据测试](../go-harness/internal/configschema/credentials_test.go)

## 首版用户体验

| 用户动作 | 可见结果及边界 |
| --- | --- |
| 在开放平台创建企业自建应用，启用机器人 | 申请 `im:message.p2p_msg:readonly`（接收用户私聊）和 `im:message:send_as_bot`（应用身份回复）。选择长连接，添加事件 `im.message.receive_v1`，发布版本并将本人加入可用范围。控制台要求先检测到连接时，可先在桌面连接应用，再回控制台保存并发布。[接收权限](https://open.feishu.cn/document/server-docs/im-v1/message/events/receive.md) · [回复权限与可用范围](https://open.feishu.cn/document/server-docs/im-v1/message/reply.md) |
| 在“设置 → 渠道 → 飞书”选择工作区，输入 App ID 和 App Secret | 桌面分别显示凭据校验、长连接和用户绑定状态。用户可看到“凭据有效，等待配对”“已绑定，正在重连”等组合。宿主进程须持续运行；关闭设置页后继续收件。 |
| 私聊机器人发送桌面显示的 `/pair <一次性码>` | 沿用 3 分钟有效期。只有有效配对消息的发送者成为所有者；普通消息、过期码、其他用户及群消息不能取得权限。首版仅在尚未绑定时允许从桌面刷新配对码，立即废弃前码，复用已验证的应用凭据和收件连接。配对成功后桌面显示绑定结果。 |
| 在同一私聊连续提问 | 每个问题保留独立的飞书消息 ID，共用同一 DeerFlow 会话，按当前实例队列执行。宿主完成入库后可发送一次“已收到”文字回执。文字和附件分别回复各自的原消息。文本引用须有完整可信的原文，仅给出引用 ID 时提示粘贴。图片、文件或超过宿主 16 KiB 的输入给出可操作提示。 |
| 查看、控制或审批任务 | 新渠道默认使用 Auto。`/permission full` 需先在桌面为当前绑定和工作区授权。开启私聊单次命令审批后，符合条件的命令会自动附上 `/approve <确认码>` 和 `/deny <确认码>`。可按提示用 `/review 编号` 查看详情，隐藏的命令在桌面核对。确认码 10 分钟内有效，过期后发送 `/status` 刷新。仅在单项非命令审批明确提示时可省略确认码。[渠道命令与审批](channel-plugins.md#reviewing-a-pending-shell-command) |
| 查看长任务或处理断线 | 每个实例同时执行一个模型任务，运行中仍接收 `/status`、`/stop`。可恢复的后台等待按原 run 继续，完成后回复原消息。普通长答案沿用宿主截断提示，可从“最近会话 → 打开任务”查看全文。断网、凭据失效和结果待核对分别显示。 |

两种确认应在产品和日志中区分。平台收件确认（ACK）表示宿主已处理该批输入；用户看到的“已收到”表示其任务已通过准入并进入持久队列。文字回执发送失败不影响最终答复。敏感信息只通过瞬时登录字段进入私有管道，App Secret 只保存在宿主受保护的凭据存储中，运行时短期令牌在插件内存中刷新。禁用、退出绑定、切换工作区沿用宿主现有的停机、隔离和授权撤销规则。[登录与凭据约定](channel-plugins.md) · [回执实现](../go-harness/internal/channels/receipts.go)

## 接收、执行和回复

1. **每个应用一个活动接收端。** 插件声明 `independent_poll=true`。仅收件子进程在首次 `poll` 时启动长连接；探测插件、凭据校验、发送回复各自不会占用接收连接。应用校验成功且 WebSocket 就绪后，健康轮询才报告连接成功。桌面和服务器如需同时运行，分别配置应用，避免两套独立的 SQLite 账本分走同一应用的消息。[Go 长连接指南](https://open.feishu.cn/document/server-side-sdk/golang-sdk-guide/handle-events.md) · [宿主独立轮询](../go-harness/internal/channels/polling.go)
2. **先提交，再确认。** SDK 回调校验来源并把事件放入有界的待确认批次，唤醒正在等待的 `poll`。插件返回消息及批次游标；宿主在一个事务中完成准入、消息去重、入库以及游标提交。建议对飞书启用“非空批次提交后立即发起下一次 poll”，让插件看到宿主回传的已提交游标再释放对应的 SDK 回调。空闲时继续长轮询。每批游标含随机进程代次和批次序号，只匹配当前连接的待确认事件。此路径复用协议 v1，无需插件直接读写宿主数据库。[协议与游标契约](channel-plugins.md) · [收件事务](../go-harness/internal/channels/delivery.go)
3. **把超时作为可测试的结果。** 每个回调在飞书 3 秒期限内留出网络余量。队列已满、SQLite 写失败或未及时收到提交游标时，回调结束为失败，由平台按其重投策略处理。提交后若进程在 ACK 前退出，重投命中同一条记录。重连沿用已提交游标，订阅长时间中断时在桌面显示最近成功时间。官方 Go SDK 源码在 handler 返回后才写响应，handler 错误对应失败响应。发布前对实际锁定版本验证这个顺序，并以“正常负载下从回调开始到提交确认 P99 低于 1 秒”为项目验收目标。[平台重投规则](https://open.feishu.cn/document/uAjLw4CM/ukTMukTMukTM/event-subscription-guide) · [Go SDK 响应实现](https://github.com/larksuite/oapi-sdk-go/blob/v3_main/ws/client_message.go)
4. **回复原消息。** 宿主生成稳定的 `Send.Key`。插件将其映射为飞书 `uuid`，调用 `POST /im/v1/messages/{message_id}/reply`；单条文本使用一个发件记录。飞书对同一 `uuid` 的去重窗口为 1 小时，对同一用户发送有 5 QPS 限制。发送端按接收方限流；仅在确定平台未接收的限流响应下，在同一次发送预算内退避。成功响应丢失、发送中崩溃等情况保留宿主 `unknown`，在桌面核对；检查 SDK 的隐式重试配置，避免另发消息或再次执行工具。明确的凭据、权限或原消息不可用错误应显示对应处理提示。[回复 API](https://open.feishu.cn/document/server-docs/im-v1/message/reply.md) · [发件状态与人工核对](../go-harness/internal/channels/delivery.go)
5. **定时通知保留发起消息。** 现有定时任务会记录 `Notify.ReplyTo`，交付代码却按聊天取最近的可用上下文。对飞书，应按 `ReplyTo` 和原实例、账号、发送者、会话、工作区精确查找。例如在消息 A 创建定时任务、随后发出消息 B，定时结果仍回复 A。若 A 已撤回、历史已清理或授权已变化，按原因在桌面显示交付状态。[定时通知目标](../go-harness/schedule_tools.go) · [当前上下文查找](../go-harness/internal/channels/delivery.go)

| 飞书数据 | 建议映射到宿主 | 用途 |
| --- | --- | --- |
| 自建应用 `app_id` | `Auth.Account` | 限国内飞书企业内部应用。核对事件头的应用身份；同一应用轮换 Secret 时账号键稳定。 |
| 事件 `tenant_key` 与 `sender.sender_id.open_id` | `Message.Sender`，配对成功后原值成为 `Auth.Owner` | 只接收可信的 `sender_type=user`、`chat_type=p2p` 事件。用带租户的发送者身份隔离配对、命令和审批。 |
| `tenant_key` 与 `message.message_id` | `Message.ID` | SQLite 唯一键已有 `(instance, account, id)`。同一条 IM 消息更换投递事件 ID 后仍只执行一次。 |
| `message.chat_id` | `Message.Conversation` | 宿主结合实例、账号、发送者和工作区选择会话；用原始聊天 ID 投递时可独立取回。 |
| 原始 `message_id`、`chat_id`，以及存在时的 `thread_id`、`root_id`、`parent_id` | 有界的结构化 `Message.Context` | 私聊问答要求有可用的原消息上下文，建议声明 `requires_reply_context=true`。只将用户当前正文和受支持的完整引用送入模型。 |

账号切换、重新绑定和工作区变更时，终止旧收件进程并隔离其待办。为防平台在新工作区重投旧的未提交事件，建议持久化当前绑定或工作区的生效时间，核对飞书原消息创建时间。普通断线重连保留原生效时间。配对仅接受本轮新鲜的原始文本命令：适配器剔除带引用、转发或其他不受支持的配对输入，宿主在匹配 `/pair` 前检查 `Unsupported` 和 `QuotedText`。现有准入函数先匹配配对正文，需同步调整顺序。[消息事件字段](https://open.feishu.cn/document/server-docs/im-v1/message/events/receive.md) · [宿主配对分支](../go-harness/internal/channels/delivery.go)

## Agent 生成的文件如何发回私聊

例如用户要求“把生成的 MP3 发给我”，Agent 将文件写入工作区的 `.deerflow/outputs`，再调用 `present_files`。宿主从当前运行已成功提交的工具结果中提取快照，按发布顺序投递。桌面保留可打开的产物链接，私聊正文显示附件名称。回复里的路径、链接和其他会话的文件都不能触发上传。要重发旧文件，需重新调用 `present_files`。

1. **准备附件。** 文字与附件引用在同一事务入队。每条回复最多 16 个附件，普通文件上限为 30 MiB，飞书原生图片上限为 10 MiB。宿主先验证会话、工作区和快照，插件再对即将上传的字节校验大小与 SHA-256。
2. **上传并回复。** 飞书应用需开通 `im:resource:upload` 并发布新版本，已有 `im:resource` 也可用。插件验证原私聊和发送者后，按 `stream` [上传文件](https://open.feishu.cn/document/server-docs/im-v1/file/create.md)，使用 `file_key` 回复文件消息。MP3 保留原名和编码。原生图片通过[图片接口](https://open.feishu.cn/document/server-docs/im-v1/image/create.md)取得 `image_key`。
3. **处理失败。** 每个附件独立记录发送状态。上传缺权限或文件超限时，私聊会收到原因和桌面查看提示。发送后未收到明确回执时停在待核对状态，重启不会重复投递。定时任务明确遭遇限流时，从被拒绝的那一项继续。

实现见[附件采集](../go-harness/channel_attachments.go)、[渠道发件箱](../go-harness/internal/channels/attachments.go)和[飞书上传](../go-harness/internal/feishu/upload.go)。

## 代码落点与交付顺序

| 工作包 | 主要变更 |
| --- | --- |
| 插件与收件验证 | 新增 `go-harness/cmd/deerflow-channel-feishu` 和 `go-harness/internal/feishu`。实现 `initialize`、凭据登录、`poll`、`send` 及生命周期方法。stdout 专用于 JSON-RPC。优先做 SDK 确认时机、提交游标和双处崩溃实验，通过后再接模型。[当前协议](../go-harness/channelproto/protocol.go) |
| 通用宿主 | 将内置注册扩展到微信、飞书；活动 App ID 做本机冲突检查。为收件快路径、文字回执和长任务恢复设置明确的适用条件，兼容已有微信描述符。将命令提示、审批说明、停止等待及审计来源中的微信专用分支改为按当前实例处理。错误经私有 RPC 传递有界分类，桌面可区分认证失败、权限不足、连接故障及待核对。[内置注册](../go-harness/internal/channels/manager.go) · [命令与审计](../go-harness/internal/channels/worker.go) · [任务恢复](../go-harness/internal/channels/task_waits.go) · [审批提示](../go-harness/channel_feedback.go) |
| 桌面与发行 | 复用描述符字段表单。App ID 和 App Secret 随登录提交并与绑定身份保持一致，Secret 输入遮罩，提交后清空。提供配置指引、绑定倒计时、上次成功连接时间、按账号/会话打开任务。随 Windows 安装包和 Go 便携包分发，按现有 SHA-256 固定、升级和回滚机制登记；默认不启动或联网。[桌面设置](../desktop-app/src/app/channels.rs) · [桌面构建](../scripts/build-deerflow-desktop-go.ps1) · [安装包](../scripts/windows-desktop-installer.ps1) · [便携构建](../scripts/build-go-acp-portable.sh) |

## 后续功能

| 范围 | 启用条件与行为 |
| --- | --- |
| P1 运行卡片 | 每条用户消息关联一张卡片和一个运行，合并频繁更新，最终态记录平台消息 ID。明确拒绝卡片时可回落到文本，发送结果不确定时先核对。卡片进度、流式正文与审批按钮各自验收。[上游运行卡片](https://github.com/bytedance/deer-flow/blob/main/backend/README.md#im-channels) · [飞书 CardKit](https://open.feishu.cn/document/cardkit-v1/streaming-updates-openapi-overview.md) |
| P2 群内点名与话题 | 由桌面显式授权群和允许发起任务的成员，再申请 `im:message.group_at_msg:readonly`。仅接受人员对机器人自身 open_id 的真实 @。群内默认独立受限工作区和只读权限，按群、话题、发送者隔离会话；禁止群内配对、提升权限和代批他人任务。已有原生话题用 `thread_id`，普通引用用 `root_id` / `parent_id` 定位回复关系。需先扩展宿主的群准入、权限及路由，覆盖同群并发和输出可见性测试。[飞书接收消息](https://open.feishu.cn/document/server-docs/im-v1/message/events/receive.md) · [群授权实践](https://docs.openclaw.ai/channels/feishu/access-control#group-chats) |

## 首版验收

| 场景 | 放行条件 |
| --- | --- |
| 新安装及真实租户 | 默认关闭。测试租户仅授予两项 IM 权限，完成长连接配置、发布、配对、提问、原消息回复和桌面打开同一会话。可用范围错误、Secret 错误和断网各有可辨认状态，日志及管理接口不出现凭据。 |
| 身份和权限 | 非所有者、群消息、机器人事件、过期配对码均不能启动运行或完成审批。跨租户、跨会话、跨工作区或已用过的确认码无效。重绑或换工作区后旧授权和旧消息无法执行。 |
| 重投与确认 | 用相同 `message_id`、不同 `event_id` 重投，只有一条收件记录和一次任务执行。在 SQLite 提交前、提交后但 ACK 前分别杀进程；前者可通过重投恢复，后者只去重。模拟数据库忙、收件箱满和 SDK 重连，逐一观察真实 ACK 及延时。 |
| 连续提问与控制 | 连发两条问题分别回到各自原文。长任务中 `/status` 及时返回，`/stop` 可到达；`/new` 可切换会话。模拟可恢复后台任务跨宿主重启，结果仅回原消息一次。用 A 创建定时任务再发送 B，确认定时结果挂在 A 下。 |
| 发送和兼容性 | 注入明确限流、响应丢失及发送中断，验证稳定 `uuid`、限流和 `unknown` 人工核对路径。关闭飞书不影响微信运行。安装、升级、回滚保留哈希校验，回归微信扫码、回执、审批、图片和长任务恢复。 |

当前实现固定官方 Go SDK `v3.14.0`。[SDK 与模拟飞书测试](../go-harness/internal/feishu/plugin_test.go)覆盖已提交和未提交游标对应的 WebSocket 响应。[跨进程测试](../go-harness/internal/feishu/host_integration_test.go)覆盖从桌面管理使用的渠道入口登录、私聊配对、SQLite 提交、重复推送去重及原消息回复。[宿主测试](../go-harness/internal/channels/feishu_test.go)覆盖配对和工作区的时间边界、收件事务失败与重投、应用冲突及定时回复定位。

Windows 桌面已通过 18 项渠道测试和 7 项定时任务测试。定时任务在授权变化后完成时，桌面分别显示运行结果和通知状态。遇到发送结果未知的消息，用户可以在“最近会话”按消息 ID 核对并解除等待。[桌面渠道交互测试](../desktop-app/src/app/channels/history_interaction_tests.rs) · [定时通知展示](../desktop-app/src/app/schedules.rs)

Windows/amd64 本机回环测量发出 100 条不同的已绑定用户文本，每次收到 ACK 后间隔 200 毫秒，期间两次额外空闲 5.25 秒。使用真实 SDK 子进程、宿主和磁盘 SQLite，飞书服务及模型由夹具代替。从发送事件帧到收到对应成功 ACK，P50 为 2.8 毫秒，P95 为 4.8 毫秒，P99 为 551.7 毫秒，按最近秩计算。每次收到 ACK 后均查到唯一的已提交记录，且所属绑定与配对记录一致。真实租户的两项权限、应用发布与公网交付延迟仍需上线前联调。
