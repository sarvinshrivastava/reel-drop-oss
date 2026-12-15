package app

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// Golden HTTP suite: a port of the parity D1 black-box scenarios (24 ids). Each
// request goes through the real router (startServer().Handler) from a chosen
// peer address and the normalised outcome must equal the committed golden in
// testdata/golden/ (recorded from the previous implementation at cutover). Cite fields name file:line in the original implementation.
// The scenario WantStatus is the cited outcome and is checked independently.
//
// The S1-* pages are compared by headers and a sha256 of the body bytes (as served by this Go
// service, after the R32 strip): any byte change in an embedded page fails. When a page changes on
// purpose, re-record it with GOLDEN_UPDATE=<ids> go test -run Golden ./internal/app (ids: S1-root,
// S1-console, S1-insights, S1-appjs, flows/F1 ...; refused when CI is set), review the diff and commit
// it on its own; never change routing code to satisfy a golden.

const (
	tGoldenMaster = "parity-master-token-0123456789abcdef"
	tGoldenPlr    = "parity-plr-callback-token-0123456789abcdef"
	// tGoldenDirect is an untrusted peer (a direct caller);
	// tGoldenProxy is the only TRUSTED_PROXY_IPS peer (the reverse proxy).
	tGoldenDirect = "172.30.99.5"
	tGoldenProxy  = "172.30.99.10"
)

// tGoldenManifest is the vault manifest of the parity run: two accounts, acct-a default.
const tGoldenManifest = `[{"slug":"acct-a","label":"Account A","tokenKey":"REEL_DROP_IG_ACCESS_TOKEN_ACCT_A","login":"instagram","igUserId":"17840000000000001","default":true},` +
	`{"slug":"acct-b","label":"Account B","tokenKey":"REEL_DROP_IG_ACCESS_TOKEN_ACCT_B","login":"facebook","igUserId":"17840000000000002"}]`

const tGoldenCSP = "content-security-policy"

type tGoldenScenario struct {
	ID         string
	Cite       string
	Via        string
	Method     string
	Path       string
	Headers    map[string]string
	Auth       string // "", "master", "bad", "plr"
	WantStatus int
	HeaderKeys []string // response headers that must match the golden exactly
}

func tGoldenScenarioList() []tGoldenScenario {
	plr := func(id, cite, via, method, job string, hdr map[string]string, auth string, want int) tGoldenScenario {
		return tGoldenScenario{ID: id, Cite: cite, Via: via, Method: method, Path: "/internal/plr/" + job, Headers: hdr, Auth: auth, WantStatus: want}
	}
	run := map[string]string{"X-PLR-Run-Id": "parity-run-1"}
	return []tGoldenScenario{
		{ID: "A1-no-token", Cite: "server.ts:181", Via: "direct", Method: "GET", Path: "/api/reels", WantStatus: 401},
		{ID: "A1-bad-token", Cite: "server.ts:181", Via: "direct", Method: "GET", Path: "/api/reels", Auth: "bad", WantStatus: 401},
		{ID: "A1-bad-token-proxy", Cite: "server.ts:181 via trusted proxy", Via: "proxy", Method: "GET", Path: "/api/reels", Auth: "bad", WantStatus: 401},
		{ID: "A4-master-agents", Cite: "server.ts:1771", Via: "direct", Method: "GET", Path: "/api/agents", Auth: "master", WantStatus: 200},
		{ID: "S1-root", Cite: "server.ts:1575", Via: "direct", Method: "GET", Path: "/", WantStatus: 200, HeaderKeys: []string{tGoldenCSP, "x-frame-options", "x-content-type-options", "referrer-policy", "content-type"}},
		{ID: "S1-console", Cite: "server.ts:1600", Via: "direct", Method: "GET", Path: "/console/", WantStatus: 200, HeaderKeys: []string{tGoldenCSP, "x-frame-options"}},
		{ID: "S1-insights", Cite: "server.ts:1589", Via: "direct", Method: "GET", Path: "/insights/", WantStatus: 200, HeaderKeys: []string{tGoldenCSP, "x-frame-options"}},
		{ID: "S1-appjs", Cite: "server.ts:1575-1583", Via: "direct", Method: "GET", Path: "/app.js", WantStatus: 200, HeaderKeys: []string{"content-type"}},
		{ID: "S2-console-301", Cite: "server.ts:1597", Via: "direct", Method: "GET", Path: "/console", WantStatus: 301, HeaderKeys: []string{"location"}},
		{ID: "S2-insights-301", Cite: "server.ts:1586", Via: "direct", Method: "GET", Path: "/insights", WantStatus: 301, HeaderKeys: []string{"location"}},
		{ID: "S3-unknown-404", Cite: "server.ts:1849", Via: "direct", Method: "GET", Path: "/nope", WantStatus: 404},
		{ID: "V6-traversal", Cite: "server.ts:35 stored-name regex", Via: "direct", Method: "GET", Path: "/v/..%2f..%2fetc%2fpasswd", WantStatus: 404},
		{ID: "V6-missing", Cite: "server.ts:518", Via: "direct", Method: "GET", Path: "/v/0123456789abcdef0123456789abcdef.mp4", WantStatus: 404},
		{ID: "H1-healthz", Cite: "server.ts:1533", Via: "direct", Method: "GET", Path: "/healthz", WantStatus: 200},
		{ID: "H2-sched", Cite: "server.ts:1544", Via: "direct", Method: "GET", Path: "/healthz/sched", WantStatus: 200},
		plr("P1-unknown-job", "plr.ts:91", "direct", "POST", "nope", run, "plr", 404),
		plr("P1-forward-header", "plr.ts:95-99", "direct", "POST", "publish-tick", map[string]string{"X-PLR-Run-Id": "r", "X-Forwarded-For": "1.2.3.4"}, "plr", 404),
		plr("P1-gateway-peer", "plr.ts:96 isTrustedProxyPeer", "proxy", "POST", "publish-tick", run, "plr", 404),
		plr("P1-method", "plr.ts:101", "direct", "GET", "publish-tick", run, "plr", 405),
		plr("P1-no-bearer", "plr.ts:102-106", "direct", "POST", "publish-tick", run, "", 401),
		plr("P1-bad-bearer", "plr.ts:102-106", "direct", "POST", "publish-tick", run, "bad", 401),
		plr("P2-bad-run-id", "plr.ts:107-108", "direct", "POST", "publish-tick", map[string]string{"X-PLR-Run-Id": "bad id!"}, "plr", 400),
		plr("P2-long-run-token", "plr.ts:109", "direct", "POST", "publish-tick", map[string]string{"X-PLR-Run-Id": "r2", "X-PLR-Run-Token": strings.Repeat("t", 513)}, "plr", 400),
		plr("P5-publish-tick", "plr.ts:118 sync handler", "direct", "POST", "publish-tick", map[string]string{"X-PLR-Run-Id": "parity-tick-1"}, "plr", 200),
	}
}

type tGoldenOutcome struct {
	Status  int               `json:"status"`
	Body    any               `json:"body"`
	Headers map[string]string `json:"headers,omitempty"`
}

// tGoldenNormalizeBody drops wall-clock fields so two runs compare; the dropped keys are fixed and listed here.
func tGoldenNormalizeBody(id string, o *tGoldenOutcome) {
	m, ok := o.Body.(map[string]any)
	if !ok {
		return
	}
	for _, k := range []string{"time", "tick_age_ms", "duration_ms"} {
		if _, has := m[k]; has {
			m[k] = "<volatile>"
		}
	}
	if id == "H1-healthz" {
		// ig_accounts carries vault-load timing detail; compare its key set only.
		if ia, ok := m["ig_accounts"].(map[string]any); ok {
			var keys []string
			for k := range ia {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			m["ig_accounts"] = keys
		}
	}
	if id == "A4-master-agents" {
		// Agent rows carry creation times; compare labels + scopes only.
		if list, ok := m["agents"].([]any); ok {
			for _, it := range list {
				if r, ok := it.(map[string]any); ok {
					for k := range r {
						if strings.HasSuffix(k, "_at") {
							r[k] = "<time>"
						}
					}
				}
			}
		}
	}
}

// tGoldenR32DocsLink is the one line the Go dashboards add (R32, user-approved Go-only API docs).
// Allowlisted narrowly: only for the three shell scenarios, only this exact line, at most once;
// any other difference in the shells still fails.
const tGoldenR32DocsLink = "      <a class=\"btn btn-ghost\" href=\"/docs/\" target=\"_blank\" rel=\"noopener noreferrer\">API docs</a>\n"

func tGoldenAllowR32(id string, raw []byte) []byte {
	switch id {
	case "S1-root", "S1-console", "S1-insights":
		if bytes.Contains(raw, []byte(tGoldenR32DocsLink)) {
			return bytes.Replace(raw, []byte(tGoldenR32DocsLink), nil, 1)
		}
	}
	return raw
}

// tGoldenEqual is the comparator: the golden and the actual outcome must marshal to the same bytes.
func tGoldenEqual(want, got tGoldenOutcome) bool {
	wj, _ := json.Marshal(want)
	gj, _ := json.Marshal(got)
	return string(wj) == string(gj)
}

func tGoldenLoad(t *testing.T, id string) tGoldenOutcome {
	t.Helper()
	gb, err := os.ReadFile(filepath.Join("testdata", "golden", id+".json"))
	if err != nil {
		t.Fatalf("%s: no golden: %v", id, err)
	}
	var want tGoldenOutcome
	if err := json.Unmarshal(gb, &want); err != nil {
		t.Fatalf("%s: golden is not JSON: %v", id, err)
	}
	return want
}

// tGoldenEnv mirrors the old parity harness environment (the original parity harness): the parity tokens, TRUSTED_PROXY_IPS=<proxy peer>,
// INSIGHTS_ENABLED=off, the two-account registry and an empty agent table. Not tHttpEnv: an
// httptest.Server always connects from loopback (always trusted) and tHttpEnv seeds an account
// and a revoked agent the goldens do not have. Every global is restored in t.Cleanup.
func tGoldenEnv(t *testing.T) http.Handler {
	t.Helper()
	newTestDB(t)
	tPlrResetState(t)
	// Never reach the live ntfy topics or the vault, even when the shell exports them.
	tDataWithConfig(t, func(c *Config) {
		c.NTFY_TOPIC_OK, c.NTFY_TOPIC_FAIL, c.NTFY_TOPIC_AGENTS, c.NTFY_TOPIC_PLATFORM = "", "", "", ""
		c.NTFY_TOKEN, c.VAULT_BASE_URL, c.VAULT_TOKEN = "", "", ""
		c.SECRETS_BACKEND = "vault"
	})
	prevMaster, prevPlr, prevNext := config.MASTER_TOKEN, config.PLR_CALLBACK_TOKEN, config.PLR_CALLBACK_TOKEN_NEXT
	prevProxy, prevInsights := config.TRUSTED_PROXY_IPS, config.INSIGHTS_ENABLED
	config.MASTER_TOKEN = tGoldenMaster
	config.PLR_CALLBACK_TOKEN, config.PLR_CALLBACK_TOKEN_NEXT = tGoldenPlr, ""
	config.TRUSTED_PROXY_IPS = tGoldenProxy
	config.INSIGHTS_ENABLED = false
	tPlrResetTrustedProxies()
	entries, def, err := parseManifest(tGoldenManifest)
	if err != nil {
		t.Fatalf("parseManifest: %v", err)
	}
	prevReg := setRegistry(&Registry{Mode: "manifest", Accounts: entries, DefaultSlug: def, Source: "vault"})
	t.Cleanup(func() {
		tPlrDrainBackground(t)
		if prevReg != nil {
			setRegistry(prevReg)
		} else {
			registryMu.Lock()
			regCached = nil
			registryMu.Unlock()
		}
		config.MASTER_TOKEN, config.PLR_CALLBACK_TOKEN, config.PLR_CALLBACK_TOKEN_NEXT = prevMaster, prevPlr, prevNext
		config.TRUSTED_PROXY_IPS, config.INSIGHTS_ENABLED = prevProxy, prevInsights
		tPlrResetTrustedProxies()
	})
	t.Cleanup(tIgResetAgents)
	loadAgents()
	if agentStoreUnavailable() {
		t.Fatal("agent store unavailable on an empty table (the goldens expect store_available=true)")
	}
	return startServer().Handler
}

func tGoldenRequest(s tGoldenScenario) *http.Request {
	req := httptest.NewRequest(s.Method, s.Path, nil)
	req.RemoteAddr = tGoldenDirect + ":40000"
	if s.Via == "proxy" {
		req.RemoteAddr = tGoldenProxy + ":40000"
		req.Header.Set("X-Real-IP", tGoldenDirect)
		req.Header.Set("X-Forwarded-For", tGoldenDirect)
	}
	for k, v := range s.Headers {
		req.Header.Set(k, v)
	}
	switch s.Auth {
	case "master":
		req.Header.Set("Authorization", "Bearer "+tGoldenMaster)
	case "bad":
		req.Header.Set("Authorization", "Bearer not-a-real-token-xxxxxxxxxxxxxxxx")
	case "plr":
		req.Header.Set("Authorization", "Bearer "+tGoldenPlr)
	}
	return req
}

// tGoldenBodyString: the golden form of a non-JSON body: its length (readable failures) and the full
// sha256 of its bytes. An empty body (the S2 redirects) keeps the old "<0 bytes non-JSON>" form: a hash
// of nothing pins nothing, and it keeps those two goldens untouched.
func tGoldenBodyString(raw []byte) string {
	if len(raw) == 0 {
		return "<0 bytes non-JSON>"
	}
	return fmt.Sprintf("<%d bytes sha256:%x>", len(raw), sha256.Sum256(raw))
}

// tGoldenParseUpdate parses GOLDEN_UPDATE: a comma list of ids, each one in known (S1-* scenario ids
// and flows/* flow ids only). Any other id is an error, and so is any use while CI is set.
func tGoldenParseUpdate(env, ci string, known map[string]bool) (map[string]bool, error) {
	out := map[string]bool{}
	if strings.TrimSpace(env) == "" {
		return out, nil
	}
	if ci != "" {
		return nil, errors.New("GOLDEN_UPDATE is refused when CI is set")
	}
	for _, id := range strings.Split(env, ",") {
		id = strings.TrimSpace(id)
		if !known[id] {
			return nil, fmt.Errorf("GOLDEN_UPDATE id %q is not an S1-* scenario id or a flows/* flow id", id)
		}
		out[id] = true
	}
	return out, nil
}

// tGoldenKnownUpdateIDs: the ids GOLDEN_UPDATE may name.
func tGoldenKnownUpdateIDs() map[string]bool {
	known := map[string]bool{}
	for _, s := range tGoldenScenarioList() {
		if strings.HasPrefix(s.ID, "S1-") {
			known[s.ID] = true
		}
	}
	for _, id := range tGoldenFlowIDs() {
		known[id] = true
	}
	return known
}

// tGoldenUpdateSet reads GOLDEN_UPDATE (test-only; never read outside the test files).
func tGoldenUpdateSet(t *testing.T) map[string]bool {
	t.Helper()
	set, err := tGoldenParseUpdate(os.Getenv("GOLDEN_UPDATE"), os.Getenv("CI"), tGoldenKnownUpdateIDs())
	if err != nil {
		t.Fatal(err)
	}
	return set
}

// tGoldenMarshal: the golden file format, byte for byte as the committed goldens: one-space indent,
// HTML escaping on (\u003c), no trailing newline.
func tGoldenMarshal(v any) ([]byte, error) { return json.MarshalIndent(v, "", " ") }

// tGoldenWrite records v as testdata/golden/<id>.json (id may be flows/<name>).
func tGoldenWrite(t *testing.T, id string, v any) {
	t.Helper()
	b, err := tGoldenMarshal(v)
	if err != nil {
		t.Fatalf("%s: marshal golden: %v", id, err)
	}
	path := filepath.Join("testdata", "golden", filepath.FromSlash(id)+".json")
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatalf("%s: write golden: %v", id, err)
	}
	t.Logf("GOLDEN_UPDATE: wrote %s", path)
}

func tGoldenRun(h http.Handler, s tGoldenScenario) tGoldenOutcome {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, tGoldenRequest(s))
	res := rec.Result()
	raw := rec.Body.Bytes()
	raw = tGoldenAllowR32(s.ID, raw)
	got := tGoldenOutcome{Status: res.StatusCode, Headers: map[string]string{}}
	if json.Unmarshal(raw, &got.Body) != nil {
		if strings.HasPrefix(res.Header.Get("content-type"), "application/json") {
			got.Body = string(raw)
		} else {
			got.Body = tGoldenBodyString(raw)
		}
	}
	tGoldenNormalizeBody(s.ID, &got)
	for _, k := range s.HeaderKeys {
		got.Headers[k] = res.Header.Get(k)
	}
	return got
}

func TestGoldenHTTP(t *testing.T) {
	update := tGoldenUpdateSet(t)
	h := tGoldenEnv(t)
	list := tGoldenScenarioList()
	if len(list) != 24 {
		t.Fatalf("scenario count = %d, want 24", len(list))
	}
	for _, s := range list {
		t.Run(s.ID, func(t *testing.T) {
			got := tGoldenRun(h, s)
			statusOK := got.Status == s.WantStatus
			if !statusOK {
				t.Errorf("status %d, cited TS outcome %d (%s)", got.Status, s.WantStatus, s.Cite)
			}
			if update[s.ID] {
				// A golden whose status check failed is never written.
				if statusOK {
					tGoldenWrite(t, s.ID, got)
				}
				return
			}
			want := tGoldenLoad(t, s.ID)
			if !tGoldenEqual(want, got) {
				wj, _ := json.Marshal(want)
				gj, _ := json.Marshal(got)
				t.Errorf("golden mismatch\n  golden: %s\n  got:    %s\n  (an embedded page changed on purpose? re-record it: GOLDEN_UPDATE=%s go test -run Golden ./internal/app, then review the diff)", wj, gj, s.ID)
			}
		})
	}
}

// TestGoldenEveryFileHasScenario: no stale golden and no scenario without one.
func TestGoldenEveryFileHasScenario(t *testing.T) {
	files, err := filepath.Glob(filepath.Join("testdata", "golden", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	have := map[string]bool{}
	for _, f := range files {
		have[strings.TrimSuffix(filepath.Base(f), ".json")] = true
	}
	for _, s := range tGoldenScenarioList() {
		if !have[s.ID] {
			t.Errorf("scenario %s has no golden", s.ID)
		}
		delete(have, s.ID)
	}
	for id := range have {
		t.Errorf("golden %s has no scenario", id)
	}
}

// TestGoldenBodyStringNegativeControl: one flipped byte changes the body string (the S1 pages are
// pinned byte for byte), identical bytes do not, and the length stays readable.
func TestGoldenBodyStringNegativeControl(t *testing.T) {
	a := []byte("<html>page one</html>")
	b := append([]byte(nil), a...)
	b[6] ^= 0x01
	if tGoldenBodyString(a) != tGoldenBodyString(append([]byte(nil), a...)) {
		t.Error("identical bytes must give the same string")
	}
	if tGoldenBodyString(a) == tGoldenBodyString(b) {
		t.Error("a one-byte difference must change the string")
	}
	if !strings.HasPrefix(tGoldenBodyString(a), "<21 bytes sha256:") {
		t.Errorf("unexpected form %q", tGoldenBodyString(a))
	}
}

// TestGoldenUpdateRefusals: GOLDEN_UPDATE only takes known S1-* and flows/* ids and never runs in CI;
// the writer matches the committed byte format.
func TestGoldenUpdateRefusals(t *testing.T) {
	known := tGoldenKnownUpdateIDs()
	for _, id := range []string{"S1-root", "S1-console", "S1-insights", "S1-appjs", "flows/F1", "flows/F5"} {
		if !known[id] {
			t.Errorf("%s must be an updatable id", id)
		}
	}
	for _, bad := range []string{"A1-no-token", "S1-nope", "flows/F9", "../x", "S1-root,H1-healthz"} {
		if _, err := tGoldenParseUpdate(bad, "", known); err == nil {
			t.Errorf("GOLDEN_UPDATE=%q must be refused", bad)
		}
	}
	if _, err := tGoldenParseUpdate("S1-root", "true", known); err == nil {
		t.Error("GOLDEN_UPDATE must be refused when CI is set")
	}
	if set, err := tGoldenParseUpdate("", "true", known); err != nil || len(set) != 0 {
		t.Errorf("an unset GOLDEN_UPDATE is a compare-only run even in CI: %v %v", set, err)
	}
	if set, err := tGoldenParseUpdate("S1-root, flows/F1", "", known); err != nil || !set["S1-root"] || !set["flows/F1"] {
		t.Errorf("valid list refused: %v %v", set, err)
	}
	out := tGoldenOutcome{Status: 200, Body: "<3 bytes sha256:ab>", Headers: map[string]string{"content-type": "text/html"}}
	b, err := tGoldenMarshal(out)
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n \"status\": 200,\n \"body\": \"\\u003c3 bytes sha256:ab\\u003e\",\n \"headers\": {\n  \"content-type\": \"text/html\"\n }\n}"
	if string(b) != want {
		t.Errorf("writer format drifted:\n%s\nwant:\n%s", b, want)
	}
}

// TestGoldenNegativeControl: the comparator must fail when a golden's status or a header is flipped.
func TestGoldenNegativeControl(t *testing.T) {
	status := tGoldenLoad(t, "A1-no-token")
	if !tGoldenEqual(status, tGoldenLoad(t, "A1-no-token")) {
		t.Fatal("identical outcomes must compare equal")
	}
	flipped := tGoldenLoad(t, "A1-no-token")
	flipped.Status = 200
	if tGoldenEqual(status, flipped) {
		t.Error("a flipped status must fail the comparison")
	}

	hdr := tGoldenLoad(t, "S2-console-301")
	if hdr.Headers["location"] == "" {
		t.Fatalf("S2-console-301 golden has no location header: %+v", hdr.Headers)
	}
	changed := tGoldenLoad(t, "S2-console-301")
	changed.Headers["location"] += "x"
	if tGoldenEqual(hdr, changed) {
		t.Error("a changed header must fail the comparison")
	}

	// The live run, compared against a flipped golden, also fails.
	h := tGoldenEnv(t)
	var s tGoldenScenario
	for _, c := range tGoldenScenarioList() {
		if c.ID == "S2-console-301" {
			s = c
		}
	}
	got := tGoldenRun(h, s)
	if !tGoldenEqual(hdr, got) {
		t.Fatalf("live run must match the unflipped golden: %+v vs %+v", hdr, got)
	}
	if tGoldenEqual(changed, got) {
		t.Error("live run must not match a golden with a flipped header")
	}
}
