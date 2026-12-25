# architect-kit：面向接口的多架构师适配套件

TaskHub v2.0 架构师侧「**单接口、多实现**」套件：唯一客户端无关的核心协议 + 一份 JSON Schema 适配器契约 + 各客户端薄适配器。

## 目录结构

```text
architect-kit/
├── interface.schema.json          # 统一 ArchitectClientAdapter 契约（JSON Schema）
├── core/                          # 唯一客户端无关核心协议
│   ├── SKILL.md                   # 架构师核心 Skill（claim/建组/双模式监听/双闸门）
│   └── references/
│       ├── verify-loop.md         # 双闸门事件处置（含同步客户端 pending-actions 续办）
│       ├── executor-selection.md  # list-executors --online 选型与 default/target executor
│       └── owner-isolation.md     # architect_id 归属锁定、跨架构师 403、禁止接盘
└── adapters/                      # 4 个客户端薄实现（本期不含 OpenCode）
    ├── antigravity.json           # async_background_watch
    ├── claude-code.json           # async_background_watch
    ├── dsh.json                   # async_background_watch
    └── codex.json                 # sync_watch_or_pending_actions
```

## 统一契约 `interface.schema.json`

每个 `adapters/<id>.json` 必须满足 Schema，必需字段：`id`、`display_name`、`architect_id`、`event_loop_mode`、`skill_target`、`mcp_config`（可选 `notes`）。

| 字段 | 说明 |
|---|---|
| `id` | 适配器唯一标识（与文件名一致） |
| `display_name` | 客户端展示名 |
| `architect_id` | 写入 `owner_architect` / `--architect` / `TASKHUB_ARCHITECT_ID` 的架构师身份 |
| `event_loop_mode` | `async_background_watch`（后台 watch-group 自动唤醒）或 `sync_watch_or_pending_actions`（分段 watch-group + `taskhub pending-actions` 一键续办） |
| `skill_target` | 技能/插件安装目标：`path`（`~/` 开头）、`source`（仓库内源目录）、`kind`（`skill_symlink` / `plugin_symlink`） |
| `mcp_config` | MCP 接入声明：`config_path`、`strategy`、`server_name`、`snippet`（可直接合并/执行的片段） |
| `notes` | 可选维护说明 |

## 本期 4 个客户端适配器

| 适配器 | `architect_id` | `event_loop_mode` | 技能挂载目标 | MCP 接入 |
|---|---|---|---|---|
| `antigravity.json` | `antigravity` | `async_background_watch` | `~/.gemini/config/plugins/plan-and-verify`（→ `plugins/antigravity`） | `~/.gemini/settings.json`（`mcpServers.taskhub`） |
| `claude-code.json` | `claude-code` | `async_background_watch` | `~/.claude/skills/taskhub`（→ `architect-kit/core`） | `claude mcp add taskhub ...`（`~/.claude.json`） |
| `dsh.json` | `dsh` | `async_background_watch` | `~/.dsh/skills/taskhub`（→ `architect-kit/core`） | `~/.dsh/profiles/<profile>/cordis.yml`（`dsh-mcp-client`） |
| `codex.json` | `codex` | `sync_watch_or_pending_actions` | `~/.codex/skills/taskhub`（→ `architect-kit/core`） | `~/.codex/config.toml`（`[mcp_servers.taskhub]`） |

## 安装

```bash
# 预览全部 4 个架构师适配器的安装计划（严格不写 $HOME）
bash scripts/install.sh --dry-run --architects all
# 安装指定适配器（按 adapters/*.json 驱动）
bash scripts/install.sh --architects antigravity,claude-code,dsh,codex
# 附带 Codex 执行器桥接接入计划/启动提示
bash scripts/install.sh --architects codex --with-codex-bridge
```

- 不传 `--architects` 时保持 v1.x 兼容行为（二进制 + `plugins/antigravity` 插件软链 + `dsh-kit` 执行端 Skill 软链）。
- `--architects` 只接受 `architect-kit/adapters/*.json` 中存在的 `architect_id`（或文件名）与 `all`；`opencode` 等未提供适配器的名称会被拒绝，退出码非 0 且不修改 `$HOME`。
- 支持安装 `architect_id` 列表，未列出任何架构师的安装会因列表为空被拒绝。
- 安装过程只创建/替换 Skill 软链，绝不删除真实目录或文件；MCP 接入按 `mcp_config.strategy` 输出片段/命令由用户合并（`manual_merge` / `manual_cli` / `settings_managed`）。

## 扩展开发：如何接入新客户端（例如未来的 OpenCode）

1. 在 `architect-kit/adapters/` 新增一份满足 `interface.schema.json` 的 `<id>.json`（填入 `architect_id`、`event_loop_mode`、`skill_target`、`mcp_config` 等）；
2. 若该客户端需要自己的技能展示形态，可新增薄的客户端技能目录（可引用 `architect-kit/core`），**不要改写 core 协议**；
3. 无需修改 TaskHub 核心：`scripts/install.sh --architects <id>` 会按适配器 JSON 自动驱动安装；
4. 在 `scripts/test_scripts.py` 补充该适配器的 dry-run 正样本与非法名称坏样本测试。

> 本期明确**不包含 OpenCode 适配器**：`architect-kit/adapters/` 仅允许 `antigravity.json`、`claude-code.json`、`dsh.json`、`codex.json` 四份实现；未来接入 OpenCode 只需按上述步骤新增一份适配器声明即可。

## 相关目录

- `executor-kit/skills/taskhub/SKILL.md`：客户端无关通用执行器 Skill（供 DSH、Codex 等执行端共用）。
- `plugins/antigravity/`：Antigravity 原生 `/taskhub` 插件（v2.0 已同步 `owner_architect`、执行器选型与 `default_executor` / `target_executor` 规范，零执行器品牌泄露）。
- `dsh-kit/skills/taskhub/SKILL.md`：DSH 侧执行端 Skill（与通用执行器 Skill 同步，保留查源码兜底原则）。
