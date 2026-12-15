package app

import (
	"errors"
	"math"
	"net/http/httptest"
	"strings"
	"testing"
)

// X6: comment length is measured in UTF-16 code units like JavaScript message.length.
func TestCommentUTF16Boundary(t *testing.T) {
	cases := []struct {
		name string
		msg  string
		ok   bool
	}{
		{"ascii 2200", strings.Repeat("a", 2200), true},
		{"ascii 2201", strings.Repeat("a", 2201), false},
		{"devanagari 2200 (6600 bytes)", strings.Repeat("क", 2200), true},
		{"devanagari 2201", strings.Repeat("क", 2201), false},
		{"emoji 1100 (2200 units)", strings.Repeat("😀", 1100), true},
		{"emoji 1101 (2202 units)", strings.Repeat("😀", 1101), false},
	}
	for _, c := range cases {
		_, res := validateMessage(c.msg)
		if (res == nil) != c.ok {
			t.Fatalf("%s: accepted=%v, want %v (%v)", c.name, res == nil, c.ok, res)
		}
	}
	_, res := validateMessage(strings.Repeat("😀", 1101))
	if !strings.Contains(res.Body["error"].(string), "2202 characters") {
		t.Fatalf("error text counts UTF-16 units like TS: %v", res.Body["error"])
	}
}

// R13: limit and account_id parse like JavaScript Number(); present-but-empty is 0.
func TestIgParseParity(t *testing.T) {
	num := []struct {
		in   string
		want float64
	}{{"5", 5}, {"05", 5}, {"5.0", 5}, {" 5 ", 5}, {"1e1", 10}, {"0x10", 16}, {"", 0}, {"+5", 5}, {"-3", -3}, {"Infinity", math.Inf(1)}}
	for _, c := range num {
		if got := igJSNumber(c.in); got != c.want {
			t.Fatalf("igJSNumber(%q) = %v, want %v", c.in, got, c.want)
		}
	}
	for _, bad := range []string{"5a", "abc", "0x", "1_000", "inf", "NaN", "0x1p3"} {
		if got := igJSNumber(bad); !math.IsNaN(got) {
			t.Fatalf("igJSNumber(%q) = %v, want NaN", bad, got)
		}
	}
	for _, c := range []struct {
		in string
		ok bool
	}{{"05", true}, {"5.0", true}, {"50", true}, {"51", false}, {"5.5", false}, {"0", false}, {"x", false}} {
		_, res := parseCommentLimit(c.in)
		if (res == nil) != c.ok {
			t.Fatalf("parseCommentLimit(%q) ok=%v, want %v", c.in, res == nil, c.ok)
		}
	}
	// igIntParam: absent → default; empty → Number("") = 0 → clamped to min; NaN → default.
	for _, c := range []struct {
		q    string
		want int
	}{{"", 50}, {"?limit=", 1}, {"?limit=7.9", 7}, {"?limit=x", 50}, {"?limit=1e9", 200}} {
		r := httptest.NewRequest("GET", "/api/media"+c.q, nil)
		if got := igIntParam(r, "limit", 50, 1, 200); got != c.want {
			t.Fatalf("igIntParam(%q) = %d, want %d", c.q, got, c.want)
		}
	}
}

// M4 / R30 (deliberate, user-approved): Graph error text
// that reaches an agent is redacted on every agent-facing branch.
func TestCommentErrorRedacted(t *testing.T) {
	secret := "IGAAsupersecrettokenvalue1234567890"
	msg := `boom ?access_token=` + secret + ` "token":"` + secret + `"`
	ctx := IgAccountContext{Slug: "acct"}
	for _, code := range []int64{368, 4, 100, 999} {
		c := code
		ie := &InstagramError{Message: msg, Code: &c}
		res := graphError(ie, ctx, "read").Res
		for k, v := range res.Body {
			if s, ok := v.(string); ok && strings.Contains(s, secret) {
				t.Fatalf("code %d: body field %q leaks the token: %s", code, k, s)
			}
		}
	}
	// A non-Instagram error is the unconfirmed 504 and carries no upstream text.
	res := graphError(errors.New(msg), ctx, "write").Res
	if res.Status != 504 {
		t.Fatalf("plain error status %d, want 504", res.Status)
	}
}
