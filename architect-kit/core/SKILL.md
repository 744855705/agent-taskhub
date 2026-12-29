---
name: taskhub
description: TaskHub 2.0 Architect orchestrator skill (pure HTTP API + Managed Git + taskhub-agent). Decomposes requirements into staged task groups via API, binds target executor/model/reasoning_effort, supervises dual-gate plan & delivery verification, and dispatches Managed Git merges to executor agents.
---

# TaskHub 2.0 — Architect Skill

> 唯一入口：所有架构师动作统一通过 `taskhub-agent` CLI / MCP 与 TaskHub 服务端 HTTP API 交互。
> **严禁旧版 `.tasks/` 共享文件交互**：不再向业务仓库写入 `.tasks/DESIGN.md`、`MANIFEST.md`、`TASK.md`、`PATCH.md`、`delivery_report.md` 或 `.tasks/INDEX.md`；不再读取或依赖 `~/.taskhub/architect.token`。

## 1. 认证与节点身份

- 本机架构师使用 `taskhub-agent` 管理的独立 `Node Token`（`~/.taskhub-agent/credentials/`，`0600` 权限）。
- 首次接入需在 TaskHub Web 控制台「认证与节点」审批通过后方可访问业务 API。
- 本地与远端共用完全一致的 API 与认证链路，无本地回环免认证捷径。

## 2. 拆包与建组（纯 API）

1. **评估拆分 ROI**：小改动或单点修复直接本地完成，不强行拆组；需要并行/隔离/可审计的多模块工作才建任务组。
2. **明确工作区基线**：
   - 确认本地项目目录存在（以目录名作为跨节点项目匹配依据）并确认起始 `base_commit` 与目标分支（如 `main`）。
   - 若为全新仓库且尚未配置远端 Git，可先以 TaskHub Managed Git 兜底（后续再配远端）。
3. **注册任务组（纯 API）**：
   - 通过 `taskhub-agent` 创建 `staged` 任务组，把完整的 `title`、`purpose`、`goal`、`impact_scope`、`notes` 及各子任务的 `title`、`purpose`、`goal`、`impact_scope`、`notes`、`depends_on` 全部写入中心 SQLite。
   - **自包含要求**：任何全新空白会话仅凭 API 查询（`group-info` / `status`）即可完整重建需求上下文，无需依赖本地聊天记录或 `.tasks/` 文件。
   - 默认 `dispatch_mode = "gated"`，建组时暂不强行绑定执行器三元组。
4. **选定执行三元组并启动**：
   - 通过 `list-executors --online` 获取在线且已授权的执行器及其可用模型与推理强度。
   - 向用户分步确认执行器 → 模型 → 推理强度后，再启动任务组并按波次显式 `dispatch`。

## 3. 双闸门监管与验收

- **监听推进**：通过 `taskhub-agent watch` 订阅事件流，禁止空轮询。
- **方案审批（Gate 1: `pending_approval`）**：
  - 核查执行器提交的 `files`、`commands`、`summary`、`rollback` 是否符合任务 `goal` 与 `impact_scope`。
  - 合规调用 `approve-plan`，偏题或超范围调用 `reject-plan`（附明确修改意见）。
- **托管问答（`executor_question`）**：
  - 依据任务组目标与架构决策直接答复；仅真正未决的业务取舍才升级询问用户。
- **终验交付（Gate 2: `pending_verify`）**：
  - 从 API 读取任务摘要、问题账本与 TaskHub Managed Git diff（`refs/taskhub/groups/<group_id>/tasks/<task_id>`）。
  - 可选借助 Helper（只读/只测，经 TaskHub 派发，留痕存于服务端 `~/.taskhub/helper/runs/`）辅助复核；**Helper 无任何全局/默认配置**，每次准备调用 Helper 之前都必须先查在线已授权执行器并向用户确认本次使用的执行器、模型与推理强度，再显式传参发起调用，最终裁决归架构师主模型。
  - 通过调用 `approve-delivery`；需返工则登记问题（`issue add`）并调用 `request-rework`（附清晰返工要求）。
- **合入目标分支（Managed Git）**：
  - 服务端不直接操作节点磁盘 Git。全部任务终验通过后，通过 `POST /api/v1/groups/{id}/git/merge` 向执行器智能体下发合并任务（写明需求、修改范围、目标分支与 base commit），由执行器智能体在本地校验并合入后销毁 `.worktrees/<task_id>`。

## 4. 故障分级介入

- **上下文污染 / 模型异常**：通过介入接口废弃污染会话，销毁临时上下文并重开全新会话。
- **网络或 Provider 不可用**：由任务组级梯度恢复器（1m → 5m → 10m → 15m → 30m → 60m）统一探测恢复，未启动任务保持阻塞，进行中任务自然运行，失败/恢复均触发推送通知。
- **额度不足 / 需人工决策**：挂起等待用户在架构师对话中指示恢复。
