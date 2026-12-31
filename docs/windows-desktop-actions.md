# Windows Waku 与 Eino Go 构建

[Build Windows MVP](../.github/workflows/build-windows.yml) 使用 `scripts/build-windows.ps1`，可选择 Desktop、ACP 或 All。[Build Windows Desktop](../.github/workflows/build-desktop.yml) 和 [Release Windows Portable ACP](../.github/workflows/build-portable.yml) 用于手动构建单个包。[Publish Windows release](../.github/workflows/publish-windows.yml) 在发布时一次构建并验证两套包。构建链路不安装或打包 Python、uv、pip。

## 本地构建

推荐使用 PowerShell 7。需要 Git、Go 1.26.8、兼容当前 Cargo.lock 的 Rust、MSVC x64 Build Tools。桌面还需要 Windows SDK、CMake 和 shader 编译器 `fxc.exe`。CI 使用 Rust 1.96.0。本地构建沿用当前 `rustc`。Go 模块通过 `toolchain go1.26.8` 选择版本，工作区外的 `go version` 可能显示另一个全局版本。

本地 `-Package Desktop`、`-Package All` 和下层桌面构建脚本默认使用 `huacnlee/cargo v0.103.0-2`。脚本首次下载 Windows x64 发行包，校验 ZIP 和 EXE 的 SHA-256，将工具保存在 `.build-cache/tools/huacnlee-cargo-0.103.0-2/`。后续构建直接使用已验证的副本，构建期间关闭自动更新。构建日志会打印所选 Cargo，统一入口还在 `BUILD_PACKAGE.json` 的 `cargo` 字段记录版本。[上游发行版](https://github.com/huacnlee/cargo/releases/tag/v0.103.0-2)

工作树共用 `$CARGO_HOME/targets` 中的中间产物，默认位置为用户目录下的 `.cargo/targets`。首次构建会填充缓存，后续工作树可复用相同 rustc、目标平台、功能和 profile 的依赖。分支还会回收陈旧缓存，包括原版 Cargo 留在 `target` 中的旧中间文件。桌面脚本按 Cargo 本次报告的可执行文件路径打包。[上游缓存说明](https://github.com/huacnlee/cargo/blob/v0.103.0-2/README.md#what-changes)

从已配置 MSVC 的 PowerShell 执行统一入口：

```powershell
# 正式 ZIP、配套源码和校验文件；需要干净、已提交的工作树。
.\scripts\build-windows.ps1 -Package Desktop
.\scripts\build-windows.ps1 -Package ACP
.\scripts\build-windows.ps1 -Package All -OutputDirectory 'dist/desktop/mvp-0.1.0'

# 同时生成未签名的 EXE 安装程序（需要 Inno Setup 6）。
.\scripts\build-windows.ps1 -Package Desktop -CreateInstaller

# 未提交开发构建，仍编译并检查包内协议，仅生成开发目录。
.\scripts\build-windows.ps1 -Package ACP -Development
```

默认输出为新的时间戳目录。Desktop/All 的自定义输出必须位于 `dist/desktop` 下，ACP 可在 `dist` 下选择目录；现有目录会被拒绝。正式打包不能跳过测试。`-Development -SkipTests` 只省略源码回归，包内协议检查仍执行，构建记录标记回归未运行。`-TestTimeoutMinutes` 默认 30，控制单个 Go 包的测试总时限，不改变 Agent 的生产执行超时。

统一入口依次运行 Go 依赖校验、全量 Go 回归、Bridge 测试与来源 fixture，再调用下层 assembler 编译。实际包内 Bridge/daemon 测试使用本地 fixture；Desktop 额外运行两种 MCP 策略的协议 smoke。全部通过后写入 `BUILD_PACKAGE.json`、`BUILD_SOURCE.json`、`BUILD_COMMIT.txt` 与 `PACKAGE_FILES.sha256`，随后创建 ZIP 与 `.sha256`。二进制和源码 ZIP 固定到同一个提交。

原下层脚本仍可用于仅构建程序；其 `-CreateZip` 不包含统一入口的完整测试门禁：

```powershell
# 本地开发目录，每次使用新的输出位置。
.\scripts\build-deerflow-desktop-go.ps1 -Configuration Debug

# Waku 发行目录与对应源码；必须从干净、已提交的工作树执行。
.\scripts\build-deerflow-desktop-go.ps1 -Configuration Release -CreateZip
```

本地默认输出到 `desktop-app/target`。显式将 `-DesktopTargetDirectory` 指向其他位置时，脚本使用支持自定义输出目录的工具链 Cargo。GitHub Actions 沿用固定的工具链和 CI 缓存目录。源码身份检查在编译前进行，并在复制和归档时再次核查。`-CreateZip` 要求本次重新编译，与 `-SkipBuild` 互斥。`BUILD_COMMIT.txt` 和 `BUILD_SOURCE.json` 记录来源。[归档要求](go-acp-portable.md#desktop-builds-and-corresponding-source)

### EXE 安装程序

DeerFlow 专用安装器使用 `resources/windows/deerflow-desktop.iss`，打包同一套通过协议检查的完整桌面目录，不使用上游 Waku 的产品标识、自动更新或发布地址。安装包内含 Go 后端、Bridge、配置工具、WSL helper、技能及许可证；终端用户运行桌面不需要安装 Go、Rust 或 Python。Git、WebView2 和可选工具的宿主依赖不由安装器安装。

构建机安装 Inno Setup 6 后执行：

```powershell
winget install --id JRSoftware.InnoSetup --exact
.\scripts\build-windows.ps1 -Package Desktop -CreateInstaller

# 编译器不在标准位置时显式指定；版本默认读取 desktop-app/Cargo.toml。
.\scripts\build-windows.ps1 -Package Desktop -CreateInstaller `
    -InstallerCompiler 'D:\Tools\Inno Setup 6\ISCC.exe' -InstallerVersion '0.1.19'

# 未提交修改的本地体验包。仍真实编译并通过两种协议 smoke 和包内 Bridge 测试。
# -SkipTests 仅在 Development 下可选，跳过耗时的全量源码回归，不跳过包内检查。
.\scripts\build-windows.ps1 -Package Desktop -Development -CreateInstaller `
    -DesktopTargetDirectory 'desktop-app/target'
```

正式输出为 `DeerFlow-Desktop-<版本>-windows-x64-Setup.exe` 及 `.exe.sha256`，与便携 ZIP、对应源码 ZIP 放在同一输出目录。必须同时分发对应源码 ZIP 和许可证。开发安装包名称带 `-development`，来源和测试状态保留在包内，不作为正式发行凭证；开发模式不生成源码 ZIP。`-CreateInstaller` 仅支持 Release Desktop/All，不接受 ACP 或 Debug。无需设置 Windows 证书，不做 Authenticode 签名；Windows 可能显示未知发布者或 SmartScreen 警告。

安装行为：

- 默认安装到 `%LOCALAPPDATA%\Programs\DeerFlowDesktop`，仅当前用户，无需管理员权限。可以选择其他当前用户可写目录，不要选只读的 `Program Files`。覆盖安装沿用原安装目录，不自动迁移已有安装。
- 创建开始菜单快捷方式，可勾选桌面快捷方式；可从 Windows 已安装应用中卸载。安装向导目前为英文，应用首次启动仍默认简体中文。
- `user-data` 仍在安装目录内，由应用首次启动创建。覆盖安装保留配置、密钥、历史和技能；卸载只移除安装器管理的程序文件，保留 `user-data`。安装包拒绝包含已使用目录中的个人数据。
- 升级或卸载前先结束任务，退出桌面并停止该目录的后台服务。安装器检测到目标目录仍有进程就中止，不强杀进程；WMI 不可用时也中止。静默安装不会启动桌面或重启机器。
- 迁移已有便携版时，请在所有服务停止后备份并复制 `user-data`。升级已登记的内置渠道前先核对构建产物的 SHA-256。在 `scripts/update-deerflow-desktop-go.ps1` 的原有更新参数上加 `-Restart`，用 `-RefreshBundledWeChat` 刷新微信插件登记，用 `-RefreshBundledFeishu` 刷新飞书插件登记。两个开关可以同时使用。

安装器校验：

```powershell
.\scripts\test-windows-installer.ps1
.\scripts\test-windows-installer.ps1 -Compile # 需要 Inno Setup，实际编译隔离的测试载荷，不安装或启动应用
.\scripts\test-windows-installer.ps1 -Install # 使用独立产品 ID，验证静默安装、覆盖安装、卸载和数据保留
```

这些测试检查私有数据排除、文件校验和、源码及协议门禁、失败清理和实际 ISCC 编译。`-Install` 在隔离目录用测试载荷验证安装生命周期，不启动桌面应用，不修改已有安装；不能替代完整应用在另一台电脑上的界面和功能验收。Actions 的 Desktop/All 构建在正式打包前自动运行 `-Install`，验证静默安装、占用中拒绝升级或卸载、覆盖升级和卸载后保留用户数据。

### 未提交工作树的本地交付

需要先让用户手动体验当前修改时，可以生成 **Release 便携目录**，省略 `-CreateZip`。这仍会真实编译所有 Rust/Go 程序，`BUILD_SOURCE.json` 将标注 `development-dirty`；不会把当前工作树冒充为 HEAD 的源码归档。待修改提交后，再使用 `-CreateZip` 生成可分发的二进制及对应源码 ZIP。

从仓库根目录在 PowerShell 中执行：

```powershell
$vsWhere = Join-Path ${env:ProgramFiles(x86)} 'Microsoft Visual Studio/Installer/vswhere.exe'
$vsInstall = & $vsWhere -latest -products '*' -requires Microsoft.VisualStudio.Component.VC.Tools.x86.x64 -property installationPath
if (-not $vsInstall) { throw 'Visual Studio C++ x64 Build Tools were not found' }
& (Join-Path $vsInstall 'Common7/Tools/Launch-VsDevShell.ps1') -Arch amd64 -HostArch amd64 -SkipAutomaticLocation
$env:GPUI_FXC_PATH = (Get-Command fxc.exe -ErrorAction Stop).Source
$env:CARGO_BUILD_JOBS = '2'
$buildStamp = Get-Date -Format 'yyyyMMdd-HHmmss'
.\scripts\build-deerflow-desktop-go.ps1 -Configuration Release `
    -DesktopTargetDirectory 'desktop-app/target' `
    -OutputDirectory "dist/desktop/DeerFlow-Desktop-Go-$buildStamp"
```

Visual Studio 开发环境会使用实际安装位置，不要求 SDK 位于 C 盘。输出中的 `deerflow-desktop.exe` 是 Waku 桌面入口。每次选择新的目录；构建不会复制旧包的 `user-data`、配置或密钥。代码和资源修改完成后再启动构建，避免产生 `development-source-changed` 来源记录。

两个旧脚本 `build-deerflow-desktop.ps1` 与 `build-deerflow-portable.ps1` 仅保留带弃用提示的 Go 包装入口，旧 Python 参数不再受支持。

## CI 触发与产物

### 日常检查

[CI](../.github/workflows/checks.yml) 根据实际变更选择检查。同一个 PR 的新提交会取消旧一轮检查。没有每日定时任务，推送标签也不会触发普通分支检查。

| 修改范围或触发方式 | 执行的检查 |
|---|---|
| 仅普通文档 | 验证选测规则。随安装包或便携包分发的文档仍会触发对应构建检查 |
| 只改桌面、Buzz 或 Agent Team | 运行对应的桌面合约或双平台原生集成测试。Bridge 改动同时覆盖便携包、桌面与两种集成 |
| 单一领域的 Go PR | 技能学习、记忆、调度与渠道各有独立范围。Windows 和 Linux 上运行实现包的普通和 Race 测试，并执行相关 SDK 或 runtime 用例。调度与渠道还会验证 Buzz 和桌面 |
| 共享 Go 接口、依赖、跨领域 Go PR 或选测规则变更 | 执行完整检查，含两个平台各三组 Race |
| 默认分支上的 Go 变更 | 双平台全量普通回归、Bridge、便携包冒烟及相关集成。分支过滤覆盖 `codex/skill-evolution-auto-20261109`、`main`、`master`，默认分支改名时同步更新 `checks.yml` |
| 手动运行 **CI** | 执行所有检查，不上传 Release 附件 |

[选测规则](../scripts/ci/plan.mjs) 比较 PR 的合并结果与目标提交，分支推送比较推送前后的提交。重命名同时检查新旧路径。基线缺失或无法比较时执行完整检查。原生集成在同一平台共享调试版 Bridge 和 daemon。Windows Buzz 由其打包脚本执行依赖校验、普通测试、原生集成与 vet，Race 另行执行。

本地可以运行 `node --test scripts/ci/plan.test.mjs` 检查规则。用 `./scripts/ci/test-focused.ps1 -Scope skills` 复跑选中的 Go 用例，范围也可选 `memory` 或 `schedules`，追加 `-Race` 启用竞态检测。筛选后没有匹配用例会报错。

### Go 回归分批执行

本地与 Actions 共用 `scripts/test-go-harness.ps1`。脚本先通过 `go test -list` 获取实际测试清单，默认每批最多 32 个顶层测试，包含所有子测试。完整 Race 矩阵中，`internal/runtime` 单独按每批 12 个执行，避免多项耗时较长的技能学习测试挤在同一个进程中。普通回归每批限时 30 分钟，Race 回归每批限时 40 分钟。各批串行运行，不使用测试结果缓存。

```powershell
.\scripts\test-go-test-batches.ps1
.\scripts\test-go-harness.ps1
.\scripts\test-go-harness.ps1 -Race -TestTimeoutMinutes 40 -BatchSize 12 -Packages './internal/runtime'
$packages = @(go -C go-harness list -mod=readonly ./internal/... | Where-Object { $_ -notmatch '/internal/runtime$' })
if ($LASTEXITCODE -ne 0 -or !$packages.Count) { throw 'Failed to list internal packages' }
.\scripts\test-go-harness.ps1 -Race -TestTimeoutMinutes 40 -Packages ($packages + './')
```

脚本逐批校验清单中的测试是否都有结束结果。退出码非零、遗漏、重复或失败均中止；环境相关 skip 单独记录，不算通过。`.build-cache/go-tests/<run>/manifest.json` 保存清单、批次及结果，每批 JSONL 保留实时输出和超时堆栈。Go harness 与 Windows 打包工作流均上传这些诊断，无须等待最终 ZIP 生成。普通回归与 race 在独立 runner 作业执行，不争用同一磁盘，也不共同消耗一个作业的时限。分批执行不是重试，也不改变 SQLite 持久化级别。

完整 Race 在每个平台运行四个独立作业。runtime 和其余 internal 包各占一个作业，SDK 根包分为两个作业以控制单个作业的耗时。`sdk-a-m` 运行清单中名称匹配 `^Test[A-M]` 的用例，`sdk-rest` 运行清单中其余全部用例，包括示例和模糊测试种子。任一 SDK 分组为空都会报错。其余 internal 包从 `go list` 动态获取，仅排除已单独运行的 runtime，整体范围仍为 `./internal/... ./`。普通全量回归的 Eino 包已覆盖 `TestBehaviorEval`。嵌套模块中的 checkpoint 补丁仍单独测试。

### 正式发布与手动打包

发布 GitHub Release（含预发布）时，**Publish Windows release** 始终对发布提交运行双平台全量 Go 回归、六组 Race、Bridge、两套原生集成与桌面合约检查。它同时调用 `Build Windows MVP` 的 `All` 模式，保留正式包的源码回归、每个包的协议验证、桌面双模式冒烟和安装、升级、卸载验证。该流程不使用 PR 选测规则。

三组作业全部成功后，上传作业才会从 `DeerFlow-Windows-All-x64` 取出两套产物，逐一核验 SHA-256，并确认标签仍指向该提交。Release 页面会收到桌面版的 6 个附件和 ACP 版的 4 个附件。失败时可在 Actions 运行页选择 **Re-run failed jobs**。

在 **Actions → Build Windows MVP → Run workflow** 可以选择分支与包类型，`All` 在一次作业中生成桌面和 ACP 两套包。手动运行只生成 **Artifacts**，不上传 Release 附件。手动工作流入口需先存在于默认分支。

只需要桌面安装包时，打开 **Actions → Build Windows Desktop → Run workflow**，选择分支后运行。成功后在运行摘要点击 **Download the Windows x64 installer**，或在 **Artifacts** 下载 `DeerFlow-Windows-Installer-x64`。登录 GitHub 后下载并解压，运行其中的 `DeerFlow-Desktop-<版本>-windows-x64-Setup.exe`。该独立下载包含安装器及其 SHA-256 文件、对应源码 ZIP 及其 SHA-256 文件；Desktop 和 All 都生成这一下载入口。Actions 产物保留 14 天，过期后需重新运行工作流；正式 Release 的附件不受该保留期影响。无需配置签名证书或额外的 Repository secrets。

Desktop/All 工作流从 [Inno Setup 官方发布](https://github.com/jrsoftware/issrc/releases/tag/is-6_7_3) 下载固定的 `6.7.3`，校验仓库中固定的 SHA-256 后静默安装到 runner 临时目录，并显式使用该编译器；不依赖 runner 预装版本或 Chocolatey 最新版。ACP 构建跳过 Inno Setup。安装器生命周期日志保存在 `.build-cache/windows-release-logs/installer.txt`，失败时也会尝试上传到构建诊断 artifact。

需要便携版或全部产物时，原有桌面 artifact `DeerFlow-Windows-Desktop-x64` 仍包含：

- `DeerFlow-Desktop-<版本>-windows-x64-Setup.exe` 及其 SHA-256 文件（未签名）。
- `DeerFlow-Desktop-Go-windows-x64.zip`。
- `DeerFlow-Desktop-Go-source.zip`。
- 两个 ZIP 对应的 SHA-256 文件。

ACP artifact `DeerFlow-Windows-ACP-x64` 包含 `DeerFlow-ACP-Go-windows-x64.zip`、`DeerFlow-ACP-Go-source.zip` 及两份校验文件。All artifact 为 `DeerFlow-Windows-All-x64`，包含两套产物。

可运行 `Setup.exe` 安装，或解压 ZIP 后运行 `DeerFlow-Desktop-Go/deerflow-desktop.exe`。程序包与源码使用同一固定提交，并保留 Waku GPL 和 DeerFlow 许可证。成功的发布作业将经回归及 smoke 的安装包、ZIP 和校验文件上传至现有 Release。当前 Windows x64 安装包和便携包均未签名。

工作流缓存 Rust/Go 构建依赖，不复用发行目录或用户数据。普通 Go/Bridge 回归由 [Go harness](../.github/workflows/go-harness.yml) 执行，Waku 配置/协议及构建脚本检查由 [Desktop contracts](../.github/workflows/ci.yml) 执行。独立 ACP 的 [Release Windows Portable ACP](../.github/workflows/build-portable.yml) 只构建 Go ACP 与 Bridge 包，不包含 Waku。

## 协议 smoke 与验收边界

原生 `go-harness/cmd/deerflow-desktop-smoke` 用隔离配置、本地假模型和内置 Go MCP fixture 验证打包的 Waku daemon/Bridge/Go harness 协议。工作流运行普通模式和 `--legacy-empty-mcp-policy` 模式；日志位于 `.build-cache/desktop-smoke/*/logs/`，失败阻止上传桌面包。迁移后的实跑结果在[实施记录](eino-subagents-skill-evolution-status.md)中单列。

这类 smoke 检查模型切换、聊天与工具、审批/取消、MCP 策略及会话恢复，不测试 GUI 绘制、键盘操作或真实在线服务。上传桌面产物前还运行 Waku 设置状态与 ACP 合约测试。Waku 真实交互与未安装 Python/uv/pip 的干净环境构建仍是独立发布验收项；GitHub runner 没有执行安装命令本身不能证明该环境未预装解释器。

完整完成门槛见[实施方案 P7 与验收标准](eino-subagents-skill-evolution-plan.md)。本次修改工作流不表示 GitHub Actions 或最终桌面发行包已验证通过。
