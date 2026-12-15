package app

import (
	"net/url"
	"strings"
	"testing"
)

// X6: the caption limit is 2200 UTF-16 code units (JavaScript caption.length), not bytes.
func TestCaptionUTF16Boundary(t *testing.T) {
	srv := tHttpEnv(t)
	cases := []struct {
		name    string
		caption string
		want422 bool
	}{
		{"ascii 2200", strings.Repeat("a", 2200), false},
		{"ascii 2201", strings.Repeat("a", 2201), true},
		{"devanagari 2200", strings.Repeat("क", 2200), false}, // 3 bytes each in UTF-8
		{"devanagari 2201", strings.Repeat("क", 2201), true},
		{"emoji 1100", strings.Repeat("😀", 1100), false}, // 2 UTF-16 units each
		{"emoji 1101", strings.Repeat("😀", 1101), true},
	}
	for _, c := range cases {
		path := "/api/reels?caption=" + url.QueryEscape(c.caption) + "&publish_at=" + url.QueryEscape(tHttpFutureISO())
		res, body := tHttpDo(t, srv, "POST", path, tHttpMaster, strings.NewReader("video-bytes"), nil)
		got422 := res.StatusCode == 422 && strings.Contains(body, "Instagram allows at most 2200")
		if got422 != c.want422 {
			t.Errorf("%s: status %d body %s", c.name, res.StatusCode, body)
		}
	}
}

func TestUTF16Len(t *testing.T) {
	for s, want := range map[string]int{"": 0, "abc": 3, "क": 1, "😀": 2, "a😀क": 4} {
		if got := utf16Len(s); got != want {
			t.Errorf("utf16Len(%q) = %d, want %d", s, got, want)
		}
	}
}
