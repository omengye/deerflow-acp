# DeerFlow · Go Harness

DeerFlow 是一个能在项目目录里工作的 AI 助手。你可以在 Windows 桌面端让它读取文件、搜索网页、分析数据并生成报告，也可以通过 ACP 接入编辑器，或将 Go SDK 嵌入自己的应用。

[Harness 能力亮点](#harness-能力亮点) · [工具与扩展](#工具与扩展) · [桌面版一览](#桌面版一览) · [Windows 安装](#windows-安装) · [配置与启动](#配置与启动) · [ACP 接入](docs/go-acp-portable.md) · [Go SDK](go-harness/README.md) · [从源码构建](#从源码构建) · [致谢](#致谢)

## Harness 能力亮点

桌面端、ACP 和 Go SDK 共用 Go 运行时。默认使用 [CloudWeGo Eino](https://github.com/cloudwego/eino)。可在独立数据目录通过 `--new-session-engine=adk` 试用 [Google ADK Go](https://github.com/google/adk-go)。开关只影响新会话，已有执行继续使用记录中的引擎。两条路径共用 SQLite 中的权限、工具回执和预算。切换前请阅读[双引擎验收与回退说明](go-harness/tests/adkp0/rollout.md)。

### 多 Agent 编排

- **[子 Agent](go-harness/internal/acp/background.md) 可在前台执行，也可在后台并行工作。** 每个角色可独立指定模型、工具和技能范围。后台角色有独立的会话上下文，主 Agent 通过明确的任务指令传递信息。
- **嵌套委派支持[持久化等待与自动唤醒](go-harness/internal/acp/background.md#durable-descendant-waits)。** 后台角色等待下级任务时保存进度并释放执行名额。服务重启后仍保留等待状态，依赖任务结束且没有未决操作时，父任务可从检查点继续。
- **整棵任务树共享预算。** 各级 Agent 的模型调用、工具调用和 Token 消耗计入根任务。支持按角色查看用量、结果和产物，也能单独停止某个子任务及其下级任务。

### 目标评估与执行控制

- **[目标评估](docs/deerflow-capabilities.md#goal-evaluation)结合最终回答和工具执行证据。** 用 `/goal <目标>` 设置会话目标，下一条普通消息启动任务。评估会额外调用同一模型并计入用量，结论供复核。
- **目标未达成时可自动续跑。** [`local_acp.goal_auto_continue`](config.example.yaml) 默认关闭。开启后，有明确下一步的任务最多自动续跑 3 次，沿用原有权限和预算。证据不足、需要用户决策或持续没有新进展时停止续跑。
- **执行中可查看进度、追加指令。** [运行状态面板](docs/desktop-runtime-status.md)展示主 Agent 状态、Todo 进度、子任务和等待原因。已接受的指令在主 Agent 下一次调用模型时生效，不会直接打断正在执行的工具或代替权限审批。
- **会话支持分支和回退。** 可从历史轮次派生独立会话并保留原对话，也可将当前会话回退到选定轮次。存在未决工具调用或结果不确定的回执时，运行时会限制这些操作。

### 长任务与故障恢复

| 能力 | 运行机制 |
| --- | --- |
| 自适应上下文压缩 | 根据所选模型的上下文窗口压缩早期内容，保留当前请求和最近的工具调用与结果。主 Agent 可用[任务笔记](docs/harness-reliability-20261012.md#session-task-notebook-and-history-tools)保存关键约束，也能检索压缩前的会话原文。 |
| 工具输出分段读取 | 过长的工具输出保存为会话快照，模型先查看预览，再通过 `read_tool_output` 按需读取。超过快照上限时会标明截断。 |
| 输出截断续写 | 模型服务明确报告达到输出上限时，保留已生成的文本，最多自动续写 4 次。若工具调用被截断，整组调用都会丢弃，避免用残缺的参数执行操作。 |
| 重复调用检测 | 识别反复产生相同结果的读取、搜索或失败调用，先提示 Agent 调整策略。若仍持续重复，停止本轮并标明任务未完成。 |
| [审批断点恢复](go-harness/internal/acp/executions.md#approval-and-reconnection) | 工具审批前保存检查点。断线或重启后可恢复原任务并重新请求授权，仅重连会话不会执行待审批的操作。 |
| [工具回执与异常恢复](go-harness/internal/acp/receipts.md) | 保留工具输出、错误和执行状态，供 Agent 判断如何重试或调整方案。结果不确定时保留原始证据，恢复会话不会自动重放调用。 |
| [文件版本校验](docs/harness-reliability-20261012.md#version-checked-file-writes) | 内置写入和编辑工具在修改已有文件前校验读取时的版本。文件内容已变化时拒绝覆盖，要求重新读取。 |

### 长期记忆、技能与自动化

- **[长期记忆](docs/memory-write-policy.md)区分个人偏好和项目笔记。** 桌面单用户模式下，个人资料和偏好可跨项目召回，项目笔记限定在当前工作区。支持后台提取、显式保存、来源追溯、更正和遗忘。
- **[技能自进化](go-harness/internal/acp/skill-evolution.md)从多次任务中提取经验，生成或更新技能。** 候选包通过主模型的安全审查后自动发布。进行中的任务继续使用原版本，新任务可使用更新后的版本。脚本和工具仍受执行权限约束。
- **[定时任务](docs/deerflow-capabilities.md#durable-schedules)支持单次、固定间隔和带时区的 Cron 计划。** 同一工作区的定时任务串行执行，连续失败可自动暂停。执行结果与通知状态分别记录，通知失败不会触发任务重跑。后台服务需保持运行，电脑休眠或关机时不会自动唤醒。

## 桌面版一览

> 对比两周的用户反馈，找出增长最快的问题，整理成周报。

DeerFlow 读取两份 CSV，发现“导出失败”的反馈从 15 条增至 36 条，并把排查建议写入 `反馈周报.md`。展开执行记录可以核对读写过的文件，打开右侧的[运行状态面板](docs/desktop-runtime-status.md)可以跟踪每一步的进度和子 Agent 的工作情况。

[![DeerFlow 桌面会话中展示两周反馈对比表和排查建议，右侧列出四个已完成的步骤](docs/images/desktop/workbench.jpg)](docs/images/desktop/workbench.jpg)

| 技能管理 · 复用分析步骤 | 定时任务 · 每周生成报告 |
| --- | --- |
| [![技能页按 weekly 搜索，展开用户反馈分析技能的详情](docs/images/desktop/skills.jpg)](docs/images/desktop/skills.jpg) | [![定时任务页显示下次执行时间和产品反馈周报的两次执行摘要](docs/images/desktop/schedules.jpg)](docs/images/desktop/schedules.jpg) |
| 把归类、去重和对比规则写成技能。在 **设置 → 技能** 中可以搜索、启用或停用技能，查看进化记录。 | 在对话中让 Agent 每周五生成周报。打开 **定时任务** 可以调整时间、暂停执行，或从执行历史回到对应会话。 |

以上为 Windows 桌面版实机截图，使用演示数据。点击图片可查看原图。

## Windows 安装

1. 打开 [最新正式版](https://github.com/omengye/deerflow-acp/releases/latest)，在 **Assets** 中下载 `DeerFlow-Desktop-<版本>-windows-x64-Setup.exe` 和同名的 `.sha256` 校验文件。
2. 校验后双击安装器。安装完成后，从开始菜单打开 DeerFlow Desktop，[配置模型并新建会话](#配置与启动)。

需要免安装使用时，下载 `DeerFlow-Desktop-Go-windows-x64.zip`。只通过编辑器接入时，可下载[独立 ACP 版](docs/go-acp-portable.md) `DeerFlow-ACP-Go-windows-x64.zip`。两个版本均提供对应的源码 ZIP。

安装包适用于 Windows 10/11 x64，采用未签名安装器，无需配置 Windows 证书。默认仅为当前用户安装到 `%LOCALAPPDATA%\Programs\DeerFlowDesktop`，支持开始菜单入口和卸载；运行桌面不需要安装 Go、Rust 或 Python。Git、WebView2 及可选工具按[安装说明](docs/windows-desktop-actions.md#exe-安装程序)准备。

升级前请退出桌面应用，停止该安装目录的后台服务并备份 `user-data`。覆盖安装及卸载都会保留此目录。

如需试用指定分支的构建，登录 GitHub，打开 [Build Windows Desktop](https://github.com/omengye/deerflow-acp/actions/workflows/build-desktop.yml)，从对应成功运行的 **Artifacts** 下载并解压 **DeerFlow-Windows-Installer-x64**。构建产物保留 14 天。

## 配置与启动

### 首次使用桌面版

首次启动时，桌面端使用简体中文并创建 `user-data`。升级会保留已有语言和配置。

1. 打开左下角的 **设置 → 模型设置**，选择已有模型或点击 **添加模型**。
2. 填写服务商提供的 **模型 ID**、**API 地址** 和 **API Key**。按服务商要求选择接口协议，点击 **保存更改**。内置的 `openai` 适配器支持 Chat Completions 和 Responses，模型请求使用流式传输。
3. 返回工作台，点击 **新会话**。要试用上面的周报示例，可以附上两份 CSV，再发送示例中的提问。

> **权限与费用**
>
> 全局设置、本地会话、团队会话、渠道和定时任务统一使用 **Ask**、**Auto**、**Full Access**，默认 **Auto**。常规操作直接执行，其他符合条件的操作交给[独立 AI 审核器](docs/permission-review.md)逐项判断。审核器默认继承用户配置的默认模型，可在“设置 → 工具与权限”中单独选择。桌面本地会话和具备相应权限的团队工作成员可以通过文件工具或命令读写指定绝对路径的普通工作区外文档，Auto 模式下无需另行确认。**Ask** 会询问尚未授权的操作，**Full Access** 在授权范围内免确认。已记住的相同操作可以复用授权，宿主禁止规则和团队角色限制始终生效。命令风险识别依赖规则，本机执行不提供沙箱隔离。[查看权限模式和撤销方法](integrations/agent-team/README.md#权限模式)。
>
> 记忆、子代理和技能自动维护已预配置。技能维护沿用主模型，可能产生额外费用，默认没有每日调用次数或累计 Token 额度限制。

### 网络与模型选项

需要代理时，在“设置 → 常用 → 网络代理”启用并填写代理地址，然后点击“保存更改”。统一代理用于模型、搜索和网页抓取，支持 HTTP、HTTPS、SOCKS5 及绕过地址；工具和搜索服务的独立代理优先。关闭统一代理恢复原有连接配置，详见[网络代理说明](docs/go-native-tools.md#统一网络代理)。

搜索服务密钥和 OpenCLI 浏览器依赖均为可选配置，不影响基本聊天。

<details>
<summary>Responses 协议、推理强度与图片生成</summary>

OpenAI 模型可在 **设置 → 模型设置 → 接口协议** 选择 Responses。`gpt-6.1-sol` 等要求 Responses 才能调用工具的模型应选择该协议。保留原服务地址（例如 `https://api.openai.com/v1`）和 API Key，输出上限参数使用“自动”。Responses 同样使用统一代理，已有模型的“自动”协议保留原连接方式。

`gpt-6.1-sol` 的推理强度可使用 `low`、`medium`、`high`、`xhigh`、`max`。它不支持 `none`，因此“思考模式接口”应保持未配置或声明不支持切换。

如果服务商支持 [`image_generation` 工具](https://developers.openai.com/api/docs/guides/tools-image-generation)，在 **设置 → 模型设置 → 更多参数** 中打开 **启用 Responses 图片生成**（`api: responses` 和 `models[].supports_image_generation: true`）。保存并应用后，可以在会话中生成、修改图片，在后续回合继续编辑。

图片生成默认关闭，与“支持图片输入”独立。摘要和记忆维护不会启用图片生成。“补全模型信息”仅在官方端点、明确支持的聊天模型和 Responses 协议匹配时建议开启。未知网关需要手动设置，详见[模型信息补全规则](docs/desktop-model-metadata.md)。

</details>

### 源码与独立 ACP 配置

源码开发可从 [config.example.yaml](config.example.yaml) 复制配置；示例使用 OpenAI 兼容协议及 `DASHSCOPE_API_KEY` 环境变量。`models[].provider` 和 `sandbox.provider` 使用原生名称，工具按 `name` 选择。相对技能路径以配置文件所在目录解析。

独立 ACP 包也可使用环境变量：

```powershell
$env:DEERFLOW_MODEL = 'your-model-id'
$env:DEERFLOW_MODEL_API_KEY = 'your-api-key'
$env:DEERFLOW_MODEL_BASE_URL = 'https://your-provider.example/v1'
$env:DEERFLOW_GO_DATA_DIR = 'C:/DeerFlow/go-state'
.\dist\go-acp\windows-x64\deerflow-acp.exe --runtime-dir C:/DeerFlow/go-runtime --start-daemon
```

ACP 客户端命令填写 Bridge 的绝对路径，使用相同的环境与 `--runtime-dir`，不要添加 `--start-daemon`。也可通过 `--config` 指定配置文件。完整说明见 [Go ACP 便携包](docs/go-acp-portable.md) 和 [Bridge](bridge/README.md)。

## 使用入口

桌面端和 ACP Bridge 使用 Rust。Go 运行时负责调用模型和执行工具。桌面端默认通过 ACP 连接本地后台服务，无需单独部署 HTTP 服务。

| 入口 | 用途 |
| --- | --- |
| `deerflow-desktop.exe` | 桌面会话、团队任务、定时任务、技能管理和设置，默认使用 ACP v2 Preview 连接 DeerFlow |
| `deerflow-acp.exe` | stdio Bridge，多窗口共享 Go daemon。默认与 v2 客户端协商 v2，与 v1 客户端协商 v1 |
| `deerflow-acpd.exe` | 持有 SQLite 状态的 Go daemon，使用认证本地 IPC |
| `deerflow-acp-go.exe` | 独立 stdio Agent。随包 Bridge 提供 v2 协商，Go 进程直接持有运行时 |
| `deerflow-config-go.exe` | 桌面端调用的配置工具，用于初始化、校验、保存配置和测试模型 |
| [`go-harness/`](go-harness/README.md#embed) | Go SDK，嵌入应用后可创建会话、接收流式事件、处理工具审批、恢复执行和读取产物 |
| [`integrations/agent-team/`](integrations/agent-team/README.md) | 组织本地或远程 Agent 分工协作，查看委托进度和结果 |
| [`integrations/buzz/`](integrations/buzz/README.md) | 原生 Go Buzz 适配器，使用官方 CLI 与 ACP v2 Bridge，独立 Windows ZIP 与 CI |
| `deerflow-channel-feishu` | 在 **设置 → 渠道** 配置[飞书企业自建应用](docs/channel-plugins.md#feishu)，配对后在私聊中派发、审批或停止任务。开通 `im:resource:upload` 后可接收 Agent 交付的文件和图片 |
| `deerflow-channel-wechat` | 在 **设置 → 渠道** 为[微信](docs/channel-plugins.md#desktop)选择工作目录并扫码登录，绑定后可在私聊中派发任务并接收[文件和图片](docs/channel-plugins.md#outbound-files-and-images) |

Linux 的 ACP 可执行文件省略 `.exe`。客户端启动 Bridge 或直连 stdio 程序；`--start-daemon`、`--status`、`--stop-daemon` 用于管理常驻进程。

## 工具与扩展

| 要做的事 | 可用工具与配置 |
| --- | --- |
| 处理项目文件和命令 | [原生工具](docs/go-native-tools.md)可以列目录、搜索文件、分段读取、写入和替换文本。命令执行支持[本机、PowerShell、WSL2 和 Docker](go-harness/internal/sandbox/README.md)，具体取决于宿主配置。 |
| 分析附件并交付文件 | 用 `analyze_attachment` 统计 CSV、TSV 或 XLSX 各列的缺失值数量、数值均值和总和。生成的文件可通过 `present_files` 保存为[会话产物](docs/deerflow-capabilities.md#documents-and-artifacts)，之后修改工作区文件不会改变已交付的快照。 |
| 查找网页、图片和资料 | 在 **设置 → 工具与权限 → `web_search`** 中可切换 Brave、DeepSeek 或 SearXNG，无需重启服务。SearXNG 地址必填，Key 选填。另有网页抓取和图片搜索工具。详见[搜索插件](docs/search-plugins.md)。 |
| 使用浏览器 | [`host_opencli`](docs/go-native-tools.md#opencli) 需要安装 OpenCLI 和 Node.js，浏览器命令还需要浏览器桥接。 |
| 接入外部工具 | 通过[管理 MCP 服务器](docs/go-acp-portable.md#desktop-acp-client-mcp)添加本地 stdio 或远程 Streamable HTTP、SSE 服务。Agent 可以先搜索已授权的工具目录，再[按需连接](go-harness/internal/mcp/README.md)选中的服务。一个服务离线时，其他工具仍可用。 |

在“设置 → 工具与权限”中修改全局默认值（`local_acp.permission_mode`），已有会话和任务保留当前选择。新绑定的渠道默认使用 Auto，桌面和聊天共用该渠道的审批模式。通过对话创建的定时任务默认权限最高为 Auto。渠道和定时任务的 Full Access 均需在本机明确授权。无人值守任务需要确认时暂停，打开对应任务即可处理。SDK 和 ACP 使用同一套审批模式，详见 [Go 运行时说明](go-harness/README.md)。桌面设置按配置工具和后台服务的能力显示，分别提示保存和应用状态。字段清理范围见[设置审计](docs/eino-waku-settings-audit.md)。桌面端缺少 Go daemon 时会报错，不会回退到 Python 后端。

## 数据与升级

桌面配置为 `user-data/config/config.yaml`，聊天与偏好位于 `user-data/desktop`，新建 Go 状态位于 `user-data/config/go-harness-state`，已有状态沿用 `user-data/config/runtime-data.json` 的绑定，daemon endpoint 位于 `user-data/runtime/acp-go`。启动时拒绝同时存在两份运行数据库；非活动库需先归档到运行目录之外。升级使用新的程序目录并保留现有绑定，不要直接编辑运行中的数据库。MVP 不提供运行数据备份/恢复命令；会话持久化、断点与回执核对、技能版本回滚仍保留。

桌面端每条消息最多附加 8 个非图片文件。UTF-8 文本（TXT、Markdown、CSV、TSV、JSON、YAML、LOG）单文件上限 1 MiB，合计 4 MiB。PDF、DOCX、XLSX 单文件上限 8 MiB，合计 16 MiB。提取 PDF 文本需要安装 Poppler 的 `pdftotext`，不支持 OCR。使用图片或音频输入时，请选择支持相应能力的模型。

服务保存会话私有快照。模型通过 `list_attachments` 列出附件，再用 `read_attachment` 分块读取，无法借此访问任意宿主路径。详见[文档与产物说明](docs/deerflow-capabilities.md#documents-and-artifacts)。

默认不限制任务总执行时间、前台排队时间或原生子代理的累计执行时间，`run_timeout_seconds: 0` 表示不限时，可持续处理跨天任务；上下文自动压缩仍启用。工具调用、连接握手、后台租约和退出清理保留各自的超时与失效保护；模型请求仍可取消，不额外承诺所有 Provider 均有单次请求时限。已有配置中的显式时限不被静默覆盖，可在设置中改为 0；已有持久任务保留原预算，新请求使用新策略。持续运行需要主机与服务保持可用，这不等于断电后无条件自动完成。

DeerFlow 常用设置提供本地能力就绪检查，不访问网络或消耗模型额度。模型和 OpenCLI 的实际连接能力需要另行主动验证。

技能自动维护无需单独配置。升级时会移除旧的技能进化配置，保留已安装技能和历史审计记录。技能来源和自动更新记录可在 **设置 → 技能** 中核对。历史设计和验收记录见[技能自进化方案](docs/skill-evolution-final-plan-20261109.md)和 [MVP 验收记录](docs/mvp-closure-20261011.md)。

桌面服务诊断日志位于 `user-data/logs/deerflow-acpd-<pid>-<唯一标识>.jsonl`，设置概览显示当前日志路径。日志记录启动/退出阶段和错误分类，不记录配置、模型/工具内容或原始错误文本；每次启动独立保存并轮转。独立 daemon 可通过 `--log-dir` 或 `DEERFLOW_GO_LOG_DIR` 指定目录，详见[日志说明](go-harness/internal/diagnostics/README.md)。

旧 Python LangGraph 检查点不能作为 Go 检查点恢复。旧配置、记忆、角色和提案历史按显式 Go 迁移工具处理，未完成的导入能力在实施记录中标明。旧实现及数据格式依据固定到[迁移基线](docs/eino-legacy-migration-baseline.md)，不通过启动旧运行时读取。

## 从源码构建

Windows MVP 统一交付入口支持桌面、独立 ACP 或全部包，并在归档前运行回归和包内协议检查：

```powershell
.\scripts\build-windows.ps1 -Package Desktop
# 可选：同时生成未签名的 EXE 安装包（需要 Inno Setup 6）。
.\scripts\build-windows.ps1 -Package Desktop -CreateInstaller
# -Package ACP 或 -Package All
```

正式 ZIP 和安装包要求干净、已提交的工作树；未提交开发构建使用 `-Development`，默认仅输出目录，可加 `-CreateInstaller` 生成文件名带 `development` 的本地测试安装包。GitHub Actions 的 **Build Windows MVP** 可以选择包类型，Desktop/All 自动生成未签名安装包；现有桌面和 ACP Release 工作流复用同一检查流程。当前 MVP 判断及验收边界见[发版检查记录](docs/release-readiness-20261014.md)，完整命令和产物见[Windows 构建说明](docs/windows-desktop-actions.md)。

需要 Git、Go 和 Rust。Windows 桌面还需要 MSVC、Windows SDK、CMake 与 shader 编译器，详见[桌面构建说明](docs/windows-desktop-actions.md)。项目构建和运行不使用 Python、uv 或 pip。

构建独立 ACP 包：

```powershell
.\scripts\build-go-acp-portable.ps1 -Configuration Release
```

```sh
bash ./scripts/build-go-acp-portable.sh Release dist/go-acp/linux-x64
```

构建 Windows Waku 桌面供本地开发：

```powershell
.\scripts\build-deerflow-desktop-go.ps1 -Configuration Debug
```

Waku 桌面发行构建使用 `-Configuration Release -CreateZip`，要求干净、已提交的工作树并重新编译。构建脚本将二进制与对应源码绑定到同一提交；`-SkipBuild` 不能和 `-CreateZip` 同用。每次构建使用新的输出目录，详情见[归档来源要求](docs/go-acp-portable.md#desktop-builds-and-corresponding-source)。完整的无 Python 环境验收仍按实施方案执行。

## 开发验证

当前使用 Eino 0.10 的固定提交 [`221b8559`](go-harness/third_party/eino/PATCH.md) 和 Go `1.26.12`，版本配置见 [go.mod](go-harness/go.mod)。子代理、技能管理与原生 Go 交付的范围见[实施方案](docs/eino-subagents-skill-evolution-plan.md)和[实施记录](docs/eino-subagents-skill-evolution-status.md)。桌面发行包需要单独验收。

可以先运行 [Harness 行为测试](go-harness/internal/engine/eino/testdata/behavior-evals/README.md)。它用模拟模型和工具驱动实际的 SQLite 会话、检查点和预算逻辑，覆盖审批等待中重启、工具执行中断、上下文超限和重复调用等场景，无需模型密钥。MCP 资源重建在本地模拟服务中有测试覆盖，外部 MCP 服务和桌面真实交互仍需单独验收。

```powershell
cd go-harness
# 离线验证 Harness 行为
go test ./internal/engine/eino -run '^TestBehaviorEval$' -count=1
# 全量测试与构建
go test -p 2 ./... -timeout 30m
go build ./...
```

Rust Bridge 与 Waku 的构建、协议 smoke 和 CI 入口见[桌面构建说明](docs/windows-desktop-actions.md)。桌面协议测试、真实交互测试及无 Python 环境验收分别记录。

Buzz 的配置迁移、权限策略、故障恢复与独立构建见[适配器说明](integrations/buzz/README.md)。其测试使用模拟 Buzz CLI 和本地模型 fixture；真实 relay 收发由人工验收。

## 致谢

- 感谢字节跳动开源 [DeerFlow](https://github.com/bytedance/deer-flow)。本项目的多 Agent 协作、工具调用和技能设计参考了它的实现。
- 感谢字节跳动和 CloudWeGo 社区开源 [Eino](https://github.com/cloudwego/eino)。本项目基于 Eino 构建 Go 运行时，用于接入模型、调用工具和编排 Agent。
- 感谢 [Waku](https://github.com/egoist/waku) 的作者和贡献者。DeerFlow 桌面版基于 Waku 开发，沿用了它的 GPUI 会话工作台、原生组件和主题系统。

## 许可证

DeerFlow 与 Waku 的许可证分别见 [LICENSE](LICENSE) 和 [desktop-app/LICENSE](desktop-app/LICENSE)。Waku fork 的分发要求见 [FORK.md](desktop-app/FORK.md)，分发桌面二进制时附上对应源码与许可证。
