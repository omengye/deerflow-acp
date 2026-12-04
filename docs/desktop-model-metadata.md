# 桌面模型信息补全

桌面模型设置可以从 models.dev 的公开目录补全 `context_window`、
`supports_vision` 和当前适配器支持的 `reasoning_efforts`。DeerFlow 服务负责下载，桌面负责缓存、匹配和展示建议。
`supports_image_generation` 则依据内置的 Responses 官方工具支持规则补全，
不从目录的图片输出模态或通用 `tool_call` 字段推断。

## 使用

- 新建预设填写模型 ID、API 地址后，短暂停止输入会触发后台匹配。供应商端点
  和模型 ID 唯一匹配时，自动填入尚未手动编辑的字段。
- 已有预设点击“补全模型信息”，核对供应商和各字段的当前值、建议值，勾选后
  点击“填入选中字段”。所有修改先进入草稿，保存并应用后生效。
- 自定义网关或多个候选需要手动选择目录条目；可搜索供应商、模型名称和 ID。
  手动选择不会替换实际模型 ID、接口地址或密钥，也不持久化目录绑定。
- 新建预设改变模型 ID、接口地址或适配器时，撤回为旧身份自动填入的值。
  用户手动编辑或明确采用的字段始终保留。保存后按已有预设处理。
- 修改接口协议时，仅撤回尚未被用户采用的自动图片生成设置；上下文、视觉等
  字段不受影响。手动开启后切换到不兼容协议会显示配置冲突，仍可关闭开关。

## Responses 图片生成

“启用 Responses 图片生成”是启用策略，不是在线能力检测结果。内部能力依据
区分文档已确认支持、明确不适合作为对话模型和未知；不改变运行时的手动启用权。

- 规则来源为 [OpenAI 图片生成工具文档](https://developers.openai.com/api/docs/guides/tools-image-generation)，
  核验日期为 2026-11-11；规则保存在 `image_generation_capability.rs`，随代码维护。
- 仅对 OpenAI 官方端点（或其默认地址）、明确列出的对话模型 ID 和 Responses
  协议提供开启建议。模型别名、日期后缀、新模型不按前缀猜测。
- 新预设沿用有效目录、唯一准确匹配和未手动编辑的条件自动填入草稿；已有预设
  通过“填入选中字段”采用建议。显式 true/false 不会被后台补全覆盖。
- 自定义网关即使手动选择同名官方目录条目，也保持未知；可按服务商说明手动
  开启。缺少依据不会补 false 或清除现有值，规则表不作为后端模型白名单。
- Chat Completions 和当前 OpenAI 的 auto 协议不提供开启建议，也不会被自动
  改为 Responses。专用 GPT Image 模型不能作为这条链路的顶层聊天模型。
- 目录的 `modalities.output` 和 `tool_call` 不能证明托管 `image_generation`
  工具可用。文档支持也不等于当前账号有权限或额度。
- 补全不会试生成图片。连接和 Agent 能力测试不验证图片生成；真实服务需另行
  验证生成、保存重开及继续编辑。生成失败不修改开关，也不自动重放已开始的调用。
- 对话请求使用 `store: false`，后续编辑从本地会话资产恢复图片并发送为
  `input_image` 上下文；即使是同一端点，也不回传需要服务端持久化的图片调用 ID。
  图片仍保留在原文字前后的位置；跨端点不会携带其他服务商的图片调用标识。
- 官方 OpenAI 端点显式选择 `gpt-image-2.6-sunburst` 作为生图工具模型，并使用
  它支持的 `complexity: high`。这与顶层聊天模型的 `reasoning.effort` 分开设置，
  避免外层 high 被继承到不支持复杂度参数的旧图片模型。自定义网关仍使用其
  服务端图片模型默认值，不强加官方模型名称。参数依据为
  [Responses API 参考](https://developers.openai.com/api/reference/resources/responses/methods/create)。

目录仅导入 OpenAI 兼容接口明确声明的 low、medium、high、xhigh、max 档位。
已配置 `thinking_parameter=reasoning_effort` 的预设保留原档位。
目录中的 `reasoning=true` 本身不能开启思考开关。

## 离线与失败行为

桌面启动后在后台读取本地目录。首次使用时下载一份，随后按上次成功校验的时间，
每 12 小时检查一次。应用关闭期间错过的更新会在下次启动时检查。

- 打开设置、导入多个模型或重启应用都可以复用同一份缓存。缓存到期后仍可用于
  补全，断网时也可使用最后一次成功保存的模型信息。
- 服务器提供 ETag 或 Last-Modified 时，后续请求会带上校验信息。收到
  HTTP 304 时只更新校验时间，收到新目录时再解析内容并替换本地快照。
- 同一桌面进程同时只发起一次目录请求，多个首次查询共享下载结果。连接超时为
  5 秒，总请求超时为 30 秒。失败后等待 10 分钟重试。“刷新目录”可提前检查更新。
- 无缓存且下载失败时仍可手动配置模型。损坏的响应会保留上次有效缓存，
  写盘失败时仍可使用本次取得的内存快照。
- 缓存位于系统缓存目录下的 `DeerFlow Desktop/models-dev/catalog-v1.json`。
  下载目标固定为 `https://models.dev/api.json`，请求支持 gzip 压缩，解压后的
  目录上限为 20 MiB。服务使用已保存的 DeerFlow 统一代理与 `no_proxy` 规则，
  关闭统一代理时沿用服务进程的环境代理。目录请求只携带缓存校验信息，代理凭据由服务端处理。
- 自定义供应商的“获取模型”仍使用该供应商的地址与凭据，只在用户点击时发起。

## 实现与验证

下载入口位于 `go-harness/internal/desktopconfig/models_dev.go`。桌面目录缓存位于
`desktop-app/src/app/deerflow_settings/models_dev.rs`，匹配和字段
映射位于 `model_metadata_logic.rs`；独立异步状态及草稿交互位于
`model_metadata.rs`。所有目录扫描、JSON 解析、磁盘及网络操作在后台完成。
渲染只使用已经缓存的状态，候选列表分页显示。

查询结果使用独立 generation、包含协议的模型身份与编辑 revision 校验。模型切换、
编辑、删除、保存、重载和用户选择建议均可使旧结果失效；更新目录时清除旧
候选及差异，防止目录已经移除模型后仍应用旧建议。

Go 下载测试使用本地 HTTP 代理，桌面缓存测试使用内存中的目录响应。

```powershell
go -C go-harness test ./internal/desktopconfig -run TestModelsDev
cargo test --manifest-path desktop-app/Cargo.toml --locked --offline -p waku --lib app::deerflow_settings::model
```

覆盖精确端点匹配、未知网关、显式 false/0、档位过滤、身份变化回退、旧响应、
目录刷新移除模型、缓存、坏响应、超时、冷却、写盘失败和并发刷新。

2026-11-11 另使用官方 `gpt-6.1-sol` 的 Responses 服务完成真实验收：生成图片、
保存为本地资产、重新加载历史后修改图片均成功。该验收使用隔离的临时历史和
图片文件，未修改运行配置；另以 `high` 推理强度通过完整 `Client.Run` 链路
验证真实生图、资产事务提交、关闭客户端及重新加载后续改。常规测试仍使用
fixture，不自动产生生图请求。
