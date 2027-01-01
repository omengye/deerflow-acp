# Google ADK Go 上线前验收与旧库升级

## 运行范围

`go-harness` 的内置执行器只有 Google ADK Go v2.11.0。SDK 的 `NewSessionEngine`、命令行的 `--new-session-engine` 和环境变量 `DEERFLOW_NEW_SESSION_ENGINE` 可留空或填 `adk`。旧设置 `eino` 会被拒绝。接入自定义 SDK Engine 时不能同时指定内置引擎。

[服务启动](../../deerflow.go)先锁定数据目录，再[检查数据库](../../internal/runtime/session_upgrade.go)。空库或只有初始配置的库可以直接初始化。已有数据在首次接管前必须满足盘点条件。完成接管后可以恢复本版本的未决审批和任务，每次打开仍复核归属。旧的 SQLite 物理表名、旧代会话归属、提示版本和 `config_version: eino-harness-v1` 用于数据兼容。无需改写这些字符串。

## 离线迁移和回退

先在目标系统的隔离目录演练。SDK 首次打开会绑定技能快照目录。已在 Windows 初始化过的副本直接换到 Linux，可能因原快照路径不匹配而拒绝打开。保留原目录和历史对象，按现有技能存储流程显式迁移它们。跨平台测试应从同一份尚未绑定的新副本分别初始化，不能据此认定带有既有快照的安装可以直接搬迁。

1. 备份数据库、工作目录、资产、凭据库和节点身份。先用隔离副本演练。停止源服务接收新请求，在兼容版本处理完活动任务、批准、通知、收件箱、租约和未结回执，再取一致性快照。不要只复制处于 WAL 模式的数据库主文件。
2. 用[盘点工具](../../cmd/deerflow-engine-inspect/main.go)检查。尚无引擎归属表的老版本可先在过渡版的独立副本上建立归属。仅转换已确认的会话 ID。不要把两个服务同时连到同一工作区、渠道或定时任务。
3. 新版[迁移命令](../../cmd/deerflow-engine-migrate/main.go)调用独立的受信任转换程序。可从**本地已有**的过渡提交 `84717323cccc1767f16c9c4f64b8fddc56788b5d` 通过 [构建脚本](../../../scripts/build-adk-converter.go)生成。浅克隆需要先取得该提交，首次编译也需要相应的 Go 模块缓存。只有这一步编译旧格式解码代码。生产服务和新版迁移命令均不链接旧引擎。也可直接用已验证的转换程序。指定绝对路径或将它放在迁移命令同目录，程序不从 PATH 查找。
4. 所有转换都写入**新目录**。核对结果的会话数量、原生历史和来源，运行 `-require adk-only`。任何阻塞项都应回到兼容版本处理。输出只有 `harness.db`，其余数据由同一次备份配套还原。在隔离副本上验证加载、审批、恢复和分支，确认无重复执行后再计划上线。
5. 撤销也写入新目录。仅当导入的历史、源数据和运行状态仍满足撤销条件时使用 `-rollback`。若目标端已接收新请求，不要用旧备份覆盖。保留两端快照，按实际进展核对增量和外部副作用。撤销副本交给兼容过渡版本打开。

以下命令从 `go-harness/` 执行。变量 `$snapshot` 为离线副本绝对路径，`$id1`、`$id2` 替换成已核对的会话 ID。每条检查成功后才执行下一条。

```powershell
$env:GOWORK = 'off'
$env:CGO_ENABLED = '0'
$converter = Join-Path $env:TEMP ('deerflow-engine-converter-' + [guid]::NewGuid() + $(if ($IsWindows) { '.exe' }))
go run ../scripts/build-adk-converter.go -out $converter
go run ./cmd/deerflow-engine-inspect -db $snapshot
go run ./cmd/deerflow-engine-migrate -converter $converter -db $snapshot -out ./adk-copy -session $id1 -session $id2
go run ./cmd/deerflow-engine-inspect -db ./adk-copy/harness.db -require adk-only
pwsh -NoProfile -File ../scripts/ci/check-adk-cutover.ps1 -Database (Resolve-Path ./adk-copy/harness.db)
```

如需在**未写入新内容的副本**上演练撤销，再运行以下两步。

```powershell
go run ./cmd/deerflow-engine-migrate -converter $converter -db ./adk-copy/harness.db -out ./undo-copy -session $id1 -session $id2 -rollback
go run ./cmd/deerflow-engine-inspect -db ./undo-copy/harness.db
```

核对撤销后的 `revertedImports` 增量与所选会话数相符，活跃归属恢复到导入前，`invalidBindings` 为 0。撤销后 ADK 代次仍保留用于审计，因此本例的 `canUseEinoOnly` 仍为 `false`。`-require eino-only` 仅适用于从未建立 ADK 代次且无无效归属的库，不能用于判断撤销是否成功。

## 核心测试矩阵

本轮用例计数、复测情况、环境限制和接管条件见[分支验收记录](acceptance.md)。

| 范围 | 入口 | 必须保持的行为 |
| --- | --- | --- |
| P0 与原生对照 | [18 项及 8 组](README.md)、[原型](longrunning_delegation_test.go) | 调用地址、重复确认、混合等待、断流、私有历史隔离 |
| SDK 和计费 | [主链](../../builtin_engines_test.go)、[32 项场景](../../testdata/behavior-evals) | 默认和显式 ADK、跨进程审批、拒绝、配额、未执行回执、取消、崩溃、无重复副作用 |
| 同步多层角色 | [审批](../../adk_nested_approval_test.go)、[角色隔离](../../adk_nested_roles_test.go) | 祖先取消、并发兄弟再次请求、拒绝、重启、深度限制、父子计费归属 |
| 收尾与并发 | [预算检查](../../internal/background/ledger_test.go)、[技能维护](../../internal/skillmaintenance/complete_tx_test.go) | 在途预算核算与晚到的工具调用分离，同一领取者事务提交后的排队心跳正常结束，过期、换主和存储错误仍阻断 |
| 前后台衔接 | [私有角色](../../private_adk.go)、[委派](../../internal/engine/googleadk/delegation.go)、[排空](../../internal/background/adk_drain_test.go) | 父任务保存引用和摘要，叶审批与角色租约绑定，单槽串接无死锁，流开始后不重放 |
| 工具、MCP、外部 ACP | [宿主工具](../../internal/engine/googleadk/hosttools)、[插件](../../internal/engine/googleadk/guard) | 工具定义、连接、授权、调用 ID 全部匹配。外部固定任务不额外请求主模型 |
| 上下文与记忆 | [原生摘要](../../internal/engine/host/admission_compaction_test.go)、[记忆](../../memory_extraction_test.go) | 超限时只有首请求明确拒绝且产生新摘要才允许一次重试。失败、取消或缺少预算的运行不发布可选记忆 |
| 升级 | [CLI](../../cmd/deerflow-engine-migrate/main_test.go)、[SDK](../../adk_upgrade_test.go) | 旧库和部分升级库拒绝且字节不变。完整副本加载、重开、分支与删除。旧历史或原生前缀缺失时阻断 |
| 业务与客户端 | [后台](../../internal/background)、[运行时](../../internal/runtime)、[守护进程](../../cmd/deerflow-acpd-go)、[桌面](../../cmd/deerflow-desktop-smoke) | 任务链、用户问答、技能、定时任务、Bot、渠道、权限评审、Rust Bridge、Waku 联测 |

## 复跑

```powershell
go mod verify
go mod tidy -diff
go vet -mod=readonly ./...
pwsh -NoProfile -File ../scripts/ci/check-adk-cutover.ps1
pwsh -NoProfile -File ./tests/adkp0/verify.ps1
$env:DEERFLOW_MIGRATION_CONVERTER = $converter
go test -mod=readonly -count=1 -timeout=150m ./...
$env:CGO_ENABLED = '1'
pwsh -NoProfile -File ./tests/adkp0/verify.ps1 -Race
go test -race -mod=readonly -count=1 -timeout=150m ./...
```

未设置 `DEERFLOW_MIGRATION_CONVERTER` 时 CLI 测试使用固定 SQL 快照的子进程，跨版本演练应显式设置真实转换程序。Bridge 还需提供 `DEERFLOW_TEST_BRIDGE`、`DEERFLOW_TEST_GO_DAEMON` 和 `DEERFLOW_TEST_GO_STDIO`。详见 [CI](../../../.github/workflows/go-harness.yml)。外部账号、真实付费模型和生产库不属于这些隔离测试。

## P4 对照记录

双引擎基线见过渡提交。以下为固定模型、相同审批脚本的一次本地重开测量。每项发出 2 次模型请求、占用 1 个工具名额，模型报告合计 24 token。拒绝项没有派发受保护工具。小样本不用于推断生产时延或实际费用。

| 路径 | 首字 μs | 恢复 μs | 检查点 B | 事件数 | 事件 B |
| --- | ---: | ---: | ---: | ---: | ---: |
| ADK 批准 | 70518 | 85132 | 1182 | 9 | 3660 |
| 旧版批准 | 257213 | 286983 | 54041 | 9 | 3658 |
| ADK 拒绝 | 60906 | 78535 | 1182 | 8 | 2825 |
| 旧版拒绝 | 104639 | 129646 | 54072 | 8 | 2825 |

两会话转换样本在升级后有 2 个活跃 ADK 归属、2 个导入、0 个旧活跃归属、0 个无效绑定，保留 1 条旧运行。只读检查通过，撤销副本可交还过渡版。这不代表任何未检测的数据库也可以升级。另一个旧版桌面测试库曾出现 7 个未迁移会话和 3 条未处理收件箱记录，应保持阻断。
