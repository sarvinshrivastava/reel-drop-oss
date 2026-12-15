package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// tIgFreelist reads freelist_count of the main DB through the locked handle.
func tIgFreelist(t *testing.T) int64 {
	t.Helper()
	q, release := dbFor(appCtx)
	defer release()
	return pragmaNumber(q, "freelist_count")
}

// tIgMakeFreePages writes then deletes enough meta rows to leave free pages.
func tIgMakeFreePages(t *testing.T) {
	t.Helper()
	big := strings.Repeat("x", 3000)
	for i := 0; i < 200; i++ {
		setMeta(appCtx, "tig_fill_"+itoa(int64(i)), big)
	}
	q, release := dbFor(appCtx)
	defer release()
	if _, err := q.ExecContext(appCtx, "DELETE FROM meta WHERE key LIKE 'tig_fill_%'"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := q.ExecContext(appCtx, "PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatalf("checkpoint: %v", err)
	}
}

// X7: PRAGMA incremental_vacuum(N) frees one page per step; the rows must be
// drained or only one page is returned (all rows are read).
func TestIncrementalVacuumFrees(t *testing.T) {
	newTestDB(t)
	tIgMakeFreePages(t)
	before := tIgFreelist(t)
	if before < 20 {
		t.Fatalf("setup: freelist %d, want ≥ 20", before)
	}
	within(t, 2*time.Second, "vacuum 5", func() {
		q, release := dbFor(appCtx)
		defer release()
		vacuumAndCheckpoint(q, "reel-drop.db", 5)
	})
	if got := before - tIgFreelist(t); got != 5 {
		t.Fatalf("vacuum(5) freed %d pages, want 5", got)
	}
	within(t, 2*time.Second, "vacuum all", func() {
		q, release := dbFor(appCtx)
		defer release()
		vacuumAndCheckpoint(q, "reel-drop.db", 1_000_000)
	})
	if got := tIgFreelist(t); got != 0 {
		t.Fatalf("freelist after vacuum(1e6) = %d, want 0", got)
	}
}

// X7: the daily reel shed vacuums through the locked handle and frees pages.
func TestShedReelDbVacuums(t *testing.T) {
	newTestDB(t)
	tIgMakeFreePages(t)
	within(t, 2*time.Second, "shedReelDb", func() { shedReelDb(nowMs()) })
	if got := tIgFreelist(t); got != 0 {
		t.Fatalf("freelist after shed = %d, want 0", got)
	}
}

// tIgResetStorageDamping clears the per-process notice damping.
func tIgResetStorageDamping() {
	storageMu.Lock()
	storageInFlight = map[string]bool{}
	storageDelivered = map[string]int64{}
	storageAttempt = map[string]int64{}
	maintenanceRunning = false
	storageMu.Unlock()
}

// R19: the 507 path never waits on ntfy (the page is fired without waiting).
func TestStorageFull507NotBlockedByNtfy(t *testing.T) {
	newTestDB(t)
	tIgResetStorageDamping()
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(1500 * time.Millisecond)
		w.WriteHeader(200)
	}))
	t.Cleanup(slow.Close)
	oldBase, oldFail, oldAgents := config.NTFY_BASE, config.NTFY_TOPIC_FAIL, config.NTFY_TOPIC_AGENTS
	config.NTFY_BASE, config.NTFY_TOPIC_FAIL, config.NTFY_TOPIC_AGENTS = slow.URL, "tig-fail", "tig-agents"
	t.Cleanup(func() {
		config.NTFY_BASE, config.NTFY_TOPIC_FAIL, config.NTFY_TOPIC_AGENTS = oldBase, oldFail, oldAgents
	})
	t.Cleanup(bg.Wait) // LIFO: the pages finish before config is restored and the DBs close
	within(t, 300*time.Millisecond, "reportVideoStorageFull", func() { reportVideoStorageFull(10, 5) })
	within(t, 300*time.Millisecond, "reportDiskFloor", func() { reportDiskFloor(1) })
}

// Critical path: the daily shed prunes terminal reels past retention and old
// idempotency rows, sheds insights history under the sweep lock, and records
// its summary; a second run inside the day is a no-op.
func TestStorageShedCriticalPath(t *testing.T) {
	newTestDB(t)
	t.Cleanup(bg.Wait)
	tIgResetStorageDamping()
	now := nowMs()
	old := now - (config.REEL_TERMINAL_KEEP_DAYS+2)*dayMs
	tIgExec(t, "INSERT INTO reels (id, status, created_at, updated_at, terminal_at) VALUES ('oldfail', 'failed', ?, ?, ?)", old, old, old)
	tIgExec(t, "INSERT INTO reels (id, status, created_at, updated_at, terminal_at) VALUES ('newfail', 'failed', ?, ?, ?)", now, now, now)
	tIgExec(t, "INSERT INTO reels (id, status, created_at, updated_at) VALUES ('sched', 'scheduled', ?, ?)", old, old)
	tIgExec(t, "INSERT INTO idempotency_keys (agent, key, fingerprint, nonce, reel_id, created_at) VALUES ('a', 'k-old', 'f', 'n', 'newfail', ?)", now-2*dayMs)
	tIgExec(t, "INSERT INTO idempotency_keys (agent, key, fingerprint, nonce, reel_id, created_at) VALUES ('a', 'k-new', 'f', 'n', 'newfail', ?)", now)

	setInsightsState(InsightsOn, "")
	t.Cleanup(func() { setInsightsState(InsightsDisabled, "") })
	tIgExecIns(t, "INSERT INTO accounts (id, label, ig_user_id, slug, created_at) VALUES (1, 'acct', '111', 'acct', 1)")
	tIgExecIns(t, "INSERT INTO media (id, account_id, edge_media_id, first_seen_at) VALUES (10, 1, 'm10', 1)")
	expired := now - (config.SNAPSHOT_KEEP_DAYS+2)*dayMs
	tIgExecIns(t, "INSERT INTO snapshots (media_id, captured_at, views) VALUES (10, ?, 1)", expired)
	tIgExecIns(t, "INSERT INTO snapshots (media_id, captured_at, views) VALUES (10, ?, 2)", now)

	if !runStorageMaintenance(now) {
		t.Fatal("maintenance did not run")
	}
	q, release := dbFor(appCtx)
	var reels []string
	rows, err := q.QueryContext(appCtx, "SELECT id FROM reels ORDER BY id")
	if err != nil {
		release()
		t.Fatal(err)
	}
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		reels = append(reels, id)
	}
	_ = rows.Close()
	var keys int
	_ = q.QueryRowContext(appCtx, "SELECT COUNT(*) FROM idempotency_keys").Scan(&keys)
	release()
	if strings.Join(reels, ",") != "newfail,sched" {
		t.Fatalf("reels after shed = %v, want newfail,sched (only the expired terminal row pruned)", reels)
	}
	if keys != 1 {
		t.Fatalf("idempotency rows after shed = %d, want 1", keys)
	}
	var snaps int
	igWithDb(func(db dbQuerier, _ string) {
		_ = db.QueryRowContext(appCtx, "SELECT COUNT(*) FROM snapshots").Scan(&snaps)
	})
	if snaps != 1 {
		t.Fatalf("snapshots after shed = %d, want 1 (expired history dropped, latest kept)", snaps)
	}
	at, summary := lastShed()
	if at == nil || summary == nil || summary.Reels == nil || *summary.Reels != 1 || summary.Insights == nil {
		t.Fatalf("shed summary = %v %+v", at, summary)
	}
	if igIsSweepBusy() {
		t.Fatal("sweep lock left held")
	}
	// A second run inside the day does not shed again.
	tIgExec(t, "INSERT INTO reels (id, status, created_at, updated_at, terminal_at) VALUES ('old2', 'failed', ?, ?, ?)", old, old, old)
	runStorageMaintenance(now + 60_000)
	if r := getReel(appCtx, "old2"); r == nil {
		t.Fatal("second run inside the day shed again")
	}
}
