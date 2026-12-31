# Google ADK Go 迁移 P0 测试清单

**结论　暂不进入 P1。** [RFC 0002](../../../docs/rfc/0002-google-adk-go-migration.md#7-实施顺序与放行条件) 要求未完成的模型输出不能执行工具，重启后也不能重复调用或扣费。用 ADK Go v2.11.0 运行 8 组测试，2 组全部通过，另 6 组有 **18 个失败场景**。Windows amd64 和 Ubuntu 26.04 amd64（WSL2）逐项一致。最严重的场景是进程在工具写入文件后、保存成功回执前退出。重交同一确认导致第二次写入。

## 怎么复跑

在本目录运行。测试使用 Go 1.26.12 和独立的 [go.mod](go.mod)。需要开放本机回环地址并允许测试启动自己的子进程。Go 首次下载模块需要网络。用例只访问本机模拟模型与 MCP、临时 SQLite 和临时文件，无需模型密钥或用户数据。主模块的 `go test ./...` 不会执行这个嵌套模块。

本地模块引用 `../..` 是为了使用现有宿主的 `internal/budget`、`harness` 与 `internal/toolargs`。`go mod why -m github.com/cloudwego/eino` 能从预算包自身的测试追到旧存储，因此校验和清单仍包含 Eino。实测本目录的 `go list -deps -test ./...` 包含 59 个 ADK 包，未编入任何 Eino 包。

```powershell
$env:GOTOOLCHAIN = 'go1.26.12'
$env:CGO_ENABLED = '0'
pwsh -NoProfile -File ./verify.ps1
```

[verify.ps1](verify.ps1) 先跑纯原生验收，再跑对照实验。任一组失败或跳过都会返回非零。当前版本应看到下面的摘要和 18 条失败用例名。统计时只计最深层的失败节点，避免把同一错误的上级测试重复计入。

```text
[native] passed groups=2 failed cases=18 skips=0 exit=1
[comparison] passed groups=8 failed cases=0 skips=0 exit=0
```

单独排查时可用以下命令。原生模式保留 ADK 工具确认、会话、流式等配置，关闭测试添加的保护逻辑。默认模式允许记录已知原生偏差，并验证相应的最小补救措施。**单跑默认测试通过不能放行迁移。**

```sh
export GOWORK=off GOTOOLCHAIN=go1.26.12
ADK_P0_NATIVE_ONLY=1 CGO_ENABLED=0 go test -mod=readonly -count=1 -timeout=5m -v ./...
ADK_P0_NATIVE_ONLY=0 CGO_ENABLED=0 go test -mod=readonly -count=3 -timeout=10m ./...
ADK_P0_NATIVE_ONLY=0 CGO_ENABLED=1 go test -mod=readonly -race -count=1 -timeout=10m ./...
go mod verify
go mod tidy -diff
go vet -mod=readonly ./...
```

Race 需要支持 Go Race 的 C 工具链。2026-12-31 在 Windows 用 GCC 跑过对照组完整 Race、关闭 CGO 连跑三轮、模块和静态检查。Linux 运行的是 `GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go test -c` 编出的测试程序，两种模式各跑一轮。没有在 Linux 运行 Race 或全量应用测试。

## 8 组实测

| 用例 | 原生结果 | 对照实验与适用范围 |
| --- | --- | --- |
| [TestSQLiteSessionConformance](session_test.go) | 通过。官方 `sessiontestsuite.RunServiceTests` 验证创建、查询、列表、删除、事件、状态范围和压缩记录 | 两种模式都使用官方 `database.NewSessionServiceFromDB`、`AutoMigrate` 和纯 Go SQLite，每个连接池限制 1 个连接 |
| [TestAppendEventFailure](append_test.go) | 4 项通过。工具请求或批准写入失败时执行 0 次。批准落库失败后重开再提交，执行 1 次。结果写入失败时已执行 1 次，停止后续调模 | 只注入指定类型的 `AppendEvent` 失败。验证失败时序，崩溃重放单独测 |
| [TestMCPReopen](mcp_reopen_test.go) | 同源批准和拒绝通过。**3 项失败**，换端点、改变客户端连接代次、同名工具改变参数定义时，旧批准仍会执行 B | `OnUserMessageCallback`、`BeforeToolCallback` 和 ADK 状态绑定本例的来源与定义。变更时不追加输入，恢复原端点仍能继续。接入[现有预算账本](mcp_budget_test.go)检查扣费 |
| [TestCrashConfirmation](crash_test.go) | **2 项失败**。完成后重复批准会多调一次模型。强退后重交批准会多调一次模型并重做外部操作 | 官方入站和工具回调结合临时表记录单个固定调用的开始与完成，重复时不再调模、不追加事件、不执行工具。结果未知时停止，未证明生产回执与授权事务的原子性 |
| [TestMixed](mixed_test.go) | **6 项失败**。长期工具先返回 pending 和无即时返回两种情况，各测合并回传、部分审批、提前续跑与重复审批。合并投递会丢最终任务结果，单项批准会提前写入，提前或重复投递额外调模 | 按本例的两个审批 ID 收齐再投递，通过 `AfterToolCallback` 设置 `SkipSummarization`，长期结果单独投递。验证乱序、冲突、恶意格式、未知 ID 和重复答复 |
| [TestProviderSSE](provider_test.go) | Chat Completions 和 Responses 均通过正常流、无效 JSON、HTTP 断连及参数截断。**4 项失败**，两条路由在参数完整但无结束信号、转义重复键两种情况下都执行了工具 | 用 `AfterModelCallback` 检查完成原因。重复键需要 SDK 的 HTTP 中间件读取原始事件，复用 [toolargs.Object](../../internal/toolargs/object.go) 才能区分 |
| [TestProviderSSEBatch](provider_test.go) | 两条路由均通过合法双调用和第二项参数截断。**2 项失败**，第二项出现转义重复键时两项都被执行 | 相同的原始参数检查在 ADK 分发前拒绝整批，两个工具执行次数都为 0 |
| [TestProviderResponsesOpaqueHistorySQLite](provider_history_test.go) | **1 项失败**。重开库后同源请求保留 `call_id` 和工具结果，缺少加密推理项及供应商的函数项 ID | 用 HTTP 中间件、SDK 解码器及 ADK 事件 `CustomMetadata` 恢复一组相邻的推理和调用项。换端点时只送普通历史。未覆盖多组调用、编辑、压缩、分支或同端点换模型 |

## 核对 A、B、C 与用量

[TestMCPReopen](mcp_reopen_test.go) 用独立测试进程分别提交、恢复和重试。每个进程重新构建 Runner、模型、工具连接和会话服务。[MCP 服务](mcp_test.go) 在父进程记录真实请求次数，[本机模型端点](mcp_chat_test.go) 检查第二轮收到的工具顺序、结果与用户消息。下表的额度取自对照组在同一临时库重开的 [DeerFlow Ledger](../../internal/budget/ledger.go)。工具额度按逻辑调用计入，拒绝 B 后仍计入已申请的 1 次额度。

| 时点 | 外部实际执行 A/B/C | 累计模型请求 | 计入工具额度 | 已用 / 预留 token |
| --- | --- | --- | --- | --- |
| 等待 B | 1 / 0 / 1 | 1 | 3 | 12 / 0 |
| 原来源批准 | 1 / 1 / 1 | 2 | 3 | 24 / 0 |
| 原来源拒绝 | 1 / 0 / 1 | 2 | 3 | 24 / 0 |
| 资源变更，拒绝旧批准 | 1 / 0 / 1 | 1 | 3 | 12 / 0 |
| 从换端点恢复原来源后批准 | 1 / 1 / 1 | 2 | 3 | 24 / 0 |

原生与对照在同源批准或拒绝后都只发出两次请求。第二轮请求里用户提示只有一次，工具 ID 和响应均按 A、B、C 排列。纯原生模式没有宿主账本，来源改变时实际次数为 1 / 1 / 1，模型 2 次。此处没有使用真实付费模型。

## 对迁移决策的影响

- **可以直接沿用**。主循环、工具并发与合并、单项工具确认、MCP 连接和 SQLite 会话可用。现有宿主的预算与授权规则可以通过 ADK 插件接入。
- **官方扩展点仍需业务逻辑**。宿主要保证未收齐的审批不进入 Runner，重复批准与结果未知的操作不能重放。只有审批与任务结果分开投递的固定批次做过对照。ADK [允许部分恢复](https://github.com/google/adk-go/blob/v2.11.0/runner/run_node.go#L316-L356)，[构造模型历史时会过滤确认事件](https://github.com/google/adk-go/blob/v2.11.0/internal/llminternal/contents_processor.go#L1020-L1047)。
- **当前无法直接保留的行为**。工具参数一旦解码为 map，回调无法辨别两个键的原始拼写。原生 [OpenAI 适配器](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/model/openaimodel) 也没有在本次无状态 Responses 请求里保留全部私有历史。对照样例读取原始 SSE 或修改下一轮请求体，限定在合成数据，不能直接搬进生产。
- **再次评估**。上游版本或配置有变化时先原样执行两套测试。若采用小范围宿主适配，需验证真实回执、授权与预算在同一故障窗口中生效，覆盖多个待审批项和任务任意顺序、模型历史变更、不同来源的隔离，并证明无需另写执行循环、审批引擎或会话库。结果未知的外部操作应交由核对，不允许自动重试。
