package app

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

// Shared helpers of the trial-reel suites (trial_*_test.go). Every identifier is
// prefixed tTrial. Package globals are shared: none of these tests is parallel.

const tTrialVideo = "https://videos.example/trial.mp4"

// tTrialEnv: the HTTP env (real router, master token, agent store) with the
// account swapped to the fake-Graph one (slug tDataSlug, default). Every publish
// goroutine a test starts is drained in the first cleanup to run, so a held or
// in-flight publish never writes into the next test's DB.
func tTrialEnv(t *testing.T) (*httptest.Server, *tDataFakeGraph) {
	t.Helper()
	srv := tHttpEnv(t)
	tHttpResetThrottle(t)
	g := tDataNewFakeGraph(t)
	g.StatusSeq = []string{"FINISHED"}
	g.Followers = 5000 // above TRIAL_MIN_FOLLOWERS; the gate tests lower it
	resetTrialGateCache()
	t.Cleanup(resetTrialGateCache)
	tDataSetupAccount(t, g)
	tDataWithConfig(t, func(c *Config) {
		c.SCHEDULE_MAX_CONCURRENT_PUBLISHES = 2
		c.TRIAL_MAX_CONCURRENT_PUBLISHES = 2
		c.MAX_QUEUED_PER_ACCOUNT = 4
		c.MAX_SCHEDULED_PER_ACCOUNT = 4
		c.MAX_TRIAL_SCHEDULED_PER_ACCOUNT = 4
		c.CROSSCHECK_SETTLE_MS = 600_000
	})
	markTokenLoadAttempted(tDataSlug)
	setMeta(appCtx, nullMigrationFlag, "1")
	t.Cleanup(func() {
		registryMu.Lock()
		delete(tokenLoadAttempted, tDataSlug)
		registryMu.Unlock()
	})
	t.Cleanup(func() {
		beforeStartPublish = nil
		g.Release()
		drainActivePublishes(5_000)
	})
	return srv, g
}

// tTrialReserve takes a publish slot in `bucket` for a placeholder reel that no
// pipeline ever runs; the slot is released at cleanup.
func tTrialReserve(t *testing.T, id, bucket string) {
	t.Helper()
	if !reserveActive(id, bucket) {
		t.Fatalf("reserveActive(%s, %s) refused", id, bucket)
	}
	t.Cleanup(func() { releaseActive(id) })
}

// tTrialHold makes media_publish hold its response, so a started publish keeps
// its slot until the cleanup releases the fake.
func tTrialHold(g *tDataFakeGraph) {
	g.mu.Lock()
	g.PublishMode = "commit-hold"
	g.mu.Unlock()
}

func tTrialPath(base string, kv ...string) string {
	parts := []string{}
	for i := 0; i+1 < len(kv); i += 2 {
		parts = append(parts, kv[i]+"="+kv[i+1])
	}
	if len(parts) == 0 {
		return base
	}
	return base + "?" + strings.Join(parts, "&")
}

// tTrialUpload: POST a video_url reel (no body) with the master token.
func tTrialUpload(t *testing.T, srv *httptest.Server, base string, hdr map[string]string, kv ...string) (tHttpRes, map[string]any, string) {
	t.Helper()
	q := append([]string{"caption", "trial-cap", "video_url", tTrialVideo}, kv...)
	res, body := tHttpDo(t, srv, "POST", tTrialPath(base, q...), tHttpMaster, nil, hdr)
	var m map[string]any
	_ = json.Unmarshal([]byte(body), &m)
	return res, m, body
}

func tTrialMap(body string) map[string]any {
	var m map[string]any
	_ = json.Unmarshal([]byte(body), &m)
	return m
}

// tTrialInsert inserts a reel on `account` (nil = NULL) from a video URL.
func tTrialInsert(t *testing.T, id, status string, account *string, strategy string, publishAt int64) {
	t.Helper()
	caption, src, up := "cap-"+id, "https://videos.example/"+id+".mp4", "master"
	r := ReelInsert{ID: id, Caption: &caption, SourceURL: &src, Uploader: up, Account: account, Status: status, ShareToFeed: strategy == ""}
	if status == "scheduled" {
		pa := publishAt
		r.PublishAt = &pa
	}
	if strategy != "" {
		s := strategy
		r.TrialStrategy = &s
	}
	if err := insertReel(appCtx, r); err != nil {
		t.Fatalf("insertReel %s: %v", id, err)
	}
}

func tTrialSlug() *string { s := tDataSlug; return &s }

func tTrialRowCount(t *testing.T) int {
	t.Helper()
	rows, _ := listReelsFiltered(appCtx, ReelFilter{Limit: 500})
	return len(rows)
}

// tTrialMediaForms: the form of every POST /media (container create) the fake saw.
func tTrialMediaForms(g *tDataFakeGraph) []map[string][]string {
	var forms []map[string][]string
	for _, c := range g.CallsSnapshot() {
		if c.Method == "POST" && strings.HasSuffix(c.Path, "/media") {
			forms = append(forms, c.Form)
		}
	}
	return forms
}

// tTrialAgent creates an agent scoped to `scopes` through the API and returns its token.
func tTrialAgent(t *testing.T, srv *httptest.Server, label string, scopes ...string) string {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"label": label, "scopes": scopes})
	res, body := tHttpDo(t, srv, "POST", "/api/agents", tHttpMaster, strings.NewReader(string(b)), map[string]string{"content-type": "application/json"})
	if res.StatusCode != 201 {
		t.Fatalf("create agent: %d %s", res.StatusCode, body)
	}
	tok, _ := tTrialMap(body)["token"].(string)
	if tok == "" {
		t.Fatalf("no token in %s", body)
	}
	return tok
}
