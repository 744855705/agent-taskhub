package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/mgit"
)

const testClusterAdminKey = "cluster-test-admin-key"

// clusterRequest 发起一次可自定义请求头的 HTTP 请求，返回状态码与解析后的 JSON。
func clusterRequest(t *testing.T, h *harness, method, path string, headers map[string]string, body any) (int, map[string]any) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("encode request body: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, h.http.URL+path, reader)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read %s %s: %v", method, path, err)
	}
	parsed := map[string]any{}
	if len(bytes.TrimSpace(raw)) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return resp.StatusCode, parsed
}

// clusterLoginAdmin 初始化 Admin Key 并登录，返回 Cookie 与 CSRF Token。
func clusterLoginAdmin(t *testing.T, h *harness, adminKey string) (string, string) {
	t.Helper()
	if _, err := h.server.authSvc.InitAdminKey(context.Background(), adminKey); err != nil {
		t.Fatalf("init admin key: %v", err)
	}
	raw, err := json.Marshal(map[string]any{"admin_key": adminKey})
	if err != nil {
		t.Fatalf("encode login: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, h.http.URL+"/api/v1/auth/login", bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("build login request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := h.http.Client().Do(req)
	if err != nil {
		t.Fatalf("login request: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	payload := map[string]any{}
	_ = json.NewDecoder(resp.Body).Decode(&payload)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("admin login: got %d (%v)", resp.StatusCode, payload)
	}
	cookie := ""
	for _, c := range resp.Cookies() {
		if c.Name == adminSessionCookie {
			cookie = c.Name + "=" + c.Value
		}
	}
	if cookie == "" {
		t.Fatalf("admin login did not set %s cookie", adminSessionCookie)
	}
	csrf, _ := payload["csrf_token"].(string)
	if csrf == "" {
		t.Fatalf("admin login returned no csrf_token: %v", payload)
	}
	return cookie, csrf
}

type clusterSSEEvent struct {
	name string
	data string
}

// openClusterSSE 订阅一条 SSE 流并把事件交给通道。
func openClusterSSE(t *testing.T, h *harness, path string) (<-chan clusterSSEEvent, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, h.http.URL+path, nil)
	if err != nil {
		cancel()
		t.Fatalf("build SSE request: %v", err)
	}
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		cancel()
		t.Fatalf("open SSE %s: %v", path, err)
	}
	if resp.StatusCode != http.StatusOK {
		_ = resp.Body.Close()
		cancel()
		t.Fatalf("SSE %s returned %d", path, resp.StatusCode)
	}
	events := make(chan clusterSSEEvent, 16)
	go func() {
		defer close(events)
		defer func() { _ = resp.Body.Close() }()
		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		eventName := ""
		for scanner.Scan() {
			line := strings.TrimRight(scanner.Text(), "\r")
			switch {
			case strings.HasPrefix(line, "event:"):
				eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				select {
				case events <- clusterSSEEvent{name: eventName, data: data}:
				default:
				}
				eventName = ""
			}
		}
	}()
	t.Cleanup(cancel)
	return events, cancel
}

func waitClusterSSE(t *testing.T, events <-chan clusterSSEEvent, want string) clusterSSEEvent {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				t.Fatalf("SSE stream closed before event %q", want)
			}
			if ev.name == want {
				return ev
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE event %q", want)
		}
	}
}

// setupClusterHookHelper 让 Managed Git 裸仓的 pre-receive shim 调用本测试二进制的
// Go hook 子进程（生产环境由 taskhub git hook pre-receive 承担同一逻辑）。
func setupClusterHookHelper(t *testing.T, h *harness) {
	t.Helper()
	binary := os.Args[0]
	quoted := "'" + strings.ReplaceAll(binary, "'", `'\''`) + "'"
	script := filepath.Join(t.TempDir(), "pre-receive-helper.sh")
	content := "#!/bin/sh\nTASKHUB_TEST_PRE_RECEIVE_HELPER=1 exec " + quoted + " -test.run='^TestPreReceiveHookSubprocess$'\n"
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write hook helper script: %v", err)
	}
	if err := h.server.mgitStore.SetHookCommand(script); err != nil {
		t.Fatalf("set hook command: %v", err)
	}
}

// TestPreReceiveHookSubprocess 是测试用 hook 子进程入口；正常测试轮直接返回。
func TestPreReceiveHookSubprocess(t *testing.T) {
	if os.Getenv("TASKHUB_TEST_PRE_RECEIVE_HELPER") != "1" {
		return
	}
	if err := RunPreReceiveHook(context.Background(), PreReceiveHookOptions{Stdin: os.Stdin}); err != nil {
		fmt.Fprintf(os.Stderr, "pre-receive: %v\n", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// createExecutorNode 注册并授权一个 executor 节点，返回明文 Node Token。
func createExecutorNode(t *testing.T, h *harness, nodeID, agentID string) string {
	t.Helper()
	code, body := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/hello", nil, map[string]any{
		"node_id":           nodeID,
		"role":              "executor",
		"agent_id":          agentID,
		"host_app":          "dsh",
		"hostname":          "host-" + nodeID,
		"agent_cli_version": "1.0.0",
		"git_version":       "2.40.0",
		"capabilities":      []string{"git", "preflight"},
	})
	if code != http.StatusOK {
		t.Fatalf("node hello: got %d (%v)", code, body)
	}
	code, approved := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/"+nodeID+"/approve",
		map[string]string{"Authorization": "Bearer " + testArchitectToken}, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("node approve: got %d (%v)", code, approved)
	}
	token, _ := approved["node_token"].(string)
	if !strings.HasPrefix(token, "thn_") {
		t.Fatalf("approve returned invalid node token: %v", approved)
	}
	return token
}

// runGitRaw 执行 git 并返回联合输出与错误，供预期失败的断言使用。
func runGitRaw(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func gitPushHTTP(dir, url, refspec string, configs ...string) (string, error) {
	args := make([]string, 0, len(configs)*2+3)
	for _, cfg := range configs {
		args = append(args, "-c", cfg)
	}
	args = append(args, "push", url, refspec)
	return runGitRaw(dir, args...)
}

// TestClusterAdminLoginSessionAndCSRF 覆盖管理员登录/CSRF/登出与角色隔离。
func TestClusterAdminLoginSessionAndCSRF(t *testing.T) {
	h := newHarness(t)
	if _, err := h.server.authSvc.InitAdminKey(context.Background(), testClusterAdminKey); err != nil {
		t.Fatalf("init admin key: %v", err)
	}
	code, body := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/login", nil, map[string]any{"admin_key": "wrong-key"})
	if code != http.StatusUnauthorized {
		t.Fatalf("wrong admin key: got %d want 401 (%v)", code, body)
	}
	cookie, csrf := clusterLoginAdmin(t, h, testClusterAdminKey)
	code, me := clusterRequest(t, h, http.MethodGet, "/api/v1/auth/me", map[string]string{"Cookie": cookie}, nil)
	if code != http.StatusOK || me["admin_id"] != "admin" || me["csrf_token"] != csrf {
		t.Fatalf("auth/me: got %d (%v)", code, me)
	}
	// 写接口缺少 CSRF 必须 403。
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/node-missing/revoke",
		map[string]string{"Cookie": cookie}, map[string]any{})
	if code != http.StatusForbidden || helperErrCode(body) != "csrf_invalid" {
		t.Fatalf("missing csrf: got %d (%v)", code, body)
	}
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/node-missing/revoke",
		map[string]string{"Cookie": cookie, csrfHeader: csrf}, map[string]any{})
	if code != http.StatusNotFound {
		t.Fatalf("revoke missing node with csrf: got %d (%v)", code, body)
	}
	// 执行器静态 Token 不得进入管理员端点。
	code, _ = clusterRequest(t, h, http.MethodGet, "/api/v1/auth/nodes",
		map[string]string{"Authorization": "Bearer " + testExecutorToken}, nil)
	if code != http.StatusForbidden {
		t.Fatalf("executor token on admin endpoint: got %d want 403", code)
	}
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/auth/logout",
		map[string]string{"Cookie": cookie}, map[string]any{})
	if code != http.StatusForbidden || helperErrCode(body) != "csrf_invalid" {
		t.Fatalf("logout without csrf: got %d (%v)", code, body)
	}
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/auth/logout",
		map[string]string{"Cookie": cookie, csrfHeader: csrf}, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("logout: got %d (%v)", code, body)
	}
	code, _ = clusterRequest(t, h, http.MethodGet, "/api/v1/auth/me", map[string]string{"Cookie": cookie}, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("auth/me after logout: got %d want 401", code)
	}
}

// TestClusterNodeChannelAChannelBPairingAndRevoke 覆盖通道 A 一键授权推送、通道 B
// 配对码兑换、轮换/吊销后旧 Token 立即 401 与节点筛选。
func TestClusterNodeChannelAChannelBPairingAndRevoke(t *testing.T) {
	h := newHarness(t)
	code, hello := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/hello", nil, map[string]any{
		"node_id":           "node-a",
		"role":              "executor",
		"agent_id":          "agent-a",
		"host_app":          "dsh",
		"hostname":          "host-a",
		"agent_cli_version": "1.0.0",
		"git_version":       "2.40.0",
		"capabilities":      []string{"git", "preflight"},
	})
	if code != http.StatusOK {
		t.Fatalf("node hello: got %d (%v)", code, hello)
	}
	pendingToken, _ := hello["pending_token"].(string)
	if !strings.HasPrefix(pendingToken, "thw_") {
		t.Fatalf("hello returned invalid pending_token: %v", hello)
	}
	if hello["status"] != "pending" {
		t.Fatalf("new node status = %v, want pending", hello["status"])
	}

	events, cancel := openClusterSSE(t, h, "/api/v1/nodes/pending/stream?pending_token="+pendingToken)
	waitClusterSSE(t, events, "pending")

	cookie, csrf := clusterLoginAdmin(t, h, testClusterAdminKey)
	code, approved := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/node-a/approve",
		map[string]string{"Cookie": cookie, csrfHeader: csrf}, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("approve node: got %d (%v)", code, approved)
	}
	token1, _ := approved["node_token"].(string)
	if !strings.HasPrefix(token1, "thn_") {
		t.Fatalf("approve returned invalid token: %v", approved)
	}
	if pushed, _ := approved["pushed"].(bool); !pushed {
		t.Fatalf("approve did not report channel-A push delivery: %v", approved)
	}
	authorized := waitClusterSSE(t, events, "node_authorized")
	pushedPayload := map[string]any{}
	if err := json.Unmarshal([]byte(authorized.data), &pushedPayload); err != nil {
		t.Fatalf("decode node_authorized payload: %v (%q)", err, authorized.data)
	}
	if pushedPayload["node_token"] != token1 || pushedPayload["node_id"] != "node-a" {
		t.Fatalf("channel-A payload mismatch: %v", pushedPayload)
	}
	cancel()

	code, confirmed := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/node-a/confirm",
		map[string]string{"Authorization": "Bearer " + token1}, map[string]any{})
	if code != http.StatusOK || confirmed["confirmed"] != true {
		t.Fatalf("confirm with node token: got %d (%v)", code, confirmed)
	}

	code, pairing := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/node-a/pairing-code",
		map[string]string{"Cookie": cookie, csrfHeader: csrf}, map[string]any{"role": "executor"})
	if code != http.StatusOK {
		t.Fatalf("pairing-code: got %d (%v)", code, pairing)
	}
	pairingCode, _ := pairing["pairing_code"].(string)
	if !strings.HasPrefix(pairingCode, "thp_") {
		t.Fatalf("invalid pairing code: %v", pairing)
	}
	code, exchanged := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/exchange", nil, map[string]any{
		"pairing_code": pairingCode,
		"node_id":      "node-a",
	})
	if code != http.StatusOK {
		t.Fatalf("pairing-code exchange: got %d (%v)", code, exchanged)
	}
	token2, _ := exchanged["node_token"].(string)
	if !strings.HasPrefix(token2, "thn_") {
		t.Fatalf("exchange returned invalid token: %v", exchanged)
	}
	// 配对码只能消费一次。
	code, replay := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/exchange", nil, map[string]any{
		"pairing_code": pairingCode,
		"node_id":      "node-a",
	})
	if code != http.StatusUnauthorized {
		t.Fatalf("pairing code replay: got %d want 401 (%v)", code, replay)
	}
	// 通道 B 兑换会吊销旧凭证。
	code, _ = clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/node-a/confirm",
		map[string]string{"Authorization": "Bearer " + token1}, map[string]any{})
	if code != http.StatusUnauthorized {
		t.Fatalf("old node token after exchange: got %d want 401", code)
	}

	// 节点筛选。
	code, list := clusterRequest(t, h, http.MethodGet, "/api/v1/auth/nodes?status=authorized&role=executor&online=true&q=host-a",
		map[string]string{"Cookie": cookie}, nil)
	if code != http.StatusOK {
		t.Fatalf("list nodes: got %d (%v)", code, list)
	}
	if count, _ := list["count"].(float64); count < 1 {
		t.Fatalf("filtered node list should contain node-a: %v", list)
	}

	// 轮换后旧 Token 立即失效。
	code, rotated := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/node-a/rotate",
		map[string]string{"Cookie": cookie, csrfHeader: csrf}, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("rotate node: got %d (%v)", code, rotated)
	}
	token3, _ := rotated["node_token"].(string)
	code, _ = clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/node-a/confirm",
		map[string]string{"Authorization": "Bearer " + token2}, map[string]any{})
	if code != http.StatusUnauthorized {
		t.Fatalf("old token after rotate: got %d want 401", code)
	}
	code, _ = clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/node-a/confirm",
		map[string]string{"Authorization": "Bearer " + token3}, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("rotated token confirm: got %d want 200", code)
	}

	// 吊销后 Node Token 立即 401。
	code, revoked := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/node-a/revoke",
		map[string]string{"Cookie": cookie, csrfHeader: csrf}, map[string]any{})
	if code != http.StatusOK {
		t.Fatalf("revoke node: got %d (%v)", code, revoked)
	}
	code, _ = clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/node-a/confirm",
		map[string]string{"Authorization": "Bearer " + token3}, map[string]any{})
	if code != http.StatusUnauthorized {
		t.Fatalf("revoked token confirm: got %d want 401", code)
	}
}

// TestClusterWorkspacePreflight 覆盖工作区预检落库、K1 驳回与 K3 通过。
func TestClusterWorkspacePreflight(t *testing.T) {
	h := newHarness(t)
	nodeToken := createExecutorNode(t, h, "node-preflight", "agent-preflight")
	code, body := clusterRequest(t, h, http.MethodPost, "/api/v1/workspaces/preflight",
		map[string]string{"Authorization": "Bearer " + nodeToken}, map[string]any{
			"folder_name":       "demo",
			"folder_exists":     false,
			"expected_folder":   "demo",
			"is_git_repo":       true,
			"agent_cli_version": "1.0.0",
			"git_version":       "2.40.0",
		})
	if code != http.StatusOK {
		t.Fatalf("preflight: got %d (%v)", code, body)
	}
	if ok, _ := body["ok"].(bool); ok {
		t.Fatalf("missing folder must fail K1: %v", body)
	}
	preflight, _ := body["preflight"].(map[string]any)
	if preflight["code"] != mgit.CodeWorkspaceFolderMissing {
		t.Fatalf("preflight code = %v, want %s", preflight["code"], mgit.CodeWorkspaceFolderMissing)
	}
	code, body = clusterRequest(t, h, http.MethodPost, "/api/v1/workspaces/preflight",
		map[string]string{"Authorization": "Bearer " + nodeToken}, map[string]any{
			"workspace_id":                        "ws-1",
			"folder_name":                         "demo",
			"folder_exists":                       true,
			"expected_folder":                     "demo",
			"is_git_repo":                         true,
			"repo_fingerprint":                    "fp-1",
			"expected_fingerprint":                "fp-1",
			"agent_cli_version":                   "1.0.0",
			"git_version":                         "2.40.0",
			"phase":                               "k3",
			"task_id":                             "G1-T01",
			"group_id":                            "G1",
			"task_base_commit":                    "aaa",
			"head_commit":                         "bbb",
			"current_group_base_tip":              "ccc",
			"task_base_is_ancestor_of_head":       true,
			"task_base_is_ancestor_of_group_base": true,
			"expected_task_id":                    "G1-T01",
		})
	if code != http.StatusOK {
		t.Fatalf("preflight k3: got %d (%v)", code, body)
	}
	if ok, _ := body["ok"].(bool); !ok {
		t.Fatalf("K3 with valid lineage must pass: %v", body)
	}
	workspace, _ := body["workspace"].(map[string]any)
	if workspace["node_id"] != "node-preflight" || workspace["workspace_id"] != "ws-1" {
		t.Fatalf("workspace snapshot not persisted as expected: %v", workspace)
	}
}

// TestClusterSmartHTTPPushAndHookPolicy 覆盖 Smart HTTP 推送成功、base 无授权被
// Go hook 拒绝、越界任务分支被拒绝与匿名访问 401。
func TestClusterSmartHTTPPushAndHookPolicy(t *testing.T) {
	h := newHarness(t)
	setupClusterHookHelper(t, h)
	nodeToken := createExecutorNode(t, h, "node-push", "dsh")

	taskID := h.createGroup("G080")
	h.mustDo(http.MethodPost, "/api/v1/groups/G080/start", testArchitectToken, nil, http.StatusOK)
	h.finishTask("G080", taskID, "sess-push")

	work := t.TempDir()
	runGit(t, work, "init", "-b", "main")
	runGit(t, work, "config", "user.name", "TaskHub Test")
	runGit(t, work, "config", "user.email", "test@taskhub.local")
	if err := os.WriteFile(filepath.Join(work, "push.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write push file: %v", err)
	}
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "-m", "push commit")
	headSHA := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	gitURL := h.http.URL + "/git/G080.git"
	authConfig := "http.extraHeader=Authorization: Bearer " + nodeToken

	// 注释：匿名访问必须 401。
	anonResp, err := http.Get(gitURL + "/info/refs?service=git-upload-pack")
	if err != nil {
		t.Fatalf("anonymous git request: %v", err)
	}
	_ = anonResp.Body.Close()
	if anonResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous smart http: got %d want 401", anonResp.StatusCode)
	}

	// 合法任务分支推送成功。
	out, err := gitPushHTTP(work, gitURL, "HEAD:refs/heads/taskhub/G080/task/G080-T01", authConfig)
	if err != nil {
		t.Fatalf("push task branch failed: %v\n%s", err, out)
	}
	tip, err := h.server.mgitStore.BranchTip(context.Background(), "G080", "refs/heads/taskhub/G080/task/G080-T01")
	if err != nil || tip != headSHA {
		t.Fatalf("task branch tip = %q err=%v, want %q", tip, err, headSHA)
	}

	// base 无 merge_grant 必须被 hook 拒绝。
	out, err = gitPushHTTP(work, gitURL, "HEAD:refs/heads/taskhub/G080/base", authConfig)
	if err == nil {
		t.Fatalf("base push without grant unexpectedly succeeded:\n%s", out)
	}
	if !strings.Contains(out, "merge grant") {
		t.Fatalf("expected merge grant rejection, got:\n%s", out)
	}

	// 写入他人任务分支必须被拒绝。
	out, err = gitPushHTTP(work, gitURL, "HEAD:refs/heads/taskhub/G080/task/G080-T02", authConfig)
	if err == nil {
		t.Fatalf("cross-task push unexpectedly succeeded:\n%s", out)
	}
	if !strings.Contains(out, "binding mismatch") {
		t.Fatalf("expected binding mismatch rejection, got:\n%s", out)
	}
}

// TestClusterMergeTaskContextReportAndDeleteBranch 覆盖合并任务创建、上下文拉取、
// 持 grant 推送 base（hook 消费授权）、回报合并血缘校验、任务完成与删除留档分支。
func TestClusterMergeTaskContextReportAndDeleteBranch(t *testing.T) {
	h := newHarness(t)
	setupClusterHookHelper(t, h)
	nodeToken := createExecutorNode(t, h, "node-merge", "dsh")

	taskID := h.createGroup("G090")
	h.mustDo(http.MethodPost, "/api/v1/groups/G090/start", testArchitectToken, nil, http.StatusOK)
	h.finishTask("G090", taskID, "sess-merge")

	// 造一个真实合并提交，并把 base/任务分支预置到托管裸仓（--no-verify 仅用于测试夹具）。
	work := t.TempDir()
	runGit(t, work, "init", "-b", "main")
	runGit(t, work, "config", "user.name", "TaskHub Test")
	runGit(t, work, "config", "user.email", "test@taskhub.local")
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "-m", "base commit")
	c1 := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))
	runGit(t, work, "checkout", "-b", "task-branch")
	if err := os.WriteFile(filepath.Join(work, "b.txt"), []byte("b\n"), 0o644); err != nil {
		t.Fatalf("write b.txt: %v", err)
	}
	runGit(t, work, "add", "-A")
	runGit(t, work, "commit", "-m", "task commit")
	runGit(t, work, "checkout", "main")
	runGit(t, work, "checkout", "-b", "base-branch", c1)
	runGit(t, work, "merge", "--no-ff", "task-branch", "-m", "merge task into base")
	mergeCommit := strings.TrimSpace(runGit(t, work, "rev-parse", "HEAD"))

	bareDir, err := h.server.mgitStore.EnsureRepo(context.Background(), "G090")
	if err != nil {
		t.Fatalf("ensure managed repo: %v", err)
	}
	// 直接向裸仓 fetch 注入夹具 ref，绕过 hook（只用于准备 base/任务分支历史）。
	runGit(t, bareDir, "fetch", work, "main:refs/heads/taskhub/G090/base")
	runGit(t, bareDir, "fetch", work, "task-branch:refs/heads/taskhub/G090/task/"+taskID)

	code, created := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/G090/git/merge",
		map[string]string{"Authorization": "Bearer " + testArchitectToken}, map[string]any{
			"task_id":             taskID,
			"requirement_summary": "add b.txt to the repository",
			"change_summary":      "adds b.txt",
		})
	if code != http.StatusAccepted {
		t.Fatalf("create merge task: got %d (%v)", code, created)
	}
	mergeTaskID, _ := created["merge_task_id"].(string)
	if !strings.HasPrefix(mergeTaskID, "mt_") {
		t.Fatalf("invalid merge_task_id: %v", created)
	}
	// 同组互斥锁：活跃合并任务存在时再次创建必须 409。
	code, secondCreate := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/G090/git/merge",
		map[string]string{"Authorization": "Bearer " + testArchitectToken}, map[string]any{"task_id": taskID})
	if code != http.StatusConflict {
		t.Fatalf("second active merge task: got %d want 409 (%v)", code, secondCreate)
	}

	code, ctxBody := clusterRequest(t, h, http.MethodGet, "/api/v1/merge-tasks/"+mergeTaskID+"/context",
		map[string]string{"Authorization": "Bearer " + nodeToken}, nil)
	if code != http.StatusOK {
		t.Fatalf("merge context: got %d (%v)", code, ctxBody)
	}
	grant, _ := ctxBody["merge_grant"].(string)
	if !strings.HasPrefix(grant, "thg_") {
		t.Fatalf("context returned invalid merge_grant: %v", ctxBody)
	}
	if ctxBody["target_base_branch"] != "refs/heads/taskhub/G090/base" ||
		ctxBody["source_task_branch"] != "refs/heads/taskhub/G090/task/"+taskID {
		t.Fatalf("merge context refs mismatch: %v", ctxBody)
	}
	if ctxBody["requirement_summary"] != "add b.txt to the repository" {
		t.Fatalf("merge context requirement lost: %v", ctxBody)
	}

	// 持一次性 grant 推送 base：hook 校验并消费授权，状态推进到 pushing。
	gitURL := h.http.URL + "/git/G090.git"
	out, err := gitPushHTTP(work, gitURL, mergeCommit+":refs/heads/taskhub/G090/base",
		"http.extraHeader=Authorization: Bearer "+nodeToken,
		"http.extraHeader="+mergeGrantHeader+": "+grant,
		"http.extraHeader="+mergeTaskHeader+": "+mergeTaskID)
	if err != nil {
		t.Fatalf("merge base push failed: %v\n%s", err, out)
	}
	if tip, tipErr := h.server.mgitStore.BranchTip(context.Background(), "G090", "refs/heads/taskhub/G090/base"); tipErr != nil || tip != mergeCommit {
		t.Fatalf("base tip after merge push = %q err=%v, want %q", tip, tipErr, mergeCommit)
	}

	code, reported := clusterRequest(t, h, http.MethodPost, "/api/v1/merge-tasks/"+mergeTaskID+"/report",
		map[string]string{"Authorization": "Bearer " + nodeToken}, map[string]any{
			"status":       "merged",
			"merge_commit": mergeCommit,
			"merge_grant":  grant,
		})
	if code != http.StatusOK {
		t.Fatalf("merge report: got %d (%v)", code, reported)
	}
	if reported["status"] != "merged" || reported["task_status"] != "done" {
		t.Fatalf("merge report did not complete task: %v", reported)
	}
	if h.taskStatus(taskID) != "done" {
		t.Fatalf("task status = %s, want done", h.taskStatus(taskID))
	}
	mergeTask, err := h.server.store.GetMergeTask(context.Background(), mergeTaskID)
	if err != nil || mergeTask.Status != "merged" || mergeTask.MergeCommit != mergeCommit {
		t.Fatalf("merge task row = %+v err=%v", mergeTask, err)
	}
	// 重复回报必须被拒绝。
	code, _ = clusterRequest(t, h, http.MethodPost, "/api/v1/merge-tasks/"+mergeTaskID+"/report",
		map[string]string{"Authorization": "Bearer " + nodeToken}, map[string]any{
			"status":       "merged",
			"merge_commit": mergeCommit,
			"merge_grant":  grant,
		})
	if code != http.StatusConflict {
		t.Fatalf("duplicate merge report: got %d want 409", code)
	}

	// 坏样本：血缘不可验证的 merge_commit 必须被驳回并把合并任务记为 failed。
	code, badCreated := clusterRequest(t, h, http.MethodPost, "/api/v1/groups/G090/git/merge",
		map[string]string{"Authorization": "Bearer " + testArchitectToken}, map[string]any{"task_id": taskID})
	if code != http.StatusAccepted {
		t.Fatalf("create second merge task: got %d (%v)", code, badCreated)
	}
	badMergeID, _ := badCreated["merge_task_id"].(string)
	code, badCtx := clusterRequest(t, h, http.MethodGet, "/api/v1/merge-tasks/"+badMergeID+"/context",
		map[string]string{"Authorization": "Bearer " + nodeToken}, nil)
	if code != http.StatusOK {
		t.Fatalf("bad merge context: got %d (%v)", code, badCtx)
	}
	badGrant, _ := badCtx["merge_grant"].(string)
	code, badReport := clusterRequest(t, h, http.MethodPost, "/api/v1/merge-tasks/"+badMergeID+"/report",
		map[string]string{"Authorization": "Bearer " + nodeToken}, map[string]any{
			"status":       "merged",
			"merge_commit": "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
			"merge_grant":  badGrant,
		})
	if code != http.StatusConflict {
		t.Fatalf("invalid lineage report: got %d want 409 (%v)", code, badReport)
	}
	if helperErrCode(badReport) != "merge_lineage_invalid" {
		t.Fatalf("invalid lineage code = %v", badReport)
	}
	badTask, _ := h.server.store.GetMergeTask(context.Background(), badMergeID)
	if badTask.Status != "failed" {
		t.Fatalf("invalid lineage merge task status = %q, want failed", badTask.Status)
	}

	// 删除留档任务分支 ref。
	code, deleted := clusterRequest(t, h, http.MethodDelete, "/api/v1/groups/G090/git/branches/"+taskID,
		map[string]string{"Authorization": "Bearer " + testArchitectToken}, nil)
	if code != http.StatusOK || deleted["deleted"] != true {
		t.Fatalf("delete archived branch: got %d (%v)", code, deleted)
	}
	if _, err := h.server.mgitStore.ResolveRef(context.Background(), "G090", "refs/heads/taskhub/G090/task/"+taskID); !errors.Is(err, mgit.ErrRefNotFound) {
		t.Fatalf("task branch should be gone, ResolveRef err=%v", err)
	}
}
