package db

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// RecordDelivery 写入一条出站投递台账，并把台账裁剪到最近 maxDeliveries 条。
//
// 写入与裁剪放在同一事务里：避免高并发下先删后插的窗口把刚写入的记录误删。
func (s *Store) RecordDelivery(ctx context.Context, d model.NotificationDelivery) (int64, error) {
	var id int64
	err := s.InTx(ctx, func(tx *sql.Tx) error {
		newID, err := insertDelivery(ctx, tx, d)
		if err != nil {
			return err
		}
		id = newID
		return trimDeliveries(ctx, tx)
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}

// insertDelivery 插入台账行并返回自增 ID；空 CreatedAt 自动补当前 UTC 时间。
func insertDelivery(ctx context.Context, q querier, d model.NotificationDelivery) (int64, error) {
	createdAt := d.CreatedAt
	if createdAt == "" {
		createdAt = model.Now()
	}
	success := 0
	if d.Success {
		success = 1
	}
	res, err := q.ExecContext(ctx,
		`INSERT INTO notification_deliveries
		 (event_seq, event_type, channel, target, success, error_code, error_msg, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		d.EventSeq, d.EventType, d.Channel, d.Target, success, d.ErrorCode, d.ErrorMsg, createdAt)
	if err != nil {
		return 0, fmt.Errorf("db: insert delivery: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("db: delivery last insert id: %w", err)
	}
	return id, nil
}

// trimDeliveries 删除除最近 maxDeliveries 条之外的最旧记录。
func trimDeliveries(ctx context.Context, q querier) error {
	_, err := q.ExecContext(ctx,
		`DELETE FROM notification_deliveries WHERE id NOT IN (
		   SELECT id FROM notification_deliveries ORDER BY id DESC LIMIT ?)
		`,
		maxDeliveries)
	if err != nil {
		return fmt.Errorf("db: trim deliveries: %w", err)
	}
	return nil
}

// ListDeliveries 按 ID 倒序返回最近 limit 条台账（limit <= 0 时默认 50）。
func (s *Store) ListDeliveries(ctx context.Context, limit int) ([]model.NotificationDelivery, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, event_seq, event_type, channel, target, success, error_code, error_msg, created_at
		 FROM notification_deliveries ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("db: list deliveries: %w", err)
	}
	defer func() { _ = rows.Close() }()

	out := make([]model.NotificationDelivery, 0, limit)
	for rows.Next() {
		var d model.NotificationDelivery
		var success int
		if err := rows.Scan(&d.ID, &d.EventSeq, &d.EventType, &d.Channel, &d.Target,
			&success, &d.ErrorCode, &d.ErrorMsg, &d.CreatedAt); err != nil {
			return nil, fmt.Errorf("db: scan delivery: %w", err)
		}
		d.Success = success != 0
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: iterate deliveries: %w", err)
	}
	return out, nil
}
