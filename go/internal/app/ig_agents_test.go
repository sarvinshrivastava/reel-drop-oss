package app

import (
	"testing"
	"time"
)

// tIgResetAgents clears the agent store's process state (tests share globals).
func tIgResetAgents() {
	agentsMu.Lock()
	byHash = map[string]string{}
	byLabel = map[string]*AgentInfo{}
	loadedOnce = false
	storeUnavailable = false
	envMemo = nil
	invalidEnvPaged = false
	importDoneMemo = false
	lastTouched = map[string]int64{}
	agentsMu.Unlock()
}

func tIgExec(t *testing.T, sqlText string, args ...any) {
	t.Helper()
	q, release := dbFor(appCtx)
	defer release()
	if _, err := q.ExecContext(appCtx, sqlText, args...); err != nil {
		t.Fatalf("exec %q: %v", sqlText, err)
	}
}

func tIgStrPtr(s string) *string { return &s }

// X8: an empty agent_tokens table is a loaded, available store (loadAgents
// iterates zero rows and succeeds); scheduled reels by master must not defer.
func TestEmptyAgentTableIsAvailable(t *testing.T) {
	newTestDB(t)
	tIgResetAgents()
	if !loadAgents() {
		t.Fatal("loadAgents on an empty table returned false")
	}
	if agentStoreUnavailable() {
		t.Fatal("empty store reported unavailable")
	}
	if got := uploaderMayPublish(nil, "acct"); got != "yes" {
		t.Fatalf("uploaderMayPublish(master) = %q, want yes", got)
	}
}

// X8: a real query error makes the store unavailable (defer, never yes/no).
func TestAgentQueryErrorIsUnavailable(t *testing.T) {
	newTestDB(t)
	tIgResetAgents()
	tIgExec(t, "DROP TABLE agent_tokens")
	if loadAgents() {
		t.Fatal("loadAgents with no table returned true")
	}
	if !agentStoreUnavailable() {
		t.Fatal("store not unavailable after a query error")
	}
	if got := uploaderMayPublish(tIgStrPtr("bot"), "acct"); got != "defer" {
		t.Fatalf("uploaderMayPublish = %q, want defer", got)
	}
}

// R3: when the import flag cannot be read, an uploader with no row defers
// (importDoneOrUnknown → unknown → "defer") and the env bridge stays closed.
func TestImportFlagReadErrorDefers(t *testing.T) {
	newTestDB(t)
	tIgResetAgents()
	if !loadAgents() {
		t.Fatal("load")
	}
	tIgExec(t, "DROP TABLE meta")
	if got := uploaderMayPublish(tIgStrPtr("ghost"), "acct"); got != "defer" {
		t.Fatalf("uploaderMayPublish(no row, flag unreadable) = %q, want defer", got)
	}
	if got := pendingBridgeLabels(); len(got) != 0 {
		t.Fatalf("pendingBridgeLabels = %v, want none", got)
	}
}

// The env import must not take agentsMu (agentInfo) or re-lock dbMu (setMeta
// on appCtx) while its transaction holds dbMu.
func TestImportEnvAgentsNoLockInversion(t *testing.T) {
	newTestDB(t)
	tIgResetAgents()
	old := config.AGENT_TOKENS_RAW
	config.AGENT_TOKENS_RAW = `{"bot1":"` + "0123456789abcdef0123456789abcdef" + `"}`
	defer func() { config.AGENT_TOKENS_RAW = old }()
	within(t, 2*time.Second, "importEnvAgentsOnce", func() { importEnvAgentsOnce([]string{"acct"}) })
	if agentInfo("bot1") == nil {
		t.Fatal("bot1 not imported")
	}
	if !importDone() {
		t.Fatal("import flag not set")
	}
}
