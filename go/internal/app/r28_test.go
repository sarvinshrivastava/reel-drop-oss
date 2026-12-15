package app

import (
	"context"
	"fmt"
	"sync"
	"testing"
)

// R28: upload admission and tick claims reserve the publish slot inside one DB
// scope, so concurrent admissions and claims never exceed the per-account cap.
func TestTickVsUploadRespectCap(t *testing.T) {
	newTestDB(t)
	prev := config.SCHEDULE_MAX_CONCURRENT_PUBLISHES
	config.SCHEDULE_MAX_CONCURRENT_PUBLISHES = 2
	t.Cleanup(func() {
		config.SCHEDULE_MAX_CONCURRENT_PUBLISHES = prev
		activePublishesMu.Lock()
		for k := range activePublishes {
			delete(activePublishes, k)
		}
		activePublishesMu.Unlock()
	})
	if !reserveActive("pre-existing", "acct") {
		t.Fatal("setup reserve failed")
	}

	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		upID, tickID := fmt.Sprintf("up-%d", i), fmt.Sprintf("tick-%d", i)
		go func() { // the upload admission path, as server.go runs it inside its tx
			defer wg.Done()
			_ = withTx(context.Background(), func(ctx context.Context) error {
				if publishAdmission(ctx, "acct", true, false) == "processing" {
					reserveActive(upID, "acct")
				}
				return nil
			})
		}()
		go func() { // the tick claim path
			defer wg.Done()
			claimAndReserve(tickID, "acct", 2, func(context.Context) bool { return true })
		}()
	}
	wg.Wait()
	if n := activePublishCountFor("acct"); n > 2 {
		t.Fatalf("active publishes = %d, cap is 2", n)
	}
}

// A failed claim scope releases nothing it did not reserve and reserves nothing.
func TestClaimAndReserveSkipsWhenClaimLoses(t *testing.T) {
	newTestDB(t)
	if claimAndReserve("lost", "acct2", 2, func(context.Context) bool { return false }) {
		t.Fatal("claim lost but reserve reported success")
	}
	if isReelActive("lost") {
		t.Fatal("slot reserved for a lost claim")
	}
}
