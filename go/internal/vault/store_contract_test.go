package vault

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeVault is a minimal HTTP vault with the semantics the app branches on: GET 404 for a
// missing key, and bulk writes answered 207 with added/updated/skipped (create is immutable
// unless the key is listed in overwrite).
func fakeVault(t *testing.T) *Client {
	t.Helper()
	var mu sync.Mutex
	data := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if r.Method == http.MethodGet {
			key := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			v, ok := data[key]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"key": key, "value": v})
			return
		}
		var body struct {
			Secrets   []map[string]string `json:"secrets"`
			Overwrite []string            `json:"overwrite"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		ow := map[string]bool{}
		for _, k := range body.Overwrite {
			ow[k] = true
		}
		out := map[string][]string{"added": {}, "updated": {}, "skipped": {}}
		for _, e := range body.Secrets {
			k := e["key"]
			_, present := data[k]
			switch {
			case present && ow[k]:
				data[k] = e["value"]
				out["updated"] = append(out["updated"], k)
			case present:
				out["skipped"] = append(out["skipped"], k)
			default:
				data[k] = e["value"]
				out["added"] = append(out["added"], k)
			}
		}
		w.WriteHeader(207)
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	return New(srv.URL, "tok", func() *http.Client { return srv.Client() })
}

// The shared contract: only what the app's code branches on (BulkWriteRecordedKey, nil-vs-error
// on GetSecret). `invalid` reasons are FileStore-only: the fake would just encode our own model.
func TestStoreContract(t *testing.T) {
	stores := map[string]func(t *testing.T) Store{
		"http-vault": func(t *testing.T) Store { return fakeVault(t) },
		"file":       func(t *testing.T) Store { return NewFileStore(filepath.Join(t.TempDir(), "secrets.json")) },
	}
	for name, mk := range stores {
		t.Run(name, func(t *testing.T) {
			s := mk(t)
			if row, err := s.GetSecret("f", "absent", 1000); row != nil || err != nil {
				t.Fatalf("absent key: row=%v err=%v, want nil, nil", row, err)
			}
			// First write of a fresh key is recorded (added).
			r, err := s.BulkUpsert("f", []map[string]string{{"key": "K", "value": "v1"}}, []string{"K"}, 1000)
			if err != nil || !BulkWriteRecordedKey(r, "K") {
				t.Fatalf("first write: %+v err=%v, want recorded", r, err)
			}
			// Overwrite of an existing key is recorded (updated), even with an equal value.
			for _, v := range []string{"v2", "v2"} {
				r, err = s.BulkUpsert("f", []map[string]string{{"key": "K", "value": v}}, []string{"K"}, 1000)
				if err != nil || !BulkWriteRecordedKey(r, "K") || len(r.Updated) != 1 {
					t.Fatalf("overwrite %q: %+v err=%v, want updated", v, r, err)
				}
			}
			if row, _ := s.GetSecret("f", "K", 1000); row == nil || row.Value != "v2" {
				t.Fatalf("read back = %+v, want v2", row)
			}
			// A non-overwrite write of an existing key is skipped and changes nothing.
			r, err = s.BulkUpsert("f", []map[string]string{{"key": "K", "value": "v3"}}, nil, 1000)
			if err != nil || len(r.Skipped) != 1 || BulkWriteRecordedKey(r, "K") {
				t.Fatalf("non-overwrite: %+v err=%v, want skipped and not recorded", r, err)
			}
			if row, _ := s.GetSecret("f", "K", 1000); row == nil || row.Value != "v2" {
				t.Fatalf("after skipped write = %+v, want v2", row)
			}
		})
	}
}
