package app

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// plr callback fixes (assessment A4 FAIL items; plan §2.2, §2.5, X15, X16, R6, R25).

func tPlrAsyncReq(job, runID string) *http.Request {
	return tPlrReq(http.MethodPost, job, runID, func(r *http.Request) {
		r.Header.Set("X-PLR-Run-Token", "tok-"+runID)
	})
}

func TestReplayingCompleteRedeliveryRace(t *testing.T) {
	tPlrResetState(t)
	fake := tPlrNewFake(t)
	fake.completeStatus = func(n int) int {
		if n%2 == 1 {
			return 500
		}
		return 202
	}
	plrCompleteBackoffMs = 5
	plrRunStorage = func(int64) bool { return true }
	for i := 0; i < 30; i++ {
		id := fmt.Sprintf("race-%d", i)
		if w := tPlrServe(tPlrAsyncReq("storage-maintenance", id)); w.Code != 202 {
			t.Fatalf("start %s: %d", id, w.Code)
		}
		// Redeliveries hammer the id until the run settled, so some land in the
		// window where the work goroutine marks the id as replaying.
		var wg sync.WaitGroup
		for j := 0; j < 8; j++ {
			wg.Add(1)
			tPlrGo(&wg, func() {
				deadline := time.Now().Add(2 * time.Second)
				for time.Now().Before(deadline) {
					tPlrServe(tPlrAsyncReq("storage-maintenance", id))
					plrAsyncMu.Lock()
					_, running := plrAsyncRuns[id]
					plrAsyncMu.Unlock()
					if !running {
						return
					}
				}
			})
		}
		wg.Wait()
	}
	tPlrWaitFor(t, 5*time.Second, "async runs settled", func() bool {
		plrAsyncMu.Lock()
		defer plrAsyncMu.Unlock()
		return len(plrAsyncRuns) == 0
	})
}

func TestPlrFlagsRace(t *testing.T) {
	newTestDB(t)
	tPlrResetState(t)
	fake := tPlrNewFake(t)
	fake.completeStatus = func(int) int { return 500 }
	plrCompleteBackoffMs = 5
	config.NTFY_TOPIC_FAIL, config.NTFY_TOPIC_OK, config.NTFY_TOPIC_PLATFORM = "", "", ""
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(3)
		id := fmt.Sprintf("tick-%d", i)
		tPlrGo(&wg, func() { tPlrServe(tPlrReq(http.MethodPost, "publish-tick", id, nil)) })
		tPlrGo(&wg, func() { plrFallbackStep(nowMs()+1_000_000, 1) })
		tPlrGo(&wg, func() {
			stop := atomic.Bool{}
			go func() { time.Sleep(20 * time.Millisecond); tPlrSetStopping(true); stop.Store(true) }()
			plrSendComplete("flag-"+id, "storage-maintenance", "tok", plrCompleteBody{Status: "success"})
		})
	}
	wg.Wait()
}

func TestAsyncWorkPanicCompletesFailed(t *testing.T) {
	tPlrResetState(t)
	fake := tPlrNewFake(t)
	plrRunStorage = func(int64) bool { panic("storage exploded") }
	if w := tPlrServe(tPlrAsyncReq("storage-maintenance", "boom")); w.Code != 202 {
		t.Fatalf("start: %d", w.Code)
	}
	tPlrWaitFor(t, 5*time.Second, "a failed complete", func() bool { return len(fake.completes()) > 0 })
	c := fake.completes()[0]
	if c.Body["status"] != "failed" || !strings.Contains(fmt.Sprint(c.Body["error"]), "storage exploded") {
		t.Fatalf("complete body = %v, want failed with the panic text", c.Body)
	}
}

func TestHeartbeatStopDoubleClose(t *testing.T) {
	tPlrResetState(t)
	tPlrNewFake(t)
	release := make(chan struct{})
	var finished atomic.Bool
	plrRunStorage = func(int64) bool { <-release; finished.Store(true); return true }
	if w := tPlrServe(tPlrAsyncReq("storage-maintenance", "hb")); w.Code != 202 {
		t.Fatalf("start: %d", w.Code)
	}
	within(t, 5*time.Second, "drain", func() { drainAsyncRuns(2_100) }) // takes the unfinished run over
	close(release)
	tPlrWaitFor(t, 3*time.Second, "work finished", finished.Load)
	time.Sleep(200 * time.Millisecond) // a double close would panic in the work goroutine here
}

// `stopping` is read AFTER the complete loop returns: an
// unacked run stays registered while stopping, so the drain can still send it.
func TestDrainReadsStoppingAfterComplete(t *testing.T) {
	tPlrResetState(t)
	fake := tPlrNewFake(t)
	fake.completeStatus = func(int) int { return 500 }
	plrCompleteBackoffMs = 300
	plrRunStorage = func(int64) bool { return true }
	if w := tPlrServe(tPlrAsyncReq("storage-maintenance", "late")); w.Code != 202 {
		t.Fatalf("start: %d", w.Code)
	}
	tPlrWaitFor(t, 3*time.Second, "first complete attempt", func() bool { return len(fake.completes()) >= 1 })
	tPlrSetStopping(true) // the drain begins during the retries
	time.Sleep(700 * time.Millisecond)
	plrAsyncMu.Lock()
	_, kept := plrAsyncRuns["late"]
	plrAsyncMu.Unlock()
	if !kept {
		t.Fatalf("unacked run dropped while stopping: the drain can no longer send its outcome")
	}
}

func tPlrServeSafe(t *testing.T, r *http.Request) (w *httptest.ResponseRecorder) {
	t.Helper()
	defer func() {
		if rec := recover(); rec != nil {
			t.Errorf("handler panicked: %v", rec)
			w = httptest.NewRecorder()
			w.Code = -1
		}
	}()
	return tPlrServe(r)
}

func TestSyncDuplicateBroadcast(t *testing.T) {
	tPlrResetState(t)
	release := make(chan struct{})
	plrRefreshJobAll = func(int64, int64) ([]RefreshTickOutcome, []string) {
		<-release
		return []RefreshTickOutcome{{Slug: "a", Outcome: "refreshed"}}, nil
	}
	codes := make([]int, 3)
	bodies := make([]string, 3)
	var wg sync.WaitGroup
	wg.Add(1)
	tPlrGo(&wg, func() {
		w := tPlrServeSafe(t, tPlrReq(http.MethodPost, "token-refresh", "dup", nil))
		codes[0], bodies[0] = w.Code, w.Body.String()
	})
	tPlrWaitFor(t, 2*time.Second, "run registered", func() bool { _, ok := plrSeenGet("dup"); return ok })
	for i := 1; i <= 2; i++ {
		wg.Add(1)
		tPlrGo(&wg, func() {
			w := tPlrServeSafe(t, tPlrReq(http.MethodPost, "token-refresh", "dup", nil))
			codes[i], bodies[i] = w.Code, w.Body.String()
		})
	}
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()
	for i := range codes {
		if codes[i] != 200 || bodies[i] != bodies[0] {
			t.Fatalf("response %d = %d %s, want 200 %s", i, codes[i], bodies[i], bodies[0])
		}
	}
}

func TestRefreshPanicForgetsId(t *testing.T) {
	tPlrResetState(t)
	plrRefreshJobAll = func(int64, int64) ([]RefreshTickOutcome, []string) { panic("refresh exploded") }
	w := tPlrServeSafe(t, tPlrReq(http.MethodPost, "token-refresh", "rp", nil))
	if w.Code != 500 {
		t.Fatalf("status = %d, want 500", w.Code)
	}
	if _, ok := plrSeenGet("rp"); ok {
		t.Fatalf("a failed sync run stays in dedupe: a retry would wait 48 s then 503")
	}
}

func TestPlrRefreshBodyPending(t *testing.T) {
	tPlrResetState(t)
	plrRefreshJobAll = func(int64, int64) ([]RefreshTickOutcome, []string) { return nil, nil }
	w := tPlrServe(tPlrReq(http.MethodPost, "token-refresh", "pend", nil))
	got := strings.TrimSpace(w.Body.String())
	if w.Code != 200 || got != `{"accounts":[],"pending":[]}` {
		t.Fatalf("body = %d %s, want 200 {\"accounts\":[],\"pending\":[]}", w.Code, got)
	}
}

func TestPlrStorageBodyRan(t *testing.T) {
	tPlrResetState(t)
	fake := tPlrNewFake(t)
	plrRunStorage = func(int64) bool { return true }
	tPlrServe(tPlrAsyncReq("storage-maintenance", "ran"))
	tPlrWaitFor(t, 3*time.Second, "complete", func() bool { return len(fake.completes()) > 0 })
	out, _ := fake.completes()[0].Body["output"].(map[string]any)
	if out["ran"] != true || out["duration_ms"] == nil || out["ok"] != nil {
		t.Fatalf("storage output = %v, want {ran:true, duration_ms}", out)
	}
}

// R25: TickSummary's skipped/error are optional — absent when unset.
func TestPublishTickOmitsEmptyFields(t *testing.T) {
	newTestDB(t)
	tPlrResetState(t)
	w := tPlrServe(tPlrReq(http.MethodPost, "publish-tick", "pt", nil))
	b := tPlrBody(t, w)
	if _, has := b["skipped"]; has {
		t.Fatalf("skipped present: %v", b)
	}
	if _, has := b["error"]; has {
		t.Fatalf("error present: %v", b)
	}
	for _, k := range []string{"ok", "claimed", "queued_claimed", "missed", "revoked", "resumed_missed", "local_fallback_active"} {
		if _, has := b[k]; !has {
			t.Fatalf("%s missing: %v", k, b)
		}
	}
}

// R6: header presence is tested, not value, so an empty X-Forwarded-For counts.
func TestPlrEmptyForwardingHeaderRefused(t *testing.T) {
	tPlrResetState(t)
	for _, h := range []string{"X-Forwarded-For", "X-Real-Ip"} {
		w := tPlrServe(tPlrReq(http.MethodGet, "publish-tick", "fh", func(r *http.Request) { r.Header[h] = []string{""} }))
		if w.Code != 404 {
			t.Fatalf("%s: present but empty → %d, want 404 before the method rule", h, w.Code)
		}
	}
}

type tPlrCountingRT struct{ n atomic.Int64 }

func (c *tPlrCountingRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c.n.Add(1)
	return http.DefaultTransport.RoundTrip(r)
}

func TestPlrPostUsesSharedClient(t *testing.T) {
	tPlrResetState(t)
	tPlrNewFake(t)
	rt := &tPlrCountingRT{}
	old := defaultHTTPClient
	defaultHTTPClient = &http.Client{Transport: rt}
	t.Cleanup(func() { defaultHTTPClient = old })
	plrPost("/v1/runs/x/heartbeat", "tok", nil)
	if rt.n.Load() != 1 {
		t.Fatalf("plrPost did not use defaultHTTPClient")
	}
}

// X16: watchdog pages are sent after the lock is released.
func TestWatchdogPageNotUnderLock(t *testing.T) {
	newTestDB(t)
	// Registered first so it runs last, after tPlrResetState drained the pages.
	t.Cleanup(func() { config.NTFY_TOPIC_PLATFORM, config.NTFY_TOPIC_FAIL, config.NTFY_TOPIC_OK = "", "", "" })
	tPlrResetState(t)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(1500 * time.Millisecond)
		w.WriteHeader(200)
	}))
	t.Cleanup(slow.Close)
	config.NTFY_BASE = slow.URL
	config.NTFY_TOPIC_PLATFORM, config.NTFY_TOPIC_FAIL, config.NTFY_TOPIC_OK = "plat", "fail", "ok"

	now := nowMs()
	plrFallbackMu.Lock()
	plrLastExternalTickAt = now - 600_000
	plrFallbackMu.Unlock()
	var wg sync.WaitGroup
	wg.Add(1)
	tPlrGo(&wg, func() { plrFallbackStep(now, 90_000) }) // activates the fallback and pages
	time.Sleep(150 * time.Millisecond)
	t0 := time.Now()
	noteExternalTick(nowMs()) // a publish-tick callback (5 s job timeout) must not wait for the page
	if d := time.Since(t0); d > 700*time.Millisecond {
		t.Fatalf("noteExternalTick blocked %s behind the fallback page", d)
	}
	wg.Wait()

	plrJobMu.Lock()
	plrJobEpisode["token-refresh"] = true // paged episode → the OK page on the next callback
	plrJobMu.Unlock()
	t0 = time.Now()
	noteJobCallback("token-refresh", nowMs())
	if d := time.Since(t0); d > 700*time.Millisecond {
		t.Fatalf("noteJobCallback blocked %s on its OK page", d)
	}
}
