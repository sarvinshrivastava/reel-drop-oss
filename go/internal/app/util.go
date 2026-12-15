package app

// Shared small helpers: env parsing (where a
// docker env_file delivers an unset secret as ""), JSON responses, epoch-ms
// time, and the sha256/timing-safe token compare used by auth, agents, plr.

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

func envStr(name, fallback string) string {
	v, ok := os.LookupEnv(name)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback
	}
	return strings.TrimSpace(v)
}

func envURL(name, fallback string) string {
	v := envStr(name, fallback)
	low := strings.ToLower(v)
	if strings.HasPrefix(low, "http://") || strings.HasPrefix(low, "https://") {
		return v
	}
	return "https://" + v
}

func nowMs() int64 { return time.Now().UnixMilli() }

// jsonResponse: no-store + nosniff everywhere.
func jsonResponse(w http.ResponseWriter, status int, body any, extra ...map[string]string) {
	h := w.Header()
	h.Set("content-type", "application/json")
	h.Set("cache-control", "no-store")
	h.Set("x-content-type-options", "nosniff")
	for _, m := range extra {
		for k, v := range m {
			h.Set(k, v)
		}
	}
	w.WriteHeader(status)
	b, err := marshalLikeJS(body, "")
	if err != nil {
		b = []byte(`{"error":"json marshal failed"}`)
	}
	_, _ = w.Write(b)
}

// tokenEqual is the sha256 + constant-time compare pattern used for bearer auth.
func tokenEqual(a, b string) bool {
	da := sha256.Sum256([]byte(a))
	db := sha256.Sum256([]byte(b))
	return subtle.ConstantTimeCompare(da[:], db[:]) == 1
}

// ptr helpers for nullable columns.

// asError is errors.As with a type parameter: asError(err, &target).
func asError[T any](err error, target *T) bool {
	return errors.As(err, target)
}

func parseInt64(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}

func trimRightSlashes(s string) string { return strings.TrimRight(s, "/") }

func trimSpaceStr(s string) string { return strings.TrimSpace(s) }

func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func i64Val(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

func sha256Hex(data string) string {
	h := sha256.Sum256([]byte(data))
	return hex.EncodeToString(h[:])
}

func strPtrOrNil(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func i64PtrOrNil(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func joinPath(elem ...string) string { return filepath.Join(elem...) }

func fileExists(p string) bool {
	_, err := os.Stat(p) //nolint:gosec // G703: callers pass VIDEOS_DIR + stored_name read from the DB (server reel id + a ^[a-z0-9]{1,5}$ extension, server.go upload path), never request input
	return err == nil
}

// parseWebURL: the subset of the WHATWG URL parser the service relies on
// (new URL(raw)) for video_url / cover_url (R16): a scheme is required; the
// special schemes http/https require a host; scheme and host are lowercased,
// the default port dropped and an empty path becomes "/" (URL#toString).
func parseWebURL(raw string) (*url.URL, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" {
		return nil, false
	}
	u.Scheme = strings.ToLower(u.Scheme)
	if u.Scheme == "http" || u.Scheme == "https" {
		if u.Host == "" || u.Opaque != "" {
			return nil, false
		}
		host := strings.ToLower(u.Hostname())
		port := u.Port()
		if (u.Scheme == "http" && port == "80") || (u.Scheme == "https" && port == "443") {
			port = ""
		}
		if strings.Contains(host, ":") { // IPv6 literal
			host = "[" + host + "]"
		}
		if port != "" {
			host += ":" + port
		}
		u.Host = host
		if u.Path == "" {
			u.Path = "/"
		}
	}
	return u, true
}

// marshalLikeJS encodes like JSON.stringify for response bodies: `&`, `<` and `>`
// are written literally (encoding/json escapes them by default) and there is no
// trailing newline. U+2028/2029 are still escaped by encoding/json; both forms
// parse to the same value.
func marshalLikeJS(v any, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent != "" {
		enc.SetIndent("", indent)
	}
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
