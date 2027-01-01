# Google ADK Go 迁移 P0 测试清单

**使用正式适配后，18 个原始失败场景和全部 8 组测试通过。** 纯原生对照保留，以便上游修复后逐项删除兼容处理。项目使用 [主模块](../../go.mod) 的 Go 1.26.12 和 Google ADK Go v2.11.0。测试只用临时文件、临时 SQLite、本机模型端点和独立 MCP 测试进程。无需付费密钥。

## 怎么复跑

从 `go-harness/` 运行。主模块 `go test ./...` 包含本目录。CI 还会用 [verify.ps1](verify.ps1) 按名检查 18 项和 8 组，任一失败、缺失或跳过即返回非零。Race 需要 C 工具链。首次拉取模块需要联网。

```powershell
$env:GOWORK = 'off'
$env:GOTOOLCHAIN = 'go1.26.12'
$env:CGO_ENABLED = '0'
pwsh -NoProfile -File ./tests/adkp0/verify.ps1
$env:CGO_ENABLED = '1'
pwsh -NoProfile -File ./tests/adkp0/verify.ps1 -Race
```

独立诊断命令 `pwsh -NoProfile -File ./tests/adkp0/verify.ps1 -Native` 会关闭适配。在 v2.11.0 上应返回 1。不能把原生诊断的退出码当成适配验收的结果，也不能通过更新失败名单豁免回归。

## 测试与实现

| 测试 | 纯原生失败数 | 使用的能力与检查 |
| --- | ---: | --- |
| [SQLite 会话](session_test.go) | 0 | 用官方 sessiontestsuite 验证 database 服务和既有 SQLite 连接池，覆盖事件、状态作用域、删除与压缩记录 |
| [事件落库失败](append_test.go) | 0 | 分别注入请求、确认和结果追加失败，断言后续模型调用、工具分发和重交次数 |
| [跨进程 MCP](mcp_reopen_test.go) | 3 | [正式插件](../../internal/engine/googleadk/guard/approval.go) 复核端点、连接代次及定义。使用真实宿主回执和账本，验证来源变化时未执行 |
| [强制退出与重复确认](crash_test.go) | 2 | 已完成的调用不会再次调模。外部效果已经产生但最终回执缺失时停止，等待核对 |
| [混合等待](mixed_test.go) | 6 | [恢复回调](../../internal/engine/googleadk/continuation/runner.go) 核对整批确认与长期任务。覆盖合并、部分、重复回复，另测任务立即就绪、失败和批准后进入等待 |
| [单次工具流](provider_test.go) | 4 | Chat Completions 与 Responses 均检查结束标志及转义重复键，保留断流和截断对照 |
| [多次工具流](provider_test.go) | 2 | 同一批第二项出现转义重复键时，两项都不能执行 |
| [Responses 私有历史](provider_history_test.go) | 1 | [模型适配](../../internal/engine/googleadk/provider/history.go) 在同源重开时恢复加密推理项与函数项 ID，隔离其他模型、凭据和端点 |

## 核对 A、B、C 与用量

[TestMCPReopen](mcp_reopen_test.go) 用独立测试进程分别提交、恢复和重试。每个进程重新构建 Runner、模型、工具连接和会话服务。[MCP 服务](mcp_test.go) 在父进程记录真实请求次数，[本机模型端点](mcp_chat_test.go) 检查第二轮收到的工具顺序、结果与用户消息。下表的额度取自适配组在同一临时库重开的 [DeerFlow Ledger](../../internal/budget/ledger.go)。工具额度按逻辑调用计入，拒绝 B 后仍计入已申请的 1 次额度。

| 时点 | 外部实际执行 A/B/C | 累计模型请求 | 计入工具额度 | 已用 / 预留 token |
| --- | --- | --- | --- | --- |
| 等待 B | 1 / 0 / 1 | 1 | 3 | 12 / 0 |
| 原来源批准 | 1 / 1 / 1 | 2 | 3 | 24 / 0 |
| 原来源拒绝 | 1 / 0 / 1 | 2 | 3 | 24 / 0 |
| 资源变更，拒绝旧批准 | 1 / 0 / 1 | 1 | 3 | 12 / 0 |
| 从换端点恢复原来源后批准 | 1 / 1 / 1 | 2 | 3 | 24 / 0 |

原生与适配路径在同源批准或拒绝后都只发出两次请求。第二轮请求里用户提示只有一次，工具 ID 和响应均按 A、B、C 排列。纯原生模式没有宿主账本，来源改变时实际次数为 1 / 1 / 1，模型 2 次。此处没有使用真实付费模型。

## 后续验收

### 独立的多级委派诊断

[原生委派测试](native_delegation_test.go) 单独验证 `ModeChat → ModeTask` 和 `ModeChat → ModeTask → ModeTask`。两个分支都要求叶工具暂停，重建 Runner 后按同一调用确认，只执行一次，并仅向父级返回结构化结果。测试使用内存会话，无宿主插件。以下命令在 `go-harness` 目录执行。

```sh
go test -tags adk_native_probe -mod=readonly -count=1 -v -run '^TestNativeTaskDelegation$' ./tests/adkp0
```

ADK Go v2.11.0 的一级委派通过。二级委派在中层重复请求，达到 8 次调用上限，未进入叶角色，没有审批或副作用。命令保留非零退出码。此项属于 P3 的新诊断，采用单独的构建标签，与 P0 原始 18 项分开统计。

### SQLite 分层委派原型

[长期工具组合测试](longrunning_delegation_test.go) 让每一层运行独立的 `ModeChat` Runner，父级使用 `IsLongRunning` 工具，叶子使用原生工具确认。每次投递之间关闭 SQLite 连接并重建 Runner。批准时叶工具执行一次，拒绝时零次，每一层的调用 ID 保持不变。各层只取下级完成后的文本结果。另一路加入生产 [continuation](../../internal/engine/googleadk/continuation/runner.go) 回调，逐项拒绝 8 个错配或重复的回复，并核对事件、模型请求、委派及工具计数均未增加。

```sh
go test -mod=readonly -count=1 -v -run '^TestLongRunningDelegationSQLite

[SDK 双引擎回归](../../builtin_engines_test.go) 另测实际会话归属、重启后历史、批准与拒绝、旧版本重放、账本以及导入。[迁移 RFC](../../../docs/rfc/0002-google-adk-go-migration.md) 记录业务覆盖范围和移除旧引擎的条件。P0 只证明上述场景，不能单独证明所有业务均可切换。 ./tests/adkp0
```

这项原型独立于原始 18 项。可信结果由测试按顺序交付，未接入真实父子任务归属、权限路由、预算和事务。不能用这个结果放开线上同步委派写操作。

### 业务与迁移

[SDK 双引擎回归](../../builtin_engines_test.go) 另测实际会话归属、重启后历史、批准与拒绝、旧版本重放、账本以及导入。[迁移 RFC](../../../docs/rfc/0002-google-adk-go-migration.md) 记录业务覆盖范围和移除旧引擎的条件。P0 只证明上述场景，不能单独证明所有业务均可切换。
