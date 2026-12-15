package app

import (
	"errors"
	"math"
	"net/url"
	"strconv"
	"strings"
)

// igJSNumber mirrors JavaScript Number(string) for the inputs query
// parameters carry (R13): surrounding whitespace is trimmed, "" is 0, 0x/0o/0b
// prefixes, Infinity, decimals and exponents; anything else is NaN.
func igJSNumber(raw string) float64 {
	s := strings.Trim(raw, " \t\n\v\f\r\u00a0\ufeff\u2028\u2029")
	if s == "" {
		return 0
	}
	if len(s) > 2 && s[0] == '0' {
		base := 0
		switch s[1] {
		case 'x', 'X':
			base = 16
		case 'o', 'O':
			base = 8
		case 'b', 'B':
			base = 2
		}
		if base != 0 {
			n, err := strconv.ParseUint(s[2:], base, 64)
			if err != nil {
				return math.NaN()
			}
			return float64(n)
		}
	}
	switch s {
	case "Infinity", "+Infinity":
		return math.Inf(1)
	case "-Infinity":
		return math.Inf(-1)
	}
	// Reject forms Go accepts but JS does not (hex floats, "inf", "nan", underscores).
	for _, c := range s {
		if (c < '0' || c > '9') && c != '.' && c != 'e' && c != 'E' && c != '+' && c != '-' {
			return math.NaN()
		}
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		var ne *strconv.NumError
		if asError(err, &ne) && errors.Is(ne.Err, strconv.ErrRange) {
			return f // ±Inf or 0, as JS
		}
		return math.NaN()
	}
	return f
}

// igIsInteger mirrors Number.isInteger.
func igIsInteger(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0) && f == math.Trunc(f)
}

// igQueryParam returns (value, present) like URLSearchParams.get (null when absent).
func igQueryParam(u *url.URL, name string) (string, bool) {
	vals, ok := u.Query()[name]
	if !ok || len(vals) == 0 {
		return "", false
	}
	return vals[0], true
}
