# RFC 0002 · 将 DeerFlow 后端从 Eino 迁移到 Google ADK Go

**状态**　P0 的 18 个原始失败场景已通过生产适配验收，P1 已合并主模块依赖。P2–P4 已有可运行的双引擎实现，仍需完成业务等价验证。P5 的移除门禁尚未满足。基线为 `main@c035a925`，开发分支为 `codex/migrate-eino-to-google-adk-go`。新增会话默认继续用 Eino。第 9 节是当前实装记录，第 1–7 节保留目标架构和放行条件。

[P0 用例与复跑方法](../../go-harness/tests/adkp0/README.md)　[双引擎切换和验收](../../go-harness/tests/adkp0/rollout.md)

## 1. 建议决策

**候选目标是直接采用 Google ADK Go 的 `runner.Runner + llmagent` 作为主引擎。** 一次请求交给 Runner，ADK 负责形成模型输入、调用模型、选择与并行执行工具、处理确认和继续推理、委派子 Agent、管理会话历史及压缩。DeerFlow 通过 ADK 公开的配置、插件、回调和服务接口接入现有产品能力。

**实施规则**依次为直接使用官方实现、配置官方扩展点、对已验证的缺口做最小适配。新增适配要给出未通过的兼容用例、已试过的原生能力、影响范围和移除条件。禁止预先建设另一套 Agent 循环、模型网关、工具批次执行器、审批等待节点、会话事件库或通用任务调度器。迁移期间一个任务只能交给一个引擎，最终移除 Eino 和本地补丁。

保留 Go SDK、ACP、Waku、桌面与移动端协议，兼容现有模型、密钥、代理、历史、技能、记忆、定时任务及 Bot 配置。继续接受 [`eino-harness-v1`](../../go-harness/internal/configschema/subagent_controls.go) 配置标识。引入 ADK 不要求改用 Gemini、Google Cloud 或新增本地服务。

**恢复原则**　A、C 已完成且 B 等待审批时，重开 SQLite 和 Runner 后只能执行 B。MCP 来源、定义或权限变化时由插件在执行前拦截。

## 2. 当前架构与实际改动范围

基线中，排除 `third_party/`，直接导入 `github.com/cloudwego/eino` 或 `eino-ext` 的 Go 文件共 **308** 个，其中 **160** 个生产文件、148 个测试文件。生产文件分布为引擎 68、运行时 23、工具 18、后台 13、存储 11、MCP 5、其余 22。另有 37 个生产文件直接引用会话、检查点、后台任务等六类 `eino_*` 表，与上述文件有重叠。

| 当前入口 | 必须处理的依赖 | 迁移后的职责 |
| --- | --- | --- |
| [deerflow.go](../../go-harness/deerflow.go) 与 [harness.Engine](../../go-harness/harness/types.go) | 公开接口只有 `Run`。默认构造、模型热更新、权限评审、记忆提取、后台角色仍依赖具体引擎或 `cfg.Engine == nil` | 保留公开接口，重构内置引擎装配和内部能力检查。保留第三方注入语义 |
| [运行服务](../../go-harness/internal/runtime/execution_service.go) 与 [执行钩子](../../go-harness/internal/interaction/execution.go) | 持久执行还要求 `DurableExecutions`、`Resume` 和预算账本 | 继续由宿主接收输入、排队、拿租约、校验授权、存回执和提交终态 |
| [prepared.go](../../go-harness/internal/engine/eino/prepared.go) 与 [turn_loop.go](../../go-harness/internal/engine/eino/turn_loop.go) | `deep.New`、Eino 的 `adk.NewTurnLoop`、中间件、角色工具、原生 gob 恢复数据 | 使用 `llmagent`、`InstructionProvider`、`SubAgents` 和 ADK 回调。仅保留产品特有的提示规则和任务清单工具 |
| [本地 Eino 补丁](../../go-harness/third_party/eino/PATCH.md) 与 [MCP 发现](../../go-harness/internal/engine/eino/mcp_discovery.go) | `BatchTools` 按模型实际见到的工具锁定来源，恢复时只解析未完成调用，还支持只有动态工具的场景 | 使用 `Toolsets`、`mcptoolset`、原生并发与确认。回调校验实际暴露的工具来源和回执 |
| [后台服务](../../go-harness/internal/background/service.go) 与 [SQLite](../../go-harness/internal/storage/sqlite/store.go) | Eino `backgroundtask.Manager`、子代理执行器、任务类型、序列化和通知 | 每个后台 Agent 使用 Runner 和持久会话。复用现有工作进程、租约、预算与通知事务 |

因此，只给 `cfg.Engine` 传入一个新的 `Run` 实现会遗漏内置能力。过渡期只在内置引擎装配处区分旧、新实现，按原有 SDK 契约做回归，避免为两个框架抽象一套通用 API。

## 3. 目标架构与原生能力选型

```text
桌面 / Android / Bot / 渠道 / 定时任务 / ACP / Go SDK
                       │ 现有输入与事件协议
        DeerFlow Runtime（身份、租约、预算、审计）
                       │ Runner.Run / session.Event
                   ADK Runner
            ┌──────────┼──────────────┐
        llmagent   session/database   plugin
        ├─ 模型       会话与恢复       权限、回执、用量
        ├─ Tools / Toolsets           现有 SQLite 业务账本
        └─ SubAgents
```

### 3.1 默认直接使用的 ADK 组件

下表基于 [Google ADK Go v2.11.0](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0) 的公开 API。列出的是实施选型，是否覆盖当前产品行为由 P0 到 P3 的测试确认。

| 需求 | 首选官方能力 | DeerFlow 需要连接的内容 |
| --- | --- | --- |
| 主对话和工具循环 | [`runner.Runner`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/runner) + [`llmagent.New`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/agent/llmagent) | 组装角色、`InstructionProvider`、调用选项，把事件转成 SDK 和 ACP 格式 |
| 模型 | [`openaimodel.NewModel`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/model/openaimodel) | 映射已有模型配置、HTTP 客户端、凭据与端点，按路由做兼容测试 |
| 原生工具与流式工具 | [`functiontool.New`、`NewStreaming`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/tool/functiontool) | 注册已有 Go 工具函数、参数规范、受控执行环境与进度事件 |
| MCP | [`mcptoolset.New`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/tool/mcptoolset)、[`tool.FilterToolset`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/tool#FilterToolset) | 连接权限、按需发现、来源绑定、公开名称和角色可见性 |
| 审批与长期调用 | 工具确认配置、[`Context.RequestConfirmation`、`ToolConfirmation`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/agent#Context)、`IsLongRunning` | 将确认请求送到现有审批界面。校验操作者、授权范围和回执，区分批准操作与返回异步结果 |
| 统一策略 | [`plugin.Config`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/plugin#Config) 提供模型、工具、Agent、运行和事件回调 | 在 Runner 注册共用策略。角色专属规则才放 Agent 回调，每条规则只运行一次 |
| 子 Agent | `SubAgents`、`ModeSingleTurn`、`ModeTask`、`ModeChat` | 角色配置、私有上下文、委派范围与根预算 |
| 固定业务流程 | [Sequential](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/agent/workflowagents/sequentialagent)、[Parallel](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/agent/workflowagents/parallelagent)、[Loop](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/agent/workflowagents/loopagent)，复杂分支用 [workflowagent](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/agent/workflowagent) | 仅有明确顺序、分支或汇合要求的流程使用。主对话交给 `llmagent` |
| 会话、恢复与压缩 | [`session/database`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/session/database)、[`session/compaction`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/session/compaction) | 绑定现有 SQLite、会话归属、分支与旧数据导入 |
| 技能 | [`skilltoolset.New`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/tool/skilltoolset) 和 `skill.Source` | 只提供当前角色获准使用的版本快照，沿用已有技能审查、发布与沙箱策略 |
| 记忆与产物 | [`memory.Service`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/memory)、[`artifact.Service`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/artifact) 与官方加载工具 | 优先使用官方服务实现，有现存数据与治理要求时按第 4.3 节连接既有存储 |

### 3.2 一次请求的路径

1. `RunSubmitted` 复用原有队列、会话单写者和执行租约。固定模型路由、权限、工作区、角色、工具版本和 ADK 配置版本。
2. 在 `internal/engine/googleadk` 装配 Runner、根 Agent、工具、子 Agent、服务和插件。使用 ADK 类型配置这些组件，保留 `harness.Engine` 对外边界。应用不再定义一套对应的模型、工具、消息和节点接口。
3. 向 `Runner.Run` 提交一次输入，消费返回的事件流。ADK 自行重复调用模型、执行工具、合并结果并决定下一步。工具并行使用[官方执行路径](https://github.com/google/adk-go/blob/v2.11.0/internal/llminternal/base_flow.go#L802-L847)，已有并发限制需要接入时使用 [`platform.WithTaskRunner`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/platform#WithTaskRunner)，只控制并发度。
4. 需要审批时将 ADK 确认请求转为现有客户端审批事件，已验证的答复作为 `FunctionResponse` 交回 Runner。由 ADK 根据会话事件继续执行。宿主负责业务账本与客户端状态，不合成第二份模型历史。

## 4. 需要保持的行为

### 4.1 模型、上下文和事件流

- **直接使用官方模型**。按[现有 API 选择规则](../../go-harness/harness/model_api.go)将 `auto` 和 Chat 显式映射为 `APIChatCompletions`，Responses 映射为 `APIResponses`。ADK 默认值为 Responses，不能省略映射。用 `ClientConfig.HTTPClient` 和 `Options` 设置代理、超时、请求参数与重试策略。禁止自定义端点意外继承其他路由的环境密钥。
- **按失败用例处理差异**。官方 [OpenAI 模型](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/model/openaimodel) 标为实验性，历史推理字段不能原样回送。验证第三方思考字段、Responses 不透明项目、音频、图片、调用 ID、原始 JSON 和用量尾帧。优先在 HTTP 选项、传输层或 ADK 回调补足已证实的差异。只有特定路由仍无法兼容时才为它实现 [`model.LLM`](https://github.com/google/adk-go/blob/v2.11.0/model/llm.go#L23-L30)，标准路由继续走官方客户端。私有字段限原会话、路由及历史前缀，禁止送入辅助模型、日志和客户端。
- **预算与压缩**。用 `RunConfig.MaxLLMCalls` 限制每次运行的模型调用次数，根任务跨角色、重启、摘要和后台调用的费用归现有账本。优先配置 `runner.Config.Compaction`，按模型窗口设置 `TokenThreshold` 与 `EventRetentionSize`，用官方摘要器。摘要模型应用现有计费与输入脱敏规则，特别测试[轮内压缩会绕过事件插件](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/session/compaction#Config)的路径。只启用一套压缩逻辑。
- **流式输出**。开启 ADK 流式运行，确保同步消费者也能收全用量，禁止开流后重放。增量用于显示，完整响应只记一次。按宿主序号发布 `harness.RunEvent`，保留进度、附件、取消和背压。[`IsFinalResponse()`](https://github.com/google/adk-go/blob/v2.11.0/session/session.go#L270-L300) 在长任务等待和子角色结束时也可能为真。需区分确认、长期调用和错误，消费完事件流再提交业务终态。

### 4.2 工具、MCP 与审批

1. **登记与发现**。将已有 Go 函数直接注册到 `functiontool`，明确需要固定的 `InputSchema`。标准 MCP 连接由 `mcptoolset` 管理，使用 `ToolNamePrefix`、`ToolFilter` 和原生确认选项。按需发现用 ADK `Toolset` 接入已授权目录，保留模型当时看到的工具来源和定义摘要。同一授权范围内避免重复建立连接。
2. **调用前检查**。`AfterModelCallback` 只在完整响应上检查整组调用 ID、工具可见性和参数合法性，失败时阻止整组分发。若解码会丢失重复键等原始 JSON 证据，在进入 map 前补充传输校验。保持流式 `Partial`、用量与完成标志，避免分片提前触发工具。工具执行和结果合并均由 ADK 完成。
3. **确认与授权**。静态规则使用 `RequireConfirmation`，只看输入的条件规则使用 `RequireConfirmationProvider`，需要当前用户或工作区信息时使用 ADK 上下文确认 API。每次调用只走一条确认路径。通过工具回调执行角色、沙箱、脚本版本及授权校验。初次请求确认时不消费授权。获批后，真实调用前必须在同一事务内消费授权并写入 `tool_execute` 回执，且必须等宿主事件处理成功。拒绝路径写最终拒绝回执，待审批期间不发 `tool_end`。
4. **防止重复执行**。在执行前校验来源、角色、权限、预算和已有回执。已完成项若再次进入回调，直接返回原结果。遇到 `started` 且无法确认结果，或 `uncertain`，按[回执契约](../../go-harness/internal/acp/receipts.md)保留证据、禁止自动重放。持久化或授权失败必须阻止真实调用，验证 ADK 把错误作为工具结果返回时也能停止后续副作用。

**验收示例**取自 [TestMCPParallelBatchReopen](../../go-harness/internal/engine/eino/mcp_resume_test.go)。现有测试重建引擎并重开数据库，仍复用进程内 MCP Manager 和模拟审批服务。迁移时让同一份脚本分别运行在隔离的旧、新引擎测试库中，禁止把真实写操作同时发给两个引擎。

| 场景 | A、B、C 实际执行次数 | 必须验证 |
| --- | --- | --- |
| 同批请求，B 等审批 | 1、0、1 | 一项待审批，状态为 `waiting_input` |
| 重建引擎和 SQLite，原来源批准 B | 1、1、1 | 模型收到 A、B、C 顺序的结果。合计模型 2 次，工具 3 次，未结算预留为 0 |
| 从同一暂停点换掉 MCP 来源再批准 | 1、0、1 | 返回 `ErrResourcesWaiting`，不调模型、不删除检查点 |
| 新增故障注入，重复提交或在执行后丢失回执 | 已完成调用无新增执行 | 拒绝过期决定或转入核对，不能通过切换引擎重试 |

P0 还要用两个独立进程测试。第一个进程提交等待后退出，第二个进程从持久化意图恢复，重新请求授权。先用原生工具验证成功路径，再覆盖 MCP 的两种资源策略。客户端临时连接重新建立后代际已变化，即便同名同地址也不能继承旧授权。只有符合[宿主资源重建策略](../../go-harness/internal/mcp/README.md#explicit-host-recipes-and-restart-reconstruction)的配置才允许自动恢复资源，且仍要验证工作区、配置、工具定义和最新授权。

### 4.3 子 Agent、长期任务与扩展服务

- **角色委派**。优先在 [`llmagent.Config.SubAgents`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/agent/llmagent#Config) 声明角色。无需用户交互的委派选 `ModeSingleTurn`，多轮协作选 `ModeTask`，需要转交对话才选 `ModeChat`。用原生转交限制配合现有角色授权检查，验证私有历史、工具和技能的隔离。[`agenttool` 使用临时会话](https://github.com/google/adk-go/blob/v2.11.0/tool/agenttool/agent_tool.go#L213-L252)，仅用于能在一次调用内结束的子任务。需要独立生命周期或强隔离的角色分配独立 ADK 会话和 Runner。
- **长期任务**。需要后续返回结果的工具优先使用 `functiontool.Config.IsLongRunning`，完成后以原调用的名称和 ID 回传 `FunctionResponse`。后台角色的推理与工具执行也使用原生 Runner。长期调用协议负责关联结果，跨进程任务认领、租约、心跳、预算与通知由[现有后台服务](../../go-harness/internal/background/README.md)负责。移除 Eino Manager 时只补齐这些业务事务缺口。[`mcptoolset` 的原生 MCP 工具](https://github.com/google/adk-go/blob/v2.11.0/tool/mcptoolset/tool.go#L81-L115)支持确认，`IsLongRunning()` 固定为 false，不能假定任意 MCP 调用都会转成后台任务。
- **技能**。用 [`skill.Source`](https://github.com/google/adk-go/blob/v2.11.0/tool/skilltoolset/skill/source.go) 连接 [`Snapshot.Subset`](../../go-harness/internal/skills/snapshot.go)，让原生 `skilltoolset` 负责列目录、加载说明和资源。旧工具名只做权限与历史映射，避免向模型注册两组同义工具。脚本执行、编辑、学习和发布继续遵守现有审查及版本策略。
- **记忆**。在已授权的检索场景优先验证 [`sqlitememory.New`](https://pkg.go.dev/google.golang.org/adk/v2/memory/sqlitememory) 与 `loadmemorytool`。官方 SQLite 服务提供事件检索，不能将全文检索等同于用户授权的语义记忆。需要已有的提炼、向量召回、遗忘和用户隔离时，通过 ADK `memory.Service` 访问现有数据。一个作用域只用一份记忆源，默认不新增全会话采集。
- **产物**。在 `runner.Config` 注入 [`artifact.Service`](https://github.com/google/adk-go/blob/v2.11.0/artifact/service.go)，使用官方加载工具。按需对接[原有资产存储](../../go-harness/internal/assets/artifacts.go)，保证附件归属、版本、删除和提交时机正确。禁止在两个目录重复保存同一产物。

## 5. 原生会话与恢复

### 5.1 保存一份模型历史

**ADK Session 是新引擎唯一的模型历史来源。** Runner 负责记录输入和非增量事件、重建上下文及恢复未完成调用。DeerFlow 的 `harness_*` 表继续保存客户端展示、授权、费用和任务等业务记录，通过 `SessionID / RunID / InputID` 关联 ADK 会话、invocation 与事件 ID。不再另存一套模型消息或工作流事件。

1. P0 直接使用 [`database.NewSessionService`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/session/database) 与 SQLite，在临时库运行 `database.AutoMigrate`。正式环境优先在已绑定库内使用官方服务，验证 GORM 的 SQLite 驱动、表名、迁移过程、并发锁和关闭 CGO 构建。`NewSessionServiceFromDB` 接收 `*gorm.DB`，现有 `*sql.DB` 不能直接传给它。
2. 由宿主校验身份和归属后显式创建会话。固定应用、用户、会话和 Agent 名称，避免因改名无法恢复。业务接受记录与 Runner 生成的用户事件绑定，原始输入只提交一次。测试删除、分支、回退、归档、备份对两类记录的影响。
3. 同库不保证同事务。先验证 ADK 已追加事件而宿主尚未提交时的崩溃恢复。若默认实现无法满足一致性，优先利用公开接口约束读取范围或事务接入。只有用例证明仍有缺口时才实现最小 [`session.Service`](https://github.com/google/adk-go/blob/v2.11.0/session/service.go#L40-L77) 存储适配，继续使用 ADK 事件和恢复逻辑。运行 [`sessiontestsuite.RunServiceTests`](https://pkg.go.dev/google.golang.org/adk/v2@v2.11.0/session/sessiontestsuite)，覆盖事件 ID、临时状态清理、无正文摘要以及重开后的事件顺序。

### 5.2 原生确认与业务授权

| 时点 | ADK 负责 | DeerFlow 负责 |
| --- | --- | --- |
| 请求确认 | 发送 `adk_request_confirmation`，生成独立的确认调用 ID | 用 [`toolconfirmation.OriginalCallFrom`](https://github.com/google/adk-go/blob/v2.11.0/examples/toolconfirmation/main.go#L215-L239) 找到原调用，关联审批意图、角色、版本、请求摘要与预算操作 |
| 暂停 | 保存调用、已完成的同批结果和确认事件 | 消费完整事件流，等 I/O 清理后提交业务等待状态。不能收到第一个工具结果就停止消费 |
| 授权或拒绝 | 接收与**确认调用 ID** 匹配的[官方 FunctionResponse](https://github.com/google/adk-go/blob/v2.11.0/examples/toolconfirmation/main.go#L330-L344) | 校验所有者、授权和资源。只有宿主可生成确认答复，客户端不能直接提交 ADK 控制消息 |
| 继续执行 | 对同一会话调用 `Runner.Run`，由 [Runner 选择恢复路径](https://github.com/google/adk-go/blob/v2.11.0/runner/run_node.go#L155-L215) | 拒绝过期、未知、重复及跨 invocation 的响应。执行前复核回执，禁止把失败的恢复当作新问题再次发送 |
| 长期任务结束 | 按**原工具调用 ID** 接收结果 | 验证任务归属与依赖是否就绪，禁止将任务结果当作审批决定 |

补测同一轮包含普通成功、多个待审批操作及未完成长期任务的情况。ADK 的[并行结果合并](https://github.com/google/adk-go/blob/v2.11.0/internal/llminternal/base_flow.go#L1292-L1324)不保证这种组合会让整轮停止。保留现有约束，所有待审批项收齐答复后才允许执行，混合等待可先处理审批，纯任务等待需全部依赖就绪。断线与显式取消分开处理，[重连](../../go-harness/internal/acp/executions.md)本身不触发执行。前台问题表单仍仅限当前连接。

### 5.3 仅保留宿主事务所需的恢复信息

- **前台及自动续跑**。复用 [ExecutionManifest](../../go-harness/internal/runtime/executions_checkpoint.go) 和现有检查点键，记录引擎、配置摘要、ADK 会话与调用引用、事件边界、审批绑定、依赖和回执摘要。`StageCheckpoint` 只暂存这份绑定，`SuspendExecutionTx` 与 `EndAttemptTx` 一并提交业务等待状态及预算。ADK 状态留在原生会话内，无需再次序列化 Runner。
- **后台**。保留[独立的任务事务](../../go-harness/internal/background/README.md#transaction-boundaries)，将会话引用、任务状态、费用、通知和子会话租约释放一并提交。失效租约不得写入新结果。原生长期调用只关联结果，不授予后台操作权限。
- **异常处理**。若 ADK 事件与宿主提交边界不一致，阻止再次产生副作用并保留证据。旧 Eino 前台 [DFCP](../../go-harness/internal/checkpoint/codec.go) 和后台 `<taskID>/checkpoint` 字节只供旧引擎解码。未知版本拒绝执行。不得通过跨引擎重试、重放输入或伪造审批进行恢复。

## 6. 旧数据、切换与回滚

过渡版本中两个引擎由同一个宿主按持久化归属分派。**新会话按开关分配，存量会话在安全边界显式迁移，在途任务始终绑定原引擎。** 引擎标识写到会话及执行记录，根任务的子树、续跑和通知继承原归属。恢复时以记录为准，禁止依据当前默认值猜测。

| 数据状态 | 处理方式 |
| --- | --- |
| 旧的已完成会话 | 使用[原生事件编解码器](../../go-harness/internal/storage/sqlite/session_codec.go)回放消息、编辑、替换、删除、回退和摘要。复用资源引用，保留角色隔离和历史工具配对。将有效历史导入 ADK Session，保存旧事件到 ADK 事件 ID 的映射，校验[分支与回退](../../go-harness/internal/runtime/session_branch.go)依赖的模型历史和显示事件双游标 |
| 运行、待审批、待子任务、待恢复或存在未决副作用 | 由原引擎继续处理，暂停迁移该任务树。保留 Eino gob 原件，禁止翻译成 ADK 中断、自动取消或重新提交输入 |
| 旧后台任务与通知 | 先迁完成记录、事件顺序、版本、父子关系和投递凭证。活动任务、待投递通知和自动续跑由旧归属处理到稳定边界，再迁相应会话 |
| 无法解码或校验不一致 | 保留原数据及原路由，输出不含正文的差异清单。其他会话可继续迁移。保留跨版本升级用户可使用的旧版导出工具 |

在同一个 SQLite 库内建立独立的迁移版本、归属表与新记录。旧存储会拒绝大于 1 的 `eino_schema_migrations`，过渡期不直接改这个版本。先在副本上演练，逐会话生成候选记录并校验。切换事务再次确认租约、历史头、回执和子树没有变化，再发布游标及归属。重跑应幂等，迁移过程中不调用模型、工具或通知渠道。存量库不做整库清空、直接重命名或批量失效。

**回滚顺序**。先关闭新会话分流，停止新版本继续认领任务。没有 ADK 新写入的会话可撤销切换。已经写入新状态的会话由上一版兼容双引擎的程序继续服务，必要时暂停受影响的执行。部署入口必须阻止旧版单引擎进程接管混合库。只有在确认快照后的新增记录与外部操作均已妥善处理后，才可采用离线恢复。旧库快照不能撤销外部写操作。

## 7. 实施顺序与放行条件

主模块已使用 Google ADK Go v2.11.0。表中左栏是迁移前的依赖，右栏是本次采用的版本。

| 依赖 | 迁移前声明 | [ADK v2.11.0 声明](https://github.com/google/adk-go/blob/v2.11.0/go.mod#L1-L34) |
| --- | --- | --- |
| Go | 模块 1.26.0，工具链和 CI 1.26.8 | 最低 1.26.12 |
| MCP Go SDK | v1.6.1 | v1.9.1 |
| OpenAI Go v3 | v3.30.0 | v3.111.0 |
| jsonschema-go | v0.4.3 | v0.4.4 |

| 阶段 | 交付 | 通过后才进入下一步 |
| --- | --- | --- |
| P0　隔离原型 | 用官方 `Runner + llmagent + openaimodel + functiontool + mcptoolset + session/database`、本地模型模拟端点与临时 SQLite 验证原生路径。留存脱敏轨迹与差异用例 | A/B/C 两条恢复分支、混合等待、跨进程重建、重复授权、审批后崩溃和部分流中断均通过，重启后无重复输入、调用和扣费 |
| P1　工具链与解耦 | 单独更新 Go、[Go CI](../../.github/workflows/go-harness.yml)、[通用 CI](../../.github/workflows/ci.yml) 和构建环境，检查模块版本选择。仅拆开内置引擎装配与现有业务服务的直接依赖，保留原 SDK 接口 | Windows、Linux 编译，现有 Eino 回归和嵌套模块专项仍通过，SDK 自定义引擎不受影响 |
| P2　ADK 主链 | 接入正式模型、工具、MCP、会话、事件、审批和预算。迁移共享行为用例，增加故障注入 | 新旧分别通过同一批用例，对比事件、模型入参、工具顺序、费用和终态。只开内部测试入口 |
| P3　完整业务 | 前后台角色、取消与唤醒、外部 ACP、技能和记忆后台工作、权限评审、Bot、定时任务和渠道 | 进程重启、断线、租约抢占、并发取消、删除清理、分支回退及跨端审批均通过 |
| P4　小范围切换 | 先用隔离数据跑桌面与服务端，再启用少量新会话，最后迁移符合条件的存量会话 | 演练升级与回滚。对比首字延迟、每轮模型调用和费用、恢复耗时、事件及检查点体积。授权绕过、重复副作用、历史丢失任一出现立即停止扩大范围 |
| P5　移除 Eino | 确认无待处理旧执行、任务、通知及未迁移数据，保留独立旧库升级路径。清除引擎、`eino-ext`、`replace`、`third_party/eino` 和旧 CI 专项 | `go list -deps -test ./...` 及模块依赖检查无 Eino。替代性测试持续运行。Windows/Linux 全量、Race、关闭 CGO 的发行构建、Rust Bridge 和客户端验收通过 |

**代码审查标准**。每项自定义逻辑都要能对应一项产品约束或一条未被原生能力覆盖的测试。若 P0 的关键用例失败，先检查配置、公开扩展点与上游修复，在受影响的场景继续使用旧引擎。禁止通过重写工具循环、确认流程或会话系统绕过验收。

## 8. 已验证的基线与缺口

2026-12-31 在 Windows amd64、Go 1.26.8、`GOPROXY=off` 下，现有 Eino 通过 [29 个脚本行为场景](../../go-harness/internal/engine/eino/testdata/behavior-evals/README.md) 和以下 **23 项独立专项测试**。初次沙箱内运行有工具用例失败且本机 MCP 握手失败，允许本机测试端点后复跑通过。以下命令在 `go-harness/` 下执行，使用临时数据库和测试服务。

```powershell
$env:GOTOOLCHAIN = 'go1.26.8'
$env:GOPROXY = 'off'
go test -mod=readonly -count=1 -run '^TestBehaviorEval$' ./internal/engine/eino
go test -mod=readonly -count=1 -run '^Test(EinoNestedCheckpointSizeDoesNotMultiply|BatchOnlyAgentDispatchesAndMatchesStreamEvents|MCPModelDefinitionsAndOriginalNameDispatch|MCPParallelBatchReopen|NativeResumeRejectsReplacedHistoryBeforeToolDispatch|ResumeRunningWriteFailurePreservesPendingApprovals)$' ./internal/engine/eino
go test -mod=readonly -count=1 -run '^Test(ResponsesAdapterOpaqueHistorySurvivesSQLite|StreamProviderPartialResponsesNeverReplayed|ToolArgumentRecoveryRejectsWholeGroupBeforeDispatch|RoleTaskTreeRunningSubtreeStopsAfterIOJoinsAndParentContinues|NativeCompactionPersistsReplacementAndUsesSharedBudget|SteeringAppliesAtNextModelInputAndSurvivesReload|CheckpointFormatsResumeParallelToolsWithoutReplay)$' ./internal/engine/eino
go test -mod=readonly -count=1 -run '^Test(ExecutionWaitingResumePreservesIdentityAndDispatchesOnce|ExecutionResumeRejectsCheckpointInputNativeAndReceiptDrift|ExecutionFailedResumeKeepsCheckpointAndSpentBudget|ExecutionTaskWaitMixedPermissionCanResumeBeforeChild|ConversationForkAndRewindUseNativeHistory|PermissionReviewRejectsChangedScriptAtDispatch)$' ./internal/runtime
go test -mod=readonly -count=1 -run '^Test(NativeSubagentCheckpointAndApprovalResumeAfterReconstruction|CheckpointCommitIsAtomicAndRequiresCleanup|ChildLeaseClaimRollsBackAndFencesExpiredAttempt)$' ./internal/background
go test -mod=readonly -count=1 -run '^TestSDKMCPDisconnectPreservesUncertainExternalEffect$' .
```

**P0 完成后复测现有后端**。同一 Windows 环境执行 `go test -mod=readonly -p=4 -parallel=2 -timeout=75m -count=1 -json ./...`。52 个有测试的包通过，14 个包无测试。按顶层测试统计，初次运行 2,641 项通过、43 项跳过、零失败。用已有 Rust Bridge 和新编译的 Go 守护进程及 stdio 程序补跑 13 项，再构建 WSL helper 补跑 1 项，全部通过。合并去重后为 **2,655 项通过、29 项跳过、零失败**。另有 5 个子测试因 Windows 符号链接权限跳过。剩余跳过项涉及平台与权限、真实模型及外部服务、可选本地工具、旧版本探针和离线数据样本。嵌套 Eino 模块的 [4 项 CI 专项](../../.github/workflows/go-harness.yml#L60-L81) 另行运行，全部通过。

以上是更改主模块前的历史对照结果。当前分支结果单独记录，旧基线不计入新引擎的通过数。

## 9. 实装记录

### P0 原生能力与扩展

原生对照在同样的输入上出现 18 项失败。[正式测试](../../go-harness/tests/adkp0/README.md) 保留 `-Native`，默认路径使用生产代码。公开回调只补足以下语义。

- [guard](../../go-harness/internal/engine/googleadk/guard) 关联批准地址、工具来源和真实宿主回执。重复确认、未完成的外部效果或资源身份漂移会阻止再次分发。工具批准与回执仍由宿主事务提交。
- [continuation](../../go-harness/internal/engine/googleadk/continuation) 先整体核对确认和已就绪结果。ADK 在构造模型输入时会过滤含确认的消息，所以同批到达的长期任务结果经独立的原生调用送达。
- [provider](../../go-harness/internal/engine/googleadk/provider) 使用官方 OpenAI 模型与 SDK 中间件，检查 SSE 结束信号及原始工具参数的重复键。对无状态 Responses，只有模型、端点、凭据与历史匹配时才恢复供应商私有项。无用量时按账本估算，流中断后不自动重放。

### P1 至 P4 当前实现

1. Go 1.26.12、主模块依赖、CI 和独立的 18 项检查已接入。MCP SDK 支持先发 `server/discover`。并发测试要求一次共享握手，兼容旧的 `initialize`。
2. [SDK 装配](../../go-harness/builtin_engines.go) 和 [主链](../../go-harness/internal/engine/googleadk/engine.go) 调用官方 Runner、LLM Agent、OpenAI 模型、工具、会话及压缩。每次恢复验证宿主执行、历史摘要、模型路由和权限。运行中不会自动切换到另一引擎。
3. [宿主工具](../../go-harness/internal/engine/googleadk/hosttools) 继续使用已有工具策略、沙箱、密钥库与租约。技能使用官方 skilltoolset，保留客户端的技能名及快照权限。记忆、技能评审、定时任务、Bot 与渠道通过现有服务接入。审批只授权实际申请的参数及资源。工具输入和旧历史中的数字无法无损表示时拒绝执行或导入。
4. [目标工作流](../../go-harness/internal/engine/googleadk/goalflow/goalflow.go) 使用官方 workflowagent 的条件边。工具回执、预算和清单仍由宿主核验。目标未达成且有新进展时，允许 ADK 调度下一步，沿用最多三次的上限。重启恢复使用同一工作流步骤，终稿边界排除 ADK 后置控制事件。
5. [后台任务](../../go-harness/background_adk.go) 复用现有任务管理器的注册、调度、租约、预算和审批事务。具备持久角色目录的 ADK 子任务直接运行官方 Runner。三级后台角色可在等待期间交还工作槽。父角色收到已完成子任务通知后，先校验其私有历史，再将可见前缀复制到独立原生会话。复制不携带批准、私有推理或待执行操作。
6. [同步角色](../../go-harness/internal/engine/googleadk/role.go) 使用独立 Runner。当前版本的 AgentTool 内部构造内存会话并继承调用方的插件，不能直接复用父会话的审批和账本身份。同步角色可用受限读取、指定技能、图片查看和自己作用域内的任务工具。单并发下支持三级委派，按角色图、父权限、深度和根预算取交集。仅第一层可取消自己范围内的任务。不能借用根会话身份访问兄弟任务。
7. [持久归属](../../go-harness/internal/runtime/session_engines.go) 记录会话代次及每次执行的实际引擎。导入需核对会话头，支持可核验的首轮摘要、文本分块、已合并续写和完整工具调用对。无法投影的私有历史保留原归属。回退仅适用于没有新运行且双侧历史均未改变的导入。只读盘点不会认领任务。[离线转换命令](../../go-harness/cmd/deerflow-engine-migrate/main.go) 使用 SQLite Backup API 复制只读源库，按指定会话批量转换，核验归属、完整性和外键后才发布副本。支持从未继续执行的导入副本撤销。
8. [进度判断](../../go-harness/internal/progress/progress.go) 复用原有宿主规则。ADK 在 BeforeModel 回调中按模型可见顺序处理工具结果，警告只加入当次模型请求，暂停时保存重复判定摘要。后台排空时再次检查租约，已经交还的尝试不能凭旧上下文发起新操作。

### P3 多级委派和重连

[原生委派诊断](../../go-harness/tests/adkp0/native_delegation_test.go) 用同一模型脚本分别验证一层和两层 `ModeTask`。在 v2.11.0 中，一级能重建 Runner 并恢复确认。二级由中层反复调用模型，达到 8 次上限，叶工具始终未执行。该版本的 [runChat](https://github.com/google/adk-go/blob/v2.11.0/agent/llmagent/llm_agent_wrapper.go#L576-L692) 会转发待完成的委派，[runTask](https://github.com/google/adk-go/blob/v2.11.0/agent/llmagent/llm_agent_wrapper.go#L693-L745) 处理 `finish_task`。当前独立 Runner 方案保留只读约束。只有在逐级委派、原生授权地址、作用域和账本可同时恢复后才能开放嵌套写入。

[另一种原生组合](../../go-harness/tests/adkp0/longrunning_delegation_test.go)使用独立的 `ModeChat` 会话和长期运行工具，逐级交付结果。SQLite 重建后批准与拒绝均通过。已有 `continuation` 回调可在写入事件前拦截错误地址和重复回复。该测试由固定脚本提供可信的父子映射及返回值。生产环境尚需把各层原生调用、角色租约、授权路由和回执原子绑定，并验证取消、抢占和中途崩溃。继续沿用受限同步权限。

[MCP 重连测试](../../go-harness/internal/engine/googleadk/hosttools/mcp_resume_test.go) 重新构建管理器和 Runner。工具搜索选择由 ADK 会话状态保存，校验调用和来源。重连需宿主允许，授权仅供当前确认使用。原生工具集回调防止临时恢复的工具或其同组工具在批准后重新出现在模型请求中。

### P3 后台排空

[模型等待恢复](../../go-harness/internal/engine/googleadk/drain.go)只适用于宿主管理器主动排空、流式 HTTP 尚未收到响应头、所有已派发工具有完成回执且没有待批准或等待项的后台任务。沿用原有角色租约和宿主事务，检查点增加模型输入摘要。重新授权并显式恢复时，使用同一 ADK 数据库会话和新的原生调用。通过 `BeforeRun` 绑定会话，向 `Runner.Run` 传入空指针，避免重复写入提示和重放工具。核对历史、契约和模型输入后才允许再次请求，原中断请求保守计入预算。已开始的响应流、未确认的外部效果、普通取消和持久化异常不走这条路径。

### P4 桌面与旧库演练

用临时工作区、Waku 13、真实 Rust Bridge 和 Go 服务端联测。本地模型和 MCP 测试服务可重现连接失败、审批撤销和速率限制。标准流程、命令审批、用户问答、429、旧 MCP 策略和 MCP 热更新均通过。工具参数中的附件偏移和读取长度可省略。宿主在授权后、命令派发前检查文档路径，拒绝越界操作时必须先写入未执行回执。MCP 发现阶段的连接失败与已经派发但结果未知的调用分开处理。仅在原绑定的桌面授权已明确撤销、原始确认和待执行回执匹配时，才关闭对应授权及回执。

[旧库投影](../../go-harness/internal/runtime/session_import_adk.go)会识别 Eino 插入的技能和角色目录。仅去除来源为原始插入事件、角色为系统且元数据和格式均能核验的旧目录。技能需与条目摘要匹配，角色名必须合法且唯一。ADK 通过 `skilltoolset` 和工具声明提供当前可用目录。原有 MCP 工具信封只有在单个文本块无媒体、私有字段或冲突内容时才能直接转换。用户发送的同名文本原样保留。未知元数据、未配对的工具请求和不明确的轮次仍阻止导入。

### P5 仍需满足的条件

[只读盘点](../../go-harness/internal/runtime/session_migration_report.go) 对双引擎共用的任务表进行全局检查。`openManagerTasks` 包括仍有租约或状态不明确的任务，`backgroundChildLeases` 检查宿主对子会话的占用，`pendingContinuations` 检查尚无处理依据的续跑。界面已读和自动续跑分别核对。任一项非零都会阻止退役。

本轮[依赖检查](../../scripts/ci/check-adk-cutover.ps1)检测到 Eino 45 个包、Eino 扩展 3 个包、4 个模块要求以及本地替换。任务管理器、旧执行恢复、存量历史投影和部分工具接口仍依赖 Eino。需要在同步角色内暂停并跨重启恢复的委派、无安全检查点的后台排空，以及连接真实外部渠道的客户端和存量数据演练仍未达到全面替换条件。保留旧模块、补丁、数据表和对应测试。数据库盘点仅能判断特定库的状态，不能替代业务兼容验证。

实际复跑命令、适配边界和切换步骤见[验收说明](../../go-harness/tests/adkp0/rollout.md)。
