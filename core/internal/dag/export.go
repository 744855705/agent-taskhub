package dag

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// 导出的两段式表头与仓库 .tasks/INDEX.md 同构，输出可直接替换人工维护的账本。
const (
	groupsHeader = `## 任务组总表（Groups）

| Group ID | 组目标 | Base Commit | 子任务数 | 组目录 | 组状态 |
|---|---|---|---|---|---|
`
	tasksHeader = `## 任务明细表（Tasks）

| Task ID | Group ID | Base Commit | 任务目录 | 一句话目标 | 状态 |
|---|---|---|---|---|---|
`
)

// ExportIndexMarkdown 生成 .tasks/INDEX.md 风格的 Markdown 账本。
//
// repoPath 非空时只导出该仓库的任务组；按组号与任务号排序，保证同一份数据库
// 重复导出得到完全一致的文本（便于 diff 与提交）。
func (e *Engine) ExportIndexMarkdown(ctx context.Context, repoPath string) (string, error) {
	if err := e.ready(); err != nil {
		return "", err
	}
	groups, err := e.ListGroups(ctx, repoPath)
	if err != nil {
		return "", err
	}
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].GroupID < groups[j].GroupID })

	perGroup := make([][]model.Task, len(groups))
	var groupTable strings.Builder
	groupTable.WriteString(groupsHeader)
	for i := range groups {
		g := groups[i]
		tasks, err := e.ListTasks(ctx, g.GroupID, "")
		if err != nil {
			return "", err
		}
		sort.SliceStable(tasks, func(a, b int) bool { return tasks[a].TaskID < tasks[b].TaskID })
		perGroup[i] = tasks
		title := g.Title
		if title == "" {
			title = "-"
		}
		fmt.Fprintf(&groupTable, "| %s | %s | `%s` | %d | `.tasks/%s/` | `%s` |\n",
			g.GroupID, title, g.BaseCommit, len(tasks), g.GroupID, g.Status)
	}

	var taskTable strings.Builder
	taskTable.WriteString(tasksHeader)
	for i := range groups {
		g := groups[i]
		for _, t := range perGroup[i] {
			taskDir := t.TaskDir
			if taskDir == "" {
				taskDir = "-"
			}
			title := t.Title
			if title == "" {
				title = "-"
			}
			fmt.Fprintf(&taskTable, "| %s | %s | `%s` | %s | %s | `%s` |\n",
				t.TaskID, g.GroupID, g.BaseCommit, taskDir, title, t.Status)
		}
	}

	return groupTable.String() + "\n" + taskTable.String(), nil
}
