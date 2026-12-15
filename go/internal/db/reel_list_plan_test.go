package db

// Query-plan and statement-capture tests for the reels table (R3: the status-filtered
// /api/reels index). Plans do not depend on data (no sqlite_stat1), so the EXPLAIN assertions run on an empty DB.
//
// Every test builds its own temp DB, swaps the package-level mainDB for a recording handle and
// restores the previous value in t.Cleanup.

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	newIndexName = "idx_reels_status_created"
	newIndexDDL  = "CREATE INDEX IF NOT EXISTS idx_reels_status_created ON reels(status, created_at)"
)

// ── recording driver ────────────────────────────────────────────────────────

type stmtRec struct {
	sql   string
	line  int    // innermost store.go line on the call stack (the QueryContext/ExecContext call site)
	label string // enclosing store.go function (queryReels is skipped: it is shared)
}

type recorder struct {
	mu   sync.Mutex
	recs []stmtRec
}

func (r *recorder) reset() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.recs = nil
}

func (r *recorder) snapshot() []stmtRec {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]stmtRec(nil), r.recs...)
}

// note records one prepared statement with the store.go frames that issued it.
func (r *recorder) note(query string) {
	pcs := make([]uintptr, 64)
	n := runtime.Callers(2, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	rec := stmtRec{sql: query}
	const marker = "internal/db."
	for {
		fr, more := frames.Next()
		if filepath.Base(fr.File) == "store.go" && strings.Contains(fr.File, "/internal/db/") {
			if idx := strings.LastIndex(fr.Function, marker); idx >= 0 {
				if rec.line == 0 {
					rec.line = fr.Line
				}
				name := fr.Function[idx+len(marker):]
				if i := strings.Index(name, "."); i >= 0 {
					name = name[:i] // PruneTerminalReels.func1 -> PruneTerminalReels
				}
				if name != "queryReels" {
					rec.label = name
					break
				}
			}
		}
		if !more {
			break
		}
	}
	r.mu.Lock()
	r.recs = append(r.recs, rec)
	r.mu.Unlock()
}

type recConnector struct {
	inner driver.Driver
	dsn   string
	rec   *recorder
}

func (c *recConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.inner.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &recConn{Conn: conn, rec: c.rec}, nil
}

func (c *recConnector) Driver() driver.Driver { return c.inner }

// recConn wraps only driver.Conn: database/sql falls back to Prepare for every statement.
type recConn struct {
	driver.Conn
	rec *recorder
}

func (c *recConn) Prepare(query string) (driver.Stmt, error) {
	c.rec.note(query)
	return c.Conn.Prepare(query)
}

func (c *recConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if b, ok := c.Conn.(driver.ConnBeginTx); ok {
		return b.BeginTx(ctx, opts)
	}
	return c.Conn.Begin() //nolint:staticcheck // fallback for a driver without ConnBeginTx
}

// ── test environment ────────────────────────────────────────────────────────

type planEnv struct {
	path string
	raw  *sql.DB // plain handle for seeding, EXPLAIN and DDL; never recorded
	rec  *recorder
}

// newPlanEnv migrates a fresh temp DB with Open, then points mainDB at a recording handle over the
// same file. mainDB is restored (and both handles closed) in t.Cleanup.
func newPlanEnv(t *testing.T) *planEnv {
	t.Helper()
	prev := mainDB
	path := filepath.Join(t.TempDir(), "reel-drop.db")
	if err := Open(path); err != nil {
		mainDB = prev
		t.Fatalf("Open: %v", err)
	}
	plain := mainDB
	inner := plain.Driver()
	rec := &recorder{}
	// Same pragmas as OpenSqlite's DSN (kept in step by hand: OpenSqlite builds it inline).
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(5000)&_pragma=auto_vacuum(INCREMENTAL)&_txlock=immediate", path)
	wrapped := sql.OpenDB(&recConnector{inner: inner, dsn: dsn, rec: rec})
	wrapped.SetMaxOpenConns(1)
	mainDB = wrapped
	_ = plain.Close()
	raw, err := OpenSqlite(path)
	if err != nil {
		_ = wrapped.Close()
		mainDB = prev
		t.Fatalf("OpenSqlite: %v", err)
	}
	t.Cleanup(func() {
		_ = raw.Close()
		_ = wrapped.Close()
		mainDB = prev
	})
	return &planEnv{path: path, raw: raw, rec: rec}
}

func (e *planEnv) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := e.raw.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("exec %q: %v", query, err)
	}
}

// indexSQL: the index's DDL from sqlite_master, "" when absent.
func (e *planEnv) indexSQL(t *testing.T) string {
	t.Helper()
	var s sql.NullString
	err := e.raw.QueryRowContext(context.Background(), "SELECT sql FROM sqlite_master WHERE type = 'index' AND name = ?", newIndexName).Scan(&s)
	if err != nil && err != sql.ErrNoRows {
		t.Fatalf("sqlite_master: %v", err)
	}
	return s.String
}

// setIndex drops or (re)creates the R3 index with newIndexDDL (kept equal to the production DDL
// by TestIndexDDLMatchesProduction).
func (e *planEnv) setIndex(t *testing.T, present bool) {
	t.Helper()
	if present {
		if e.indexSQL(t) != "" {
			return
		}
		e.exec(t, newIndexDDL)
		return
	}
	e.exec(t, "DROP INDEX IF EXISTS "+newIndexName)
}

// explain returns the EXPLAIN QUERY PLAN detail lines of query, joined by "; ".
func (e *planEnv) explain(t *testing.T, query string, args ...any) string {
	t.Helper()
	rows, err := e.raw.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain %q: %v", query, err)
	}
	defer func() { _ = rows.Close() }()
	var out []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("explain scan: %v", err)
		}
		out = append(out, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("explain rows: %v", err)
	}
	if len(out) == 0 {
		return "(no plan rows)"
	}
	return strings.Join(out, "; ")
}

func nilArgs(query string) []any { return make([]any, strings.Count(query, "?")) }

type reelAfter = struct {
	V  int64
	ID string
}

func ptr[T any](v T) *T { return &v }

// ── plan assertions (CI) ────────────────────────────────────────────────────

func TestReelListPlans(t *testing.T) {
	e := newPlanEnv(t)
	after := &reelAfter{V: 5000, ID: "x"}
	cases := []struct {
		name    string
		f       ReelFilter
		wantIdx string
	}{
		{"published master", ReelFilter{Statuses: []string{"published"}, Trial: ptr(false), Limit: 50}, newIndexName},
		{"published master after", ReelFilter{Statuses: []string{"published"}, Trial: ptr(false), Limit: 50, After: after}, newIndexName},
		{"published scoped", ReelFilter{Statuses: []string{"published"}, Accounts: []string{"a1", "a2"}, Trial: ptr(false), Limit: 50}, newIndexName},
		{"published scoped after", ReelFilter{Statuses: []string{"published"}, Accounts: []string{"a1", "a2"}, Trial: ptr(false), Limit: 50, After: after}, newIndexName},
		{"scheduled master", ReelFilter{Statuses: []string{"scheduled"}, Trial: ptr(false), Limit: 50}, "idx_reels_status_publish"},
		{"scheduled master after", ReelFilter{Statuses: []string{"scheduled"}, Trial: ptr(false), Limit: 50, After: after}, "idx_reels_status_publish"},
		{"scheduled scoped", ReelFilter{Statuses: []string{"scheduled"}, Accounts: []string{"a1"}, Trial: ptr(false), Limit: 50}, "idx_reels_status_publish"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q, args := buildReelListSQL(c.f)
			plan := e.explain(t, q, args...)
			if !strings.Contains(plan, c.wantIdx) {
				t.Errorf("plan does not use %s: %s", c.wantIdx, plan)
			}
			// Both indexes end in rowid, not id, so a partial sort of the id tie
			// ("RIGHT PART" / "LAST TERM OF ORDER BY") is expected; only a full sort is a regression.
			forbidden := "TEMP B-TREE FOR ORDER BY"
			if strings.Contains(plan, forbidden) {
				t.Errorf("plan contains %q: %s", forbidden, plan)
			}
		})
	}
}

// The test copy of the DDL used for DROP/CREATE toggling must be the production index
// (sqlite_master stores the text without IF NOT EXISTS).
func TestIndexDDLMatchesProduction(t *testing.T) {
	e := newPlanEnv(t)
	got := e.indexSQL(t)
	if want := strings.Replace(newIndexDDL, "IF NOT EXISTS ", "", 1); got != want {
		t.Fatalf("schema has %q, want %q", got, want)
	}
}

// A DB created before R3 has no status index: Open on it creates the index with the production
// definition, keeps the rows, and a further Open changes nothing.
func TestOpenExistingDBIsIdempotentAndCreatesIndex(t *testing.T) {
	prev := mainDB
	t.Cleanup(func() {
		if mainDB != nil && mainDB != prev {
			_ = mainDB.Close()
		}
		mainDB = prev
	})
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "reel-drop.db")
	wantDDL := strings.Replace(newIndexDDL, "IF NOT EXISTS ", "", 1)
	wantIDs := []string{"old-a", "old-b", "old-c"}

	indexSQL := func() string {
		t.Helper()
		var s sql.NullString
		err := mainDB.QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE type = 'index' AND name = ?", newIndexName).Scan(&s)
		if err != nil && err != sql.ErrNoRows {
			t.Fatalf("sqlite_master: %v", err)
		}
		return s.String
	}
	ids := func() []string {
		t.Helper()
		rows, err := mainDB.QueryContext(ctx, "SELECT id FROM reels ORDER BY id")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var out []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			out = append(out, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return out
	}
	open := func() {
		t.Helper()
		if mainDB != nil && mainDB != prev {
			_ = mainDB.Close()
		}
		if err := Open(path); err != nil {
			t.Fatalf("Open: %v", err)
		}
	}

	open()
	if got := indexSQL(); got != wantDDL {
		t.Fatalf("fresh DB index = %q, want %q", got, wantDDL)
	}
	for i, id := range wantIDs {
		if _, err := mainDB.ExecContext(ctx, `INSERT INTO reels (id, status, created_at, updated_at) VALUES (?, 'published', ?, ?)`, id, 1000+i, 1000+i); err != nil {
			t.Fatalf("insert %s: %v", id, err)
		}
	}
	// Simulate a pre-R3 DB: drop the index through a raw handle, then close everything.
	raw, err := OpenSqlite(path)
	if err != nil {
		t.Fatalf("OpenSqlite: %v", err)
	}
	if _, err := raw.ExecContext(ctx, "DROP INDEX "+newIndexName); err != nil {
		_ = raw.Close()
		t.Fatalf("drop index: %v", err)
	}
	_ = raw.Close()
	_ = mainDB.Close()

	for pass := 1; pass <= 2; pass++ {
		open()
		if got := indexSQL(); got != wantDDL {
			t.Fatalf("reopen %d: index = %q, want %q", pass, got, wantDDL)
		}
		if got := ids(); !reflect.DeepEqual(got, wantIDs) {
			t.Fatalf("reopen %d: rows = %v, want %v", pass, got, wantIDs)
		}
	}
}

// ListReelsFiltered runs exactly the builder's SQL; an empty account scope runs nothing.
func TestListReelsFilteredRunsBuilderSQL(t *testing.T) {
	e := newPlanEnv(t)
	ctx := context.Background()
	f := ReelFilter{Statuses: []string{"published"}, Accounts: []string{"a1"}, Trial: ptr(false), Limit: 5, After: &reelAfter{V: 9, ID: "z"}}
	e.rec.reset()
	ListReelsFiltered(ctx, f)
	want, _ := buildReelListSQL(f)
	got := e.rec.snapshot()
	if len(got) != 1 || got[0].sql != want {
		t.Fatalf("recorded %+v, want one statement %q", got, want)
	}
	e.rec.reset()
	if rows, more := ListReelsFiltered(ctx, ReelFilter{Accounts: []string{}, Limit: 5}); rows != nil || more {
		t.Fatalf("empty scope returned %v, %v", rows, more)
	}
	if got := e.rec.snapshot(); len(got) != 0 {
		t.Fatalf("empty scope ran a query: %+v", got)
	}
}

// A negative limit (a bad HISTORY_LIMIT) behaves as 0 instead of panicking on all[:-1].
func TestListReelsFilteredNegativeLimit(t *testing.T) {
	e := newPlanEnv(t)
	e.insertRaw(t, "r1", "queued", 1000, nil, nil)
	e.insertRaw(t, "r2", "queued", 2000, nil, nil)
	rows, more := ListReelsFiltered(context.Background(), ReelFilter{Limit: -1})
	if len(rows) != 0 || !more {
		t.Fatalf("Limit -1: rows=%d more=%v, want 0 rows and more=true", len(rows), more)
	}
}

// ── FIFO and keyset behaviour (CI) ──────────────────────────────────────────

func (e *planEnv) insertRaw(t *testing.T, id, status string, createdAt int64, trial *string, publishAt *int64) {
	t.Helper()
	e.exec(t, `INSERT INTO reels (id, status, created_at, updated_at, trial_strategy, publish_at) VALUES (?, ?, ?, ?, ?, ?)`,
		id, status, createdAt, createdAt, trial, publishAt)
}

// 1f5ae3e regression: same-millisecond uploads come back in insertion (rowid) order, with the
// index absent and present (the new index must not reorder ties by id).
func TestQueuedReelsFIFOSameMillisecond(t *testing.T) {
	e := newPlanEnv(t)
	// Ids sort a < b < c < d, insertion order is d, a, c, b.
	for _, id := range []string{"id-d", "id-a", "id-c", "id-b"} {
		e.insertRaw(t, id, "queued", 2000, nil, nil)
	}
	e.insertRaw(t, "id-z-older", "queued", 1000, nil, nil)
	e.insertRaw(t, "id-newer", "queued", 3000, nil, nil)
	e.insertRaw(t, "id-other-status", "failed", 2000, nil, nil)
	want := []string{"id-z-older", "id-d", "id-a", "id-c", "id-b", "id-newer"}
	for _, present := range []bool{false, true} {
		e.setIndex(t, present)
		var got []string
		for _, r := range QueuedReels(context.Background()) {
			got = append(got, r.ID)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("index present=%v: QueuedReels = %v, want %v", present, got, want)
		}
	}
}

// Keyset paging over tie groups of 5 equal created_at values that straddle page boundaries
// (page size 7): the pages read without the index and with it are identical, and their
// concatenation equals one full ORDER BY read (no duplicates, no gaps).
func TestKeysetPagesSameWithAndWithoutIndex(t *testing.T) {
	e := newPlanEnv(t)
	statuses := []string{"queued", "processing", "scheduled", "published", "failed", "deleted"}
	const perStatus, pageSize = 23, 7 // 23 is prime, so (i*7)%23 permutes ids away from insertion order
	tieKey := map[string]int64{}      // id -> the value paged on (created_at, or publish_at when scheduled)
	for _, st := range statuses {
		for i := 0; i < perStatus; i++ {
			var trial *string
			if i%3 == 0 {
				trial = ptr("TRIAL")
			}
			var publishAt *int64
			if st == "scheduled" {
				publishAt = ptr(int64(5000 + (i/5)*10))
			}
			id := fmt.Sprintf("%s-%02d", st, (i*7)%perStatus)
			tieKey[id] = int64(1000 + (i/5)*10)
			if publishAt != nil {
				tieKey[id] = *publishAt
			}
			e.insertRaw(t, id, st, int64(1000+(i/5)*10), trial, publishAt)
		}
	}

	type result struct{ pages [][]string }
	readPages := func(f ReelFilter) result {
		f.Limit = pageSize
		var res result
		for guard := 0; guard < 20; guard++ {
			rows, more := ListReelsFiltered(context.Background(), f)
			var ids []string
			for _, r := range rows {
				ids = append(ids, r.ID)
			}
			res.pages = append(res.pages, ids)
			if !more {
				return res
			}
			last := rows[len(rows)-1]
			v := last.CreatedAt
			if ReelListMode(f.Statuses) == "scheduled" {
				v = *last.PublishAt
			}
			f.After = &reelAfter{V: v, ID: last.ID}
		}
		t.Fatalf("paging did not terminate for %+v", f)
		return res
	}
	fullRead := func(st string, trial *bool) []string {
		order := "created_at DESC, id DESC"
		if st == "scheduled" {
			order = "publish_at ASC, id ASC"
		}
		q := "SELECT id FROM reels WHERE status = ?"
		if trial != nil {
			q += " AND trial_strategy IS " + trialNullness(*trial)
		}
		rows, err := e.raw.QueryContext(context.Background(), q+" ORDER BY "+order, st)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		return ids
	}

	trials := map[string]*bool{"trial-nil": nil, "trial-true": ptr(true), "trial-false": ptr(false)}
	trialNames := []string{"trial-nil", "trial-true", "trial-false"}
	for _, st := range statuses {
		for _, tn := range trialNames {
			t.Run(st+"/"+tn, func(t *testing.T) {
				f := ReelFilter{Statuses: []string{st}, Trial: trials[tn]}
				e.setIndex(t, false)
				before := readPages(f)
				e.setIndex(t, true)
				after := readPages(f)
				if !reflect.DeepEqual(before.pages, after.pages) {
					t.Fatalf("pages differ\nwithout index: %v\nwith index:    %v", before.pages, after.pages)
				}
				var flat []string
				seen := map[string]bool{}
				for _, p := range after.pages {
					for _, id := range p {
						if seen[id] {
							t.Fatalf("duplicate id %s across pages", id)
						}
						seen[id] = true
						flat = append(flat, id)
					}
				}
				if want := fullRead(st, trials[tn]); !reflect.DeepEqual(flat, want) {
					t.Fatalf("pages %v\n!= full ORDER BY read %v", flat, want)
				}
				if tn == "trial-nil" {
					// The first page boundary falls inside a tie group.
					if len(after.pages) < 2 {
						t.Fatalf("expected at least 2 pages, got %v", after.pages)
					}
					p1, p2 := after.pages[0], after.pages[1]
					if k1, k2 := tieKey[p1[len(p1)-1]], tieKey[p2[0]]; k1 != k2 {
						t.Fatalf("page boundary is not inside a tie group (%d vs %d): the test no longer exercises ties", k1, k2)
					}
				}
			})
		}
	}
}

// ── statement coverage and plan dump ────────────────────────────────────────

var callSiteRE = regexp.MustCompile(`\b(QueryContext|ExecContext|QueryRowContext)\(`)

// storeSource returns store.go's lines.
func storeSource(t *testing.T) []string {
	t.Helper()
	_, thisFile, _, _ := runtime.Caller(0)
	b, err := os.ReadFile(filepath.Join(filepath.Dir(thisFile), "store.go"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(string(b), "\n")
}

// enclosingFunc: name of the top-level func containing 1-based line ln.
func enclosingFunc(lines []string, ln int) string {
	for i := ln - 1; i >= 0; i-- {
		if strings.HasPrefix(lines[i], "func ") {
			s := strings.TrimPrefix(lines[i], "func ")
			if j := strings.IndexAny(s, "([ "); j >= 0 {
				s = s[:j]
			}
			return s
		}
	}
	return ""
}

// driveAll runs every store.go function that issues SQL against the recording mainDB, on a DB
// seeded with one row per status so row-dependent branches execute (PruneTerminalReels returns
// early without ids, AssignNullAccounts needs a NULL-account row).
func driveAll(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UnixMilli()
	acct := ptr("acct")
	ins := func(r ReelInsert) {
		t.Helper()
		if err := InsertReel(ctx, r); err != nil {
			t.Fatalf("InsertReel %s: %v", r.ID, err)
		}
	}
	ins(ReelInsert{ID: "r-queued", Status: "queued", Uploader: "u1", StoredName: ptr("q.mp4"), Caption: ptr("c")})
	ins(ReelInsert{ID: "r-proc", Status: "processing", Uploader: "u1", StoredName: ptr("p.mp4"), Account: acct, Caption: ptr("c")})
	ins(ReelInsert{ID: "r-sched", Status: "scheduled", Uploader: "u1", PublishAt: ptr(now + 3600_000), Account: acct}) // no caption
	ins(ReelInsert{ID: "r-pub", Status: "queued", Uploader: "u2", StoredName: ptr("pub.mp4"), Account: acct, Caption: ptr("c")})
	ins(ReelInsert{ID: "r-failed", Status: "queued", Uploader: "u2", StoredName: ptr("f.mp4"), Caption: ptr("c")})
	ins(ReelInsert{ID: "r-deleted", Status: "queued", Uploader: "u2", StoredName: ptr("d.mp4"), Account: acct, Caption: ptr("c")})
	ins(ReelInsert{ID: "r-prune", Status: "queued", Uploader: "u3", Caption: ptr("c")})
	ins(ReelInsert{ID: "r-misc", Status: "queued", Uploader: "u1", Account: acct, Caption: ptr("c"), TrialStrategy: ptr("MANUAL")})
	UpdateReelMap(ctx, "r-pub", map[string]any{"status": "published", "published_at": now, "ig_media_id": "m1", "permalink": "p"})
	UpdateReelMap(ctx, "r-failed", map[string]any{"status": "failed", "error": "e"})
	UpdateReelMap(ctx, "r-deleted", map[string]any{"status": "deleted", "ig_media_id": "m2", "ig_deleted": 1})
	UpdateReelMap(ctx, "r-prune", map[string]any{"status": "failed", "error": "e"})
	UpdateReelMap(ctx, "r-proc", map[string]any{"status": "processing"})
	UpdateReelMap(ctx, "r-misc", map[string]any{"caption": "x"})

	// agent tokens and labels
	InsertAgentTokenRow(ctx, "lbl", "hash", []string{"s"}, now, false)
	InsertAgentTokenRow(ctx, "lbl2", "hash2", nil, now, true)
	ListAgentTokenRows(ctx)
	SetAgentTokenScopes(ctx, "lbl", []string{"t"})
	SetAgentTokenHash(ctx, "lbl", "h3", now)
	TouchAgentTokenRow(ctx, "lbl", now)
	RevokeAgentTokenRow(ctx, "lbl", now)
	UploaderLabelInUse(ctx, "u1")
	UploaderLabelInUse(ctx, "no-such-label") // falls through to the retired_labels lookup

	// reads
	_, _ = GetReelE(ctx, "r-pub")
	_, _ = ReelsByMediaID(ctx, "m1")
	f := ReelFilter{Statuses: []string{"published"}, Accounts: []string{"acct"}, Trial: ptr(false), Limit: 10, After: &reelAfter{V: now, ID: "z"}}
	ListReelsFiltered(ctx, f)
	ListReelsFiltered(ctx, ReelFilter{Statuses: []string{"scheduled"}, Limit: 10})
	ListEvictableNames(ctx)
	CountScheduledForAccount(ctx, "acct", true, false)
	CountScheduledForAccount(ctx, "acct", false, true)
	NextSlotFreeAt(ctx, "acct", true, false, 3, 2)
	CountQueuedForAccount(ctx, "acct", true, false)
	QueuedReels(ctx)
	ListProcessingReels(ctx)
	ListEvictableFiles(ctx, 10)
	ListJanitorFiles(ctx, now)
	ListStoredNames(ctx)
	DueScheduledReels(ctx, now+7200_000)
	ListMatchableReels(ctx, "acct")
	ListCaptionlessScheduled(ctx)
	ReelStats(ctx)

	// idempotency keys
	ClaimIdempotencyKey(ctx, "ag", "k", "fp", "n1", now, now-1, now-2)
	GetIdempotencyRow(ctx, "ag", "k")
	LinkIdempotencyKey(ctx, "ag", "k", "n1", "r-misc")
	ClaimIdempotencyKey(ctx, "ag", "k2", "fp", "n2", now, now-1, now-2)
	ReleaseIdempotencyClaim(ctx, "ag", "k2", "n2")
	PruneIdempotencyKeys(ctx, now-1000)

	// meta and scopes
	SetMeta(ctx, "k", "v")
	_, _, _ = GetMetaE(ctx, "k")
	DeleteMetaMain(ctx, "k")
	_, _ = ListMetaKeysWithPrefix(ctx, "k")
	if err := WithFullSync(ctx, func(ctx context.Context) error { SetMeta(ctx, "k2", "v"); return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := InsertReelWithinCap(ctx, ReelInsert{ID: "r-cap", Status: "scheduled", Uploader: "u1", PublishAt: ptr(now + 9000_000), Account: acct}, 5, true); err != nil {
		t.Fatal(err)
	}
	if _, err := InsertReelQueuedWithinCap(ctx, ReelInsert{ID: "r-qcap", Uploader: "u1", Account: acct}, 5, true); err != nil {
		t.Fatal(err)
	}

	// writes
	AssignNullAccounts(ctx, "acct") // before the claims pin accounts
	ClaimQueuedReel(ctx, "r-queued", now, acct)
	FailQueuedReel(ctx, "r-qcap", "e")
	FailMissedResumedReel(ctx, "r-qcap", now)
	ConvertOrphanFailed(ctx, "r-proc", "e")
	ConvertOrphanQueued(ctx, "r-misc", now)
	ReleaseStoredName(ctx, "r-failed", "f.mp4", []string{"failed", "deleted"})
	ClaimScheduledReel(ctx, "r-sched", now+7200_000, acct)
	ClaimScheduledReel(ctx, "r-cap", now+99000_000, nil)
	FailMissedReel(ctx, "r-sched", now)
	FailScheduledReel(ctx, "r-sched", "e")
	RescheduleReel(ctx, "r-sched", now)
	SetReelCover(ctx, "r-sched", ptr(int64(1)), ptr("u"))
	SetReelEdgeMediaID(ctx, "r-pub", "edge")
	ArmRetry(ctx, "r-failed", PublishSnap{}, false, "acct", "")
	ArmRetry(ctx, "r-failed", PublishSnap{Container: ptr("c1"), Marker: ptr(int64(1))}, true, "acct", "queued")
	MarkLiveUnconfirmed(ctx, "r-failed", PublishSnap{}, "boom")
	MarkReelDeleted(ctx, "r-misc", true, nil)
	MarkReelDeleted(ctx, "r-misc", false, &DeleteExpect{Status: "queued", Publish: &struct {
		Snap            PublishSnap
		LiveUnconfirmed bool
	}{Snap: PublishSnap{}, LiveUnconfirmed: true}})
	PruneTerminalReels(ctx, now+1_000_000, 10, now) // last: deletes r-prune
}

// excludedFuncs: functions whose SQL runs on OpenSqlite's own handle or before the mainDB swap
// (boot migration, the auto_vacuum conversion), so the wrapper cannot see it.
var excludedFuncs = map[string]bool{"Open": true, "OpenSqlite": true, "EnsureIncrementalVacuum": true}

// Every QueryContext/ExecContext/QueryRowContext call site in store.go (minus the boot-time
// set above) must be hit by driveAll, and every queryReels caller must have issued a statement.
func TestStatementCoverageByCallSite(t *testing.T) {
	e := newPlanEnv(t)
	e.rec.reset()
	driveAll(t)
	lines := storeSource(t)

	wantLines := map[int]string{}
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "//") || !callSiteRE.MatchString(l) {
			continue
		}
		fn := enclosingFunc(lines, i+1)
		if excludedFuncs[fn] {
			continue
		}
		wantLines[i+1] = fn
	}
	gotLines := map[int]bool{}
	gotLabels := map[string]bool{}
	for _, r := range e.rec.snapshot() {
		if r.line == 0 {
			t.Errorf("recorded statement has no store.go call-site line (stack walk failed): %q", r.sql)
		}
		gotLines[r.line] = true
		gotLabels[r.label] = true
	}
	var missing []string
	for ln, fn := range wantLines {
		if !gotLines[ln] {
			missing = append(missing, fmt.Sprintf("store.go:%d (%s)", ln, fn))
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("call sites never executed by driveAll: %s", strings.Join(missing, ", "))
	}
	var extra []int
	for ln := range gotLines {
		if _, ok := wantLines[ln]; !ok {
			extra = append(extra, ln)
		}
	}
	sort.Ints(extra)
	if len(extra) > 0 {
		t.Errorf("recorded store.go lines that are not call sites (grep and stack disagree): %v", extra)
	}
	for i, l := range lines {
		if strings.Contains(l, "queryReels(ctx, q") && !strings.HasPrefix(l, "func ") {
			if fn := enclosingFunc(lines, i+1); !gotLabels[fn] {
				t.Errorf("queryReels caller %s (store.go:%d) issued no statement", fn, i+1)
			}
		}
	}
}

type dumpRow struct {
	label, where, sql string
	args              []any
}

// TestDumpReelPlans writes every captured statement's plan with and without the R3 index as a
// markdown table to the file named by R3_PLAN_DUMP; it asserts nothing and is skipped otherwise.
func TestDumpReelPlans(t *testing.T) {
	out := os.Getenv("R3_PLAN_DUMP")
	if out == "" {
		t.Skip("set R3_PLAN_DUMP=<file> to write the before/after plan table")
	}
	e := newPlanEnv(t)
	e.rec.reset()
	driveAll(t)

	var rows []dumpRow
	seen := map[string]bool{}
	for _, r := range e.rec.snapshot() {
		if seen[r.sql] || strings.HasPrefix(strings.TrimSpace(r.sql), "PRAGMA") {
			continue
		}
		seen[r.sql] = true
		rows = append(rows, dumpRow{label: r.label, where: fmt.Sprintf("store.go:%d", r.line), sql: r.sql, args: nilArgs(r.sql)})
	}
	// Boot-time backfills run on OpenSqlite's handle before any swap: copied text from Open.
	for _, s := range []string{
		`UPDATE reels SET publish_sent_at = created_at
			WHERE ig_container_id IS NOT NULL AND ig_media_id IS NULL AND status IN ('processing','failed')
			  AND (publish_sent_at IS NULL
			       OR (publish_sent_at = 0 AND ig_container_id IS NOT publish_marker_container))`,
		`UPDATE reels SET terminal_at = updated_at
			WHERE terminal_at IS NULL AND status IN ('published','failed','deleted')`,
	} {
		rows = append(rows, dumpRow{label: "Open backfill (copied text)", where: "store.go Open", sql: s})
	}
	// The ListReelsFiltered matrix, with real builder arguments.
	after := &reelAfter{V: 5000, ID: "x"}
	statusSets := map[string][]string{"published": {"published"}, "published+failed": {"published", "failed"}, "scheduled": {"scheduled"}}
	for _, sn := range []string{"published", "published+failed", "scheduled"} {
		for _, scope := range []string{"master", "scoped"} {
			for _, tn := range []string{"trial-nil", "trial-true", "trial-false"} {
				for _, cur := range []string{"nocursor", "after"} {
					f := ReelFilter{Statuses: statusSets[sn], Limit: 50}
					if scope == "scoped" {
						f.Accounts = []string{"a1", "a2"}
					}
					switch tn {
					case "trial-true":
						f.Trial = ptr(true)
					case "trial-false":
						f.Trial = ptr(false)
					}
					if cur == "after" {
						f.After = after
					}
					q, args := buildReelListSQL(f)
					rows = append(rows, dumpRow{label: fmt.Sprintf("ListReelsFiltered[%s/%s/%s/%s]", sn, scope, tn, cur), where: "builder", sql: q, args: args})
				}
			}
		}
	}
	for name, f := range map[string]ReelFilter{
		"published/uploader":       {Statuses: []string{"published"}, UploaderSet: true, Uploader: ptr("u1"), Trial: ptr(false), Limit: 50},
		"published/uploader-null":  {Statuses: []string{"published"}, UploaderSet: true, UploaderNull: true, Trial: ptr(false), Limit: 50},
		"published/publish-range":  {Statuses: []string{"published"}, PublishFrom: ptr(int64(1)), PublishTo: ptr(int64(9)), Trial: ptr(false), Limit: 50},
		"scheduled/publish-range":  {Statuses: []string{"scheduled"}, PublishFrom: ptr(int64(1)), PublishTo: ptr(int64(9)), Trial: ptr(false), Limit: 50},
		"no-status/unfiltered":     {Limit: 50},
		"no-status/trial-false":    {Trial: ptr(false), Limit: 50},
		"published/single-account": {Statuses: []string{"published"}, Account: ptr("a1"), Trial: ptr(false), Limit: 50},
	} {
		q, args := buildReelListSQL(f)
		rows = append(rows, dumpRow{label: "ListReelsFiltered[" + name + "]", where: "builder", sql: q, args: args})
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].label < rows[j].label })

	colsOneLine := regexp.MustCompile(`\s+`).ReplaceAllString(reelColumns, " ")
	short := func(s string) string {
		s = strings.TrimSpace(regexp.MustCompile(`\s+`).ReplaceAllString(s, " "))
		s = strings.ReplaceAll(s, colsOneLine, "<reelColumns>")
		return strings.ReplaceAll(s, "|", `\|`)
	}
	plans := func(present bool) []string {
		e.setIndex(t, present)
		res := make([]string, len(rows))
		for i, r := range rows {
			res[i] = strings.ReplaceAll(e.explain(t, r.sql, r.args...), "|", `\|`)
		}
		return res
	}
	before := plans(false)
	after2 := plans(true)

	var b strings.Builder
	b.WriteString("# R3 plan table: " + newIndexName + " absent (before) vs present (after)\n\n")
	b.WriteString("Index DDL under test: `" + e.indexSQL(t) + "`\n\n")
	b.WriteString("| # | statement | site | SQL | plan before | plan after | changed |\n|---|---|---|---|---|---|---|\n")
	changed := 0
	for i, r := range rows {
		ch := "no"
		if before[i] != after2[i] {
			ch = "YES"
			changed++
		}
		fmt.Fprintf(&b, "| %d | %s | %s | `%s` | %s | %s | %s |\n", i+1, r.label, r.where, short(r.sql), before[i], after2[i], ch)
	}
	fmt.Fprintf(&b, "\n%d statements, %d with a changed plan.\n", len(rows), changed)
	if err := os.WriteFile(out, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}
