package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/ntfy"
)

// tDataLogsAfter returns the log ring text written after cursor.
func tDataLogsAfter(cursor int64) string {
	lines, _ := logsSince(cursor, 1000)
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.Text)
		b.WriteByte('\n')
	}
	return b.String()
}

func tDataLogCursor() int64 {
	_, next := logsSince(0, 1)
	return next
}

// X2: Go's *url.Error text embeds the full request URL, and Graph GETs carry
// access_token in the query. A transport failure must surface only
// "<op> <scheme>://<host>: <cause>".
func TestIgTransportErrorHasNoToken(t *testing.T) {
	newTestDB(t)
	g := tDataNewFakeGraph(t)
	act := tDataSetupAccount(t, g)
	g.mu.Lock()
	g.Reset["/"+g.IG] = true
	g.mu.Unlock()

	_, err := igCall(act, "GET", "/"+g.IG, map[string]string{"fields": "username"}, 0)
	if err == nil {
		t.Fatal("igCall succeeded against a reset connection")
	}
	msg := err.Error()
	if strings.Contains(msg, tDataToken) || strings.Contains(msg, "access_token") || strings.Contains(msg, "fields=") {
		t.Fatalf("transport error leaks the request URL: %q", msg)
	}
	if !strings.Contains(msg, g.Srv.URL) {
		t.Fatalf("transport error should still name the host: %q", msg)
	}
}

// X2: a refresh that fails at the network level returns RefreshResult.Message
// (sent to master in the /api/token/refresh 502 body) without the token.
func TestRefreshMessageHasNoToken(t *testing.T) {
	newTestDB(t)
	g := tDataNewFakeGraph(t)
	act := tDataSetupAccount(t, g)
	act.Login = LoginInstagram

	vault := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("content-type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"key": act.TokenKey, "value": tDataToken})
	}))
	t.Cleanup(vault.Close)
	tDataWithConfig(t, func(c *Config) {
		c.VAULT_BASE_URL = vault.URL
		c.VAULT_TOKEN = "vault-test"
		c.TOKEN_SELFTEST_ARMED = false
	})
	g.mu.Lock()
	g.Reset["/refresh_access_token"] = true
	g.mu.Unlock()

	res := runRefreshCycleForce(nowMs(), &act, true)
	if res.Status != "http-failed" {
		t.Fatalf("status = %q (%s), want http-failed", res.Status, res.Message)
	}
	if strings.Contains(res.Message, tDataToken) || strings.Contains(res.Message, "access_token") {
		t.Fatalf("refresh message leaks the token: %q", res.Message)
	}
}

// X2: ntfy topic names act as credentials; a failed send must not log the
// topic URL.
func TestNtfyWarnLogHasNoTopic(t *testing.T) {
	dead := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	base := dead.URL
	dead.Close() // connection refused from now on
	const topic = "secret-topic-k8s9f2"
	tDataWithConfig(t, func(c *Config) {
		c.NTFY_BASE = base
		c.NTFY_TOPIC_FAIL = topic
		c.NTFY_TIMEOUT_MS = 2_000
	})
	cursor := tDataLogCursor()
	if ntfy.Send(topic, "title", "message", "high", "fail") {
		t.Fatal("ntfy.Send reported delivery to a closed server")
	}
	logs := tDataLogsAfter(cursor)
	if !strings.Contains(logs, "[ntfy]") {
		t.Fatalf("expected an [ntfy] warn line, got %q", logs)
	}
	if strings.Contains(logs, topic) {
		t.Fatalf("ntfy warn log leaks the topic: %q", logs)
	}
}
