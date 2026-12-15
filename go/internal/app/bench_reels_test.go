package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http/httptest"
	"os"
	"regexp"
	"runtime"
	"sort"
	"testing"
	"time"
)

// R3 benchmark (not CI): the status-leading index idx_reels_status_created on a 50k-row DB.
// Run from go/: BENCH_REELS=1 go test -run TestBenchReels -v -timeout 30m ./internal/app
//
// Each measurement runs BEFORE (index dropped) and AFTER (index present) on the same DB, one
// idle machine. A figure is the median of benchSamples samples; a sample is the mean of
// enough iterations to fill ~benchSampleTarget. Output lines: "BENCH\t<group>\t<name>\t<phase>\t<ns>".
// The seed is deterministic (no RNG): 5-row created_at tie groups, rows spread over 7 days
// ending now. The DB is the test's own temp DB; tGoldenEnv restores every package-level seam.
const (
	benchRows         = 50_000
	benchSamples      = 10
	benchSampleTarget = 25 * time.Millisecond
	benchBatch        = 500
	benchHour         = int64(3_600_000)
)

const benchIdx = "idx_reels_status_created"

var benchColsRE = regexp.MustCompile(`^[a-z_, ]+$`)

type benchStore struct {
	t     *testing.T
	order []string
	vals  map[string]map[string]time.Duration
}

func (b *benchStore) rec(group, name, phase string, d time.Duration) {
	key := group + "\t" + name
	if b.vals[key] == nil {
		b.vals[key] = map[string]time.Duration{}
		b.order = append(b.order, key)
	}
	b.vals[key][phase] = d
	b.t.Logf("BENCH\t%s\t%s\t%s\t%d", group, name, phase, d.Nanoseconds())
}

func benchMedian(ds []time.Duration) time.Duration {
	s := append([]time.Duration(nil), ds...)
	sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
	return s[len(s)/2]
}

// benchTime: median over benchSamples samples of the per-call time of fn.
func benchTime(fn func()) time.Duration {
	fn() // warm the page cache and the statement path
	t0 := time.Now()
	fn()
	one := time.Since(t0)
	iters := 1
	if one > 0 && one < benchSampleTarget {
		iters = int(benchSampleTarget / one)
	}
	if iters > 5000 {
		iters = 5000
	}
	samples := make([]time.Duration, 0, benchSamples)
	for s := 0; s < benchSamples; s++ {
		t0 := time.Now()
		for i := 0; i < iters; i++ {
			fn()
		}
		samples = append(samples, time.Since(t0)/time.Duration(iters))
	}
	return benchMedian(samples)
}

type benchSeedInfo struct {
	base int64 // created_at of group 0
}

// benchStatus: the deterministic status mix (60% published, 15% failed, 13% deleted, 6% scheduled, 4% queued, 2% processing).
func benchStatus(i int) string {
	switch m := i % 100; {
	case m < 60:
		return "published"
	case m < 75:
		return "failed"
	case m < 88:
		return "deleted"
	case m < 94:
		return "scheduled"
	case m < 98:
		return "queued"
	default:
		return "processing"
	}
}

func benchSeed(t *testing.T, si benchSeedInfo) {
	t.Helper()
	err := withTx(appCtx, func(ctx2 context.Context) error {
		q, release := dbFor(ctx2)
		defer release()
		for i := 0; i < benchRows; i++ {
			status := benchStatus(i)
			ts := si.base + int64(i/5)*60_000 // groups of 5 rows share created_at
			var storedName, account, trial, errText, container any
			var publishAt, publishedAt, terminalAt, processingSince any
			var caption any = "caption"
			if i%10 == 3 {
				account = "acct-b"
			} else {
				account = "acct-a"
			}
			switch status {
			case "published":
				publishedAt = ts + 5000
				if i%3 == 0 {
					publishAt = ts
				}
				if i%4 == 0 {
					storedName = fmt.Sprintf("s%07d.mp4", i)
				}
				if i%40 == 3 {
					trial = "MANUAL" // all in acct-b (i%10 == 3)
				}
			case "failed":
				terminalAt = ts + 1000
				errText = "failed"
				if i%2 == 0 {
					storedName = fmt.Sprintf("s%07d.mp4", i)
				}
				if i%10 == 1 {
					container = fmt.Sprintf("c%07d", i)
				}
			case "deleted":
				terminalAt = ts + 1000
				if i%2 == 1 {
					storedName = fmt.Sprintf("s%07d.mp4", i)
				}
			case "scheduled":
				publishAt = ts + 2*24*benchHour
				if i%50 == 0 {
					caption = ""
				}
			case "processing":
				processingSince = ts
			}
			if _, err := q.ExecContext(ctx2, `INSERT INTO reels
				(id,status,caption,filename,stored_name,size_bytes,share_to_feed,uploader,account,ig_container_id,
				 error,publish_at,published_at,processing_since,terminal_at,created_at,updated_at,trial_strategy)
				VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
				fmt.Sprintf("%032x", i), status, caption, "f.mp4", storedName, 1000+i, 1,
				fmt.Sprintf("agent-%d", i%7), account, container, errText, publishAt, publishedAt,
				processingSince, terminalAt, ts, ts+1000, trial); err != nil {
				return fmt.Errorf("row %d: %w", i, err)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
}

func benchExec(t *testing.T, sqlText string) {
	t.Helper()
	q, release := dbFor(appCtx)
	defer release()
	if _, err := q.ExecContext(appCtx, sqlText); err != nil {
		t.Fatalf("exec %q: %v", sqlText, err)
	}
}

func benchHasIndex(t *testing.T) bool {
	t.Helper()
	q, release := dbFor(appCtx)
	defer release()
	var n int
	if err := q.QueryRowContext(appCtx, "SELECT COUNT(*) FROM sqlite_master WHERE type='index' AND name=?", benchIdx).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func benchIDs(t *testing.T, status string) []string {
	t.Helper()
	q, release := dbFor(appCtx)
	defer release()
	rows, err := q.QueryContext(appCtx, "SELECT id FROM reels WHERE status = ? ORDER BY id LIMIT ?", status, benchBatch)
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

func TestBenchReels(t *testing.T) {
	if os.Getenv("BENCH_REELS") == "" {
		t.Skip("set BENCH_REELS=1 to run the R3 benchmark")
	}
	h := tGoldenEnv(t)
	res := &benchStore{t: t, vals: map[string]map[string]time.Duration{}}

	// Insert cost: the same 50k seed with and without the index, alternating order, same DB
	// (DELETE FROM reels between runs).
	now := nowMs()
	si := benchSeedInfo{base: now - 7*24*benchHour}
	insWith, insWithout := []time.Duration{}, []time.Duration{}
	for k := 0; k < benchSamples; k++ {
		variants := []bool{false, true}
		if k%2 == 1 {
			variants = []bool{true, false}
		}
		for _, withIdx := range variants {
			if withIdx != benchHasIndex(t) {
				if withIdx {
					benchExec(t, benchCreateSQL(t))
				} else {
					benchExec(t, "DROP INDEX "+benchIdx)
				}
			}
			benchExec(t, "DELETE FROM reels")
			t0 := time.Now()
			benchSeed(t, si)
			d := time.Since(t0)
			if withIdx {
				insWith = append(insWith, d)
			} else {
				insWithout = append(insWithout, d)
			}
		}
	}
	res.rec("insert", "50k rows, one tx", "before", benchMedian(insWithout))
	res.rec("insert", "50k rows, one tx", "after", benchMedian(insWith))

	// Final state: index absent, fresh 50k seed.
	if benchHasIndex(t) {
		benchExec(t, "DROP INDEX "+benchIdx)
	}
	benchExec(t, "DELETE FROM reels")
	benchSeed(t, si)

	tokA, tokB := "bench-agent-a-token-0123456789abcdef", "bench-agent-b-token-0123456789abcdef"
	insertAgentTokenRow(appCtx, "bench-a", hashToken(tokA), []string{"acct-a"}, nowMs(), true)
	insertAgentTokenRow(appCtx, "bench-b", hashToken(tokB), []string{"acct-b"}, nowMs(), true)
	if !loadAgents() {
		t.Fatal("loadAgents failed")
	}

	queuedIDs, schedIDs := benchIDs(t, "queued"), benchIDs(t, "scheduled")
	if len(queuedIDs) != benchBatch || len(schedIDs) != benchBatch {
		t.Fatalf("batch ids: queued=%d scheduled=%d", len(queuedIDs), len(schedIDs))
	}

	bodies := map[string]map[string][32]byte{}
	get := func(path, token string) (int, int, [32]byte) {
		req := httptest.NewRequest("GET", path, nil)
		req.RemoteAddr = tGoldenDirect + ":40000"
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w.Code, w.Body.Len(), sha256.Sum256(w.Body.Bytes())
	}

	runAll := func(phase string) {
		runtime.GC()
		type httpCase struct{ name, path, token string }
		httpCases := []httpCase{
			{"GET /api/reels", "/api/reels", tGoldenMaster},
			{"GET /api/reels?limit=50", "/api/reels?limit=50", tGoldenMaster},
			{"GET /api/reels?status=published", "/api/reels?status=published", tGoldenMaster},
			{"GET /api/stats", "/api/stats", tGoldenMaster},
			{"GET /healthz", "/healthz", tGoldenMaster},
			{"scoped acct-b (10% of rows): GET /api/reels?status=published", "/api/reels?status=published", tokB},
			{"scoped acct-a (90% of rows): GET /api/reels?status=published", "/api/reels?status=published", tokA},
			{"scoped acct-b: GET /api/trial-reels?status=published", "/api/trial-reels?status=published", tokB},
			{"scoped acct-a (no trial rows): GET /api/trial-reels?status=published", "/api/trial-reels?status=published", tokA},
		}
		for _, c := range httpCases {
			code, n, sum := get(c.path, c.token)
			if code != 200 {
				t.Fatalf("%s: status %d", c.name, code)
			}
			if bodies[c.name] == nil {
				bodies[c.name] = map[string][32]byte{}
			}
			bodies[c.name][phase] = sum
			t.Logf("BODY\t%s\t%s\tbytes=%d", c.name, phase, n)
			c := c
			res.rec("http", c.name, phase, benchTime(func() { get(c.path, c.token) }))
		}

		cutoff := si.base + 3*24*benchHour + 12*benchHour // about half the failed/deleted rows
		far := nowMs() + 365*24*benchHour
		slugA := "acct-a"
		count := countScheduledForAccount(appCtx, slugA, true, false)
		if count < benchBatch {
			t.Fatalf("acct-a scheduled count %d < benchBatch %d: the OFFSET below would go negative", count, benchBatch)
		}
		stmt := func(name string, fn func()) { res.rec("stmt", name, phase, benchTime(fn)) }
		stmt("QueuedReels", func() { queuedReels(appCtx) })
		stmt("ListProcessingReels", func() { listProcessingReels(appCtx) })
		stmt("ListJanitorFiles", func() { listJanitorFiles(appCtx, cutoff) })
		stmt("ListEvictableFiles(10)", func() { listEvictableFiles(appCtx, 10) })
		stmt("ListEvictableNames", func() { listEvictableNames(appCtx) })
		stmt("PruneTerminalReels (cutoff=0, nothing matches, no delete)", func() { pruneTerminalReels(appCtx, 0, benchBatch, nowMs()) })
		stmt("PruneTerminalReels SELECT text, cutoff=all (copy of store.go, read only)", func() {
			q, release := dbFor(appCtx)
			defer release()
			rows, err := q.QueryContext(appCtx, `SELECT id FROM reels
				  WHERE stored_name IS NULL AND terminal_at IS NOT NULL AND terminal_at < ?
				    AND ( (status IN ('failed','deleted') AND ig_container_id IS NULL AND ig_media_id IS NULL)
				       OR (status = 'deleted' AND ig_media_id IS NOT NULL AND ig_deleted = 1) )
				  LIMIT ?`, far, benchBatch)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rows.Close() }()
			n := 0
			for rows.Next() {
				n++
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				t.Fatal("PruneTerminalReels SELECT copy returned no rows")
			}
		})
		stmt("ReelStats (all 5 statements)", func() { reelStats(appCtx) })
		stmt("ReelStats GROUP BY status (copy, read only)", func() {
			q, release := dbFor(appCtx)
			defer release()
			rows, err := q.QueryContext(appCtx, "SELECT status, COUNT(*) FROM reels GROUP BY status")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rows.Close() }()
			n := 0
			for rows.Next() {
				n++
			}
			if err := rows.Err(); err != nil {
				t.Fatal(err)
			}
			if n == 0 {
				t.Fatal("ReelStats GROUP BY copy returned no rows")
			}
		})
		stmt("DueScheduledReels", func() { dueScheduledReels(appCtx, nowMs()) })
		stmt("ListCaptionlessScheduled", func() { listCaptionlessScheduled(appCtx) })
		stmt("NextSlotFreeAt (scheduledOnAccount OFFSET 500)", func() { nextSlotFreeAt(appCtx, slugA, true, false, count, count-500) })
		stmt("CountQueuedForAccount", func() { countQueuedForAccount(appCtx, slugA, true, false) })
		stmt("CountScheduledForAccount (normal)", func() { countScheduledForAccount(appCtx, slugA, true, false) })
		stmt("CountScheduledForAccount (trial)", func() { countScheduledForAccount(appCtx, slugA, true, true) })

		// Writes: per-op time of status transitions on real rows, each batch restored to its start state.
		var claimQ, pubQ, restoreQ, claimS, restoreS []time.Duration
		for s := 0; s < benchSamples; s++ {
			t0 := time.Now()
			for _, id := range queuedIDs {
				if !claimQueuedReel(appCtx, id, nowMs(), nil) {
					t.Fatalf("ClaimQueuedReel %s did not claim", id)
				}
			}
			claimQ = append(claimQ, time.Since(t0)/benchBatch)
			t0 = time.Now()
			for _, id := range queuedIDs {
				updateReelMap(appCtx, id, map[string]any{"status": "published", "published_at": nowMs()})
			}
			pubQ = append(pubQ, time.Since(t0)/benchBatch)
			t0 = time.Now()
			for _, id := range queuedIDs {
				updateReelMap(appCtx, id, map[string]any{"status": "queued", "published_at": nil})
			}
			restoreQ = append(restoreQ, time.Since(t0)/benchBatch)
			t0 = time.Now()
			for _, id := range schedIDs {
				if !claimScheduledReel(appCtx, id, far, nil) {
					t.Fatalf("ClaimScheduledReel %s did not claim", id)
				}
			}
			claimS = append(claimS, time.Since(t0)/benchBatch)
			t0 = time.Now()
			for _, id := range schedIDs {
				updateReelMap(appCtx, id, map[string]any{"status": "scheduled"})
			}
			restoreS = append(restoreS, time.Since(t0)/benchBatch)
		}
		res.rec("write", "ClaimQueuedReel (queued->processing), per op", phase, benchMedian(claimQ))
		res.rec("write", "UpdateReelMap (processing->published), per op", phase, benchMedian(pubQ))
		res.rec("write", "UpdateReelMap (published->queued), per op", phase, benchMedian(restoreQ))
		res.rec("write", "ClaimScheduledReel (scheduled->processing), per op", phase, benchMedian(claimS))
		res.rec("write", "UpdateReelMap (processing->scheduled), per op", phase, benchMedian(restoreS))
		capIDs := queuedIDs[:50]
		res.rec("write", "UpdateReelMap (caption only, no index column), per op", phase, benchTime(func() {
			for _, id := range capIDs {
				updateReelMap(appCtx, id, map[string]any{"caption": "c"})
			}
		})/time.Duration(len(capIDs)))
	}

	if benchHasIndex(t) {
		t.Fatal("index present before the BEFORE phase")
	}
	runAll("before")

	t0 := time.Now()
	benchExec(t, benchCreateSQL(t))
	firstCreate := time.Since(t0)
	if !benchHasIndex(t) {
		t.Fatal("index missing after CREATE INDEX")
	}
	runAll("after")

	// CREATE INDEX timing: the first (above) plus nine more DROP/CREATE cycles; ends with the index present.
	creates := []time.Duration{firstCreate}
	for k := 1; k < benchSamples; k++ {
		benchExec(t, "DROP INDEX "+benchIdx)
		t0 := time.Now()
		benchExec(t, benchCreateSQL(t))
		creates = append(creates, time.Since(t0))
	}
	res.rec("create", "CREATE INDEX at 50k rows (median of 10)", "after", benchMedian(creates))
	res.rec("create", "CREATE INDEX at 50k rows (first run)", "after", firstCreate)

	// Log only, never fail: the write loops mutate processing_since/updated_at, so bodies can
	// legitimately differ between phases.
	for name, m := range bodies {
		if m["before"] != m["after"] {
			t.Logf("BODYDIFF\t%s\tbefore and after bodies differ (expected only for /api/stats and /healthz time fields)", name)
		}
	}
}

// benchCreateSQL: the index DDL under test; BENCH_REELS_COLS overrides the column list to try the
// plan's one allowed alternative (for example "status, created_at").
func benchCreateSQL(t *testing.T) string {
	t.Helper()
	cols := os.Getenv("BENCH_REELS_COLS")
	if cols == "" {
		cols = "status, created_at"
	}
	if !benchColsRE.MatchString(cols) {
		t.Fatalf("BENCH_REELS_COLS %q does not match %s", cols, benchColsRE)
	}
	return "CREATE INDEX " + benchIdx + " ON reels(" + cols + ")"
}
