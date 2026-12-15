// Command reeldrop is the reel-drop service: Instagram Reels publishing and insights.
//
//	reeldrop [serve]     run the service (default)
//	reeldrop healthcheck GET http://127.0.0.1:$PORT/healthz; exit 0 on 200, else 1
//	reeldrop version     print the build version
package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/app"
)

// version is set at build time: -ldflags "-X main.version=<git sha>".
var version = "dev"

func main() {
	os.Exit(run(os.Args[1:], os.Getenv, os.Stdout, os.Stderr))
}

func run(args []string, getenv func(string) string, stdout, stderr io.Writer) int {
	cmd := "serve"
	if len(args) > 0 {
		cmd = args[0]
	}
	switch cmd {
	case "serve":
		app.Main()
		return 0
	case "healthcheck":
		return healthcheck(healthURL(getenv), stderr)
	case "version":
		_, _ = fmt.Fprintln(stdout, version)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "unknown command %q (use serve, healthcheck or version)\n", cmd)
		return 2
	}
}

func healthURL(getenv func(string) string) string {
	port := getenv("PORT")
	if port == "" {
		port = "3000"
	}
	return "http://127.0.0.1:" + port + "/healthz"
}

// healthcheck replaces the busybox wget probe once compose switches to it.
func healthcheck(url string, stderr io.Writer) int {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "healthcheck:", err)
		return 1
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "healthcheck:", err)
		return 1
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<16))
	if res.StatusCode != http.StatusOK {
		_, _ = fmt.Fprintln(stderr, "healthcheck: status", res.StatusCode)
		return 1
	}
	return 0
}
