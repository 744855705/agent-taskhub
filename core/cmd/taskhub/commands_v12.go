package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
)

// ---- v1.2 运行态、手动抽动与托管问答 ----

// cmdAsk 以执行端身份向架构师发起托管提问（source=cli_ask），支持 --file 或 stdin 避免长日志引号截断。
func cmdAsk(args []string) int {
	fs := newCommand("ask")
	question := fs.String("question", "", "向架构师提问的正文")
	file := fs.String("file", "", "从 Markdown/文本文件读取提问正文（避免 shell 引号转义问题）")
	options := fs.String("options", "", "可选：选项标签（逗号分隔）")
	detail := fs.String("detail", "", "可选：补充说明")
	header := fs.String("header", "", "可选：问题标题")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub ask <task_id> (--question <text> | --file <md>) [--options <csv>]"); err != nil {
		return fail(err)
	}
	qText := strings.TrimSpace(*question)
	if strings.TrimSpace(*file) != "" {
		raw, readErr := os.ReadFile(strings.TrimSpace(*file))
		if readErr != nil {
			return fail(fmt.Errorf("read question file %q: %w", *file, readErr))
		}
		qText = strings.TrimSpace(string(raw))
	} else if qText == "" {
		if raw, ok := readPipedStdin(); ok {
			qText = strings.TrimSpace(string(raw))
		}
	}
	if err := mustString("question", qText); err != nil {
		return fail(err)
	}
	payload := map[string]any{
		"source":   "cli_ask",
		"question": qText,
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

// cmdQuestions 只读查询任务的全部提问与答复记录（双角色可用）。
func cmdQuestions(args []string) int {
	fs := newCommand("questions")
	role := fs.String("role", roleExecutor, "调用角色 executor|architect")
	status := fs.String("status", "", "可选过滤：pending|answered")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub questions <task_id> [--status pending|answered] [--role executor|architect]"); err != nil {
		return fail(err)
	}
	normalizedRole, roleErr := normalizeRole(*role)
	if roleErr != nil {
		return fail(roleErr)
	}
	path := "/api/v1/tasks/" + escapePath(pos[0]) + "/questions"
	if st := strings.TrimSpace(*status); st != "" {
		path += "?status=" + escapePath(st)
	}
	return callAndPrint(normalizedRole, http.MethodGet, path, nil)
}

// cmdProgress 上报长耗时任务的阶段性里程碑进度（不改任务状态，重置防停摆空闲计时）。
func cmdProgress(args []string) int {
	fs := newCommand("progress")
	role := fs.String("role", roleExecutor, "调用角色 executor|architect")
	message := fs.String("message", "", "进度说明（例如：已完成 CMake 构建，正在跑 GPU 测试）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub progress <task_id> --message <text> [--role executor|architect]"); err != nil {
		return fail(err)
	}
	normalizedRole, roleErr := normalizeRole(*role)
	if roleErr != nil {
		return fail(roleErr)
	}
	msg := strings.TrimSpace(*message)
	if msg == "" {
		if raw, ok := readPipedStdin(); ok {
			msg = strings.TrimSpace(string(raw))
		}
	}
	if err := mustString("message", msg); err != nil {
		return fail(err)
	}
	return callAndPrint(normalizedRole, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/progress", map[string]any{
		"message": msg,
	})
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

// cmdNudge 手动抽一下（架构师 Token）；留空 message 时由服务端按任务状态生成催动语；--interrupt 先强停再发。
func cmdNudge(args []string) int {
	fs := newCommand("nudge")
	message := fs.String("message", "", "可选：自定义催动语；留空按任务状态生成")
	interrupt := fs.Bool("interrupt", false, "可选：先强制中止执行端当前阻塞/死锁回合，再立即注入催动语")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub nudge <task_id> [--message <text>] [--interrupt]"); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/nudge", map[string]any{
		"message":   strings.TrimSpace(*message),
		"interrupt": *interrupt,
	})
}

// cmdInterrupt 纯强制急停：只中止执行端当前阻塞/死锁回合，不发新消息也不取消任务。
func cmdInterrupt(args []string) int {
	fs := newCommand("interrupt")
	reason := fs.String("reason", "", "可选：急停原因（记入审计事件）")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub interrupt <task_id> [--reason <text>]"); err != nil {
		return fail(err)
	}
	return callAndPrint(roleArchitect, http.MethodPost, "/api/v1/tasks/"+escapePath(pos[0])+"/interrupt", map[string]any{
		"reason": strings.TrimSpace(*reason),
	})
}

// cmdSessionState 查询任务实时运行态（未上报过时返回 unknown 默认值；支持 --role 切换只读身份）。
func cmdSessionState(args []string) int {
	fs := newCommand("session-state")
	role := fs.String("role", roleArchitect, "调用角色 architect|executor")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub session-state <task_id> [--role architect|executor]"); err != nil {
		return fail(err)
	}
	normalizedRole, roleErr := normalizeRole(*role)
	if roleErr != nil {
		return fail(roleErr)
	}
	return callAndPrint(normalizedRole, http.MethodGet, "/api/v1/tasks/"+escapePath(pos[0])+"/session-state", nil)
}
