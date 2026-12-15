package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// tDataFakeGraph is an in-process Instagram Graph API double for tests. It is
// shared by the slices of the Go port: keep the exported-ish surface stable.
//
// Routing (the /vXX.0 prefix is ignored):
//
//	POST /{ig}/media                → creates a container {id: "cont-N"}
//	GET  /{container}               → next status_code from StatusSeq (last one repeats)
//	POST /{ig}/media_publish        → per PublishMode (see below), {id: "media-N"}
//	GET  /{media}?fields=permalink  → {permalink}
//	GET  /{ig}/media                → Media listing, newest first
//	GET  /{ig}/content_publishing_limit → {data:[{quota_usage, config:{quota_total}}]}
//	GET  /refresh_access_token      → {access_token: RefreshToken, expires_in}
//	GET  /{ig} (anything else)      → {id, username, followers_count, media_count}
//
// PublishMode:
//
//	"commit-reply" (default) records the media and answers;
//	"commit-hold"  records the media, then holds the response until Release();
//	"no-commit"    records nothing and answers HTTP 500.
//
// Fail maps a path suffix (e.g. "/media_publish") to an HTTP status with a
// Graph error body; Reset lists path suffixes whose connection is dropped
// without a response (a transport error on the client side).
type tDataFakeGraph struct {
	Srv *httptest.Server
	IG  string // the IG user id the fake serves

	mu            sync.Mutex
	Calls         []tDataGraphCall
	StatusSeq     []string
	statusIdx     map[string]int
	PublishMode   string
	Media         []map[string]any
	Containers    map[string]string // container id → caption
	QuotaTotal    int64
	QuotaUsed     int64
	Followers     int64 // followers_count served for the IG user; 0 → 10 (the historical default)
	QuotaTopLevel bool  // answer {quota_total, quota_used} as strings at the top level
	RefreshToken  string
	Fail          map[string]int
	Reset         map[string]bool
	nextID        int
	hold          chan struct{}
	holding       chan struct{}
	released      bool
}

type tDataGraphCall struct {
	Method string
	Path   string
	Form   url.Values
}

func tDataNewFakeGraph(t *testing.T) *tDataFakeGraph {
	t.Helper()
	g := &tDataFakeGraph{
		IG:           "17841400000000001",
		StatusSeq:    []string{"IN_PROGRESS", "FINISHED"},
		statusIdx:    map[string]int{},
		PublishMode:  "commit-reply",
		Containers:   map[string]string{},
		QuotaTotal:   100,
		RefreshToken: "IGAArefreshed0123456789",
		Fail:         map[string]int{},
		Reset:        map[string]bool{},
		hold:         make(chan struct{}),
		holding:      make(chan struct{}, 8),
	}
	g.Srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(func() {
		g.Release()
		g.Srv.CloseClientConnections()
		g.Srv.Close()
	})
	return g
}

// Release lets every held media_publish response through (idempotent).
func (g *tDataFakeGraph) Release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.released {
		g.released = true
		close(g.hold)
	}
}

// WaitHolding blocks until a commit-hold publish is being held.
func (g *tDataFakeGraph) WaitHolding(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case <-g.holding:
	case <-time.After(d):
		t.Fatalf("fake graph: no publish was held within %s", d)
	}
}

// Count returns how many calls had a path ending in suffix with the method.
func (g *tDataFakeGraph) Count(method, suffix string) int {
	g.mu.Lock()
	defer g.mu.Unlock()
	n := 0
	for _, c := range g.Calls {
		if c.Method == method && strings.HasSuffix(c.Path, suffix) {
			n++
		}
	}
	return n
}

// CallsSnapshot returns a copy of the call log.
func (g *tDataFakeGraph) CallsSnapshot() []tDataGraphCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]tDataGraphCall(nil), g.Calls...)
}

func (g *tDataFakeGraph) id(prefix string) string {
	g.nextID++
	return fmt.Sprintf("%s-%d", prefix, g.nextID)
}

func tDataGraphJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("content-type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (g *tDataFakeGraph) serve(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	path := r.URL.Path
	if i := strings.Index(path[1:], "/"); strings.HasPrefix(path, "/v") && i > 0 && strings.Contains(path[:i+1], ".") {
		path = path[i+1:]
	}
	g.mu.Lock()
	g.Calls = append(g.Calls, tDataGraphCall{Method: r.Method, Path: path, Form: r.Form})
	for suffix := range g.Reset {
		if strings.HasSuffix(path, suffix) {
			g.mu.Unlock()
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
			return
		}
	}
	for suffix, status := range g.Fail {
		if strings.HasSuffix(path, suffix) {
			g.mu.Unlock()
			tDataGraphJSON(w, status, map[string]any{"error": map[string]any{
				"message": "fake graph failure", "code": 1, "type": "OAuthException"}})
			return
		}
	}
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case r.Method == "POST" && len(parts) == 2 && parts[1] == "media":
		id := g.id("cont")
		g.Containers[id] = r.Form.Get("caption")
		g.mu.Unlock()
		tDataGraphJSON(w, 200, map[string]any{"id": id})
	case r.Method == "POST" && len(parts) == 2 && parts[1] == "media_publish":
		mode := g.PublishMode
		if mode == "no-commit" {
			g.mu.Unlock()
			tDataGraphJSON(w, 500, map[string]any{"error": map[string]any{"message": "fake publish not committed", "code": 2}})
			return
		}
		id := g.id("media")
		g.Media = append([]map[string]any{{
			"id": id, "caption": g.Containers[r.Form.Get("creation_id")],
			"timestamp":          time.Now().UTC().Format("2006-01-02T15:04:05+0000"),
			"media_product_type": "REELS", "permalink": "https://www.instagram.com/reel/" + id + "/",
		}}, g.Media...)
		hold := g.hold
		g.mu.Unlock()
		if mode == "commit-hold" {
			g.holding <- struct{}{}
			<-hold
		}
		tDataGraphJSON(w, 200, map[string]any{"id": id})
	case r.Method == "GET" && len(parts) == 2 && parts[1] == "media":
		data := make([]any, 0, len(g.Media))
		for _, m := range g.Media {
			data = append(data, m)
		}
		g.mu.Unlock()
		tDataGraphJSON(w, 200, map[string]any{"data": data})
	case r.Method == "GET" && len(parts) == 2 && parts[1] == "content_publishing_limit":
		total, used := g.QuotaTotal, g.QuotaUsed
		top := g.QuotaTopLevel
		g.mu.Unlock()
		if top {
			tDataGraphJSON(w, 200, map[string]any{"quota_total": fmt.Sprint(total), "quota_used": fmt.Sprint(used)})
			return
		}
		tDataGraphJSON(w, 200, map[string]any{"data": []any{map[string]any{
			"quota_usage": used, "quota_used": used, "quota_total": total,
			"config": map[string]any{"quota_total": total}}}})
	case r.Method == "GET" && len(parts) == 1 && parts[0] == "refresh_access_token":
		tok := g.RefreshToken
		g.mu.Unlock()
		tDataGraphJSON(w, 200, map[string]any{"access_token": tok, "token_type": "bearer", "expires_in": 5184000})
	case r.Method == "GET" && len(parts) == 1:
		id := parts[0]
		if _, ok := g.Containers[id]; ok {
			i := g.statusIdx[id]
			code := g.StatusSeq[len(g.StatusSeq)-1]
			if i < len(g.StatusSeq) {
				code = g.StatusSeq[i]
			}
			g.statusIdx[id] = i + 1
			g.mu.Unlock()
			tDataGraphJSON(w, 200, map[string]any{"id": id, "status_code": code, "status": code})
			return
		}
		for _, m := range g.Media {
			if m["id"] == id {
				g.mu.Unlock()
				tDataGraphJSON(w, 200, map[string]any{"id": id, "permalink": m["permalink"]})
				return
			}
		}
		n := len(g.Media)
		followers := g.Followers
		if followers == 0 {
			followers = 10
		}
		g.mu.Unlock()
		body := map[string]any{"id": id, "username": "fakeuser", "media_count": n}
		// Like Instagram, only the requested fields come back: a gate that stops asking for
		// followers_count must fail the tests, not silently keep passing.
		if f := r.URL.Query().Get("fields"); f == "" || strings.Contains(f, "followers_count") {
			body["followers_count"] = followers
		}
		tDataGraphJSON(w, 200, body)
	default:
		g.mu.Unlock()
		tDataGraphJSON(w, 404, map[string]any{"error": map[string]any{"message": "fake graph: unknown route " + r.Method + " " + path, "code": 100}})
	}
}

// SetFollowers changes the followers_count the fake serves from now on.
func (g *tDataFakeGraph) SetFollowers(n int64) {
	g.mu.Lock()
	g.Followers = n
	g.mu.Unlock()
}
