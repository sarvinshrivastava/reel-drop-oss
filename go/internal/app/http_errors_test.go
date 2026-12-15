package app

import (
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// X21/H2 (R29): an unhandled panic answers a generic body; the detail goes
// to the redacted log only.
func TestPanic500BodyGeneric(t *testing.T) {
	srv := tHttpEnv(t)
	prev := testRouteHook
	testRouteHook = func(r *http.Request) {
		if r.URL.Path == "/api/stats" {
			panic("boom: /data/secret/path SELECT * FROM reels")
		}
	}
	t.Cleanup(func() { testRouteHook = prev })
	res, body := tHttpDo(t, srv, "GET", "/api/stats", tHttpMaster, nil, nil)
	if res.StatusCode != 500 {
		t.Fatalf("status %d, want 500", res.StatusCode)
	}
	if strings.TrimSpace(body) != `{"error":"Internal error"}` {
		t.Fatalf("body %q leaks detail", body)
	}
	lines, _ := logsSince(0, 1000)
	found := false
	for _, l := range lines {
		if strings.Contains(l.Text, "boom") {
			found = true
		}
	}
	if !found {
		t.Fatal("panic detail not logged")
	}
}

// X21: an upload that cannot be written answers without a filesystem path.
func TestUploadErrorHasNoPath(t *testing.T) {
	srv := tHttpEnv(t)
	if err := os.RemoveAll(config.VIDEOS_DIR); err != nil {
		t.Fatal(err)
	}
	path := "/api/reels?caption=hi&publish_at=" + tHttpFutureISO()
	res, body := tHttpDo(t, srv, "POST", path, tHttpMaster, strings.NewReader("video-bytes"), nil)
	if res.StatusCode != 500 {
		t.Fatalf("status %d (%s), want 500", res.StatusCode, body)
	}
	if strings.Contains(body, config.DATA_DIR) || strings.Contains(body, "/videos") {
		t.Fatalf("body %q leaks a path", body)
	}
}

// X13: the request-path ffprobe (frame preview, cover change) is killed at the
// frame timeout instead of pinning a frame slot forever.
func TestFrameProbeTimeout(t *testing.T) {
	srv := tHttpEnv(t)
	dir := config.DATA_DIR
	script := dir + "/slow-ffprobe"
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 30\n"), 0o700); err != nil { //nolint:gosec // test script
		t.Fatal(err)
	}
	prevBin, prevTimeout := ffprobeBin, frameTimeout
	ffprobeBin, frameTimeout = script, 300*time.Millisecond
	t.Cleanup(func() { ffprobeBin, frameTimeout = prevBin, prevTimeout })
	id := tHttpInsertScheduled(t, true)
	start := time.Now()
	res, body := tHttpDo(t, srv, "GET", "/api/reels/"+id+"/frame?at=1", tHttpMaster, nil, nil)
	if time.Since(start) > 5*time.Second {
		t.Fatalf("frame preview took %s: probe not bounded", time.Since(start))
	}
	if res.StatusCode != 500 || !strings.Contains(body, "frame extraction failed") {
		t.Fatalf("got %d %s", res.StatusCode, body)
	}
}

// tHttpInsertScheduled: a scheduled reel on the test account; withFile also
// writes its video file. Returns the id.
func tHttpInsertScheduled(t *testing.T, withFile bool) string {
	t.Helper()
	id := newReelID()
	name := id + ".mp4"
	caption, filename, slug := "c", "reel.mp4", tHttpSlug
	at := nowMs() + 3_600_000
	if err := insertReel(appCtx, ReelInsert{ID: id, Caption: &caption, Filename: &filename, StoredName: &name,
		Uploader: "master", Account: &slug, Status: "scheduled", PublishAt: &at}); err != nil {
		t.Fatal(err)
	}
	if withFile {
		if err := os.WriteFile(joinPath(config.VIDEOS_DIR, name), []byte("video"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return id
}
