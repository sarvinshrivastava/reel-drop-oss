package app

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func trialStr(s string) *string { return &s }

func trialInsert(t *testing.T, id, status string, trial bool, publishAt int64) ReelInsert {
	t.Helper()
	r := ReelInsert{ID: id, Uploader: "master", Account: trialStr("acct"), Status: status}
	if status == "scheduled" {
		pa := publishAt
		r.PublishAt = &pa
	}
	if trial {
		r.TrialStrategy = trialStr("MANUAL")
	}
	return r
}

// The trial_strategy column is added by the ALTER slice to a DB created without it.
func TestTrialStrategyMigration(t *testing.T) {
	newTestDB(t)
	tDataExec(t, "ALTER TABLE reels DROP COLUMN trial_strategy")
	if err := openDb(); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	if err := insertReel(appCtx, trialInsert(t, "r-t", "processing", true, 0)); err != nil {
		t.Fatalf("insert after migration: %v", err)
	}
	if err := insertReel(appCtx, trialInsert(t, "r-n", "processing", false, 0)); err != nil {
		t.Fatalf("insert normal after migration: %v", err)
	}
	if r := getReel(appCtx, "r-t"); r == nil || r.TrialStrategy == nil || *r.TrialStrategy != "MANUAL" {
		t.Fatalf("trial reel trial_strategy = %v", r)
	}
	if r := getReel(appCtx, "r-n"); r == nil || r.TrialStrategy != nil {
		t.Fatalf("normal reel trial_strategy = %v, want nil", r)
	}
	b, _ := json.Marshal(getReel(appCtx, "r-t"))
	if !strings.Contains(string(b), `"trial_strategy":"MANUAL"`) {
		t.Fatalf("json = %s", b)
	}
}

// Scheduled count, next-slot and insert-within-cap are partitioned by trial.
func TestTrialScheduledPartition(t *testing.T) {
	newTestDB(t)
	base := nowMs() + 3_600_000
	for i := 0; i < 4; i++ {
		for _, trial := range []bool{false, true} {
			id := fmt.Sprintf("s-%v-%d", trial, i)
			ok, err := insertReelWithinCap(appCtx, trialInsert(t, id, "scheduled", trial, base+int64(i)*1000), 4, true)
			if err != nil || !ok {
				t.Fatalf("%s: ok=%v err=%v", id, ok, err)
			}
		}
	}
	for _, trial := range []bool{false, true} {
		id := fmt.Sprintf("s-%v-5th", trial)
		ok, err := insertReelWithinCap(appCtx, trialInsert(t, id, "scheduled", trial, base+9000), 4, true)
		if err != nil || ok {
			t.Fatalf("5th trial=%v: ok=%v err=%v, want rejected", trial, ok, err)
		}
		if n := countScheduledForAccount(appCtx, "acct", true, trial); n != 4 {
			t.Fatalf("count trial=%v = %d, want 4", trial, n)
		}
	}
	// A NULL-account trial reel counts on the default account only, in the trial partition.
	pa := base + 20_000
	if err := insertReel(appCtx, ReelInsert{ID: "s-null", Uploader: "master", Status: "scheduled", PublishAt: &pa, TrialStrategy: trialStr("MANUAL")}); err != nil {
		t.Fatal(err)
	}
	if n := countScheduledForAccount(appCtx, "acct", true, true); n != 5 {
		t.Fatalf("default-account trial count = %d, want 5", n)
	}
	if n := countScheduledForAccount(appCtx, "acct", false, true); n != 4 {
		t.Fatalf("non-default trial count = %d, want 4", n)
	}
	if n := countScheduledForAccount(appCtx, "acct", true, false); n != 4 {
		t.Fatalf("normal count = %d, want 4", n)
	}
	// Next slot: the (count-cap)th earliest publish_at inside the matching partition.
	if v := nextSlotFreeAt(appCtx, "acct", false, false, 4, 4); v == nil || *v != base {
		t.Fatalf("normal next slot = %v, want %d", v, base)
	}
	if v := nextSlotFreeAt(appCtx, "acct", false, true, 4, 4); v == nil || *v != base {
		t.Fatalf("trial next slot = %v, want %d", v, base)
	}
	if v := nextSlotFreeAt(appCtx, "acct", true, true, 5, 4); v == nil || *v != base+1000 {
		t.Fatalf("trial default next slot = %v, want %d", v, base+1000)
	}
}

// The queued cap is partitioned by trial; the partition comes from the inserted row.
func TestTrialQueuedPartition(t *testing.T) {
	newTestDB(t)
	for i := 0; i < 4; i++ {
		for _, trial := range []bool{false, true} {
			id := fmt.Sprintf("q-%v-%d", trial, i)
			ok, err := insertReelQueuedWithinCap(appCtx, trialInsert(t, id, "", trial, 0), 4, true)
			if err != nil || !ok {
				t.Fatalf("%s: ok=%v err=%v", id, ok, err)
			}
		}
	}
	for _, trial := range []bool{false, true} {
		ok, err := insertReelQueuedWithinCap(appCtx, trialInsert(t, fmt.Sprintf("q-%v-5th", trial), "", trial, 0), 4, true)
		if err != nil || ok {
			t.Fatalf("5th trial=%v: ok=%v err=%v, want rejected", trial, ok, err)
		}
		if n := countQueuedForAccount(appCtx, "acct", true, trial); n != 4 {
			t.Fatalf("queued count trial=%v = %d, want 4", trial, n)
		}
	}
	// FIFO order (created_at then rowid) is untouched by the new column.
	q := queuedReels(appCtx)
	if len(q) != 8 {
		t.Fatalf("queued = %d, want 8", len(q))
	}
}

func TestReelFilterTrial(t *testing.T) {
	newTestDB(t)
	_ = insertReel(appCtx, trialInsert(t, "f-n1", "failed", false, 0))
	_ = insertReel(appCtx, trialInsert(t, "f-t1", "failed", true, 0))
	pa := nowMs() + 3_600_000
	_ = insertReel(appCtx, trialInsert(t, "f-t2", "scheduled", true, pa))
	_ = insertReel(appCtx, trialInsert(t, "f-n2", "scheduled", false, pa))
	yes, no := true, false
	ids := func(f ReelFilter) string {
		f.Limit = 50
		rows, _ := listReelsFiltered(appCtx, f)
		var out []string
		for _, r := range rows {
			out = append(out, r.ID)
		}
		return strings.Join(sortedStrs(out), ",")
	}
	if got := ids(ReelFilter{}); got != "f-n1,f-n2,f-t1,f-t2" {
		t.Fatalf("nil filter = %s", got)
	}
	if got := ids(ReelFilter{Trial: &yes}); got != "f-t1,f-t2" {
		t.Fatalf("trial=true = %s", got)
	}
	if got := ids(ReelFilter{Trial: &no}); got != "f-n1,f-n2" {
		t.Fatalf("trial=false = %s", got)
	}
	if got := ids(ReelFilter{Trial: &yes, Statuses: []string{"scheduled"}}); got != "f-t2" {
		t.Fatalf("trial scheduled = %s", got)
	}
	// Keyset pagination keeps the partition.
	rows, more := listReelsFiltered(appCtx, ReelFilter{Trial: &no, Limit: 1})
	if len(rows) != 1 || !more {
		t.Fatalf("page 1 = %d more=%v", len(rows), more)
	}
	after := &struct {
		V  int64
		ID string
	}{rows[0].CreatedAt, rows[0].ID}
	rows2, _ := listReelsFiltered(appCtx, ReelFilter{Trial: &no, Limit: 5, After: after})
	for _, r := range rows2 {
		if r.TrialStrategy != nil {
			t.Fatalf("keyset page leaked trial reel %s", r.ID)
		}
	}
}

func sortedStrs(in []string) []string {
	out := append([]string(nil), in...)
	for i := range out {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

func TestScheduledCapFor(t *testing.T) {
	tDataWithConfig(t, func(c *Config) {
		c.MAX_SCHEDULED_PER_ACCOUNT = 7
		c.MAX_TRIAL_SCHEDULED_PER_ACCOUNT = 3
	})
	if scheduledCapFor(false) != 7 || scheduledCapFor(true) != 3 {
		t.Fatalf("scheduledCapFor = %d/%d, want 7/3", scheduledCapFor(false), scheduledCapFor(true))
	}
}

func TestTrialConfigValidation(t *testing.T) {
	cases := []struct {
		name string
		set  func(c *Config)
		want string
	}{
		{"cap 0", func(c *Config) { c.MAX_TRIAL_SCHEDULED_PER_ACCOUNT = 0 }, "MAX_TRIAL_SCHEDULED_PER_ACCOUNT must be 1-100"},
		{"cap 101", func(c *Config) { c.MAX_TRIAL_SCHEDULED_PER_ACCOUNT = 101 }, "MAX_TRIAL_SCHEDULED_PER_ACCOUNT must be 1-100"},
		{"concurrency 0", func(c *Config) { c.TRIAL_MAX_CONCURRENT_PUBLISHES = 0 }, "TRIAL_MAX_CONCURRENT_PUBLISHES must be at least 1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tDataWithConfig(t, func(c *Config) {
				tDataValidConfig(c)
				tc.set(c)
			})
			err := assertConfig()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("assertConfig = %v, want %q", err, tc.want)
			}
		})
	}
	t.Run("boundaries ok", func(t *testing.T) {
		tDataWithConfig(t, func(c *Config) {
			tDataValidConfig(c)
			c.MAX_TRIAL_SCHEDULED_PER_ACCOUNT = 100
			c.TRIAL_MAX_CONCURRENT_PUBLISHES = 1
		})
		if err := assertConfig(); err != nil {
			t.Fatalf("assertConfig: %v", err)
		}
	})
}

// The container request carries trial_params (and no share_to_feed) for a
// trial reel and is unchanged for a normal one.
func TestCreateReelsContainerTrialForm(t *testing.T) {
	g := tDataNewFakeGraph(t)
	act := tDataSetupAccount(t, g)
	caption := "hello"
	if _, err := createReelsContainer(act, g.IG, "https://videos.example/a.mp4", &caption, true, nil, nil, ""); err != nil {
		t.Fatalf("normal: %v", err)
	}
	if _, err := createReelsContainer(act, g.IG, "https://videos.example/b.mp4", &caption, true, nil, nil, "SS_PERFORMANCE"); err != nil {
		t.Fatalf("trial: %v", err)
	}
	var forms []map[string][]string
	for _, c := range g.CallsSnapshot() {
		if c.Method == "POST" && strings.HasSuffix(c.Path, "/media") {
			forms = append(forms, c.Form)
		}
	}
	if len(forms) != 2 {
		t.Fatalf("container calls = %d, want 2", len(forms))
	}
	if _, has := forms[0]["trial_params"]; has || forms[0]["share_to_feed"] == nil || forms[0]["share_to_feed"][0] != "true" {
		t.Fatalf("normal form = %v", forms[0])
	}
	if _, has := forms[1]["share_to_feed"]; has {
		t.Fatalf("trial form has share_to_feed: %v", forms[1])
	}
	if got := forms[1]["trial_params"]; len(got) != 1 || got[0] != `{"graduation_strategy":"SS_PERFORMANCE"}` {
		t.Fatalf("trial_params = %v", got)
	}
}
