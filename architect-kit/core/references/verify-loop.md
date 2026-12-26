# 双闸门托管闭环（核心参考）

> 本文件属于 `architect-kit/core` 的唯一核心协议；客户端适配器只决定事件循环模式，不改变事件处置规则。

## 1. 事件监听

| `event_loop_mode` | 监听命令 |
|---|---|
| `async_background_watch` | 后台 `taskhub watch-group <GroupID> --role architect --architect <architect_id> --since-seq <N> --timeout 3600`；退出即宿主唤醒，换新 `--since-seq` 续挂 |
| `sync_watch_or_pending_actions` | 分段前台 `taskhub watch-group <GroupID> --role architect --architect <architect_id> --since-seq <N> --timeout 120`；每段结束后 `taskhub pending-actions --architect <architect_id>` 拉取未闭环待办并逐条处理 |

- `watch-group` 退出码：`0` 有事件待消费（读事件后按类型处理）；`124` 正常超时（保持现状，换新 `--since-seq` 续挂）；`125` 服务不可达（保持现状，稍后重挂，绝不回滚已完成改动）。
- 续挂前用上一条事件返回的 `seq` 作为新 `--since-seq`，避免重复消费。

## 2. 事件处置

1. **`pending_approval`（第一道闸门：计划审批）**
   - `taskhub task-info <TaskID> --role architect` 读取 `latest_plan` 的完整 `files` / `commands` / `summary` / `rollback`，并核对 `owner_architect` 与 `target_executor`；
   - 对照任务 `TASK.md` 的允许范围、禁改清单、契约与验收命令；合规 → `taskhub approve-plan <TaskID> --reason "<放行依据>" --architect <architect_id>`；偏题、超范围或漏护栏 → `taskhub reject-plan <TaskID> --reason "<打回原因>"`；
   - 执行器在审批前可修订重交（`plan_rev` 自增、不计打回）；以最新 `latest_plan` 为准。
2. **`pending_verify`（第二道闸门：独立终验）**
   - 读 `delivery_report.md`（或 `taskhub report <TaskID>`），核对 `Group ID` / `Task ID` / 链式 `Effective Base Commit` / `Merge Commit`；
   - 直接在隔离 `worktree_path` 复跑裁判脚本、回归测试与护栏 diff；不得轻信执行器自述；
   - 发现未处理问题（含非阻塞建议）用 `taskhub issue add <TaskID> --severity <blocker|suggestion|deferred> --location <位置> --summary "<问题>"` 登记；
   - 低风险边界微调可在 `worktree_path` 当场修好并复验；需要返工则写 `PATCH.md` 后 `taskhub request-rework <TaskID> --patch <PATCH.md> --reason "<原因>"`；
   - 通过 → `taskhub approve-delivery <TaskID> --summary "<终验摘要>"`（自动合入集成枝并解锁下游）。
3. **`executor_question`**：`taskhub questions <TaskID> --role architect` → 常规技术问题直接 `taskhub answer <TaskID> <Q-xx> --answer "..."`；仅规格冲突/业务未决才升级人工。
4. **`session_stalled`**：`taskhub session-state <TaskID> --role executor` 看 `runtime_status` / `last_assistant_excerpt` / `last_error`，自主选择：
   - 普通插话：`taskhub send <TaskID> --message "<指令>"`；
   - 强制打断再发：`taskhub send <TaskID> --message "<新指令>" --interrupt`；
   - 纯急停：`taskhub interrupt <TaskID> --reason "<原因>"`；
   - 终止任务：`taskhub cancel <TaskID> --reason "<原因>"`（彻底放弃时才用）。
5. **`escalated`**：打回/返工超过上限或需求冲突 → 立即停止自动放行，列明 `TaskID`、原因、证据与选项交人工拍板。
6. **`task_manual_gate_waiting` / `task_manual_released`**：`manual_hold: true` 时绝不绕过人工闸门；收到 `task_manual_released` 后按波次纪律 `taskhub dispatch <GroupID> --task <TaskID>`。
7. **`task_unlocked` / 波次推进**：确认上游已合入集成枝且基线干净后，`taskhub dispatch <GroupID>` 推送下一波；追加波次用 `taskhub add-task <GroupID> --file <task.json>`（只落库，不自动开窗）。

## 3. 同步模式（`sync_watch_or_pending_actions`）的 `pending-actions` 续办

`taskhub pending-actions --architect <architect_id>` 返回 `{"ok":true,"architect_id":"...","actions":[...]}`，按 `action` 一键续办：

| `action` | `kind` | 处置 |
|---|---|---|
| `approve_plan` | `pending_approval` | 读取 `task-info` 审批计划 |
| `approve_delivery` | `pending_verify` | 独立终验后放行或返工 |
| `answer_question` | `executor_question` | 按 `question_ids` 答复 |
| `nudge_or_interrupt` | `stalled_emitted` | 查 `session-state` 后插话/强停 |
| `resolve_escalation` | `escalated` | 人工拍板后重试或取消 |
| `release_manual_hold` | `manual_hold` | 等人类放行，不自动处理 |

- 处理完一轮后重新执行 `pending-actions`，直到 `actions` 为空；随后继续分段 `watch-group`。
- 任务组级状态与事件仍以 `new` / `watch-group` 为准，`pending-actions` 只是同步客户端的一键续办入口。

## 4. 工作流纪律

- **只合入开发集成枝**（`taskhub/<GroupID>` 或自定义 `integration_branch`）；整组 `done` 后提示用户实测，仅在用户明确下令后合回主分支。
- **动态 `Effective Base Commit` 优先**：后置任务以任务实时下发的基线为准。
- **绝不自动回滚/绝不改判状态**；`done` 只能由 `approve-delivery` 触发。

## 5. Helper 辅助与整组统一回归（按需调用）

Helper 经 TaskHub Core（唯一 Broker）路由到执行器侧独立配置的三元组，只读或只测不改，全量留痕落盘 `<repo>/.tasks/_helper/runs/<run_id>/`，主模型只收到紧凑结论。调用 `helper_inspect` / `helper_review` / `helper_test` / `helper_triage` 返回 `helper_not_configured` 时，先按三步独立问题框请用户选定执行器（仅在线且 `capabilities.helper == true`）→ 模型 → 推理强度，再 `helper_configure` 写入路由；严禁静默选默认或混用正式任务三元组。

- **`pending_approval`**：长计划/大范围改动可用 `helper_review` 初筛、`helper_inspect` 核查影响面与代码事实；审批裁决由主模型对照 `TASK.md` 与 `latest_plan` 亲自完成。
- **`executor_question`**：可用 `helper_inspect` 查证代码事实/Git 历史/第三方源码，用 `helper_review` 核对跨端一致性；答复前主模型必须复核，禁止把 Helper 推测当事实。
- **`session_stalled`**：长日志与卡死根因可用 `helper_triage`（必要时允许复现）定位、`helper_inspect` 查现状；插话/强停仍由主模型依据 `session-state` 决定。
- **`pending_verify`**：大 diff/跨端一致性用 `helper_review` 辅助、回归失败用 `helper_triage` 分析日志、也可用 `helper_test` 只测不改地复跑回归；但不得以 Helper 自述替代架构师亲自复跑与审读。
- **整组收尾**：全部子任务合入开发集成枝后、向用户汇报交付前，对涉及功能联动或非平凡改动的任务组调用 `helper_test` 针对整组 `DESIGN.md` / `MANIFEST.md` 跑统一回归与需求级集成测试，核查 `workspace_mutated == false` 与测试退出码后再交付；失败先定位修复并复跑。
- **边界**：需求拆解、撰写 `DESIGN.md` / `TASK.md` / 验收裁判脚本、最终审批与终验裁决禁止外包；护栏 diff、`git status` 等确定性命令优先直接执行。Helper 输出仅作**未验证证据**，最终裁决与独立复验归架构师主模型。
