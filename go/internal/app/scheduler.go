package app

// Scheduler for `publish_at` reels. Every tick,
// claim due scheduled reels (bounded by a PER-ACCOUNT concurrency cap) and
// hand each to the normal publish pipeline. Lateness is first-class and
// measured at claim time.

import (
	"context"
	"fmt"
	"sync"
	"time"
)

// ClaimGate: what the tick may do with one claimable reel.
type ClaimGate struct {
	Kind      string // "claim" | "skip" | "revoke"
	Slug      string // the account slug: pins, access checks, DB writes
	CapBucket string // the in-memory cap bucket (slug, or slug#trial): count + reserveActive ONLY
	Pin       *string
	Uploader  string
	Account   string
}

// claimGates: the gates every tick claim passes.
func claimGates(reel *Reel, available, migrated bool) ClaimGate {
	if !available {
		return ClaimGate{Kind: "skip"}
	}
	var slug string
	var pin *string
	if reel.Account != nil {
		slug = *reel.Account
	} else {
		d := defaultContextSync()
		if !migrated || d == nil {
			return ClaimGate{Kind: "skip"}
		}
		slug = d.Slug
		pin = &slug
	}
	// NEW variable: never reassign slug (pin aliases it and is written to reels.account).
	capBucket := bucketFor(slug, reel.TrialStrategy != nil)
	may := uploaderMayPublish(reel.Uploader, slug)
	if may == "no" {
		return ClaimGate{Kind: "revoke", Uploader: strVal(reel.Uploader), Account: slug}
	}
	if may != "yes" {
		return ClaimGate{Kind: "skip"}
	}
	if reel.Account != nil && contextBySlug(*reel.Account) == nil {
		return ClaimGate{Kind: "claim", Slug: slug, CapBucket: capBucket}
	}
	if !tokenLoadWasAttempted(slug) {
		return ClaimGate{Kind: "skip"}
	}
	return ClaimGate{Kind: "claim", Slug: slug, CapBucket: capBucket, Pin: pin}
}

// collapsedIDLines: one line per reel id, capped at 20, then "+N more".
func collapsedIDLines(ids []string) []string {
	var lines []string
	for i, id := range ids {
		if i >= maxNoticeReels {
			lines = append(lines, fmt.Sprintf("+%d more", len(ids)-maxNoticeReels))
			break
		}
		lines = append(lines, reelLineByID(id))
	}
	return lines
}

// pageBatch: one collapsed ops page + one agent notice for a batch.
func pageBatch(ids []string, opsTitle, opsWhat, agentTitle string, cls AgentReasonClass) {
	if len(ids) == 0 {
		return
	}
	shown := joinStrings(ids[:min64Int(len(ids), 3)], ", ")
	more := ""
	if len(ids) > 3 {
		more = fmt.Sprintf(" … +%d more", len(ids)-3)
	}
	safeGo("scheduler page", func() { notifyFail(opsTitle, fmt.Sprintf("%d %s: %s%s", len(ids), opsWhat, shown, more)) })
	lines := append([]string{reasonText(cls, "")}, collapsedIDLines(ids)...)
	safeGo("scheduler page", func() { notifyAgents(agentTitle, joinStrings(lines, "\n")) })
}

func min64Int(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// TickSummary: what one tick did.
type TickSummary struct {
	OK            bool
	Skipped       string
	Claimed       int
	QueuedClaimed int
	Missed        int
	Revoked       int
	ResumedMissed int
	Error         string
}

func revokedError(uploader, account string) string {
	return fmt.Sprintf("Uploader %q no longer has access to account %q — nothing was sent.", uploader, account)
}

// schedulerTickTestHook runs at the start of every tick body (tests only).
var schedulerTickTestHook func()

// tickMu serialises scheduler ticks (X10). A tick must run as one
// uninterrupted block; an external scheduler callback, the fallback
// watchdog and the local timer could otherwise overlap and exceed the
// per-account publish cap (activePublishCountFor check → claim is not atomic
// across ticks).
var tickMu sync.Mutex

// schedulerTick runs one tick, waiting for a running one (external scheduler's
// publish-tick callback and boot ticks).
func schedulerTick(now int64, maxConcurrent int) TickSummary {
	tickMu.Lock()
	defer tickMu.Unlock()
	return schedulerTickBody(now, maxConcurrent)
}

// schedulerTickTry runs one tick unless one is running (local timers skip).
func schedulerTickTry(now int64, maxConcurrent int) (TickSummary, bool) {
	if !tickMu.TryLock() {
		return TickSummary{}, false
	}
	defer tickMu.Unlock()
	return schedulerTickBody(now, maxConcurrent), true
}

// schedulerTickBody: one scheduler pass; the caller holds tickMu. The entire
// body is panic-wrapped: an unhandled throw inside the timer callback would
// kill the process.
func schedulerTickBody(now int64, maxConcurrent int) (sum TickSummary) {
	sum.OK = true
	if isShuttingDown() {
		sum.Skipped = "shutting_down"
		return
	}
	if schedulerTickTestHook != nil {
		schedulerTickTestHook()
	}
	defer func() {
		if r := recover(); r != nil {
			logError("[scheduler] tick failed: %v", r)
			sum.OK = false
			sum.Error = fmt.Sprintf("%v", r)
		}
	}()
	// Warm the manifest cache BEFORE anything reads the registry this tick.
	maybeRefreshRegistry()
	retryAgentLoadIfNeeded()

	windowMs := config.SCHEDULE_MAX_LATE_MIN * 60_000
	due := dueScheduledReels(appCtx, now)
	available := registrySnapshot().Mode == "manifest"
	migrated := nullMigrationDone()
	type claimItem struct {
		id      string
		lateMin float64
		bucket  string // the cap bucket
		pin     *string
	}
	var toClaim []claimItem
	var missed []string
	type revokeItem struct{ id, uploader, account string }
	var revoked []revokeItem
	for _, reel := range due {
		lateMin := float64(now-i64Val(reel.PublishAt)) / 60_000
		if lateMin > float64(config.SCHEDULE_MAX_LATE_MIN) {
			missed = append(missed, reel.ID)
			continue
		}
		gate := claimGates(reel, available, migrated)
		switch gate.Kind {
		case "revoke":
			revoked = append(revoked, revokeItem{reel.ID, gate.Uploader, gate.Account})
		case "claim":
			toClaim = append(toClaim, claimItem{reel.ID, lateMin, gate.CapBucket, gate.Pin})
		}
	}

	// maxConcurrent (a test override) applies to every bucket; 0 = each bucket's own cap.
	capOf := func(bucket string) int {
		if maxConcurrent > 0 {
			return maxConcurrent
		}
		return capFor(bucket)
	}
	for _, next := range toClaim {
		if !claimAndReserve(next.id, next.bucket, capOf(next.bucket), func(ctx context.Context) bool {
			return claimScheduledReel(ctx, next.id, now, next.pin)
		}) {
			continue // at cap, or cancel/reschedule won
		}
		sum.Claimed++
		if next.lateMin > 0 {
			logInfo("[scheduler] reel %s claimed %.1f min late", next.id, next.lateMin)
		}
		// INVARIANT: the publish is fire-and-forget (goroutine, never
		// joined) in the tick; the slot was reserved with the claim (R28).
		startPublish(next.id)
	}

	// Queued reels, FIFO, AFTER the scheduled claims.
	var resumeMissedNow, queuedRevokedNow []string
	for _, reel := range queuedReels(appCtx) {
		if i64Val(reel.Resumed) == 1 && reel.ResumeAnchorAt != nil && *reel.ResumeAnchorAt <= now-windowMs {
			if failMissedResumedReel(appCtx, reel.ID, now-windowMs) {
				resumeMissedNow = append(resumeMissedNow, reel.ID)
				sum.ResumedMissed++
			}
			continue
		}
		gate := claimGates(reel, available, migrated)
		if gate.Kind == "revoke" {
			if failQueuedReel(appCtx, reel.ID, revokedError(gate.Uploader, gate.Account)) {
				queuedRevokedNow = append(queuedRevokedNow, reel.ID)
				sum.Revoked++
			}
			continue
		}
		if gate.Kind == "skip" {
			continue
		}
		reelID, pin := reel.ID, gate.Pin
		if !claimAndReserve(reelID, gate.CapBucket, capOf(gate.CapBucket), func(ctx context.Context) bool {
			return claimQueuedReel(ctx, reelID, now, pin)
		}) {
			continue // at cap, or a DELETE won
		}
		sum.QueuedClaimed++
		startPublish(reelID)
	}

	var missedNow []string
	for _, id := range missed {
		if failMissedReel(appCtx, id, now-windowMs) {
			missedNow = append(missedNow, id)
		}
	}
	sum.Missed = len(missedNow)
	var revokedNow []string
	for _, r := range revoked {
		if failScheduledReel(appCtx, r.id, revokedError(r.uploader, r.account)) {
			revokedNow = append(revokedNow, r.id)
		}
	}
	sum.Revoked += len(revokedNow)

	// Token auto-refresh piggybacks this tick (guarded fire-and-forget).
	maybeRefreshTickAll(now, isExternal("refresh"))

	if len(missedNow) > 0 {
		shown := joinStrings(missedNow[:min64Int(len(missedNow), 3)], ", ")
		more := ""
		if len(missedNow) > 3 {
			more = fmt.Sprintf(" … +%d more", len(missedNow)-3)
		}
		plural := "s"
		if len(missedNow) == 1 {
			plural = ""
		}
		safeGo("scheduler page", func() {
			notifyFail("Scheduled reels missed", fmt.Sprintf("%d scheduled reel%s missed their window: %s%s", len(missedNow), plural, shown, more))
		})
		lines := append([]string{reasonText(ReasonMissedWindow, "")}, collapsedIDLines(missedNow)...)
		safeGo("scheduler page", func() { notifyAgents("Scheduled reels missed", joinStrings(lines, "\n")) })
	}

	pageBatch(resumeMissedNow, "Resumed reels missed", "reel(s) interrupted by a restart could not resume in time", "Resumed reels missed their window", ReasonRestartBeforeSend)
	pageBatch(queuedRevokedNow, "Queued reels failed: access removed", "queued reel(s) failed — their uploader was revoked or unscoped", "Queued reels failed", ReasonAccessRemoved)

	if len(revokedNow) > 0 {
		shown := joinStrings(revokedNow[:min64Int(len(revokedNow), 3)], ", ")
		more := ""
		if len(revokedNow) > 3 {
			more = fmt.Sprintf(" … +%d more", len(revokedNow)-3)
		}
		safeGo("scheduler page", func() {
			notifyFail("Scheduled reels failed: access removed", fmt.Sprintf("%d scheduled reel(s) failed — their uploader was revoked or unscoped: %s%s", len(revokedNow), shown, more))
		})
		lines := append([]string{reasonText(ReasonAccessRemoved, "")}, collapsedIDLines(revokedNow)...)
		safeGo("scheduler page", func() { notifyAgents("Scheduled reels failed", joinStrings(lines, "\n")) })
	}

	// Heartbeat LAST, only on a fully completed tick.
	setMeta(appCtx, "scheduler_last_tick", itoa(nowMs()))
	return
}

func markSchedulerStarted() {
	setMeta(appCtx, "scheduler_started_at", itoa(nowMs()))
}

// startScheduler: record the start instant, tick immediately, then on an
// interval. Returns a stop function.
func startScheduler() func() {
	markSchedulerStarted()
	schedulerTick(nowMs(), 0)
	stop := make(chan struct{})
	safeGo("scheduler timer", func() {
		t := time.NewTicker(time.Duration(config.SCHEDULER_TICK_MS) * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				schedulerTickTry(nowMs(), 0)
			case <-stop:
				return
			case <-loopCtx.Done():
				return
			}
		}
	})
	logInfo("[scheduler] started — tick every %ds", config.SCHEDULER_TICK_MS/1000)
	var once sync.Once
	return func() { once.Do(func() { close(stop) }) }
}

// claimAndReserve checks the per-account cap, claims the reel and reserves its
// publish slot in one DB scope (R28, plan §2.2), so it serialises with upload
// admission under dbMu and the cap cannot be exceeded. The caller starts the
// publish (startPublish) after it returns true.
func claimAndReserve(reelID, bucket string, capN int, claim func(ctx context.Context) bool) bool {
	ok := false
	err := withTx(appCtx, func(ctx context.Context) error {
		if activePublishCountFor(bucket) >= capN {
			return nil
		}
		if !claim(ctx) {
			return nil
		}
		ok = reserveActive(reelID, bucket)
		return nil
	})
	if err != nil {
		if ok {
			releaseActive(reelID)
		}
		logError("[scheduler] claim of %s failed: %s", reelID, redact(err.Error()))
		return false
	}
	return ok
}
