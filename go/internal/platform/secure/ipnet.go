package secure

// Which socket peers may set the client-IP headers.
// Loopback and TRUSTED_PROXY_IPS only; other RFC 1918 peers are NOT trusted.
// IPv4 CIDRs; IPv6 by exact address.

import (
	"regexp"
	"strconv"
	"strings"
)

// IPMatcher reports whether an address matches one TRUSTED_PROXY_IPS entry.
type IPMatcher func(ip string) bool

var ipv6EntryRe = regexp.MustCompile(`^[0-9a-f:]+$`)

// NormalizeIP lower-cases an address and unwraps IPv4-mapped IPv6.
func NormalizeIP(ip string) string {
	s := strings.ToLower(strings.TrimSpace(ip))
	if strings.HasPrefix(s, "::ffff:") && strings.Contains(s, ".") {
		return s[7:]
	}
	return s
}

var ipv4PartRe = regexp.MustCompile(`^\d{1,3}$`)

func ipv4ToInt(ip string) (uint32, bool) {
	parts := strings.Split(ip, ".")
	if len(parts) != 4 {
		return 0, false
	}
	var n uint32
	for _, p := range parts {
		if !ipv4PartRe.MatchString(p) {
			return 0, false
		}
		v, err := strconv.Atoi(p)
		if err != nil || v > 255 {
			return 0, false
		}
		n = n*256 + uint32(v) //nolint:gosec // G115: v is checked to be 0..255 above
	}
	return n, true
}

// parseIPEntry: an IPv4 address, an IPv4 CIDR, or an exact IPv6 address.
func parseIPEntry(entry string) IPMatcher {
	e := NormalizeIP(entry)
	if strings.Contains(e, ":") {
		if !ipv6EntryRe.MatchString(e) {
			return nil
		}
		return func(ip string) bool { return NormalizeIP(ip) == e }
	}
	addr, bitsRaw, hasBits := strings.Cut(e, "/")
	base, ok := ipv4ToInt(addr)
	if !ok {
		return nil
	}
	bits := 32
	if hasBits {
		if !regexp.MustCompile(`^\d{1,2}$`).MatchString(bitsRaw) {
			return nil
		}
		b, err := strconv.Atoi(bitsRaw)
		if err != nil || b > 32 {
			return nil
		}
		bits = b
	}
	var size uint64 = 1 << (32 - bits)
	start := uint64(base) / size * size
	return func(ip string) bool {
		n, ok := ipv4ToInt(NormalizeIP(ip))
		return ok && uint64(n) >= start && uint64(n) < start+size
	}
}

// ParseIPList parses a space/comma separated list of IPv4 CIDRs and exact addresses.
func ParseIPList(raw string) (matchers []IPMatcher, invalid []string) {
	for _, entry := range strings.FieldsFunc(raw, func(r rune) bool { return r == ',' || r == ' ' || r == '\t' || r == '\n' }) {
		if m := parseIPEntry(entry); m != nil {
			matchers = append(matchers, m)
		} else {
			invalid = append(invalid, entry)
		}
	}
	return matchers, invalid
}

// LoopbackPeers matches 127.0.0.0/8 and ::1.
var LoopbackPeers, _ = ParseIPList("127.0.0.0/8 ::1")

// IPMatchesAny reports whether ip matches any matcher.
func IPMatchesAny(ip string, ms []IPMatcher) bool {
	for _, m := range ms {
		if m(ip) {
			return true
		}
	}
	return false
}
