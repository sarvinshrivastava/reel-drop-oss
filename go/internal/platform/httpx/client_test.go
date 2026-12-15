package httpx

import (
	"errors"
	"net/http"
	"strings"
	"testing"
)

// A transport failure must not carry the request URL's path or query (X2: Graph GETs put
// access_token in the query; ntfy URLs carry the topic).
func TestFetchErrorHasNoPathOrQuery(t *testing.T) {
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:1/v23.0/me?access_token=SECRETTOKEN&fields=id", nil)
	_, _, _, err := Fetch(&http.Client{}, req, 2000)
	if err == nil {
		t.Fatal("expected a connection error")
	}
	if s := err.Error(); strings.Contains(s, "SECRETTOKEN") || strings.Contains(s, "/v23.0/me") {
		t.Fatalf("error leaks the URL: %s", s)
	}
	var te *transportError
	if !errors.As(err, &te) || te.Host != "http://127.0.0.1:1" {
		t.Fatalf("want transportError with host only, got %T %v", err, err)
	}
}
