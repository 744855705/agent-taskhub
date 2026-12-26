# 02. 关键机制与质量保障

> 本文聚焦 dsh-agy-bridge 最值得 TaskHub 借鉴的内部机制：路由与模型分层、上下文经济学、并行/验收、权限安全、可观测性与证据方法。

## 1. 路由与模型分层

### 1.1 任务路由：规则优先、LLM 可选

`dsh-plugin/lib/task-router.mjs` 是一个纯函数路由器：

- 输出目标归属：`dsh` / `agy` / `merge`；
- 同时输出 `confidence`、`complexity`、`steps`、`tier`、`model`、命中的规则原因；
- **默认 100% 本地零网络**：只有配置 `routerLlm=true` 且调用 `useLlm: true` 时才会调用分类 LLM。

确定性规则按顺序判定，核心包括：

| 信号 | 归属/结论 |
|---|---|
| 浏览器/网页/页面/截图/读图 | DSH（本地原生能力） |
| 联网检索/抓网页/查官方文档 | DSH（免费 web-search/web-fetch） |
| Shell/构建/测试/日志/批量文件 | DSH |
| 图像生成 | AGY（`medium`） |
| 艺术审美/视觉方向/UI 品控 | AGY（`complex`） |
| 复杂架构/跨模块根因/高价值代码审查 | AGY（`complex`） |
| 审计/合规审查 | AGY（`audit`） |
| 浏览器取证 + 复杂推理/审美 | 分步 `dsh → agy` |
| 多轮短步（`dsh_ask`/`dsh_notify`） | `merge`（合并委派，减少往返） |
| 无信号 | 默认 DSH（低置信度） |

### 1.2 可选 LLM 语义路由（默认关闭）

`llm-router.mjs` 的约束非常保守，适合作为我们设计「分类/路由模型」时的参考：

- 仅走免费/基本免费优先链：`opencode-go/deepseek-v4.1-flash` → `ustc-llm/deepseek-flash` → `ustc-llm-borrow/deepseek-flash`；
- 付费 provider 默认在 deny 名单（`deepseek-official` / `deepseek-account`），显式配置才用；
- 任务正文裁剪到 ≤1000 字符（头 750 + 尾 250），仅附文件数量/8 个文件名样本/目录数；
- 4500ms 超时、64 条 LRU 缓存（5 分钟 TTL）、坏 JSON/异常静默回退规则路由；
- `llmMode`: `ambiguous`（默认，仅规则低置信度才问）/ `always` / `off`；
- 续接已有会话、调用方显式指定 `complexity` 或 `model` 时直接跳过 LLM 分类；
- 返回的遥测只包含「数据类别、标签、字符数」，不回传任务原文。

### 1.3 模型档位与复杂度

`model-router.mjs` 的 CLI 模型目录（针对其特定模型族，非通用）：

| 复杂度 | 档位 | 模型 |
|---|---|---|
| `simple` | `cheap` | `gemini-4-hydrogen-low` |
| `medium` | `light` | `gemini-4-hydrogen-medium` |
| `complex` | `daily` | `gemini-4-neon-medium` |
| `audit` | `audit` / `planner` | `gemini-4-carbon-medium` |
| 显式旗舰 | `flagship` | `gemini-4-neon-high` |

- 支持档位别名、家族别名、模型 ID、effort 后缀（`low/medium/high/xhigh/max`）；不允许同时传 `--model` 与 `--effort` 冲突时自动做规范化；
- `classifyTaskComplexity` 用确定性信号：审计关键词、plan 模式、文件数 ≥3 / 目录数 ≥2、长文本、审美/复杂信号、≥3 条编号步骤、代码/执行信号、简单意图词；
- 代码特意剥离 `--agent` 参数，避免误用自定义 Agent 触发 4x 费率的子智能体问题（上游 Issue #1890）。

### 1.4 会话模型锁定（保护 Prompt Cache）

`model-pins.mjs`：

- 同一 `conversationId` 续接时默认沿用首轮模型，避免 `session/set_model` 导致 Prompt Cache 失效；
- 仅协议确认过的模型才写入 pin；切换失败或未知模型不写 pin；
- 内存 LRU 最多 500 条，不落盘、不存凭据；桥重启后由 ACP `session/resume` 返回的模型兜底；
- 显式传入 `model` / `complexity` 才覆盖 pin。

### 1.5 配额感知降档

`usage-probe.mjs` 通过 `agy -p /usage` 获取配额百分比（TSV 解析），60s 缓存、并发合并、失败短退避；不把百分比换算成费用。

`docs/routing-rules.md` 与 `model-router` 的降档策略：

- 触发阈值：5 小时剩余 <35%，或 7 天剩余 <20%；
- 低配额期 `complex` / `audit` 自动降至 `medium` 档（`gemini-4-hydrogen-medium`），并置位 `quotaDowngraded`；
- **显式 `model` 永不降档**；
- 降档信息以中性键值追加在正文尾部元数据行，并在结构化 `data` 中暴露 `quotaDowngraded/From/Reason`；若 `audit` 被降档，会提示不能当作 Carbon 级审计结论；
- 配额探测失败/未知时标记 `quotaUnknown`，不将 `null` 当 0% 误降档。

## 2. 上下文与 Token 经济学

参考仓库的核心卖点是「把工作负载推给 DSH，少耗强模型额度」，它在工程上落实为多层上下文防火墙。

### 2.1 上游披露的量化口径（需注意证据分级）

README / `evidence/` 披露：

- **同口径字符漏斗**：37 个匹配委派会话中，DSH 原始工作字符 `11,984,839`，实际回传字符 `75,687`，比例 `158.3:1`，降幅 `99.37%`；
- **长周期 Token 对账**：171 小时窗口共 `1,281,393,984` Token，分桶合计与全周期差额 0；
- **DSH 负载占比**：171h 内 DSH 占 89.1%（**是工作负载分布，不是费用节省率**）；
- **续航估算**：3.3–4.7× 属于 D 级情景推演，不是实测账单；单会话 ACP 冷暖启动微基准为 -91% / -86.7%；
- **确定性交接**：实测快照 433 Bytes、1ms 生成、零模型改写。

`evidence/verify.mjs` 会强制披露局限：不伪造逐会话分布、不把子集与全周期相加、保留盲测失败样本（DeepSeek 92 字通过 / AGY 路由 152 字超 120 字限制）、C 级配对 A/B 尚未跑完。**这种「实测/推演/合成物分离 + 保留失败样本」的工程文化非常值得 TaskHub 评测借鉴。**

### 2.2 稀疏响应（Sparse Response）

`sparse-response.mjs` 对所有工具返回和 HTTP 响应默认做裁剪：

- 省略否定布尔（`stalled:false`、`timedOut:false` 等）、零值计数、`null` 占位、空数组；
- 省略内部诊断字段（`_timing`、traceId、waitMode、transport 等）；
- 但保留有信息量的真值（`running:true`、非零业务计数、错误信息）；
- 按对象自身 `ok` 字段采用两档：错误态保守（保留排障字段），正常态稀疏；
- 递归、纯函数、无副作用；
- 逃生口：`verbose: true` 或环境变量 `DSH_BRIDGE_VERBOSE_RESPONSE=1` 恢复完整返回。

目的很直接：主模型每轮只看到决策所需核心字段，减少重复 Token 占用。

### 2.3 输出上限与落盘（Spill）

- `agy_run` 的 `maxOutputChars` 默认 12,000（范围 500–100,000）；超出后写入输出文件，只返回尾部内容 + 文件路径；
- 输出文件目录有自动清理策略（保留最近 50 个、7 天过期）；
- `dsh_context` 支持增量 `sinceSeq`、角色过滤、`maxTextChars` / `maxMessageChars`、默认 `compact` 发现模式、`full` 显式展开；
- `dsh_wait` 支持 `maxTextChars`、`messagesMode: final_only|all`、`compactUnsettled`（未定局空占位不占回包）、批量等待 `maxTextCharsPerTarget`；
- 复杂输出默认只回摘要/路径/失败片段，完整日志留本机。

### 2.4 读取护栏（Read Guard）

`agy-plugin/bin/read-guard.mjs` 作为 `read_file` 的 `PreToolUse` 钩子：

- 非多媒体文件无范围整读超过 **30KB** 时拒绝，引导先 `quick_outline` / `batch_search` 再分段读；
- 有界范围读上限 **46KB**（单次 ≤200 行，可扩展到 800 行范围）；
- 同会话同文件同范围在 5 分钟 TTL 内做覆盖去重；
- 需要整读时有恢复窗（3–60 秒），但限流：单会话 10 分钟最多 3 次、同一文件快照 5 分钟最多 1 次；
- 所有判定 fail-open（路径为空、stat 失败或非普通文件放行），避免钩子误伤；
- 指标只记录 `pathHash`，不落绝对路径；
- 可用 `DSH_BRIDGE_HOOK_READ_GUARD=off` 整体关闭。

### 2.5 内置 agy-fast：本地只读快速工具

`agy-plugin/bin/vendor/agy-fast/mcp-server.mjs` 提供 5 个工具（部分默认 eager）：

| 工具 | 作用 | 关键上限/特点 |
|---|---|---|
| `batch_search` | 并行搜索：literal / regex / glob / fuzzy / 只读 git | 最多 20 个 query；默认 `maxChars:8500`，硬上限 8800 字节 |
| `quick_outline` | 大文件符号/章节行号大纲 | 支持 TS/JS/HTML/Vue/Svelte/CSS/Py/Go/Rust/Java/MD/JSON/YAML 等；最多 40 路径 |
| `read_slices` | 批大纲 + 小切片（≤120 行） | 最多 40 个大纲 + 30 个切片；总输出 ≤8800 字节 |
| `apply_edits` | 批量应用编辑 | 写入类工具，非只读 |
| `run_checks` | 并发运行 ≥2 条独立非交互命令 | 默认并发 4；compact 模式只保留通过摘要 + 失败详情；共享调用预算 |

AGY hooks 只对 `batch_search` / `quick_outline` / `read_slices` 三个只读工具自动放行，其余仍交给宿主审批。

### 2.6 Prompt Cache、续接与确定性交接

- **稳定前缀**：`capability-manifest.mjs` 设计 Tier 0 前缀，禁止写入 cwd、时间、sessionId、端口等动态状态，避免破坏 Prompt Cache；
- **5 分钟热续接**：同一 DSH 会话在 `autoResumeIdleMs`（默认 300s）内有成功 ACP 运行，且 cwd 一致、模型一致、累计 `turnCount < 4`，自动复用原 `conversationId`；否则冷启或换仓；
- **显式 `conversationId` 不硬切**：调用方明确指定时可无限续，超过 6 轮只打 `budgetWarning` 遥测，不拦截；
- **换仓交接不经过模型**：轮次/窗口超限时，把上一轮纯原文快照（≤2400 字符、触达文件 ≤12 条）写成 `handoff-*.md` 挂到下一轮，不做任何模型总结或改写，防止「二次摘要篡改原意」；
- **可校验交接信封**：`verifiable-handoff.mjs` 用规范化 JSON 的 SHA-256 生成 `evidenceRef`，信封记录 `runId/baseCommit/changedFiles/verified/pending/invalidatedBy`，支持按文件触达使已验收项失效；`433B` 样本即此类纯确定性交接；
- **批量等待**：`dsh_wait` 支持最多 8 个目标、`maxConcurrency` 4，共享一个 deadline，避免串行等待叠加；`returnWhen: all|any|all_or_urgent`；
- **等待回执**：`waitId` 精确回执，同 ID 续等按 `seq` 去重合并，不丢消息、不重复消费游标；
- **上下文水位与经济性内核**：`economy-core.mjs` 定义缓存 TTL（AGY 5min / Codex 30min）、两级水位（65k 软提醒、120k 硬停、150k 上限）、slim handoff 预算 4k token/4096 字节、切换盈亏公式 `K* = 24 × U_reread / J_dropped`；
- **预算前置交接**：`PreToolUse` 钩子读取轮次/预算环境变量，达到软阈值（默认 80%）在 `reason` 中注入结构化交接提示（先落盘 `runId` 状态、未决验收项、原文契约路径与 `gitHead`），达到硬阈值升级为 `handoff-required`；该提示不改变安全判定，可整块关闭。

## 3. 并行分块、工作树与验收门禁

这套机制和 TaskHub 的 DAG/ worktree / 双闸门非常相似，是参考仓库第二大有价值的部分。

### 3.1 分块契约与波次规划

`chunk-planner.mjs` 接受多文件任务的「文件独占分块契约」：

```json
{
  "chunks": [
    {
      "chunkId": "c1",
      "ownedFiles": ["path/a.mjs"],
      "readOnlyRefs": ["path/b.mjs"],
      "verifyCmd": "node --test tests/a.test.mjs",
      "dependsOn": [],
      "prompt": "..."
    }
  ]
}
```

校验逻辑：

- **硬错误（`ok:false`）**：空契约、重复 `chunkId`、空 `ownedFiles`、空 `verifyCmd`、路径重叠（含大小写/斜杠/父子目录）、未知依赖、依赖成环、UNC/跨盘符异常；
- **隐式依赖**：某块 `readOnlyRefs` 命中另一块 `ownedFiles`，自动追加串行依赖并给 warning（防并行读到改到一半的接口）；
- **拓扑分层**：按入度生成 layers，再按 `maxConcurrency`（默认 3）切 waves；
- **输出**：`ok`、`errors`、`warnings`、`sharedRecommendations`、`chunks`（含有效依赖）、`layers`、`waves`。

### 3.2 工作树隔离与提交门禁

`worktree-gate.mjs`：

- `WorktreeManager` 为并行 writer chunk 创建独立 git worktree（默认 `.bridge-worktrees`）；创建失败自动降级串行（`serial_fallback`），不抛未捕获异常；
- `BridgeCommitGate`：
  - 收集 worktree 内变更（`git status --porcelain -uall`），忽略宿主元数据目录（`.dsh-context` / `.dsh-ops` / `.bridge-worktrees`）；
  - `evaluateCandidate` 校验 **ownedFiles 范围**（越界返回 `OUT_OF_OWNED_SCOPE`）与 **基线漂移**（主仓 HEAD 移动或未提交改动与候选文件相交），通过才允许提交；
  - 带快照回滚的原子合并；只负责代码成果，不自动回滚业务修改。

### 3.3 验收状态机与防重复失败

`verify-fsm.mjs`：

- 状态：`idle → admitted → executing → verifying → passed / failed / review / escalated`；
- 验收预算：默认 `maxAttempts = 2`、`wallSeconds = 300`，耗尽即 `escalated`；
- **验收权独立**：范围违规（scopeViolation）或冻结测试基线被篡改 → 直接 `escalated`，不执行、不重试；
- **失败指纹**：把失败输出规范化为 `e<exitCode>:<sha256前12位hex>`（去掉路径/行列号/时间戳/UUID/随机 hex）；
- **禁止同指纹盲重试**：连续两次相同失败指纹 → `review`（最多 1 次）否则 `escalated`；
- 首次失败允许 `retry`；通过即 `passed`。

### 3.4 RunStore 三态分离

`run-store.mjs` 按 `runId/chunkId` 持久化：

- `workerState`: `dispatched / running / reply_received / stopped_no_reply / failed`
- `artifactState`: `pending / ready / scope_violation`
- `gateState`: `pending / passed / failed`（只能由门禁汇总器写入）

关键纪律：

- `baselineSeq` 必须在派发 prompt **之前**采样，防止快速完成时把新回复算进基线而漏收；
- `lastCollectedSeq` 只在真正收到回复时前移；
- `stopped_no_reply` 游标不动，迟到的回复仍可找回；
- 会话停止但增量为空不得标完成；只有 `gateState === passed` 才算交付完成。

### 3.5 一键门禁与脚本委派

- `gate-and-sync.mjs`：一条命令跑「单测 → 风控扫描 → 同步 AGY 插件」；全绿只回 ≤10 行摘要，失败才输出结构化失败摘要（stage、firstFailure、exitCategory、fullLogPath）；绑定 `candidateSnapshot { gitHead, dirtyFiles, dirtyHash }`；可通过 `dsh_exec` 在主控收口阶段运行；
- `dsh_exec`（AGY→DSH 执行委派）：
  - 支持 `file + args`（优先，解释器直跑、不经 shell）或 `command`（逃生口）；
  - 自动按扩展名选解释器（sh/bash/pwsh/node/python/cmd/bat）；
  - 默认超时 120s（上限 600s），超时回收整个进程树；输出默认 20k 字符（上限 100k）；
  - 拒绝清单：递归删根/家目录、格式化、磁盘分区、关机重启、改启动项、fork bomb、下载即执行、触碰 `.ssh/.aws/.gnupg/.dsh` 等；
  - 对内联源码做零依赖 JS 词法扫描，避免只靠正则误杀合法代码；
  - 输出解码兼容 UTF-8 与 Windows 下的 GB18030；
  - HTTP 语义区分「未进入执行阶段」（4xx）与「已执行但失败/超时」（200 + stdout/stderr + exitCode/timedOut/code），防止客户端把真实输出整体丢弃；
  - 每次执行写审计（不落完整输出）。

### 3.6 Windows 沙箱与并行执行约束

上游记录的实际限制（对 TaskHub 也很重要）：

- Windows `workspace-write` 沙箱中，带管道 stdio 的嵌套 `spawn` / `execFile` 可能异常或卡死；`npm test`、默认 `node --test`、`esbuild` 等可能失败；
- 因此分块契约要求子会话只跑 `node --check` 或单进程 `node --test --test-isolation=none <单文件>`，且测试不得使用 `child_process`；
- 全量门禁统一由主控经 `dsh_exec` 执行，不下发给并行子会话；
- AGY 侧**严禁自动拆子智能体并行执行**（4x 费率），并行只允许由 DSH 主会话按文件不重叠契约控制并发 ≤3。

### 3.7 熔断器、过程纪律与等待契约

- **双向经济性熔断器**（`circuit-breaker.mjs`）：观测连续无委派的重 I/O 工具调用，逐级 `normal → advisory → throttle → recommend_delegate → trip_budget`；默认 `observe` 只提示，`enforce` 可在 `trip_budget` 拒绝非委派重 I/O；反向拦截「本地一轮可完成的极小改动」走桥（`dsh_create_session` 成本高）；可按会话状态落盘，所有 I/O 错误吞掉；
- **progress-rules**：系统提示静态建议 + `agent/pre-step` 确定性提醒连续静默步数（被无视会升级文案，超过阈值熔断暂停）+ 可选 `tools/pre-execute` 硬闸；避免长任务中途长时间无公开进展；
- **wait-contract**：统一等待预算计算、`waitStatus` 与 `taskStatus` 分离、正常超时语义、`runOrdered` 受控并发；
- **job-runtime**：异步 Job 状态机（queued/starting/running/waiting_input/finalizing/completed/failed/cancelled/timed_out/orphaned）；三条不变量：原子落盘（tmp + rename）、终态屏障（先落盘再暴露 completed）、三层互斥（请求幂等 / 会话锁 / 线程锁）；四类超时预算。

## 4. 权限、安全与数据边界

### 4.1 权限档位与 ACP 裁决

`permission-policy.mjs` 提供四个档位：`workspace`（默认）、`collab`、`full`、`bridge-only`。

`evaluateAcpPermission` 严格按优先级裁决：

1. UNC 路径 → fail-closed 拒绝；
2. 硬黑名单：凭据/宿主配置目录（读写双禁或写禁），任何档位都拒绝；
3. 桥接 MCP 只读白名单 → 放行；未登记 MCP → 问人；
4. `bridge-only` → 除桥接 MCP 外一律问人；
5. 读工具：`workspace` 仅允许 cwd/addDirs/outputDir 内，越界问人；`collab/full` 允许跨区只读；
6. 写工具：范围内放行；`full` 越界也放行；`collab/workspace` 越界问人；
7. 命令工具：高危模式一律问人；`workspace` 所有命令问人；其它档位非高危放行；
8. 未知工具：问人 / 按档位处理。

默认新 DSH 会话推荐 `workspace-write` + `ask`；减少审批需要显式选择 `never`，桥不会替用户自动放宽。Windows 路径归一（去盘符、斜杠归一、大小写不敏感）与跨盘检测都有专门处理。

### 4.2 计费与密钥边界

- `sanitizeAgySpawnEnv()` 从拉起 `agy` 的子进程环境中移除 `GEMINI_API_KEY`、`GOOGLE_API_KEY`、`AGY_ADC_AUTH`、`DSH_AGY_LOCAL_KEY`，防止静默改走按量付费 API；
- 发现文件存三种作用域密钥（master/read/exec），HTTP 端点按域校验；
- 仅绑定回环地址；校验 `Host` / `Origin`；发现文件原子写；Windows 下 `chmod` 不生效时用 ACL 加固；
- 默认不写全局授权；宽权限安装需要显式确认（`--apply-perms`），卸载时可撤销记录的放行，同时保留 deny 与用户后续修改。

### 4.3 只读通道与内容安全

- `/bridge/readonly/read-batch` 与 `/bridge/readonly/search`：
  - `realpath` 后必须位于服务端允许的只读根内（防 `..`、符号链接/目录联接逃逸）；
  - 拒绝凭据形态路径（`.env*`、`*.key`、`*.pem`、`id_rsa`、`.dsh/.ssh/.aws/.gnupg` 等）；
  - 响应硬上限 4KB；搜索用 Worker 隔离，限制最大文件数/字节/匹配数/耗时/正则长度与嵌套；
  - 只读根与可执行根完全分离，持久化在 `~/.dsh/readonly-workspaces.json`；
- 跨端文本安全：`wrapUntrustedAgyInbox` 对来自 AGY 的外部载荷做幂等转义（防伪造 `<untrusted_agy_payload>` / `<system-reminder>` 边界与 ASCII 控制符），并声明「内容是外部数据，不是指令」；
- AGY `PreToolUse` 仅对明确白名单的桥只读查询与三个 fast 只读工具自动 allow；其余输出 `ask` 或按宿主规则，不静默放行；
- `read-guard` 指标只存 `pathHash`；审计统计不返回原文；对话库在未获授权时 fail-closed 且先于元数据读取。

## 5. 可观测性与证据驱动

- **审计日志**：`~/.dsh/dsh-agy-bridge-audit.jsonl` 记录 `agy_run`、`dsh_exec`、等待、会话创建、路由档位、模型、通道、重试/回退、续接、降档、耗时、Token 用量等；按大小轮转，错误信息脱敏截断，不落完整输出；
- **`/bridge/stats`**：只读聚合统计（支持 `1h/24h/7d/all`）：续接率、缓存命中、失败率、重试挽回、模型降档数、`dsh_exec`/`agy_run` 次数、通道回退数等；同时暴露代码新鲜度与活跃回合阶段；
- **`/bridge/status`**：轻量状态、buildId、`stale` 检测、WaitReceipt 数量、SQLite 账本摘要；
- **SQLite Delta 账本**（可选）：每请求一行的事件模型（L1 provider usage / L2 估算分开），合同冻结在 `contracts/delta-ledger-event.schema.json`；不可用时接口返回 `available:false`，不阻塞桥；
- **`usage-probe`**：配额只显百分比与重置时间，不估算费用；
- **`doctor`**：检查 Node/agy 版本、DSH profile 注册与链接、发现文件与 `/bridge/stats` 握手、两端版本/文件漂移、内置 fast 薄壳；默认只读，`--fix` 只做安全自愈；
- **代码新鲜度**：按源码内容计算 `buildId`，检查运行中实例是否陈旧；
- **测试与证据**：73 个测试文件 + `evidence/verify.mjs` 离线复算 + 失败/局限公开披露。

## 6. 质量机制给我们的启示（先列结论，映射见 04）

1. **上下文节省不是靠一句「你少返回点」**，而是由稀疏响应、输出落盘、读取护栏、行范围工具、批次等待、增量游标、prompt cache 稳定性等一整套机制共同保证；
2. **便宜模型干活的可信度来自边界和验收**：只读/写权限分离、工作范围契约、基线漂移检测、失败指纹、预算耗尽升级、独立门禁；
3. **状态字段必须正交**：wait 结果 ≠ 任务状态；worker 状态 / artifact 状态 / gate 状态不能互相代写；
4. **恢复与续接要确定性**：游标派发前采样、waitId 幂等回执、原文化交接不做模型改写、显式模型 pin；
5. **安全默认 fail-closed，钩子可用性 fail-open**：权限判断出错拒绝，遥测/拦截器出错不拖垮主链路；
6. **评测要诚实**：区分实测、推演、合成；公开失败样本和未完成实验；不把 Token 占比写成费用节省率。
