# 03. 使用方式与工具速查

> 基于参考仓库 v0.4.1 的 README、`docs/` 与工具定义整理。所有具体模型名仅属于上游项目当时的代理配置，TaskHub 设计不应硬编码。

## 1. 安装与卸载

### 1.1 交给 AI 安装

在上游推荐的玩法中，可以直接把仓库地址和安装要求发给任一端 Agent，让其按仓库文档执行安装。核心要求是：先预览、保留默认权限与既有全局设置、装完给出重启和自检步骤。

### 1.2 手动安装

前置条件：

- Git、Node.js 20+；
- 已安装 DeepSeek Harness（DSH）；
- 已安装 Google Antigravity（AGY）并登录；同一系统账户下 AGY App / IDE / CLI 共享登录态，DSH 调 AGY 需要终端能找到 `agy` 且登录有效；
- 保持仓库 checkout 存在（DSH 插件会链接到它）。

```bash
node --version
agy --version
git clone https://github.com/HaGemi-11233/dsh-agy-bridge.git
cd dsh-agy-bridge
node scripts/install.mjs --dry-run
# 确认路径、DSH profile、AGY 插件目录与权限后执行
node scripts/install.mjs
```

多个 DSH profile 时，预览和安装都追加 `--profile=<名称>`。

安装完成后：

1. **先重启 DSH**；
2. **再重载 AGY 窗口**并开新会话；
3. 在仓库目录运行 `npm run doctor` 检查插件链接与本机握手。

### 1.3 常用安装选项

| 选项 | 作用 |
|---|---|
| `--dry-run` | 仅预览修改的文件与链接，不落盘 |
| `--profile=<name>` | 指定 DSH profile，避免多 profile 时误改 |
| `--agy-mode=copy\|mount` | AGY 侧拷贝安装或原地挂载，默认 `copy` |
| `--skip-perms` | 保留既有全局权限（默认） |
| `--apply-perms` | 显式启用较宽权限模板，需确认，会影响所有项目 |
| `--acknowledge` | 非交互确认权限范围 |
| `--uninstall` | 对称卸载，保留 `*` 备份与安全 deny 规则 |
| `--restore-perms` | 卸载时撤销安装记录中新增的放行项（保留用户后续修改与 deny） |
| `--help` / `-h` | 查看帮助 |

### 1.4 卸载

```bash
node scripts/install.mjs --uninstall --dry-run
node scripts/install.mjs --uninstall
```

普通卸载保留全局配置；如果曾启用宽权限，先查看 `docs/install-channels.md` 的撤销范围，再决定是否追加 `--restore-perms`。

## 2. 配置与设置

### 2.1 面板设置（AGY 侧「CLI 会话 (DSH) → 插件设置」）

只有 3 项，保存在面板本地（localStorage），不修改全局权限：

| 设置 | 默认 | 说明 |
|---|---|---|
| 默认分组 `groupBy` | `time`（按时间） | 可选按项目 `workspace` |
| 自动刷新 `automatic` | 开 | 运行中约每 2s，空闲约每 10s，隐藏时暂停 |
| 查询额度与用量统计 `metrics` | 开 | 关闭后停止额度/统计请求，可能减少授权提示，但不停止模型计费 |

### 2.2 DSH 插件配置（`cordis.patch.yml` 默认值）

| 配置 | 默认 | 说明 |
|---|---|---|
| `host` / `port` | `127.0.0.1` / `47821` | 只允许本机回环 |
| `portFallback` | `true` | 端口占用时自动换端口 |
| `injectPromptContext` | `true` | 把桥收件箱摘要加入 DSH 系统提示 |
| `defaultSessionPermissionMode` | `workspace-write` | 新会话默认写入范围 |
| `defaultSessionApprovalPolicy` | `ask` | 新会话默认审批策略 |
| `routerLlm` | `false` | 是否允许小上下文模型辅助任务分类 |
| `routerLlmMode` | `ambiguous` | 规则低置信度才问 LLM（可选 `always` / `off`） |

其他可配置项（按需）：

- `auditFile`、`deltaLedgerPath`、`jobsRoot`、`discoveryFile`；
- `dialogueExport` / `dialogueArchiveRoot`；
- `progressRules`（`false` 可关闭内置过程纪律）；
- `routerLlmProviders` / `routerLlmRoutes` / `routerLlmDenyProviders` / `routerLlmAllowDefaultFallback` 等分类路由参数。

### 2.3 会话级参数

- `dsh_create_session` 支持 `permissionMode`（如 `workspace-write` / `danger-full-access` / `inherit`）与 `approvalPolicy`（`ask` / `never` / `inherit`）；
- 默认建议 `workspace-write` + `ask`，只有在可信项目里由用户显式选择更宽策略；
- 旧的会话不会随默认值变化自动修改。

### 2.4 权限与授权边界

- 本地安装默认不写入宽权限；AGY 钩子只预授权本桥的只读查询/等待/会话列表；
- DSH 新会话默认 `workspace-write` + `ask`；
- `--apply-perms` 会写全局放行规则，影响所有项目，必须先 dry-run 并显式确认；
- 桥不替用户决定放宽权限；`deny` 规则与凭据目录黑名单始终生效。

## 3. 工具清单

> 上游 README 标注「23 个工具」；实际源码还包括 CLI 会话 MCP App 的辅助工具（`cli_app_*` 等）以及内置 `agy-fast` 的 5 个工具。以下按能力分组列出核心工具。

### 3.1 AGY 侧可调用的 DSH 工具（`dsh_*`）

| 工具 | 用途 |
|---|---|
| `dsh_context` | 无 `sessionId` 时发现工作区/主会话（默认 compact）；带 `sessionId` + `sinceSeq` 增量读取上下文 |
| `dsh_create_session` | 新建并绑定 DSH 会话（默认 `workspace-write` + `ask`）；支持直接带 prompt 并等待 |
| `dsh_send_message` | 向已绑定/指定会话追加消息；支持 `auto` / `steer` / `queue`、`interrupt` 硬打断 |
| `dsh_wait` | 等待回合结束或收延迟问答；支持单目标与批量 `targets[]`（≤8 路，共享 deadline） |
| `dsh_cancel_turn` | 取消指定会话当前回合 |
| `dsh_exec` | 在 DSH 宿主本机执行脚本/命令（优先 `file + args`，支持超时、输出上限、拒绝清单） |
| `dsh_dispatch_chunks` | 校验分块契约并一次性派发 Wave 0 并行会话 |
| `dsh_ask` / `dsh_approve` | 向用户阻塞提问 / 请求敏感操作审批（超时后可延迟收取回复） |
| `dsh_notify` | 非阻塞进度、里程碑或产物通知 |
| `dsh_quote_session` | 按会话 ID 读取对话切片或某轮工具证据；支持 `fromTurn`/`toTurn`、分页续读 |
| `dsh_dialogue_library` | 双端对话库只读检索：`list` / `search` / `status` |
| `dsh_dialogue_sync` | 触发异步后台增量索引同步（返回 jobId） |
| `dsh_cli_sessions` | 列出受鉴权过滤的 CLI 会话索引（配合 MCP App 面板） |
| `cli_app_usage` / `cli_app_stats` / `cli_app_list` / `cli_app_get` / `cli_app_continue` | MCP App 面板的额度、统计、会话详情与续接辅助 |

### 3.2 DSH 侧可调用的 AGY 工具（`agy_*`）

| 工具 | 用途 |
|---|---|
| `agy_route` | 只读路由咨询：返回目标（dsh/agy/merge）、置信度、复杂度、档位/模型、配额状态与依据；不调用 AGY |
| `agy_run` | 调用 AGY 执行任务或续接会话；默认 ACP，自动按复杂度选单模型并锁定，支持同步/异步 |
| `agy_steer` | 向运行中的 AGY 会话发转向/终止指令；`terminate` 模式禁止广播 |
| `agy_status` / `agy_wait` / `agy_cancel` | 管理异步 Job：查询状态、等待结果、取消任务 |
| `agy_bridge_inbox` / `agy_bridge_reply` | 查看并回复来自 AGY 的提问/审批（`ask_*` / `apr_*`） |
| `agy_bridge_status` | 查看桥连接、实例、健康状态 |
| `bridge_plan_chunks` | 校验分块契约并计算波次（不真正派发） |

### 3.3 内置 `agy-fast` 工具（AGY 本地）

- `batch_search`：批量文本/正则/glob/fuzzy/git 搜索；
- `quick_outline`：大文件大纲与行号；
- `read_slices`：大纲 + 小切片；
- `apply_edits`：批量应用编辑（写入类）；
- `run_checks`：并发执行 ≥2 条独立检查命令，compact 输出。

## 4. 典型工作流

### 4.1 第一次只读检查

在 AGY 里可直接要求：

> 请让 DSH 只读检查当前工作区，找出测试入口和一条最小测试命令，附上文件路径和依据。不要写文件或运行测试。

在 DSH 里可要求：

> 请先找出当前项目对外暴露的一个接口，再通过桥请 Gemini 评审改名会影响哪些调用方。只读分析，不改代码。

验收要点：两端指向同一项目、返回路径真实存在、测试命令与项目配置一致。第一次允许写入前，明确可改文件、验收命令和停止条件；多任务并行前先用 `bridge_plan_chunks` 检查写入冲突与依赖顺序。

### 4.2 AGY 分派工作给 DSH（开发主力用法）

在 AGY 的提示里加上类似约束：

> 你只定修改范围和验收标准，让 DSH 查代码、改文件并跑测试。只回传改动清单、测试结果和要我拍板的问题，失败时贴关键报错，完整日志留本机。

建议把复杂多文件任务拆成「文件独占分块契约」，再交给 `dsh_dispatch_chunks` 并行执行；共享文件修改与全量测试由主控汇总阶段统一执行。

### 4.3 DSH 请 AGY 做评审/规划

DSH 调用 `agy_route` 获取路由建议 → 确认目标为 AGY → `agy_run` 派发（或长任务 `async: true` + `agy_status`/`agy_wait`）；AGY 返回结论与产物，DSH 按结论继续执行。续接同一议题时尽量不传显式 `conversationId`，让桥在 5 分钟窗口内自动热续接；需要跨超时继续工作时用同 `jobId`/回执续等。

### 4.4 长任务与等待

- `agy_run` 异步提交后保留 `jobId`；
- 区分 `waitStatus` 与 `taskStatus`；
- 等待超时但任务仍运行时，用同一 ID 继续等待，不重复提交；
- AGY 侧批量等待：`dsh_wait({ targets, timeoutSec: 210, returnWhen: "all_or_urgent", waitMode: "turn_end" })`；
- 读取增量用 `dsh_context` 的 `sinceSeq`。

### 4.5 历史会话检索

1. `dsh_dialogue_library` 用 `list` 或 `search` 查索引（默认当前工作区，翻页用 `cursor`）；
2. 用返回的 `provider` + `sessionId` 调 `dsh_quote_session`，`view="dialogue"` 按 `fromTurn`/`toTurn` 切片，正文只返回一次；截断时按 `nextTurn`/`nextLine` 续读；
3. 需要某轮命令和输出时用 `view="evidence"` + `turn`；
4. 索引缺失时经授权调 `dsh_dialogue_sync`，用返回的 `jobId` 查状态。

## 5. 排障与卸载

| 现象 | 处理 |
|---|---|
| 一端看不到另一端 | 跑 `npm run doctor`，核对 profile 与两端版本；先启动 DSH，再重载 AGY 并新开会话 |
| 更新后仍像旧版 | 在更新后的仓库执行 `node scripts/install.mjs --dry-run` 检查漂移，重新安装并重启两端 |
| 只看到部分历史 | 检查来源、工作区授权、索引状态；`node scripts/sync-dialogue-library.mjs --check-capabilities` 检查解码器；`ZSTD_DECODER_UNAVAILABLE` 恢复后增量同步会自愈 |
| 回包缺零值/空数组 | 正常态默认稀疏裁剪；排查时按需传 `verbose: true` 或 `DSH_BRIDGE_VERBOSE_RESPONSE=1` |
| 需要卸载 | 先 `node scripts/install.mjs --uninstall --dry-run`，确认后去掉 `--dry-run` |
| 常见测试失败 | `npm test`、`node scripts/doctor.mjs --json`、`node scripts/gate-and-sync.mjs` |

## 6. 常用环境变量（摘录）

| 变量 | 作用 |
|---|---|
| `DSH_AGY_BRIDGE_FILE` | 覆盖发现文件路径 |
| `DSH_BRIDGE_VERBOSE_RESPONSE=1` | 关闭稀疏响应，返回完整字段 |
| `DSH_BRIDGE_HOOK_READ_GUARD=off` | 关闭大文件整读护栏 |
| `DSH_BRIDGE_READ_GUARD_MAX_BYTES` / `DSH_BRIDGE_READ_GUARD_RANGED_MAX_BYTES` | 调整整读/范围读阈值 |
| `DSH_BRIDGE_CIRCUIT_BREAKER_MODE=off\|observe\|enforce` | 双向经济性熔断器模式（默认 observe） |
| `DSH_BRIDGE_HOOK_BUDGET=off` | 关闭预算前置交接提示 |
| `DSH_BRIDGE_ROUND_LIMIT` / `DSH_BRIDGE_BUDGET_LIMIT_USD` 等 | 预算阈值与轮次上限 |
| `DSH_BRIDGE_WAIT_CONTINUE=off` | 关闭 `dsh_wait` 自动续等钩子 |
| `DSH_BRIDGE_BUILTIN_AGY_FAST=auto\|on\|off` | 内置 agy-fast 开关 |
| `DSH_BRIDGE_DSH_HOME` / `DSH_BRIDGE_AGY_HOME` | 安装/测试时覆盖宿主目录，避免碰真实家目录 |

## 7. 适用场景提示

- **适合**：同一台机器、同一用户下，希望强模型只做规划/审查、把读码/改码/跑测试/取证明细交给便宜 Agent；希望在两边保留各自原生会话与权限；需要可观测、可审计的双向委派。
- **不适合**：跨机器/多人共享部署（桥默认回环本机）；只需要极简单次问答（桥的会话/等待/权限体系反而比直接问更重）；不愿维护双端插件与权限配置的环境。
