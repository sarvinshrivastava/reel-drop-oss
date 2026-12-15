package db

import (
	"time"

	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/platform/secure"
)

// Hooks the app sets at load time (internal/app/db_shim.go): the app's redacted log ring and
// its config. Defaults keep the package usable on its own (no logging, 15-minute window).
var (
	LogInfo    = func(string, ...any) {}
	LogWarn    = func(string, ...any) {}
	LogError   = func(string, ...any) {}
	MaxLateMin = func() int64 { return 15 }
)

func logInfo(format string, args ...any)  { LogInfo(format, args...) }
func logWarn(format string, args ...any)  { LogWarn(format, args...) }
func logError(format string, args ...any) { LogError(format, args...) }

func nowMs() int64 { return time.Now().UnixMilli() }

func redact(text string) string { return secure.Redact(text) }

// nonNil turns a nil slice into an empty one so JSON encodes [] (X14).
func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
