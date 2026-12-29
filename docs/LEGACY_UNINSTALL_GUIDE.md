# 旧版（v1.x / v2.x 本机脚本版）TaskHub 彻底卸载指南

> **适用范围**：通过仓库内 `scripts/install.sh`、`scripts/install.ps1`、`scripts/install-executors.sh`、`scripts/install-executors.ps1` 安装的旧版本机 TaskHub。  
> **安全提示**：本指南仅删除旧版 TaskHub 的进程、二进制、软链/目录联接与配置条目，**不会删除你本地的代码仓库源码**。

---

## 1. 停止正在运行的后台进程

先优雅停止旧版 TaskHub 守护进程与 Codex 执行器桥接进程：

```bash
# Linux / macOS / Windows PowerShell 通用
taskhub down
codex-taskhub-bridge down   # 如安装过 Codex 执行器桥接
```

若命令已不可用，手动确认 7420 端口与相关进程已退出：
- **Linux / macOS**：`pgrep -af "taskhub|codex-taskhub-bridge"`（如仍有残留，用 `kill <PID>` 结束）
- **Windows (PowerShell)**：`Get-Process taskhub -ErrorAction SilentlyContinue | Stop-Process -Force`

---

## 2. 删除本机安装的二进制命令

### Linux / macOS
```bash
rm -f "$HOME/.local/bin/taskhub"
rm -f "$HOME/.local/bin/codex-taskhub-bridge"
```

### Windows (PowerShell)
```powershell
Remove-Item -LiteralPath "$HOME\.local\bin\taskhub.exe" -Force -ErrorAction SilentlyContinue
Remove-Item -LiteralPath "$HOME\.local\bin\codex-taskhub-bridge.cmd" -Force -ErrorAction SilentlyContinue
Remove-Item -LiteralPath "$HOME\.local\bin\codex-taskhub-bridge.ps1" -Force -ErrorAction SilentlyContinue
```

---

## 3. 删除架构师与执行器 Skill / 插件软链（目录联接）

> **重要提醒**：旧版安装使用的是指向仓库源码的**软链（Linux/macOS）**或**目录联接 Junction（Windows）**。删除时只移除软链/联接本身，**切勿递归删除指向的源码目录**。

### 3.1 涉及路径清单

| 宿主 | 角色 | 路径 |
|---|---|---|
| Antigravity | 架构师插件 | `~/.gemini/config/plugins/plan-and-verify` |
| Claude Code | 架构师 Skill | `~/.claude/skills/taskhub` |
| Codex | 架构师 Skill | `~/.codex/skills/taskhub` |
| Codex | 执行器 Skill | `~/.codex/skills/taskhub-executor` |
| DeepSeek Harness (DSH) | 执行器 Skill | `~/.dsh/skills/taskhub` |
| DeepSeek Harness (DSH) | 架构师 Skill | `~/.dsh/skills/taskhub-architect` |

### 3.2 Linux / macOS（仅当为软链时安全删除）
```bash
for p in \
  "$HOME/.gemini/config/plugins/plan-and-verify" \
  "$HOME/.claude/skills/taskhub" \
  "$HOME/.codex/skills/taskhub" \
  "$HOME/.codex/skills/taskhub-executor" \
  "$HOME/.dsh/skills/taskhub" \
  "$HOME/.dsh/skills/taskhub-architect"
do
  if [ -L "$p" ]; then
    rm -f "$p"
    echo "已移除软链: $p"
  fi
done
```

### 3.3 Windows (PowerShell，仅移除 Junction 联接本身)
```powershell
$links = @(
  "$HOME\.gemini\config\plugins\plan-and-verify",
  "$HOME\.claude\skills\taskhub",
  "$HOME\.codex\skills\taskhub",
  "$HOME\.codex\skills\taskhub-executor",
  "$HOME\.dsh\skills\taskhub",
  "$HOME\.dsh\skills\taskhub-architect"
)
foreach ($p in $links) {
  $item = Get-Item -LiteralPath $p -Force -ErrorAction SilentlyContinue
  if ($null -ne $item -and (($item.Attributes -band [System.IO.FileAttributes]::ReparsePoint) -ne 0)) {
    [System.IO.Directory]::Delete($p, $false)
    Write-Host "已移除目录联接: $p"
  }
}
```

---

## 4. 移除各宿主中的 MCP 与 DSH 桥接插件配置

按你实际接入过的宿主，清理对应的配置条目：

1. **Antigravity**：编辑 `~/.gemini/settings.json`，删除 `mcpServers.taskhub` 条目。
2. **Claude Code**：执行 `claude mcp remove taskhub`（或手动编辑 `~/.claude.json` 删除 `mcpServers.taskhub`）。
3. **Codex**：编辑 `~/.codex/config.toml`，删除 `[mcp_servers.taskhub]` 配置段。
4. **DeepSeek Harness (DSH)**：
   - 编辑 `~/.dsh/profiles/<web|desktop>/cordis.yml`，删除 `id: mcp-taskhub` 条目；
   - 移除 `dsh-taskhub-bridge` 桥接插件（卸载 Desktop profile 前需先完全退出 DSH Desktop）：
     ```bash
     dsh plugin --profile web remove dsh-taskhub-bridge
     dsh plugin --profile desktop remove dsh-taskhub-bridge
     ```
   - 检查 `~/.dsh/profiles/<web|desktop>/package.json`，确保 `dsh.profile.bundles` 数组中已移除 `"dsh-taskhub-bridge"`。

---

## 5. 清理旧版运行时数据与项目内残留目录

### 5.1 清理 `~/.taskhub` 数据目录（包含旧版 SQLite、静态双 Token 与日志）
> 如需留档历史任务记录，先备份 `~/.taskhub/taskhub.db` 再删除。

- **Linux / macOS**：`rm -rf "$HOME/.taskhub"`
- **Windows (PowerShell)**：`Remove-Item -LiteralPath "$HOME\.taskhub" -Recurse -Force -ErrorAction SilentlyContinue`

### 5.2 清理项目仓库内的旧版 worktree（可选）
如果你在某个业务项目里跑过旧版 TaskHub，可进入该项目目录检查并清理残留工作树：

```bash
git worktree list
# 确认无未提交的宝贵改动后，移除旧任务 worktree：
git worktree remove <worktree路径>
git worktree prune
```
- 如项目根目录下不再需要 `.worktrees/` 或 `.tasks/`，确认内容无需保留后可手动删除，并顺手检查 `.gitignore` 中是否有旧版自动追加的 `.worktrees/` 条目（按需保留或移除）。

---

## 6. 卸载完成校验清单

执行以下命令确认本机已彻底干净，可直接准备安装新版 `taskhub` / `taskhub-agent`：

- **Linux / macOS**：
  ```bash
  command -v taskhub codex-taskhub-bridge || echo "旧命令已清理干净"
  ls -la "$HOME/.taskhub" 2>&1 || true
  ```
- **Windows (PowerShell)**：
  ```powershell
  Get-Command taskhub, codex-taskhub-bridge -ErrorAction SilentlyContinue
  Test-Path "$HOME\.taskhub"
  ```
- 确认全部返回为空 / `False`，即表示旧版本机 TaskHub 已彻底卸载完成。
