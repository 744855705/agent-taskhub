package server

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/dag"
	"github.com/744855705/agent-taskhub/core/internal/model"
	"github.com/744855705/agent-taskhub/core/internal/notify"
)

// 固定梯度：1m → 5m → 10m → 15m → 30m → 60m（测试可通过 Options.RecoveryIntervals 注入短周期）。
var defaultRecoveryLadder = []time.Duration{
	time.Minute,
	5 * time.Minute,
	10 * time.Minute,
	15 * time.Minute,
	30 * time.Minute,
	60 * time.Minute,
}

const (
	defaultRecoveryTick  = time.Second
	defaultRecoveryGrace = 30 * time.Second
)

// recoveryNow 返回当前时间；测试可替换该时钟实现确定性驱动。
func (s *Server) recoveryNow() time.Time {
	s.recoveryClockMu.RLock()
	clock := s.recoveryClock
	s.recoveryClockMu.RUnlock()
	if clock != nil {
		return clock()
	}
	return time.Now()
}

// setRecoveryClock 仅供测试注入确定性时钟（并发安全）。
func (s *Server) setRecoveryClock(clock func() time.Time) {
	s.recoveryClockMu.Lock()
	s.recoveryClock = clock
	s.recoveryClockMu.Unlock()
}

func (s *Server) recoveryLadder() []time.Duration {
	if len(s.recoveryIntervals) > 0 {
		return s.recoveryIntervals
	}
	return defaultRecoveryLadder
}

func (s *Server) recoveryGraceDuration() time.Duration {
	if s.recoveryGrace > 0 {
		return s.recoveryGrace
	}
	return defaultRecoveryGrace
}

// recoveryLabel 把时长格式化成梯度档位标签（1m/5m/...；测试短周期则输出 ms/s）。
func recoveryLabel(d time.Duration) string {
	if d >= time.Minute && d%time.Minute == 0 {
		return fmt.Sprintf("%dm", int(d/time.Minute))
	}
	if d >= time.Second && d%time.Second == 0 {
		return fmt.Sprintf("%ds", int(d/time.Second))
	}
	return d.String()
}

func (s *Server) recoveryTierLabel(tier int) string {
	ladder := s.recoveryLadder()
	if tier < 0 || tier >= len(ladder) {
		return "?"
	}
	return recoveryLabel(ladder[tier])
}

func (s *Server) recoveryLadderText() string {
	ladder := s.recoveryLadder()
	labels := make([]string, 0, len(ladder))
	for _, d := range ladder {
		labels = append(labels, recoveryLabel(d))
	}
	return strings.Join(labels, " → ")
}

// startRecoveryLoop 启动组级梯度恢复定时巡检 goroutine；必须由 Server.Close 取消并等待退出。
func (s *Server) startRecoveryLoop() {
	s.recoveryMu.Lock()
	defer s.recoveryMu.Unlock()
	if s.recoveryDone != nil {
		return
	}
	if len(s.recoveryIntervals) == 0 {
		s.recoveryIntervals = append([]time.Duration(nil), defaultRecoveryLadder...)
	}
	tick := s.recoveryTick
	if tick <= 0 {
		tick = defaultRecoveryTick
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.recoveryCancel = cancel
	done := make(chan struct{})
	s.recoveryDone = done
	go func() {
		defer close(done)
		ticker := time.NewTicker(tick)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.runRecoverySweep(ctx)
			}
		}
	}()
}

// stopRecoveryLoop 取消并等待恢复巡检 goroutine 退出。
func (s *Server) stopRecoveryLoop() {
	s.recoveryMu.Lock()
	cancel := s.recoveryCancel
	done := s.recoveryDone
	s.recoveryMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
	s.recoveryMu.Lock()
	if s.recoveryDone == done {
		s.recoveryCancel = nil
		s.recoveryDone = nil
	}
	s.recoveryMu.Unlock()
}

// runRecoverySweep 巡检所有 active 状态的组级恢复器，驱动档位尝试/评估/耗尽。
func (s *Server) runRecoverySweep(ctx context.Context) {
	recs, err := s.engine.ListGroupRecoveries(ctx, dag.GroupRecoveryActive)
	if err != nil {
		if ctx.Err() == nil {
			s.logger.Printf("group recovery list: %v", err)
		}
		return
	}
	now := s.recoveryNow()
	for i := range recs {
		if ctx.Err() != nil {
			return
		}
		rec := recs[i]
		s.processRecovery(ctx, &rec, now)
	}
}

func (s *Server) processRecovery(ctx context.Context, rec *dag.GroupRecovery, now time.Time) {
	if rec == nil || rec.State != dag.GroupRecoveryActive {
		return
	}
	tasks := s.recoveryAttachedTasks(ctx, rec)
	if len(tasks) == 0 {
		if _, _, _, err := s.engine.CompleteGroupRecovery(ctx, rec.GroupID, "cleared", "挂靠任务均已终态或不存在"); err != nil {
			s.logger.Printf("clear empty group recovery %s: %v", rec.GroupID, err)
			return
		}
		s.publishNewEvents(ctx)
		return
	}
	if strings.TrimSpace(rec.AttemptStartedAt) != "" {
		if ok, detail := s.evaluateRecoveryProbe(ctx, rec, tasks); ok {
			s.finishRecoverySuccess(ctx, rec, detail)
			return
		}
		evalAt, parsed := parseStoredTime(rec.EvaluateAt)
		if !parsed || !now.Before(evalAt) {
			s.failRecoveryAttempt(ctx, rec, now)
		}
		return
	}
	nextAt, parsed := parseStoredTime(rec.NextAttemptAt)
	if !parsed || !now.Before(nextAt) {
		s.fireRecoveryAttempt(ctx, rec, now)
	}
}

func (s *Server) recoveryAttachedTasks(ctx context.Context, rec *dag.GroupRecovery) []model.Task {
	out := make([]model.Task, 0, len(rec.AttachedTasks))
	for _, entry := range rec.AttachedTasks {
		task, err := s.engine.GetTask(ctx, entry.TaskID)
		if err != nil || task == nil {
			continue
		}
		out = append(out, *task)
	}
	return out
}

func parseStoredTime(raw string) (time.Time, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339, trimmed)
	if err != nil {
		return time.Time{}, false
	}
	return parsed, true
}

func (s *Server) evaluateRecoveryProbe(ctx context.Context, rec *dag.GroupRecovery, tasks []model.Task) (bool, string) {
	if s.recoveryProbe != nil {
		return s.recoveryProbe(ctx, rec, tasks)
	}
	return s.defaultRecoveryProbe(ctx, rec, tasks)
}

// defaultRecoveryProbe 以挂靠任务是否重新活跃作为恢复成功判据：
// 任一挂靠任务脱离 escalated 状态，或运行态恢复为 running/waiting_question，
// 或在上次尝试后上报了无错误的新心跳，即认定 Provider/网络已恢复。
func (s *Server) defaultRecoveryProbe(ctx context.Context, rec *dag.GroupRecovery, tasks []model.Task) (bool, string) {
	reason := firstNonEmpty(strings.TrimSpace(rec.LastError), "挂靠任务仍处于挂起/错误状态")
	for i := range tasks {
		fresh, err := s.engine.GetTask(ctx, tasks[i].TaskID)
		if err != nil || fresh == nil {
			continue
		}
		if fresh.Status != model.StatusEscalated {
			return true, "任务 " + fresh.TaskID + " 已恢复为 " + string(fresh.Status)
		}
		rs, err := s.engine.GetRuntimeState(ctx, fresh.TaskID)
		if err != nil || rs == nil {
			continue
		}
		if rs.RuntimeStatus == model.RuntimeRunning || rs.RuntimeStatus == model.RuntimeWaitingQuestion {
			return true, "会话已恢复活跃（runtime_status=" + rs.RuntimeStatus + "）"
		}
		startedAt, hasStart := parseStoredTime(rec.AttemptStartedAt)
		updatedAt, hasUpdate := parseStoredTime(rs.UpdatedAt)
		if hasStart && hasUpdate && updatedAt.After(startedAt) && strings.TrimSpace(rs.LastError) == "" {
			return true, "会话已上报无错误的新心跳"
		}
	}
	return false, reason
}

// fireRecoveryAttempt 发出当前档位的一次恢复尝试（唤醒挂靠任务会话并进入观察窗口）。
func (s *Server) fireRecoveryAttempt(ctx context.Context, rec *dag.GroupRecovery, now time.Time) {
	ladder := s.recoveryLadder()
	if len(ladder) == 0 {
		return
	}
	tier := rec.Tier
	if tier < 0 {
		tier = 0
	}
	if tier >= len(ladder) {
		tier = len(ladder) - 1
	}
	startedAt := model.FormatTime(now)
	evalAt := model.FormatTime(now.Add(s.recoveryGraceDuration()))
	updated, seq, err := s.engine.RecordRecoveryAttemptStart(ctx, rec.GroupID, tier, startedAt, evalAt)
	if err != nil {
		s.logger.Printf("record recovery attempt %s: %v", rec.GroupID, err)
		return
	}
	_ = updated
	s.publishNewEvents(ctx)
	label := s.recoveryTierLabel(tier)
	message := fmt.Sprintf("[组级梯度恢复] 任务组 %s 第 %d 档（%s）恢复尝试：请立即检查网络/Provider 状态并继续推进当前任务。", rec.GroupID, tier+1, label)
	group, _ := s.engine.GetGroup(ctx, rec.GroupID)
	tasks := s.recoveryAttachedTasks(ctx, rec)
	for i := range tasks {
		fresh, err := s.engine.GetTask(ctx, tasks[i].TaskID)
		if err != nil || fresh == nil {
			continue
		}
		if fresh.Status == model.StatusDone || fresh.Status == model.StatusCancelled {
			continue
		}
		if strings.TrimSpace(fresh.SessionID) != "" {
			s.publishWakeWithOptions(fresh, string(fresh.Status), seq, message, false)
			continue
		}
		if group != nil && strings.TrimSpace(fresh.WorktreePath) != "" {
			s.launchTask(ctx, group, fresh)
		}
	}
	s.publishNewEvents(ctx)
	if ok, detail := s.evaluateRecoveryProbe(ctx, rec, tasks); ok {
		s.finishRecoverySuccess(ctx, updated, detail)
	}
}

// failRecoveryAttempt 判定当前档位尝试失败：未到最后一档则排期下一档并推送；
// 已到最后一档则停止定时重试、进入全线暂停并推送。
func (s *Server) failRecoveryAttempt(ctx context.Context, rec *dag.GroupRecovery, now time.Time) {
	detail := strings.TrimSpace(rec.LastError)
	if detail == "" {
		detail = "挂靠任务仍未恢复"
	}
	if _, probeDetail := s.evaluateRecoveryProbe(ctx, rec, s.recoveryAttachedTasks(ctx, rec)); strings.TrimSpace(probeDetail) != "" {
		detail = probeDetail
	}
	ladder := s.recoveryLadder()
	tier := rec.Tier
	label := s.recoveryTierLabel(tier)
	lastTier := tier >= len(ladder)-1
	if lastTier {
		s.notifyEvent(ctx, notify.EventEscalated, rec.GroupID, "", fmt.Sprintf("⏱️ 组级梯度恢复第 %d 档（%s）尝试失败（最后一档）：任务组 %s", tier+1, label, rec.GroupID),
			fmt.Sprintf("失败原因：%s\n最后一档 %s 执行完仍失败，已停止定时重试并进入全线暂停。", detail, label))
		if _, seq, err := s.engine.ExhaustGroupRecovery(ctx, rec.GroupID, detail, rec.Reason); err != nil {
			s.logger.Printf("exhaust group recovery %s: %v", rec.GroupID, err)
			return
		} else {
			_ = seq
		}
		s.publishNewEvents(ctx)
		s.notifyEvent(ctx, notify.EventEscalated, rec.GroupID, "", fmt.Sprintf("⛔ 组级梯度恢复 6 档耗尽：任务组 %s 全线暂停", rec.GroupID),
			fmt.Sprintf("最后一档 %s 执行后仍失败，已停止定时重试，本组后续任务派发已阻塞，等待人工在架构师对话中手动恢复（taskhub intervene）。", label))
		return
	}
	nextTier := tier + 1
	if nextTier >= len(ladder) {
		nextTier = len(ladder) - 1
	}
	nextAt := now.Add(ladder[nextTier])
	nextLabel := s.recoveryTierLabel(nextTier)
	if _, seq, err := s.engine.ScheduleRecoveryNext(ctx, rec.GroupID, nextTier, model.FormatTime(nextAt), detail, rec.Reason); err != nil {
		s.logger.Printf("schedule recovery next %s: %v", rec.GroupID, err)
		return
	} else {
		_ = seq
	}
	s.publishNewEvents(ctx)
	s.notifyEvent(ctx, notify.EventEscalated, rec.GroupID, "", fmt.Sprintf("⏱️ 组级梯度恢复第 %d 档（%s）尝试失败：任务组 %s", tier+1, label, rec.GroupID),
		fmt.Sprintf("失败原因：%s\n下次尝试时间：%s（第 %d 档 %s）", detail, model.FormatTime(nextAt), nextTier+1, nextLabel))
}

// finishRecoverySuccess 在任意档位成功后恢复全部挂靠任务、解除组级派发阻塞并推送成功通知
// （写明恢复成功时间与当初停下来的原因）。
func (s *Server) finishRecoverySuccess(ctx context.Context, rec *dag.GroupRecovery, detail string) {
	now := model.FormatTime(s.recoveryNow())
	reason := strings.TrimSpace(rec.Reason)
	restored, _, seq, err := s.engine.CompleteGroupRecovery(ctx, rec.GroupID, "recovered", reason)
	if err != nil {
		s.logger.Printf("complete group recovery %s: %v", rec.GroupID, err)
		return
	}
	s.publishNewEvents(ctx)
	ids := make([]string, 0, len(restored))
	for i := range restored {
		ids = append(ids, restored[i].TaskID)
		if strings.TrimSpace(restored[i].SessionID) != "" &&
			restored[i].Status != model.StatusDone && restored[i].Status != model.StatusCancelled {
			s.publishWakeWithOptions(&restored[i], string(restored[i].Status), seq,
				fmt.Sprintf("[组级梯度恢复] 任务组 %s 已恢复成功（%s），请继续推进任务 %s。", rec.GroupID, now, restored[i].TaskID), false)
		}
	}
	s.publishNewEvents(ctx)
	body := fmt.Sprintf("恢复成功时间：%s\n当初停下来的原因：%s", now, firstNonEmpty(reason, "-"))
	if strings.TrimSpace(detail) != "" {
		body += "\n恢复判据：" + strings.TrimSpace(detail)
	}
	if len(ids) > 0 {
		body += "\n已自动恢复挂靠任务：" + strings.Join(ids, "、")
	}
	s.notifyEvent(ctx, notify.EventEscalated, rec.GroupID, "", fmt.Sprintf("✅ 组级梯度恢复成功：任务组 %s", rec.GroupID), body)
}

// classifyQuotaError 识别额度/配额耗尽类错误；系统绝不擅自切换模型，直接暂停待人工。
func classifyQuotaError(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return false
	}
	for _, needle := range []string{
		"quota", "insufficient balance", "insufficient_quota", "余额不足",
		"额度", "配额", "billing", "credit", "payment required", "402",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// classifyNetworkOrProviderError 识别网络不可达/Provider 服务不可用类错误。
func classifyNetworkOrProviderError(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return false
	}
	for _, needle := range []string{
		"network", "timeout", "timed out", "deadline exceeded", "connection refused",
		"connection reset", "no such host", "dns", "unreachable", "broken pipe",
		"bad gateway", "service unavailable", "gateway timeout", "502", "503", "504",
		"provider unavailable", "provider is unavailable", "provider error", "overloaded",
		"econnrefused", "econnreset", "etimedout", "socket hang up", "eof",
		"网络", "超时", "连接被拒绝", "连接重置", "无法连接", "服务不可用",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// classifyRepetitionError 识别上下文污染/重复退化类错误。
func classifyRepetitionError(text string) bool {
	lower := strings.ToLower(strings.TrimSpace(text))
	if lower == "" {
		return false
	}
	for _, needle := range []string{
		"repetition", "repeated", "degenerat", "looping", "loop detected",
		"context pollution", "context polluted", "same output", "stuck in loop",
		"重复", "退化", "污染", "循环",
	} {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// startGroupBackoff 为由网络/Provider 故障的任务触发或挂靠任务组唯一梯度恢复器。
func (s *Server) startGroupBackoff(ctx context.Context, task *model.Task, reason string) (*dag.GroupRecovery, error) {
	if task == nil {
		return nil, nil
	}
	trimmedReason := strings.TrimSpace(reason)
	if trimmedReason == "" {
		trimmedReason = "网络不可达或 Provider 服务不可用"
	}
	existing, err := s.engine.GetGroupRecovery(ctx, task.GroupID)
	if err != nil {
		return nil, err
	}
	state := dag.GroupRecoveryActive
	nextAttemptAt := ""
	if existing != nil {
		state = existing.State
		if state == dag.GroupRecoveryActive {
			nextAttemptAt = existing.NextAttemptAt
		}
	} else {
		ladder := s.recoveryLadder()
		firstDelay := defaultRecoveryLadder[0]
		if len(ladder) > 0 {
			firstDelay = ladder[0]
		}
		nextAttemptAt = model.FormatTime(s.recoveryNow().Add(firstDelay))
	}
	alreadyAttached := existing != nil && recoveryHasAttached(existing, task.TaskID)
	rec, created, seq, err := s.engine.StartGroupRecovery(ctx, dag.StartGroupRecoveryInput{
		GroupID:       task.GroupID,
		TaskID:        task.TaskID,
		State:         state,
		Reason:        trimmedReason,
		LastError:     trimmedReason,
		NextAttemptAt: nextAttemptAt,
	})
	if err != nil {
		return nil, err
	}
	if seq > 0 {
		s.publishNewEvents(ctx)
	}
	if created {
		body := fmt.Sprintf("触发原因：%s\n故障任务：%s\n已暂停该故障任务并阻塞本组尚未开启的后续任务；同组其它正在运行的任务不被强杀。\n固定梯度：%s\n首次尝试时间：%s",
			trimmedReason, task.TaskID, s.recoveryLadderText(), nextAttemptAt)
		s.notifyEvent(ctx, notify.EventEscalated, task.GroupID, task.TaskID,
			fmt.Sprintf("🌐 网络/Provider 不可用：任务组 %s 进入组级梯度恢复", task.GroupID), body)
	} else if !alreadyAttached {
		s.notifyEvent(ctx, notify.EventEscalated, task.GroupID, task.TaskID,
			fmt.Sprintf("🔗 任务已挂靠组级梯度恢复器：任务组 %s", task.GroupID),
			fmt.Sprintf("故障任务：%s\n触发原因：%s\n本组已存在唯一恢复器（状态 %s），不再重复创建定时器，直接等待统一恢复。", task.TaskID, trimmedReason, rec.State))
	}
	return rec, nil
}

// pauseGroupForQuota 在检测到额度/配额耗尽时暂停当前任务、阻塞后续派发并推送人工，
// 绝不自动切换模型或供应商。
func (s *Server) pauseGroupForQuota(ctx context.Context, task *model.Task, reason string) (*dag.GroupRecovery, error) {
	if task == nil {
		return nil, nil
	}
	trimmedReason := strings.TrimSpace(reason)
	if trimmedReason == "" {
		trimmedReason = "额度/配额耗尽"
	}
	existing, err := s.engine.GetGroupRecovery(ctx, task.GroupID)
	if err != nil {
		return nil, err
	}
	already := existing != nil && existing.State == dag.GroupRecoveryQuotaPaused && recoveryHasAttached(existing, task.TaskID)
	rec, created, seq, err := s.engine.StartGroupRecovery(ctx, dag.StartGroupRecoveryInput{
		GroupID:   task.GroupID,
		TaskID:    task.TaskID,
		State:     dag.GroupRecoveryQuotaPaused,
		Reason:    "额度/配额耗尽：" + trimmedReason,
		LastError: trimmedReason,
	})
	if err != nil {
		return nil, err
	}
	if seq > 0 {
		s.publishNewEvents(ctx)
	}
	if created || !already {
		s.notifyEvent(ctx, notify.EventEscalated, task.GroupID, task.TaskID,
			fmt.Sprintf("💳 额度/配额耗尽：任务组 %s 已暂停待人工", task.GroupID),
			fmt.Sprintf("故障任务：%s\n原因：%s\n系统不会擅自切换模型或供应商；已阻塞本组未开启的后续任务。\n请人工在架构师对话中使用 taskhub intervene 指定 reassign（换模型/供应商）或 resume 恢复。", task.TaskID, trimmedReason))
	}
	return rec, nil
}

func recoveryHasAttached(rec *dag.GroupRecovery, taskID string) bool {
	if rec == nil {
		return false
	}
	for _, entry := range rec.AttachedTasks {
		if entry.TaskID == taskID {
			return true
		}
	}
	return false
}

// groupRecoveryBlocked 返回阻塞本组派发的恢复器；不存在或已解除时返回 nil。
func (s *Server) groupRecoveryBlocked(ctx context.Context, groupID string) *dag.GroupRecovery {
	if strings.TrimSpace(groupID) == "" {
		return nil
	}
	rec, err := s.engine.GroupRecoveryBlocking(ctx, groupID)
	if err != nil || rec == nil {
		return nil
	}
	switch rec.State {
	case dag.GroupRecoveryActive, dag.GroupRecoveryExhausted, dag.GroupRecoveryQuotaPaused:
		return rec
	}
	return nil
}
