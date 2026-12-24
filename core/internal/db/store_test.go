package db_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/744855705/agent-taskhub/core/internal/db"
	"github.com/744855705/agent-taskhub/core/internal/model"
)

// openStore 打开临时库；Cleanup 自动关闭。
func openStore(t *testing.T) *db.Store {
	t.Helper()
	store, err := db.Open(filepath.Join(t.TempDir(), "taskhub.db"))
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// TestOpenAppliesWALAndForeignKeys 打开后必须是 WAL + foreign_keys=ON。
func TestOpenAppliesWALAndForeignKeys(t *testing.T) {
	store := openStore(t)
	var journalMode string
	if err := store.DB().QueryRow("PRAGMA journal_mode;").Scan(&journalMode); err != nil {
		t.Fatalf("journal_mode: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("expected wal, got %q", journalMode)
	}
	var fk int
	if err := store.DB().QueryRow("PRAGMA foreign_keys;").Scan(&fk); err != nil {
		t.Fatalf("foreign_keys: %v", err)
	}
	if fk != 1 {
		t.Fatalf("expected foreign_keys=1, got %d", fk)
	}
}

// TestOpenCreatesParentDirectory 传入不存在的多级目录也必须自动创建。
func TestOpenCreatesParentDirectory(t *testing.T) {
	base := t.TempDir()
	deep := filepath.Join(base, "a", "b", "c", "taskhub.db")
	store, err := db.Open(deep)
	if err != nil {
		t.Fatalf("db.Open deep path: %v", err)
	}
	defer func() { _ = store.Close() }()
	if err := store.DB().Ping(); err != nil {
		t.Fatalf("ping: %v", err)
	}
}

// TestOpenRejectsEmptyPath 空路径是外部输入，必须显式拒绝。
func TestOpenRejectsEmptyPath(t *testing.T) {
	if _, err := db.Open("   "); err == nil {
		t.Fatal("expected error for blank db path, got nil")
	}
}

// TestRecordDeliveryKeepsOnlyLatest200 台账超限必须只保留最近 200 条。
func TestRecordDeliveryKeepsOnlyLatest200(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()
	const total = 205
	for i := 0; i < total; i++ {
		id, err := store.RecordDelivery(ctx, model.NotificationDelivery{
			EventSeq:  int64(i + 1),
			EventType: "escalated",
			Channel:   "wecom-webhook",
			Target:    "team",
			Success:   i%2 == 0,
		})
		if err != nil {
			t.Fatalf("RecordDelivery #%d: %v", i, err)
		}
		if id <= 0 {
			t.Fatalf("RecordDelivery #%d returned id %d", i, id)
		}
	}
	// 注意：limit<=0 会走默认 50，这里显式取大值才能观察到 200 条硬上限。
	rows, err := store.ListDeliveries(ctx, 1000)
	if err != nil {
		t.Fatalf("ListDeliveries: %v", err)
	}
	if len(rows) != 200 {
		t.Fatalf("expected 200 retained rows, got %d", len(rows))
	}
	// 倒序：首行必须是最新一条（event_seq=205），且 ID 严格递减。
	if rows[0].EventSeq != total {
		t.Fatalf("latest row event_seq = %d, want %d", rows[0].EventSeq, total)
	}
	for i := 1; i < len(rows); i++ {
		if rows[i].ID >= rows[i-1].ID {
			t.Fatalf("deliveries not in descending id order at %d: %d >= %d", i, rows[i].ID, rows[i-1].ID)
		}
	}
	if rows[0].Success != true {
		t.Fatalf("success flag lost: %+v", rows[0])
	}
}

// TestListDeliveriesDefaultLimit 默认 limit 为 50，显式 limit 生效。
func TestListDeliveriesDefaultLimit(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()
	for i := 0; i < 60; i++ {
		if _, err := store.RecordDelivery(ctx, model.NotificationDelivery{EventType: "task_done"}); err != nil {
			t.Fatalf("RecordDelivery: %v", err)
		}
	}
	def, err := store.ListDeliveries(ctx, 0)
	if err != nil {
		t.Fatalf("ListDeliveries default: %v", err)
	}
	if len(def) != 50 {
		t.Fatalf("default limit must be 50, got %d", len(def))
	}
	small, err := store.ListDeliveries(ctx, 7)
	if err != nil {
		t.Fatalf("ListDeliveries limited: %v", err)
	}
	if len(small) != 7 {
		t.Fatalf("explicit limit 7 expected, got %d", len(small))
	}
}

// TestObserverLifecycle upsert → 列表 → 按任务过滤 → detach。
func TestObserverLifecycle(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()
	obs := model.Observer{
		ObserverID: "obs-1", TaskID: "G001-T01", Kind: "watch", PID: 4242, SessionID: "sess-1",
		Status: model.ObserverActive,
	}
	if err := store.UpsertObserver(ctx, obs); err != nil {
		t.Fatalf("UpsertObserver: %v", err)
	}
	all, err := store.ListObservers(ctx, "")
	if err != nil {
		t.Fatalf("ListObservers all: %v", err)
	}
	if len(all) != 1 || all[0].Status != model.ObserverActive || all[0].PID != 4242 {
		t.Fatalf("unexpected observers: %+v", all)
	}
	filtered, err := store.ListObservers(ctx, "G001-T01")
	if err != nil || len(filtered) != 1 {
		t.Fatalf("filtered observers: len=%d err=%v", len(filtered), err)
	}
	none, err := store.ListObservers(ctx, "G999-T99")
	if err != nil || len(none) != 0 {
		t.Fatalf("expected no observers for unknown task, got %d err=%v", len(none), err)
	}
	if err := store.DetachObserver(ctx, "obs-1"); err != nil {
		t.Fatalf("DetachObserver: %v", err)
	}
	after, err := store.ListObservers(ctx, "G001-T01")
	if err != nil || len(after) != 1 || after[0].Status != model.ObserverDetached {
		t.Fatalf("detach did not persist: %+v err=%v", after, err)
	}
}

// TestDetachDeadObservers 只摘除探针判定为死亡的 active 观察者。
func TestDetachDeadObservers(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()
	for i, pid := range []int{1001, 1002, 1003} {
		if err := store.UpsertObserver(ctx, model.Observer{
			ObserverID: fmt.Sprintf("obs-%d", i),
			TaskID:     "G001-T01",
			PID:        pid,
			Status:     model.ObserverActive,
		}); err != nil {
			t.Fatalf("UpsertObserver: %v", err)
		}
	}
	// 坏样本反证：只有 1001 存活，另两个必须被摘除。
	dead, err := store.DetachDeadObservers(ctx, func(pid int) bool { return pid == 1001 })
	if err != nil {
		t.Fatalf("DetachDeadObservers: %v", err)
	}
	if dead != 2 {
		t.Fatalf("expected 2 detached observers, got %d", dead)
	}
	list, err := store.ListObservers(ctx, "G001-T01")
	if err != nil {
		t.Fatalf("ListObservers: %v", err)
	}
	active := 0
	for _, o := range list {
		if o.Status == model.ObserverActive {
			active++
			if o.PID != 1001 {
				t.Fatalf("alive observer wrongly kept dead pid %d", o.PID)
			}
		}
	}
	if active != 1 {
		t.Fatalf("expected exactly 1 active observer, got %d", active)
	}
	// nil 探针属于调用方错误，必须明确报错而不是静默全摘。
	if _, err := store.DetachDeadObservers(ctx, nil); err == nil {
		t.Fatal("nil isAlive probe must be rejected")
	}
}

// TestInTxRollsBackOnError 事务内返回错误必须整体回滚。
func TestInTxRollsBackOnError(t *testing.T) {
	store := openStore(t)
	ctx := context.Background()
	boom := fmt.Errorf("boom")
	err := store.InTx(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO notification_deliveries (event_type) VALUES (?)`, "rollback-me"); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("expected wrapped boom, got %v", err)
	}
	var n int
	if err := store.DB().QueryRow("SELECT COUNT(*) FROM notification_deliveries").Scan(&n); err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("rolled back transaction left %d rows", n)
	}
}
