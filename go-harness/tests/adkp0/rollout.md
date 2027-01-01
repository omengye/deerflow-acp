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
5. `Client.InspectEngineMigration(ctx)` 返回无会话内容的计数和阻塞项。核对 `openManagerTasks`、`backgroundChildLeases` 和 `pendingContinuations`。ADK 会话也可能持有旧管理器租约，通知已读也可能仍有续跑待处理。盘点结果只描述特定数据库。放行新二进制还要满足 [RFC 第 7 节](../../../docs/rfc/0002-google-adk-go-migration.md#7-实施顺序与放行条件) 的代码和测试要求。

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
| Team 与 Buzz | [团队集成](../../../integrations/agent-team/internal/service/native_cli_test.go)、[MCP 工具](../../internal/engine/googleadk/hosttools/mcp.go) | 评审范围与版本、冲突回执、分页、受限技能、第三方同名工具、审批后发现与重启 |
| 重连审批 | [宿主配方重建](../../internal/engine/googleadk/hosttools/mcp_resume_test.go) | 搜索 12 个工具，手动替换来源时拒绝执行，可信配方重连仅执行获批项一次，原有选择不进入新请求 |
| 桌面 Waku 13 | [桌面联测](../../cmd/deerflow-desktop-smoke/main.go) | 标准对话、重启、附件、Ask/Auto/Full Access、用户提问、429、旧 MCP 配置、热更新 |
| 文档与工具结果 | [文档](../../internal/engine/googleadk/hosttools/documents_test.go)、[读取](../../internal/engine/googleadk/hosttools/reader_test.go) | 审批后仍检查路径，拒绝回执写入失败中止。只传 ID 即可读取，支持可选范围 |
| 桌面 MCP 撤销 | [真实 Runner 测试](../../internal/engine/googleadk/hosttools/mcp_setup_test.go) | 握手失败、原配置明确删除、设置损坏、服务替换、结果未知，分别验证回执及派发次数 |
| 排空后显式恢复 | [重启](../../background_resume_test.go)、[资源撤销](../../background_resources_test.go)、[输入绑定](../../internal/engine/googleadk/drain_test.go) | 无响应头、部分流、输入漂移、已完成文件写入、结果未知的外部调用，核对用量和预留 |
| 桌面旧库迁移 | [投影与撤销](../../internal/runtime/session_import_rollback_test.go) | 区分系统目录和用户原文，核对原始消息与工具信封，拒绝冲突分块和隐藏元数据 |
| 退役预检 | [只读盘点](../../internal/runtime/session_migration_report_test.go) | 兼容旧 schema，核对 ADK 后台任务、双侧租约、未完成通知和已消费来源 |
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
go test -mod=readonly -count=1 -timeout=90m -parallel=1 -p=1 ./...
go vet -mod=readonly ./...
$env:CGO_ENABLED = '1'
pwsh -NoProfile -File ./tests/adkp0/verify.ps1 -Race
go test -race -mod=readonly -count=1 -timeout=40m ./internal/engine/googleadk/...
go list -deps -test ./... | Select-String 'github.com/cloudwego/eino'
```

Linux 专项可在仓库根目录运行 [test-adk-linux.sh](../../../scripts/ci/test-adk-linux.sh)。外部模型、渠道账户、真实历史和在线部署需另行验收。

## 2027-01-01 本地验收

测试使用 Go 1.26.12 和 ADK Go v2.11.0。除明确列出的模拟服务和本地子进程外未接入外部服务。测试计数按包名与顶层用例名去重。子测试数、压力复跑和同一测试的双引擎变体不重复加入顶层统计。

| 检查 | 结果 | 范围 |
| --- | --- | --- |
| P0 原生对照 | 18 项均重现原始缺口 | 保留严格的 `-Native` 对照，以便判断何时可移除适配 |
| P0 生产适配 | 18/18，8/8 组，无跳过 | Windows 普通与 Race、Linux 普通 |
| Windows 后端 | 60 个含测试包，2794 通过，29 跳过 | 以全包和最后一次相关包及新增用例补测合并。Bridge 补 13 项，WSL supervisor 补 1 项。另有 5 个子测试跳过 |
| Windows Race | 2793 通过，29 跳过 | 分批执行并补测新用例。按最新普通测试清单核对，`TestTwoTwentyMiBImagesThroughRealPipeAndLoad` 由既有 `!race` 标签排除。Bridge 与 WSL 由启用 Race 的 Go 测试进程驱动，外部程序使用无 CGO 构建 |
| 多级委派原型 | 独立 SQLite Runner 三个场景通过 | 逐层按顺序交付时，批准执行一次，拒绝零次。加入现有回调后，8 个错误或重复回复均在写事件前拒绝。尚未接入宿主授权事务 |
| Windows Bridge | Eino 和 ADK 各 13/13，另各 9 个子测试 | 使用真实 Rust Bridge、Go 守护进程和独立 stdio，ADK 取消生命周期修复后另跑 10 轮 |
| Windows Team 与 Buzz | 两种引擎各 27 项和 74 个子测试通过 | Agent Team 26 项、70 个子测试，Buzz 1 项、4 个子测试。使用真实 Bridge 和本机模型，零跳过 |
| Windows 桌面端 | 478 项通过 | Waku 363、Waku Core 108、Waku Protocol 7。按 `deerflow` 筛选的 Rust 库测试，未操作用户桌面 |
| Linux | 61 个含测试包，2771 通过，34 跳过，0 失败 | Windows 交叉编译 Linux/amd64，在 WSL 实际运行。全包与后续受影响包复测合并，其中独立 stdio 通过。12 项依赖 Linux Rust Bridge 的用例跳过 |
| 静态与构建 | 通过 | `go mod verify`、`go mod tidy -diff`、`go vet ./...`、Windows 与 Linux 关闭 CGO 构建 daemon、stdio、盘点与迁移程序。嵌套 Eino 模块 4 项专项通过 |

最终独立运行 `verify.ps1` 和 `verify.ps1 -Race`，输出均为 `[adapted] cases=18/18 groups=8/8 skips=0 exit=0`。记录在 `accepted-p0.txt` 和 `accepted-p0-race.txt`。Windows 最后一轮补测中，后台恢复、MCP 和旧库转换共 42 项，普通与 Race 各 42 项通过。四份 CI YAML 已解析，两个组合 Action 的 Bash 步骤通过语法检查。未触发远端 CI。

**失败与复测**　Windows 并发全包出现 3 项本地 HTTP 调用次数异常。串行重跑整个包时这 3 项通过，另 2 项出现重试与取消超时。5 项保持原有断言连续重跑 3 轮全部通过，再次运行 `internal/engine/eino` 得到 448 个顶层和 731 个子测试全部通过。此前波动原因未能确定。另一次并发全包有 7 项失败，其中多个本机回环端点报告连接超时。保持断言串行复测 3 轮，21 次全部通过。

**最后一轮串行全包**　`final-sequential.jsonl` 的进程退出 1，按顶层计 2749 通过、43 跳过、4 失败，另有一个包编译失败。Eino 的空 SSE 帧、技能学习空结果和直接关闭流，以及 Web 工具的错误分类在本机 HTTP 请求时失败。保持原断言各复跑三次，12 次通过。构建期间有一个 `hosttools` 快照缺少刚新增的 `BindDocumentSession`，固定代码后该包普通与 Race 均通过。以上数字是全包与后续复测按名称合并的结果，未取得一次完整、无失败的 Windows 全包运行。另一次并发 P0 测试中 `responses/duplicate_key` 的服务端收到零次请求，严格检查当次为 17/18。这里保留首次结果，与最后的独立验收分开记录。

**Race 复测**　开发中目标工作流的两个断言未区分 ADK 后置控制事件，修复后回归通过。技能发布测试在原有 20 秒总时限附近取消，原版单跑通过。覆盖重启与两次 SQLite 打开的测试时限改为 1 分钟，保留发布与审批断言，三个分支各复测两轮通过。MCP 子进程有一次在模型调用前回环连接超时，严格的 P0 Race 复测通过。

**多级委派**　[SQLite 原型](longrunning_delegation_test.go) 按每层独立会话、长期运行工具和原生确认组合。普通与 Race 下均验证批准、拒绝和已有回调拒绝重放。测试按可信次序逐层投递完成结果，生产系统没有启用该路径。单独的无保护对照中，五类错配或重放都额外写入事件并调用一次模型，未增加副作用。直接使用两级 `ModeTask` 的独立对照仍然失败。

**后台排空**　等待流式响应头期间发生排空的用例可以显式恢复。SDK 重启前后模型调用从 4 次增加至 5 次，工具调用保持 2 次，预留归零。中断模型按估算计入预算。已开始的流和未确认的外部效果都不走重试。Linux 首轮在途工具用例暴露内部取消原因影响原错误诊断，改为独立记录排空标志，保留标准取消语义，背景包和对应 Race 复测通过。模拟中断时出现技能证据收集失败警告，任务结果保持提交，不据此认定技能证据已完整收集。

**团队集成**　首轮 26 项有 7 项失败。分别校验宿主和角色策略，保留角色与宿主的显式拒绝。受信任的 Team 操作只有匹配任务和资源身份时才能由任务授权。动态 MCP 工具在审批后经原生 Toolset 的 `ProcessRequest` 及 `toolutils.PackTool` 重新加入本次模型调用，并按调用和定义摘要校验选择。团队技能越权在执行前拒绝。结果和评审回执按 MCP 文本信封传递，未找到与越权读取都只给出相同提示。第二轮剩余评审冲突、分页两项，修复后均通过单独复测及全套联测。12 工具的重连回归中，确认专用的临时工具只能由 ADK 确认处理器调用。普通与 Race 各复测三轮。

本地日志保存在未纳入 Git 的 `.build-cache/adk-migration/`。Linux 按 `linux-validation/final/inventory-results.json` 清点。Windows 清单见 `windows-inventory.json`，使用 `final-sequential.jsonl` 以及 `latest-regressed.jsonl`、`web-verify.jsonl`、`wfinal-*.jsonl`、`finish-*.jsonl`、`hold-*.jsonl` 和 `final-bridge-*.jsonl`。早期并发失败与串行复测分别见 `verified-windows.jsonl`、`verify-network.jsonl`。Race 以 `racewide.jsonl`、`race-rest.jsonl` 为基线，合并后续修复及新增用例的 Race 复测。未执行 Linux Race、真实账号渠道、付费模型、用户存量库或在线灰度。WSL 中缺少原生 Go、C 和 Rust 工具链。操作系统权限、可选程序、旧版本或离线样本也会造成环境跳过。

## 桌面端独立验收

在 Windows 的 `go-harness/` 目录运行。使用未包含用户资料的解压版桌面包，替换为当前分支编译出的 Go 服务端。默认临时工作目录在源码仓库外，避免桌面测试误用仓库上下文。参数为空时执行标准流程，五个专项分别运行。

```powershell
go build -o "$env:TEMP/deerflow-desktop-smoke.exe" ./cmd/deerflow-desktop-smoke
if ($LASTEXITCODE) { throw 'desktop smoke build failed' }
foreach ($mode in '', '--approval-only', '--user-input-only', '--rate-limit-only', '--legacy-empty-mcp-policy', '--mcp-hot-only') {
    $flags = @('--package', $packagePath, '--new-session-engine=adk')
    if ($mode) { $flags += $mode }
    & "$env:TEMP/deerflow-desktop-smoke.exe" @flags
    if ($LASTEXITCODE) { throw "desktop smoke failed $mode" }
}
```

同一份 Go 服务端与 Waku 13、Rust Bridge、临时数据库联测，六组均通过。模型和 MCP 服务使用本地测试端点。共 20 个 ADK 会话，Eino 及无效归属均为 0，无清理错误。标准流程数据库仍有 3 条未处理的收件箱记录，退役检查未放行。运行时验证了 WebSocket 和 ACP，未自动点击图形界面。后台排空和旧库导入修复后，已在同一最终服务端构建上复跑全部六组。

最初发现 3 类问题。附件和大工具输出的可选参数误列为必填，命令检查在授权之前中断了后续安全操作，MCP 握手失败和撤销授权后均可能占住下一轮。修复后同一工具批次中的两个安全命令能继续运行。只有未调用远端工具的发现失败才返回无匹配。撤销必须匹配宿主保存的服务器、原确认与待执行回执。已派发且结果未知的操作不重放。

### 用 Waku 生成 Eino 测试库

将上述开关改为 `--new-session-engine=eino`，分别执行用户提问和标准流程，关闭临时进程后使用 `package/user-data/config/go-harness-state/harness.db`。离线转换只操作新副本。

- 用户提问库共两个会话。普通会话已导入并撤销，40 个 Eino 事件、28 个宿主事件和 4 次运行保持相同。另一会话在提问中途取消，缺少对应的工具返回。与普通会话一起导入时事务失败，输出目录未发布。
- 标准库 11 个会话。选取涉及写文件、保存图片、附件与技能、MCP 的 4 个会话批量转换并撤销。导入后 7 个 Eino、4 个 ADK、4 个可撤销，撤销后恢复到 11 个 Eino，两次盘点无效归属均为 0。38 个原始对话消息对应 38 个 ADK 事件，8 个工具返回逐一核对了调用 ID、名称和结果。转换及撤销前后逐行核对 573 个 Eino 事件、337 个宿主事件、42 次运行及其引擎归属、4 条资产和 3 条输入资产映射。两份源库主文件的 SHA-256 均未变化。附件文件仍由原有备份策略管理。
- 首次导入被 Eino 自动插入的技能和角色系统目录阻止。现在只从 ADK 模型上下文排除已核验的旧目录，旧事件仍保留。MCP 的单个文本块原样保留，多个分块、媒体、私有项和冲突的文本仍拒绝。日志在 `win-p4-waku/verified-final.json`、`win-p4-waku/offline-eino/` 和 `win-p4-waku/offline-eino-full/`。

## 移除前检查

从仓库根目录运行 `pwsh -NoProfile -File scripts/ci/check-adk-cutover.ps1 -Verbose`。可追加 `-Database` 和离线副本路径。未提供数据库时仅检查代码和构建依赖。脚本发现残余项即以非零状态退出，在双引擎版本上不作为普通 CI 成功条件。

本轮对 `win-p4-waku/offline-eino-full/combined/harness.db` 运行带数据库的预检，进程退出 1。这个隔离库还有 7 个 Eino 会话和 3 条未处理的收件箱记录。无活动的旧执行、后台租约、未决批准或未结回执。纯依赖检查也退出 1。记录见 `p5-final.txt` 和 `verified-cutover.txt`。

当前读取到 45 个 Eino 包、3 个 Eino 扩展包、4 个直接或间接模块要求、1 个本地替换，以及 `third_party/eino`。后台任务管理器、工具接口和旧历史读取均依赖这些代码。[独立的原生委派诊断](README.md#独立的多级委派诊断) 中一级通过，二级触发 8 次模型调用上限，命令退出 1。同步角色可进行受限的多层只读委派。仅第一层保留自身范围内的任务取消权限。需要在同步角色内部新增审批并挂起整条调用栈的场景仍未支持。后台进程在无可恢复检查点时遇到排空请求会终止该尝试。以上差异仍阻止全面切换。
