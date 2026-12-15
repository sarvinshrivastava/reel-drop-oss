package app

import (
	"net/http/httptest"
	"strings"
	"testing"
)

const tHttpSecret = "IGAAsecretTokenValue0123456789"

// X2: a refresh that fails at the transport level must not hand the access
// token (carried in Go's *url.Error URL) back in the 502 body.
func TestRefresh502HasNoToken(t *testing.T) {
	msg := `Get "https://graph.instagram.com/refresh_access_token?grant_type=ig_refresh_token&access_token=` + tHttpSecret + `": dial tcp: lookup graph.instagram.com: no such host`
	for _, status := range []string{"http-failed", "meta-rejected", "vault-write-failed", "skipped"} {
		rec := httptest.NewRecorder()
		refreshResponse(rec, RefreshResult{Status: status, Message: msg}, IgAccountContext{Slug: tHttpSlug})
		if strings.Contains(rec.Body.String(), tHttpSecret) {
			t.Errorf("%s: body leaks the token: %s", status, rec.Body.String())
		}
	}
}

// X2: master /api/account 502 carries the Graph error text, redacted. The
// test runs offline, so the Graph call fails with a *url.Error naming the URL.
func TestAccount502HasNoToken(t *testing.T) {
	srv := tHttpEnv(t)
	entry := ManifestEntry{Slug: tHttpSlug, Label: "Test", TokenKey: "IG_TOKEN_ACCT", Login: LoginInstagram, IsDefault: true}
	applyToken(tHttpSecret, nowMs(), false, contextFor(entry).TokenAccountCtx)
	res, body := tHttpDo(t, srv, "GET", "/api/account", tHttpMaster, nil, nil)
	if res.StatusCode != 502 {
		t.Skipf("Graph reachable or cached (status %d); the sink is covered by the redact call", res.StatusCode)
	}
	if strings.Contains(body, tHttpSecret) {
		t.Fatalf("502 body leaks the token: %s", body)
	}
}
