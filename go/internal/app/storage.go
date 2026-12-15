package app

// Storage budget — the hourly maintenance run
// (video janitor, daily SQLite shed + vacuum, DB guard, pressure pages) and
// the damped ops/agent notices.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"
)

const dayMs = 86_400_000
const storageFullRetryS = 3600

var (
	storageMu          sync.Mutex
	storageInFlight    = map[string]bool{}
	storageDelivered   = map[string]int64{}
	storageAttempt     = map[string]int64{}
	maintenanceRunning bool
)

const storageRetryFloorMs = 10 * 60_000

func gbFmt(n int64) string { return fmt.Sprintf("%.2f", float64(n)/1e9) }

// notifyOnce: at most one notice of `kind` per 24 h. The damping key is
// written only after ntfy accepted the notice.
func notifyOnce(kind string, send func() bool, now int64) bool {
	key := "storage_page_" + kind + "_at"
	metaLast := int64(0)
	if v, ok := getMeta(appCtx, key); ok {
		metaLast = parseInt64(v)
	}
	storageMu.Lock()
	last := storageDelivered[kind]
	if metaLast > last {
		last = metaLast
	}
	if now-last < dayMs || storageInFlight[kind] || now-storageAttempt[kind] < storageRetryFloorMs {
		storageMu.Unlock()
		return false
	}
	storageInFlight[kind] = true
	storageAttempt[kind] = now
	storageMu.Unlock()
	defer func() {
		storageMu.Lock()
		delete(storageInFlight, kind)
		storageMu.Unlock()
	}()
	delivered := send()
	if delivered {
		storageMu.Lock()
		storageDelivered[kind] = now
		storageMu.Unlock()
		setMeta(appCtx, key, itoa(now))
	}
	return delivered
}

func pageOnce(kind, title, message string, now int64) bool {
	return notifyOnce(kind, func() bool { return notifyFailDelivered(title, message) }, now)
}

// reportVideoStorageFull: an upload found no room even after evicting.
// Fire-and-forget (R19): the 507 answer never waits on ntfy.
func reportVideoStorageFull(usedBytes, budgetBytes int64) {
	safeGo("report video storage full", func() { reportVideoStorageFullSync(usedBytes, budgetBytes) })
}

func reportVideoStorageFullSync(usedBytes, budgetBytes int64) {
	pageOnce("video_full", "reel-drop: video storage full",
		fmt.Sprintf("Uploads answer 507: %s GB of %s GB used and no failed/deleted reel files left to evict. Scheduled reels hold the rest — publish, delete or wait for them.", gbFmt(usedBytes), gbFmt(budgetBytes)),
		nowMs())
	notifyOnce("agents_video_full", func() bool {
		return notifyAgentsDelivered("reel-drop: uploads paused", reasonText(ReasonStorageFull, ""))
	}, nowMs())
}

// reportDiskFloor: the host volume is below STORAGE_MIN_FREE_BYTES (fire-and-forget, R19).
func reportDiskFloor(freeBytes int64) {
	safeGo("report disk floor", func() { reportDiskFloorSync(freeBytes) })
}

func reportDiskFloorSync(freeBytes int64) {
	pageOnce("disk_floor", "reel-drop: host disk nearly full",
		fmt.Sprintf("Uploads answer 507: the volume holding the videos has %s GB free, under the %s GB floor. Other containers share this disk — free space on the host.", gbFmt(freeBytes), gbFmt(config.STORAGE_MIN_FREE_BYTES)),
		nowMs())
}

// ── DB accounting ───────────────────────────────────────────────────────────

type DbStats struct {
	FileBytes  int64
	WalBytes   int64
	InUseBytes int64
}

func sizeOfFile(path string) int64 {
	st, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return st.Size()
}

func pragmaNumber(db dbQuerier, name string) int64 {
	var n int64
	row := db.QueryRowContext(context.Background(), "PRAGMA "+name)
	if err := row.Scan(&n); err != nil {
		return 0
	}
	return n
}

func dbStatsOf(db dbQuerier, path string) DbStats {
	walBytes := sizeOfFile(path + "-wal")
	return DbStats{
		FileBytes:  sizeOfFile(path) + walBytes + sizeOfFile(path+"-shm"),
		WalBytes:   walBytes,
		InUseBytes: (pragmaNumber(db, "page_count") - pragmaNumber(db, "freelist_count")) * pragmaNumber(db, "page_size"),
	}
}

// reelDbStats reads the main DB pragmas through the locked handle (dbFor), never the bare pool.
func reelDbStats() DbStats {
	q, release := dbFor(appCtx)
	defer release()
	return dbStatsOf(q, config.DB_PATH)
}

// insightsStatsIfOn: insights.db stats, or nil unless insights is "on".
func insightsStatsIfOn() *DbStats {
	if insightsState() != InsightsOn {
		return nil
	}
	var out *DbStats
	igWithDb(func(db dbQuerier, path string) {
		s := dbStatsOf(db, path)
		out = &s
	})
	return out
}

// vacuumAndCheckpoint: hand freed pages back, then fold the WAL.
func vacuumAndCheckpoint(db dbQuerier, label string, maxPages int64) {
	if maxPages < 1 {
		maxPages = 1
	}
	// incremental_vacuum frees ONE page per step: drain every row (all rows are read).
	rows, err := db.QueryContext(context.Background(), fmt.Sprintf("PRAGMA incremental_vacuum(%d)", maxPages))
	if err == nil {
		for rows.Next() {
		}
		_ = rows.Close()
	}
	var busy int64
	row := db.QueryRowContext(context.Background(), "PRAGMA wal_checkpoint(TRUNCATE)")
	var a, b, c int64
	if err := row.Scan(&a, &b, &c); err == nil {
		busy = a
	}
	if busy != 0 {
		logWarn("[storage] %s: WAL checkpoint busy — retried next run", label)
	}
}

// ── the daily shed ──────────────────────────────────────────────────────────

const shedBatch = 500
const lastShedKey = "storage_last_shed_at"
const lastInsightsShedKey = "storage_last_insights_shed_at"
const shedSlackMs = 300_000
const lastShedSummaryKey = "storage_last_shed"

func utcDayStart(t int64) int64 { return t / dayMs * dayMs }

// shedReelDb: failed/deleted reel rows past REEL_TERMINAL_KEEP_DAYS.
func shedReelDb(now int64) int {
	cutoff := now - config.REEL_TERMINAL_KEEP_DAYS*dayMs
	total := 0
	for {
		n := int(pruneTerminalReels(appCtx, cutoff, shedBatch, now))
		total += n
		if n < shedBatch {
			break
		}
	}
	pruneIdempotencyKeys(appCtx, now-dayMs)
	q, release := dbFor(appCtx)
	defer release()
	vacuumAndCheckpoint(q, "reel-drop.db", 25_000)
	return total
}

type InsightsShed struct {
	Snapshots int `json:"snapshots"`
	Sweeps    int `json:"sweeps"`
	Series    int `json:"series"`
}

// shedInsightsDb: insights history retention. nil when it did not run to
// completion (insights off, a sweep holds the lock, or shutdown mid-shed).
func shedInsightsDb(now int64) *InsightsShed {
	if insightsState() != InsightsOn || !igTryAcquireSweepLock() {
		return nil
	}
	defer igReleaseSweepLock()
	out := &InsightsShed{}
	steps := []struct {
		add func(int)
		run func(int) int
	}{
		{func(n int) { out.Snapshots += n }, func(n int) int { return igThinSnapshots(utcDayStart(now-config.SNAPSHOT_FULL_DAYS*dayMs), n) }},
		{func(n int) { out.Snapshots += n }, func(n int) int { return igExpireSnapshots(now-config.SNAPSHOT_KEEP_DAYS*dayMs, n) }},
		{func(n int) { out.Sweeps += n }, func(n int) int { return igExpireSweeps(now-config.SWEEP_KEEP_DAYS*dayMs, n) }},
		{func(n int) { out.Series += n }, func(n int) int { return igExpireAccountSeries(now-config.ACCOUNT_SERIES_KEEP_DAYS*dayMs, n) }},
	}
	for _, s := range steps {
		for {
			if insightsState() != InsightsOn {
				return nil // shutdown: stop between batches
			}
			n := s.run(shedBatch)
			s.add(n)
			if n < shedBatch {
				break
			}
			time.Sleep(1 * time.Millisecond)
		}
	}
	if insightsState() != InsightsOn {
		return nil
	}
	igWithDb(func(db dbQuerier, _ string) { vacuumAndCheckpoint(db, "insights.db", 25_000) })
	return out
}

type ShedSummary struct {
	At              int64         `json:"at"`
	Reels           *int          `json:"reels"`
	Insights        *InsightsShed `json:"insights"`
	InsightsSkipped bool          `json:"insights_skipped"`
}

func lastShed() (*int64, *ShedSummary) {
	var at *int64
	if v, ok := getMeta(appCtx, lastShedKey); ok {
		if n := parseInt64(v); n != 0 {
			at = &n
		}
	}
	var summary *ShedSummary
	if v, ok := getMeta(appCtx, lastShedSummaryKey); ok {
		var s ShedSummary
		if err := json.Unmarshal([]byte(v), &s); err == nil {
			summary = &s
		}
	}
	return at, summary
}

func storageStep(name string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			logWarn("[storage] %s failed: %v", name, r)
		}
	}()
	fn()
}

// runStorageMaintenance: the hourly maintenance run. Re-entry is a no-op.
func runStorageMaintenance(now int64) bool {
	storageMu.Lock()
	if maintenanceRunning {
		storageMu.Unlock()
		return false
	}
	maintenanceRunning = true
	storageMu.Unlock()
	defer func() {
		storageMu.Lock()
		maintenanceRunning = false
		storageMu.Unlock()
	}()

	storageStep("video janitor", func() { sweepVideoFiles(now, nil) })
	storageStep("disk floor", func() {
		if free, ok := freeDiskBytes(); ok && free < config.STORAGE_MIN_FREE_BYTES {
			reportDiskFloor(free)
		}
	})

	var reels *int
	var insights *InsightsShed
	insightsSkipped := false
	shedRan := false
	last := int64(0)
	if v, ok := getMeta(appCtx, lastShedKey); ok {
		last = parseInt64(v)
	}
	if now-last >= dayMs-shedSlackMs {
		func() {
			defer func() {
				if r := recover(); r != nil {
					logWarn("[storage] reel-drop.db shed failed: %v", r)
				}
			}()
			n := shedReelDb(now)
			reels = &n
			setMeta(appCtx, lastShedKey, itoa(now))
			shedRan = true
		}()
	}
	last = 0
	if v, ok := getMeta(appCtx, lastInsightsShedKey); ok {
		last = parseInt64(v)
	}
	if now-last >= dayMs-shedSlackMs {
		func() {
			defer func() {
				if r := recover(); r != nil {
					logWarn("[storage] insights.db shed failed: %v", r)
				}
			}()
			insights = shedInsightsDb(now)
		}()
		if insights != nil {
			setMeta(appCtx, lastInsightsShedKey, itoa(now))
			shedRan = true
		} else {
			insightsSkipped = true
		}
	}
	if shedRan {
		summary := ShedSummary{At: now, Reels: reels, Insights: insights, InsightsSkipped: insightsSkipped}
		if b, err := json.Marshal(summary); err == nil {
			setMeta(appCtx, lastShedSummaryKey, string(b))
			logInfo("[storage] shed: %s", string(b))
		}
	}

	// DB guard: page only — never delete beyond the retention above.
	var dbInUse, dbFiles int64
	storageStep("db stats", func() {
		reel := reelDbStats()
		ins := insightsStatsIfOn()
		dbInUse = reel.InUseBytes
		dbFiles = reel.FileBytes
		if ins != nil {
			dbInUse += ins.InUseBytes
			dbFiles += ins.FileBytes
		}
	})
	if dbInUse > config.STORAGE_DB_BUDGET_BYTES {
		pageOnce("db_budget", "reel-drop: databases over budget",
			fmt.Sprintf("The SQLite databases use %s GB of rows after the daily shed (budget %s GB). Nothing extra was deleted — decide whether to shorten insights retention.", gbFmt(dbInUse), gbFmt(config.STORAGE_DB_BUDGET_BYTES)),
			now)
	}
	if float64(dbFiles) >= 0.8*float64(config.STORAGE_DB_BUDGET_BYTES) {
		pageOnce("db_pressure", "reel-drop: databases at 80%",
			fmt.Sprintf("%s GB of %s GB on disk.", gbFmt(dbFiles), gbFmt(config.STORAGE_DB_BUDGET_BYTES)), now)
	}
	var videos int64
	storageStep("video usage", func() { videos = videoUsageBytes() })
	if float64(videos) >= 0.8*float64(videoBudgetBytes()) {
		pageOnce("video_pressure", "reel-drop: video storage at 80%",
			fmt.Sprintf("%s GB of %s GB used by uploaded videos (scheduled and recent failed reels).", gbFmt(videos), gbFmt(videoBudgetBytes())),
			now)
	}
	return true
}

// ── GET /api/storage (master) ───────────────────────────────────────────────

func dirBytes(dir string) int64 {
	var sum int64
	for _, f := range listRegularFiles(dir) {
		sum += f.Size
	}
	return sum
}

func dbView(s *DbStats) any {
	if s == nil {
		return nil
	}
	return map[string]any{"file_bytes": s.FileBytes, "in_use_bytes": s.InUseBytes, "wal_bytes": s.WalBytes}
}

// storageReport: what the container can see of the budget.
func storageReport() map[string]any {
	at, summary := lastShed()
	reel := reelDbStats()
	return map[string]any{
		"unit": "bytes",
		"observed": map[string]any{
			"videos": map[string]any{
				"bytes": videoUsageBytes(), "budget": videoBudgetBytes(),
				"files": videoFileCount(), "reserved": reservedVideoBytes(),
			},
			"dbs": map[string]any{
				"budget":    config.STORAGE_DB_BUDGET_BYTES,
				"reel_drop": dbView(&reel),
				"insights":  dbView(insightsStatsIfOn()),
			},
			"app_logs": map[string]any{"bytes": dirBytes(config.LOGS_DIR)},
		},
		"not_observed": "Docker image (~310 MB, two during a deploy) and container json logs (≤ 30 MB) live outside the container.",
		"last_shed_at": at,
		"last_shed":    summary,
	}
}

func isMaintenanceRunning() bool {
	storageMu.Lock()
	defer storageMu.Unlock()
	return maintenanceRunning
}
