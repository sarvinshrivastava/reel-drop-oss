package app

// Per-account scheduling caps and per-agent upload
// concurrency. All apply to the master token too.

import "sync"

const hourMs int64 = 3_600_000

func scheduleHorizonMs() int64 { return config.MAX_SCHEDULE_HORIZON_HOURS * hourMs }

// videoURLHorizonMs: remote/presigned URLs rot, so never more than 24 h.
func videoURLHorizonMs() int64 {
	if 24*hourMs < scheduleHorizonMs() {
		return 24 * hourMs
	}
	return scheduleHorizonMs()
}

func scheduledCap() int64 { return config.MAX_SCHEDULED_PER_ACCOUNT }

// scheduledCapFor: the scheduled-queue cap for the trial or normal partition.
func scheduledCapFor(trial bool) int64 {
	if trial {
		return config.MAX_TRIAL_SCHEDULED_PER_ACCOUNT
	}
	return scheduledCap()
}
func inflightCap() int64 { return config.MAX_INFLIGHT_UPLOADS_PER_AGENT }

var (
	inflightMu sync.Mutex
	inflight   = map[string]int64{}
)

// acquireUploadSlot: one upload slot for agent; nil when it already has
// inflightCap() streaming. The returned release is idempotent.
func acquireUploadSlot(agent string) (release func()) {
	inflightMu.Lock()
	defer inflightMu.Unlock()
	if inflight[agent] >= inflightCap() {
		return nil
	}
	inflight[agent]++
	released := false
	return func() {
		inflightMu.Lock()
		defer inflightMu.Unlock()
		if released {
			return
		}
		released = true
		n := inflight[agent] - 1
		if n <= 0 {
			delete(inflight, agent)
		} else {
			inflight[agent] = n
		}
	}
}
