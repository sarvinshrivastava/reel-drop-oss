package vault

// Package vault: a minimal secret store (vault) client. Two
// operations only: GET /api/secrets/:folder/:key and POST /api/secrets/bulk
// (the ONLY sanctioned update path — create is immutable, 409 if the key
// exists). Auth is a folder-scoped bearer token.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/platform/httpx"
)

// Error is a failed vault call; Status and Body are set when the vault answered.
type Error struct {
	Message string
	Status  int
	Body    any
}

func (e *Error) Error() string { return e.Message }

// SecretRow is one secret as GET returns it.
type SecretRow struct {
	Key       string `json:"key"`
	Value     string `json:"value"`
	Folder    string `json:"folder,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
}

// BulkResult is the 207 body of a bulk write.
type BulkResult struct {
	Added   []string `json:"added"`
	Updated []string `json:"updated"`
	Skipped []string `json:"skipped"`
	Invalid []any    `json:"invalid"`
}

// BulkWriteRecordedKey: the write counts as recorded when the key shows up
// in updated (normal) OR added (first write into a fresh folder).
func BulkWriteRecordedKey(r BulkResult, key string) bool {
	for _, k := range r.Updated {
		if k == key {
			return true
		}
	}
	for _, k := range r.Added {
		if k == key {
			return true
		}
	}
	return false
}

// Client calls one vault with a folder-scoped bearer token.
type Client struct {
	baseURL string
	token   string
	http    func() *http.Client
}

// New returns a client; httpClient is called per request (the app swaps its client in tests).
func New(baseURL, token string, httpClient func() *http.Client) *Client {
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), token: token, http: httpClient}
}

func (c *Client) do(label, method, u string, payload any, timeoutMs int64) ([]byte, int, error) {
	var bodyReader *bytes.Reader
	if payload != nil {
		b, _ := json.Marshal(payload)
		bodyReader = bytes.NewReader(b)
	} else {
		bodyReader = bytes.NewReader(nil)
	}
	req, err := http.NewRequestWithContext(context.Background(), method, u, bodyReader)
	if err != nil {
		return nil, 0, &Error{Message: fmt.Sprintf("vault %s failed: %s", label, err.Error())}
	}
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	body, status, _, err := httpx.Fetch(c.http(), req, timeoutMs)
	if err != nil {
		return nil, 0, &Error{Message: fmt.Sprintf("vault %s failed: %s", label, err.Error())}
	}
	return body, status, nil
}

// GetSecret: nil on 404; VaultError otherwise.
func (c *Client) GetSecret(folder, key string, timeoutMs int64) (*SecretRow, error) {
	u := fmt.Sprintf("%s/api/secrets/%s/%s", c.baseURL, url.PathEscape(folder), url.PathEscape(key))
	body, status, err := c.do(fmt.Sprintf("GET %s/%s", folder, key), "GET", u, nil, timeoutMs)
	if err != nil {
		return nil, err
	}
	if status == 404 {
		return nil, nil
	}
	parsed := httpx.ToJSON(body)
	if status < 200 || status >= 300 {
		detail, _ := parsed["detail"].(string)
		if detail == "" {
			detail = string(body)
		}
		return nil, &Error{Message: fmt.Sprintf("vault GET %s/%s returned HTTP %d: %s", folder, key, status, detail), Status: status, Body: parsed}
	}
	value, ok := parsed["value"].(string)
	if !ok {
		return nil, &Error{Message: fmt.Sprintf("vault GET %s/%s returned no value", folder, key), Status: status, Body: parsed}
	}
	row := &SecretRow{Key: key, Value: value}
	if k, ok := parsed["key"].(string); ok {
		row.Key = k
	}
	if f, ok := parsed["folder"].(string); ok {
		row.Folder = f
	}
	if ca, ok := parsed["created_at"].(string); ok {
		row.CreatedAt = ca
	}
	return row, nil
}

// BulkUpsert: the vault answers bulk writes with 207 on success.
func (c *Client) BulkUpsert(folder string, secrets []map[string]string, overwrite []string, timeoutMs int64) (BulkResult, error) {
	var out BulkResult
	u := c.baseURL + "/api/secrets/bulk"
	body, status, err := c.do("bulk write", "POST", u, map[string]any{
		"folder": folder, "secrets": secrets, "overwrite": overwrite,
	}, timeoutMs)
	if err != nil {
		return out, err
	}
	parsed := httpx.ToJSON(body)
	if status != 207 {
		detail, _ := parsed["detail"].(string)
		if detail == "" {
			detail = string(body)
		}
		return out, &Error{Message: fmt.Sprintf("vault bulk write returned HTTP %d (expected 207): %s", status, detail), Status: status, Body: parsed}
	}
	out.Added = stringArray(parsed["added"])
	out.Updated = stringArray(parsed["updated"])
	out.Skipped = stringArray(parsed["skipped"])
	if arr, ok := parsed["invalid"].([]any); ok {
		out.Invalid = arr
	}
	return out, nil
}

func stringArray(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, x := range arr {
		if s, ok := x.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
