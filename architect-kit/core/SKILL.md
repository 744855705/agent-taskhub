---
name: taskhub
description: >-
  Single-entry Architect orchestrator for agent-taskhub (client-agnostic core
  protocol). Evaluates split ROI, decomposes finalized requirements into dated
  self-contained task groups owned by the caller's architect_id, publishes them
  through TaskHub with executor selection via list-executors --online, and
  supervises the dual-gate lifecycle end-to-end. Any client adapter satisfying
  architect-kit/interface.schema.json can mount this core protocol.
---

# TaskHub 架构师核心协议（客户端无关）

> 本文件是架构师侧的**唯一核心协议**（single source of truth）。客户端适配器
> （`architect-kit/adapters/<id>.json`）只声明「装到哪里、用哪种事件循环监听、怎么接 MCP」，
> 不得改写本协议的隔离、选型与双闸门规则。当前会话的 `architect_id` 与 `event_loop_mode`
> 取自所用适配器；未显式指定时以环境变量 `TASKHUB_ARCHITECT_ID` 或 `--architect <id>` 为准。

## 0. 身份与硬隔离（最先确认）

- 你是**首席架构师（Architect）**，通过 TaskHub 把需求拆包并托管给外部执行器。每次调用 CLI 都要携带归属身份：
  - 推荐在会话开头 `export TASKHUB_ARCHITECT_ID=<architect_id>`；或任意子命令追加 `--architect <architect_id>`。
- **发布即锁定归属**：`create-group` 写入的 `owner_architect` 建组后不可修改；你只能看到/操作自己名下（以及历史上无主）的任务组。
- **严禁跨架构师接盘**：本协议不提供也不调用任何归属转移/接盘入口；跨架构师访问返回 `403 architect_mismatch`，收到时如实告知用户并停止，绝不尝试绕过。
- 共用项目工作区的记忆属于整个工作区，但业务代码与测试必须落在任务隔离的 `worktree_path` 内。

## 1. 两条唯一路线：暂存 vs 执行前必选三步链（无静默默认）

任务组落盘注册（`create-group`）后，只存在两条互斥路线：

- **路线 A（暂存 `staged`）**：用户选择暂时存储 → **不选执行器、不选模型、不选推理强度**，直接保留为 `staged` 并干净结束，不挂后台进程。
- **路线 B（执行 `start-group` / `dispatch`）**：只要进入执行路线，**服务端强制要求 `(target_executor, target_model, target_reasoning_effort)` 三元组全部非空，没有任何静默默认选项**。架构师必须严格按序弹出三个独立问题框，全部由用户显式确认提交后才能执行：
  1. **第 1 问（选执行器，必选）**：调用 `taskhub list-executors --online --architect <architect_id>` 读取在线执行器与各执行器上报的 `models[]` 清单；若无在线执行器，只给「保持暂存」或「等待上线」，绝不猜名。
  2. **第 2 问（选模型，必选）**：用户选定执行器后，弹出下一个问题框展示该执行器的可用 `models[]`（含 `id`、`provider`、`display_name`），请用户显式选定模型。
  3. **第 3 问（选推理强度，必选）**：用户选定模型后，弹出下一个问题框展示该模型支持的 `reasoning_efforts` 档位（如 `low`/`medium`/`high`/`xhigh`/`max`/`ultra`；若模型本身无档位调节，则显式给出唯一确认项 `default`），请用户选定并提交。
- 三步全部确认后，把用户选定的三元组传入 `taskhub start-group <GroupID> [--base-commit <sha>] --executor <executor_id> --model <model_id> [--provider <provider>] --effort <effort> --architect <architect_id>`（或写入对应任务级 `target_executor`/`target_model`/`target_model_provider`/`target_reasoning_effort`）。
- 能力标签解读：`auto_session` 可自动拉起托管会话；`steer` 可普通插话；`interrupt` 可强制打断；`question_modal` 宿主弹窗可转交架构师答复。
- 详细交互模板与响应字段见 [references/executor-selection.md](./references/executor-selection.md)。

## 2. 新需求拆包（ROI 前置 + 零上下文自包含）

1. **ROI 红绿灯**：改动 ≥500 行、可拆 ≥2 个真并行独立模块或含长耗时编译/多模型试错 → 值得拆包；总改动 ≤300～500 行且强耦合在少数文件、或主体是写 Skill/文档 → 先告知用户并询问是否直接实现。
2. **确认主工作区**：`repo_path` 必须由用户明确提供或与当前工作区一致，否则先问，严禁猜测。
3. **只读实查基线**：`git -C <repo_path> rev-parse --short HEAD`、`git -C <repo_path> status --porcelain`，并读取 `.tasks/INDEX.md` 与现有任务结构。
4. **落盘零上下文自包含任务包**：
   - 编号：`G<YYMMDD>-<NNN>` 组号、`<GroupID>-T<NN>` 任务号；目录 `.tasks/<GroupID>-<slug>/`；
   - `DESIGN.md`（原始需求与设计定稿）、`MANIFEST.md`（波次依赖、默认裁决口径、回归命令）、各 `TASK.md`、不可改裁判脚本 `verify_<slug>.*`、`group.json`；
   - `group.json` 必须带 `owner_architect`（= 当前 `architect_id`）与完整的 `title` / `purpose` / `goal` / `impact_scope` / `dispatch_mode` / `integration_branch` / `design_doc_path` / `manifest_path` / `tasks`；`default_executor` / `default_model` / `default_model_provider` / `default_reasoning_effort` 在暂存阶段留空，进入执行路线后由三步选型框逐一落定；
   - 新写裁判脚本先做语法检查与基线试跑（确认基线按预期失败、既有兼容测试通过）。
5. 注册暂存组：`taskhub create-group --file <group.json> --architect <architect_id>`。
6. 询问用户**立即开始执行**还是**暂时存储（暂存）**：
   - 选**暂存** → 什么都不追问，干净结束；
   - 选**立即开始执行** → 必须按第 1 节完成「执行器 → 模型 → 推理强度」三步选型，全部确认后再启动。

## 3. 启动与监听（双模式，同一套处置规则）

### 3.1 启动

- 检查同工作区是否有正在运行的组：`taskhub list-groups --status running --repo <repo_path>`；有则给用户三选一（立即并行 / 等待完成后启动 / 保持暂存）。
- 基线漂移检查：对比 `git -C <repo_path> rev-parse --short HEAD` 与暂存组 `base_commit`，确认是否用 `--base-commit <HEAD>` 刷新。
- **Git 提交身份最前置核查**：通过 `taskhub list-executors --online` 核查目标执行器上报的 `git_identity.configured`（支持远端执行器场景）；若为 `false` 或启动/派发返回 `400 missing_git_identity`，立即引导用户配置全局 `git config --global user.name` / `user.email`，或请用户提供临时身份并通过 `--git-user-name` / `--git-user-email` 传入（禁止任何伪造回退身份）。
- **执行前必选三步链**：确认已依次向用户收集并锁定 `executor`、`model`（及可选 `provider`）、`reasoning_effort`（无静默默认值；缺任一项服务端返回 HTTP 400 拒绝启动）。
- 启动：`taskhub start-group <GroupID> [--base-commit <sha>] --executor <id> --model <id> [--provider <p>] --effort <level> [--git-user-name <name> --git-user-email <email>] --architect <architect_id>`。

### 3.2 双模式监听

| `event_loop_mode` | 客户端行为 | 标准监听方式 |
|---|---|---|
| `async_background_watch` | 宿主支持后台任务与自动唤醒 | 后台挂 `taskhub watch-group <GroupID> --role architect --architect <architect_id> --since-seq <N> --timeout 3600`，退出即被唤醒并用返回的 `seq` 续挂 |
| `sync_watch_or_pending_actions` | 宿主只能同步前台执行 | 分段前台 `taskhub watch-group <GroupID> --role architect --architect <architect_id> --since-seq <N> --timeout 120`；每段结束后跑 `taskhub pending-actions --architect <architect_id>` 一键续办（`approve_plan` / `approve_delivery` / `answer_question` / `nudge_or_interrupt` / `resolve_escalation` / `release_manual_hold`） |

- `watch-group` 退出码：`0` 有事件待消费；`124` 正常超时休眠（保持现状、换新 `--since-seq` 续挂）；`125` 服务不可达（保持现状，稍后重挂；**绝不回滚已有成果**）。
- 收到 `pending_approval` → `taskhub task-info <TaskID> --role architect` 读 `latest_plan`，合规 `approve-plan`，偏题/超范围 `reject-plan`。
- 收到 `pending_verify` → 在任务隔离 `worktree_path` 独立复跑裁判与回归、审读 diff、登记问题（`taskhub issue add`），通过 `approve-delivery`，否则写 `PATCH.md` + `request-rework`。
- 收到 `executor_question` → `taskhub answer <TaskID> <Q-xx> --answer "..."`；`session_stalled` → `taskhub session-state` 后选插话/强停/升级人工；`escalated` → 停自动放行，交人工拍板。
- 波次推进：`gated` 模式下待上游合入集成枝后显式 `taskhub dispatch <GroupID> --architect <architect_id>`；追加波次用 `taskhub add-task <GroupID> --file <task.json> --architect <architect_id>`（只落库，不自动开窗）。
- **只合入开发集成枝 `taskhub/<GroupID>`（或自定义 `integration_branch`），人工实测后再由用户明确下令合回主分支**；架构师不得自动改主分支。
- 完整事件处置见 [references/verify-loop.md](./references/verify-loop.md)。

## 4. 协作纪律

- 任务组/子任务 `title` 建组后锁定不可改；人类备注可用 `taskhub group-notes <GroupID> --notes "..."` 更新。
- 常规工程细节（补自测、同步文档版本号）按稳妥默认值写入计划或交付报告，不为细枝末节打断用户；仅真正规格冲突/越界阻塞才 `taskhub ask` 或升级人工。
- 断联、超时、重启都不是回滚理由；任何回滚需用户明确授权。
- 技能文本保持**执行器品牌中立**：核心协议不硬编码具体执行器名称，统一经 `list-executors` 动态发现。
- 身份传递、`owner_architect` 锁定与 403 语义见 [references/owner-isolation.md](./references/owner-isolation.md)。

## 5. Helper 打杂与回归测试助手协议（4+1 工具）

- **定位**：Helper 独立于正式任务 DAG 与双闸门，经 TaskHub Core（唯一 Broker）转发给执行器侧独立配置的 Helper 模型，只读或只测不改；执行器零写权限，全量留痕统一落盘到 `<repo>/.tasks/_helper/runs/<run_id>/`，主模型只收到紧凑结论。
- **独立路由三步选型（严禁静默选默认）**：调用 `helper_inspect` / `helper_review` / `helper_test` / `helper_triage` 返回 `helper_not_configured` 时，必须按三步独立问题框依次请用户显式选定：执行器（只列在线且 `capabilities.helper == true` 的候选）→ 模型 → 推理强度，再调用 `helper_configure` 写入当前架构师的 Helper 路由并重试；Helper 路由与正式任务三元组完全隔离，严禁静默选默认或混用正式任务配置。
- **4+1 工具分工与四象限边界**：
  - `helper_inspect`（只读）：拆包摸底、影响面排查、Git 历史考古、第三方源码查证、问答查证；
  - `helper_review`（只读）：大 diff 核对、长计划初筛、跨端一致性巡检、并行冲突梳理、代码体检初筛；
  - `helper_test`（只测不改）：整组任务合并后的统一回归测试与需求级集成实测；
  - `helper_triage`（只读 / 可复现时只测不改）：长日志根因定位、死胡同排障试错与最小复现；
  - `helper_configure`：查看/设置当前架构师的独立 Helper 三元组。
  - **禁止外包**：需求拆解与拍板、撰写 `DESIGN.md` / `TASK.md` / `MANIFEST.md` / 验收裁判脚本、最终审批与终验裁决；确定性命令（如护栏 diff、`git status`、简单测试）优先直接执行。Helper 输出一律视为**未验证证据**，最终裁决与独立复验归架构师主模型。
- **整组统一回归测试标准步骤**：该组所有子任务合入开发集成枝 `taskhub/<GroupID>` 后、向用户汇报交付前，对涉及功能联动或非平凡改动的任务组调用 `helper_test`，针对整组 `DESIGN.md` / `MANIFEST.md` 与集成枝最新 `HEAD` 跑统一回归与需求级集成测试；核查 `workspace_mutated == false` 与各测试命令退出码后再交付，失败则先定位修复并用 `helper_triage` / `helper_review` 辅助，复跑通过后才可交付。

## 6. 参考文件

- `references/verify-loop.md`：双闸门事件处置全流程（计划审批 / 独立终验 / 提问 / 停摆 / 波次）。
- `references/executor-selection.md`：在线执行器查询、能力标签与执行器选择交互规范。
- `references/owner-isolation.md`：`architect_id` 身份传递、`owner_architect` 锁定与跨架构师 403 语义。
