package app

import (
	"fmt"
	"runtime/debug"
	"sync"
)

// bg tracks every goroutine started through safeGo. The shutdown drain waits
// for it, bounded by the remaining grace (plan §2.2), before the DBs close.
var bg sync.WaitGroup

// safeGo starts fn on its own goroutine with a recover, so a panic is logged
// (redacted) instead of killing the process (Go cannot recover a panic in a
// goroutine from outside it). Every `go` statement in non-test code goes
// through safeGo. fn must not capture a context that carries a DB handle
// (plan §2.1): pass appCtx or loopCtx instead.
func safeGo(name string, fn func()) {
	bg.Add(1)
	go func() {
		defer bg.Done()
		defer func() {
			if r := recover(); r != nil {
				logError("[panic] %s: %s\n%s", name, redact(fmt.Sprint(r)), redact(string(debug.Stack())))
			}
		}()
		fn()
	}()
}

// nonNil turns a nil slice into an empty one so JSON encodes [],
// never null (X14).
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
