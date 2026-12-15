package app

import (
	"encoding/base64"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// R4: notes use Date#toISOString (milliseconds, Z).
func TestScheduleNoteISO(t *testing.T) {
	srv := tHttpEnv(t)
	id := tHttpInsertScheduled(t, false)
	body := `{"publish_at":"` + tHttpFutureISO() + `"}`
	res, out := tHttpDo(t, srv, "POST", "/api/reels/"+id+"/schedule", tHttpMaster, strings.NewReader(body),
		map[string]string{"content-type": "application/json"})
	if res.StatusCode != 200 || !regexp.MustCompile(`"note":"Scheduled for \d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z\."`).MatchString(out) {
		t.Fatalf("%d %s", res.StatusCode, out)
	}
}

// R11: ffprobe error texts are the original ones.
func TestProbeErrorTextTS(t *testing.T) {
	_, err := parseProbe([]byte(`{"format":{},"streams":[{"codec_type":"audio"}]}`))
	if err == nil || err.Error() != "No video stream found in the file." {
		t.Fatalf("got %v", err)
	}
}

// R14: list parameters parse like JavaScript (presence, Number(), cursor shape).
func TestListParamsParity(t *testing.T) {
	srv := tHttpEnv(t)
	noV := base64.RawURLEncoding.EncodeToString([]byte(`{"m":"created","h":"0123456789abcdef","id":"` + strings.Repeat("a", 32) + `"}`))
	for q, want := range map[string]int{
		"account=":                       400,
		"limit=" + url.QueryEscape(" 5"): 200,
		"limit=5.0":                      200,
		"limit=1e2":                      200,
		"limit=0":                        400,
		"limit=5.5":                      400,
		"cursor=" + noV:                  400,
	} {
		res, body := tHttpDo(t, srv, "GET", "/api/reels?"+q, tHttpMaster, nil, nil)
		if res.StatusCode != want {
			t.Errorf("?%s: %d %s, want %d", q, res.StatusCode, body, want)
		}
	}
}

// R14: ?at= present but empty is a 400; at plus at_ms is "not both".
func TestFrameEmptyAt400(t *testing.T) {
	srv := tHttpEnv(t)
	id := tHttpInsertScheduled(t, true)
	for q, want := range map[string]string{"at=": "Pass ?at=", "at=&at_ms=5": "not both"} {
		res, body := tHttpDo(t, srv, "GET", "/api/reels/"+id+"/frame?"+q, tHttpMaster, nil, nil)
		if res.StatusCode != 400 || !strings.Contains(body, want) {
			t.Errorf("?%s: %d %s", q, res.StatusCode, body)
		}
	}
}

// R16: video_url / cover_url parse and normalise like WHATWG new URL().
func TestURLParseGolden(t *testing.T) {
	for raw, want := range map[string]string{
		"http://":                     "",
		"example.com/x.mp4":           "",
		"https:///nohost":             "",
		"HTTPS://Example.COM:443":     "https://example.com/",
		"http://a.b:8080/v.mp4?x=1&y": "http://a.b:8080/v.mp4?x=1&y",
		"https://a.b/c":               "https://a.b/c",
	} {
		u, ok := parseWebURL(raw)
		got := ""
		if ok {
			got = u.String()
		}
		if got != want {
			t.Errorf("parseWebURL(%q) = %q, want %q", raw, got, want)
		}
	}
	if u, ok := parseWebURL("ftp://x/y"); !ok || u.Scheme != "ftp" {
		t.Error("ftp URLs parse (then answer 'must be http(s)')")
	}
}

// R18: the log file line is `<toISOString> <level> <text>`.
func TestLogFormat(t *testing.T) {
	prev := logFile
	logFile = filepath.Join(t.TempDir(), "reel-drop.log")
	t.Cleanup(func() { logFile = prev })
	logWarn("hello %d", 1)
	b, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z warn hello 1\n$`).Match(b) {
		t.Fatalf("line %q", b)
	}
}
