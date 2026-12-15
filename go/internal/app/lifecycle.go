package app

import (
	"fmt"
	"runtime/debug"
	"sync"
	"time"
)

// goDetached starts fn with a recover but WITHOUT joining bg. Only for the
// few goroutines that must outlive the bg drain: the HTTP server loop, the
// shutdown sequence itself and the waiter that watches bg.
func goDetached(name string, fn func()) {
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logError("[panic] %s: %s\n%s", name, redact(fmt.Sprint(r)), redact(string(debug.Stack())))
			}
		}()
		fn()
	}()
}

var (
	bgWaitMu   sync.Mutex
	bgWaitDone chan struct{} // the pending bg.Wait, shared by every caller
)

// waitBackground waits for every safeGo goroutine, at most d. True = drained.
// One waiter goroutine is shared across calls, so a caller after a timeout
// observes the same bg.Wait return (no WaitGroup reuse while a Wait is pending).
func waitBackground(d time.Duration) bool {
	bgWaitMu.Lock()
	if bgWaitDone == nil {
		ch := make(chan struct{})
		bgWaitDone = ch
		goDetached("bg waiter", func() {
			bg.Wait()
			bgWaitMu.Lock()
			if bgWaitDone == ch {
				bgWaitDone = nil
			}
			bgWaitMu.Unlock()
			close(ch)
		})
	}
	done := bgWaitDone
	bgWaitMu.Unlock()
	if d < 0 {
		d = 0
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
}
