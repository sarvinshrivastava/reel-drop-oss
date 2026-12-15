package app

import (
	"context"
	"encoding/json"
)

// Error-returning variants of the agent-token DB helpers in db.go. The db.go
// versions collapse "no rows" and "query failed" into the same nil/false,
// which the agent store must tell apart (X8, R3, X9). Same SQL as db.go.

// listAgentTokenRowsErr: every agent_tokens row in DB order; an empty table is
// an empty, non-nil slice, a query or scan failure is an error.
func listAgentTokenRowsErr(ctx context.Context) ([]AgentTokenRow, error) {
	q, release := dbFor(ctx)
	defer release()
	rows, err := q.QueryContext(ctx, "SELECT label, token_hash, scopes, created_at, rotated_at, revoked_at, last_used_at FROM agent_tokens ORDER BY created_at, label")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []AgentTokenRow{}
	for rows.Next() {
		var r AgentTokenRow
		if err := rows.Scan(&r.Label, &r.TokenHash, &r.Scopes, &r.CreatedAt, &r.RotatedAt, &r.RevokedAt, &r.LastUsedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// insertAgentTokenRowErr: a plain INSERT that surfaces the driver error
// (UNIQUE on label or token_hash), so the caller can map it to a 409.
// Scopes are stored as a JSON array, never "null" (R21).
func insertAgentTokenRowErr(ctx context.Context, label, tokenHash string, scopes []string, createdAt int64) error {
	scopesJSON, err := json.Marshal(nonNil(scopes))
	if err != nil {
		return err
	}
	q, release := dbFor(ctx)
	defer release()
	_, err = q.ExecContext(ctx, `INSERT INTO agent_tokens (label, token_hash, scopes, created_at) VALUES (?, ?, ?, ?)`,
		label, tokenHash, string(scopesJSON), createdAt)
	return err
}
