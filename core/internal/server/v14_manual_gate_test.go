package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/notify"
)

func TestManualGateHoldReleaseAndPushNotifications(t *testing.T) {
	h := newHarness(t)

	// Wire a local mock webhook to capture outbound manual_gate notifications.
	var (
		mu       sync.Mutex
		payloads []string
	)
	webhookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		raw, _ := json.Marshal(body)
		mu.Lock()
		payloads = append(payloads, string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	defer webhookSrv.Close()

	cfg := h.server.Notifier().LoadConfig()
	cfg.Enabled = true
	cfg.Events[notify.EventManualGate] = true
	cfg.Events[notify.EventTaskDone] = false
	cfg.Events[notify.EventGroupDone] = false
	cfg.WecomWebhook.Enabled = true
	cfg.WecomWebhook.WebhookURL = webhookSrv.URL
	if err := h.server.Notifier().SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	// Create group with:
	// - T01: normal zero-dep task
	// - T02: zero-dep task with preset manual_hold (no upstream deps, human click is its precondition!)
	// - T03: depends on T01 AND has preset manual_hold
	// - T04: normal staged task (we will manually hold & release it)
	h.mustDo(http.MethodPost, "/api/v1/groups", testArchitectToken, map[string]any{
		"group_id":                 "G261225-002",
		"repo_path":                h.repo,
		"base_commit":              h.base,
		"title":                    "Manual Gate E2E",
		"default_executor":         "dsh",
		"default_model":            "test-model",
		"default_reasoning_effort": "medium",
		"tasks": []map[string]any{
			{"task_id": "G261225-002-T01", "title": "Upstream prep", "task_dir": ".tasks/G261225-002/T01"},
			{
				"task_id":            "G261225-002-T02",
				"title":              "Zero-dep manual gated",
				"task_dir":           ".tasks/G261225-002/T02",
				"manual_hold":        true,
				"manual_hold_reason": "等模型下载完成后手动放行",
			},
			{
				"task_id":            "G261225-002-T03",
				"title":              "Downstream manual gated",
				"task_dir":           ".tasks/G261225-002/T03",
				"depends_on":         []string{"G261225-002-T01"},
				"manual_hold":        true,
				"manual_hold_reason": "等人工核查 T01 结果后再放行",
			},
			{"task_id": "G261225-002-T04", "title": "Manual hold on staged", "task_dir": ".tasks/G261225-002/T04"},
		},
	}, http.StatusCreated)

	// Timing 1: creation should have sent 1 summary manual_gate notification covering T02 & T03.
	mu.Lock()
	createdCount := len(payloads)
	firstMsg := ""
	if createdCount > 0 {
		firstMsg = payloads[0]
	}
	mu.Unlock()
	if createdCount != 1 || !strings.Contains(firstMsg, "G261225-002-T02") || !strings.Contains(firstMsg, "等模型下载完成后手动放行") {
		t.Fatalf("expected 1 creation manual_gate push mentioning T02, got count=%d msg=%s", createdCount, firstMsg)
	}

	// Executor is forbidden from holding or releasing tasks.
	if c, _ := h.do(http.MethodPost, "/api/v1/tasks/G261225-002-T04/hold", testExecutorToken, map[string]any{"reason": "nope"}); c != http.StatusForbidden {
		t.Fatalf("executor hold = %d, want 403", c)
	}
	if c, _ := h.do(http.MethodPost, "/api/v1/tasks/G261225-002-T02/release", testExecutorToken, map[string]any{"reason": "nope"}); c != http.StatusForbidden {
		t.Fatalf("executor release = %d, want 403", c)
	}

	// Manually hold T04 while still in staged status.
	heldT04 := h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-002-T04/hold", testArchitectToken, map[string]any{
		"reason": "暂存期手动锁住第 4 项",
	}, http.StatusOK)
	if heldT04["task"].(map[string]any)["manual_hold"] != true || heldT04["task"].(map[string]any)["status"] != "staged" {
		t.Fatalf("expected T04 held in staged, got %v", heldT04["task"])
	}

	// Start group: ONLY T01 becomes ready; T02, T03, T04 MUST all be blocked!
	started := h.mustDo(http.MethodPost, "/api/v1/groups/G261225-002/start", testArchitectToken, map[string]any{}, http.StatusOK)
	readyList, _ := started["ready"].([]any)
	if len(readyList) != 1 || readyList[0].(map[string]any)["task_id"] != "G261225-002-T01" {
		t.Fatalf("expected only T01 ready on start, got %v", readyList)
	}
	// Starting immediately after creation must NOT duplicate the zero-dep push.
	mu.Lock()
	afterStartCount := len(payloads)
	mu.Unlock()
	if afterStartCount != 1 {
		t.Fatalf("expected no duplicate push on immediate start, got count=%d", afterStartCount)
	}

	// Claiming held T02 must be rejected.
	if c, _ := h.do(http.MethodPost, "/api/v1/tasks/G261225-002-T02/claim", testExecutorToken, map[string]any{
		"executor": "exec", "session_id": "s1",
	}); c != http.StatusConflict {
		t.Fatalf("claim held T02 = %d, want 409", c)
	}

	// Release zero-dep T02 -> immediately unlocks to ready!
	relT02 := h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-002-T02/release", testArchitectToken, map[string]any{
		"reason": "模型已就绪",
	}, http.StatusOK)
	if relT02["unlocked"] != true || relT02["task"].(map[string]any)["status"] != "ready" || relT02["task"].(map[string]any)["manual_hold"] != false {
		t.Fatalf("expected T02 unlocked to ready, got %v", relT02)
	}

	// Holding a ready (unclaimed) task pulls it cleanly back to blocked!
	reheldT02 := h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-002-T02/hold", testArchitectToken, map[string]any{
		"reason": "临时撤回阻塞",
	}, http.StatusOK)
	if reheldT02["task"].(map[string]any)["status"] != "blocked" || reheldT02["task"].(map[string]any)["manual_hold"] != true {
		t.Fatalf("expected ready T02 pulled back to blocked, got %v", reheldT02["task"])
	}

	// Complete T01 -> T03 has manual_hold so it MUST stay blocked AND trigger Timing 2 push!
	t01 := h.mustDo(http.MethodGet, "/api/v1/tasks/G261225-002-T01", testArchitectToken, nil, http.StatusOK)
	wtPath, _ := t01["worktree_path"].(string)
	h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-002-T01/claim", testExecutorToken, map[string]any{
		"executor": "exec", "session_id": "sess-t01",
	}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-002-T01/submit-plan", testExecutorToken, map[string]any{
		"files": []string{"t01.txt"}, "commands": []string{"true"}, "summary": "s", "rollback": "r",
	}, http.StatusOK)
	apr := h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-002-T01/approve-plan", testArchitectToken, map[string]any{
		"reason": "ok",
	}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-002-T01/start-execution", testExecutorToken, map[string]any{
		"approval_id": apr["approval_id"],
	}, http.StatusOK)
	if err := os.WriteFile(filepath.Join(wtPath, "t01.txt"), []byte("ok\n"), 0o644); err != nil {
		t.Fatalf("write t01.txt: %v", err)
	}
	h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-002-T01/submit-verify", testExecutorToken, map[string]any{
		"report": ".tasks/G261225-002/T01/delivery_report.md", "summary": "done",
	}, http.StatusOK)
	deliv := h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-002-T01/approve-delivery", testArchitectToken, map[string]any{
		"summary": "verified",
	}, http.StatusOK)
	if unlocked, _ := deliv["unlocked"].([]any); len(unlocked) != 0 {
		t.Fatalf("held T03 must NOT auto-unlock when T01 finishes, got unlocked=%v", unlocked)
	}

	// Verify T03 is still blocked AND Timing 2 push fired!
	t03 := h.mustDo(http.MethodGet, "/api/v1/tasks/G261225-002-T03", testArchitectToken, nil, http.StatusOK)
	if t03["status"] != "blocked" || t03["manual_hold"] != true {
		t.Fatalf("expected T03 still blocked & held after T01 done, got %v", t03)
	}
	mu.Lock()
	finalCount := len(payloads)
	secondMsg := ""
	if finalCount >= 2 {
		secondMsg = payloads[1]
	}
	mu.Unlock()
	if finalCount != 2 || !strings.Contains(secondMsg, "G261225-002-T03") || !strings.Contains(secondMsg, "前置已就绪") {
		t.Fatalf("expected Timing 2 push for T03 after T01 completed, got count=%d msg=%s", finalCount, secondMsg)
	}

	// Now release T03 -> immediately unlocks to ready!
	relT03 := h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-002-T03/release", testArchitectToken, map[string]any{
		"reason": "核查完毕放行",
	}, http.StatusOK)
	if relT03["unlocked"] != true || relT03["task"].(map[string]any)["status"] != "ready" {
		t.Fatalf("expected T03 unlocked to ready after manual release, got %v", relT03)
	}
}

func TestTwoAgentPlanReviseVerifyReviseAndProgress(t *testing.T) {
	h := newHarness(t)

	h.mustDo(http.MethodPost, "/api/v1/groups", testArchitectToken, map[string]any{
		"group_id":                 "G261225-003",
		"repo_path":                h.repo,
		"base_commit":              h.base,
		"title":                    "Two-Agent Smooth Handoff",
		"default_executor":         "dsh",
		"default_model":            "test-model",
		"default_reasoning_effort": "medium",
		"tasks": []map[string]any{
			{"task_id": "G261225-003-T01", "title": "Build and verify", "task_dir": ".tasks/G261225-003/T01"},
		},
	}, http.StatusCreated)
	h.mustDo(http.MethodPost, "/api/v1/groups/G261225-003/start", testArchitectToken, map[string]any{}, http.StatusOK)
	t01 := h.mustDo(http.MethodGet, "/api/v1/tasks/G261225-003-T01", testArchitectToken, nil, http.StatusOK)
	wtPath, _ := t01["worktree_path"].(string)

	h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-003-T01/claim", testExecutorToken, map[string]any{
		"executor": "exec", "session_id": "sess-1",
	}, http.StatusOK)

	// 1st submit-plan (simulating truncated plan) -> response echoes plan.
	sp1 := h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-003-T01/submit-plan", testExecutorToken, map[string]any{
		"files": []string{"a.txt"}, "commands": []string{"cmake -B build"}, "summary": "", "rollback": "",
	}, http.StatusOK)
	if sp1["plan_rev"] != float64(1) || sp1["plan"] == nil {
		t.Fatalf("expected plan_rev=1 with echoed plan, got %v", sp1)
	}

	// 2nd submit-plan while STILL pending_approval -> supersedes rev 1, plan_rev=2, reject_count=0!
	sp2 := h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-003-T01/submit-plan", testExecutorToken, map[string]any{
		"files":    []string{"a.txt"},
		"commands": []string{"cmake -B build -DCMAKE_HIP_ARCHITECTURES=gfx1100", "true"},
		"summary":  "完整构建计划",
		"rollback": "rm -f a.txt",
	}, http.StatusOK)
	if sp2["plan_rev"] != float64(2) {
		t.Fatalf("expected revised plan_rev=2, got %v", sp2)
	}
	planEcho, _ := sp2["plan"].(map[string]any)
	if planEcho["summary"] != "完整构建计划" {
		t.Fatalf("expected echoed revised plan summary, got %v", planEcho)
	}
	detail := h.mustDo(http.MethodGet, "/api/v1/tasks/G261225-003-T01/detail", testExecutorToken, nil, http.StatusOK)
	approvals, _ := detail["approvals"].([]any)
	if len(approvals) != 2 || approvals[0].(map[string]any)["decision"] != "superseded" || approvals[1].(map[string]any)["decision"] != "pending" {
		t.Fatalf("expected rev1 superseded & rev2 pending, got %v", approvals)
	}
	if detail["task"].(map[string]any)["reject_count"] != float64(0) {
		t.Fatalf("pending plan revision must not increment reject_count, got %v", detail["task"])
	}

	// Approve rev 2 & start execution.
	apr := h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-003-T01/approve-plan", testArchitectToken, map[string]any{"reason": "ok"}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-003-T01/start-execution", testExecutorToken, map[string]any{"approval_id": apr["approval_id"]}, http.StatusOK)

	// Record milestone progress without changing task status.
	prog := h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-003-T01/progress", testExecutorToken, map[string]any{
		"message": "已完成 CMake 配置，正在编译",
	}, http.StatusOK)
	if prog["ok"] != true || prog["message"] != "已完成 CMake 配置，正在编译" {
		t.Fatalf("unexpected progress response: %v", prog)
	}
	cur := h.mustDo(http.MethodGet, "/api/v1/tasks/G261225-003-T01", testExecutorToken, nil, http.StatusOK)
	if cur["status"] != "in_progress" {
		t.Fatalf("progress must not change status, got %v", cur["status"])
	}

	// Write deliverable and submit-verify twice while pending_verify -> report_rev bumps 1->2, rework_count=0!
	if err := os.WriteFile(filepath.Join(wtPath, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-003-T01/submit-verify", testExecutorToken, map[string]any{
		"report": ".tasks/G261225-003/T01/delivery_report.md", "summary": "draft 1",
	}, http.StatusOK)
	h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-003-T01/submit-verify", testExecutorToken, map[string]any{
		"report": ".tasks/G261225-003/T01/delivery_report.md", "summary": "revised with full logs",
	}, http.StatusOK)
	afterRev := h.mustDo(http.MethodGet, "/api/v1/tasks/G261225-003-T01", testExecutorToken, nil, http.StatusOK)
	if afterRev["report_rev"] != float64(2) || afterRev["rework_count"] != float64(0) {
		t.Fatalf("expected report_rev=2 & rework_count=0, got %v", afterRev)
	}
	h.mustDo(http.MethodPost, "/api/v1/tasks/G261225-003-T01/approve-delivery", testArchitectToken, map[string]any{"summary": "pass"}, http.StatusOK)
}
