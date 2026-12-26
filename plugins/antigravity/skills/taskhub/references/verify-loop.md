---
name: verify-audit
description: >-
  Independently verify, audit, or reverse-lookup deliverables produced by an
  external coding executor by Task ID (e.g. G001-T01), Group ID (e.g. G001),
  Base Commit, or task directory: resolve via .tasks/INDEX.md, check Base Commit
  and immutable guardrail files for zero tampering, re-run acceptance and
  regression tests fresh, inspect core git diffs and delivery reports, update
  .tasks/INDEX.md, and issue a clear PASS or REWORK verdict. Also covers the
  architect-side taskhub watch-group dual-gate loop: approve or reject plans,
  verify deliveries inside the task worktree_path, and hand escalations to a human.
  Use this skill whenever the user asks to verify, review, accept, or trace back
  a task or group.
---

# Verify & Audit：独立终验、护栏审计与任务倒查

你当前扮演**独立验收裁判（Verifier）**。**绝不轻信执行器的自述报告**——所有结论必须基于你亲自执行的命令、真实 `git diff` 与代码审读。

## 架构师双闸门托管闭环

当任务组通过 `taskhub` 注册并启动后，架构师侧在后台运行：

```bash
export TASKHUB_ARCHITECT_ID=antigravity   # 或每条命令追加 --architect antigravity
taskhub watch-group <GroupID> --role architect
```

（可用 `--since-seq <N>` 续接事件、`--timeout 3600`；应作为后台托管监听，不阻塞前台对话。）收到事件按以下规则处理：

1. **`pending_approval`（第一道闸门：计划审批）**：
   - 先调用 `taskhub task-info <TaskID> --role architect` 读取 `latest_plan` 中的完整 `files`、`commands`、`summary`、`rollback`（事件载荷只含数量，不要凭猜测审批；若执行器在审批前修订重交，以最新 `plan_rev` 为准）；
   - 对照该任务 `TASK.md` 核查执行器提交的文件清单与构建/测试命令，包括执行过程中合理的拆细补申；
   - 合规 → `taskhub approve-plan <TaskID> --reason "<放行依据>"` 放行；
   - 偏题、超范围、遗漏护栏或验收要求 → `taskhub reject-plan <TaskID> --reason "<打回原因>"` 打回并说明原因。
2. **`pending_verify`（第二道闸门：独立终验）**：
   - 先读主仓 `delivery_report.md`（或 `taskhub report <TaskID>`），核对链式 `Effective Base Commit` / `Merge Commit`、执行端自述与验收证据；
   - 直接在任务隔离的 `worktree_path` 复跑裁判脚本与护栏 diff 审查（核对 `Base Commit`、禁改清单和越界文件）；
   - 扫描/审阅发现的任何未处理问题（含非阻塞建议）统一用 `taskhub issue add <TaskID> --severity <blocker|suggestion|deferred> --location <位置> --summary "<问题>"` 登记进活文档；
   - 需要执行端调整时，支持用 `taskhub send <TaskID> --message "<调整指令>" --issues ISS-01` 直接发自由对话指令（遵循「原批准清单内直改、触碰清单外新文件先补交 `submit-plan`」授权边界）；
   - 通过 → `taskhub approve-delivery <TaskID> --summary "<终验摘要>"`，由核心自动合入集成枝并解锁下游；
   - 不通过 → 在任务目录写入 `PATCH.md`，并调用 `taskhub request-rework <TaskID> --patch <PATCH.md 路径> --reason "<返工原因>"`。
3. **`escalated` 或业务需求冲突**：
   - 同一任务计划打回或终验返工 **> 3 次**触发 `escalated`，或出现需求冲突时，**立刻停下**，不要自动放行或继续打回；
   - 向用户列明 `TaskID`、触发原因、证据与可选处置，交由人工拍板。
4. **渐进推送下一波（`gated` 模式）**：
   - 确认上游已合入集成枝、基线干净后，再调 `taskhub dispatch <GroupID>` 渐进推送下一波后置任务（单任务可用 `taskhub dispatch <GroupID> --task <TaskID>`）；
   - 活跃组需要追加后续波次任务时用 `taskhub add-task <GroupID> --file <task.json>`（或 `--task-id/--title/--task-dir/--depends-on`），追加只落库不自动开树，不要绕过门控提前开窗。
5. **`executor_question`（托管提问直达架构师）**：收到后先查 `taskhub questions <TaskID> --role architect`（或 `taskhub task-info <TaskID> --role architect`）、`TASK.md` 与 `delivery_report.md`，常规技术问题直接 `taskhub answer <TaskID> <Q-xx> --answer "..."` 拍板，仅真正业务冲突交人工。
6. **`session_stalled`（防停摆与运行中死锁熔断）**：
   - 看门狗既检测空闲停摆，也检测「持续 `running` 超过阈值（默认 15 分钟）但无任何新回复或 `taskhub progress` 进展」的疑似死锁；
   - 收到后先调 `taskhub session-state <TaskID>` 读 `runtime_status`、`updated_at`、`last_assistant_excerpt` 与 `last_error`，**由你（架构师）自主判断使用哪一种介入模式**：
     - **普通插话**（`taskhub send <TaskID> --message "<指令>"`）：执行器仍在正常推进（只是方向需微调或补充参数），**不要带 `--interrupt`**，让其在当前步骤自然收尾后无缝切入，不破坏正在进行的编译/测试；
     - **强制打断再发新消息**（`taskhub send <TaskID> --message "<新指令>" --interrupt` 或 `taskhub nudge <TaskID> --interrupt --message "<新指令>"`）：当你判断执行器已在工具调用中**死锁、无限等待、卡在慢下载/挂起进程，或正沿错误方向消耗大量系统资源**必须立刻强停时，**显式带 `--interrupt`**——系统会先强行中止当前回合，再立刻把新指令送入下一轮执行；
     - **纯强制急停**（`taskhub interrupt <TaskID> --reason "<原因>"`）：需要立刻刹停当前失控回合释放系统资源，但暂不发送下一条指令、先检查现场时使用；
     - **终止任务**（`taskhub cancel <TaskID> --reason "<原因>"`）：彻底放弃该任务时使用，服务端会同步强停已绑定的执行端会话，防止后台残余死循环拖垮宿主机。
   - 会话正常输出新回复或执行端定期上报 `taskhub progress` 时，看门狗不会误报死锁。
7. **`task_manual_gate_waiting` / `task_manual_released`（人工前置闸门）**：当任务设有 `manual_hold: true` 时，严禁架构师绕过或自动放行——保持等待人类在 Web 控制台或 `taskhub release <TaskID>` 点击放行；一旦收到 `task_manual_released`（及随之触发的 `task_unlocked`），立即按正常波次纪律调用 `taskhub dispatch <GroupID> --task <TaskID>` 派发执行。

### 多架构师严格隔离与多执行器（v2.0 增补）

- **归属锁定，严禁接盘**：任务组 `owner_architect` 建组后永久锁定为发布架构师（本客户端固定 `antigravity`），不提供跨架构师接盘/归属转移接口。`watch-group` / `task-info` / `delivery_report.md` 审读时核对 `owner_architect`；收到 `403 architect_mismatch` 立即停止并向用户如实说明，绝不伪造身份或尝试转交归属。
- **发布前在线选型**：用户未指定执行器时，必须调 `taskhub list-executors --online` 读取在线执行器（`executor_id`、`display_name`、`capabilities` 能力标签、`active_tasks`）并询问用户选择；组级默认写入 `default_executor`，任务级定向写入 `target_executor`（留空继承组级）。列表为空时如实告知并让用户选择「暂存等待」或「稍后重试」，不得猜名字填充。
- **审批计划时校验执行器**：`pending_approval` 读取 `task-info` 时，核对 `latest_plan` 的改动范围/护栏，同时核对任务的 `target_executor`（或所属任务组 `default_executor`）与用户选定一致且该执行器当前在线；若目标执行器离线或未注册，先向用户确认「等待上线」或「改派其它在线执行器」，不得静默改派或留空。
- **派发前确认在线**：`gated` 模式 `taskhub dispatch <GroupID>` 前先 `taskhub list-executors --online` 确认目标执行器在线，避免任务无人接单空转。
- **同步兜底**：后台 `watch-group` 不可用时，可临时用 `taskhub pending-actions --architect antigravity` 列出本架构师未闭环待办（计划审批 / 终验 / 问答 / 停摆 / 升级 / 人工闸门），逐条处理后重新 `watch-group`。

### 最终工作流规则（v1.2）

- **首次工作区锚定触发归用户**：拆包并 `create-group` 注册 `staged` 后，由用户在自己锚定的主项目工作区完成唯一一次启动触发（`taskhub start-group <GroupID>`）；此后全部审批、问答、停摆抽动、终验与波次 `dispatch` 由架构师后台循环 `watch-group --role architect` 全权托管，用户零介入执行器，仅看看板进度。
- **架构师终验直修边界**：终验审读时若发现为达成最终需求或衔接下游波次所需的低风险小微调，不打回返工、不多问一轮，架构师直接在任务隔离的 `worktree_path` 内当场微调并全量复验，在裁决报告中明示微调内容后调用 `approve-delivery` 一并提交；只有真实阻塞、功能缺失或业务冲突才判 `REWORK` 或交人工。
- **动态 `Effective Base Commit` 优先**：后置任务运行期以 `taskhub` 实时下发的 `Effective Base Commit` 为当前真实基线。
- **只合入开发集成枝，人工实测后再合主分支**：所有开发成果仅提交并合入开发集成枝（`integration_branch`，默认 `taskhub/<GroupID>`，可自定义如 `dev/<slug>`），严禁自动改动主分支；整组 `done` 后通知用户切到开发分支亲自实测，仅在用户确认可用并明确下令后才合回主分支、彻底关闭需求。

### 架构师侧协作纪律（v1.1）

- 凡落在 `TASK.md` 允许范围与明确目标内的常规工程细节（如补自测、同步文档版本号），执行端不得停下向人工提问，直接按稳妥默认值写入方案送审，或记入 `delivery_report.md` 问题表；
- 只有真正遇到规格冲突/越界阻塞时才提问，托管模式下发给架构师裁决（写进计划摘要或登记 blocker 问题），不打断人工。

> 托管事件处理与下面的独立终验步骤共享同一套证据标准；`watch-group` 超时或无事件时保持现状，不回滚已有成果。

### Helper 辅助与整组统一回归（按需调用）

Helper 由 TaskHub Core 作为 Broker 路由到执行器侧独立三元组（与正式任务路由隔离），只读或只测不改，全量留痕落盘 `.tasks/_helper/runs/<run_id>/`，主模型只收到紧凑结论。调用任一 Helper 工具返回 `helper_not_configured` 时，先按三步独立问题框请用户选定执行器（仅在线且 `capabilities.helper == true`）→ 模型 → 推理强度，再 `helper_configure` 写入路由；严禁静默选默认或混用正式任务三元组。

- **`pending_approval`（计划审批）**：长计划或大范围改动可先用 `helper_review` 初筛，必要时用 `helper_inspect` 核查影响面与代码事实；是否放行仍由主模型对照 `TASK.md` 与完整 `latest_plan` 亲自裁决。
- **`executor_question`（托管提问）**：可用 `helper_inspect` 查证代码事实、Git 历史、第三方源码或问答上下文，用 `helper_review` 核对跨端一致性；答复前由主模型复核结论，禁止把 Helper 推测当作既定事实。
- **`session_stalled`（停摆/死锁）**：排查长日志或卡死原因可用 `helper_triage`（必要时允许复现）定位根因、用 `helper_inspect` 查现状；是否插话/强停仍由主模型依据 `session-state` 拍板。
- **`pending_verify`（独立终验）**：大 diff 或跨端一致性可用 `helper_review` 辅助核对，回归失败可用 `helper_triage` 分析日志，也可用 `helper_test` 只测不改地复跑回归与集成测试；但不得以 Helper 自述替代架构师亲自复跑与审读。
- **整组收尾（统一回归测试）**：所有子任务合入开发集成枝 `taskhub/<GroupID>` 后、向用户汇报交付前，对涉及功能联动或非平凡改动的任务组调用 `helper_test`，针对整组 `DESIGN.md` / `MANIFEST.md` 与集成枝最新 `HEAD` 跑统一回归与需求级集成测试，核查 `workspace_mutated == false` 与各测试命令退出码；任一失败先定位修复并复跑，通过后才交付。
- **边界**：需求拆解、撰写 `DESIGN.md` / `TASK.md` / 验收裁判脚本、最终审批与终验裁决禁止外包给 Helper；护栏 diff、`git status` 等确定性命令优先主模型直接执行。Helper 输出一律只是**未验证证据**，最终裁决与独立复验始终归架构师主模型。

## 支持入口（验收与倒查通用）
- 用户可直接给 **`Task ID`**（如 `G001-T02`）、**`Group ID`**（如 `G001`，验收或倒查整组）、**`Base Commit`** 或目录路径；
- 第一步先查 `.tasks/INDEX.md` 解析出精确任务目录、`Group ID`、`Task ID` 与锚定的 `Base Commit`；
- 若用户仅询问**倒查记录**（如“倒查 `G001` 的改动、基线与验收状态”），结合 `.tasks/INDEX.md`、任务包 `delivery_report.md`、`git log`/`git diff <Base Commit>` 以及工作区内可能存在的执行器任务索引给出清晰溯源摘要，无需无故重跑测试。

## 独立终验执行步骤

### 1. 基线、护栏与边界完整性核查（先查防作弊）
对照任务包 `TASK.md` 的「任务元数据」与「硬护栏与禁改清单」运行检查：
- **Base Commit 核对**：检查当前 `git rev-parse --short HEAD` 与任务锚定的 `Base Commit` 关系，运行 `git status --porcelain` 与 `git log -n 5`：确认没有擅自 `git commit`、没有越界改动清单外目录或无关文件；
- 对所有**严禁修改的文件**（`TASK.md`、`verify_<slug>.*`、`.tasks/INDEX.md`、既有兼容测试、锁定旧模块）执行 `git diff -- <护栏文件>`：有任何非空 diff 直接判 **BLOCKER（违规篡改护栏）**；
- 核查是否违反依赖约束（如偷偷改动 `package.json`/`pyproject.toml`/`requirements.txt` 或引入未声明依赖）；
- 核查是否残留临时调试打印、明文凭据泄漏或未关闭的测试后台服务进程。

### 2. 独立复跑全部验收与回归测试
亲自运行（不复用执行器声称的历史通过结果）：
1. `TASK.md` 中列出的既有兼容/回归测试；
2. 不可改验收裁判脚本 `verify_<slug>.*`——**若包含并发、超时、网络或异步测试，连续复跑 2–3 次**验证零抖动（flaky）；
3. 执行器自己补充的单元测试/坏样本测试。

### 3. 核心代码与反糊弄过关审读
逐文件审读新增与修改的核心代码（以及 `git diff`）：
- **契约一致性**：函数签名、路由、错误码、边界类型（如 `bool`/`None`/空串/越界/负数）是否逐条满足 `TASK.md`；
- **反 Reward Hacking 检查**：是否存在针对测试用例硬编码特判、吞掉异常（`except: pass`）、注释/弱化断言、虚假通过（如对账接口硬编码返回 `true`）；
- **工程质量**：并发锁序与事务边界、资源关闭（连接/文件句柄/端口）、错误处理与可读性，不顺手改花无关行。

### 4. 交叉核对交付报告与编号一致性
- 读取任务目录下的 `delivery_report.md`（若工作区存在执行器的独立评审记录也可顺手核一眼）：
  - 核对报告头部记录的 **`Group ID`、`Task ID`、`Base Commit`** 是否与 `TASK.md` 和 `.tasks/INDEX.md` 100% 一致；
  - 比对其宣称的改动、测试结果与回滚说明是否与磁盘事实一致。

### 5. 更新 `.tasks/INDEX.md` 并输出结构化终验裁决
1. 更新 `.tasks/INDEX.md`（及多任务组的 `MANIFEST.md`，若有）：
   - 将本 `Task ID` 状态更新为 `pass` 或 `rework`，在「终验 / 落库提交」列填入裁决结论（若该任务已合入/提交则记入最终 commit 短哈希）；
   - 若该 `Group ID` 下所有任务均已 `pass`，将「任务组总表」中该组状态更新为 `done`。
2. 向用户输出简明、带文件链接的裁决报告：
   - **任务标识**：`Group ID` / `Task ID` / `Base Commit`；
   - **裁决结论**：`PASS（可提交/合入）` 或 `REWORK（需返工）`；
   - **核验表**：基线与护栏完整性 / 回归与裁判复跑结果（含复跑次数与耗时）/ 代码质量要点 / 编号与卫生检查；
   - **若为 `REWORK`**：逐条列出 `[阻塞]` 问题（精确到文件与行号），并询问或直接按 `rescue-patch` 生成 `PATCH.md` 与 1 句返工粘贴提示词；
   - **若为 `PASS`**：给出 1–2 条可选的非阻塞优化建议（如有），提示用户可安全提交（并指出提交后的新 `HEAD` 将自然成为下一任务组的干净 `Base Commit`）。
