package app

import (
	"strconv"

	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/platform/jsfmt"
)

// envIntTS: "" or absent → fallback; a value JS Number()
// reads as a whole number → that number; anything else → fallback (R17).
func envIntTS(name string, fallback int64) int64 {
	raw := envStr(name, "")
	if raw == "" {
		return fallback
	}
	if n, ok := jsfmt.NumberToInt(raw); ok {
		return n
	}
	return fallback
}

// envStrictInt: unset or empty -> fallback; a plain decimal integer -> its value; anything else
// (abc, 2.5, 1e3, +200) -> 0, so the range check in assertConfig refuses to start instead of
// silently falling back like envIntTS.
func envStrictInt(name string, fallback int64) int64 {
	raw := envStr(name, "")
	if raw == "" {
		return fallback
	}
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0
		}
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0
	}
	return n
}
