package vault

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func newStoreFile(t *testing.T, content string) (*FileStore, string, string) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "secrets.json")
	if content != "\x00absent" {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return NewFileStore(path), path, dir
}

func asVaultError(t *testing.T, err error) *Error {
	t.Helper()
	var ve *Error
	if !errors.As(err, &ve) {
		t.Fatalf("error %v is not a *vault.Error", err)
	}
	return ve
}

// Anything that is not a JSON object of strings/objects/arrays is corrupt (422), never "missing",
// and BulkUpsert must refuse to write over it.
func TestFileStoreCorruptFilesAreErrorsAndNeverOverwritten(t *testing.T) {
	cases := map[string]string{
		"null":          "null",
		"array":         "[]",
		"string":        `"x"`,
		"number":        "42",
		"zero-byte":     "",
		"whitespace":    "  \n",
		"truncated":     `{"a": "b"`,
		"number-value":  `{"a": 1}`,
		"null-value":    `{"a": null}`,
		"bool-value":    `{"a": true}`,
		"garbage":       "not json",
		"oversize file": `{"a": "` + strings.Repeat("x", maxSecretFileBytes) + `"}`,
	}
	for name, content := range cases {
		t.Run(name, func(t *testing.T) {
			s, path, dir := newStoreFile(t, content)
			row, err := s.GetSecret("f", "a", 1000)
			if row != nil || err == nil {
				t.Fatalf("GetSecret = %v, %v, want an error", row, err)
			}
			if ve := asVaultError(t, err); ve.Status != 422 {
				t.Fatalf("status = %d, want 422", ve.Status)
			}
			if strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), "secrets.json") {
				t.Fatalf("error text leaks the path: %q", err.Error())
			}
			before, _ := os.ReadFile(path)
			if _, err := s.BulkUpsert("f", []map[string]string{{"key": "T", "value": "new"}}, []string{"T"}, 1000); err == nil {
				t.Fatal("BulkUpsert over a corrupt file must fail")
			}
			after, _ := os.ReadFile(path)
			if string(before) != string(after) {
				t.Fatalf("corrupt file was modified: %q -> %q", before, after)
			}
			if _, err := os.Stat(filepath.Join(dir, ".secrets.json.tmp")); err == nil {
				t.Fatal("a temp file was left behind")
			}
		})
	}
}

func TestFileStoreMissingFileIsNilNilThenCreatesIt(t *testing.T) {
	s, path, _ := newStoreFile(t, "\x00absent")
	if row, err := s.GetSecret("f", "a", 1000); row != nil || err != nil {
		t.Fatalf("missing file: %v, %v, want nil, nil", row, err)
	}
	r, err := s.BulkUpsert("f", []map[string]string{{"key": "a", "value": "v"}}, []string{"a"}, 1000)
	if err != nil || len(r.Added) != 1 {
		t.Fatalf("create: %+v %v, want added", r, err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("new file mode = %v, %v, want 0600", fi, err)
	}
	// {} is a valid empty store: the key is simply absent.
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if row, err := s.GetSecret("f", "a", 1000); row != nil || err != nil {
		t.Fatalf("{}: %v, %v, want nil, nil", row, err)
	}
}

func TestFileStoreEmptyValues(t *testing.T) {
	s, path, _ := newStoreFile(t, `{"empty": "", "ok": "v"}`)
	row, err := s.GetSecret("f", "empty", 1000)
	if row != nil || err == nil || asVaultError(t, err).Status != 422 {
		t.Fatalf("empty value read = %v, %v, want 422", row, err)
	}
	if row, err := s.GetSecret("f", "ok", 1000); err != nil || row == nil || row.Value != "v" {
		t.Fatalf("other key must still read: %v, %v", row, err)
	}
	before, _ := os.ReadFile(path)
	r, err := s.BulkUpsert("f", []map[string]string{{"key": "", "value": "x"}, {"key": "n", "value": ""}, {"key": "good", "value": "g"}}, []string{"good"}, 1000)
	if err != nil || len(r.Invalid) != 2 || len(r.Added) != 1 {
		t.Fatalf("invalid handling: %+v %v, want 2 invalid and 1 added (invalid never blocks valid)", r, err)
	}
	after, _ := os.ReadFile(path)
	if string(before) == string(after) {
		t.Fatal("the valid key was not written")
	}
}

// Any string is a legal key: a tokenKey the manifest accepts must round-trip, not fail on day 30.
func TestFileStoreAnyKeyRoundTrips(t *testing.T) {
	s, _, _ := newStoreFile(t, "{}")
	for i, key := range []string{"ig/main", "IG TOKEN", "a.b-c_d", "ünï", strings.Repeat("k", 300)} {
		val := fmt.Sprintf("token-%d", i)
		if _, err := s.BulkUpsert("f", []map[string]string{{"key": key, "value": val}}, []string{key}, 1000); err != nil {
			t.Fatalf("write %q: %v", key, err)
		}
		if row, err := s.GetSecret("f", key, 1000); err != nil || row == nil || row.Value != val {
			t.Fatalf("read %q = %v, %v", key, row, err)
		}
	}
}

// An object-valued manifest is returned as compact JSON text and survives a token write.
func TestFileStoreObjectValueSurvivesWrites(t *testing.T) {
	s, path, _ := newStoreFile(t, `{"M": {"a": 1, "b": [1, 2], "html": "<&>"}, "T": "tok"}`)
	row, err := s.GetSecret("f", "M", 1000)
	if err != nil || row == nil || row.Value != `{"a":1,"b":[1,2],"html":"<&>"}` {
		t.Fatalf("object value = %v, %v", row, err)
	}
	if _, err := s.BulkUpsert("f", []map[string]string{{"key": "T", "value": "tok2"}}, []string{"T"}, 1000); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), `"M": {`) || strings.Contains(string(data), "\\"+"u0026") {
		t.Fatalf("object manifest was re-encoded as a string or HTML-escaped:\n%s", data)
	}
	if row, _ := s.GetSecret("f", "M", 1000); row == nil || row.Value != `{"a":1,"b":[1,2],"html":"<&>"}` {
		t.Fatalf("object value after write = %v", row)
	}
	if row, _ := s.GetSecret("f", "T", 1000); row == nil || row.Value != "tok2" {
		t.Fatalf("token after write = %v", row)
	}
}

func TestFileStoreEqualOverwriteSkipsTheWrite(t *testing.T) {
	s, _, _ := newStoreFile(t, `{"K": "same"}`)
	calls := 0
	s.rename = func(a, b string) error { calls++; return os.Rename(a, b) }
	r, err := s.BulkUpsert("f", []map[string]string{{"key": "K", "value": "same"}}, []string{"K"}, 1000)
	if err != nil || len(r.Updated) != 1 {
		t.Fatalf("%+v %v, want updated", r, err)
	}
	if calls != 0 {
		t.Fatalf("an equal overwrite rewrote the file (%d renames)", calls)
	}
}

func TestFileStoreRenameFailureLeavesNoTempFile(t *testing.T) {
	s, path, dir := newStoreFile(t, `{"K": "v"}`)
	s.rename = func(string, string) error { return errors.New("EBUSY") }
	_, err := s.BulkUpsert("f", []map[string]string{{"key": "K", "value": "new"}}, []string{"K"}, 1000)
	if err == nil {
		t.Fatal("want an error")
	}
	if ve := asVaultError(t, err); ve.Status != 0 || strings.Contains(ve.Message, dir) {
		t.Fatalf("error = %+v, want Status 0 and no path", ve)
	}
	if _, err := os.Stat(filepath.Join(dir, ".secrets.json.tmp")); err == nil {
		t.Fatal("temp file was left behind after a failed rename")
	}
	if data, _ := os.ReadFile(path); string(data) != `{"K": "v"}` {
		t.Fatalf("target changed: %q", data)
	}
}

func TestFileStoreStaleTempIsReplaced(t *testing.T) {
	s, path, dir := newStoreFile(t, `{"K": "v"}`)
	if err := os.WriteFile(filepath.Join(dir, ".secrets.json.tmp"), []byte("stale junk"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BulkUpsert("f", []map[string]string{{"key": "K", "value": "n"}}, []string{"K"}, 1000); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".secrets.json.tmp")); err == nil {
		t.Fatal("stale temp file survived")
	}
	if row, _ := s.GetSecret("f", "K", 1000); row == nil || row.Value != "n" {
		t.Fatalf("read back %v (file %s)", row, path)
	}
}

func TestFileStoreSymlinkDestinationRefusedForWrites(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target.json")
	link := filepath.Join(dir, "secrets.json")
	if err := os.WriteFile(target, []byte(`{"K": "v"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skip("symlinks unavailable")
	}
	s := NewFileStore(link)
	if row, err := s.GetSecret("f", "K", 1000); err != nil || row == nil || row.Value != "v" {
		t.Fatalf("reads follow a symlink: %v, %v", row, err)
	}
	if _, err := s.BulkUpsert("f", []map[string]string{{"key": "K", "value": "n"}}, []string{"K"}, 1000); err == nil {
		t.Fatal("a write must not replace a symlink")
	}
	if data, _ := os.ReadFile(target); string(data) != `{"K": "v"}` {
		t.Fatalf("symlink target changed: %q", data)
	}
}

func TestFileStoreUnreadableFileIsConnectivityError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file modes")
	}
	s, path, dir := newStoreFile(t, `{"K": "v"}`)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o600) })
	_, err := s.GetSecret("f", "K", 1000)
	if err == nil {
		t.Fatal("want an error")
	}
	if ve := asVaultError(t, err); ve.Status != 0 || strings.Contains(ve.Message, dir) {
		t.Fatalf("error = %+v, want Status 0 and no path", ve)
	}
}

func TestFileStoreKeepsExistingMode(t *testing.T) {
	s, path, _ := newStoreFile(t, `{"K": "v"}`)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.BulkUpsert("f", []map[string]string{{"key": "K", "value": "n"}}, []string{"K"}, 1000); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("mode after write = %v, %v, want 0644", fi.Mode().Perm(), err)
	}
}

// The write landed: a failed directory sync warns once (path-free) and still succeeds.
func TestFileStoreDirSyncFailureWarnsAndSucceeds(t *testing.T) {
	s, path, dir := newStoreFile(t, `{"K": "v"}`)
	var warns []string
	s.Warn = func(m string) { warns = append(warns, m) }
	s.syncDir = func(string) error { return errors.New("not supported") }
	if _, err := s.BulkUpsert("f", []map[string]string{{"key": "K", "value": "n"}}, []string{"K"}, 1000); err != nil {
		t.Fatalf("dir sync failure must not fail the write: %v", err)
	}
	if len(warns) != 1 || strings.Contains(warns[0], dir) {
		t.Fatalf("warns = %q, want exactly one path-free message", warns)
	}
	if data, _ := os.ReadFile(path); !strings.Contains(string(data), `"n"`) {
		t.Fatalf("write not applied: %q", data)
	}
}

// Distinct FileStore instances on one path serialise on the path-keyed lock. Each goroutine owns
// its key, so the final value per key is deterministic.
func TestFileStoreConcurrentInstancesNoLostUpdates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secrets.json")
	const workers, rounds = 8, 50
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			key := fmt.Sprintf("key-%d", w)
			for n := 0; n < rounds; n++ {
				s := NewFileStore(path) // a fresh instance per use, like the app
				val := fmt.Sprintf("v%d-%d", w, n)
				if _, err := s.BulkUpsert("f", []map[string]string{{"key": key, "value": val}}, []string{key}, 1000); err != nil {
					t.Errorf("worker %d round %d write: %v", w, n, err)
					return
				}
				if row, err := NewFileStore(path).GetSecret("f", key, 1000); err != nil || row == nil || row.Value != val {
					t.Errorf("worker %d round %d read = %v, %v, want %q", w, n, row, err, val)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	s := NewFileStore(path)
	for w := 0; w < workers; w++ {
		want := fmt.Sprintf("v%d-%d", w, rounds-1)
		if row, err := s.GetSecret("f", fmt.Sprintf("key-%d", w), 1000); err != nil || row == nil || row.Value != want {
			t.Fatalf("final value for worker %d = %v, %v, want %q", w, row, err, want)
		}
	}
}

// A write that would push the file past the read limit is refused, so the store never becomes
// unreadable by its own hand.
func TestFileStoreRefusesWriteOverReadLimit(t *testing.T) {
	s, path, _ := newStoreFile(t, `{"K": "v"}`)
	big := strings.Repeat("x", maxSecretFileBytes)
	_, err := s.BulkUpsert("f", []map[string]string{{"key": "BIG", "value": big}}, []string{"BIG"}, 1000)
	if err == nil || asVaultError(t, err).Status != 422 {
		t.Fatalf("err = %v, want 422", err)
	}
	if data, _ := os.ReadFile(path); string(data) != `{"K": "v"}` {
		t.Fatalf("file changed: %q", data)
	}
}

// A symlink planted at the temp name must not be followed: its target stays untouched and the
// real file is still replaced.
func TestFileStorePlantedTempSymlinkIsNotFollowed(t *testing.T) {
	s, path, dir := newStoreFile(t, `{"K": "v"}`)
	victim := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(victim, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, filepath.Join(dir, ".secrets.json.tmp")); err != nil {
		t.Skip("symlinks unavailable")
	}
	if _, err := s.BulkUpsert("f", []map[string]string{{"key": "K", "value": "n"}}, []string{"K"}, 1000); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(victim); string(data) != "precious" {
		t.Fatalf("symlink target was written through: %q", data)
	}
	if fi, err := os.Lstat(path); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("secrets file must be a regular file, got %v %v", fi, err)
	}
	if row, _ := s.GetSecret("f", "K", 1000); row == nil || row.Value != "n" {
		t.Fatalf("read back %v", row)
	}
}

func TestFileStoreNonRegularFileIsAnErrorNotAHang(t *testing.T) {
	dir := t.TempDir()
	s := NewFileStore(dir) // a directory: Open succeeds, it is not a regular file
	if _, err := s.GetSecret("f", "K", 1000); err == nil {
		t.Fatal("want an error for a non-regular SECRETS_FILE")
	}
}
