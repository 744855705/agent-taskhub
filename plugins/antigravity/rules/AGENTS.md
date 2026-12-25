# plan-and-verify 固定启动指令路由（确定性触发，不靠猜测）

当用户在消息开头使用以下任意固定指令前缀时，**必须立即按对应技能执行**（先用 `read_file` 读取对应 `SKILL.md`，严格遵守其中全部护栏与流程，不得略过或自行改写工作流）：

| 固定触发口令（中 / 英等价） | 必读技能 | 固定执行动作 |
|---|---|---|
| `#拆包 <需求或已定方案>`<br>`#taskhub plan <需求>` | `plan-split` | 实查当前工作区基线与代码 → 拆分无日期编号任务组（`G00x`）+ `TASK.md` + 不可改裁判脚本 + `.tasks/INDEX.md` + `group.json` → `taskhub up && taskhub create-group` 注册 `staged` → 后台挂起 `taskhub watch-group <GroupID> --role architect` → 输出唯一的 `taskhub start-group <GroupID>` 启动命令供用户触发。 |
| `#托管 <GroupID>`<br>`#taskhub watch <GroupID>` | `verify-audit` | 确保 `taskhub up` 在跑 → 立即后台挂起/续接 `taskhub watch-group <GroupID> --role architect`，自动接管该组全部 `pending_approval`、`executor_question`、`session_stalled`、`pending_verify`、波次 `dispatch` 与 `escalated` 事件。 |
| `#验收 <TaskID 或 GroupID>`<br>`#taskhub verify <ID>` | `verify-audit` | 在任务隔离 `worktree_path` 内独立核查护栏与复跑裁判脚本，更新 `.tasks/INDEX.md` 并给出 `PASS` / `REWORK` 裁决（通过时 `approve-delivery` 合入开发集成枝，绝不自动合主干）。 |
| `#救场 <TaskID>`<br>`#taskhub rescue <TaskID>` | `rescue-patch` | 仅用最小上下文定位阻塞根因，写入 `PATCH.md`，更新 `.tasks/INDEX.md` 并调用 `taskhub request-rework` 唤醒对应执行会话。 |
| `#合主干 <GroupID>`<br>`#taskhub merge <GroupID>` | `verify-audit` | 仅在用户明确下令时执行：确认主干工作区干净且组内任务全 `done` 后，将开发集成枝 `taskhub/<GroupID>` 以 `--no-ff` 合入主分支、清理集成枝并回填 `.tasks/INDEX.md`。 |

## 约束提醒
- 只有在用户已经明确使用上述触发口令（或明确说“按这个方案拆任务并交给执行器”）时才进入拆包建组；此前讨论方案阶段只做方案探讨，不提前建组或启动执行。
- 首次启动触发（`taskhub start-group <GroupID>`）固定由用户在锚定工作区发起；所有开发成果只合入开发集成枝，未经 `#合主干` 绝不改动主分支。
