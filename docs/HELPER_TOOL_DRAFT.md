# TaskHub 打杂助手（Helper）设计方案（暂定草案 v2）

> **状态**：暂定草案，尚未实施；本版整体覆盖此前草案。  
> **日期**：2026-12-26  
> **核心定位**：Helper 是挂在执行器桥接上的**一次性、无会话、类 subagent 的打杂工具**——主模型像调用普通工具一样调用它，它用执行器侧的便宜模型 + 低推理强度在限定范围内查证、汇总；对代码产物只读，自身留痕可写，返回紧凑结果，并把完整过程留痕在工作区 `.tasks/` 下便于复核。  
> **与正式任务的关系**：完全独立。Helper 不进 DAG、不建 worktree、不走双闸门、不参与看门狗与告警；正式任务仍是“规划 → 派发执行器 → 写代码/测试 → 审批与终验”。

---

## 1. 核心决策摘要

1. **便宜模型属于执行器侧**：模型凭据、调用能力、运行环境全部由执行器桥接（DSH / Codex / 其它）提供；TaskHub 核心不保存模型 API Key，不直连模型服务。
2. **对主模型就是工具**：通过 MCP 工具 `helper_run`（以及无 MCP 时的 `taskhub helper run` CLI）暴露；主模型只得到一次工具调用和一份紧凑结构化结果。
3. **只读代码，但会写自己的留痕**：Helper 对目标仓库、代码和 worktree **只读**；但它必须在工作区 `.tasks/_helper/runs/<run_id>/` 下生成自己的请求快照、运行记录、证据、原始输出和结果文件，用于复核。
4. **留痕与任务文件同放工作区 `.tasks/`**：不是全局目录；与现有 `INDEX.md`、任务组目录、`TASK.md`、验收脚本同属 `.tasks/`。整个 `.tasks/` 目录由 `.gitignore` 忽略，**所有任务相关文件与 Helper 留痕都绝不进入 Git**。
5. **路由完全独立**：Helper 使用用户显式选定的一组 `执行器 → 模型 → 推理强度` 三元组，单独保存；与任务组/任务级的执行三元组互不引用、互不影响。
6. **不需要申请授权，不等待审批**：安全靠“能力本身就只读”——不提供写文件、提交、任意命令、TaskHub 写接口能力；不持有 `architect_token`；没有审批状态机、没有等待回执。
7. **像 subagent 一样直接调用、直接返回**：一次请求一个临时运行实例（EphemeralRunner），执行完即销毁；需求不明确时只返回 `needs_clarification` 和一个问题，由主模型决定重调、转问用户或自己读，不挂起等待。
8. **结果只是证据，不是裁决**：计划审批、终验通过/打回、升级人工等决定仍由主模型做出；Helper 输出属于未验证输入，必须带证据索引，主模型保留抽查与独立核验义务。
9. **轻量、快捷、可退化**：执行器侧只增加一个可选的 `helper` 处理器与一次性 Runner；未配置、离线、繁忙或超时都快速返回结构化错误，主模型可直接回退到自己读取，不影响正式任务。

---

## 2. 背景与目标

当前架构师主模型（强模型）在拆包调研、计划审批、终验取证、执行器问答等环节中，需要读取大量仓库文件、diff、日志与报告。这些工作占用昂贵模型上下文与额度，但大多属于检索、定位、提取、比对与汇总，不需要强推理。

本方案引入 Helper 工具，把这类“打杂”工作交给执行器侧的便宜模型完成：

- 减少主模型上下文占用与 Token 消耗；
- 提高取证和复核工作的规范性与可追溯性；
- 保持与正式任务执行、审批、worktree 隔离完全解耦；
- 在质量上通过“证据索引 + 受控只读工具 + 落盘留痕 + 主模型裁决”兜底，不以牺牲输出质量换省钱。

### 2.1 设计来源与取舍

本方案参考了开源项目 `dsh-agy-bridge` 的若干设计理念（只取设计，不抄代码，实现形态不同）：

- **吸收**：工具代理桥接模式、独立路由三元组、只读小工具集（批搜索/大纲/行切片/只读 git）、读取护栏、稀疏回传与输出落盘、证据/快照化、结构化错误与降级、轻量运行记录、澄清作为返回值。
- **不吸收**：完整双端宿主会话管理、ACP/CLI 双驱动、DAG/分块/worktree/验收状态机、JobRuntime/等待回执、审批授权与权限档位、对话库、UI 面板、SQLite 账本、前后置 hooks、配额自动降档、自动 LLM 路由等重机制。

> 详细对照与提炼见 [dsh-agy-bridge 参考研究](./dsh-agy-bridge/README.md)。

---

## 3. 核心设计原则

| 原则 | 具体要求 |
|---|---|
| 执行器侧只提供能力，不承载状态 | 执行器桥接只增加 `helper` handler 与一次性 Runner；不建独立服务、不建独立数据库、不保存会话历史、不持有任务状态 |
| 类 subagent 语义 | 主模型发起一次调用 → 限域只读取证 → 返回紧凑结果 → 实例销毁；不形成多轮自主对话 |
| 代码只读、留痕可写 | 不能修改源码/worktree/任务包；只允许写 `<repo_path>/.tasks/_helper/runs/<run_id>/` 下的自身文件 |
| 无审批、无等待 | 不弹授权、不走 `ask/approve`、不需要用户等待；能力层移除写权限，越界直接拒绝并返回错误 |
| 路由与任务路由隔离 | Helper 三元组单独存储与校验，不读写 `groups.default_*` / `tasks.target_*`，不触发任务的选型门禁 |
| 无静默默认 | 未配置 Helper 路由时返回 `helper_not_configured` 与候选，不自动挑模型、不静默降级/切换模型 |
| 结果必须可追溯 | 每条发现带 `path:line` 或原始工具输出引用；能附内容哈希与候选快照；原始轨迹与结果落盘 |
| 证据不等于结论 | 主模型保留审批/终验/升级的最终裁决；确定性检查优先，Helper 只做检索、提取、汇总与定位 |
| 任务文件绝不入 Git | `.tasks/` 整目录忽略；Helper 留痕在 `.tasks/_helper/`，不 `git add`、不强加、不提交 |
| 快速失败与退化 | 任何不可用/超时/预算耗尽快速返回结构化错误；主模型退回自己读，流程不阻塞 |

---

## 4. 总体架构

实线表示调用/数据流；`【新】` 表示拟新增部分，其余为现有 TaskHub 能力。

```mermaid
flowchart TB
  subgraph HOST["架构师宿主（现有）"]
    U["用户"]
    AG["架构师主模型：Antigravity / Claude Code / Codex / DSH"]
    MC["宿主 MCP Client"]
    U --> AG
    AG --> MC
  end

  subgraph CORE["TaskHub 核心进程 taskhub serve（127.0.0.1:7420）"]
    MCP["MCP / CLI 入口（拟新增 helper_run 工具）"]
    BROKER["新：Helper Broker（core/internal/helper）：选路 / 校验 / 预算 / 超时 / 回调等待"]
    TASK["现有任务引擎：DAG / 双闸门 / dispatch / watchdog / gitwt"]
    REG["现有执行器注册表：executors / capabilities / models[] / reasoning_efforts[]"]
    API["HTTP API + SSE + Web 控制台"]
    DB[("全局 SQLite：~/.taskhub/taskhub.db：现有表 + 新 helper_routes / helper_runs（只存元数据与相对 artifact_dir）")]
    WEB["新（可选）：Web 复核页：按 repo_path + artifact_rel_dir 展示留痕"]
  end

  subgraph EXEC["执行器桥接进程（现有桥接 + 轻量扩展）"]
    BR["dsh-taskhub-bridge / codex-taskhub-bridge / taskhub-executor-sdk"]
    H["新：可选 helper handler（capabilities.helper = true）"]
    RUN["新：临时 EphemeralRunner：一次调用一个，无会话、无任务状态"]
    MODEL["便宜模型 + 低推理强度（严格按 helper_route 三元组）"]
    TOOLS["新：固定只读工具集：batch_search / outline / read_range / git_read / log_slice"]
    GUARD["只读护栏：根目录 realpath 限域 / 敏感路径拒绝 / 读取与输出上限 / 轮数与超时上限"]
    EXIST["现有正式任务通道：launch_session / wake_session / claim / 双闸门 / 终验"]
  end

  subgraph WS["工作区（每个仓库独立）"]
    RR["目标仓库 / 指定 worktree（Helper 只读）"]
    RW["正式任务 worktree / 集成枝 taskhub/GroupID（仅正式执行器写）"]
    TASKDIR[".tasks/：任务文件根目录，整体被 .gitignore 忽略"]
    TASKS[".tasks/ 现有任务文件：INDEX.md / 任务组目录 / TASK.md / 验收脚本 / 报告"]
    RUNS[".tasks/_helper/runs/run_id/：Helper 唯一可写留痕区"]
    GI["仓库 .gitignore：.tasks/（禁止 force-add）"]
  end

  MC -->|"1 工具调用 helper_run"| MCP
  MCP -->|"2 校验路由、创建 run_id"| BROKER
  REG -->|"在线执行器 / helper 能力 / 模型目录 / 推理档位"| BROKER
  REG -->|"沿用同一注册表"| TASK
  BROKER -->|"读写 helper_routes / helper_runs（存 repo_path + 相对 artifact_rel_dir）"| DB
  BROKER -->|"3 经 SSE 发送 helper_request 事件"| API
  API -->|"helper_request：run_id / repo_path / scope / brief / checklist / route / 预算 / 留痕相对路径"| BR
  BR --> H
  H --> RUN
  RUN --> MODEL
  MODEL <-->|"4 短循环按需调用"| TOOLS
  TOOLS --> GUARD
  GUARD -->|"5 只读搜索 / 读切片 / 只读 git / 日志片段"| RR
  RUN -->|"6 写留痕：request / run / transcript / evidence / raw / result / scratch"| RUNS
  BR -->|"7 POST /api/v1/helper/runs/run_id/result"| BROKER
  BROKER -->|"8 更新 helper_runs：状态 / 用量 / 错误 / escalate / artifact_rel_dir"| DB
  BROKER -->|"9 工具返回紧凑结果 / needs_clarification / 错误"| MCP
  MCP --> MC
  AG -->|"10 主模型自行决定：继续规划 / 审批 / 终验 / 重调 / 自己读"| TASK
  TASK -->|"现有正式派发（独立三元组）"| EXIST
  EXIST -->|"写代码 / 跑测试 / 提交"| RW
  TASKDIR --- TASKS
  TASKDIR --- RUNS
  GI -.->|"忽略整个 .tasks/，任务文件与 Helper 留痕都不进入 Git"| TASKDIR
  DB --- WEB
  RUNS -.->|"只读展示"| WEB
```

### 4.1 一次调用的数据流

```mermaid
sequenceDiagram
  participant M as 架构师主模型
  participant T as TaskHub Helper Broker
  participant D as taskhub.db
  participant F as 工作区 .tasks/_helper/runs/run_id/
  participant B as 执行器桥接
  participant R as 临时 Helper 子运行
  participant E as 便宜模型
  participant S as 仓库 / worktree（只读）

  M->>T: helper_run(brief, scope, checklist, budget)
  T->>D: 读 helper_routes 校验三元组；写 helper_runs(status=running)
  T->>F: 创建 run 目录
  T->>B: SSE helper_request(run_id, scope, brief, checklist, route, budget, artifact_rel_dir)
  B->>R: 启动一次性 EphemeralRunner
  R->>F: 写 request.json / run.json
  R->>E: 发起短循环（便宜模型 + 低推理强度）
  E->>R: 判断需要取证
  R->>S: batch_search / outline / read_range / git_read / log_slice
  S-->>R: 文件片段 / 命中位置 / 只读 git 信息
  R-->>E: 压缩后的工具结果
  E-->>R: findings + 证据 / 或一个澄清问题
  R->>F: 写 transcript.jsonl / evidence.json / raw/* / result.json
  R-->>B: 紧凑 result
  B->>T: POST /api/v1/helper/runs/run_id/result
  T->>D: 更新 helper_runs：状态 / 用量 / 错误 / artifact_rel_dir
  T-->>M: 工具返回紧凑结果（主模型上下文只增加这一小段）
  alt status = ok
    M->>M: 结合证据继续规划 / 审批 / 终验
  else status = needs_clarification
    M->>M: 改写 brief 重调 / 转问用户 / 自己读
  else error / timeout / busy
    M->>M: 直接降级为自己读取，不影响正式任务
  end
```

---

## 5. 路由与配置

### 5.1 两条独立路由

| 对比项 | 正式任务路由 | Helper 打杂路由 |
|---|---|---|
| 字段 | `executor_id + model_id + provider + reasoning_effort` | 相同的三元组结构 |
| 选择入口 | `start-group` / `dispatch` 前三步强制选择 | 首次使用 Helper（或主动修改）时的三步选择 |
| 存储 | `groups.default_*` / `tasks.target_*` | 独立表 `helper_routes`（按 `architect_id` 保存） |
| 校验 | `start-group` / `dispatch` 校验执行三元组 | 仅 `helper_run` 校验 `helper_routes` |
| 生效范围 | 任务组/任务派发、worktree、正式执行器会话 | 仅 Helper 调用 |
| 生命周期 | 持久任务，有状态机/审批/看门狗 | 一次性临时运行，用完销毁 |
| 修改影响 | 不影响 Helper | 不影响任何任务组和正在运行的任务 |

### 5.2 Helper 路由的三步选择

1. 调用 `taskhub list-executors --online`，**只筛选声明 `capabilities.helper == true` 的在线执行器**；
2. 弹三个独立问题框，依次让用户选定：执行器 → 该执行器上报的模型 → 该模型支持的推理强度（无档位时显式确认 `default`）；
3. 调用拟新增配置入口（如 `taskhub helper configure --executor <id> --model <id> [--provider <p>] --effort <level>`，需携带 `--architect` 或 `TASKHUB_ARCHITECT_ID`），写入 `helper_routes`。

规则：

- 未配置时 `helper_run` 返回 `helper_not_configured`，并可附上当前在线且支持 Helper 的执行器/模型候选；主模型需询问用户选择，禁止自行挑选；
- 已配置但执行器离线、模型下线或档位不可用：返回明确错误，**不自动切换模型/档位**；
- 用户修改 Helper 路由只影响之后的 Helper 调用；
- 正式任务的选型三步框不展示、不修改 Helper 路由；Helper 的选型也不影响任务组配置。

### 5.3 执行器能力声明

在现有 `ExecutorCapabilities` 之外增加一个可选布尔能力标志（具体协议字段待实现时定名，语义固定）：

```json
{
  "auto_session": true,
  "steer": true,
  "interrupt": true,
  "question_modal": false,
  "helper": true
}
```

- 只有声明支持 Helper 能力的桥接才能成为 Helper 候选；
- 模型与推理档位复用现有 `list-executors --online` 上报的 `models[]` 与 `reasoning_efforts[]`；
- 不支持 Helper 的执行器照常承担正式任务，不受影响。

---

## 6. 工具接口草案

### 6.1 入口与传输

- **MCP 工具**：`helper_run`，仅对架构师角色开放；
- **CLI 等价入口**：`taskhub helper run ...`，返回与 MCP 相同的 JSON 结构；
- **TaskHub HTTP（内部）**：
  - `POST /api/v1/helper/runs`：创建并执行一次 Helper 调用（MCP/CLI 的底层入口）；
  - `GET /api/v1/helper/runs` / `GET /api/v1/helper/runs/{run_id}`：查询运行记录；
  - `POST /api/v1/helper/runs/{run_id}/result`：执行器桥接回传结果（使用执行器侧令牌/独立回调鉴权，不开放给主模型）；
  - SSE 事件：复用桥接现有 SSE 通道，新增事件类型 `helper_request` 派发给指定 `executor_id`；
- 主模型调用 `helper_run` 时**不传模型/执行器参数**，固定使用已保存的 `helper_routes`；避免主模型自行决策模型。

### 6.2 请求参数

| 字段 | 必选 | 说明 |
|---|---|---|
| `purpose` | 是 | 用途标签，如 `pre_split_survey` / `plan_precheck` / `verify_precheck` / `question_lookup` |
| `brief` | 是 | 一次性的明确问题或任务说明；禁止开放式闲聊 |
| `scope` | 是 | 访问范围：`repo_path`（主仓库绝对路径，必填）、可选 `worktree_path`、`task_id`、`paths[]`、`globs[]` |
| `checklist` | 否 | 需要逐项取证核对的清单；由主模型给出 |
| `output_hints` | 否 | 输出关注点；不能绕过固定返回结构 |
| `budget` | 否 | 可选收紧本次限制：超时、最大工具轮数、结果输出上限 |

说明：

- `repo_path` 决定工作区 `.tasks/` 位置与留痕根目录；若传入 `worktree_path`，代码读取范围可含该 worktree，但留痕仍写回 `repo_path/.tasks/_helper/runs/<run_id>/`；
- 主模型不传 `run_id`/`artifact_dir`，由 TaskHub Broker 生成和控制。

### 6.3 返回结构（草案）

```json
{
  "ok": true,
  "status": "ok | needs_clarification",
  "run_id": "hr_...",
  "repo_path": "<repo_path>",
  "artifact_rel_dir": ".tasks/_helper/runs/<run_id>/",
  "result_path": ".tasks/_helper/runs/<run_id>/result.json",
  "summary": "简短结论文本",
  "findings": [
    {
      "claim": "发现内容",
      "evidence": [
        {
          "kind": "file_line",
          "root": "repo | worktree",
          "path": "relative/path.go",
          "line_start": 12,
          "line_end": 30,
          "content_hash": "sha256:...",
          "artifact_path": ".tasks/_helper/runs/<run_id>/raw/read-01.txt"
        }
      ],
      "confidence": "high | medium | low"
    }
  ],
  "checked": ["已核查项"],
  "unchecked": ["未核查项 / 不确定项"],
  "escalate": false,
  "escalate_reason": "",
  "clarification": {
    "question": "仅 status=needs_clarification 时出现：一个明确问题"
  },
  "candidate_snapshot": {
    "head": "git HEAD 或 worktree HEAD",
    "dirty": false,
    "dirty_hash": "可选：工作区变更摘要哈希",
    "base_commit": "可选"
  },
  "usage": {
    "executor_id": "<executor_id>",
    "model_id": "<model_id>",
    "provider": "<provider>",
    "reasoning_effort": "<effort>",
    "elapsed_ms": 0,
    "input_tokens": 0,
    "output_tokens": 0
  }
}
```

约定：

- **无证据索引的结论视为未验证**；`content_hash` / `artifact_path` 用于确认证据是否仍对应当前代码；
- 返回给主模型的内容必须紧凑（暂定默认上限约 2000 tokens 或 8KB 文本，取先到者），完整原文放 `raw/` 与 `transcript.jsonl`；
- 主模型需要细节时，按 `path:line`、`artifact_rel_dir` 自行下钻，或再发起一次范围更窄的 Helper 调用；
- `needs_clarification` 是正常返回状态（`ok:true`），不是错误；不包含任何猜测性结论。

### 6.4 错误码（草案）

| 错误码 | 含义 | 主模型处理 |
|---|---|---|
| `helper_not_configured` | 当前架构师尚未配置 Helper 路由 | 询问用户完成三步选择并配置 |
| `helper_executor_offline` | 配置的执行器不在线 | 告知用户；可等待、改选或主模型自行读取 |
| `helper_capability_unsupported` | 执行器不支持 Helper 能力 | 提示重新选择执行器 |
| `helper_model_unavailable` | 配置的模型/档位已不可用 | 提示重新选择；不自动降级 |
| `helper_busy` | 执行器 Helper 并发已满 | 稍后重试或主模型自行读取 |
| `helper_timeout` | 本次调用或执行器响应超时 | 缩小范围重试，或主模型自行读取 |
| `helper_budget_exceeded` | 达到轮数/Token/输出预算 | 停止并保留已有证据；主模型自行读取 |
| `helper_path_outside_scope` | 请求或工具访问越出允许范围 | 拒绝执行；主模型修正 scope |
| `helper_sensitive_path_denied` | 命中敏感路径拒绝规则 | 拒绝读取；不接受绕过 |
| `helper_artifact_write_failed` | 留痕目录创建/写入失败 | 本次结果不可用；主模型自行读取或报告环境问题 |
| `helper_runner_error` | 执行器侧内部错误 | 返回错误摘要，不阻塞正式任务 |

所有错误都快速、结构化返回，不自动重试到不可控，不影响任何正式任务状态。

---

## 7. 执行器侧运行时（轻量扩展）

执行器桥接只新增以下内容，**没有独立服务、独立数据库、持久会话表或任务状态机**：

1. **`helper` 能力 handler**：在现有桥接运行时中监听 `helper_request` SSE 事件，校验目标执行器、模型、工具轮数、超时等；
2. **`EphemeralRunner`（一次性运行器）**：
   - 每次请求创建独立运行实例，绑定本次 `run_id`、`repo_path`、`worktree_path`、`artifact_dir`、预算；
   - 使用既有模型访问能力，强制使用请求中指定的模型与推理强度；
   - 只读访问代码，只写本次留痕目录；完成、超时或取消后销毁，不保留对话历史；
3. **固定只读工具集**（不允许任意 shell / 写操作）：

| 工具 | 作用 | 约束（暂定） |
|---|---|---|
| `batch_search` | 一次合并多个文本/正则/glob/模糊路径查询 | 限制查询数、命中数、总输出字节数 |
| `outline` / `quick_outline` | 大文件符号/章节行号大纲 | 限制文件数与输出量 |
| `read_range` | 按起止行读文件片段 | 单次行数/字节上限；超阈值整读拒绝 |
| `git_read` | 只读 git 信息：status / diff / log / show 等固定只读操作 | 仅固定子命令与只读参数，禁止任何写入 git 操作 |
| `log_slice` | 截取/定位已有日志、测试输出、报告片段 | 限制字节数与行数，不读敏感路径 |

4. **只读护栏**：
   - 所有访问路径先经 `realpath` 解析，必须位于本次 `scope` 允许的仓库/worktree/目录内，防 `..` 与符号链接逃逸；
   - 拒绝凭据与敏感路径：`.env*`、`*.key`、`*.pem`、`id_rsa`、`.ssh`、`.aws`、`.gnupg`、`.dsh`、token 文件等；
   - 大文件无范围整读拦截（暂定 >30KB 拒绝），引导先大纲/搜索再分段读；
   - 限制查询数、扫描文件数/字节数、单次输出字节、工具轮数（暂定 8 轮）与总超时（暂定 45 秒）；
   - 只允许写 `<repo_path>/.tasks/_helper/runs/<run_id>/`（含 `scratch/`），不得写仓库源码、worktree、已有 `.tasks/` 任务包或任何其它路径。
5. **不持权**：不读取 `~/.taskhub/architect.token`；不调用 TaskHub 任务/审批写接口；不派发正式任务；不注册为托管会话；不上报任务状态。
6. **澄清处理**：如果 `brief`/`scope` 确实存在无法自行合理确定的歧义，Runner 立即停止取证，返回 `status: "needs_clarification"` + 一个明确问题；不进行交互式追问、不等待回复。

---

## 8. 留痕、复核与写边界

### 8.1 位置与目录结构

留痕目录位于**主工作区仓库的 `.tasks/` 下**，与现有任务文件同级，不采用全局 `~/.taskhub` 路径：

```text
<repo_path>/
├── .gitignore                      # 包含 .tasks/（沿用现有规则）
└── .tasks/                         # 整目录被忽略，绝不进入 Git
    ├── INDEX.md
    ├── G261225-001-<slug>/         # 现有任务组目录
    │   ├── group.json
    │   ├── DESIGN.md
    │   ├── MANIFEST.md
    │   └── G261225-001-T01-<slug>/
    │       ├── TASK.md
    │       ├── delivery_report.md
    │       └── verify_*.mjs
    └── _helper/
        └── runs/
            └── hr_20261226_001/    # 一次 Helper 调用一个 run_id
                ├── request.json    # brief / scope / checklist / 预算 / helper_route 快照
                ├── run.json        # 状态 / 时间 / executor / model / provider / effort / 用量 / 错误码
                ├── transcript.jsonl# 便宜模型与只读工具的短循环轨迹
                ├── evidence.json   # findings + file:line + content_hash + 候选快照
                ├── result.json     # 返回给主模型的紧凑结构化结果
                ├── raw/            # 搜索命中 / 读取片段 / 只读 git 输出 / 日志切片
                └── scratch/        # Helper 自身临时文件，结束后可清理
```

规则：

- 即使 Helper 读取的是某个任务 `worktree_path` 中的代码，留痕仍写回主仓库 `repo_path/.tasks/_helper/runs/<run_id>/`；worktree 清理后仍可复核；
- `artifact_rel_dir` 在数据库中以相对 `repo_path` 的 POSIX 路径保存（如 `.tasks/_helper/runs/hr_.../`），便于跨平台与多仓库；
- 目录由 TaskHub Broker 在派发前创建并校验，执行器桥接只允许写入该目录与 `scratch/`；路径参数由 Broker 控制，不接受主模型或仓库内容伪造；
- 若未来执行器桥接与 TaskHub 不在同一台机器，需另行设计留痕回传（当前方案默认本机单用户共享文件系统，见待拍板项）。

### 8.2 写权限边界

| 对象 | Helper 权限 | 说明 |
|---|---|---|
| 目标仓库源码 / 指定 worktree 代码 | **只读** | 不改文件、不建分支、不提交、不执行有写副作用的命令 |
| `<repo_path>/.tasks/_helper/runs/<run_id>/` | **可写** | 只写本次运行的留痕、证据、原始输出与临时文件 |
| `<repo_path>/.tasks/` 下其它任务文件 | **不修改** | `INDEX.md`、任务包、验收脚本、报告由主模型按现有流程维护 |
| `~/.taskhub/taskhub.db` | **无直接访问** | 仅 TaskHub Broker 写 `helper_routes` / `helper_runs` 元数据 |
| TaskHub 任务/审批接口、`architect.token` | **无权限** | 不审批、不改任务状态、不派发正式任务 |
| 正式任务 worktree / 集成枝 | **不写入** | 正式任务仍由原有双闸门链路管理与合并 |
| Git 仓库 | **不得进入** | `.tasks/` 整体忽略；禁止 `git add -f .tasks`；合并/提交门禁不得包含 `.tasks` 路径 |

### 8.3 Git 忽略保障（硬要求）

- 沿用并验证每个任务工作区 `.gitignore` 中的 `.tasks/` 规则；若目标仓库缺少该规则，TaskHub 初始化/建组时应显式提示或补齐（不能把任务文件推送进仓库）；
- TaskHub 的所有 `git add` / commit / merge 流程必须排除 `.tasks/`；`git status --porcelain` 中不得出现 `.tasks/`；
- Helper 留痕、任务包、验收脚本、原始日志、`scratch/` 均属于本地工作产物，不属于代码提交内容；
- 清理策略只可清理 `.tasks/_helper/`，不得误删任务包；建议默认保留最近 30 天或每仓库最近 200 次运行（可配置，待拍板）。

### 8.4 数据库记录

新增独立表（不写入 `groups` / `tasks` / `approvals`）：

- `helper_routes`：`architect_id`（PK）、`executor_id`、`model_id`、`provider`、`reasoning_effort`、`updated_at`；
- `helper_runs`：
  - `run_id`（PK）
  - `architect_id`、`executor_id`、`model_id`、`provider`、`reasoning_effort`
  - `purpose`、`repo_path`、`scope_worktree_path`、`scope_paths`（JSON）、`task_id` / `group_id`（可选，仅索引关联，不影响任务状态）
  - `status`（`running` / `ok` / `needs_clarification` / `error` / `timeout` / `cancelled`）
  - `error_code`、`escalate`、`brief_hash`、`checklist_hash`
  - `started_at`、`finished_at`、`elapsed_ms`、`input_tokens`、`output_tokens`
  - `artifact_rel_dir`（相对 `repo_path`）、`result_rel_path`
- Web 复核页（可选、后续阶段）：按 `repo_path + artifact_rel_dir` 读取 `result.json`、`evidence.json`、`transcript.jsonl`、`raw/` 展示；仅本机回环访问与现有鉴权保护。

---

## 9. 触发策略与预算

### 9.1 何时值得触发

同时满足以下三点才建议调用：

1. **省得下来**：待读内容量明显大于一次工具调用固定开销（大范围查找、长日志、长 diff、多文档对照）；
2. **弱模型干得了**：检索、定位、提取、比对、汇总，不需要最终裁决或复杂架构判断；
3. **结果可复核**：可产出文件位置、行号、工具输出等证据，主模型抽查成本低于亲自通读。

明确不触发：

- 主模型当前上下文已有信息，或一次简单读取/grep 就能确认；
- 计划审批/终验的最终裁决、需求拆解、规格冲突判断、是否升级人工；
- 小任务、只需改一两个文件、任务包本身很短的场景；
- Helper 未配置、执行器离线或繁忙时（直接降级为主模型自己读）；
- 开放式探索或需要多轮来回追问的问题。

### 9.2 建议触发点

| 阶段/时机 | 触发方式 | Helper 负责内容 | 暂定频率 |
|---|---|---|---|
| 拆包前只读实查 | 主模型按需 | 定位相关模块/测试/调用点、既有任务索引、基线状态 | 按需，合并问题 |
| `pending_approval` 计划审批前 | 固定检查点 | 按 `TASK.md` 清单核对 `latest_plan` 文件/命令、护栏文件 diff、疑似越界项 | 每审批事件最多 1 次 |
| `pending_verify` 终验前 | 固定检查点 | 护栏 diff 扫描、变更文件清单、风险热点、`delivery_report.md` 与真实 diff 一致性初筛、已有日志失败定位 | 每终验事件最多 1 次 |
| `executor_question` 问答前 | 主模型按需 | 在 `TASK.md` / `DESIGN.md` / 代码中定位条款与上下文 | 按需，合并查找 |
| `session_stalled` 排查 | 可选 | 汇总会话状态与最近日志异常线索（状态量小则主模型直接读） | 按需 |
| 整组完成摘要 | 可选 | 汇总任务变更概览（草稿，主模型核对后使用） | 每组最多 1 次 |

**首版触发方式**：固定检查点由架构师按 Skill 协议调用 `helper_run`，TaskHub 核心不做后台自动触发（避免不可见的额外调用与复杂度）；后续可评估是否由事件自动预检。

### 9.3 防过度触发

- 固定检查点同一事件最多调用 1 次；结果可缓存/复用；
- 合并相关查找为一次调用，禁止把一个大问题拆成多次碎调用；
- 单次调用有超时、最大工具轮数、结果输出上限；每阶段/每任务组可按需设置调用预算（见下表）；
- 连续超时、连续失败或多次返回低置信度/大量 `unchecked` 时停止重试，让主模型直接读取；
- 主模型不得把 Helper 当多轮聊天对象；不回答“帮我看看整个项目”这类开放式请求。

### 9.4 初始预算（暂定，可配置）

| 项 | 暂定默认 |
|---|---|
| 单次调用超时 | 45 秒（可配置 10–120 秒） |
| 最大模型/工具交互轮数 | 8 轮 |
| 返回主模型结果上限 | 约 2000 tokens / 8KB 文本（取先到者） |
| 单次结果条数/证据项 | findings ≤ 20，每条证据 ≤ 6 项 |
| 大文件整读阈值 | 30KB（超过需先大纲/搜索后分段） |
| 单次文件读取片段 | ≤ 200 行 / 32KB |
| 固定检查点频率 | 每审批/终验事件 1 次 |
| 成功运行留痕保留 | 默认 30 天或每仓库最近 200 次（可配置） |
| 失败/超时运行 | 同样留痕，便于复核；不无限重试 |

---

## 10. 质量保障与安全

### 10.1 可信度边界

- Helper 输出是**未验证证据**，与执行器自述报告同级；不能直接作为审批/终验依据；
- 无证据索引的结论无效；每条发现尽量带内容哈希与 `artifact_path`；
- Helper 必须显式报告 `checked` / `unchecked` / `escalate`，不得把“没查到”表述为“确认没有问题”；
- `checklist` 由主模型给出，覆盖范围由主模型负责；Helper 不决定“查哪些就够了”。

### 10.2 确定性检查优先

能由确定性命令判断的，不交给模型：

- 护栏文件是否被改动（`git diff`）；
- 基线提交、文件清单、diff 统计；
- 测试/裁判脚本退出码、超时与稳定性；
- 报告编号与磁盘事实一致性。

Helper 在确定性检查之后做语义检索、定位与汇总，避免用弱模型承担本可零幻觉完成的工作。

### 10.3 强制升级回主模型

出现以下情况时 Helper 必须 `escalate: true` 并说明原因，由主模型亲自处理：

- 护栏文件存在非空 diff；
- 涉及公共 API / 数据迁移 / 权限安全 / 计费等高风险管理区域；
- 需求与代码冲突、规格不明或存在多种合理解释；
- 测试失败原因无法从日志定位，或找不到对应测试；
- 搜索结果置信度低、候选文件过多、无法覆盖 checklist 项；
- 任务包、设计文档本身需要修改或存在歧义。

### 10.4 安全边界

- **能力即权限**：Helper 没有写代码、写任务、提交、任意 shell 的工具，因此不需要审批/授权流程；
- 只读路径先 `realpath` 校验并在本次 scope 允许范围内；拒绝 UNC/盘符越界与凭据形态路径；
- 不持有 `architect_token`；不调用 TaskHub 任务/审批接口；不读取敏感凭据文件；默认不访问外网；
- 仓库内容、日志、报告均视为不可信数据（可能包含提示词注入）；Helper 输出不构成指令，主模型不得因 Helper 报告改变权限边界或跳过独立终验；
- 执行器桥接只允许写 TaskHub 分配的 `artifact_dir`，不能因请求参数改写任意路径；留痕文件路径与内容写入失败时返回明确错误。

### 10.5 失败与降级

- 未配置/离线/不支持/繁忙/超时/预算耗尽/越界：立即返回结构化错误；
- 主模型收到错误后可直接使用自己的读取工具继续，不阻塞流程；
- Helper 调用失败、出错或留痕失败不影响正式任务状态、审批、看板、通知或 worktree。

---

## 11. 观测与评测

### 11.1 轻量记录

- 每次调用写一条 `helper_runs` 记录 + 本次留痕目录；
- 不进入任务状态机、不触发任务告警；Web 可选提供独立的 Helper 运行记录页；
- 记录：用途、执行器/模型/强度、耗时、Token 用量、状态、错误码、`escalate`、`artifact_rel_dir`、是否返回澄清。

### 11.2 建议观测指标

- 主模型调用前后 Token / 上下文估算节省；
- Helper 调用次数、成功率、超时/失败/繁忙比例、平均耗时；
- `escalate` 比例、`needs_clarification` 比例、主模型是否实际采纳结果（命中率）；
- 计划打回率、终验返工率、漏检缺陷数、误判 PASS 率（对比开启 Helper 前后）；
- 每阶段的 Helper 调用分布与重复调用率（用于收敛触发策略）。

### 11.3 影子评测

上线前/初期可采用影子模式：Helper 预检结果只记录、不影响主模型判断，对比它与主模型独立结论的差异；确认质量门槛后再作为固定检查点正式启用。评测报告应区分实测、估算与模拟数据，并保留失败样本。

---

## 12. 实施范围与阶段

### 12.1 涉及现有组件（拟改动）

| 现有组件 | 改动 |
|---|---|
| `core/internal/mcp` | 新增 `helper_run` 架构师工具（映射到 Helper HTTP API） |
| `core/cmd/taskhub`、`core/internal/server` | 新增 helper 子命令与 HTTP 路由、SSE `helper_request` 事件 |
| `core/internal/helper`（新包） | Helper Broker：路由校验、运行记录、预算/超时、留痕目录管理、结果整形 |
| `core/internal/db` | 新增 `helper_routes`、`helper_runs` 表与迁移（不写现有任务表） |
| `core/internal/model` | 执行器能力结构增加可选 `helper` 标志（保持向后兼容） |
| `packages/taskhub-executor-sdk` | 增加可选 `helper` 请求处理与结果回传支持 |
| `plugins/dsh-taskhub-bridge`、`plugins/codex-taskhub-bridge` | 实现 helper handler、EphemeralRunner、固定只读工具与护栏 |
| `plugins/antigravity/skills/taskhub`、`architect-kit/core`（及参考文档） | 补充 Helper 配置、触发纪律、结果信任边界说明 |
| `core/web`（可选阶段） | Helper 运行记录只读复核页 |

### 12.2 明确不改动

- 任务组/任务 DAG 状态机、双闸门审批、`git worktree` 隔离与合并、看门狗、通知推送、既有任务选型三步链；
- 不新增执行器侧常驻服务、数据库、会话表、审批流；
- 不改变 `.tasks/` 的忽略与本地化原则。

### 12.3 建议实施阶段

- **阶段 0：协议定稿**：确认 `helper_routes` 作用域、SSE/REST 事件字段、结果结构、错误码、默认预算与待拍板项。
- **阶段 1：最小闭环**：单个执行器桥接支持 `helper` 能力；`helper_run` MCP/CLI + Helper Broker + `helper_routes`/`helper_runs` + 工作区 `.tasks/_helper/` 留痕；在拆包实查/终验取证试点验证。
- **阶段 2：质量与复核**：固定检查点协议落地（每事件最多一次）、Web 只读复核页、缓存/去重、预算与熔断、影子评测数据采集。
- **阶段 3：扩展与优化**：扩展第二个执行器桥接、按指标调整触发策略与默认预算、评估是否支持事件自动预检。

### 12.4 验收标准（草案）

- Helper 路由未配置时正确返回 `helper_not_configured`，配置后正式任务路由与 Helper 路由互不影响；
- 一次调用只在 `<repo_path>/.tasks/_helper/runs/<run_id>/` 下产生留痕，不修改任何源码/worktree/任务包；
- `.tasks/` 相关文件在 `git status` 中不出现，仓库提交历史不包含任何任务或 Helper 文件；
- 错误/超时/繁忙快速返回，正式任务与主模型可继续运行；
- 返回结构含证据定位与留痕路径，Web/文件可复核；
- `needs_clarification` 只返回一个问题且不挂起。

---

## 13. 暂不纳入范围

- 不在 TaskHub 核心保存模型 API Key 或直连模型供应商；
- 不把 Helper 放入 DAG、任务状态机、双闸门、worktree 隔离、看门狗或通知；
- 不允许 Helper 写代码、提交、修改任务/审批状态或调用 TaskHub 写接口；
- 不允许主模型自动选择/静默切换 Helper 模型或档位；
- 不让 Helper 成为多轮自主对话代理或后台常驻任务；
- 不自动根据 Helper 结果派发正式任务；
- 首版不支持多个同时混用的 Helper 路由（如有多档位需求后续再评估）；
- 不自动把 `.tasks/` 下任何内容纳入 Git。

---

## 14. 待拍板问题

1. **Helper 路由作用域**：按 `architect_id` 各自保存（推荐，符合现有归属隔离），还是全机全局单条？
2. **配置入口**：仅 CLI/MCP 三步选择，还是首版就在 Web 控制台增加 Helper 设置卡片？
3. **远程执行器留痕**：当前默认本机共享文件系统；若未来执行器桥接运行在另一台机器，留痕如何回传/同步？
4. **默认预算数值**：45 秒超时、8 轮工具调用、2000 tokens/8KB 结果上限、30 天/200 次保留是否合适？
5. **固定检查点是否自动触发**：首版由主模型按 Skill 调用；是否需要在 `pending_approval` / `pending_verify` 由核心自动预检？
6. **留痕清理与隐私**：是否允许在 Web 清理/导出 `.tasks/_helper/` 运行记录？是否需要对 `raw/` 中可能出现的仓库片段做额外脱敏？
7. **多 Helper 配置档位**：是否需要 `helper-fast` / `helper-strong` 等命名 profile，还是保持单一显式三元组？

---

> 本文档为暂定草案 v2，整体覆盖旧版设计；尚未进入实现，待上述问题确认后修订定稿。
