package app

import (
	"os"
	"sync"
	"sync/atomic"
	"testing"
)

// X11: measure → evict → reserve is one atomic step (no yield inside), so
// concurrent uploads can never both pass on the same free space.
func TestReserveVideoRoomConcurrent(t *testing.T) {
	newTestDB(t)
	if err := os.MkdirAll(config.VIDEOS_DIR, 0o755); err != nil {
		t.Fatal(err)
	}
	prevBudget, prevFloor := config.STORAGE_VIDEO_BUDGET_BYTES, config.STORAGE_MIN_FREE_BYTES
	config.STORAGE_VIDEO_BUDGET_BYTES, config.STORAGE_MIN_FREE_BYTES = 1000, 0
	t.Cleanup(func() { config.STORAGE_VIDEO_BUDGET_BYTES, config.STORAGE_MIN_FREE_BYTES = prevBudget, prevFloor })
	for round := 0; round < 20; round++ {
		var ok atomic.Int64
		var held []*VideoReservation
		var mu sync.Mutex
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < 16; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				if r := reserveVideoRoom(newReelID()+".mp4", 600); r != nil {
					ok.Add(1)
					mu.Lock()
					held = append(held, r)
					mu.Unlock()
				}
			}()
		}
		close(start)
		wg.Wait()
		if ok.Load() > 1 {
			t.Fatalf("round %d: %d reservations of 600 bytes passed a 1000-byte budget", round, ok.Load())
		}
		for _, r := range held {
			r.Release()
		}
	}
}
