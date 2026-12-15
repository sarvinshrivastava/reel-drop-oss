package app

import "context"

// Server contexts (plan §2.1). DB statements ignore cancellation (noCancel),
// so contexts carry exit signals for loops and deadlines for outbound HTTP only:
//   - loopCtx: cancelled by beginShutdown at shutdown start; timers, heartbeats,
//     poller and watchdog loops exit on it.
//   - appCtx: work that must finish once started (publishes, drains, plr async
//     runs, claim release). Cancelled only after every safeGo goroutine drained,
//     just before the DBs close; never on a drain timeout (§2.2).
var (
	appCtx     context.Context
	appCancel  context.CancelFunc
	loopCtx    context.Context
	loopCancel context.CancelFunc
)

func init() { resetServerContexts() }

// resetServerContexts creates fresh server contexts (boot and tests).
func resetServerContexts() {
	appCtx, appCancel = context.WithCancel(context.Background())
	loopCtx, loopCancel = context.WithCancel(context.Background())
}
