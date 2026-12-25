package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/daemon"
)

// 任务状态字面量：与 core/internal/model 保持一致（CLI 不反向 import 领域包，避免把
// 服务端实现细节耦合进脚本契约）。
const (
	statusApproved         = "approved"
	statusPlanRejected     = "plan_rejected"
	statusRework           = "rework"
	statusDone             = "done"
	statusCancelled        = "cancelled"
	statusEscalated        = "escalated"
	statusQuestionAnswered = "question_answered"
	// statusArchitectMessage 是架构师自由消息的仲裁态：它不是任务状态，
	// 但 watch 命中后必须同样以 rc=0 立刻退出，把消息正文交给执行端。
	statusArchitectMessage = "architect_message"
)

// terminalStatuses 是 taskhub watch <task> 的判定集合（终态 + 裁决态）。
var terminalStatuses = map[string]struct{}{
	statusApproved:         {},
	statusPlanRejected:     {},
	statusRework:           {},
	statusDone:             {},
	statusCancelled:        {},
	statusEscalated:        {},
	statusQuestionAnswered: {},
	statusArchitectMessage: {},
}

// groupWatchStatuses 是 taskhub watch-group 的关注集合。
var groupWatchStatuses = map[string]struct{}{
	"pending_approval":  {},
	"pending_verify":    {},
	"executor_question": {},
	"session_stalled":   {},
	statusEscalated:     {},
	"group_done":        {},
}

// watchOptions 汇总 watch 系列命令的参数。
type watchOptions struct {
	target         string
	role           string
	filter         string
	sinceSeq       int64
	timeout        time.Duration
	reconnectGrace time.Duration
}

// eventRecord 是 SSE 帧与历史事件共用的记录结构。
type eventRecord struct {
	Seq         int64    `json:"seq"`
	TaskID      string   `json:"task_id"`
	GroupID     string   `json:"group_id"`
	EventType   string   `json:"event_type"`
	Status      string   `json:"status"`
	TaskStatus  string   `json:"task_status"`
	ApprovalID  string   `json:"approval_id"`
	PatchPath   string   `json:"patch_path"`
	Reason      string   `json:"reason"`
	SessionID   string   `json:"session_id"`
	CreatedAt   string   `json:"created_at"`
	Message     string   `json:"message"`
	IssueIDs    []string `json:"issue_ids"`
	QuestionID  string   `json:"question_id"`
	AnswerText  string   `json:"answer_text"`
	AnswersJSON string   `json:"answers_json"`
}

// effectiveStatus 优先取事件语义状态，缺失时退回任务当前状态。
func (e eventRecord) effectiveStatus() string {
	if strings.TrimSpace(e.Status) != "" {
		return e.Status
	}
	return e.TaskStatus
}

// matches 判断事件是否命中订阅条件（group_done 是组级事件，没有任务状态）。
func (e eventRecord) matches(wanted map[string]struct{}) bool {
	if _, hit := wanted[e.effectiveStatus()]; hit {
		return true
	}
	if e.EventType == "group_done" {
		_, hit := wanted["group_done"]
		return hit
	}
	return false
}

// cmdWatch 监听单个任务，按契约返回 rc 0 / 124 / 125。
func cmdWatch(args []string) int {
	fs := newCommand("watch")
	sinceSeq := fs.Int64("since-seq", 0, "起始事件序号（只关心大于它的裁决事件）")
	timeout := fs.Int("timeout", 3600, "等待秒数，超时返回 rc=124")
	grace := fs.Int("reconnect-grace", 60, "断线指数退避重连总秒数，仍不通返回 rc=125")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub watch <task_id> --since-seq <N> [--timeout 3600] [--reconnect-grace 60]"); err != nil {
		return fail(err)
	}
	taskID := strings.TrimSpace(pos[0])
	opts := watchOptions{
		target:         taskID,
		role:           roleExecutor,
		filter:         "task_id=" + escapePath(taskID),
		sinceSeq:       *sinceSeq,
		timeout:        time.Duration(*timeout) * time.Second,
		reconnectGrace: time.Duration(*grace) * time.Second,
	}
	return runWatch(opts, terminalStatuses)
}

// cmdWatchGroup 监听整组事件（Architect 的待审/待验队列）。
func cmdWatchGroup(args []string) int {
	fs := newCommand("watch-group")
	role := fs.String("role", roleArchitect, "订阅角色（architect 使用 architect.token）")
	sinceSeq := fs.Int64("since-seq", 0, "起始事件序号")
	timeout := fs.Int("timeout", 3600, "等待秒数，超时返回 rc=124")
	grace := fs.Int("reconnect-grace", 60, "断线重连总秒数")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return fail(err)
	}
	if err := requirePositional(pos, 1, "taskhub watch-group <group_id> --role architect [--since-seq 0] [--timeout 3600]"); err != nil {
		return fail(err)
	}
	normalizedRole := strings.TrimSpace(*role)
	if normalizedRole != roleArchitect && normalizedRole != roleExecutor {
		return fail(errors.New("--role must be architect or executor"))
	}
	groupID := strings.TrimSpace(pos[0])
	opts := watchOptions{
		target:         groupID,
		role:           normalizedRole,
		filter:         "group_id=" + escapePath(groupID),
		sinceSeq:       *sinceSeq,
		timeout:        time.Duration(*timeout) * time.Second,
		reconnectGrace: time.Duration(*grace) * time.Second,
	}
	return runWatch(opts, groupWatchStatuses)
}

// runWatch 是 watch / watch-group 的共同循环。
//
// 退出码契约（脚本与 Agent 都依赖它做二分）：
//   - 0   收到满足条件的裁决事件（stdout 输出 1 行 JSON）；
//   - 124 在 --timeout 内没有等到有效事件（stdout 输出超时 JSON）；
//   - 125 服务端不可达且 --reconnect-grace 内指数退避重连仍失败（stdout 输出不可达 JSON）；
//   - 1   参数/鉴权/协议错误（stderr 输出 JSON）。
func runWatch(opts watchOptions, wanted map[string]struct{}) int {
	e, err := loadEnv()
	if err != nil {
		return fail(err)
	}
	if opts.timeout <= 0 {
		opts.timeout = 3600 * time.Second
	}
	if opts.reconnectGrace < 0 {
		opts.reconnectGrace = 0
	}
	ctx, cancel := context.WithTimeout(context.Background(), opts.timeout)
	defer cancel()

	// 反竞态第一层：先扫历史。若裁决事件已发生，立即按 rc=0 返回，绝不多挂一个 timeout。
	if daemon.ProbeHealth(ctx, e.baseURL) {
		record, hit, prescanErr := historyMatch(ctx, e, opts, wanted)
		switch {
		case prescanErr != nil:
			// 预检失败（5xx / 鉴权 / 传输）不能假装没有历史：按不可达返回，避免变成假超时。
			if opts.reconnectGrace <= 0 {
				return emitUnreachable(opts)
			}
		case hit:
			_ = printJSONLine(decisionPayload(record, opts))
			return exitOK
		}
	}

	graceDeadline := time.Time{}
	backoff := 100 * time.Millisecond
	for {
		if ctx.Err() != nil {
			return emitTimeout(opts)
		}
		if !daemon.ProbeHealth(ctx, e.baseURL) {
			if opts.reconnectGrace <= 0 {
				return emitUnreachable(opts)
			}
			if graceDeadline.IsZero() {
				graceDeadline = time.Now().Add(opts.reconnectGrace)
			}
			if time.Now().After(graceDeadline) {
				return emitUnreachable(opts)
			}
			if !sleepWithin(ctx, backoff) {
				return emitTimeout(opts)
			}
			if backoff < 5*time.Second {
				backoff *= 2
			}
			continue
		}

		backoff = 100 * time.Millisecond
		result := consumeStream(ctx, e, opts, wanted)
		if result.authFailed {
			return fail(errors.New("watch subscription rejected by server: " + result.detail))
		}
		if result.record != nil {
			_ = printJSONLine(decisionPayload(*result.record, opts))
			return exitOK
		}
		if ctx.Err() != nil {
			return emitTimeout(opts)
		}
		// 连接正常但被对端关闭（例如服务热重启）：在 grace 窗口内退避重连。
		if opts.reconnectGrace <= 0 {
			return emitUnreachable(opts)
		}
		if graceDeadline.IsZero() {
			graceDeadline = time.Now().Add(opts.reconnectGrace)
		}
		if time.Now().After(graceDeadline) {
			return emitUnreachable(opts)
		}
		if !sleepWithin(ctx, backoff) {
			return emitTimeout(opts)
		}
	}
}

// sleepWithin 在 ctx 截止前睡眠，deadline 到点返回 false。
func sleepWithin(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

// historyMatch 查询 since_seq 之后的历史事件，命中订阅条件即返回。
//
// 返回 error 而不是静默当成「无历史」：预检失败若被吞掉，服务端 5xx 会被误当成
// 「还没裁决」而挂满整个 timeout，把一次明确的基础设施故障变成一次假的等待超时。
func historyMatch(ctx context.Context, e *env, opts watchOptions, wanted map[string]struct{}) (eventRecord, bool, error) {
	var payload struct {
		Events []eventRecord `json:"events"`
	}
	path := "/api/v1/events/history?" + opts.filter + "&since_seq=" + strconv.FormatInt(opts.sinceSeq, 10)
	if err := e.client(opts.role).Call(ctx, http.MethodGet, path, nil, &payload); err != nil {
		return eventRecord{}, false, err
	}
	for _, record := range payload.Events {
		if record.Seq <= opts.sinceSeq {
			continue
		}
		if !record.matches(wanted) {
			continue
		}
		return record, true, nil
	}
	return eventRecord{}, false, nil
}

// streamResult 是一次 SSE 连接的结局。
type streamResult struct {
	authFailed bool
	detail     string
	record     *eventRecord
}

// consumeStream 建立一次 SSE 连接并读到命中或结束为止。
func consumeStream(ctx context.Context, e *env, opts watchOptions, wanted map[string]struct{}) streamResult {
	endpoint := e.baseURL + "/api/v1/events/task?" + opts.filter + "&since_seq=" + strconv.FormatInt(opts.sinceSeq, 10)
	if strings.HasPrefix(opts.filter, "group_id=") {
		endpoint = e.baseURL + "/api/v1/events/group?" + opts.filter + "&since_seq=" + strconv.FormatInt(opts.sinceSeq, 10)
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return streamResult{detail: err.Error()}
	}
	request.Header.Set("Authorization", "Bearer "+e.token(opts.role))
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("Cache-Control", "no-cache")
	request.Header.Set("X-Taskhub-Pid", strconv.Itoa(os.Getpid()))
	if architect := strings.TrimSpace(e.architectID); architect != "" {
		request.Header.Set("X-Taskhub-Architect", architect)
	}
	client := &http.Client{}
	response, err := client.Do(request)
	if err != nil {
		return streamResult{detail: err.Error()}
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden || response.StatusCode == http.StatusNotFound {
		return streamResult{authFailed: true, detail: response.Status}
	}
	if response.StatusCode != http.StatusOK {
		return streamResult{detail: response.Status}
	}
	scanner := bufio.NewScanner(response.Body)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		var record eventRecord
		if err := json.Unmarshal([]byte(payload), &record); err != nil {
			continue
		}
		if record.Seq <= opts.sinceSeq {
			continue
		}
		if !record.matches(wanted) {
			continue
		}
		matched := record
		return streamResult{record: &matched}
	}
	if err := scanner.Err(); err != nil {
		return streamResult{detail: err.Error()}
	}
	return streamResult{}
}

// decisionPayload 生成 watch 契约要求的那一行 JSON，并做一次权威状态确认。
//
// 确认步骤解决「同一事务内先写 rework_requested 再写 task_escalated」的语义偏差：
// 事件里看到的是 rework，但任务真实状态可能已经是 escalated。
func decisionPayload(record eventRecord, opts watchOptions) map[string]any {
	taskID := record.TaskID
	if taskID == "" {
		taskID = opts.target
	}
	payload := map[string]any{
		"ok":         true,
		"task_id":    taskID,
		"group_id":   record.GroupID,
		"status":     record.effectiveStatus(),
		"event_type": record.EventType,
		"seq":        record.Seq,
	}
	if record.ApprovalID != "" {
		payload["approval_id"] = record.ApprovalID
	}
	if record.PatchPath != "" {
		payload["patch_path"] = record.PatchPath
	}
	if record.Reason != "" {
		payload["reason"] = record.Reason
	}
	if record.SessionID != "" {
		payload["session_id"] = record.SessionID
	}
	if record.Message != "" {
		payload["message"] = record.Message
	}
	if len(record.IssueIDs) > 0 {
		payload["issue_ids"] = record.IssueIDs
	}
	if record.QuestionID != "" {
		payload["question_id"] = record.QuestionID
	}
	// question_answered 是执行端 watch 的裁决态：保留 status 原值并携带答复内容，
	// 不得被任务当前状态覆盖（问答不改变任务主状态）。
	if record.EventType == statusQuestionAnswered || record.effectiveStatus() == statusQuestionAnswered {
		if record.AnswerText != "" {
			payload["answer_text"] = record.AnswerText
		}
		if record.AnswersJSON != "" {
			payload["answers_json"] = record.AnswersJSON
		}
		return payload
	}
	// 架构师消息不是任务状态：末尾的权威状态确认会用任务当前状态覆盖 status，
	// 这里直接短路返回，保证输出恒为 architect_message（契约要求不得被覆盖）。
	if record.EventType == statusArchitectMessage {
		return payload
	}
	if strings.HasPrefix(opts.filter, "group_id=") {
		return payload
	}
	e, err := loadEnv()
	if err != nil {
		return payload
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var task struct {
		Status     string `json:"status"`
		ApprovalID string `json:"approval_id"`
		PatchPath  string `json:"patch_path"`
	}
	if err := e.client(opts.role).Call(ctx, http.MethodGet, "/api/v1/tasks/"+escapePath(taskID), nil, &task); err != nil {
		return payload
	}
	if _, decisive := terminalStatuses[task.Status]; decisive {
		payload["status"] = task.Status
	}
	if task.ApprovalID != "" {
		payload["approval_id"] = task.ApprovalID
	}
	if task.PatchPath != "" {
		payload["patch_path"] = task.PatchPath
	}
	return payload
}

// emitTimeout 输出超时 JSON 并返回 rc=124。
func emitTimeout(opts watchOptions) int {
	_ = printJSONLine(map[string]any{
		"ok":          false,
		"status":      "timeout",
		"reason":      "no adjudication event within the configured timeout",
		"task_id":     opts.target,
		"since_seq":   opts.sinceSeq,
		"timeout_sec": int(opts.timeout / time.Second),
	})
	return exitTimeout
}

// emitUnreachable 输出服务不可达 JSON 并返回 rc=125。
func emitUnreachable(opts watchOptions) int {
	_ = printJSONLine(map[string]any{
		"ok":              false,
		"status":          "server_unreachable",
		"reason":          "taskhub server not reachable after reconnect grace",
		"task_id":         opts.target,
		"since_seq":       opts.sinceSeq,
		"reconnect_grace": int(opts.reconnectGrace / time.Second),
	})
	return exitUnreachable
}

// describeWatch 便于错误路径拼装上下文。
func describeWatch(opts watchOptions) string {
	return fmt.Sprintf("watch %s (since_seq=%d)", opts.target, opts.sinceSeq)
}
