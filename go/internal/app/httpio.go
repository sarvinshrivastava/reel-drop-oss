package app

// Bun-equivalent request/response I/O: an idle cut on every body read and
// response write (X12), the request-body cap (X20), and the /v/ range
// rules (R15).

import (
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// httpIdleTimeout: Bun's idleTimeout (120 s) applies to a connection that is
// mid-request too: a stalled upload body or a stalled /v/ reader is cut. Go's
// IdleTimeout only covers the gap between requests, so every body read and
// response write refreshes a deadline. A package var so tests can shorten it.
var httpIdleTimeout = 120 * time.Second

// maxRequestBodyBytes: Bun's maxRequestBodySize (MAX_UPLOAD_BYTES + 32 MiB).
// Above it Bun itself answers 413 with an empty body, fixed or chunked
// (measured on Bun 1.4.3).
func maxRequestBodyBytes() int64 { return config.MAX_UPLOAD_BYTES + 32*1024*1024 }

// errBodyTooLarge: the body passed maxRequestBodyBytes.
var errBodyTooLarge = errors.New("request body larger than the server limit")

// idleReader: every Read first pushes the connection's read deadline
// httpIdleTimeout ahead, and stops at limit+1 bytes with errBodyTooLarge.
type idleReader struct {
	rc    *http.ResponseController
	body  io.Reader
	read  int64
	limit int64
}

func newIdleReader(w http.ResponseWriter, r *http.Request, limit int64) *idleReader {
	return &idleReader{rc: http.NewResponseController(w), body: r.Body, limit: limit}
}

func (ir *idleReader) Read(p []byte) (int, error) {
	_ = ir.rc.SetReadDeadline(time.Now().Add(httpIdleTimeout))
	if ir.read > ir.limit {
		return 0, errBodyTooLarge
	}
	if rem := ir.limit + 1 - ir.read; int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := ir.body.Read(p)
	ir.read += int64(n)
	if ir.read > ir.limit {
		return n, errBodyTooLarge
	}
	return n, err
}

// idleWriter: every Write first pushes the connection's write deadline
// httpIdleTimeout ahead (a stalled reader is cut like Bun's idle timeout).
type idleWriter struct {
	rc *http.ResponseController
	w  io.Writer
}

func newIdleWriter(w http.ResponseWriter) *idleWriter {
	return &idleWriter{rc: http.NewResponseController(w), w: w}
}

func (iw *idleWriter) Write(p []byte) (int, error) {
	_ = iw.rc.SetWriteDeadline(time.Now().Add(httpIdleTimeout))
	return iw.w.Write(p)
}

var rangeRe = regexp.MustCompile(`^bytes=(\d*)-(\d*)$`)

// serveVideoFile: public video serving,
// RFC 7233 leniently — an end past EOF is clamped; multi-range or unparseable
// headers fall back to a full 200; every answer is no-store; HEAD answers the
// same status and headers with no body. No Last-Modified, no 304 (R15).
func serveVideoFile(w http.ResponseWriter, r *http.Request, name string) {
	head := r.Method == http.MethodHead
	h := w.Header()
	notFound := func(msg string) {
		if head {
			h.Set("cache-control", "no-store")
			w.WriteHeader(404)
			return
		}
		apiJSON(w, 404, map[string]any{"error": msg})
	}
	if !storedNameRe.MatchString(name) {
		notFound("Not found")
		return
	}
	// name matched storedNameRe above: <32 hex>.<ext>, no separators.
	f, err := os.Open(joinPath(config.VIDEOS_DIR, name)) //nolint:gosec // validated stored name
	if err != nil {
		notFound("Not found (file may have been cleaned up)")
		return
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		notFound("Not found (file may have been cleaned up)")
		return
	}
	size := st.Size()
	h.Set("cache-control", "no-store")
	full := func() {
		h.Set("content-type", contentTypeFor(name))
		h.Set("accept-ranges", "bytes")
		h.Set("x-content-type-options", "nosniff")
		h.Set("content-length", strconv.FormatInt(size, 10))
		w.WriteHeader(200)
		if !head {
			_, _ = io.Copy(newIdleWriter(w), f)
		}
	}
	rng := strings.TrimSpace(r.Header.Get("Range"))
	if rng == "" || strings.Contains(rng, ",") {
		full()
		return
	}
	m := rangeRe.FindStringSubmatch(rng)
	if m == nil || (m[1] == "" && m[2] == "") {
		full()
		return
	}
	// JS Number() of a digit string: very long values become huge floats;
	// ParseInt saturates the same way for these comparisons.
	num := func(s string) int64 {
		n, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return 1<<63 - 1
		}
		return n
	}
	start, end := int64(0), size-1
	if m[1] != "" {
		start = num(m[1])
	}
	if m[2] != "" {
		end = num(m[2])
	}
	if m[1] == "" && m[2] != "" { // suffix range: the last N bytes
		start = size - num(m[2])
		if start < 0 {
			start = 0
		}
		end = size - 1
	}
	if end > size-1 {
		end = size - 1
	}
	if start > end || start >= size || start < 0 || end < 0 {
		h.Set("content-range", "bytes */"+strconv.FormatInt(size, 10))
		w.WriteHeader(416)
		return
	}
	h.Set("content-type", contentTypeFor(name))
	h.Set("accept-ranges", "bytes")
	h.Set("x-content-type-options", "nosniff")
	h.Set("content-length", strconv.FormatInt(end-start+1, 10))
	h.Set("content-range", "bytes "+strconv.FormatInt(start, 10)+"-"+strconv.FormatInt(end, 10)+"/"+strconv.FormatInt(size, 10))
	w.WriteHeader(206)
	if !head {
		if _, err := f.Seek(start, io.SeekStart); err == nil {
			_, _ = io.CopyN(newIdleWriter(w), f, end-start+1)
		}
	}
}
