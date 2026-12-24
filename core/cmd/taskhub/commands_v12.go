package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// ---- v1.2 运行态、手动抽动与托管问答 ----

// cmdAsk 以执行端身份向架构师发起托管提问（source=cli_ask）。
func cmdAsk(args []string) int {
	fs := newCommand("ask")
	question := fs.String("question", "", "向架构师提问的正文")
	options := fs.String("options", "", "可选：选项标签（逗号分隔）")
	detail := fs.String("detail", "", "可选：补充说明")
	header := fs.String("header", "", "可选：问题标题")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub ask <task_id> --question <text> [--options <csv>]"); err != nil {
		return fail(err)
	}
	if err := mustString("question", *question); err != nil {
		return fail(err)
	}
	payload := map[string]any{
		"source":   "cli_ask",
		"question": strings.TrimSpace(*question),
	}
	if opts := splitCSV(*options); len(opts) > 0 {
		payload["options"] = opts
	}
	if trimmed := strings.TrimSpace(*detail); trimmed != "" {
		payload["detail"] = trimmed
	}
	if trimmed := strings.TrimSpace(*header); trimmed != "" {
		payload["header"] = trimmed
	}
	return callAndPrint(roleExecutor, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/questions", payload)
}

// cmdAnswer 由架构师答复托管提问；支持简写 --answer/--selected 与结构化 --answers-json。
func cmdAnswer(args []string) int {
	fs := newCommand("answer")
	answer := fs.String("answer", "", "答复正文（简写）")
	answersJSON := fs.String("answers-json", "", "结构化答复 JSON 数组")
	selected := fs.String("selected", "", "选中的选项标签（逗号分隔）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 2, "taskhub answer <task_id> <question_id> (--answer <text> | --answers-json <json>) [--selected <csv>]"); err != nil {
		return fail(err)
	}
	trimmedAnswer := strings.TrimSpace(*answer)
	trimmedJSON := strings.TrimSpace(*answersJSON)
	if trimmedAnswer == "" && trimmedJSON == "" {
		return fail(errors.New("--answer or --answers-json is required"))
	}
	if trimmedAnswer != "" && trimmedJSON != "" {
		return fail(errors.New("--answer and --answers-json are mutually exclusive"))
	}
	payload := map[string]any{}
	if trimmedJSON != "" {
		var parsed json.RawMessage
		if err := json.Unmarshal([]byte(trimmedJSON), &parsed); err != nil {
			return fail(fmt.Errorf("--answers-json must be valid JSON: %w", err))
		}
		payload["answers"] = parsed
	}
	if trimmedAnswer != "" {
		payload["answer"] = trimmedAnswer
	}
	if sel := splitCSV(*selected); len(sel) > 0 {
		payload["selected"] = sel
	}
	return callAndPrint(roleArchitect, http.MethodPost,
		"/api/v1/tasks/"+escapePath(pos[0])+"/questions/"+escapePath(pos[1])+"/answer", payload)
}

// cmdNudge 手动抽一下（架构师 Token）；留空 message 时由服务端按任务状态生成催动语。
func cmdNudge(args []string) int {
	fs := newCommand("nudge")
	message := fs.String("message", "", "可选：自定义催动语；留空按任务状态生成")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub nudge <task_id> [--message <text>]"); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/nudge", map[string]any{
		"message": strings.TrimSpace(*message),
	})
}

// cmdSessionState 查询任务实时运行态（未上报过时返回 unknown 默认值）。
func cmdSessionState(args []string) int {
	fs := newCommand("session-state")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub session-state <task_id>"); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodGet, "/api/v1/tasks/"+escapePath(pos[0])+"/session-state", nil)
}
