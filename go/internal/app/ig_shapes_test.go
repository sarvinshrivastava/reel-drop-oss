package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"testing"
)

// tIgExecIns runs SQL on insights.db (test seeding).
func tIgExecIns(t *testing.T, sqlText string, args ...any) {
	t.Helper()
	var err error
	if !igWithDb(func(db dbQuerier, _ string) { _, err = db.ExecContext(appCtx, sqlText, args...) }) {
		t.Fatal("insights db closed")
	}
	if err != nil {
		t.Fatalf("exec %q: %v", sqlText, err)
	}
}

// tIgGet calls the insights API as master and decodes the JSON body.
func tIgGet(t *testing.T, path string) (int, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	w := httptest.NewRecorder()
	handleInsightsAPI(w, r, r.URL.Path, "master")
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("%s: body not JSON: %v (%s)", path, err, w.Body.String())
	}
	return w.Code, body
}

func tIgKeys(t *testing.T, v any, what string) []string {
	t.Helper()
	m, ok := v.(map[string]any)
	if !ok {
		t.Fatalf("%s: want an object, got %T (%v)", what, v, v)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func tIgEqualKeys(t *testing.T, got []string, want []string, what string) {
	t.Helper()
	w := append([]string(nil), want...)
	sort.Strings(w)
	if len(got) != len(w) {
		t.Fatalf("%s keys = %v, want %v", what, got, w)
	}
	for i := range w {
		if got[i] != w[i] {
			t.Fatalf("%s keys = %v, want %v", what, got, w)
		}
	}
}

func tIgArray(t *testing.T, v any, what string) []any {
	t.Helper()
	a, ok := v.([]any)
	if !ok {
		t.Fatalf("%s: want a JSON array (TS never returns null for a list), got %T (%v)", what, v, v)
	}
	return a
}

func tIgSeedInsights(t *testing.T) {
	t.Helper()
	tIgExecIns(t, "INSERT INTO accounts (id, label, ig_user_id, slug, created_at) VALUES (1, 'acct', '111', 'acct', 1)")
	tIgExecIns(t, "INSERT INTO media (id, account_id, edge_media_id, timestamp, first_seen_at) VALUES (10, 1, 'm10', 2000, 1)")
	tIgExecIns(t, "INSERT INTO media (id, account_id, edge_media_id, timestamp, first_seen_at) VALUES (11, 1, 'm11', 1000, 1)")
	tIgExecIns(t, "INSERT INTO snapshots (media_id, captured_at, views, likes) VALUES (10, 100, 900, 40)")
	tIgExecIns(t, "INSERT INTO snapshots (media_id, captured_at, views, likes) VALUES (10, 200, NULL, 50)")
}

// Golden shapes for the insights API, recorded from the original service. Each
// field states its contract; nothing here is unverified.
var (
	// The media list projection.
	tIgMediaListKeys = []string{"id", "account_id", "edge_media_id", "permalink", "media_product_type", "media_type",
		"timestamp", "caption", "first_seen_at", "last_polled_at", "latest", "recent_views"}
	// `{ ...metricsFromRow(r, "s_"), captured_at }`; metric columns are igMetricColumns.
	tIgLatestKeys = append(append([]string{}, igMetricColumns...), "captured_at")
	// `list.push({ captured_at, value })`.
	tIgViewsPointKeys = []string{"captured_at", "value"}
	// `SELECT * FROM snapshots` with the snapshots table schema.
	tIgSnapshotKeys = append([]string{"snapshot_id", "media_id", "captured_at"}, igMetricColumns...)
)

// X14: the insights API answers the original shapes (snake_case, flat snapshot rows,
// latest with captured_at, [] for empty lists).
func TestInsightsShapes(t *testing.T) {
	newTestDB(t)
	tIgSeedInsights(t)

	code, body := tIgGet(t, "/api/media")
	if code != 200 {
		t.Fatalf("/api/media %d", code)
	}
	media := tIgArray(t, body["media"], "media")
	if len(media) != 2 {
		t.Fatalf("media len %d", len(media))
	}
	first := media[0].(map[string]any)
	tIgEqualKeys(t, tIgKeys(t, first, "media[0]"), tIgMediaListKeys, "media[0]")
	latest := first["latest"]
	tIgEqualKeys(t, tIgKeys(t, latest, "latest"), tIgLatestKeys, "latest")
	lm := latest.(map[string]any)
	if lm["views"] != nil { // latest.views null (newest row)
		t.Fatalf("latest.views = %v, want null", lm["views"])
	}
	if lm["likes"] != float64(50) { // latest.likes is the newest row's value
		t.Fatalf("latest.likes = %v, want 50", lm["likes"])
	}
	if lm["captured_at"] != float64(200) {
		t.Fatalf("latest.captured_at = %v, want 200", lm["captured_at"])
	}
	rv := tIgArray(t, first["recent_views"], "recent_views")
	if len(rv) != 2 { // two recent views
		t.Fatalf("recent_views len %d, want 2", len(rv))
	}
	tIgEqualKeys(t, tIgKeys(t, rv[0], "recent_views[0]"), tIgViewsPointKeys, "recent_views[0]")
	second := media[1].(map[string]any)
	if second["latest"] != nil { // null when no snapshot
		t.Fatalf("media without snapshots: latest = %v, want null", second["latest"])
	}
	if got := tIgArray(t, second["recent_views"], "recent_views (none)"); len(got) != 0 { // `?? []`
		t.Fatalf("recent_views = %v, want []", got)
	}

	code, body = tIgGet(t, "/api/media/10")
	if code != 200 {
		t.Fatalf("/api/media/10 %d", code)
	}
	snaps := tIgArray(t, body["snapshots"], "snapshots")
	if len(snaps) != 2 { // two snapshots
		t.Fatalf("snapshots len %d", len(snaps))
	}
	tIgEqualKeys(t, tIgKeys(t, snaps[0], "snapshots[0]"), tIgSnapshotKeys, "snapshots[0]")

	code, body = tIgGet(t, "/api/media/11")
	if code != 200 {
		t.Fatalf("/api/media/11 %d", code)
	}
	if got := tIgArray(t, body["snapshots"], "snapshots (none)"); len(got) != 0 {
		t.Fatalf("snapshots = %v, want []", got)
	}
}

// X14: every list in the insights API is [] when empty, never null
// (series and sweeps).
func TestNilSlicesAreArrays(t *testing.T) {
	newTestDB(t)
	tIgSeedInsights(t)
	cases := []struct{ path, key string }{
		{"/api/series/11?metric=views", "series"},
		{"/api/account/1/series", "series"},
		{"/api/sweeps", "sweeps"},
		{"/api/media?account_id=999", "media"},
		{"/api/accounts", "accounts"},
	}
	for _, c := range cases {
		code, body := tIgGet(t, c.path)
		if code != 200 {
			t.Fatalf("%s: %d %v", c.path, code, body)
		}
		if got := tIgArray(t, body[c.key], c.path+" "+c.key); len(got) != 0 && c.key != "accounts" {
			t.Fatalf("%s: %s = %v, want []", c.path, c.key, got)
		}
	}
	_, stats := tIgGet(t, "/api/stats")
	tIgArray(t, stats["per_account"], "stats per_account")
}

// X14: an agent row lists scopes_missing as [] when every scope is live
// (toRow filters into an array).
func TestAgentRowScopesMissingArray(t *testing.T) {
	row := agentRow(&AgentInfo{Label: "a", Scopes: map[string]bool{"x": true}}, map[string]bool{"x": true})
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	tIgArray(t, m["scopes_missing"], "scopes_missing")
	tIgArray(t, m["scopes"], "scopes")
}

func jsonMarshalForTest(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}
