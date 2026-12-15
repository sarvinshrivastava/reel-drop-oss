package jsfmt

// ParseInstant as the service has always parsed it (X20): epoch ms (13–15 digits), else
// JavaScriptCore's Date parser, then the offset rule. Reproduced: the ES
// ISO form (date-only = UTC; T or space; case-insensitive; minutes-only time;
// any fraction digits, truncated to ms; ±HH:MM or ±HHMM offsets; 24:00; day
// overflow rolls over like Date) and the legacy RFC 2822-style forms agents
// send. Golden vectors: testdata/instant_vectors.json (recorded from the original JavaScript implementation).

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	isoInstantRe  = regexp.MustCompile(`(?i)^([+-]\d{6}|\d{4})-(\d{2})-(\d{2})(?:[T ](\d{2}):(\d{2})(?::(\d{2})(?:\.(\d+))?)?)?(Z|[+-]\d{2}:?\d{2})?$`)
	tsOffsetRe    = regexp.MustCompile(`(?i)(?:Z|[+-]\d{2}:?\d{2}|[+-]\d{2})$`)
	legacyLayouts = []string{
		"Mon, 2 Jan 2006 15:04:05 -0700",
		"Mon, 2 Jan 2006 15:04:05 MST",
		"2 Jan 2006 15:04:05 -0700",
		"2 Jan 2006 15:04:05 Z07:00",
		"2 Jan 2006 15:04:05 MST",
		"Jan 2 2006 15:04:05 GMT-0700",
		"Jan 2 2006 15:04:05 MST",
		"2006/01/02 15:04:05 -07:00",
		"2006/01/02 15:04:05 -0700",
	}
)

// ParseInstant parses a publish_at value exactly as the original JavaScript parseInstant did. It returns
// epoch ms and "", or 0 and a reason code ("unparseable", "no_offset", ...) for a rejected value.
func ParseInstant(raw string) (int64, string) {
	trimmed := strings.TrimSpace(raw)
	if epochMsRe.MatchString(trimmed) {
		return parseInt64(trimmed), ""
	}
	ms, ok := jsDateParse(trimmed)
	if !ok {
		return 0, "unparseable"
	}
	// Offset-less timestamps are ambiguous: require an explicit offset (the
	// original regex, quirks included: a date-only "2026-09-26" ends in "-26").
	if !tsOffsetRe.MatchString(trimmed) {
		return 0, "no_offset"
	}
	return ms, ""
}

func jsDateParse(s string) (int64, bool) {
	if m := isoInstantRe.FindStringSubmatch(s); m != nil {
		return isoParts(m)
	}
	for _, layout := range legacyLayouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UnixMilli(), true
		}
	}
	return 0, false
}

func isoParts(m []string) (int64, bool) {
	atoi := func(v string) int { n, _ := strconv.Atoi(v); return n }
	year, month, day := atoi(m[1]), atoi(m[2]), atoi(m[3])
	if month < 1 || month > 12 || day < 1 || day > 31 {
		return 0, false
	}
	hour, minute, sec, msec := 0, 0, 0, 0
	hasTime := m[4] != ""
	if hasTime {
		hour, minute = atoi(m[4]), atoi(m[5])
		if m[6] != "" {
			sec = atoi(m[6])
		}
		if m[7] != "" {
			frac := (m[7] + "00")[:3]
			msec = atoi(frac)
		}
		if minute > 59 || sec > 59 || hour > 24 || (hour == 24 && (minute != 0 || sec != 0 || msec != 0)) {
			return 0, false
		}
	}
	loc := time.UTC
	switch off := strings.ToUpper(m[8]); {
	case off == "" && hasTime:
		loc = time.Local // ES: a date-time without offset is local time
	case off == "" || off == "Z":
	default:
		digits := strings.ReplaceAll(off[1:], ":", "")
		oh, om := atoi(digits[:2]), atoi(digits[2:])
		if oh > 23 || om > 59 {
			return 0, false
		}
		secs := oh*3600 + om*60
		if off[0] == '-' {
			secs = -secs
		}
		loc = time.FixedZone("", secs)
	}
	t := time.Date(year, time.Month(month), day, hour, minute, sec, msec*int(time.Millisecond), loc)
	return t.UnixMilli(), true
}

// epochMsRe: a 13–15 digit epoch-milliseconds value (same rule as the original service).
var epochMsRe = regexp.MustCompile(`^\d{13,15}$`)

func parseInt64(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}
