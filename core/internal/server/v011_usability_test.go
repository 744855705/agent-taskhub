package server

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// readyScopeTask 把新任务推进到 in_progress（已建 worktree 且计划已批准）。
func readyScopeTask(t *testing.T, h *harness, groupID string) string {
	t.Helper()
	taskID := h.createGroup(groupID)
	h.claimAndPlan(groupID, taskID, "sess-"+groupID)
	approvalID := h.approvePlan(taskID)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/start-execution", testExecutorToken, map[string]any{
		"approval_id": approvalID,
	}, http.StatusOK)
	return taskID
}

// worktreePathOf 读取任务当前登记的 worktree 路径。
func worktreePathOf(t *testing.T, h *harness, taskID string) string {
	t.Helper()
	payload := h.mustDo(http.MethodGet, "/api/v1/tasks/"+taskID, testExecutorToken, nil, http.StatusOK)
	path, _ := payload["worktree_path"].(string)
	if path == "" {
		t.Fatalf("task %s has empty worktree_path: %v", taskID, payload)
	}
	return path
}

// TestConfigHotReloadAndValidation 覆盖配置 PUT 的非法值/未知字段 400 与合法热更新。
func TestConfigHotReloadAndValidation(t *testing.T) {
	h := newHarness(t)

	h.mustDo(http.MethodPut, "/api/v1/config", testArchitectToken, map[string]any{
		"scope_enforcement": "bogus",
	}, http.StatusBadRequest)
	h.mustDo(http.MethodPut, "/api/v1/config", testArchitectToken, map[string]any{
		"scope_enforcement": "strict",
		"unknown_field":     1,
	}, http.StatusBadRequest)
	// 执行器无权修改配置。
	h.mustDo(http.MethodPut, "/api/v1/config", testExecutorToken, map[string]any{
		"scope_enforcement": "strict",
	}, http.StatusForbidden)

	updated := h.mustDo(http.MethodPut, "/api/v1/config", testArchitectToken, map[string]any{
		"scope_enforcement":  "strict",
		"max_parallel_tasks": 2,
		"watchdog":           map[string]any{"tick_ms": 123},
	}, http.StatusOK)
	cfgMap, _ := updated["config"].(map[string]any)
	if cfgMap["scope_enforcement"] != "strict" || cfgMap["max_parallel_tasks"] != float64(2) {
		t.Fatalf("updated config not reflected: %v", cfgMap)
	}
	if h.server.scopeEnforcement() != "strict" || h.server.maxParallelTasks() != 2 {
		t.Fatalf("hot-reloaded config mismatch: scope=%q maxParallel=%d",
			h.server.scopeEnforcement(), h.server.maxParallelTasks())
	}
	if snapshot := h.server.watchdogSnapshot(); snapshot.tick != 123*time.Millisecond {
		t.Fatalf("watchdog tick not hot-reloaded: %s", snapshot.tick)
	}

	got := h.mustDo(http.MethodGet, "/api/v1/config", testArchitectToken, nil, http.StatusOK)
	path, _ := got["path"].(string)
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("config.json not written at %q: %v", path, err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("config.json permissions = %o want 0600", perm)
	}
	gotCfg, _ := got["config"].(map[string]any)
	if gotCfg["max_parallel_tasks"] != float64(2) || gotCfg["scope_enforcement"] != "strict" {
		t.Fatalf("GET config did not reflect hot update: %v", gotCfg)
	}
}

// TestSubmitVerifyScopeCheckWarnAllowsAndPersists 覆盖 warn 模式下越界改动放行并落盘报告。
func TestSubmitVerifyScopeCheckWarnAllowsAndPersists(t *testing.T) {
	h := newHarness(t)
	taskID := readyScopeTask(t, h, "G101")
	worktree := worktreePathOf(t, h, taskID)
	if err := os.WriteFile(filepath.Join(worktree, "outside.txt"), []byte("out of scope\n"), 0o644); err != nil {
		t.Fatalf("write out-of-scope file: %v", err)
	}
	payload := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/submit-verify", testExecutorToken, map[string]any{
		"delivery_report_path": ".tasks/G101/" + taskID + "/delivery_report.md",
		"summary":              "warn mode allows",
	}, http.StatusOK)
	report, ok := payload["scope_check"].(map[string]any)
	if !ok {
		t.Fatalf("submit-verify response missing scope_check: %v", payload)
	}
	if passed, _ := report["passed"].(bool); passed {
		t.Fatalf("scope check should fail with an out-of-scope file: %v", report)
	}
	files, _ := report["out_of_scope_files"].([]any)
	if len(files) != 1 || files[0] != "outside.txt" {
		t.Fatalf("unexpected out_of_scope_files: %v", report["out_of_scope_files"])
	}
	detail := h.mustDo(http.MethodGet, "/api/v1/tasks/"+taskID+"/detail", testExecutorToken, nil, http.StatusOK)
	if _, ok := detail["scope_check"].(map[string]any); !ok {
		t.Fatalf("task detail missing persisted scope_check: %v", detail["scope_check"])
	}
	usage, ok := detail["usage"].(map[string]any)
	if !ok || usage["input_tokens"] == nil {
		t.Fatalf("task detail missing usage object: %v", detail["usage"])
	}
}

// TestSubmitVerifyScopeCheckStrictRejectsWith409 覆盖 strict 模式下越界改动 409 拒绝，清理后放行。
func TestSubmitVerifyScopeCheckStrictRejectsWith409(t *testing.T) {
	h := newHarness(t)
	h.mustDo(http.MethodPut, "/api/v1/config", testArchitectToken, map[string]any{
		"scope_enforcement": "strict",
	}, http.StatusOK)
	taskID := readyScopeTask(t, h, "G102")
	worktree := worktreePathOf(t, h, taskID)
	outside := filepath.Join(worktree, "outside.txt")
	if err := os.WriteFile(outside, []byte("out of scope\n"), 0o644); err != nil {
		t.Fatalf("write out-of-scope file: %v", err)
	}
	payload := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/submit-verify", testExecutorToken, map[string]any{
		"delivery_report_path": ".tasks/G102/" + taskID + "/delivery_report.md",
		"summary":              "strict must reject",
	}, http.StatusConflict)
	if payload["code"] != "scope_violation" {
		t.Fatalf("strict violation code = %v want scope_violation", payload["code"])
	}
	report, ok := payload["scope_check"].(map[string]any)
	if !ok {
		t.Fatalf("409 response missing scope_check: %v", payload)
	}
	if passed, _ := report["passed"].(bool); passed {
		t.Fatalf("strict scope check should fail: %v", report)
	}
	if h.taskStatus(taskID) != model.StatusInProgress {
		t.Fatalf("task status must remain in_progress after 409, got %s", h.taskStatus(taskID))
	}
	if err := os.Remove(outside); err != nil {
		t.Fatalf("remove out-of-scope file: %v", err)
	}
	okPayload := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/submit-verify", testExecutorToken, map[string]any{
		"delivery_report_path": ".tasks/G102/" + taskID + "/delivery_report.md",
		"summary":              "scope fixed",
	}, http.StatusOK)
	okReport, _ := okPayload["scope_check"].(map[string]any)
	if passed, _ := okReport["passed"].(bool); !passed {
		t.Fatalf("scope check should pass after cleanup: %v", okReport)
	}
}

// completeGroupWithReadme 用一个改 README.md 的单任务把整组推进到 done。
func completeGroupWithReadme(t *testing.T, h *harness, groupID, content string) string {
	t.Helper()
	taskID := readyScopeTask(t, h, groupID)
	worktree := worktreePathOf(t, h, taskID)
	if err := os.WriteFile(filepath.Join(worktree, "README.md"), []byte(content), 0o644); err != nil {
		t.Fatalf("write README: %v", err)
	}
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/submit-verify", testExecutorToken, map[string]any{
		"delivery_report_path": ".tasks/" + groupID + "/" + taskID + "/delivery_report.md",
		"summary":              "ready to merge",
	}, http.StatusOK)
	delivery := h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/approve-delivery", testArchitectToken, map[string]any{
		"summary": "merge it",
	}, http.StatusOK)
	if groupDone, _ := delivery["group_done"].(bool); !groupDone {
		t.Fatalf("group should be done after approving last task: %v", delivery)
	}
	return taskID
}

// preIgnoreWorktrees 让临时仓库像真实仓库一样预先提交 .worktrees/ 忽略项，
// 避免 CreateWorktree 自动追加的 .gitignore 改动被视为未提交脏文件。
func preIgnoreWorktrees(t *testing.T, h *harness) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(h.repo, ".gitignore"), []byte(".worktrees/\n"), 0o644); err != nil {
		t.Fatalf("write .gitignore: %v", err)
	}
	runGit(t, h.repo, "add", ".gitignore")
	runGit(t, h.repo, "commit", "-m", "ignore task worktrees")
}

// TestFinishGroupSuccessAndDiffEndpoints 覆盖 finish-group 成功合入、组/任务 diff 与组度量。
func TestFinishGroupSuccessAndDiffEndpoints(t *testing.T) {
	h := newHarness(t)
	preIgnoreWorktrees(t, h)
	const content = "updated by task\n"
	taskID := completeGroupWithReadme(t, h, "G103", content)

	groupDetail := h.mustDo(http.MethodGet, "/api/v1/groups/G103/detail", testArchitectToken, nil, http.StatusOK)
	if _, ok := groupDetail["metrics"].(map[string]any); !ok {
		t.Fatalf("group detail missing metrics: %v", groupDetail["metrics"])
	}
	groupDiff := h.mustDo(http.MethodGet, "/api/v1/groups/G103/diff", testArchitectToken, nil, http.StatusOK)
	if diff, ok := groupDiff["diff"].(map[string]any); !ok || diff["available"] != true {
		t.Fatalf("group diff not available: %v", groupDiff["diff"])
	}
	taskDiff := h.mustDo(http.MethodGet, "/api/v1/tasks/"+taskID+"/diff", testArchitectToken, nil, http.StatusOK)
	if diff, ok := taskDiff["diff"].(map[string]any); !ok || diff["available"] != true {
		t.Fatalf("task diff not available: %v", taskDiff["diff"])
	}

	finish := h.mustDo(http.MethodPost, "/api/v1/groups/G103/finish", testArchitectToken, map[string]any{
		"strategy": "merge",
	}, http.StatusOK)
	result, _ := finish["result"].(map[string]any)
	if result["target_branch"] != "main" || result["strategy"] != "merge" {
		t.Fatalf("unexpected finish result: %v", result)
	}
	if commit, _ := result["commit_sha"].(string); commit == "" {
		t.Fatalf("finish result missing commit_sha: %v", result)
	}
	merged, err := os.ReadFile(filepath.Join(h.repo, "README.md"))
	if err != nil {
		t.Fatalf("read merged README: %v", err)
	}
	if string(merged) != content {
		t.Fatalf("target branch README = %q want %q", string(merged), content)
	}
}

// TestFinishGroupConflictReturns409 覆盖 finish-group 合并冲突返回 409 merge_conflict。
func TestFinishGroupConflictReturns409(t *testing.T) {
	h := newHarness(t)
	preIgnoreWorktrees(t, h)
	const content = "integration version\n"
	completeGroupWithReadme(t, h, "G104", content)

	// 在目标主分支上制造同文件冲突改动。
	if err := os.WriteFile(filepath.Join(h.repo, "README.md"), []byte("main version\n"), 0o644); err != nil {
		t.Fatalf("write main README: %v", err)
	}
	runGit(t, h.repo, "add", "README.md")
	runGit(t, h.repo, "commit", "-m", "main conflicting change")

	payload := h.mustDo(http.MethodPost, "/api/v1/groups/G104/finish", testArchitectToken, map[string]any{
		"strategy": "merge",
	}, http.StatusConflict)
	if payload["code"] != "merge_conflict" {
		t.Fatalf("conflict code = %v want merge_conflict", payload["code"])
	}
	files, _ := payload["conflict_files"].([]any)
	if len(files) == 0 || files[0] != "README.md" {
		t.Fatalf("unexpected conflict_files: %v", payload["conflict_files"])
	}
	mainContent, err := os.ReadFile(filepath.Join(h.repo, "README.md"))
	if err != nil {
		t.Fatalf("read main README after conflict: %v", err)
	}
	if string(mainContent) != "main version\n" {
		t.Fatalf("merge conflict must be aborted, main README = %q", string(mainContent))
	}
}

// TestIsolationModeNoneSkipsGitAndWorktree 覆盖非 Git 仓库在 isolation_mode=none 下 claim/dispatch 均直接复用主仓目录。
func TestIsolationModeNoneSkipsGitAndWorktree(t *testing.T) {
	h := newHarness(t)
	nonGit := t.TempDir()
	if err := os.WriteFile(filepath.Join(nonGit, ".taskhub.yml"), []byte("isolation_mode: none\n"), 0o644); err != nil {
		t.Fatalf("write .taskhub.yml: %v", err)
	}

	// 组 A：请求显式声明 isolation_mode=none，走 claim/ensureTaskWorktree 路径。
	payloadA := map[string]any{
		"group_id":                 "G105",
		"repo_path":                nonGit,
		"base_commit":              "",
		"title":                    "No Git Explicit",
		"default_executor":         "dsh",
		"default_model":            "test-model",
		"default_model_provider":   "test-provider",
		"default_reasoning_effort": "medium",
		"isolation_mode":           "none",
		"tasks": []map[string]any{{
			"task_id":    "G105-T01",
			"title":      "One",
			"task_dir":   ".tasks/G105/G105-T01",
			"depends_on": []string{},
		}},
	}
	h.mustDo(http.MethodPost, "/api/v1/groups", testArchitectToken, payloadA, http.StatusCreated)
	h.mustDo(http.MethodPost, "/api/v1/groups/G105/start", testArchitectToken, nil, http.StatusOK)
	claim := h.mustDo(http.MethodPost, "/api/v1/tasks/G105-T01/claim", testExecutorToken, map[string]any{
		"executor":   "tester",
		"session_id": "sess-none",
	}, http.StatusOK)
	if got, _ := claim["worktree_path"].(string); got != nonGit {
		t.Fatalf("claim worktree_path = %q want %q", got, nonGit)
	}

	// 组 B：仅由 .taskhub.yml 声明 isolation_mode=none，走 dispatch/ensureDispatchedWorktree 路径。
	payloadB := map[string]any{
		"group_id":                 "G106",
		"repo_path":                nonGit,
		"base_commit":              "",
		"title":                    "No Git Repo Config",
		"default_executor":         "dsh",
		"default_model":            "test-model",
		"default_model_provider":   "test-provider",
		"default_reasoning_effort": "medium",
		"tasks": []map[string]any{{
			"task_id":     "G106-T01",
			"title":       "One",
			"task_dir":    ".tasks/G106/G106-T01",
			"depends_on":  []string{},
			"manual_hold": true,
		}},
	}
	h.mustDo(http.MethodPost, "/api/v1/groups", testArchitectToken, payloadB, http.StatusCreated)
	h.mustDo(http.MethodPost, "/api/v1/groups/G106/start", testArchitectToken, nil, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/G106-T01/release", testArchitectToken, map[string]any{
		"reason": "ready for dispatch",
	}, http.StatusOK)
	dispatch := h.mustDo(http.MethodPost, "/api/v1/groups/G106/dispatch", testArchitectToken, map[string]any{}, http.StatusOK)
	dispatched, _ := dispatch["dispatched"].([]any)
	if len(dispatched) != 1 || dispatched[0] != "G106-T01" {
		t.Fatalf("unexpected dispatched list: %v", dispatch["dispatched"])
	}
	taskB := h.mustDo(http.MethodGet, "/api/v1/tasks/G106-T01", testExecutorToken, nil, http.StatusOK)
	if got, _ := taskB["worktree_path"].(string); got != nonGit {
		t.Fatalf("dispatched worktree_path = %q want %q", got, nonGit)
	}
}

// TestOpsEndpointsAndUsageReporting 覆盖 logs/backup/prune/metrics 与 session-state Token 上报。
func TestOpsEndpointsAndUsageReporting(t *testing.T) {
	h := newHarness(t)

	logs := h.mustDo(http.MethodGet, "/api/v1/ops/logs?lines=10", testArchitectToken, nil, http.StatusOK)
	if ok, _ := logs["ok"].(bool); !ok {
		t.Fatalf("ops logs failed: %v", logs)
	}
	if _, ok := logs["lines"].([]any); !ok {
		t.Fatalf("ops logs missing lines array: %v", logs)
	}
	h.mustDo(http.MethodGet, "/api/v1/ops/logs?lines=abc", testArchitectToken, nil, http.StatusBadRequest)

	dest := filepath.Join(t.TempDir(), "backup.db")
	backup := h.mustDo(http.MethodPost, "/api/v1/ops/backup", testArchitectToken, map[string]any{
		"dest_path": dest,
	}, http.StatusOK)
	if got, _ := backup["dest_path"].(string); got != dest {
		t.Fatalf("backup dest_path = %q want %q", got, dest)
	}
	if _, err := os.Stat(dest); err != nil {
		t.Fatalf("backup file not created at %q: %v", dest, err)
	}

	pruned := h.mustDo(http.MethodPost, "/api/v1/ops/prune", testArchitectToken, map[string]any{
		"older_than_days": 30,
		"dry_run":         true,
	}, http.StatusOK)
	if _, ok := pruned["report"].(map[string]any); !ok {
		t.Fatalf("prune response missing report: %v", pruned)
	}

	metrics := h.mustDo(http.MethodGet, "/api/v1/metrics", testArchitectToken, nil, http.StatusOK)
	if _, ok := metrics["metrics"].(map[string]any); !ok {
		t.Fatalf("metrics response missing metrics: %v", metrics)
	}

	taskID := h.createGroup("G107")
	h.mustDo(http.MethodPost, "/api/v1/groups/G107/start", testArchitectToken, nil, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/claim", testExecutorToken, map[string]any{
		"executor":   "tester",
		"session_id": "sess-usage",
	}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+taskID+"/session-state", testExecutorToken, map[string]any{
		"session_id":     "sess-usage",
		"runtime_status": "idle",
		"usage": map[string]any{
			"input_tokens":        100,
			"output_tokens":       50,
			"cached_input_tokens": 25,
		},
	}, http.StatusOK)
	task := h.mustDo(http.MethodGet, "/api/v1/tasks/"+taskID, testExecutorToken, nil, http.StatusOK)
	if task["input_tokens"] != float64(100) || task["output_tokens"] != float64(50) || task["cached_input_tokens"] != float64(25) {
		t.Fatalf("task usage not recorded: %v", task)
	}
	groupMetrics := h.mustDo(http.MethodGet, "/api/v1/groups/G107/metrics", testArchitectToken, nil, http.StatusOK)
	if _, ok := groupMetrics["metrics"].(map[string]any); !ok {
		t.Fatalf("group metrics response missing metrics: %v", groupMetrics)
	}
}
