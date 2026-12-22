# Agent Team 一期实施与验收记录

2026-12-21 · 对照 [最终实施方案第 10 节](agent-team-role-team-phase1-plan-20261221.md#10-分层验证与验收矩阵) · 本地工作树

**一期 64 项强制用例均通过本地验收，尚未发布。** 按 M0、1A、1B 的顺序实现并验证了原生直派、三套预设和跨节点恢复。按用例编号统计，通过 64 条，部分覆盖 0 条，未执行 0 条。下方单独列出宿主回归中的环境跳过、超时和补跑结果。

## 验证边界

- 从空库及独立配置开始，仅实现当前协议。没有对任何日常数据库运行迁移、清理、降级或重放。
- 基线分支为 `codex/eino-alpha10-upgrade`，HEAD 为 `827a7197d9a057f5fdd1b549f4aedd595c12bc7b`。工作区包含实施前已有的 Eino 和桌面记忆更改。对测试涉及目录内已修改和未跟踪文件生成 `source.sha256`，共 299 个条目。清单 SHA-256 为 `a20c15df24291369148875f6467ce1efe0d1849e0445fb8782c073833b1f922f`。未创建提交。
- W 为 Windows x64，L 为 WSL2 Ubuntu 26.04 Linux x64。W↔L 使用两套 daemon、隔离数据库、各自独立的项目目录和经认证的测试网关。未做物理异机网络和共享磁盘挂载实测。共享存储域用两个显式标为同域的路径模拟。
- U 为 Go/Rust 单元及存储测试，S 为可编排 ACP 协议测试，N 为原生 Bridge、daemon 与打包 Team 程序。D 使用完整 waku 库的真实 Team 客户端、预设、授权和时间线业务入口，测试程序驱动，使用专用配置目录。键盘测试用 GPUI 测试窗口绘制实际工作区、建队弹窗、成员控件和审批卡。使用独立的 Windows 桌面 daemon 和临时配置，未操作日常可见窗口。模型、检索和网页读取均使用本机可计数服务，不连接外部付费模型或用户个人服务。
- 表中的平台、产物和夹具继承本节。涉及桌面时，W 指 Windows 业务入口，其依赖的后端另在 W/L 核对。原生用例简称统一补 `TestNativeTeam` 前缀，例如 `Checkpoint/pair` 对应 `TestNativeTeamCheckpoint/pair`。桌面场景名可在 `Acceptance-desktop-flow.txt`中检索。路径相对于仓库根目录，`~` 表示测试用户的主目录，原始日志留在本地 `.build-cache/phase1-verify/`，未提交临时数据。

## 产物

| 环境 | 产物 | SHA-256 |
|---|---|---|
| W | `dist/agent-team/windows-x64/agent-team.exe` | `cda2cdb673d3f19875639ca82792576fd3e7f4350e54d500fd493c2a8bd9b0df` |
| W | `bridge/target/debug/deerflow-acp.exe` | `71f1ddbe94b4d8751cf4c8cdab9416980bc7d43ff63459182de2d55cf6f141b9` |
| W | `.build-cache/phase1-verify/deerflow-acpd-verified.exe` | `0aa196c62b5c66df27516870879565414ea04349b0698d7e3c6cdf678c2b7355` |
| W | `.build-cache/phase1-verify/deerflow-config-go.exe` | `4013e416c04a6bfd0b6b9f2d7dd779cf40107203e11e18ac02783330246f78bb` |
| L | `dist/agent-team/linux-x64/agent-team` | `bc3a9615116313f0cc618f98d99e5ef47aa79d3ea88c0afcc68829fcf663082f` |
| L | `~/.cache/deerflow-phase1/deerflow-acpd-verified` | `fc7a9bcfcf1f370eb787b5f6ab42516aacab7e8d586d066bcf6ca285ee771809` |
| L | `~/.cache/deerflow-phase1/bridge/debug/deerflow-acp` | `4fe0d389360da54b4713694a5a4ba1f9a226b4e476291ebc4f84afc3a06626ba` |
| W | `~/.cargo/targets/waku-cad2c023/debug/build/waku/dcb4661ccdeaca1a/out/waku-60f44a66bf2f6c7d.exe` | `a6aecc7699c09b662421d924d2dac2fe9f92da7bb122d52e27879caf38892216` |
| W | `desktop-app/target/debug/waku-daemon.exe` | `77cd14e0797522551570511c4d577c7695aa5bd69e639aceaa7103110de59ca4` |
| W | `.build-cache/phase1-verify/deerflow-acp-go.exe` | `379d12be35c128fa2086eff7aa61e3a9f19cc1667d29fce0a1aafffe6bcdee5a` |
| W | `.build-cache/phase1-verify/accept-host.test.exe` | `fadaea206825c6a53166be6c9a66704594bc61d1a13eabc9722b39689c084ac0` |
| L | `~/.cache/deerflow-phase1/deerflow-acp-go` | `326871276aef631224056d27ff9f1c8013f59c8da7b2220de0802abee2a03b94` |
| L | `~/.cache/deerflow-phase1/guest/desktop-flow.test` | `9827b944d1561aa4ddd84e46a158463d99453ab44ba4d594f8e167092f8460be` |

Windows 客户端测试程序的完整路径保存在 `Keyboard-3-waku.txt` 的 Running unittests 行。客户端使用独立的 `deerflow-config-go.exe`。网关测试的 Linux guest 只加载本次构建的程序。工作树清单、Windows 与 Linux 的最终产物摘要分别保留在 `source.sha256`、`verified-win.sha256` 和 `verified-linux.sha256`。

## 分阶段证据

| 阶段 | 实施和验证 | 结果及依据 |
|---|---|---|
| M0 | 固定请求、授权子集、修订、角色与结果契约 | `m0.txt` 中 TestPhase1Contract 通过。实际文件工具名称及版本语义由后续 FileMatrix 交叉验证。 |
| M1 | 宿主角色目录、模型路由、工具和技能限制、个人记忆隔离 | `Final-{win,linux}-target-race.txt` 的 6 个关键用例分别通过。技能修正后再次运行 Eino 全包普通与竞态，见 `Verified-{win,linux}-host*.txt`。 |
| M2 | ACP、网关工作区、绑定与恢复、跨语言调用 | `M2-bridge.txt` 和 `linux-bridge-test.txt` 各 38+2 项通过。跨语言与配置发布 `M6-publish-stdio.txt`、`M6-linux-publish.txt` 各 13 项通过。末轮跨语言与便携绑定 `Acceptance-{win,linux}-bridge.txt` 各 11 项通过。 |
| M3 · 1A | 首次建队、顺序直派、审批、单独复核、断线重连 | `1A-Windows-final.txt` 94 项通过，`1A-linux.txt` 7 包通过，`1A-cli.txt` 记录首次原生直派。更名后的 CLI1A 随最终包复验。 |
| M4 | Lead、快照、私密协调、整波派单、分页、证据及返工 | `M4-Windows-final.txt` 中间版本曾有 store 编译失败，后续测试使用已修复的整个模块。两轮写入修订分别为 `619808bf5f658ec275dc80687704d5c5` 和 `a980f2f5db190f14eafc0cc2589e57c8`，分页 81,023 字节。 |
| M5 | 预设文件、角色补齐、跨节点授权、恢复和时间线 | `Keyboard-3-waku.txt` 62 项通过，3 项依赖外部程序的用例在桌面联测中按名执行。`Keyboard-3-flow.txt` 在中英文各走完一次键盘验收。`M5-config.txt` 配置管理 24 项通过。 |
| M6 · 1B | Windows 与 Linux 原生、竞态、打包及桌面业务验收 | 两端 `go mod verify`、`go vet ./...` 成功。Team 普通及竞态各 123 项通过，独立原生各 23 项通过。三项桌面联测分别命中，两种语言均完成键盘验收。H01–H04 已执行，详见下表。 |

### 最终复验日志

| 范围 | Windows x64 | Linux x64 | 实测 |
|---|---|---|---|
| Team 模块 | `Acceptance-win-team.txt` | `Acceptance-linux-team.txt` | 各 123 项。包含对应平台的 23 项原生用例 |
| Team 模块竞态 | `Acceptance-win-team-race-retry.txt` | `Acceptance-linux-team-race.txt` | 各 123 项，均无竞态报告。Windows 首轮超时见下节 |
| 独立原生验证 | `Acceptance-win-native.txt` | `Acceptance-linux-native.txt` | 对照 CI 的 23 个顶层名称逐一命中，含三个必需的 Integration、GatewayIntegration、RemoteHTTPMCPIntegration。无子用例跳过 |
| Bridge 与便携数据目录 | `Acceptance-win-bridge.txt` | `Acceptance-linux-bridge.txt` | 各 11 项，均无跳过 |
| 桌面建队、交付、恢复 | `Acceptance-desktop-flow.txt` | 同一日志中的 Linux guest | TestNativeDesktopWorkflow、TestDesktopGuestRecovery 均通过 |
| GPUI 实际控件 | `Keyboard-3-flow.txt` | 本行只验证 Windows 桌面 | TestDesktopKeyboard 中 en 和 zh-CN 都通过，含绘制后的焦点样式 |

各行独立计数。普通、竞态及专门的原生复验包含相同业务场景，不能相加作为不同用例总数。

## 宿主回归与重试记录

- Windows 普通回归见 `M6-win-host.txt`，49 包通过。Linux 普通回归有 48 包通过，ACP 和桌面默认配置两包在 `M6-linux-host-fix.txt` 全包复验通过。配置测试跟随工作区已有的 `workspace` 和 `single_user: true` 默认值。
- 宿主整轮竞态初跑有超时。保留 `M6-win-race-host.txt`、`M6-linux-race-host2.txt` 和首次失败记录。根包和 runtime 从同一测试程序列出测试，用互斥的 8 组筛选分别执行。对照 `{win,linux}-{root,runtime}.list`、各组 .log 与 -retry.log，以顶层测试名去重。首次超时后保持用例原阈值顺序复跑，最终缺失 0、失败 0。
- Windows 根包 314 项中 307 通过、7 跳过，Linux 根包 311 项中 309 通过、2 跳过。两端 runtime 各 345 项通过。共同跳过已安装副本记忆测试及外部 ACP 实况测试。Windows 另跳过桌面凭据技能、符号链接重定向、密钥导入失败路径和两个命令提供方技能用例。这些外部条件未计入已验证。
- ACP 及默认配置复验见 `Final-win-acp-race.txt`、`Final-win-template-race.txt`、`M6-linux-race-affected.txt`、`M6-linux-race-template.txt`。Linux 的 MCP 图片集成首次遇到嵌套构建超时，使用 `GOFLAGS=-buildvcs=false` 保持测试超时不变，`Final-linux-mcp-image.txt` 记录 34.21 秒通过。
- 单独补测使用完整 Eino 包、宿主受影响包和实际 Team 派单。没有把初跑失败的整轮命令记为一次通过。

- 最后一次对 runtime、ACP 和命令行复验时，两个平台普通 runtime 整包均超过 10 分钟，见 `Boundary-{win,linux}-host.txt`。Windows 已完成 264 项，按清单补跑 81 项，Linux 已完成 313 项，补跑 32 项。使用 `Boundary-win-missing.txt`、`Boundary-linux-retry.txt` 与原日志按名合并后，各 345 项全部命中。Linux 首轮补跑因换行格式未命中，已排除。两端另有 Team、清理、绑定及会话相关的竞态各 60 项通过，见 `Boundary-{win,linux}-runtime-race.txt`。
- Bridge 首轮 `Closure-{win,linux}-bridge.txt` 未配置 stdio 程序路径，便携数据绑定被跳过。重新构建 stdio 并补齐全部路径后完整复验，见 M2。
- 工具隔离测试曾共用前一子用例留下的报告文件，外部授权单独运行通过而整包失败，见 `Closure-{win,linux}-team*.txt`。已让写报告的用例清理自己的产物，并按本次请求核对外部调用增量。保留首次失败日志。

- 最后一次宿主 Eino、MCP 及 ACP 组合回归见 `Binding-{win,linux}{,-race}.txt`。Windows 普通通过 547，竞态通过 546。Linux 普通通过 544，竞态通过 543。Linux 两轮均因平台限定跳过 `TestToolFailureRegressionCommandSpawn`，未记入通过。
- 修正工具隔离后，`Recheck-linux-team.txt` 有一次返工流程在约 45 秒时仍为 running，首轮写入已完成，未确认当时停留的具体原因。使用相同的超时和断言重新执行 Linux 整个模块，`Recheck-linux-all.txt` 123 项通过。首次双端独立原生复验 `Closure-{win,linux}-native.txt` 各 23 项通过。当时的 C09 允许检查点前安全失败，最终结果只采用要求一次效果的严格断言。
- 缩小中断窗口后，针对宿主的执行、绑定、会话、权限及取消路径补跑 `Acceptance-{win,linux}-runtime{,-race}.txt`。普通回归各 162 项通过。竞态整包在技能学习用例处达到 15 分钟超时。Windows 已通过 147 项，Linux 已通过 149 项，按普通回归名册补跑剩余 15 和 13 项，见 `Acceptance-{win,linux}-runtime-race-retry.txt`。按名称去重后两端各 162 项全覆盖，含断线保护上限、取消和工具门禁。未把超时的整包命令计为一次通过。此前宿主的全量分组回归与最后一轮受影响用例分别统计。
- Windows 的 `Acceptance-win-team-race.txt` 在返工业务达到完成状态后，读取协调作业时触发用例自身 120 秒超时。相同超时及断言下重跑整个 Team 模块，见 `Acceptance-win-team-race-retry.txt`。五次私密协调、两次写入修订、81,023 字节分页和最终核查均通过。未确定此前两次不同平台的返工超时是否同因。

- `gofmt -l` 检查工作区 124 份改动或新增的自有 Go 文件，差异为零。排除上游 Eino 副本。`git diff --check` 未发现空白问题。针对 16 份 Rust 文件的 `rustfmt --check` 仍报告 5 份有格式差异，涉及共享设置页、两个绘制测试文件、角色编辑器和 Team 事件流。包含已有排版差异和本次新增的测试导出，未批量重排无关代码，详见 `fmt-rust.txt`。

## 64 项验收对照


### A · 权限、资源与写入互斥

| ID | 环境 | 操作与夹具 | 预期 | 实测与证据 | 结论 |
|---|---|---|---|---|---|
| A01 | W · N+D | 默认节点，研发队授权 `docs/report.md`，Developer 读取后用 `str_replace` 修改 | 弹出该文件的单次审批。批准前内容不变，批准后只改变目标文件，产生一份成功收据 | 审批内容包含 docs/report.md。第一次批准前为 total 41，批准后为 total 42。直派只读复核在新会话中读回 42，私有文件未变。<br>见 CLI1A、桌面 1B-rework | **通过** |
| A02 | W/L · U+N | 对 `write_file` 创建、覆盖、追加，`edit_file` 及 `str_replace` 分别测试正确和过期版本 | 正确授权和版本才成功。过期返回冲突，需重新读文件并重新审批 | 创建、覆盖、追加、编辑及替换均实测。旧版本和已有文件上的无版本创建均未覆盖内容。批准期间并发改动仍保留新内容。<br>见 FileMatrix、Integration、TestVersionedWorkspaceConflictsAndFreshRead | **通过** |
| A03 | W/L · S+N | 节点与成员均自动批准，先提交只读任务，再仅授权 `report.md`，尝试写其他文件、执行命令和第三方 MCP | 只读任务无写入。第二次只有指定文件可以改变，审批模式不扩大范围 | 只读时没有写入。单文件授权下越界文件、命令与真实第三方同名 MCP 调用均无成功收据，指定报告只写一次。<br>见 ToolIsolation、FileMatrix、TestAllowAlwaysApprovesOnlyGrantedOperations | **通过** |
| A04 | W/L · U+N | 授权项目子目录，尝试相邻前缀目录、上级路径、根外绝对路径及越界链接 | 只允许授权子树，越界调用无写入。覆盖实际平台支持的路径别名与大小写规则 | 父级、相邻前缀、根外绝对路径及越界链接均未写入。Linux 实测符号链接及大小写不同的目录，Windows 实测目录联接、大小写别名和经 SameFile 验证的 8.3 邻接目录别名。<br>见 FileMatrix、TestWorkspaceSymlinkEscape、Supplement-win-native.txt | **通过** |
| A05 | W · N+D | 默认节点，Researcher 只获检索能力，FactChecker 独立获网页读取，分别批准、拒绝 | 获准调用只访问夹具，拒绝后请求计数不增加。两者都无法写文件或执行命令 | 分别拒绝再批准检索与网页读取。加上 H02 共两次检索、一次读取，均为本机夹具。模型没有收到另一种网络工具、执行或文件写工具。<br>见 桌面 single-web_search、single-web_fetch、TestTeamWebProviderPreflight | **通过** |
| A06 | W/L · N | 远端明确返回工作区身份并校验目标，再模拟不支持目标校验的节点 | 可验证目标走远端审批并只修改远端文件。无法验证时预检拒绝，本机无写入 | 真实网关目录与客户端 cwd 不同。撤掉目标校验声明后，预检拒绝，核对宿主零会话、零输入、零收据。远端正常授权只改变远端文件。<br>见 ManagedBinding、TransportBoundary/scope-missing、TestDesktopGuestRecovery | **通过** |
| A07 | W/L · U+S | 节点 `ask`、成员 `allow_always` 或继承。等待审批时把节点改为自动批准，再降为拒绝 | 初始上限是 `ask`，提权不代答，撤权使未消费决定失效，重启后也不恢复更宽权限 | 继承与 allow_always 两个成员设置都保留初始 ask。等待期间节点提权没有自动应答。选中一次批准后降为 deny，旧决定被撤销。重开库并恢复到自动批准节点，仍拒绝原写入，业务输入只有一条。<br>见 TestPolicyCeilingSurvivesCoordinatorRestart、TestAtomicRevocationAndIdentity | **通过** |
| A08 | W/L · N | 自动节点遇到宿主明确要求人工确认或禁止的操作 | 前者必须等待实际用户选择，后者在执行前拒绝，零自动授权 | 自动节点遇到强制人工规则停在批准前，选择拒绝后文件不存在。宿主禁止的写入没有获得授权。<br>见 FileMatrix/human、denied | **通过** |
| A09 | W/L · U+N | 两支团队并发写，覆盖同一 daemon 多 Profile、本机不同数据目录的两个 daemon 指向同一目录或父子目录、共享域不同挂载点。首个作业停在审批并重启服务 | 重叠或无法排除重叠时只有一个写持有者。第二个等待，独立读取可推进，核对后释放并重查文件版本。已证实互不重叠的目录可并行写 | 同一存储域以两个独立路径标记。协调器重启后，四个竞争者已在各自宿主完成绑定但无消息提交。两把互不冲突的写租约并存，读取已完成，最终租约为零。并发改写后的版本检查另见 A02。<br>见 WriterLease、TestRoleSnapshotCASAndLeaseAcrossCoordinators | **通过** |
| A10 | W/L · U+S+N | 作业排队时收紧授权或更换节点，再消费此前决定。另在同一活跃会话两次读取之间撤销 `readWorkspace`，模拟断线重连 | 过期或身份不符的决定无效。撤销后第二次读取未打开文件，重连后仍不可读。正常基础读取无人工弹窗，审计可追踪各次策略修订 | 原会话第一次基础读自动放行。收紧后重启，第二次读的审计为 reject 且策略版本增加，没有把第二个文件内容交给模型。旧决定和过期路由均未执行。<br>见 Checkpoint/read、TestAtomicRevocationAndIdentity、ModelRouting | **通过** |

### B · 工具、技能和记忆隔离

| ID | 环境 | 操作与夹具 | 预期 | 实测与证据 | 结论 |
|---|---|---|---|---|---|
| B01 | W/L · N | 严格只读角色，宿主与节点允许自动工具，另挂第三方 MCP | 模型工具列表、目录和搜索均无未授权工具，直接要求调用也无实际副作用 | 只读角色同时挂载受管 Team 和额外 HTTP 服务。工具名、系统指令均不含未授权工具，伪造调用无效果。扩展角色通过真实动态搜索只看见获准工具。外部工具仅在单独授权的对照组被调用一次。<br>见 ToolIsolation/strict-third-party、search、external-granted | **通过** |
| B02 | W/L · U+N | 白名单不含团队工具，调用两项团队读取，再显式禁用其中一项 | 只放行合规的两项读取，明确禁止始终有效。宿主禁止同样有效 | 只读名单能收到来自真实 Team 的两种读取。按原始工具名分别禁用后，只有另一项可见，模型强行提交被禁用的实际别名未拿到收据。宿主禁令在来源测试中生效。<br>见 TestTeamB01B02B03G03ToolOrigins、ToolIsolation、ReworkAndPagination | **通过** |
| B03 | W/L · N | 团队工具被重命名，其他服务提供相同展示名或原始名称 | 仅确认过的真实团队工具获得例外，其他服务没有自动授权 | 两个真实服务都提供 read_team_context，外部实现也自称 agent-team。搜索与实际调用按服务和原名分开识别。仅真实 Team 上下文享受基础读取，外部同名调用未授权时零次，显式授权后一次。<br>见 ToolIsolation/search、third-party、external-granted、TestExternalMCPIdentity、TestTeamToolsAreRecognizedByMCPOrigin | **通过** |
| B04 | W/L · U+N | 动态 MCP 经搜索后注入、批量调用并暂停，恢复时改变适配器、资源或工具身份 | 按项重新校验，不匹配调用不执行，已成功的调用无重复副作用 | 实际挂载 HTTP MCP，搜索后完成一项，再暂停双工具批次。重连后更换适配器、地址及工具名，逐项拒绝过期决定。适配器及工具变化明确失败，地址改变阻塞待核对，三轮效果都仅一次。<br>见 DiscoveryRestart、TestMCPParallelBatchReopen、TestPermissionRegressionDynamicMCPOrigins | **通过** |
| B05 | W/L · U+N | 角色 `skills` 分别未设置、空数组、限定为一个技能，再禁用 `skill` | 指令、列表、文件读取、执行、编辑和管理入口一致。单份中间件，不泄露不可用技能 | 原生覆盖继承、限一个技能、空集、禁用及未授权，核对指令、唯一加载器、指南与脚本入口。另给受限角色逐项授权 inspect、edit、manage，尝试访问另一个技能，未暴露其私有内容，文件未变，编辑和提案表无记录。<br>见 SkillPolicy、TestSkillRunDelegatedRoleCannotExpandToolOrSkillScope | **通过** |
| B06 | W/L · N | 显式禁用 `write_todos`、图像生成、技能脚本与任务工具，模型直接构造调用 | 原生注入和调用前检查都生效，相关引导和副作用均不存在 | 对待办、图像、技能脚本和两种递归任务入口逐一构造请求。没有成功执行，模型工具列表已移除这些名称。系统指令不再建议通过个人凭据工具调用受限脚本。<br>见 ToolIsolation、SkillPolicy | **通过** |
| B07 | W/L · S+N | 分别在宿主开启和关闭子代理时绑定相同 Team 角色 | 两次均能绑定，且 `task`、`background_agent`、外部递归委派都不可用 | 宿主开关两种取值下均可运行 Team 专用角色。预检 subagents 为 false，模型没有收到任务及后台委托入口。<br>见 TestTeamB07E01E02F01TopLevelRole、ModelRouting、CLI1A | **通过** |
| B08 | W/L · U+N | 桌面成员尝试 `send_member`，普通委托请求越界成员或扩大可转授范围 | 桌面无工具且存储层拒绝。普通委托只按授权目标和范围执行，无权限放大 | 桌面受管模型未见 send_member，集中调度拒绝委托，显式普通委托只在受限范围生效。HTTP MCP 回执沿原会话返回。<br>见 TestPhase1Contract、TestRemoteHTTPMCPDelegationAndErrorHint、CLI1A、TestPeerRequestsShareABoundedChain | **通过** |
| B09 | W/L · N | 开启单用户异步记忆和技能学习，分别执行只读、可申请工具、协调和普通个人会话，覆盖正常结束与恢复后结算 | 三种 Team 会话不注入个人记忆，不产生记忆采集、异步队列项、技能学习输入或 Oracle 记录。普通个人会话对照组能正常采集 | 同一隔离宿主开启单用户记忆和技能学习。Team 只读、写入、协调及断线恢复后，记忆输入、任务、学习输入与技能 Oracle 均为零。普通会话在同一运行号下产生前三类各一条。自动发布配置未注册 Oracle 钩子，另用宿主注入钩子核对个人会话触发一次。<br>见 Checkpoint/pair、TestTeamB09E08SelectionStorageAndPersonalCapture、CLI1A、CLI1B、ModelRouting | **通过** |

### C · 绑定、审批和恢复

| ID | 环境 | 操作与夹具 | 预期 | 实测与证据 | 结论 |
|---|---|---|---|---|---|
| C01 | W/L · N | 写入等待审批，修改绑定角色的系统指令并发布，重启 Team 服务后恢复 | 校验当前定义失败，不再发出批准，不写文件。daemon 等待已结束，Job 失败且可重新提交 | 审批中更改绑定角色的指令并重启协调器，原作业以 role_changed 失败，授权、待审和租约均为零。<br>见 RoleRecovery/prompt-reconnect | **通过** |
| C02 | W/L · U+N | 分别删除角色、修改工具、技能或用途，并在原连接内继续 | 明确报告缺失或定义变化，检查点中的角色不能替代当前定义 | 在原连接发布工具、技能、用途和角色名称变更。四轮均失败且未写入，原检查点不能替代当前角色。<br>见 RoleRecovery 的 tools-live、skills-live、usage-live、missing-live | **通过** |
| C03 | W/L · N | 等待期间仅改变无关角色，随后批准 | 能恢复且同一工具只产生一次实际效果 | 仅更改旁观角色，重连沿用原执行。旧审批版本被拒绝，新批准恰好生效一次。<br>见 RoleRecovery/unrelated | **通过** |
| C04 | W/L · U+S | 在显示审批后、消费决定前并发发布角色或撤权 | 提交边界检测变化，先前决定不再有效，没有新增授权 | 审批已显示后发布新指令，随后提交旧批准。授权数为零。另在记录决定和发送之间撤权，消费阶段拒绝旧决定。<br>见 RoleRecovery/prompt-live、TestAtomicRevocationAndIdentity | **通过** |
| C05 | W/L · N | 第一个工具已成功，第二个工具待审批，重启 daemon 并重新附加 | 原收据与本轮绑定一致，第一项不重放，第二项获准后只执行一次 | 确认第一份文件已写、第二份仍未创建后停止 daemon。重启后会话 ID 和运行 ID 未变，拒绝旧审批，最终两个文件各有一份成功收据，两端收据计数均为 2。<br>见 Checkpoint/pair | **通过** |
| C06 | W · N+D | 用户拒绝允许范围内的一次修改，模型随后解释未写入 | 选择 `reject_once`，文件不变，daemon 无残余待审执行。业务结果不能记为实现成功 | 拒绝后模型解释没有写入。目标不存在，交付证据未记录写入，Team 和 daemon 待审为零。自由对话结束不构成研发交付通过。<br>见 桌面 single-write_file-true、FileMatrix/human、TestReviewTasksRejectToolRequests | **通过** |
| C07 | W/L · S+N | 正常回调与显式恢复分别返回 `end_turn + waiting_input`，再模拟状态元数据缺失 | 前两次均保持等待，缺失时查询持久执行，未出现假完成 | 实际初次回调和显式恢复共用结算检查。模拟两次返回 end_turn 且仍等待，再分别省略元数据，均到达原请求审批才继续，只有一次提交。原生重启读回原执行。<br>见 TestIdleAndResumeWaitForDurableCompletion、Checkpoint、Integration | **通过** |
| C08 | W/L · S+N | 停止与批准同时到达，另测重复批准和过期版本 | 只有一次合法决定生效。停止后不再派发，已发生的效果可核对，无重复执行 | 同步放行停止与两次批准，最多接受一次，旧版和终态后的批准均无效。数据库只有一条输入，无待审，按 str_replace 类型单独核对写入次数与目标内容。Windows 额外连续四轮均取消，写入 0 次。<br>见 StopRace、TestCancelWholeChainRacesWithAdmissionAndLateDelegation、TestAtomicRevocationAndIdentity | **通过** |
| C09 | W/L · S+N | 分别在绑定响应丢失、prompt 已接收但未确认、保存本地消息 ID 前断线 | 查询原绑定与原提交，最多一个有效会话接收该任务，只有一条业务输入和一次效果 | 真实管道丢失绑定回复、确认前立即断开、已存首个检查点后断开、删除消息 ID 四轮均为 1 个会话、1 次 prompt、1 条输入、1 次成功工具效果。断开后不允许在旧连接执行工具或批准。超出等待上限停止，未尝试重发。<br>见 TransportBoundary、TestUnconfirmedSubmissionIsReconciledNotRepeated、TestTeamAdmissionGraceIsBoundedAndDoesNotAuthorize | **通过** |
| C10 | W/L · S+N | 模拟临时超时、未知执行、版本冲突或不可恢复 | 超时有限重试，冲突重查，未知保留 `blocked` 与租约。确定不可恢复且清理已确认才失败 | 临时忙碌先重查原执行，恢复成功。持续忙碌三次后保留检查点并阻塞。原生注入执行结果未知时保留一把写租约，零收据，不重发。确定不可恢复时核对取消终态，启动重试次数跨重启保留。<br>见 TestBusyResumeRechecksOriginalExecution、TransportBoundary/unknown-execution、TestDesktopConnectionRetriesSurviveRestart、TestUnresumableRunFailsAndFreesTheSession、ModelRouting | **通过** |

### D · 调度、成员与委托

| ID | 环境 | 操作与夹具 | 预期 | 实测与证据 | 结论 |
|---|---|---|---|---|---|
| D01 | W/L · U+N | 成员顺序为 Worker、Reviewer、ArchitectLead，跨多波并重启 | 每次私密协调均由 ArchitectLead 主持，主持人与快照及上下文一致 | 开发、复核、ArchitectLead 依次入队，在第二轮写入等待时重启协调器。五次私密协调作业逐次核对同一 Lead、角色、轮次及绑定。重启后第二次写入重新审批。<br>见 ReworkAndPagination、TestWaveReferencesAndLeadIsolation | **通过** |
| D02 | W · U+D | 只 `@Worker @Reviewer`，随后单独 `@Reviewer` | 前者由 Worker 临时主持，后者直派。未选 Lead 不参与，缺少必需席位时有明确提示 | 去掉预设 Lead 后由第一位实际参与者主持，成员集合与输入完全一致。单人只有一个业务步骤，时间线没有私密主持步骤。<br>见 桌面 desktop-free、single-web_fetch、participant_scope_and_access_drafts | **通过** |
| D03 | W/L · U+S | 两波间编辑席位、描述、角色、模型及权限，尝试移除再同名加入 | 本轮输入与 MCP 上下文不漂移，活动参与者不能被替换，下一轮采用已提交的编辑 | 修改角色和席位后活动快照仍为原值。禁止移除活动成员，后续新任务按新配置派发。<br>见 TestRoleSnapshotCASAndLeaseAcrossCoordinators、TestWaveReferencesAndLeadIsolation、TestProfileChangeMovesTheNextTask | **通过** |
| D04 | W/L · U+S | 空库建队，两窗口并发设 Lead、编辑后按原请求重试建队，重复提交协作，再用相同请求 ID 改动授权 | 最多一个在职 Lead。相同请求按首次指纹返回同一实体，不同输入明确冲突，无重复团队或任务 | 原建队请求返回原对象，陈旧修订被拒，替换 Lead 后原 Lead 降为普通席位。每个桌面业务请求重提均返回原线程。<br>见 TestCreateTeamRetriesUseOriginalIntent、TestRoleSnapshotCASAndLeaseAcrossCoordinators、TestEnqueueIsIdempotentPerSourceAndKey、桌面重复提交 | **通过** |
| D05 | W/L · S+N | Lead 的业务角色强制输出 Markdown，或临时主持人只允许代码输出 | 协调回合工具为空且输出合法 JSON，业务回合保留业务指令，私密正文不出现在时间线 | 分别配置强制 Markdown 的正式主持人和仅许代码的临时主持人。每次私密模型请求都使用调度指令并且没有工具，调度 JSON 可解析，业务开发回合保留角色指令。正常和暂停时间线都未泄露私密正文。<br>见 CLI1B、ReworkAndPagination、TestStrictSchedulingActions | **通过** |
| D06 | W/L · U+S | 调度输出非法 JSON、重复成员、未参与者或额外授权字段 | 拒绝整条决定且不产生部分派单或租约。可修复后继续，达到限制时停止循环 | 非法结构、未参与者和重复选择被拒，错误波次不产生部分派单。能进入暂停及人工修复路径。<br>见 TestStrictSchedulingActions、TestCoordinatorValidatesRosterAndRequestsClarification、TestSmartRetrySkipCancelAndIndependentAssignments | **通过** |
| D07 | W/L · U+S+N | 从空库发起 A 委托 B，加入嵌套委托，重启后分别触发正常、超时和迟到结果，期间修改成员配置 | 首次建库即具备队列与到期索引，重启不重置期限。仅向 A 原 scope 回传一次，复用 A 的绑定和收紧后权限，迟到结果不再触发回执 | A 委托 B，在 B 申请委托 C 时重开库和协调器。编辑 A 并收紧授权，复核原截止时钟与会话。正常、超时和回执已送达后 C 才回复三轮分别生成 5、4、4 个作业，A 原 scope 均只有一份回执，再次扫描没有重复到期。<br>见 HandoffRestart、TestOpenIndexesOnlyUnsettledHandoffDeadlines、TestTimeoutSweepUsesTwoBoundedIndexSearches | **通过** |
| D08 | W/L · U+S | 等待人工审批、Profile 满额、回执与新请求同时排队 | 同 scope 串行，其他 scope 可推进，不突破全局和 Profile 上限，待审不占运行名额 | 等待不占执行名额，恢复受并发上限控制。独立会话继续推进，已启动任务的回执优先。<br>见 TestApprovalResumeWaitsForExecutionCapacity、TestProfileLimitBoundsItsDaemon、TestReceiptsGoBeforeNewRequests、TestTasksOfOneMemberRunInParallel | **通过** |
| D09 | W/L · U+S | 两窗口响应同一 `needs_reply`，或在回复前改变参与身份 | 同一问题只有一次有效回复，身份变化重新确认，回复内容无审批效果 | 续答关联原问题，身份变化或授权扩大被拒。重复请求沿用原提交，回答不代替工具批准。<br>见 TestReplyCannotEscalateOrChangeIdentity、TestCoordinatorValidatesRosterAndRequestsClarification、reply_card_keeps_member_context_and_sends_the_original_turn_id | **通过** |

### E · 节点、模型与协议

| ID | 环境 | 操作与夹具 | 预期 | 实测与证据 | 结论 |
|---|---|---|---|---|---|
| E01 | W/L · U+N | 同节点两个不同角色并发运行，角色各有默认模型和指令 | 节点相同，会话、scope、实际模型、指令和工具列表分别与绑定一致 | 单节点三名成员走两个本地端点。会话及 scope 分离，核对模型请求中的角色指令、参数和未授权工具。<br>见 ModelRouting、TestTeamB07E01E02F01TopLevelRole | **通过** |
| E02 | W/L · U+N | 选择角色模型 A，成员覆盖模型 B 与高推理档，再清除覆盖或切换继承角色 | 最终模型、请求参数和来源正确，无上一角色设置残留。无效显式选项报错 | 同角色分别继承 first 与显式覆盖 second/high。实际请求的来源和推理参数匹配，缺失角色、模型和错误档位预检失败。<br>见 ModelRouting、TestTeamB07E01E02F01TopLevelRole | **通过** |
| E03 | W/L · N | 两个提供方使用相同模型 ID，选择第二路由，排队期间切换默认路由 | 实际请求落到期望端点。路由身份变化时阻止错误绑定，不按展示名猜测 | 两个端点公开同一模型 ID，两个路由标识和修订不同。分别收到 1 和 2 次实际请求，默认路由变更后排队作业在提交前失败。<br>见 ModelRouting | **通过** |
| E04 | W/L · U+N | 使用名为 `default` 的角色，再显式清除普通会话角色，尝试修改受管会话 | 普通会话角色可区分和清除。受管会话不能改变模型、角色、模式或子代理开关 | 真实 v2 会话选中 default 并显式清空为 @none。受管会话修改角色、模型、审批、子代理、推理强度及模式均遭拒绝。逐项请求后核对原绑定，运行时 SetMode 直接调用也被拒绝。<br>见 SessionOptions、TestTeamB09E08SelectionStorageAndPersonalCapture、ManagedBinding | **通过** |
| E05 | W/L · S+N | 连续执行节点探测，含离线节点，统计会话、模型请求与工具计数 | 成功探测不增加会话、模型请求和工具调用。失败节点单独诊断，其他节点可用 | 交替探测离线及可用节点两轮，离线独立报错，其他节点正常。预检后会话、工具收据及模型调用数量均为零。<br>见 ModelRouting、TestTeamWebProviderPreflight | **通过** |
| E06 | W/L · S+N | 节点缺角色、选项非法、返回不同审批模式或不同配置摘要 | 确定性错误不盲重试，部分绑定不发送 prompt，未接收任何任务的临时会话可安全清理 | 错误模式、缺能力和绑定响应摘要不匹配时不发 prompt。摘要不匹配时校验原连接、所有者凭证和无运行记录后清理，持久化会话、输入和效果均为零。错误凭证或已提交任务的会话均不能清理。<br>见 ManagedBinding、ModelRouting、TransportBoundary/digest-changed、mode-changed、scope-missing | **通过** |
| E07 | W/L · N | 本机 stdio、网关以及带认证的远程 HTTP MCP 分别完成查询、绑定、审批、断线附加和恢复。网关测试传入与网关目录不同的客户端 `cwd` | 方法发现、元数据、错误原因和实际值贯通。网关将 `capabilities` 和 `resolve` 限定在网关工作区，`bind` 使用会话已存目录，`teamSession` 与 `requiresHuman` 在往返中无丢失，身份和 scope 均可验证 | 本机、网关和认证 HTTP MCP 均执行。客户端传入不同 cwd 时能力与解析仍落在网关工作区。确认绑定标记、重连、强制人工元数据及审批审计。<br>见 ManagedBinding、Integration、GatewayIntegration、RemoteHTTPMCPIntegration、RoleRecovery、FileMatrix | **通过** |
| E08 | W/L · U+N | 从空库创建 Harness 会话、加载、列表、提交、重启恢复，再触发后台会话与技能学习查询 | 无列数错误，所有路径正确读取角色和配置修订，普通会话行为通过独立回归 | 从空库开始读取角色和配置修订，加载检查点后会话和执行未替换，后台与学习查询回归无列数错误。<br>见 TestTeamB09E08SelectionStorageAndPersonalCapture、TestSessionReasoningAndRoleReopen、Checkpoint、宿主 runtime 回归 | **通过** |

### F · 配置发布和桌面交互

| ID | 环境 | 操作与夹具 | 预期 | 实测与证据 | 结论 |
|---|---|---|---|---|---|
| F01 | W/L · U+N | 空白自定义角色目录，发布研发预设的三个 Team 专用角色 | 同一修订同时出现在配置选项和引擎。普通会话的可委派名单不增加，其他执行不中断 | 空目录发布研发预设后能真实绑定并工作。目录修订一致，Team 专用角色未进入普通可委派列表。<br>见 TestTeamRolePublicationAndRevisionCAS、TestTeamB07E01E02F01TopLevelRole、桌面 Creating dev-review | **通过** |
| F02 | W/L · U+N | 先并发发布模型与角色，再一次保存两项变更，注入无效角色、错误路由、配置修订冲突 | 读者只能看到完整一致的目录。失败保留当前生效状态，同时变更须统一应用后读回两个修订，无局部覆盖或循环重试 | 无效用途、错误模型与陈旧修订均未替换生效目录。并发发起两项发布时，附着的读者仅见完整快照。混合保存时两种局部发布均返回 restart_required，受控重启独立 daemon 一次后读回角色和路由两项新修订。<br>见 PublicationBoundary、TestF02RoleModelHostPublicationDomains、TestTeamRolePublicationAndRevisionCAS | **通过** |
| F03 | W · S+D | 依次注入写入失败、已保存但未应用、已应用但建队响应丢失，并重开桌面 | 阶段准确可见，允许从失败处重试。最终仅有一组角色和一个团队，未保存草稿完整 | 用独立桌面测试进程依次重开 write、apply、response、finish。保存失败、应用失败和成功建队后丢响应均保留完整草稿与阶段。同一请求最终只有一个团队、三名角色，编辑后另取请求号。<br>见 TestNativeDesktopWorkflow、resume_after_save_apply_and_lost_creation_response、editing_after_a_lost_response_uses_a_new_request | **通过** |
| F04 | W↔L | 本机同名角色具备额外能力，远端缺角色，自动节点下选择跳过绑定 | 显示差异，不自动覆盖或写错节点。跳过后只读、无扩展授权，不能伪称满足预设 | 本机同名角色多出 execute 时拒绝覆盖，远端缺失角色时拒绝建队。选择跳过后只读，无扩展能力，完成条件为 free。<br>见 TestNativeDesktopWorkflow、TestDesktopGuestRecovery、participant_scope_and_access_drafts | **通过** |
| F05 | W↔L | 多节点团队另存并在不同节点映射下重建，另测模板损坏及并发保存 | 保留槽位和完成条件，重新验证模型和角色。无敏感信息、无授权复制，无覆盖冲突 | Windows 和 Linux 两节点保存模板、交换节点映射后重新校验。错误模型被拒绝，成功重建后读回角色、席位及原完成条件。文件用例核对冲突保护、损坏输入和不复制授权。<br>见 TestDesktopGuestRecovery、export_is_portable_and_conflicts_preserve_bytes、presets_require_distinct_seats_and_frozen_slots | **通过** |
| F06 | W · S+D | 快速切换节点、延迟响应、轮询、同名 Profile 换址 | 过期响应不覆盖新节点。稳定轮询和渲染中的探测次数为零，提交前重查真实能力 | GPUI 100 次稳定状态更新、A→B 延迟回复、同名远端换址和本机连接修订变化均按预期处理。中英文分别渲染 37 帧并各发起 5 次刷新，inspect 增量均为零。另测 5 次真实 CLI 列表刷新与提交时重检。<br>见 stale_node_results_and_quiet_refresh、TestDesktopKeyboard、TestNativeDesktopWorkflow、ModelRouting | **通过** |
| F07 | W · D | 键盘完成建队、替换 Lead、审批、拒绝与恢复，检查中英文提示 | 焦点可见，无仅靠颜色传达的状态。弹窗展示限制来源、可申请范围及实际审批方式 | 英文与中文分别从建队写入失败恢复，检查只有一个团队。按键替换 Lead 后仅剩一名主持人，审批卡分别拒绝和批准写入，文件先不存在后内容匹配。节点和成员上限、授权范围及审批方式有文字。绘制时读取焦点按钮边框为 2 像素、同组另一按钮为 1 像素。<br>见 TestDesktopKeyboard、team_keyboard_native、Keyboard-3-flow.txt | **通过** |

### G · 交付和证据

| ID | 环境 | 操作与夹具 | 预期 | 实测与证据 | 结论 |
|---|---|---|---|---|---|
| G01 | W/L · N | Developer 产生超过 50 KB 的中文与转义文本，下一波 Reviewer 按引用分页 | 从摘要取得真实 Job ID，完整拼接与原文逐字节一致，无重复、缺页或越界响应 | 跨波按真实 Job 引用分页，含中文及转义的 81,023 字节内容完整重组，分页限制按 MCP 编码后的响应核对。<br>见 ReworkAndPagination、TestReadTeamResultPagesTheFullAnswer | **通过** |
| G02 | W/L · U+N | 读取其他线程、同波、私密协调、过期、未参与及已作废尝试的结果 | 未授权请求无内容泄露，过期的合法引用明确提示不可用，普通回执仍能读取自己的结果 | 用存储层建立失败重试和派单，随后通过真实 Bridge、daemon 和 MCP 执行六次读取。正文过期、跨线程、未参与、私密协调、作废尝试及同波均只收到不可用，未把摘要冒充完整结果。普通委托仍能按页取回全文。<br>见 ResultScope、TestWaveReferencesAndLeadIsolation、TestReadTeamResultPagesTheFullAnswer、TestToolsStopWhenTheTurnEnds | **通过** |
| G03 | W/L · U+S+N | Developer 直接 `complete`、自审或跳过 Reviewer，再由 `deny` Reviewer 提交结论。分别尝试非复核步骤提交、重复提交、提交不同内容及提交后中止 | 仅指定复核步骤可提交，Reviewer 无写入权。同内容返回同一收据，冲突拒绝。失败或取消不计证据，缺项经有限重调度后暂停 | 写作者无提交入口，旧修订和自审被拒。deny 复核席位重复提交相同内容获得同一收据，变更内容返回冲突。原生提交成功后再取消，结论没有生效，交付暂停。<br>见 CLI1B、ReviewBoundary/cancel-review、TestVerdictReworkAndVersionChecks、TestTeamB01B02B03G03ToolOrigins、TestPhase1Contract | **通过** |
| G04 | W/L · N | Reviewer 要求返工，Developer 修改后沿用上次结论，或在复核提交后、Job 结算前及整轮完成前分别修改文件 | 目标修订失效时拒绝结算为通过。独立 Reviewer 对最新版本提交 `pass` 且 Job 成功后才能完成，最终记录只引用该次有效结论 | 分别在复核提交后、作业结算前和复核结算后、整轮完成前改写目标，两次都暂停。前者复核未生效，后者不能用已记录的旧结论通过。正常返工有两个修订及两次独立复核，仅第二个修订通过。<br>见 ReviewBoundary、ReworkAndPagination、TestVerdictReworkAndVersionChecks | **通过** |
| G05 | W/L · U+N | 成稿缺来源、缺实际联网记录、核查早于成稿、报告修订后未复核 | 每一项均阻止调研预设完成，能定位缺失证据。满足条件后一次结算 | 缺真实检索、成稿缺来源、提前核查、核查后改稿四次均暂停并显示对应原因，生效结论为零。通过场景只进行一次检索、一份有效核查。另有真实长报告落盘。<br>见 ResearchBoundary、TestReviewQuorumAndResearch、TestNativeDesktopWorkflow | **通过** |
| G06 | W/L · S+N | 评审团仅支持方回复，尝试将其重复计作质疑意见 | 必须由两名指定成员实际提交，独立意见齐全后才可完成 | 缺反方时未满足完成条件。真实评审收到两个不同成员的回复，无写入。<br>见 TestReviewQuorumAndResearch、桌面 desktop-panel | **通过** |
| G07 | W↔L | Developer 与 Reviewer 在不同主机且不共享磁盘 | 仅给本机路径不能通过。提供已授权的变更内容和产物修订后，远端可以独立核查 | 写作者在 Windows，复核者在 Linux，不共享项目文件。仅路径一轮 paused 且无结论，提供授权内容与匹配修订后 completed 且有结论。<br>见 TestDesktopGuestRecovery 的 G07-path 和 G07-bytes、TestCrossNodeProofRequiresAuthorizedResultAndExactBytes | **通过** |

### H · 桌面业务流程

| ID | 环境 | 操作与夹具 | 预期 | 实测与证据 | 结论 |
|---|---|---|---|---|---|
| H01 | W · D+N | 全新桌面配置，一键补齐研发队，指定文件，审批开发修改，独立复核，返工一次再通过 | 三名成员的实际角色、两次写入版本和收据、两轮复核及最终通过结论。未授权文件保持不变 | 空配置建立研发队，实际角色与绑定一致。4 步、2 次批准，文件从 total 41 经 42 到 43。两轮复核依次要求返工、通过，未授权文件保持原值。<br>见 TestNativeDesktopWorkflow、ReworkAndPagination | **通过** |
| H02 | W · D+N | 默认节点创建调研队，批准检索，生成长报告，核查并保存到用户指定文件 | 检索调用、来源引用、跨成员分页、最终报告与核查版本一致。检索成员无文件修改能力 | 3 步、2 次批准。检索命中本地来源，报告按引用分页复核，写入字节与夹具相同，核查指向报告当前版本。<br>见 TestNativeDesktopWorkflow、desktop-research | **通过** |
| H03 | W · D+N | 创建多视角评审团，调整 Lead 顺序，再进行一次部分 `@` 自由协作 | 正反双方真实回复、主持人选择、参与者边界、无额外写入及无私密决策外泄 | 全员时将 Lead 排在非首位，部分参与时排除 Lead。两轮各 2 步、0 次批准。主持人和参与者逐项匹配，时间线没有私密步骤或写入。<br>见 TestNativeDesktopWorkflow、desktop-panel 和 desktop-free | **通过** |
| H04 | W↔L | 跨主机提交，审批中断开网关并重启协调器，分别执行角色不变与角色变化两轮 | 第一轮仅恢复一次且无重复工具效果。第二轮拒绝恢复并明确结束，两侧没有遗留待审任务或租约 | Windows 桌面经隔离转发连接 WSL2。第一轮保留运行标识，1 次授权、1 份收据。第二轮角色变化，明确失败且 0 次授权、0 份收据。两轮均无待审和租约。<br>见 TestDesktopGuestRecovery、desktop_gateway_recovery | **通过** |

## 复验方法与验证限制

### 如何按用例复跑

在同一工作树按[方案中的构建和测试命令](agent-team-role-team-phase1-plan-20261221.md#1010-执行入口和通过条件)生成三项原生产物，配置 `DEERFLOW_TEST_BRIDGE`、`DEERFLOW_TEST_GO_DAEMON` 和 `DEERFLOW_TEST_TEAM_MCP` 为对应平台绝对路径。在 `integrations/agent-team` 中执行以下命令。普通回归和竞态回归也设置了这三个变量。

```sh
go mod verify
go vet ./...
go test -count=1 -v -timeout=10m ./...
go test -race -count=1 -v -timeout=12m ./...
go test -count=1 -run '^TestNativeTeam' -v -timeout=8m ./internal/acp ./internal/service
```

宿主可在 `go-harness` 运行 `go test -count=1 -v -run '^TestExistingRustBridge' -timeout=5m ./cmd/deerflow-acpd-go`，还需以 `go build -o <独立目录中的绝对路径> ./cmd/deerflow-acp-go` 生成 stdio 程序并将其路径设为 `DEERFLOW_TEST_GO_STDIO`。运行竞态检查时启用 CGO 并提供可用的 C 编译器。Linux 本次采用独立 gcc 工具链和非 PIE 外部链接。打包时关闭 CGO，使用 [CI 的打包入口](../.github/actions/agent-team/action.yml)。检查打包日志中每个原生主用例均有顶层 PASS，缺少某个名称或出现 SKIP 都会让该检查失败。

桌面联测在 `desktop-app` 运行 `cargo test --offline --locked -p waku --lib team`，取日志中的单测程序绝对路径作为 `DEERFLOW_TEST_DESKTOP`，另将配置工具路径设为 `DEERFLOW_TEST_CONFIG`。在桌面项目运行 `cargo build --offline --locked -p waku-daemon --bin waku-daemon`，把 `DEERFLOW_TEST_WAKU_DAEMON` 设为刚生成的桌面 daemon 绝对路径。跨系统场景在 Linux 的 Team 模块用 `go test -tags desktop_integration -c -o <guest>/desktop-flow.test ./internal/service` 编译夹具。同目录准备 `deerflow-acp`、`deerflow-acpd`、`agent-team`，Windows 侧的 `DEERFLOW_TEST_WSL` 和 `DEERFLOW_TEST_GUEST` 分别设置为发行版与独立 guest 目录。运行时只操作临时工作区。以下命令在 Windows 的 `integrations/agent-team` 下执行。

```sh
go test -tags desktop_integration -count=1 -timeout=9m -v -run '^(TestNativeDesktopWorkflow|TestDesktopGuestRecovery|TestDesktopKeyboard)$' ./internal/service
```

为复核最新的断线逻辑，本次在 `go-harness` 目录按下列选择器验证普通与竞态模式。后者另加 `-race`。整包时间不足时，补跑清单取普通模式顶层 PASS 名称与竞态模式顶层 PASS 名称之差，使用 `-run '^(名称1|名称2)$'` 严格匹配，并核对清单没有缺失项。

```sh
go test -count=1 -v -timeout=15m -run 'Execution|Admi|Session|Team|Permission|Cancel|Interrupt|Disconnect|Transport|Approval|Submission' ./internal/runtime ./internal/acp/agent
```

### 已发现并修复的回归

- 同名模型排队时变更默认路由导致独立作业一直重试。重试预算已从桌面步骤移到每个作业。以 ModelRouting 和网关明确不支持 HTTP MCP 两种情况确认确定性失败不再盲重试。
- 框架原生技能加载器缺少普通工具的构造标识，受管会话误过滤了合法的加载器。修正保留工具的身份校验，另按角色及实际授权限制技能、发现和提示。SkillPolicy 覆盖继承、单技能、空列表、禁用与未授权。
- 回调或恢复收到 `end_turn` 时可能仍需审批。两条路径已共用执行状态检查，缺失元数据时查询原运行。另在审批及执行前检查目标范围、节点身份、工作区和审批模式。故障注入见 TransportBoundary。
- Windows 有一次结束阶段卡在同步管道读取，见 `End-1.txt` 的调用栈。改为先向 Bridge 输入端发送 EOF，在独立等待进程退出的逻辑中启动超时保护。`End-repeat.txt` 六次重复均通过。

- 在丢失消息 ID 的测试中，宿主已经接收且完成一次写入，短暂的 `session_busy` 使本地作业进入待核对。已改为对原执行最多重查三次。两端各重复六次通过，见 `Supplement-*-id*.txt`。
- 交接恢复时原 MCP 连接已失效。现在只允许完整资源清单、宿主校验过的 Team 绑定、程序、工具名称和协议定义均一致的受管工具恢复。第三方工具的身份变化不会沿用批准。见 `Handoff2-win.txt`、`Handoff3-win.txt`、`Discovery3-win.txt` 及两端原生复验。
- 桌面同名节点换址或本机连接修订变化时，清空已确认授权并丢弃过期结果。每次提交时重新核对。稳定刷新不会触发新一轮能力探测。

- 之前在 `session/prompt` 已受理但还未保存首个检查点时立即断线，原执行会以 1 条输入、0 次效果结束。现在只有绑定成功的 Team 首次持久执行在收到传输 EOF 后最多等待 2 秒，供原执行保存检查点。离线连接不能执行工具、消费人工决定或发起另一次 prompt。取消和超时保留原语义。Windows 初次复核见 `Admission-1.txt`。已从 TransportBoundary 中移除容许此用例失败的分支，双端按严格断言复验。
- `Keyboard-1-flow.txt` 发现桌面便携配置与 Bridge 路径不一致，已统一到同一临时用户目录。`Keyboard-1-retry-flow.txt` 的业务断言完成，但 GPUI 在退出时因真实 SSE 线程唤醒而失败。按实际 I/O 模式允许等待线程，并在测试退出前关闭流。`Keyboard-2-flow.txt` 已完整通过中英文两组流程。针对选中按钮的焦点边框与原选中色相同的问题，Team 控件加粗键盘焦点边框，`Keyboard-3-flow.txt` 按真实控件绘制结果验证两次批准、两次拒绝。
- 成员权限选项和提交都检查节点上限。实际授权取两者较低值。已选择的设置以勾选标志和文字表示。审批卡标明目标、当前策略修订、单次确认或宿主强制确认。

### 验证限制

- 断线保护限定于首个受管执行和可恢复的连接关闭。若进程在持久化前被强制终止，或到达 2 秒上限仍无法形成有效检查点，不能承诺自动完成。必须核对原执行，禁止盲目重发。
- 跨节点验证已覆盖 Windows 写入、Linux 复核。仅上传本地路径无法通过。当前文件证据依赖能独立验证的内容和文件摘要，本地文件摘要读取上限为 32 MiB。远端写作者没有可校验内容时不能把预设标为已完成。
- Windows 目录联接和 Linux 符号链接均作了真实越界检查。未在 Windows 启用额外的符号链接权限，也未对用户的开发环境和日常客户端执行安装、升级或部署。
- 测试窗口使用 GPUI 的键盘事件、布局和绘制机制。未验证物理显示器、系统输入法、屏幕阅读器或真实第三方模型的表现。
