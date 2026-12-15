package app

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Critical-path suite: /internal/plr/* through the real router (startServer),
// gate order of the original service and the migration plan §4.1.

func tPlrRouter(t *testing.T) http.Handler {
	t.Helper()
	newTestDB(t)
	tPlrResetState(t)
	config.TRUSTED_PROXY_IPS = "192.0.2.1"
	tPlrResetTrustedProxies()
	t.Cleanup(tPlrResetTrustedProxies)
	return startServer().Handler
}

func tPlrDo(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestPlrGateMatrix(t *testing.T) {
	h := tPlrRouter(t)
	cases := []struct {
		name   string
		method string
		job    string
		mod    func(r *http.Request)
		pre    func()
		want   int
		allow  string
	}{
		{"unknown job", "POST", "nope", nil, nil, 404, ""},
		{"no usable token", "POST", "publish-tick", nil, func() { config.PLR_CALLBACK_TOKEN, config.PLR_CALLBACK_TOKEN_NEXT = "short", "" }, 404, ""},
		{"forwarding header before method", "GET", "publish-tick", func(r *http.Request) { r.Header.Set("X-Real-Ip", "203.0.113.9") }, nil, 404, ""},
		{"x-forwarded-for", "POST", "publish-tick", func(r *http.Request) { r.Header.Set("X-Forwarded-For", "203.0.113.9") }, nil, 404, ""},
		{"gateway peer", "POST", "publish-tick", func(r *http.Request) { r.RemoteAddr = "192.0.2.1:5555" }, nil, 404, ""},
		{"wrong method", "GET", "publish-tick", nil, nil, 405, "POST"},
		{"bad bearer", "POST", "publish-tick", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+strings.Repeat("z", 40)) }, nil, 401, ""},
		{"missing bearer", "POST", "publish-tick", func(r *http.Request) { r.Header.Del("Authorization") }, nil, 401, ""},
		{"missing run id", "POST", "publish-tick", func(r *http.Request) { r.Header.Del("X-PLR-Run-Id") }, nil, 400, ""},
		{"bad run id", "POST", "publish-tick", func(r *http.Request) { r.Header.Set("X-PLR-Run-Id", "bad id!") }, nil, 400, ""},
		{"run id 65 chars", "POST", "publish-tick", func(r *http.Request) { r.Header.Set("X-PLR-Run-Id", strings.Repeat("a", 65)) }, nil, 400, ""},
		{"run token too long", "POST", "storage-maintenance", func(r *http.Request) { r.Header.Set("X-PLR-Run-Token", strings.Repeat("t", 513)) }, nil, 400, ""},
		{"async without run token", "POST", "storage-maintenance", nil, nil, 400, ""},
		{"main token", "POST", "publish-tick", nil, nil, 200, ""},
		{"next token", "POST", "publish-tick", func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tPlrToken2) }, nil, 200, ""},
	}
	for _, c := range cases {
		config.PLR_CALLBACK_TOKEN, config.PLR_CALLBACK_TOKEN_NEXT = tPlrToken, tPlrToken2
		if c.pre != nil {
			c.pre()
		}
		id := "gate-" + strings.ReplaceAll(c.name, " ", "-")
		if len(id) > 60 {
			id = id[:60]
		}
		w := tPlrDo(h, tPlrReq(c.method, c.job, id, c.mod))
		if w.Code != c.want {
			t.Errorf("%s: status %d, want %d (%s)", c.name, w.Code, c.want, w.Body.String())
		}
		if c.allow != "" && w.Header().Get("Allow") != c.allow {
			t.Errorf("%s: Allow = %q", c.name, w.Header().Get("Allow"))
		}
	}
	config.PLR_CALLBACK_TOKEN, config.PLR_CALLBACK_TOKEN_NEXT = tPlrToken, tPlrToken2
}

func TestPlrDedupeReplaysWithoutTicking(t *testing.T) {
	h := tPlrRouter(t)
	var ticks atomic.Int32
	schedulerTickTestHook = func() { ticks.Add(1) }
	t.Cleanup(func() { schedulerTickTestHook = nil })
	a := tPlrDo(h, tPlrReq("POST", "publish-tick", "dup-tick", nil))
	b := tPlrDo(h, tPlrReq("POST", "publish-tick", "dup-tick", nil))
	if a.Code != 200 || b.Code != 200 || a.Body.String() != b.Body.String() {
		t.Fatalf("replay differs: %d %s / %d %s", a.Code, a.Body, b.Code, b.Body)
	}
	if n := ticks.Load(); n != 1 {
		t.Fatalf("redelivery ticked again (%d ticks)", n)
	}
}

// Async contract: 202 {accepted:true}; heartbeats carry the run token; the
// complete body passes external scheduler's strict decoder; a redelivery while
// running answers 202 duplicate and starts nothing.
func TestPlrAsyncContract(t *testing.T) {
	h := tPlrRouter(t)
	fake := tPlrNewFake(t)
	config.PLR_HEARTBEAT_MS = 40
	var runs atomic.Int32
	release := make(chan struct{})
	plrRunStorage = func(int64) bool { runs.Add(1); <-release; return true }

	req := func() *http.Request {
		return tPlrReq("POST", "storage-maintenance", "async-1", func(r *http.Request) { r.Header.Set("X-PLR-Run-Token", "rt-1") })
	}
	w := tPlrDo(h, req())
	if w.Code != 202 || strings.TrimSpace(w.Body.String()) != `{"accepted":true}` {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	dup := tPlrDo(h, req())
	if b := tPlrBody(t, dup); dup.Code != 202 || b["duplicate"] != true {
		t.Fatalf("duplicate: %d %v", dup.Code, b)
	}
	tPlrWaitFor(t, 2*time.Second, "a heartbeat", func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		for _, c := range fake.calls {
			if c.Path == "/v1/runs/async-1/heartbeat" && c.Token == "rt-1" {
				return true
			}
		}
		return false
	})
	close(release)
	tPlrWaitFor(t, 3*time.Second, "complete", func() bool { return len(fake.completes()) > 0 })
	c := fake.completes()[0]
	if c.Path != "/v1/runs/async-1/complete" || c.Token != "rt-1" || c.Body["status"] != "success" {
		t.Fatalf("complete = %+v", c)
	}
	fake.mu.Lock()
	strict := fake.strictFail
	fake.mu.Unlock()
	if len(strict) > 0 {
		t.Fatalf("complete body rejected by the strict decoder: %v", strict)
	}
	if runs.Load() != 1 {
		t.Fatalf("work ran %d times", runs.Load())
	}
}
