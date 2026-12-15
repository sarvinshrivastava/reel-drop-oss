package app

import (
	"net/http"

	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/ntfy"
)

// Aliases kept for the app's call sites; the notifier lives in internal/ntfy.

func notifyOk(title, message string)     { ntfy.NotifyOk(title, message) }
func notifyFail(title, message string)   { ntfy.NotifyFail(title, message) }
func notifyAgents(title, message string) { ntfy.NotifyAgents(title, message) }
func notifyPlatform(level, title, message string) {
	ntfy.NotifyPlatform(level, title, message)
}
func notifyFailDelivered(title, message string) bool { return ntfy.NotifyFailDelivered(title, message) }
func notifyAgentsDelivered(title, message string) bool {
	return ntfy.NotifyAgentsDelivered(title, message)
}

func init() {
	ntfy.Settings = func() ntfy.Config {
		return ntfy.Config{
			Base: config.NTFY_BASE, Token: config.NTFY_TOKEN,
			TopicOK: config.NTFY_TOPIC_OK, TopicFail: config.NTFY_TOPIC_FAIL,
			TopicAgents: config.NTFY_TOPIC_AGENTS, TopicPlatform: config.NTFY_TOPIC_PLATFORM,
			TimeoutMs: config.NTFY_TIMEOUT_MS,
		}
	}
	ntfy.HTTPClient = func() *http.Client { return defaultHTTPClient }
	ntfy.LogWarn = logWarn
}
