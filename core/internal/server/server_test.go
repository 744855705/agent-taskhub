package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/db"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

const testWakeSessionID = "sess-wake"

// harness 是一套隔离的 server + httptest + 临时 git 仓库，使用真实 Node Token 鉴权。
type harness struct {
	t         *testing.T
	server    *Server
	http      *httptest.Server
	repo      string
	base      string
	archToken string
	execToken string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	return newHarnessWithOptions(t, Options{})
}

func newHarnessWithOptions(t *testing.T, opts Options) *harness {
	t.Helper()
	if strings.TrimSpace(opts.HomeDir) == "" {
		opts.HomeDir = t.TempDir()
	}
	if strings.TrimSpace(opts.Addr) == "" {
		opts.Addr = "127.0.0.1:0"
	}
	if strings.TrimSpace(opts.Version) == "" {
		opts.Version = "test"
	}
	srv, err := New(opts)
	if err != nil {
		t.Fatalf("new server: %v", err)
	}
	ctx := context.Background()
	if _, _, err := srv.authSvc.RegisterNodeHello(ctx, db.AgentNode{
		NodeID: "test-arch-node", Role: RoleArchitect, HostApp: "antigravity", AgentID: "antigravity", Hostname: "test-host",
	}); err != nil {
		t.Fatalf("register test architect node: %v", err)
	}
	archTok, _, err := srv.authSvc.ApproveNode(ctx, "test-arch-node", "admin", 24*time.Hour)
	if err != nil {
		t.Fatalf("approve test architect node: %v", err)
	}
	if _, _, err := srv.authSvc.RegisterNodeHello(ctx, db.AgentNode{
		NodeID: "test-exec-node", Role: RoleExecutor, HostApp: "dsh", AgentID: "dsh", Hostname: "test-host",
	}); err != nil {
		t.Fatalf("register test executor node: %v", err)
	}
	execTok, _, err := srv.authSvc.ApproveNode(ctx, "test-exec-node", "admin", 24*time.Hour)
	if err != nil {
		t.Fatalf("approve test executor node: %v", err)
	}

	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := srv.Close(); err != nil {
			t.Logf("close server: %v", err)
		}
	})
	repo, base := newGitRepo(t)
	return &harness{
		t:         t,
		server:    srv,
		http:      ts,
		repo:      repo,
		base:      base,
		archToken: archTok,
		execToken: execTok,
	}
}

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

func (h *harness) mustDo(method, path, token string, body any, want int) map[string]any {
	h.t.Helper()
	code, payload := h.do(method, path, token, body)
	if code != want {
		h.t.Fatalf("%s %s: got %d want %d (%v)", method, path, code, want, payload)
	}
	return payload
}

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
	h.mustDo(http.MethodPost, "/api/v1/groups", h.archToken, payload, http.StatusCreated)
	return taskID
}

func (h *harness) taskStatus(taskID string) model.TaskStatus {
	h.t.Helper()
	payload := h.mustDo(http.MethodGet, "/api/v1/tasks/"+taskID, h.execToken, nil, http.StatusOK)
	status, _ := payload["status"].(string)
	return model.TaskStatus(status)
}

func (h *harness) finishTask(_ string, taskID, sessionID string) {
	h.t.Helper()
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/claim", h.execToken, map[string]any{
		"executor":   "dsh",
		"session_id": sessionID,
	}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/submit-plan", h.execToken, map[string]any{
		"files":    []string{"README.md"},
		"commands": []string{"true"},
		"summary":  "update readme",
		"rollback": "git restore README.md",
	}, http.StatusOK)
	appr := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-plan", h.archToken, map[string]any{
		"reason": "ok",
	}, http.StatusOK)
	approvalID, _ := appr["approval_id"].(string)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/start-execution", h.execToken, map[string]any{
		"approval_id": approvalID,
	}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/submit-verify", h.execToken, map[string]any{
		"report_path": "delivery_report.md",
		"summary":     "verified",
	}, http.StatusOK)
}

func helperErrCode(body map[string]any) string {
	if errObj, ok := body["error"].(map[string]any); ok {
		if code, ok := errObj["code"].(string); ok {
			return code
		}
	}
	return ""
}
