# 执行器、模型与推理强度三步选型（核心参考）

## 1. 两条唯一路线（无静默默认）

- **暂存路线**：用户选择暂存（`staged`）→ **不询问执行器、模型或推理强度**，直接落库并终止。
- **执行路线**：用户选择开始执行（`start-group` / `dispatch`）→ 必须严格按序完成 **执行器 → 模型 → 推理强度** 三步确认；服务端对缺失任意一项的启动/派发请求直接返回 **HTTP 400**（`missing_executor` / `missing_model` / `missing_reasoning_effort`），绝不做静默默认回退。

## 2. 命令与响应

```bash
taskhub list-executors --online --architect <architect_id>
```

响应 `{"ok":true,"executors":[...]}`，每项字段：

| 字段 | 说明 |
|---|---|
| `executor_id` | 执行器唯一 ID（写进 `default_executor` / `target_executor`） |
| `display_name` | 展示名 |
| `profile` | 执行器 Profile 标识（如 `web` / `desktop`），同类型多实例按 profile 区分并各自以独立 `executor_id` 注册；未识别时为空省略 |
| `kind` | 执行器类型标签 |
| `capabilities` | `auto_session` / `steer` / `interrupt` / `question_modal` |
| `models[]` | 该执行器上报的可用模型目录，每项含 `id`、`provider`、`display_name`、`reasoning_efforts[]`、`default_effort`、`is_default` |
| `status` | `online` / `offline` |
| `active_tasks` | 当前承载中的任务数 |
| `last_seen_at` | 最近心跳时间 |

## 3. 强制三步交互模板（逐框弹出，严禁跳过）

1. **第 1 框 — 选择执行器（必选）**
   - 展示所有在线执行器的 `executor_id · display_name · 能力标签 · 可用模型数 · 当前负载`。
   - 若在线列表为空 → 如实告知无在线执行器，只提供「保持暂存」或「稍后重试」，绝不自行猜测。
2. **第 2 框 — 选择模型（必选）**
   - 根据用户第 1 步选定的执行器，展示该执行器 `models[]` 中的全部可选模型（含 `display_name` / `id` / `provider`）。
   - 若该执行器 `models[]` 为空 → 明确提示用户手工输入模型 ID 或先重启/更新执行器桥接以同步模型列表，绝不留空硬启。
3. **第 3 框 — 选择推理强度（必选）**
   - 根据用户第 2 步选定的模型，弹出下一个问题框展示该模型的 `reasoning_efforts[]` 档位（如 `low` / `medium` / `high` / `xhigh` / `max` / `ultra`，标注 `default_effort` 供参考）；
   - 若该模型不支持分档（`reasoning_efforts` 为空），则显式展示 `default` 作为确认选项；
   - 用户选择并提交后，才可调用启动/派发命令：
     ```bash
     taskhub start-group <GroupID> [--base-commit <sha>] \
       --executor <executor_id> \
       --model <model_id> \
       [--provider <provider>] \
       --effort <reasoning_effort> \
       --architect <architect_id>
     ```

## 4. 优先级规则

- 任务级 `target_executor` / `target_model` / `target_model_provider` / `target_reasoning_effort` > 组级 `default_*`；
- 最终解析出的三元组任一为空都会被服务端 400 拦截，不存在静默兜底。
- 不在技能文本中硬编码任何具体执行器或模型名称：一切以 `list-executors --online` 的实时结果为准。
