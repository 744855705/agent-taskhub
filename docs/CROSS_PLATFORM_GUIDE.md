# agent-taskhub 三平台（Linux / macOS / Windows）安装与使用操作手册

> 本手册覆盖 `agent-taskhub` 全套组件的跨平台安装、启用、自检、日常使用与故障恢复，**不包含**全局规则或 DSH 个人规则维护（由你自有的规则备份机制独立管理）。

---

## 1. 三平台兼容性总览

`agent-taskhub` 核心采用零 CGO 纯 Go 单文件二进制（`modernc.org/sqlite` + `//go:embed` 离线前端），不依赖外部数据库或系统动态库；桥接插件仅用 Node.js ≥ 20 内置 API；Antigravity 插件为纯声明式技能包。

| 组件 | Linux (`amd64`) | macOS (`arm64` / `amd64`) | Windows (`amd64`) | 平台差异说明 |
|---|---|---|---|---|
| **Go 核心 `taskhub`** | ✅ 已通过 `go vet` / `-race` / ELF 编译 | ✅ 已通过 `GOOS=darwin go vet` & Mach-O 编译 | ✅ 已通过 `GOOS=windows go vet` & PE 编译 | 零 CGO，单文件即可运行 |
| **守护进程隔离与文件锁** | ✅ `Setsid` + `flock` + `kill(pid,0)` | ✅ `Setsid` + `flock` + `kill(pid,0)` | ✅ `DETACHED_PROCESS` + `LockFileEx` + `OpenProcess` | 各平台独立文件锁防双起 |
| **Git Worktree 真并行** | ✅ | ✅（自动处理 `/var -> /private/var` 软链） | ✅（支持长路径与分支名折叠） | 需本机已安装 Git |
| **Web 看板与 `--open`** | ✅ `xdg-open` | ✅ `open` | ✅ `rundll32 url.dll,FileProtocolHandler` | 仅监听 `127.0.0.1:7420` |
| **企业微信单向推送** | ✅ Webhook + 自建机器人 WS | ✅ Webhook + 自建机器人 WS | ✅ Webhook + 自建机器人 WS | 纯 Go 网络实现，三端一致 |
| **系统桌面通知（可选）** | ✅ `notify-send` | ✅ `osascript` | ✅ PowerShell Toast | 缺失时降级记台账，不阻塞 |
| **Antigravity 插件 `plan-and-verify`** | ✅ `~/.gemini/config/plugins/plan-and-verify` | ✅ `~/.gemini/config/plugins/plan-and-verify` | ✅ `%USERPROFILE%\.gemini\config\plugins\plan-and-verify` | Windows 使用目录联接（免管理员权限） |
| **DSH 桥接插件 `dsh-taskhub-bridge`** | ✅ Web / Desktop | ✅ Web / Desktop | ✅ Desktop / Web | 预构建 `lib/` 随仓；Windows 路径忽略大小写匹配 |
| **DSH `taskhub` Skill** | ✅ `~/.dsh/skills/taskhub` | ✅ `~/.dsh/skills/taskhub` | ✅ `%USERPROFILE%\.dsh\skills\taskhub` | 与安装脚本一并软链/联接 |

---

## 2. 环境前置条件

每台要运行 `agent-taskhub` 的机器只需满足：

1. **Git**：任意现代版本（支持 `git worktree`），已在 `PATH` 中；
   - Windows 建议开启长路径支持（避免深层 worktree 路径超 260 字符）：
     ```powershell
     git config --global core.longpaths true
     ```
2. **Go `1.24`（仅源码编译时需要，与 `core/go.mod` 一致）**：
   - 若不想在每台机器装 Go，可在任意一台已装 Go 的机器执行交叉编译脚本，把 `dist/` 下对应平台的单个二进制直接拷到目标机器（见 §3.4）；
3. **Antigravity**（架构师侧）与 **DeepSeek Harness**（Web 或 Desktop，执行侧；Node.js ≥ 20，Desktop 已自带内置运行时）。

---

## 3. 分平台安装步骤

先将本仓库克隆到本机任意固定目录（下文以 `<REPO>` 代称，例如 Linux/macOS 的 `~/agent-plugin/agent-taskhub`，Windows 的 `C:\Users\<你>\agent-plugin\agent-taskhub`）：

```bash
git clone git@github.com:744855705/agent-taskhub.git
cd agent-taskhub
```

> **重要**：因为安装脚本使用**软链 / 目录联接**指向仓库内的插件与 Skill，后续不要随意移动或删除 `<REPO>` 目录；拉取新代码后重新执行安装脚本即可原地升级。

### 3.1 Linux 安装

```bash
cd <REPO>

# 1) 可选：先干跑预览，不修改任何文件
bash scripts/install.sh --dry-run

# 2) 一键编译安装 taskhub 二进制 + Antigravity 插件软链 + DSH taskhub Skill 软链
bash scripts/install.sh

# 3) 确保 ~/.local/bin 在 PATH 中（若尚未写入 ~/.bashrc 或 ~/.zshrc）
export PATH="$HOME/.local/bin:$PATH"
```

安装落盘位置：
- 二进制：`~/.local/bin/taskhub`
- Antigravity 插件：`~/.gemini/config/plugins/plan-and-verify` → `<REPO>/plugins/antigravity`
- DSH Skill：`~/.dsh/skills/taskhub` → `<REPO>/dsh-kit/skills/taskhub`

### 3.2 macOS 安装（Apple Silicon / Intel 通用）

```bash
cd <REPO>

# 1) 可选：先干跑预览
bash scripts/install.sh --dry-run

# 2) 一键编译安装（兼容 macOS 自带 Bash 3.2 与 BSD 工具链）
bash scripts/install.sh

# 3) 将 ~/.local/bin 加入 ~/.zshrc（如尚未加入）
echo 'export PATH="$HOME/.local/bin:$PATH"' >> ~/.zshrc
source ~/.zshrc
```

安装落盘位置与 Linux 完全一致：
- 二进制：`~/.local/bin/taskhub`
- Antigravity 插件：`~/.gemini/config/plugins/plan-and-verify` → `<REPO>/plugins/antigravity`
- DSH Skill：`~/.dsh/skills/taskhub` → `<REPO>/dsh-kit/skills/taskhub`

> **macOS 提示**：若直接拷贝预编译二进制 `taskhub-darwin-arm64` / `taskhub-darwin-amd64` 遇到 Gatekeeper 拦截，可执行 `xattr -d com.apple.quarantine ~/.local/bin/taskhub` 放行。

### 3.3 Windows 安装（PowerShell 5.1 / PowerShell 7 通用）

```powershell
cd <REPO>

# 1) 可选：先干跑预览
powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1 -DryRun

# 2) 一键编译安装（使用目录联接 Junction，无需管理员权限或开发者模式）
powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1

# 3) 将 %USERPROFILE%\.local\bin 永久加入用户 PATH（重启终端生效）
$binDir = "$HOME\.local\bin"
$userPath = [Environment]::GetEnvironmentVariable("Path", "User")
if ($userPath -notlike "*$binDir*") {
    [Environment]::SetEnvironmentVariable("Path", "$binDir;$userPath", "User")
}
$env:Path = "$binDir;$env:Path"
```

安装落盘位置：
- 二进制：`%USERPROFILE%\.local\bin\taskhub.exe`
- Antigravity 插件：`%USERPROFILE%\.gemini\config\plugins\plan-and-verify` → `<REPO>\plugins\antigravity`
- DSH Skill：`%USERPROFILE%\.dsh\skills\taskhub` → `<REPO>\dsh-kit\skills\taskhub`

> **Windows 权限说明**：脚本使用 NTFS 目录联接（`Junction`）而非 `SymbolicLink`，普通用户账号直接可建；若目标路径已存在真实文件夹（非联接），脚本会主动报错中止，绝不删除原有内容。

### 3.4 免装 Go 的预编译分发方式（可选）

若只在 1 台机器装了 Go，可一次性编出全平台 4 个单文件产物：

```bash
# Linux / macOS
bash scripts/build-all.sh
# Windows PowerShell
powershell -ExecutionPolicy Bypass -File .\scripts\build-all.ps1
```

产物位于 `<REPO>/dist/`（含 `SHA256SUMS.txt`）：
- `taskhub-linux-amd64` → 拷到目标 Linux 的 `~/.local/bin/taskhub` 并 `chmod +x`
- `taskhub-darwin-arm64` / `taskhub-darwin-amd64` → 拷到目标 macOS 的 `~/.local/bin/taskhub` 并 `chmod +x`
- `taskhub-windows-amd64.exe` → 拷到目标 Windows 的 `%USERPROFILE%\.local\bin\taskhub.exe`

再按上文手动建好 `plan-and-verify` 与 `taskhub` Skill 两条软链/联接即可（无需在目标机安装 Go）。

---

## 4. 安装并启用 DSH 桥接插件（Web 与 Desktop 分开操作）

`plugins/dsh-taskhub-bridge` 已随仓携带预构建 `lib/index.js` 与 `cordis.patch.yml`，安装无需额外依赖。

> **两条关键说明**（三平台通用）：
> 1. `dsh plugin add` 正常退出后，DSH 会**自动**将带 `dsh.bundle` 的 `dsh-taskhub-bridge` 写入对应 profile 的 `dsh.profile.bundles`（无需手工改 `package.json`）；仅在异常中断或曾手动禁用过时才需要检查 `dsh.profile.bundles`。
> 2. **pnpm v12 秒装参数**：若本机 `pnpm` ≥ 12（如 `pnpm 12.21.0`），普通 `add` 会联网把现有 `pnpm-lock.yaml` 里所有历史包重新做一遍供应链策略核验（`Verifying lockfile against supply-chain policies`），在镜像源下可能卡很久。因为 `dsh-taskhub-bridge` 是**本地零依赖包**，加上 `--trust-lockfile --offline` 即可跳过联网重验、秒级完成。
> 3. **Web profile 与 Desktop profile 互相独立**，按你实际使用的端分别安装即可（也可以两端都装，桥接内置原子 `launch-lease`，双开不会重复建对话）。

### 4.1 DSH Web 端（Linux / macOS / Windows）

```bash
# pnpm v12+ 推荐（本地零依赖，跳过历史 lockfile 联网供应链重验，秒级完成）：
dsh plugin --profile web add --trust-lockfile --offline "<REPO 绝对路径>/plugins/dsh-taskhub-bridge"

# 若使用的是 pnpm v10/v11（无 --trust-lockfile 参数）：
dsh plugin --profile web add --offline "<REPO 绝对路径>/plugins/dsh-taskhub-bridge"
```

安装完成后重启 DSH Web 即可生效（可在 `~/.dsh/profiles/web/package.json` 的 `dsh.profile.bundles` 确认已自动出现 `"dsh-taskhub-bridge"`）。

### 4.2 DSH Desktop 桌面端（Windows 重点 / macOS / Linux）

DSH Desktop 使用保留的 `desktop` profile，**npm 全局安装的普通 `dsh` 命令不允许管理 `desktop` profile**，必须严格按以下 4 步操作：

1. **先启动一次 DeepSeek Harness Desktop**（确保 `$DSH_HOME/profiles/desktop` 目录已初始化）；
2. **注册 Desktop 内置终端命令**：在 Desktop 顶部菜单点击 **应用菜单 → 管理 dsh 命令… → 安装**，然后新开一个终端确认 `dsh --version` 可用；
3. **完全退出 Desktop**（非常重要！否则 `dsh plugin --profile desktop` 会报错拒绝操作）：
   - Windows：右键系统托盘图标 → **退出 DeepSeek Harness**（只点窗口 `×` 只是最小化到托盘，不算退出）；
   - macOS：`⌘Q` 完全退出；
   - Linux：菜单或托盘选择 **退出**；
4. **安装并启用桥接插件，再重新启动 Desktop**：
   ```powershell
   # Windows PowerShell 示例（Linux/macOS 将路径换成正斜杠绝对路径）
   dsh plugin --profile desktop add "C:\Users\<你>\agent-plugin\agent-taskhub\plugins\dsh-taskhub-bridge"
   ```
   然后打开 `%USERPROFILE%\.dsh\profiles\desktop\package.json`（Linux/macOS 为 `~/.dsh/profiles/desktop/package.json`），确认 `dsh.profile.bundles` 数组中包含 `"dsh-taskhub-bridge"`（若无则追加并保存），随后重新打开 DeepSeek Harness Desktop。

---

## 5. 安装后 5 步快速自检

在目标机器上依次执行以下 5 步，全部绿灯即表示该平台可投入实战：

```bash
# 1) 核验二进制可用
taskhub --help

# 2) 拉起独立后台守护进程并检查健康状态（自动生成 ~/.taskhub/{architect,executor}.token 与 SQLite）
taskhub up
taskhub status
# 预期：healthy=true，监听 127.0.0.1:7420

# 3) 打开本地离线 Web 控制台
taskhub ui --open
# 或手工访问 http://127.0.0.1:7420
```

4. **配置单向企业微信推送**：在 Web 看板切换到「推送 / 绑定」页，选择 `wecom-webhook`（填入群机器人 Webhook）或 `wecom-aibot`（扫码绑定自建机器人），点「发送测试消息」确认手机端收到推送（严格单向，不接收手机指令）。
5. **核验双端插件加载**：
   - **Antigravity**：重启或刷新后，应能识别 `plan-and-verify`（v0.5.0）的 `plan-split`、`verify-audit`、`rescue-patch` 三个技能；
   - **DSH**：重启 DSH（Web 或 Desktop）后，在 Web 看板顶部或运行日志中应能看到 `taskhub-bridge` 连上 `/api/v1/events/launcher`（首次 `taskhub start-group` 时可立即验证同级对话自动弹出）。

---

## 6. 日常标准使用操作流

日常开发你只需要和 **Antigravity（架构师）** 对话，偶尔看一眼 `http://127.0.0.1:7420` 看板即可，无需手工和各个执行器窗口来回粘贴：

1. **讨论需求并直接调用原生 `/taskhub` Skill（Antigravity 侧）**：
   - 先在 Antigravity 正常讨论需求直到定稿；
   - 定稿后在客户端直接点选/输入 **`/taskhub`**：先做拆包性价比评估、确认目标主工作区路径，按日期组号 **`G<YYMMDD>-<NNN>`**（如 `G261225-001`）生成零上下文自包含 `MANIFEST.md` 与任务包并持久化登记为 `staged` 暂存组，随后弹窗问你 **「立即开始执行」** 或 **「暂时存储（暂存）」**；
   - **任意空白新对话拉起暂存组**：直接输入不带参数的 **`/taskhub`**，自动读取 TaskHub 中全部暂存组并弹窗让你选择启动哪一个（若同工作区已有运行中任务组，会弹窗三选一：立即并行 / 等待完成后启动 / 回到暂存）。
2. **架构师主动发车 + 后台全自动托管**：
   - 你在问答中确认开始后，Antigravity 主动执行 `taskhub start-group <GroupID> [--base-commit <HEAD>]` 并挂起后台 `taskhub watch-group <GroupID> --role architect`；
   - `dsh-taskhub-bridge` 在 DSH 中复用目标**主仓工作区**自动拉起同级普通对话 `[<GroupID>-T01]`，代码改动严格隔离在 `.worktrees/<TaskID>` 内。
3. **Web 看板三维点击筛选与备注管理（`http://127.0.0.1:7420`）**：
   - 支持**工作区（点击药丸）× 状态（默认「未完成」，默认隐藏已完成组）× 日期（今天/近3天/近7天/近30天快捷点选 + 原生点选日历区间）**三维联动筛选；
   - 任务组标题建组后锁定不可改，人类备注支持行内点击随时修改；未启动的 `staged` 暂存组支持一键删除；已完成组支持默认折叠、点击展开。
3. **自动执行、看门狗防停摆与托管问答**：
   - 执行器提交计划 → 架构师审范围后 `approve-plan` → 执行器在隔离 worktree 内施工并 `submit-verify`；
   - 途中若执行器有疑问弹窗或调用 `taskhub ask`，桥接自动拦转架构师 `taskhub answer` 回填（不打扰你）；
   - 途中若执行器静默停摆，后端看门狗按真实 `idle`/`error` 状态精准自动抽动最多 2 次，仍抽不动则熔断推 `session_stalled` + 企微提醒；你在 Web 看板也可随时点「手动抽一下」。
4. **终验、微调直修与渐进推送下游**：
   - 架构师在 `worktree_path` 内独立复跑验收脚本，小范围边界微调直接顺手修好复验，随后 `approve-delivery` 自动提交并合入开发集成枝 `taskhub/G00x`；
   - 确认上游已合入后，架构师执行 `taskhub dispatch G00x` 基于集成枝最新 HEAD 派发下一波下游任务（动态 `Effective Base Commit`）。
5. **人工实测开发集成枝 → 放行合入 `main`**：
   - 整组任务全部合入开发集成枝后，你切到 `taskhub/G00x` 亲自实测验证；
   - 确认可用后，由你明确下令让架构师将开发集成枝合入 `main` 并清理分支、关闭任务组（系统绝不自动合入 `main`）。

---

## 7. 常用运维命令速查与排错

### 常用命令

```bash
taskhub status                                   # 查看守护进程 PID、端口与健康状态
taskhub ui [--open]                              # 拉起守护进程并打印/打开看板地址
taskhub down                                     # 安全停止独立守护进程
taskhub recover                                  # 断联/重启后对账并补交离线 .pending_submit.json
taskhub dispatch <GroupID> [--task <TaskID>]     # 门控模式下显式推送就绪波次/单任务
taskhub send <TaskID> --message "..."            # 架构师向执行端发送自由指令
taskhub nudge <TaskID>                           # 手动抽动停摆的执行会话
taskhub session-state <TaskID>                   # 查看真实运行态、末条回复摘要与抽动计数
taskhub answer <TaskID> <Q-xx> --answer "..."    # 答复执行端托管提问
```

### 常见跨平台排错

| 现象 | 原因与处理 |
|---|---|
| 安装桥接时卡在 `Verifying lockfile against supply-chain policies (N entries)...` | 本机 `pnpm` 为 v12+，正在逐条联网重验 `pnpm-lock.yaml` 里的全部历史包（与零依赖本地插件无关）。直接中止后改跑 `dsh plugin --profile web add --trust-lockfile --offline "<路径>"` 即可秒级完成（若之前中断残留 `.plugin-manager/run.json`，PID 已退出时 DSH 会自动清理）。 |
| `dsh plugin --profile desktop add` 报错提示未初始化或不能用 npm CLI | 必须先启动 Desktop 一次、通过 **应用菜单 → 管理 dsh 命令…** 安装 Desktop 内置 `dsh`、并**完全退出 Desktop（含 Windows 托盘退出）** 后再执行。 |
| 桥接插件已 `add`，但 `start-group` 后 DSH 没自动开新对话 | 检查 `~/.dsh/profiles/<profile>/package.json`（Windows 为 `%USERPROFILE%\.dsh\profiles\<profile>\package.json`）的 `dsh.profile.bundles` 是否已加入 `"dsh-taskhub-bridge"`，改完重启 DSH；同时执行 `taskhub status` 确认守护进程在跑且 `~/.taskhub/executor.token` 存在。 |
| Windows PowerShell 报错“无法加载文件，因为在此系统上禁止运行脚本” | 使用命令 `powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1` 运行即可，无需放宽全局执行策略。 |
| Windows 下 `git worktree` 报路径过长 | 运行 `git config --global core.longpaths true`，并尽量将项目仓放在较短路径（如 `C:\work\...`）。 |
| Antigravity 长时间会话断开导致 `watch-group` 中断 | 任务状态全部持久化在 `~/.taskhub/taskhub.db`，重开对话发一句「继续托管 `<GroupID>`」即可无缝续接，零丢进度。 |
| 守护进程意外中断期间执行器完成了提交 | 运行 `taskhub up && taskhub recover`，自动把 worktree 内离线暂存的 `.pending_submit.json` 补交回状态机。 |

---

## 8. 升级与彻底卸载

### 升级（三平台通用）

```bash
cd <REPO>
git pull
# Linux / macOS
bash scripts/install.sh
# Windows PowerShell
powershell -ExecutionPolicy Bypass -File .\scripts\install.ps1
# 如有运行中的旧守护进程，重启使其加载新版二进制
taskhub down && taskhub up
```

### 彻底卸载

1. 停止守护进程：`taskhub down`
2. 从 DSH 移除桥接插件：在对应 `package.json` 的 `dsh.profile.bundles` 删除 `"dsh-taskhub-bridge"`，再执行 `dsh plugin --profile <web|desktop> remove dsh-taskhub-bridge`
3. 删除二进制与软链/联接：
   - **Linux / macOS**：`rm -f ~/.local/bin/taskhub ~/.gemini/config/plugins/plan-and-verify ~/.dsh/skills/taskhub`
   - **Windows PowerShell**：
     ```powershell
     Remove-Item -Force "$HOME\.local\bin\taskhub.exe"
     [System.IO.Directory]::Delete("$HOME\.gemini\config\plugins\plan-and-verify", $false)
     [System.IO.Directory]::Delete("$HOME\.dsh\skills\taskhub", $false)
     ```
4. （可选）清空本地数据库与配置：删除 `~/.taskhub/`（Windows 为 `%USERPROFILE%\.taskhub\`）。

---

## 9. v0.1.1 可用化速查（版本规则 / 配置 / 新 CLI / 控制台）

### 9.1 三段式版本号与升级

- 仓库根 `VERSION` 是版本唯一真值源（当前 `2.0.0`），格式固定为 `MAJOR.MINOR.PATCH`；默认只递增第三位修订号（`+1`）。
- 发版执行 `bash scripts/bump-version.sh`（默认 patch，可用 `--minor` / `--dry-run`），重新运行 `scripts/install.sh`（Windows 为 `install.ps1`）即可让新二进制与守护进程版本一致；构建脚本会通过 `-ldflags` 注入真实版本与提交号。
- 升级后如发现守护进程版本漂移，执行 `taskhub restart` 平滑重启；也可先跑 `taskhub doctor` 一键体检并复制它给出的修复命令。

### 9.2 统一主配置与仓库级配置

- `~/.taskhub/config.json` 统一承载 `addr`、`default_dispatch_mode`、`scope_enforcement`、`max_parallel_tasks`、`auto_restart_on_version_drift`、看门狗 / Helper / 日志轮转 / 数据保留策略；优先级为 **CLI / 环境变量 > `config.json` > 默认值**。
- 查看/修改：`taskhub config show`、`taskhub config set <key> <value>`（守护在线时热更新，离线直接校验写盘）；Web 控制台「容灾与系统诊断 → 主配置管理」可可视化保存并即时生效。
- 业务仓库根可选 `.taskhub.yml`（也支持 `.taskhub.yaml` / `.taskhub.json`）：配置 `worktree.copy_files` / `symlink_paths` / `init_submodules` / `post_create_cmd` 与 `guardrails.protected_paths`；提交终验时按 `scope_enforcement`（`warn` 记录放行 / `strict` 409 拒绝）执行确定性 Scope/Guardrail 校验。

### 9.3 新增运维命令

```bash
taskhub doctor [--repo <path>]        # 版本/守护/Token/数据库/git/执行器/配置一键体检
taskhub restart                       # 平滑重启守护进程（切换新版本二进制）
taskhub logs [-n 200] [--local]       # 查看 daemon.log 末尾日志（不可达或 --local 直读本地）
taskhub prune [--older-than 30d] [--dry-run]  # 清理过期事件与 Helper 留痕
taskhub backup [--out <path>]         # 在线热备份 SQLite 数据库
taskhub config [show | set <k> <v>]   # 查看/修改 ~/.taskhub/config.json
taskhub finish-group <GroupID> [--target <branch>] [--strategy merge|squash|ff-only] [--delete-branch]
taskhub <command> --format json|pretty|table  # 全局输出格式（默认 json）
```

### 9.4 Web 控制台新面板（纯离线）

- 前端已拆分为 `core/web/modules/` 下独立 JS 模块（DAG 图、Patch Diff、运维面板、效能度量），经 `//go:embed` 打包并由 `GET /modules/{name}` 提供，不依赖任何外网 CDN 或前端构建工具。
- **任务全景页**：新增效能与成本度量卡片（完成率、一次通过率、返工/打回/抽动、正式任务与 Helper Token 用量）。
- **任务组详情页**：新增 SVG DAG 拓扑（悬停高亮上下游、点击进入子任务）、组级效能度量与阶段耗时条、分文件可折叠 Patch Diff 与 Scope/Guardrail 徽标。
- **子任务详情页**：新增分文件 Patch Diff 与 Scope/Guardrail 校验徽标。
- **容灾与系统诊断页**：新增主配置管理、守护日志尾随、数据清理（Dry Run / Prune）与热备份卡片。
- **单向推送页**：新增 `shell_hook` 图形化增删改编辑器。
