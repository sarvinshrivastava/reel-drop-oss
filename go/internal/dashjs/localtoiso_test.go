package dashjs

import (
	"os"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // Asia/Kolkata must load on minimal CI images too

	"github.com/dop251/goja"
)

// TestMain pins the zone once, before any test runs: localToIso parses a zone-less string as local time,
// and a UTC-vs-local mix-up only shows when the zone is not UTC. This package has its own test binary
// so assigning time.Local cannot race with the app package's background goroutines.
func TestMain(m *testing.M) {
	loc, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		panic(err)
	}
	time.Local = loc
	os.Exit(m.Run())
}

// localToIso loads the exact file the service embeds (internal/app/public/util.js) into a pure-Go JS runtime.
// goja has no ES modules, so the single `export` is dropped; the count check keeps that edit honest.
func localToIso(t *testing.T) func(string) any {
	t.Helper()
	src, err := os.ReadFile("../app/public/util.js")
	if err != nil {
		t.Fatal(err)
	}
	const exported = "export function localToIso"
	if strings.Count(string(src), exported) != 1 {
		t.Fatalf("util.js must contain exactly one %q", exported)
	}
	vm := goja.New()
	for _, needle := range []string{"Number.isNaN", "Date.now", "toISOString"} {
		if v, err := vm.RunString("typeof (" + strings.ReplaceAll(needle, "toISOString", "Date.prototype.toISOString") + ")"); err != nil || v.String() != "function" {
			t.Fatalf("runtime lacks %s", needle)
		}
	}
	if _, err := vm.RunString(strings.Replace(string(src), exported, "function localToIso", 1)); err != nil {
		t.Fatal(err)
	}
	fn, ok := goja.AssertFunction(vm.Get("localToIso"))
	if !ok {
		t.Fatal("localToIso is not a function")
	}
	return func(in string) any {
		out, err := fn(goja.Undefined(), vm.ToValue(in))
		if err != nil {
			t.Fatal(err)
		}
		return out.Export()
	}
}

func TestLocalToIso(t *testing.T) {
	conv := localToIso(t)

	// A local datetime-local string about 1h ahead converts to an offset-bearing ISO that round-trips
	// (the +-10 min window absorbs the minute truncation of the string).
	target := time.Now().Add(time.Hour)
	local := target.Format("2006-01-02T15:04")
	got, ok := conv(local).(string)
	if !ok {
		t.Fatalf("localToIso(%q) = %v, want an ISO string", local, conv(local))
	}
	back, err := time.Parse(time.RFC3339Nano, got)
	if err != nil {
		t.Fatalf("result %q is not ISO-8601: %v", got, err)
	}
	if d := time.Until(back); d < 55*time.Minute || d > 65*time.Minute {
		t.Fatalf("round trip is %v ahead, want about 1h", d)
	}

	for _, bad := range []string{"garbage-not-a-date", "", "2001-02-03T04:05"} {
		if v := conv(bad); v != nil {
			t.Errorf("localToIso(%q) = %v, want null (invalid, empty or not strictly in the future)", bad, v)
		}
	}
}

// Pins the ES2015+ rule that a date-time with no offset is local time: 05:30 in Asia/Kolkata is 00:00 UTC.
func TestLocalToIsoParsesZonelessInputAsLocal(t *testing.T) {
	if got := localToIso(t)("2099-01-01T05:30"); got != "2099-01-01T00:00:00.000Z" {
		t.Fatalf("got %v, want 2099-01-01T00:00:00.000Z", got)
	}
}
