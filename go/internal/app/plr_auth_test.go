package app

import (
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"
)

// X3: auth state shared by concurrent requests (plan §2.2). Run with -race.

func tPlrResetAuth() {
	authMu.Lock()
	failures = map[string]*failureEntry{}
	globalWindow.count, globalWindow.resetAt, globalWindow.paged = 0, 0, false
	loggedForwarded = map[bool]bool{}
	authMu.Unlock()
	tPlrResetTrustedProxies()
}

func TestForwardedLogConcurrent(_ *testing.T) {
	config.TRUSTED_PROXY_IPS = "192.0.2.1"
	tPlrResetAuth()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		tPlrGo(&wg, func() {
			r := httptest.NewRequest("GET", "/api/reels", nil)
			r.Header.Set("X-Real-Ip", "203.0.113.9")
			peer := "192.0.2.1"
			if i%2 == 0 {
				peer = "10.9.9.9"
			}
			_ = clientIP(r, "unknown", &peer)
		})
	}
	wg.Wait()
}

func TestTrustedProxyInitRace(t *testing.T) {
	config.TRUSTED_PROXY_IPS = "192.0.2.1, 10.0.0.0/8"
	var wg sync.WaitGroup
	for round := 0; round < 20; round++ {
		tPlrResetTrustedProxies()
		for i := 0; i < 8; i++ {
			wg.Add(1)
			tPlrGo(&wg, func() {
				if !trustedPeer("192.0.2.1") {
					t.Errorf("listed proxy not trusted")
				}
			})
		}
		wg.Wait()
	}
}

func TestGlobalWindowRace(_ *testing.T) {
	tPlrResetAuth()
	config.NTFY_TOPIC_FAIL = ""
	var wg sync.WaitGroup
	for i := 0; i < 300; i++ {
		wg.Add(1)
		ip := fmt.Sprintf("198.51.100.%d", i%250)
		tPlrGo(&wg, func() { recordAuthFailure(ip) })
	}
	wg.Wait()
}

// clientIP(req, fallback, nil): an unknown socket peer never lets the
// headers decide.
func TestClientIpNilPeerFallsBack(t *testing.T) {
	tPlrResetAuth()
	r := httptest.NewRequest("GET", "/api/reels", nil)
	r.Header.Set("X-Real-Ip", "203.0.113.9")
	if got := clientIP(r, "unknown", nil); got != "unknown" {
		t.Fatalf("clientIP(nil peer) = %q, want the fallback", got)
	}
}

// tPlrGo runs fn on a goroutine that marks wg done.
func tPlrGo(wg *sync.WaitGroup, fn func()) {
	go func() {
		defer wg.Done()
		fn()
	}()
}
