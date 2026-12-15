package app

// Runtime state of the insights subsystem.
// Every insights-DB touch outside the poller gates on insightsState()=="on",
// never on config alone.

import "sync"

type InsightsStateT string

const (
	InsightsDisabled InsightsStateT = "disabled"
	InsightsOn       InsightsStateT = "on"
	InsightsFailed   InsightsStateT = "failed"
)

var (
	insightsMu      sync.Mutex
	insightsSt      = InsightsDisabled
	insightsReasonS string
)

func insightsState() InsightsStateT {
	insightsMu.Lock()
	defer insightsMu.Unlock()
	return insightsSt
}

func insightsReason() string {
	insightsMu.Lock()
	defer insightsMu.Unlock()
	return insightsReasonS
}

func setInsightsState(next InsightsStateT, why string) {
	insightsMu.Lock()
	defer insightsMu.Unlock()
	insightsSt = next
	insightsReasonS = why
}
