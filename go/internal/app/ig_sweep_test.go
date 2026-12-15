package app

import (
	"bytes"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

const tIgSecret = "IGAAtestsecrettokenvalue0123456789abcdef"

// tIgRoute answers one fake Graph request; returning (nil, err) simulates a
// transport failure (connection reset), whose Go error text carries the URL.
type tIgRoute func(r *http.Request) (*http.Response, error)

type tIgFakeTransport struct{ route tIgRoute }

func (f tIgFakeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f.route(r) }

func tIgJSON(status int, body string, hdr map[string]string) *http.Response {
	h := http.Header{"Content-Type": {"application/json"}}
	for k, v := range hdr {
		h.Set(k, v)
	}
	return &http.Response{StatusCode: status, Header: h, Body: io.NopCloser(bytes.NewBufferString(body))}
}

// tIgGraph installs a fake Graph on the shared client. paths maps a path
// suffix (after the API version) to its answer; anything else is a 404 error.
func tIgGraph(t *testing.T, paths map[string]tIgRoute) {
	t.Helper()
	old := defaultHTTPClient.Transport
	defaultHTTPClient.Transport = tIgFakeTransport{route: func(r *http.Request) (*http.Response, error) {
		p := r.URL.Path
		if i := strings.Index(p, "/v"); i >= 0 {
			if j := strings.Index(p[i+1:], "/"); j >= 0 {
				p = p[i+1+j:]
			}
		}
		if h, ok := paths[p]; ok {
			return h(r)
		}
		return tIgJSON(404, `{"error":{"message":"unknown path `+p+`","code":100}}`, nil), nil
	}}
	t.Cleanup(func() { defaultHTTPClient.Transport = old })
}

func tIgOK(body string) tIgRoute {
	return func(*http.Request) (*http.Response, error) { return tIgJSON(200, body, nil), nil }
}

func tIgReset() tIgRoute {
	return func(*http.Request) (*http.Response, error) { return nil, errors.New("read: connection reset by peer") }
}

var tIgHealthyGraph = map[string]tIgRoute{
	"/111":          tIgOK(`{"id":"111","username":"acct_u","followers_count":10,"follows_count":2,"media_count":1}`),
	"/111/insights": tIgOK(`{"data":[{"name":"views","total_value":{"value":5}},{"name":"reach","total_value":{"value":4}},{"name":"accounts_engaged","total_value":{"value":3}}]}`),
	"/111/media":    tIgOK(`{"data":[{"id":"m1","media_product_type":"FEED","media_type":"IMAGE","timestamp":"2026-10-01T00:00:00+0000","like_count":3,"comments_count":1}]}`),
}

func tIgMerge(base map[string]tIgRoute, over map[string]tIgRoute) map[string]tIgRoute {
	out := map[string]tIgRoute{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		out[k] = v
	}
	return out
}

// tIgAccount seeds an insights account row and gives its holder a token.
func tIgAccount(t *testing.T, id int64, slug, igUserID string) (*IgAccount, *IgAccountContext) {
	t.Helper()
	tIgExecIns(t, "INSERT INTO accounts (id, label, ig_user_id, slug, created_at) VALUES (?, ?, ?, ?, 1)", id, slug, igUserID, slug)
	ctx := &IgAccountContext{
		TokenAccountCtx: TokenAccountCtx{Key: slug, TokenKey: "IG_TOKEN_" + strings.ToUpper(slug), Login: LoginInstagram, IgUserID: igUserID},
		Slug:            slug, Label: slug,
	}
	applyToken(tIgSecret, nowMs(), false, ctx.TokenAccountCtx)
	acc := igGetAccount(id)
	if acc == nil {
		t.Fatal("account not seeded")
	}
	return acc, ctx
}

func tIgSweepRows(t *testing.T, accountID int64) []IgSweepRow {
	t.Helper()
	return igListSweeps(500, &accountID)
}

// X2: a transport failure's Go error text carries the request URL with
// access_token; no sweep note may store it (these errors carry no URL).
func TestSweepNoteHasNoToken(t *testing.T) {
	for _, failing := range []string{"/111", "/111/insights", "/111/media"} {
		newTestDB(t)
		tIgGraph(t, tIgMerge(tIgHealthyGraph, map[string]tIgRoute{failing: tIgReset()}))
		acc, ctx := tIgAccount(t, 1, "acct", "111")
		igSweepAccountSafe(acc, nowMs(), true, ctx)
		rows := tIgSweepRows(t, 1)
		if len(rows) == 0 {
			t.Fatalf("%s: no sweep row", failing)
		}
		for _, r := range rows {
			if r.Note != nil && strings.Contains(*r.Note, tIgSecret) {
				t.Fatalf("%s: sweeps.note leaks the access token: %s", failing, *r.Note)
			}
		}
		code, body := tIgGet(t, "/api/sweeps")
		if code != 200 {
			t.Fatalf("/api/sweeps %d", code)
		}
		b, _ := jsonMarshalForTest(body)
		if strings.Contains(b, tIgSecret) {
			t.Fatalf("%s: /api/insights/sweeps leaks the token", failing)
		}
		_, accs := tIgGet(t, "/api/accounts")
		if b, _ := jsonMarshalForTest(accs); strings.Contains(b, tIgSecret) {
			t.Fatalf("%s: /api/insights/accounts leaks the token", failing)
		}
	}
}

// X18: an insights DB write failure fails that account's sweep as an error
// row (a panic → sweepAccountSafe records `unexpected error: …`), never a
// silent "ok" with a lost media row.
func TestIgdbWriteErrorMarksSweepError(t *testing.T) {
	newTestDB(t)
	tIgGraph(t, tIgHealthyGraph)
	acc, ctx := tIgAccount(t, 1, "acct", "111")
	tIgExecIns(t, "CREATE TRIGGER tig_block BEFORE INSERT ON media BEGIN SELECT RAISE(ABORT, 'disk I/O error (test)'); END")
	out := igSweepAccountSafe(acc, nowMs(), true, ctx)
	if out.Status != "error" {
		t.Fatalf("sweep status %q, want error", out.Status)
	}
	rows := tIgSweepRows(t, 1)
	if len(rows) == 0 || rows[0].Status != "error" || rows[0].Note == nil || !strings.HasPrefix(*rows[0].Note, "unexpected error: ") {
		t.Fatalf("want an error sweep row `unexpected error: …`, got %+v", rows)
	}
}

// R23: a panic while sweeping one account is recorded as that account's error
// row and does not abort the tick for the others.
func TestSweepAccountPanicIsolated(t *testing.T) {
	newTestDB(t)
	tIgGraph(t, tIgMerge(tIgHealthyGraph, map[string]tIgRoute{
		"/111/media": func(*http.Request) (*http.Response, error) { panic("boom in transport") },
	}))
	acc, ctx := tIgAccount(t, 1, "acct", "111")
	var out igSweepOutcome
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("panic escaped the per-account sweep: %v", r)
			}
		}()
		out = igSweepAccountSafe(acc, nowMs(), true, ctx)
	}()
	if out.Status != "error" {
		t.Fatalf("status %q, want error", out.Status)
	}
	rows := tIgSweepRows(t, 1)
	if len(rows) == 0 || rows[0].Note == nil || !strings.Contains(*rows[0].Note, "unexpected error") {
		t.Fatalf("want an `unexpected error` row, got %+v", rows)
	}
}

// R9: http_calls counts successful Graph calls only (incremented after the
// call succeeds): a failing first call records 0.
func TestSweepHttpCallsCountsSuccesses(t *testing.T) {
	newTestDB(t)
	tIgGraph(t, tIgMerge(tIgHealthyGraph, map[string]tIgRoute{
		"/111": tIgOK(`{"error":{"message":"server busy","code":2}}`),
	}))
	acc, ctx := tIgAccount(t, 1, "acct", "111")
	igSweepAccountSafe(acc, nowMs(), true, ctx)
	rows := tIgSweepRows(t, 1)
	if len(rows) == 0 || rows[0].HTTPCalls == nil || *rows[0].HTTPCalls != 0 {
		t.Fatalf("http_calls after a failed first call = %v, want 0", rows)
	}
	newTestDB(t)
	tIgGraph(t, tIgHealthyGraph)
	acc, ctx = tIgAccount(t, 1, "acct", "111")
	igSweepAccountSafe(acc, nowMs(), true, ctx)
	rows = tIgSweepRows(t, 1)
	// probe node + probe insights + one media page = 3 successful calls.
	if len(rows) == 0 || rows[0].Status != "ok" || rows[0].HTTPCalls == nil || *rows[0].HTTPCalls != 3 {
		t.Fatalf("healthy sweep row = %+v, want ok with http_calls 3", rows)
	}
}

// Critical path: BUC 80002 pauses THIS account only; ticks inside the pause
// record a backoff row with zero HTTP calls; another account keeps sweeping.
func TestSweepBucBackoffPerAccount(t *testing.T) {
	newTestDB(t)
	calls := 0
	tIgGraph(t, tIgMerge(tIgHealthyGraph, map[string]tIgRoute{
		"/111/media": func(*http.Request) (*http.Response, error) {
			calls++
			return tIgJSON(400, `{"error":{"message":"rate limited","code":80002}}`,
				map[string]string{"X-Business-Use-Case-Usage": `{"111":[{"type":"instagram","call_count":100,"estimated_time_to_regain_access":7}]}`}), nil
		},
		"/222":          tIgOK(`{"id":"222","username":"b","followers_count":1,"follows_count":1,"media_count":0}`),
		"/222/insights": tIgOK(`{"data":[]}`),
		"/222/media":    tIgOK(`{"data":[]}`),
	}))
	a1, c1 := tIgAccount(t, 1, "acct", "111")
	a2, c2 := tIgAccount(t, 2, "other", "222")
	now := nowMs()
	out := igSweepAccountSafe(a1, now, true, c1)
	if out.Status != "backoff" {
		t.Fatalf("status %q, want backoff", out.Status)
	}
	until := igNumMeta(igMetaBackoffUntil(1))
	if until == nil || *until < now+7*60_000 {
		t.Fatalf("backoff_until %v, want ≥ now + 7 min", until)
	}
	before := calls
	out = igSweepAccountSafe(a1, now+60_000, false, c1)
	if out.Status != "backoff" || calls != before {
		t.Fatalf("inside the pause: status %q, media calls %d→%d; want backoff and no call", out.Status, before, calls)
	}
	rows := tIgSweepRows(t, 1)
	if rows[0].HTTPCalls == nil || *rows[0].HTTPCalls != 0 {
		t.Fatalf("pause tick row http_calls %v, want 0", rows[0].HTTPCalls)
	}
	if out := igSweepAccountSafe(a2, now+60_000, true, c2); out.Status != "ok" {
		t.Fatalf("other account status %q, want ok (pause is per account)", out.Status)
	}
}

// R8: non-numeric runtime meta reads as null (igNumMeta), not 0.
func TestRuntimeStateNullOnGarbage(t *testing.T) {
	newTestDB(t)
	igSetMeta(igMetaBootProbeAt(5), "not-a-number")
	igSetMeta(igMetaBackoffUntil(5), "x")
	st := igAccountRuntimeState(5, nowMs())
	if st.BootProbeAtMs != nil || st.BackoffUntilMs != nil {
		t.Fatalf("garbage meta → %v / %v, want null / null", st.BootProbeAtMs, st.BackoffUntilMs)
	}
	igSetMeta(igMetaBootProbeAt(5), "1700000000000")
	if st := igAccountRuntimeState(5, nowMs()); st.BootProbeAtMs == nil || *st.BootProbeAtMs != 1700000000000 {
		t.Fatalf("numeric meta → %v", st.BootProbeAtMs)
	}
}

// R10: fractional Graph numbers are rounded, not truncated, before the
// INTEGER columns (the value is stored as given; Graph sends integers).
func TestAccountSeriesRounding(t *testing.T) {
	f := 12.6
	if got := toI64Ptr(&f); got == nil || *got != 13 {
		t.Fatalf("toI64Ptr(12.6) = %v, want 13", got)
	}
	g := -2.5
	if got := toI64Ptr(&g); got == nil || *got != -3 {
		t.Fatalf("toI64Ptr(-2.5) = %v, want -3 (half away from zero)", got)
	}
}
