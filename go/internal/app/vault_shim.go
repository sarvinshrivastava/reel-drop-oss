package app

import (
	"net/http"

	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/vault"
)

// Aliases kept for the app's call sites; the client lives in internal/vault.

type (
	VaultError      = vault.Error
	VaultSecretRow  = vault.SecretRow
	VaultBulkResult = vault.BulkResult
	vaultClient     = vault.Store
)

var bulkWriteRecordedKey = vault.BulkWriteRecordedKey

// newVaultClient returns the configured secret store: the HTTP vault (default) or the JSON file.
func newVaultClient(baseURL, token string) vaultClient {
	if !secretsBackendIsVault() {
		fs := vault.NewFileStore(config.SECRETS_FILE)
		fs.Warn = func(msg string) { logWarn("[secret-store] %s", msg) }
		return fs
	}
	return vault.New(baseURL, token, func() *http.Client { return defaultHTTPClient })
}
