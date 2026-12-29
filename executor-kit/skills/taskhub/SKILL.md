---
name: taskhub
description: TaskHub 2.0 Executor skill (pure HTTP API + Managed Git + taskhub-agent). Guides executor agents through claiming tasks, read-only planning, isolated .worktrees execution, Managed Git push/merge, and API-based verification without legacy .tasks/ files.
---

# TaskHub 2.0 — Executor Skill

> 唯一入口：所有执行端交互统一通过 `taskhub-agent` CLI / MCP 与 TaskHub 服务端 HTTP API 完成。
> **严禁旧版 `.tasks/` 文件交互与静态双 Token**：不再读写 `<repo>/.tasks/` 下的任何文件，也不再使用 `~/.taskhub/executor.token`。

## 1. 硬约束

1. **双闸门铁律**：
   - 未通过 `approve-plan` 拿到 `status=approved` 与一次性 `approval_id` 前，**严禁修改任何业务代码**。
   - 严禁绕过 `submit-verify` 自行宣称完成。
2. **工作区与隔离分支**：
   - 按 `repo_name` 匹配本机工作区目录（目录不存在则立即报错并上报）。
   - 在本机工作区内基于 `effective_base_commit` 创建隔离工作树 `.worktrees/<task_id>` 开展施工，严禁直接改动主分支工作树；合并完成后立即销毁 `.worktrees/<task_id>`。
3. **凭据安全**：
   - `taskhub-agent` 管理的 `Node Token`（`~/.taskhub-agent/credentials/`，`0600` 权限）不得回显、不得写入代码或日志。
4. **真实 Git 身份**：
   - 提交代码必须使用本机真实 `user.name` / `user.email`（或本次任务显式下发的临时身份），严禁虚构身份。

## 2. 标准执行流程

1. **读取任务与认领**：
   - `taskhub-agent status <TaskID>` 读取完整任务目标、目的、影响面、依赖与 `effective_base_commit`。
   - `taskhub-agent claim <TaskID> --executor <executor_id> --session <session_id>` 认领任务。
2. **只读规划（Gate 1）**：
   - 只读检视代码与测试，确定改动文件清单、验证命令与回滚方案。
   - `taskhub-agent submit-plan <TaskID> --files <csv> --commands <csv> --summary "<方案摘要>" --rollback "<回滚方式>"`。
   - `taskhub-agent watch <TaskID> --since-seq <seq>` 等待架构师审批。
3. **隔离施工与自验**：
   - 获批后在 `.worktrees/<task_id>` 内按批准范围实施改动并运行验证命令。
   - 遇到规格歧义或阻塞时，使用 `taskhub-agent ask <TaskID> --question "<问题>"` 向架构师提问，严禁自行猜改需求。
4. **推送至 Managed Git 并提交终验（Gate 2）**：
   - 在隔离 worktree 内提交改动并推送到 TaskHub Managed Git 任务分支 `refs/taskhub/groups/<group_id>/tasks/<task_id>`。
   - 调用 `taskhub-agent submit-verify <TaskID> --summary "<交付摘要与验证结果>"` 提交终验。
   - 若被 `request-rework`，按 API 返回的问题账本与返工说明在隔离分支修复后重新推送并 `submit-verify`。
5. **合并收口任务**：
   - 当收到架构师通过 TaskHub 下发的合并任务时，核对目标分支、base commit 与变更内容，安全合入目标分支并清理 `.worktrees/<task_id>`。
