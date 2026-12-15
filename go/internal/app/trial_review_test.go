package app

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// tTrialInsertBy inserts a video_url reel uploaded by `uploader` on the fake account.
func tTrialInsertBy(t *testing.T, id, status, uploader, strategy string, publishAt int64) {
	t.Helper()
	caption, src := "cap-"+id, "https://videos.example/"+id+".mp4"
	r := ReelInsert{ID: id, Caption: &caption, SourceURL: &src, Uploader: uploader, Account: tTrialSlug(), Status: status, ShareToFeed: strategy == ""}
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

// tTrialSettle: before the config is restored, release a held publish and wait
// for every fire-and-forget goroutine (ntfy pages, audit notices) that reads it.
func tTrialSettle(t *testing.T, g *tDataFakeGraph) {
	t.Helper()
	t.Cleanup(func() {
		g.Release()
		drainActivePublishes(5_000)
		done := make(chan struct{})
		go func() { bg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})
}

// (1) A queued trial reel is promoted from the trial bucket only; a full normal
// bucket never holds it, a full trial bucket never blocks a queued normal reel.
func TestTrialTickPromotesQueuedTrialReel(t *testing.T) {
	trialBucket := tDataSlug + "#trial"

	t.Run("trial bucket free", func(t *testing.T) {
		_, g := tTrialEnv(t)
		tTrialSettle(t, g)
		tTrialHold(g)
		tTrialInsert(t, "q-trial", "queued", tTrialSlug(), "MANUAL", 0)
		sum := schedulerTick(nowMs(), 0)
		if sum.QueuedClaimed != 1 || getReel(appCtx, "q-trial").Status != "processing" {
			t.Fatalf("queuedClaimed=%d %s", sum.QueuedClaimed, tTrialStatuses(t, "q-trial"))
		}
		if n := activePublishCountFor(trialBucket); n != 1 {
			t.Fatalf("trial bucket = %d, want 1", n)
		}
		if n := activePublishCountFor(tDataSlug); n != 0 {
			t.Fatalf("normal bucket = %d, want 0", n)
		}
		if r := getReel(appCtx, "q-trial"); r.Account == nil || *r.Account != tDataSlug || r.TrialStrategy == nil {
			t.Fatalf("account=%v strategy=%v", r.Account, r.TrialStrategy)
		}
	})

	t.Run("normal bucket full", func(t *testing.T) {
		_, g := tTrialEnv(t)
		tTrialSettle(t, g)
		tTrialHold(g)
		tTrialReserve(t, "n-busy-1", tDataSlug)
		tTrialReserve(t, "n-busy-2", tDataSlug)
		tTrialInsert(t, "q-trial", "queued", tTrialSlug(), "MANUAL", 0)
		sum := schedulerTick(nowMs(), 0)
		if sum.QueuedClaimed != 1 || getReel(appCtx, "q-trial").Status != "processing" {
			t.Fatalf("queuedClaimed=%d %s", sum.QueuedClaimed, tTrialStatuses(t, "q-trial"))
		}
		if n := activePublishCountFor(trialBucket); n != 1 {
			t.Fatalf("trial bucket = %d, want 1", n)
		}
		if n := activePublishCountFor(tDataSlug); n != 2 {
			t.Fatalf("normal bucket = %d, want the 2 placeholders", n)
		}
		releaseActive("n-busy-1")
		releaseActive("n-busy-2")
	})

	t.Run("trial bucket full", func(t *testing.T) {
		_, g := tTrialEnv(t)
		tTrialSettle(t, g)
		tTrialHold(g)
		tTrialReserve(t, "t-busy-1", trialBucket)
		tTrialReserve(t, "t-busy-2", trialBucket)
		tTrialInsert(t, "q-trial", "queued", tTrialSlug(), "MANUAL", 0)
		tTrialInsert(t, "q-normal", "queued", tTrialSlug(), "", 0)
		sum := schedulerTick(nowMs(), 0)
		if sum.QueuedClaimed != 1 {
			t.Fatalf("queuedClaimed=%d %s", sum.QueuedClaimed, tTrialStatuses(t, "q-trial", "q-normal"))
		}
		if st := getReel(appCtx, "q-trial").Status; st != "queued" {
			t.Fatalf("trial reel = %s, want held in queued", st)
		}
		if st := getReel(appCtx, "q-normal").Status; st != "processing" {
			t.Fatalf("normal reel = %s, want processing", st)
		}
		if n := activePublishCountFor(trialBucket); n != 2 {
			t.Fatalf("trial bucket = %d, want 2", n)
		}
		if n := activePublishCountFor(tDataSlug); n != 1 {
			t.Fatalf("normal bucket = %d, want 1", n)
		}
		releaseActive("t-busy-1")
		releaseActive("t-busy-2")
	})
}

// (2) The trial-prefix by-id routes serve an owned trial reel; the normal GET
// serves the same id too (documented asymmetry: only the trial prefix hides non-trial reels).
func TestTrialPrefixByIDRoutesPositive(t *testing.T) {
	srv, g := tTrialEnv(t)
	tTrialSettle(t, g)
	agent := tTrialAgent(t, srv, "owner-bot", tDataSlug)
	jsonHdr := map[string]string{"content-type": "application/json"}
	first := nowMs() + 1_800_000
	id := newReelID()
	tTrialInsertBy(t, id, "scheduled", "owner-bot", "SS_PERFORMANCE", first)
	base := "/api/trial-reels/" + id

	res, body := tHttpDo(t, srv, "GET", base, agent, nil, nil)
	m := tTrialMap(body)
	if res.StatusCode != 200 || m["id"] != id || m["trial"] != true || m["poll"] != base || m["graduation_strategy"] != "SS_PERFORMANCE" {
		t.Fatalf("GET %s: %d %s", base, res.StatusCode, body)
	}

	res, body = tHttpDo(t, srv, "POST", base+"/schedule", agent, strings.NewReader(`{"publish_at":"`+tHttpFutureISO()+`"}`), jsonHdr)
	m = tTrialMap(body)
	if res.StatusCode != 200 || m["trial"] != true || m["poll"] != base {
		t.Fatalf("schedule: %d %s", res.StatusCode, body)
	}
	r := getReel(appCtx, id)
	if r.TrialStrategy == nil || r.Status != "scheduled" || i64Val(r.PublishAt) == first || i64Val(r.PublishAt) <= first {
		t.Fatalf("after reschedule: strategy=%v status=%s publish_at=%d (was %d)", r.TrialStrategy, r.Status, i64Val(r.PublishAt), first)
	}
	if n := countScheduledForAccount(appCtx, tDataSlug, true, true); n != 1 {
		t.Fatalf("trial scheduled count = %d, want 1", n)
	}
	if n := countScheduledForAccount(appCtx, tDataSlug, true, false); n != 0 {
		t.Fatalf("normal scheduled count = %d, want 0", n)
	}

	res, body = tHttpDo(t, srv, "POST", base+"/cover", agent, strings.NewReader(`{"cover_at":"1.5"}`), jsonHdr)
	m = tTrialMap(body)
	if res.StatusCode != 200 || m["cover_at_s"] != 1.5 || m["trial"] != true {
		t.Fatalf("cover_at: %d %s", res.StatusCode, body)
	}
	res, body = tHttpDo(t, srv, "POST", base+"/cover", agent, strings.NewReader(`{"reset":true}`), jsonHdr)
	m = tTrialMap(body)
	if res.StatusCode != 200 || m["cover_at_s"] != nil || m["trial"] != true {
		t.Fatalf("cover reset: %d %s", res.StatusCode, body)
	}

	// video_url reel: no local file on either route.
	res, body = tHttpDo(t, srv, "GET", base+"/frame?at=1", agent, nil, nil)
	nres, nbody := tHttpDo(t, srv, "GET", "/api/reels/"+id+"/frame?at=1", agent, nil, nil)
	if res.StatusCode != 409 || nres.StatusCode != res.StatusCode || nbody != body {
		t.Fatalf("frame trial=%d %s normal=%d %s", res.StatusCode, body, nres.StatusCode, nbody)
	}

	res, body = tHttpDo(t, srv, "GET", "/api/reels/"+id, agent, nil, nil)
	m = tTrialMap(body)
	if res.StatusCode != 200 || m["id"] != id || m["poll"] != base {
		t.Fatalf("GET /api/reels/<trial id>: %d %s", res.StatusCode, body)
	}
}

// (3) Boot resume: trial and normal orphans return to `queued` and the next tick
// claims each from its own bucket.
func TestTrialBootResumeUsesOwnBuckets(t *testing.T) {
	_, g := tTrialEnv(t)
	tTrialSettle(t, g)
	tTrialHold(g)
	tTrialInsert(t, "orph-trial", "processing", tTrialSlug(), "SS_PERFORMANCE", 0)
	tTrialInsert(t, "orph-normal", "processing", tTrialSlug(), "", 0)

	convertOrphanedProcessing(nowMs())
	for _, id := range []string{"orph-trial", "orph-normal"} {
		if st := getReel(appCtx, id).Status; st != "queued" {
			t.Fatalf("%s = %s, want queued", id, st)
		}
	}
	if r := getReel(appCtx, "orph-trial"); r.TrialStrategy == nil || *r.TrialStrategy != "SS_PERFORMANCE" {
		t.Fatalf("trial_strategy lost: %v", r.TrialStrategy)
	}
	if r := getReel(appCtx, "orph-normal"); r.TrialStrategy != nil {
		t.Fatalf("normal reel gained trial_strategy %q", *r.TrialStrategy)
	}

	sum := schedulerTick(nowMs(), 0)
	if sum.QueuedClaimed != 2 {
		t.Fatalf("queuedClaimed=%d %s", sum.QueuedClaimed, tTrialStatuses(t, "orph-trial", "orph-normal"))
	}
	if n := activePublishCountFor(tDataSlug + "#trial"); n != 1 {
		t.Fatalf("trial bucket = %d, want 1", n)
	}
	if n := activePublishCountFor(tDataSlug); n != 1 {
		t.Fatalf("normal bucket = %d, want 1", n)
	}
	if !isReelActive("orph-trial") || !isReelActive("orph-normal") {
		t.Fatal("a resumed reel holds no slot")
	}
}

// (4) Trial intent never slips through on the normal route in any letter case,
// and the trial route refuses share_to_feed and a repeated graduation.
func TestTrialIntentGuards(t *testing.T) {
	srv, g := tTrialEnv(t)
	tTrialSettle(t, g)

	for _, kv := range [][2]string{
		{"Trial", "1"}, {"TRIAL_PARAMS", "x"}, {"Graduation", "MANUAL"}, {"Graduation_Strategy", "MANUAL"},
	} {
		res, _, body := tTrialUpload(t, srv, "/api/reels", nil, kv[0], kv[1])
		if res.StatusCode != 400 || !strings.Contains(body, kv[0]) || !strings.Contains(body, "only valid on POST /api/trial-reels") {
			t.Errorf("POST /api/reels ?%s=%s: %d %s", kv[0], kv[1], res.StatusCode, body)
		}
	}
	res, _, body := tTrialUpload(t, srv, "/api/trial-reels", nil, "Share_To_Feed", "true")
	if res.StatusCode != 400 || !strings.Contains(body, "share_to_feed") {
		t.Errorf("trial Share_To_Feed: %d %s", res.StatusCode, body)
	}
	res, _, body = tTrialUpload(t, srv, "/api/trial-reels", nil, "graduation", "MANUAL", "graduation", "SS_PERFORMANCE")
	if res.StatusCode != 400 || !strings.Contains(body, "graduation must be given exactly once") {
		t.Errorf("repeated graduation: %d %s", res.StatusCode, body)
	}
	for _, kv := range [][]string{
		{"graduation", "MANUAL", "Graduation", "SS_PERFORMANCE"}, // repeated across letter cases
	} {
		res, _, body = tTrialUpload(t, srv, "/api/trial-reels", nil, kv...)
		if res.StatusCode != 400 || !strings.Contains(body, "exactly once") {
			t.Errorf("mixed-case repeated graduation %v: %d %s", kv, res.StatusCode, body)
		}
	}
	// A ';'-separated graduation pair never reaches URL.Query(): refused, not silently defaulted to MANUAL.
	{
		res, _ := tHttpDo(t, srv, "POST", "/api/trial-reels?caption=x&video_url=https://videos.example/a.mp4&graduation=SS_PERFORMANCE;x=1", tHttpMaster, nil, nil)
		if res.StatusCode != 400 {
			t.Errorf("';'-split graduation: status %d, want 400", res.StatusCode)
		}
	}
	if n := tTrialRowCount(t); n != 0 {
		t.Fatalf("%d rows inserted by refused requests", n)
	}

	id := newReelID()
	tTrialInsert(t, id, "failed", tTrialSlug(), "MANUAL", 0)
	for _, p := range []string{"/api/trial-reelsX", "/api/trial-reelsX/" + id, "/api/trial-reels-x"} {
		for _, method := range []string{"GET", "POST"} {
			res, body := tHttpDo(t, srv, method, p, tHttpMaster, nil, nil)
			if res.StatusCode != 404 || strings.Contains(body, id) {
				t.Errorf("%s %s: %d %s, want an unrouted 404", method, p, res.StatusCode, body)
			}
		}
	}
	if n := tTrialRowCount(t); n != 1 {
		t.Fatalf("rows = %d, want the 1 seeded", n)
	}

	// A capitalised graduation key is honoured, not silently replaced by the MANUAL default.
	res, _, body = tTrialUpload(t, srv, "/api/trial-reels", nil, "Graduation", "ss_performance")
	if res.StatusCode != 202 || tTrialMap(body)["graduation_strategy"] != "SS_PERFORMANCE" {
		t.Errorf("?Graduation=ss_performance: %d %s, want 202 SS_PERFORMANCE", res.StatusCode, body)
	}
}

// (5) A scheduled trial upload that passes the pre-check but loses the cap race
// during the insert answers 409 scheduled_limit with queue=trial. The race is
// forced deterministically: the body streams from a pipe, the queue is filled
// while the server waits for the body, then the body ends.
func TestTrialScheduledInsertLosesCapRace(t *testing.T) {
	srv, g := tTrialEnv(t)
	tTrialSettle(t, g)
	pa := tHttpFutureISO()
	pr, pw := io.Pipe()
	type out struct {
		res  tHttpRes
		body string
		err  error
	}
	done := make(chan out, 1)
	go func() {
		// No t.Fatal off the test goroutine: transport errors travel back through `done`.
		req, err := http.NewRequest("POST", srv.URL+tTrialPath("/api/trial-reels", "caption", "race", "publish_at", pa), pr)
		if err != nil {
			done <- out{err: err}
			return
		}
		req.Header.Set("Authorization", "Bearer "+tHttpMaster)
		resp, err := srv.Client().Do(req)
		if err != nil {
			done <- out{err: err}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		done <- out{res: tHttpRes{StatusCode: resp.StatusCode, Header: resp.Header}, body: string(b)}
	}()
	t.Cleanup(func() { _ = pw.Close() })
	if _, err := pw.Write([]byte("video-bytes-1")); err != nil {
		t.Fatal(err)
	}
	// The upload file exists once the server is past the count pre-check and reading the body.
	deadline := time.Now().Add(5 * time.Second)
	for {
		ents, _ := os.ReadDir(config.VIDEOS_DIR)
		if len(ents) > 0 {
			break
		}
		if time.Now().After(deadline) {
			_ = pw.Close()
			t.Fatal("server never started reading the body")
		}
		time.Sleep(5 * time.Millisecond)
	}
	later := nowMs() + 3_600_000
	for i := 0; i < 4; i++ {
		tTrialInsert(t, fmt.Sprintf("fill-%d", i), "scheduled", tTrialSlug(), "MANUAL", later+int64(i))
	}
	_, _ = pw.Write([]byte("video-bytes-2"))
	_ = pw.Close()

	var o out
	select {
	case o = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("upload did not finish")
	}
	if o.err != nil {
		t.Fatal(o.err)
	}
	m := tTrialMap(o.body)
	if o.res.StatusCode != 409 || m["code"] != "scheduled_limit" || m["queue"] != "trial" {
		t.Fatalf("lost-race upload: %d %s", o.res.StatusCode, o.body)
	}
	if n := tTrialRowCount(t); n != 4 {
		t.Fatalf("rows = %d, want the 4 fillers only", n)
	}
	if ents, _ := os.ReadDir(config.VIDEOS_DIR); len(ents) != 0 {
		t.Fatalf("%d leftover upload files", len(ents))
	}
}

// (6) A trial reel whose uploader lost access is revoked against the PLAIN slug
// and failed with the access-removed error (scheduled and queued alike).
func TestTrialAccessRemoved(t *testing.T) {
	srv, g := tTrialEnv(t)
	tTrialSettle(t, g)
	tTrialHold(g)
	tTrialAgent(t, srv, "gone-bot", tDataSlug)
	tTrialInsertBy(t, "rev-sched", "scheduled", "gone-bot", "MANUAL", nowMs()-1_000)
	tTrialInsertBy(t, "rev-queued", "queued", "gone-bot", "MANUAL", 0)

	// While the agent has access the gate claims from the trial bucket.
	if gate := claimGates(getReel(appCtx, "rev-sched"), true, true); gate.Kind != "claim" || gate.CapBucket != tDataSlug+"#trial" {
		t.Fatalf("before revoke: %+v", gate)
	}
	res, body := tHttpDo(t, srv, "DELETE", "/api/agents/gone-bot", tHttpMaster, nil, nil)
	if res.StatusCode != 200 {
		t.Fatalf("revoke agent: %d %s", res.StatusCode, body)
	}

	gate := claimGates(getReel(appCtx, "rev-sched"), true, true)
	if gate.Kind != "revoke" || gate.Account != tDataSlug || strings.Contains(gate.Account, "#") || gate.Uploader != "gone-bot" {
		t.Fatalf("gate = %+v", gate)
	}
	sum := schedulerTick(nowMs(), 0)
	if sum.Revoked != 2 || sum.Claimed != 0 || sum.QueuedClaimed != 0 {
		t.Fatalf("tick = %+v", sum)
	}
	want := revokedError("gone-bot", tDataSlug)
	for _, id := range []string{"rev-sched", "rev-queued"} {
		r := getReel(appCtx, id)
		if r.Status != "failed" || strVal(r.Error) != want || strings.Contains(strVal(r.Error), "#") {
			t.Fatalf("%s: status=%s error=%q, want failed %q", id, r.Status, strVal(r.Error), want)
		}
	}
	if n := activePublishCountFor(tDataSlug+"#trial") + activePublishCountFor(tDataSlug); n != 0 {
		t.Fatalf("a revoked reel took a slot (%d)", n)
	}
}
