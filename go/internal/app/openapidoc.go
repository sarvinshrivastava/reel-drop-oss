package app

// The OpenAPI document at GET /openapi.json and the read-only Swagger UI at /docs/
// (R32, Go-only routes).
//
// openapi.json is generated from openapi.yaml by `go run ./scripts/genopenapi` (run from go/;
// compact JSON in authored key order, the bytes JSON.stringify(YAML.parse(yaml)) gives) and
// committed; CI fails if regenerating changes it. The docs page runs in a CSP sandbox without
// allow-same-origin: an opaque origin, so the vendored bundle can never read the master
// token the dashboards keep in localStorage. That is also why /openapi.json carries
// access-control-allow-origin: * (the sandboxed page fetches it as Origin: null).

import (
	_ "embed"
	"net/http"
	"strings"
)

//go:embed openapi.json
var openapiJSON []byte

// docsSecurityHeaders: sandbox without allow-same-origin; allow-popups(+escape) only lets
// description links (target=_blank) open as normal pages in a new tab.
var docsSecurityHeaders = map[string]string{
	"Content-Security-Policy": "sandbox allow-scripts allow-popups allow-popups-to-escape-sandbox; default-src 'self'; img-src 'self' data:; object-src 'none'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'",
	"X-Frame-Options":         "DENY",
	"X-Content-Type-Options":  "nosniff",
	"Referrer-Policy":         "no-referrer",
}

// docsFiles is a fixed map, so no path traversal is possible.
var docsFiles = map[string]string{
	"/docs/":                     "index.html",
	"/docs/init.js":              "init.js",
	"/docs/swagger-ui.css":       "swagger-ui.css",
	"/docs/swagger-ui-bundle.js": "swagger-ui-bundle.js",
}

var docsVersioned = map[string]bool{"/docs/swagger-ui.css": true, "/docs/swagger-ui-bundle.js": true}

func isDocsPath(p string) bool { _, ok := docsFiles[p]; return ok }

// docsVersion is the vendored Swagger UI version, the ?v= cache key.
func docsVersion() string {
	b, err := publicFS.ReadFile("public/apidocs/VERSION")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func serveOpenapi(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Type", "application/json")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Access-Control-Allow-Origin", "*")
	if len(openapiJSON) == 0 {
		h.Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":"openapi document unavailable"}`))
		return
	}
	h.Set("Cache-Control", "no-cache")
	_, _ = w.Write(openapiJSON)
}

func serveDocsFile(w http.ResponseWriter, r *http.Request, path string) {
	for k, v := range docsSecurityHeaders {
		w.Header().Set(k, v)
	}
	name := docsFiles[path]
	body, err := publicFS.ReadFile("public/apidocs/" + name)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("Not found"))
		return
	}
	cache := "no-cache"
	if docsVersioned[path] && r.URL.Query().Get("v") == docsVersion() {
		cache = "public, max-age=31536000, immutable"
	}
	w.Header().Set("Cache-Control", cache)
	w.Header().Set("Content-Type", contentTypeForDocs(name))
	_, _ = w.Write(body)
}

func contentTypeForDocs(name string) string {
	switch {
	case strings.HasSuffix(name, ".html"):
		return "text/html;charset=utf-8"
	case strings.HasSuffix(name, ".js"):
		return "text/javascript;charset=utf-8"
	case strings.HasSuffix(name, ".css"):
		return "text/css;charset=utf-8"
	}
	return "application/octet-stream"
}
