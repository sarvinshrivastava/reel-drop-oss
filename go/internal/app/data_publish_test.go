package app

import (
	"context"
	"strings"
	"testing"
	"time"
)

const tDataSlug = "acct-a"
const tDataToken = "IGAAtesttoken0123456789abcdefABCDEF"

// tDataSetupAccount wires one manifest account (facebook route, pinned IG user
// id) to the fake Graph: test-mode base URL, an installed registry and a token
// in the holder. Package state it touches is restored in t.Cleanup.
func tDataSetupAccount(t *testing.T, g *tDataFakeGraph) IgAccountContext {
	t.Helper()
	tDataWithConfig(t, func(c *Config) {
		c.TEST_MODE = true
		c.GRAPH_BASE_URL_FACEBOOK = g.Srv.URL
		c.GRAPH_BASE_URL_INSTAGRAM = g.Srv.URL
		c.IG_REFRESH_URL = g.Srv.URL + "/refresh_access_token"
		c.CONTAINER_POLL_INTERVAL_MS = 10
		c.CONTAINER_POLL_TIMEOUT_MS = 5_000
		c.NTFY_TOPIC_OK, c.NTFY_TOPIC_FAIL, c.NTFY_TOPIC_AGENTS, c.NTFY_TOPIC_PLATFORM = "", "", "", ""
	})
	entry := ManifestEntry{Slug: tDataSlug, Label: tDataSlug, TokenKey: "IG_TOKEN_A", Login: LoginFacebook, IgUserID: g.IG, IsDefault: true}
	registryMu.Lock()
	prevReg, prevAt := regCached, regCachedAtMs
	regCached = &Registry{Mode: "manifest", Source: "cache", Accounts: []ManifestEntry{entry}, DefaultSlug: tDataSlug}
	regCachedAtMs = nowMs()
	registryMu.Unlock()
	tokenStatesMu.Lock()
	prevTokens := tokenStates
	tokenStates = map[string]*TokenState{}
	tokenStatesMu.Unlock()
	act := contextFor(entry)
	applyToken(tDataToken, nowMs(), false, act.TokenAccountCtx)
	t.Cleanup(func() {
		registryMu.Lock()
		regCached, regCachedAtMs = prevReg, prevAt
		registryMu.Unlock()
		tokenStatesMu.Lock()
		tokenStates = prevTokens
		tokenStatesMu.Unlock()
		activePublishesMu.Lock()
		activePublishes = map[string]string{}
		activePublishesMu.Unlock()
	})
	return act
}

func tDataStr(s string) *string { return &s }

// tDataInsertReel inserts a processing reel published from a video URL (no
// local file, so no ffprobe in the path).
func tDataInsertReel(t *testing.T, id, caption string) {
	t.Helper()
	slug := tDataSlug
	if err := insertReel(appCtx, ReelInsert{ID: id, Caption: tDataStr(caption), SourceURL: tDataStr("https://videos.example/" + id + ".mp4"),
		ShareToFeed: true, Uploader: "agent-a", Account: &slug, Status: "processing"}); err != nil {
		t.Fatalf("insertReel: %v", err)
	}
}

// tDataWaitStatus polls the reel until it leaves `processing` (or times out).
func tDataWaitStatus(t *testing.T, id string, d time.Duration) *Reel {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		r := getReel(appCtx, id)
		if r != nil && r.Status != "processing" && !isReelActive(id) {
			return r
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("reel %s still processing after %s", id, d)
	return nil
}

// TestPublishHappyPath: container → FINISHED → FULL-sync marker →
// media_publish → media id → permalink → published, with exactly one publish.
func TestPublishHappyPath(t *testing.T) {
	newTestDB(t)
	g := tDataNewFakeGraph(t)
	tDataSetupAccount(t, g)
	tDataInsertReel(t, "r-happy", "hello world")

	processReel("r-happy", tDataSlug)
	r := tDataWaitStatus(t, "r-happy", 5*time.Second)

	if r.Status != "published" {
		t.Fatalf("status = %s (error %v), want published", r.Status, strVal(r.Error))
	}
	if r.IgMediaID == nil || r.Permalink == nil || !strings.Contains(*r.Permalink, *r.IgMediaID) {
		t.Fatalf("media id %v / permalink %v not recorded", r.IgMediaID, r.Permalink)
	}
	if r.PublishSentAt == nil || *r.PublishSentAt <= 0 || strVal(r.PublishMarkerContainer) != strVal(r.IgContainerID) {
		t.Fatalf("publish marker not written: sent_at=%v marker=%v container=%v", r.PublishSentAt, r.PublishMarkerContainer, r.IgContainerID)
	}
	if n := g.Count("POST", "/media_publish"); n != 1 {
		t.Fatalf("media_publish calls = %d, want exactly 1", n)
	}
	if n := g.Count("POST", "/media"); n != 1 {
		t.Fatalf("container creates = %d, want 1", n)
	}
}

// Container ERROR fails the reel with a readable, redacted reason and never publishes.
func TestPublishContainerErrorFails(t *testing.T) {
	newTestDB(t)
	g := tDataNewFakeGraph(t)
	g.StatusSeq = []string{"ERROR"}
	tDataSetupAccount(t, g)
	tDataInsertReel(t, "r-err", "bad video")

	processReel("r-err", tDataSlug)
	r := tDataWaitStatus(t, "r-err", 5*time.Second)
	if r.Status != "failed" {
		t.Fatalf("status = %s, want failed", r.Status)
	}
	if e := strVal(r.Error); !strings.Contains(e, "could not process the video") || strings.Contains(e, tDataToken) {
		t.Fatalf("error = %q", e)
	}
	if n := g.Count("POST", "/media_publish"); n != 0 {
		t.Fatalf("media_publish calls = %d, want 0", n)
	}
}

// TestRetryPublishesOnce: a failure before any container is safe to retry;
// the retry admits the reel and publishes it exactly once.
func TestRetryPublishesOnce(t *testing.T) {
	newTestDB(t)
	g := tDataNewFakeGraph(t)
	g.Fail["/media"] = 400 // container create (and listing) fail
	tDataSetupAccount(t, g)
	tDataInsertReel(t, "r-retry", "retry me")

	processReel("r-retry", tDataSlug)
	if r := tDataWaitStatus(t, "r-retry", 5*time.Second); r.Status != "failed" || r.IgContainerID != nil {
		t.Fatalf("first attempt: status=%s container=%v, want failed with no container", r.Status, r.IgContainerID)
	}

	g.mu.Lock()
	delete(g.Fail, "/media")
	g.mu.Unlock()
	res := retryReel("r-retry", false)
	if !res.OK || res.Queued {
		t.Fatalf("retryReel = %+v, want OK and not queued", res)
	}
	r := tDataWaitStatus(t, "r-retry", 5*time.Second)
	if r.Status != "published" {
		t.Fatalf("after retry status = %s (%s)", r.Status, strVal(r.Error))
	}
	if n := g.Count("POST", "/media_publish"); n != 1 {
		t.Fatalf("media_publish calls = %d, want exactly 1", n)
	}
}

// TestBootResolverNoDoublePublish: the process died after media_publish was
// sent (Meta committed it) but before the media id was written. The boot
// resolver must flag the reel instead of resuming it, and a retry must refuse
// while a post with the same caption exists — never a second media_publish.
func TestBootResolverNoDoublePublish(t *testing.T) {
	newTestDB(t)
	g := tDataNewFakeGraph(t)
	g.StatusSeq = []string{"FINISHED"}
	tDataSetupAccount(t, g)
	tDataWithConfig(t, func(c *Config) { c.CROSSCHECK_SETTLE_MS = 1 })

	const caption = "already live"
	tDataInsertReel(t, "r-crash", caption)
	sentAt := nowMs() - 120_000
	updateReelMap(appCtx, "r-crash", map[string]any{
		"ig_container_id": "cont-crash", "publish_marker_container": "cont-crash", "publish_sent_at": sentAt,
		"created_at": sentAt - 1_000,
	})
	g.mu.Lock()
	g.Containers["cont-crash"] = caption
	g.Media = append(g.Media, map[string]any{
		"id": "media-crash", "caption": caption, "media_product_type": "REELS",
		"timestamp": time.UnixMilli(sentAt + 5_000).UTC().Format("2006-01-02T15:04:05+0000"),
		"permalink": "https://www.instagram.com/reel/media-crash/",
	})
	g.mu.Unlock()

	convertOrphanedProcessing(nowMs())
	r := getReel(appCtx, "r-crash")
	if r.Status != "failed" || !strings.Contains(strVal(r.Error), "may have reached Instagram") {
		t.Fatalf("after boot resolver: status=%s error=%q", r.Status, strVal(r.Error))
	}

	res := retryReel("r-crash", false)
	if res.OK || res.Status != 409 {
		t.Fatalf("retryReel = %+v, want a 409 refusal", res)
	}
	if n := g.Count("POST", "/media_publish"); n != 0 {
		t.Fatalf("media_publish calls = %d, want 0 (the reel is already live)", n)
	}
}

// TestPublishWritesSurviveShutdownCancel: the loop context is cancelled while
// media_publish is in flight; the media id and published status must still
// be written (DB statements never see cancellation, plan §2.1).
func TestPublishWritesSurviveShutdownCancel(t *testing.T) {
	newTestDB(t)
	g := tDataNewFakeGraph(t)
	g.PublishMode = "commit-hold"
	tDataSetupAccount(t, g)
	tDataInsertReel(t, "r-cancel", "cancel during publish")

	prevLoop := loopCtx
	ctx, cancel := context.WithCancel(context.Background())
	loopCtx = ctx
	t.Cleanup(func() { loopCtx = prevLoop })

	processReel("r-cancel", tDataSlug)
	g.WaitHolding(t, 5*time.Second)
	cancel()
	g.Release()

	r := tDataWaitStatus(t, "r-cancel", 5*time.Second)
	if r.Status != "published" || r.IgMediaID == nil {
		t.Fatalf("status=%s media=%v error=%q, want published with a media id", r.Status, r.IgMediaID, strVal(r.Error))
	}
	if n := g.Count("POST", "/media_publish"); n != 1 {
		t.Fatalf("media_publish calls = %d, want 1", n)
	}
}
