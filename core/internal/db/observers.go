package db

import (
	"context"
	"database/sql"
	"fmt"
	"sort"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// UpsertObserver 登记或刷新一个 watch 观察者（同 observer_id 覆盖心跳与状态）。
//
// 只覆盖可变字段，connected_at 仅在首次插入时保留初值，便于看板展示“挂了多久”。
func (s *Store) UpsertObserver(ctx context.Context, obs model.Observer) error {
	status := obs.Status
	if status == "" {
		status = model.ObserverActive
	}
	connectedAt := obs.ConnectedAt
	if connectedAt == "" {
		connectedAt = model.Now()
	}
	heartbeat := obs.LastHeartbeat
	if heartbeat == "" {
		heartbeat = connectedAt
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO observers (observer_id, task_id, kind, pid, session_id, status, connected_at, last_heartbeat)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT(observer_id) DO UPDATE SET
		   task_id        = excluded.task_id,
		   kind           = excluded.kind,
		   pid            = excluded.pid,
		   session_id     = excluded.session_id,
		   status         = excluded.status,
		   last_heartbeat = excluded.last_heartbeat`,
		obs.ObserverID, obs.TaskID, obs.Kind, obs.PID, obs.SessionID, status, connectedAt, heartbeat)
	if err != nil {
		return fmt.Errorf("db: upsert observer %q: %w", obs.ObserverID, err)
	}
	return nil
}

// DetachObserver 把观察者标记为 detached（进程退出不等于删除历史记录）。
func (s *Store) DetachObserver(ctx context.Context, observerID string) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE observers SET status = ? WHERE observer_id = ?`, model.ObserverDetached, observerID)
	if err != nil {
		return fmt.Errorf("db: detach observer %q: %w", observerID, err)
	}
	return nil
}

// DetachDeadObservers 清理失效 PID 的僵尸观察者，返回本轮摘除的条数。
//
// 只处理仍标记为 active 的记录：已 detached 的历史行保持原样，避免反复改写。
func (s *Store) DetachDeadObservers(ctx context.Context, isAlive func(pid int) bool) (int, error) {
	if isAlive == nil {
		return 0, fmt.Errorf("db: DetachDeadObservers requires a non-nil isAlive probe")
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT observer_id, pid FROM observers WHERE status = ?`, model.ObserverActive)
	if err != nil {
		return 0, fmt.Errorf("db: scan observers: %w", err)
	}
	type candidate struct {
		id  string
		pid int
	}
	var dead []candidate
	for rows.Next() {
		var c candidate
		if err := rows.Scan(&c.id, &c.pid); err != nil {
			_ = rows.Close()
			return 0, fmt.Errorf("db: scan observer row: %w", err)
		}
		if !isAlive(c.pid) {
			dead = append(dead, c)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, fmt.Errorf("db: iterate observers: %w", err)
	}
	_ = rows.Close()

	detached := 0
	for _, c := range dead {
		if err := s.DetachObserver(ctx, c.id); err != nil {
			return detached, err
		}
		detached++
	}
	return detached, nil
}

// ListObservers 返回观察者列表：taskID 非空时按任务过滤，为空返回全部记录（含已休眠）。
func (s *Store) ListObservers(ctx context.Context, taskID string) ([]model.Observer, error) {
	const cols = `SELECT observer_id, task_id, kind, pid, session_id, status, connected_at, last_heartbeat FROM observers`
	var (
		rows *sql.Rows
		err  error
	)
	if taskID == "" {
		rows, err = s.db.QueryContext(ctx, cols+` ORDER BY connected_at, observer_id`)
	} else {
		rows, err = s.db.QueryContext(ctx, cols+` WHERE task_id = ? ORDER BY connected_at, observer_id`, taskID)
	}
	if err != nil {
		return nil, fmt.Errorf("db: list observers: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := []model.Observer{}
	for rows.Next() {
		var o model.Observer
		if err := rows.Scan(&o.ObserverID, &o.TaskID, &o.Kind, &o.PID, &o.SessionID,
			&o.Status, &o.ConnectedAt, &o.LastHeartbeat); err != nil {
			return nil, fmt.Errorf("db: scan observer: %w", err)
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate observers: %w", err)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ObserverID < out[j].ObserverID })
	return out, nil
}
