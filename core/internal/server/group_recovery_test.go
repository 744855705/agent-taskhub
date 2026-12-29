package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/dag"
	"github.com/744855705/agent-taskhub/core/internal/model"
	"github.com/744855705/agent-taskhub/core/internal/notify"
)

type notificationCapture struct {
	mu       sync.Mutex
	payloads []string
}

func (c *notificationCapture) add(payload string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.payloads = append(c.payloads, payload)
}

func (c *notificationCapture) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.payloads))
	copy(out, c.payloads)
	return out
}

func (c *notificationCapture) countContaining(substr string) int {
	count := 0
	for _, payload := range c.all() {
		if strings.Contains(payload, substr) {
			count++
		}
	}
	return count
}

func captureEscalatedNotifications(t *testing.T, s *Server) *notificationCapture {
	t.Helper()
	capture := &notificationCapture{}
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		capture.add(string(raw))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
	}))
	t.Cleanup(webhook.Close)
	cfg := s.Notifier().LoadConfig()
	cfg.Enabled = true
	cfg.Events[notify.EventEscalated] = true
	cfg.Events[notify.EventManualGate] = false
	cfg.Events[notify.EventTaskDone] = false
	cfg.Events[notify.EventGroupDone] = false
	cfg.WecomWebhook.Enabled = true
	cfg.WecomWebhook.WebhookURL = webhook.URL
	if err := s.Notifier().SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	return capture
}

func newRecoveryHarness(t *testing.T, probe func(context.Context, *dag.GroupRecovery, []model.Task) (bool, string)) *harness {
	t.Helper()
	home := t.TempDir()
	s, err := New(Options{
		HomeDir:        home,
		Addr:           "127.0.0.1:0",
		Version:        "test",
		ArchitectToken: testArchitectToken,
		ExecutorToken:  testExecutorToken,
		RecoveryTick:   time.Hour,
		RecoveryProbe:  probe,
	})
	if err != nil {
		t.Fatalf("new recovery server: %v", err)
	}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(func() {
		ts.Close()
		if err := s.Close(); err != nil {
			t.Logf("close server: %v", err)
		}
	})
	repo, base := newGitRepo(t)
	return &harness{t: t, server: s, http: ts, repo: repo, base: base}
}

func TestGroupRecoveryLadderUniqueAttachExhaustAndManualRelease(t *testing.T) {
	probeOK := false
	h := newRecoveryHarness(t, func(context.Context, *dag.GroupRecovery, []model.Task) (bool, string) {
		if probeOK {
			return true, "probe recovered"
		}
		return false, "provider still down"
	})
	capture := captureEscalatedNotifications(t, h.server)
	ids := createGroupWithTaskCount(t, h, "G-REC-1", 3)
	claimForIntervene(t, h, ids[0], "sess-rec-1")
	claimForIntervene(t, h, ids[1], "sess-rec-2")
	engine := h.server.Engine()
	ctx := context.Background()

	clockNow := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	h.server.setRecoveryClock(func() time.Time { return clockNow })

	t1, _ := engine.GetTask(ctx, ids[0])
	rec, err := h.server.startGroupBackoff(ctx, t1, "network unreachable: dial tcp timeout")
	if err != nil {
		t.Fatalf("startGroupBackoff: %v", err)
	}
	if rec.State != dag.GroupRecoveryActive || rec.Tier != 0 || rec.NextAttemptAt != model.FormatTime(clockNow.Add(time.Minute)) {
		t.Fatalf("unexpected initial recovery: %+v", rec)
	}
	afterT1, _ := engine.GetTask(ctx, ids[0])
	afterT2, _ := engine.GetTask(ctx, ids[1])
	afterT3, _ := engine.GetTask(ctx, ids[2])
	if afterT1.Status != model.StatusEscalated {
		t.Fatalf("failing task must be paused as escalated, got %s", afterT1.Status)
	}
	if afterT2.Status != model.StatusPlanning {
		t.Fatalf("other running task must not be killed/paused, got %s", afterT2.Status)
	}
	if afterT3.Status != model.StatusReady {
		t.Fatalf("unopened follow-up task status changed unexpectedly: %s", afterT3.Status)
	}

	// 第二个失败任务挂靠到既有恢复器：不新建第二行记录、不重置已排期时间。
	t2, _ := engine.GetTask(ctx, ids[1])
	rec2, err := h.server.startGroupBackoff(ctx, t2, "provider 503 service unavailable")
	if err != nil {
		t.Fatalf("attach second task: %v", err)
	}
	if len(rec2.AttachedTasks) != 2 || rec2.NextAttemptAt != rec.NextAttemptAt || rec2.State != dag.GroupRecoveryActive {
		t.Fatalf("second failing task must attach to existing recovery without new timer: %+v", rec2)
	}
	allRecs, _ := engine.ListGroupRecoveries(ctx)
	if len(allRecs) != 1 {
		t.Fatalf("group must have exactly one recovery row, got %d", len(allRecs))
	}
	if capture.countContaining("固定梯度：1m → 5m → 10m → 15m → 30m → 60m") != 1 {
		t.Fatalf("expected initial trigger notification with ladder, payloads=%v", capture.all())
	}
	if capture.countContaining("不再重复创建定时器") != 1 {
		t.Fatalf("expected attach notification without second timer, payloads=%v", capture.all())
	}

	// 组级派发与未开启任务认领均被阻塞。
	code, body := h.do(http.MethodPost, "/api/v1/groups/G-REC-1/dispatch", testArchitectToken, nil)
	if code != http.StatusConflict || interveneErrCode(body) != "group_recovery_active" {
		t.Fatalf("dispatch during recovery = %d %v, want 409 group_recovery_active", code, body)
	}
	code, body = h.do(http.MethodPost, "/api/v1/tasks/"+ids[2]+"/claim", testExecutorToken, map[string]any{
		"executor": "dsh", "session_id": "blocked-claim",
	})
	if code != http.StatusConflict || interveneErrCode(body) != "group_recovery_active" {
		t.Fatalf("claim unopened task during recovery = %d %v, want 409 group_recovery_active", code, body)
	}

	// 未到首档时间不触发尝试。
	h.server.runRecoverySweep(ctx)
	rec, _ = engine.GetGroupRecovery(ctx, "G-REC-1")
	if rec.AttemptCount != 0 || rec.AttemptStartedAt != "" {
		t.Fatalf("must not attempt before next_attempt_at: %+v", rec)
	}

	ladder := h.server.recoveryLadder()
	// 前 5 档逐档失败。
	for tier := 0; tier < len(ladder)-1; tier++ {
		rec, _ = engine.GetGroupRecovery(ctx, "G-REC-1")
		nextAt, ok := parseStoredTime(rec.NextAttemptAt)
		if !ok {
			t.Fatalf("tier %d missing next_attempt_at: %+v", tier, rec)
		}
		clockNow = nextAt.Add(time.Second)
		h.server.runRecoverySweep(ctx)
		rec, _ = engine.GetGroupRecovery(ctx, "G-REC-1")
		if rec.AttemptCount != tier+1 || rec.AttemptStartedAt == "" || rec.Tier != tier {
			t.Fatalf("tier %d attempt not fired: %+v", tier, rec)
		}
		evalAt, ok := parseStoredTime(rec.EvaluateAt)
		if !ok {
			t.Fatalf("tier %d missing evaluate_at: %+v", tier, rec)
		}
		clockNow = evalAt.Add(time.Second)
		h.server.runRecoverySweep(ctx)
		rec, _ = engine.GetGroupRecovery(ctx, "G-REC-1")
		if rec.State != dag.GroupRecoveryActive || rec.Tier != tier+1 || rec.AttemptStartedAt != "" {
			t.Fatalf("tier %d failure not scheduled next: %+v", tier, rec)
		}
		if rec.NextAttemptAt != model.FormatTime(clockNow.Add(ladder[tier+1])) {
			t.Fatalf("tier %d next attempt = %s, want %s", tier, rec.NextAttemptAt, model.FormatTime(clockNow.Add(ladder[tier+1])))
		}
	}

	// 第 6 档（60m）执行完仍失败 → 6 档耗尽、全线暂停。
	rec, _ = engine.GetGroupRecovery(ctx, "G-REC-1")
	nextAt, _ := parseStoredTime(rec.NextAttemptAt)
	clockNow = nextAt.Add(time.Second)
	h.server.runRecoverySweep(ctx)
	rec, _ = engine.GetGroupRecovery(ctx, "G-REC-1")
	if rec.AttemptCount != len(ladder) || rec.Tier != len(ladder)-1 {
		t.Fatalf("final tier attempt not fired: %+v", rec)
	}
	evalAt, _ := parseStoredTime(rec.EvaluateAt)
	clockNow = evalAt.Add(time.Second)
	h.server.runRecoverySweep(ctx)
	rec, _ = engine.GetGroupRecovery(ctx, "G-REC-1")
	if rec.State != dag.GroupRecoveryExhausted || rec.NextAttemptAt != "" || rec.AttemptStartedAt != "" {
		t.Fatalf("expected exhausted full pause: %+v", rec)
	}
	for _, id := range ids[:2] {
		task, _ := engine.GetTask(ctx, id)
		if task.Status != model.StatusEscalated {
			t.Fatalf("attached task %s must remain paused after exhaustion, got %s", id, task.Status)
		}
	}
	code, body = h.do(http.MethodPost, "/api/v1/groups/G-REC-1/dispatch", testArchitectToken, nil)
	if code != http.StatusConflict || interveneErrCode(body) != "group_recovery_active" {
		t.Fatalf("dispatch after exhaustion = %d %v, want 409 group_recovery_active", code, body)
	}
	if capture.countContaining("第 1 档（1m）尝试失败") < 1 {
		t.Fatalf("missing first-tier failure push: %v", capture.all())
	}
	if capture.countContaining("第 6 档（60m）尝试失败") < 1 {
		t.Fatalf("missing final-tier failure push: %v", capture.all())
	}
	if capture.countContaining("6 档耗尽") < 1 || capture.countContaining("全线暂停") < 1 {
		t.Fatalf("missing exhaustion full-pause push: %v", capture.all())
	}

	// 人工介入 resume 手动解除组级全线暂停并恢复挂靠任务。
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+ids[0]+"/intervene", testArchitectToken, map[string]any{
		"action": "resume", "reason": "manual recover after exhausted",
	}, http.StatusOK)
	if rec, _ = engine.GetGroupRecovery(ctx, "G-REC-1"); rec != nil {
		t.Fatalf("manual resume must clear group recovery, got %+v", rec)
	}
	for _, id := range ids[:2] {
		task, _ := engine.GetTask(ctx, id)
		if task.Status != model.StatusPlanning {
			t.Fatalf("released task %s must restore prior status planning, got %s", id, task.Status)
		}
	}
	h.mustDo(http.MethodPost, "/api/v1/groups/G-REC-1/dispatch", testArchitectToken, nil, http.StatusOK)
}

func TestGroupRecoverySuccessPushAndUnblock(t *testing.T) {
	probeOK := false
	h := newRecoveryHarness(t, func(context.Context, *dag.GroupRecovery, []model.Task) (bool, string) {
		if probeOK {
			return true, "provider reachable again"
		}
		return false, "provider still down"
	})
	capture := captureEscalatedNotifications(t, h.server)
	ids := createGroupWithTaskCount(t, h, "G-REC-2", 3)
	claimForIntervene(t, h, ids[0], "sess-rec-11")
	claimForIntervene(t, h, ids[1], "sess-rec-12")
	engine := h.server.Engine()
	ctx := context.Background()

	clockNow := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	h.server.setRecoveryClock(func() time.Time { return clockNow })

	t1, _ := engine.GetTask(ctx, ids[0])
	if _, err := h.server.startGroupBackoff(ctx, t1, "network timeout origin-cause"); err != nil {
		t.Fatalf("startGroupBackoff: %v", err)
	}
	t2, _ := engine.GetTask(ctx, ids[1])
	if _, err := h.server.startGroupBackoff(ctx, t2, "provider unavailable"); err != nil {
		t.Fatalf("attach second: %v", err)
	}
	rec, _ := engine.GetGroupRecovery(ctx, "G-REC-2")
	nextAt, _ := parseStoredTime(rec.NextAttemptAt)
	clockNow = nextAt.Add(time.Second)
	h.server.runRecoverySweep(ctx)
	rec, _ = engine.GetGroupRecovery(ctx, "G-REC-2")
	if rec.AttemptStartedAt == "" {
		t.Fatalf("attempt not started: %+v", rec)
	}
	// 任意档位恢复成功：自动恢复挂靠任务、解除组级派发阻塞并推送成功通知。
	probeOK = true
	clockNow = clockNow.Add(time.Second)
	h.server.runRecoverySweep(ctx)
	if rec, _ = engine.GetGroupRecovery(ctx, "G-REC-2"); rec != nil {
		t.Fatalf("successful recovery must clear recovery row, got %+v", rec)
	}
	for _, id := range ids[:2] {
		task, _ := engine.GetTask(ctx, id)
		if task.Status != model.StatusPlanning {
			t.Fatalf("recovered task %s must restore planning, got %s", id, task.Status)
		}
	}
	if capture.countContaining("恢复成功时间：") < 1 {
		t.Fatalf("success push must include recovery time: %v", capture.all())
	}
	if capture.countContaining("当初停下来的原因：network timeout origin-cause") < 1 {
		t.Fatalf("success push must include original reason: %v", capture.all())
	}
	if capture.countContaining(ids[0]) < 1 || capture.countContaining(ids[1]) < 1 {
		t.Fatalf("success push must list restored attached tasks: %v", capture.all())
	}
	h.mustDo(http.MethodPost, "/api/v1/groups/G-REC-2/dispatch", testArchitectToken, nil, http.StatusOK)
}

func TestQuotaPauseNoAutoSwitchAndKeepSessionReassign(t *testing.T) {
	h := newRecoveryHarness(t, nil)
	capture := captureEscalatedNotifications(t, h.server)
	ids := createGroupWithTaskCount(t, h, "G-REC-3", 2)
	claimForIntervene(t, h, ids[0], "sess-quota")
	engine := h.server.Engine()
	ctx := context.Background()

	clockNow := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	h.server.setRecoveryClock(func() time.Time { return clockNow })

	t1, _ := engine.GetTask(ctx, ids[0])
	rec, err := h.server.pauseGroupForQuota(ctx, t1, "insufficient balance: quota exceeded")
	if err != nil {
		t.Fatalf("pauseGroupForQuota: %v", err)
	}
	if rec.State != dag.GroupRecoveryQuotaPaused || rec.NextAttemptAt != "" {
		t.Fatalf("quota pause must not create retry timer: %+v", rec)
	}
	afterT1, _ := engine.GetTask(ctx, ids[0])
	if afterT1.Status != model.StatusEscalated {
		t.Fatalf("quota pause must pause current task, got %s", afterT1.Status)
	}
	if capture.countContaining("不会擅自切换模型或供应商") < 1 {
		t.Fatalf("quota push must state no auto model switching: %v", capture.all())
	}
	code, body := h.do(http.MethodPost, "/api/v1/groups/G-REC-3/dispatch", testArchitectToken, nil)
	if code != http.StatusConflict || interveneErrCode(body) != "group_recovery_active" {
		t.Fatalf("dispatch during quota pause = %d %v, want 409", code, body)
	}
	// 时间流逝也不会自动重试。
	clockNow = clockNow.Add(24 * time.Hour)
	h.server.runRecoverySweep(ctx)
	rec, _ = engine.GetGroupRecovery(ctx, "G-REC-3")
	if rec.State != dag.GroupRecoveryQuotaPaused || rec.AttemptCount != 0 {
		t.Fatalf("quota pause must not auto retry: %+v", rec)
	}

	// 人工 reassign keep_session=true：同会话换供应商原地续跑。
	keepBefore, _ := engine.GetTask(ctx, ids[0])
	h.mustDo(http.MethodPost, "/api/v1/tasks/"+ids[0]+"/intervene", testArchitectToken, map[string]any{
		"action": "reassign", "keep_session": true, "provider": "backup-provider",
		"reason": "quota exhausted, switch provider",
	}, http.StatusOK)
	keepAfter, _ := engine.GetTask(ctx, ids[0])
	if keepAfter.SessionID != "sess-quota" || keepAfter.WorktreePath != keepBefore.WorktreePath ||
		keepAfter.TargetModelProvider != "backup-provider" || keepAfter.Status != model.StatusPlanning {
		t.Fatalf("keep_session reassign mismatch: %+v", keepAfter)
	}
	if rec, _ = engine.GetGroupRecovery(ctx, "G-REC-3"); rec != nil {
		t.Fatalf("manual reassign must clear quota recovery, got %+v", rec)
	}
	h.mustDo(http.MethodPost, "/api/v1/groups/G-REC-3/dispatch", testArchitectToken, nil, http.StatusOK)
}

func TestWatchdogTriggersQuotaAndBackoffAfterTwoNudges(t *testing.T) {
	h := newRecoveryHarness(t, nil)
	capture := captureEscalatedNotifications(t, h.server)
	engine := h.server.Engine()
	ctx := context.Background()

	// 额度耗尽：无需等 2 次推动，立即暂停并通知人工。
	quotaIDs := createGroupWithTaskCount(t, h, "G-REC-4", 2)
	claimForIntervene(t, h, quotaIDs[0], "sess-wd-1")
	if _, err := engine.UpdateRuntimeState(ctx, quotaIDs[0], "sess-wd-1", model.RuntimeError, "", "", "insufficient balance: quota exceeded"); err != nil {
		t.Fatalf("update quota runtime: %v", err)
	}
	rs, _ := engine.GetRuntimeState(ctx, quotaIDs[0])
	h.server.checkWatchdogState(ctx, rs, time.Now().UTC())
	rec, _ := engine.GetGroupRecovery(ctx, "G-REC-4")
	if rec == nil || rec.State != dag.GroupRecoveryQuotaPaused {
		t.Fatalf("watchdog must immediately pause group on quota error: %+v", rec)
	}
	quotaTask, _ := engine.GetTask(ctx, quotaIDs[0])
	if quotaTask.Status != model.StatusEscalated {
		t.Fatalf("quota task must be paused, got %s", quotaTask.Status)
	}
	if capture.countContaining("额度/配额耗尽") < 1 {
		t.Fatalf("missing quota push: %v", capture.all())
	}

	// 网络不可达：2 次自动推动失败后才触发组级梯度恢复。
	netIDs := createGroupWithTaskCount(t, h, "G-REC-5", 2)
	claimForIntervene(t, h, netIDs[0], "sess-wd-2")
	clockNow := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	h.server.setRecoveryClock(func() time.Time { return clockNow })
	if _, err := engine.UpdateRuntimeState(ctx, netIDs[0], "sess-wd-2", model.RuntimeError, "", "", "network timeout connecting to provider"); err != nil {
		t.Fatalf("update network runtime: %v", err)
	}
	old := model.FormatTime(time.Now().Add(-time.Hour))
	if _, err := h.server.store.DB().Exec(
		`UPDATE task_runtime_state SET nudge_count=2, stalled_emitted=0, idle_since=?, last_nudged_at=? WHERE task_id=?`,
		old, old, netIDs[0]); err != nil {
		t.Fatalf("seed nudge state: %v", err)
	}
	rs, _ = engine.GetRuntimeState(ctx, netIDs[0])
	if rs.NudgeCount < 2 {
		t.Fatalf("seed nudge_count failed: %+v", rs)
	}
	h.server.checkWatchdogState(ctx, rs, time.Now().UTC())
	rec, _ = engine.GetGroupRecovery(ctx, "G-REC-5")
	if rec == nil || rec.State != dag.GroupRecoveryActive || rec.Tier != 0 {
		t.Fatalf("watchdog must trigger group backoff after 2 failed nudges: %+v", rec)
	}
	netTask, _ := engine.GetTask(ctx, netIDs[0])
	if netTask.Status != model.StatusEscalated {
		t.Fatalf("failing network task must be paused, got %s", netTask.Status)
	}
	if capture.countContaining("网络/Provider 不可用") < 1 {
		t.Fatalf("missing network recovery push: %v", capture.all())
	}
}
