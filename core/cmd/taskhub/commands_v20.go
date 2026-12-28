package main

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// ---- v2.0 执行器注册中心与架构师待办 ----

// cmdListExecutors 列出已注册执行器，支持 --online 只返回在线项。
func cmdListExecutors(args []string) int {
	fs := newCommand("list-executors")
	online := fs.Bool("online", false, "只显示在线执行器")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	path := "/api/v1/executors"
	if *online {
		path += "?online=true"
	}
	return callAndPrint(roleArchitect, http.MethodGet, path, nil)
}

// cmdRegisterExecutor 注册或续活执行器能力声明。
func cmdRegisterExecutor(args []string) int {
	fs := newCommand("register-executor")
	id := fs.String("id", "", "执行器 ID")
	name := fs.String("name", "", "显示名")
	kind := fs.String("kind", "", "执行器类型标签（自定义字符串）")
	profile := fs.String("profile", "", "执行器 Profile 标识（可选）")
	capabilities := fs.String("capabilities", "", "能力 CSV：auto_session,steer,interrupt,question_modal,helper")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	if err := mustString("id", *id); err != nil {
		return fail(err)
	}
	caps, err := parseCapabilitiesCSV(*capabilities)
	if err != nil {
		return fail(err)
	}
	return callAndPrint(roleExecutor, http.MethodPost, "/api/v1/executors/register", map[string]any{
		"executor_id":  strings.TrimSpace(*id),
		"display_name": strings.TrimSpace(*name),
		"kind":         strings.TrimSpace(*kind),
		"profile":      strings.TrimSpace(*profile),
		"capabilities": caps,
	})
}

// parseCapabilitiesCSV 把能力 CSV 归一化为 ExecutorCapabilities 的 snake_case JSON 布尔映射。
func parseCapabilitiesCSV(raw string) (map[string]bool, error) {
	caps := map[string]bool{
		"auto_session":   false,
		"steer":          false,
		"interrupt":      false,
		"question_modal": false,
		"helper":         false,
	}
	for _, token := range splitCSV(raw) {
		switch strings.ToLower(strings.TrimSpace(token)) {
		case "auto_session", "autosession":
			caps["auto_session"] = true
		case "steer":
			caps["steer"] = true
		case "interrupt":
			caps["interrupt"] = true
		case "question_modal", "questionmodal":
			caps["question_modal"] = true
		case "helper":
			caps["helper"] = true
		default:
			return nil, fmt.Errorf("unknown capability %q (want auto_session, steer, interrupt, question_modal, helper)", token)
		}
	}
	return caps, nil
}

// cmdPendingActions 按当前架构师作用域聚合未闭环待办（--architect 由全局参数抽取）。
func cmdPendingActions(args []string) int {
	fs := newCommand("pending-actions")
	if _, err := parseArgs(fs, args); err != nil {
		return fail(err)
	}
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		return fail(errors.New("usage: taskhub pending-actions [--architect <id>]"))
	}
	return callAndPrint(roleArchitect, http.MethodGet, "/api/v1/architect/pending-actions", nil)
}
