package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
)

// ---- v1.1 渐进门控派发 ----

// cmdAddTask 在既有任务组下动态追加任务（architect.token）。
//
// 两种入参形态二选一：--file 直接给整份任务 JSON，或用 --task-id/--title/--task-dir 拼装，
// 便于脚本与 Agent 各自挑最省事的写法。
func cmdAddTask(args []string) int {
	fs := newCommand("add-task")
	file := fs.String("file", "", "任务 JSON 文件路径")
	taskID := fs.String("task-id", "", "任务 ID")
	title := fs.String("title", "", "任务标题")
	taskDir := fs.String("task-dir", "", "主仓内的任务目录")
	dependsOn := fs.String("depends-on", "", "前置任务 ID（逗号分隔）")
	executor := fs.String("executor", "", "可选：目标执行器 ID（默认继承组）")
	modelName := fs.String("model", "", "可选：目标模型 ID（默认继承组）")
	provider := fs.String("provider", "", "可选：目标模型提供方 ID（默认继承组）")
	effort := fs.String("effort", "", "可选：目标推理强度档位（默认继承组）")
	maxRejects := fs.Int("max-rejects", 0, "计划打回上限（0 用默认值）")
	maxReworks := fs.Int("max-reworks", 0, "返工上限（0 用默认值）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub add-task <group_id> (--file <task.json> | --task-id <id> --title <t> --task-dir <dir> [--depends-on <csv>])"); err != nil {
		return fail(err)
	}
	payload := map[string]any{
		"depends_on":  splitCSV(*dependsOn),
		"max_rejects": *maxRejects,
		"max_reworks": *maxReworks,
	}
	if strings.TrimSpace(*file) != "" {
		raw, readErr := os.ReadFile(*file)
		if readErr != nil {
			return fail(fmt.Errorf("read task file %q: %w", *file, readErr))
		}
		var fromFile map[string]any
		if unmarshalErr := json.Unmarshal(raw, &fromFile); unmarshalErr != nil {
			return fail(fmt.Errorf("parse task file %q: %w", *file, unmarshalErr))
		}
		for key, value := range fromFile {
			payload[key] = value
		}
	} else {
		if err := mustString("task-id", *taskID); err != nil {
			return fail(err)
		}
		payload["task_id"] = strings.TrimSpace(*taskID)
		payload["title"] = *title
		payload["task_dir"] = strings.TrimSpace(*taskDir)
	}
	if trimmed := strings.TrimSpace(*executor); trimmed != "" {
		payload["target_executor"] = trimmed
	}
	if trimmed := strings.TrimSpace(*modelName); trimmed != "" {
		payload["target_model"] = trimmed
	}
	if trimmed := strings.TrimSpace(*provider); trimmed != "" {
		payload["target_model_provider"] = trimmed
	}
	if trimmed := strings.TrimSpace(*effort); trimmed != "" {
		payload["target_reasoning_effort"] = trimmed
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/groups/"+escapePath(pos[0])+"/tasks", payload)
}

// cmdDispatch 门控派发：给 --task 走单任务接口，否则走组级批量派发（支持覆盖执行三元组）。
func cmdDispatch(args []string) int {
	fs := newCommand("dispatch")
	task := fs.String("task", "", "可选：只派发该任务")
	executor := fs.String("executor", "", "可选：覆盖目标执行器 ID")
	modelName := fs.String("model", "", "可选：覆盖目标模型 ID")
	provider := fs.String("provider", "", "可选：覆盖目标模型提供方 ID")
	effort := fs.String("effort", "", "可选：覆盖目标推理强度档位")
	gitUserName := fs.String("git-user-name", "", "可选：临时 Git 提交用户名")
	gitUserEmail := fs.String("git-user-email", "", "可选：临时 Git 提交邮箱")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub dispatch <group_id> [--task <task_id>] [--executor <id> --model <id> --effort <level>] [--git-user-name <name> --git-user-email <email>]"); err != nil {
		return fail(err)
	}
	body := map[string]any{}
	if trimmed := strings.TrimSpace(*executor); trimmed != "" {
		body["executor"] = trimmed
	}
	if trimmed := strings.TrimSpace(*modelName); trimmed != "" {
		body["model"] = trimmed
	}
	if trimmed := strings.TrimSpace(*provider); trimmed != "" {
		body["model_provider"] = trimmed
	}
	if trimmed := strings.TrimSpace(*effort); trimmed != "" {
		body["reasoning_effort"] = trimmed
	}
	if trimmed := strings.TrimSpace(*gitUserName); trimmed != "" {
		body["git_user_name"] = trimmed
	}
	if trimmed := strings.TrimSpace(*gitUserEmail); trimmed != "" {
		body["git_user_email"] = trimmed
	}
	if trimmed := strings.TrimSpace(*task); trimmed != "" {
		return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/tasks/"+escapePath(trimmed)+"/dispatch", body)
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/groups/"+escapePath(pos[0])+"/dispatch", body)
}

// cmdSend 让架构师自由发消息给执行端（正文可用 --file 从 Markdown 读入）。
// 默认普通插话（steer，不打断当前正在执行的工具调用）；传入 --interrupt 时先强制中止当前回合再立刻发送。
func cmdSend(args []string) int {
	fs := newCommand("send")
	message := fs.String("message", "", "消息正文")
	file := fs.String("file", "", "从文件读取消息正文（Markdown）")
	mode := fs.String("mode", "auto", "投递模式 auto|session|watch")
	issues := fs.String("issues", "", "关联问题 ID（逗号分隔）")
	interrupt := fs.Bool("interrupt", false, "强制打断执行端当前回合（用于死锁/卡死）后再立即注入本消息")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub send <task_id> (--message <text> | --file <md>) [--mode auto|session|watch] [--issues <csv>] [--interrupt]"); err != nil {
		return fail(err)
	}
	normalizedMode := strings.TrimSpace(*mode)
	if normalizedMode == "" {
		normalizedMode = "auto"
	}
	switch normalizedMode {
	case "auto", "session", "watch":
	default:
		return fail(errors.New("--mode must be auto, session or watch"))
	}
	text := *message
	if strings.TrimSpace(*file) != "" {
		raw, readErr := os.ReadFile(*file)
		if readErr != nil {
			return fail(fmt.Errorf("read message file %q: %w", *file, readErr))
		}
		text = string(raw)
	}
	if strings.TrimSpace(text) == "" {
		return fail(errors.New("message must not be empty (use --message or --file)"))
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/message", map[string]any{
		"message":   text,
		"mode":      normalizedMode,
		"issue_ids": splitCSV(*issues),
		"interrupt": *interrupt,
	})
}

// ---- v1.1 活文档与问题账本 ----

// cmdReport 读取任务的交付报告预览与问题账本。
func cmdReport(args []string) int {
	fs := newCommand("report")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub report <task_id>"); err != nil {
		return fail(err)
	}
	return callAndPrint(roleExecutor, http.MethodGet, "/api/v1/tasks/"+escapePath(pos[0])+"/report", nil)
}

// cmdIssue 是 taskhub issue add|resolve|list 的分发入口。
func cmdIssue(args []string) int {
	if len(args) == 0 {
		return fail(errors.New("usage: taskhub issue add|resolve|list ..."))
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "add":
		return cmdIssueAdd(rest)
	case "resolve":
		return cmdIssueResolve(rest)
	case "list":
		return cmdIssueList(rest)
	}
	return fail(fmt.Errorf("unknown issue subcommand %q (want add, resolve, list)", sub))
}

// cmdIssueAdd 登记一条问题并同步进主仓 delivery_report.md。
func cmdIssueAdd(args []string) int {
	fs := newCommand("issue add")
	role := fs.String("role", roleArchitect, "调用角色 architect|executor（决定 Token 与 source）")
	severity := fs.String("severity", "suggestion", "级别 blocker|suggestion|deferred")
	location := fs.String("location", "", "问题位置，例如 core/x.go:12")
	summary := fs.String("summary", "", "问题描述")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub issue add <task_id> [--role architect|executor] [--severity suggestion] [--location <loc>] --summary <text>"); err != nil {
		return fail(err)
	}
	normalizedRole, roleErr := normalizeRole(*role)
	if roleErr != nil {
		return fail(roleErr)
	}
	if err := mustString("summary", *summary); err != nil {
		return fail(err)
	}
	return callAndPrint(normalizedRole, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/issues", map[string]any{
		"severity": strings.TrimSpace(*severity),
		"location": strings.TrimSpace(*location),
		"summary":  *summary,
	})
}

// cmdIssueResolve 更新问题状态与处理说明（默认 resolved）。
func cmdIssueResolve(args []string) int {
	fs := newCommand("issue resolve")
	role := fs.String("role", roleArchitect, "调用角色 architect|executor")
	resolution := fs.String("resolution", "", "处理说明")
	status := fs.String("status", "resolved", "目标状态 resolved|wontfix")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 2, "taskhub issue resolve <task_id> <issue_id> [--role architect|executor] --resolution <text> [--status resolved|wontfix]"); err != nil {
		return fail(err)
	}
	normalizedRole, roleErr := normalizeRole(*role)
	if roleErr != nil {
		return fail(roleErr)
	}
	normalizedStatus := strings.TrimSpace(*status)
	if normalizedStatus == "" {
		normalizedStatus = "resolved"
	}
	switch normalizedStatus {
	case "resolved", "wontfix", "open":
	default:
		return fail(errors.New("--status must be resolved, wontfix or open"))
	}
	return callAndPrint(normalizedRole, http.MethodPatch,
		"/api/v1/tasks/"+escapePath(pos[0])+"/issues/"+escapePath(pos[1]), map[string]any{
			"status":     normalizedStatus,
			"resolution": *resolution,
		})
}

// cmdIssueList 列出任务的问题账本，可按状态过滤。
func cmdIssueList(args []string) int {
	fs := newCommand("issue list")
	role := fs.String("role", roleArchitect, "调用角色 architect|executor")
	status := fs.String("status", "", "可选：open|resolved|wontfix")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub issue list <task_id> [--status open]"); err != nil {
		return fail(err)
	}
	normalizedRole, roleErr := normalizeRole(*role)
	if roleErr != nil {
		return fail(roleErr)
	}
	path := "/api/v1/tasks/" + escapePath(pos[0]) + "/issues"
	if trimmed := strings.TrimSpace(*status); trimmed != "" {
		path += "?status=" + escapePath(trimmed)
	}
	return callAndPrint(normalizedRole, http.MethodGet, path, nil)
}

// normalizeRole 校验 --role 取值，避免拼错的角色被静默降级成执行器。
func normalizeRole(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return roleArchitect, nil
	}
	if trimmed != roleArchitect && trimmed != roleExecutor {
		return "", errors.New("--role must be architect or executor")
	}
	return trimmed, nil
}
