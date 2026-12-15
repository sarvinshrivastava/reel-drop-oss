package vault

// Store is the two-operation secret store the app uses for the Instagram account
// manifest and per-account tokens. *Client (HTTP vault) and *FileStore (one JSON
// file) both implement it; the app picks one at startup (SECRETS_BACKEND).
type Store interface {
	// GetSecret returns nil, nil when the key does not exist.
	GetSecret(folder, key string, timeoutMs int64) (*SecretRow, error)
	// BulkUpsert writes secrets; a key listed in overwrite replaces an existing value,
	// any other existing key is skipped.
	BulkUpsert(folder string, secrets []map[string]string, overwrite []string, timeoutMs int64) (BulkResult, error)
}

var (
	_ Store = (*Client)(nil)
	_ Store = (*FileStore)(nil)
)
