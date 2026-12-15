package app

// External scheduler callbacks (POST /internal/plr/<job>).
// external scheduler owns WHEN the four schedulers run; reel-drop keeps WHAT
// they do.

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const plrPrefix = "/internal/plr/"

// Seams over the work the sync and async jobs run (tests replace them).
var (
	plrRefreshJobAll = refreshJobAll
	plrRunStorage    = runStorageMaintenance
)

var plrJobs = map[string]bool{
	"publish-tick": true, "token-refresh": true, "insights-sweep": true, "storage-maintenance": true,
}

func plrJSON(w http.ResponseWriter, status int, body any, headers ...map[string]string) {
	w.Header().Set("Cache-Control", "no-store")
	for _, h := range headers {
		for k, v := range h {
			w.Header().Set(k, v)
		}
	}
	jsonResponse(w, status, body)
}

// ── gate ─────────────────────────────────────────────────────────────────

func plrDigest(s string) []byte {
	h := sha256.Sum256([]byte(s))
	return h[:]
}

func plrBearerOk(r *http.Request) bool {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") {
		return false
	}
	got := plrDigest(strings.TrimSpace(strings.TrimPrefix(h, "Bearer ")))
	ok := false // compare against every configured token (no early exit)
	main, next := plrTokens()
	for _, t := range []string{main, next} {
		if t != "" && subtle.ConstantTimeCompare(got, plrDigest(t)) == 1 {
			ok = true
		}
	}
	return ok
}

type plrLogWindow struct {
	count       int
	windowStart int64
}

var (
	plrBadBearer plrLogWindow
	plrProxied   plrLogWindow
	plrLogMu     sync.Mutex
)

// One warn line per minute per kind, carrying the previous minute's count.
func plrDampedWarn(w *plrLogWindow, line string) {
	plrLogMu.Lock()
	defer plrLogMu.Unlock()
	now := nowMs()
	if now-w.windowStart < 60_000 {
		w.count++
		return
	}
	if w.count > 1 {
		logWarn("%s (×%d in the last minute)", line, w.count)
	} else {
		logWarn("%s", line)
	}
	w.count = 1
	w.windowStart = now
}

// A header value for a log line: bounded, printable.
func plrHdr(r *http.Request, name string) string {
	v := r.Header.Get(name)
	if v == "" {
		v = "-"
	}
	if len(v) > 32 {
		v = v[:32]
	}
	var b strings.Builder
	for _, c := range v {
		if c >= 0x20 && c <= 0x7e {
			b.WriteRune(c)
		} else {
			b.WriteByte('?')
		}
	}
	return b.String()
}

var plrRunIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

const plrMaxRunTokenChars = 512

// handlePlrRoute: peer = the socket peer the server recorded (nil: unknown).
func handlePlrRoute(w http.ResponseWriter, r *http.Request, pathname string, peer *string) {
	job := strings.TrimPrefix(pathname, plrPrefix)
	if !plrJobs[job] {
		plrJSON(w, 404, map[string]any{"error": "Not found"})
		return
	}
	mainTok, _ := plrTokens()
	if mainTok == "" {
		plrJSON(w, 404, map[string]any{"error": "Not found"})
		return
	}
	// Through the public vhost: forwarding headers, or the nginx gateway as
	// the socket peer. Before the method rule, so a public probe learns nothing.
	// Presence, not value: an empty forwarding header counts.
	viaHeaders := len(r.Header.Values("X-Forwarded-For")) > 0 || len(r.Header.Values("X-Real-Ip")) > 0
	if viaHeaders || isTrustedProxyPeer(peer) {
		why := "gateway peer"
		if viaHeaders {
			why = "forwarding headers"
		}
		plrDampedWarn(&plrProxied, fmt.Sprintf("[plr] refused proxied request to %s (%s)", pathname, why))
		plrJSON(w, 404, map[string]any{"error": "Not found"})
		return
	}
	if r.Method != http.MethodPost {
		plrJSON(w, 405, map[string]any{"error": "Method not allowed"}, map[string]string{"Allow": "POST"})
		return
	}
	if !plrBearerOk(r) {
		plrDampedWarn(&plrBadBearer, fmt.Sprintf("[plr] unauthorized callback to %s (wrong or missing bearer)", job))
		plrJSON(w, 401, map[string]any{"error": "Unauthorized"})
		return
	}
	runID := r.Header.Get("X-PLR-Run-Id")
	if !plrRunIDRe.MatchString(runID) {
		plrJSON(w, 400, map[string]any{"error": "X-PLR-Run-Id header missing or not an id (A-Z a-z 0-9 _ -, at most 64)"})
		return
	}
	if len(r.Header.Get("X-PLR-Run-Token")) > plrMaxRunTokenChars {
		plrJSON(w, 400, map[string]any{"error": "X-PLR-Run-Token too long"})
		return
	}
	if job != "publish-tick" {
		logInfo("[plr] %s run=%s attempt=%s trigger=%s", job, runID, plrHdr(r, "x-plr-attempt"), plrHdr(r, "x-plr-trigger"))
	}

	if hit, ok := plrSeenGet(runID); ok && hit.Job == job {
		plrReplay(w, r, runID, hit)
		return
	}

	switch job {
	case "publish-tick":
		plrPublishTick(w, runID)
	case "token-refresh":
		plrTokenRefresh(w, runID)
	case "insights-sweep", "storage-maintenance":
		plrAsyncJob(w, r, runID, job)
	}
}

// ── dedupe ───────────────────────────────────────────────────────────────

type plrCompleteBody struct {
	Status string `json:"status"`
	Output any    `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
}

type plrSeen struct {
	Job      string
	Mode     string // "replay" | "async"
	State    string // "running" | "done"
	Status   int
	Body     any
	At       int64
	Outcome  *plrCompleteBody
	RunToken string
	// sync running only: settles once with the final {status, body}; every
	// waiting duplicate reads it (a broadcast, not a one-shot channel).
	sync *plrSyncState
}

type plrSyncResult struct {
	Status int
	Body   any
}

// plrSyncState: done is closed exactly once, after out is set.
type plrSyncState struct {
	done chan struct{}
	out  plrSyncResult
}

var (
	plrSeenMu            sync.Mutex
	plrSeenM             = map[string]*plrSeen{}
	plrSeenOrder         []string // insertion order, oldest first
	plrReplayingComplete = map[string]bool{}
)

const (
	plrSeenTTLMs        = 3_600_000
	plrSeenMax          = 2_000
	plrSyncReplayWaitMs = 48_000
)

func plrSeenGet(id string) (*plrSeen, bool) {
	plrSeenMu.Lock()
	defer plrSeenMu.Unlock()
	s, ok := plrSeenM[id]
	return s, ok
}

func plrRemember(id string, s *plrSeen) {
	plrSeenMu.Lock()
	defer plrSeenMu.Unlock()
	now := nowMs()
	// TTL sweep from the front (insertion order ≈ at order).
	for len(plrSeenOrder) > 0 {
		oldest := plrSeenM[plrSeenOrder[0]]
		if oldest == nil || now-oldest.At <= plrSeenTTLMs {
			break
		}
		delete(plrSeenM, plrSeenOrder[0])
		plrSeenOrder = plrSeenOrder[1:]
	}
	if _, exists := plrSeenM[id]; !exists {
		plrSeenOrder = append(plrSeenOrder, id)
	}
	plrSeenM[id] = s
	for len(plrSeenM) > plrSeenMax && len(plrSeenOrder) > 0 {
		delete(plrSeenM, plrSeenOrder[0])
		plrSeenOrder = plrSeenOrder[1:]
	}
}

func plrSeenDelete(id string) {
	plrSeenMu.Lock()
	delete(plrSeenM, id)
	plrSeenMu.Unlock()
}

func plrReplay(w http.ResponseWriter, r *http.Request, id string, s *plrSeen) {
	if s.Mode == "replay" {
		if s.State == "done" {
			plrJSON(w, s.Status, s.Body)
			return
		}
		// A running sync run: wait for the real result — never a bare 200.
		select {
		case <-s.sync.done:
			plrJSON(w, s.sync.out.Status, s.sync.out.Body)
		case <-time.After(plrSyncReplayWaitMs * time.Millisecond):
			plrJSON(w, 503, map[string]any{"error": "still running"}, map[string]string{"Retry-After": "60"})
		}
		return
	}
	if s.State == "done" && s.Outcome != nil {
		plrSeenMu.Lock()
		replaying := plrReplayingComplete[id]
		if !replaying {
			plrReplayingComplete[id] = true
		}
		plrSeenMu.Unlock()
		if !replaying {
			token := r.Header.Get("X-PLR-Run-Token")
			if token == "" {
				token = s.RunToken
			}
			outcome := *s.Outcome
			safeGo("plr replay complete "+id, func() {
				defer func() {
					plrSeenMu.Lock()
					delete(plrReplayingComplete, id)
					plrSeenMu.Unlock()
				}()
				plrSendComplete(id, s.Job, token, outcome)
			})
		}
	}
	plrJSON(w, 202, map[string]any{"accepted": true, "duplicate": true})
}

// ── sync handlers ────────────────────────────────────────────────────────

var (
	plrPrevCallbackAt int64
	plrPrevMu         sync.Mutex
)

func plrPublishTick(w http.ResponseWriter, id string) {
	now := nowMs()
	plrPrevMu.Lock()
	prev := plrPrevCallbackAt
	plrPrevCallbackAt = now
	plrPrevMu.Unlock()
	noteExternalTick(now)
	if isShuttingDown() {
		plrAnswer(id, "publish-tick", 200, map[string]any{"skipped": "shutting_down"})
		plrJSON(w, 200, map[string]any{"skipped": "shutting_down"})
		return
	}
	s := schedulerTick(now, 0) // waits for a running local tick
	// The body is the tick summary plus local_fallback_active: skipped and error are optional
	// fields, absent when unset.
	body := map[string]any{
		"ok": s.OK, "claimed": s.Claimed, "queued_claimed": s.QueuedClaimed,
		"missed": s.Missed, "revoked": s.Revoked, "resumed_missed": s.ResumedMissed,
		"local_fallback_active": plrFallbackActive.Load(),
	}
	if s.Skipped != "" {
		body["skipped"] = s.Skipped
	}
	if s.Error != "" {
		body["error"] = s.Error
	}
	plrRemember(id, &plrSeen{Job: "publish-tick", Mode: "replay", State: "done", Status: 200, Body: body, At: now})
	line := fmt.Sprintf("[plr] publish-tick run=%s ok=%v claimed=%d queued_claimed=%d missed=%d",
		id, s.OK, s.Claimed, s.QueuedClaimed, s.Missed)
	if !s.OK {
		logError("%s error=%s", line, s.Error)
	} else if s.Claimed+s.QueuedClaimed > 0 || prev == 0 || now-prev > 2*config.SCHEDULER_TICK_MS {
		logInfo("%s", line)
	}
	plrJSON(w, 200, body)
}

func plrTokenRefresh(w http.ResponseWriter, id string) {
	if isShuttingDown() {
		plrJSON(w, 503, map[string]any{"error": "restarting"}, map[string]string{"Retry-After": "60"})
		return
	}
	noteJobCallback("token-refresh", nowMs())
	st := &plrSyncState{done: make(chan struct{})}
	plrRemember(id, &plrSeen{Job: "token-refresh", Mode: "replay", State: "running", Status: 0, At: nowMs(), sync: st})
	body, failure := plrRunRefresh()
	if failure != "" {
		// Forget the id (a retry runs again) and answer 500; waiting
		// duplicates get the same 500.
		st.out = plrSyncResult{Status: 500, Body: map[string]any{"error": failure}}
		close(st.done)
		plrSeenDelete(id)
		plrJSON(w, 500, map[string]any{"error": failure})
		return
	}
	st.out = plrSyncResult{Status: 200, Body: body}
	close(st.done)
	plrRemember(id, &plrSeen{Job: "token-refresh", Mode: "replay", State: "done", Status: 200, Body: body, At: nowMs()})
	plrJSON(w, 200, body)
}

// plrRefreshBody: refreshJobAll's {accounts, pending}, arrays never null.
type plrRefreshBody struct {
	Accounts []RefreshTickOutcome `json:"accounts"`
	Pending  []string             `json:"pending"`
}

// plrRunRefresh runs the refresh job; a panic becomes a failure message.
func plrRunRefresh() (body plrRefreshBody, failure string) {
	defer func() {
		if r := recover(); r != nil {
			failure = fmt.Sprint(r)
			if failure == "" {
				failure = "token refresh failed"
			}
		}
	}()
	accounts, pending := plrRefreshJobAll(nowMs(), 45_000)
	return plrRefreshBody{Accounts: nonNil(accounts), Pending: nonNil(pending)}, ""
}

// ── async runner ─────────────────────────────────────────────────────────

type plrAsyncRun struct {
	ID       string
	Job      string
	Token    string
	Finished bool
	Outcome  *plrCompleteBody
	Acked    bool // guarded by plrAsyncMu
	StopHb   chan struct{}
	WorkDone chan struct{}
	hbOnce   sync.Once
}

// stopHeartbeat closes StopHb once (the work goroutine and the drain both may).
func (r *plrAsyncRun) stopHeartbeat() { r.hbOnce.Do(func() { close(r.StopHb) }) }

var (
	plrAsyncMu       sync.Mutex
	plrAsyncRuns     = map[string]*plrAsyncRun{}
	plrDrainTookOver = map[string]bool{}
	plrStopping      atomic.Bool
)

var plrCompleteAcked = map[int]bool{200: true, 202: true, 409: true}
var plrCompleteRefused = map[int]bool{400: true, 401: true, 413: true}

const (
	plrDefaultCompleteBackoffMs = 1_000
	plrDefaultCompleteBudgetMs  = 15 * 60_000
	plrDrainCallCapMs           = 1_500
)

var (
	plrCompleteBackoffMs int64 = plrDefaultCompleteBackoffMs
	plrCompleteBudgetMs  int64 = plrDefaultCompleteBudgetMs
)

// plrPost: POST to external scheduler's runs API. Returns the status, or 0 on
// a network error/timeout.
func plrPost(path, token string, body any) int {
	if config.PLR_BASE_URL == "" {
		return 0 // no external scheduler configured; assertConfig refuses boot if one is requested
	}
	url := strings.TrimSuffix(config.PLR_BASE_URL, "/") + path
	var reader *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		reader = bytes.NewReader(b)
	} else {
		reader = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(appCtx, http.MethodPost, url, reader) //nolint:gosec // G704: PLR_BASE_URL is operator config (an http(s) origin checked by assertConfig), not request input
	if err != nil {
		return 0
	}
	req.Header.Set("X-PLR-Run-Token", token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	_, status, _, err := fetchWithTimeout(defaultHTTPClient, req, config.PLR_HTTP_TIMEOUT_MS)
	if err != nil {
		return 0
	}
	return status
}

// Report an async run's outcome; retries 0/429/5xx with backoff until the
// budget. True = acked.
func plrSendComplete(id, job, token string, body plrCompleteBody) bool {
	deadline := nowMs() + plrCompleteBudgetMs
	delay := plrCompleteBackoffMs
	for {
		st := plrPost(fmt.Sprintf("/v1/runs/%s/complete", id), token, body)
		if plrCompleteAcked[st] {
			return true
		}
		if plrCompleteRefused[st] {
			logError("[plr] %s run %s: complete refused with %d — giving up", job, id, st)
			return true
		}
		if plrStopping.Load() {
			return false
		}
		if nowMs()+delay > deadline {
			logError("[plr] %s run %s: complete not acknowledged within %d s (last status %d)",
				job, id, plrCompleteBudgetMs/1000, st)
			notifyFail("external scheduler completion lost",
				fmt.Sprintf("%s run %s: reel-drop could not report its outcome (%s) to external scheduler (last status %d). The run will end interrupted or timed out and may be retried.",
					job, id, body.Status, st))
			return false
		}
		time.Sleep(time.Duration(delay) * time.Millisecond)
		if delay*2 > 60_000 {
			delay = 60_000
		} else {
			delay *= 2
		}
		if plrStopping.Load() {
			return false
		}
	}
}

// truncateUtf8: E34 — external scheduler limits `error` to 4096 bytes.
func truncateUtf8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	bytesUsed := 0
	var out strings.Builder
	for _, ch := range s {
		n := len(string(ch))
		if bytesUsed+n > maxBytes {
			break
		}
		bytesUsed += n
		out.WriteRune(ch)
	}
	return out.String()
}

func plrStartAsync(w http.ResponseWriter, id, job, token string, work func() (any, error)) {
	plrRemember(id, &plrSeen{Job: job, Mode: "async", State: "running", Status: 202,
		Body: map[string]any{"accepted": true}, At: nowMs(), RunToken: token})
	run := &plrAsyncRun{ID: id, Job: job, Token: token, StopHb: make(chan struct{}), WorkDone: make(chan struct{})}
	plrAsyncMu.Lock()
	plrAsyncRuns[id] = run
	plrAsyncMu.Unlock()

	// Heartbeat loop.
	safeGo("plr heartbeat "+id, func() {
		ticker := time.NewTicker(time.Duration(config.PLR_HEARTBEAT_MS) * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-run.StopHb:
				return
			case <-ticker.C:
				st := plrPost(fmt.Sprintf("/v1/runs/%s/heartbeat", id), token, nil)
				if st == 409 || st == 401 { // the run is over on external scheduler's side
					return
				}
			}
		}
	})

	safeGo("plr async "+job+" "+id, func() {
		res, err := plrRunWork(work)
		run.stopHeartbeat()
		var out plrCompleteBody
		if err != nil {
			out = plrCompleteBody{Status: "failed", Error: truncateUtf8(err.Error(), 4000)}
		} else {
			out = plrCompleteBody{Status: "success", Output: res}
		}
		plrAsyncMu.Lock()
		run.Finished = true
		run.Outcome = &out
		plrAsyncMu.Unlock()
		close(run.WorkDone)
		if s, ok := plrSeenGet(id); ok {
			ns := *s
			ns.State = "done"
			ns.Outcome = &out
			plrRemember(id, &ns)
		}
		plrAsyncMu.Lock()
		tookOver := plrDrainTookOver[id]
		plrAsyncMu.Unlock()
		acked := false
		if !tookOver {
			// A redelivery during these retries answers 202 duplicate without a second loop.
			plrSeenMu.Lock()
			plrReplayingComplete[id] = true
			plrSeenMu.Unlock()
			acked = plrSendComplete(id, job, token, out)
			plrSeenMu.Lock()
			delete(plrReplayingComplete, id)
			plrSeenMu.Unlock()
		}
		// Read stopping AFTER the complete loop: an unacked run
		// stays while stopping, so the drain can make its final call.
		plrAsyncMu.Lock()
		if acked {
			run.Acked = true
		}
		if run.Acked || !plrStopping.Load() {
			delete(plrAsyncRuns, id)
		}
		plrAsyncMu.Unlock()
	})
	plrJSON(w, 202, map[string]any{"accepted": true})
}

// plrRunWork runs an async job's work; a panic becomes an error.
func plrRunWork(work func() (any, error)) (res any, err error) {
	defer func() {
		if r := recover(); r != nil {
			res, err = nil, fmt.Errorf("%v", r)
		}
	}()
	return work()
}

// Correct only because dedupe runs first: any unfinished run found here has
// another run id.
func plrHasUnfinished(job string) bool {
	plrAsyncMu.Lock()
	defer plrAsyncMu.Unlock()
	for _, r := range plrAsyncRuns {
		if r.Job == job && !r.Finished {
			return true
		}
	}
	return false
}

func plrAnswer(id, job string, status int, body any) {
	plrRemember(id, &plrSeen{Job: job, Mode: "replay", State: "done", Status: status, Body: body, At: nowMs()})
}

func plrAsyncJob(w http.ResponseWriter, r *http.Request, id, job string) {
	token := r.Header.Get("X-PLR-Run-Token")
	if token == "" {
		plrJSON(w, 400, map[string]any{"error": "async job needs X-PLR-Run-Token — is the job mode async?"})
		return
	}
	if isShuttingDown() {
		plrJSON(w, 503, map[string]any{"error": "restarting"}, map[string]string{"Retry-After": "120"})
		return
	}
	if job == "insights-sweep" {
		state := insightsState()
		if state != "on" {
			body := map[string]any{"skipped": "insights_disabled", "state": string(state)}
			plrAnswer(id, job, 200, body)
			plrJSON(w, 200, body)
			return
		}
		if plrHasUnfinished(job) {
			body := map[string]any{"error": "previous run still sweeping"}
			plrAnswer(id, job, 409, body)
			plrJSON(w, 409, body)
			return
		}
		if igIsSweepBusy() {
			body := map[string]any{"skipped": "busy"}
			plrAnswer(id, job, 200, body)
			plrJSON(w, 200, body)
			return
		}
		plrStartAsync(w, id, job, token, func() (any, error) {
			t0 := nowMs()
			skipped, counts := insightsTick(nowMs(), false)
			if !skipped && counts.Attempted > 0 && counts.Advanced == 0 {
				return nil, fmt.Errorf("no account advanced (%d attempted)", counts.Attempted)
			}
			return map[string]any{
				"skipped": skipped, "attempted": counts.Attempted,
				"advanced": counts.Advanced, "duration_ms": nowMs() - t0,
			}, nil
		})
		return
	}
	noteJobCallback("storage-maintenance", nowMs())
	if plrHasUnfinished(job) {
		body := map[string]any{"error": "previous run still running"}
		plrAnswer(id, job, 409, body)
		plrJSON(w, 409, body)
		return
	}
	if isMaintenanceRunning() {
		body := map[string]any{"skipped": "running"}
		plrAnswer(id, job, 200, body)
		plrJSON(w, 200, body)
		return
	}
	plrStartAsync(w, id, job, token, func() (any, error) {
		t0 := nowMs()
		ran := plrRunStorage(nowMs())
		return map[string]any{"ran": ran, "duration_ms": nowMs() - t0}, nil
	})
}

// Shutdown drain: wait for the WORK of every async run up to graceMs − 2 s;
// then report runs still going as failed and give finished but unacked runs
// one final complete. Never throws.
func drainAsyncRuns(graceMs int64) {
	plrStopping.Store(true)
	defer func() {
		if r := recover(); r != nil {
			logWarn("[plr] drain failed: %v", r)
		}
	}()
	waitMs := graceMs - 2_000
	if waitMs < 0 {
		waitMs = 0
	}
	plrAsyncMu.Lock()
	var runs []*plrAsyncRun
	for _, r := range plrAsyncRuns {
		runs = append(runs, r)
	}
	plrAsyncMu.Unlock()
	deadline := time.Now().Add(time.Duration(waitMs) * time.Millisecond)
	for _, r := range runs {
		remain := time.Until(deadline)
		if remain <= 0 {
			break
		}
		select {
		case <-r.WorkDone:
		case <-time.After(remain):
		}
	}
	var wg sync.WaitGroup
	plrAsyncMu.Lock()
	for _, run := range plrAsyncRuns {
		if !run.Finished {
			plrDrainTookOver[run.ID] = true
			run.stopHeartbeat()
			wg.Add(1)
			safeGo("plr drain complete "+run.ID, func() {
				defer wg.Done()
				plrFinalComplete(run, plrCompleteBody{Status: "failed", Error: "reel-drop restarting — retry on the next process"})
			})
		} else if !run.Acked && run.Outcome != nil && !plrDrainTookOver[run.ID] {
			plrDrainTookOver[run.ID] = true
			outcome := *run.Outcome
			wg.Add(1)
			safeGo("plr drain complete "+run.ID, func() {
				defer wg.Done()
				plrFinalComplete(run, outcome)
			})
		}
	}
	plrAsyncMu.Unlock()
	wg.Wait()
}

// One complete call, capped; marks the run acked when external scheduler took it.
func plrFinalComplete(run *plrAsyncRun, body plrCompleteBody) {
	type res struct{ st int }
	ch := make(chan res, 1)
	safeGo("plr final complete "+run.ID, func() {
		ch <- res{plrPost(fmt.Sprintf("/v1/runs/%s/complete", run.ID), run.Token, body)}
	})
	var st int
	select {
	case r := <-ch:
		st = r.st
	case <-time.After(plrDrainCallCapMs * time.Millisecond):
		st = 0
	}
	if plrCompleteAcked[st] || plrCompleteRefused[st] {
		plrAsyncMu.Lock()
		run.Acked = true
		plrAsyncMu.Unlock()
	}
}

// ── publish fallback watchdog + external boot ─────────────────────────────

const (
	plrOKAfterCallbacks = 3
	plrEpisodeDampMs    = 30 * 60_000
)

var (
	plrFallbackMu           sync.Mutex
	plrLastExternalTickAt   int64
	plrFallbackActive       atomic.Bool
	plrOKStreak             int
	plrLastFailPageAt       int64
	plrFailPagedThisEpisode bool
)

// An authenticated publish-tick callback arrived (401s never count). The OK
// page is sent after the lock is released (X16): a slow ntfy must never hold
// up a publish-tick callback (5 s job timeout).
func noteExternalTick(now int64) {
	pageOK := false
	plrFallbackMu.Lock()
	plrLastExternalTickAt = now
	if plrFallbackActive.Load() {
		plrOKStreak++
		if plrOKStreak >= plrOKAfterCallbacks {
			plrFallbackActive.Store(false)
			plrOKStreak = 0
			logInfo("[plr] external publish tick back — local fallback stopped")
			pageOK = plrFailPagedThisEpisode
			plrFailPagedThisEpisode = false
		}
	}
	plrFallbackMu.Unlock()
	if pageOK {
		safeGo("plr page tick back", func() {
			notifyPlatform("ok", "reel-drop: external publish tick back", "external scheduler callbacks resumed; local fallback stopped.")
		})
	}
}

// fallbackStep: one watchdog step. The state change happens under the lock;
// the page and the local tick run after it is released (X16), and the local
// tick skips if a tick is already running.
func plrFallbackStep(now, thresholdMs int64) {
	if thresholdMs == 0 || isShuttingDown() {
		return
	}
	var failPage string
	plrFallbackMu.Lock()
	if now-plrLastExternalTickAt <= thresholdMs {
		active := plrFallbackActive.Load()
		plrFallbackMu.Unlock()
		if !active {
			return
		}
		schedulerTickTry(now, 0) // streak not proven yet: keep ticking
		return
	}
	plrOKStreak = 0
	if !plrFallbackActive.Load() {
		plrFallbackActive.Store(true)
		silentS := (now - plrLastExternalTickAt) / 1000
		logError("[plr] fallback active — no publish-tick callback for %d s; ticking locally", silentS)
		if now-plrLastFailPageAt >= plrEpisodeDampMs {
			plrLastFailPageAt = now
			plrFailPagedThisEpisode = true
			failPage = fmt.Sprintf("No publish-tick callback for %d s — publishing via the local tick until callbacks resume. Check the external scheduler job \"publish-tick\".", silentS)
		} else {
			plrFailPagedThisEpisode = false
		}
	}
	plrFallbackMu.Unlock()
	if failPage != "" {
		safeGo("plr page silent", func() { notifyPlatform("fail", "reel-drop: external scheduler silent", failPage) })
	}
	schedulerTickTry(now, 0)
}

// Boot work of publish-external mode, timer-free.
func externalPublishBoot(now int64) {
	markSchedulerStarted()
	plrFallbackMu.Lock()
	plrLastExternalTickAt = now // boot grace = one threshold
	plrFallbackMu.Unlock()
	schedulerTick(now, 0) // overdue/resumed reels do not wait for the first callback
}

// Boot in publish-external mode: externalPublishBoot + the watchdog interval.
func startExternalPublishMode(now int64) func() {
	externalPublishBoot(now)
	stop := make(chan struct{})
	safeGo("plr publish watchdog", func() {
		ticker := time.NewTicker(time.Duration(config.SCHEDULER_TICK_MS) * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				func() {
					defer func() {
						if r := recover(); r != nil {
							logError("[plr] fallback step failed: %v", r)
						}
					}()
					plrFallbackStep(nowMs(), config.PLR_TICK_FALLBACK_MS)
				}()
			}
		}
	})
	off := config.PLR_TICK_FALLBACK_MS == 0
	if off {
		logInfo("[scheduler] external mode — external scheduler drives the tick (local fallback off)")
	} else {
		logInfo("[scheduler] external mode — external scheduler drives the tick (fallback after %d s)", config.PLR_TICK_FALLBACK_MS/1000)
	}
	var once sync.Once
	return func() { once.Do(func() { close(stop) }) }
}

// ── local watchdog for refresh and storage ────────────────────────────────

type plrFallbackJob struct {
	job       string // "token-refresh" | "storage-maintenance"
	scheduler string // "refresh" | "storage"
}

var plrFallbackJobs = []plrFallbackJob{
	{"token-refresh", "refresh"},
	{"storage-maintenance", "storage"},
}

const plrLocalRunGapMs = 3_600_000

var (
	plrJobMu           sync.Mutex
	plrJobBootAt       int64
	plrLastCallbackAt  = map[string]int64{}
	plrLastLocalRunAt  = map[string]int64{}
	plrJobEpisode      = map[string]bool{} // job → paged
	plrJobLastFailPage = map[string]int64{}
)

// noteJobCallback: an accepted refresh/storage callback; the OK page is sent
// after the lock is released (X16; the refresh job's timeout is 50 s).
func noteJobCallback(job string, now int64) {
	plrJobMu.Lock()
	plrLastCallbackAt[job] = now
	paged, inEpisode := plrJobEpisode[job]
	if inEpisode {
		delete(plrJobEpisode, job)
		logInfo("[plr] %s callbacks back — local fallback stopped", job)
	}
	plrJobMu.Unlock()
	if inEpisode && paged {
		safeGo("plr page job back", func() {
			notifyPlatform("ok", fmt.Sprintf("reel-drop: %s callbacks back", job),
				fmt.Sprintf("external scheduler called %s again; the local fallback stopped.", job))
		})
	}
}

// jobFallbackStep: one step. Returns the jobs it started locally.
func plrJobFallbackStep(now, thresholdMs int64) []string {
	if thresholdMs == 0 || isShuttingDown() {
		return nil
	}
	var started []string
	var pages []func()
	plrJobMu.Lock()
	for _, fj := range plrFallbackJobs {
		if !isExternal(fj.scheduler) {
			continue
		}
		lastCb, ok := plrLastCallbackAt[fj.job]
		if !ok {
			lastCb = plrJobBootAt
		}
		if now-lastCb <= thresholdMs {
			continue
		}
		if now-plrLastLocalRunAt[fj.job] < plrLocalRunGapMs {
			continue // at most one local run per hour
		}
		plrLastLocalRunAt[fj.job] = now
		if fj.job == "token-refresh" {
			safeGo("plr local token-refresh", func() { plrRefreshJobAll(now, 45_000) })
		} else {
			safeGo("plr local storage-maintenance", func() { plrRunStorage(now) })
		}
		if _, has := plrJobEpisode[fj.job]; !has {
			paged := now-plrJobLastFailPage[fj.job] >= plrEpisodeDampMs
			plrJobEpisode[fj.job] = paged
			logError("[plr] no %s callback for %d min — running it locally", fj.job, thresholdMs/60_000)
			if paged {
				plrJobLastFailPage[fj.job] = now
				job := fj.job
				pages = append(pages, func() {
					notifyPlatform("fail",
						fmt.Sprintf("reel-drop: external scheduler silent — running %s locally", job),
						fmt.Sprintf("No %s callback for over %d min. reel-drop runs it locally (at most hourly) until callbacks resume.", job, thresholdMs/60_000))
				})
			}
		}
		started = append(started, fj.job)
	}
	plrJobMu.Unlock()
	for _, p := range pages {
		safeGo("plr page job silent", p)
	}
	return started
}

func startJobFallback(now int64) func() {
	plrJobMu.Lock()
	plrJobBootAt = now
	plrJobMu.Unlock()
	stop := make(chan struct{})
	safeGo("plr job watchdog", func() {
		ticker := time.NewTicker(60_000 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-loopCtx.Done():
				return
			case <-ticker.C:
				func() {
					defer func() {
						if r := recover(); r != nil {
							logError("[plr] job fallback step failed: %v", r)
						}
					}()
					plrJobFallbackStep(nowMs(), config.PLR_JOB_FALLBACK_MS)
				}()
			}
		}
	})
	var once sync.Once
	return func() { once.Do(func() { close(stop) }) }
}
