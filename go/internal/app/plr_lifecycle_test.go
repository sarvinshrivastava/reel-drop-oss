package app

import (
	"sync/atomic"
	"testing"
	"time"
)

// C2b: server contexts and the bounded drain (plan §2.1, §2.2).

func tPlrShutdown(t *testing.T, graceMs int64) (exitCode int) {
	t.Helper()
	exitCode = -1
	within(t, time.Duration(graceMs)*time.Millisecond+3*time.Second, "beginShutdown", func() {
		beginShutdown("SIGTERM", graceMs, nil, func(code int) { exitCode = code })
	})
	return exitCode
}

// A publish held past the grace: the drain gives up, appCtx is never
// cancelled (that would abort media_publish and fail a reel Meta may have
// published) and the DBs stay open, so the row stays processing for the
// next boot's resolver.
func TestDrainTimeoutLeavesProcessing(t *testing.T) {
	newTestDB(t)
	tPlrResetState(t)
	resetServerContexts()
	setMeta(appCtx, "probe", "processing")

	release := make(chan struct{})
	safeGo("held media_publish", func() { <-release })
	// Let the held goroutine and the timed-out bg waiter finish before the next
	// test reuses bg (a WaitGroup must not be re-Added while a Wait is pending).
	defer func() {
		close(release)
		if !waitBackground(5 * time.Second) {
			t.Errorf("bg did not drain after release")
		}
	}()

	code := tPlrShutdown(t, 1_500)
	if code != 0 {
		t.Fatalf("exit code = %d, want 0", code)
	}
	if appCtx.Err() != nil {
		t.Fatalf("appCtx cancelled on a drain timeout: %v", appCtx.Err())
	}
	if loopCtx.Err() == nil {
		t.Fatalf("loopCtx not cancelled at shutdown start")
	}
	v, ok := getMeta(appCtx, "probe")
	if !ok || v != "processing" {
		t.Fatalf("DB closed or row lost after a drain timeout: %q %v", v, ok)
	}
}

// loopCtx ends loops at shutdown start; work on appCtx (a publish) runs to its
// end inside the grace, and appCtx is cancelled only after it drained.
func TestLoopCtxCancelStopsTimersNotPublishes(t *testing.T) {
	newTestDB(t)
	tPlrResetState(t)
	resetServerContexts()

	var loopExited, publishDone atomic.Bool
	var appErrAtPublishEnd atomic.Value
	safeGo("timer loop", func() {
		<-loopCtx.Done()
		loopExited.Store(true)
	})
	safeGo("publish", func() {
		<-loopCtx.Done() // shutdown has begun
		time.Sleep(300 * time.Millisecond)
		appErrAtPublishEnd.Store(appCtx.Err() == nil)
		publishDone.Store(true)
	})

	code := tPlrShutdown(t, 3_000)
	if code != 0 {
		t.Fatalf("exit code = %d", code)
	}
	if !loopExited.Load() {
		t.Fatalf("timer loop did not exit on loopCtx")
	}
	if !publishDone.Load() {
		t.Fatalf("publish did not finish before exit")
	}
	if ok, _ := appErrAtPublishEnd.Load().(bool); !ok {
		t.Fatalf("appCtx was cancelled while the publish was still running")
	}
	if appCtx.Err() == nil {
		t.Fatalf("appCtx not cancelled after a full drain")
	}
}

// A panicking drain is logged; shutdown still exits 0 (a goroutine panic
// would otherwise kill the process with exit 2).
func TestDrainGoroutinePanicDoesNotCrash(t *testing.T) {
	newTestDB(t)
	tPlrResetState(t)
	resetServerContexts()
	registerDrain("boom", func(int64) error { panic("drain exploded") })
	var stopperRan atomic.Bool
	registerStopper("after", func() { stopperRan.Store(true) })
	if code := tPlrShutdown(t, 1_500); code != 0 {
		t.Fatalf("exit code = %d", code)
	}
	if !stopperRan.Load() {
		t.Fatalf("stoppers did not run")
	}
}
