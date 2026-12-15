package app

import (
	"strings"
	"testing"
	"time"
)

const tTrialReason = "trial reels may not be listed on the account"

var tTrialCont int

// tTrialSentReel: a reel with a container (registered on the fake with `status`)
// and a publish marker `sentAgoMs` in the past (-1 = marker 0 = not sent).
func tTrialSentReel(g *tDataFakeGraph, trial bool, status string, sentAgoMs int64) *Reel {
	tTrialCont++
	cont := "cont-trial-" + itoa(int64(tTrialCont))
	caption := "outcome caption " + cont
	g.mu.Lock()
	g.StatusSeq = []string{status}
	g.Containers[cont] = caption
	g.mu.Unlock()
	sent := nowMs() - sentAgoMs
	if sentAgoMs < 0 {
		sent = 0
	}
	r := &Reel{ID: cont, IgContainerID: &cont, PublishSentAt: &sent, PublishMarkerContainer: &cont,
		Caption: &caption, CreatedAt: nowMs() - 2*maxI64(sentAgoMs, 0) - 5_000, ShareToFeed: 1}
	if trial {
		s := "MANUAL"
		r.TrialStrategy = &s
		r.ShareToFeed = 0
	}
	return r
}

func maxI64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

// (7) resolveOutcome for trial reels.
func TestTrialResolveOutcome(t *testing.T) {
	_, g := tTrialEnv(t)
	act := *contextBySlug(tDataSlug)
	ig := func() (string, error) { return g.IG, nil }
	settle := config.CROSSCHECK_SETTLE_MS

	t.Run("FINISHED with a sent marker is unknown, inside and past the settle window", func(t *testing.T) {
		for _, ago := range []int64{1_000, settle + 120_000} {
			o := resolveOutcome(tTrialSentReel(g, true, "FINISHED", ago), act, true, ig)
			if o.Kind != "unknown" || !strings.Contains(o.Reason, tTrialReason) {
				t.Fatalf("sent %dms ago: %+v", ago, o)
			}
		}
		// Even a trial reel whose share_to_feed column is 1 takes the trial branch.
		r := tTrialSentReel(g, true, "FINISHED", settle+120_000)
		r.ShareToFeed = 1
		if o := resolveOutcome(r, act, true, ig); o.Kind != "unknown" || !strings.Contains(o.Reason, tTrialReason) {
			t.Fatalf("share_to_feed=1 trial: %+v", o)
		}
	})

	t.Run("contrast: a normal reel inside the settle window waits", func(t *testing.T) {
		o := resolveOutcome(tTrialSentReel(g, false, "FINISHED", 1_000), act, true, ig)
		if o.Kind != "wait" {
			t.Fatalf("normal inside window: %+v", o)
		}
		// Not asked to cross-check: the generic reason, for trial and normal alike.
		o = resolveOutcome(tTrialSentReel(g, true, "FINISHED", 1_000), act, false, ig)
		if o.Kind != "unknown" || o.Reason != "the publish may have been sent" {
			t.Fatalf("trial without cross-check: %+v", o)
		}
	})

	t.Run("marker 0 is not_sent", func(t *testing.T) {
		if o := resolveOutcome(tTrialSentReel(g, true, "FINISHED", -1), act, true, ig); o.Kind != "not_sent" {
			t.Fatalf("FINISHED marker 0: %+v", o)
		}
		if o := resolveOutcome(tTrialSentReel(g, true, "IN_PROGRESS", -1), act, true, ig); o.Kind != "not_sent" {
			t.Fatalf("IN_PROGRESS marker 0: %+v", o)
		}
	})

	t.Run("container states", func(t *testing.T) {
		for _, st := range []string{"ERROR", "EXPIRED"} {
			if o := resolveOutcome(tTrialSentReel(g, true, st, 5_000), act, true, ig); o.Kind != "new_container" {
				t.Fatalf("%s: %+v", st, o)
			}
		}
		if o := resolveOutcome(tTrialSentReel(g, true, "PUBLISHED", 5_000), act, true, ig); o.Kind != "live" {
			t.Fatalf("PUBLISHED: %+v", o)
		}
		if o := resolveOutcome(tTrialSentReel(g, true, "IN_PROGRESS", 5_000), act, true, ig); o.Kind != "wait" || o.RetryAfterS != 300 {
			t.Fatalf("IN_PROGRESS sent: %+v", o)
		}
	})

	t.Run("no container is a new container, a media id is live", func(t *testing.T) {
		s := "MANUAL"
		if o := resolveOutcome(&Reel{TrialStrategy: &s}, act, true, ig); o.Kind != "new_container" {
			t.Fatalf("no container: %+v", o)
		}
		media := "m1"
		if o := resolveOutcome(&Reel{TrialStrategy: &s, IgMediaID: &media}, act, true, ig); o.Kind != "live" {
			t.Fatalf("media id: %+v", o)
		}
	})
}

// (7) A normal reel's outcome does not change because a same-caption published
// trial reel is in the recent-posts list.
func TestTrialDoesNotChangeNormalOutcome(t *testing.T) {
	_, g := tTrialEnv(t)
	act := *contextBySlug(tDataSlug)
	ig := func() (string, error) { return g.IG, nil }
	tDataWithConfig(t, func(c *Config) { c.CROSSCHECK_SETTLE_MS = 1 })

	normal := tTrialSentReel(g, false, "FINISHED", 120_000)
	trialCaption := *normal.Caption // the published trial reel shares the caption
	stamp := time.UnixMilli(nowMs() - 100_000).UTC()
	permalink := "https://www.instagram.com/reel/trialcode/"

	// Baseline: nothing posted since the upload.
	if o := resolveOutcome(normal, act, true, ig); o.Kind != "not_sent" {
		t.Fatalf("baseline normal outcome: %+v", o)
	}

	// A published trial reel (same caption) is in the DB and in the recent list.
	tTrialInsert(t, "pub-trial", "processing", tTrialSlug(), "MANUAL", 0)
	updateReelMap(appCtx, "pub-trial", map[string]any{"status": "published", "caption": trialCaption, "permalink": permalink,
		"published_at": stamp.UnixMilli(), "ig_media_id": "media-pub-trial"})
	g.mu.Lock()
	g.Media = append(g.Media, map[string]any{"id": "edge-1", "caption": trialCaption, "media_product_type": "REELS",
		"timestamp": stamp.Format("2006-01-02T15:04:05+0000"), "permalink": permalink})
	g.mu.Unlock()

	o := resolveOutcome(normal, act, true, ig)
	// The recent list now holds a post with the normal reel's caption: the same
	// "unknown" the check always gave for a same-caption post; the trial rule does not apply.
	if o.Kind != "unknown" || !strings.Contains(o.Reason, "same caption") || strings.Contains(o.Reason, tTrialReason) {
		t.Fatalf("normal outcome with a same-caption trial post: %+v", o)
	}

	// A normal reel with a different caption: the trial post is a known reel, so it does not block.
	other := tTrialSentReel(g, false, "FINISHED", 120_000)
	if o := resolveOutcome(other, act, true, ig); o.Kind != "not_sent" {
		t.Fatalf("normal outcome next to a known trial post: %+v", o)
	}
}

func tTrialFailedSent(t *testing.T, g *tDataFakeGraph, id string) {
	t.Helper()
	tTrialInsert(t, id, "failed", tTrialSlug(), "MANUAL", 0)
	cont := "cont-" + id
	sent := nowMs() - 60_000
	g.mu.Lock()
	g.StatusSeq = []string{"FINISHED"}
	g.Containers[cont] = "cap-" + id
	g.mu.Unlock()
	updateReelMap(appCtx, id, map[string]any{"ig_container_id": cont, "publish_marker_container": cont, "publish_sent_at": sent})
}

// (7) Retry and DELETE refuse a sent trial reel; master ?force=1 overrides.
func TestTrialSentReelRetryAndDeleteRefusals(t *testing.T) {
	srv, g := tTrialEnv(t)

	id := newReelID()
	tTrialFailedSent(t, g, id)
	res, body := tHttpDo(t, srv, "POST", "/api/trial-reels/"+id+"/retry", tHttpMaster, nil, nil)
	if res.StatusCode != 409 || tTrialMap(body)["code"] != "outcome_unknown" || !strings.Contains(body, tTrialReason) {
		t.Fatalf("retry without force: %d %s", res.StatusCode, body)
	}
	if n := g.Count("POST", "/media_publish"); n != 0 {
		t.Fatalf("media_publish = %d after a refused retry", n)
	}
	res, body = tHttpDo(t, srv, "POST", "/api/trial-reels/"+id+"/retry?force=1", tHttpMaster, nil, nil)
	if res.StatusCode != 202 {
		t.Fatalf("retry with force: %d %s", res.StatusCode, body)
	}
	if r := tDataWaitStatus(t, id, 5*time.Second); r.Status != "published" {
		t.Fatalf("forced retry status = %s (%s)", r.Status, strVal(r.Error))
	}

	del := newReelID()
	tTrialFailedSent(t, g, del)
	res, body = tHttpDo(t, srv, "DELETE", "/api/trial-reels/"+del, tHttpMaster, nil, nil)
	if res.StatusCode != 409 || tTrialMap(body)["code"] != "outcome_unknown" || !strings.Contains(body, tTrialReason) {
		t.Fatalf("delete without force: %d %s", res.StatusCode, body)
	}
	if r := getReel(appCtx, del); r.Status == "deleted" {
		t.Fatal("a refused delete changed the reel")
	}
	res, body = tHttpDo(t, srv, "DELETE", "/api/trial-reels/"+del+"?force=1", tHttpMaster, nil, nil)
	if res.StatusCode != 200 || getReel(appCtx, del).Status != "deleted" {
		t.Fatalf("delete with force: %d %s", res.StatusCode, body)
	}
}

// (13) Agent notices mark trial reels only.
func TestTrialReelLineMarker(t *testing.T) {
	s, acct, up := "MANUAL", "acct-a", "agent-a"
	trial := &Reel{ID: "r1", Uploader: &up, Account: &acct, TrialStrategy: &s}
	normal := &Reel{ID: "r1", Uploader: &up, Account: &acct}
	if got := reelLine(trial); !strings.HasSuffix(got, " [trial]") || strings.Count(got, "[trial]") != 1 {
		t.Fatalf("trial line = %q", got)
	}
	if got := reelLine(normal); strings.Contains(got, "[trial]") || got != "r1 · agent-a · acct-a" {
		t.Fatalf("normal line = %q", got)
	}
	pa := int64(1_800_000_000_000)
	trial.PublishAt = &pa
	if got := reelLine(trial); !strings.HasSuffix(got, " [trial]") {
		t.Fatalf("scheduled trial line = %q", got)
	}
}
