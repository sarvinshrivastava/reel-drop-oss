package insightsdb

// The insights SQLite store. All timestamps are
// epoch milliseconds. Snapshots are APPEND-ONLY (see shouldAppendSnapshot);
// NULL means "empty set returned" — never store 0 for missing data.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

type Account struct {
	ID          int64   `json:"id"`
	Label       string  `json:"label"`
	IgUserID    string  `json:"ig_user_id"`
	Username    *string `json:"username"`
	TokenSource string  `json:"token_source"`
	Slug        *string `json:"slug"`
	IsActive    int64   `json:"is_active"`
	CreatedAt   int64   `json:"created_at"`
}

type Media struct {
	ID               int64   `json:"id"`
	AccountID        int64   `json:"account_id"`
	EdgeMediaID      string  `json:"edge_media_id"`
	Permalink        *string `json:"permalink"`
	MediaProductType *string `json:"media_product_type"`
	MediaType        *string `json:"media_type"`
	Timestamp        *int64  `json:"timestamp"`
	Caption          *string `json:"caption"`
	FirstSeenAt      int64   `json:"first_seen_at"`
	LastPolledAt     *int64  `json:"last_polled_at"`
}

// The 11 snapshot metric columns. Missing/empty metric → nil, never 0.
var MetricColumns = []string{
	"views", "reach", "likes", "comments", "saved", "shares",
	"total_interactions", "reposts",
	"ig_reels_avg_watch_time_ms", "ig_reels_video_view_total_time_ms", "reels_skip_rate",
}

// igMetrics: the 11 metrics as nullable values, keyed by column name.
type igMetrics map[string]*float64

func EmptyIgMetrics() igMetrics {
	out := igMetrics{}
	for _, c := range MetricColumns {
		out[c] = nil
	}
	return out
}

type igSnapshotRow struct {
	SnapshotID int64
	MediaID    int64
	CapturedAt int64
	Metrics    igMetrics
}

// MarshalJSON: the flat row (`SELECT * FROM snapshots`):
// snapshot_id, media_id, captured_at and the 11 metric columns (X14).
func (s igSnapshotRow) MarshalJSON() ([]byte, error) {
	out := make(map[string]any, len(MetricColumns)+3)
	out["snapshot_id"] = s.SnapshotID
	out["media_id"] = s.MediaID
	out["captured_at"] = s.CapturedAt
	for _, c := range MetricColumns {
		out[c] = s.Metrics[c]
	}
	return json.Marshal(out)
}

type AccountSeriesRow struct {
	AccountID          int64  `json:"account_id"`
	CapturedAt         int64  `json:"captured_at"`
	FollowersCount     *int64 `json:"followers_count"`
	FollowsCount       *int64 `json:"follows_count"`
	MediaCount         *int64 `json:"media_count"`
	ViewsDay           *int64 `json:"views_day"`
	ReachDay           *int64 `json:"reach_day"`
	AccountsEngagedDay *int64 `json:"accounts_engaged_day"`
}

type SweepRow struct {
	ID                int64   `json:"id"`
	AccountID         *int64  `json:"account_id"`
	StartedAt         int64   `json:"started_at"`
	FinishedAt        *int64  `json:"finished_at"`
	Status            string  `json:"status"`
	HTTPCalls         *int64  `json:"http_calls"`
	MediaSeen         *int64  `json:"media_seen"`
	SnapshotsAppended *int64  `json:"snapshots_appended"`
	ErrorCode         *int64  `json:"error_code"`
	Note              *string `json:"note"`
}

// Per-account meta keys ALWAYS carry the id suffix (`<prefix>:<account_id>`).
func MetaSweepState(accountID int64) string   { return fmt.Sprintf("sweep_state:%d", accountID) }
func MetaBackoffUntil(accountID int64) string { return fmt.Sprintf("backoff_until_ms:%d", accountID) }
func MetaScopeState(accountID int64) string   { return fmt.Sprintf("scope_state:%d", accountID) }
func MetaBootProbeAt(accountID int64) string  { return fmt.Sprintf("boot_probe_at_ms:%d", accountID) }

var (
	igDB   *sql.DB
	igDBMu sync.Mutex
	igPath string
)

// OpenInsightsDb: open (and migrate) the insights DB.
func OpenInsightsDb(path string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil { //nolint:gosec // G301: mode must stay readable by older retained Go images sharing the volume
		return err
	}
	h, err := igOpenSqlite(path)
	if err != nil {
		return err
	}
	igDBMu.Lock()
	if igDB != nil {
		_ = igDB.Close()
	}
	igDB = h
	igPath = path
	igDBMu.Unlock()
	return igMigrate()
}

// igOpenSqlite: openSqlite's settings plus foreign_keys in the DSN, so every
// connection database/sql opens enforces them, not only the first (R22).
func igOpenSqlite(path string) (*sql.DB, error) {
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=auto_vacuum(INCREMENTAL)&_pragma=foreign_keys(1)&_txlock=immediate", path)
	h, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	h.SetMaxOpenConns(1)
	if err := h.PingContext(context.Background()); err != nil {
		_ = h.Close()
		return nil, err
	}
	ensureIncrementalVacuum(h, path)
	return h, nil
}

func igMigrate() error {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	_, err := igDB.ExecContext(context.Background(), `
    CREATE TABLE IF NOT EXISTS accounts (
      id INTEGER PRIMARY KEY,
      label TEXT NOT NULL UNIQUE,
      ig_user_id TEXT NOT NULL,
      username TEXT,
      token_source TEXT NOT NULL DEFAULT 'vault:reel-drop/REEL_DROP_IG_ACCESS_TOKEN',
      slug TEXT,
      is_active INTEGER NOT NULL DEFAULT 1,
      created_at INTEGER NOT NULL
    );
    CREATE TABLE IF NOT EXISTS media (
      id INTEGER PRIMARY KEY,
      account_id INTEGER NOT NULL REFERENCES accounts(id),
      edge_media_id TEXT NOT NULL UNIQUE,
      permalink TEXT,
      media_product_type TEXT,
      media_type TEXT,
      timestamp INTEGER,
      caption TEXT,
      first_seen_at INTEGER NOT NULL,
      last_polled_at INTEGER
    );
    CREATE INDEX IF NOT EXISTS idx_media_account ON media(account_id, timestamp DESC);
    CREATE TABLE IF NOT EXISTS snapshots (
      snapshot_id INTEGER PRIMARY KEY,
      media_id INTEGER NOT NULL REFERENCES media(id),
      captured_at INTEGER NOT NULL,
      views INTEGER, reach INTEGER, likes INTEGER, comments INTEGER,
      saved INTEGER, shares INTEGER, total_interactions INTEGER, reposts INTEGER,
      ig_reels_avg_watch_time_ms INTEGER,
      ig_reels_video_view_total_time_ms INTEGER,
      reels_skip_rate REAL
    );
    CREATE INDEX IF NOT EXISTS idx_snapshots_media ON snapshots(media_id, captured_at);
    CREATE TABLE IF NOT EXISTS account_series (
      account_id INTEGER NOT NULL REFERENCES accounts(id),
      captured_at INTEGER NOT NULL,
      followers_count INTEGER, follows_count INTEGER, media_count INTEGER,
      views_day INTEGER, reach_day INTEGER, accounts_engaged_day INTEGER,
      PRIMARY KEY (account_id, captured_at)
    );
    CREATE TABLE IF NOT EXISTS sweeps (
      id INTEGER PRIMARY KEY,
      account_id INTEGER REFERENCES accounts(id),
      started_at INTEGER NOT NULL,
      finished_at INTEGER,
      status TEXT NOT NULL,
      http_calls INTEGER, media_seen INTEGER, snapshots_appended INTEGER,
      error_code INTEGER, note TEXT
    );
    CREATE TABLE IF NOT EXISTS meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
    CREATE INDEX IF NOT EXISTS idx_sweeps_started ON sweeps(started_at);
    CREATE INDEX IF NOT EXISTS idx_sweeps_account ON sweeps(account_id, started_at);
  `)
	if err != nil {
		return err
	}
	// Multi-account v1: pre-existing DBs gain the slug column.
	if _, err := igDB.ExecContext(context.Background(), "ALTER TABLE accounts ADD COLUMN slug TEXT"); err != nil {
		if !strings.Contains(err.Error(), "duplicate column") {
			return err
		}
	}
	return nil
}

// WriteError: an insights DB write failed. The write helpers used by a sweep
// panic with it (a failed write throws); igSweepAccountSafe recovers it into
// that account's `unexpected error` sweep row (X18), never a silent "ok".
type WriteError struct{ err error }

func (e WriteError) Error() string { return "insights DB write failed: " + e.err.Error() }

// igMustExec: Exec under igDBMu; a failure panics with WriteError.
func igMustExec(sqlText string, args ...any) sql.Result {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	if igDB == nil {
		panic(WriteError{errors.New("insights.db is closed")})
	}
	res, err := igDB.ExecContext(context.Background(), sqlText, args...)
	if err != nil {
		panic(WriteError{err})
	}
	return res
}

// WithDb runs fn with the insights handle while holding igDBMu, so the handle
// cannot be closed under it. Returns false (fn not called) when the DB is closed.
func WithDb(fn func(db dbQuerier, path string)) bool {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	if igDB == nil {
		return false
	}
	fn(noCancel{Q: igDB}, igPath)
	return true
}

func CloseDb() {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	if igDB != nil {
		_ = igDB.Close()
		igDB = nil
	}
	igPath = ""
}

// ------------------------------------------------------------ storage shed

func igExecDelete(sqlText string, args ...any) int {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	res, err := igDB.ExecContext(context.Background(), sqlText, args...)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return int(n)
}

func ThinSnapshots(fullCut int64, n int) int {
	return igExecDelete(`DELETE FROM snapshots WHERE snapshot_id IN (
       SELECT s.snapshot_id FROM snapshots s
        WHERE s.captured_at < ?
          AND EXISTS (SELECT 1 FROM snapshots t
                       WHERE t.media_id = s.media_id
                         AND t.captured_at >= s.captured_at
                         AND t.captured_at < (s.captured_at / 86400000 + 1) * 86400000
                         AND (t.captured_at > s.captured_at OR t.snapshot_id > s.snapshot_id))
        LIMIT ?)`, fullCut, n)
}

func ExpireSnapshots(keepCut int64, n int) int {
	return igExecDelete(`DELETE FROM snapshots WHERE snapshot_id IN (
       SELECT s.snapshot_id FROM snapshots s
        WHERE s.captured_at < ?
          AND EXISTS (SELECT 1 FROM snapshots t WHERE t.media_id = s.media_id AND t.captured_at > s.captured_at)
        LIMIT ?)`, keepCut, n)
}

func ExpireSweeps(cut int64, n int) int {
	return igExecDelete(`DELETE FROM sweeps WHERE id IN (
       SELECT id FROM sweeps WHERE started_at < ?
          AND id NOT IN (SELECT MAX(id) FROM sweeps GROUP BY account_id)
        LIMIT ?)`, cut, n)
}

func ExpireAccountSeries(cut int64, n int) int {
	return igExecDelete(`DELETE FROM account_series WHERE rowid IN (
       SELECT a.rowid FROM account_series a WHERE a.captured_at < ?
          AND a.captured_at < (SELECT MAX(captured_at) FROM account_series b WHERE b.account_id = a.account_id)
        LIMIT ?)`, cut, n)
}

// ------------------------------------------------------------------ accounts

func igScanAccount(row interface{ Scan(...any) error }) (*Account, error) {
	var a Account
	err := row.Scan(&a.ID, &a.Label, &a.IgUserID, &a.Username, &a.TokenSource, &a.Slug, &a.IsActive, &a.CreatedAt)
	return &a, err
}

const igAccountCols = "id, label, ig_user_id, username, token_source, slug, is_active, created_at"

func GetAccount(id int64) *Account {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	a, err := igScanAccount(igDB.QueryRowContext(context.Background(), "SELECT "+igAccountCols+" FROM accounts WHERE id = ?", id))
	if err != nil {
		return nil
	}
	return a
}

func igGetAccountByLabel(label string) *Account {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	a, err := igScanAccount(igDB.QueryRowContext(context.Background(), "SELECT "+igAccountCols+" FROM accounts WHERE label = ?", label))
	if err != nil {
		return nil
	}
	return a
}

func GetAccountByIgUserID(igUserID string) *Account {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	a, err := igScanAccount(igDB.QueryRowContext(context.Background(), "SELECT "+igAccountCols+" FROM accounts WHERE ig_user_id = ?", igUserID))
	if err != nil {
		return nil
	}
	return a
}

func GetAccountBySlug(slug string) *Account {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	a, err := igScanAccount(igDB.QueryRowContext(context.Background(), "SELECT "+igAccountCols+" FROM accounts WHERE slug = ? ORDER BY id LIMIT 1", slug))
	if err != nil {
		return nil
	}
	return a
}

// GetActiveAccountBySlug: the ACTIVE account row for a manifest slug.
func GetActiveAccountBySlug(slug string) *Account {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	a, err := igScanAccount(igDB.QueryRowContext(context.Background(), "SELECT "+igAccountCols+" FROM accounts WHERE slug = ? AND is_active = 1 ORDER BY id LIMIT 1", slug))
	if err != nil {
		return nil
	}
	return a
}

func ListAccounts() []Account {
	return igQueryAccounts("SELECT " + igAccountCols + " FROM accounts ORDER BY id")
}

func ListActiveAccounts() []Account {
	return igQueryAccounts("SELECT " + igAccountCols + " FROM accounts WHERE is_active = 1 ORDER BY id")
}

func igQueryAccounts(sqlText string, args ...any) []Account {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	rows, err := igDB.QueryContext(context.Background(), sqlText, args...)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []Account
	for rows.Next() {
		a, err := igScanAccount(rows)
		if err == nil {
			out = append(out, *a)
		}
	}
	return out
}

func SetAccountActive(id int64, isActive bool) {
	v := int64(0)
	if isActive {
		v = 1
	}
	igDBMu.Lock()
	defer igDBMu.Unlock()
	_, _ = igDB.ExecContext(context.Background(), "UPDATE accounts SET is_active = ? WHERE id = ?", v, id)
}

// ClaimSlug: a slug belongs to at most one account row.
func ClaimSlug(slug string, accountID int64) {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	_, _ = igDB.ExecContext(context.Background(), "UPDATE accounts SET slug = NULL WHERE slug = ? AND id != ?", slug, accountID)
}

// UpdateAccountProfile: patch only the provided fields; a label owned by
// ANOTHER account is not taken.
func UpdateAccountProfile(id int64, patch map[string]any) {
	var sets []string
	var args []any
	if label, ok := patch["label"]; ok {
		owner := igGetAccountByLabel(label.(string))
		if owner == nil || owner.ID == id {
			sets = append(sets, "label = ?")
			args = append(args, label)
		}
	}
	if username, ok := patch["username"]; ok {
		sets = append(sets, "username = ?")
		args = append(args, username)
	}
	if ts, ok := patch["token_source"]; ok {
		sets = append(sets, "token_source = ?")
		args = append(args, ts)
	}
	if slug, ok := patch["slug"]; ok {
		sets = append(sets, "slug = ?")
		args = append(args, slug)
	}
	if len(sets) == 0 {
		return
	}
	args = append(args, id)
	igMustExec("UPDATE accounts SET "+joinStrings(sets, ", ")+" WHERE id = ?", args...)
}

// UpsertAccountByIdentity: match by ig_user_id, then create.
func UpsertAccountByIdentity(igUserID, label string, username *string, tokenSource string, slug *string) *Account {
	existing := GetAccountByIgUserID(igUserID)
	if existing != nil {
		l := label
		if owner := igGetAccountByLabel(l); owner != nil && owner.ID != existing.ID {
			l = existing.Label
		}
		igDBMu.Lock()
		_, _ = igDB.ExecContext(context.Background(), "UPDATE accounts SET label = ?, username = COALESCE(?, username), token_source = ?, slug = ?, is_active = 1 WHERE id = ?",
			l, username, tokenSource, slug, existing.ID)
		igDBMu.Unlock()
		if slug != nil {
			ClaimSlug(*slug, existing.ID)
		}
		return GetAccount(existing.ID)
	}
	l := label
	if byLabel := igGetAccountByLabel(l); byLabel != nil {
		if slug != nil && igGetAccountByLabel(*slug) == nil {
			l = *slug
		} else {
			l = fmt.Sprintf("%s-%s", label, igUserID)
		}
	}
	igDBMu.Lock()
	res, err := igDB.ExecContext(context.Background(),
		"INSERT INTO accounts (label, ig_user_id, username, token_source, slug, is_active, created_at) VALUES (?, ?, ?, ?, ?, 1, ?)",
		l, igUserID, username, tokenSource, slug, nowMs())
	igDBMu.Unlock()
	if err != nil {
		return nil
	}
	id, _ := res.LastInsertId()
	if slug != nil {
		ClaimSlug(*slug, id)
	}
	return GetAccount(id)
}

func CountMediaForAccount(accountID int64) int64 {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	var n int64
	_ = igDB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM media WHERE account_id = ?", accountID).Scan(&n)
	return n
}

// --------------------------------------------------------------------- media

// UpsertMedia: INSERT … ON CONFLICT(edge_media_id) DO UPDATE.
func UpsertMedia(accountID int64, edgeMediaID string, permalink, mediaProductType, mediaType *string, timestamp *int64, caption *string, lastPolledAt int64) *Media {
	igMustExec(`INSERT INTO media (account_id, edge_media_id, permalink, media_product_type,
                          media_type, timestamp, caption, first_seen_at, last_polled_at)
       VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
       ON CONFLICT(edge_media_id) DO UPDATE SET
         permalink = excluded.permalink,
         media_product_type = excluded.media_product_type,
         media_type = excluded.media_type,
         timestamp = excluded.timestamp,
         caption = excluded.caption,
         last_polled_at = excluded.last_polled_at`,
		accountID, edgeMediaID, permalink, mediaProductType, mediaType, timestamp, caption, lastPolledAt, lastPolledAt)
	m := GetMediaByEdgeID(edgeMediaID)
	if m == nil {
		panic(WriteError{fmt.Errorf("media %s not readable after upsert", edgeMediaID)})
	}
	return m
}

const igMediaCols = "id, account_id, edge_media_id, permalink, media_product_type, media_type, timestamp, caption, first_seen_at, last_polled_at"

func igScanMedia(row interface{ Scan(...any) error }) (*Media, error) {
	var m Media
	err := row.Scan(&m.ID, &m.AccountID, &m.EdgeMediaID, &m.Permalink, &m.MediaProductType, &m.MediaType, &m.Timestamp, &m.Caption, &m.FirstSeenAt, &m.LastPolledAt)
	return &m, err
}

func GetMediaByEdgeID(edgeMediaID string) *Media {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	m, err := igScanMedia(igDB.QueryRowContext(context.Background(), "SELECT "+igMediaCols+" FROM media WHERE edge_media_id = ?", edgeMediaID))
	if err != nil {
		return nil
	}
	return m
}

func GetMedia(id int64) *Media {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	m, err := igScanMedia(igDB.QueryRowContext(context.Background(), "SELECT "+igMediaCols+" FROM media WHERE id = ?", id))
	if err != nil {
		return nil
	}
	return m
}

type IgMediaWithLatest struct {
	Media
	Latest   *igMetrics
	LatestAt *int64
}

// ListMedia: page media rows, then join each page row's latest snapshot.
func ListMedia(accountID *int64, accountIDs []int64, limit, offset int) []IgMediaWithLatest {
	if limit < 1 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	if offset < 0 {
		offset = 0
	}
	if accountIDs != nil && len(accountIDs) == 0 {
		return nil
	}
	where := ""
	var args []any
	if accountID != nil {
		where = "WHERE m.account_id = ?"
		args = append(args, *accountID)
	} else if accountIDs != nil {
		where = "WHERE m.account_id IN (" + placeholders(len(accountIDs)) + ")"
		for _, id := range accountIDs {
			args = append(args, id)
		}
	}
	var snapCols strings.Builder
	for _, c := range MetricColumns {
		snapCols.WriteString(", s." + c)
	}
	//nolint:gosec // G201: snapCols from the MetricColumns whitelist, where from code-built fragments with ? placeholders
	sqlText := fmt.Sprintf(`SELECT m.id, m.account_id, m.edge_media_id, m.permalink, m.media_product_type, m.media_type,
       m.timestamp, m.caption, m.first_seen_at, m.last_polled_at, s.captured_at%s
       FROM (SELECT * FROM media m %s ORDER BY m.timestamp DESC, m.id DESC LIMIT ? OFFSET ?) m
       LEFT JOIN snapshots s ON s.snapshot_id = (
         SELECT snapshot_id FROM snapshots WHERE media_id = m.id ORDER BY captured_at DESC LIMIT 1)
       ORDER BY m.timestamp DESC, m.id DESC`, snapCols.String(), where)
	args = append(args, limit, offset)
	igDBMu.Lock()
	defer igDBMu.Unlock()
	rows, err := igDB.QueryContext(context.Background(), sqlText, args...)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []IgMediaWithLatest
	for rows.Next() {
		var m IgMediaWithLatest
		var capturedAt *int64
		metricVals := make([]any, len(MetricColumns))
		for i := range metricVals {
			metricVals[i] = new(*float64)
		}
		dest := []any{&m.ID, &m.AccountID, &m.EdgeMediaID, &m.Permalink, &m.MediaProductType, &m.MediaType,
			&m.Timestamp, &m.Caption, &m.FirstSeenAt, &m.LastPolledAt, &capturedAt}
		dest = append(dest, metricVals...)
		if err := rows.Scan(dest...); err != nil {
			continue
		}
		if capturedAt != nil {
			latest := igMetrics{}
			for i, c := range MetricColumns {
				latest[c] = *metricVals[i].(**float64)
			}
			m.Latest = &latest
			m.LatestAt = capturedAt
		}
		out = append(out, m)
	}
	return out
}

// ListRecentMediaRows: newest media rows — no snapshot join.
func ListRecentMediaRows(accountID int64, limit int) []Media {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	rows, err := igDB.QueryContext(context.Background(), "SELECT "+igMediaCols+" FROM media WHERE account_id = ? ORDER BY timestamp DESC, id DESC LIMIT ?", accountID, limit)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []Media
	for rows.Next() {
		m, err := igScanMedia(rows)
		if err == nil {
			out = append(out, *m)
		}
	}
	return out
}

type igViewsPoint struct {
	CapturedAt int64    `json:"captured_at"`
	Value      *float64 `json:"value"`
}

// RecentViewsFor: latest ≤24 snapshot points (views) per media id.
func RecentViewsFor(mediaIDs []int64) map[int64][]igViewsPoint {
	out := map[int64][]igViewsPoint{}
	if len(mediaIDs) == 0 {
		return out
	}
	//nolint:gosec // G201: only ? placeholders are formatted in
	sqlText := fmt.Sprintf(`SELECT media_id, captured_at, views FROM (
         SELECT media_id, captured_at, views,
                ROW_NUMBER() OVER (PARTITION BY media_id ORDER BY captured_at DESC) AS rn
         FROM snapshots WHERE media_id IN (%s)
       ) WHERE rn <= 24 ORDER BY media_id, captured_at ASC`, placeholders(len(mediaIDs)))
	args := make([]any, len(mediaIDs))
	for i, id := range mediaIDs {
		args[i] = id
	}
	igDBMu.Lock()
	defer igDBMu.Unlock()
	rows, err := igDB.QueryContext(context.Background(), sqlText, args...)
	if err != nil {
		return out
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var mediaID, capturedAt int64
		var views *float64
		if err := rows.Scan(&mediaID, &capturedAt, &views); err == nil {
			out[mediaID] = append(out[mediaID], igViewsPoint{capturedAt, views})
		}
	}
	return out
}

// ----------------------------------------------------------------- snapshots

func LatestSnapshot(mediaID int64) *igSnapshotRow {
	rows := igQuerySnapshots("SELECT snapshot_id, media_id, captured_at, "+joinStrings(MetricColumns, ", ")+" FROM snapshots WHERE media_id = ? ORDER BY captured_at DESC LIMIT 1", mediaID)
	if len(rows) == 0 {
		return nil
	}
	return &rows[0]
}

func igQuerySnapshots(sqlText string, args ...any) []igSnapshotRow {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	rows, err := igDB.QueryContext(context.Background(), sqlText, args...)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []igSnapshotRow
	for rows.Next() {
		var s igSnapshotRow
		metricVals := make([]any, len(MetricColumns))
		for i := range metricVals {
			metricVals[i] = new(*float64)
		}
		dest := append([]any{&s.SnapshotID, &s.MediaID, &s.CapturedAt}, metricVals...)
		if err := rows.Scan(dest...); err != nil {
			continue
		}
		s.Metrics = igMetrics{}
		for i, c := range MetricColumns {
			s.Metrics[c] = *metricVals[i].(**float64)
		}
		out = append(out, s)
	}
	return out
}

func AppendSnapshot(mediaID int64, metrics igMetrics, capturedAt int64) {
	args := []any{mediaID, capturedAt}
	for _, c := range MetricColumns {
		args = append(args, metrics[c])
	}
	igMustExec(fmt.Sprintf("INSERT INTO snapshots (media_id, captured_at, %s) VALUES (?, ?, %s)",
		joinStrings(MetricColumns, ", "), placeholders(len(MetricColumns))), args...)
}

func ListSnapshots(mediaID int64) []igSnapshotRow {
	return igQuerySnapshots("SELECT snapshot_id, media_id, captured_at, "+joinStrings(MetricColumns, ", ")+" FROM snapshots WHERE media_id = ? ORDER BY captured_at ASC", mediaID)
}

// ShouldAppendSnapshot: the pure append decision (spec §4).
func ShouldAppendSnapshot(latest *igSnapshotRow, incoming igMetrics, now, minGapMs int64) bool {
	if latest == nil {
		return true
	}
	for _, col := range MetricColumns {
		a := incoming[col]
		b := latest.Metrics[col]
		if (a == nil) != (b == nil) {
			return true
		}
		if a != nil && b != nil && *a != *b {
			return true
		}
	}
	return now-latest.CapturedAt >= minGapMs
}

type igSeriesPoint struct {
	CapturedAt int64    `json:"captured_at"`
	Value      *float64 `json:"value"`
}

// SeriesForMetric: series for one metric, nulls included. metric must be a
// known column (callers validate).
func SeriesForMetric(mediaID int64, metric string) []igSeriesPoint {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	rows, err := igDB.QueryContext(context.Background(), fmt.Sprintf("SELECT captured_at, %s FROM snapshots WHERE media_id = ? ORDER BY captured_at ASC", metric), mediaID)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []igSeriesPoint
	for rows.Next() {
		var p igSeriesPoint
		if err := rows.Scan(&p.CapturedAt, &p.Value); err == nil {
			out = append(out, p)
		}
	}
	return out
}

// ------------------------------------------------------------ account_series

const igSeriesCols = "account_id, captured_at, followers_count, follows_count, media_count, views_day, reach_day, accounts_engaged_day"

func igScanSeries(row interface{ Scan(...any) error }) (*AccountSeriesRow, error) {
	var r AccountSeriesRow
	err := row.Scan(&r.AccountID, &r.CapturedAt, &r.FollowersCount, &r.FollowsCount, &r.MediaCount, &r.ViewsDay, &r.ReachDay, &r.AccountsEngagedDay)
	return &r, err
}

func LatestAccountSeries(accountID int64) *AccountSeriesRow {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	r, err := igScanSeries(igDB.QueryRowContext(context.Background(), "SELECT "+igSeriesCols+" FROM account_series WHERE account_id = ? ORDER BY captured_at DESC LIMIT 1", accountID))
	if err != nil {
		return nil
	}
	return r
}

func ListAccountSeries(accountID int64, limit int) []AccountSeriesRow {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	rows, err := igDB.QueryContext(context.Background(), "SELECT "+igSeriesCols+" FROM account_series WHERE account_id = ? ORDER BY captured_at DESC LIMIT ?", accountID, limit)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []AccountSeriesRow
	for rows.Next() {
		r, err := igScanSeries(rows)
		if err == nil {
			out = append(out, *r)
		}
	}
	return out
}

var igSeriesMetricCols = []string{"followers_count", "follows_count", "media_count", "views_day", "reach_day", "accounts_engaged_day"}

func ShouldAppendAccountSeries(latest *AccountSeriesRow, incoming AccountSeriesRow, now, minGapMs int64) bool {
	if latest == nil {
		return true
	}
	inVals := map[string]*int64{
		"followers_count": incoming.FollowersCount, "follows_count": incoming.FollowsCount,
		"media_count": incoming.MediaCount, "views_day": incoming.ViewsDay,
		"reach_day": incoming.ReachDay, "accounts_engaged_day": incoming.AccountsEngagedDay,
	}
	latestVals := map[string]*int64{
		"followers_count": latest.FollowersCount, "follows_count": latest.FollowsCount,
		"media_count": latest.MediaCount, "views_day": latest.ViewsDay,
		"reach_day": latest.ReachDay, "accounts_engaged_day": latest.AccountsEngagedDay,
	}
	for _, col := range igSeriesMetricCols {
		a, b := inVals[col], latestVals[col]
		if (a == nil) != (b == nil) {
			return true
		}
		if a != nil && b != nil && *a != *b {
			return true
		}
	}
	return now-latest.CapturedAt >= minGapMs
}

func AppendAccountSeries(accountID int64, row AccountSeriesRow, capturedAt int64) {
	igMustExec(`INSERT OR REPLACE INTO account_series
         (account_id, captured_at, followers_count, follows_count, media_count,
          views_day, reach_day, accounts_engaged_day)
       VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		accountID, capturedAt, row.FollowersCount, row.FollowsCount, row.MediaCount, row.ViewsDay, row.ReachDay, row.AccountsEngagedDay)
}

// -------------------------------------------------------------------- sweeps

func InsertSweepRow(accountID *int64, startedAt int64, status string, httpCalls, mediaSeen, snapshotsAppended int64, errorCode *int64, note *string) int64 {
	// Notes carry Graph error text, which can carry a token (X2): redact before storing.
	if note != nil {
		n := redact(*note)
		note = &n
	}
	igDBMu.Lock()
	defer igDBMu.Unlock()
	if igDB == nil {
		logError("[sweep] could not record sweep row: insights.db is closed")
		return 0
	}
	res, err := igDB.ExecContext(context.Background(), `INSERT INTO sweeps (account_id, started_at, finished_at, status, http_calls,
                           media_seen, snapshots_appended, error_code, note)
       VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		accountID, startedAt, nowMs(), status, httpCalls, mediaSeen, snapshotsAppended, errorCode, note)
	if err != nil {
		logError("[sweep] could not record sweep row: %s", redact(err.Error()))
		return 0
	}
	id, _ := res.LastInsertId()
	return id
}

const igSweepCols = "id, account_id, started_at, finished_at, status, http_calls, media_seen, snapshots_appended, error_code, note"

func igScanSweep(row interface{ Scan(...any) error }) (*SweepRow, error) {
	var s SweepRow
	err := row.Scan(&s.ID, &s.AccountID, &s.StartedAt, &s.FinishedAt, &s.Status, &s.HTTPCalls, &s.MediaSeen, &s.SnapshotsAppended, &s.ErrorCode, &s.Note)
	return &s, err
}

func ListSweeps(limit int, accountID *int64) []SweepRow {
	if limit < 1 {
		limit = 1
	}
	if limit > 500 {
		limit = 500
	}
	sqlText := "SELECT " + igSweepCols + " FROM sweeps ORDER BY started_at DESC, id DESC LIMIT ?"
	args := []any{limit}
	if accountID != nil {
		sqlText = "SELECT " + igSweepCols + " FROM sweeps WHERE account_id = ? ORDER BY started_at DESC, id DESC LIMIT ?"
		args = []any{*accountID, limit}
	}
	igDBMu.Lock()
	defer igDBMu.Unlock()
	rows, err := igDB.QueryContext(context.Background(), sqlText, args...)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []SweepRow
	for rows.Next() {
		s, err := igScanSweep(rows)
		if err == nil {
			out = append(out, *s)
		}
	}
	return out
}

func LastSweepFor(accountID int64) *SweepRow {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	s, err := igScanSweep(igDB.QueryRowContext(context.Background(), "SELECT "+igSweepCols+" FROM sweeps WHERE account_id = ? ORDER BY started_at DESC, id DESC LIMIT 1", accountID))
	if err != nil {
		return nil
	}
	return s
}

func CountSweepsSince(sinceMs int64) int64 {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	var n int64
	_ = igDB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM sweeps WHERE started_at >= ?", sinceMs).Scan(&n)
	return n
}

func CountAccountSeries(accountIDs []int64) int64 {
	if len(accountIDs) == 0 {
		return 0
	}
	args := make([]any, len(accountIDs))
	for i, id := range accountIDs {
		args[i] = id
	}
	igDBMu.Lock()
	defer igDBMu.Unlock()
	var n int64
	_ = igDB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM account_series WHERE account_id IN ("+placeholders(len(accountIDs))+")", args...).Scan(&n)
	return n
}

func CountSnapshots() int64 {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	var n int64
	_ = igDB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM snapshots").Scan(&n)
	return n
}

func CountMedia() int64 {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	var n int64
	_ = igDB.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM media").Scan(&n)
	return n
}

// ---------------------------------------------------------------------- meta

func GetMeta(key string) (string, bool) {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	var v string
	if err := igDB.QueryRowContext(context.Background(), "SELECT value FROM meta WHERE key = ?", key).Scan(&v); err != nil {
		return "", false
	}
	return v, true
}

func SetMeta(key, value string) {
	igMustExec("INSERT INTO meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", key, value)
}

func DeleteMeta(key string) {
	igMustExec("DELETE FROM meta WHERE key = ?", key)
}

func igMetaByPrefix(prefix string) map[string]string {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	rows, err := igDB.QueryContext(context.Background(), "SELECT key, value FROM meta WHERE key LIKE ? ORDER BY key", prefix+"%")
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err == nil {
			out[k] = v
		}
	}
	return out
}

// MaxBackoffUntil: max over the per-account backoff_until_ms:<id> keys, or 0.
func MaxBackoffUntil(now int64) (int64, []int64) {
	var maxUntil int64
	var ids []int64
	const pfx = "backoff_until_ms:"
	for k, v := range igMetaByPrefix(pfx) {
		until := parseInt64(v)
		if until <= now {
			continue
		}
		ids = append(ids, parseInt64(strings.TrimPrefix(k, pfx)))
		if until > maxUntil {
			maxUntil = until
		}
	}
	return maxUntil, ids
}
