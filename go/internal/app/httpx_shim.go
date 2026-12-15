package app

import (
	"net/http"

	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/platform/httpx"
)

// Unexported names kept for the app's call sites; the code lives in internal/platform/httpx.

type jsonBodyResult = httpx.JSONBody

// defaultHTTPClient: the one outbound client (Graph, vault, ntfy, refresh, plr); tests swap it.
var defaultHTTPClient = &http.Client{}

func readJSONBody(r *http.Request) jsonBodyResult {
	return httpx.ReadJSONBody(r, 0)
}
func isTimeoutError(err error) bool     { return httpx.IsTimeout(err) }
func toJSON(body []byte) map[string]any { return httpx.ToJSON(body) }
func fetchWithTimeout(client *http.Client, req *http.Request, timeoutMs int64) ([]byte, int, http.Header, error) {
	return httpx.Fetch(client, req, timeoutMs)
}
