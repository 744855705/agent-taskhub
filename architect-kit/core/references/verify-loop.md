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
