package app

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/insightsdb"
)

// R7: /healthz/insights answers 503 {stalled:true} when the insights DB is
// unusable (recovered), never a panic that drops the connection.
func TestHealthzInsightsAfterClose(t *testing.T) {
	newTestDB(t)
	setInsightsState(InsightsOn, "")
	t.Cleanup(func() { setInsightsState(InsightsDisabled, "") })
	igCloseDb()
	var status int
	var body map[string]any
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("insightsHealth panicked: %v", r)
			}
		}()
		status, body = insightsHealth()
	}()
	if status != 503 || body["stalled"] != true || body["insights"] != "on" {
		t.Fatalf("got %d %v, want 503 {insights:on, stalled:true}", status, body)
	}
}

// R12: re-setting a key moves it to the back, like delete + set:
// the oldest NOT-re-set key is evicted.
func TestOwnershipLRU(t *testing.T) {
	ownershipMu.Lock()
	ownedMedia, ownedMediaOrder = map[string]int64{}, nil
	ownershipMu.Unlock()
	for i := 0; i < lruMax; i++ {
		lruSetOwned(fmt.Sprintf("k%d", i), 1)
	}
	lruSetOwned("k0", 2) // refresh k0
	lruSetOwned("knew", 3)
	ownershipMu.Lock()
	defer ownershipMu.Unlock()
	if _, ok := ownedMedia["k0"]; !ok {
		t.Fatal("re-set key k0 was evicted (FIFO-on-insert); TS evicts the least recently set")
	}
	if _, ok := ownedMedia["k1"]; ok {
		t.Fatal("k1 (least recently set) should have been evicted")
	}
	if len(ownedMedia) != lruMax || len(ownedMediaOrder) != lruMax {
		t.Fatalf("size %d / order %d, want %d", len(ownedMedia), len(ownedMediaOrder), lruMax)
	}
}

// R24: concurrent username refreshes share ONE Graph read
// (ownNameRefresh); no caller gets a spurious nil (→ 502).
func TestOwnershipRefreshSingleFlight(t *testing.T) {
	newTestDB(t)
	ownershipMu.Lock()
	delete(ownNames, "fbacct")
	ownershipMu.Unlock()
	var calls atomic.Int32
	tIgGraph(t, map[string]tIgRoute{
		"/999": func(*http.Request) (*http.Response, error) {
			calls.Add(1)
			time.Sleep(200 * time.Millisecond)
			return tIgJSON(200, `{"id":"999","username":"fb_owner"}`, nil), nil
		},
	})
	ctx := IgAccountContext{
		TokenAccountCtx: TokenAccountCtx{Key: "fbacct", TokenKey: "IG_TOKEN_FB", Login: LoginFacebook, IgUserID: "999"},
		Slug:            "fbacct", Label: "fbacct",
	}
	applyToken(tIgSecret, nowMs(), false, ctx.TokenAccountCtx)
	var wg sync.WaitGroup
	results := make([]*string, 6)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = ownUsername(ctx, true)
		}(i)
	}
	within(t, 3*time.Second, "ownUsername x6", wg.Wait)
	for i, r := range results {
		if r == nil || *r != "fb_owner" {
			t.Fatalf("caller %d got %v, want fb_owner (shared refresh)", i, r)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("Graph username reads = %d, want 1", n)
	}
}

// R22: every insights connection enforces foreign keys (DSN pragma), also
// after database/sql replaces the connection.
func TestInsightsFKAfterReconnect(t *testing.T) {
	newTestDB(t)
	insightsdb.SetMaxIdleConns(0) // every use opens a fresh connection
	for i := 0; i < 3; i++ {
		var fk int
		igWithDb(func(db dbQuerier, _ string) {
			_ = db.QueryRowContext(appCtx, "PRAGMA foreign_keys").Scan(&fk)
		})
		if fk != 1 {
			t.Fatalf("connection %d: foreign_keys = %d, want 1", i, fk)
		}
	}
}
