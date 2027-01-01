# Google ADK Go 双引擎验收

## 运行范围

在独立测试数据目录中运行。服务端 `deerflow-acpd-go` 与 stdio `deerflow-acp-go` 支持 `--new-session-engine=adk`，也可设置进程环境变量 `DEERFLOW_NEW_SESSION_ENGINE=adk`。SDK 使用 `Config{NewSessionEngine: deerflow.EngineADK}`。服务启动时只选一次新会话策略，空值和 `eino` 继续创建 Eino 会话。自定义引擎与内置开关互斥。

- 会话和运行均在 SQLite 内记录引擎归属和代次。旧库首次升级仅为已有记录补上 Eino 归属。升级后遇到损坏或缺失的归属拒绝运行。
- 同一任务只交给一个引擎。已有 ADK 会话在关掉新建开关后仍走原引擎。有已固定角色目录的后台子任务继承父引擎，由独立 ADK Runner 处理模型、工具与审批。两条路径复用现有 Eino 后台任务管理器。外部 ACP 和缺少角色目录的旧任务保留原执行路径。
- 用户事件和任务、权限、预算仍由宿主维护。模型上下文保存在 ADK 官方数据库会话中。等待检查点绑定原生调用地址、会话代次、资源和历史摘要。
- 先停用分流再判断是否回退。已经生成 ADK 历史的数据库不能交给不识别归属的老程序。

## 升级和撤销演练

1. 用一致性备份创建隔离副本。对副本运行只读盘点。命令仅读取已有数据库，不发起模型调用或任务认领。
2. 在副本上启动双引擎版本。先检查原会话仍归 Eino，再开新会话验证正常交互及等待恢复。记录新旧的调用数、已用与预留 token、工具回执和终态。
3. SDK 加载指定旧会话后，以 `Client.ConversationHead(ctx,id)` 读取游标，将原值传入 `Client.MigrateConversationToADK(ctx,id,head)`。迁移拒绝活动任务、未决审批、游标竞争、无法配对的工具事件或不可验证的私有项。错误时保留旧历史。
4. 未出现新执行且源和目标数据均未变化时，可将导入后的头传给 `Client.RollbackConversationImport(ctx,id,head)`。旧代仍可审计。存在新运行时禁止覆盖历史，此时仅关闭新会话开关并用兼容双引擎的版本继续服务。
5. `Client.InspectEngineMigration(ctx)` 返回无会话内容的计数和阻塞项。盘点结果只描述特定数据库。放行新二进制还要满足 [RFC 第 7 节](../../../docs/rfc/0002-google-adk-go-migration.md#7-实施顺序与放行条件) 的代码和测试要求。

在 `go-harness/` 下执行，`$snapshot` 为离线副本的完整路径。

```powershell
go run ./cmd/deerflow-engine-inspect -db $snapshot
go run ./cmd/deerflow-engine-inspect -db $snapshot -require adk-only
go run ./cmd/deerflow-engine-inspect -db $snapshot -require eino-only
```

后两个检查分别针对不同目标，未满足时应返回非零。盘点不能代替回滚。

### 独立离线迁移

[deerflow-engine-migrate](../../cmd/deerflow-engine-migrate/main.go) 仅读取指定的可信快照。它通过 SQLite Backup API 将已提交的 WAL 内容一并复制，再在新目录内升级表结构和转换指定会话。只启动存储与会话服务。已有目录会被拒绝。任何一个会话无法安全转换时，整个批次不会发布。成功后输出计数和新目录中的 `harness.db`。原始模型历史和运行归属保留。

```powershell
go run ./cmd/deerflow-engine-migrate -db $snapshot -out ./adk-copy -session $id1 -session $id2
go run ./cmd/deerflow-engine-inspect -db ./adk-copy/harness.db
go run ./cmd/deerflow-engine-migrate -db ./adk-copy/harness.db -out ./undo-copy -session $id1 -session $id2 -rollback
```

使用离线一致性备份。输出只包含数据库，资产、凭据库、工作目录和部署身份仍需按原有备份策略配套保留。不要将副本与原服务同时接入同一工作目录或外部渠道。撤销后仍保留 ADK 代次用于审计，只能继续用兼容版本读取。

## 用例清单

| 范围 | 复跑入口 | 关键断言 |
| --- | --- | --- |
| P0 原始 18 项 | [verify.ps1](verify.ps1) | 核验 8 组和全部原始场景，另存无保护的上游对照 |
| SDK 新旧主链 | [builtin_engines_test.go](../../builtin_engines_test.go) | 连续两轮，关闭开关重启，拒绝、允许、旧授权重放，模型 2 次、工具 1 次、用量 24、预留 0 |
| 审批期间 MCP 变化 | [background_resources_rebind_test.go](../../background_resources_rebind_test.go) | 无 MCP 的运行不被新连接污染，缺资源时阻止批准与额外尝试 |
| 同步多级委派 | [SDK](../../adk_nested_roles_test.go)、[工具入口](../../internal/engine/googleadk/hosttools/task_nested_test.go) | 三级只读委派、单并发、父子身份、越权写入、深度和共享预算上限 |
| 排空与取消 | [后台排空](../../internal/background/adk_drain_test.go)、[取消](../../internal/runtime/service.go) | 已暂存审批保留，无安全点时不重放。纯取消与包含持久化失败的混合错误分别处理 |
| 重复调用 | [双引擎](../../builtin_progress_test.go) | 相同读取三次后警告、五次后停止，恢复保留记录，新请求不继承上轮警告 |
| 离线命令 | [升级测试](../../cmd/deerflow-engine-migrate/main_test.go) | 主数据库及 WAL 字节不变、旧运行归属、ADK 逐条读回、撤销、批次中途失败、拒绝覆盖已有目录 |
| 角色、并发与重启 | [background_tree_test.go](../../background_tree_test.go) 和 [background_roles_test.go](../../background_roles_test.go) | 共享上限、三级后台树、混合等待、叶子批准与写入次数 |
| 任务和渠道 | [automation_test.go](../../automation_test.go)、[bot_permissions_test.go](../../bot_permissions_test.go)、[channel_permissions_test.go](../../channel_permissions_test.go) | 定时任务授权隔离，Bot 与渠道权限矩阵，技能快照与跨端批准 |
| 追加指令 | [foreground_steering_test.go](../../foreground_steering_test.go) | 到达时序、审批后改向、模型只收到一次 |
| 目标与自动续跑 | [goal_checks_test.go](../../goal_checks_test.go) | 核对文件回执与清单，续跑第二轮暂停审批后重启，审批一次、模型五次、工具一次、总用量 600、预留 0 |
| 密钥与恢复 | [审批验证](../../internal/engine/googleadk/permissions.go) 和 [SDK 测试](../../builtin_engines_test.go) | 一次性限定回写，拒绝重复地址、状态漂移、指令变更和权限变更 |
| 任务私有历史 | [background_continuations_test.go](../../background_continuations_test.go) 和 [作用域测试](../../background_role_access_test.go) | 手动及自动通知续跑、兄弟任务、根任务和子树取消，不沿用其他角色的权限 |
| 后台任务操作 | [background_send_test.go](../../background_send_test.go)、[background_regression_test.go](../../background_regression_test.go)、[ACP 测试](../../background_acp_test.go) | 运行中改向、后续查询、子会话复用、通知与授权归属 |
| 存量数据 | [session_engines_test.go](../../internal/runtime/session_engines_test.go)、[session_import_rollback_test.go](../../internal/runtime/session_import_rollback_test.go) | 分支、回退、删除、旧游标、附件隔离、迁移后新增执行保护 |
| 外部协议 | [Rust Bridge 测试](../../cmd/deerflow-acpd-go/bridge_v2_test.go) | stdio、v1/v2、排队、活动会话恢复、提问、文件和取消 |

## 审批恢复测量

在 Windows 本机同时运行其他测试，用临时 SQLite 和回环 OpenAI 流式端点运行 `TestBuiltinEngineApprovalReopen` 三轮。表内为每种组合各项的中位数。计时从重启、加载会话后的 `ResumeExecution` 调用开始，首字以首个非空 `text_delta` 到达为准。各组均为两次模型请求、一次工具申请、24 个模拟 token、零剩余预留。拒绝没有发生文件写入。

| 引擎 | 决策 | 恢复至首字 ms | 恢复总耗时 ms | 宿主检查点 B | 宿主事件数 | 事件合计 B |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| ADK | 允许一次 | 123.943 | 149.524 | 1182 | 9 | 3657 |
| Eino | 允许一次 | 189.347 | 236.176 | 54072 | 9 | 3659 |
| ADK | 拒绝一次 | 106.117 | 128.855 | 1182 | 8 | 2659 |
| Eino | 拒绝一次 | 73.569 | 91.586 | 54089 | 8 | 2825 |

ADK 检查点仅保存绑定，原生会话另存。表中不含原生历史、SQLite 索引或 WAL，不能据此推算总存储节省。模拟用量不对应真实费用。小样本与并发负载也不足以预测线上延时。

## 复跑

```powershell
$env:GOWORK = 'off'
$env:GOTOOLCHAIN = 'go1.26.12'
$env:CGO_ENABLED = '0'
go mod verify
go mod tidy -diff
pwsh -NoProfile -File ./tests/adkp0/verify.ps1
go test -mod=readonly -count=1 -timeout=20m -run '^Test(BuiltinEngine|SDKADK)' .
go test -mod=readonly -count=1 ./cmd/deerflow-engine-inspect ./cmd/deerflow-engine-migrate
go test -mod=readonly -count=1 -timeout=75m -parallel=2 -p=3 ./...
go vet -mod=readonly ./...
$env:CGO_ENABLED = '1'
pwsh -NoProfile -File ./tests/adkp0/verify.ps1 -Race
go test -race -mod=readonly -count=1 -timeout=40m ./internal/engine/googleadk/...
go list -deps -test ./... | Select-String 'github.com/cloudwego/eino'
```

Linux 专项可在仓库根目录运行 [test-adk-linux.sh](../../../scripts/ci/test-adk-linux.sh)。外部模型、渠道账户、真实历史和在线部署需另行验收。

## 移除前检查

从仓库根目录运行 `pwsh -NoProfile -File scripts/ci/check-adk-cutover.ps1 -Verbose`。可追加 `-Database` 和离线副本路径。未提供数据库时仅检查代码和构建依赖。脚本发现残余项即以非零状态退出，在双引擎版本上不作为普通 CI 成功条件。

当前读取到 45 个 Eino 包、3 个 Eino 扩展包、4 个直接或间接模块要求、1 个本地替换，以及 `third_party/eino`。后台任务管理器、工具接口和旧历史读取均依赖这些代码。同步角色可进行受限的多层只读委派。仅第一层保留自身范围内的任务取消权限。需要在同步角色内部新增审批并挂起整条调用栈的场景仍未支持。后台进程在无可恢复检查点时遇到排空请求会终止该尝试。以上差异仍阻止全面切换。
