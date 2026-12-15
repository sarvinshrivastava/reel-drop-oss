package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// tHttpMaster is the master token every http-slice test authenticates with.
const tHttpMaster = "test-master-token-0123456789abcdef"

// tHttpSlug is the one manifest account the http-slice tests publish to.
const tHttpSlug = "acct"

// tHttpEnv: a fresh DB, a master token, a one-account registry whose account
// has a token, and a fake ffprobe that reports a valid reel. Returns a test
// server over the real router. Package globals are shared: no t.Parallel().
func tHttpEnv(t *testing.T) *httptest.Server {
	t.Helper()
	dir := newTestDB(t)
	prevMaster := config.MASTER_TOKEN
	config.MASTER_TOKEN = tHttpMaster
	t.Cleanup(func() { config.MASTER_TOKEN = prevMaster })
	if err := os.MkdirAll(config.VIDEOS_DIR, 0o755); err != nil {
		t.Fatal(err)
	}
	// Pre-set the env-agent import flag: importEnvAgentsOnce (agents.go, ig
	// slice) still calls setMeta(appCtx) inside its withTx and would deadlock
	// on a fresh DB (reported to the coordinator).
	setMeta(appCtx, agentImportFlag, "1")
	entry := ManifestEntry{Slug: tHttpSlug, Label: "Test", TokenKey: "IG_TOKEN_ACCT", Login: LoginInstagram, IsDefault: true}
	setRegistry(&Registry{Mode: "manifest", Accounts: []ManifestEntry{entry}, DefaultSlug: tHttpSlug, Source: "cache"})
	applyToken("IGAAtesttoken0123456789", nowMs(), false, contextFor(entry).TokenAccountCtx)
	tHttpFakeProbe(t, dir, tHttpValidProbe)
	// One revoked agent row: an EMPTY agent_tokens table still reads as "store
	// unavailable" until X8 (ig slice) lands; revoked rows count, as in prod.
	insertAgentTokenRow(appCtx, "zz-retired", hashToken("retired-token-value-0123456789abcdef"), []string{}, nowMs(), true)
	revokeAgentTokenRow(appCtx, "zz-retired", nowMs())
	loadAgents()
	srv := httptest.NewServer(startServer().Handler)
	// Redirects are part of what the tests check: never follow them.
	srv.Client().CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	t.Cleanup(srv.Close)
	return srv
}

const tHttpValidProbe = `{"format":{"format_name":"mov,mp4,m4a,3gp,3g2,mj2","duration":"10.0"},` +
	`"streams":[{"codec_type":"video","codec_name":"h264","width":1080,"height":1920,"r_frame_rate":"30/1","duration":"10.0"},` +
	`{"codec_type":"audio","codec_name":"aac","channels":2,"sample_rate":"44100"}]}`

// tHttpFakeProbe points ffprobe at a script that prints `out` (restored in Cleanup).
func tHttpFakeProbe(t *testing.T, dir, out string) {
	t.Helper()
	jsonPath := filepath.Join(dir, "probe.json")
	if err := os.WriteFile(jsonPath, []byte(out), 0o600); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "fake-ffprobe")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncat '"+jsonPath+"'\n"), 0o700); err != nil { //nolint:gosec // test script
		t.Fatal(err)
	}
	prev := ffprobeBin
	ffprobeBin = script
	t.Cleanup(func() { ffprobeBin = prev })
}

// tHttpRes: the parts of a response the tests read (the body is already
// drained and closed).
type tHttpRes struct {
	StatusCode int
	Header     http.Header
}

// tHttpDo sends a request with the master token (auth "" = no header).
func tHttpDo(t *testing.T, srv *httptest.Server, method, path, auth string, body io.Reader, hdr map[string]string) (tHttpRes, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, body)
	if err != nil {
		t.Fatal(err)
	}
	if auth != "" {
		req.Header.Set("Authorization", "Bearer "+auth)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return tHttpRes{StatusCode: res.StatusCode, Header: res.Header}, string(b)
}

// tHttpFutureISO: a publish_at an hour ahead, in the ISO form agents send.
func tHttpFutureISO() string {
	return strings.Replace(isoMs(nowMs()+3_600_000), ".000Z", "Z", 1)
}
