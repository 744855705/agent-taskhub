package server

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// registerHelperExecutor 注册带指定 helper 能力的执行器与模型目录。
func registerHelperExecutor(t *testing.T, h *harness, executorID string, helperCap bool) {
	t.Helper()
	payload := map[string]any{
		"executor_id":  executorID,
		"display_name": strings.ToUpper(executorID),
		"kind":         executorID,
		"capabilities": map[string]any{
			"auto_session":   true,
			"steer":          true,
			"interrupt":      true,
			"question_modal": false,
			"helper":         helperCap,
		},
		"models": []map[string]any{
			{"id": "flash-model", "provider": "google", "display_name": "Flash", "reasoning_efforts": []string{"low", "medium"}},
		},
	}
	h.mustDo(http.MethodPost, "/api/v1/executors/register", testExecutorToken, payload, http.StatusOK)
}

// configureHelperRoute 通过 HTTP 写入默认架构师的 Helper 路由。
func configureHelperRoute(t *testing.T, h *harness) {
	t.Helper()
	h.mustDo(http.MethodPut, "/api/v1/helper/route", testArchitectToken, map[string]any{
		"executor_id":      "dsh",
		"model_id":         "flash-model",
		"provider":         "google",
		"reasoning_effort": "low",
	}, http.StatusOK)
}

// helperSSEEvent 是解析后的 launcher SSE 事件。
type helperSSEEvent struct {
	name string
	data string
}

// openLauncherSSE 建立 launcher 定向订阅，返回事件通道与关闭函数。
func openLauncherSSE(t *testing.T, h *harness, executorID string) (<-chan helperSSEEvent, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	url := h.http.URL + "/api/v1/events/launcher?executor_id=" + url.QueryEscape(executorID)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		cancel()
		t.Fatalf("build sse request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testExecutorToken)
	resp, err := h.http.Client().Do(req)
	if err != nil {
		cancel()
		t.Fatalf("open sse: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		cancel()
		t.Fatalf("sse status = %d", resp.StatusCode)
	}
	events := make(chan helperSSEEvent, 32)
	go func() {
		defer func() { _ = resp.Body.Close() }()
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		eventName := "message"
		dataLines := []string{}
		for scanner.Scan() {
			text := strings.TrimRight(scanner.Text(), "\r\n")
			switch {
			case text == "":
				if len(dataLines) > 0 {
					select {
					case events <- helperSSEEvent{name: eventName, data: strings.Join(dataLines, "\n")}:
					default:
					}
				}
				eventName = "message"
				dataLines = nil
			case strings.HasPrefix(text, "event:"):
				eventName = strings.TrimSpace(strings.TrimPrefix(text, "event:"))
			case strings.HasPrefix(text, "data:"):
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(text, "data:")))
			}
		}
	}()
	return events, cancel
}

func waitSSEEvent(t *testing.T, ch <-chan helperSSEEvent, name string) helperSSEEvent {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev := <-ch:
			if ev.name == name {
				return ev
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE event %q", name)
		}
	}
}

func helperErrCode(body map[string]any) string {
	if raw, ok := body["error"].(map[string]any); ok {
		if code, ok := raw["code"].(string); ok {
			return code
		}
	}
	if code, ok := body["error_code"].(string); ok {
		return code
	}
	return ""
}

func TestHelperHTTPUnconfiguredRouteAndRoleIsolation(t *testing.T) {
	h := newHarness(t)
	// 未配置路由必须返回 helper_not_configured 与候选执行器。
	code, body := h.do(http.MethodPost, "/api/v1/helper/runs", testArchitectToken, map[string]any{
		"kind": "inspect", "prompt": "check README", "repo_path": h.repo,
	})
	if code < 400 || helperErrCode(body) != "helper_not_configured" {
		t.Fatalf("expected helper_not_configured, got %d %v", code, body)
	}
	registerHelperExecutor(t, h, "dsh", true)
	registerHelperExecutor(t, h, "plain", false)

	// 执行器角色不得写路由或发起 Helper 调用。
	if code, body := h.do(http.MethodPut, "/api/v1/helper/route", testExecutorToken, map[string]any{
		"executor_id": "dsh", "model_id": "flash-model", "reasoning_effort": "low",
	}); code != http.StatusForbidden {
		t.Fatalf("executor PUT route must be 403, got %d %v", code, body)
	}
	if code, body := h.do(http.MethodPost, "/api/v1/helper/runs", testExecutorToken, map[string]any{
		"kind": "inspect", "prompt": "x", "repo_path": h.repo,
	}); code != http.StatusForbidden {
		t.Fatalf("executor POST runs must be 403, got %d %v", code, body)
	}

	// helper=false 的执行器不可配置为路由。
	if code, body := h.do(http.MethodPut, "/api/v1/helper/route", testArchitectToken, map[string]any{
		"executor_id": "plain", "model_id": "flash-model", "provider": "google", "reasoning_effort": "low",
	}); code < 400 || helperErrCode(body) != "helper_capability_unsupported" {
		t.Fatalf("plain executor route must be rejected, got %d %v", code, body)
	}
	// 不支持的推理强度不可配置。
	if code, body := h.do(http.MethodPut, "/api/v1/helper/route", testArchitectToken, map[string]any{
		"executor_id": "dsh", "model_id": "flash-model", "provider": "google", "reasoning_effort": "high",
	}); code < 400 || helperErrCode(body) != "helper_model_unavailable" {
		t.Fatalf("unsupported effort must be rejected, got %d %v", code, body)
	}
	configureHelperRoute(t, h)
	routes := h.mustDo(http.MethodGet, "/api/v1/helper/route", testArchitectToken, nil, http.StatusOK)
	route, _ := routes["route"].(map[string]any)
	if route == nil || route["executor_id"] != "dsh" || route["model_id"] != "flash-model" {
		t.Fatalf("unexpected route response: %v", routes)
	}
	// 执行器只读查询路由允许通过。
	h.mustDo(http.MethodGet, "/api/v1/helper/route", testExecutorToken, nil, http.StatusOK)
}

func TestHelperHTTPRoundTripArtifactsAndTraversal(t *testing.T) {
	h := newHarness(t)
	// 让 .tasks/ 被忽略，验证留痕不会污染工作区。
	if err := os.WriteFile(filepath.Join(h.repo, ".gitignore"), []byte(".tasks/\n"), 0o644); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	runGit(t, h.repo, "add", ".gitignore")
	runGit(t, h.repo, "commit", "-m", "ignore tasks")
	registerHelperExecutor(t, h, "dsh", true)
	configureHelperRoute(t, h)

	events, stopSSE := openLauncherSSE(t, h, "dsh")
	defer stopSSE()

	type runResult struct {
		code int
		body map[string]any
	}
	resultCh := make(chan runResult, 1)
	go func() {
		code, body := h.do(http.MethodPost, "/api/v1/helper/runs", testArchitectToken, map[string]any{
			"kind": "inspect", "prompt": "Find README", "repo_path": h.repo, "focus_paths": []string{"README.md"},
		})
		resultCh <- runResult{code: code, body: body}
	}()
	ev := waitSSEEvent(t, events, "helper_request")
	var ssePayload map[string]any
	if err := json.Unmarshal([]byte(ev.data), &ssePayload); err != nil {
		t.Fatalf("decode helper_request: %v (%s)", err, ev.data)
	}
	runID, _ := ssePayload["run_id"].(string)
	if runID == "" || ssePayload["kind"] != "inspect" || ssePayload["exec_mode"] != "readonly" {
		t.Fatalf("bad helper_request payload: %v", ssePayload)
	}

	// 未认领前提交结果必须被拒绝。
	if code, body := h.do(http.MethodPost, "/api/v1/helper/runs/"+runID+"/result", testExecutorToken, map[string]any{
		"status": "ok", "answer": "too early",
	}); code != http.StatusConflict {
		t.Fatalf("result before claim must be 409, got %d %v", code, body)
	}
	// 非目标执行器认领必须 409。
	if code, body := h.do(http.MethodPost, "/api/v1/helper/runs/"+runID+"/claim", testExecutorToken, map[string]any{
		"instance_id": "inst-wrong", "executor_id": "plain",
	}); code != http.StatusConflict {
		t.Fatalf("wrong executor claim must be 409, got %d %v", code, body)
	}
	h.mustDo(http.MethodPost, "/api/v1/helper/runs/"+runID+"/claim", testExecutorToken, map[string]any{
		"instance_id": "inst-1", "executor_id": "dsh",
	}, http.StatusOK)
	// 重复认领必须 409。
	if code, body := h.do(http.MethodPost, "/api/v1/helper/runs/"+runID+"/claim", testExecutorToken, map[string]any{
		"instance_id": "inst-2", "executor_id": "dsh",
	}); code != http.StatusConflict {
		t.Fatalf("duplicate claim must be 409, got %d %v", code, body)
	}

	h.mustDo(http.MethodPost, "/api/v1/helper/runs/"+runID+"/result", testExecutorToken, map[string]any{
		"status": "ok",
		"answer": "Found README at README.md:1.",
		"transcript": []map[string]any{{"seq": 1, "type": "tool_call", "tool_name": "read_file", "input": map[string]any{"path": "README.md"}}},
		"accessed_files": []map[string]any{{"path": "README.md", "root": "repo", "operation": "read", "line_start": 1, "line_end": 1, "raw_id": "raw-001"}},
		"commands": []map[string]any{{"command": "go test ./...", "exit_code": 0, "duration_ms": 50}},
		"raw_artifacts": []map[string]any{{"id": "raw-001", "kind": "file", "label": "README.md", "content": "hello\n"}},
		"usage": map[string]any{"input_tokens": 10, "output_tokens": 5},
	}, http.StatusOK)

	var res runResult
	select {
	case res = <-resultCh:
	case <-time.After(5 * time.Second):
		t.Fatal("helper run did not return")
	}
	if res.code != http.StatusOK || res.body["ok"] != true || res.body["status"] != "ok" {
		t.Fatalf("unexpected run response: %d %v", res.code, res.body)
	}
	if res.body["accessed_files_count"] != float64(1) {
		t.Fatalf("expected accessed_files_count=1, got %v", res.body["accessed_files_count"])
	}
	snapshot, _ := res.body["snapshot"].(map[string]any)
	if snapshot == nil || snapshot["workspace_mutated"] != false {
		t.Fatalf("expected workspace_mutated=false, got %v", res.body["snapshot"])
	}
	relDir, _ := res.body["artifact_rel_dir"].(string)
	if relDir == "" {
		t.Fatal("artifact_rel_dir is empty")
	}
	for _, name := range []string{"request.json", "run.json", "result.md", "accessed_files.json", "commands.json", "transcript.jsonl", "raw/raw-001.txt"} {
		if _, err := os.Stat(filepath.Join(h.repo, relDir, filepath.FromSlash(name))); err != nil {
			t.Fatalf("missing artifact %s: %v", name, err)
		}
	}
	if status := strings.TrimSpace(runGit(t, h.repo, "status", "--porcelain")); status != "" {
		t.Fatalf(".tasks leaked into git status: %q", status)
	}

	// 读取留痕与路径穿越拒绝。
	artifactPath := "/api/v1/helper/runs/" + runID + "/artifact?path=" + url.QueryEscape("result.md")
	// h.do 期望 JSON，文本响应会触发 Fatalf，因此单独发起原始请求。
	req, err := http.NewRequest(http.MethodGet, h.http.URL+artifactPath, nil)
	if err != nil {
		t.Fatalf("build artifact request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+testArchitectToken)
	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatalf("read artifact: %v", err)
	}
	rawBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(rawBody), "README.md:1") {
		t.Fatalf("artifact body unexpected: %d %q", resp.StatusCode, rawBody)
	}
	for _, bad := range []string{"../../README.md", "/etc/passwd"} {
		code, _ := h.do(http.MethodGet, "/api/v1/helper/runs/"+runID+"/artifact?path="+url.QueryEscape(bad), testArchitectToken, nil)
		if code != http.StatusBadRequest && code != http.StatusForbidden && code != http.StatusNotFound {
			t.Fatalf("path traversal %q must be rejected, got %d", bad, code)
		}
	}

	// 查询运行记录。
	show := h.mustDo(http.MethodGet, "/api/v1/helper/runs/"+runID, testArchitectToken, nil, http.StatusOK)
	run, _ := show["run"].(map[string]any)
	if run == nil || run["status"] != "ok" || run["claimed_by"] != "inst-1" {
		t.Fatalf("unexpected show response: %v", show)
	}
	list := h.mustDo(http.MethodGet, "/api/v1/helper/runs?repo="+url.QueryEscape(h.repo)+"&kind=inspect&limit=5", testArchitectToken, nil, http.StatusOK)
	runs, _ := list["runs"].([]any)
	if len(runs) != 1 {
		t.Fatalf("expected 1 run in list, got %v", list)
	}
	// 已完成的运行再次回传应被拒绝。
	if code, body := h.do(http.MethodPost, "/api/v1/helper/runs/"+runID+"/result", testExecutorToken, map[string]any{
		"status": "ok", "answer": "duplicate",
	}); code != http.StatusConflict {
		t.Fatalf("duplicate result must be 409, got %d %v", code, body)
	}
}
