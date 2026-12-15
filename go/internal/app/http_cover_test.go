package app

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/platform/jsfmt"
)

func tHttpUploadScheduled(t *testing.T, extra string) (int, string) {
	t.Helper()
	srv := tHttpEnv(t)
	path := "/api/reels?caption=hi&publish_at=" + url.QueryEscape(tHttpFutureISO()) + extra
	res, body := tHttpDo(t, srv, "POST", path, tHttpMaster, strings.NewReader("video-bytes"), nil)
	return res.StatusCode, body
}

// X22: thumb_offset_ms follows JavaScript Number(): non-finite or negative → 422,
// never an int64 overflow; JS numeric forms like 1e3 are accepted.
func TestThumbOffsetNonFinite400(t *testing.T) {
	for raw, want := range map[string]int{
		"Infinity": 422, "-1": 422, "NaN": 422, "1e400": 422, "abc": 422, "1e300": 422,
		"1e3": 202, "1500.5": 202, " 2000 ": 202, "0x10": 202,
	} {
		status, body := tHttpUploadScheduled(t, "&thumb_offset_ms="+url.QueryEscape(raw))
		if status != want {
			t.Errorf("thumb_offset_ms=%q: status %d (%s), want %d", raw, status, body, want)
		}
	}
}

// X22: a huge cover_at must not overflow into a negative (accepted) offset.
func TestCoverAtOverflow400(t *testing.T) {
	status, body := tHttpUploadScheduled(t, "&cover_at=99999999999999999999")
	if status != 422 || !strings.Contains(body, "cover_at must be") {
		t.Fatalf("status %d (%s), want 422", status, body)
	}
}

// X19: a numeric JSON value sets the cover (String(v)); it must not reset it.
func TestCoverNumericJSON(t *testing.T) {
	srv := tHttpEnv(t)
	id := tHttpInsertScheduled(t, true)
	for body, wantS := range map[string]float64{`{"thumb_offset_ms": 1500}`: 1.5, `{"cover_at": 2.5}`: 2.5} {
		res, out := tHttpDo(t, srv, "POST", "/api/reels/"+id+"/cover", tHttpMaster, strings.NewReader(body),
			map[string]string{"content-type": "application/json"})
		if res.StatusCode != 200 {
			t.Fatalf("%s: status %d %s", body, res.StatusCode, out)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err)
		}
		if got["cover_at_s"] != wantS {
			t.Errorf("%s: cover_at_s = %v, want %v", body, got["cover_at_s"], wantS)
		}
	}
}

func TestJSFormat(t *testing.T) {
	for f, want := range map[float64]string{1500: "1500", 12.5: "12.5", 1e21: "1e+21", 1e-7: "1e-7", 0.000001: "0.000001", -3: "-3"} {
		if got := jsfmt.NumberString(f); got != want {
			t.Errorf("jsfmt.NumberString(%v) = %q, want %q", f, got, want)
		}
	}
	if got := isoMs(0); got != "1970-01-01T00:00:00.000Z" {
		t.Errorf("isoMs(0) = %q", got)
	}
	for s, want := range map[string]bool{"1e3": true, " 5 ": true, "0x1F": true, "": true, "1_000": false, "-0x10": false, "5px": false} {
		if _, ok := jsNumber(s); ok != want {
			t.Errorf("jsNumber(%q) ok=%v, want %v", s, ok, want)
		}
	}
}
