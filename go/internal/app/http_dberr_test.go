package app

import (
	"strings"
	"testing"
)

func tHttpExec(t *testing.T, sqlText string) {
	t.Helper()
	q, release := dbFor(appCtx)
	defer release()
	if _, err := q.ExecContext(appCtx, sqlText); err != nil {
		t.Fatal(err)
	}
}

// X18: a failed insert is a 500 (the error becomes a 500), never a 202 for a reel that
// does not exist, and leaves no file behind.
func TestInsertReelErrorIs500(t *testing.T) {
	srv := tHttpEnv(t)
	tHttpExec(t, "CREATE TRIGGER t_fail BEFORE INSERT ON reels BEGIN SELECT RAISE(ABORT, 'disk full'); END")
	res, body := tHttpDo(t, srv, "POST", tHttpUploadPath(), tHttpMaster, strings.NewReader("video-bytes"), nil)
	if res.StatusCode != 500 || strings.TrimSpace(body) != `{"error":"Internal error"}` {
		t.Fatalf("status %d %s", res.StatusCode, body)
	}
	if n := len(tHttpListVideos(t)); n != 0 {
		t.Fatalf("%d orphan files", n)
	}
}

// X18: /healthz/sched answers 503 {stalled:true} on a DB error, so the uptime monitor
// watchdog pages, instead of 200 tick_age_ms:null.
func TestHealthzSched503OnDBError(t *testing.T) {
	srv := tHttpEnv(t)
	tHttpExec(t, "DROP TABLE meta")
	res, body := tHttpDo(t, srv, "GET", "/healthz/sched", "", nil, nil)
	if res.StatusCode != 503 || !strings.Contains(body, `"stalled":true`) {
		t.Fatalf("status %d %s", res.StatusCode, body)
	}
}

// X18: a DB fault while reading a reel answers the generic 500 (getReel throws), not 404.
func TestGetReelDBFaultIs500(t *testing.T) {
	srv := tHttpEnv(t)
	tHttpExec(t, "ALTER TABLE reels RENAME COLUMN caption TO caption_broken")
	res, body := tHttpDo(t, srv, "GET", "/api/reels/0123456789abcdef0123456789abcdef", tHttpMaster, nil, nil)
	if res.StatusCode != 500 || strings.TrimSpace(body) != `{"error":"Internal error"}` {
		t.Fatalf("status %d %s", res.StatusCode, body)
	}
}
