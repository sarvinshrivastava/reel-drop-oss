package jsfmt

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

// jsDecimalRe is the decimal literal JS Number() accepts after trimming:
// optional sign, digits with an optional fraction (or a leading-dot fraction),
// optional exponent. Underscores, commas and trailing junk are rejected.
var jsDecimalRe = regexp.MustCompile(`^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?$`)

// NumberToInt mirrors JavaScript `Number(raw)` followed by `Number.isInteger(n)`
// (as env integers are parsed): decimal, exponent and unsigned 0x/0o/0b literals are
// accepted when they denote a whole number. Values outside the int64 range
// are refused (JS would keep them as floats; no config field needs them).
func NumberToInt(raw string) (int64, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, false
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
			n, err := strconv.ParseInt(s[2:], base, 64)
			if err != nil {
				return 0, false
			}
			return n, true
		}
	}
	if !jsDecimalRe.MatchString(s) {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) || f != math.Trunc(f) {
		return 0, false
	}
	if f < math.MinInt64 || f >= math.MaxInt64 {
		return 0, false
	}
	return int64(f), true
}

// UTF16Len counts UTF-16 code units, i.e. JS string .length.
func UTF16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}
