# Buzz → DeerFlow Go 适配器

原生 Go sidecar，通过 Buzz WebSocket 订阅频道和私信，通过官方 CLI 补读历史、添加表情和发送回复，通过 Rust `deerflow-acp --protocol v2` 驱动 Eino Go daemon。无需 Python 或 `.venv`。适配器独立于桌面发布包，可单独更新。

## Windows 使用

1. 解压当前 Eino Go 桌面发布包，打开桌面设置并配置模型，确认工作区目录存在。
2. 解压 Buzz 适配器 ZIP，安装支持 `messages get/send/edit`、`reactions add`、`media get` 的官方 Buzz CLI。
3. 复制 `adapter.example.toml` 为 `adapter.toml`，设置 `buzz.command`、relay、agent 公钥、`deerflow.desktop_root` 和工作区。
4. 复制 `.env.example` 为 `.env`，填入已有 `BUZZ_PRIVATE_KEY` 和可选 `BUZZ_AUTH_TAG`。私钥必须与 agent 公钥匹配。
5. 配置 `allowed_pubkeys`。留空且存在 owner attestation 时，仅接受该 owner。公共频道仍要求提及 agent 的 Nostr p-tag。显式 `allow_any_sender=true` 才允许所有发送者。
6. 运行 `./start.ps1 -Check`。此模式只验证身份、配置和本地可执行文件，执行本地 `--help`，不连接 relay、不启动 ACP、不打开或迁移数据库。
7. 双击 **BuzzTray.exe**。Windows 通知区域会出现 Buzz 蜜蜂图标，右键 **查看日志** 可以打开本次运行的日志，右键 **退出** 会关闭适配器并释放数据库。若仍有旧版命令行实例，请先在其窗口按 Ctrl+C。同一份配置重复双击只会保留一个托盘实例。

启动时读取配置文件同目录的 `.env`，并按配置更新 profile、presence 和 status。自定义配置可用 `./start.ps1 -Config 'D:\路径\adapter.toml'` 启动。原有 `start.bat` 和 `start.ps1` 默认也会打开托盘。日志保存在配置文件旁的 `data/logs`，目录无写入权限时使用 `%LOCALAPPDATA%\DeerFlow\Buzz\logs`。`-Check` 和 `-Once` 继续在终端运行，后者会处理消息并发送回复。

`permission_policy` 使用 `ask`、`auto`（默认）或 `full_access`。新建和恢复会话时，适配器都会设置并核对模式。Auto 自动运行普通命令，高危操作需确认。适配器无法代替用户确认，遇到未授权的审批请求会拒绝本次调用。允许任意发送者时必须选择 Ask。

安装目录自带 `deerflow-acp.exe` 和 `deerflow-acpd.exe`。Buzz 应选择 Rust Bridge `deerflow-acp.exe`。直接运行 `deerflow-acp-go.exe` 使用 ACP v1，无法用于此适配器。启动检查会拒绝旧 Python Bridge。配置了 `desktop_root` 后会读取其 `user-data/config/config.yaml`，连接 `user-data/runtime/acp-go`，使用 `user-data/data/go-harness`，与桌面保持一致。

## 通过对话管理定时任务

升级桌面后台和此适配器后，在本地 `[deerflow]` 中设置
`schedule_full_access = true`，允许受限发送者管理长期任务，任务的审批模式默认最高为 Auto。
仅允许显式公钥白名单或已验证 owner，不能与 `allow_any_sender=true` 同用。
`permission_policy=full_access` 不会自动打开此授权。已经入队的旧消息不追溯升级权限。

可直接对 Agent 说“每天九点检查项目并回复到这里”“列出我的定时任务”
“把这个任务改为工作日八点”“暂停／恢复／删除这个任务”。任务使用同一个
`desktop_root` 的数据库，立即出现在桌面侧栏的「定时任务」页面。成功回复依据工具
实际返回的任务 ID、时区和下次执行时间；明确请求不额外要求重复确认。

适配器通过受认证的本地管理通道绑定发送者、来源消息和工作区，不信任正文里
伪造的公钥。会话按发送者隔离，即使同一频道中有多个授权用户也不共享工具历史。
升级前的共享会话保留，但新消息会创建隔离会话。不同渠道的同一个人需要本地
显式身份关联，不能仅凭姓名或工作区推断。

保持后台与适配器运行。适配器定期续约本地授权；到点时续约过期或授权撤销会暂停
任务，桌面保留原因和结果。修改配置后需重启适配器才生效。完成结果默认投递到
创建任务的频道／私信，发送前先认领，确认丢失时标为未知且不自动重发，更不会
重新执行任务。桌面卡片和历史分别显示执行结果与通知状态。

## 从旧 Python 适配迁移

保留 `.env` 和 `data/adapter.sqlite3`，先停止旧适配器并备份数据库。修改旧 `adapter.toml` 中的 `[deerflow]`，删除旧 Python `command`，添加当前 `desktop_root`。启动时兼容原 SQLite 表，补充 backend 标识；游标、已处理消息和已保存回复继续保留。旧 Python 会话 ID 不会传给 Go daemon，新的对话会建立 Go 会话。数据库独占锁会阻止两个新适配器同时运行；该锁无法约束旧 Python 进程，因此必须先停旧进程。

默认的 `[adapter] receive_mode = "auto"` 使用 NIP-42 身份验证，按已加入的会话订阅消息，校验事件签名、频道和发送者。成员变更通知会刷新订阅，每分钟也会刷新会话列表。连接中断时按 `poll_interval_seconds` 轮询并自动重连。订阅就绪、重连及每十分钟会按频道游标补读，按 event ID 去重。只有完整分页并持久化消息后才推进补读游标，单条推送可以先入库。

在订阅模式下，`replay_existing=false` 对启动时没有游标的会话从本次启动时刻开始收件。随后新发现的私信从上次成功发现会话的时间补读，覆盖两次发现之间发来的第一条消息。已有会话沿用各自的游标。`receive_mode = "poll"` 可切换回原轮询模式。`--once` 始终执行单轮收件。

## 收到消息的表情确认

符合接收规则的新消息先写入 SQLite 收件箱。独立的回执任务立即给原消息添加 👀，该消息的回执尝试结束后才进入模型队列。上一条消息的模型回复仍在生成时，适配器也能接收并确认下一条消息。

旧配置无需补充字段即可启用。可以在 `adapter.toml` 中自定义或关闭：

```toml
[buzz.acknowledgement]
enabled = true
emoji = "👀"
timeout_seconds = 3
```

设置 `enabled = false` 可关闭。启动检查在启用时验证本地 CLI 的 `reactions add --help`。表情使用独立超时，失败只记录日志，继续向 ACP 提交任务。每条消息在发送表情前保存尝试标记，丢失确认、任务重试或适配器重启均不会再次自动发送；明确可重试的连接错误仍可在该次超时范围内重试。若恰好在保存标记后崩溃，该消息可能没有表情，但任务仍可正常处理。

日志中的 `Buzz realtime subscriptions ready` 表示已建立实时订阅。`Buzz message admitted` 记录推送到达时间，`Buzz receipt reaction sent` 的 `duration` 是向 Buzz 发表情的耗时。结合消息的 `created_at` 可以分别测量收件和回执。

启动日志包含 `acknowledgement_enabled=true` 和确认表情。发送成功时记录 `Buzz receipt reaction sent`，失败时记录 event ID、错误分类和脱敏后的具体原因。若日志缺少确认表情字段，检查正在运行的 EXE。源码目录的托盘使用 `build.ps1` 更新的 `bin/buzz-deerflow-adapter.exe`，解压的发行包使用托盘同目录的适配器。修改源码后需要重新构建并重启托盘。

## 故障恢复

启动日志中的 `Buzz lifecycle update unavailable` 是非致命警告，表示资料、状态或在线心跳更新失败；日志的 `operation` 和脱敏后的 `detail` 会指出具体操作和原因，适配器继续收取消息。`permission_policy=ask` 只限制 DeerFlow 工具审批，与 Buzz 鉴权无关。

若 `operation="users set-presence"` 返回 `Authentication failed: error: internal error recording agent owner`，这是 Relay 在线状态鉴权流程报告的服务端错误。可临时将本地 `adapter.toml` 已有的 `[buzz.lifecycle]` 中 `presence_enabled` 改为 `false`，从托盘退出后重新打开 `BuzzTray.exe`。资料和状态更新仍保留，但 Buzz 不再收到在线心跳；Relay 修复后改回 `true`。不要删除数据库、更换私钥或放宽发送者与工具权限来绕过此错误。

提交模型任务前保存 `processing` 状态，模型回复保存后才进入发送流程。Buzz 暂时不可启动、明确可重试的连接错误会重试；已经生成的回复不会再次调用模型。发送前保存 `delivering` 状态。

断线、进程中断或丢失发送确认可能留下 `uncertain` / `delivery_unknown`。这些记录会隔离，重启也不会自动重放工具或重新发送。日志会给出 event ID；在备份后的 SQLite 数据库中查阅对应状态、`response_content` 和 `sessions`，再对照 ACP 会话与 Buzz 线程核实结果。需要重新执行时，在 Buzz 发一条新的明确请求；核实已成功的旧记录可标为 done。不要批量把隔离记录改回 pending，也不要删除数据库来绕过恢复状态。

## 附件与观测

支持 NIP92 imeta 图片和普通文件输入。只下载配置 relay 原点的 `/media/<sha256>` 文件，校验大小、SHA-256、图片格式并拒绝缓存链接。最多 8 个附件、总计 40 MiB，图片单个 20 MiB，普通文件单个 25 MiB。图片作为 ACP image block，普通文件放在工作区 `.buzz-attachments` 并作为 resource link。音视频暂不支持。回复中的本机文件链接不会自动上传到 Buzz。

公共工具进度仅显示工具标题和状态。可选 NIP-AO 观测需要 owner 身份，使用 NIP44 加密、Nostr 签名和 NIP42 鉴权；默认删除原始工具输入、输出和内容。队列有上限，观测失败不会阻塞最终回复。

## 构建和验证

使用 Go 1.26.8，在本目录执行 `go test ./...`、`go vet ./...`。`go test -race ./...` 验证并发。

Windows 打包执行 `./build.ps1 -DesktopRoot 'D:/Apps/DeerFlow-Desktop-Go'`。发行 ZIP 要求源码已经提交；本地开发包可显式加 `-Development`，构建信息会标明源码未提交状态。脚本先运行测试、vet 和依赖校验，再生成 EXE、ZIP、SHA-256 和记录源码提交的 `BUILD-INFO.json`；包内不包含私钥、个人配置、数据库或 Python 缓存。传入 DesktopRoot 会启用真实 Bridge/daemon 联调，模型仍为本地 HTTP fixture，使用独立临时配置、工作区和数据库，结束后停止测试 daemon。

GitHub Actions 在 Windows/Linux 运行测试、并发检查和真实 Bridge 联调，上传原生可执行文件；Windows 另上传完整 ZIP。测试不需要真实 Buzz relay 或模型 API key。实际 relay 的鉴权、成员资格和收发结果仍需人工验收。
