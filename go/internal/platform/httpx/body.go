package httpx

// Bounded JSON request bodies: a declared content-length over the limit is
// refused up front; an undeclared body is cut the moment it passes the limit.

import (
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
)

// MaxJSONBodyBytes caps JSON request bodies (the server limit is sized for video uploads).
const MaxJSONBodyBytes = 16 * 1024

// JSONBody is the outcome of ReadJSONBody: Value when OK, else Status and ErrorMsg.
type JSONBody struct {
	OK       bool
	Value    map[string]any
	Status   int
	ErrorMsg string
}

func failBody(status int, msg string) JSONBody {
	return JSONBody{OK: false, Status: status, ErrorMsg: msg}
}

// ReadJSONBody reads a bounded JSON object body (415/413/400 outcomes).
func ReadJSONBody(r *http.Request, maxBytes int64) JSONBody {
	if maxBytes <= 0 {
		maxBytes = MaxJSONBodyBytes
	}
	ct := strings.ToLower(r.Header.Get("content-type"))
	if !strings.Contains(ct, "application/json") {
		return failBody(415, "Body must be JSON (content-type: application/json).")
	}
	if r.ContentLength > maxBytes {
		return failBody(413, "JSON body is larger than "+strconv.FormatInt(maxBytes, 10)+" bytes.")
	}
	limited := io.LimitReader(r.Body, maxBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return failBody(400, "Body could not be read.")
	}
	if int64(len(data)) > maxBytes {
		return failBody(413, "JSON body is larger than "+strconv.FormatInt(maxBytes, 10)+" bytes.")
	}
	var parsed any
	if err := json.Unmarshal(data, &parsed); err != nil {
		return failBody(400, "Body is not valid JSON.")
	}
	obj, ok := parsed.(map[string]any)
	if !ok {
		return failBody(400, "Body must be a JSON object.")
	}
	return JSONBody{OK: true, Value: obj}
}
