# 架构师身份与严格隔离（核心参考）

## 1. 身份传递（三选一，优先级从高到低）

1. 命令级 `--architect <architect_id>`（任意子命令任意位置可带）；
2. 环境变量 `TASKHUB_ARCHITECT_ID=<architect_id>`（推荐在会话开头 `export`）；
3. `group.json` 里的 `owner_architect`（仅 `create-group` 时可省略 flag 声明，服务端要求与调用身份一致）。

## 2. 归属锁定

- `create-group` 时服务端把调用者身份写入 `groups.owner_architect`，建组后**永久锁定不可修改**；
- 任务组与子任务均受 `owner_architect` 作用域约束：`list-groups`、`group-info`、`pending-actions`、`watch-group` 等只返回/允许本架构师名下（及历史无主）任务组；
- 跨架构师访问返回 `403` 且错误码 `architect_mismatch`：收到后立即停止，如实告知用户归属不在自己名下，**绝不尝试切换身份、伪造请求头或转交归属**。

## 3. 严禁接盘

- TaskHub v2.0 明确**不提供跨架构师接盘/归属转移接口**；不要寻找、构造或建议绕过方案；
- 需要新架构师继续某任务组时，正确做法是由原架构师收口或由用户重新建组，而不是转移归属。

## 4. 历史兼容

- v1.0 时代未写入 `owner_architect` 的老组（空值）按「无主」兼容：任何架构师可继续管理（保持老数据可用），新组一律显式写入归属；
- `default_executor` / `target_executor` 为空同样按「未指定/广播」兼容旧客户端，但新任务必须显式选型。

## 5. 身份与凭据分离

- `owner_architect` 是逻辑归属，不等于凭据：本机仍共用 `~/.taskhub/architect.token`；
- 凭据不进版本库、不进日志、不回显；技能文本只写 `<architect_id>` 占位符。
