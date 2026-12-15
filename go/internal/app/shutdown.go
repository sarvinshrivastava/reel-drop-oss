package app

// Shutdown hand-off. signal → shuttingDown
// (mutating routes 503, no new claims, no publish is SENT any more) →
// stoppers → drains bounded by SHUTDOWN_GRACE_MS → server stop → exit.

import (
	"errors"
	"sync"
	"time"
)

var (
	shutdownMu       sync.Mutex
	shuttingDownFlag bool
	stoppers         []namedStopper
	drains           []namedDrain
)

type namedStopper struct {
	name string
	fn   func()
}

type namedDrain struct {
	name string
	fn   func(graceMs int64) error
}

var ErrShutdownAbort = errors.New("shutdown began before the publish step")

func isShuttingDown() bool {
	shutdownMu.Lock()
	defer shutdownMu.Unlock()
	return shuttingDownFlag
}

func registerStopper(name string, fn func()) {
	shutdownMu.Lock()
	defer shutdownMu.Unlock()
	stoppers = append(stoppers, namedStopper{name, fn})
}

func registerDrain(name string, fn func(graceMs int64) error) {
	shutdownMu.Lock()
	defer shutdownMu.Unlock()
	drains = append(drains, namedDrain{name, fn})
}

// beginShutdown: idempotent; a second signal is logged and ignored.
func beginShutdown(signal string, graceMs int64, stopServer func(), exitFn func(code int)) {
	shutdownMu.Lock()
	if shuttingDownFlag {
		shutdownMu.Unlock()
		logInfo("[shutdown] %s received again — already shutting down", signal)
		return
	}
	shuttingDownFlag = true
	st := stoppers
	dr := drains
	shutdownMu.Unlock()

	start := time.Now()
	logInfo("[shutdown] %s received — handing over (grace %d ms)", signal, graceMs)
	// Loops (timers, heartbeats, pollers, watchdogs) exit now; work that must
	// finish runs on appCtx, which stays live until it drained.
	loopCancel()
	for _, s := range st {
		func() {
			defer func() {
				if r := recover(); r != nil {
					logWarn("[shutdown] stopping %s failed: %v", s.name, r)
				}
			}()
			s.fn()
		}()
	}
	var wg sync.WaitGroup
	for _, d := range dr {
		wg.Add(1)
		safeGo("drain "+d.name, func() {
			defer wg.Done()
			if err := d.fn(graceMs); err != nil {
				logWarn("[shutdown] draining %s failed: %s", d.name, err.Error())
			}
		})
	}
	wg.Wait()
	// Bounded wait for every safeGo goroutine (§2.2). On a timeout appCtx is
	// NOT cancelled (it would abort an in-flight media_publish and fail a reel
	// Meta may have published) and the DBs stay open; the next boot's resolver
	// settles anything left processing.
	budget := time.Duration(graceMs-1_000)*time.Millisecond - time.Since(start)
	if waitBackground(budget) && activePublishCount() == 0 && !igIsSweepBusy() {
		appCancel()
		igCloseDb()
		closeMainDB()
	} else {
		logWarn("[shutdown] background work still running — leaving DBs open")
	}
	if stopServer != nil {
		stopServer()
	}
	if exitFn == nil {
		exitFn = func(int) {}
	}
	exitFn(0)
}
