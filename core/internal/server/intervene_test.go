package server

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

func createGroupWithTaskCount(t *testing.T, h *harness, groupID string, count int) []string {
	t.Helper()
	tasks := make([]map[string]any, 0, count)
	ids := make([]string, 0, count)
	for i := 1; i <= count; i++ {
		taskID := fmt.Sprintf("%s-T%02d", groupID, i)
		ids = append(ids, taskID)
		tasks = append(tasks, map[string]any{
			"task_id":    taskID,
			"title":      fmt.Sprintf("Task %d", i),
			"task_dir":   ".tasks/" + groupID + "/" + taskID,
			"depends_on": []string{},
		})
	}
	payload := map[string]any{
		"group_id":                 groupID,
		"repo_path":                h.repo,
		"base_commit":              h.base,
		"title":                    "Intervene Test Group",
		"default_executor":         "dsh",
		"default_model":            "test-model",
		"default_reasoning_effort": "medium",
		"tasks":                    tasks,
	}
	h.mustDo(http.MethodPost, "/api/v1/groups", testArchitectToken, payload, http.StatusCreated)
	h.mustDo(http.MethodPost, "/api/v1/groups/"+groupID+"/start", testArchitectToken, nil, http.StatusOK)
	return ids
}

func claimForIntervene(t *testing.T, h *harness, taskID, sessionID string) {
	t.Helper()
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/claim", testExecutorToken, map[string]any{
		"executor":   "dsh",
		"session_id": sessionID,
	}, http.StatusOK)
}

func branchExistsInRepo(t *testing.T, repo, branch string) bool {
	t.Helper()
	cmd := exec.Command("git", "-C", repo, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	return cmd.Run() == nil
}

func interveneErrCode(body map[string]any) string {
	if raw, ok := body["error"].(map[string]any); ok {
		if code, ok := raw["code"].(string); ok {
			return code
		}
	}
	return ""
}

func TestInterveneFiveActionsBoundariesAndDiagnosis(t *testing.T) {
	h := newHarness(t)
	ids := createGroupWithTaskCount(t, h, "G-INTV-1", 6)
	engine := h.server.Engine()
	ctx := context.Background()

	// 1) reset：保留会话归档 + 销毁脏 worktree/临时分支 + 清空指定字段。
	claimForIntervene(t, h, ids[0], "sess-reset")
	before, err := engine.GetTask(ctx, ids[0])
	if err != nil {
		t.Fatalf("get reset task: %v", err)
	}
	if strings.TrimSpace(before.WorktreePath) == "" {
		t.Fatalf("expected worktree for claimed task %s", ids[0])
	}
	if err := os.WriteFile(filepath.Join(before.WorktreePath, "dirty.txt"), []byte("dirty\n"), 0o644); err != nil {
		t.Fatalf("write dirty file: %v", err)
	}
	// 先写一点运行态脏数据，验证 reset 会清空 stalled_emitted/nudge_count/last_error。
	if _, err := h.server.store.DB().Exec(`UPDATE task_runtime_state SET nudge_count=2, stalled_emitted=1, last_error='polluted' WHERE task_id=?`, ids[0]); err != nil {
		t.Fatalf("seed runtime state: %v", err)
	}
	resetResp := h.mustDo(http.MethodPost, "/api/v1/tasks/"+ids[0]+"/intervene", testArchitectToken, map[string]any{
		"action": "reset", "reason": "context pollution", "auto_dispatch": false,
	}, http.StatusOK)
	if resetResp["status"] != "ready" {
		t.Fatalf("reset status = %v, want ready", resetResp["status"])
	}
	afterReset, _ := engine.GetTask(ctx, ids[0])
	if afterReset.Status != model.StatusReady || afterReset.SessionID != "" || afterReset.PlanRev != 0 ||
		afterReset.ApprovalID != "" || afterReset.WorktreePath != "" || afterReset.BranchName != "" {
		t.Fatalf("reset fields not cleared: %+v", afterReset)
	}
	if _, err := os.Stat(before.WorktreePath); !os.IsNotExist(err) {
		t.Fatalf("dirty worktree must be destroyed by reset, stat err=%v", err)
	}
	if branchExistsInRepo(t, h.repo, "taskhub/G-INTV-1--G-INTV-1-T01") {
		t.Fatalf("task branch must be deleted by reset")
	}
	rs, _ := engine.GetRuntimeState(ctx, ids[0])
	if rs == nil || rs.NudgeCount != 0 || rs.StalledEmitted || rs.LastError != "" || rs.SessionID != "" {
		t.Fatalf("reset must clear runtime state: %+v", rs)
	}

	// 2) resume：保留会话与 worktree。
	claimForIntervene(t, h, ids[1], "sess-resume")
	resumeBefore, _ := engine.GetTask(ctx, ids[1])
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+ids[1]+"/intervene", testArchitectToken, map[string]any{
		"action": "resume", "reason": "provider network timeout recovered",
	}, http.StatusOK)
	resumeAfter, _ := engine.GetTask(ctx, ids[1])
	if resumeAfter.SessionID != "sess-resume" || resumeAfter.WorktreePath != resumeBefore.WorktreePath || resumeAfter.Status != model.StatusPlanning {
		t.Fatalf("resume must keep session/worktree: before=%+v after=%+v", resumeBefore, resumeAfter)
	}
	if st, err := os.Stat(resumeAfter.WorktreePath); err != nil || !st.IsDir() {
		t.Fatalf("resume worktree missing: %v", err)
	}

	// 3) reassign keep_session=true：保留会话与 worktree，仅更新 provider/可选参数。
	claimForIntervene(t, h, ids[2], "sess-reassign-keep")
	keepBefore, _ := engine.GetTask(ctx, ids[2])
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+ids[2]+"/intervene", testArchitectToken, map[string]any{
		"action": "reassign", "keep_session": true, "provider": "new-provider", "model": "new-model",
		"executor": "new-executor", "reasoning_effort": "high", "reason": "switch provider only",
	}, http.StatusOK)
	keepAfter, _ := engine.GetTask(ctx, ids[2])
	if keepAfter.SessionID != "sess-reassign-keep" || keepAfter.WorktreePath != keepBefore.WorktreePath ||
		keepAfter.TargetModelProvider != "new-provider" || keepAfter.TargetModel != "new-model" ||
		keepAfter.TargetExecutor != "new-executor" || keepAfter.TargetReasoningEffort != "high" ||
		keepAfter.Status != model.StatusPlanning {
		t.Fatalf("reassign keep_session=true mismatch: %+v", keepAfter)
	}
	if _, err := os.Stat(keepAfter.WorktreePath); err != nil {
		t.Fatalf("keep_session reassign must keep worktree: %v", err)
	}

	// 4) reassign keep_session=false：归档旧会话、更新配置、销毁 worktree 并回 ready。
	claimForIntervene(t, h, ids[3], "sess-reassign-new")
	newBefore, _ := engine.GetTask(ctx, ids[3])
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+ids[3]+"/intervene", testArchitectToken, map[string]any{
		"action": "reassign", "keep_session": false, "preserve_worktree": false,
		"provider": "p2", "model": "m2", "executor": "e2", "reasoning_effort": "high",
		"auto_dispatch": false, "reason": "switch model",
	}, http.StatusOK)
	newAfter, _ := engine.GetTask(ctx, ids[3])
	if newAfter.Status != model.StatusReady || newAfter.SessionID != "" || newAfter.WorktreePath != "" ||
		newAfter.BranchName != "" || newAfter.TargetModelProvider != "p2" || newAfter.TargetModel != "m2" ||
		newAfter.TargetExecutor != "e2" || newAfter.TargetReasoningEffort != "high" {
		t.Fatalf("reassign keep_session=false mismatch: %+v", newAfter)
	}
	if _, err := os.Stat(newBefore.WorktreePath); !os.IsNotExist(err) {
		t.Fatalf("reassign keep_session=false must destroy worktree, err=%v", err)
	}
	if branchExistsInRepo(t, h.repo, "taskhub/G-INTV-1--G-INTV-1-T04") {
		t.Fatalf("reassign keep_session=false must delete task branch")
	}

	// reset-session 快捷别名等价 action=reset。
	claimForIntervene(t, h, ids[3], "sess-alias")
	aliasResp := h.mustDo(http.MethodPost, "/api/v1/tasks/"+ids[3]+"/reset-session", testArchitectToken, map[string]any{
		"reason": "alias reset", "auto_dispatch": false,
	}, http.StatusOK)
	if aliasResp["action"] != "reset" || aliasResp["status"] != "ready" {
		t.Fatalf("reset-session alias mismatch: %v", aliasResp)
	}

	// 5) hard_block：强停但保留 worktree 现场与 session，置 manual_hold + escalated。
	claimForIntervene(t, h, ids[4], "sess-hard")
	hardBefore, _ := engine.GetTask(ctx, ids[4])
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+ids[4]+"/intervene", testArchitectToken, map[string]any{
		"action": "hard_block", "reason": "system hard constraint",
	}, http.StatusOK)
	hardAfter, _ := engine.GetTask(ctx, ids[4])
	if hardAfter.Status != model.StatusEscalated || !hardAfter.ManualHold ||
		hardAfter.WorktreePath != hardBefore.WorktreePath || hardAfter.SessionID != "sess-hard" {
		t.Fatalf("hard_block mismatch: %+v", hardAfter)
	}
	if _, err := os.Stat(hardAfter.WorktreePath); err != nil {
		t.Fatalf("hard_block must preserve worktree: %v", err)
	}

	// 6) cancel：销毁 worktree、清空会话、置 cancelled。
	claimForIntervene(t, h, ids[5], "sess-cancel")
	cancelBefore, _ := engine.GetTask(ctx, ids[5])
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+ids[5]+"/intervene", testArchitectToken, map[string]any{
		"action": "cancel", "reason": "manual terminate",
	}, http.StatusOK)
	cancelAfter, _ := engine.GetTask(ctx, ids[5])
	if cancelAfter.Status != model.StatusCancelled || cancelAfter.SessionID != "" || cancelAfter.WorktreePath != "" {
		t.Fatalf("cancel mismatch: %+v", cancelAfter)
	}
	if _, err := os.Stat(cancelBefore.WorktreePath); !os.IsNotExist(err) {
		t.Fatalf("cancel must destroy worktree, err=%v", err)
	}

	// 终态任务拒绝介入：cancelled → 409 task_terminal_cannot_intervene。
	code, body := h.do(http.MethodPost, "/api/v1/tasks/"+ids[5]+"/intervene", testArchitectToken, map[string]any{
		"action": "resume", "reason": "should fail",
	})
	if code != http.StatusConflict || interveneErrCode(body) != "task_terminal_cannot_intervene" {
		t.Fatalf("cancelled task intervene = %d %v, want 409 task_terminal_cannot_intervene", code, body)
	}
	// done 终态同样 409。
	if _, err := h.server.store.DB().Exec(`UPDATE tasks SET status='done' WHERE task_id=?`, ids[1]); err != nil {
		t.Fatalf("mark done: %v", err)
	}
	code, body = h.do(http.MethodPost, "/api/v1/tasks/"+ids[1]+"/intervene", testArchitectToken, map[string]any{
		"action": "reset", "reason": "should fail",
	})
	if code != http.StatusConflict || interveneErrCode(body) != "task_terminal_cannot_intervene" {
		t.Fatalf("done task intervene = %d %v, want 409 task_terminal_cannot_intervene", code, body)
	}

	// 执行器越权：intervene 与 reset-session 均 403。
	for _, path := range []string{"/api/v1/tasks/" + ids[0] + "/intervene", "/api/v1/tasks/" + ids[0] + "/reset-session"} {
		code, body = h.do(http.MethodPost, path, testExecutorToken, map[string]any{"action": "resume"})
		if code != http.StatusForbidden {
			t.Fatalf("executor POST %s = %d %v, want 403", path, code, body)
		}
	}

	// 故障诊断推荐逻辑：repetition → reset；quota → reassign；network → resume。
	ctx2 := context.Background()
	if _, err := engine.UpdateRuntimeState(ctx2, ids[4], "sess-hard", model.RuntimeError, "", "", "repetition loop detected: context pollution"); err != nil {
		t.Fatalf("update runtime repetition: %v", err)
	}
	detail := h.mustDo(http.MethodGet, "/api/v1/tasks/"+ids[4]+"/detail", testArchitectToken, nil, http.StatusOK)
	diag, _ := detail["diagnosis"].(map[string]any)
	if diag == nil || diag["recommended_action"] != "reset" || diag["category"] != "context_pollution" {
		t.Fatalf("repetition diagnosis mismatch: %v", detail["diagnosis"])
	}
	if _, err := engine.UpdateRuntimeState(ctx2, ids[2], "sess-reassign-keep", model.RuntimeError, "", "", "insufficient balance: quota exceeded"); err != nil {
		t.Fatalf("update runtime quota: %v", err)
	}
	detail = h.mustDo(http.MethodGet, "/api/v1/tasks/"+ids[2]+"/detail", testArchitectToken, nil, http.StatusOK)
	diag, _ = detail["diagnosis"].(map[string]any)
	if diag == nil || diag["recommended_action"] != "reassign" || diag["category"] != "quota" {
		t.Fatalf("quota diagnosis mismatch: %v", detail["diagnosis"])
	}
	if _, err := engine.UpdateRuntimeState(ctx2, ids[2], "sess-reassign-keep", model.RuntimeError, "", "", "502 bad gateway timeout"); err != nil {
		t.Fatalf("update runtime network: %v", err)
	}
	detail = h.mustDo(http.MethodGet, "/api/v1/tasks/"+ids[2]+"/detail", testArchitectToken, nil, http.StatusOK)
	diag, _ = detail["diagnosis"].(map[string]any)
	if diag == nil || diag["recommended_action"] != "resume" || diag["category"] != "network_provider" {
		t.Fatalf("network diagnosis mismatch: %v", detail["diagnosis"])
	}
}

func TestInterveneAuthAdminSessionUICookieAndNodeToken(t *testing.T) {
	h := newHarness(t)
	ids := createGroupWithTaskCount(t, h, "G-INTV-AUTH", 2)
	path := "/api/v1/tasks/" + ids[0] + "/intervene"
	body := map[string]any{"action": "resume", "reason": "auth matrix"}

	// Admin Session：无 CSRF 拒绝，带 CSRF 放行。
	cookie, csrf := clusterLoginAdmin(t, h, testClusterAdminKey)
	code, resp := clusterRequest(t, h, http.MethodPost, path, map[string]string{"Cookie": cookie}, body)
	if code != http.StatusForbidden || interveneErrCode(resp) != "csrf_invalid" {
		t.Fatalf("admin session without csrf = %d %v, want 403 csrf_invalid", code, resp)
	}
	code, resp = clusterRequest(t, h, http.MethodPost, path, map[string]string{
		"Cookie": cookie, csrfHeader: csrf,
	}, body)
	if code != http.StatusOK {
		t.Fatalf("admin session with csrf = %d %v, want 200", code, resp)
	}

	// 看板 UI Cookie（guardWithUICookie 同款）放行。
	indexResp, err := h.http.Client().Get(h.http.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	uiCookie := ""
	for _, c := range indexResp.Cookies() {
		if c.Name == uiSessionCookie {
			uiCookie = c.Name + "=" + c.Value
		}
	}
	_ = indexResp.Body.Close()
	if uiCookie == "" {
		t.Fatalf("GET / did not issue %s cookie", uiSessionCookie)
	}
	code, resp = clusterRequest(t, h, http.MethodPost, path, map[string]string{"Cookie": uiCookie}, body)
	if code != http.StatusOK {
		t.Fatalf("ui cookie = %d %v, want 200", code, resp)
	}

	// 架构师 Node Token 放行；执行器 Node Token 403。
	createNode := func(nodeID, role, agentID string) string {
		code, hello := clusterRequest(t, h, http.MethodPost, "/api/v1/nodes/hello", nil, map[string]any{
			"node_id":           nodeID,
			"role":              role,
			"agent_id":          agentID,
			"host_app":          "dsh",
			"hostname":          "host-" + nodeID,
			"agent_cli_version": "1.0.0",
			"git_version":       "2.40.0",
			"capabilities":      []string{"git", "preflight"},
		})
		if code != http.StatusOK {
			t.Fatalf("node hello %s: %d %v", role, code, hello)
		}
		code, approved := clusterRequest(t, h, http.MethodPost, "/api/v1/auth/nodes/"+nodeID+"/approve",
			map[string]string{"Authorization": "Bearer " + testArchitectToken}, map[string]any{})
		if code != http.StatusOK {
			t.Fatalf("node approve %s: %d %v", role, code, approved)
		}
		token, _ := approved["node_token"].(string)
		if !strings.HasPrefix(token, "thn_") {
			t.Fatalf("approve %s returned invalid node token: %v", role, approved)
		}
		return token
	}
	architectNodeToken := createNode("node-arch-intv", "architect", "arch-agent-intv")
	code, resp = clusterRequest(t, h, http.MethodPost, path, map[string]string{
		"Authorization": "Bearer " + architectNodeToken,
	}, body)
	if code != http.StatusOK {
		t.Fatalf("architect node token = %d %v, want 200", code, resp)
	}
	executorNodeToken := createNode("node-exec-intv", "executor", "exec-agent-intv")
	code, resp = clusterRequest(t, h, http.MethodPost, path, map[string]string{
		"Authorization": "Bearer " + executorNodeToken,
	}, body)
	if code != http.StatusForbidden {
		t.Fatalf("executor node token = %d %v, want 403", code, resp)
	}
}
