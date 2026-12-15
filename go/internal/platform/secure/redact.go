package secure

// Scrub credentials from text that leaves the process
// (logs, the dashboard ring, the log file, ntfy bodies, persisted reel
// errors). Graph error texts and request URLs can carry an access token.

import "regexp"

const redactMask = "[redacted]"

var redactPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)([?&](?:access_token|refresh_token|fb_exchange_token|input_token|client_secret|appsecret_proof|password)=)[^&\s"'<>]+`),
	regexp.MustCompile(`(?i)("(?:[a-z_]*access_token|token|secret|[a-z_]+_token|[a-z_]+_secret)"\s*:\s*")[^"]*(")`),
	regexp.MustCompile(`(?i)(\b(?:[a-z_]*access_token|token|secret|[a-z_]+_token|[a-z_]+_secret)\s*:\s*')[^']*(')`),
	regexp.MustCompile(`(?i)((?:^|[\s{,])(?:[a-z_]*access_token|token|secret|[a-z_]+_token|[a-z_]+_secret)\s*:\s*")[^"]*(")`),
	regexp.MustCompile(`(?i)(\bBearer\s+)[A-Za-z0-9._~+/=-]+`),
	// OAuth: only a token-shaped value ("Invalid OAuth access token" stays readable).
	regexp.MustCompile(`(?i)(\bOAuth\s+)[A-Za-z0-9._~+/=-]{20,}`),
	regexp.MustCompile(`(?i)(\bx-vault-token["']?\s*[:=]\s*["']?)[^\s"',}]+`),
}

// Redact scrubs credentials (tokens, secrets, bearer values) from text that leaves the process.
func Redact(text string) string {
	out := text
	for _, re := range redactPatterns {
		out = re.ReplaceAllString(out, "${1}"+redactMask+"${2}")
	}
	return out
}
