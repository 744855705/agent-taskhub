# agent-taskhub

跨 **Windows / Linux / macOS** 的本地多智能体任务分发、DAG 真并行调度、双闸门审批与独立单向告警系统。

完整架构设计见 [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)。

## 仓库结构

- `core/` — Go 单二进制核心 `taskhub`（零 CGO SQLite + DAG 状态机 + `git worktree` 真并行 + HTTP/SSE + 内嵌 Web 控制台 + 独立单向企业微信推送 + CLI/MCP）
- `plugins/antigravity/` — Antigravity 架构师插件（`plan-and-verify`，软链至 `~/.gemini/config/plugins/plan-and-verify`）
- `plugins/dsh-taskhub-bridge/` — DeepSeek Harness 桥接插件（支持 Web 与 Windows/Linux/macOS Desktop，毫秒级秒开同级普通对话、休眠兜底唤醒）
- `dsh-kit/` — 配套同步到 `~/.dsh/` 的 `taskhub` Skill 与规则指引
- `scripts/` — 跨三平台交叉编译与一键安装脚本
