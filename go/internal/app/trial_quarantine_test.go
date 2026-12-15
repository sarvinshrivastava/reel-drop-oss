package app

import (
	"os"
	"regexp"
	"strings"
	"testing"
)

// The README rollback runbook's quarantine UPDATE, extracted from the README itself so the doc cannot rot:
// every trial row that an older image could publish publicly (scheduled, queued, processing, failed) becomes
// `deleted`, which both older retry paths refuse, and the previous error text is kept.
func TestTrialQuarantineSQLFromReadme(t *testing.T) {
	readme, err := os.ReadFile("../../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	flat := strings.Join(strings.Fields(string(readme)), " ")
	m := regexp.MustCompile("`(UPDATE reels SET status='deleted'.*?'failed'\\)\\s*)`").FindStringSubmatch(flat)
	if m == nil {
		t.Fatal("README quarantine UPDATE not found")
	}
	quarantine := m[1]

	newTestDB(t)
	slug := "acct"
	trial := "MANUAL"
	statuses := []string{"scheduled", "queued", "processing", "failed", "published"}
	for _, st := range statuses {
		id := "t-" + st
		if err := insertReel(appCtx, ReelInsert{ID: id, Uploader: "master", Account: &slug, TrialStrategy: &trial,
			Status: st, StoredName: strp("x.mp4")}); err != nil {
			t.Fatal(err)
		}
		updateReelMap(appCtx, id, map[string]any{"error": "prev-" + st})
	}
	if err := insertReel(appCtx, ReelInsert{ID: "n-failed", Uploader: "master", Account: &slug, Status: "failed", StoredName: strp("x.mp4")}); err != nil {
		t.Fatal(err)
	}

	tDataExec(t, quarantine)

	for _, st := range []string{"scheduled", "queued", "processing", "failed"} {
		r := getReel(appCtx, "t-"+st)
		if r.Status != "deleted" {
			t.Fatalf("%s: status = %q, want deleted", st, r.Status)
		}
		if r.TerminalAt == nil {
			t.Fatalf("%s: terminal_at not set", st)
		}
		if got := strVal(r.Error); !strings.Contains(got, "quarantined for rollback") || !strings.Contains(got, "prev-"+st) {
			t.Fatalf("%s: error = %q, want quarantine note + previous text", st, got)
		}
		if res := retryReel("t-"+st, true); res.OK {
			t.Fatalf("%s: retry of a quarantined reel must be refused, got OK", st)
		}
	}
	if r := getReel(appCtx, "t-published"); r.Status != "published" {
		t.Fatalf("published trial reel must be untouched, got %q", r.Status)
	}
	if r := getReel(appCtx, "n-failed"); r.Status != "failed" {
		t.Fatalf("normal reel must be untouched, got %q", r.Status)
	}
}
