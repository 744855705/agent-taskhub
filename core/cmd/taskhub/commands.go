package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// ---- 任务组 ----

// cmdCreateGroup 从 group.json 注册 staged 任务组（自动使用 architect.token）。
func cmdCreateGroup(args []string) int {
	fs := newCommand("create-group")
	file := fs.String("file", "", "任务组 JSON 文件路径")
	executor := fs.String("executor", "", "可选：覆盖 JSON 内 default_executor")
	modelName := fs.String("model", "", "可选：覆盖 JSON 内 default_model")
	provider := fs.String("provider", "", "可选：覆盖 JSON 内 default_model_provider")
	effort := fs.String("effort", "", "可选：覆盖 JSON 内 default_reasoning_effort")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	_ = pos
	if err := mustString("file", *file); err != nil {
		return fail(err)
	}
	raw, err := os.ReadFile(*file)
	if err != nil {
		return fail(fmt.Errorf("read group file %q: %w", *file, err))
	}
	var payload map[string]any
	if err := json.Unmarshal(raw, &payload); err != nil {
		return fail(fmt.Errorf("parse group file %q: %w", *file, err))
	}
	if payload == nil {
		payload = map[string]any{}
	}
	if trimmed := strings.TrimSpace(*executor); trimmed != "" {
		payload["default_executor"] = trimmed
	}
	if trimmed := strings.TrimSpace(*modelName); trimmed != "" {
		payload["default_model"] = trimmed
	}
	if trimmed := strings.TrimSpace(*provider); trimmed != "" {
		payload["default_model_provider"] = trimmed
	}
	if trimmed := strings.TrimSpace(*effort); trimmed != "" {
		payload["default_reasoning_effort"] = trimmed
	}
	if trimmed := strings.TrimSpace(architectOverride); trimmed != "" {
		// 显式 --architect 覆盖 JSON 中的缺省归属；仅在未提供 flag 时保留 JSON 并由服务端校验一致性。
		payload["owner_architect"] = trimmed
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/groups", payload)
}

// cmdStartGroup 启动任务组：支持 --base-commit 与 --executor/--model/--provider/--effort 落定执行三元组。
func cmdStartGroup(args []string) int {
	fs := newCommand("start-group")
	baseCommit := fs.String("base-commit", "", "可选：刷新 staged 任务组的基线提交 SHA（如当前主干最新 HEAD）")
	executor := fs.String("executor", "", "必选（若建组未填）：目标执行器 ID")
	modelName := fs.String("model", "", "必选（若建组未填）：目标模型 ID")
	provider := fs.String("provider", "", "可选：目标模型提供方 ID（DSH 多 provider 场景）")
	effort := fs.String("effort", "", "必选（若建组未填）：目标推理强度档位")
	gitUserName := fs.String("git-user-name", "", "可选：临时 Git 提交用户名（未配置全局 Git 身份时提供）")
	gitUserEmail := fs.String("git-user-email", "", "可选：临时 Git 提交邮箱（未配置全局 Git 身份时提供）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub start-group <group_id> [--base-commit <sha>] --executor <id> --model <id> [--provider <p>] --effort <level> [--git-user-name <name> --git-user-email <email>]"); err != nil {
		return fail(err)
	}
	body := map[string]any{}
	if trimmed := strings.TrimSpace(*baseCommit); trimmed != "" {
		body["base_commit"] = trimmed
	}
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
	var payload any
	if len(body) > 0 {
		payload = body
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/groups/"+escapePath(pos[0])+"/start", payload)
}

// cmdListGroups 列出任务组（支持按 --status 与 --repo 过滤，供空白新对话一键发现暂存组）。
func cmdListGroups(args []string) int {
	fs := newCommand("list-groups")
	status := fs.String("status", "", "可选：staged|running|done")
	repo := fs.String("repo", "", "可选：工作区绝对路径")
	executor := fs.String("executor", "", "可选：按目标执行器过滤")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	query := []string{}
	if s := strings.TrimSpace(*status); s != "" {
		query = append(query, "status="+escapePath(s))
	}
	if r := strings.TrimSpace(*repo); r != "" {
		query = append(query, "repo="+escapePath(r))
	}
	if ex := strings.TrimSpace(*executor); ex != "" {
		query = append(query, "executor="+escapePath(ex))
	}
	path := "/api/v1/groups"
	if len(query) > 0 {
		path += "?" + strings.Join(query, "&")
	}
	return callAndPrint(roleArchitect, http.MethodGet, path, nil)
}

// cmdGroupInfo 查看任务组完整自包含信息（含 notes、manifest_path 与全量任务列表）。
func cmdGroupInfo(args []string) int {
	fs := newCommand("group-info")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub group-info <group_id>"); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodGet, "/api/v1/groups/"+escapePath(pos[0]), nil)
}

// cmdGroupNotes 修改任务组人类备注（title 锁定不可改）。
func cmdGroupNotes(args []string) int {
	fs := newCommand("group-notes")
	notes := fs.String("notes", "", "人类备注正文（允许传空串清空备注）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub group-notes <group_id> --notes <text>"); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodPatch, "/api/v1/groups/"+escapePath(pos[0])+"/notes", map[string]any{
		"notes": *notes,
	})
}

// cmdDeleteGroup 删除尚未启动的 staged 暂存组（running/done 一律拒绝）。
func cmdDeleteGroup(args []string) int {
	fs := newCommand("delete-group")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub delete-group <group_id>"); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodDelete, "/api/v1/groups/"+escapePath(pos[0]), nil)
}

// ---- 执行器侧 ----

// cmdClaim 认领任务并确保 worktree 就绪。
func cmdClaim(args []string) int {
	fs := newCommand("claim")
	executor := fs.String("executor", "", "执行器名称")
	session := fs.String("session", "", "会话 ID")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub claim <task_id> --executor <name> --session <id>"); err != nil {
		return fail(err)
	}
	return callAndPrint(roleExecutor, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/claim", map[string]any{
		"executor":   strings.TrimSpace(*executor),
		"session_id": strings.TrimSpace(*session),
	})
}

// submitPlanPayload 兼容扁平写法与 {plan:{...}} 嵌套写法（CLI flag / stdin JSON 通用）。
type submitPlanPayload struct {
	TaskID   string   `json:"task_id"`
	Files    []string `json:"files"`
	Commands []string `json:"commands"`
	Summary  string   `json:"summary"`
	Rollback string   `json:"rollback"`
	Plan     struct {
		Files    []string `json:"files"`
		Commands []string `json:"commands"`
		Summary  string   `json:"summary"`
		Rollback string   `json:"rollback"`
	} `json:"plan"`
}

// cmdSubmitPlan 提交施工计划（第一道闸门），输出含 seq 与实际入库 plan 供核对。
func cmdSubmitPlan(args []string) int {
	fs := newCommand("submit-plan")
	file := fs.String("file", "", "计划 JSON 文件路径（推荐：命令含引号/逗号时零截断）")
	files := fs.String("files", "", "改动文件清单（逗号分隔）")
	commands := fs.String("commands", "", "构建/测试命令（逗号分隔）")
	summary := fs.String("summary", "", "计划摘要")
	rollback := fs.String("rollback", "", "回滚方式")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub submit-plan <task_id> (--file <plan.json> | --files <csv> --commands <csv> --summary <text> --rollback <text>)"); err != nil {
		return fail(err)
	}
	payload := submitPlanPayload{
		Files:    splitCSV(*files),
		Commands: splitCSV(*commands),
		Summary:  *summary,
		Rollback: *rollback,
	}
	applyJSONPlan := func(raw []byte, label string) error {
		var fromJSON submitPlanPayload
		if err := json.Unmarshal(raw, &fromJSON); err != nil {
			return fmt.Errorf("parse %s plan JSON: %w", label, err)
		}
		if len(fromJSON.Plan.Files) > 0 || fromJSON.Plan.Summary != "" || len(fromJSON.Plan.Commands) > 0 {
			fromJSON.Files = firstNonEmptyList(fromJSON.Plan.Files, fromJSON.Files)
			fromJSON.Commands = firstNonEmptyList(fromJSON.Plan.Commands, fromJSON.Commands)
			if strings.TrimSpace(fromJSON.Plan.Summary) != "" {
				fromJSON.Summary = fromJSON.Plan.Summary
			}
			if strings.TrimSpace(fromJSON.Plan.Rollback) != "" {
				fromJSON.Rollback = fromJSON.Plan.Rollback
			}
		}
		if len(fromJSON.Files) > 0 {
			payload.Files = fromJSON.Files
		}
		if len(fromJSON.Commands) > 0 {
			payload.Commands = fromJSON.Commands
		}
		if strings.TrimSpace(fromJSON.Summary) != "" {
			payload.Summary = fromJSON.Summary
		}
		if strings.TrimSpace(fromJSON.Rollback) != "" {
			payload.Rollback = fromJSON.Rollback
		}
		return nil
	}
	if strings.TrimSpace(*file) != "" {
		raw, readErr := os.ReadFile(strings.TrimSpace(*file))
		if readErr != nil {
			return fail(fmt.Errorf("read plan file %q: %w", *file, readErr))
		}
		if err := applyJSONPlan(raw, "file"); err != nil {
			return fail(err)
		}
	} else if raw, ok := readPipedStdin(); ok {
		if err := applyJSONPlan(raw, "stdin"); err != nil {
			return fail(err)
		}
	}
	return callAndPrint(roleExecutor, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/submit-plan", map[string]any{
		"files":    payload.Files,
		"commands": payload.Commands,
		"summary":  payload.Summary,
		"rollback": payload.Rollback,
	})
}

// cmdTaskInfo 只读查看单任务全景（含最新提交的计划原文、审批记录、问题、提问与最近事件），双角色可用。
func cmdTaskInfo(args []string) int {
	fs := newCommand("task-info")
	role := fs.String("role", roleExecutor, "调用角色 executor|architect")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub task-info <task_id> [--role executor|architect]"); err != nil {
		return fail(err)
	}
	normalizedRole, roleErr := normalizeRole(*role)
	if roleErr != nil {
		return fail(roleErr)
	}
	e, err := loadEnv()
	if err != nil {
		return fail(err)
	}
	ctx, cancel := withTimeout()
	defer cancel()
	if err := e.ensureServer(ctx); err != nil {
		return fail(err)
	}
	var detail map[string]any
	if err := e.client(normalizedRole).Call(ctx, http.MethodGet, "/api/v1/tasks/"+escapePath(pos[0])+"/detail", nil, &detail); err != nil {
		return fail(err)
	}
	// 精简输出：只保留 Agent 审计划/续上下文最需要的字段，避免把大份 DESIGN.md/TASK.md 整篇塞爆终端上下文。
	var latestApproval any
	var latestPlan any
	if approvals, ok := detail["approvals"].([]any); ok && len(approvals) > 0 {
		last := approvals[len(approvals)-1]
		latestApproval = last
		if m, ok := last.(map[string]any); ok {
			if rawPlan, ok := m["plan_json"].(string); ok && strings.TrimSpace(rawPlan) != "" {
				var parsed map[string]any
				if json.Unmarshal([]byte(rawPlan), &parsed) == nil {
					latestPlan = parsed
				}
			}
		}
	}
	recentEvents := []any{}
	if events, ok := detail["events"].([]any); ok {
		if len(events) > 15 {
			events = events[len(events)-15:]
		}
		recentEvents = events
	}
	return printJSON(map[string]any{
		"ok":                    true,
		"task_id":               detail["task_id"],
		"task":                  detail["task"],
		"effective_base_commit": detail["effective_base_commit"],
		"merge_commit":          detail["merge_commit"],
		"latest_plan":           latestPlan,
		"latest_approval":       latestApproval,
		"approvals":             detail["approvals"],
		"issues":                detail["issues"],
		"questions":             detail["questions"],
		"runtime_state":         detail["runtime_state"],
		"recent_events":         recentEvents,
	})
}

// firstNonEmptyList 返回第一个非空切片。
func firstNonEmptyList(values ...[]string) []string {
	for _, v := range values {
		if len(v) > 0 {
			return v
		}
	}
	return nil
}

// cmdStartExecution 核销一次性授权号，进入施工态。
func cmdStartExecution(args []string) int {
	fs := newCommand("start-execution")
	approvalID := fs.String("approval-id", "", "一次性授权号")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub start-execution <task_id> --approval-id <id>"); err != nil {
		return fail(err)
	}
	if err := mustString("approval-id", *approvalID); err != nil {
		return fail(err)
	}
	return callAndPrint(roleExecutor, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/start-execution", map[string]any{
		"approval_id": strings.TrimSpace(*approvalID),
	})
}

// cmdSubmitVerify 提交终验（第二道闸门）。
func cmdSubmitVerify(args []string) int {
	fs := newCommand("submit-verify")
	report := fs.String("report", "", "交付报告路径")
	summary := fs.String("summary", "", "验证与改动摘要")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub submit-verify <task_id> --report <path> --summary <text>"); err != nil {
		return fail(err)
	}
	if err := mustString("report", *report); err != nil {
		return fail(err)
	}
	return callAndPrint(roleExecutor, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/submit-verify", map[string]any{
		"delivery_report_path": strings.TrimSpace(*report),
		"summary":              *summary,
	})
}

// ---- Architect 侧 ----

// cmdApprovePlan 签发一次性授权，输出含 approval_id。
func cmdApprovePlan(args []string) int {
	fs := newCommand("approve-plan")
	reason := fs.String("reason", "", "批准理由")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub approve-plan <task_id> --reason <text>"); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/approve-plan", map[string]any{
		"reason": *reason,
	})
}

// cmdRejectPlan 驳回计划。
func cmdRejectPlan(args []string) int {
	fs := newCommand("reject-plan")
	reason := fs.String("reason", "", "驳回理由")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub reject-plan <task_id> --reason <text>"); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/reject-plan", map[string]any{
		"reason": *reason,
	})
}

// cmdRequestRework 终验驳回并指定 PATCH 路径。
func cmdRequestRework(args []string) int {
	fs := newCommand("request-rework")
	patch := fs.String("patch", "", "PATCH.md 路径")
	reason := fs.String("reason", "", "返工原因")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub request-rework <task_id> --patch <path> --reason <text>"); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/request-rework", map[string]any{
		"patch_path": *patch,
		"reason":     *reason,
	})
}

// cmdApproveDelivery 终验通过并自动合并进集成枝。
func cmdApproveDelivery(args []string) int {
	fs := newCommand("approve-delivery")
	summary := fs.String("summary", "", "验收摘要")
	gitUserName := fs.String("git-user-name", "", "可选：临时 Git 提交用户名")
	gitUserEmail := fs.String("git-user-email", "", "可选：临时 Git 提交邮箱")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub approve-delivery <task_id> --summary <text> [--git-user-name <name> --git-user-email <email>]"); err != nil {
		return fail(err)
	}
	payload := map[string]any{
		"summary": *summary,
	}
	if trimmed := strings.TrimSpace(*gitUserName); trimmed != "" {
		payload["git_user_name"] = trimmed
	}
	if trimmed := strings.TrimSpace(*gitUserEmail); trimmed != "" {
		payload["git_user_email"] = trimmed
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/approve-delivery", payload)
}

// cmdResolveEscalation 人工处置升级单。
func cmdResolveEscalation(args []string) int {
	fs := newCommand("resolve-escalation")
	action := fs.String("action", "", "retry 或 cancel")
	reason := fs.String("reason", "", "处置理由")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub resolve-escalation <task_id> --action retry|cancel --reason <text>"); err != nil {
		return fail(err)
	}
	switch strings.TrimSpace(*action) {
	case "retry", "cancel":
	default:
		return fail(errors.New("--action must be retry or cancel"))
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/resolve-escalation", map[string]any{
		"action": strings.TrimSpace(*action),
		"reason": *reason,
	})
}

// cmdHoldTask 手动 Block 指定任务（加人工前置闸门）。
func cmdHoldTask(args []string) int {
	fs := newCommand("hold")
	reason := fs.String("reason", "", "手动 Block 原因（展示在页面与推送提醒中）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub hold <task_id> [--reason <text>]"); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/hold", map[string]any{
		"reason": *reason,
	})
}

// cmdReleaseTask 手动放行指定任务的人工前置闸门。
func cmdReleaseTask(args []string) int {
	fs := newCommand("release")
	reason := fs.String("reason", "", "放行备注（可选）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub release <task_id> [--reason <text>]"); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/release", map[string]any{
		"reason": *reason,
	})
}

// cmdCancelTask 人工终止任务。
func cmdCancelTask(args []string) int {
	fs := newCommand("cancel")
	reason := fs.String("reason", "", "终止理由")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub cancel <task_id> --reason <text>"); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/cancel", map[string]any{
		"reason": *reason,
	})
}

// callAndPrint 是所有「一次 HTTP 调用 + 打印 JSON」子命令的公共骨架。
func callAndPrint(role, method, path string, body any) int {
	return callAndPrintWithTimeout(role, method, path, body, apiTimeout)
}

// callAndPrintWithTimeout 允许长阻塞同步命令（如 Helper 调用）使用高于默认 60s 的客户端超时。
func callAndPrintWithTimeout(role, method, path string, body any, timeout time.Duration) int {
	e, err := loadEnv()
	if err != nil {
		return fail(err)
	}
	if timeout <= 0 {
		timeout = apiTimeout
	}
	ensureCtx, ensureCancel := withTimeout()
	ensureErr := e.ensureServer(ensureCtx)
	ensureCancel()
	if ensureErr != nil {
		return fail(ensureErr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var out any
	if err := e.client(role).WithTimeout(timeout).Call(ctx, method, path, body, &out); err != nil {
		return fail(err)
	}
	return printJSON(out)
}
