package app

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// X10: scheduler ticks never overlap. The per-account publish cap is checked
// (activePublishCountFor) and then claimed in the same tick; two overlapping
// ticks could both pass the check. A tick runs as one uninterrupted block.

func tPlrTickOverlap(t *testing.T, tick func()) int32 {
	t.Helper()
	var inTick, maxSeen atomic.Int32
	schedulerTickTestHook = func() {
		n := inTick.Add(1)
		for {
			m := maxSeen.Load()
			if n <= m || maxSeen.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		inTick.Add(-1)
	}
	t.Cleanup(func() { schedulerTickTestHook = nil })
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		tPlrGo(&wg, tick)
	}
	wg.Wait()
	return maxSeen.Load()
}

// An external scheduler callback and the fallback watchdog / boot ticks wait for
// each other: never two tick bodies at once.
func TestTickSerialised(t *testing.T) {
	newTestDB(t)
	tPlrResetState(t)
	if n := tPlrTickOverlap(t, func() { schedulerTick(nowMs(), 0) }); n != 1 {
		t.Fatalf("%d tick bodies overlapped", n)
	}
}

// Local timers skip while a tick runs instead of queueing behind it.
func TestLocalTickSkipsWhenHeld(t *testing.T) {
	newTestDB(t)
	tPlrResetState(t)
	tickMu.Lock()
	_, ran := schedulerTickTry(nowMs(), 0)
	tickMu.Unlock()
	if ran {
		t.Fatalf("schedulerTickTry ran while a tick held tickMu")
	}
	if _, ran := schedulerTickTry(nowMs(), 0); !ran {
		t.Fatalf("schedulerTickTry did not run on a free tickMu")
	}
}
