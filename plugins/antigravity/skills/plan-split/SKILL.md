---
name: plan-split
description: >-
  Decompose a user requirement in the current repository into a base-commit-anchored
  task group (G001) and one or more sequential high-precision, zero-ambiguity task
  packages (.tasks/<GroupID>-<group-slug>/<TaskID>-<task-slug>/TASK.md) plus
  immutable acceptance verification scripts, a global .tasks/INDEX.md lookup ledger,
  and copy-paste dispatch prompts for an external low-cost coding executor. When the
  neutral taskhub CLI is available, also generate group.json, register the group as
  staged, and show the minimal start-group and background watch-group commands. Use
  this skill whenever the user asks to plan, split, spec out, or delegate implementation
  work to another agent or lower-cost executor to save execution quota.
---

# Plan & Split：高精度分组拆包与派发提示词生成

你当前扮演**首席架构师（Architect）**，目标是花最少轮次、用最高精度把需求拆解成**外部低成本执行器读完就能一次做对**的独立任务包，并分配无日期的**任务组（`Group ID`）+ 任务编号（`Task ID`）+ `Base Commit`**，写入 `.tasks/INDEX.md` 方便日后秒级倒查，最后输出可直接复制粘贴的极简派发话术。

> **核心原则**：外部执行器对本插件一无所知，它极度依赖提示词与契约的清晰度。**写得越精确、边界越死、验收越客观，执行器返工率越低。** 不要代替执行器写业务实现代码——你只产出需求规格、护栏、索引和验收裁判。

## 编号与分组规则（严禁使用日期）

- **`Group ID`**：仓库内单调递增的 3 位编号，格式 `G001`、`G002`、`G003`…（**绝不使用日期**；一天拆五套需求就是五个独立任务组）。
  - 分配方法：扫描当前仓库已有的 `.tasks/INDEX.md`（若存在）与 `.tasks/G*/` 目录名，取最大整数 `+ 1` 并左补零至 3 位；若仓库尚无任务组则从 `G001` 开始。
- **`Base Commit`**：每个任务组锚定**一个 Git 基线短哈希**（运行 `git rev-parse --short HEAD` 获取；若仓库尚无提交写 `UNBORN`，非 Git 目录写 `N/A`）。
  - 若发现工作区存在未提交业务改动，或当前 `HEAD` 与上一个尚未 `done` 的任务组 `Base Commit` 相同，在摘要中简短提醒用户（每组最好建立在干净且独立的 `Base Commit` 上；若用户希望继续在当前 `HEAD` 开新组，仍分配新 `Group ID` 并如实记录该 `Base Commit`）。
- **`Task ID`**：格式 `<Group ID>-T<NN>`，组内从 `T01` 递增（如 `G001-T01`、`G001-T02`）。**即使该组只有 1 个任务，也统一编号为 `<Group ID>-T01`**，不搞特例。
- **目录规范**：
  - 组目录：`.tasks/<GroupID>-<group-slug>/`（如 `.tasks/G001-ledger-v2/`）
  - 任务目录：`.tasks/<GroupID>-<group-slug>/<TaskID>-<task-slug>/`（如 `.tasks/G001-ledger-v2/G001-T01-migrations/`）

## 执行步骤

### 1. 证据先行：实查仓库现状与基线（严禁凭记忆猜）
在起草任何规格前，用只读工具核实：

- 当前 `git rev-parse --short HEAD` 与 `git status --porcelain`，并扫描 `.tasks/INDEX.md` 与 `.tasks/G*/` 确定本次 `Group ID` 与 `Base Commit`；
- 目录结构、语言与运行时版本、已有依赖（禁止在规格中隐式引入未安装的第三方包，除非需求明确要求安装）；
- 与本次需求直接相关的真实文件路径、现有函数/类/路由签名、数据表或配置结构；
- 现有测试框架、测试运行命令与兼容性基线；
- 若目标任务会改动已有数据文件或脏工作区，先记录现状。

### 2. 澄清真正的关键歧义
- 仅对**影响对外契约、数据结构或不可逆取舍**的歧义向用户确认（合并成一次简明提问，给出 2–3 个清晰选项与推荐项）。
- 内部实现细节（如辅助函数命名、内部拆文件方式）无需打扰用户，在契约里给出清晰约束即可。

### 3. 判断本组拆成 1 个任务还是 N 个子任务
- **宁缺毋滥，按边界切分**：高内聚的单个模块或强耦合改造保持为本组 **1 个任务包**（`<GroupID>-T01-<slug>`），由执行器内部按里程碑推进；
- 仅当需求天然包含多个接口清晰、可独立验收的模块/阶段时，拆为本组 **N 个子任务包**（`<GroupID>-T01-...`、`<GroupID>-T02-...`）：
  - **严格标注串行 vs 并行**：
    - 触碰同一批文件、同一数据库 Schema、或后项依赖前项产出的 → 标为 **`串行`** 并写明先后依赖；
    - 触碰完全不相交目录与文件、互不依赖的 → 标为 **`可并行`**（并提醒用户：在同一 Git 工作区同时跑多个执行器可能导致 `git status` 互相干扰，真正并行建议串行贴或使用独立 `git worktree`）。
- 超过 1 个子任务时，按 [manifest-template.md](./references/manifest-template.md) 生成 `.tasks/<GroupID>-<group-slug>/MANIFEST.md`。

### 4. 编写高精度 `TASK.md`、不可改验收裁判与全局索引
任务包统一放在 `.tasks/<GroupID>-<group-slug>/<TaskID>-<task-slug>/`：

1. **编写 `TASK.md`**：严格参照 [task-template.md](./references/task-template.md)，确保包含：
   - **任务元数据块**（顶部醒目写出 `Group ID`、`Task ID`、`Base Commit`、`任务目录`，明确要求执行器在自己的任务记录和交付报告中**原样沿用**这套编号）；
   - **背景与目标**（1–2 句说清交付结果）；
   - **硬护栏与禁改清单**（明确列出 `TASK.md`、`verify_*`、既有兼容测试、不可动旧文件、是否禁装新依赖、金额/并发/安全红线）；
   - **精确契约**（真实文件路径、精确函数/CLI/HTTP 签名、入参出参字段与类型、状态码与错误码、关键不变量、边界行为——**消灭“合理处理/尽量优化”等模糊词**）；
   - **验收标准与命令**（既有回归测试 + 不可改验收脚本 + 要求执行器自补 1 份坏样本/边界单元测试，并明写**严禁修改裁判测试、严禁硬编码用例特判、严禁跳过断言**）；
   - **留档与评审建议**（标明建议走轻量单轮还是完整多轮留档 + 是否建议做独立只读评审）；
   - **交付报告路径**（固定为 `.tasks/<GroupID>-<group-slug>/<TaskID>-<task-slug>/delivery_report.md`，且报告顶部必写 `Group ID`、`Task ID` 与 `Base Commit`）。
2. **编写不可改验收脚本 `verify_<slug>.*`**（强烈推荐，适用于一切后端、API、CLI、解析器、算法、数据迁移、脚本类任务）：
   - 仅使用项目已有运行时与依赖（如 Python 标准库 `unittest`、项目既有 Jest/Vitest/Go test/Shell）；
   - 覆盖：核心正样本、边界与非法输入（坏样本）、关键不变量（如幂等/并发/防篡改检测）、旧版兼容检查；
   - **必须与 `TASK.md` 的契约 100% 逐字段对齐**，严禁在脚本里塞进 `TASK.md` 没写明的隐含断言！
   - 若任务为纯 UI 视觉或无法脚本化场景，改为在 `TASK.md` 写明可逐项核验的客观观察清单。
3. **更新全局索引 `.tasks/INDEX.md`**（无论单任务组还是多任务组均**必做**）：
   - 若 `.tasks/INDEX.md` 不存在，按 [index-template.md](./references/index-template.md) 创建；
   - 在「任务组总表」追加本次 `Group ID`（状态 `active`），在「任务明细表」追加本组全部 `Task ID`（状态 `planned`），**严禁删除已有历史行**。
4. **落盘前基线自检**：
   - 语法编译检查新写的 `verify_<slug>.*` 无语法错误；
   - 试跑 1 条核心测试确认它在当前基线下**按预期失败**（且不是因为路径或 import 错误崩溃），并确认既有兼容测试当前保持通过；
   - 不在任务包里写任何业务实现代码。

### 5. 与 `taskhub` 协作，注册 `staged` 任务组并托管监听（可选）
若环境已安装中立的 `taskhub` CLI（可用 `command -v taskhub` 探测）且本地服务可用，则在任务包落盘、`.tasks/INDEX.md` 更新之后继续：

1. **生成 `group.json`**：放在组目录 `.tasks/<GroupID>-<group-slug>/group.json`，字段与本仓 `POST /api/v1/groups` 契约同构，例如：

```json
{
  "group_id": "G001",
  "repo_path": "/absolute/path/to/repository",
  "base_commit": "4e82f15",
  "dispatch_mode": "gated",
  "integration_branch": "taskhub/G001",
  "title": "任务组一句话目标",
  "tasks": [
    {
      "task_id": "G001-T01",
      "title": "子任务一句话目标",
      "task_dir": ".tasks/G001-<group-slug>/G001-T01-<task-slug>/",
      "depends_on": [],
      "max_rejects": 3,
      "max_reworks": 3
    }
  ]
}
```

   - `repo_path` 必须指向当前仓库绝对路径；`base_commit` 沿用本组锚定的短哈希；`task_dir` 为相对仓库根的任务目录；`depends_on` 写前置 `Task ID` 列表（任务组依赖图不得有环或未知依赖）。
   - `dispatch_mode` 取 `"gated"`（默认，门控逐波推送）或 `"auto"`（前置全部 `done` 后自动派发）。默认为 `gated` 时，下游 `ready` 任务不会自动开窗，必须等架构师确认上游已合入集成枝后显式调用 `taskhub dispatch <GroupID>` 才开门。
   - `integration_branch` 可省略，由核心默认生成 `taskhub/<GroupID>`；`max_rejects` / `max_reworks` 可省略，默认 3，超过阈值自动转 `escalated`。
2. **注册为 `staged` 任务组**：

```bash
taskhub create-group --file .tasks/<GroupID>-<group-slug>/group.json
```

   成功后任务组初始状态为 `staged`（任务尚未开工，主分支不改动）；若返回 DAG 环、重复 ID 或路径错误，先修正 `group.json` / 任务包再重试，不要绕过校验。
3. **给出极简触发指令并衔接后台托管监听**：

   ```bash
   # 架构师侧：后台挂起托管监听，等待双闸门事件（不要前台阻塞对话）
   taskhub watch-group <GroupID> --role architect

   # 主对话 / 用户侧：在确认任务包后触发任务组开跑
   taskhub start-group <GroupID>
   ```

   - `taskhub start-group <GroupID>` 是主对话 / 用户侧的唯一极简触发指令；建议先挂好后端托管监听，或触发后立刻挂起。`watch-group` 支持 `--since-seq <N>` 续接与 `--timeout 3600`，即使事件先发生也会回扫历史，不会漏审。
   - `watch-group` 收到 `pending_approval` / `pending_verify` / `escalated` 后，按 `verify-audit` 技能的「架构师双闸门托管闭环」章节处理；不要在执行器侧自批状态。
   - **渐进式门控推送（v1.1）**：`gated` 模式下按波次推进，不提前开下游空窗：
     - 后续波次任务可在组活跃期间动态追加：`taskhub add-task <GroupID> --file <task.json>`（或 `--task-id <id> --title <t> --task-dir <dir> [--depends-on <csv>]`），追加只落库与事件，不自动开树；
     - 确认上游任务已通过终验并合入集成枝、基线干净后，再显式派发下一波：`taskhub dispatch <GroupID>`（或只推单个任务 `taskhub dispatch <GroupID> --task <TaskID>`）；
     - 每个任务开工时核心会按集成枝当前 HEAD 记录链式 `effective_base_commit`（与上游 `merge_commit` 串联），验收时对照 `Effective Base Commit` / `Merge Commit` 核对交付报告。
4. **环境未安装 `taskhub` 或服务不可用时的平滑回退**：
   - 不要阻塞拆包，也不要报错失败；跳过 `group.json` 注册、监听与触发，保留 `.tasks/` 与 `.tasks/INDEX.md` 作为唯一真值源，继续按第 6 节输出**纯手动 `.tasks/` 粘贴模式**派发话术。
   - 后续安装 `taskhub` 后，可复用已生成的 `group.json` 重新执行 `taskhub create-group --file ...` 补注册。

### 5.1 协作纪律（不打断人工，v1.1）

- **常规工程细节自行按稳妥默认值推进**：凡落在 `TASK.md` 允许范围与明确目标内的常规工程细节（如补自测、同步文档版本号），执行端不得停下向人工提问，直接按稳妥默认值写入方案送审，或记入 `delivery_report.md` 的问题表；
- **只有真正遇到规格冲突/越界阻塞时才提问**：托管模式下发给架构师裁决（写进计划摘要或登记 blocker 问题），不打断人工。

### 5.2 最终工作流规则（v1.2）

1. **首次工作区锚定触发归用户**：拆包并 `create-group` 注册 `staged` 后，由用户在自己锚定的主项目工作区完成唯一一次启动触发（`taskhub start-group <GroupID>`）；此后全部审批、问答、停摆抽动、终验与波次 `dispatch` 由架构师后台循环 `watch-group --role architect` 全权托管，用户零介入执行器，仅看看板进度。
2. **架构师终验直修边界**：终验审读时若发现为达成最终需求或衔接下游波次所需的低风险小微调，不打回返工、不多问一轮；架构师直接在任务隔离的 `worktree_path` 内当场微调并全量复验，在裁决报告中明示微调内容后调用 `taskhub approve-delivery` 一并提交。只有真实阻塞、功能缺失或业务冲突才判 `REWORK` 或交人工。
3. **动态 `Effective Base Commit` 优先**：后置任务运行期一律以 `taskhub` 实时下发的 `Effective Base Commit` 为当前真实基线。
4. **只合入开发集成枝，人工实测后再合主分支**：所有开发成果仅提交并合入开发集成枝（`integration_branch`，默认 `taskhub/<GroupID>`，可自定义如 `dev/<slug>`），严禁自动改动主分支；整组 `done` 后通知用户切到开发分支亲自实测，仅在用户确认可用并明确下令后才合回主分支、彻底关闭需求。

### 6. 输出极简「可复制派发话术」
在最终回复中，给用户：

1. 极简任务组摘要：`Group ID`、`Base Commit`、子任务清单（文件路径用可点击链接）、串/并行顺序与 `.tasks/INDEX.md` 链接；若已注册并用 `taskhub` 托管，附 `staged` 状态、后台监听命令与 `taskhub start-group <GroupID>` 触发指令。
2. **每条独立可复制的派发提示词块**（不提本插件、不提 Antigravity，只给执行器最干净的入口指令，直接带上 `Group ID` 与 `Task ID` 便于执行器原样沿用）：

```text
请读取 .tasks/<GroupID>-<group-slug>/<TaskID>-<task-slug>/TASK.md（任务组 <GroupID>，任务 ID <TaskID>），按要求规划与实施。
```

   若有多条任务，按执行顺序编号列出，并在末尾附一句：

- 中途若执行器触发熔断卡住，直接告诉我任务编号（如 `救场 <TaskID>`）并贴上交接卡/报错即可出 `PATCH.md`；
- 完成后直接叫我验收（如 `验收 <TaskID>` 或 `验收 <GroupID>`）。

- **使用 `taskhub` 托管时**：主对话只需输出 `taskhub start-group <GroupID>` 触发；后台托管监听保持 `taskhub watch-group <GroupID> --role architect`，无需逐条手动粘贴。
- **手动 `.tasks/` 模式**：逐条复制上面的提示词块粘贴给外部执行器即可。
