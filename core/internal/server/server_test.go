package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

const (
	testArchitectToken = "test-architect-token-not-a-secret"
	testExecutorToken  = "test-executor-token-not-a-secret"
	testWakeSessionID  = "sess-wake"
)

// harness 是一套隔离的 server + httptest + 临时 git 仓库，端口全部由 :0 分配。
type harness struct {
	t      *testing.T
	server *Server
	http   *httptest.Server
	repo   string
	base   string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	home := t.TempDir()
	server, err := New(Options{
		HomeDir:        home,
		Addr:           "127.0.0.1:0",
		Version:        "test",
		ArchitectToken: testArchitectToken,
		ExecutorToken:  testExecutorToken,
	})
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	ts := httptest.NewServer(server.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := server.Close(); err != nil {
			t.Logf("close server: %v", err)
		}
	})
	repo, base := newGitRepo(t)
	return &harness{t: t, server: server, http: ts, repo: repo, base: base}
}

// newGitRepo 造一个带初始提交的临时仓库，返回路径与初始短哈希。
func newGitRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "init", "-b", "main")
	runGit(t, dir, "config", "user.name", "TaskHub Test")
	runGit(t, dir, "config", "user.email", "test@taskhub.local")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "commit", "-m", "init")
	return dir, strings.TrimSpace(runGit(t, dir, "rev-parse", "--short", "HEAD"))
}

// runGit 执行一条 git 命令，失败即让测试终止。
func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %s in %s: %v (%s)", strings.Join(args, " "), dir, err, stderr.String())
	}
	return stdout.String()
}

// do 发起一次请求并按角色附带 Token。
func (h *harness) do(method, path, token string, body any) (int, map[string]any) {
	h.t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			h.t.Fatalf("encode body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	request, err := http.NewRequest(method, h.http.URL+path, reader)
	if err != nil {
		h.t.Fatalf("build request: %v", err)
	}
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := h.http.Client().Do(request)
	if err != nil {
		h.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = response.Body.Close() }()
	raw, err := io.ReadAll(response.Body)
	if err != nil {
		h.t.Fatalf("read %s %s: %v", method, path, err)
	}
	parsed := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &parsed); err != nil {
			h.t.Fatalf("%s %s returned non-JSON %q: %v", method, path, string(raw), err)
		}
	}
	return response.StatusCode, parsed
}

// mustDo 断言状态码并把响应体交给调用方。
func (h *harness) mustDo(method, path, token string, body any, want int) map[string]any {
	h.t.Helper()
	code, payload := h.do(method, path, token, body)
	if code != want {
		h.t.Fatalf("%s %s: got %d want %d (%v)", method, path, code, want, payload)
	}
	return payload
}

// createGroup 注册一个单任务组。
func (h *harness) createGroup(groupID string) string {
	h.t.Helper()
	taskID := groupID + "-T01"
	payload := map[string]any{
		"group_id":                 groupID,
		"repo_path":                h.repo,
		"base_commit":              h.base,
		"title":                    "Test Group",
		"default_executor":         "dsh",
		"default_model":            "test-model",
		"default_reasoning_effort": "medium",
		"tasks": []map[string]any{{
			"task_id":    taskID,
			"title":      "One",
			"task_dir":   ".tasks/" + groupID + "/" + taskID,
			"depends_on": []string{},
		}},
	}
	h.mustDo(http.MethodPost, "/api/v1/groups", testArchitectToken, payload, http.StatusCreated)
	return taskID
}

// claimAndPlan 把任务推进到 pending_approval。
func (h *harness) claimAndPlan(groupID, taskID, sessionID string) {
	h.t.Helper()
	h.mustDo(http.MethodPost, "/api/v1/groups/"+groupID+"/start", testArchitectToken, nil, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/claim", testExecutorToken, map[string]any{
		"executor":   "tester",
		"session_id": sessionID,
	}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/submit-plan", testExecutorToken, map[string]any{
		"files":    []string{"README.md"},
		"commands": []string{"true"},
		"summary":  "edit readme",
		"rollback": "git restore README.md",
	}, http.StatusOK)
}

// approvePlan 批准计划并返回一次性授权号。
func (h *harness) approvePlan(taskID string) string {
	h.t.Helper()
	payload := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-plan", testArchitectToken, map[string]any{
		"reason": "looks good",
	}, http.StatusOK)
	approvalID, _ := payload["approval_id"].(string)
	if approvalID == "" {
		h.t.Fatalf("approve-plan returned no approval_id: %v", payload)
	}
	return approvalID
}

// taskStatus 读取任务当前状态。
func (h *harness) taskStatus(taskID string) model.TaskStatus {
	h.t.Helper()
	payload := h.mustDo(http.MethodGet, "/api/v1/tasks/"+taskID, testExecutorToken, nil, http.StatusOK)
	status, _ := payload["status"].(string)
	return model.TaskStatus(status)
}

// TestMissingOrInvalidTokenReturns401 覆盖「无 Authorization 头 / 无效 Token 一律 401」，
// 以及执行器触碰 Architect 专用端点必须 403。
func TestMissingOrInvalidTokenReturns401(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G001")

	code, payload := h.do(http.MethodGet, "/api/v1/tasks/"+taskID, "", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("missing token: got %d want 401 (%v)", code, payload)
	}
	if ok, _ := payload["ok"].(bool); ok {
		t.Fatalf("401 payload should not claim success: %v", payload)
	}

	if code, _ := h.do(http.MethodGet, "/api/v1/tasks/"+taskID, "not-a-real-token", nil); code != http.StatusUnauthorized {
		t.Fatalf("invalid token: got %d want 401", code)
	}
	if code, _ := h.do(http.MethodPost, "/api/v1/groups", "", map[string]any{"group_id": "G002"}); code != http.StatusUnauthorized {
		t.Fatalf("missing token on write endpoint: got %d want 401", code)
	}
	// 健康检查是唯一免鉴权端点：守护进程探活依赖它。
	if code, _ := h.do(http.MethodGet, "/api/v1/health", "", nil); code != http.StatusOK {
		t.Fatalf("health must stay public, got %d", code)
	}
	// 执行器触碰 Architect 专用写端点必须严格 403。
	if code, _ := h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-plan", testExecutorToken, map[string]any{"reason": "x"}); code != http.StatusForbidden {
		t.Fatalf("executor on architect endpoint: got %d want 403", code)
	}
}

// TestLaunchLeaseConcurrentConflict 覆盖「并发抢占同一任务的开窗租约只成功一次，其余 409」。
func TestLaunchLeaseConcurrentConflict(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G001")

	const contenders = 8
	type outcome struct {
		code int
		body map[string]any
	}
	results := make(chan outcome, contenders)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < contenders; i++ {
		wg.Add(1)
		go func(index int) {
			defer wg.Done()
			<-start
			code, body := h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/launch-lease", testExecutorToken, map[string]any{
				"instance_id": fmt.Sprintf("instance-%d", index),
			})
			results <- outcome{code: code, body: body}
		}(i)
	}
	close(start)
	wg.Wait()
	close(results)

	succeeded := 0
	conflicted := 0
	winner := ""
	for result := range results {
		switch result.code {
		case http.StatusOK:
			succeeded++
			identity, _ := result.body["instance_id"].(string)
			winner = identity
		case http.StatusConflict:
			conflicted++
			if result.body["holder"] == nil {
				t.Errorf("409 should expose the current holder: %v", result.body)
			}
		default:
			t.Errorf("unexpected launch-lease status %d: %v", result.code, result.body)
		}
	}
	if succeeded != 1 || conflicted != contenders-1 {
		t.Fatalf("launch lease CAS broken: succeeded=%d conflicted=%d", succeeded, conflicted)
	}
	if winner == "" {
		t.Fatal("winner did not report its instance id")
	}
	// 同一个实例重复请求必须幂等成功（双端同进程重试不应当被自己的租约挡住）。
	code, body := h.do(http.MethodPost, "/api/v1/tasks/"+taskID+"/launch-lease", testExecutorToken, map[string]any{
		"instance_id": winner,
	})
	if code != http.StatusOK {
		t.Fatalf("lease renewal by the same instance should succeed, got %d (%v)", code, body)
	}
}

// TestWakeSessionWithoutObserver 覆盖「任务进入裁决态且无活跃 watch 时自动推 wake_session」。
func TestWakeSessionWithoutObserver(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G001")
	h.claimAndPlan("G001", taskID, testWakeSessionID)

	stream := h.openStream(t, "/api/v1/events/launcher?executor_id=dsh", testExecutorToken)

	// 没有 watch 观察者在场：approve-plan 必须触发兜底唤醒，把原会话叫起来。
	h.approvePlan(taskID)
	data := waitForEvent(t, stream, "wake_session", 5*time.Second)
	if !strings.Contains(data, testWakeSessionID) {
		t.Fatalf("wake_session payload should carry the bound session id: %s", data)
	}
	if !strings.Contains(data, taskID) {
		t.Fatalf("wake_session payload should carry the task id: %s", data)
	}

	// 有活跃 watch 观察者时不得重复唤醒（否则会和 watch 抢同一件事）。
	h.server.hub.addWatcher(taskID)
	defer h.server.hub.removeWatcher(taskID)
	task := h.mustDo(http.MethodGet, "/api/v1/tasks/"+taskID, testExecutorToken, nil, http.StatusOK)
	if task["status"] != string(model.StatusApproved) {
		t.Fatalf("task should be approved before the second assertion: %v", task["status"])
	}
	h.maybeWakeForTest(t, taskID)
	assertNoEventWithin(t, stream, "wake_session", 400*time.Millisecond)
}

// maybeWakeForTest 直接驱动兜底唤醒判定，避免为「不该唤醒」构造额外状态机路径。
func (h *harness) maybeWakeForTest(t *testing.T, taskID string) {
	t.Helper()
	task, err := h.server.engine.GetTask(context.Background(), taskID)
	if err != nil {
		t.Fatalf("get task: %v", err)
	}
	h.server.publishEvent(context.Background(), model.Event{
		TaskID:    task.TaskID,
		GroupID:   task.GroupID,
		EventType: "plan_approved",
		CreatedAt: model.Now(),
	})
}

// assertNoEventWithin 断言在窗口期内不会出现指定事件（用于验证「不该唤醒」。
func assertNoEventWithin(t *testing.T, response *http.Response, wantEvent string, window time.Duration) {
	t.Helper()
	type frame struct {
		event string
	}
	frames := make(chan frame, 32)
	go func() {
		defer close(frames)
		scanner := bufio.NewScanner(response.Body)
		event := ""
		for scanner.Scan() {
			line := scanner.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				frames <- frame{event: event}
				event = ""
			}
		}
	}()
	deadline := time.After(window)
	for {
		select {
		case received, ok := <-frames:
			if !ok {
				return
			}
			if received.event == wantEvent {
				t.Fatalf("unexpected %s event while a watch observer is attached", wantEvent)
			}
		case <-deadline:
			return
		}
	}
}

// TestMergeConflictReturnsToRework 覆盖「合并冲突自动 abort、集成枝零污染、任务退回 rework」。
func TestMergeConflictReturnsToRework(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G001")
	h.claimAndPlan("G001", taskID, "sess-merge")
	approvalID := h.approvePlan(taskID)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/start-execution", testExecutorToken, map[string]any{
		"approval_id": approvalID,
	}, http.StatusOK)

	// 执行器改 README.md。
	payload := h.mustDo(http.MethodGet, "/api/v1/tasks/"+taskID, testExecutorToken, nil, http.StatusOK)
	worktree, _ := payload["worktree_path"].(string)
	if worktree == "" {
		t.Fatalf("task has no worktree: %v", payload)
	}
	if err := os.WriteFile(filepath.Join(worktree, "README.md"), []byte("from task\n"), 0o644); err != nil {
		t.Fatalf("write task file: %v", err)
	}

	// 集成枝同时改同一文件，制造必然冲突。
	integrationSHA := h.commitOnIntegrationBranch(t, "taskhub/G001", "from integration\n")

	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/submit-verify", testExecutorToken, map[string]any{
		"delivery_report_path": ".tasks/G001/" + taskID + "/delivery_report.md",
		"summary":              "ready for merge",
	}, http.StatusOK)

	result := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-delivery", testArchitectToken, map[string]any{
		"summary": "PASS",
	}, http.StatusOK)
	if conflict, _ := result["conflict"].(bool); !conflict {
		t.Fatalf("expected a merge conflict, got %v", result)
	}
	if status := result["status"]; status != string(model.StatusRework) {
		t.Fatalf("conflict should send the task back to rework, got %v", status)
	}
	conflictFiles, _ := result["conflict_files"].([]any)
	if len(conflictFiles) == 0 || conflictFiles[0] != "README.md" {
		t.Fatalf("conflict file list should contain README.md: %v", result["conflict_files"])
	}
	patchPath, _ := result["patch_path"].(string)
	if patchPath == "" {
		t.Fatalf("rework should record a PATCH.md path: %v", result)
	}
	if _, err := os.Stat(filepath.Join(h.repo, patchPath)); err != nil {
		t.Fatalf("PATCH.md should exist on disk: %v", err)
	}

	if status := h.taskStatus(taskID); status != model.StatusRework {
		t.Fatalf("task status should be rework, got %s", status)
	}
	// 集成枝必须保持冲突前的位置，且仓库没有残留合并态。
	if got := strings.TrimSpace(runGit(t, h.repo, "rev-parse", "taskhub/G001")); got != integrationSHA {
		t.Fatalf("integration branch was polluted: got %s want %s", got, integrationSHA)
	}
	if _, err := os.Stat(filepath.Join(h.repo, ".git", "MERGE_HEAD")); !os.IsNotExist(err) {
		t.Fatalf("repository should have no MERGE_HEAD after an aborted merge: %v", err)
	}
	// 任务的 worktree 与分支必须保留，返工才能继续在原树里改。
	if info, err := os.Stat(worktree); err != nil || !info.IsDir() {
		t.Fatalf("task worktree should survive a conflicted delivery: %v", err)
	}
}

// commitOnIntegrationBranch 在临时 worktree 里给集成枝追加一次提交，返回新提交的完整哈希。
func (h *harness) commitOnIntegrationBranch(t *testing.T, branch, content string) string {
	t.Helper()
	worktree := filepath.Join(t.TempDir(), "integration-checkout")
	runGit(t, h.repo, "worktree", "add", worktree, branch)
	if err := os.WriteFile(filepath.Join(worktree, "README.md"), []byte(content), 0o644); err != nil {
		t.Fatalf("write integration file: %v", err)
	}
	runGit(t, worktree, "add", "-A")
	runGit(t, worktree, "commit", "-m", "integration change")
	sha := strings.TrimSpace(runGit(t, worktree, "rev-parse", "HEAD"))
	runGit(t, h.repo, "worktree", "remove", "--force", worktree)
	return sha
}

// openStream 订阅一条 SSE 流（客户端不设总超时，由调用方用完即关）。
func (h *harness) openStream(t *testing.T, path, token string) *http.Response {
	t.Helper()
	request, err := http.NewRequest(http.MethodGet, h.http.URL+path, nil)
	if err != nil {
		t.Fatalf("build stream request: %v", err)
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Accept", "text/event-stream")
	response, err := (&http.Client{}).Do(request)
	if err != nil {
		t.Fatalf("open stream %s: %v", path, err)
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		t.Fatalf("stream %s returned %d", path, response.StatusCode)
	}
	t.Cleanup(func() { _ = response.Body.Close() })
	return response
}

// waitForEvent 在 SSE 流里等待指定事件名，返回其 data 行。
func waitForEvent(t *testing.T, response *http.Response, wantEvent string, timeout time.Duration) string {
	t.Helper()
	type frame struct {
		event string
		data  string
	}
	frames := make(chan frame, 32)
	go func() {
		defer close(frames)
		scanner := bufio.NewScanner(response.Body)
		event := ""
		for scanner.Scan() {
			line := scanner.Text()
			switch {
			case strings.HasPrefix(line, "event: "):
				event = strings.TrimPrefix(line, "event: ")
			case strings.HasPrefix(line, "data: "):
				frames <- frame{event: event, data: strings.TrimPrefix(line, "data: ")}
				event = ""
			}
		}
	}()
	deadline := time.After(timeout)
	for {
		select {
		case received, ok := <-frames:
			if !ok {
				t.Fatalf("stream closed before a %s event arrived", wantEvent)
			}
			if received.event == wantEvent {
				return received.data
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s", wantEvent)
		}
	}
}

// TestReconcilerAppliesPendingSubmit 覆盖容灾补交的幂等语义（补交后改名 .processed）。
func TestReconcilerAppliesPendingSubmit(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G001")
	h.claimAndPlan("G001", taskID, "sess-recover")
	approvalID := h.approvePlan(taskID)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/start-execution", testExecutorToken, map[string]any{
		"approval_id": approvalID,
	}, http.StatusOK)

	taskDir := filepath.Join(h.repo, ".tasks", "G001", taskID)
	if err := os.MkdirAll(taskDir, 0o755); err != nil {
		t.Fatalf("create task dir: %v", err)
	}
	report := filepath.ToSlash(filepath.Join(".tasks", "G001", taskID, "delivery_report.md"))
	payload := map[string]any{
		"task_id":              taskID,
		"delivery_report_path": report,
		"summary":              "offline buffered submit",
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("encode pending submit: %v", err)
	}
	pending := filepath.Join(taskDir, pendingSubmitFile)
	if err := os.WriteFile(pending, raw, 0o644); err != nil {
		t.Fatalf("write pending submit: %v", err)
	}

	result := h.mustDo(http.MethodPost, "/api/v1/recover", testArchitectToken, nil, http.StatusOK)
	report2, _ := result["report"].(map[string]any)
	if report2 == nil {
		t.Fatalf("recover should return a report: %v", result)
	}
	if status := h.taskStatus(taskID); status != model.StatusPendingVerify {
		t.Fatalf("pending submit should move the task to pending_verify, got %s", status)
	}
	if _, err := os.Stat(pending + processedSuffix); err != nil {
		t.Fatalf("processed pending file should be renamed, not replayed: %v", err)
	}
	// 再跑一次必须幂等：文件已改名，不会重复提交。
	h.mustDo(http.MethodPost, "/api/v1/recover", testArchitectToken, nil, http.StatusOK)
	if status := h.taskStatus(taskID); status != model.StatusPendingVerify {
		t.Fatalf("recover must be idempotent, got %s", status)
	}
}

// TestHealthIsLocalOnly 确认 health 暴露进程身份但不泄露 Token。
func TestHealthIsLocalOnly(t *testing.T) {
	h := newHarness(t)
	code, payload := h.do(http.MethodGet, "/api/v1/health", "", nil)
	if code != http.StatusOK {
		t.Fatalf("health: got %d", code)
	}
	if ok, _ := payload["ok"].(bool); !ok {
		t.Fatalf("health should report ok=true: %v", payload)
	}
	for _, key := range []string{"pid", "uptime_sec", "version"} {
		if _, exists := payload[key]; !exists {
			t.Fatalf("health payload missing %q: %v", key, payload)
		}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("encode health: %v", err)
	}
	if strings.Contains(string(raw), testArchitectToken) || strings.Contains(string(raw), testExecutorToken) {
		t.Fatalf("health must never leak tokens: %s", string(raw))
	}
}

// TestLocalUIAuthAndDeliveriesArray 验证本地回环 Web 控制台鉴权与投递台账数组契约：
//   - 回环本地直接调用 /api/v1/notifiers* 可用，但携带 executor.token 或跨站 Origin 必须 403；
//   - GET /api/v1/notifiers/deliveries 返回顶层 JSON 数组；
//   - GET / 签发的 HttpOnly/SameSite=Strict UI Cookie 可读取任务与触发容灾，但绝不可绕过双闸门审批。
func TestLocalUIAuthAndDeliveriesArray(t *testing.T) {
	h := newHarness(t)
	taskID := h.createGroup("G001")

	// 1. 回环本地管理接口免手工贴 Token，但 GET 仍严禁回显原始密钥。
	code, _ := h.do(http.MethodPut, "/api/v1/notifiers", "", map[string]any{
		"enabled": true,
		"wecom_webhook": map[string]any{
			"enabled":     true,
			"webhook_url": "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=secret-demo-999",
			"msg_type":    "markdown",
		},
	})
	if code != http.StatusOK {
		t.Fatalf("local PUT /api/v1/notifiers: got %d want 200", code)
	}
	code, masked := h.do(http.MethodGet, "/api/v1/notifiers", "", nil)
	if code != http.StatusOK {
		t.Fatalf("local GET /api/v1/notifiers: got %d want 200", code)
	}
	rawMasked, _ := json.Marshal(masked)
	if strings.Contains(string(rawMasked), "secret-demo-999") {
		t.Fatalf("GET /api/v1/notifiers leaked raw webhook secret: %s", string(rawMasked))
	}

	// 2. GET /api/v1/notifiers/deliveries 必须返回顶层 JSON 数组。
	resp, err := h.http.Client().Get(h.http.URL + "/api/v1/notifiers/deliveries")
	if err != nil {
		t.Fatalf("GET deliveries: %v", err)
	}
	bodyBytes, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatalf("read deliveries: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET deliveries status: got %d want 200 (%s)", resp.StatusCode, string(bodyBytes))
	}
	var list []any
	if err := json.Unmarshal(bodyBytes, &list); err != nil {
		t.Fatalf("deliveries must be a top-level JSON array, got %s: %v", string(bodyBytes), err)
	}

	// 3. 安全红线：executor.token 触碰 notifiers 写接口仍 403；跨站 Origin 必 403。
	if code, _ := h.do(http.MethodPut, "/api/v1/notifiers", testExecutorToken, map[string]any{"enabled": false}); code != http.StatusForbidden {
		t.Fatalf("executor on PUT /api/v1/notifiers: got %d want 403", code)
	}
	crossReq, _ := http.NewRequest(http.MethodPut, h.http.URL+"/api/v1/notifiers", bytes.NewReader([]byte(`{"enabled":false}`)))
	crossReq.Header.Set("Origin", "https://evil.example")
	crossReq.Header.Set("Content-Type", "application/json")
	crossResp, err := h.http.Client().Do(crossReq)
	if err != nil {
		t.Fatalf("cross-origin PUT notifiers: %v", err)
	}
	_ = crossResp.Body.Close()
	if crossResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin PUT /api/v1/notifiers: got %d want 403", crossResp.StatusCode)
	}

	// 4. GET / 签发 SameSite=Strict HttpOnly UI Cookie，允许看板读与容灾，但绝不允许审批计划。
	idxResp, err := h.http.Client().Get(h.http.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	_ = idxResp.Body.Close()
	var uiCookie *http.Cookie
	for _, c := range idxResp.Cookies() {
		if c.Name == uiSessionCookie {
			uiCookie = c
		}
	}
	if uiCookie == nil || !uiCookie.HttpOnly || uiCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("expected HttpOnly SameSite=Strict %s cookie, got %#v", uiSessionCookie, uiCookie)
	}

	taskReq, _ := http.NewRequest(http.MethodGet, h.http.URL+"/api/v1/tasks/"+taskID, nil)
	taskReq.AddCookie(uiCookie)
	taskResp, err := h.http.Client().Do(taskReq)
	if err != nil {
		t.Fatalf("GET task with UI cookie: %v", err)
	}
	_ = taskResp.Body.Close()
	if taskResp.StatusCode != http.StatusOK {
		t.Fatalf("GET task with UI cookie: got %d want 200", taskResp.StatusCode)
	}

	// 双闸门审批端点强制纯 Bearer Token，UI Cookie 不得绕过。
	approveReq, _ := http.NewRequest(http.MethodPost, h.http.URL+"/api/v1/tasks/"+taskID+"/approve-plan", bytes.NewReader([]byte(`{"reason":"bypass"}`)))
	approveReq.AddCookie(uiCookie)
	approveResp, err := h.http.Client().Do(approveReq)
	if err != nil {
		t.Fatalf("POST approve-plan with UI cookie: %v", err)
	}
	_ = approveResp.Body.Close()
	if approveResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("approve-plan must reject UI cookie without Bearer token: got %d want 401", approveResp.StatusCode)
	}
}
