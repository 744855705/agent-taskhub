package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/744855705/agent-taskhub/core/internal/model"
)

// PruneOptions 控制一次过期数据清理的判定窗口与是否演练。
type PruneOptions struct {
	OlderThan time.Duration
	DryRun    bool
}

// PruneReport 汇总一次清理的统计结果。
type PruneReport struct {
	DryRun            bool
	Cutoff            string
	DeletedEvents     int64
	DeletedHelperRuns int64
	Checkpointed      bool
}

// eventsPruneWhere 只清理「归属终态任务组（done/abandoned）或无活跃组」的旧事件：
// 任何 staged/running 活跃组的事件一律保留。
const eventsPruneWhere = `created_at <> '' AND created_at < ? AND group_id NOT IN (
	SELECT group_id FROM groups WHERE status NOT IN ('done','abandoned')
)`

// helperRunsPruneWhere 只清理已进入终态且完成时间（缺失时回退开始时间）早于截止点的运行记录。
const helperRunsPruneWhere = `status IN ('ok','error','timeout','cancelled','needs_clarification')
	AND COALESCE(NULLIF(finished_at, ''), started_at) <> ''
	AND COALESCE(NULLIF(finished_at, ''), started_at) < ?`

// BackupTo 使用 SQLite VACUUM INTO 执行在线热备份。
//
// 先写同目录临时文件再原子替换目标，目标权限固定 0600，不会留下半截数据库；
// 目标路径不能为空且不能与当前数据库路径相同。
func (s *Store) BackupTo(ctx context.Context, destPath string) error {
	if s == nil || s.db == nil {
		return errors.New("db: store is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	trimmed := strings.TrimSpace(destPath)
	if trimmed == "" {
		return errors.New("db: backup destination path is empty")
	}
	absDest, err := filepath.Abs(trimmed)
	if err != nil {
		return fmt.Errorf("db: resolve backup destination %q: %w", destPath, err)
	}
	if filepath.Clean(absDest) == filepath.Clean(s.path) {
		return errors.New("db: backup destination must differ from the live database path")
	}
	dir := filepath.Dir(absDest)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("db: create backup parent dir %q: %w", dir, err)
	}
	tmp, err := os.CreateTemp(dir, ".taskhub-backup-*")
	if err != nil {
		return fmt.Errorf("db: create backup temp file: %w", err)
	}
	tmpName := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("db: close backup temp file: %w", err)
	}
	// VACUUM INTO 要求目标文件不存在。
	if err := os.Remove(tmpName); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("db: prepare backup temp path: %w", err)
	}
	success := false
	defer func() {
		if !success {
			_ = os.Remove(tmpName)
		}
	}()
	escaped := strings.ReplaceAll(tmpName, "'", "''")
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO '"+escaped+"'"); err != nil {
		return fmt.Errorf("db: vacuum into backup: %w", err)
	}
	if err := os.Chmod(tmpName, 0o600); err != nil {
		return fmt.Errorf("db: chmod backup %q: %w", tmpName, err)
	}
	if err := os.Rename(tmpName, absDest); err != nil {
		// Windows 上目标已存在时 rename 会失败，删掉旧目标后重试一次。
		if _, statErr := os.Stat(absDest); statErr == nil {
			if rmErr := os.Remove(absDest); rmErr != nil {
				return fmt.Errorf("db: replace backup destination %q: %w", absDest, rmErr)
			}
			if retryErr := os.Rename(tmpName, absDest); retryErr != nil {
				return fmt.Errorf("db: rename backup to %q: %w", absDest, retryErr)
			}
		} else {
			return fmt.Errorf("db: rename backup to %q: %w", absDest, err)
		}
	}
	success = true
	return nil
}

// PruneOldData 清理早于 now-OlderThan 的终态数据：
// 仅删除终态组/无活跃组的事件与终态 helper_runs，绝不触碰 staged/running 活跃组数据；
// DryRun=true 时只统计不修改数据库。
func (s *Store) PruneOldData(ctx context.Context, opts PruneOptions) (*PruneReport, error) {
	if s == nil || s.db == nil {
		return nil, errors.New("db: store is not initialized")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if opts.OlderThan <= 0 {
		return nil, errors.New("db: prune older-than must be positive")
	}
	cutoff := model.FormatTime(time.Now().UTC().Add(-opts.OlderThan))
	report := &PruneReport{DryRun: opts.DryRun, Cutoff: cutoff}

	if opts.DryRun {
		if err := s.db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM events WHERE "+eventsPruneWhere, cutoff).Scan(&report.DeletedEvents); err != nil {
			return nil, fmt.Errorf("db: count prunable events: %w", err)
		}
		if err := s.db.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM helper_runs WHERE "+helperRunsPruneWhere, cutoff).Scan(&report.DeletedHelperRuns); err != nil {
			return nil, fmt.Errorf("db: count prunable helper runs: %w", err)
		}
		return report, nil
	}

	err := s.InTx(ctx, func(tx *sql.Tx) error {
		eventResult, err := tx.ExecContext(ctx, "DELETE FROM events WHERE "+eventsPruneWhere, cutoff)
		if err != nil {
			return fmt.Errorf("db: delete old events: %w", err)
		}
		deletedEvents, err := eventResult.RowsAffected()
		if err != nil {
			return fmt.Errorf("db: count deleted events: %w", err)
		}
		helperResult, err := tx.ExecContext(ctx, "DELETE FROM helper_runs WHERE "+helperRunsPruneWhere, cutoff)
		if err != nil {
			return fmt.Errorf("db: delete old helper runs: %w", err)
		}
		deletedHelperRuns, err := helperResult.RowsAffected()
		if err != nil {
			return fmt.Errorf("db: count deleted helper runs: %w", err)
		}
		report.DeletedEvents = deletedEvents
		report.DeletedHelperRuns = deletedHelperRuns
		return nil
	})
	if err != nil {
		return nil, err
	}
	if report.DeletedEvents+report.DeletedHelperRuns > 0 {
		rows, err := s.db.QueryContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
		if err != nil {
			return report, fmt.Errorf("db: checkpoint after prune: %w", err)
		}
		var busy, logFrames, checkpointed int
		for rows.Next() {
			if err := rows.Scan(&busy, &logFrames, &checkpointed); err != nil {
				_ = rows.Close()
				return report, fmt.Errorf("db: scan checkpoint result: %w", err)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return report, fmt.Errorf("db: checkpoint after prune: %w", err)
		}
		if err := rows.Close(); err != nil {
			return report, fmt.Errorf("db: close checkpoint result: %w", err)
		}
		report.Checkpointed = true
	}
	return report, nil
}
