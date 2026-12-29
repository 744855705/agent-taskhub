package main

import (
	"net/http"
	"strings"
)

// cmdIntervene 是 5 档统一分级介入 CLI：resume/reset/reassign/hard_block/cancel。
func cmdIntervene(args []string) int {
	fs := newCommand("intervene")
	action := fs.String("action", "", "必选：resume|reset|reassign|hard_block|cancel")
	reason := fs.String("reason", "", "介入原因（写入审计事件）")
	interruptFirst := fs.Bool("interrupt-first", false, "resume 时先强停当前卡死回合再恢复")
	keepSession := fs.Bool("keep-session", false, "reassign：同模型换供应商，保留原会话与 worktree 原地续跑")
	preserveWorktree := fs.Bool("preserve-worktree", false, "reassign keep_session=false 时保留未合入 worktree")
	executor := fs.String("executor", "", "reassign：切换目标执行器")
	modelName := fs.String("model", "", "reassign：切换模型")
	provider := fs.String("provider", "", "reassign：切换 Provider")
	effort := fs.String("effort", "", "reassign：切换推理强度")
	noDispatch := fs.Bool("no-dispatch", false, "reset/reassign 后不自动派发（默认自动派发）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub intervene <task_id> --action <resume|reset|reassign|hard_block|cancel> [--reason <text>] [--keep-session] [--executor ...] [--model ...] [--provider ...] [--effort ...] [--no-dispatch]"); err != nil {
		return fail(err)
	}
	act := strings.TrimSpace(*action)
	if err := mustString("action", act); err != nil {
		return fail(err)
	}
	payload := map[string]any{
		"action":            act,
		"reason":            strings.TrimSpace(*reason),
		"interrupt_first":   *interruptFirst,
		"keep_session":      *keepSession,
		"preserve_worktree": *preserveWorktree,
		"auto_dispatch":     !*noDispatch,
	}
	if trimmed := strings.TrimSpace(*executor); trimmed != "" {
		payload["executor"] = trimmed
	}
	if trimmed := strings.TrimSpace(*modelName); trimmed != "" {
		payload["model"] = trimmed
	}
	if trimmed := strings.TrimSpace(*provider); trimmed != "" {
		payload["provider"] = trimmed
	}
	if trimmed := strings.TrimSpace(*effort); trimmed != "" {
		payload["reasoning_effort"] = trimmed
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/intervene", payload)
}

// cmdResetSession 是 intervene --action reset 的快捷别名。
func cmdResetSession(args []string) int {
	fs := newCommand("reset-session")
	reason := fs.String("reason", "", "重置原因（写入审计事件）")
	noDispatch := fs.Bool("no-dispatch", false, "重置后不自动派发（默认自动派发）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub reset-session <task_id> [--reason <text>] [--no-dispatch]"); err != nil {
		return fail(err)
	}
	payload := map[string]any{
		"action":        "reset",
		"reason":        strings.TrimSpace(*reason),
		"auto_dispatch": !*noDispatch,
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/reset-session", payload)
}
