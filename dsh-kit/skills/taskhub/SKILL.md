---
name: taskhub
description: TaskHub 2.0 DSH Executor skill (pure HTTP API + Managed Git + taskhub-agent). Guides DeepSeek Harness executor sessions through claiming tasks, read-only planning, isolated .worktrees execution, Managed Git push/merge, and API-based verification.
---

# TaskHub 2.0 — DeepSeek Harness Executor Skill

> 唯一入口：所有执行端交互统一通过 `taskhub-agent` CLI / MCP 与 TaskHub 服务端 HTTP API 完成。
> **严禁旧版 `.tasks/` 文件交互与静态双 Token**：不再读写 `<repo>/.tasks/` 下的任何文件，也不再使用 `~/.taskhub/executor.token`。DSH 桥接插件通过 `POST /api/v1/nodes/hello` 注册并在控制台审批授权后获取独立 `Node Token`。

## 1. 核心约束

1. **未获批不改代码**：未收到 `status=approved` 与一次性 `approval_id` 前，严格保持只读。
2. **隔离工作树**：根据 `repo_name` 定位本机项目目录，在 `.worktrees/<task_id>` 内基于 `effective_base_commit` 开展改动；合并后立即清理 `.worktrees/<task_id>`，绝不污染主分支。
3. **真实 Git 身份与凭据保密**：使用本机真实 `git user.name` / `user.email`（或任务下发的临时身份）；严禁在输出、代码或日志中泄露 `Node Token`。

## 2. 执行闭环

1. **读取与认领**：
   - `taskhub-agent status <TaskID>` 获取任务目标、影响面与 `effective_base_commit`。
   - `taskhub-agent claim <TaskID> --executor <executor_id> --session <session_id>`。
2. **只读规划与送审**：
   - 盘点改动文件、构建/测试命令与回滚方案。
   - `taskhub-agent submit-plan <TaskID> --files <csv> --commands <csv> --summary "<摘要>" --rollback "<回滚方式>"`。
   - `taskhub-agent watch <TaskID> --since-seq <seq>` 等待架构师裁决。
3. **隔离施工与进度上报**：
   - 获批后在 `.worktrees/<task_id>` 实施改动并执行全量验证。
   - 遇不确定问题调用 `taskhub-agent ask <TaskID> --question "<问题>"` 等待答复。
4. **推送 Managed Git 与终验**：
   - 提交改动并推送至 TaskHub Managed Git（`refs/taskhub/groups/<group_id>/tasks/<task_id>`）。
   - 调用 `taskhub-agent submit-verify <TaskID> --summary "<交付摘要与验证结果>"`。
5. **合并收口**：
   - 收到架构师下发的合并任务后，核对需求、改动、目标分支与 base commit，安全合入并销毁临时 `.worktrees/<task_id>`。
