package app

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Test helpers for the plr slice. Every identifier is prefixed tPlr.

var (
	tPlrToken  = strings.Repeat("a", 40)
	tPlrToken2 = strings.Repeat("b", 40)
)

// tPlrResetState clears the plr module state between tests (package globals).
func tPlrResetState(t *testing.T) {
	t.Helper()
	tPlrDrainBackground(t)
	resetServerContexts()
	plrSeenMu.Lock()
	plrSeenM = map[string]*plrSeen{}
	plrSeenOrder = nil
	plrReplayingComplete = map[string]bool{}
	plrSeenMu.Unlock()
	plrAsyncMu.Lock()
	plrAsyncRuns = map[string]*plrAsyncRun{}
	plrDrainTookOver = map[string]bool{}
	plrAsyncMu.Unlock()
	tPlrSetStopping(false)
	plrFallbackMu.Lock()
	plrLastExternalTickAt = 0
	tPlrSetFallbackActive(false)
	plrOKStreak = 0
	plrLastFailPageAt = 0
	plrFailPagedThisEpisode = false
	plrFallbackMu.Unlock()
	plrJobMu.Lock()
	plrLastCallbackAt = map[string]int64{}
	plrLastLocalRunAt = map[string]int64{}
	plrJobEpisode = map[string]bool{}
	plrJobLastFailPage = map[string]int64{}
	plrJobMu.Unlock()
	plrCompleteBackoffMs = plrDefaultCompleteBackoffMs
	plrCompleteBudgetMs = plrDefaultCompleteBudgetMs
	plrRefreshJobAll = refreshJobAll
	plrRunStorage = runStorageMaintenance
	config.PLR_CALLBACK_TOKEN = tPlrToken
	config.PLR_CALLBACK_TOKEN_NEXT = tPlrToken2
	config.PLR_HEARTBEAT_MS = 60_000
	config.PLR_HTTP_TIMEOUT_MS = 2_000
	shutdownMu.Lock()
	shuttingDownFlag = false
	stoppers = nil
	drains = nil
	shutdownMu.Unlock()
	t.Cleanup(func() {
		// Let complete-retry loops and heartbeats from this test end before the
		// next test rewrites config they read.
		tPlrSetStopping(true)
		tPlrDrainBackground(t)
		plrRefreshJobAll = refreshJobAll
		plrRunStorage = runStorageMaintenance
		shutdownMu.Lock()
		shuttingDownFlag = false
		stoppers = nil
		drains = nil
		shutdownMu.Unlock()
	})
}

// tPlrCall is one request the fake external scheduler received.
type tPlrCall struct {
	Path  string
	Token string
	Body  map[string]any
}

// tPlrFake is a fake external scheduler runs API. completeStatus decides the
// answer to each /complete call (nil: 202). It decodes strictly like plr's
// decodeStrict into {status, output?, error?}.
type tPlrFake struct {
	srv            *httptest.Server
	mu             sync.Mutex
	calls          []tPlrCall
	completeStatus func(n int) int
	strictFail     []string
}

func tPlrNewFake(t *testing.T) *tPlrFake {
	t.Helper()
	f := &tPlrFake{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		if len(raw) > 0 {
			dec := json.NewDecoder(strings.NewReader(string(raw)))
			dec.DisallowUnknownFields()
			var strict struct {
				Status string          `json:"status"`
				Output json.RawMessage `json:"output,omitempty"`
				Error  string          `json:"error,omitempty"`
			}
			if err := dec.Decode(&strict); err != nil {
				f.mu.Lock()
				f.strictFail = append(f.strictFail, err.Error())
				f.mu.Unlock()
				w.WriteHeader(400)
				return
			}
			_ = json.Unmarshal(raw, &body)
		}
		f.mu.Lock()
		f.calls = append(f.calls, tPlrCall{Path: r.URL.Path, Token: r.Header.Get("X-PLR-Run-Token"), Body: body})
		n := 0
		for _, c := range f.calls {
			if strings.HasSuffix(c.Path, "/complete") {
				n++
			}
		}
		cs := f.completeStatus
		f.mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/complete") && cs != nil {
			w.WriteHeader(cs(n))
			return
		}
		w.WriteHeader(202)
	}))
	t.Cleanup(f.srv.Close)
	config.PLR_BASE_URL = f.srv.URL
	return f
}

func (f *tPlrFake) completes() []tPlrCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []tPlrCall
	for _, c := range f.calls {
		if strings.HasSuffix(c.Path, "/complete") {
			out = append(out, c)
		}
	}
	return out
}

// tPlrWaitFor polls cond up to d.
func tPlrWaitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// tPlrReq builds a plr callback request from a direct (untrusted, non-proxy) peer.
func tPlrReq(method, job, runID string, mod func(r *http.Request)) *http.Request {
	r := httptest.NewRequest(method, plrPrefix+job, nil)
	r.RemoteAddr = "172.20.0.5:40000"
	r.Header.Set("Authorization", "Bearer "+tPlrToken)
	if runID != "" {
		r.Header.Set("X-PLR-Run-Id", runID)
	}
	if mod != nil {
		mod(r)
	}
	return r
}

// tPlrServe runs one request through the plr route handler.
func tPlrServe(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	peer := peerOf(r)
	handlePlrRoute(w, r, r.URL.Path, peer)
	return w
}

func tPlrBody(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("body not JSON: %q", w.Body.String())
	}
	return m
}

// tPlrSetStopping / tPlrSetFallbackActive set the plr flags in whatever
// representation plr.go uses.
func tPlrSetStopping(v bool) { plrStopping.Store(v) }

func tPlrSetFallbackActive(v bool) { plrFallbackActive.Store(v) }

// tPlrResetTrustedProxies forgets the parsed TRUSTED_PROXY_IPS list.
func tPlrResetTrustedProxies() {
	trustedProxyOnce = sync.Once{}
	trustedProxyCache = nil
}

// tPlrDrainBackground waits for every safeGo goroutine started so far.
func tPlrDrainBackground(t *testing.T) {
	t.Helper()
	if !waitBackground(20 * time.Second) {
		t.Errorf("background goroutines still running after 20 s")
	}
}
