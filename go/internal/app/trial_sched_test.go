package app

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

func tTrialStatuses(t *testing.T, ids ...string) string {
	t.Helper()
	var out []string
	for _, id := range ids {
		r := getReel(appCtx, id)
		if r == nil {
			out = append(out, id+"=nil")
			continue
		}
		out = append(out, id+"="+r.Status)
	}
	return strings.Join(out, ",")
}

// (2) Upload admission, scheduler ticks and retries running together never
// exceed the trial cap and never take a normal slot.
func TestTrialConcurrentAdmissionTickRetryRespectCap(t *testing.T) {
	srv, g := tTrialEnv(t)
	tTrialHold(g)
	trialBucket := bucketFor(tDataSlug, true)
	tTrialReserve(t, "normal-1", tDataSlug)
	tTrialReserve(t, "normal-2", tDataSlug)

	var mu sync.Mutex
	maxTrial, maxNormal := 0, 0
	beforeStartPublish = func(string) {
		tn, nn := activePublishCountFor(trialBucket), activePublishCountFor(tDataSlug)
		mu.Lock()
		if tn > maxTrial {
			maxTrial = tn
		}
		if nn > maxNormal {
			maxNormal = nn
		}
		mu.Unlock()
	}

	past := nowMs() - 1_000
	for i := 0; i < 4; i++ {
		tTrialInsert(t, fmt.Sprintf("sched-%d", i), "scheduled", tTrialSlug(), "MANUAL", past-int64(i))
		tTrialInsert(t, fmt.Sprintf("failed-%d", i), "failed", tTrialSlug(), "MANUAL", 0)
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			_, _, _ = tTrialUpload(t, srv, "/api/trial-reels", nil)
		}()
		go func() {
			defer wg.Done()
			schedulerTick(nowMs(), 0)
		}()
		go func(i int) {
			defer wg.Done()
			if i < 4 {
				retryReel(fmt.Sprintf("failed-%d", i), false)
			}
		}(i)
	}
	wg.Wait()

	mu.Lock()
	defer mu.Unlock()
	if maxTrial > capFor(trialBucket) {
		t.Fatalf("max trial publishes = %d, cap %d", maxTrial, capFor(trialBucket))
	}
	if maxNormal != 2 {
		t.Fatalf("normal bucket seen at %d, want exactly the 2 placeholders (a trial reel took a normal slot)", maxNormal)
	}
	if n := activePublishCountFor(trialBucket); n > 2 {
		t.Fatalf("trial bucket = %d at the end", n)
	}
	rows, _ := listReelsFiltered(appCtx, ReelFilter{Statuses: []string{"processing"}, Limit: 200})
	if len(rows) > 2 {
		t.Fatalf("%d reels in processing, cap is 2", len(rows))
	}
	if n := activePublishCountFor(tDataSlug); n != 2 {
		t.Fatalf("normal bucket = %d, want 2", n)
	}
}

// (3) claimGates keeps the cap bucket apart from the account slug: pins and DB
// writes only ever see the plain slug.
func TestTrialClaimGatesKeepSlugPlain(t *testing.T) {
	tTrialEnv(t)
	now := nowMs()
	past := now - 1_000
	master := "master"
	strategy := "MANUAL"

	t.Run("NULL-account trial reel on the default account", func(t *testing.T) {
		tTrialInsert(t, "null-s", "scheduled", nil, "MANUAL", past)
		tTrialInsert(t, "null-q", "queued", nil, "MANUAL", 0)
		reel := &Reel{ID: "null-s", Uploader: &master, TrialStrategy: &strategy}
		gate := claimGates(reel, true, true)
		if gate.Kind != "claim" || gate.CapBucket != tDataSlug+"#trial" || gate.Slug != tDataSlug {
			t.Fatalf("gate = %+v", gate)
		}
		if gate.Pin == nil || strings.Contains(*gate.Pin, "#") || *gate.Pin != tDataSlug {
			t.Fatalf("pin = %v", gate.Pin)
		}
		if !claimScheduledReel(appCtx, "null-s", now, gate.Pin) {
			t.Fatal("claimScheduledReel lost")
		}
		if !claimQueuedReel(appCtx, "null-q", now, gate.Pin) {
			t.Fatal("claimQueuedReel lost")
		}
		for _, id := range []string{"null-s", "null-q"} {
			r := getReel(appCtx, id)
			if r.Account == nil || *r.Account != tDataSlug || strings.Contains(*r.Account, "#") || r.Status != "processing" {
				t.Fatalf("%s: account=%v status=%s", id, r.Account, r.Status)
			}
		}
	})

	t.Run("normal NULL-account reel keeps the plain bucket", func(t *testing.T) {
		gate := claimGates(&Reel{ID: "n", Uploader: &master}, true, true)
		if gate.Kind != "claim" || gate.CapBucket != tDataSlug || gate.Slug != tDataSlug {
			t.Fatalf("gate = %+v", gate)
		}
	})

	t.Run("trial reel of an account removed from the manifest", func(t *testing.T) {
		gone := "gone-acct"
		tTrialInsert(t, "gone-s", "scheduled", &gone, "MANUAL", past)
		tTrialInsert(t, "gone-q", "queued", &gone, "MANUAL", 0)
		reel := &Reel{ID: "gone-s", Uploader: &master, Account: &gone, TrialStrategy: &strategy}
		gate := claimGates(reel, true, true)
		if gate.Kind != "claim" || gate.CapBucket != "gone-acct#trial" || gate.Slug != "gone-acct" {
			t.Fatalf("gate = %+v", gate)
		}
		if gate.Pin != nil {
			t.Fatalf("pin = %q, want nil", *gate.Pin)
		}
		if !claimScheduledReel(appCtx, "gone-s", now, gate.Pin) || !claimQueuedReel(appCtx, "gone-q", now, gate.Pin) {
			t.Fatal("claim lost")
		}
		for _, id := range []string{"gone-s", "gone-q"} {
			r := getReel(appCtx, id)
			if r.Account == nil || *r.Account != "gone-acct" {
				t.Fatalf("%s: account = %v", id, r.Account)
			}
		}
	})
}

// (4) retryReel of a failed trial reel keeps reels.account plain, reserves the
// trial bucket and creates the container with trial_params.
func TestTrialRetryKeepsAccountAndBucket(t *testing.T) {
	_, g := tTrialEnv(t)
	trialBucket := bucketFor(tDataSlug, true)
	var mu sync.Mutex
	var trialSeen, normalSeen []int
	beforeStartPublish = func(string) {
		mu.Lock()
		trialSeen = append(trialSeen, activePublishCountFor(trialBucket))
		normalSeen = append(normalSeen, activePublishCountFor(tDataSlug))
		mu.Unlock()
	}
	tTrialInsert(t, "retry-set", "failed", tTrialSlug(), "SS_PERFORMANCE", 0)
	tTrialInsert(t, "retry-null", "failed", nil, "MANUAL", 0)

	for _, id := range []string{"retry-set", "retry-null"} {
		res := retryReel(id, false)
		if !res.OK || res.Queued {
			t.Fatalf("retry %s = %+v", id, res)
		}
		r := tDataWaitStatus(t, id, 5*time.Second)
		if r.Status != "published" {
			t.Fatalf("%s status = %s (%s)", id, r.Status, strVal(r.Error))
		}
		if r.Account == nil || *r.Account != tDataSlug {
			t.Fatalf("%s account = %v, want %q", id, r.Account, tDataSlug)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(trialSeen) != 2 || trialSeen[0] != 1 || trialSeen[1] != 1 || normalSeen[0] != 0 || normalSeen[1] != 0 {
		t.Fatalf("reservation counts trial=%v normal=%v, want trial 1 each and normal 0", trialSeen, normalSeen)
	}
	forms := tTrialMediaForms(g)
	if len(forms) != 2 {
		t.Fatalf("container creates = %d, want 2", len(forms))
	}
	want := map[string]bool{`{"graduation_strategy":"SS_PERFORMANCE"}`: false, `{"graduation_strategy":"MANUAL"}`: false}
	for _, f := range forms {
		if _, has := f["share_to_feed"]; has {
			t.Fatalf("retry container has share_to_feed: %v", f)
		}
		if len(f["trial_params"]) == 1 {
			want[f["trial_params"][0]] = true
		}
	}
	for k, seen := range want {
		if !seen {
			t.Fatalf("no container carried trial_params %s: %v", k, forms)
		}
	}
}

// (4) A retry that has to queue is counted against the trial queue only.
func TestTrialRetryBusyIsTrialQueue(t *testing.T) {
	tTrialEnv(t)
	tTrialReserve(t, "t-a", bucketFor(tDataSlug, true))
	tTrialReserve(t, "t-b", bucketFor(tDataSlug, true))
	for i := 0; i < 4; i++ {
		tTrialInsert(t, fmt.Sprintf("tq-%d", i), "queued", tTrialSlug(), "MANUAL", 0)
	}
	tTrialInsert(t, "retry-busy", "failed", tTrialSlug(), "MANUAL", 0)
	res := retryReel("retry-busy", false)
	if res.OK || res.Status != 429 || res.Code != "account_busy" || res.Queue != "trial" {
		t.Fatalf("retry = %+v", res)
	}
	if !strings.Contains(res.Error, "trial publishes running") {
		t.Fatalf("wording: %s", res.Error)
	}
}

// (5) Trial and normal scheduled reels are claimed from separate buckets.
func TestTrialTickClaimsBothBuckets(t *testing.T) {
	_, g := tTrialEnv(t)
	tTrialHold(g)
	now := nowMs()
	for i := 0; i < 2; i++ {
		tTrialInsert(t, fmt.Sprintf("n%d", i), "scheduled", tTrialSlug(), "", now-5_000+int64(i))
		tTrialInsert(t, fmt.Sprintf("t%d", i), "scheduled", tTrialSlug(), "MANUAL", now-4_000+int64(i))
	}
	tTrialInsert(t, "t2", "scheduled", tTrialSlug(), "MANUAL", now-3_000)

	sum := schedulerTick(nowMs(), 0)
	if sum.Claimed != 4 {
		t.Fatalf("claimed = %d, want 4 (2 trial + 2 normal) — %s", sum.Claimed, tTrialStatuses(t, "n0", "n1", "t0", "t1", "t2"))
	}
	if n := activePublishCountFor(tDataSlug); n != 2 {
		t.Fatalf("normal bucket = %d, want 2", n)
	}
	if n := activePublishCountFor(tDataSlug + "#trial"); n != 2 {
		t.Fatalf("trial bucket = %d, want 2", n)
	}
	if r := getReel(appCtx, "t2"); r.Status != "scheduled" {
		t.Fatalf("3rd trial = %s, want held in scheduled", r.Status)
	}
	if sum := schedulerTick(nowMs(), 0); sum.Claimed != 0 {
		t.Fatalf("second tick claimed %d while both trial slots are busy", sum.Claimed)
	}
}

// (5) A full trial bucket holds trial reels but never blocks a normal one, and
// a full normal bucket never blocks a trial one.
func TestTrialBucketsAreIndependentInTick(t *testing.T) {
	_, g := tTrialEnv(t)
	tTrialHold(g)
	now := nowMs()

	tTrialReserve(t, "trial-busy-1", tDataSlug+"#trial")
	tTrialReserve(t, "trial-busy-2", tDataSlug+"#trial")
	tTrialInsert(t, "held-trial", "scheduled", tTrialSlug(), "MANUAL", now-3_000)
	tTrialInsert(t, "free-normal", "scheduled", tTrialSlug(), "", now-2_000)
	sum := schedulerTick(nowMs(), 0)
	if sum.Claimed != 1 || getReel(appCtx, "free-normal").Status != "processing" || getReel(appCtx, "held-trial").Status != "scheduled" {
		t.Fatalf("claimed=%d %s", sum.Claimed, tTrialStatuses(t, "free-normal", "held-trial"))
	}

	tTrialReserve(t, "normal-busy-1", tDataSlug)
	tTrialInsert(t, "blocked-normal", "scheduled", tTrialSlug(), "", now-1_500)
	// free-normal already holds 1 normal slot, so with normal-busy-1 the normal bucket is full.
	releaseActive("trial-busy-1")
	updateReelMap(appCtx, "held-trial", map[string]any{"status": "deleted"}) // so it does not take the freed slot
	tTrialInsert(t, "free-trial", "scheduled", tTrialSlug(), "MANUAL", now-1_000)
	sum = schedulerTick(nowMs(), 0)
	if getReel(appCtx, "free-trial").Status != "processing" {
		t.Fatalf("a full normal bucket blocked a trial reel: %s", tTrialStatuses(t, "free-trial", "blocked-normal"))
	}
	if getReel(appCtx, "blocked-normal").Status != "scheduled" {
		t.Fatalf("normal reel claimed past the normal cap: %s", tTrialStatuses(t, "blocked-normal"))
	}
}

// (6) An unrecognised trial_strategy fails before any container use.
func TestTrialBogusStrategyFailsWithoutGraphCall(t *testing.T) {
	_, g := tTrialEnv(t)
	for _, kept := range []bool{false, true} {
		id := fmt.Sprintf("bogus-%v", kept)
		tTrialInsert(t, id, "processing", tTrialSlug(), "bogus", 0)
		if kept {
			updateReelMap(appCtx, id, map[string]any{"ig_container_id": "cont-kept", "publish_sent_at": int64(0), "publish_marker_container": "cont-kept"})
		}
		processReel(id, bucketFor(tDataSlug, true))
		r := tDataWaitStatus(t, id, 5*time.Second)
		if r.Status != "failed" || !strings.Contains(strVal(r.Error), "Unknown trial strategy") {
			t.Fatalf("%s: status=%s error=%q", id, r.Status, strVal(r.Error))
		}
	}
	if n := g.Count("POST", "/media"); n != 0 {
		t.Fatalf("container creates = %d, want 0", n)
	}
	if n := g.Count("POST", "/media_publish"); n != 0 {
		t.Fatalf("media_publish calls = %d, want 0", n)
	}
	if calls := g.CallsSnapshot(); len(calls) != 0 {
		t.Fatalf("graph calls = %v, want none", calls)
	}
}
