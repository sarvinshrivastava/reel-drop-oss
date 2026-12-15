package httpx

// Package httpx: outbound-HTTP helpers shared by the vault, Graph, ntfy and
// plr clients, and the bounded JSON request-body reader. Every outbound call is bounded by a hard deadline.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

type timeoutError struct{ timeoutMs int64 }

func (e *timeoutError) Error() string {
	return fmt.Sprintf("request timed out after %dms", e.timeoutMs)
}

// transportError replaces Go's *url.Error, whose text embeds the full request
// URL — Graph GETs carry access_token in the query and ntfy URLs carry the
// topic, which is a credential (X2). It keeps only "<op> <scheme>://<host>:
// <cause>"; the cause stays reachable for errors.Is/As.
type transportError struct {
	Op   string
	Host string
	Err  error
}

func (e *transportError) Error() string { return e.Op + " " + e.Host + ": " + e.Err.Error() }
func (e *transportError) Unwrap() error { return e.Err }

// ScrubURLError strips the path and query from a *url.Error.
func ScrubURLError(err error) error {
	var ue *url.Error
	if !errors.As(err, &ue) {
		return err
	}
	host := "(unparsable url)"
	if u, perr := url.Parse(ue.URL); perr == nil {
		host = u.Scheme + "://" + u.Host
	}
	return &transportError{Op: ue.Op, Host: host, Err: ue.Err}
}

// IsTimeout reports a deadline or Fetch timeout.
func IsTimeout(err error) bool {
	var te *timeoutError
	if errors.As(err, &te) {
		return true
	}
	return errors.Is(err, context.DeadlineExceeded)
}

// Fetch sends a request with a hard deadline; the body is read fully
// and returned (all vault/Graph payloads here are small).
func Fetch(client *http.Client, req *http.Request, timeoutMs int64) ([]byte, int, http.Header, error) {
	ctx, cancel := context.WithTimeout(req.Context(), time.Duration(timeoutMs)*time.Millisecond)
	defer cancel()
	res, err := client.Do(req.WithContext(ctx)) //nolint:gosec // G704: URLs come from config (Graph, vault, ntfy, plr bases), never from request input
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, 0, nil, &timeoutError{timeoutMs}
		}
		return nil, 0, nil, ScrubURLError(err)
	}
	defer func() { _ = res.Body.Close() }()
	// Bodies are small JSON; 4MB cap guards against a misbehaving peer.
	body, err := io.ReadAll(io.LimitReader(res.Body, 4*1024*1024))
	if err != nil {
		return nil, res.StatusCode, res.Header, ScrubURLError(err)
	}
	return body, res.StatusCode, res.Header, nil
}

// ToJSON parses a JSON body defensively — a non-JSON error page must not throw.
func ToJSON(body []byte) map[string]any {
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		return map[string]any{}
	}
	return m
}
