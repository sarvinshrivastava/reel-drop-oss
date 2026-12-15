package jsfmt

// JS-compatible formatting and parsing for the few places where
// exact JavaScript semantics are part of the contract: ISO
// timestamps in notes (Date#toISOString), String(v) of JSON values, and
// Number(str) for numeric query parameters.

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ISOMs is Date#toISOString for epoch ms — always UTC with milliseconds (R4).
func ISOMs(ms int64) string {
	return time.UnixMilli(ms).UTC().Format("2006-01-02T15:04:05.000Z")
}

var (
	jsHexRe = regexp.MustCompile(`^0[xX][0-9a-fA-F]+$`)
	jsOctRe = regexp.MustCompile(`^0[oO][0-7]+$`)
	jsBinRe = regexp.MustCompile(`^0[bB][01]+$`)
)

// Number is JS Number(str). ok=false means NaN. "" (after trimming) is 0.
func Number(raw string) (float64, bool) {
	s := strings.TrimSpace(raw)
	switch s {
	case "":
		return 0, true
	case "Infinity", "+Infinity":
		return math.Inf(1), true
	case "-Infinity":
		return math.Inf(-1), true
	}
	switch {
	case jsDecimalRe.MatchString(s):
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			// Out of range parses to ±Inf in JS.
			if ne, ok := err.(*strconv.NumError); ok && ne.Err == strconv.ErrRange { //nolint:errorlint // concrete type from strconv
				return f, true
			}
			return 0, false
		}
		return f, true
	case jsHexRe.MatchString(s):
		return jsRadix(s[2:], 16), true
	case jsOctRe.MatchString(s):
		return jsRadix(s[2:], 8), true
	case jsBinRe.MatchString(s):
		return jsRadix(s[2:], 2), true
	}
	return 0, false
}

func jsRadix(digits string, base int) float64 {
	v := 0.0
	for _, c := range digits {
		d, _ := strconv.ParseInt(string(c), base, 64)
		v = v*float64(base) + float64(d)
	}
	return v
}

// IsInteger is Number.isInteger.
func IsInteger(f float64) bool {
	return !math.IsInf(f, 0) && !math.IsNaN(f) && f == math.Trunc(f)
}

// NumberString is Number#toString (shortest round-trip, exponent outside 1e-7..1e21).
func NumberString(f float64) string {
	switch {
	case math.IsNaN(f):
		return "NaN"
	case math.IsInf(f, 1):
		return "Infinity"
	case math.IsInf(f, -1):
		return "-Infinity"
	case f == 0:
		return "0"
	}
	e := strconv.FormatFloat(f, 'e', -1, 64)
	idx := strings.IndexByte(e, 'e')
	exp, _ := strconv.Atoi(e[idx+1:])
	if exp >= -6 && exp < 21 {
		return strconv.FormatFloat(f, 'f', -1, 64)
	}
	sign := "+"
	if exp < 0 {
		sign = "-"
		exp = -exp
	}
	return e[:idx] + "e" + sign + strconv.Itoa(exp)
}

// String is String(v) for a value decoded from a JSON body.
func String(v any) string {
	switch x := v.(type) {
	case nil:
		return "null"
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	case float64:
		return NumberString(x)
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			if e == nil {
				continue
			}
			parts[i] = String(e)
		}
		return strings.Join(parts, ",")
	default:
		return "[object Object]"
	}
}
