package app

// The sweep loop. One tick = one pass over
// all sweep targets, each account costing 2-4 IG HTTP calls.

import (
	"fmt"
	"math"
	"math/rand"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------- liveness

var igBootAt = nowMs()

// ------------------------------------------------------------------ locking

var (
	igSweepBusyMu sync.Mutex
	igSweepBusy   bool
)

func igIsSweepBusy() bool {
	igSweepBusyMu.Lock()
	defer igSweepBusyMu.Unlock()
	return igSweepBusy
}

// The storage shed takes the sweep lock, so a sweep and a shed never overlap.
// True ⇔ acquired; pair with igReleaseSweepLock in a defer.
func igTryAcquireSweepLock() bool {
	igSweepBusyMu.Lock()
	defer igSweepBusyMu.Unlock()
	if igSweepBusy {
		return false
	}
	igSweepBusy = true
	return true
}

func igReleaseSweepLock() {
	igSweepBusyMu.Lock()
	igSweepBusy = false
	igSweepBusyMu.Unlock()
}

// Global heartbeat meta keys.
func igMetaSweepLastOk() string      { return "sweep_last_ok_ms" }
func igMetaSweepLastAttempt() string { return "sweep_last_attempt_ms" }

// ------------------------------------------------------ per-account specs

func igVaultRef(key string) string { return "vault:" + vaultKeyLabel(key) }

// Context for a manual single-account trigger: only accounts in the CURRENT
// manifest can be swept.
func igCtxFromAccount(account *IgAccount) *IgAccountContext {
	if account == nil || account.Slug == nil {
		return nil
	}
	return contextBySlug(*account.Slug)
}

// ------------------------------------------------------------- pure helpers

// next tick = interval × (0.9 + 0.2 × random()).
func igJitteredInterval(interval int64) int64 {
	return int64(float64(interval) * (0.9 + 0.2*rand.Float64())) //nolint:gosec // G404: sweep-interval jitter, not security relevant
}

// 80002 pause length: estimated_time_to_regain_access is MINUTES + a 15-min
// buffer. Default 60 min when unparseable/non-positive.
func igBucBackoffMs(estimatedMinutes *int64) int64 {
	eff := config.BUC_DEFAULT_REGAIN_MIN
	if estimatedMinutes != nil && *estimatedMinutes > 0 {
		eff = *estimatedMinutes
	}
	return eff*60_000 + config.BACKOFF_BUFFER_MS
}

// Collapsed notification gate.
var (
	igCollapsedMu sync.Mutex
	igCollapsedAt = map[string]int64{}
)

func igShouldSendCollapsed(key string, now, gapMs int64) bool {
	igCollapsedMu.Lock()
	defer igCollapsedMu.Unlock()
	last, ok := igCollapsedAt[key]
	if ok && now-last < gapMs {
		return false
	}
	igCollapsedAt[key] = now
	return true
}

func igRearmCollapsed(key string) {
	igCollapsedMu.Lock()
	delete(igCollapsedAt, key)
	igCollapsedMu.Unlock()
}

// ------------------------------------------------------------ sweep plumbing

type igSweepOutcome struct {
	Status            string // SweepStatus | "halted" | "needs_readopt"
	HTTPCalls         int64
	MediaSeen         int64
	SnapshotsAppended int64
	ErrorCode         *int64
	Note              *string
	ReadoptErr        error  // needs_readopt only
	ReadoptPhase      string // needs_readopt only
}

func igEarlyOutcome(status string, httpCalls int64, errorCode *int64, note *string) igSweepOutcome {
	return igSweepOutcome{Status: status, HTTPCalls: httpCalls, ErrorCode: errorCode, Note: note}
}

var igHaltedOutcome = igEarlyOutcome("halted", 0, nil, nil)

const igDisconnectedNote = "token disconnected (190)"

func igAsIgError(e error) *InstagramError {
	var ie *InstagramError
	if asError(e, &ie) {
		return ie
	}
	return newIgAPIError(e.Error(), IgTransient)
}

// igNumMeta: Number(raw), null when absent or not finite (R8).
func igNumMeta(key string) *int64 {
	raw, ok := igGetMeta(key)
	if !ok {
		return nil
	}
	f := igJSNumber(raw)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return nil
	}
	n := int64(f)
	return &n
}

func igInt64Ptr(v int64) *int64 { return &v }

func igCodeOr(err *InstagramError, fallback int64) *int64 {
	if err.Code != nil {
		return err.Code
	}
	return igInt64Ptr(fallback)
}

// ------------------------------------------------------------ notifications

// Default ops notifier: reel-drop's ntfy, with a link to the dashboard.
// Fire-and-forget (R19): a slow ntfy never holds the
// sweep lock or delays a sweep.
func igNotifyDefault(level, title, message string) {
	body := fmt.Sprintf("%s\n%s/insights/", message, strings.TrimSuffix(config.PUBLIC_BASE_URL, "/"))
	safeGo("insights notify", func() {
		if level == "fail" {
			notifyFail(title, body)
		} else {
			notifyOk(title, body)
		}
	})
}

var igNotifyFn = igNotifyDefault

func igNotifyTokenMissing(now int64, key string) {
	if !igShouldSendCollapsed("missing:"+key, now, config.FAIL_NTFY_GAP_MS) {
		return
	}
	igNotifyFn("fail", "insights: IG token missing",
		fmt.Sprintf("No token in reel-drop for %s. That account's sweeps are skipped with zero IG calls until it is provisioned.", vaultKeyLabel(key)))
}

func igNotifyTokenDead(now int64, label string) {
	keyLabel := label
	if keyLabel == "" {
		keyLabel = "unseeded"
	}
	if !igShouldSendCollapsed("disconnected:"+keyLabel, now, config.FAIL_NTFY_GAP_MS) {
		return
	}
	shown := label
	if shown == "" {
		shown = "the account"
	}
	igNotifyFn("fail", "insights: IG token disconnected",
		fmt.Sprintf("%s: every Graph call returns 190 — the token is dead (expiry or early death). Sweeps are halted and retried hourly.", shown))
	acct := label
	if acct == "" {
		acct = "unknown"
	}
	safeGo("insights notify agents", func() {
		notifyAgents("Insights paused",
			fmt.Sprintf("%s\nAccount %s: insights sweeps are halted until the token works again.", reasonText(ReasonTokenExpired, ""), acct))
	})
}

// ---------------------------------------------------------- state transitions

// BUC 80002 pause for ONE account (per app+user pair budget).
func igPauseAccount(account *IgAccount, err *InstagramError, now, httpCalls int64, phase string) igSweepOutcome {
	var regains []int64
	for _, b := range err.Buc {
		if b.EstimatedTimeToRegainAccess != nil {
			regains = append(regains, *b.EstimatedTimeToRegainAccess)
		}
	}
	var maxRegain *int64
	if len(regains) > 0 {
		m := regains[0]
		for _, r := range regains[1:] {
			if r > m {
				m = r
			}
		}
		maxRegain = &m
	}
	until := now + igBucBackoffMs(maxRegain)
	prev, _ := igGetMeta(igMetaSweepState(account.ID))
	igSetMeta(igMetaBackoffUntil(account.ID), fmt.Sprintf("%d", until))
	igSetMeta(igMetaSweepState(account.ID), "backoff")
	if prev != "backoff" {
		igNotifyFn("fail",
			fmt.Sprintf("insights: IG rate-limit pause (%s)", account.Label),
			fmt.Sprintf("BUC 80002 during %s. Pausing THIS account's sweeps until %s (~%d min). Other accounts keep sweeping.",
				phase, time.UnixMilli(until).UTC().Format(time.RFC3339), (until-now)/60_000))
	}
	note := fmt.Sprintf("%s: BUC 80002 pause until %s", phase, time.UnixMilli(until).UTC().Format(time.RFC3339))
	igInsertSweepRow(&account.ID, now, "backoff", httpCalls, 0, 0, igCodeOr(err, 80002), &note)
	outNote := fmt.Sprintf("paused until %s", time.UnixMilli(until).UTC().Format(time.RFC3339))
	return igEarlyOutcome("backoff", httpCalls, igCodeOr(err, 80002), &outNote)
}

// Token dead (190): halt this account, retry hourly, page (collapsed).
func igMarkDisconnected(account *IgAccount, err *InstagramError, now, httpCalls int64, phase string) igSweepOutcome {
	label := ""
	if account != nil {
		igSetMeta(igMetaSweepState(account.ID), "disconnected")
		igSetMeta(igMetaBootProbeAt(account.ID), fmt.Sprintf("%d", now))
		label = account.Label
	}
	igNotifyTokenDead(now, label)
	note := fmt.Sprintf("%s: token disconnected (190) — sweeps halted, hourly retry", phase)
	igInsertSweepRow(accountIDPtr(account), now, "error", httpCalls, 0, 0, igCodeOr(err, 190), &note)
	n := igDisconnectedNote
	return igEarlyOutcome("error", httpCalls, igCodeOr(err, 190), &n)
}

func accountIDPtr(a *IgAccount) *int64 {
	if a == nil {
		return nil
	}
	return &a.ID
}

// With defer the sweep returns a side-effect-free sentinel so the caller can
// first re-read the vault (readoptOnInvalid).
func igDisconnectOrDefer(account *IgAccount, err *InstagramError, now, httpCalls int64, phase string, deferDisconnect bool) igSweepOutcome {
	if !deferDisconnect {
		return igMarkDisconnected(account, err, now, httpCalls, phase)
	}
	out := igEarlyOutcome("needs_readopt", httpCalls, igCodeOr(err, 190), nil)
	out.ReadoptErr = err
	out.ReadoptPhase = phase
	return out
}

// 190 → disconnect (or defer); 80002 → pause; any other kind → nil.
func igHaltOnAuthOrBuc(account *IgAccount, err *InstagramError, now, httpCalls int64, phase string, deferDisconnect bool) *igSweepOutcome {
	if err.Kind == IgDisconnected {
		o := igDisconnectOrDefer(account, err, now, httpCalls, phase, deferDisconnect)
		return &o
	}
	if err.Kind == IgRateLimited {
		o := igPauseAccount(account, err, now, httpCalls, phase)
		return &o
	}
	return nil
}

// Any other failed Graph call: record an error sweep row, stop this account.
func igErrorOutcome(account *IgAccount, err *InstagramError, now, httpCalls int64, rowNote, note string) igSweepOutcome {
	igInsertSweepRow(&account.ID, now, "error", httpCalls, 0, 0, err.Code, &rowNote)
	return igEarlyOutcome("error", httpCalls, err.Code, &note)
}

// ------------------------------------------------------------- boot probe

type igProbeResult struct {
	Kind     string // "ok" | "degraded" | "aborted"
	Node     *igAccountNode
	Insights map[string]*float64
	Outcome  igSweepOutcome
}

// Behavioral scope gate (spec §6): scope is probed with one cheap insights
// call and classified by classifyIgError.
func igProbeAccount(act *IgAccountContext, account *IgAccount, now, httpCallsStart int64, deferDisconnect bool) igProbeResult {
	httpCalls := httpCallsStart
	node, err := igAccountNodeRead(*act, account.IgUserID)
	if err != nil {
		// A call is counted only after it succeeded (R9).
		igErr := igAsIgError(err)
		if isWrongIDSpace(err) {
			invalidateAccountCache(*act)
		}
		if halted := igHaltOnAuthOrBuc(account, igErr, now, httpCalls, "boot probe (node)", deferDisconnect); halted != nil {
			return igProbeResult{Kind: "aborted", Outcome: *halted}
		}
		return igProbeResult{Kind: "aborted", Outcome: igErrorOutcome(account, igErr, now, httpCalls,
			fmt.Sprintf("boot probe node call failed: %s", igErr.Message), "boot probe failed")}
	}
	httpCalls++

	insights, err := igAccountInsights(*act, account.IgUserID)
	if err != nil {
		igErr := igAsIgError(err)
		if halted := igHaltOnAuthOrBuc(account, igErr, now, httpCalls, "boot probe (insights)", deferDisconnect); halted != nil {
			return igProbeResult{Kind: "aborted", Outcome: *halted}
		}
		if igErr.Kind == IgNoInsightsScope {
			prev, _ := igGetMeta(igMetaScopeState(account.ID))
			igSetMeta(igMetaScopeState(account.ID), "no_insights_scope")
			igSetMeta(igMetaBootProbeAt(account.ID), fmt.Sprintf("%d", now))
			igSetMeta(igMetaSweepState(account.ID), "degraded")
			if prev == "ok" {
				logInfo("[sweep] %s: insights scope lost — degrading to basic fields", account.Label)
			}
			logInfo("[sweep] %s: scope probe → no_insights_scope (degraded sweep)", account.Label)
			return igProbeResult{Kind: "degraded", Node: node}
		}
		return igProbeResult{Kind: "aborted", Outcome: igErrorOutcome(account, igErr, now, httpCalls,
			fmt.Sprintf("scope probe insights call failed: %s", igErr.Message), "scope probe failed")}
	}
	// Both probe calls succeeded; the caller adds 2.

	// Read outgoing states BEFORE overwriting: each meta key drives its own
	// all-clear.
	prev, _ := igGetMeta(igMetaScopeState(account.ID))
	prevSweep, _ := igGetMeta(igMetaSweepState(account.ID))
	igSetMeta(igMetaScopeState(account.ID), "ok")
	igSetMeta(igMetaBootProbeAt(account.ID), fmt.Sprintf("%d", now))
	igSetMeta(igMetaSweepState(account.ID), "ok")
	if prevSweep == "disconnected" {
		igRearmCollapsed("disconnected:" + account.Label)
		if igShouldSendCollapsed("reconnected:"+account.Label, now, config.FAIL_NTFY_GAP_MS) {
			igNotifyFn("ok", fmt.Sprintf("insights: IG token reconnected (%s)", account.Label),
				"The probe succeeds again — the token is alive and sweeps resume.")
			notifyAgents("Insights resumed", fmt.Sprintf("Account %s: insights sweeps resumed.", account.Label))
		}
	}
	if prev == "no_insights_scope" {
		igNotifyFn("ok", fmt.Sprintf("insights: scope recovered (%s)", account.Label),
			"The insights probe succeeds again — full sweeps resume.")
	}
	logInfo("[sweep] %s: scope probe → ok (scope_state=ok)", account.Label)
	return igProbeResult{Kind: "ok", Node: node, Insights: insights}
}

// --------------------------------------------------------------- the sweep

func igSweepAccount(account *IgAccount, now int64, forceProbe, deferDisconnect, firstSweep, _ bool, callsBase int64, ctx *IgAccountContext) igSweepOutcome {
	id := account.ID

	// 1. BUC backoff: ticks during the pause are recorded and do zero HTTP.
	backoffUntil := int64(0)
	if v := igNumMeta(igMetaBackoffUntil(id)); v != nil {
		backoffUntil = *v
	}
	if backoffUntil > now {
		note := fmt.Sprintf("BUC pause active until %s", time.UnixMilli(backoffUntil).UTC().Format(time.RFC3339))
		igInsertSweepRow(&id, now, "backoff", 0, 0, 0, nil, &note)
		n := "backoff"
		return igEarlyOutcome("backoff", 0, nil, &n)
	}

	// 2. Disconnected: sweeps halt, hourly retry of the boot probe. A manual
	//    trigger (forceProbe) bypasses the wait.
	sweepState, _ := igGetMeta(igMetaSweepState(id))
	if sweepState == "disconnected" && !forceProbe {
		lastProbe := int64(0)
		if v := igNumMeta(igMetaBootProbeAt(id)); v != nil {
			lastProbe = *v
		}
		if now-lastProbe < config.DISCONNECT_RETRY_MS {
			logInfo("[sweep] %s: disconnected — halting sweeps until hourly retry", account.Label)
			return igHaltedOutcome
		}
	}

	// 3. Token: THIS account's token from reel-drop's holder.
	if !hasIgToken(ctx.TokenAccountCtx) {
		note := fmt.Sprintf("no token for %s", vaultKeyLabel(ctx.TokenKey))
		igInsertSweepRow(&id, now, "skipped_no_token", 0, 0, 0, nil, &note)
		igNotifyTokenMissing(now, ctx.TokenKey)
		n := "no token"
		return igEarlyOutcome("skipped_no_token", 0, nil, &n)
	}

	httpCalls := callsBase

	// 4. Scope gate probe: at boot, every 6h, or when forced.
	scopeRaw, _ := igGetMeta(igMetaScopeState(id))
	scopeState := "unknown"
	if scopeRaw == "ok" || scopeRaw == "no_insights_scope" {
		scopeState = scopeRaw
	}
	probedAt := int64(0)
	if v := igNumMeta(igMetaBootProbeAt(id)); v != nil {
		probedAt = *v
	}
	needProbe := forceProbe || scopeState == "unknown" || now-probedAt >= config.SCOPE_REPROBE_MS

	var node *igAccountNode
	var probeInsights map[string]*float64
	full := scopeState == "ok"

	if needProbe {
		probe := igProbeAccount(ctx, account, now, httpCalls, deferDisconnect)
		if probe.Kind == "aborted" {
			return probe.Outcome
		}
		httpCalls += 2
		node = probe.Node
		full = probe.Kind == "ok"
		if probe.Kind == "ok" {
			probeInsights = probe.Insights
		}
	}

	// 5. Account node fields (reused from the probe when it just ran).
	if node == nil {
		n, err := igAccountNodeRead(*ctx, account.IgUserID)
		if err != nil {
			igErr := igAsIgError(err)
			if isWrongIDSpace(err) {
				invalidateAccountCache(*ctx)
			}
			if halted := igHaltOnAuthOrBuc(account, igErr, now, httpCalls, "account node", deferDisconnect); halted != nil {
				return *halted
			}
			return igErrorOutcome(account, igErr, now, httpCalls,
				fmt.Sprintf("account node call failed: %s", igErr.Message), "account node failed")
		}
		httpCalls++
		node = n
	}

	// Profile refresh (username + provenance).
	igUpdateAccountProfile(account.ID, map[string]any{
		"username":     node.Username,
		"token_source": igVaultRef(ctx.TokenKey),
	})

	// 6. Media list — full (field expansion) or degraded (plain fields).
	mode := "degraded"
	if full {
		mode = "full"
	}
	list := igListAllMedia(*ctx, account.IgUserID, mode, int(config.PAGING_MAX_PAGES))
	httpCalls += int64(list.Pages)

	if list.Failed != nil {
		igErr := igAsIgError(list.Failed)
		if halted := igHaltOnAuthOrBuc(account, igErr, now, httpCalls, "media list", deferDisconnect); halted != nil {
			return *halted
		}
		if igErr.Kind == IgNoInsightsScope {
			igDeleteMeta(igMetaBootProbeAt(id))
		}
		logError("[sweep] %s: media list failed after %d page(s): %s", account.Label, list.Pages, igErr.Message)
	}

	// 7. Media loop: upsert by EDGE id, append snapshots per policy, reel calls.
	snapshotsAppended := int64(0)
	pausedMidLoop := false
	for _, m := range list.Media {
		metrics := emptyIgMetrics()
		if full {
			for _, c := range []string{"views", "reach", "likes", "comments", "saved", "shares", "total_interactions", "reposts"} {
				metrics[c] = m.Insights[c]
			}
		} else {
			metrics["likes"] = f64FromI64Ptr(m.LikeCount)
			metrics["comments"] = f64FromI64Ptr(m.CommentsCount)
		}

		if full && igIsReelMedia(m) {
			extra, err := igReelInsights(*ctx, m.ID)
			if err == nil {
				httpCalls++
				metrics["ig_reels_avg_watch_time_ms"] = extra["ig_reels_avg_watch_time"]
				metrics["ig_reels_video_view_total_time_ms"] = extra["ig_reels_video_view_total_time"]
				metrics["reels_skip_rate"] = extra["reels_skip_rate"]
			} else {
				igErr := igAsIgError(err)
				if igErr.Kind == IgRateLimited {
					pausedMidLoop = true
					igPauseAccount(account, igErr, now, httpCalls, fmt.Sprintf("reel insights for %s", m.ID))
					break
				}
				if igErr.Kind == IgDisconnected {
					return igDisconnectOrDefer(account, igErr, now, httpCalls, fmt.Sprintf("reel insights for %s", m.ID), deferDisconnect)
				}
				if igErr.Kind == IgMetricNotSupported {
					logInfo("[sweep] %s: reel metrics unsupported for %s — skipping extras", account.Label, m.ID)
				} else {
					logWarn("[sweep] %s: reel insights for %s failed (%s): %s", account.Label, m.ID, igErr.Kind, igErr.Message)
				}
			}
		}

		isNew := igGetMediaByEdgeID(m.ID) == nil
		row := igUpsertMedia(id, m.ID, m.Permalink, m.MediaProductType, m.MediaType, m.Timestamp, m.Caption, now)
		if row == nil {
			continue
		}
		latest := igLatestSnapshot(row.ID)
		if igShouldAppendSnapshot(latest, metrics, now, config.SNAPSHOT_MIN_GAP_MS) {
			igAppendSnapshot(row.ID, metrics, now)
			snapshotsAppended++
		}
		// "new reel discovered" only for media reel-drop did NOT publish, and
		// never on an account's first sweep.
		if isNew && !firstSweep && !matchPublishedReel(ctx.Slug, MediaLite{
			ID: m.ID, Permalink: m.Permalink, Caption: m.Caption,
			TimestampMs: m.Timestamp, MediaProductType: m.MediaProductType,
		}) {
			shown := m.ID
			if m.Permalink != nil {
				shown = *m.Permalink
			}
			igNotifyFn("ok", "insights: new reel discovered", fmt.Sprintf("%s (edge id %s)", shown, m.ID))
		}
	}
	if pausedMidLoop {
		n := "BUC 80002 pause mid-media-loop"
		return igSweepOutcome{
			Status: "backoff", HTTPCalls: httpCalls, MediaSeen: int64(len(list.Media)),
			SnapshotsAppended: snapshotsAppended, ErrorCode: igInt64Ptr(80002), Note: &n,
		}
	}

	// 8. Account series: node counters + optional account insights.
	insightsRow := probeInsights
	if full && config.ACCOUNT_INSIGHTS && insightsRow == nil {
		row, err := igAccountInsights(*ctx, account.IgUserID)
		if err != nil {
			igErr := igAsIgError(err)
			if halted := igHaltOnAuthOrBuc(account, igErr, now, httpCalls, "account insights", deferDisconnect); halted != nil {
				return *halted
			}
			logWarn("[sweep] %s: account insights failed (%s): %s", account.Label, igErr.Kind, igErr.Message)
			insightsRow = nil
		} else {
			httpCalls++
			insightsRow = row
		}
	}

	seriesRow := IgAccountSeriesRow{
		FollowersCount: node.FollowersCount,
		FollowsCount:   node.FollowsCount,
		MediaCount:     node.MediaCount,
	}
	if insightsRow != nil {
		seriesRow.ViewsDay = toI64Ptr(insightsRow["views"])
		seriesRow.ReachDay = toI64Ptr(insightsRow["reach"])
		seriesRow.AccountsEngagedDay = toI64Ptr(insightsRow["accounts_engaged"])
	}
	latestSeries := igLatestAccountSeries(id)
	if igShouldAppendAccountSeries(latestSeries, seriesRow, now, config.ACCOUNT_SERIES_MIN_GAP_MS) {
		igAppendAccountSeries(id, seriesRow, now)
	}

	// 9. Sweep row + state. Backoff resume clears the pause key.
	capped := list.Capped
	status := "degraded"
	if full {
		status = "ok"
	}
	if capped || list.Failed != nil {
		status = "error"
	}
	var notes []string
	if capped {
		msg := fmt.Sprintf("paging cap of %d pages reached after %d media — older media are NOT being polled; raise PAGING_MAX_PAGES deliberately",
			config.PAGING_MAX_PAGES, len(list.Media))
		notes = append(notes, msg)
		logError("[sweep] %s: %s", account.Label, msg)
	}
	if list.Failed != nil {
		igErr := igAsIgError(list.Failed)
		notes = append(notes, fmt.Sprintf("media list failed after %d page(s): %s (kept %d media)", list.Pages, igErr.Message, len(list.Media)))
	}
	if full {
		igSetMeta(igMetaSweepState(id), "ok")
	} else {
		igSetMeta(igMetaSweepState(id), "degraded")
	}
	if !capped && list.Failed == nil {
		igDeleteMeta(igMetaBackoffUntil(id))
	}

	var note *string
	if len(notes) > 0 {
		n := joinStrings(notes, "; ")
		note = &n
	}
	var errorCode *int64
	if list.Failed != nil {
		errorCode = igAsIgError(list.Failed).Code
	}
	igInsertSweepRow(&id, now, status, httpCalls, int64(len(list.Media)), snapshotsAppended, errorCode, note)

	return igSweepOutcome{
		Status: status, HTTPCalls: httpCalls, MediaSeen: int64(len(list.Media)),
		SnapshotsAppended: snapshotsAppended, ErrorCode: errorCode, Note: note,
	}
}

func f64FromI64Ptr(v *int64) *float64 {
	if v == nil {
		return nil
	}
	f := float64(*v)
	return &f
}

func igSweepAccountSafe(account *IgAccount, now int64, forceProbe bool, ctx *IgAccountContext) (out igSweepOutcome) {
	// The recover in igSweepAccountSafe: any panic — a DB write
	// error (X18) or a bug — becomes this account's error row; the tick goes on (R23).
	defer func() {
		if r := recover(); r != nil {
			msg := redact(fmt.Sprint(r))
			if we, ok := r.(igWriteError); ok {
				msg = redact(we.Error())
			}
			logError("[sweep] %s: sweep threw: %s", account.Label, msg)
			note := "unexpected error: " + msg
			igInsertSweepRow(&account.ID, now, "error", 0, 0, 0, nil, &note)
			n := "unexpected error"
			out = igEarlyOutcome("error", 0, nil, &n)
		}
	}()
	firstSweep := igCountMediaForAccount(account.ID) == 0
	first := igSweepAccount(account, now, forceProbe, true, firstSweep, false, 0, ctx)
	if first.Status != "needs_readopt" || first.ReadoptErr == nil {
		return first
	}
	// A 190: re-read the vault before paging "disconnected".
	result := readoptOnInvalid(*ctx, "190")
	if result == "adopted" {
		return igSweepAccount(account, now, true, false, firstSweep, false, first.HTTPCalls, ctx)
	}
	if result == "in-flight" {
		note := "token refresh in flight — sweep skipped"
		igInsertSweepRow(&account.ID, now, "skipped_no_token", first.HTTPCalls, 0, 0, nil, &note)
		first.Status = "skipped_no_token"
		n := "token refresh in flight"
		first.Note = &n
		return first
	}
	igErr := igAsIgError(first.ReadoptErr)
	return igMarkDisconnected(account, igErr, now, first.HTTPCalls, first.ReadoptPhase)
}

// ------------------------------------------------------------- tick + loop

type igSweepCounts struct {
	Attempted int64
	Advanced  int64
}

type igSweepTarget struct {
	Account *IgAccount
	Ctx     *IgAccountContext
}

func igSkipEntryNoToken(entry ManifestEntry, now int64) *IgAccount {
	note := fmt.Sprintf("manifest entry '%s': no token for %s", entry.Slug, vaultKeyLabel(entry.TokenKey))
	igInsertSweepRow(nil, now, "skipped_no_token", 0, 0, 0, nil, &note)
	igNotifyTokenMissing(now, entry.TokenKey)
	return nil
}

func igEntryResolveFailed(entry ManifestEntry, now int64, e error, endpoint string) *IgAccount {
	igErr := igAsIgError(e)
	note := fmt.Sprintf("manifest entry '%s': could not resolve ig user id via %s: %s", entry.Slug, endpoint, igErr.Message)
	igInsertSweepRow(nil, now, "error", 0, 0, 0, igErr.Code, &note)
	logError("[sweep] manifest entry '%s' could not resolve its ig user id: %s", entry.Slug, igErr.Message)
	return nil
}

// Match one manifest entry to an account row — by igUserId (the identity),
// else by slug — or create it.
func igMatchOrCreateAccount(entry ManifestEntry, ctx *IgAccountContext, now int64) *IgAccount {
	var account *IgAccount
	if entry.IgUserID != "" {
		account = igGetAccountByIgUserID(entry.IgUserID)
	}
	if account == nil {
		account = igGetAccountBySlug(entry.Slug)
	}
	if account != nil && entry.IgUserID != "" && account.IgUserID != entry.IgUserID {
		logWarn("[sweep] manifest slug '%s' pointed at ig %s; entry says %s — trusting the manifest",
			entry.Slug, account.IgUserID, entry.IgUserID)
		account = igGetAccountByIgUserID(entry.IgUserID)
	}

	// facebook-route entries without a pinned igUserId: re-verify the slug
	// row's stored id against publishing's cached /me/accounts resolution.
	resolvedID := entry.IgUserID
	resolvedUsername := ""
	if resolvedID == "" && ctx.Login == LoginFacebook {
		if !hasIgToken(ctx.TokenAccountCtx) {
			return igSkipEntryNoToken(entry, now)
		}
		resolved, err := getAccount(*ctx)
		if err != nil {
			return igEntryResolveFailed(entry, now, err, "/me/accounts")
		}
		resolvedID = resolved.ID
		resolvedUsername = resolved.Username
		if account != nil && account.IgUserID != resolvedID {
			logWarn("[sweep] manifest slug '%s' holds a stale wrong ig id %s (facebook bare-/me era); remapping to %s",
				entry.Slug, account.IgUserID, resolvedID)
			igSetAccountActive(account.ID, false)
			igUpdateAccountProfile(account.ID, map[string]any{"slug": nil})
			account = igGetAccountByIgUserID(resolvedID)
		}
	}

	if account != nil {
		igClaimSlug(entry.Slug, account.ID)
		slug := entry.Slug
		igUpdateAccountProfile(account.ID, map[string]any{
			"label":        entry.Label,
			"token_source": igVaultRef(entry.TokenKey),
			"slug":         slug,
		})
		igSetAccountActive(account.ID, true)
		return igGetAccount(account.ID)
	}

	// No row at the resolved identity: create it.
	igUserID := resolvedID
	var username *string
	if resolvedUsername != "" {
		username = &resolvedUsername
	}
	if igUserID == "" && entry.IgUserID == "" {
		if !hasIgToken(ctx.TokenAccountCtx) {
			return igSkipEntryNoToken(entry, now)
		}
		selfID, selfName, err := igMe(*ctx)
		if err != nil {
			return igEntryResolveFailed(entry, now, err, "/me")
		}
		igUserID = selfID
		username = selfName
	}
	if igUserID == "" {
		logError("[sweep] manifest entry '%s': no ig user id resolved", entry.Slug)
		return nil
	}
	slug := entry.Slug
	created := igUpsertAccountByIdentity(igUserID, entry.Label, username, igVaultRef(entry.TokenKey), &slug)
	if created == nil {
		return nil
	}
	logInfo("[sweep] manifest account %s ready (slug=%s, ig_user_id=%s)", created.Label, entry.Slug, created.IgUserID)
	return created
}

// Upsert every manifest entry (identity-first), deactivate accounts not in
// the manifest (data kept), return the sweep targets in manifest order.
func igManifestTargets(entries []ManifestEntry, now int64) []igSweepTarget {
	var targets []igSweepTarget
	for _, entry := range entries {
		ctx := contextFor(entry)
		account := igMatchOrCreateAccount(entry, &ctx, now)
		if account != nil {
			targets = append(targets, igSweepTarget{Account: account, Ctx: &ctx})
		}
	}
	activeIDs := map[int64]bool{}
	for _, t := range targets {
		activeIDs[t.Account.ID] = true
	}
	for _, a := range igListAccounts() {
		if a.IsActive == 1 && !activeIDs[a.ID] {
			igSetAccountActive(a.ID, false)
		}
	}
	return targets
}

func igBuildTargets(now int64) []igSweepTarget {
	reg := getRegistry()
	if reg == nil || reg.Mode != "manifest" {
		reason := "unknown"
		if reg != nil && reg.Reason != "" {
			reason = reg.Reason
		}
		note := fmt.Sprintf("accounts unavailable: %s", reason)
		igInsertSweepRow(nil, now, "skipped_no_token", 0, 0, 0, nil, &note)
		return nil
	}
	return igManifestTargets(reg.Accounts, now)
}

// countOutcome: `attempted` leaves out skipped/backoff/halted/disconnected.
func igCountOutcome(c *igSweepCounts, o igSweepOutcome) {
	notAttempted := strings.HasPrefix(o.Status, "skipped") || o.Status == "backoff" || o.Status == "halted" ||
		(o.Note != nil && *o.Note == igDisconnectedNote)
	if !notAttempted {
		c.Attempted++
	}
	if o.Status == "ok" || o.Status == "degraded" || o.MediaSeen > 0 {
		c.Advanced++
	}
}

func igRunSweepAccounts(now int64, forceProbe bool, accountID *int64) igSweepCounts {
	allClean := true
	var counts igSweepCounts
	targets := igBuildTargets(now)
	if accountID != nil {
		account := igGetAccount(*accountID)
		if account == nil {
			logError("[sweep] unknown account id %d", *accountID)
			return counts
		}
		var ctx *IgAccountContext
		for _, t := range targets {
			if t.Account.ID == *accountID {
				ctx = t.Ctx
				break
			}
		}
		if ctx == nil {
			ctx = igCtxFromAccount(account)
		}
		if ctx == nil {
			logError("[sweep] account id %d is not in the current manifest", *accountID)
			return counts
		}
		outcome := igSweepAccountSafe(account, now, forceProbe, ctx)
		igCountOutcome(&counts, outcome)
		allClean = outcome.Status == "ok" || outcome.Status == "degraded"
	} else {
		if len(targets) == 0 {
			allClean = false
		}
		for _, t := range targets {
			outcome := igSweepAccountSafe(t.Account, now, forceProbe, t.Ctx)
			igCountOutcome(&counts, outcome)
			if outcome.Status != "ok" && outcome.Status != "degraded" {
				allClean = false
			}
		}
	}
	// Heartbeat LAST, only when every attempted account produced data.
	if allClean {
		igSetMeta(igMetaSweepLastOk(), fmt.Sprintf("%d", nowMs()))
	}
	return counts
}

// Scheduled tick. A tick that finds a sweep in flight skips entirely.
func insightsTick(now int64, forceProbe bool) (bool, igSweepCounts) {
	igSetMeta(igMetaSweepLastAttempt(), fmt.Sprintf("%d", now))
	if !igTryAcquireSweepLock() {
		logInfo("[sweep] sweep already running — skip")
		return true, igSweepCounts{}
	}
	defer igReleaseSweepLock()
	return false, igRunSweepAccounts(now, forceProbe, nil)
}

// Manual trigger (POST /api/sweeps/now): master-gated upstream.
// Returns one of: "started" | "busy" | "notInManifest".
func igTriggerSweep(accountID *int64, forceProbe bool) string {
	if igIsSweepBusy() {
		return "busy"
	}
	if accountID != nil {
		account := igGetAccount(*accountID)
		if account != nil && igCtxFromAccount(account) == nil {
			return "notInManifest"
		}
	}
	if !igTryAcquireSweepLock() {
		return "busy"
	}
	defer igReleaseSweepLock()
	now := nowMs()
	igSetMeta(igMetaSweepLastAttempt(), fmt.Sprintf("%d", now))
	igRunSweepAccounts(now, forceProbe, accountID)
	return "started"
}

// Boot: first sweep immediate, then interval × (0.9 + 0.2 × random()).
func igStartPoller() func() {
	stop := make(chan struct{})
	safeGo("insights poller", func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			func() {
				defer func() {
					if r := recover(); r != nil {
						logError("[sweep] tick failed: %v", r)
					}
				}()
				insightsTick(nowMs(), false)
			}()
			wait := time.Duration(igJitteredInterval(config.POLL_INTERVAL_MS)) * time.Millisecond
			select {
			case <-stop:
				return
			case <-time.After(wait):
			}
		}
	})
	logInfo("[sweep] poller started (interval %dms ±10%%, first sweep immediate)", config.POLL_INTERVAL_MS)
	return func() { close(stop) }
}

// --------------------------------------------------------- healthz/sched math

type IgSchedHealth struct {
	State          string `json:"state"`
	SweepLastOkMs  *int64 `json:"sweep_last_ok_ms"`
	BackoffUntilMs *int64 `json:"backoff_until_ms"`
}

// /healthz/sched semantics: a STALL is a 503 for an uptime monitor; deliberate BUC
// backoff stays 200 with the pause surfaced.
func igSchedHealth(now int64) IgSchedHealth {
	stallMs := 3 * config.POLL_INTERVAL_MS
	lastOk := igNumMeta(igMetaSweepLastOk())
	attempt := igNumMeta(igMetaSweepLastAttempt())
	backoff, _ := igMaxBackoffUntil(now)

	if attempt == nil {
		if now-igBootAt > stallMs {
			return IgSchedHealth{State: "stalled", SweepLastOkMs: lastOk}
		}
		return IgSchedHealth{State: "ok", SweepLastOkMs: lastOk}
	}
	if now-*attempt > stallMs {
		return IgSchedHealth{State: "stalled", SweepLastOkMs: lastOk}
	}
	if backoff > now {
		return IgSchedHealth{State: "backoff", SweepLastOkMs: lastOk, BackoffUntilMs: &backoff}
	}
	return IgSchedHealth{State: "ok", SweepLastOkMs: lastOk}
}

// Per-account state snapshot for /api/accounts.
type IgAccountRuntimeState struct {
	SweepState     string `json:"sweep_state"`
	ScopeState     string `json:"scope_state"`
	BackoffUntilMs *int64 `json:"backoff_until_ms"`
	BootProbeAtMs  *int64 `json:"boot_probe_at_ms"`
}

func igAccountRuntimeState(accountID, now int64) IgAccountRuntimeState {
	stateKey, ok := igGetMeta(igMetaSweepState(accountID))
	if !ok {
		stateKey = "unknown"
	}
	scope, ok := igGetMeta(igMetaScopeState(accountID))
	if !ok {
		scope = "unknown"
	}
	backoff := igNumMeta(igMetaBackoffUntil(accountID))
	if backoff != nil && *backoff <= now {
		backoff = nil
	}
	return IgAccountRuntimeState{
		SweepState: stateKey, ScopeState: scope,
		BackoffUntilMs: backoff, BootProbeAtMs: igNumMeta(igMetaBootProbeAt(accountID)),
	}
}
