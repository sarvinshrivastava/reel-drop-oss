package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHealthcheckSubcommand(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		want   int
	}{{"healthy", 200, 0}, {"unhealthy", 503, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/healthz" {
					t.Errorf("path = %s", r.URL.Path)
				}
				w.WriteHeader(tc.status)
			}))
			defer srv.Close()
			port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
			var stderr bytes.Buffer
			got := run([]string{"healthcheck"}, func(k string) string {
				if k == "PORT" {
					return port
				}
				return ""
			}, &bytes.Buffer{}, &stderr)
			if got != tc.want {
				t.Fatalf("exit = %d, want %d (%s)", got, tc.want, stderr.String())
			}
		})
	}
	var stderr bytes.Buffer
	if got := run([]string{"healthcheck"}, func(string) string { return "1" }, &bytes.Buffer{}, &stderr); got != 1 {
		t.Fatalf("unreachable port: exit = %d, want 1", got)
	}
}

func TestVersionAndUnknownSubcommand(t *testing.T) {
	var out bytes.Buffer
	if run([]string{"version"}, func(string) string { return "" }, &out, &bytes.Buffer{}) != 0 || strings.TrimSpace(out.String()) != version {
		t.Fatalf("version output %q", out.String())
	}
	if run([]string{"nope"}, func(string) string { return "" }, &bytes.Buffer{}, &bytes.Buffer{}) != 2 {
		t.Fatal("unknown subcommand must exit 2")
	}
}
