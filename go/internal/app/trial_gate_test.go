package app

import (
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// tGateInfo swaps the accountInfo seam for the test; calls counts every invocation.
func tGateInfo(t *testing.T, fn func() (map[string]any, error)) *int {
	t.Helper()
	saved := accountInfo
	calls := 0
	var mu sync.Mutex
	accountInfo = func(IgAccountContext, string) (map[string]any, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		return fn()
	}
	t.Cleanup(func() { accountInfo = saved })
	return &calls
}

func tGateAct(t *testing.T) IgAccountContext {
	t.Helper()
	act := contextBySlug(tDataSlug)
	if act == nil {
		t.Fatal("no account context")
	}
	return *act
}

// tGateAge rewrites the slug's cache entry so it looks `ago` ms old.
func tGateAge(t *testing.T, ago int64) {
	t.Helper()
	trialFollowersMu.Lock()
	defer trialFollowersMu.Unlock()
	e, ok := trialFollowers[tDataSlug]
	if !ok {
		t.Fatal("no cache entry to age")
	}
	e.at = nowMs() - ago
	trialFollowers[tDataSlug] = e
}

func tGateBody(res RetryResult) map[string]any {
	rec := httptest.NewRecorder()
	refusalResponse(rec, res)
	return tTrialMap(rec.Body.String())
}

func TestTrialGateThreshold(t *testing.T) {
	_, g := tTrialEnv(t)
	act := tGateAct(t)

	g.SetFollowers(199)
	res := trialFollowerGate(act)
	if res.OK || res.Status != 403 || res.Code != "trial_min_followers" {
		t.Fatalf("199: %+v", res)
	}
	body := tGateBody(res)
	if body["account"] != tDataSlug || body["followers"] != float64(199) || body["min_followers"] != float64(200) || body["code"] != "trial_min_followers" {
		t.Fatalf("body = %v", body)
	}

	resetTrialGateCache()
	g.SetFollowers(200)
	if res := trialFollowerGate(act); !res.OK {
		t.Fatalf("200 refused: %+v", res)
	}
	resetTrialGateCache()
	g.SetFollowers(0) // the fake maps 0 to its historical 10
	if res := trialFollowerGate(act); res.OK || res.Status != 403 {
		t.Fatalf("10: %+v", res)
	}
}

func TestTrialGateUnverifiedCases(t *testing.T) {
	tTrialEnv(t)
	act := tGateAct(t)
	cases := map[string]func() (map[string]any, error){
		"missing":    func() (map[string]any, error) { return map[string]any{"id": "1"}, nil },
		"negative":   func() (map[string]any, error) { return map[string]any{"followers_count": float64(-1)}, nil },
		"fractional": func() (map[string]any, error) { return map[string]any{"followers_count": 200.5}, nil },
		"string":     func() (map[string]any, error) { return map[string]any{"followers_count": "500"}, nil },
		"null":       func() (map[string]any, error) { return map[string]any{"followers_count": nil}, nil },
		"error":      func() (map[string]any, error) { return nil, errors.New("boom") },
	}
	for name, fn := range cases {
		t.Run(name, func(t *testing.T) {
			resetTrialGateCache()
			tGateInfo(t, fn)
			res := trialFollowerGate(act)
			if res.OK || res.Status != 503 || res.Code != "trial_followers_unverified" || res.RetryAfterS != 30 {
				t.Fatalf("%+v", res)
			}
			rec := httptest.NewRecorder()
			refusalResponse(rec, res)
			if rec.Header().Get("Retry-After") != "30" {
				t.Fatalf("Retry-After = %q", rec.Header().Get("Retry-After"))
			}
			b := tTrialMap(rec.Body.String())
			if b["retry_after_s"] != float64(30) || b["account"] != tDataSlug || b["min_followers"] != float64(200) {
				t.Fatalf("body = %v", b)
			}
		})
	}
}

// The account lookup failing (no cached IG id) fails closed, with no follower read.
func TestTrialGateAccountLookupFailureFailsClosed(t *testing.T) {
	_, g := tTrialEnv(t)
	act := tGateAct(t)
	savedResolve := resolveAccountID
	resolveAccountID = func(IgAccountContext) (string, string, error) {
		return "", "", errors.New(`Get "https://graph.example/me?access_token=SECRETTOKEN123": EOF`)
	}
	t.Cleanup(func() { resolveAccountID = savedResolve })
	invalidateAccountCache(act)
	before := g.Count("GET", "/"+g.IG)
	res := trialFollowerGate(act)
	if res.OK || res.Status != 503 || res.Code != "trial_followers_unverified" {
		t.Fatalf("%+v", res)
	}
	if g.Count("GET", "/"+g.IG) != before {
		t.Fatal("followers read without a resolved account")
	}
	rec := httptest.NewRecorder()
	refusalResponse(rec, res)
	if strings.Contains(rec.Body.String(), "SECRETTOKEN123") {
		t.Fatalf("leak: %s", rec.Body.String())
	}
}

// The gate must ask Instagram for followers_count: the fake only returns requested fields.
func TestTrialGateRequestsFollowersCountField(t *testing.T) {
	_, g := tTrialEnv(t)
	if res := trialFollowerGate(tGateAct(t)); !res.OK {
		t.Fatalf("%+v", res)
	}
	found := false
	for _, c := range g.CallsSnapshot() {
		if c.Method == "GET" && strings.HasSuffix(c.Path, "/"+g.IG) {
			found = true
		}
	}
	if !found {
		t.Fatal("no follower read was made")
	}
	// Dropping the field would make the fake omit it and the gate fail closed (503) in the
	// next test; assert the live read really sees the number.
	resetTrialGateCache()
	g.SetFollowers(199)
	if res := trialFollowerGate(tGateAct(t)); res.Status != 403 {
		t.Fatalf("a count of 199 must be read and refused, got %+v", res)
	}
}

func TestTrialGateAbsurdCountIsUnverified(t *testing.T) {
	tTrialEnv(t)
	tGateInfo(t, func() (map[string]any, error) { return map[string]any{"followers_count": 9.3e18}, nil })
	if res := trialFollowerGate(tGateAct(t)); res.OK || res.Status != 503 {
		t.Fatalf("%+v", res)
	}
}

// A clock that stepped backwards must not keep an entry fresh forever.
func TestTrialGateBackwardsClockExpiresEntry(t *testing.T) {
	_, g := tTrialEnv(t)
	act := tGateAct(t)
	if !trialFollowerGate(act).OK {
		t.Fatal("refused")
	}
	trialFollowersMu.Lock()
	e := trialFollowers[tDataSlug]
	e.at = nowMs() + 3_600_000 // written "in the future"
	trialFollowers[tDataSlug] = e
	trialFollowersMu.Unlock()
	g.SetFollowers(150)
	if res := trialFollowerGate(act); res.OK || res.Status != 403 {
		t.Fatalf("a future-stamped entry was trusted: %+v", res)
	}
}

// A slower, older answer never replaces an entry written after it started.
func TestTrialGateDoesNotClobberNewerEntry(t *testing.T) {
	tTrialEnv(t)
	act := tGateAct(t)
	gate := make(chan struct{})
	entered := make(chan struct{})
	tGateInfo(t, func() (map[string]any, error) {
		close(entered)
		<-gate
		return map[string]any{"followers_count": float64(500)}, nil // the older, slower pass
	})
	done := make(chan RetryResult)
	go func() { done <- trialFollowerGate(act) }()
	<-entered
	account, err := getAccount(act)
	if err != nil {
		t.Fatal(err)
	}
	trialFollowersMu.Lock()
	trialFollowers[tDataSlug] = trialFollowerEntry{id: account.ID, n: 150, at: nowMs() + 5, started: nowMs() + 5} // newer live below-min
	trialFollowersMu.Unlock()
	close(gate)
	<-done
	trialFollowersMu.Lock()
	n := trialFollowers[tDataSlug].n
	trialFollowersMu.Unlock()
	if n != 150 {
		t.Fatalf("the older answer clobbered the newer entry: n=%d", n)
	}
}

func TestTrialGateNeverLeaksGraphErrorText(t *testing.T) {
	tTrialEnv(t)
	tGateInfo(t, func() (map[string]any, error) {
		return nil, errors.New(`Get "https://graph.example/17841?fields=followers_count&access_token=SECRETTOKEN123": EOF`)
	})
	res := trialFollowerGate(tGateAct(t))
	rec := httptest.NewRecorder()
	refusalResponse(rec, res)
	if res.OK || strings.Contains(rec.Body.String(), "SECRETTOKEN123") || strings.Contains(rec.Body.String(), "graph.example") {
		t.Fatalf("body leaks the Graph error: %s", rec.Body.String())
	}
}

func TestTrialGateCacheSemantics(t *testing.T) {
	_, g := tTrialEnv(t)
	act := tGateAct(t)
	ig := "/" + g.IG

	// A pass is cached: the second call makes no Graph read at all.
	if !trialFollowerGate(act).OK {
		t.Fatal("pass refused")
	}
	reads := len(g.CallsSnapshot())
	if !trialFollowerGate(act).OK {
		t.Fatal("pass refused")
	}
	if n := len(g.CallsSnapshot()); n != reads {
		t.Fatalf("graph calls %d -> %d, want none for a cached pass", reads, n)
	}

	// Below the minimum is cached for 60 s only, then refetched (and can recover).
	resetTrialGateCache()
	g.SetFollowers(150)
	if res := trialFollowerGate(act); res.OK {
		t.Fatal("150 allowed")
	}
	g.SetFollowers(250)
	before := g.Count("GET", ig)
	if res := trialFollowerGate(act); res.OK || res.Status != 403 {
		t.Fatalf("within 60 s the below-minimum count must be refused from cache: %+v", res)
	}
	if g.Count("GET", ig) != before {
		t.Fatal("a cached refusal called Graph")
	}
	tGateAge(t, trialBelowTTLMs+1)
	if res := trialFollowerGate(act); !res.OK {
		t.Fatalf("after 60 s the grown count must be re-read and allowed: %+v", res)
	}

	// The minimum is re-compared on every read.
	tDataWithConfig(t, func(c *Config) { c.TRIAL_MIN_FOLLOWERS = 300 })
	if res := trialFollowerGate(act); res.OK || res.Status != 403 {
		t.Fatalf("min raised to 300 with 250 followers: %+v", res)
	}
}

// 250 (cached) → TTL passes → live 150 → Graph error must fail closed, not fall back to the old 250.
func TestTrialGateLiveBelowSupersedesStalePass(t *testing.T) {
	tTrialEnv(t)
	act := tGateAct(t)
	count := float64(250)
	var fail bool
	tGateInfo(t, func() (map[string]any, error) {
		if fail {
			return nil, errors.New("timeout")
		}
		return map[string]any{"followers_count": count}, nil
	})
	if !trialFollowerGate(act).OK {
		t.Fatal("250 refused")
	}
	tGateAge(t, trialPassTTLMs+1)
	count = 150
	if res := trialFollowerGate(act); res.OK || res.Status != 403 {
		t.Fatalf("live 150: %+v", res)
	}
	fail = true
	// Within 60 s the 150 is served from cache: still 403.
	if res := trialFollowerGate(act); res.OK || res.Status != 403 {
		t.Fatalf("within 60 s: %+v", res)
	}
	// Past 60 s the live call fails and the entry holds 150: fail closed (503), never the old pass.
	tGateAge(t, trialBelowTTLMs+1)
	if res := trialFollowerGate(act); res.OK || res.Status != 503 {
		t.Fatalf("stale below-min entry must not allow: %+v", res)
	}
}

func TestTrialGateStalePassWindow(t *testing.T) {
	tTrialEnv(t)
	act := tGateAct(t)
	var fail bool
	tGateInfo(t, func() (map[string]any, error) {
		if fail {
			return nil, errors.New("timeout")
		}
		return map[string]any{"followers_count": float64(500)}, nil
	})
	if !trialFollowerGate(act).OK {
		t.Fatal("500 refused")
	}
	fail = true
	tGateAge(t, 59*60_000)
	if !trialFollowerGate(act).OK {
		t.Fatal("a pass seen 59 min ago must allow when Graph fails")
	}
	tGateAge(t, 61*60_000)
	if res := trialFollowerGate(act); res.OK || res.Status != 503 {
		t.Fatalf("61 min: %+v", res)
	}
}

func TestTrialGateRepinRefetches(t *testing.T) {
	_, g := tTrialEnv(t)
	act := tGateAct(t)
	if !trialFollowerGate(act).OK {
		t.Fatal("refused")
	}
	trialFollowersMu.Lock()
	e := trialFollowers[tDataSlug]
	e.id = "some-other-ig-id"
	trialFollowers[tDataSlug] = e
	trialFollowersMu.Unlock()
	before := g.Count("GET", "/"+g.IG)
	if !trialFollowerGate(act).OK {
		t.Fatal("refused")
	}
	if g.Count("GET", "/"+g.IG) != before+1 {
		t.Fatal("an entry for a different IG id must not be trusted")
	}
	// A different id never lends its stale pass either.
	e.id = "yet-another"
	trialFollowersMu.Lock()
	trialFollowers[tDataSlug] = e
	trialFollowersMu.Unlock()
	tGateInfo(t, func() (map[string]any, error) { return nil, errors.New("down") })
	if res := trialFollowerGate(act); res.OK {
		t.Fatalf("stale pass of another IG id allowed: %+v", res)
	}
}

func TestTrialGateConcurrentMisses(t *testing.T) {
	_, g := tTrialEnv(t)
	act := tGateAct(t)
	g.SetFollowers(199)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if res := trialFollowerGate(act); res.OK || res.Status != 403 {
				t.Errorf("%+v", res)
			}
		}()
	}
	wg.Wait()
}

// ── create ───────────────────────────────────────────────────────────────

func TestTrialCreateGate(t *testing.T) {
	srv, g := tTrialEnv(t)
	pa := tHttpFutureISO()
	key := map[string]string{"Idempotency-Key": "gate-key"}

	g.SetFollowers(199)
	for _, kv := range [][]string{nil, {"publish_at", pa}} { // immediate and scheduled
		res, m, body := tTrialUpload(t, srv, "/api/trial-reels", key, kv...)
		if res.StatusCode != 403 || m["code"] != "trial_min_followers" || m["followers"] != float64(199) || m["min_followers"] != float64(200) {
			t.Fatalf("%v: %d %s", kv, res.StatusCode, body)
		}
	}
	if n := tTrialRowCount(t); n != 0 {
		t.Fatalf("rows = %d, want 0", n)
	}
	if g.Count("POST", "/media") != 0 {
		t.Fatal("a refused create reached Instagram")
	}

	// The refusal released the claim: the same key works once the account qualifies.
	g.SetFollowers(5000)
	resetTrialGateCache()
	res, _, body := tTrialUpload(t, srv, "/api/trial-reels", key, "publish_at", pa)
	if res.StatusCode != 202 {
		t.Fatalf("after qualifying: %d %s", res.StatusCode, body)
	}
}

func TestTrialCreateReplayIsNeverGated(t *testing.T) {
	srv, g := tTrialEnv(t)
	pa := tHttpFutureISO()
	key := map[string]string{"Idempotency-Key": "replay-key"}
	res, first, body := tTrialUpload(t, srv, "/api/trial-reels", key, "publish_at", pa)
	if res.StatusCode != 202 {
		t.Fatalf("first: %d %s", res.StatusCode, body)
	}
	g.SetFollowers(199)
	resetTrialGateCache()
	before := g.Count("GET", "/"+g.IG)
	res, m, body := tTrialUpload(t, srv, "/api/trial-reels", key, "publish_at", pa)
	if res.StatusCode != 200 || m["idempotent_replay"] != true || m["id"] != first["id"] {
		t.Fatalf("replay: %d %s", res.StatusCode, body)
	}
	if g.Count("GET", "/"+g.IG) != before {
		t.Fatal("a replay called the follower gate")
	}
}

func TestNormalCreateIsNeverGated(t *testing.T) {
	srv, g := tTrialEnv(t)
	g.SetFollowers(10)
	before := g.Count("GET", "/"+g.IG)
	res, _, body := tTrialUpload(t, srv, "/api/reels", nil, "publish_at", tHttpFutureISO())
	if res.StatusCode != 202 {
		t.Fatalf("%d %s", res.StatusCode, body)
	}
	if g.Count("GET", "/"+g.IG) != before {
		t.Fatal("a normal reel read the follower count")
	}
}

type tFailingBody struct{ t *testing.T }

func (b tFailingBody) Read([]byte) (int, error) {
	b.t.Error("the request body was read before the follower gate refused")
	return 0, io.EOF
}

func TestTrialCreateRefusalReadsNoBody(t *testing.T) {
	_, g := tTrialEnv(t)
	g.SetFollowers(199)
	entries := func() int {
		es, _ := os.ReadDir(config.VIDEOS_DIR)
		return len(es)
	}
	before := entries()
	req := httptest.NewRequest("POST", "/api/trial-reels?caption=hello&filename=a.mp4", tFailingBody{t})
	req.Header.Set("Content-Type", "video/mp4")
	req.ContentLength = 1 << 20
	rec := httptest.NewRecorder()
	handleCreateReel(rec, req, "master")
	if rec.Code != 403 {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if n := tTrialRowCount(t); n != 0 || entries() != before {
		t.Fatalf("rows=%d files %d→%d", n, before, entries())
	}
}

// ── retry ────────────────────────────────────────────────────────────────

func TestTrialRetryGate(t *testing.T) {
	srv, g := tTrialEnv(t)
	g.SetFollowers(199)
	idA, idB := strings.Repeat("a", 32), strings.Repeat("b", 32)
	tTrialInsert(t, idA, "failed", tTrialSlug(), "MANUAL", 0)
	tTrialInsert(t, idB, "failed", tTrialSlug(), "MANUAL", 0)
	tTrialInsert(t, "r-null", "failed", nil, "MANUAL", 0)
	for _, p := range []string{
		"/api/trial-reels/" + idA + "/retry",
		"/api/reels/" + idB + "/retry", // the normal URL on a trial row is gated too
		"/api/trial-reels/" + idA + "/retry?force=1",
	} {
		res, body := tHttpDo(t, srv, "POST", p, tHttpMaster, nil, nil)
		if res.StatusCode != 403 || tTrialMap(body)["code"] != "trial_min_followers" {
			t.Fatalf("%s: %d %s", p, res.StatusCode, body)
		}
	}
	if res := retryReel("r-null", false); res.OK || res.Status != 403 {
		t.Fatalf("NULL-account trial row: %+v", res)
	}
	for _, id := range []string{idA, idB, "r-null"} {
		if st := getReel(appCtx, id).Status; st != "failed" {
			t.Fatalf("%s = %s, want still failed", id, st)
		}
	}
	if g.Count("POST", "/media") != 0 {
		t.Fatal("a refused retry reached Instagram")
	}
}

func TestTrialRetryGateKeepsExistingRefusalsFirst(t *testing.T) {
	_, g := tTrialEnv(t)
	g.SetFollowers(199)
	tTrialInsert(t, "p-pub", "published", tTrialSlug(), "MANUAL", 0)
	if res := retryReel("p-pub", false); res.Error != "already published" {
		t.Fatalf("%+v", res)
	}
	tTrialInsert(t, "p-live", "failed", tTrialSlug(), "MANUAL", 0)
	updateReelMap(appCtx, "p-live", map[string]any{"live_unconfirmed": int64(1)})
	if res := retryReel("p-live", false); res.Code != "live_on_instagram" {
		t.Fatalf("%+v", res)
	}
}

func TestNormalRetryIsNeverGated(t *testing.T) {
	_, g := tTrialEnv(t)
	g.SetFollowers(10)
	tTrialInsert(t, "n-retry", "failed", tTrialSlug(), "", 0)
	if res := retryReel("n-retry", false); !res.OK {
		t.Fatalf("%+v", res)
	}
	if r := tDataWaitStatus(t, "n-retry", 5*time.Second); r.Status != "published" {
		t.Fatalf("status = %s (%s)", r.Status, strVal(r.Error))
	}
}

// ── publish time ─────────────────────────────────────────────────────────

func TestTrialPublishTimeGate(t *testing.T) {
	bucket := bucketFor(tDataSlug, true)
	run := func(t *testing.T, id string, kept bool) (*Reel, *tDataFakeGraph) {
		_, g := tTrialEnv(t)
		g.SetFollowers(199)
		tTrialInsert(t, id, "processing", tTrialSlug(), "MANUAL", 0)
		if kept {
			updateReelMap(appCtx, id, map[string]any{"ig_container_id": "cont-kept", "publish_sent_at": int64(0), "publish_marker_container": "cont-kept"})
		}
		processReel(id, bucket)
		return tDataWaitStatus(t, id, 5*time.Second), g
	}

	t.Run("no container", func(t *testing.T) {
		r, g := run(t, "pt-1", false)
		if r.Status != "failed" || !strings.Contains(strVal(r.Error), "Trial reels need an account with at least 200 followers") {
			t.Fatalf("%s: %q", r.Status, strVal(r.Error))
		}
		if g.Count("POST", "/media") != 0 || g.Count("POST", "/media_publish") != 0 {
			t.Fatal("a refused trial publish reached Instagram")
		}
		if n := activePublishCountFor(bucket); n != 0 {
			t.Fatalf("slot not released: %d", n)
		}
	})

	t.Run("container kept", func(t *testing.T) {
		r, g := run(t, "pt-2", true)
		if r.Status != "failed" || !strings.Contains(strVal(r.Error), "Nothing was published") {
			t.Fatalf("%s: %q", r.Status, strVal(r.Error))
		}
		if r.IgContainerID == nil || *r.IgContainerID != "cont-kept" || i64Val(r.PublishSentAt) != 0 {
			t.Fatalf("container fields changed: %v %v", r.IgContainerID, r.PublishSentAt)
		}
		if g.Count("POST", "/media") != 0 || g.Count("POST", "/media_publish") != 0 {
			t.Fatal("a refused trial publish reached Instagram")
		}
	})

	t.Run("unverified count", func(t *testing.T) {
		_, g := tTrialEnv(t)
		tGateInfo(t, func() (map[string]any, error) { return nil, errors.New("timeout") })
		tTrialInsert(t, "pt-3", "processing", tTrialSlug(), "MANUAL", 0)
		processReel("pt-3", bucket)
		r := tDataWaitStatus(t, "pt-3", 5*time.Second)
		if r.Status != "failed" || !strings.Contains(strVal(r.Error), "could not be verified") || !strings.Contains(strVal(r.Error), "POST /retry") {
			t.Fatalf("%s: %q", r.Status, strVal(r.Error))
		}
		if g.Count("POST", "/media") != 0 {
			t.Fatal("created a container")
		}
	})

	t.Run("disconnected account keeps the token message", func(t *testing.T) {
		_, g := tTrialEnv(t)
		g.SetFollowers(199)
		tokenStatesMu.Lock()
		saved := tokenStates
		tokenStates = map[string]*TokenState{}
		tokenStatesMu.Unlock()
		t.Cleanup(func() {
			tokenStatesMu.Lock()
			tokenStates = saved
			tokenStatesMu.Unlock()
		})
		tTrialInsert(t, "pt-4", "processing", tTrialSlug(), "MANUAL", 0)
		processReel("pt-4", bucket)
		r := tDataWaitStatus(t, "pt-4", 5*time.Second)
		if r.Status != "failed" || strings.Contains(strVal(r.Error), "followers") {
			t.Fatalf("%s: %q", r.Status, strVal(r.Error))
		}
	})

	t.Run("qualifying account still publishes", func(t *testing.T) {
		_, g := tTrialEnv(t)
		tTrialInsert(t, "pt-5", "processing", tTrialSlug(), "MANUAL", 0)
		processReel("pt-5", bucket)
		if r := tDataWaitStatus(t, "pt-5", 5*time.Second); r.Status != "published" {
			t.Fatalf("%s: %q", r.Status, strVal(r.Error))
		}
		if g.Count("POST", "/media_publish") != 1 {
			t.Fatal("no publish")
		}
	})
}

// A queued trial reel (and one resumed at boot) meets the same gate after promotion.
func TestTrialPublishGateAfterQueuePromotion(t *testing.T) {
	_, g := tTrialEnv(t)
	tTrialSettle(t, g)
	g.SetFollowers(199)
	tTrialInsert(t, "q-gate", "queued", tTrialSlug(), "MANUAL", 0)
	sum := schedulerTick(nowMs(), 0)
	if sum.QueuedClaimed != 1 {
		t.Fatalf("queuedClaimed = %d", sum.QueuedClaimed)
	}
	r := tDataWaitStatus(t, "q-gate", 5*time.Second)
	if r.Status != "failed" || !strings.Contains(strVal(r.Error), "at least 200 followers") {
		t.Fatalf("%s: %q", r.Status, strVal(r.Error))
	}
	if g.Count("POST", "/media") != 0 {
		t.Fatal("reached Instagram")
	}
}

// An unreadable count is not re-read for 30 s (spares the shared Graph budget), never allows,
// and recovers by itself afterwards.
func TestTrialGateUnverifiedIsNotReReadImmediately(t *testing.T) {
	tTrialEnv(t)
	act := tGateAct(t)
	fail := true
	calls := tGateInfo(t, func() (map[string]any, error) {
		if fail {
			return nil, errors.New("rate limited")
		}
		return map[string]any{"followers_count": float64(500)}, nil
	})
	for i := 0; i < 3; i++ {
		if res := trialFollowerGate(act); res.OK || res.Status != 503 {
			t.Fatalf("call %d: %+v", i, res)
		}
	}
	if *calls != 1 {
		t.Fatalf("Graph reads = %d, want 1 (the failure is remembered for 30 s)", *calls)
	}
	fail = false
	trialFollowersMu.Lock()
	trialFailedAt[tDataSlug] = nowMs() - trialFailTTLMs - 1
	trialFollowersMu.Unlock()
	if res := trialFollowerGate(act); !res.OK {
		t.Fatalf("after the window the count must be re-read: %+v", res)
	}
}

// A later-started request's result is not dropped because an earlier one finished first.
func TestTrialGateLaterStartedResultWins(t *testing.T) {
	tTrialEnv(t)
	act := tGateAct(t)
	account, err := getAccount(act)
	if err != nil {
		t.Fatal(err)
	}
	trialFollowersMu.Lock()
	// An earlier-started request already finished with a pass.
	trialFollowers[tDataSlug] = trialFollowerEntry{id: account.ID, n: 500, at: nowMs(), started: nowMs() - 1000}
	trialFollowersMu.Unlock()
	tGateAge(t, trialPassTTLMs+1) // expire it so this request reads live
	tGateInfo(t, func() (map[string]any, error) { return map[string]any{"followers_count": float64(150)}, nil })
	if res := trialFollowerGate(act); res.OK {
		t.Fatalf("%+v", res)
	}
	trialFollowersMu.Lock()
	n := trialFollowers[tDataSlug].n
	trialFollowersMu.Unlock()
	if n != 150 {
		t.Fatalf("entry n = %d, want 150 (the later-started read must replace the earlier pass)", n)
	}
}
