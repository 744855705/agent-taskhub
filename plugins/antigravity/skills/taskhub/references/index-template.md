# 任务索引（.tasks/INDEX.md）

> 按任务组递增编号（无日期）；每个任务组锚定一个 `Base Commit`。仅追加新行或原地更新状态/终验列，**严禁删除已有历史行**。

## 任务组总表（Groups）

| Group ID | 组目标 | Base Commit | 子任务数 | 组目录 | 组状态 |
|---|---|---|---|---|---|
| G001 | `<一句话组目标>` | `<short-sha>` | 1 | `.tasks/G001-<group-slug>/` | `active` |

## 任务明细表（Tasks）

| Task ID | Group ID | Base Commit | 任务目录 | 一句话目标 | 状态 | 终验 / 落库提交 |
|---|---|---|---|---|---|---|
| G001-T01 | G001 | `<short-sha>` | `.tasks/G001-<group-slug>/G001-T01-<task-slug>/` | `<一句话任务目标>` | `planned` | `-` |

<!--
状态字典：
- 组状态：active | done | abandoned
- 任务状态：planned | patched | pass | rework | abandoned
-->
