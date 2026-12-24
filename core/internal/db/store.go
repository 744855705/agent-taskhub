// Package db 提供 TaskHub 的 SQLite 持久层：唯一真值源，WAL + synchronous=FULL。
//
// 所有写操作都由 dag.Engine 在单个事务内调用（见 Tx 上的 helper），以保证
// 「状态跃迁 + 审批裁决 + 事件追加」三者原子落盘，断电不留半态。
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	_ "modernc.org/sqlite" // 纯 Go 驱动，注册方言名 "sqlite"，零 CGO
)

// driverName 是 modernc.org/sqlite 注册的方言名（不是 "sqlite3"）。
const driverName = "sqlite"

// maxDeliveries 是投递台账的保留条数上限，超出后清理最旧记录。
const maxDeliveries = 200

// Store 是 SQLite 连接池的持有者。
//
// MaxOpenConns 固定为 1：SQLite 单写者模型下，多连接极易在并发事务上撞 SQLITE_BUSY，
// 收敛成单连接后由 database/sql 自身排队，配合 busy_timeout 双保险。
type Store struct {
	db   *sql.DB
	path string
}

// Open 打开（或创建）数据库，应用 WAL 等 PRAGMA 并幂等建表。
func Open(dbPath string) (*Store, error) {
	if strings.TrimSpace(dbPath) == "" {
		return nil, errors.New("db: empty database path")
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return nil, fmt.Errorf("db: resolve path %q: %w", dbPath, err)
	}
	if dir := filepath.Dir(abs); dir != "" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("db: create parent dir %q: %w", dir, err)
		}
	}
	handle, err := sql.Open(driverName, abs)
	if err != nil {
		return nil, fmt.Errorf("db: open %q: %w", abs, err)
	}
	handle.SetMaxOpenConns(1)
	handle.SetMaxIdleConns(1)
	store := &Store{db: handle, path: abs}
	if err := store.applyPragmas(); err != nil {
		_ = handle.Close()
		return nil, err
	}
	if err := store.migrate(); err != nil {
		_ = handle.Close()
		return nil, err
	}
	return store, nil
}

// applyPragmas 逐条设置连接级 PRAGMA。
//
// 注意 busy_timeout 与 foreign_keys 是「每连接」生效的，MaxOpenConns(1) 下
// 单连接即可覆盖全部事务；journal_mode=WAL 则是持久化到数据库文件的属性。
func (s *Store) applyPragmas() error {
	pragmas := []string{
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=FULL;",
		"PRAGMA foreign_keys=ON;",
		"PRAGMA busy_timeout=5000;",
	}
	for _, stmt := range pragmas {
		// journal_mode 会返回一行结果，必须用 Query 消费掉，否则连接可能残留未读结果。
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("db: apply %q: %w", stmt, err)
		}
	}
	var mode string
	if err := s.db.QueryRow("PRAGMA journal_mode;").Scan(&mode); err != nil {
		return fmt.Errorf("db: read journal_mode: %w", err)
	}
	if !strings.EqualFold(mode, "wal") {
		return fmt.Errorf("db: expected journal_mode=wal, got %q", mode)
	}
	return nil
}

// migrate 幂等建表；DDL 与索引全部 IF NOT EXISTS，重启不会被破坏。
func (s *Store) migrate() error {
	for _, stmt := range schema {
		if _, err := s.db.Exec(stmt); err != nil {
			return fmt.Errorf("db: migrate: %w (statement: %s)", err, stmt)
		}
	}
	return nil
}

// Close 关闭底层连接。
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

// DB 暴露底层连接，供上层事务与只读查询使用。
func (s *Store) DB() *sql.DB { return s.db }

// Path 返回数据库文件的绝对路径（日志与看板展示用）。
func (s *Store) Path() string { return s.path }

// InTx 在单个事务内执行 fn，fn 返回错误则整体回滚。
//
// dag.Engine 的所有写操作都经由此入口，确保「状态跃迁 + 事件追加」原子提交。
func (s *Store) InTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("db: begin tx: %w", err)
	}
	if err := fn(tx); err != nil {
		if rbErr := tx.Rollback(); rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			return fmt.Errorf("%w (rollback also failed: %v)", err, rbErr)
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("db: commit tx: %w", err)
	}
	return nil
}
