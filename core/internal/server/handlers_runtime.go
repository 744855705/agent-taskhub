package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// sessionStateRequest 是 POST /api/v1/tasks/{id}/session-state 的请求体。
type sessionStateRequest struct {
	SessionID            string `json:"session_id"`
	RuntimeStatus        string `json:"runtime_status"`
	PendingInput         string `json:"pending_input"`
	LastAssistantExcerpt string `json:"last_assistant_excerpt"`
	LastError            string `json:"last_error"`
	// Usage 是 v2.3 新增的可选 Token 用量上报；存在有效值时以 set 模式落库。
	Usage *model.TaskUsage `json:"usage,omitempty"`
}

// handlePostSessionState 接收桥接上报的托管会话运行态并广播 session_state_updated。
func (s *Server) handlePostSessionState(w http.ResponseWriter, r *http.Request) {
	var req sessionStateRequest
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	status := strings.TrimSpace(req.RuntimeStatus)
	if !model.IsValidRuntimeStatus(status) {
		writeError(w, http.StatusBadRequest, "bad_request",
			"runtime_status must be one of unknown, running, idle, waiting_question, error, disconnected")
		return
	}
	if req.Usage != nil {
		if req.Usage.InputTokens < 0 || req.Usage.OutputTokens < 0 || req.Usage.CachedInputTokens < 0 {
			writeError(w, http.StatusBadRequest, "bad_request", "usage token counts must be non-negative")
			return
		}
	}
	state, err := s.engine.UpdateRuntimeState(ctx, taskID, req.SessionID, status,
		req.PendingInput, req.LastAssistantExcerpt, req.LastError)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if req.Usage != nil && (req.Usage.InputTokens > 0 || req.Usage.OutputTokens > 0 || req.Usage.CachedInputTokens > 0) {
		if _, usageErr := s.engine.RecordTaskUsage(ctx, taskID, *req.Usage, "set"); usageErr != nil {
			s.writeErr(w, usageErr)
			return
		}
	}
	s.publishNewEvents(ctx)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": state})
}

// handleGetSessionState 读取任务实时运行态（未上报过时返回 unknown 默认值）。
func (s *Server) handleGetSessionState(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	state, err := s.engine.GetRuntimeState(ctx, taskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": state})
}

// handleNudge 手动抽一下：按当前任务状态生成精准催动语（或使用自定义正文）并推 wake_session。
//
// 仅 Architect 可调（执行器 Bearer 在路由 guardWithUICookie(roleArchitect) 严格 403）。
func (s *Server) handleNudge(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Message   string `json:"message"`
		Interrupt bool   `json:"interrupt"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if strings.TrimSpace(task.SessionID) == "" {
		writeError(w, http.StatusConflict, "no_session", "task "+taskID+" has no bound session to nudge")
		return
	}
	message := strings.TrimSpace(req.Message)
	if message == "" {
		message = autoNudgeMessage(task)
	}
	state, seq, err := s.engine.RecordNudgeWithOptions(ctx, taskID, message, false, req.Interrupt)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	s.publishWakeWithOptions(task, string(task.Status), seq, message, req.Interrupt)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"task_id":     taskID,
		"session_id":  task.SessionID,
		"nudge_count": state.NudgeCount,
		"interrupt":   req.Interrupt,
		"message":     message,
		"seq":         seq,
	})
}

// handleInterrupt 纯强制急停：只中止执行端当前卡死/死锁回合，不发新消息也不取消任务。
func (s *Server) handleInterrupt(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Reason string `json:"reason"`
	}
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	task, err := s.engine.GetTask(ctx, taskID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	if strings.TrimSpace(task.SessionID) == "" {
		writeError(w, http.StatusConflict, "no_session", "task "+taskID+" has no bound session to interrupt")
		return
	}
	recorded, seq, err := s.engine.RecordSessionInterrupted(ctx, taskID, req.Reason)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	s.publishCancelSession(recorded, seq, req.Reason, false)
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":         true,
		"task_id":    taskID,
		"session_id": recorded.SessionID,
		"status":     string(recorded.Status),
		"reason":     strings.TrimSpace(req.Reason),
		"seq":        seq,
	})
}

// createQuestionRequest 兼容结构化桥接提问与执行端 CLI 简写提问。
type createQuestionRequest struct {
	Source      string          `json:"source"`
	Questions   json.RawMessage `json:"questions"`
	Question    string          `json:"question"`
	Detail      string          `json:"detail"`
	Header      string          `json:"header"`
	Options     []string        `json:"options"`
	MultiSelect bool            `json:"multi_select"`
}

// handleCreateQuestion 发起托管提问：落库、同步 delivery_report.md 问答块并扇出事件。
func (s *Server) handleCreateQuestion(w http.ResponseWriter, r *http.Request) {
	var req createQuestionRequest
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	source := strings.TrimSpace(req.Source)
	if source == "" {
		source = model.QuestionSourceCLIAsk
	}
	if !model.IsValidQuestionSource(source) {
		writeError(w, http.StatusBadRequest, "bad_request",
			"source must be bridge_modal or cli_ask")
		return
	}
	questionsJSON, err := normalizeQuestionsPayload(&req)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	question, seq, err := s.engine.CreateQuestion(ctx, taskID, source, questionsJSON)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	reportPath, syncErr := s.syncTaskReportQuestions(ctx, taskID)
	if syncErr != nil {
		s.logger.Printf("sync qa report for %s: %v", taskID, syncErr)
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok":          true,
		"question":    question,
		"seq":         seq,
		"report_path": reportPath,
		"warnings":    warningsOf(syncErr),
	})
}

// handleListQuestions 列出任务托管提问，可按 ?status= 过滤。
func (s *Server) handleListQuestions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	if _, err := s.engine.GetTask(ctx, taskID); err != nil {
		s.writeErr(w, err)
		return
	}
	statusFilter := strings.TrimSpace(r.URL.Query().Get("status"))
	if statusFilter != "" && !model.IsValidQuestionStatus(statusFilter) {
		writeError(w, http.StatusBadRequest, "bad_request",
			"status must be pending, answered, cancelled or escalated")
		return
	}
	questions, err := s.engine.ListQuestions(ctx, taskID, statusFilter)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":        true,
		"task_id":   taskID,
		"questions": questions,
	})
}

// handleGetQuestion 查询单条托管提问状态与结构化答复（桥接长轮询入口）。
func (s *Server) handleGetQuestion(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	questionID := strings.TrimSpace(r.PathValue("qid"))
	question, err := s.engine.GetQuestion(ctx, taskID, questionID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       true,
		"task_id":  taskID,
		"question": question,
	})
}

// answerRequest 兼容结构化 answers 数组、answers_json 字符串与 CLI 简写。
type answerRequest struct {
	Answers     json.RawMessage `json:"answers"`
	AnswersJSON string          `json:"answers_json"`
	Answer      string          `json:"answer"`
	Selected    []string        `json:"selected"`
}

// handleAnswerQuestion 由架构师答复托管提问：回写答案、同步交付报告并扇出 question_answered。
func (s *Server) handleAnswerQuestion(w http.ResponseWriter, r *http.Request) {
	var req answerRequest
	if !s.readBody(w, r, &req) {
		return
	}
	ctx := r.Context()
	taskID := strings.TrimSpace(r.PathValue("id"))
	questionID := strings.TrimSpace(r.PathValue("qid"))
	question, err := s.engine.GetQuestion(ctx, taskID, questionID)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	answersJSON, answerText, err := resolveAnswerPayload(&req, question)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	updated, seq, err := s.engine.AnswerQuestion(ctx, taskID, questionID, answersJSON, answerText)
	if err != nil {
		s.writeErr(w, err)
		return
	}
	s.publishNewEvents(ctx)
	reportPath, syncErr := s.syncTaskReportQuestions(ctx, taskID)
	if syncErr != nil {
		s.logger.Printf("sync qa report for %s: %v", taskID, syncErr)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"question":    updated,
		"seq":         seq,
		"report_path": reportPath,
		"warnings":    warningsOf(syncErr),
	})
}

// normalizeQuestionsPayload 把结构化/简写提问归一化为 questions_json 字符串。
//
// 结构化形态逐项校验 question 文本非空并补齐缺失 id；简写形态归一化为
// [{"id":"q1","question":"...","options":[{"label":"..."}]}]。
func normalizeQuestionsPayload(req *createQuestionRequest) (string, error) {
	if req == nil {
		return "", errors.New("missing request body")
	}
	rawQuestions := strings.TrimSpace(string(req.Questions))
	if rawQuestions != "" && rawQuestions != "null" {
		var items []map[string]json.RawMessage
		if err := json.Unmarshal(req.Questions, &items); err != nil {
			return "", fmt.Errorf("questions must be a JSON array: %w", err)
		}
		if len(items) == 0 {
			return "", errors.New("questions must not be empty")
		}
		normalized := make([]map[string]any, 0, len(items))
		for i, item := range items {
			if item == nil {
				return "", fmt.Errorf("question #%d must be an object", i+1)
			}
			var text string
			if rawText, ok := item["question"]; ok {
				_ = json.Unmarshal(rawText, &text)
			}
			if strings.TrimSpace(text) == "" {
				return "", fmt.Errorf("question #%d must have non-empty question text", i+1)
			}
			obj := make(map[string]any, len(item)+1)
			for key, value := range item {
				var decoded any
				if err := json.Unmarshal(value, &decoded); err != nil {
					return "", fmt.Errorf("question #%d field %s is invalid: %w", i+1, key, err)
				}
				obj[key] = decoded
			}
			if alias, ok := obj["multiSelect"]; ok {
				if _, exists := obj["multi_select"]; !exists {
					obj["multi_select"] = alias
				}
				delete(obj, "multiSelect")
			}
			if id, ok := obj["id"].(string); !ok || strings.TrimSpace(id) == "" {
				obj["id"] = fmt.Sprintf("q%d", i+1)
			}
			normalized = append(normalized, obj)
		}
		raw, err := json.Marshal(normalized)
		if err != nil {
			return "", fmt.Errorf("encode questions: %w", err)
		}
		return string(raw), nil
	}
	question := strings.TrimSpace(req.Question)
	if question == "" {
		return "", errors.New("question must not be empty")
	}
	item := map[string]any{"id": "q1", "question": question}
	if detail := strings.TrimSpace(req.Detail); detail != "" {
		item["detail"] = detail
	}
	if header := strings.TrimSpace(req.Header); header != "" {
		item["header"] = header
	}
	if options := trimmedStrings(req.Options); len(options) > 0 {
		opts := make([]model.QuestionOption, 0, len(options))
		for _, label := range options {
			opts = append(opts, model.QuestionOption{Label: label})
		}
		item["options"] = opts
	}
	if req.MultiSelect {
		item["multi_select"] = true
	}
	raw, err := json.Marshal([]map[string]any{item})
	if err != nil {
		return "", fmt.Errorf("encode questions: %w", err)
	}
	return string(raw), nil
}

// resolveAnswerPayload 解析结构化 answers / 简写 answer+selected，返回 answers_json 与 answer_text。
func resolveAnswerPayload(req *answerRequest, question *model.TaskQuestion) (string, string, error) {
	if req == nil || question == nil {
		return "", "", errors.New("missing answer payload")
	}
	structured, text, parseErr := parseStructuredAnswers(req.Answers)
	if parseErr != nil {
		return "", "", parseErr
	}
	if structured != "" {
		return structured, text, nil
	}
	if strings.TrimSpace(req.AnswersJSON) != "" {
		return parseStructuredAnswers(json.RawMessage(req.AnswersJSON))
	}
	answer := strings.TrimSpace(req.Answer)
	selected := trimmedStrings(req.Selected)
	if answer == "" && len(selected) == 0 {
		return "", "", errors.New("answer or selected must not be empty")
	}
	qids := allQuestionIDs(question.QuestionsJSON)
	items := make([]model.QuestionAnswerItem, 0, len(qids))
	for _, qid := range qids {
		items = append(items, model.QuestionAnswerItem{ID: qid, Selected: selected, Custom: answer})
	}
	raw, marshalErr := json.Marshal(items)
	if marshalErr != nil {
		return "", "", fmt.Errorf("encode answers: %w", marshalErr)
	}
	return string(raw), answer, nil
}

// parseStructuredAnswers 校验并压缩结构化 answers 数组，同时拼出纯文本答复摘要。
func parseStructuredAnswers(raw json.RawMessage) (string, string, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return "", "", nil
	}
	var items []model.QuestionAnswerItem
	if err := json.Unmarshal(raw, &items); err != nil {
		return "", "", fmt.Errorf("answers must be a JSON array of {id, selected, custom}: %w", err)
	}
	if len(items) == 0 {
		return "", "", errors.New("answers must not be empty")
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, raw); err != nil {
		return "", "", fmt.Errorf("compact answers: %w", err)
	}
	texts := make([]string, 0, len(items))
	for _, item := range items {
		if custom := strings.TrimSpace(item.Custom); custom != "" {
			texts = append(texts, custom)
		}
	}
	return compact.String(), strings.Join(texts, "; "), nil
}

// allQuestionIDs 取出提问列表中的全部 id（去重保序），解析失败或为空时兜底 ["q1"]，
// 保证多题弹窗走简写答复时每一道题都能满足宿主 parseHostAnswer 的逐题覆盖校验。
func allQuestionIDs(questionsJSON string) []string {
	var items []map[string]any
	if err := json.Unmarshal([]byte(questionsJSON), &items); err == nil && len(items) > 0 {
		seen := make(map[string]struct{}, len(items))
		ids := make([]string, 0, len(items))
		for i, item := range items {
			id := ""
			if raw, ok := item["id"].(string); ok {
				id = strings.TrimSpace(raw)
			}
			if id == "" {
				id = fmt.Sprintf("q%d", i+1)
			}
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
		if len(ids) > 0 {
			return ids
		}
	}
	return []string{"q1"}
}

// trimmedStrings 去除首尾空白并丢弃空项，始终返回非 nil 切片。
func trimmedStrings(values []string) []string {
	out := make([]string, 0, len(values))
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
