package app

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// R1: avgPublishSeconds is rounded with Math.round(ms/1000*10)/10, not truncated.
func TestStatsAvgRounding(t *testing.T) {
	newTestDB(t)
	tDataInsertReel(t, "r-avg", "c")
	// 1250 ms from publish_at to published_at → 1.25 s → rounds to 1.3 (truncation would give 1.2).
	tDataExec(t, "UPDATE reels SET status = 'published', publish_at = 1000000, published_at = 1001250 WHERE id = 'r-avg'")
	st := reelStats(appCtx)
	if st.AvgPublishSeconds == nil || *st.AvgPublishSeconds != 1.3 {
		t.Fatalf("avgPublishSeconds = %v, want 1.3", st.AvgPublishSeconds)
	}
}

// R17: envInt follows JavaScript Number(raw) + Number.isInteger:
// whatever JS Number() reads as a whole number is accepted, the rest falls back.
func TestConfigParity(t *testing.T) {
	const fb = int64(-777)
	vectors := []struct {
		raw  string
		want int64
	}{
		{"3000", 3000}, {"1e3", 1000}, {"3000.0", 3000}, {"+5", 5}, {"-5", -5},
		{"0x10", 16}, {"0X1f", 31}, {"0o17", 15}, {"0b11", 3}, {".5e1", 5}, {"5.", 5},
		{"1E2", 100}, {"-0", 0}, {"007", 7},
		{"3_600", fb}, {"3.5", fb}, {"Infinity", fb}, {"-Infinity", fb}, {"NaN", fb},
		{"1e400", fb}, {"abc", fb}, {"-0x10", fb}, {"0x", fb}, {"1e", fb}, {"12abc", fb},
		{"0x1.8", fb}, {"+0x10", fb}, {"1,000", fb}, {"--5", fb},
	}
	for _, v := range vectors {
		t.Setenv("RD_TEST_INT", v.raw)
		if got := envIntTS("RD_TEST_INT", fb); got != v.want {
			t.Errorf("envIntTS(%q) = %d, want %d", v.raw, got, v.want)
		}
	}
	t.Setenv("RD_TEST_INT", "  42  ")
	if got := envIntTS("RD_TEST_INT", fb); got != 42 {
		t.Errorf("envIntTS(trimmed) = %d, want 42", got)
	}

	tokens := []struct {
		raw     string
		wantErr string
	}{
		{"null", "must be a JSON object"},
		{"[]", "must be a JSON object"},
		{`"x"`, "must be a JSON object"},
		{"123", "must be a JSON object"},
		{"{bad", "not valid JSON"},
		// 33 Devanagari letters = 33 UTF-16 units but 99 bytes: a valid label (length is counted in UTF-16 units).
		{`{"` + strings.Repeat("क", 33) + `":"0123456789abcdef0123456789abcdef"}`, ""},
		// 65 units: too long.
		{`{"` + strings.Repeat("a", 65) + `":"0123456789abcdef0123456789abcdef"}`, "64"},
	}
	for _, tk := range tokens {
		tDataWithConfig(t, func(c *Config) { c.AGENT_TOKENS_RAW = tk.raw })
		_, err := parseAgentTokens()
		switch {
		case tk.wantErr == "" && err != nil:
			t.Errorf("parseAgentTokens(%q) = %v, want ok", tk.raw, err)
		case tk.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tk.wantErr)):
			t.Errorf("parseAgentTokens(%q) = %v, want error containing %q", tk.raw, err, tk.wantErr)
		}
	}
}

// R20: the quota gate is skipped when quota_total is 0 (falsy); the reel must not fail.
func TestQuotaZeroSkips(t *testing.T) {
	newTestDB(t)
	g := tDataNewFakeGraph(t)
	g.QuotaTopLevel = true
	g.QuotaTotal, g.QuotaUsed = 0, 0
	tDataSetupAccount(t, g)
	tDataInsertReel(t, "r-quota", "quota zero")
	processReel("r-quota", tDataSlug)
	r := tDataWaitStatus(t, "r-quota", 5*time.Second)
	if r.Status != "published" {
		t.Fatalf("status = %s (%s), want published (0/0 quota is 'unknown', not exhausted)", r.Status, strVal(r.Error))
	}
}

// R21: empty agent scopes are stored as "[]" (JSON.stringify([])), never "null".
func TestEmptyScopesStoredAsArray(t *testing.T) {
	newTestDB(t)
	if !insertAgentTokenRow(appCtx, "agent-empty", "hash-1", nil, nowMs(), false) {
		t.Fatal("insert failed")
	}
	if !setAgentTokenScopes(appCtx, "agent-empty", nil) {
		t.Fatal("set scopes failed")
	}
	for _, r := range listAgentTokenRows(appCtx) {
		if r.Label == "agent-empty" && r.Scopes != "[]" {
			t.Fatalf("scopes stored as %q, want []", r.Scopes)
		}
	}
}

// D9: revalidateRegistry used the live recoveryPending map after unlocking
// while clearRecoveryPending deleted from it (fatal concurrent map access).
func TestRecoveryPendingConcurrent(t *testing.T) {
	newTestDB(t)
	registryMu.Lock()
	prevPending := recoveryPending
	recoveryPending = map[string]bool{}
	for i := 0; i < 50; i++ {
		recoveryPending[string(rune('a'+i%26))+"-"+itoa(int64(i))] = true
	}
	registryMu.Unlock()
	t.Cleanup(func() {
		registryMu.Lock()
		recoveryPending = prevPending
		registryMu.Unlock()
	})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			p := recoveryPendingSnapshot()
			for range p {
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			clearRecoveryPending(string(rune('a'+i%26)) + "-" + itoa(int64(i)))
		}
	}()
	wg.Wait()
}
