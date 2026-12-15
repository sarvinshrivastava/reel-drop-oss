package vault

// FileStore: a Store over one JSON file {"KEY": <string | object | array>}.
//
// A string value is the secret itself; an object or array is returned as its compact
// JSON text, so the accounts manifest can be a real JSON object instead of escaped
// JSON-in-JSON. Reads re-read the file every call (hand edits are seen). Writes are one
// read-modify-write under a lock keyed by the cleaned absolute path (the app builds a
// store per use, so the lock cannot live on the instance), written to a temp file in
// the same directory, synced, renamed over the target and the directory synced.
//
// Supported: one writer (this process) on a local Linux/macOS filesystem. A person
// live-editing the file can lose an update; the README says to reload before saving.
// Error messages are fixed strings: they reach the unauthenticated /healthz, so they
// never carry a path or an errno.

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

const maxSecretFileBytes = 1 << 20

const (
	msgUnreadable  = "secret file is not readable"
	msgNotObject   = "secret file is not a JSON object of strings/objects"
	msgTooLarge    = "secret file is larger than 1 MiB"
	msgNotWritable = "secret file is not writable (mount its directory, not the file)"
	msgEmptyValue  = "secret value is empty"
	msgDirSync     = "secret file saved, but syncing its directory failed"
)

var (
	pathLocksMu sync.Mutex
	pathLocks   = map[string]*sync.Mutex{}
)

func lockFor(path string) *sync.Mutex {
	pathLocksMu.Lock()
	defer pathLocksMu.Unlock()
	m, ok := pathLocks[path]
	if !ok {
		m = &sync.Mutex{}
		pathLocks[path] = m
	}
	return m
}

// FileStore implements Store over a JSON file.
type FileStore struct {
	path string
	// Warn, when set, receives a fixed, path-free message for a non-fatal problem
	// (a failed directory sync after a successful rename).
	Warn func(msg string)

	// Test seams.
	syncDir func(dir string) error
	rename  func(oldPath, newPath string) error
}

// NewFileStore returns a store for path (made absolute and cleaned).
func NewFileStore(path string) *FileStore {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	return &FileStore{path: filepath.Clean(abs), syncDir: syncDirectory, rename: os.Rename}
}

func fileErr(msg string, status int) *Error { return &Error{Message: msg, Status: status} }

// load reads and validates the file. ENOENT is the only "missing" case (empty map, nil error).
// Anything else that is not a JSON object of strings/objects/arrays is a 422 error, never an
// empty map: a half-saved edit must not look like a deleted secret.
func (f *FileStore) load() (map[string]json.RawMessage, error) {
	file, err := os.Open(f.path) //nolint:gosec // G304: operator-configured SECRETS_FILE
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return map[string]json.RawMessage{}, nil
		}
		return nil, fileErr(msgUnreadable, 0)
	}
	defer func() { _ = file.Close() }()
	fi, err := file.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		// A FIFO or device would block or read without bound while holding the lock.
		return nil, fileErr(msgUnreadable, 0)
	}
	if fi.Size() > maxSecretFileBytes {
		return nil, fileErr(msgTooLarge, 422)
	}
	data, err := io.ReadAll(io.LimitReader(file, maxSecretFileBytes+1))
	if err != nil {
		return nil, fileErr(msgUnreadable, 0)
	}
	if len(data) > maxSecretFileBytes {
		return nil, fileErr(msgTooLarge, 422)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(bytes.TrimSpace(data), &m); err != nil || m == nil {
		// zero-byte, unparsable, or a top-level null/array/string/number (null leaves m nil).
		return nil, fileErr(msgNotObject, 422)
	}
	for _, raw := range m {
		t := bytes.TrimSpace(raw)
		if len(t) == 0 || (t[0] != '"' && t[0] != '{' && t[0] != '[') {
			return nil, fileErr(msgNotObject, 422)
		}
	}
	return m, nil
}

// valueText returns the secret text for a validated raw value.
func valueText(raw json.RawMessage) (string, error) {
	t := bytes.TrimSpace(raw)
	if t[0] == '"' {
		var s string
		if err := json.Unmarshal(t, &s); err != nil {
			return "", fileErr(msgNotObject, 422)
		}
		return s, nil
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, t); err != nil {
		return "", fileErr(msgNotObject, 422)
	}
	return buf.String(), nil
}

// GetSecret: nil, nil when the key is absent; an empty string value is a 422 error (never
// adopted as a token and never mistaken for a deleted manifest).
func (f *FileStore) GetSecret(_, key string, _ int64) (*SecretRow, error) {
	mu := lockFor(f.path)
	mu.Lock()
	defer mu.Unlock()
	m, err := f.load()
	if err != nil {
		return nil, err
	}
	raw, ok := m[key]
	if !ok {
		return nil, nil
	}
	text, err := valueText(raw)
	if err != nil {
		return nil, err
	}
	if text == "" {
		return nil, fileErr(msgEmptyValue, 422)
	}
	return &SecretRow{Key: key, Value: text}, nil
}

// BulkUpsert mirrors the vault: a key in overwrite and present is Updated, in overwrite and
// absent is Added, not in overwrite and present is Skipped, absent is Added. An empty key or
// value is Invalid. A file that cannot be loaded is returned as an error and never rewritten.
func (f *FileStore) BulkUpsert(_ string, secrets []map[string]string, overwrite []string, _ int64) (BulkResult, error) {
	mu := lockFor(f.path)
	mu.Lock()
	defer mu.Unlock()
	var res BulkResult
	m, err := f.load()
	if err != nil {
		return res, err
	}
	ow := make(map[string]bool, len(overwrite))
	for _, k := range overwrite {
		ow[k] = true
	}
	changed := false
	for _, e := range secrets {
		key, val := e["key"], e["value"]
		if key == "" {
			res.Invalid = append(res.Invalid, map[string]any{"key": key, "reason": "empty key"})
			continue
		}
		if val == "" {
			res.Invalid = append(res.Invalid, map[string]any{"key": key, "reason": "empty value"})
			continue
		}
		raw, err := json.Marshal(val)
		if err != nil {
			res.Invalid = append(res.Invalid, map[string]any{"key": key, "reason": "value is not encodable"})
			continue
		}
		cur, present := m[key]
		switch {
		case present && ow[key]:
			res.Updated = append(res.Updated, key)
			if !bytes.Equal(bytes.TrimSpace(cur), raw) {
				m[key] = raw
				changed = true
			}
		case present:
			res.Skipped = append(res.Skipped, key)
		default:
			res.Added = append(res.Added, key)
			m[key] = raw
			changed = true
		}
	}
	if !changed {
		return res, nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return res, fileErr(msgNotWritable, 0)
	}
	if buf.Len() > maxSecretFileBytes {
		// Writing it would make every later load fail with 422.
		return res, fileErr(msgTooLarge, 422)
	}
	return res, f.write(buf.Bytes())
}

// write replaces the file atomically. The temp file has one fixed name (a stale one is
// replaced) and is removed unless the rename succeeded, so a refused rename never leaves
// token-bearing files behind. The existing file's mode (and, on unix, owner) is kept: the
// container runs as root and must not flip a user's file to root-only after a rotation.
func (f *FileStore) write(data []byte) error {
	dir := filepath.Dir(f.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fileErr(msgNotWritable, 0)
	}
	mode := fs.FileMode(0o600)
	var old fs.FileInfo
	if fi, err := os.Lstat(f.path); err == nil {
		if fi.Mode()&fs.ModeSymlink != 0 {
			return fileErr(msgNotWritable, 0)
		}
		old = fi
		mode = fi.Mode().Perm()
	}
	tmp := filepath.Join(dir, "."+filepath.Base(f.path)+".tmp")
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tmp)
		}
	}()
	// A stale or planted entry at the fixed name is removed, then the file is created with O_EXCL: it
	// never follows a symlink and never reuses an inode someone else holds open.
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fileErr(msgNotWritable, 0)
	}
	w, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // G304: operator-configured SECRETS_FILE directory
	if err != nil {
		return fileErr(msgNotWritable, 0)
	}
	if _, err := w.Write(data); err != nil {
		_ = w.Close()
		return fileErr(msgNotWritable, 0)
	}
	if err := w.Chmod(mode); err != nil {
		_ = w.Close()
		return fileErr(msgNotWritable, 0)
	}
	if old != nil {
		preserveOwner(w, old)
	}
	if err := w.Sync(); err != nil {
		_ = w.Close()
		return fileErr(msgNotWritable, 0)
	}
	if err := w.Close(); err != nil {
		return fileErr(msgNotWritable, 0)
	}
	if err := f.rename(tmp, f.path); err != nil {
		return fileErr(msgNotWritable, 0)
	}
	renamed = true
	if err := f.syncDir(dir); err != nil && f.Warn != nil {
		// The write landed; reporting an error would page a false "write failed".
		f.Warn(msgDirSync)
	}
	return nil
}

func syncDirectory(dir string) error {
	d, err := os.Open(dir) //nolint:gosec // G304: directory of the operator-configured SECRETS_FILE
	if err != nil {
		return err
	}
	defer func() { _ = d.Close() }()
	return d.Sync()
}
