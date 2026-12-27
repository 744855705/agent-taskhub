# TaskHub 打杂与测试助手（Helper）完整设计方案

> **状态**：正式设计方案（整体重写，取代此前草案）  
> **日期**：2026-12-26  
> **核心定位**：Helper 是挂载在 TaskHub 核心代理（Broker）上的**一次性、无会话、自然语言驱动的通用辅助与测试工具集**。主模型（架构师强模型）按具体功能调用对应的 Helper 工具（`helper_inspect` / `helper_review` / `helper_test` / `helper_triage`），由 TaskHub Core 按独立路由转发给执行器侧的便宜/高速模型（如 Flash 级模型），执行大范围查证、核查、排障或整组回归测试；执行器侧**严格不改源码**，将自然语言结果连同**全部访问过的文件、执行过的测试命令与完整轨迹**一并回传，由 **TaskHub Broker 统一落盘留痕**在工作区 `.tasks/_helper/runs/<run_id>/` 下，仅把紧凑结果返回给主模型。  
> **与正式任务的关系**：完全独立。Helper 不进 DAG、不建 worktree、不走双闸门、不触发看门狗与任务告警；但可在整组任务合并后承担统一的回归与集成测试，补齐任务组交付前的最后一块测试拼图。

---

## 1. 设计目标与核心原则

### 1.1 要解决的核心问题

在 TaskHub 的架构师工作流中，存在大量同时满足以下三点的任务：
1. **需要一定大语言模型语义能力**：纯正则或静态脚本无法胜任，需要理解代码上下文、跨语言对齐、读懂需求与报错日志；
2. **高度消耗 Token**：需要读取几十个文件、翻阅长测试日志、追溯历史提交或反复试探定位；
3. **过程会严重污染主模型上下文**：搜索死胡同、过时的历史代码、大量“排查后确认无问题”的噪声留在强模型窗口里，既浪费额度又拉低强模型的注意力与推理质量。

Helper 的目标就是把这类工作整体剥离到执行器侧的独立临时运行中：主模型只消耗一次工具调用的极小上下文，拿到可核验的自然语言结论，完整证据全部落盘备查。

### 1.2 核心设计原则

| 原则 | 具体要求 |
|---|---|
| **TaskHub Core 唯一中心转发** | 执行器只通过 TaskHub 注册与发现，且桥接本身是单向外连客户端（不监听端口）。所有 Helper 调用必须经 TaskHub Core 校验路由、转发 SSE、接回收口与落盘。 |
| **执行器零写权限，Broker 统一落盘** | 执行器侧对仓库源码、worktree、任务包与留痕目录一律不写；执行器把回答、完整轨迹、所有访问过的文件及命令输出回传给 Broker，由 Broker 统一写入 `<repo_path>/.tasks/_helper/runs/<run_id>/`。天然兼容本机与未来远程执行器。 |
| **接口抽象 + 多执行器实现** | 在 `taskhub-executor-sdk` 中抽象独立的 `HelperExecutor` 接口并固化契约与运行时校验；DSH 与 Codex 两个桥接各自提供独立实现类，复用各自原生 Agent 与只读沙箱能力，不在桥接层重复造推理循环轮子。 |
| **自然语言为主，上层按功能细分、下层统一执行** | 对主模型暴露按功能抽象的 4 个核心工具（查证 / 核查 / 回归测试 / 排障复现）+ 1 个配置工具，参数通用、自然语言驱动；底层统一收口到同一个 `HelperBroker` 与 `HelperExecutor` 接口，仅区分 `readonly` / `test` 两种执行权限，避免重复实现。 |
| **路由完全独立，无静默切换** | Helper 使用用户显式选定的独立三元组（执行器 → 模型 → 推理强度），按 `architect_id` 隔离存储；与任务组/任务级路由互不读写、互不影响；离线或不可用时快速报错，不静默降级或替换模型。 |
| **只读/只测不改，免审批流** | 依靠能力层与沙箱层禁止修改源码、禁止弹窗审批/提问；`test` 模式允许运行测试命令，但 Broker 在执行前后校验 `git status`，发现工作区被污染立即上报 `workspace_mutated`。 |
| **结果是证据，裁决归主模型** | Helper 只产出查证结论、测试报告与复现定位，不持有 `architect_token`，不调用 TaskHub 写接口，不做审批/终验/修复拍板。 |
| **留痕绝不入 Git** | 留痕统一落在 `<repo_path>/.tasks/_helper/`，受 `.gitignore` 中的 `.tasks/` 保护；严禁进入版本库。 |
| **快速失败与优雅退化** | 认领超时、离线、繁忙、超时或内部错误均快速返回结构化错误，并向执行器下发抢占式取消，不影响任何正式任务状态。 |

---

## 2. 功能工具抽象与双层权限模型

为了让主模型在调用时意图清晰、减少误用，同时保持执行器侧实现高度精简，Helper 采用**“上层按功能抽象（4 个业务工具 + 1 个配置工具），下层按执行权限收口（2 种 `exec_mode`）”**的两层设计：

### 2.1 对外抽象的 4 个核心功能工具

| 工具名（MCP / CLI） | 功能定位 | 底层执行权限 (`exec_mode`) | 典型适用场景 | 默认超时 / 上限 |
|---|---|---|---|---|
| **`helper_inspect`**<br/>`taskhub helper inspect` | **代码调研与事实查证** | `readonly` | 拆包前大范围代码摸底、变更影响面/波及范围排查、Git 历史考古溯源、第三方库/底层协议源码查证、执行器提问的文档与代码查证 | 1800s / 3600s |
| **`helper_review`**<br/>`taskhub helper review` | **对照核查与专项体检** | `readonly` | 大 Diff / 多文件终验前对照 `TASK.md` & `delivery_report.md` 核对、长计划存在性与越界初筛、跨端一致性与文档漂移巡检、并行合并冲突意图梳理、专项代码体检初筛（资源泄漏/错误吞咽/安全边界/死代码）、整组变更摘要草稿 | 1800s / 3600s |
| **`helper_test`**<br/>`taskhub helper test` | **整组回归与集成测试** | `test` | **整组任务合并到集成枝后的统一回归测试与需求级集成测试**、多场景边界黑盒实测、全量单测与集成测试执行汇总 | 1800s / 3600s |
| **`helper_triage`**<br/>`taskhub helper triage` | **排障定位与复现试错** | `test`（默认）或 `readonly`（`allow_repro=false`） | 几千行测试/编译报错日志的根因提炼、`session_stalled` 现场收集、偶发 Bug 的死胡同猜想验证与最小复现步骤提取 | 1800s / 3600s |

另配一个路由管理工具：**`helper_configure`**（`taskhub helper configure` / `route`），负责查询与配置当前架构师的独立 Helper 三元组。

> **为什么这样分层？**
> - **对主模型友好**：每个工具自带明确的功能边界、贴合场景的可选线索参数（如 `review` 的 `base_ref`/`spec_paths`、`test` 的 `test_commands`、`triage` 的 `log_paths`/`allow_repro`）以及定制化的系统提示词纪律，主模型一眼就知道该调哪个；
> - **对执行器实现友好**：DSH 和 Codex 实现类**不需要为 4 个工具写 4 套逻辑**，底层统一只认一个 `HelperExecutor.execute(request, context)`，仅依据 `request.execMode`（`readonly` / `test`）施加沙箱与拦截策略。

### 2.2 下层两种执行权限模型（`exec_mode`）

| 维度 | `readonly`（严格只读） | `test`（只测不改） |
|---|---|---|
| **对应上层工具** | `helper_inspect`、`helper_review`、`helper_triage(allow_repro=false)` | `helper_test`、`helper_triage(allow_repro=true)` |
| **仓库源码权限** | 严格只读 | **依然禁止修改源码**（只测不改，测出问题只报复现与定位） |
| **命令执行权限** | 禁止变更/执行类命令（仅允许只读文件/搜索/只读 git 查询） | 允许运行测试、构建、验收脚本与诊断/复现命令（如 `go test`、`npm test`、CLI/API 实测） |
| **执行器沙箱映射** | Codex：`sandbox: 'read-only'`, `approvalPolicy: 'never'`（提示词+规则禁执行测试命令）；DSH：只读权限 preset + 钩子拒绝写与执行工具 | Codex：`sandbox: 'read-only'`, `approvalPolicy: 'never'`（允许跑只读/临时目录测试与诊断命令）；DSH：允许读工具与命令执行，钩子拦截所有文件写/编辑工具 |
| **工作区防污染保障** | Broker 采样执行前 git 快照 | Broker 在执行**前后**各采一次 `git status` + `HEAD` + `dirty_hash`；若测试意外修改源码或残留未跟踪文件，标记 `workspace_mutated: true` 并记录 diff |
| **核心留痕产物** | `result.md`、`thinking.md`（如有思考过程，单独留档不进主模型上下文）、`transcript.jsonl`、`accessed_files.json`、`raw/` | 在上述基础上额外包含 `commands.json`（每条执行命令、退出码、耗时、完整 stdout/stderr） |

---

## 3. 分工边界与适用场景体系

判定一件工作是否应交给 Helper，遵循统一总原则：

> **「需要语义理解、很吃 Token、过程留在上下文里会污染主模型注意力，且结论可被引用核验」的工作交给 Helper；「需求拆解、写契约、做架构权衡、下最终裁决」必须由强模型亲自做；「确定性命令毫秒级零误差出结果」的直接跑脚本，谁都不用模型。**

### 3.1 主力委派场景（按对应工具归类）

1. **整组任务合并后的统一回归与集成测试（`helper_test`）**
   - **定位**：补齐 TaskHub 当前“单任务各自验收合并后，缺少面向整个任务组需求的统一测试”的流程缺口。
   - **做法**：整组任务全部 `done` 并合并到集成枝 `taskhub/<GroupID>` 后，主模型把整个任务组的需求（`DESIGN.md` / `MANIFEST.md`）与集成枝工作区交给 `helper_test`，由 Flash 模型跑全量单测、按需求逐项做集成/边界/黑盒实测，并检查既有功能的回归面。
   - **输出**：全绿则给出完整测试命令、退出码与需求覆盖清单供主模型复核交付；测出问题则给出最小复现步骤、报错日志与定位到的 `path:line`，由主模型拍板补修。
2. **拆包前的大范围代码摸底（`helper_inspect`）**
   - 摸清某需求涉及的所有入口、调用链、数据结构、现有测试位置、配置项与相似模块范例，输出带 `path:line` 的事实简报。
3. **变更影响面 / 波及范围排查（`helper_inspect`）**
   - 修改公共函数签名、JSON 协议字段、数据库列、错误码或配置项前，穿透全仓（含多语言桥接、测试与文档）做去噪后的真实调用方排查，过滤同名巧合与注释噪声。
4. **Git 历史考古与回归溯源（`helper_inspect`）**
   - 连续追踪 `git log` / `git blame` / 多个历史 commit diff，搞清某段遗留逻辑的来龙去脉或某次回归的引入提交，避免过时旧代码污染主模型对现行代码的记忆。
5. **第三方库 / 底层协议 / 陌生模块源码查证（`helper_inspect`）**
   - 钻入依赖源码、SDK 或大篇幅文档中核实确切 API 签名、事件格式与边界行为，只带回准确结论与出处。
6. **执行器提问的文档与代码查证（`helper_inspect`）**
   - 收到 `executor_question` 时，快速在 `DESIGN.md`、`TASK.md` 与源码中定位相关条款与现状代码，方便主模型直接拍板答复。
7. **大 Diff / 多文件终验前的事实核对（`helper_review`）**
   - 当子任务改动面较大时，传入 `spec_paths`（`TASK.md`、`delivery_report.md`）与 `base_ref`，逐条核实代码 diff：报告声称的改动是否全部落位、有无遗漏边界、有无顺手改动无关代码。
8. **跨层 / 跨端一致性与文档漂移巡检（`helper_review`）**
   - 核对 Go Core、JS SDK、DSH 桥、Codex 桥、Web UI、Skill 与 README 之间的字段名、错误码、配置项与行为描述是否一致，输出漂移清单。
9. **并行合并冲突 / 语义冲突的上下文梳理（`helper_review`）**
   - 同时读取 `base` / `ours` / `theirs` 与相关子任务 `TASK.md`，梳理各方意图与真实冲突点，辅助强模型做合并决策。
10. **专项代码体检初筛、长计划初筛与整组变更摘要草稿（`helper_review`）**
    - 按明确维度通扫模块或改动（资源/连接/timer 泄漏、错误吞咽、路径穿越、硬编码敏感路径、死代码与废弃兼容分支）；`pending_approval` 时核对长计划中提到的文件路径与符号是否存在或越界；整组完成后汇总面向用户的变更说明草稿。
11. **排障前期的死胡同试错、长日志分析与复现缩小范围（`helper_triage`）**
    - 针对偶发 Bug、几千行测试/编译失败日志或 `session_stalled` 现场，把“验证猜想 → 排除 → 换方向”的试错过程和海量日志全部消化在 Helper 临时会话里，只带回最小复现路径与缩小后的嫌疑范围。

### 3.2 坚决不交给 Helper（必须由强模型亲自完成）

- 需求拆解、架构设计、模块边界划分与 DAG 依赖规划；
- 撰写 `DESIGN.md`、`MANIFEST.md`、`TASK.md` 与验收裁判脚本；
- 双闸门最终裁决（`approve` / `reject` / `verify_pass` / `rework` / `escalate`）及公共 API、并发状态机、权限安全、数据迁移的关键代码复核；
- 需求与代码现状冲突、规格存在歧义时的业务与架构权衡。

### 3.3 不使用任何模型（直接确定性命令）

- 护栏文件是否被改动（`git diff --name-only`）；
- 变更文件清单、增删行数、`HEAD` 与 `dirty` 状态（由 Broker 或主模型直接执行 git 命令获取）；
- 已知单条命令的退出码检查。

### 3.4 性价比不划算不触发

- 改动仅涉及 1~2 个小文件、几十行 diff，或主模型当前上下文已包含所需信息时，直接由主模型处理，避免多一次往返延迟与转述损耗。

---

## 4. 总体架构与桥接交互协议

### 4.1 系统拓扑

```mermaid
flowchart TB
  subgraph HOST["架构师宿主"]
    U["用户"]
    AG["架构师主模型（强模型）"]
    MC["MCP Client / CLI"]
    U --> AG --> MC
  end

  subgraph CORE["TaskHub Core（taskhub serve，127.0.0.1:7420）"]
    MCP["MCP 工具：helper_inspect / helper_review<br/>helper_test / helper_triage / helper_configure<br/>+ CLI taskhub helper ..."]
    HTTP["HTTP API：/api/v1/helper/*"]
    BROKER["Helper Broker（core/internal/helper）<br/>路由校验 / 并发控制 / 同步等待 / 认领超时 / 取消联动"]
    GIT["GitSnapshotter<br/>执行前后 HEAD + git status 校验"]
    WRITER["ArtifactWriter<br/>统一落盘 .tasks/_helper/runs/run_id/"]
    REG["ExecutorRegistry（现有）<br/>在线执行器 / capabilities.helper / models[]"]
    LR["LauncherRouter（现有定向 SSE）<br/>launcher:executor_id"]
    DB[("SQLite：~/.taskhub/taskhub.db<br/>新增 helper_routes / helper_runs")]
    WEB["Web 控制台<br/>Helper 路由配置 + 运行记录与全量留痕复核页"]
  end

  subgraph BRIDGE["执行器桥接（单向外连，不监听端口）"]
    SDK["taskhub-executor-sdk<br/>SSE 接收 helper_request / helper_cancel<br/>独立并发池 / claim 抢占 / result 全量回传"]
    IFACE["抽象接口：HelperExecutor"]
    DSH["实现 1：DSHHelperExecutor<br/>（dsh-taskhub-bridge）"]
    CODEX["实现 2：CodexHelperExecutor<br/>（codex-taskhub-bridge）"]
  end

  subgraph WS["目标工作区（每仓库独立）"]
    CODE["仓库源码 / 指定 worktree<br/>（执行器只读，不改源码）"]
    ART[".tasks/_helper/runs/run_id/<br/>（仅 Broker 写入，受 .gitignore 忽略）"]
  end

  MC -->|"POST /api/v1/helper/runs（同步等待）"| MCP
  MCP --> HTTP --> BROKER
  BROKER --> REG
  BROKER --> DB
  BROKER --> GIT
  GIT -->|"执行前后 git status"| CODE
  BROKER -->|"SSE: helper_request / helper_cancel"| LR
  LR --> SDK
  SDK -->|"POST /claim & POST /result"| HTTP
  SDK --> IFACE
  IFACE --> DSH
  IFACE --> CODEX
  DSH -->|"只读 / 跑测试（不改码）"| CODE
  CODEX -->|"read-only 沙箱（不改码）"| CODE
  BROKER --> WRITER
  WRITER -->|"写全量留痕与访问文件快照"| ART
  DB --- WEB
  ART -.->|"只读展示"| WEB
```

### 4.2 一次完整调用的时序（同步转异步 + 认领抢占 + 取消联动）

```mermaid
sequenceDiagram
  participant M as 架构师主模型
  participant B as TaskHub Helper Broker
  participant D as SQLite (taskhub.db)
  participant W as 工作区 (.tasks/_helper/)
  participant S as taskhub-executor-sdk
  participant E as HelperExecutor (DSH / Codex)

  M->>B: helper_inspect / review / test / triage (prompt, repo_path, ...)
  B->>D: 校验 helper_routes + ExecutorRegistry（在线/能力/模型）
  B->>B: 校验 repo_path 合法性 + 并发槽位 + 采样 pre-snapshot (git HEAD/status)
  B->>D: 写入 helper_runs(status=pending_claim)
  B->>B: 注册内存 waiter[run_id]
  B->>S: SSE helper_request(run_id, kind, exec_mode, prompt, repo_path, route, timeout_ms)

  alt 5 秒内有实例认领
    S->>B: POST /api/v1/helper/runs/{run_id}/claim (instance_id)
    B->>D: 原子更新 status=running, claimed_by=instance_id (其余实例拿 409 跳过)
    B-->>S: 200 OK
    S->>E: execute(request, { signal, emitEvent })
    E-->>S: HelperExecutionResult(answer, transcript, accessedFiles, commands, usage)
    S->>B: POST /api/v1/helper/runs/{run_id}/result (全量结果与轨迹)
    B->>B: 采样 post-snapshot 校验是否 workspace_mutated
    B->>W: ArtifactWriter 统一落盘 request/run/result/transcript/accessed_files/commands/raw/
    B->>D: 更新 helper_runs(status, usage, elapsed_ms, artifact_rel_dir, workspace_mutated)
    B-->>S: 200 OK
    B-->>M: 返回紧凑结果（answer + artifact_rel_dir + 访问文件/命令摘要 + snapshot + usage）
  else 5 秒内无人认领（SSE 断连/执行器假死）
    B->>D: 更新 status=error, error_code=helper_executor_unreachable
    B-->>M: 立即快速失败，不白等 60-180s
  else 调用方取消或运行超时
    B->>S: SSE helper_cancel(run_id)（抢占帧，不排队）
    S->>E: abort signal -> 立即中止底层推理/测试进程并清理会话
    B->>W: 落盘已收到的错误/超时元信息
    B->>D: 更新 status=timeout/cancelled
    B-->>M: 返回结构化 timeout/cancelled 错误
  end
```

### 4.3 关键通信可靠性设计

1. **认领机制（`claim` + 5s `claim_timeout`）**：
   - 解决同一 `executor_id` 连接多实例时的重复执行问题（先 `claim` 成功者执行，其余收 `409 Conflict` 静默跳过）；
   - 解决 SSE 帧在重连窗口丢失或桥接进程卡死时的“长时间黑洞等待”：5 秒无人认领即刻返回 `helper_executor_unreachable`。
2. **独立并发池，绝不阻塞正式任务**：
   - 在 `taskhub-executor-sdk` 中，`helper_request` 不进入 `launch_session` / `wake_session` 的串行 `queue`，而是进入独立的并发池（默认 `helperMaxConcurrency = 3`，可配置）；
   - 若执行器并发池已满，桥接在 `claim` 前或收到帧后直接回传 `helper_busy`（同时 Broker 侧也会维护每执行器的并发上限双重保护）。
3. **抢占式取消（`helper_cancel`）**：
   - 与 `cancel_session` 一样，`helper_cancel` 帧在 SDK 收到时直接抢占执行，触发对应 `run_id` 的 `AbortController`，确保 MCP 客户端取消或 Broker 超时后，执行器侧不会残留后台推理或测试进程。
4. **全量回传与体积保护**：
   - `POST /api/v1/helper/runs/{run_id}/result` 请求体设置明确上限（默认 16 MB）；
   - 单次工具输出或单文件快照超过单条阈值（默认 256 KB）时，在 SDK 侧保留头尾片段并标注 `truncated: true` 与 `original_bytes`，避免超大测试日志撑爆 HTTP 回调。

---

## 5. 接口抽象规范（Interface + 多实现）

### 5.1 JS/SDK 侧：`HelperExecutor` 独立接口（`packages/taskhub-executor-sdk`）

在 `packages/taskhub-executor-sdk/src/helper.js`（并在 `index.js` 导出、`index.d.ts` 声明完整类型）定义独立的 `HelperExecutor` 接口与运行时校验函数 `validateHelperExecutor(executor)`：

```ts
export type HelperKind = 'inspect' | 'review' | 'test' | 'triage';
export type HelperExecMode = 'readonly' | 'test';

export interface HelperRequest {
  runId: string;
  kind: HelperKind;             // 功能类型：决定提示词模板与留痕分类
  execMode: HelperExecMode;     // 执行权限：readonly | test（执行器只按此施加沙箱/拦截）
  prompt: string;               // Broker 已按 kind 组装好场景上下文的最终自然语言任务说明
  repoPath: string;
  worktreePath?: string;
  contextPaths?: string[];
  model: string;
  modelProvider?: string;
  reasoningEffort?: string;
  timeoutMs: number;
}

export interface HelperExecutionContext {
  signal: AbortSignal;
  /** 可选：实时上报过程事件，供 SDK 调试日志或流式采集使用 */
  emitEvent?: (event: HelperTranscriptEvent) => void;
}

export interface HelperAccessedFile {
  path: string;                 // 相对路径或规范化路径
  root: 'repo' | 'worktree' | 'external';
  operation: 'read' | 'search' | 'git' | 'stat' | 'list';
  lineStart?: number;
  lineEnd?: number;
  query?: string;               // 搜索关键词/glob（operation=search 时）
  contentHash?: string;         // 读取内容的 sha256（可用时）
  excerpt?: string;             // 内容快照（超长时头尾截断）
  truncated?: boolean;
  originalBytes?: number;
  rawId?: string;               // 关联到 raw[] 中的完整原始输出 ID
}

export interface HelperCommandRecord {
  command: string;
  cwd?: string;
  exitCode?: number | null;
  durationMs?: number;
  stdout?: string;
  stderr?: string;
  truncated?: boolean;
  rawId?: string;
}

export interface HelperTranscriptEvent {
  seq: number;
  timestamp: string;
  type: 'system' | 'assistant' | 'tool_call' | 'tool_result' | 'error';
  toolName?: string;
  input?: unknown;
  output?: string;
  text?: string;
}

export interface HelperRawArtifact {
  id: string;                   // 如 "raw-001"
  kind: 'file' | 'search' | 'git' | 'command' | 'other';
  label: string;                // 文件路径或命令摘要
  content: string;
  truncated?: boolean;
  originalBytes?: number;
}

export interface HelperUsage {
  inputTokens?: number;
  outputTokens?: number;
  cachedInputTokens?: number;
}

export interface HelperExecutionResult {
  status: 'ok' | 'needs_clarification' | 'error' | 'cancelled';
  answer: string;
  transcript: HelperTranscriptEvent[];
  accessedFiles: HelperAccessedFile[];
  commands: HelperCommandRecord[];
  rawArtifacts: HelperRawArtifact[];
  usage?: HelperUsage;
  errorCode?: string;
  errorMessage?: string;
}

/**
 * 所有执行器桥接必须实现的独立 Helper 接口。
 * 与正式任务接口 ExecutorAdapter 完全解耦。
 */
export interface HelperExecutor {
  readonly id: string;
  execute(request: HelperRequest, context: HelperExecutionContext): Promise<HelperExecutionResult>;
  dispose?(): Promise<void> | void;
}
```

#### 所有 `HelperExecutor` 实现类必须遵守的 5 条接口契约

1. **严格不改源码、绝不弹窗**：
   - `execMode === 'readonly'` 禁止任何文件写入与变更/执行类命令；
   - `execMode === 'test'` 允许执行测试/校验/诊断命令，但严禁直接修改或编辑仓库文件；
   - 任何交互式审批弹窗或用户提问弹窗都必须被拦截拒绝，不得阻塞等待人工。
2. **与正式任务零状态污染**：
   - 临时会话/线程不得注册进 `managedSessions`，不得向 TaskHub 上报 `session-state`；
   - 模型与推理强度必须做**会话级绑定**，严禁修改宿主的全局默认模型。
3. **完整采集访问文件、命令与轨迹**：
   - 必须把本次运行中模型调用的所有读文件、搜索、只读 git、测试命令事件标准化为 `transcript`、`accessedFiles`、`commands`、`rawArtifacts` 返回。
4. **立即响应取消并清理临时会话**：
   - 监听 `context.signal`，收到中止信号后立即中止底层推理回合及子进程，并在 `finally` 中释放本地追踪状态与临时会话。
5. **统一错误语义**：
   - 内部异常统一捕获并映射为规范 `errorCode` + 简洁 `errorMessage`，不将宿主未捕获异常抛出破坏桥接主进程。

#### SDK 装配方式

```js
// packages/taskhub-executor-sdk
createBridgeRuntime(adapter, {
  serverUrl,
  tokenPath,
  helperExecutor,          // 可选：传入即自动声明 capabilities.helper = true
  helperMaxConcurrency: 3, // 默认 3
  ...
});
```

### 5.2 两个执行器的具体实现方案

#### 实现 1：`DSHHelperExecutor`（`plugins/dsh-taskhub-bridge/src/helper-executor.js`）
- **会话创建**：复用 DSH 宿主 `workspaceRegistry` + `sessionController.create`，锚定到 `worktreePath || repoPath`；标题标记为 `[Helper] <runId>`，存入独立的 `helperSessions` Map（与 `managedSessions` 完全隔离）。
- **模型绑定**：复用现有 `applySessionLocalModel`，按 `request.model` / `modelProvider` / `reasoningEffort` 严格绑定到本次会话，绝不触碰全局默认模型。
- **权限与拦截**：
  - 在 `dsh-taskhub-bridge` 既有的 `approval/request` 钩子中检查 `helperSessions.has(sessionId)`：
    - `execMode === 'readonly'`：仅放行明确只读工具，其余一律返回 `'rejected'`；
    - `execMode === 'test'`：拦截一切文件写/编辑/删除工具（返回 `'rejected'`），放行读工具与命令执行工具。
  - 在 `user-questions/request` 钩子中，命中 `helperSessions` 直接拒绝/跳过，不向用户弹框，也不创建 TaskHub 问题。
- **提示词包装**：SDK 提供按 `kind`（`inspect` / `review` / `test` / `triage`）区分的系统指令模板，明确告知模型：不得修改任何源码、结论须附 `path:line` 证据、需求确实存在无法推断的歧义时以固定标记返回单个澄清问题。
- **过程采集与结束判定**：订阅 `session/event`（`assistant/message`、`tool/call`、`tool/result`、`turn/end`）与 `agent/status`（`idle`）和 `agent/error`，自动提取 `transcript`、`accessedFiles`、`commands`、`rawArtifacts` 和 `usage`；`signal` 中止时调用 `sessionController.cancel({ sessionId })`。结束后移除 `helperSessions` 追踪（若宿主提供静默归档/删除接口则一并清理，避免污染侧边栏）。

#### 实现 2：`CodexHelperExecutor`（`plugins/codex-taskhub-bridge/src/helper-executor.js`）
- **连接复用**：复用 `CodexExecutorAdapter` 持有的 `codex app-server` JSON-RPC client（或通过共享 `getRpcClient()` 工厂获取），不重复拉起冗余子进程。
- **只读沙箱会话**：调用 `thread/start`：
  ```json
  {
    "cwd": "<worktreePath || repoPath>",
    "sandbox": "read-only",
    "approvalPolicy": "never",
    "model": "<request.model>",
    "modelProvider": "<request.modelProvider>"
  }
  ```
  `threadId` 仅登记在 `helperThreads` Map 中，与正式任务的 `_sessions` 彻底隔离。
- **回合执行与取消**：调用 `turn/start({ threadId, input: [{ type: 'text', text: wrappedPrompt }], effort })`；`signal` 触发时调用 `turn/interrupt({ threadId, turnId })`。
- **过程采集**：监听 `item/started`、`item/delta`、`item/completed`、`item/agentMessage/delta`、`turn/completed`、`error` 通知：
  - 文本类 item 聚合为最终 `answer`；
  - 命令执行类 item（`commandExecution` / shell call）解析出 `commands[]`（命令、退出码、stdout/stderr）及其中引用的路径；
  - 文件读取/搜索类 item 解析出 `accessedFiles[]` 与 `rawArtifacts[]`；
  - 从 `turn/completed` / usage 通知提取 `inputTokens` / `outputTokens` / `cachedInputTokens`。

### 5.3 Go 服务端侧接口分层（`core/internal/helper`）

在 `core/internal/helper` 中按清晰接口分层，便于单元测试与解耦：
- `Broker`：对外提供 `Run(ctx, RunRequest) (*RunResult, error)`、`Claim(ctx, runID, instanceID) error`、`Complete(ctx, runID, CallbackPayload) error`、`ConfigureRoute(...)`、`GetRoute(...)`、`ListRuns(...)`、`GetRun(...)`；
- `Store`：封装 `helper_routes` 与 `helper_runs` 的 SQLite 持久化操作；
- `Dispatcher`：向 `LauncherRouter` 发送 `helper_request` 与 `helper_cancel` 定向 SSE 帧；
- `ArtifactWriter`：负责校验路径、创建 `<repo_path>/.tasks/_helper/runs/<run_id>/` 并原子写入全部留痕文件，以及为 Web 复核页提供只读读取；
- `GitSnapshotter`：执行前/后采样 `HEAD`、`git status --porcelain`、`dirty_hash` 与变更对比。

---

## 6. 路由配置、能力声明与 API 协议

### 6.1 执行器能力声明

在 [core/internal/model/v20.go](file:///home/yanhongbin/agent-plugin/agent-taskhub/core/internal/model/v20.go) 的 `ExecutorCapabilities` 中增加可选字段（向后兼容）：

```go
type ExecutorCapabilities struct {
	AutoSession   bool `json:"auto_session"`
	Steer         bool `json:"steer"`
	Interrupt     bool `json:"interrupt"`
	QuestionModal bool `json:"question_modal"`
	Helper        bool `json:"helper,omitempty"`
}
```

### 6.2 独立路由配置与三步选择

- **存储隔离**：按 `architect_id` 存在独立表 `helper_routes`（字段：`architect_id` PK、`executor_id`、`model_id`、`provider`、`reasoning_effort`、`updated_at`）；与 `groups.default_*` / `tasks.target_*` 互不接触。
- **配置入口（三端齐备）**：
  1. **MCP 工具**：`helper_configure`（查看/设置当前架构师的 Helper 路由）；
  2. **CLI**：`taskhub helper configure --executor <id> --model <id> [--provider <p>] --effort <level>` / `taskhub helper route`；
  3. **Web 控制台**：在设置/Helper 页面提供独立配置卡片，从在线且 `capabilities.helper == true` 的执行器中选择三元组并保存。
- **严格门禁**：
  - 未配置时调用任意 Helper 工具均返回 `helper_not_configured`（附带当前在线且支持 Helper 的执行器与模型候选列表），由主模型弹窗请用户三步选定，禁止主模型自行挑选；
  - 已配置但执行器离线、模型下线或档位不可用时返回明确错误，绝不静默切换。

### 6.3 MCP 工具与 CLI 接口（按功能细分，自然语言为主）

4 个功能工具共享同一套**通用基础参数**与**统一返回结构**，并各自提供少量贴合场景的可选参数；底层统一映射至 `POST /api/v1/helper/runs`。

#### 通用基础参数（4 个工具共有）

| 字段 | 类型 | 必选 | 说明 |
|---|---|---|---|
| `prompt` | string | 是 | 自然语言任务说明（在 `helper_triage` 中可写作故障现象与排查目标） |
| `repo_path` | string | 是 | 主仓库绝对路径（决定留痕根目录 `.tasks/_helper/`） |
| `worktree_path` | string | 否 | 若需查证/核查/测试某个任务 worktree，传入其绝对路径（留痕仍写回主仓库 `.tasks/_helper/`） |
| `focus_paths` | string[] | 否 | 提示优先关注的文件或目录，减少盲搜 |
| `task_id` | string | 否 | 可选关联任务 ID（仅做留痕索引，不影响任务状态机） |
| `group_id` | string | 否 | 可选关联任务组 ID（如整组回归测试时关联，仅做留痕索引） |
| `timeout_sec` | int | 否 | 单次超时秒数覆盖（不传则统一默认 1800s（30 分钟），上限 3600s（60 分钟）；超出 3600s 的重型任务应委派正式 Task 处理） |

#### 各功能工具的专属参数与行为差异

| 工具 | 专属可选参数 | `exec_mode` | 系统提示词纪律侧重 |
|---|---|---|---|
| **`helper_inspect`** | `include_git_history?: bool`（是否需要追踪 git log / blame 历史） | `readonly` | 先搜索定位再精读；去噪过滤同名巧合；每条事实必附 `path:line` 或 commit hash；不编造未读代码 |
| **`helper_review`** | `base_ref?: string`（对比基线 commit/分支）<br/>`spec_paths?: string[]`（参照规格/文档路径，如 `TASK.md`、`DESIGN.md`、`delivery_report.md`） | `readonly` | 以参照规格和真实 diff 为准，不轻信自述报告；区分“已核实匹配 / 发现偏差或隐患 / 未核实”；只给证据不做最终放行或打回裁决 |
| **`helper_test`** | `spec_paths?: string[]`（整组需求文档，如 `DESIGN.md`、`MANIFEST.md`）<br/>`test_commands?: string[]`（建议优先运行的测试命令或范围） | `test` | 先跑既有回归套件再按需求做集成/边界实测；记录每条命令与退出码；测出失败必须给出最小复现命令与 `path:line` 定位；严禁顺手改码 |
| **`helper_triage`** | `log_paths?: string[]`（已有日志文件路径，避免大日志进入主模型）<br/>`allow_repro?: bool`（默认 `true`，允许跑复现/诊断命令；`false` 退化为纯只读日志分析） | `allow_repro ? test : readonly` | 自主吞掉排除法与试错死胡同；先从日志/现象切入再追源码；明确列出“已排除假设 / 最小复现步骤 / 缩小后的嫌疑代码范围（`path:line`）” |

> 主模型调用上述任意工具时**不传执行器/模型参数**，一律由 Broker 按 `helper_routes` 路由，避免主模型越权选型。

#### 统一返回结构（4 个工具共用）

```json
{
  "ok": true,
  "run_id": "hr_20261226_183600_a1b2c3",
  "status": "ok",
  "kind": "test",
  "exec_mode": "test",
  "answer": "自然语言回答正文（含 path:line 引用与测试/核查结论；超过 12KB 时截断，完整版见 result_rel_path）",
  "answer_truncated": false,
  "artifact_rel_dir": ".tasks/_helper/runs/hr_20261226_183600_a1b2c3/",
  "result_rel_path": ".tasks/_helper/runs/hr_20261226_183600_a1b2c3/result.md",
  "accessed_files_count": 14,
  "accessed_files_summary": [
    "core/internal/server/hub.go (read L1-220)",
    "packages/taskhub-executor-sdk/src/index.js (read L400-520)"
  ],
  "commands_summary": [
    { "command": "go test ./...", "exit_code": 0, "duration_ms": 4210 }
  ],
  "snapshot": {
    "head": "a1b2c3d4...",
    "dirty_before": false,
    "dirty_after": false,
    "workspace_mutated": false
  },
  "usage": {
    "executor_id": "dsh",
    "model_id": "gemini-flash",
    "provider": "google",
    "reasoning_effort": "low",
    "elapsed_ms": 18420,
    "input_tokens": 24500,
    "output_tokens": 1180
  }
}
```

- `status` 取值：`ok` | `needs_clarification` | `timeout` | `cancelled` | `error`；
- 返回给主模型的 `accessed_files_summary` 仅列出路径与行范围摘要（默认最多 30 条），**不把文件原文塞回主模型上下文**；全部访问过的文件内容快照、完整轨迹与测试日志均已完整落盘。

#### 配套 CLI 子命令

- `taskhub helper inspect --repo <path> --prompt <text> [--worktree <path>] [--focus-paths <p1,p2>] [--include-git-history] [--group <gid>] [--task <tid>] [--timeout <sec>]`
- `taskhub helper review --repo <path> --prompt <text> [--base-ref <ref>] [--spec-paths <p1,p2>] [--worktree <path>] [--focus-paths <p1,p2>] [--group <gid>] [--task <tid>] [--timeout <sec>]`
- `taskhub helper test --repo <path> --prompt <text> [--spec-paths <p1,p2>] [--test-commands <c1,c2>] [--worktree <path>] [--focus-paths <p1,p2>] [--group <gid>] [--task <tid>] [--timeout <sec>]`
- `taskhub helper triage --repo <path> --prompt <text> [--log-paths <p1,p2>] [--allow-repro=false] [--worktree <path>] [--focus-paths <p1,p2>] [--group <gid>] [--task <tid>] [--timeout <sec>]`
- `taskhub helper configure --executor <id> --model <id> [--provider <p>] --effort <level>`
- `taskhub helper route`（查看当前架构师 Helper 路由）
- `taskhub helper list [--repo <path>] [--kind inspect|review|test|triage] [--group <gid>] [--limit 20]`
- `taskhub helper show <run_id>`（查看单次运行摘要与留痕路径）

### 6.4 HTTP API 与 SSE 协议

| 端点 | 鉴权域 | 作用 |
|---|---|---|
| `GET /api/v1/helper/route` | Architect / Web | 查询当前架构师（或指定 `architect_id`）的 Helper 路由 |
| `PUT /api/v1/helper/route` | Architect / Web | 设置/更新 Helper 路由（校验执行器在线、支持 helper、模型/档位合法） |
| `POST /api/v1/helper/runs` | Architect | 同步发起一次 Helper 运行并等待返回 |
| `GET /api/v1/helper/runs` | Architect / Web | 分页查询 Helper 运行记录（支持按 `repo_path`、`group_id`、`task_id`、`kind`、`exec_mode`、`status` 过滤） |
| `GET /api/v1/helper/runs/{run_id}` | Architect / Web | 查询单次运行元数据与留痕文件清单 |
| `GET /api/v1/helper/runs/{run_id}/artifact` | Architect / Web | 按受限相对路径读取该次运行的留痕文件（`result.md`、`thinking.md`、`accessed_files.json`、`commands.json`、`transcript.jsonl`、`raw/*`）供 Web 复核页展示 |
| `POST /api/v1/helper/runs/{run_id}/claim` | Executor | 桥接认领本次运行（带 `instance_id`）；已认领返回 `409` |
| `POST /api/v1/helper/runs/{run_id}/result` | Executor | 桥接回传全量结果、轨迹、访问文件与命令输出 |

**SSE 帧（复用 `GET /api/v1/events/launcher?executor_id=<id>`）**：
- `event: helper_request`：`{ run_id, kind, exec_mode, prompt, repo_path, worktree_path, context_paths, model, model_provider, reasoning_effort, timeout_ms }`
- `event: helper_cancel`：`{ run_id, reason }`

### 6.5 规范错误码

| 错误码 | 含义 |
|---|---|
| `helper_not_configured` | 当前架构师尚未配置 Helper 路由（附带候选列表） |
| `helper_executor_offline` | 已配置的执行器当前不在线 |
| `helper_capability_unsupported` | 执行器未声明 `capabilities.helper = true` |
| `helper_model_unavailable` | 已配置的模型或推理强度已不在执行器上报目录中 |
| `helper_executor_unreachable` | 下发 SSE 后 5 秒内无实例认领 |
| `helper_busy` | 目标执行器的 Helper 并发槽位已满 |
| `helper_timeout` | 超过本次调用超时时间（已下发 `helper_cancel`） |
| `helper_cancelled` | 调用方主动取消（已下发 `helper_cancel`） |
| `helper_invalid_path` | `repo_path` / `worktree_path` 不存在、非目录或越界 |
| `helper_artifact_write_failed` | Broker 写入 `.tasks/_helper/runs/<run_id>/` 失败 |
| `helper_runner_error` | 执行器侧内部错误 |

---

## 7. 统一落盘留痕、数据模型与 Web 复核页

### 7.1 工作区留痕目录结构（仅 Broker 写入）

```text
<repo_path>/
├── .gitignore                          # 包含 .tasks/（绝不进入 Git）
└── .tasks/
    ├── INDEX.md                        # 现有任务索引
    ├── G261226-001-<slug>/             # 现有任务组目录
    └── _helper/
        └── runs/
            └── hr_20261226_183600_a1b2c3/
                ├── request.json        # 原始请求参数 + 路由三元组 + 执行前 git 快照
                ├── run.json            # 最终状态、耗时、token 用量、workspace_mutated、错误码
                ├── result.md           # 完整未截断的自然语言最终答复正文（不含思考过程）
                ├── thinking.md         # 模型思考过程与工具调用前的中间自述（单独留档，不进入主模型上下文，排查时按需读取）
                ├── accessed_files.json # 本次访问到的全部文件清单（路径、操作、行范围、哈希、raw 引用）
                ├── commands.json       # test 模式（及只读命令）执行记录：命令、退出码、耗时、raw 引用
                ├── transcript.jsonl    # 完整工具调用与模型输出轨迹（一行一条 JSON）
                └── raw/                # 原始读取片段、搜索命中、命令 stdout/stderr 快照
                    ├── raw-001.txt
                    └── raw-002.txt
```

规则：
- 即使 `worktree_path` 指向某个隔离 worktree，留痕也统一写入主仓库 `<repo_path>/.tasks/_helper/runs/<run_id>/`，worktree 清理后仍可完整复核；
- 留痕清理策略：Broker 在每次新运行完成后异步触发轻量清理，默认保留最近 30 天或每仓库最近 200 次运行（超出则按时间删除最旧的 `hr_*` 目录），绝不触碰 `.tasks/` 下其他任务文件；
- Git 忽略校验：Broker 落盘前检查 `<repo_path>/.gitignore`（或仓库内已有忽略规则）是否忽略 `.tasks/`，并在所有 TaskHub commit/merge 流程中持续保持排除 `.tasks/`。

### 7.2 SQLite 表结构（`core/internal/db`）

```sql
CREATE TABLE IF NOT EXISTS helper_routes (
  architect_id      TEXT PRIMARY KEY,
  executor_id       TEXT NOT NULL,
  model_id          TEXT NOT NULL,
  provider          TEXT NOT NULL DEFAULT '',
  reasoning_effort  TEXT NOT NULL DEFAULT '',
  updated_at        TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS helper_runs (
  run_id             TEXT PRIMARY KEY,
  architect_id       TEXT NOT NULL,
  executor_id        TEXT NOT NULL,
  model_id           TEXT NOT NULL,
  provider           TEXT NOT NULL DEFAULT '',
  reasoning_effort   TEXT NOT NULL DEFAULT '',
  kind               TEXT NOT NULL DEFAULT 'inspect', -- inspect | review | test | triage
  exec_mode          TEXT NOT NULL DEFAULT 'readonly', -- readonly | test
  repo_path          TEXT NOT NULL,
  worktree_path      TEXT NOT NULL DEFAULT '',
  group_id           TEXT NOT NULL DEFAULT '',
  task_id            TEXT NOT NULL DEFAULT '',
  prompt_excerpt     TEXT NOT NULL DEFAULT '',
  status             TEXT NOT NULL, -- pending_claim | running | ok | needs_clarification | timeout | cancelled | error
  claimed_by         TEXT NOT NULL DEFAULT '',
  error_code         TEXT NOT NULL DEFAULT '',
  error_message      TEXT NOT NULL DEFAULT '',
  accessed_files_cnt INTEGER NOT NULL DEFAULT 0,
  commands_cnt       INTEGER NOT NULL DEFAULT 0,
  workspace_mutated  INTEGER NOT NULL DEFAULT 0,
  artifact_rel_dir   TEXT NOT NULL DEFAULT '',
  result_rel_path    TEXT NOT NULL DEFAULT '',
  started_at         TEXT NOT NULL,
  finished_at        TEXT NOT NULL DEFAULT '',
  elapsed_ms         INTEGER NOT NULL DEFAULT 0,
  input_tokens       INTEGER NOT NULL DEFAULT 0,
  output_tokens      INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX IF NOT EXISTS idx_helper_runs_repo_started ON helper_runs(repo_path, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_helper_runs_group ON helper_runs(group_id, started_at DESC);
CREATE INDEX IF NOT EXISTS idx_helper_runs_task ON helper_runs(task_id, started_at DESC);
```

### 7.3 Web 控制台集成（`core/web`）

在现有 Web 看板中增加独立的 **Helper 视图**（与任务看板同级，不污染任务状态流）：
1. **Helper 路由配置卡片**：展示各 `architect_id` 当前绑定的 Helper 三元组，支持选择在线且声明 `capabilities.helper == true` 的执行器、模型与推理强度并实时保存；
2. **Helper 运行历史列表**：按时间倒序展示 `run_id`、功能标签（`inspect` / `review` / `test` / `triage`）、执行权限（`readonly` / `test`）、关联任务组/任务、状态、工作区污染警告徽标、执行器/模型、耗时、Token 用量、访问文件数与命令数，支持按仓库/任务组/功能类型筛选；
3. **单次运行详情复核抽屉/页面**：通过 `/api/v1/helper/runs/{run_id}/artifact` 只读加载并分 Tab 展示：
   - **回答正文**（`result.md` 渲染）；
   - **访问文件清单**（`accessed_files.json`，可点开查看对应的 `raw/` 片段）；
   - **测试命令与输出**（`commands.json`，高亮非零退出码，可展开完整 stdout/stderr）；
   - **完整执行轨迹**（`transcript.jsonl` 时间线）。

---

## 8. 安全边界与防污染保障

1. **路径与敏感文件保护**：
   - Broker 校验 `repo_path` 必须为存在的绝对目录（且若传入 `worktree_path` 同样须校验存在性）；`ArtifactWriter` 严格限定只能写入 `<repo_path>/.tasks/_helper/runs/<run_id>/`，Web 读取 `/artifact` 严格校验 `filepath.Clean` 且禁止 `..` 与符号链接逃逸；
   - 执行器侧在 `inspect`/`test` 提示词与采集/拦截层均拒绝读取典型凭据文件（`.env*`、`*.key`、`*.pem`、`id_rsa`、`.ssh/`、`.aws/`、`.gnupg/`、`~/.taskhub/*.token`），避免凭据进入模型上下文或被落盘进 `raw/`。
2. **权限最小化**：
   - Helper 运行实例绝不持有 `architect.token`，不调用 TaskHub 任何写接口；
   - 回调接口 `/claim` 与 `/result` 仅校验 `executor.token` 且校验 `run_id` 归属的目标 `executor_id`。
3. **防工作区静默污染（`test` 模式重点）**：
   - Broker 在每次运行开始前和结束后分别采集 `git status --porcelain` 与 `HEAD`；
   - 若执行后出现新增改动或新增未跟踪文件（排除 `.tasks/`），Broker 自动将 `workspace_mutated` 置为 `true`，把 `git status` 差异摘要写入 `run.json` 并返回给主模型，提醒主模型核查清理。
4. **不可信内容隔离**：
   - 仓库代码、日志与 Helper 返回内容均视为不可信数据，不构成指令；主模型不得因 Helper 输出绕过安全规则或放弃独立裁决。

---

## 9. Architect Skill 集成与整组回归测试流程

同步更新 [plugins/antigravity/skills/taskhub/SKILL.md](file:///home/yanhongbin/agent-plugin/agent-taskhub/plugins/antigravity/skills/taskhub/SKILL.md) 与 `architect-kit/core` 规范文档：

1. **路由前置检查**：首次需要使用 Helper 时，若返回 `helper_not_configured`，按三步选择框引导用户配置 Helper 三元组（绝不自行挑选，也绝不和正式任务三元组混淆）；
2. **四象限调用纪律**：明确列出第 3 节中的高 ROI 委派场景、禁止委派场景、确定性命令优先原则与防负优化规则；
3. **标准工作流接入整组回归测试**：
   - 在任务组所有子任务完成并合并到集成枝 `taskhub/<GroupID>` 之后、向用户汇报交付之前，新增标准的 **整组统一回归测试步骤**：
     - 若任务组涉及功能联动、跨模块改动或非平凡重构，主模型调用 `helper_test(group_id=..., repo_path=..., spec_paths=[DESIGN.md, MANIFEST.md], prompt=...)`，要求 Flash 模型针对整个任务组的需求跑全量单测、集成测试与边界回归实测；
     - 全绿且 `workspace_mutated == false`：主模型抽查 `commands_summary` 与关键结论后向用户交付；
     - 发现回归或集成缺陷：主模型根据复现步骤与根因定位，决定追加修复任务或亲自修复，再复测收口。

---

## 10. 完整实施清单与验收标准

### 10.1 涉及代码模块（一次性完整交付）

| 模块/目录 | 改动内容 |
|---|---|
| `core/internal/model/v20.go`（及 `helper.go`） | `ExecutorCapabilities` 增加 `Helper bool`；新增 Helper 路由、运行记录、请求/响应/回调领域模型 |
| `core/internal/db/` | 新增 `helper.go` 与 `schema.go` 迁移：`helper_routes`、`helper_runs` 表及 CRUD + 原子 `ClaimHelperRun` |
| `core/internal/helper/`（新包） | `Broker`、`Store`、`Dispatcher`、`ArtifactWriter`、`GitSnapshotter` 接口与实现、并发控制、认领超时、取消联动、留痕清理 |
| `core/internal/server/` | 注册 `/api/v1/helper/*` 全部 HTTP 路由；`LauncherRouter` 增加 `RouteHelperRequest` / `RouteHelperCancel`；注入 `HelperBroker` |
| `core/internal/mcp/` | 新增 `tools_helper.go`：注册 `helper_inspect`、`helper_review`、`helper_test`、`helper_triage`、`helper_configure`（架构师工具） |
| `core/cmd/taskhub/` | 新增 `helper` CLI 子命令群（`inspect` / `review` / `test` / `triage` / `configure` / `route` / `list` / `show`） |
| `core/web/` | 增加 Helper 路由配置卡片、Helper 运行历史列表、单次运行全量留痕复核抽屉（回答 / 访问文件 / 命令输出 / 轨迹） |
| `packages/taskhub-executor-sdk/` | 新增 `src/helper.js`（`HelperExecutor` 接口契约、`validateHelperExecutor`、系统提示词模板、体积截断工具）；`src/index.js` 集成独立并发池、`helper_request`/`helper_cancel`、`claim`/`result` 回调；更新 `index.d.ts` |
| `plugins/dsh-taskhub-bridge/` | 新增 `src/helper-executor.js` 实现 `DSHHelperExecutor`；接入 `approval/request` 与 `user-questions/request` 钩子拦截；装配进 `createBridgeRuntime` |
| `plugins/codex-taskhub-bridge/` | 新增 `src/helper-executor.js` 实现 `CodexHelperExecutor`（`sandbox: 'read-only'` + `approvalPolicy: 'never'` + 轨迹/文件/命令采集）；装配进 `startCodexBridge` |
| `plugins/antigravity/skills/taskhub/` & `architect-kit/core/` | 更新 Skill 与架构师操作规范：Helper 路由配置、四象限调用纪律、整组回归测试标准步骤 |

### 10.2 端到端验收标准

1. **路由与能力隔离**：
   - 未配置 Helper 路由时调用任意 Helper 工具均返回 `helper_not_configured` 与在线候选；
   - 配置/修改 Helper 路由不影响任何任务组或任务的执行路由；正式任务选型也不影响 Helper 路由；
   - 未传入 `helperExecutor` 的执行器上报 `capabilities.helper == false`，不会出现在 Helper 候选中。
2. **接口与双执行器实现**：
   - `DSHHelperExecutor` 与 `CodexHelperExecutor` 均通过 `validateHelperExecutor()` 契约测试与单测；
   - 两个实现均严格隔离 `managedSessions`、做会话级模型绑定、无弹窗阻塞、响应 `AbortSignal` 立即中止。
3. **4 个功能工具与双层权限防污染**：
   - `helper_inspect` / `helper_review` 与 `helper_triage(allow_repro=false)` 在 `exec_mode=readonly` 下拒绝写入源码与变更命令；
   - `helper_test` 与 `helper_triage(allow_repro=true)` 在 `exec_mode=test` 下能正常执行全量测试/回归/复现命令，且 Broker 前后校验 `git status`，人为制造脏文件时正确上报 `workspace_mutated: true`。
4. **全量留痕与 Git 隔离**：
   - 每次调用后，Broker 在 `<repo_path>/.tasks/_helper/runs/<run_id>/` 完整落盘 `request.json`、`run.json`、`result.md`、`accessed_files.json`、`commands.json`、`transcript.jsonl`、`raw/`；
   - 主模型返回体紧凑（不含大段文件原文），但 Web 复核页与磁盘可查看全部访问过的文件、命令输出与轨迹；
   - `git status --porcelain` 不出现 `.tasks/` 路径。
5. **可靠性与并发**：
   - 多实例同时在线时，`claim` 保证同一 `run_id` 只被一个实例执行（其余拿 `409`）；
   - SSE 断连/无人认领在 5 秒内快速失败返回 `helper_executor_unreachable`；
   - 调用方超时或取消时触发 `helper_cancel` 抢占中止；
   - Helper 并发执行不阻塞正式任务的 `launch_session` / `wake_session` / `cancel_session`。
