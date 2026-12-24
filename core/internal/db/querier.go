package db

import (
	"context"
	"database/sql"
)

// querier 收敛 *sql.DB 与 *sql.Tx 的公共方法，使同一段读语句既能在事务内复用，
// 也能在只读查询里直接用连接池执行，避免为两种上下文各写一遍 SQL。
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}
