package db

// SQLite layer. Access is synchronous on one
// connection; the layer pins one connection (SetMaxOpenConns(1)) and
// serializes access through dbMu, taken only by For/WithTx/WithFullSync
// (see the transactions section below).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"

	_ "modernc.org/sqlite" // registers the pure-Go "sqlite" database/sql driver
)

type Reel struct {
	ID                     string  `json:"id"`
	Status                 string  `json:"status"`
	Caption                *string `json:"caption"`
	Filename               *string `json:"filename"`
	StoredName             *string `json:"stored_name"`
	SourceURL              *string `json:"source_url"`
	SizeBytes              *int64  `json:"size_bytes"`
	IgContainerID          *string `json:"ig_container_id"`
	IgMediaID              *string `json:"ig_media_id"`
	Permalink              *string `json:"permalink"`
	ShareToFeed            int64   `json:"share_to_feed"`
	CoverURL               *string `json:"cover_url"`
	ThumbOffsetMs          *int64  `json:"thumb_offset_ms"`
	Error                  *string `json:"error"`
	Uploader               *string `json:"uploader"`
	CreatedAt              int64   `json:"created_at"`
	PublishedAt            *int64  `json:"published_at"`
	PublishAt              *int64  `json:"publish_at"`
	UpdatedAt              int64   `json:"updated_at"`
	Account                *string `json:"account"`
	IgEdgeMediaID          *string `json:"ig_edge_media_id"`
	TerminalAt             *int64  `json:"terminal_at"`
	IgDeleted              *int64  `json:"ig_deleted"`
	PublishSentAt          *int64  `json:"publish_sent_at"`
	PublishMarkerContainer *string `json:"publish_marker_container"`
	LiveUnconfirmed        *int64  `json:"live_unconfirmed"`
	ProcessingSince        *int64  `json:"processing_since"`
	Resumed                *int64  `json:"resumed"`
	ResumeAnchorAt         *int64  `json:"resume_anchor_at"`
	TrialStrategy          *string `json:"trial_strategy"`
}

// Explicit column list (never SELECT *: ALTER TABLE migrations append
// columns, so column order differs between old and fresh DBs).
const reelColumns = `id, status, caption, filename, stored_name, source_url, size_bytes,
	ig_container_id, ig_media_id, permalink, share_to_feed, cover_url, thumb_offset_ms,
	error, uploader, created_at, published_at, publish_at, updated_at,
	account, ig_edge_media_id, terminal_at, ig_deleted, publish_sent_at,
	publish_marker_container, live_unconfirmed, processing_since, resumed, resume_anchor_at,
	trial_strategy`

var terminalStatuses = map[string]bool{"published": true, "failed": true, "deleted": true}

var (
	mainDB *sql.DB
	dbMu   sync.Mutex
)

func OpenSqlite(path string) (*sql.DB, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=auto_vacuum(INCREMENTAL)&_txlock=immediate", path)
	h, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	h.SetMaxOpenConns(1)
	if err := h.PingContext(context.Background()); err != nil {
		return nil, err
	}
	EnsureIncrementalVacuum(h, path)
	return h, nil
}

// One-time conversion of a pre-existing NONE database. Never fatal.
func EnsureIncrementalVacuum(h *sql.DB, path string) {
	var mode int64
	if err := h.QueryRowContext(context.Background(), "PRAGMA auto_vacuum").Scan(&mode); err != nil {
		return
	}
	if mode == 2 {
		return
	}
	if _, err := h.ExecContext(context.Background(), "VACUUM"); err != nil {
		logWarn("[db] %s: auto_vacuum conversion failed (retried next boot): %s", path, err.Error())
		return
	}
	logInfo("[db] %s: converted to auto_vacuum=INCREMENTAL", path)
}

// Open opens (and migrates) the main reel-drop DB at path.
func Open(path string) error {
	h, err := OpenSqlite(path)
	if err != nil {
		return err
	}
	mainDB = h
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS reels (
			id            TEXT PRIMARY KEY,
			status        TEXT NOT NULL,
			caption       TEXT,
			filename      TEXT,
			stored_name   TEXT,
			source_url    TEXT,
			size_bytes    INTEGER,
			ig_container_id TEXT,
			ig_media_id   TEXT,
			permalink     TEXT,
			share_to_feed INTEGER NOT NULL DEFAULT 1,
			cover_url     TEXT,
			thumb_offset_ms INTEGER,
			error         TEXT,
			uploader      TEXT,
			created_at    INTEGER NOT NULL,
			published_at  INTEGER,
			publish_at    INTEGER,
			updated_at    INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_reels_created ON reels(created_at DESC)`,
		`CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT)`,
	}
	for _, s := range stmts {
		if _, err := mainDB.ExecContext(context.Background(), s); err != nil {
			return err
		}
	}
	cols := map[string]bool{}
	rows, err := mainDB.QueryContext(context.Background(), "PRAGMA table_info(reels)")
	if err != nil {
		return err
	}
	for rows.Next() {
		var cid int64
		var name, ctype string
		var notnull, pk int64
		var dflt any
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err == nil {
			cols[name] = true
		}
	}
	_ = rows.Close()
	for _, col := range []string{
		"uploader TEXT", "publish_at INTEGER", "account TEXT", "ig_edge_media_id TEXT",
		"terminal_at INTEGER", "ig_deleted INTEGER", "publish_sent_at INTEGER",
		"publish_marker_container TEXT", "live_unconfirmed INTEGER",
		"processing_since INTEGER", "resumed INTEGER", "resume_anchor_at INTEGER",
		"trial_strategy TEXT",
	} {
		name := strings.Split(col, " ")[0]
		if !cols[name] {
			if _, err := mainDB.ExecContext(context.Background(), "ALTER TABLE reels ADD COLUMN "+col); err != nil {
				return err
			}
		}
	}
	// Boot-idempotent marker backfills.
	if _, err := mainDB.ExecContext(context.Background(), `UPDATE reels SET publish_sent_at = created_at
		WHERE ig_container_id IS NOT NULL AND ig_media_id IS NULL AND status IN ('processing','failed')
		  AND (publish_sent_at IS NULL
		       OR (publish_sent_at = 0 AND ig_container_id IS NOT publish_marker_container))`); err != nil {
		return err
	}
	if _, err := mainDB.ExecContext(context.Background(), `UPDATE reels SET terminal_at = updated_at
		WHERE terminal_at IS NULL AND status IN ('published','failed','deleted')`); err != nil {
		return err
	}
	stmts2 := []string{
		`CREATE INDEX IF NOT EXISTS idx_reels_terminal ON reels(status, terminal_at)`,
		`CREATE TABLE IF NOT EXISTS retired_labels (label TEXT PRIMARY KEY, retired_at INTEGER NOT NULL)`,
		`CREATE INDEX IF NOT EXISTS idx_reels_status_publish ON reels(status, publish_at)`,
		`CREATE INDEX IF NOT EXISTS idx_reels_uploader ON reels(uploader)`,
		`CREATE INDEX IF NOT EXISTS idx_reels_published_stats ON reels(status, published_at, publish_at, created_at)`,
		`CREATE INDEX IF NOT EXISTS idx_reels_status_created ON reels(status, created_at)`,
		`CREATE TABLE IF NOT EXISTS idempotency_keys (
			agent       TEXT NOT NULL,
			key         TEXT NOT NULL,
			fingerprint TEXT NOT NULL,
			nonce       TEXT NOT NULL,
			reel_id     TEXT,
			created_at  INTEGER NOT NULL,
			PRIMARY KEY (agent, key)
		)`,
		`DELETE FROM idempotency_keys WHERE reel_id IS NULL`,
		`CREATE TABLE IF NOT EXISTS agent_tokens (
			label        TEXT PRIMARY KEY,
			token_hash   TEXT NOT NULL UNIQUE,
			scopes       TEXT NOT NULL DEFAULT '[]',
			created_at   INTEGER NOT NULL,
			rotated_at   INTEGER,
			revoked_at   INTEGER,
			last_used_at INTEGER
		)`,
	}
	for _, s := range stmts2 {
		if _, err := mainDB.ExecContext(context.Background(), s); err != nil {
			return err
		}
	}
	return nil
}

// ── transactions: the DB handle travels in the context (plan §2.1) ─────────
//
// Statements are synchronous and uninterruptible, and nested
// helpers simply run inside the caller's transaction. The layer keeps that:
//   - For(ctx) returns the handle stored in ctx by WithTx/WithFullSync with
//     no locking; otherwise it takes dbMu and returns the pool. No helper ever
//     locks dbMu itself, so a helper called inside a transaction can never
//     re-lock it (X1: the delivered port re-locked dbMu and hung).
//   - every statement runs under context.WithoutCancel (NoCancel), so a client
//     disconnect or a shutdown signal never aborts a write half-way.
//   - a ctx that carries a handle never crosses a goroutine boundary.
// mainDB is referenced only in this file.

type dbScopeKind int

const (
	scopeTx dbScopeKind = iota + 1
	scopeConn
)

type dbScope struct {
	q            Querier
	kind         dbScopeKind
	rollbackOnly bool // set by a failed nested WithTx; same goroutine only
}

type handleKey struct{}

func scopeOf(ctx context.Context) *dbScope {
	sc, _ := ctx.Value(handleKey{}).(*dbScope)
	return sc
}

var (
	ErrRolledBack   = errors.New("transaction rolled back: a nested step failed")
	ErrTxInFullSync = errors.New("withTx called inside withFullSync")
	ErrFullSyncInTx = errors.New("withFullSync called inside a transaction")
)

// For returns the querier for ctx and its release func. Inside a
// WithTx/WithFullSync scope it is that scope's tx/conn (no locking); else
// dbMu is taken and released by release(). Always `defer release()`.
func For(ctx context.Context) (Querier, func()) {
	if sc := scopeOf(ctx); sc != nil {
		return NoCancel{sc.q}, func() {}
	}
	dbMu.Lock()
	return NoCancel{mainDB}, dbMu.Unlock
}

// WithTx runs fn in one SQLite transaction (BEGIN IMMEDIATE via the DSN's
// _txlock), all-or-nothing on error or panic. Nested calls run in the outer
// transaction; a nested error marks it rollback-only and is returned, so the
// outer one rolls back too (and returns ErrRolledBack if its fn ignored it).
func WithTx(ctx context.Context, fn func(ctx context.Context) error) error {
	if sc := scopeOf(ctx); sc != nil {
		if sc.kind == scopeConn {
			return ErrTxInFullSync
		}
		if err := fn(ctx); err != nil {
			sc.rollbackOnly = true
			return err
		}
		return nil
	}
	dbMu.Lock()
	defer dbMu.Unlock()
	tx, err := mainDB.BeginTx(context.WithoutCancel(ctx), nil)
	if err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback() // also on panic; the panic keeps propagating
		}
	}()
	sc := &dbScope{q: tx, kind: scopeTx}
	if err := fn(context.WithValue(ctx, handleKey{}, sc)); err != nil {
		return err
	}
	if sc.rollbackOnly {
		return ErrRolledBack
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	committed = true
	return nil
}

// WithFullSync runs fn with synchronous=FULL on one pinned connection (the
// publish marker must survive a power cut). Refused inside a transaction
// (ErrFullSyncInTx). The pragma is reset to NORMAL even after an error or a
// panic, and the connection goes back to the pool.
func WithFullSync(ctx context.Context, fn func(ctx context.Context) error) error {
	if sc := scopeOf(ctx); sc != nil {
		if sc.kind == scopeTx {
			return ErrFullSyncInTx
		}
		return fn(ctx)
	}
	dbMu.Lock()
	defer dbMu.Unlock()
	base := context.WithoutCancel(ctx)
	conn, err := mainDB.Conn(base)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(base, "PRAGMA synchronous = FULL"); err != nil {
		return err
	}
	defer func() { _, _ = conn.ExecContext(base, "PRAGMA synchronous = NORMAL") }()
	return fn(context.WithValue(ctx, handleKey{}, &dbScope{q: conn, kind: scopeConn}))
}

// ── agent tokens ───────────────────────────────────────────────────────────

type AgentTokenRow struct {
	Label      string `json:"label"`
	TokenHash  string `json:"token_hash"`
	Scopes     string `json:"scopes"`
	CreatedAt  int64  `json:"created_at"`
	RotatedAt  *int64 `json:"rotated_at"`
	RevokedAt  *int64 `json:"revoked_at"`
	LastUsedAt *int64 `json:"last_used_at"`
}

func ListAgentTokenRows(ctx context.Context) []AgentTokenRow {
	q, release := For(ctx)
	defer release()
	rows, err := q.QueryContext(ctx, "SELECT label, token_hash, scopes, created_at, rotated_at, revoked_at, last_used_at FROM agent_tokens ORDER BY created_at, label")
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []AgentTokenRow
	for rows.Next() {
		var r AgentTokenRow
		if err := rows.Scan(&r.Label, &r.TokenHash, &r.Scopes, &r.CreatedAt, &r.RotatedAt, &r.RevokedAt, &r.LastUsedAt); err == nil {
			out = append(out, r)
		}
	}
	return out
}

func InsertAgentTokenRow(ctx context.Context, label, tokenHash string, scopes []string, createdAt int64, ignoreExisting bool) bool {
	scopesJSON, _ := json.Marshal(nonNil(scopes)) // "[]", never "null" (R21)
	verb := "INSERT "
	if ignoreExisting {
		verb = "INSERT OR IGNORE "
	}
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx, verb+`INTO agent_tokens (label, token_hash, scopes, created_at) VALUES (?, ?, ?, ?)`,
		label, tokenHash, string(scopesJSON), createdAt)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func SetAgentTokenScopes(ctx context.Context, label string, scopes []string) bool {
	scopesJSON, _ := json.Marshal(nonNil(scopes)) // "[]", never "null" (R21)
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx, "UPDATE agent_tokens SET scopes = ? WHERE label = ? AND revoked_at IS NULL", string(scopesJSON), label)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func SetAgentTokenHash(ctx context.Context, label, hash string, at int64) bool {
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx, "UPDATE agent_tokens SET token_hash = ?, rotated_at = ? WHERE label = ? AND revoked_at IS NULL", hash, at, label)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func RevokeAgentTokenRow(ctx context.Context, label string, at int64) {
	q, release := For(ctx)
	defer release()
	_, _ = q.ExecContext(ctx, "UPDATE agent_tokens SET revoked_at = COALESCE(revoked_at, ?) WHERE label = ?", at, label)
}

func TouchAgentTokenRow(ctx context.Context, label string, at int64) {
	q, release := For(ctx)
	defer release()
	_, _ = q.ExecContext(ctx, "UPDATE agent_tokens SET last_used_at = ? WHERE label = ?", at, label)
}

func UploaderLabelInUse(ctx context.Context, label string) bool {
	q, release := For(ctx)
	defer release()
	var one int64
	if err := q.QueryRowContext(ctx, "SELECT 1 FROM reels WHERE uploader = ? LIMIT 1", label).Scan(&one); err == nil {
		return true
	}
	if err := q.QueryRowContext(ctx, "SELECT 1 FROM retired_labels WHERE label = ?", label).Scan(&one); err == nil {
		return true
	}
	return false
}

// ── reels CRUD ─────────────────────────────────────────────────────────────

type ReelInsert struct {
	ID            string
	Caption       *string
	Filename      *string
	StoredName    *string
	SourceURL     *string
	SizeBytes     *int64
	ShareToFeed   bool
	CoverURL      *string
	ThumbOffsetMs *int64
	Uploader      string
	Account       *string
	Status        string // "processing" (default), "queued", "scheduled"
	PublishAt     *int64
	TrialStrategy *string
}

func InsertReel(ctx context.Context, r ReelInsert) error {
	now := nowMs()
	status := r.Status
	if status == "" {
		status = "processing"
	}
	var processingSince any
	if status == "processing" {
		processingSince = now
	}
	share := int64(0)
	if r.ShareToFeed {
		share = 1
	}
	q, release := For(ctx)
	defer release()
	_, err := q.ExecContext(ctx,
		`INSERT INTO reels (id, status, caption, filename, stored_name, source_url,
		                    size_bytes, share_to_feed, cover_url, thumb_offset_ms,
		                    uploader, account, publish_at, processing_since, created_at, updated_at,
		                    trial_strategy)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		r.ID, status, r.Caption, r.Filename, r.StoredName, r.SourceURL,
		r.SizeBytes, share, r.CoverURL, r.ThumbOffsetMs, r.Uploader,
		r.Account, r.PublishAt, processingSince, now, now, r.TrialStrategy)
	return err
}

func scanReel(s interface{ Scan(...any) error }) (*Reel, error) {
	var r Reel
	err := s.Scan(&r.ID, &r.Status, &r.Caption, &r.Filename, &r.StoredName, &r.SourceURL,
		&r.SizeBytes, &r.IgContainerID, &r.IgMediaID, &r.Permalink, &r.ShareToFeed, &r.CoverURL,
		&r.ThumbOffsetMs, &r.Error, &r.Uploader, &r.CreatedAt, &r.PublishedAt, &r.PublishAt,
		&r.UpdatedAt, &r.Account, &r.IgEdgeMediaID, &r.TerminalAt, &r.IgDeleted, &r.PublishSentAt,
		&r.PublishMarkerContainer, &r.LiveUnconfirmed, &r.ProcessingSince, &r.Resumed, &r.ResumeAnchorAt, &r.TrialStrategy)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// GetReelE: the reel, (nil, nil) when it does not exist, or the DB error
// (X18: a DB fault is returned as an error — it is a 500, never a "not found").
func GetReelE(ctx context.Context, id string) (*Reel, error) {
	q, release := For(ctx)
	defer release()
	r, err := scanReel(q.QueryRowContext(ctx, "SELECT "+reelColumns+" FROM reels WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return r, nil
}

// ReelsByMediaID: every reel row whose Instagram media id is mediaID. A DB fault is returned, never read as "no rows".
func ReelsByMediaID(ctx context.Context, mediaID string) ([]*Reel, error) {
	q, release := For(ctx)
	defer release()
	rows, err := q.QueryContext(ctx, "SELECT "+reelColumns+" FROM reels WHERE ig_media_id = ?", mediaID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*Reel
	for rows.Next() {
		r, err := scanReel(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetReel: GetReelE for callers that treat a fault like a missing row; the
// fault is logged, never swallowed. Use GetReelE where a 500 is the answer.
func GetReel(ctx context.Context, id string) *Reel {
	r, err := GetReelE(ctx, id)
	if err != nil {
		logError("[db] reading reel %s failed: %s", id, redact(err.Error()))
		return nil
	}
	return r
}

// queryReels runs a reel SELECT on q (the caller holds its For scope).
func queryReels(ctx context.Context, q Querier, query string, args ...any) []*Reel {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []*Reel
	for rows.Next() {
		r, err := scanReel(rows)
		if err != nil {
			logError("[db] unreadable reel row skipped: %s", redact(err.Error()))
			continue
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		logError("[db] reel query failed mid-read: %s", redact(err.Error()))
	}
	return out
}

type ReelFilter struct {
	Statuses     []string
	Account      *string
	Accounts     []string // non-nil = scope filter
	Uploader     *string  // nil value pointed-to = rows with NO uploader; use UploaderSet
	UploaderSet  bool
	UploaderNull bool
	PublishFrom  *int64
	PublishTo    *int64
	Trial        *bool // nil = no filter; true = trial reels only, false = non-trial only
	Limit        int64
	After        *struct {
		V  int64
		ID string
	}
}

// ReelListMode: "scheduled" mode lists exactly status=scheduled, next-to-go first.
func ReelListMode(statuses []string) string {
	if len(statuses) == 1 && statuses[0] == "scheduled" {
		return "scheduled"
	}
	return "created"
}

// ListReelsFiltered: filtered, keyset-paged reel listing.
func ListReelsFiltered(ctx context.Context, f ReelFilter) (rows []*Reel, hasMore bool) {
	if f.Accounts != nil && len(f.Accounts) == 0 {
		return nil, false
	}
	if f.Limit < 0 { // a negative HISTORY_LIMIT would slice all[:-1]
		f.Limit = 0
	}
	sqlText, params := buildReelListSQL(f)
	q, release := For(ctx)
	defer release()
	all := queryReels(ctx, q, sqlText, params...)
	if int64(len(all)) > f.Limit {
		return all[:f.Limit], true
	}
	return all, false
}

// buildReelListSQL builds the ListReelsFiltered statement and its arguments,
// including the ORDER BY and the trailing f.Limit+1 parameter. The caller must
// have handled an empty non-nil f.Accounts first (it would emit `account IN ()`).
func buildReelListSQL(f ReelFilter) (string, []any) {
	var where []string
	var params []any
	if len(f.Statuses) > 0 {
		where = append(where, "status IN ("+Placeholders(len(f.Statuses))+")")
		for _, s := range f.Statuses {
			params = append(params, s)
		}
	}
	if f.Accounts != nil {
		where = append(where, "account IN ("+Placeholders(len(f.Accounts))+")")
		for _, a := range f.Accounts {
			params = append(params, a)
		}
	}
	if f.Account != nil {
		where = append(where, "account = ?")
		params = append(params, *f.Account)
	}
	if f.UploaderSet {
		if f.UploaderNull {
			where = append(where, "uploader IS NULL")
		} else if f.Uploader != nil {
			where = append(where, "uploader = ?")
			params = append(params, *f.Uploader)
		}
	}
	if f.PublishFrom != nil {
		where = append(where, "publish_at >= ?")
		params = append(params, *f.PublishFrom)
	}
	if f.PublishTo != nil {
		where = append(where, "publish_at <= ?")
		params = append(params, *f.PublishTo)
	}
	if f.Trial != nil {
		where = append(where, "trial_strategy IS "+trialNullness(*f.Trial))
	}
	mode := ReelListMode(f.Statuses)
	if f.After != nil {
		if mode == "scheduled" {
			where = append(where, "publish_at >= ? AND (publish_at > ? OR id > ?)")
		} else {
			where = append(where, "created_at <= ? AND (created_at < ? OR id < ?)")
		}
		params = append(params, f.After.V, f.After.V, f.After.ID)
	}
	order := "created_at DESC, id DESC"
	if mode == "scheduled" {
		order = "publish_at ASC, id ASC"
	}
	sqlText := "SELECT " + reelColumns + " FROM reels"
	if len(where) > 0 {
		sqlText += " WHERE " + strings.Join(where, " AND ")
	}
	sqlText += " ORDER BY " + order + " LIMIT ?"
	params = append(params, f.Limit+1)
	return sqlText, params
}

func Placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// UpdateReelMap mirrors updateReel(id, fields): arbitrary reel columns plus
// the terminal_at prune-clock rule (one race-free statement).
func UpdateReelMap(ctx context.Context, id string, fields map[string]any) {
	if len(fields) == 0 {
		return
	}
	var sets []string
	var values []any
	var statusVal any
	_, hasStatus := fields["status"]
	_, hasTerminal := fields["terminal_at"]
	if hasStatus {
		statusVal = fields["status"]
	}
	for k, v := range fields {
		sets = append(sets, k+" = ?")
		values = append(values, v)
	}
	if hasStatus && !hasTerminal {
		if s, ok := statusVal.(string); ok && terminalStatuses[s] {
			now := nowMs()
			sets = append(sets, "terminal_at = CASE WHEN status = ? THEN COALESCE(terminal_at, ?) ELSE ? END")
			values = append(values, s, now, now)
		} else {
			sets = append(sets, "terminal_at = NULL")
		}
	}
	q, release := For(ctx)
	defer release()
	values = append(values, nowMs(), id)
	_, _ = q.ExecContext(ctx, "UPDATE reels SET "+strings.Join(sets, ", ")+", updated_at = ? WHERE id = ?", values...)
}

type ReelFileRow struct {
	ID            string  `json:"id"`
	StoredName    *string `json:"stored_name"`
	Status        string  `json:"status"`
	IgContainerID *string `json:"ig_container_id"`
	IgMediaID     *string `json:"ig_media_id"`
}

// ── publish safety ─────────────────────────────────────────────────────────

type PublishSnap struct {
	Container *string
	Marker    *int64
}

const snapGuard = "COALESCE(ig_container_id, '') = ? AND COALESCE(publish_sent_at, -1) = ?"

func snapArgs(snap PublishSnap) (string, int64) {
	c, m := "", int64(-1)
	if snap.Container != nil {
		c = *snap.Container
	}
	if snap.Marker != nil {
		m = *snap.Marker
	}
	return c, m
}

// ArmRetry: the retry's write after the Instagram check, conditional on the
// snapshot the check was based on.
func ArmRetry(ctx context.Context, id string, snap PublishSnap, keepContainer bool, account string, status string) bool {
	if status == "" {
		status = "processing"
	}
	now := nowMs()
	clearCols := ""
	if !keepContainer {
		clearCols = ", ig_container_id = NULL, publish_sent_at = NULL, publish_marker_container = NULL, permalink = NULL, published_at = NULL"
	}
	extra := ""
	if !keepContainer {
		extra = "AND (stored_name IS NOT NULL OR source_url IS NOT NULL)"
	}
	c, m := snapArgs(snap)
	var processingSince any
	if status == "processing" {
		processingSince = now
	}
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx,
		`UPDATE reels SET status = ?, error = NULL, publish_at = NULL,
		        resumed = NULL, resume_anchor_at = NULL, processing_since = ?,
		        account = ?, updated_at = ?, terminal_at = NULL`+clearCols+`
		  WHERE id = ? AND status = 'failed' AND ig_media_id IS NULL AND live_unconfirmed IS NULL
		    AND `+snapGuard+` `+extra,
		status, processingSince, account, now, id, c, m)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func MarkLiveUnconfirmed(ctx context.Context, id string, snap PublishSnap, errorText string) bool {
	c, m := snapArgs(snap)
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx,
		`UPDATE reels SET live_unconfirmed = 1, error = ? || COALESCE(' Earlier error: ' || error, ''), updated_at = ?
		  WHERE id = ? AND ig_media_id IS NULL AND live_unconfirmed IS NULL AND `+snapGuard,
		errorText, nowMs(), id, c, m)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// ── storage ────────────────────────────────────────────────────────────────

type DeleteExpect struct {
	Status  string
	Publish *struct {
		Snap            PublishSnap
		LiveUnconfirmed bool
	}
}

// MarkReelDeleted: ig_deleted only ever goes up; never a processing row.
func MarkReelDeleted(ctx context.Context, id string, confirmedOffInstagram bool, expect *DeleteExpect) bool {
	now := nowMs()
	guard := " AND status != 'processing'"
	var args []any
	igd := int64(0)
	if confirmedOffInstagram {
		igd = 1
	}
	live := int64(0)
	args = append(args, igd)
	if expect != nil {
		guard += " AND (status = ? OR status = 'deleted')"
	}
	var p *struct {
		Snap            PublishSnap
		LiveUnconfirmed bool
	}
	if expect != nil {
		p = expect.Publish
	}
	if p != nil {
		guard += " AND ig_media_id IS NULL AND " + snapGuard
		if p.LiveUnconfirmed {
			live = 1
		}
	}
	args = append(args, live, now, now, now, id)
	if expect != nil {
		args = append(args, expect.Status)
	}
	if p != nil {
		c, m := snapArgs(p.Snap)
		args = append(args, c, m)
	}
	// Arg order must match the SQL: ig_deleted, live CASE, terminal CASE(now,now), updated_at, id, guards.
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx,
		`UPDATE reels SET status = 'deleted', ig_deleted = MAX(COALESCE(ig_deleted, 0), ?),
		        live_unconfirmed = CASE WHEN ? = 1 THEN 1 ELSE live_unconfirmed END,
		        terminal_at = CASE WHEN status = 'deleted' THEN COALESCE(terminal_at, ?) ELSE ? END,
		        updated_at = ?
		  WHERE id = ?`+guard,
		args...)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func ListEvictableNames(ctx context.Context) []string {
	q, release := For(ctx)
	defer release()
	rows, err := q.QueryContext(ctx, "SELECT stored_name FROM reels WHERE stored_name IS NOT NULL AND status IN ('failed','deleted')")
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err == nil {
			out = append(out, s)
		}
	}
	return out
}

// ── scheduling caps ────────────────────────────────────────────────────────

const scheduledOnAccount = "status = 'scheduled' AND (account = ? OR (account IS NULL AND ? = 1))"

// trialNullness: the "NULL" / "NOT NULL" tail of a `trial_strategy IS ...`
// predicate; trial and normal reels are counted in separate partitions.
func trialNullness(trial bool) string {
	if trial {
		return "NOT NULL"
	}
	return "NULL"
}

func CountScheduledForAccount(ctx context.Context, slug string, isDefault, trial bool) int64 {
	q, release := For(ctx)
	defer release()
	var n int64
	d := int64(0)
	if isDefault {
		d = 1
	}
	_ = q.QueryRowContext(ctx, "SELECT COUNT(*) FROM reels WHERE "+scheduledOnAccount+" AND trial_strategy IS "+trialNullness(trial), slug, d).Scan(&n)
	return n
}

func NextSlotFreeAt(ctx context.Context, slug string, isDefault, trial bool, count, capN int64) *int64 {
	q, release := For(ctx)
	defer release()
	d := int64(0)
	if isDefault {
		d = 1
	}
	off := count - capN
	if off < 0 {
		off = 0
	}
	var v *int64
	_ = q.QueryRowContext(ctx, "SELECT publish_at FROM reels WHERE "+scheduledOnAccount+" AND trial_strategy IS "+trialNullness(trial)+" ORDER BY publish_at ASC LIMIT 1 OFFSET ?", slug, d, off).Scan(&v)
	return v
}

func InsertReelWithinCap(ctx context.Context, r ReelInsert, capN int64, isDefault bool) (bool, error) {
	ok := false
	err := WithTx(ctx, func(ctx context.Context) error {
		slug := ""
		if r.Account != nil {
			slug = *r.Account
		}
		if CountScheduledForAccount(ctx, slug, isDefault, r.TrialStrategy != nil) >= capN {
			return nil
		}
		if err := InsertReel(ctx, r); err != nil {
			return err
		}
		ok = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return ok, nil
}

// ── idempotency keys ───────────────────────────────────────────────────────

type IdempotencyRow struct {
	Agent       string  `json:"agent"`
	Key         string  `json:"key"`
	Fingerprint string  `json:"fingerprint"`
	Nonce       string  `json:"nonce"`
	ReelID      *string `json:"reel_id"`
	CreatedAt   int64   `json:"created_at"`
}

func GetIdempotencyRow(ctx context.Context, agent, key string) *IdempotencyRow {
	q, release := For(ctx)
	defer release()
	var r IdempotencyRow
	err := q.QueryRowContext(ctx, "SELECT agent, key, fingerprint, nonce, reel_id, created_at FROM idempotency_keys WHERE agent = ? AND key = ?", agent, key).
		Scan(&r.Agent, &r.Key, &r.Fingerprint, &r.Nonce, &r.ReelID, &r.CreatedAt)
	if err != nil {
		return nil
	}
	return &r
}

func ClaimIdempotencyKey(ctx context.Context, agent, key, fingerprint, nonce string, now, staleBefore, expiredBefore int64) bool {
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx,
		`INSERT INTO idempotency_keys (agent, key, fingerprint, nonce, reel_id, created_at)
		 VALUES (?, ?, ?, ?, NULL, ?)
		 ON CONFLICT(agent, key) DO UPDATE SET
		   fingerprint = excluded.fingerprint, nonce = excluded.nonce, reel_id = NULL, created_at = excluded.created_at
		 WHERE ((idempotency_keys.reel_id IS NULL AND idempotency_keys.created_at < ?)
		        OR idempotency_keys.created_at < ?)`,
		agent, key, fingerprint, nonce, now, staleBefore, expiredBefore)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

func LinkIdempotencyKey(ctx context.Context, agent, key, nonce, reelID string) bool {
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx, "UPDATE idempotency_keys SET reel_id = ? WHERE agent = ? AND key = ? AND nonce = ?", reelID, agent, key, nonce)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n == 1
}

func ReleaseIdempotencyClaim(ctx context.Context, agent, key, nonce string) {
	q, release := For(ctx)
	defer release()
	_, _ = q.ExecContext(ctx, "DELETE FROM idempotency_keys WHERE agent = ? AND key = ? AND nonce = ? AND reel_id IS NULL", agent, key, nonce)
}

func PruneIdempotencyKeys(ctx context.Context, before int64) int64 {
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx, "DELETE FROM idempotency_keys WHERE created_at < ?", before)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return n
}

// ── publish queue ──────────────────────────────────────────────────────────

func CountQueuedForAccount(ctx context.Context, slug string, isDefault, trial bool) int64 {
	q, release := For(ctx)
	defer release()
	var n int64
	d := int64(0)
	if isDefault {
		d = 1
	}
	_ = q.QueryRowContext(ctx, "SELECT COUNT(*) FROM reels WHERE status = 'queued' AND (account = ? OR (account IS NULL AND ? = 1)) AND trial_strategy IS "+trialNullness(trial), slug, d).Scan(&n)
	return n
}

func InsertReelQueuedWithinCap(ctx context.Context, r ReelInsert, capN int64, isDefault bool) (bool, error) {
	ok := false
	err := WithTx(ctx, func(ctx context.Context) error {
		slug := ""
		if r.Account != nil {
			slug = *r.Account
		}
		if CountQueuedForAccount(ctx, slug, isDefault, r.TrialStrategy != nil) >= capN {
			return nil
		}
		r.Status = "queued"
		if err := InsertReel(ctx, r); err != nil {
			return err
		}
		ok = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return ok, nil
}

// QueuedReels: FIFO (oldest upload first; rowid breaks a same-ms tie).
func QueuedReels(ctx context.Context) []*Reel {
	q, release := For(ctx)
	defer release()
	return queryReels(ctx, q, "SELECT "+reelColumns+" FROM reels WHERE status = 'queued' ORDER BY created_at ASC, rowid ASC LIMIT 200")
}

func ClaimQueuedReel(ctx context.Context, id string, now int64, pinAccount *string) bool {
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx,
		`UPDATE reels SET status = 'processing', account = COALESCE(account, ?), resumed = NULL,
		        resume_anchor_at = NULL, processing_since = ?, updated_at = ?
		  WHERE id = ? AND status = 'queued'`,
		pinAccount, now, now, id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func FailQueuedReel(ctx context.Context, id, errorText string) bool {
	now := nowMs()
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx,
		`UPDATE reels SET status = 'failed', error = ?, updated_at = ?, terminal_at = ?
		  WHERE id = ? AND status = 'queued'`,
		errorText, now, now, id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func ResumeMissedError() string {
	return fmt.Sprintf("Interrupted by a restart and could not resume within %d minutes. Nothing was posted. Safe to retry, or DELETE this reel.", MaxLateMin())
}

func FailMissedResumedReel(ctx context.Context, id string, deadline int64) bool {
	now := nowMs()
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx,
		`UPDATE reels SET status = 'failed', error = ?, resumed = NULL, resume_anchor_at = NULL,
		        updated_at = ?, terminal_at = ?
		  WHERE id = ? AND status = 'queued' AND resumed = 1 AND resume_anchor_at <= ?`,
		ResumeMissedError(), now, now, id, deadline)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func ListProcessingReels(ctx context.Context) []*Reel {
	q, release := For(ctx)
	defer release()
	return queryReels(ctx, q, "SELECT "+reelColumns+" FROM reels WHERE status = 'processing'")
}

// convertOrphan: boot conversion of one orphan, conditional on still processing.
func ConvertOrphanFailed(ctx context.Context, id, errorText string) bool {
	now := nowMs()
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx,
		`UPDATE reels SET status = 'failed', error = ?, updated_at = ?, terminal_at = ?
		  WHERE id = ? AND status = 'processing'`,
		errorText, now, now, id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func ConvertOrphanQueued(ctx context.Context, id string, anchor int64) bool {
	now := nowMs()
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx,
		`UPDATE reels SET status = 'queued', resumed = 1, resume_anchor_at = ?, updated_at = ?
		  WHERE id = ? AND status = 'processing'`,
		anchor, now, id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

// Close closes the main handle (tests; shutdown leaves it to process exit as the original service did).
func Close() {
	dbMu.Lock()
	defer dbMu.Unlock()
	if mainDB != nil {
		_ = mainDB.Close()
	}
}

func ReleaseStoredName(ctx context.Context, id, storedName string, statuses []string) bool {
	q, release := For(ctx)
	defer release()
	args := []any{nowMs(), id, storedName}
	for _, s := range statuses {
		args = append(args, s)
	}
	res, err := q.ExecContext(ctx,
		"UPDATE reels SET stored_name = NULL, updated_at = ? WHERE id = ? AND stored_name = ? AND status IN ("+Placeholders(len(statuses))+")",
		args...)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func ListEvictableFiles(ctx context.Context, limit int64) []struct {
	ID         string
	StoredName string
} {
	q, release := For(ctx)
	defer release()
	rows, err := q.QueryContext(ctx,
		`SELECT id, stored_name FROM reels
		  WHERE stored_name IS NOT NULL AND status IN ('failed','deleted')
		  ORDER BY terminal_at ASC, id ASC LIMIT ?`, limit)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []struct {
		ID         string
		StoredName string
	}
	for rows.Next() {
		var r struct {
			ID         string
			StoredName string
		}
		if err := rows.Scan(&r.ID, &r.StoredName); err == nil {
			out = append(out, r)
		}
	}
	return out
}

func ListJanitorFiles(ctx context.Context, failedCutoff int64) []ReelFileRow {
	q, release := For(ctx)
	defer release()
	rows, err := q.QueryContext(ctx,
		`SELECT id, stored_name, status FROM reels
		  WHERE stored_name IS NOT NULL
		    AND (status = 'published' OR (status IN ('failed','deleted') AND terminal_at < ?))`, failedCutoff)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []ReelFileRow
	for rows.Next() {
		var r ReelFileRow
		var sn *string
		if err := rows.Scan(&r.ID, &sn, &r.Status); err == nil {
			r.StoredName = sn
			out = append(out, r)
		}
	}
	return out
}

func ListStoredNames(ctx context.Context) map[string]bool {
	q, release := For(ctx)
	defer release()
	rows, err := q.QueryContext(ctx, "SELECT stored_name FROM reels WHERE stored_name IS NOT NULL")
	if err != nil {
		return map[string]bool{}
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err == nil {
			out[s] = true
		}
	}
	return out
}

// PruneTerminalReels: one batch, never a row that may be live on Instagram.
func PruneTerminalReels(ctx context.Context, cutoff, batch, now int64) int64 {
	var deleted int64
	_ = WithTx(ctx, func(ctx context.Context) error {
		q, release := For(ctx)
		defer release()
		rows, err := q.QueryContext(ctx,
			`SELECT id FROM reels
			  WHERE stored_name IS NULL AND terminal_at IS NOT NULL AND terminal_at < ?
			    AND ( (status IN ('failed','deleted') AND ig_container_id IS NULL AND ig_media_id IS NULL)
			       OR (status = 'deleted' AND ig_media_id IS NOT NULL AND ig_deleted = 1) )
			  LIMIT ?`, cutoff, batch)
		if err != nil {
			return err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err == nil {
				ids = append(ids, id)
			}
		}
		_ = rows.Close()
		if len(ids) == 0 {
			return nil
		}
		ph := Placeholders(len(ids))
		args := []any{now}
		for _, id := range ids {
			args = append(args, id)
		}
		if _, err := q.ExecContext(ctx,
			`INSERT OR IGNORE INTO retired_labels(label, retired_at)
			 SELECT DISTINCT uploader, ? FROM reels WHERE id IN (`+ph+`) AND uploader IS NOT NULL`, args...); err != nil {
			return err
		}
		delArgs := make([]any, 0, len(ids))
		for _, id := range ids {
			delArgs = append(delArgs, id)
		}
		res, err := q.ExecContext(ctx, "DELETE FROM reels WHERE id IN ("+ph+")", delArgs...)
		if err != nil {
			return err
		}
		deleted, _ = res.RowsAffected()
		return nil
	})
	return deleted
}

func DueScheduledReels(ctx context.Context, now int64) []*Reel {
	q, release := For(ctx)
	defer release()
	return queryReels(ctx, q,
		`SELECT `+reelColumns+` FROM reels
		  WHERE status = 'scheduled' AND publish_at IS NOT NULL AND publish_at <= ?
		  ORDER BY publish_at ASC LIMIT 100`, now)
}

// ClaimScheduledReel: atomic claim; the publish_at <= now term closes the
// reschedule race.
func ClaimScheduledReel(ctx context.Context, id string, now int64, pinAccount *string) bool {
	q, release := For(ctx)
	defer release()
	var res sql.Result
	var err error
	if pinAccount != nil {
		res, err = q.ExecContext(ctx,
			`UPDATE reels SET status = 'processing', account = COALESCE(account, ?), processing_since = ?, updated_at = ?
			  WHERE id = ? AND status = 'scheduled' AND publish_at IS NOT NULL AND publish_at <= ?`,
			*pinAccount, now, now, id, now)
	} else {
		res, err = q.ExecContext(ctx,
			`UPDATE reels SET status = 'processing', processing_since = ?, updated_at = ?
			  WHERE id = ? AND status = 'scheduled' AND publish_at IS NOT NULL AND publish_at <= ?`,
			now, now, id, now)
	}
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func missedWindowError() string {
	return fmt.Sprintf("Missed its scheduled publish window: more than %d minutes late at claim time. Nothing was posted. Retry to publish now, or DELETE this reel. If this was a batch, schedule with more lead time between batched reels.", MaxLateMin())
}

func FailMissedReel(ctx context.Context, id string, deadline int64) bool {
	now := nowMs()
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx,
		`UPDATE reels SET status = 'failed', error = ?, updated_at = ?, terminal_at = ?
		  WHERE id = ? AND status = 'scheduled' AND publish_at IS NOT NULL AND publish_at <= ?`,
		missedWindowError(), now, now, id, deadline)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func SetReelEdgeMediaID(ctx context.Context, id, edgeID string) {
	q, release := For(ctx)
	defer release()
	_, _ = q.ExecContext(ctx, "UPDATE reels SET ig_edge_media_id = ?, updated_at = ? WHERE id = ?", edgeID, nowMs(), id)
}

type MatchableReel struct {
	ID          string  `json:"id"`
	Permalink   *string `json:"permalink"`
	Caption     *string `json:"caption"`
	PublishedAt *int64  `json:"published_at"`
}

func ListMatchableReels(ctx context.Context, slug string) []MatchableReel {
	q, release := For(ctx)
	defer release()
	rows, err := q.QueryContext(ctx,
		`SELECT id, permalink, caption, published_at FROM reels
		  WHERE account = ? AND ig_media_id IS NOT NULL AND status != 'deleted'`, slug)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []MatchableReel
	for rows.Next() {
		var r MatchableReel
		if err := rows.Scan(&r.ID, &r.Permalink, &r.Caption, &r.PublishedAt); err == nil {
			out = append(out, r)
		}
	}
	return out
}

func AssignNullAccounts(ctx context.Context, slug string) []string {
	q, release := For(ctx)
	defer release()
	rows, err := q.QueryContext(ctx, "SELECT id FROM reels WHERE account IS NULL")
	if err != nil {
		return nil
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err == nil {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()
	if len(ids) > 0 {
		_, _ = q.ExecContext(ctx, "UPDATE reels SET account = ? WHERE account IS NULL", slug)
	}
	return ids
}

func SetReelCover(ctx context.Context, id string, thumbOffsetMs *int64, coverURL *string) bool {
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx,
		"UPDATE reels SET thumb_offset_ms = ?, cover_url = ?, updated_at = ? WHERE id = ? AND status = 'scheduled'",
		thumbOffsetMs, coverURL, nowMs(), id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func FailScheduledReel(ctx context.Context, id, errorText string) bool {
	now := nowMs()
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx,
		`UPDATE reels SET status = 'failed', error = ?, updated_at = ?, terminal_at = ?
		  WHERE id = ? AND status = 'scheduled'`,
		errorText, now, now, id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

func ListCaptionlessScheduled(ctx context.Context) []*Reel {
	q, release := For(ctx)
	defer release()
	return queryReels(ctx, q,
		"SELECT "+reelColumns+" FROM reels WHERE status = 'scheduled' AND TRIM(COALESCE(caption, ''), char(9, 10, 13, 32)) = '' ORDER BY publish_at ASC")
}

func RescheduleReel(ctx context.Context, id string, publishAt int64) bool {
	q, release := For(ctx)
	defer release()
	res, err := q.ExecContext(ctx,
		"UPDATE reels SET publish_at = ?, updated_at = ? WHERE id = ? AND status = 'scheduled'",
		publishAt, nowMs(), id)
	if err != nil {
		return false
	}
	n, _ := res.RowsAffected()
	return n > 0
}

type DashboardStats struct {
	ByStatus          map[string]int64 `json:"byStatus"`
	ByUploader        []UploaderCount  `json:"byUploader"`
	PublishedLast24h  int64            `json:"publishedLast24h"`
	AvgPublishSeconds *float64         `json:"avgPublishSeconds"`
	OldestCreatedAt   *int64           `json:"oldestCreatedAt"`
}

type UploaderCount struct {
	Uploader *string `json:"uploader"`
	Count    int64   `json:"count"`
}

func ReelStats(ctx context.Context) DashboardStats {
	q, release := For(ctx)
	defer release()
	out := DashboardStats{ByStatus: map[string]int64{}}
	rows, err := q.QueryContext(ctx, "SELECT status, COUNT(*) FROM reels GROUP BY status")
	if err == nil {
		for rows.Next() {
			var s string
			var n int64
			if err := rows.Scan(&s, &n); err == nil {
				out.ByStatus[s] = n
			}
		}
		_ = rows.Close()
	}
	rows2, err := q.QueryContext(ctx, "SELECT uploader, COUNT(*) FROM reels GROUP BY uploader ORDER BY COUNT(*) DESC LIMIT 10")
	if err == nil {
		for rows2.Next() {
			var u *string
			var n int64
			if err := rows2.Scan(&u, &n); err == nil {
				out.ByUploader = append(out.ByUploader, UploaderCount{u, n})
			}
		}
		_ = rows2.Close()
	}
	_ = q.QueryRowContext(ctx, "SELECT COUNT(*) FROM reels WHERE status = 'published' AND published_at > ?", nowMs()-24*3600_000).Scan(&out.PublishedLast24h)
	var avgMs *float64
	_ = q.QueryRowContext(ctx, "SELECT AVG(published_at - COALESCE(publish_at, created_at)) FROM reels WHERE status = 'published' AND published_at IS NOT NULL").Scan(&avgMs)
	if avgMs != nil {
		v := math.Floor(*avgMs/100+0.5) / 10 // Math.round(ms/1000*10)/10 (R1)
		out.AvgPublishSeconds = &v
	}
	_ = q.QueryRowContext(ctx, "SELECT MIN(created_at) FROM reels").Scan(&out.OldestCreatedAt)
	return out
}

// ── meta ───────────────────────────────────────────────────────────────────

// GetMetaE: the value, whether it exists, or the DB error (X18).
func GetMetaE(ctx context.Context, key string) (string, bool, error) {
	q, release := For(ctx)
	defer release()
	var v string
	err := q.QueryRowContext(ctx, "SELECT value FROM meta WHERE key = ?", key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, true, nil
}

// GetMeta: GetMetaE where a fault reads as absent; the fault is logged.
func GetMeta(ctx context.Context, key string) (string, bool) {
	v, ok, err := GetMetaE(ctx, key)
	if err != nil {
		logError("[db] reading meta %s failed: %s", key, redact(err.Error()))
		return "", false
	}
	return v, ok
}

func SetMeta(ctx context.Context, key, value string) {
	q, release := For(ctx)
	defer release()
	_, _ = q.ExecContext(ctx, "INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", key, value)
}

func DeleteMetaMain(ctx context.Context, key string) {
	q, release := For(ctx)
	defer release()
	_, _ = q.ExecContext(ctx, "DELETE FROM meta WHERE key = ?", key)
}

// ListMetaKeysWithPrefix returns every meta key that starts with prefix, sorted. It uses a
// key range, not LIKE: '_' is a LIKE wildcard and the token keys are full of underscores.
func ListMetaKeysWithPrefix(ctx context.Context, prefix string) ([]string, error) {
	q, release := For(ctx)
	defer release()
	// Exclusive upper bound: the prefix with its last non-0xFF byte incremented. A prefix with no
	// such byte (empty, or all 0xFF) has no upper bound.
	query, args := "SELECT key FROM meta WHERE key >= ? ORDER BY key", []any{prefix}
	if b := []byte(prefix); len(b) > 0 {
		i := len(b) - 1
		for i >= 0 && b[i] == 0xFF {
			i--
		}
		if i >= 0 {
			b[i]++
			query = "SELECT key FROM meta WHERE key >= ? AND key < ? ORDER BY key"
			args = []any{prefix, string(b[:i+1])}
		}
	}
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, err
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}
