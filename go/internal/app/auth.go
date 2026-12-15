package app

// Bearer-token auth for the agent-facing API.
// Constant-time comparison (via SHA-256 digests) and per-IP failure
// throttling. /v/* video URLs are deliberately public and unguessable.

import (
	"fmt"
	"net/http"
	"strings"
	"sync"
)

const authWindowMs int64 = 60_000
const authMaxFailures = 20
const authGlobalBurst = 200

var (
	authMu       sync.Mutex
	failures     = map[string]*failureEntry{}
	globalWindow = struct {
		count   int64
		resetAt int64
		paged   bool
	}{}
	loggedForwarded   = map[bool]bool{} // guarded by authMu
	trustedProxyCache []ipMatcher
	trustedProxyOnce  sync.Once
)

type failureEntry struct {
	count   int64
	resetAt int64
}

// trustedProxies: TRUSTED_PROXY_IPS parsed once (boot calls it right after
// assertConfig; the Once keeps any earlier caller race-free).
func trustedProxies() []ipMatcher {
	trustedProxyOnce.Do(func() {
		trustedProxyCache, _ = parseIPList(config.TRUSTED_PROXY_IPS)
	})
	return trustedProxyCache
}

// trustedPeer: loopback or TRUSTED_PROXY_IPS. Any other RFC 1918 peer is NOT
// trusted (a shared docker network must not rotate X-Real-IP).
func trustedPeer(peer string) bool {
	return ipMatchesAny(peer, loopbackPeers) || ipMatchesAny(peer, trustedProxies())
}

// isTrustedProxyPeer: a LISTED proxy only (loopback not included) — plr.go
// refuses such peers: an external scheduler callback never arrives via the proxy.
func isTrustedProxyPeer(peer *string) bool {
	if peer == nil {
		return false
	}
	return ipMatchesAny(normalizeIP(*peer), trustedProxies())
}

// clientIP: which IP throttling keys on. Forwarding headers are believed
// only from a trusted proxy. nginx sets x-real-ip itself; x-forwarded-for's
// LAST entry is the proxy-appended $remote_addr — never the first.
// A nil or empty peer (unknown socket) → fallback: the headers never
// decide without a known peer.
func clientIP(r *http.Request, fallback string, peer *string) string {
	if peer == nil || *peer == "" {
		return fallback
	}
	{
		p := normalizeIP(*peer)
		trusted := trustedPeer(p)
		forwarded := len(r.Header.Values("x-real-ip")) > 0 || len(r.Header.Values("x-forwarded-for")) > 0
		first := false
		if forwarded {
			authMu.Lock()
			if !loggedForwarded[trusted] {
				loggedForwarded[trusted] = true
				first = true
			}
			authMu.Unlock()
		}
		if first {
			if trusted {
				logInfo("[auth] first forwarded request: peer=%s trusted=true", p)
			} else {
				logWarn("[auth] first forwarded request: peer=%s trusted=false — headers ignored; if this is the nginx ingress gateway every public client shares one throttle bucket: list it in TRUSTED_PROXY_IPS", p)
			}
		}
		if !trusted {
			return p
		}
	}
	if realIP := strings.TrimSpace(r.Header.Get("x-real-ip")); realIP != "" {
		return realIP
	}
	if xff := r.Header.Get("x-forwarded-for"); xff != "" {
		var parts []string
		for _, p := range strings.Split(xff, ",") {
			if t := strings.TrimSpace(p); t != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) > 0 {
			return parts[len(parts)-1]
		}
	}
	// A trusted peer that forwarded nothing is itself the client.
	return normalizeIP(*peer)
}

type AgentResolution struct {
	Agent       string
	Limited     bool
	Unavailable bool
	Rejected    bool
}

// resolveAgent: in this exact order —
//  1. agent token (hash-map hit) → the label, NO throttle check;
//  2. IP throttled → limited (master and the env bridge stay behind it);
//  3. master (constant-time);
//  4. pre-import env bridge;
//  5. agent store unavailable → unavailable (503, failure recorded);
//  6. failure recorded → rejected (401). Never throws.
func resolveAgent(presented, ip string) (res AgentResolution) {
	defer func() {
		if r := recover(); r != nil {
			logWarn("[auth] resolveAgent recovered: %v", r)
			res = AgentResolution{Rejected: true}
		}
	}()
	if presented != "" {
		ensureLoaded()
		if label := agentByHash(hashToken(presented)); label != "" {
			touchLastUsed(label)
			return AgentResolution{Agent: label}
		}
	}
	if isAuthRateLimited(ip) {
		return AgentResolution{Limited: true}
	}
	if presented != "" {
		if config.MASTER_TOKEN != "" && tokenEqual(presented, config.MASTER_TOKEN) {
			return AgentResolution{Agent: "master"}
		}
		if bridged := envBridgeLabel(presented); bridged != "" {
			return AgentResolution{Agent: bridged}
		}
	}
	recordAuthFailure(ip)
	if presented != "" && agentStoreUnavailable() {
		return AgentResolution{Unavailable: true}
	}
	return AgentResolution{Rejected: true}
}

func pruneFailures(now int64) {
	for ip, entry := range failures {
		if now > entry.resetAt {
			delete(failures, ip)
		}
	}
}

func isAuthRateLimited(ip string) bool {
	authMu.Lock()
	defer authMu.Unlock()
	now := nowMs()
	entry, ok := failures[ip]
	if !ok || now > entry.resetAt {
		return false
	}
	return entry.count >= authMaxFailures
}

// recordAuthFailure: the per-IP throttle is the only limit in front of an
// 8-char master token, so log every IP that hits the limit and page ops on
// a cross-IP burst. Visibility only: refusing master globally would let an
// attacker lock the operator out.
func recordAuthFailure(ip string) {
	authMu.Lock()
	now := nowMs()
	pruneFailures(now)
	if now > globalWindow.resetAt {
		globalWindow.count = 0
		globalWindow.resetAt = now + authWindowMs
		globalWindow.paged = false
	}
	globalWindow.count++
	burst := false
	burstCount := globalWindow.count
	if globalWindow.count >= authGlobalBurst && !globalWindow.paged {
		globalWindow.paged = true
		burst = true
	}
	entry, ok := failures[ip]
	if !ok || now > entry.resetAt {
		failures[ip] = &failureEntry{count: 1, resetAt: now + authWindowMs}
	} else {
		entry.count++
		if entry.count == authMaxFailures {
			logWarn("[auth] %s hit the auth-failure limit (%d/min) — throttled", ip, authMaxFailures)
		}
	}
	authMu.Unlock()
	if burst {
		logError("[auth] %d auth failures in the last minute across all IPs — possible brute force", burstCount)
		safeGo("auth burst page", func() {
			notifyFail("Auth failure burst",
				fmt.Sprintf("%d failed bearer-token attempts in a minute across all IPs. Check /api/logs; rotate MASTER_TOKEN if unsure.", burstCount))
		})
	}
}
