# Go Harness 外部 ACP Agent 委派

## 桌面配置

打开 **设置 → 高级 → 子代理与角色 → 外部 ACP 智能体**。选择 **Antigravity（agy）**，确认本机程序路径，开启后点击 **保存更改**。桌面等待当前活动任务结束，再应用新的白名单。**测试 ACP 连接** 使用已登记的程序和参数，仅进行协议握手，显示 Agent 版本及会话加载能力，不创建会话。也可以添加自定义 ACP v1 stdio Agent。每个条目使用独立、稳定的名称。

agy 预设使用 `acp` 启动参数，默认跟随当前会话的实际工作目录，包括 Git worktree。设置为独立目录时，宿主为它分配私有工作区。已有白名单省略 `workspace_mode` 时沿用独立目录；支持的值为 `session`、`isolated`。停用保留程序及参数。桌面将配置保存在 `user-data/config/acp-agents.json`；设置页启动服务和聊天按需启动都会读取该文件。

## 网络代理

在 **设置 → 常用 → 网络代理** 保存并应用的代理同时用于外部 ACP 的前台任务、后台任务和连接测试。启用后，启动的 Agent 收到 HTTP 和 HTTPS 代理变量，绕过地址作为逗号分隔的 `NO_PROXY`。SOCKS5 和 SOCKS5H 地址还传给 `ALL_PROXY`。Windows 使用大写键，Linux 等 Unix 主机同时提供小写和大写拼法。每个 Agent 的显式 `env` 覆盖相应默认值；显式 `ALL_PROXY` 也优先于继承的 HTTP/HTTPS 地址。关闭统一代理后，新启的进程只获得其显式代理设置。凭据只随子进程环境传递。

## Go CLI 配置

此能力默认关闭。宿主创建 JSON 允许列表，再用 `--acp-agents-config` 传给 `deerflow-acp-go` 或 `deerflow-acpd-go`。例如：

```json
{
  "reviewer": {
    "command": "C:\\Tools\\reviewer-acp.exe",
    "args": [],
    "description": "代码审阅 Agent",
    "env": {"REVIEWER_API_KEY": "$REVIEWER_API_KEY"},
    "timeout_seconds": 0
  }
}
```

`command` 必须是已存在的绝对文件路径。`env` 中的 `$NAME` 在启动时从宿主进程环境解析，缺失即报错。普通模型凭据不会自动继承到子进程。可执行程序由宿主选择并信任，工作目录和精简环境不提供操作系统级隔离。外层委派仍须走当前会话工具权限。

`timeout_seconds` 默认及零值均不添加任务总时限，可显式设置跨天时长。初始化和创建/加载会话使用独立的两分钟握手时限，该时限不会传递给 `session/prompt`。父任务的显式截止时间和手动取消仍生效；已有配置的正数时限不会被静默覆盖。

工具接受 `{"agent":"reviewer","prompt":"..."}`。远端 `session/new` 成功后先把 remote session ID 持久化；每次发送 `session/prompt` 前再保存未决 prompt 身份。本地状态写入失败时不发送 prompt。远端成功返回后，只有外层工具回执提交才清除未决标记。同一父会话再次调用同名 Agent 时使用已保存的 ID 进行 `session/load`；配置变化会拒绝复用旧会话，避免以变化的权限和凭据继续。删除父会话后清理私有目录。取消或超时会发送 `session/cancel`，随后终止外部进程树。

断线、超时或回执写入失败后，如果 remote prompt 的结果不明，后续调用会被阻止。嵌入式 Go SDK 提供 `PendingExternalPrompt(ctx, sessionID, agent)` 查询未决身份。核对远端会话结果后，先用现有 `ReconcileToolReceipt` 审核不明的父工具回执，再用 `AcknowledgeExternalPrompt(ctx, sessionID, agent, promptID)` 清除精确匹配的阻断标记。已成功提交的父工具回执可直接作为确认依据。stdio ACP/daemon 连接可调用 `_deerflow/external_prompt/pending`，参数为 `sessionId` 和 `agent`；确认时调用 `_deerflow/external_prompt/acknowledge`，再传 `promptId`。能力仅在配置外部 Agent 时宣告于 `initialize._meta.deerflow.externalPrompts`。这些方法不会重新发送远端 prompt。

目前外部 Agent 请求客户端 fs/terminal 时会收到不支持。连接仍在时，反向工具权限经当前会话策略和 ACP 客户端实时决定；标准 ACP 的 `session/load` 不能证明原 prompt 是否已执行，因此断线后不能通用地原位恢复该 prompt。远端终态响应若提供 `usage`，Go 校验后将其记入父预算及用量事件；没有提供时继续估算，失败且结果不明时保守结算预留额度。标准 ACP 仍不能强制远端限制模型调用数或实际 token 消耗，也不能证明其自报用量完整。外部媒体和资源链接尚未导入本地资产库；文件链接仅允许指向本次委派实际使用的工作目录。需要完整远端预算或断线续批的任务应继续使用本机 Eino 工具或原生子 Agent。

## 在桌面委派后台任务

启用 Antigravity 并应用设置后，可以在原会话输入“让 agy 在后台审查当前目录，先把任务 ID 给我”。主智能体通过 `background_agent` 提交下列参数，立即取得 DeerFlow 任务 ID；随后可以继续聊天。任务详情显示实际工作目录、最近的工具活动、等待审批或取消状态，以及最终回复。

```json
{"externalAgent":"agy","instruction":"审查本次变更并说明需要补充的测试","description":"审查本次变更"}
```

在同一聊天里用任务 ID 查询或停止执行。需要追问某个已完成任务时，将它的任务 ID 放入 `followupTaskId`，同时指定原来的 `externalAgent` 和新的 `instruction`。每次提交有独立的任务记录。跟进复用那一项任务的远端会话及工作目录。多个独立任务可在后台并行，写入代码的任务可用 `"worktree":true` 从当前 Git HEAD 创建独立 checkout。会话选择仓库子目录时，子 Agent 在新 checkout 里的对应子目录工作。需要读取当前未提交修改时，请选「跟随会话」并在原目录派单。

在「运行状态 → 子 Agent → 任务详情」中点击文件名可展开任务前后工作区的文本差异。共享目录中的其他写入也可能出现在比较中。宿主给快照、文件数及 diff 预览设置了大小上限，超限时会提示。测试记录来自 Agent 上报的执行工具事件；有退出码时以退出码判断命令结果。在途请求发生异常时，通过原任务查看最后记录及可用的远端会话 ID，核对 agy 的会话后再决定后续操作。

独立 Git worktree 的实际路径显示在任务详情中。Windows 上，数据目录过深时，DeerFlow 会在源仓库的 Git 管理目录中分配较短的路径。删除父会话时会尝试回收仍在起始提交且干净的 worktree；有改动、新提交或保留文件的 worktree 会留在磁盘上。
