package ntfy

// Package ntfy: ntfy status pings. Topic names act as credentials;
// never logged. Failures to notify are logged, never fatal. Every send is
// bounded by Config.TimeoutMs.

import (
	"context"
	"net/http"
	"regexp"
	"strings"

	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/platform/httpx"
	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/platform/secure"
)

// Config is the ntfy part of the app config (NTFY_* env vars).
type Config struct {
	Base, Token                                    string
	TopicOK, TopicFail, TopicAgents, TopicPlatform string
	TimeoutMs                                      int64
}

// Hooks the app sets (internal/app/ntfy_shim.go): its config, its swappable HTTP client and its
// redacted log ring. Settings and HTTPClient are read per send.
var (
	Settings   = func() Config { return Config{} }
	HTTPClient = func() *http.Client { return http.DefaultClient }
	LogWarn    = func(string, ...any) {}
)

func redact(s string) string { return secure.Redact(s) }

var nonASCIIRe = regexp.MustCompile(`[^\x20-\x7E]+`)
var multiSpaceRe = regexp.MustCompile(`\s+`)

// ASCIITitle: ntfy takes the title as an HTTP header — printable ASCII only.
func ASCIITitle(title string) string {
	cleaned := multiSpaceRe.ReplaceAllString(nonASCIIRe.ReplaceAllString(title, " "), " ")
	cleaned = strings.TrimSpace(cleaned)
	if cleaned == "" {
		return "reel-drop"
	}
	return cleaned
}

// Send: true ⇔ delivered (2xx) or nothing to deliver (no topic set).
func Send(topic, title, message, priority, channel string) bool {
	if topic == "" {
		return true
	}
	cfg := Settings()
	u := strings.TrimRight(cfg.Base, "/") + "/" + topic
	req, err := http.NewRequestWithContext(context.Background(), "POST", u, strings.NewReader(redact(message)))
	if err != nil {
		return false
	}
	req.Header.Set("Title", ASCIITitle(redact(title)))
	if priority == "high" {
		req.Header.Set("Priority", "high")
		req.Header.Set("Tags", "x")
	} else {
		req.Header.Set("Priority", "default")
		req.Header.Set("Tags", "white_check_mark")
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	if cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+cfg.Token)
	}
	_, status, _, err := httpx.Fetch(HTTPClient(), req, cfg.TimeoutMs)
	if err != nil {
		LogWarn("[ntfy] %s topic unreachable: %s", channel, redact(err.Error()))
		return false
	}
	if status < 200 || status >= 300 {
		LogWarn("[ntfy] %s topic responded %d", channel, status)
		return false
	}
	return true
}

// NotifyOk pages the OK topic.
func NotifyOk(title, message string) {
	Send(Settings().TopicOK, title, message, "default", "ok")
}

// NotifyFail pages the fail topic.
func NotifyFail(title, message string) {
	Send(Settings().TopicFail, title, message, "high", "fail")
}

// NotifyPlatform: a page about the platform (external scheduler), with fallback
// to reel-drop's own topic so the page never goes silent.
func NotifyPlatform(level, title, message string) bool {
	cfg := Settings()
	own := cfg.TopicOK
	priority := "default"
	if level == "fail" {
		own = cfg.TopicFail
		priority = "high"
	}
	platform := cfg.TopicPlatform
	if platform == "" {
		return Send(own, title, message, priority, level)
	}
	if Send(platform, title, message, priority, "platform") {
		return true
	}
	return Send(own, title, message, priority, level)
}

// NotifyFailDelivered pages the fail topic and reports delivery.
func NotifyFailDelivered(title, message string) bool {
	return Send(Settings().TopicFail, title, message, "high", "fail")
}

// NotifyAgentsDelivered pages the agents topic and reports delivery.
func NotifyAgentsDelivered(title, message string) bool {
	return Send(Settings().TopicAgents, title, message, "high", "agents")
}

// NotifyAgents: agent-facing notice; callers pass ONLY sanitised text.
func NotifyAgents(title, message string) {
	Send(Settings().TopicAgents, title, message, "high", "agents")
}
