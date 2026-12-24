package model_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// TestTaskStatusValues 状态字面量必须与架构文档、DB 列值完全一致。
func TestTaskStatusValues(t *testing.T) {
	want := map[model.TaskStatus]string{
		model.StatusStaged:          "staged",
		model.StatusBlocked:         "blocked",
		model.StatusReady:           "ready",
		model.StatusPlanning:        "planning",
		model.StatusPendingApproval: "pending_approval",
		model.StatusPlanRejected:    "plan_rejected",
		model.StatusApproved:        "approved",
		model.StatusInProgress:      "in_progress",
		model.StatusPendingVerify:   "pending_verify",
		model.StatusRework:          "rework",
		model.StatusMerging:         "merging",
		model.StatusDone:            "done",
		model.StatusEscalated:       "escalated",
		model.StatusCancelled:       "cancelled",
	}
	if len(want) != 14 {
		t.Fatalf("expected 14 task statuses, got %d", len(want))
	}
	for status, literal := range want {
		if string(status) != literal {
			t.Fatalf("status %q literal mismatch: got %q", literal, string(status))
		}
		if status.String() != literal {
			t.Fatalf("String() mismatch for %q: got %q", literal, status.String())
		}
	}
}

// TestGroupStatusValues 组状态字面量校验。
func TestGroupStatusValues(t *testing.T) {
	for status, literal := range map[model.GroupStatus]string{
		model.GroupStaged:    "staged",
		model.GroupRunning:   "running",
		model.GroupDone:      "done",
		model.GroupAbandoned: "abandoned",
	} {
		if string(status) != literal {
			t.Fatalf("group status %q mismatch: got %q", literal, string(status))
		}
	}
}

// TestIsActiveDistinguishesOccupiedStates 只有施工中的状态算「已占用」。
func TestIsActiveDistinguishesOccupiedStates(t *testing.T) {
	occupied := []model.TaskStatus{
		model.StatusPlanning, model.StatusPendingApproval, model.StatusApproved,
		model.StatusInProgress, model.StatusPendingVerify, model.StatusMerging,
	}
	for _, s := range occupied {
		if !s.IsActive() {
			t.Fatalf("%s should be active", s)
		}
	}
	idle := []model.TaskStatus{
		model.StatusStaged, model.StatusBlocked, model.StatusReady,
		model.StatusPlanRejected, model.StatusRework, model.StatusDone,
		model.StatusEscalated, model.StatusCancelled,
	}
	for _, s := range idle {
		if s.IsActive() {
			t.Fatalf("%s should not be active", s)
		}
	}
}

// TestSentinelErrorsAreDistinct 7 个哨兵错误必须互不相等，且支持 errors.Is 包裹判定。
func TestSentinelErrorsAreDistinct(t *testing.T) {
	sentinels := []error{
		model.ErrCycleDetected, model.ErrUnknownDependency, model.ErrInvalidTransition,
		model.ErrDepsNotSatisfied, model.ErrAlreadyClaimed, model.ErrNotFound,
		model.ErrDuplicateID,
	}
	if len(sentinels) != 7 {
		t.Fatalf("expected 7 sentinel errors, got %d", len(sentinels))
	}
	for i := range sentinels {
		if sentinels[i] == nil {
			t.Fatalf("sentinel %d is nil", i)
		}
		for j := i + 1; j < len(sentinels); j++ {
			if errors.Is(sentinels[i], sentinels[j]) {
				t.Fatalf("sentinels %d and %d must be distinct", i, j)
			}
		}
		wrapped := fmt.Errorf("context: %w", sentinels[i])
		if !errors.Is(wrapped, sentinels[i]) {
			t.Fatalf("errors.Is must match wrapped sentinel %d", i)
		}
	}
}

// TestFormatTimeUsesRFC3339UTC 时间统一 UTC + RFC3339，空时间输出空串。
func TestFormatTimeUsesRFC3339UTC(t *testing.T) {
	if got := model.FormatTime(time.Time{}); got != "" {
		t.Fatalf("zero time must format to empty string, got %q", got)
	}
	sample := time.Date(2026, 12, 24, 15, 4, 5, 0, time.FixedZone("CST", 8*3600))
	got := model.FormatTime(sample)
	if got != "2026-12-24T07:04:05Z" {
		t.Fatalf("expected UTC RFC3339, got %q", got)
	}
	parsed, err := time.Parse(time.RFC3339, got)
	if err != nil {
		t.Fatalf("output must parse as RFC3339: %v", err)
	}
	if parsed.UTC() != sample.UTC() {
		t.Fatalf("round-trip changed the instant: %v vs %v", parsed.UTC(), sample.UTC())
	}
	if _, err := time.Parse(time.RFC3339, model.Now()); err != nil {
		t.Fatalf("Now() must be RFC3339: %v", err)
	}
}
