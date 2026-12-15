package app

import "github.com/sarvinshrivastava/reel-drop-oss/go/internal/platform/secure"

// Unexported names kept for the app's call sites; the code lives in internal/platform/secure.

type ipMatcher = secure.IPMatcher

var loopbackPeers = secure.LoopbackPeers

func redact(text string) string                   { return secure.Redact(text) }
func normalizeIP(ip string) string                { return secure.NormalizeIP(ip) }
func ipMatchesAny(ip string, ms []ipMatcher) bool { return secure.IPMatchesAny(ip, ms) }
func parseIPList(raw string) ([]ipMatcher, []string) {
	return secure.ParseIPList(raw)
}
