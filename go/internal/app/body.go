package app

// Small value helpers (the JSON body reader moved to internal/platform/httpx).

import (
	"encoding/json"
	"strings"
)

// isPresent: empty / whitespace-only values are absent (the video_url convention).
func isPresent(v any) bool {
	if v == nil {
		return false
	}
	s, ok := v.(string)
	if !ok {
		return true
	}
	return strings.TrimSpace(s) != ""
}

func itoa(n int64) string {
	return strings.TrimSpace(jsonNumber(n))
}

func jsonNumber(n int64) string {
	b, _ := json.Marshal(n)
	return string(b)
}
