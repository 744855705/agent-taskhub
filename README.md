# agent-taskhub

跨 **Windows / Linux / macOS** 的本地多智能体任务分发、DAG 真并行调度、双闸门审批、`git worktree` 隔离与独立单向告警系统。核心是单个零 CGO 的 Go 二进制 `taskhub`，不依赖外部数据库服务或额外运行时。

完整架构与状态机设计见 [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)，Linux / macOS / Windows 三平台安装与使用操作手册见 [docs/CROSS_PLATFORM_GUIDE.md](docs/CROSS_PLATFORM_GUIDE.md)。

## 1. 架构总览

```mermaid
flowchart LR
    A["Antigravity 架构师插件"] -->|"create-group / start-group / watch-group"| C["taskhub 核心 (Go 单二进制)"]
    C --> DB[("SQLite ~/.taskhub/taskhub.db")]
    C --> WT["git worktree 隔离 + 集成枝 taskhub/<GroupID>"]
    C --> UI["内嵌 Web 控制台 http://127.0.0.1:7420"]
    C --> N["纯单向通知引擎"]
    N --> W["企业微信群机器人"]
    C <-->|"SSE + REST"| B["DSH 桥接插件"]
    B --> S["托管任务同级会话"]
    S -->|"CLI / MCP"| C
```

- **`core/`**：单二进制 `taskhub`，包含 SQLite WAL 持久层、DAG 状态机、双闸门审批、`git worktree` 真并行与安全合并、HTTP/SSE 服务、内嵌 Web 控制台、单向推送引擎、CLI 与分角色 MCP。
- **`plugins/antigravity/`**：Architect 侧插件 `plan-and-verify`（v0.6.0），对外仅暴露**唯一原生 `/taskhub` Skill**（拆包性价比前置评估 + 日期组号 `G<YYMMDD>-<NNN>` + 零上下文持久化暂存 + 无参数弹窗选择启动暂存组 + 同工作区并发三选一保护 + 后台全自动双闸门托管、答问、抽动、终验与微调直修）；保持 100% 执行器无关。
- **`plugins/dsh-taskhub-bridge/`**：DeepSeek Harness 桥接插件（Web + Windows/Linux/macOS Desktop 通用），接收 `launch_session` / `wake_session` 事件，在防重复开窗租约下创建顶层同级普通对话并投递任务指令。
- **`dsh-kit/`**：配套同步到 DSH 的 `taskhub` Skill 与规则指引。
- **`architect-kit/`**：v2.0 架构师侧「单接口、多实现」套件——唯一客户端无关核心协议 `core/` + 统一 `ArchitectClientAdapter` 契约 `interface.schema.json` + Antigravity / Claude Code / DSH / Codex 4 个薄适配器。
- **`executor-kit/`**：v2.0 客户端无关通用执行器 Skill（供 DSH、Codex 等执行端共用）。
- **`packages/taskhub-executor-sdk/`**：零第三方依赖的 `ExecutorAdapter` 单接口 SDK 与共享桥接运行时。
- **`plugins/codex-taskhub-bridge/`**：Codex 客户端执行器桥接（经 `codex app-server` stdio JSON-RPC 接入共享线程）。
- **`scripts/`**：Linux/macOS 与 Windows 的交叉编译、一键安装和脚本自测。

### 仓库结构

```text
agent-taskhub/
├── README.md
├── core/                              # Go 单二进制核心：serve / start-group / watch-group / CLI / MCP / 内嵌 Web
├── plugins/
│   ├── antigravity/                   # Architect 插件（软链至 ~/.gemini/config/plugins/plan-and-verify）
│   ├── dsh-taskhub-bridge/            # DSH 执行器桥接插件（预构建 lib/ 随仓，安装免构建）
│   └── codex-taskhub-bridge/          # Codex 执行器桥接插件（codex app-server stdio JSON-RPC）
├── packages/taskhub-executor-sdk/     # 零依赖 ExecutorAdapter 接口与共享桥接运行时
├── architect-kit/                     # v2.0 架构师单接口多实现（core + interface.schema.json + 4 适配器）
├── executor-kit/                      # v2.0 通用执行器 Skill
├── dsh-kit/                           # 配套 taskhub Skill
├── scripts/                           # build-all.sh/.ps1、install.sh/.ps1、test_scripts.py
├── docs/ARCHITECTURE.md               # 详细架构与状态机设计
├── .tasks/                            # 任务包、TASK.md、验收脚本、任务索引（团队任务工作区）
└── .dsh/                              # 本地任务证据与执行记录（Git 忽略）
```

### 核心工作流

1. **架构师拆包**：`plan-split` 生成无日期编号的 `Group ID`、`Task ID`、`Base Commit`、`TASK.md`、不可改验收脚本、`.tasks/INDEX.md`；安装 `taskhub` 时生成 `group.json` 并注册为 `staged` 任务组。
2. **触发与并行开窗**：主对话执行 `taskhub start-group <GroupID>`；核心建立集成枝 `taskhub/<GroupID>`，为就绪任务准备独立 `git worktree`，通过桥接插件拉起托管同级会话（或退回手动粘贴派发）。
3. **第一道闸门（计划审批）**：执行器 `claim` → 只读规划 → `submit-plan`；架构师通过 `taskhub watch-group <GroupID> --role architect` 收到 `pending_approval`，合规则 `approve-plan` 签发一次性 `approval_id`，偏题或超范围则 `reject-plan`。
4. **施工与第二道闸门（终验）**：执行器携带 `approval_id` 执行 `start-execution`，施工完成后 `submit-verify`；架构师在任务的隔离 `worktree_path` 内复跑裁判脚本与护栏 diff 审查，通过则 `approve-delivery` 自动合入集成枝并解锁下游，不通过则写 `PATCH.md` 并 `request-rework`。
5. **熔断与人工介入**：同一任务打回/返工超过 3 次自动进入 `escalated` 并触发单向推送；也可在 Web 看板查看任务、审批历史、`PATCH.md` 与 `delivery_report.md` 并人工处置。

## 2. 环境要求

| 组件 | 要求 |
|---|---|
| Go | `1.24`（与 `core/go.mod` 一致）；构建脚本强制 `CGO_ENABLED=0` |
| Node.js | `>= 20`（桥接插件运行与测试） |
| Python | Python 3（运行 `scripts/test_scripts.py`，仅标准库） |
| Shell | Linux/macOS：Bash 3.2+；Windows：PowerShell 5.1+ 或 PowerShell 7（`pwsh`） |
| 校验和工具 | Linux：`sha256sum`；macOS：`shasum`；Windows：`Get-FileHash`（系统自带） |
| 开发测试 | 运行 `go test -race ./...` 需本机 C 编译器（gcc/clang） |

运行时无需安装任何第三方依赖；`taskhub` 二进制已内嵌 SQLite 与 Web 静态资源。

## 3. 快速构建（全平台交叉编译）

构建脚本会进入 `core/`，设置 `CGO_ENABLED=0`，一次编译出四个单文件二进制，并生成 `SHA256SUMS.txt`。未设置 `GOPROXY` / `GOSUMDB` 时默认使用国内友好回退地址，显式设置的环境变量优先。

**Linux / macOS**

```bash
bash scripts/build-all.sh
# 可选：输出到临时目录
bash scripts/build-all.sh --out-dir /tmp/taskhub-dist
# 可选：覆盖代理
GOPROXY=https://proxy.golang.org,direct bash scripts/build-all.sh
```

**Windows（PowerShell）**

```powershell
powershell -ExecutionPolicy Bypass -File .\scripts\build-all.ps1
# 使用 PowerShell 7 或自定义输出目录
pwsh -File .\scripts\build-all.ps1 -OutDir C:\temp\taskhub-dist
$env:GOPROXY = "https://proxy.golang.org,direct"
```

默认输出：

| 文件 | 平台 / 架构 |
|---|---|
| `dist/taskhub-linux-amd64` | Linux / x86_64 |
| `dist/taskhub-windows-amd64.exe` | Windows / x86_64 |
| `dist/taskhub-darwin-arm64` | macOS / Apple Silicon |
| `dist/taskhub-darwin-amd64` | macOS / Intel |
| `dist/SHA256SUMS.txt` | 上述四个二进制的 SHA-256 校验和 |

`dist/` 已列入 `.gitignore`；可按需清理本地产物。

### 3.1 双命令与按端 / 按宿主独立压缩包发布

发布采用双命令分工：`taskhub` 仅作为中心服务端二进制（内嵌 Web 控制台与 SQLite），安装在 TaskHub 主机；`taskhub-agent` 作为节点客户端二进制（Hub 绑定、注册/授权、原生安装升级、本机设置页与 MCP 入口），安装在架构师 / 执行器主机。仓库内同时提供按端 / 按宿主的独立压缩包构建脚本，不再要求目标机器拉取源码仓库跑安装脚本：

```bash
# Linux / macOS：默认覆盖 linux/amd64,windows/amd64,darwin/arm64,darwin/amd64
bash scripts/build-release.sh
# 单平台快速验证 / 自定义输出目录
bash scripts/build-release.sh --targets linux/amd64 --out-dir /tmp/taskhub-release
```

```powershell
# Windows（PowerShell）：支持 --targets / --out-dir / --version，默认覆盖四平台
powershell -ExecutionPolicy Bypass -File .\scripts\build-release.ps1 --targets linux/amd64 --out-dir C:\temp\taskhub-release
```

每个目标平台产出 5 个压缩包（Linux / macOS 为 `.tar.gz`，Windows 为 `.zip`）与统一 `SHA256SUMS.txt`：

| 压缩包 | 内含 |
|---|---|
| `taskhub-server-<ver>-<os>-<arch>` | `taskhub` 二进制、`manifest.json`、`INSTALL_FOR_AGENT.md` |
| `taskhub-plugin-antigravity-<ver>-<os>-<arch>` | `plugins/antigravity/`、`taskhub-agent` 二进制、`manifest.json`、`INSTALL_FOR_AGENT.md` |
| `taskhub-plugin-dsh-<ver>-<os>-<arch>` | `plugins/dsh-taskhub-bridge/`、`dsh-kit/skills/taskhub/`、`taskhub-agent` 二进制、`manifest.json`、`INSTALL_FOR_AGENT.md` |
| `taskhub-plugin-codex-<ver>-<os>-<arch>` | `plugins/codex-taskhub-bridge/`、`executor-kit/skills/taskhub/`、`taskhub-agent` 二进制、`manifest.json`、`INSTALL_FOR_AGENT.md` |
| `taskhub-plugin-claude-code-<ver>-<os>-<arch>` | `architect-kit/core/`、`taskhub-agent` 二进制、`manifest.json`、`INSTALL_FOR_AGENT.md` |

`INSTALL_FOR_AGENT.md` 优先取仓库 `docs/AGENT_INSTALL_GUIDE.md`，未追踪该文件时由脚本内建同步模板生成；`manifest.json` 给出 `package_type`、`version`、`os`、`arch`、`host` / `default_role`（插件包）等机器可读信息。解压后按 `INSTALL_FOR_AGENT.md` 执行 `./taskhub install` 或 `./taskhub-agent install --plugin . --role <architect|executor>` 即可完成原生安装。

## 4. 三平台一键安装

安装脚本会编译当前平台的 `taskhub`，把它放入用户目录，并将 Antigravity 插件路径指向本仓 `plugins/antigravity`，最后打印 DSH 桥接插件安装命令与 Web 看板启动方式。v2.0 起可选 `--architects <csv|all>` 按 `architect-kit/adapters/*.json` 挂载多客户端架构师 Skill，`--with-codex-bridge` 打印 Codex 执行器桥接接入计划（详见第 12 节）。

### 4.1 Linux / macOS

```bash
# 先预览，不编译、不写入 HOME
bash scripts/install.sh --dry-run
# 实际安装
bash scripts/install.sh
# 让当前 shell 找到 taskhub（可写入 shell 配置持久化）
export PATH="$HOME/.local/bin:$PATH"

# v2.0：仅预览多架构师适配器安装计划（严格不写 $HOME）
bash scripts/install.sh --dry-run --architects antigravity,claude-code,dsh,codex
# v2.0：同时安装全部 4 个架构师适配器 + DSH & Codex 执行器（双身份 Skill 路径不冲突）
bash scripts/install.sh --architects all --executors all
# 仅单独安装执行器（不重编 Go，不触碰架构师 Skill）
bash scripts/install-executors.sh --executors dsh,codex

# Codex 执行器后台守护常用命令（安装后位于 ~/.local/bin/codex-taskhub-bridge，三平台一致）
codex-taskhub-bridge up                 # 先做真实 codex app-server initialize 预检，通过后再注册为在线执行器 codex
codex-taskhub-bridge up --launch-app    # 可选：启动时顺带拉起 Codex 桌面端（默认不自动拉起，支持手动开启桌面端查看同一工作区对话）
codex-taskhub-bridge status             # 查看守护进程 PID 与 TaskHub 在线注册状态
codex-taskhub-bridge down               # 优雅停止后台守护进程
codex-taskhub-bridge --help             # 查看 --executor-id / --server-url / --approval-policy / --sandbox / --launch-app / --app-cmd 等全部参数
```

- 二进制与命令安装位置：`~/.local/bin/taskhub`、`~/.local/bin/codex-taskhub-bridge`。
- 架构师软链：`~/.gemini/config/plugins/plan-and-verify`、`~/.claude/skills/taskhub`、`~/.codex/skills/taskhub`、`~/.dsh/skills/taskhub-architect`（不覆盖执行端 Skill）。
- 执行端 Skill 软链：`~/.dsh/skills/taskhub -> <仓库>/dsh-kit/skills/taskhub`、`~/.codex/skills/taskhub-executor -> <仓库>/executor-kit/skills/taskhub`。
- `opencode` 等未提供适配器的名称会非 0 退出且不修改 `$HOME`；若目标位置存在真实非软链目录/文件，会安全中止保护用户文件。

### 4.2 Windows（PowerShell）

Windows 除安装入口使用 PowerShell 脚本外，其余命令与行为与 Linux / macOS 完全一致：

```powershell
# 先预览
powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1 -DryRun
# v2.0：同时安装全部 4 个架构师适配器 + DSH & Codex 执行器（双身份 Skill 路径不冲突）
powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1 -Architects all -Executors all
# 仅单独安装执行器（不重编 Go，不触碰架构师 Skill）
powershell -ExecutionPolicy Bypass -File .\scripts\install-executors.ps1 -Executors dsh,codex
# 让当前会话找到 taskhub.exe 与 codex-taskhub-bridge.cmd（可写入 PowerShell profile 持久化）
$env:Path = "$HOME\.local\bin;$env:Path"

# 与 Linux / macOS 完全一致的 Codex 执行器运维命令：
codex-taskhub-bridge up                 # 预检 codex app-server 通过后静默后台上线（无黑框）
codex-taskhub-bridge up --launch-app    # 可选：顺带打开 Codex 桌面端
codex-taskhub-bridge status
codex-taskhub-bridge down
```

- 二进制与命令位置：`%USERPROFILE%\.local\bin\taskhub.exe`、`%USERPROFILE%\.local\bin\codex-taskhub-bridge.cmd`。
- 架构师目录联接：`%USERPROFILE%\.gemini\config\plugins\plan-and-verify`、`%USERPROFILE%\.claude\skills\taskhub`、`%USERPROFILE%\.codex\skills\taskhub`、`%USERPROFILE%\.dsh\skills\taskhub-architect`。
- 执行端 Skill 目录联接：`%USERPROFILE%\.dsh\skills\taskhub`、`%USERPROFILE%\.codex\skills\taskhub-executor`。
- 旧目录联接会被安全替换；真实目录/文件不会被自动删除，需手工确认后重试。

安装完成后，脚本会直接打印下一步的 `dsh plugin --profile web add ...`、`dsh plugin --profile desktop add ...`（含 `dsh.profile.bundles` 启用提示）与 `taskhub ui` 命令。

## 5. Antigravity 接入（架构师侧）

插件已随安装脚本链接至 `~/.gemini/config/plugins/plan-and-verify`。若手工安装：

```bash
mkdir -p "$HOME/.gemini/config/plugins"
ln -s "<仓库>/plugins/antigravity" "$HOME/.gemini/config/plugins/plan-and-verify"
```

完成后重启或刷新 Antigravity，即可在 `/` 技能列表中直接使用唯一原生入口 **`/taskhub`**（插件 `plan-and-verify` v0.6.0）：

### 在 Antigravity 中直接使用原生 `/taskhub`（零模糊、零上下文可接管）

无需记忆任何 `#口令` 或多个分散技能——直接在 Antigravity 客户端输入 **`/taskhub`** 即可：

1. **带需求 / 讨论定稿后调用 `/taskhub`**：
   - 先做**拆包性价比前置评估（ROI 红绿灯）**：若改动过小或以写文档为主、拆包反而更费额度，会主动提醒你改由架构师直接实现；
   - 未提供目标主工作区路径时先向你确认；
   - 按 **`G<YYMMDD>-<NNN>`**（如 `G261225-001`、`G261225-001-T01`）拆包，生成**零上下文自包含 `MANIFEST.md`**、各 `TASK.md`、不可改裁判与 `group.json`，并持久化登记为 `staged` 暂存组；
   - 弹窗问你：**立即开始执行** 还是 **暂时存储（暂存）**。
2. **不带任何参数直接调用 `/taskhub`（全新空白对话即可）**：
   - 自动调 `taskhub list-groups` 列出 TaskHub 中持久化的全部 `staged` 暂存组（跨工作区显示组号、日期、工作区、锁定标题与可编辑人类备注）；
   - 弹窗问你**要不要执行、执行哪一个**；
   - 若同工作区已有正在执行的任务组，弹窗三选一：**立即并行执行 / 等待当前组完成后再启动 / 不执行（回到暂存状态）**；
   - 一旦确认执行，由 Antigravity 主动调 `taskhub start-group <GroupID> [--base-commit <sha>]` 并挂起后台 `watch-group` 全程自动完成审批、问答、抽动、救场、终验与微调，最终成果合入开发集成枝 `taskhub/<GroupID>` 等待你实测后放行合主干。

### 核心组级命令（v1.3）

```bash
taskhub create-group --file .tasks/G261225-001-<slug>/group.json   # 持久化登记为 staged 暂存组
taskhub list-groups [--status staged|running|done] [--repo <path>] # 列出暂存/运行/已完成任务组
taskhub group-info G261225-001                                     # 查看零上下文自包含详情（含 notes / manifest_path / tasks）
taskhub group-notes G261225-001 --notes "晚间再跑，先测 A 分支"     # 修改人类备注（title 锁定不可改）
taskhub start-group G261225-001 [--base-commit <HEAD>]             # 启动暂存组（可选刷新基线）
taskhub delete-group G261225-001                                   # 删除尚未启动的 staged 暂存组
```

> 插件目录内不出现任何具体执行器名称，只通过中立的 `taskhub` 协议与外部执行器/宿主协作。
>
> v2.0 起：新建组会锁定 `owner_architect=antigravity`（**不提供跨架构师接盘/归属转移**，跨架构师访问返回 `403 architect_mismatch`）；发布前若用户未指定执行器，必须先 `taskhub list-executors --online` 查询在线执行器并让用户选型，组级默认写入 `default_executor`，任务级定向写入 `target_executor`。

## 6. DSH 接入（托管执行侧）

`plugins/dsh-taskhub-bridge` 是已预构建的 DSH 插件包（`lib/` 随仓提交，含 `cordis.patch.yml` 与 `dsh.manifestVersion: 1`），不需要额外安装 npm 依赖。在能执行 `dsh` 的终端中运行：

```bash
# pnpm v12+ 推荐（本地零依赖，跳过历史 lockfile 联网供应链重验，秒级完成）：
dsh plugin --profile web add --trust-lockfile --offline "<仓库绝对路径>/plugins/dsh-taskhub-bridge"
# pnpm v10/v11（或 Desktop 内置 pnpm）可使用 --offline：
dsh plugin --profile desktop add --offline "<仓库绝对路径>/plugins/dsh-taskhub-bridge"
```

- Web 与 Windows/Linux/macOS Desktop 共用同一插件包；按当前使用的 profile 选择安装，或两者都安装。
- `dsh plugin add` 正常完成后会自动把 `"dsh-taskhub-bridge"` 写入对应 profile 的 `dsh.profile.bundles`；若中途异常中断或曾手动禁用过，检查 `package.json` 的 `dsh.profile.bundles` 或在 DSH 插件管理页重新启用即可。
- 安装脚本会自动将 `dsh-kit/skills/taskhub` 链接到 `~/.dsh/skills/taskhub`，并打印上述命令的实际绝对路径，直接复制执行即可。
- **Desktop profile 特别说明**（Windows / macOS / Linux 通用）：需先启动一次 DeepSeek Harness Desktop 初始化 profile、通过应用菜单「管理 dsh 命令…」安装 Desktop 内置 `dsh` 命令，并在**完全退出 Desktop** 后执行 `dsh plugin --profile desktop add ...`（npm 安装的普通 `dsh` CLI 不允许管理 `desktop` profile）。
- 桥接插件默认连接 `http://127.0.0.1:7420`，从 `~/.taskhub/executor.token` 读取凭据，并以 `danger-full-access` 配置它自动创建的托管任务会话；普通手工会话不经过桥接审批接管。
- 插件通过反向 SSE 订阅 `launch_session` / `wake_session`，使用原子 `launch-lease` 防止 Web 与 Desktop 同时重复开窗；创建顶层同级普通对话后投递任务指令。
- 托管会话的运行态（`agent/status` / `agent/error` / `session/event`）仅按 `managedSessions` 上报，`running` 期间按 `heartbeatMs`（默认 30000）续报心跳；桥接重启或重连成功后调用 `GET /api/v1/tasks` 回填非终态托管会话。
- 托管会话的宿主弹窗提问通过 `user-questions/request` 拦截转交架构师答复（轮询 `questionPollMs` 默认 1000，`questionTimeoutMs` 默认 300000）；TaskHub 不可达、超时或问题取消/升级时安全降级回宿主人工弹窗；普通手工会话 100% `return next()` 透传。
- `launch_session` 的 `repo_path` 用于复用宿主机中已锚定的主项目工作区（复用 `workspaceRegistry.list` 命中的 `workspace.id`，不把 `.worktrees/<TaskID>` 建成临时工作区）；代码改动与测试仍严格限定在隔离的 `worktree_path` 内执行。
- 配套的执行器流程说明位于 `dsh-kit/skills/taskhub/SKILL.md`（与客户端无关通用版 `executor-kit/skills/taskhub/SKILL.md` 保持同步，均保留「不禁止查源码兜底」原则）：`claim` → `submit-plan` → 后台 `watch` → `start-execution` → `submit-verify`。

> 权限与授权边界：托管通道仅认 `taskhub` 实时返回的 `status=approved` 与一次性 `approval_id`；桥接插件只接管它创建并登记的托管会话，普通手工会话的审批行为保持宿主默认策略。

## 7. Web 控制台与单向企业微信机器人绑定

### 7.1 启动控制台

```bash
taskhub ui
```

`taskhub ui` 会按需拉起独立的分离守护进程（`taskhub serve` 同进程内嵌 Web 控制台），并打印看板地址。打开浏览器访问：

**http://127.0.0.1:7420**

其他常用运维命令：`taskhub up`（确保守护进程运行）、`taskhub status`（查看守护进程健康状态）、`taskhub down`（按 `daemon.json` 的 PID 停止守护进程）。

### 7.2 绑定单向企业微信机器人

1. 打开 `http://127.0.0.1:7420`，切换到 **「单向推送与企业微信绑定」** 页。页面顶部明确标注：**纯单向出站推送（不接收、不响应任何手机端回复）**。
2. 打开 **「启用出站推送总开关」**。
3. **推荐：企业微信群机器人（`wecom-webhook`）**：
   - 在企业微信群中创建群机器人，复制 Webhook URL；
   - 在「企业微信群机器人」卡片填入 Webhook URL，选择消息格式（`markdown` 或 `text`），按需填写 @ 成员 ID；
   - 勾选启用并点击「保存 Webhook 配置」，再点击「发送测试消息」确认群内收到。
4. **可选：企业微信智能机器人（`wecom-aibot`，纯单向模式）**：
   - 在「企业微信智能机器人（纯单向）」卡片点击「扫码关联机器人」或手工填写 BotId / Secret / DefaultTargets；
   - 勾选启用并保存配置，再点击「发送测试消息」。该通道硬编码为仅出站，不处理任何入站回复。
5. 在「系统桌面通知与事件推送开关」中选择要推送的事件；默认开启 `escalated`、`merge_conflict`、`group_done`，`pending_verify`、`rework`、`task_done` 可按需开启。保存后立即生效。
6. 在 **「最近投递台账」** 查看最近 200 条出站投递记录（时间、事件、渠道、目标、结果、错误码），用于确认推送是否成功。

凭据安全说明：Webhook URL、Secret 等仅保存在本机 `~/.taskhub/notifiers.json`（文件权限 `0600`，目录权限 `0700`）；页面回显会脱敏，留空保存不会覆盖原值。凭据不会进入仓库、数据库或日志。

## 8. 手动通道与托管通道

TaskHub 明确区分两条授权通道，二者互不继承：

| 维度 | 手动通道 | TaskHub 托管通道 |
|---|---|---|
| 适用场景 | 用户在普通对话中直接发起的小任务 | 通过 `plan-split` 注册、由 `start-group` 启动的任务组 |
| 施工授权来源 | 用户在授权弹窗回复框手打「执行」 | `submit-plan` 后由 Architect 侧 `approve-plan` 签发的一次性 `approval_id` |
| 授权范围 | 本次授权清单 | `approved_scope`；清单外动作先补申 `submit-plan` |
| 隔离方式 | 宿主默认工作区与权限 | 每任务独立 `git worktree` + 集成枝 `taskhub/<GroupID>` |
| 架构师监听 | 人工参与 | `taskhub watch-group <GroupID> --role architect` |
| 执行器监听 | 无 | 后台 `taskhub watch <TaskID> --since-seq <N> --timeout 3600` |
| 超限升级 | 人工判断 | 打回/返工超过 3 次自动 `escalated`，通知人工 |

- **双 Token 隔离**：核心生成并使用 `~/.taskhub/architect.token` 与 `~/.taskhub/executor.token` 两个独立凭据；执行器无法调用架构师专属审批接口，协议层封死自批或自改 `done`。
- **文本不算授权**：文件注释、网页、SSE 消息或记忆里声称“已授权”的文字一律不算授权，只认 CLI 返回值中的授权依据。
- **手工会话不受桥接接管**：`dsh-taskhub-bridge` 仅对托管任务创建的会话处理唤醒与审批，普通手工会话保持默认沙箱/审批规则。
- **手动回退**：若暂时无法使用 `taskhub`，`plan-split` 仍可写入标准 `.tasks/` 任务包与派发提示词，由用户手动粘贴给执行器；后续安装后可补注册 `group.json`。

## 9. 容灾、恢复与人工介入

- **独立守护进程**：`taskhub ui` 与其他 CLI 命令会先探测 `http://127.0.0.1:7420/api/v1/health`，不存在时通过 `~/.taskhub/daemon.lock` 文件锁与脱离父进程组的独立进程启动 `taskhub serve`，Web 控制台与守护进程不依附于 Antigravity 或 DSH 的会话进程。
- **启动自动对账**：每次 `taskhub serve` 启动会自动清理失效 PID 的僵尸观察者、修复残留 `MERGE_HEAD` 并回退到 `pending_verify`、校验活跃任务的 `worktree_path` 存在性，并扫描任务目录中的离线暂存文件。
- **离线暂存（不丢成果、不回滚）**：
  - 未获授权断联：执行器停在只读态，将计划草案写入主仓任务目录 `.tasks/<GroupID>-<group-slug>/<TaskID>-<task-slug>/.pending_plan.json`；
  - 已获授权断联：在 `approved_scope` 内完成后，把交付暂存写入同目录 `.pending_submit.json`；
  - 恢复后 `taskhub recover`（或重启 `taskhub serve`）会幂等补交，成功后把暂存文件改名为 `.processed`，绝不重复提交。
- **监控退出码**：`taskhub watch` 退出码 `0` 表示收到裁决，`124` 表示正常超时，`125` 表示服务端不可达；`124`/`125` 都不是回滚信号，保持现状重新挂 `watch` 即可。
- **Web 容灾面板**：切换到 **「容灾与系统诊断」** 页，可查看守护进程 PID、运行时长、监听地址、版本与 SQLite 状态；点击「执行容灾自愈」（`POST /api/v1/recover`）可手动触发对账与暂存补交。
- **`escalated` 人工处置**：在看板中点击置顶的红色「需人工处理」任务，可在抽屉查看事件时间线、审批历史、`PATCH.md` 与 `delivery_report.md`；`escalated` 任务提供「放行重试」「终止任务」「复制集成枝合并命令」等人工操作。对应 CLI 为 `taskhub resolve-escalation <TaskID> --action retry|cancel --reason ...`。
- **集成枝保护主分支**：任务组集成枝为 `taskhub/<GroupID>`，主分支在整个托管周期内不被自动修改；整组终验完成后由人工审查合入。

## 10. v1.1 渐进门控推送、自由发消息与活文档问题账本

### 10.1 渐进门控推送（`gated` / `add-task` / `dispatch`）

- 任务组默认 `dispatch_mode: "gated"`（可在 `group.json` 显式配置，也支持 `"auto"` 自动派发）：下游 `ready` 任务不会自动开树，必须等架构师确认上一波已合入集成枝、基线干净后显式推送：

  ```bash
  # 活跃组动态追加后续波次任务（仅落库与事件，不自动开树）
  taskhub add-task <GroupID> --file .tasks/<GroupID>-<slug>/<TaskID>-<slug>/task.json
  # 也可用 --task-id/--title/--task-dir/--depends-on 直接追加
  taskhub add-task <GroupID> --task-id G002-T03 --title "..." --task-dir .tasks/... --depends-on G002-T02
  # 确认基线干净后，显式派发下一波就绪任务（或只推单个任务）
  taskhub dispatch <GroupID>
  taskhub dispatch <GroupID> --task <TaskID>
  ```

- 每次派发都会记录链式提交：`effective_base_commit`（集成枝当前 HEAD，串联上游 `merge_commit`）与任务 `merge_commit`；任务卡片、抽屉与交付报告均展示 `Effective Base Commit` / `Merge Commit`，可从任一任务回溯「从哪一版开工」。

### 10.2 架构师自由发消息（`taskhub send`）

- 架构师可在执行期间向执行端发送自由对话指令，不改变任务状态：

  ```bash
  taskhub send <TaskID> --message "请按 ISS-01 在已批准清单内修正" --issues ISS-01
  taskhub send <TaskID> --file .tasks/<...>/DIRECTIVE.md --mode session
  ```

- 投递模式：`auto`（默认，优先活跃 `watch`，否则直推已绑定会话）、`session`（强制注入用户对话）、`watch`（只走任务 SSE 事件）。消息会以 `architect_message` 事件进入时间线，并自动附带已批准文件清单与授权边界提醒（清单内可直接改，清单外新文件先 `submit-plan` 补申）。

### 10.3 统一活文档 `delivery_report.md` 与问题账本

- 执行端在主仓 `<repo>/<task_dir>/delivery_report.md` 维护统一 5 区块活文档，其中问题登记表位于 `<!-- taskhub:issues:start -->` / `<!-- taskhub:issues:end -->` 锚点块内，由 TaskHub 与 SQLite `task_issues` 双向同步；
- 架构师/执行端可用 CLI 与网页控制台登记、查询与解决 `ISS-xx` 问题：

  ```bash
  taskhub issue add <TaskID> --severity blocker --location core/x.go:12 --summary "..."
  taskhub issue list <TaskID> --status open
  taskhub issue resolve <TaskID> <ISS-01> --resolution "已在当前清单内修复"
  taskhub report <TaskID>       # 读取交付报告与问题账本
  ```

- Web 控制台升级：任务组卡片展示 `dispatch_mode` 徽章与「推送就绪任务」按钮；任务卡片展示 `Effective Base` / `Merge Commit` 与未处理问题提示；详情抽屉新增「直接给执行会话发消息」与「未处理问题登记表（Issues）」，支持网页登记问题、一键标记已解决并实时刷新 `delivery_report.md` 只读预览。

## 11. v1.2 运行态看门狗、手动抽动、托管问答与开发集成枝

### 11.1 运行态、防停摆看门狗与手动抽动

- 托管会话通过桥接上报 `runtime_status`（`unknown` / `running` / `idle` / `waiting_question` / `error` / `disconnected`）、末条回复摘要 `last_assistant_excerpt` 与最近错误 `last_error`；`running` 期间桥接周期发送心跳。
- 防停摆看门狗仅在任务待推进、无活跃 `watch`、`runtime_status` 为 `idle` 或 `error` 且 `pending_input` 为空时，按防抖窗与冷却间隔自动抽动；同一任务状态轮次最多自动抽动 2 次，达到上限后记录 `session_stalled` 并唤醒架构师，绝不无限烧额度；任务状态正向推进或收到架构师/人工消息后计数清零。心跳超时则标记 `disconnected` 并按事件开关推送 `session_stalled`。
- 人工/架构师可随时手动抽一下（Web 抽屉「手动抽一下（Nudge）」或 CLI）：

  ```bash
  taskhub session-state <TaskID>                    # 查看运行态、末条回复摘要、错误与已抽动次数
  taskhub nudge <TaskID> --message "按计划继续"       # 手动抽动（留空 message 由服务端按状态生成催动语）
  ```

### 11.2 托管提问与答复（`ask` / `answer` / Questions 面板）

- 执行端可用 `taskhub ask <TaskID> --question "..." [--options "A,B"]` 主动向架构师提问；托管会话的宿主弹窗提问由桥接拦截并以 `source=bridge_modal` 转交架构师，架构师答复后原路回填给宿主；若 TaskHub 不可达、问题取消/升级或超过等待超时，桥接自动安全降级回宿主人工弹窗，普通手工会话完全不受影响。
- 架构师可用 CLI 或 Web 控制台「托管提问与答复（Questions）」面板答复，问答同步写入主仓 `delivery_report.md` 的问答锚点块：

  ```bash
  taskhub answer <TaskID> <Q-xx> --answer "..." [--selected "A"]
  taskhub answer <TaskID> <Q-xx> --answers-json '[{"id":"q1","selected":["A"],"custom":"..."}]'
  ```

- Web 控制台任务卡片与详情抽屉展示运行态徽章（`🟢 运行中` / `🟡 等架构师答复` / `⚪ 空闲停摆` / `🔴 停摆需介入` / `⚫ 桥接失联`）与 `已抽 N/2`，抽屉展示 `last_assistant_excerpt`、`last_error`、Nudge 按钮与问答提交表单；SSE 实时监听 `session_state_updated` / `session_nudged` / `session_stalled` / `executor_question` / `question_answered`。

### 11.3 主工作区锚定、动态 Effective Base Commit 与开发集成枝

- **首次工作区锚定触发归用户**：拆包并 `create-group` 注册 `staged` 后，由用户在自己锚定的主项目工作区做唯一一次启动触发（`taskhub start-group <GroupID>`）；此后审批、问答、停摆抽动、终验与波次 `dispatch` 均由架构师后台 `watch-group --role architect` 全权托管。
- **主工作区锚定**：托管会话归属主仓 `repo_path` 对应的工作区以共用项目记忆；`launch_session` 优先复用已有的主工作区，不把 `.worktrees/<TaskID>` 建成临时工作区；所有代码改动与测试严格限定在隔离的 `worktree_path` 内执行。
- **动态 `Effective Base Commit` 优先**：后置任务运行期以 `taskhub` 实时下发的 `Effective Base Commit`（由集成枝当前 HEAD 链式串联）为当前真实基线。
- **只合入开发集成枝，人工实测后再合主分支**：所有开发成果仅提交并合入开发集成枝 `integration_branch`（默认 `taskhub/<GroupID>`，可自定义如 `dev/<slug>`），严禁自动改动主分支；整组 `done` 后通知用户切到开发分支亲自实测，仅在用户确认可用并明确下令后才合回主分支。
- **架构师终验直修边界**：终验审读时，若为达成最终需求或衔接下游波次所需的低风险小微调，不打回返工、不多问一轮，架构师直接在任务隔离的 `worktree_path` 内当场微调并全量复验，在裁决报告中明示微调内容后调用 `approve-delivery` 一并提交；只有真实阻塞、功能缺失或业务冲突才判 `REWORK` 或交人工。

## 12. v2.0 多架构师隔离、多执行器注册与扩展开发

### 12.1 多架构师严格隔离（不做接盘）

- **归属锁定**：`create-group` 时由服务端把调用方身份写入 `groups.owner_architect`，建组后**永久不可修改**（`groups.title` 同样锁定）。身份经 `X-Taskhub-Architect` 请求头 / CLI `--architect <id>` / 环境变量 `TASKHUB_ARCHITECT_ID` 传递，继续复用本机 `~/.taskhub/architect.token`。
- **作用域隔离**：`list-groups`、`group-info`、`pending-actions`、`watch-group` 及派发/审批等操作只对本架构师名下（及 v1.0 历史无主）任务组生效；跨架构师访问返回 `403 architect_mismatch`。
- **严禁接盘**：v2.0 明确**不提供跨架构师接盘/归属转移接口**，Web 控制台也没有转移归属入口（仅提供全局查看与按架构师/执行器筛选）。
- 历史兼容：v1.0.0 老库自动幂等补列 `owner_architect` / `default_executor` / `target_executor`，空值按「无主 / 未指定」兜底，不破坏既有组。

### 12.2 多执行器注册与在线选型

- 执行器侧实现 `ExecutorAdapter` 后交给共享 `createBridgeRuntime`，启动时自动 `POST /api/v1/executors/register` 并周期心跳；断连后注册表标记 `offline`。
- 架构师发布任务前若用户**未指定执行器**，必须先查在线列表再让用户选择：

```bash
taskhub list-executors --online      # 在线执行器：executor_id / display_name / profile / kind / capabilities / active_tasks / last_seen_at
taskhub list-executors               # 含离线执行器
```

- 路由优先级：任务级 `target_executor` > 组级 `default_executor` > 未指定（历史广播兜底）；`gated` 派发前先确认目标执行器在线。
- 相关 CLI：`taskhub register-executor --id ... --name ... --profile ... --kind ... --capabilities auto_session,steer,interrupt,question_modal`、`taskhub pending-actions --architect <id>`。
- **DeepSeek Harness 多 Profile 并行识别**：同一台机器同时运行多个 DSH profile（如 `web` 与 `desktop`）时，桥接会自动探测当前 profile 并以独立执行器注册：
  - 默认按 profile 注册为 `dsh-<profile>`，展示名 `DeepSeek Harness (<profile>)`；各 profile 拥有独立的 `executor_id`、在线状态、模型目录与事件路由，互不覆盖、互不抢事件。
  - 自动探测优先级（高 → 低）：`TASKHUB_EXECUTOR_PROFILE` 环境变量 → `cordis.patch.yml` 中的 `profile` 配置 → Cordis/DSH 宿主上下文（`ctx.profile` 或配置文件路径中的 `profiles/<name>`）→ `DSH_PROFILE` / `DSH_PROFILE_NAME` / `DSH_PROFILE_DIR` → 启动参数 `--profile <name>`（不解析 `-p`）→ 当前工作目录 → 回退空。
  - 可用 `TASKHUB_EXECUTOR_PROFILE` 显式指定 profile，或在 `cordis.patch.yml` 中配置 `profile`；`TASKHUB_EXECUTOR_ID`（或配置中的 `executorId`）可手动覆盖最终 `executor_id`，显式指定优先于 profile 推导。
  - 未识别到 profile 时保持原有兼容行为：`executor_id` 仍为 `dsh`、展示名 `DeepSeek Harness`，注册载荷省略空 `profile` 字段。
  - 注册与查询：`taskhub register-executor --profile <profile>` 可写入 `profile`，`taskhub list-executors` 返回的每条执行器记录新增 `profile` 字段；Web 控制台执行器卡片展示 `profile` 徽标，筛选与 Helper 路由下拉标签在需要时附带 `[profile:<profile>]`。

### 12.3 architect-kit 与 4 个架构师客户端适配器

- `architect-kit/core/` 是唯一客户端无关核心协议：发布必带 `owner_architect`、未指定执行器必查 `list-executors --online`、双模式监听（`async_background_watch` 后台 `watch-group` 自动唤醒 / `sync_watch_or_pending_actions` 分段 `watch-group` + `pending-actions` 一键续办）。
- `architect-kit/interface.schema.json` 定义统一 `ArchitectClientAdapter` 契约（必需 `id` / `display_name` / `architect_id` / `event_loop_mode` / `skill_target` / `mcp_config`；`event_loop_mode` 枚举严格为 `async_background_watch` | `sync_watch_or_pending_actions`）。
- 本期 4 个客户端实现（**不含 OpenCode**）：`antigravity`（async）、`claude-code`（async）、`dsh`（async）、`codex`（sync，含 `~/.codex/skills/taskhub` 与 `~/.codex/config.toml` 的 `[mcp_servers.taskhub]` 接入片段）。
- 安装器按适配器声明驱动：

```bash
bash scripts/install.sh --dry-run --architects antigravity,claude-code,dsh,codex   # 打印计划，严格不写 $HOME
bash scripts/install.sh --architects all                                          # 安装全部适配器 Skill 软链
bash scripts/install.sh --architects codex --with-codex-bridge                    # 附 Codex 执行器桥接接入计划
```

- `--architects` 只接受 `architect-kit/adapters/*.json` 中存在的适配器（`architect_id` 或文件名）与 `all`；非法名称（如 `opencode`）非 0 退出且不修改 `$HOME`。
- 不传 `--architects` 时保持 v1.x 兼容行为（二进制 + `plugins/antigravity` 插件软链 + `dsh-kit` 执行端 Skill 软链）。

### 12.4 扩展开发指南：ExecutorAdapter 与 ArchitectClientAdapter

- **接入一个新执行器（`ExecutorAdapter`）**：
  1. 实现 `packages/taskhub-executor-sdk/` 冻结的 `ExecutorAdapter` 接口：`id`、`displayName`、`kind`、`capabilities`（`autoSession` / `steer` / `interrupt` / `questionModal`）、`createSession`、`sendMessage(mode)`、`cancelTurn`、`subscribeEvents`，可选 `disposeSession` / `handleQuestion`；
  2. 交给共享 `createBridgeRuntime(adapter, config)` 驱动（自动注册、定向订阅、退避重连、心跳与托管问答），无需重写桥接主循环；
  3. 参考现有实现：`plugins/dsh-taskhub-bridge/`（DSH）与 `plugins/codex-taskhub-bridge/`（Codex）。
- **接入一个新架构师客户端（`ArchitectClientAdapter`）**：
  1. 在 `architect-kit/adapters/` 新增一份满足 `interface.schema.json` 的 `<id>.json`（声明 `architect_id`、`event_loop_mode`、`skill_target`、`mcp_config`）；
  2. 必要时新增薄的客户端技能目录引用 `architect-kit/core`，**不得改写核心协议**；
  3. `scripts/install.sh --architects <id>` 会自动按适配器 JSON 驱动安装；补充对应 dry-run 正/坏样本测试即可；
  4. **无需修改 TaskHub Go 核心或 Web 控制台**。
- **未来接入 OpenCode**：本期明确不包含 OpenCode 架构师与执行器；未来接入只需**实现对应接口**——执行器侧新增一个 `ExecutorAdapter` 实现交给 `createBridgeRuntime`，架构师侧新增一份 `architect-kit/adapters/opencode.json` 适配器声明（满足 Schema）——不需要改动 `architect-kit/core/` 或 TaskHub 核心。
- **红线**：`plugins/antigravity/` 目录内严禁出现任何执行器品牌字样（`deepseek` / 独立词 `dsh` / `dshwork`，大小写不敏感），插件技能保持 100% 执行器无关，只通过 `list-executors` 与中立协议协作。

### 12.5 v2.0 验证命令

```bash
python3 scripts/test_scripts.py                      # 含新增 --architects 正常/坏样本测试
python3 .tasks/.../G261226-001-T05-architect-kit-and-installer/verify_v20_architect_kit.py
! grep -rniE "deepseek|\bdsh\b|dshwork" plugins/antigravity/
```

## 13. Helper 辅助与回归测试助手（v2.1）

TaskHub 引入独立于正式任务 DAG 与双闸门的 Helper 子系统：把需要语义理解、大量 Token 且容易污染主模型上下文的查证、核查、排障与回归测试工作，经 TaskHub Core（唯一 Broker）转发给执行器侧独立三元组模型，在只读或只测不改的受控环境中完成。执行器零写权限，只回传全量答案、访问文件、命令输出与轨迹，由 Broker 统一落盘，主模型只收到紧凑结论。

### 13.1 4+1 工具与 CLI

| 工具 | 模式 | 典型场景 |
|---|---|---|
| `helper_inspect` | 只读 | 代码摸底、影响面排查、Git 历史考古、第三方源码/问答查证 |
| `helper_review` | 只读 | 大 diff 核对、长计划初筛、跨端一致性巡检、并行冲突梳理、代码体检初筛 |
| `helper_test` | 只测不改 | 整组任务合并后的统一回归测试与需求级集成实测 |
| `helper_triage` | 只读 / 可复现时只测不改 | 长日志根因定位、死胡同试错与最小复现 |
| `helper_configure` | 配置 | 查看/设置当前架构师的独立 Helper 路由三元组（执行器 → 模型 → 推理强度） |

- 架构师 MCP 暴露上述 5 个工具；CLI 提供 `taskhub helper inspect|review|test|triage --repo <path> --prompt <text> ...`、`taskhub helper configure --executor <id> --model <id> [--provider <p>] --effort <level>`、`taskhub helper route`、`taskhub helper list [--repo <path>] [--kind ...] [--group <gid>]`、`taskhub helper show <run_id>`。
- Helper 路由与正式任务路由完全隔离，按 `architect_id` 独立保存；未配置时返回 `helper_not_configured`，须按「执行器（仅 `capabilities.helper == true` 的在线执行器）→ 模型 → 推理强度」三步选型，无静默默认。
- 整组任务全部合入开发集成枝后、向用户汇报交付前，对涉及功能联动或非平凡改动的任务组调用 `helper_test` 针对整组 `DESIGN.md` / `MANIFEST.md` 跑统一回归与需求级集成测试，核查 `workspace_mutated == false` 与测试退出码后再交付。

### 13.2 Broker 全量落盘与防污染

- 执行器侧零写权限：`answer`、`transcript`、`accessed_files`、`commands`、`raw_artifacts`、`usage` 全量经 `POST /api/v1/helper/runs/{run_id}/result` 回传，由 Broker 统一落盘到 `<repo_path>/.tasks/_helper/runs/<run_id>/`（`result.md`、`accessed_files.json`、`commands.json`、`transcript.jsonl`、`raw/` 等），`.tasks/` 不入 Git。
- 执行器认领（`POST /api/v1/helper/runs/{run_id}/claim`）防多实例重复执行，5s 无人认领快速失败，多实例抢占失败返回 409；取消或超时立刻经 SSE `helper_cancel` 抢占中止。
- `test` 模式（`helper_test` 与复现模式下的 `helper_triage`）执行前后由 Broker 采样 `git status`，工作区被修改时准确标记 `workspace_mutated: true` 并在结果与 Web 复核页告警。

### 13.3 独立 `HelperExecutor` 接口与双实现

- `packages/taskhub-executor-sdk` 定义独立 `HelperExecutor` 接口（`id`、`execute(request, context)`、可选 `dispose()`）、`validateHelperExecutor()` 契约校验、提示词模板与独立 Helper 并发池；运行时提供 `helperExecutor` 时自动注册 `capabilities.helper = true`。
- DSH 桥接实现 `DSHHelperExecutor`，Codex 桥接实现 `CodexHelperExecutor`（`sandbox: read-only` + `approvalPolicy: never`）；两者均不阻塞审批/提问弹窗、绑定会话级模型路由、响应 `AbortSignal` 立即中止，并由 SDK 统一完成 `claim` / `result` 全量回传。

### 13.4 Web「Helper 助手」复核页与已终止任务组终态

- Web 顶栏新增「Helper 助手」独立页签：执行器卡片展示 `helper` 能力徽标；路由配置卡片按在线且声明 `helper` 能力的执行器联动模型/推理强度并保存路由；运行历史支持按类型、状态、仓库与任务组筛选并提示 `workspace_mutated`；点击记录打开复核区，含 `result`（`result.md`）、`files`（访问文件与原始片段）、`commands`（命令与退出码/输出）、`transcript`（完整轨迹）四个子 Tab。
- 「已终止」终态收敛：当任务组内已无任何可运行/进行中/待升级任务且存在 `cancelled` 任务（其余仅为 `done`/`cancelled` 或因上游已终止而永久阻塞的 `blocked`）时，DAG 自动原子将 `groups.status` 收敛为 `abandoned` 并写入 `group_abandoned` 事件；Web 控制台「未完成」「进行中」不再显示已终止组，并新增独立的「已终止（`abandoned`）」终态标签准确计数与筛选。

## 14. v0.1.1 可用化收口（版本规则 / 统一配置 / 新 CLI / 模块化控制台）

### 14.1 三段式版本号与版本真值源

- 版本号唯一真值源是仓库根目录 `VERSION`（当前 `0.1.1`），采用 `MAJOR.MINOR.PATCH` 三段式；**默认只递增第三位修订号（`+1`）**。
- 发版时执行 `bash scripts/bump-version.sh`（默认第三位 `+1`，可选 `--minor` / `--dry-run`），随后重新构建安装；构建脚本通过 `-ldflags` 注入 `daemon.Version` 与 `daemon.Commit`，`taskhub version` / `taskhub status` / `taskhub doctor` 均显示真实版本。
- 守护进程版本与 CLI 版本不一致时，`taskhub status` / `doctor` 会提示执行 `taskhub restart`；也可在 `config.json` 开启 `auto_restart_on_version_drift` 自动重启。

### 14.2 统一主配置 `~/.taskhub/config.json`

- 统一收口运行时配置，优先级为 **CLI / 环境变量 > `~/.taskhub/config.json` > 内置默认值**。
- 主要字段：`addr`、`default_dispatch_mode`（`gated` / `auto`）、`scope_enforcement`（`warn` / `strict`）、`max_parallel_tasks`、`auto_restart_on_version_drift`；`watchdog`（`idle_grace_ms` / `max_auto_nudges` 等）、`helper`（`max_concurrency` / `artifact_retention_days` / `artifact_max_keep` 等）、`log`（`max_size_mb` / `max_backups`）、`retention`（`event_retention_days`）。
- CLI：`taskhub config show` 查看当前配置与文件路径，`taskhub config set <key> <value>` 修改（守护在线时走 `PUT /api/v1/config` 热更新，离线时校验后直接写盘）；Web 控制台「容灾与系统诊断 → 主配置管理」同样支持可视化编辑与热更新。

### 14.3 仓库级 `.taskhub.yml`（Worktree 初始化与护栏）

- 在业务仓库根目录放置可选 `.taskhub.yml`（支持 `.taskhub.yaml` / `.taskhub.json`），声明创建任务 worktree 后自动执行的准备工作与禁改护栏：

```yaml
isolation_mode: worktree
worktree:
  copy_files: [".env.local"]
  symlink_paths: ["node_modules"]
  init_submodules: true
  post_create_cmd: "make bootstrap"
  post_create_timeout_sec: 120
guardrails:
  protected_paths: [".tasks/**", "verify_*.py"]
```

- `submit-verify` 会以确定性规则校验实际改动文件是否在已批准 Scope 内、是否触碰 Guardrail：`scope_enforcement=warn` 记录并放行，`strict` 返回 409 `scope_violation` 拒绝；校验结果持久化并在 Web 控制台展示。

### 14.4 新增运维 CLI

| 命令 | 用途 |
|---|---|
| `taskhub doctor [--repo <path>]` | 一键体检：二进制/守护版本与漂移、Token、数据库、git、执行器、配置，并给出可复制修复命令 |
| `taskhub restart` | 平滑重启守护进程，切换新版本二进制 |
| `taskhub logs [-n 200] [--local]` | 查看守护进程日志（默认走控制面，不可达或 `--local` 直读本地 `daemon.log`） |
| `taskhub prune [--older-than 30d] [--dry-run]` | 清理过期事件与 Helper 留痕（`--dry-run` 只统计不删除） |
| `taskhub backup [--out <path>]` | 在线热备份 SQLite 数据库，缺省写入 `<home>/backups/` |
| `taskhub config [show \| set <key> <value>]` | 查看或修改 `~/.taskhub/config.json` |
| `taskhub finish-group <group_id> [--target <branch>] [--strategy merge\|squash\|ff-only] [--delete-branch]` | 将已 `done` 任务组的开发集成枝合入目标分支并收口 |
| `taskhub <cmd> --format json\|pretty\|table` | 全局输出格式（默认 `json`，`table` 对列表类输出对齐 ASCII 表格） |

### 14.5 Web 控制台新面板与离线模块化

- 前端拆分为 `core/web/modules/` 下的独立离线 JS 模块（`dag_graph.js` / `diff_viewer.js` / `ops_panel.js` / `metrics_panel.js`），经 `//go:embed` 打包并由 `GET /modules/{name}` 提供，零 npm / 零构建工具。
- **任务全景页**：顶部新增「效能与成本度量」卡片（`GET /api/v1/metrics`），展示完成率、一次通过率、返工/打回/抽动与正式任务 / Helper Token 用量。
- **任务组详情页**：新增真实 SVG DAG 依赖拓扑（Kahn 分层、状态着色、箭头连线、悬停高亮上下游、点击进入子任务）、效能/Token 度量卡片（`GET /api/v1/groups/{id}/metrics`，含各阶段耗时条与预算告警）与分文件可折叠 Patch Diff（`GET /api/v1/groups/{id}/diff` + Scope/Guardrail 徽标）。
- **子任务详情页**：新增分文件 Patch Diff（`GET /api/v1/tasks/{id}/diff`）与 Scope/Guardrail 校验徽标（展示越界文件与护栏违规路径）。
- **容灾与系统诊断页**：新增主配置管理（`GET/PUT /api/v1/config`）、守护日志尾随（`GET /api/v1/ops/logs`）、数据清理（Dry Run / Prune）与热备份（Backup）卡片。
- **单向推送页**：新增 `shell_hook` 图形化增删改编辑器（`event` / `command` / `timeout_sec`），随 `PUT /api/v1/notifiers` 保存生效。

### 14.6 Git 提交身份前置校验与执行器自报

- **杜绝虚假回退身份**：核心彻底移除任何伪造的默认作者（如 `TaskHub <taskhub@local>`）；所有 Git 提交/合并必须使用真实的 `git config user.name` + `user.email`，或由用户通过 `--git-user-name` / `--git-user-email`（或环境变量 `TASKHUB_GIT_USER_NAME` / `TASKHUB_GIT_USER_EMAIL`）显式提供的临时身份。
- **执行器启动自报（面向远端执行器）**：执行器注册 `POST /api/v1/executors/register` 时自动探测并上报 `git_identity`（`configured` / `name` / `email` / `source`），持久化并在 `taskhub list-executors` 与 Web 控制台执行器卡片上直观展示。
- **全流程最前置校验**：`taskhub doctor`、`start-group`、`dispatch`、`approve-delivery` 与 `finish-group` 均前置校验目标执行器与目标仓库的 Git 身份；若缺失立即以 `400 missing_git_identity` 拦截并给出全局配置命令或临时覆盖参数。
- **执行器负责代码提交**：执行器在隔离 worktree 分支完成施工并自测后，使用自身真实 Git 身份（或临时覆盖身份）直接提交变更；架构师终验通过执行 `approve-delivery` 时保留执行器的原始提交作者信息并合入集成枝。

## 15. 开发验证

```bash
# 构建脚本、安装脚本 dry-run 与校验和自测（含 --architects 正常/坏样本）
python3 scripts/test_scripts.py
# Go 核心单元测试（启用竞态检测，需 C 编译器）
(cd core && go test -race ./...)
# DSH 桥接插件测试
node --test plugins/dsh-taskhub-bridge/test/bridge.test.mjs
# v2.0 架构师套件验收裁判（在任务隔离 worktree 根目录运行）
python3 .tasks/.../verify_v20_architect_kit.py
```

## 16. 常见问题

- **`taskhub: command not found`**：确认 `~/.local/bin`（Windows 为 `%USERPROFILE%\.local\bin`）已加入 PATH，或直接使用完整路径运行。
- **插件安装失败**：`dsh plugin --profile <web|desktop> add` 的路径必须指向存在 `package.json`、`cordis.patch.yml` 与 `lib/index.js` 的 `plugins/dsh-taskhub-bridge` 目录；复制脚本打印的绝对路径。
- **企微推送无响应**：先点击「发送测试消息」检查 Webhook URL、机器人在群内且网络可达；再看「最近投递台账」的错误码，并确认「启用出站推送总开关」与对应事件开关已打开。
- **旧插件软链/联接替换**：安装脚本只会替换已有软链或目录联接；若目标是真实目录，请先手工备份并移走，再重新运行安装脚本。
- **构建或子进程执行失败**：先确认 Go 1.24 可达、`GOPROXY` 可覆盖，以及 Windows 上 PowerShell 允许执行脚本；不要以弱化测试或忽略错误的方式绕过。
