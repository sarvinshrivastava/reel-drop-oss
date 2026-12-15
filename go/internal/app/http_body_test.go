package app

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

func tHttpUploadPath() string {
	return "/api/reels?caption=hi&publish_at=" + url.QueryEscape(tHttpFutureISO())
}

// tHttpRaw writes a raw HTTP/1.1 request on a fresh connection and returns it.
func tHttpRaw(t *testing.T, srv *httptest.Server, head string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := io.WriteString(conn, head); err != nil {
		t.Fatal(err)
	}
	return conn
}

// tHttpChunked streams n zero bytes as a chunked body (no Content-Length).
type tHttpChunked struct{ left int }

func (c *tHttpChunked) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, io.EOF
	}
	n := len(p)
	if n > c.left {
		n = c.left
	}
	for i := range p[:n] {
		p[i] = 0
	}
	c.left -= n
	return n, nil
}

// X20: no body → 400 (an empty body reaches the handler as no body), fixed or chunked.
func TestEmptyBody400(t *testing.T) {
	srv := tHttpEnv(t)
	res, body := tHttpDo(t, srv, "POST", tHttpUploadPath(), tHttpMaster, strings.NewReader(""), nil)
	if res.StatusCode != 400 || !strings.Contains(body, "No video") {
		t.Fatalf("fixed 0: %d %s", res.StatusCode, body)
	}
	res, body = tHttpDo(t, srv, "POST", tHttpUploadPath(), tHttpMaster, &tHttpChunked{left: 0}, nil)
	if res.StatusCode != 400 || !strings.Contains(body, "No video") {
		t.Fatalf("chunked 0: %d %s", res.StatusCode, body)
	}
}

// X20: oversize statuses as measured on the original runtime: 413 with its message between
// MAX_UPLOAD_BYTES and the server cap (MAX + 32 MiB), a bare 413 above it.
func TestOversizeStatusMatchesTS(t *testing.T) {
	srv := tHttpEnv(t)
	prev := config.MAX_UPLOAD_BYTES
	config.MAX_UPLOAD_BYTES = 1000
	t.Cleanup(func() { config.MAX_UPLOAD_BYTES = prev })

	res, body := tHttpDo(t, srv, "POST", tHttpUploadPath(), tHttpMaster, &tHttpChunked{left: 2000}, nil)
	if res.StatusCode != 413 || !strings.Contains(body, "the upload limit is") {
		t.Fatalf("chunked over MAX: %d %s", res.StatusCode, body)
	}
	res, body = tHttpDo(t, srv, "POST", tHttpUploadPath(), tHttpMaster, strings.NewReader(strings.Repeat("x", 2000)), nil)
	if res.StatusCode != 413 || !strings.Contains(body, "upload limit") {
		t.Fatalf("fixed over MAX: %d %s", res.StatusCode, body)
	}
	over := int(maxRequestBodyBytes()) + 4096
	res, body = tHttpDo(t, srv, "POST", tHttpUploadPath(), tHttpMaster, &tHttpChunked{left: over}, nil)
	if res.StatusCode != 413 || body != "" {
		t.Fatalf("chunked over cap: %d %q", res.StatusCode, body)
	}
	conn := tHttpRaw(t, srv, fmt.Sprintf("POST %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: %d\r\n\r\n",
		tHttpUploadPath(), tHttpMaster, over))
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 413 {
		t.Fatalf("declared over cap: %d", resp.StatusCode)
	}
	if len(tHttpListVideos(t)) != 0 {
		t.Fatal("an oversize upload left a file behind")
	}
}

func tHttpListVideos(t *testing.T) []string {
	t.Helper()
	entries, _ := os.ReadDir(config.VIDEOS_DIR)
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// R15: /v/ follows the original range rules (lenient, no 304, no multipart).
func TestRangeParity(t *testing.T) {
	srv := tHttpEnv(t)
	name := newReelID() + ".mp4"
	data := make([]byte, 100)
	for i := range data {
		data[i] = byte(i)
	}
	if err := os.WriteFile(joinPath(config.VIDEOS_DIR, name), data, 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		rng, status, cr string
		n               int
	}{
		{"", "200", "", 100},
		{"bytes=0-9", "206", "bytes 0-9/100", 10},
		{"bytes=90-200", "206", "bytes 90-99/100", 10},
		{"bytes=-10", "206", "bytes 90-99/100", 10},
		{"bytes=0-1,5-6", "200", "", 100},
		{"bytes=abc", "200", "", 100},
		{"bytes=-", "200", "", 100},
		{"items=0-1", "200", "", 100},
		{"bytes=200-", "416", "bytes */100", 0},
	}
	for _, c := range cases {
		hdr := map[string]string{"If-Modified-Since": "Fri, 01 Jan 2100 00:00:00 GMT"}
		if c.rng != "" {
			hdr["Range"] = c.rng
		}
		res, body := tHttpDo(t, srv, "GET", "/v/"+name, "", nil, hdr)
		if fmt.Sprint(res.StatusCode) != c.status || res.Header.Get("content-range") != c.cr || len(body) != c.n {
			t.Errorf("Range %q: %d cr=%q len=%d", c.rng, res.StatusCode, res.Header.Get("content-range"), len(body))
		}
		if res.Header.Get("cache-control") != "no-store" || res.Header.Get("last-modified") != "" {
			t.Errorf("Range %q: headers %v", c.rng, res.Header)
		}
	}
	res, body := tHttpDo(t, srv, "HEAD", "/v/"+name, "", nil, nil)
	if res.StatusCode != 200 || body != "" || res.Header.Get("content-length") != "100" {
		t.Errorf("HEAD: %d %q %v", res.StatusCode, body, res.Header)
	}
	res, _ = tHttpDo(t, srv, "GET", "/v/../../etc/passwd", "", nil, nil)
	if res.StatusCode != 404 {
		t.Errorf("traversal: %d", res.StatusCode)
	}
}

// X12: an upload whose body stalls is cut after the idle timeout instead of
// holding its upload slot and storage reservation forever.
func TestStalledUploadCutAt120s(t *testing.T) {
	srv := tHttpEnv(t)
	prev := httpIdleTimeout
	httpIdleTimeout = 500 * time.Millisecond
	t.Cleanup(func() { httpIdleTimeout = prev })
	conn := tHttpRaw(t, srv, fmt.Sprintf("POST %s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: 100000\r\n\r\npartial",
		tHttpUploadPath(), tHttpMaster))
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	// The server either answers (500) or closes; both end the read early.
	_, _ = io.ReadAll(conn)
	deadline := time.Now().Add(3 * time.Second)
	for unwrittenReserved("") != 0 || uploadsInFlight("master") != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("stalled upload still holds a reservation (%d bytes) or a slot (%d)", unwrittenReserved(""), uploadsInFlight("master"))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// X12: a /v/ reader that stops reading is cut after the idle timeout.
func TestSlowVideoReaderCut(t *testing.T) {
	srv := tHttpEnv(t)
	prev := httpIdleTimeout
	httpIdleTimeout = 500 * time.Millisecond
	t.Cleanup(func() { httpIdleTimeout = prev })
	name := newReelID() + ".mp4"
	const size = 64 << 20
	if err := os.WriteFile(joinPath(config.VIDEOS_DIR, name), make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	conn := tHttpRaw(t, srv, "GET /v/"+name+" HTTP/1.1\r\nHost: x\r\n\r\n")
	time.Sleep(3 * time.Second) // stall: never read while the server writes
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	n, _ := io.Copy(io.Discard, conn)
	if n >= size {
		t.Fatalf("read %d bytes: the stalled reader was never cut", n)
	}
}
