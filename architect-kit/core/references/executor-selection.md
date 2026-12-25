# 执行器在线查询与选型（核心参考）

## 1. 何时必须查询

- 用户发布任务/建组时**未明确指定执行器** → 必须先查询在线列表，不得默认某个执行器。
- 用户指定了执行器 ID → 仍建议查询确认它当前在线；离线时提醒用户「该执行器当前离线，可选其它在线执行器 / 暂存后等它上线」。

## 2. 命令与响应

```bash
taskhub list-executors --online --architect <architect_id>
```

响应 `{"ok":true,"executors":[...]}`，每项字段：

| 字段 | 说明 |
|---|---|
| `executor_id` | 执行器唯一 ID（写进 `default_executor` / `target_executor` 的值） |
| `display_name` | 展示名 |
| `kind` | 执行器类型标签 |
| `capabilities.auto_session` | 能否自动拉起托管会话 |
| `capabilities.steer` | 支持普通插话 |
| `capabilities.interrupt` | 支持强制打断 |
| `capabilities.question_modal` | 宿主弹窗可转交架构师答复 |
| `status` | `online` / `offline` |
| `active_tasks` | 当前承载中的任务数 |
| `last_seen_at` | 最近心跳时间 |

- 不带 `--online` 可查看全部已注册执行器（含离线），用于解释「为什么某个执行器不在在线列表里」。
- 执行器注册表是全局的，但任务组归属受 `owner_architect` 隔离；只有归属架构师能操作自己名下任务组的执行器定向。

## 3. 选型交互模板

1. 调用 `list-executors --online`，向用户展示每项：`executor_id · display_name · 能力标签 · 当前负载(active_tasks) · 最近心跳`。
2. 若返回为空 → 告知「当前没有在线执行器」，给出「暂存为 `staged` 等执行器上线后再启动」或「稍后重试」。
3. 请用户选择：
   - **组级默认执行器** → 写入 `group.json` 的 `default_executor`（或 `taskhub create-group --file <group.json> --executor <executor_id>`）；
   - **任务级定向执行器** → 写入该任务 JSON 的 `target_executor`（留空则继承组级 `default_executor`）。
4. 用户选定后再创建/启动任务组；未派发任务如需调整，仍按同一套字段更新并重新过审批。

## 4. 优先级规则

- 任务级 `target_executor` > 组级 `default_executor` > 未指定（历史兼容广播兜底）。
- 新建任务组一律显式写清 `default_executor`，不要依赖空值兜底。

## 5. 能力标签的使用建议

- 需要全自动托管 → 优先 `auto_session=true` 的执行器；
- 需要中途纠偏 → 优先 `steer=true` / `interrupt=true`；
- 需要托管弹窗问答 → 确认 `question_modal=true`，否则提问走 `taskhub ask` 通道；
- 不在技能文本中硬编码任何具体执行器名称：一切以 `list-executors --online` 的实时结果为准。
