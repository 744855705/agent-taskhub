# 01. 架构设计总览

> 对应源码版本：dsh-agy-bridge v0.4.1（commit `bb0cfa6`）。文中路径均指该参考仓库内的相对路径。

## 1. 项目定位

dsh-agy-bridge 的自我定位是：

> **让 Gemini 拿主意，让 DeepSeek 干粗活；两边都能发起。**

它把两个本机 Agent 宿主连接起来：

- **AGY（Google Antigravity）**：以 Gemini 为主的强模型侧，负责规划、方案设计、代码审查、审计、审美/叙事判断；
- **DSH（DeepSeek Harness）**：以 DeepSeek 为主的便宜/本地执行侧，负责读文件、改代码、跑测试、批量脚本、免费联网取证。

两端保留各自原有的会话、工具、权限与模型计费。桥只负责：

1. 让 AGY 通过 MCP 工具调用 DSH（`dsh_*` 系列工具）；
2. 让 DSH 通过原生工具调用 AGY（`agy_*` 系列工具，经 ACP 或 CLI）；
3. 提供路由、会话续接、权限判断、并行分块、验收门禁、上下文压缩、审计与统计等配套机制。

从 TaskHub 的视角看，它本质上是一个**验证过的「跨 Agent / 跨模型工具桥」实现**，而不是普通的聊天同步插件。

## 2. 总体拓扑

```mermaid
flowchart LR
    subgraph AGY["AGY 宿主（强模型侧）"]
        AM["AGY 模型会话"]
        AGMCP["agy-plugin MCP 服务<br/>dsh-bridge-mcp.mjs + fast-mcp-entry.mjs"]
        AH["AGY Hooks<br/>PreToolUse / PreInvocation /<br/>PostToolUse / PostInvocation"]
        AUI["UI MCP App<br/>CLI 会话面板"]
        AF["内置 agy-fast<br/>只读搜索 / 大纲 / 切片"]
    end

    subgraph DSH["DSH 宿主（便宜执行侧）"]
        DM["DSH 模型会话 / 托管会话"]
        DS["dsh-plugin HTTP 服务<br/>127.0.0.1:47821 /mcp + /bridge/*"]
        DT["DSH 工具<br/>agy_run / agy_route / agy_wait / ..."]
        DR["执行驱动<br/>ACP Driver + CLI Driver"]
        DJ["JobRuntime / RunStore / VerifyFSM / WorktreeGate"]
        DB["BridgeStore + Audit + SQLite Ledger + Dialogue Library"]
    end

    AM -->|MCP stdio 工具调用| AGMCP
    AGMCP -->|HTTP + scoped secret| DS
    AH -->|PreToolUse 放行白名单 / 预算交接| AM
    AH -->|PreInvocation 拉取转向指令| DS
    AUI -->|MCP App 资源| AGMCP
    AGMCP --> AF
    DM --> DT
    DT -->|ACP JSON-RPC / CLI 回退| DR
    DR -->|拉起 agy acp 或 agy CLI| AM
    DT --> DS
    DS --> DJ
    DS --> DB
    DS <-->|Streamable HTTP MCP / REST| AGMCP
```

关键特征：

- **双插件、双进程、本机通信**：DSH 侧跑一个常驻 HTTP 服务；AGY 侧通过 stdio MCP 薄壳连接它。
- **两个方向、两套传输**：
  - AGY → DSH：MCP stdio 薄壳 → 本机 HTTP `/bridge/*`；
  - DSH → AGY：DSH 工具 → ACP 长连接 JSON-RPC（默认）或 CLI 短进程（回退）。
- **零第三方运行时依赖**：核心代码全部基于 Node.js 内置模块（要求 Node 20+，部分新模块按 Node 22 内置模块能力编写），安装时不需要 `npm install` 运行时依赖。
- **平台适配重点在 Windows**：路径归一、盘符/UNC 拦截、Windows 沙箱约束、子进程隐藏窗口等都有专门处理。

## 3. 仓库结构

```text
dsh-agy-bridge/
├── agy-plugin/                    # Antigravity 侧插件（薄客户端 + 钩子 + UI）
│   ├── bin/
│   │   ├── dsh-bridge-mcp.mjs     # AGY 的 MCP stdio 服务（转发到 DSH HTTP）
│   │   ├── fast-mcp-entry.mjs     # 内置/外部 agy-fast MCP 入口
│   │   ├── hook-pre-tool-use.mjs  # 工具白名单预放行 + 预算交接 + 熔断观测
│   │   ├── hook-post-tool-use.mjs # dsh_wait 回执续等
│   │   ├── hook-pre-invocation.mjs# 轮询 DSH 转向指令
│   │   ├── hook-post-invocation.mjs# Token 用量 UI 注入
│   │   ├── read-guard.mjs         # 大文件整读拦截（保护上下文）
│   │   └── lib/                   # bridge-client、sparse-response、economy-core 等
│   ├── vendor/agy-fast/           # 内置 agy-fast MCP 服务（只读搜索/大纲/切片/检查）
│   ├── ui/                        # CLI 会话面板（MCP App）+ 插件设置弹窗
│   ├── rules/AGENTS.md            # 给 AGY 模型看的使用纪律与红线
│   ├── hooks.json                 # ANTIGRAVITY 钩子挂载清单
│   ├── mcp_config.json            # dsh / fast 两个 MCP server 配置
│   └── plugin.json                # AGY 插件清单
├── dsh-plugin/                    # DeepSeek Harness 侧宿主插件（核心服务）
│   ├── index.js                   # Cordis 插件入口：装配 store/server/tools/hooks
│   ├── cordis.patch.yml           # DSH 安装补丁与默认配置
│   └── lib/
│       ├── bridge-server.mjs      # 6000+ 行 HTTP 服务 + 路由 + MCP 端点 + 进程管理
│       ├── dsh-tools.mjs          # DSH 侧 agy_* 工具定义与执行
│       ├── acp-driver.mjs         # ACP 长连接 JSON-RPC 驱动（主通道）
│       ├── cli-driver.mjs         # CLI 短进程驱动（回退通道）
│       ├── agy-driver.mjs         # 驱动门面：通道选择、回退、模型 pin
│       ├── task-router.mjs        # 确定性任务路由 + 配额策略
│       ├── model-router.mjs       # 模型目录、复杂度分类、配额降档、模型探测
│       ├── llm-router.mjs         # 可选的小上下文免费 LLM 语义路由
│       ├── chunk-planner.mjs      # 分块契约校验与波次编排
│       ├── worktree-gate.mjs      # 并行 worktree + 提交门禁
│       ├── verify-fsm.mjs         # 验收状态机与失败指纹
│       ├── run-store.mjs          # 按 runId/chunkId 持久化的运行记录
│       ├── wait-contract.mjs      # waitStatus / taskStatus 统一等待契约
│       ├── wait-receipt.mjs       # 按 waitId 存取等待回执
│       ├── job-runtime.mjs        # 通用异步 Job 生命周期内核
│       ├── bridge-store.mjs       # 会话/消息/审批/提问/通知状态缓存
│       ├── session-resolver.mjs   # 跨端 Session ID 解析与对话引用
│       ├── dialogue-*.mjs         # 双端对话库、导出、索引、搜索、同步
│       ├── permission-policy.mjs  # 权限档位、ACP 权限裁决、计费环境消毒
│       ├── readonly-io.mjs        # 只读文件/搜索端点（Worker 隔离）
│       ├── readonly-roots.mjs     # 只读根白名单持久化
│       ├── sparse-response.mjs    # 响应稀疏化规则
│       ├── capability-manifest.mjs # 能力清单 + Tier 0 前缀稳定
│       ├── verifiable-handoff.mjs # 可校验交接信封（sha256 evidenceRef）
│       ├── economy-core.mjs       # 上下文水位、缓存 TTL、切换盈亏计算
│       └── progress-rules/        # 过程进展纪律（系统提示 + 步前提醒 + 软闸）
├── packages/bridge-core/          # 双端共享零依赖核心的单一导入面
├── dsh-mcp-compat/                # 旧版 MCP 兼容入口（delegate_to_agy 等）
├── contracts/                     # Delta 账本事件 JSON Schema
├── scripts/                       # 安装、卸载、doctor、门禁、打包、基准、同步
├── tests/                         # 73 个基于 node --test 的测试文件
├── evidence/                      # 实测证据、推演、合成样本与离线复算器
└── docs/                          # 路由规则、设置、协议笔记、安装授权说明
```

## 4. 两端的组件职责

### 4.1 DSH 侧宿主插件（`dsh-plugin`）

`index.js` 负责装配：

- `BridgeStore`：会话信息、消息窗口（每会话最多 50 条）、审批/提问/通知、wait receipt、审计日志；
- `startBridgeServer`：启动本机 HTTP 服务，注册全部 REST 路由和 Streamable HTTP MCP 端点 `/mcp`；
- `registerDshBridgeTools`：向 DSH 注册 `agy_*` 系列工具；
- `SqliteDeltaLedger`（可选）：双端 Token 增量账本，不可用时静默降级；
- 事件监听：`agent/status`、`session/event`、`agent/assistant-stream`，用于更新运行态、进度与对话归档；
- `progress-rules`：内置进展提醒（可被独立插件替代）；
- `systemPrompt.context`：向 DSH 会话提示词注入桥的收件箱（AGY 通知、提问等）。

DSH 侧核心职责：

1. **对 AGY 暴露能力**：本地 HTTP + MCP 服务，供 AGY 侧 MCP 工具调用；
2. **对 DSH 模型暴露能力**：`agy_run` / `agy_route` / `agy_steer` / `agy_wait` / `agy_status` / `agy_cancel` / `agy_bridge_*` / `bridge_plan_chunks`；
3. **驱动 AGY**：ACP 主通道与 CLI 回退通道；
4. **承载并行与验收编排**：分块契约、worktree、运行记录、验收状态机、门禁脚本；
5. **持久化与观测**：状态、审计、账本、对话库、统计。

### 4.2 AGY 侧插件（`agy-plugin`）

AGY 侧是一个**薄客户端 + 钩子 + UI** 的组合：

- `bin/dsh-bridge-mcp.mjs`：AGY 的 MCP stdio 服务，读取发现文件并调用 DSH HTTP，暴露 `dsh_*` 工具；
- `bin/fast-mcp-entry.mjs`：决定使用外部 `agy-fast` 还是内置 vendor 版本，提供本地只读快速工具（`batch_search` / `quick_outline` / `read_slices` / `apply_edits` / `run_checks`）；
- Hooks：
  - `PreToolUse`：只预放行桥自身的只读工具；其他交给宿主权限策略；同时做预算阈值交接提示、熔断观测与 `waitId` 注入；
  - `PreInvocation`：轮询 DSH 的转向队列，注入 `[DSH 转向指令]`；
  - `PostToolUse`：对 `dsh_wait` 回执做无思考续等；
  - `PostInvocation`：读取 transcript 增量游标，把 Token 用量注入 AGY UI；
  - `read-guard`：拦截超大文件无范围整读，引导先大纲/搜索再分段读；
- `ui/`：MCP App 形式的历史会话面板（列表、详情、模型选择、额度/用量展示、插件设置）；
- `rules/AGENTS.md`：写入 AGY 会话的行为纪律（工具速查、分工红线、只读/写码边界）。

## 5. 双端通信协议

### 5.1 发现文件与本地 HTTP 服务

DSH 插件启动时：

- 默认监听 `127.0.0.1:47821`，端口占用且 `portFallback: true` 时自动改用随机空闲端口；
- 原子写入发现文件 `~/.dsh/dsh-agy-bridge.json`（可用 `DSH_AGY_BRIDGE_FILE` 或 `config.discoveryFile` 覆盖），内容包括：
  - `version` / `instanceId` / `pid` / `host` / `port` / `buildId`；
  - `secret`（master 兼容）、`secrets.read`、`secrets.exec`；
  - `endpoints.rest`、`endpoints.mcp`；
- 退出时若仍归本进程所有，则删除发现文件；`doctor` 可清理死 PID 遗留的陈旧文件；
- `buildId` 基于源码内容生成，用于代码新鲜度检查（`/bridge/status`、`/bridge/stats` 暴露 `stale`）。

**鉴权分层**：

- 三个密钥域：`master`（兼容旧客户端）、`read`（只读域）、`exec`（执行域，覆盖 exec 与 read）；
- 所有调用必须带 secret 头；非回环 `Host` / `Origin` 拒绝；
- 高域密钥可访问低域，低域访问高域返回 `403 FORBIDDEN_CAPABILITY_DOMAIN`；缺/错密钥返回 `401`；
- `/mcp` 走 Streamable HTTP JSON-RPC（协议版本 `2025-03-26`），移动客户端通过 stdio 薄壳转发。

### 5.2 AGY → DSH：MCP 工具桥

- AGY 的 `mcp_config.json` 配置两个 MCP server：
  - `dsh`：`node ${PLUGIN_ROOT}/bin/dsh-bridge-mcp.mjs`（stdio）；
  - `fast`：`node ${PLUGIN_ROOT}/bin/fast-mcp-entry.mjs`（内置/外部 agy-fast）；
- `dsh-bridge-mcp.mjs` 读取发现文件，通过 `callBridge()` 发送 HTTP 请求到 `/bridge/*`，把响应按稀疏规则裁剪后返回给 AGY；
- 每个 AGY 工具返回的文本通常包含两部分：面向模型的紧凑正文，以及可选的 `data` 结构化字段（路由信息、遥测字段放在结构化数据里，避免污染正文）；
- 工具参数明确限制长度（`maxChars`、`maxOutputChars`、`maxMessageChars`、`timeoutSec` 等），默认偏保守。

### 5.3 DSH → AGY：ACP 主通道与 CLI 回退

`agy-driver.mjs` 负责通道选择：

- **ACP（默认）**：拉起常驻子进程 `agy acp --process-per-session`，走 NDJSON JSON-RPC 2.0：
  - `initialize` → `session/new`（返回 `sessionId` 和模型目录）→ `session/resume`（续接）；
  - `session/set_model { sessionId, modelId }` 切换带 effort 后缀的模型 ID；
  - `session/prompt` 发起回合；`session/cancel` 为通知（无 id），`session/close` 关闭；
  - 处理 `session/update` 事件：文本块、思考块、工具调用、usage、会话标题等；
  - 处理 `session/request_permission` 权限回调：交 DSH 权限策略判定，命中需人工时生成 DSH 审批（`apr_*`）并等待回复，超时拒绝。
- **CLI 回退**：每次调用 `agy -p --output-format stream-json`，跨回合通过 `--conversation` 续接；
- 通道选择规则：
  - `engine=auto` 默认优先 ACP；
  - `visible:false` 强制 CLI；`engine=hub` 已移除（返回 `HUB_REMOVED`）；
  - ACP 不支持 `jsonSchema` 或 `--settings` 时自动降级到 CLI；
  - 流前失败（零输出、零工具调用）允许一次 ACP→CLI 回退或同通道重试，流中失败不重试；
  - 限流/余额类错误 `RATE_LIMITED` 永不重试，避免放大限流。

### 5.4 关键消息与事件

- **AGY 侧的转向**：DSH 通过 `/bridge/steer/enqueue` 写入转向队列；AGY `PreInvocation` 钩子轮询 `/bridge/steer/poll`，把内容作为 `[DSH 转向指令]` 注入下一轮。
- **DSH 侧的等待与续等**：
  - `waitStatus` 表示一次等待调用的结果（completed/timeout/stalled/interrupted/error）；
  - `taskStatus` 表示后台任务真实生命周期（queued/starting/running/waiting_input/finalizing/completed/failed/cancelled/timed_out/orphaned）；
  - 任务仍在运行时的等待超时是正常结果（`isNormalTimeout`），不得自动重试或取消；
  - 回执按唯一 `waitId` 存取，支持同 ID 多次读取与增量合并，不按 `sessionId + sinceSeq` 猜测。

## 6. 执行流程

### 6.1 AGY 发起任务给 DSH

1. AGY 模型调用 `agy_route` / `dsh_create_session` / `dsh_send_message` / `dsh_exec` 等 MCP 工具；
2. `dsh-bridge-mcp.mjs` 从发现文件读取 host/port/secret，发起本机 HTTP 请求；
3. DSH 插件鉴权后执行：
   - 创建/复用会话：调用 DSH 宿主 `workspaceRegistry` 匹配或自动登记工作区，解析 `cwd`，应用 `permissionMode` / `approvalPolicy`，创建会话并绑定当前对话；
   - 发消息：走宿主 `sessionController.prompt()`（绝不直接注内部状态），按 `queue/steer` 和 `interrupt` 执行；
   - 执行脚本：`/bridge/exec` 由 `exec-delegate` 校验白名单、解释器、超时、输出上限后在本机运行；
   - 等待：`/bridge/wait-turn` 或 `/bridge/wait-batch`，内部轮询会话事件并记录回执；
4. 返回体经过 `sparse-response` 裁剪后回给 AGY；大输出自动 spill 到文件并只回路径/摘要。

### 6.2 DSH 发起任务给 AGY

1. DSH 模型调用 `agy_run`（或 `agy_route` 先咨询）；
2. `dsh-tools` 先做路由判断（默认纯规则）和预算/权限校验，选择模型与复杂度档；
3. 调用 `runAgy()` → ACP/CLI 驱动 → AGY 执行；
4. AGY 输出的关键证据/结论 + 元数据行（`[agy/acp] model=... elapsed=... conv=...`）返回 DSH；
5. DSH 保存审计、更新模型 pin、记录下一轮可自动续接的快照。

### 6.3 并行分块任务

```text
AGY 产出分块契约（ownedFiles / readOnlyRefs / verifyCmd / dependsOn / prompt）
  → DSH bridge_plan_chunks 校验（文件不重叠、依赖无环、隐式读后写依赖）
  → 分层生成 waves（单波受 maxConcurrency 限制，默认 3）
  → dsh_dispatch_chunks 为 Wave 0 每块并行建独立会话（高危时启用 worktree）
  → 每块执行后经 verifyCmd 校验，状态记账于 RunStore（worker/artifact/gate 三态分离）
  → 主控在汇总阶段用 dsh_exec 跑全量门禁（gate-and-sync）
  → 任一阶段违反验收预算/范围/基线 → escalated，交人工或回到规划
```

## 7. 数据与状态落盘

| 路径/位置 | 内容 | 说明 |
|---|---|---|
| `~/.dsh/dsh-agy-bridge.json` | 发现文件（host/port/secret/buildId） | 原子写；退出清理；ACL 加固 |
| `~/.dsh/dsh-agy-bridge-audit.jsonl`（及 `.1`） | 审计日志 | 5MB 轮转；不存完整输出正文 |
| `~/.dsh/dsh-agy-bridge.db`（可选） | SQLite Delta 账本 | 单请求 Token 归因；缺失时优雅降级 |
| `~/.dsh/dsh-agy-bridge/runs/<runId>.json` | RunStore | 0600 原子写；分块状态与游标 |
| `~/.dsh/dsh-agy-bridge/jobs/...` | JobRuntime | 每 Job 有 `task.md`/`result.md`/`meta.json`，原子写 + 终态屏障 |
| `~/.dsh/dsh-agy-bridge-lifecycle.json` | 桥创建的工作区/会话生命周期 | 只处理 `createdByBridge=true` 的记录 |
| `~/.dsh/readonly-workspaces.json` | 只读根白名单 | 与可执行/可写根彻底分离 |
| `~/.dsh/`（对话库/索引/归档） | 双端对话导出、索引、搜索 | 不泄露绝对路径；权限先于元数据 |
| AGY 插件 UI localStorage | 面板偏好（分组/自动刷新/额度查询） | 仅浏览器本地 |
| `.dsh-context` / `.dsh-ops` / `.bridge-worktrees`（仓库内） | 宿主元数据目录与 worktree | 被忽略，不参与提交门禁 |

## 8. 工程与质量体系（概览）

- **测试**：`tests/` 下 73 个 `node --test` 文件，覆盖路由、权限、等待、熔断、并行、对话库、安装/卸载、家目录隔离等；
- **自检**：`scripts/doctor.mjs` 只读体检 + `--fix` 安全自愈；
- **安装器**：`scripts/install.mjs` 支持 `--dry-run`、profile 选择、copy/mount、权限策略、对称卸载、备份校验；
- **发布**：`scripts/pack-release.mjs` 校验版本与打包清单，CI 含跨平台兼容；
- **证据包**：`evidence/` 保存真实指标、D 级情景推演、E 级合成数据与失败样本；`evidence/verify.mjs` 可在零依赖离线环境复算所有公开数字，并强制吐出已知局限性 `[WARN]`；
- **纪律**：改路由规则必须同步文档与测试；代码新鲜度、构建指纹与 `stale` 状态可观测；所有 hook 异常 fail-open 不影响宿主，安全裁决 fail-closed。

## 9. 架构特点小结

1. **定位清晰**：不是通用编排平台，只解决「强模型与便宜执行模型如何安全地互相调用」；
2. **薄客户端 + 厚宿主**：AGY 侧只放 MCP 薄壳、钩子与 UI，真正有状态的桥服务集中在 DSH 侧；
3. **协议显式**：发现文件、作用域密钥、回环鉴权、ACP/CLI 双通道、等待契约与状态机都有明确结构；
4. **经济性内建**：稀疏响应、读取护栏、大纲/切片、预算交接、模型 pin、缓存热续接、批量等待都是围绕 Token/上下文设计的；
5. **质量靠机制而非口号**：分块契约、worktree 提交门禁、验收状态机、失败指纹、证据哈希、熔断与升级条件都已物化。
