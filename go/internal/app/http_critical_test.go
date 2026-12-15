package app

import (
	"encoding/json"
	"strings"
	"testing"
)

// tHttpResetThrottle clears the per-IP auth throttle (shared package state).
func tHttpResetThrottle(t *testing.T) {
	t.Helper()
	reset := func() {
		authMu.Lock()
		failures = map[string]*failureEntry{}
		globalWindow.count, globalWindow.resetAt, globalWindow.paged = 0, 0, false
		authMu.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// Auth: a missing or wrong bearer answers exactly 401 {"error":"Unauthorized"}.
func TestAuth401Shape(t *testing.T) {
	srv := tHttpEnv(t)
	tHttpResetThrottle(t)
	for _, tok := range []string{"", "wrong-token-value"} {
		res, body := tHttpDo(t, srv, "GET", "/api/reels", tok, nil, nil)
		if res.StatusCode != 401 || strings.TrimSpace(body) != `{"error":"Unauthorized"}` {
			t.Errorf("token %q: %d %s", tok, res.StatusCode, body)
		}
		if res.Header.Get("cache-control") != "no-store" || res.Header.Get("x-content-type-options") != "nosniff" {
			t.Errorf("token %q: headers %v", tok, res.Header)
		}
	}
}

// Auth: 20 failures a minute from one IP throttle it; then even master gets 429.
func TestAuthThrottle429(t *testing.T) {
	srv := tHttpEnv(t)
	tHttpResetThrottle(t)
	for i := 0; i < 20; i++ {
		res, _ := tHttpDo(t, srv, "GET", "/api/reels", "wrong", nil, nil)
		if res.StatusCode != 401 {
			t.Fatalf("attempt %d: %d", i+1, res.StatusCode)
		}
	}
	res, body := tHttpDo(t, srv, "GET", "/api/reels", tHttpMaster, nil, nil)
	if res.StatusCode != 429 || !strings.Contains(body, "Too many failed attempts") {
		t.Fatalf("after 20 failures: %d %s", res.StatusCode, body)
	}
}

// Scope: a reel on an account outside the agent's scope answers exactly like a
// missing one (404); a reel in scope but uploaded by someone else is 403 to change.
func TestScope404vs403(t *testing.T) {
	srv := tHttpEnv(t)
	tHttpResetThrottle(t)
	res, body := tHttpDo(t, srv, "POST", "/api/agents", tHttpMaster, strings.NewReader(`{"label":"bot","scopes":["acct"]}`),
		map[string]string{"content-type": "application/json"})
	if res.StatusCode != 201 {
		t.Fatalf("create agent: %d %s", res.StatusCode, body)
	}
	var created map[string]any
	_ = json.Unmarshal([]byte(body), &created)
	agentTok, _ := created["token"].(string)

	inScope := tHttpInsertScheduled(t, false) // uploader master, account acct
	other := newReelID()
	caption, slug := "c", "other"
	if err := insertReel(appCtx, ReelInsert{ID: other, Caption: &caption, Uploader: "master", Account: &slug, Status: "failed"}); err != nil {
		t.Fatal(err)
	}
	missing := newReelID()

	resOther, bodyOther := tHttpDo(t, srv, "GET", "/api/reels/"+other, agentTok, nil, nil)
	resMissing, bodyMissing := tHttpDo(t, srv, "GET", "/api/reels/"+missing, agentTok, nil, nil)
	if resOther.StatusCode != 404 || resMissing.StatusCode != 404 || bodyOther != bodyMissing {
		t.Errorf("out of scope %d %s vs missing %d %s", resOther.StatusCode, bodyOther, resMissing.StatusCode, bodyMissing)
	}
	res, body = tHttpDo(t, srv, "GET", "/api/reels/"+inScope, agentTok, nil, nil)
	if res.StatusCode != 200 {
		t.Errorf("in scope read: %d %s", res.StatusCode, body)
	}
	res, body = tHttpDo(t, srv, "DELETE", "/api/reels/"+inScope, agentTok, nil, nil)
	if res.StatusCode != 403 || !strings.Contains(body, "Only the uploader") {
		t.Errorf("change another uploader's reel: %d %s", res.StatusCode, body)
	}
}

// Statics: every dashboard shell and asset carries the CSP and frame headers.
func TestStaticsCSPHeaders(t *testing.T) {
	srv := tHttpEnv(t)
	for _, p := range []string{"/", "/app.js", "/style.css", "/util.js", "/insights/", "/insights/app.js", "/console/", "/console/app.js"} {
		res, _ := tHttpDo(t, srv, "GET", p, "", nil, nil)
		if res.StatusCode != 200 {
			t.Errorf("%s: %d", p, res.StatusCode)
			continue
		}
		for k, v := range staticSecurityHeaders {
			if res.Header.Get(k) != v {
				t.Errorf("%s: %s = %q", p, k, res.Header.Get(k))
			}
		}
	}
	for p, loc := range map[string]string{"/insights": "/insights/", "/console": "/console/"} {
		res, _ := tHttpDo(t, srv, "GET", p, "", nil, nil)
		if res.StatusCode != 301 || res.Header.Get("location") != loc {
			t.Errorf("%s: %d %q", p, res.StatusCode, res.Header.Get("location"))
		}
	}
	res, _ := tHttpDo(t, srv, "GET", "/app.js/../../etc/passwd", "", nil, nil)
	if res.StatusCode != 404 {
		t.Errorf("traversal: %d", res.StatusCode)
	}
}
