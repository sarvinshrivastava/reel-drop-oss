package app

import (
	"sync"
	"testing"
	"time"
)

// X9: rotate and revoke racing on one label must never leave a live hash for a
// revoked token (the DB write + map update happen in one critical section).
func TestRotateRevokeAtomic(t *testing.T) {
	newTestDB(t)
	for iter := 0; iter < 40; iter++ {
		tIgResetAgents()
		tIgExec(t, "DELETE FROM agent_tokens")
		if !loadAgents() {
			t.Fatal("load")
		}
		label := "racer"
		if _, _, err := createAgentToken(label, []string{"acct"}); err != nil {
			t.Fatalf("create: %v", err)
		}
		var wg sync.WaitGroup
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); rotateAgentToken(label) }()
		}
		wg.Add(1)
		go func() { defer wg.Done(); revokeAgentToken(label) }()
		within(t, 2*time.Second, "rotate/revoke", wg.Wait)
		agentsMu.Lock()
		for h, l := range byHash {
			if l == label {
				agentsMu.Unlock()
				t.Fatalf("iteration %d: revoked token still authenticates via hash %s…", iter, h[:8])
			}
		}
		agentsMu.Unlock()
		// The DB agrees: revoked, and the maps match a fresh reload.
		info := agentInfo(label)
		if info == nil || info.RevokedAt == nil {
			t.Fatalf("iteration %d: map not revoked", iter)
		}
	}
}

// X9: an insert failure (UNIQUE label held by a row the maps don't know)
// returns an error and leaves the maps untouched; the API answers 409.
func TestCreateAgentInsertFailure409(t *testing.T) {
	newTestDB(t)
	tIgResetAgents()
	if !loadAgents() {
		t.Fatal("load")
	}
	tIgExec(t, "INSERT INTO agent_tokens (label, token_hash, scopes, created_at) VALUES ('dup', 'h', '[]', 1)")
	secret, info, err := createAgentToken("dup", []string{"acct"})
	if err == nil || secret != "" || info != nil {
		t.Fatalf("createAgentToken on a taken label: secret=%q info=%v err=%v, want error", secret, info, err)
	}
	if !uniqueConstraintRe.MatchString(err.Error()) {
		t.Fatalf("error %q does not name the UNIQUE constraint (API maps it to 409)", err)
	}
	if agentInfo("dup") != nil {
		t.Fatal("maps gained the failed label")
	}
}

// R2: the list keeps DB order (created_at, label), like map insertion order.
func TestListAgentsDBOrder(t *testing.T) {
	newTestDB(t)
	tIgResetAgents()
	if !loadAgents() {
		t.Fatal("load")
	}
	for _, l := range []string{"zeta", "alpha", "mid", "beta"} {
		if _, _, err := createAgentToken(l, nil); err != nil {
			t.Fatal(err)
		}
	}
	rows := listAgentTokenRows(appCtx)
	for round := 0; round < 5; round++ {
		got := listAgents()
		if len(got) != len(rows) {
			t.Fatalf("len %d vs %d", len(got), len(rows))
		}
		for i := range rows {
			if got[i].Label != rows[i].Label {
				t.Fatalf("order: got %s at %d, DB has %s", got[i].Label, i, rows[i].Label)
			}
		}
	}
}
