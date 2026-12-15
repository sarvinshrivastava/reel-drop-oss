package app

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// (1) Immediate trial uploads take slots in the "<slug>#trial" bucket only.
func TestTrialImmediateAdmissionUsesTrialBucket(t *testing.T) {
	srv, g := tTrialEnv(t)
	tTrialHold(g)
	tTrialReserve(t, "normal-1", tDataSlug)
	tTrialReserve(t, "normal-2", tDataSlug)
	bucket := bucketFor(tDataSlug, true)
	if bucket != tDataSlug+"#trial" {
		t.Fatalf("bucketFor = %q", bucket)
	}

	for i := 1; i <= 2; i++ {
		res, m, body := tTrialUpload(t, srv, "/api/trial-reels", nil)
		if res.StatusCode != 202 || m["status"] != "processing" {
			t.Fatalf("trial %d: %d %s", i, res.StatusCode, body)
		}
		g.WaitHolding(t, 5*time.Second)
	}
	res, m, body := tTrialUpload(t, srv, "/api/trial-reels", nil)
	if res.StatusCode != 202 || m["status"] != "queued" {
		t.Fatalf("3rd trial: %d %s, want queued", res.StatusCode, body)
	}
	if n := activePublishCountFor(tDataSlug); n != 2 {
		t.Fatalf("normal bucket = %d, want 2 (trial reels must not take a normal slot)", n)
	}
	if n := activePublishCountFor(bucket); n != 2 {
		t.Fatalf("trial bucket = %d, want 2", n)
	}
	// The queued trial reel is counted in the trial queue partition only.
	if n := countQueuedForAccount(appCtx, tDataSlug, true, true); n != 1 {
		t.Fatalf("trial queued = %d, want 1", n)
	}
	if n := countQueuedForAccount(appCtx, tDataSlug, true, false); n != 0 {
		t.Fatalf("normal queued = %d, want 0", n)
	}
}

// (8) POST /api/trial-reels parameter matrix.
func TestTrialCreateMatrix(t *testing.T) {
	srv, g := tTrialEnv(t)
	pa := tHttpFutureISO()

	t.Run("default graduation is MANUAL", func(t *testing.T) {
		res, m, body := tTrialUpload(t, srv, "/api/trial-reels", nil, "publish_at", pa)
		if res.StatusCode != 202 {
			t.Fatalf("%d %s", res.StatusCode, body)
		}
		id, _ := m["id"].(string)
		if m["trial"] != true || m["graduation_strategy"] != "MANUAL" || m["share_to_feed"] != false {
			t.Fatalf("body = %s", body)
		}
		if p, _ := m["poll"].(string); p != "/api/trial-reels/"+id {
			t.Fatalf("poll = %q", p)
		}
		if loc := res.Header.Get("location"); loc != "/api/trial-reels/"+id {
			t.Fatalf("location = %q", loc)
		}
		r := getReel(appCtx, id)
		if r == nil || r.TrialStrategy == nil || *r.TrialStrategy != "MANUAL" || r.ShareToFeed != 0 {
			t.Fatalf("stored = %+v", r)
		}
	})

	t.Run("lowercase graduation is normalised", func(t *testing.T) {
		res, m, body := tTrialUpload(t, srv, "/api/trial-reels", nil, "publish_at", pa, "graduation", "ss_performance")
		if res.StatusCode != 202 {
			t.Fatalf("%d %s", res.StatusCode, body)
		}
		r := getReel(appCtx, m["id"].(string))
		if r == nil || r.TrialStrategy == nil || *r.TrialStrategy != "SS_PERFORMANCE" {
			t.Fatalf("stored = %+v", r)
		}
	})

	before := tTrialRowCount(t)
	for _, tc := range []struct{ name, key, val string }{
		{"bad graduation", "graduation", "bogus"},
		{"empty graduation", "graduation", ""},
		{"share_to_feed true", "share_to_feed", "true"},
		{"share_to_feed false", "share_to_feed", "false"},
		{"share_to_feed empty", "share_to_feed", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, _, body := tTrialUpload(t, srv, "/api/trial-reels", nil, "publish_at", pa, tc.key, tc.val)
			if res.StatusCode != 400 {
				t.Fatalf("%d %s, want 400", res.StatusCode, body)
			}
		})
	}
	if n := tTrialRowCount(t); n != before {
		t.Fatalf("rows %d -> %d: a rejected trial request inserted a row", before, n)
	}

	t.Run("container form carries trial_params and no share_to_feed", func(t *testing.T) {
		res, m, body := tTrialUpload(t, srv, "/api/trial-reels", nil)
		if res.StatusCode != 202 {
			t.Fatalf("%d %s", res.StatusCode, body)
		}
		id := m["id"].(string)
		r := tDataWaitStatus(t, id, 5*time.Second)
		if r.Status != "published" {
			t.Fatalf("status = %s (%s)", r.Status, strVal(r.Error))
		}
		forms := tTrialMediaForms(g)
		if len(forms) != 1 {
			t.Fatalf("container creates = %d, want 1", len(forms))
		}
		if _, has := forms[0]["share_to_feed"]; has {
			t.Fatalf("trial container has share_to_feed: %v", forms[0])
		}
		if got := forms[0]["trial_params"]; len(got) != 1 || got[0] != `{"graduation_strategy":"MANUAL"}` {
			t.Fatalf("trial_params = %v", got)
		}
		if r.ShareToFeed != 0 {
			t.Fatalf("stored share_to_feed = %d, want 0", r.ShareToFeed)
		}
	})
}

// (8) The normal route refuses every trial key, before anything else.
func TestTrialKeysRefusedOnNormalRoute(t *testing.T) {
	srv, _ := tTrialEnv(t)
	pa := tHttpFutureISO()
	for _, key := range []string{"graduation", "graduation_strategy", "trial", "trial_params"} {
		for _, extra := range [][]string{nil, {"account", "no-such-account"}} {
			kv := append([]string{"publish_at", pa, key, "MANUAL"}, extra...)
			res, _, body := tTrialUpload(t, srv, "/api/reels", nil, kv...)
			if res.StatusCode != 400 || !strings.Contains(body, key+" is only valid on POST /api/trial-reels") {
				t.Fatalf("%s extra=%v: %d %s", key, extra, res.StatusCode, body)
			}
		}
		// present-but-empty is still present
		res, _, body := tTrialUpload(t, srv, "/api/reels", nil, "publish_at", pa, key, "")
		if res.StatusCode != 400 {
			t.Fatalf("%s empty: %d %s", key, res.StatusCode, body)
		}
	}
	if n := tTrialRowCount(t); n != 0 {
		t.Fatalf("rows = %d, want 0", n)
	}
}

// (9) Scheduled caps are per queue, through the handler.
func TestTrialScheduledCapsThroughHandler(t *testing.T) {
	srv, _ := tTrialEnv(t)
	tDataWithConfig(t, func(c *Config) {
		c.MAX_SCHEDULED_PER_ACCOUNT = 10
		c.MAX_TRIAL_SCHEDULED_PER_ACCOUNT = 4
	})
	pa := tHttpFutureISO()
	for i := 1; i <= 4; i++ {
		res, _, body := tTrialUpload(t, srv, "/api/trial-reels", nil, "publish_at", pa)
		if res.StatusCode != 202 {
			t.Fatalf("trial %d: %d %s", i, res.StatusCode, body)
		}
	}
	res, m, body := tTrialUpload(t, srv, "/api/trial-reels", nil, "publish_at", pa)
	if res.StatusCode != 409 || m["code"] != "scheduled_limit" || m["queue"] != "trial" {
		t.Fatalf("5th trial: %d %s", res.StatusCode, body)
	}
	if e, _ := m["error"].(string); !strings.Contains(e, "scheduled trial reels") || m["scheduled_limit"].(float64) != 4 {
		t.Fatalf("5th trial wording: %s", body)
	}
	// The normal cap is independent: 5 more normal reels still schedule.
	for i := 1; i <= 5; i++ {
		res, _, body := tTrialUpload(t, srv, "/api/reels", nil, "publish_at", pa)
		if res.StatusCode != 202 {
			t.Fatalf("normal %d: %d %s", i, res.StatusCode, body)
		}
	}
}

// (9) account_busy carries the queue it refers to.
func TestTrialAccountBusyCarriesQueue(t *testing.T) {
	srv, _ := tTrialEnv(t)
	for _, tc := range []struct {
		base, queue string
		trial       bool
	}{{"/api/trial-reels", "trial", true}, {"/api/reels", "normal", false}} {
		bucket := bucketFor(tDataSlug, tc.trial)
		tTrialReserve(t, "busy-a-"+tc.queue, bucket)
		tTrialReserve(t, "busy-b-"+tc.queue, bucket)
		strategy := ""
		if tc.trial {
			strategy = "MANUAL"
		}
		for i := 0; i < 4; i++ {
			tTrialInsert(t, fmt.Sprintf("busyq-%s-%d", tc.queue, i), "queued", tTrialSlug(), strategy, 0)
		}
		res, m, body := tTrialUpload(t, srv, tc.base, nil)
		if res.StatusCode != 429 || m["code"] != "account_busy" || m["queue"] != tc.queue {
			t.Fatalf("%s: %d %s", tc.base, res.StatusCode, body)
		}
		if tc.trial {
			if e, _ := m["error"].(string); !strings.Contains(e, "trial publishes running") {
				t.Fatalf("trial busy wording: %s", body)
			}
		}
	}
}

// (9) Concurrent trial schedules never insert past the cap.
func TestTrialConcurrentScheduleInsertsExactlyCap(t *testing.T) {
	srv, _ := tTrialEnv(t)
	pa := tHttpFutureISO()
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[int]int{}
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, _, _ := tTrialUpload(t, srv, "/api/trial-reels", nil, "publish_at", pa)
			mu.Lock()
			codes[res.StatusCode]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	if codes[202] != 4 || codes[409] != 4 {
		t.Fatalf("status codes = %v, want 4x202 and 4x409", codes)
	}
	if n := countScheduledForAccount(appCtx, tDataSlug, true, true); n != 4 {
		t.Fatalf("trial scheduled = %d, want 4", n)
	}
	if n := countScheduledForAccount(appCtx, tDataSlug, true, false); n != 0 {
		t.Fatalf("normal scheduled = %d, want 0", n)
	}
}

// (12) One Idempotency-Key is never shared between a normal and a trial upload.
func TestTrialIdempotencyAcrossRoutes(t *testing.T) {
	srv, _ := tTrialEnv(t)
	pa := tHttpFutureISO() // fixed for every request below
	reused := func(res tHttpRes, body string) bool {
		return res.StatusCode == 422 && tTrialMap(body)["code"] == "idempotency_key_reused"
	}
	// share_to_feed=false on the normal side leaves the trial discriminator as the only difference.
	for _, order := range [][2]string{{"/api/reels", "/api/trial-reels"}, {"/api/trial-reels", "/api/reels"}} {
		key := map[string]string{"Idempotency-Key": "k-" + strings.ReplaceAll(order[0], "/", "_")}
		kvFor := func(base string) []string {
			kv := []string{"publish_at", pa}
			if base == "/api/reels" {
				kv = append(kv, "share_to_feed", "false")
			}
			return kv
		}
		res, _, body := tTrialUpload(t, srv, order[0], key, kvFor(order[0])...)
		if res.StatusCode != 202 {
			t.Fatalf("first %s: %d %s", order[0], res.StatusCode, body)
		}
		res, _, body = tTrialUpload(t, srv, order[1], key, kvFor(order[1])...)
		if !reused(res, body) {
			t.Fatalf("second %s: %d %s, want 422 idempotency_key_reused", order[1], res.StatusCode, body)
		}
	}
	// The same trial request replays; the replay points at the trial URLs.
	key := map[string]string{"Idempotency-Key": "k-trial-replay"}
	res, first, body := tTrialUpload(t, srv, "/api/trial-reels", key, "publish_at", pa)
	if res.StatusCode != 202 {
		t.Fatalf("first trial: %d %s", res.StatusCode, body)
	}
	id := first["id"].(string)
	res, m, body := tTrialUpload(t, srv, "/api/trial-reels", key, "publish_at", pa)
	if res.StatusCode != 200 || m["idempotent_replay"] != true || m["id"] != id {
		t.Fatalf("replay: %d %s", res.StatusCode, body)
	}
	if loc := res.Header.Get("location"); loc != "/api/trial-reels/"+id {
		t.Fatalf("replay location = %q", loc)
	}
	if p, _ := m["poll"].(string); p != "/api/trial-reels/"+id {
		t.Fatalf("replay poll = %q", p)
	}
	// A different graduation under the same key is a different upload.
	res, _, body = tTrialUpload(t, srv, "/api/trial-reels", key, "publish_at", pa, "graduation", "SS_PERFORMANCE")
	if !reused(res, body) {
		t.Fatalf("different graduation: %d %s, want 422", res.StatusCode, body)
	}
}

// (12) Non-trial fingerprints are byte-identical to the pre-change form.
func TestTrialNonTrialFingerprintUnchanged(t *testing.T) {
	base := []any{"acct", "hi", int64(5), nil, "reel.mp4", "11", nil, nil, true}
	trial := append(append([]any(nil), base...), "MANUAL")
	if idempotencyFingerprint(base) == idempotencyFingerprint(trial) {
		t.Fatal("trial fingerprint equals the normal one")
	}
	// The recorded normal-route end-to-end vector (see TestFingerprintPartsFromQuery) is checked
	// by TestFingerprintGolden / TestFingerprintPartsFromQuery, which this slice leaves untouched.
}
