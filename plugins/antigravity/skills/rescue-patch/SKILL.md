---
name: rescue-patch
description: >-
  Diagnose a blocked or failing external coding executor using minimal tokens
  from its Task ID (e.g. G001-T02), handoff card, failure log, or current git diff,
  then write a concise targeted PATCH.md inside the task directory, update
  .tasks/INDEX.md, and when the neutral taskhub CLI is available notify observers
  and wake the matching executor session with request-rework. Output a 1-line
  copy-paste resume prompt. Use this skill when an external executor hits a circuit
  breaker, fails tests repeatedly, reports a spec conflict, or gets stuck mid-task.
---

# Rescue & Patch：极低额度熔断救场

当外部执行器触发熔断、反复踩坑或发现契约盲区时，你用**最少上下文与最少轮次**完成精准排障，把定向修正指令写成 `PATCH.md` 交回给执行器继续施工——**不要在这里替执行器重写整个项目**。

## 执行步骤

### 1. 按 Task ID 定点定位，严禁全仓乱扫
1. 若用户只给出了 `Task ID`（如 `G001-T02`），先读 `.tasks/INDEX.md` 秒级定位其 `Group ID`、`Base Commit` 与精确任务目录；
2. 只读与故障直接相关的最小文件集：
   - 对应的 `TASK.md`（以及 `verify_<slug>.*` 中报错的那条测试用例）；
   - 执行器交接卡里点出的关键文件与行号范围；
   - 必要时跑 1 次交接卡里给的**最小复现命令**与 `git diff --stat` 确认现场真实状态。

### 2. 判定根因类型（3 选 1）
- **A. 实现缺陷**（执行器思路卡壳、并发/锁/边界/环境坑）→ 保持 `TASK.md` 与裁判测试不变，在 `PATCH.md` 给出精准根因与具体改法；
- **B. 规格歧义或裁判脚本本身有误**（极少数情况，原 `TASK.md` 漏写了某边界或 `verify_*` 与 `TASK.md` 冲突）→ 明确向用户说明，修正 `TASK.md` / `verify_*` 并在 `PATCH.md` 记清变更点；
- **C. 需用户拍板的业务冲突** → 给出 2–3 个清晰选项与推荐项，等用户定夺后再落 `PATCH.md`。

### 3. 写入精简 `PATCH.md` 并更新 `.tasks/INDEX.md`
在对应任务目录下的 `PATCH.md`（若已有则追加 `## Patch #2`）中写出元数据与 4 个短块：
- 顶部元数据：`Group ID`、`Task ID`、`Base Commit`；
1. **根因结论**：1–3 句讲透为什么失败（附精确文件路径与行号）；
2. **定向修改指令**：只列出必须修改的文件与精确改法（明确声明其他已通过模块保持不动，**不要回滚无关成果**）；
3. **禁止事项**：明确禁止绕过/弱化测试、禁止扩散修改清单外文件；
4. **复验命令**：最小复现命令 + 全量裁判验收命令。

随后在 `.tasks/INDEX.md` 中将该 `Task ID` 的状态更新为 `patched`（不删历史行）。

### 4. 同步通知观察者并唤醒执行会话（`taskhub` 可用时）
在 `PATCH.md` 已写入且 `.tasks/INDEX.md` 已更新后，调用：

```bash
taskhub request-rework <TaskID> --patch .tasks/<group-dir>/<task-dir>/PATCH.md --reason "<一句话返工原因>"
```

- 该命令通知观察者，并由托管链路唤醒对应执行会话读取 `PATCH.md`；`--patch` 必须指向真实存在的 `PATCH.md`。
- 若 `taskhub` 未安装、服务不可达或当前任务状态不允许返工：记录真实报错，保留第 5 节的**手动粘贴续跑话术**作为回退；不要回滚已完成且无问题的改动，也不要伪造状态。

### 5.1 与问题账本 / 自由对话指令衔接（v1.1）

- **登记问题**：定位到的任何阻塞或非阻塞问题（含非阻塞建议）统一用 `taskhub issue add <TaskID> --severity <blocker|suggestion|deferred> --location <文件:行号> --summary "<问题>"` 登记进主仓 `delivery_report.md` 活文档；
- **自由发消息**：`PATCH.md` 落盘后，除 `taskhub request-rework` 外，可用 `taskhub send <TaskID> --message "<最小修正指令>" --issues ISS-01` 直接向执行会话发自由对话指令（`--mode auto|session|watch`）；
- **授权边界**：执行端仅可在原批准清单（`approved_scope`）内直改并更新主仓 `delivery_report.md`；需触碰清单外新文件必须先补交 `taskhub submit-plan` 获批，并调用 `taskhub issue resolve <TaskID> <ISS-xx> --resolution "<说明>"` 把已解决项标为 `resolved`，严禁覆盖架构师登记的未处理问题行；
- **协作纪律**：凡落在 `TASK.md` 允许范围与明确目标内的常规工程细节（如补自测、同步文档版本号），执行端不得停下向人工提问，直接按稳妥默认值写入方案送审或记入 `delivery_report.md` 问题表；只有真正遇到规格冲突/越界阻塞时才发架构师裁决，不打断人工。

### 5. 输出 1 句可直接粘贴的续跑话术
给用户简短说明根因（≤5 行），并给出可直接发回给执行器原会话的 1 句话：

```text
请读取 .tasks/<GroupID>-<group-slug>/<TaskID>-<task-slug>/PATCH.md（任务 <TaskID>），按其中的定向修正方案修复当前阻塞并重新运行验收测试（保留已完成且无问题的改动，不要擅自回滚）。
```
