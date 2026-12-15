package app

import (
	"net/http/httptest"
	"testing"
)

// Response bodies encode like JSON.stringify: & < > literal, no trailing newline (parity D3/D1).
func TestJSONBodyLikeJS(t *testing.T) {
	rec := httptest.NewRecorder()
	apiJSON(rec, 200, map[string]any{"caption": "a & <b>"})
	if got, want := rec.Body.String(), `{"caption":"a & <b>"}`; got != want {
		t.Fatalf("body = %q, want %q", got, want)
	}
}
