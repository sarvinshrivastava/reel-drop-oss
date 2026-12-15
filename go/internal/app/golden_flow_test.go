package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// Golden flows: stateful multi-request scenarios through the real router. They are
// CHARACTERIZATION goldens recorded from the current Go service (there is no JavaScript reference for them,
// see testdata/golden/README.md): to keep them from being circular, every step carries its own
// WantStatus + Cite, checked separately from the golden, so a re-record cannot silently change a
// status. Goldens: testdata/golden/flows/<id>.json; re-record with
// GOLDEN_UPDATE=flows/F1,... go test -run Golden ./internal/app (refused when CI is set).

const tFlowToken = "IGAAgoldenflow-token-0123456789abcdef"

// tFlowFx is what a step sees: the handler, the data dir and the values earlier steps captured.
type tFlowFx struct {
	h     http.Handler
	dir   string
	vars  map[string]string
	guard *tFlowNetGuard
}

// future: a publish_at inside the scheduling horizon, so nothing reaches processing/startPublish.
func (fx *tFlowFx) future() string { return fmt.Sprint(nowMs() + 2*3_600_000) }

// req builds a request from the (untrusted, direct) peer address; token "" sends no Authorization.
func (fx *tFlowFx) req(method, path, token string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, path, body)
	r.RemoteAddr = tGoldenDirect + ":40000"
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return r
}

type tFlowStep struct {
	Name       string
	Cite       string
	WantStatus int
	HeaderKeys []string // response headers recorded (all others are dropped)
	Req        func(fx *tFlowFx) *http.Request
	// After sees the un-normalised JSON object body (nil when the body is not an object); it captures
	// values for later steps and asserts what the golden alone would not say.
	After func(t *testing.T, fx *tFlowFx, body map[string]any)
}

type tFlow struct {
	ID       string
	Tune     func(c *Config) // flow-specific config (F3 lowers MAX_UPLOAD_BYTES)
	Steps    []tFlowStep
	WantRows int // reel rows in the DB when the flow ends
}

type tFlowStepOut struct {
	Name    string            `json:"name"`
	Status  int               `json:"status"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    any               `json:"body"`
}

type tFlowOut struct {
	Steps []tFlowStepOut `json:"steps"`
}

// ── network guard ─────────────────────────────────────────────────────────

// tFlowNetGuard is the one outbound seam (defaultHTTPClient.Transport: Graph, ntfy, vault, refresh,
// PLR). It counts and refuses; the flow's Cleanup fails on a non-zero count (never t.Errorf from the
// transport: a fire-and-forget goroutine could outlive the subtest).
type tFlowNetGuard struct{ hits atomic.Int64 }

func (g *tFlowNetGuard) RoundTrip(r *http.Request) (*http.Response, error) {
	g.hits.Add(1)
	return nil, errors.New("golden flow: outbound call blocked: " + r.Method + " " + r.URL.Host)
}

// tFlowT is the part of *testing.T the guard needs (a fake stands in for the negative control).
type tFlowT interface {
	Helper()
	Cleanup(func())
	Errorf(format string, args ...any)
}

func tFlowInstallGuard(t tFlowT) *tFlowNetGuard {
	t.Helper()
	g := &tFlowNetGuard{}
	prev := defaultHTTPClient.Transport
	defaultHTTPClient.Transport = g
	t.Cleanup(func() {
		defaultHTTPClient.Transport = prev
		if n := g.hits.Load(); n != 0 {
			t.Errorf("golden flow made %d outbound network call(s); flows must stay offline", n)
		}
	})
	return g
}

// ── environment ───────────────────────────────────────────────────────────

// tGoldenFlowEnv: a fresh environment per flow. acct-a is connected, acct-b is not. The guard and the
// tokenStates snapshot are registered BEFORE tGoldenEnv so their Cleanups run after its background
// drain (Cleanups run last-registered first).
func tGoldenFlowEnv(t *testing.T, tune func(c *Config)) *tFlowFx {
	t.Helper()
	guard := tFlowInstallGuard(t)
	tokenStatesMu.Lock()
	prevTokens := tokenStates
	tokenStates = map[string]*TokenState{}
	tokenStatesMu.Unlock()
	t.Cleanup(func() {
		tokenStatesMu.Lock()
		tokenStates = prevTokens
		tokenStatesMu.Unlock()
	})
	h := tGoldenEnv(t)
	dir := config.DATA_DIR
	tDataWithConfig(t, func(c *Config) {
		c.STORAGE_MIN_FREE_BYTES = 0 // reserveVideoRoom reads the host disk
		c.VAULT_FOLDER = "reel-drop"
		c.IG_ACCOUNTS_CACHE_MS = 3_600_000
		c.MAX_SCHEDULE_HORIZON_HOURS = 24
		if tune != nil {
			tune(c)
		}
	})
	// Fire-and-forget goroutines (safeGo: auditToken's notify) read config: drain them before the
	// config restore above runs (Cleanups run last-registered first).
	t.Cleanup(func() { tPlrDrainBackground(t) })
	tHttpFakeProbe(t, dir, tHttpValidProbe) // CI's test job has no ffprobe
	entries, _, err := parseManifest(tGoldenManifest)
	if err != nil {
		t.Fatalf("parseManifest: %v", err)
	}
	applyToken(tFlowToken, nowMs(), false, contextFor(entries[0]).TokenAccountCtx)
	tPlrResetAuth()
	t.Cleanup(tPlrResetAuth)
	return &tFlowFx{h: h, dir: dir, vars: map[string]string{}, guard: guard}
}

// ── normalisation ─────────────────────────────────────────────────────────

var tFlowHexRe = regexp.MustCompile(`[0-9a-f]{32,}`)

// tFlowNorm applies the normalisation rules: (a) a 32-hex reel id becomes r_<n> by order of first
// appearance, in bodies and recorded headers; (b) a number under a key ending _at or _ms becomes
// "<time>" (null stays null; this also masks non-time _ms numbers such as thumb_offset_ms); (c) the
// value of a token key becomes "<token>"; (d) only the step's named headers are recorded.
type tFlowNorm struct{ ids map[string]int }

func (n *tFlowNorm) id(s string) string {
	return tFlowHexRe.ReplaceAllStringFunc(s, func(m string) string {
		if len(m) != 32 {
			return m
		}
		i, ok := n.ids[m]
		if !ok {
			i = len(n.ids) + 1
			n.ids[m] = i
		}
		return fmt.Sprintf("r_%d", i)
	})
}

func (n *tFlowNorm) value(key string, v any) any {
	switch x := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(x))
		for _, k := range keys {
			out[k] = n.value(k, x[k])
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, e := range x {
			out[i] = n.value(key, e)
		}
		return out
	case float64:
		if strings.HasSuffix(key, "_at") || strings.HasSuffix(key, "_ms") {
			return "<time>"
		}
		return x
	case string:
		if key == "token" {
			return "<token>"
		}
		return n.id(x)
	}
	return v
}

// ── runner ────────────────────────────────────────────────────────────────

func tFlowReelCount(t *testing.T, where string) int {
	t.Helper()
	q, release := dbFor(appCtx)
	defer release()
	var n int
	if err := q.QueryRowContext(appCtx, "SELECT COUNT(*) FROM reels"+where).Scan(&n); err != nil {
		t.Fatalf("count reels: %v", err)
	}
	return n
}

// tFlowVideosEmpty: VIDEOS_DIR holds no file (a missing dir counts as empty).
func tFlowVideosEmpty(t *testing.T) {
	t.Helper()
	entries, err := os.ReadDir(config.VIDEOS_DIR)
	if err != nil && !os.IsNotExist(err) {
		t.Fatalf("read videos dir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("videos dir holds %d file(s), want none (an upload that was refused must leave no file)", len(entries))
	}
}

// tFlowRun runs the steps in order. A step whose status differs from its WantStatus fails the test
// and stops the flow (ok=false): nothing recorded from a flow in that state.
func tFlowRun(t *testing.T, fx *tFlowFx, f tFlow) (tFlowOut, bool) {
	t.Helper()
	norm := &tFlowNorm{ids: map[string]int{}}
	out := tFlowOut{}
	for i, st := range f.Steps {
		rec := httptest.NewRecorder()
		fx.h.ServeHTTP(rec, st.Req(fx))
		res := rec.Result()
		if res.StatusCode != st.WantStatus {
			t.Errorf("step %d %q: status %d, want %d (%s); body %s", i+1, st.Name, res.StatusCode, st.WantStatus, st.Cite, rec.Body.String())
			return out, false
		}
		var parsed any
		raw := rec.Body.Bytes()
		if json.Unmarshal(raw, &parsed) != nil {
			parsed = string(raw)
		}
		if st.After != nil {
			obj, _ := parsed.(map[string]any)
			st.After(t, fx, obj)
		}
		so := tFlowStepOut{Name: st.Name, Status: res.StatusCode}
		if len(st.HeaderKeys) > 0 {
			so.Headers = map[string]string{}
			for _, k := range st.HeaderKeys {
				so.Headers[k] = norm.id(res.Header.Get(k))
			}
		}
		so.Body = norm.value("", parsed)
		out.Steps = append(out.Steps, so)
	}
	return out, true
}

// tFlowEqual: the flow comparator (same marshal-and-compare rule as tGoldenEqual).
func tFlowEqual(want, got tFlowOut) bool {
	wj, werr := json.Marshal(want)
	gj, gerr := json.Marshal(got)
	if werr != nil || gerr != nil {
		return false // an unmarshalable outcome never compares equal
	}
	return string(wj) == string(gj)
}

func tFlowLoad(t *testing.T, id string) tFlowOut {
	t.Helper()
	gb, err := os.ReadFile(filepath.Join("testdata", "golden", filepath.FromSlash(id)+".json"))
	if err != nil {
		t.Fatalf("%s: no golden: %v", id, err)
	}
	var want tFlowOut
	if err := json.Unmarshal(gb, &want); err != nil {
		t.Fatalf("%s: golden is not JSON: %v", id, err)
	}
	return want
}

// ── flows ─────────────────────────────────────────────────────────────────

func tFlowAfterNoFiles(t *testing.T, _ *tFlowFx, _ map[string]any) {
	t.Helper()
	tFlowVideosEmpty(t)
}

func tFlowStrVal(t *testing.T, body map[string]any, key string) string {
	t.Helper()
	s, ok := body[key].(string)
	if !ok || s == "" {
		t.Fatalf("response has no string %q: %v", key, body)
	}
	return s
}

func tGoldenFlowList() []tFlow {
	jsonHdr := func(r *http.Request) *http.Request {
		r.Header.Set("Content-Type", "application/json")
		return r
	}
	statusIs := func(want string) func(t *testing.T, fx *tFlowFx, body map[string]any) {
		return func(t *testing.T, _ *tFlowFx, body map[string]any) {
			t.Helper()
			if body["status"] != want {
				t.Errorf("reel status = %v, want %s", body["status"], want)
			}
		}
	}
	// publishAtIs pins what the normalised golden hides: the stored publish_at equals the requested one.
	publishAtIs := func(t *testing.T, fx *tFlowFx, body map[string]any) {
		t.Helper()
		want, err := strconv.ParseInt(fx.vars["at"], 10, 64)
		if err != nil {
			t.Fatalf("bad requested publish_at %q: %v", fx.vars["at"], err)
		}
		got, ok := body["publish_at"].(float64)
		if !ok || int64(got) != want {
			t.Errorf("publish_at = %v, want %d (the value the request sent)", body["publish_at"], want)
		}
	}
	const (
		cap1MB       = int64(1 << 20)
		serverExtra  = int64(32 << 20)
		scheduleBase = "/api/reels?caption=x&publish_at="
	)
	upload := func(fx *tFlowFx, path string, declared int64, body io.Reader) *http.Request {
		r := fx.req("POST", path, tGoldenMaster, body)
		r.ContentLength = declared
		return r
	}
	zeros := func(n int64) io.Reader { return io.LimitReader(zeroReader{}, n) }

	return []tFlow{
		{
			ID: "F1",
			Steps: []tFlowStep{
				{Name: "create agent", Cite: "agentsapi.go:179", WantStatus: 201,
					Req: func(fx *tFlowFx) *http.Request {
						return jsonHdr(fx.req("POST", "/api/agents", tGoldenMaster, strings.NewReader(`{"label":"golden-f1","scopes":["acct-a"]}`)))
					},
					After: func(t *testing.T, fx *tFlowFx, body map[string]any) {
						fx.vars["old"] = tFlowStrVal(t, body, "token")
						if v, has := body["rotated_at"]; !has || v != nil {
							t.Errorf("rotated_at before rotate = %v (present %v), want null", v, has)
						}
					}},
				{Name: "list with new token", Cite: "server.go:64 (token resolves, no 401)", WantStatus: 200,
					Req: func(fx *tFlowFx) *http.Request { return fx.req("GET", "/api/reels", fx.vars["old"], nil) }},
				{Name: "rotate", Cite: "agentsapi.go:218 rotateAgentAPI", WantStatus: 200,
					Req: func(fx *tFlowFx) *http.Request {
						return fx.req("POST", "/api/agents/golden-f1/rotate", tGoldenMaster, nil)
					},
					After: func(t *testing.T, fx *tFlowFx, body map[string]any) {
						fx.vars["new"] = tFlowStrVal(t, body, "token")
						if fx.vars["new"] == fx.vars["old"] {
							t.Error("rotate returned the same token string")
						}
						if _, ok := body["rotated_at"].(float64); !ok {
							t.Errorf("rotated_at after rotate = %v, want a number", body["rotated_at"])
						}
					}},
				{Name: "list with old token", Cite: "server.go:64", WantStatus: 401,
					Req: func(fx *tFlowFx) *http.Request { return fx.req("GET", "/api/reels", fx.vars["old"], nil) }},
				{Name: "list with rotated token", Cite: "server.go:64 (token resolves, no 401)", WantStatus: 200,
					Req: func(fx *tFlowFx) *http.Request { return fx.req("GET", "/api/reels", fx.vars["new"], nil) }},
			},
		},
		{
			ID: "F2",
			Steps: []tFlowStep{
				{Name: "no body", Cite: "server.go:1187 noVideoBody", WantStatus: 400,
					Req: func(fx *tFlowFx) *http.Request { return fx.req("POST", "/api/reels?caption=x", tGoldenMaster, nil) }},
				{Name: "publish_at without offset", Cite: "server.go:99 parsePublishAt no_offset", WantStatus: 422,
					Req: func(fx *tFlowFx) *http.Request {
						return fx.req("POST", "/api/reels?caption=x&publish_at=2026-09-26T18:30:00", tGoldenMaster, nil)
					}},
				{Name: "publish_at epoch seconds", Cite: "server.go:95 parsePublishAt unparseable", WantStatus: 400,
					Req: func(fx *tFlowFx) *http.Request {
						return fx.req("POST", "/api/reels?caption=x&publish_at=1790000000", tGoldenMaster, nil)
					}},
				{Name: "list is empty", Cite: "server.go:374 handleListReels", WantStatus: 200,
					Req: func(fx *tFlowFx) *http.Request { return fx.req("GET", "/api/reels", tGoldenMaster, nil) }},
			},
		},
		{
			ID:   "F3",
			Tune: func(c *Config) { c.MAX_UPLOAD_BYTES = cap1MB },
			Steps: []tFlowStep{
				{Name: "declared length over the cap", Cite: "server.go:961-963 JSON 413, no body read", WantStatus: 413, After: tFlowAfterNoFiles,
					Req: func(fx *tFlowFx) *http.Request {
						return upload(fx, scheduleBase+fx.future(), cap1MB+1, strings.NewReader("x"))
					}},
				{Name: "chunked body over the cap", Cite: "server.go:1018-1020 streamed JSON 413", WantStatus: 413, After: tFlowAfterNoFiles,
					Req: func(fx *tFlowFx) *http.Request {
						return upload(fx, scheduleBase+fx.future(), -1, zeros(cap1MB+1))
					}},
				{Name: "declared length over cap + 32MB", Cite: "server.go:956-959 bare 413", WantStatus: 413, After: tFlowAfterNoFiles,
					Req: func(fx *tFlowFx) *http.Request {
						return upload(fx, scheduleBase+fx.future(), cap1MB+serverExtra+1, strings.NewReader("x"))
					}},
				{Name: "chunked body over cap + 32MB", Cite: "server.go:996-998 bare 413", WantStatus: 413, After: tFlowAfterNoFiles,
					Req: func(fx *tFlowFx) *http.Request {
						return upload(fx, scheduleBase+fx.future(), -1, zeros(cap1MB+serverExtra+2))
					}},
			},
		},
		{
			ID: "F4",
			Steps: []tFlowStep{
				{Name: "upload to a disconnected account", Cite: "accounts.go:676-680 disconnectedBody", WantStatus: 503,
					Req: func(fx *tFlowFx) *http.Request {
						return fx.req("POST", "/api/reels?account=acct-b&caption=x&publish_at="+fx.future(), tGoldenMaster, strings.NewReader("x"))
					},
					After: func(t *testing.T, _ *tFlowFx, body map[string]any) {
						b, _ := json.Marshal(body)
						for _, want := range []string{"acct-b", "reel-drop/REEL_DROP_IG_ACCESS_TOKEN_ACCT_B"} {
							if !strings.Contains(string(b), want) {
								t.Errorf("503 body does not name %q: %s", want, b)
							}
						}
						tFlowVideosEmpty(t)
					}},
			},
		},
		{
			ID:       "F5",
			WantRows: 1,
			Steps: []tFlowStep{
				{Name: "schedule", Cite: "server.go:1182 202 + location", WantStatus: 202, HeaderKeys: []string{"location"},
					Req: func(fx *tFlowFx) *http.Request {
						fx.vars["at"] = fx.future()
						return upload(fx, scheduleBase+fx.vars["at"], 14, strings.NewReader("fake-mp4-bytes"))
					},
					After: func(t *testing.T, fx *tFlowFx, body map[string]any) {
						fx.vars["id"] = tFlowStrVal(t, body, "id")
						statusIs("scheduled")(t, fx, body)
						publishAtIs(t, fx, body)
					}},
				{Name: "get shows scheduled", Cite: "server.go:2237 GET /api/reels/:id", WantStatus: 200,
					After: func(t *testing.T, fx *tFlowFx, body map[string]any) {
						statusIs("scheduled")(t, fx, body)
						publishAtIs(t, fx, body)
					},
					Req: func(fx *tFlowFx) *http.Request { return fx.req("GET", "/api/reels/"+fx.vars["id"], tGoldenMaster, nil) }},
				{Name: "delete", Cite: "server.go:1719 handleDeleteReel", WantStatus: 200, After: statusIs("deleted"),
					Req: func(fx *tFlowFx) *http.Request {
						return fx.req("DELETE", "/api/reels/"+fx.vars["id"], tGoldenMaster, nil)
					}},
				{Name: "get shows deleted", Cite: "server.go:2237 GET /api/reels/:id", WantStatus: 200, After: statusIs("deleted"),
					Req: func(fx *tFlowFx) *http.Request { return fx.req("GET", "/api/reels/"+fx.vars["id"], tGoldenMaster, nil) }},
				{Name: "second delete", Cite: "server.go:1719 handleDeleteReel (a repeat is local only)", WantStatus: 200, After: statusIs("deleted"),
					Req: func(fx *tFlowFx) *http.Request {
						return fx.req("DELETE", "/api/reels/"+fx.vars["id"], tGoldenMaster, nil)
					}},
			},
		},
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// tGoldenFlowIDs: the golden ids (flows/<id>) of every flow.
func tGoldenFlowIDs() []string {
	var ids []string
	for _, f := range tGoldenFlowList() {
		ids = append(ids, "flows/"+f.ID)
	}
	return ids
}

func TestGoldenFlows(t *testing.T) {
	update := tGoldenUpdateSet(t)
	for _, f := range tGoldenFlowList() {
		t.Run(f.ID, func(t *testing.T) {
			fx := tGoldenFlowEnv(t, f.Tune)
			got, ok := tFlowRun(t, fx, f)
			if ok {
				if n := tFlowReelCount(t, ""); n != f.WantRows {
					t.Errorf("reel rows = %d, want %d", n, f.WantRows)
				}
				if n := tFlowReelCount(t, " WHERE status IN ('processing','queued')"); n != 0 {
					t.Errorf("%d reel(s) processing/queued at the end of the flow, want none", n)
				}
				if n := fx.guard.hits.Load(); n != 0 {
					t.Errorf("%d outbound network call(s) attempted", n)
				}
			}
			id := "flows/" + f.ID
			if update[id] {
				// Never record a flow that failed any of its own checks.
				if ok && !t.Failed() {
					tGoldenWrite(t, id, got)
				}
				return
			}
			if !ok {
				return
			}
			want := tFlowLoad(t, id)
			if !tFlowEqual(want, got) {
				wj, _ := json.Marshal(want)
				gj, _ := json.Marshal(got)
				t.Errorf("flow golden mismatch\n  golden: %s\n  got:    %s\n  (changed on purpose? GOLDEN_UPDATE=%s go test -run Golden ./internal/app, then review the diff)", wj, gj, id)
			}
		})
	}
}

// TestGoldenFlowsEveryFileHasFlow: no stale flow golden and no flow without one.
func TestGoldenFlowsEveryFileHasFlow(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "golden", "flows", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, f := range files {
		have[strings.TrimSuffix(filepath.Base(f), ".json")] = true
	}
	for _, f := range tGoldenFlowList() {
		if !have[f.ID] {
			t.Errorf("flow %s has no golden", f.ID)
		}
		delete(have, f.ID)
	}
	for id := range have {
		t.Errorf("flow golden %s has no flow", id)
	}
}

// TestGoldenFlowNegativeControl: the flow comparator fails on a golden whose one step status is
// flipped, a changed body, and a dropped step; and the normaliser pins what it must.
func TestGoldenFlowNegativeControl(t *testing.T) {
	want := tFlowLoad(t, "flows/F1")
	same := tFlowLoad(t, "flows/F1")
	if !tFlowEqual(want, same) {
		t.Fatal("identical flows must compare equal")
	}
	if len(want.Steps) < 4 {
		t.Fatalf("F1 golden has %d steps, want 5", len(want.Steps))
	}
	flipped := tFlowLoad(t, "flows/F1")
	flipped.Steps[3].Status = 200
	if tFlowEqual(want, flipped) {
		t.Error("a flipped step status must fail the comparison")
	}
	changed := tFlowLoad(t, "flows/F1")
	changed.Steps[2].Body = map[string]any{}
	if tFlowEqual(want, changed) {
		t.Error("a changed body must fail the comparison")
	}
	short := tFlowLoad(t, "flows/F1")
	short.Steps = short.Steps[:len(short.Steps)-1]
	if tFlowEqual(want, short) {
		t.Error("a dropped step must fail the comparison")
	}

	n := &tFlowNorm{ids: map[string]int{}}
	idA, idB := strings.Repeat("a", 32), strings.Repeat("b", 32)
	got := n.value("", map[string]any{
		"id": idA, "poll": "/api/reels/" + idA, "other": idB, "token": "secret", "created_at": float64(5),
		"updated_at": nil, "thumb_offset_ms": float64(1500), "size_bytes": float64(14), "sha": strings.Repeat("c", 64),
	}).(map[string]any)
	if got["id"] != "r_1" || got["poll"] != "/api/reels/r_1" || got["other"] != "r_2" {
		t.Errorf("reel ids not numbered by first appearance: %v", got)
	}
	if got["token"] != "<token>" || got["created_at"] != "<time>" || got["updated_at"] != nil || got["thumb_offset_ms"] != "<time>" {
		t.Errorf("token/time rules broken: %v", got)
	}
	if got["size_bytes"] != float64(14) || got["sha"] != strings.Repeat("c", 64) {
		t.Errorf("a non-time number or a longer hex run must stay: %v", got)
	}
}

type tFlowFakeT struct {
	cleanups []func()
	errs     []string
}

func (f *tFlowFakeT) Helper()          {}
func (f *tFlowFakeT) Cleanup(c func()) { f.cleanups = append(f.cleanups, c) }
func (f *tFlowFakeT) Errorf(format string, args ...any) {
	f.errs = append(f.errs, fmt.Sprintf(format, args...))
}
func (f *tFlowFakeT) finish() {
	for i := len(f.cleanups) - 1; i >= 0; i-- {
		f.cleanups[i]()
	}
}

// TestGoldenFlowNetworkGuardControl: a flow whose fake transport receives a request fails through the
// Cleanup counter, and the seam is put back.
func TestGoldenFlowNetworkGuardControl(t *testing.T) {
	prev := defaultHTTPClient.Transport
	t.Cleanup(func() { defaultHTTPClient.Transport = prev })

	quiet := &tFlowFakeT{}
	tFlowInstallGuard(quiet)
	quiet.finish()
	if len(quiet.errs) != 0 {
		t.Errorf("a flow with no outbound call must pass the guard: %v", quiet.errs)
	}
	if defaultHTTPClient.Transport != prev {
		t.Fatal("guard did not restore the transport")
	}

	loud := &tFlowFakeT{}
	g := tFlowInstallGuard(loud)
	resp, err := defaultHTTPClient.Get("http://golden-flow-control.invalid/x")
	if err == nil {
		_ = resp.Body.Close()
		t.Error("the guard must refuse the request")
	}
	loud.finish()
	if g.hits.Load() != 1 {
		t.Errorf("guard hits = %d, want 1", g.hits.Load())
	}
	if len(loud.errs) != 1 || !strings.Contains(loud.errs[0], "outbound network call") {
		t.Errorf("the Cleanup must fail the flow on a hit: %v", loud.errs)
	}
	if defaultHTTPClient.Transport != prev {
		t.Fatal("guard did not restore the transport")
	}
}
