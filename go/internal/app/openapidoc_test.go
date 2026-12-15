package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// R32 / Phase F: /openapi.json and /docs/.
func TestOpenapiJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	serveOpenapi(rec)
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	for k, v := range map[string]string{"Content-Type": "application/json", "Access-Control-Allow-Origin": "*", "X-Content-Type-Options": "nosniff", "Cache-Control": "no-cache"} {
		if got := rec.Header().Get(k); got != v {
			t.Errorf("%s = %q, want %q", k, got, v)
		}
	}
	var doc map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("not JSON: %v", err)
	}
	if v, _ := doc["openapi"].(string); !strings.HasPrefix(v, "3.1") {
		t.Fatalf("openapi version = %v", doc["openapi"])
	}
}

func TestDocsSandboxAndCache(t *testing.T) {
	v := docsVersion()
	if v != "5.33.1" {
		t.Fatalf("VERSION = %q", v)
	}
	cases := []struct{ path, query, cache string }{
		{"/docs/", "", "no-cache"},
		{"/docs/init.js", "", "no-cache"},
		{"/docs/swagger-ui.css", "", "no-cache"},
		{"/docs/swagger-ui-bundle.js", "v=" + v, "public, max-age=31536000, immutable"},
		{"/docs/swagger-ui.css", "v=old", "no-cache"},
	}
	for _, c := range cases {
		req := httptest.NewRequest(http.MethodGet, c.path+"?"+c.query, nil)
		rec := httptest.NewRecorder()
		serveDocsFile(rec, req, c.path)
		if rec.Code != 200 {
			t.Fatalf("%s: status %d", c.path, rec.Code)
		}
		if got := rec.Header().Get("Cache-Control"); got != c.cache {
			t.Errorf("%s?%s cache = %q, want %q", c.path, c.query, got, c.cache)
		}
		if csp := rec.Header().Get("Content-Security-Policy"); !strings.HasPrefix(csp, "sandbox allow-scripts allow-popups allow-popups-to-escape-sandbox;") || strings.Contains(csp, "allow-same-origin") {
			t.Errorf("%s CSP = %q", c.path, csp)
		}
	}
	if isDocsPath("/docs/../public/index.html") || isDocsPath("/docs/LICENSE") {
		t.Fatal("docs path map must be fixed")
	}
}

// The vendored assets are pinned by sha256 (swagger-ui-dist 5.33.1).
func TestDocsVendorPinned(t *testing.T) {
	pins := map[string]string{
		"public/apidocs/swagger-ui-bundle.js": "050bc415ee7048dcd881682678f720264e7da5e373f7461d7c58c755305255f7",
		"public/apidocs/swagger-ui.css":       "1ac324f7dcd27e4b9386b4bd6421271ec147e922a22c05ba24b11515e9aa6321",
	}
	for p, want := range pins {
		b, err := publicFS.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(b)
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Errorf("%s sha256 = %s, want %s", p, got, want)
		}
	}
}

func TestAgentPromptLinksDocs(t *testing.T) {
	newTestDB(t)
	out := buildAgentPrompt("a1", nil)
	if !strings.Contains(out, "/docs/ (OpenAPI document: ") || !strings.Contains(out, "/openapi.json)") {
		t.Fatalf("briefing lacks the API reference line")
	}
}
