package app

// One-time boot migrations, each guarded by a meta
// flag. The flag is written LAST; a crash mid-run re-runs it next boot.

const captionSweepFlag = "oneshot_caption_sweep_v1"

// runCaptionSweepOnce: captions became mandatory; fail pre-rule caption-less
// scheduled reels now. Must run before the scheduler starts.
func runCaptionSweepOnce() []string {
	if _, ok := getMeta(appCtx, captionSweepFlag); ok {
		return nil
	}
	var failedReels []*Reel
	for _, reel := range listCaptionlessScheduled(appCtx) {
		if failScheduledReel(appCtx, reel.ID, captionRequiredError) {
			failedReels = append(failedReels, reel)
		}
	}
	var failed []string
	for _, r := range failedReels {
		failed = append(failed, r.ID)
	}
	if len(failed) > 0 {
		logWarn("[oneshot] caption sweep failed %d caption-less scheduled reel(s): %s", len(failed), joinStrings(failed, ", "))
		lines := append([]string{reasonText(ReasonCaptionMissing, "")}, collapsedLines(failedReels)...)
		goNotifyAgents("Scheduled reels without a caption were failed", joinStrings(lines, "\n"))
		goNotifyFail("Caption sweep", joinStrings([]string{itoa(int64(len(failed))) + " caption-less scheduled reel(s) marked failed: " + joinStrings(failed, ", ")}, ""))
	}
	setMeta(appCtx, captionSweepFlag, itoa(nowMs()))
	return failed
}
