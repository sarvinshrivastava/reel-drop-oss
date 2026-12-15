package app

// processReel: test helper that reserves and starts a publish in one call
// (production reserves inside its DB scope, then calls startPublish).
func processReel(reelID, bucket string) {
	if reserveActive(reelID, bucket) {
		startPublish(reelID)
	}
}

func resetTrialGateCache() {
	trialFollowersMu.Lock()
	trialFollowers = map[string]trialFollowerEntry{}
	trialFailedAt = map[string]int64{}
	trialFollowersMu.Unlock()
}

func uploadsInFlight(agent string) int64 {
	inflightMu.Lock()
	defer inflightMu.Unlock()
	return inflight[agent]
}

// recoveryPendingSnapshot: a copy of the pending-recovery set, taken under registryMu.
func recoveryPendingSnapshot() map[string]bool {
	registryMu.Lock()
	defer registryMu.Unlock()
	return copyBoolMap(recoveryPending)
}
