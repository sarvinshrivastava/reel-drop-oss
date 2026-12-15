package db

import (
	"context"
	"database/sql"
)

// Querier: the statement surface shared by *sql.DB, *sql.Tx and *sql.Conn.
type Querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// NoCancel runs every statement under context.WithoutCancel: SQLite writes
// are never aborted half-way by a request or shutdown cancellation
// (statements are synchronous and uninterruptible).
type NoCancel struct{ Q Querier }

func (n NoCancel) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	return n.Q.ExecContext(context.WithoutCancel(ctx), query, args...)
}

func (n NoCancel) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	return n.Q.QueryContext(context.WithoutCancel(ctx), query, args...)
}

func (n NoCancel) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	return n.Q.QueryRowContext(context.WithoutCancel(ctx), query, args...)
}
