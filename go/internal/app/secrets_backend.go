package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

const secretsBackendKey = "secrets_backend"

// reconcileSecretsBackend runs at boot, right after the DB opens and before any manifest or
// token read. When the configured backend differs from the one recorded last boot, the cached
// manifest and its verdict belong to the other store and are dropped. A pending token write
// (a rotated token that never reached the old store) is never silently abandoned: boot is
// refused, naming meta keys only (never values).
func reconcileSecretsBackend() error {
	want := "vault"
	if !secretsBackendIsVault() {
		want = "file"
	}
	have, ok := getMeta(appCtx, secretsBackendKey)
	if !ok {
		have = "vault"
	}
	if have == want {
		if !ok {
			setMeta(appCtx, secretsBackendKey, want)
		}
		return nil
	}
	prefix, suffix := acctMetaKeyAffixes("token_pending_write")
	keys, err := listMetaKeysWithPrefix(appCtx, prefix)
	if err != nil {
		return errors.New("cannot check for pending token writes before switching the secret store: " + redact(err.Error()))
	}
	var pending []string
	for _, k := range keys {
		if strings.HasSuffix(k, suffix) {
			pending = append(pending, k)
		}
	}
	// The pre-multi-account key (index.go pages on it at boot) is a stranded token too.
	if _, ok := getMeta(appCtx, "token_pending_write"); ok {
		pending = append(pending, "token_pending_write")
	}
	if len(pending) > 0 {
		return errors.New("SECRETS_BACKEND changed from " + have + " to " + want + " but meta key(s) " + strings.Join(pending, ", ") +
			" hold a refreshed IG token that never reached the " + have + " store. Copy it into the new store (README -> Secret store), delete the row(s), then restart")
	}
	for _, k := range []string{manifestCacheKey, manifestCacheAtKey, verdictKey} {
		deleteMetaMain(appCtx, k)
	}
	setMeta(appCtx, secretsBackendKey, want)
	logInfo("[boot] secret store switched %s -> %s; cached manifest cleared", have, want)
	return nil
}

// logSecretStoreBoot logs which store is in use (never its path) and warns when the file
// store's directory is not writable, since rotated tokens could not be saved.
func logSecretStoreBoot() {
	if secretsBackendIsVault() {
		logInfo("[boot] secret store: vault")
		return
	}
	logInfo("[boot] secret store: file")
	dir := filepath.Dir(config.SECRETS_FILE)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		logWarn("[boot] secret store directory cannot be created — token refresh will fail to save")
		return
	}
	// CreateTemp: exclusive create under a random name, so a planted symlink is never followed.
	probe, err := os.CreateTemp(dir, ".reeldrop-probe-*")
	if err != nil {
		logWarn("[boot] secret store directory is not writable — token refresh will fail to save (mount its directory, not the file)")
		return
	}
	_ = probe.Close()
	if err := os.Remove(probe.Name()); err != nil {
		logWarn("[boot] secret store directory: the write probe file could not be removed")
	}
	if fi, err := os.Stat(config.SECRETS_FILE); err == nil && fi.Mode().Perm()&0o077 != 0 {
		logWarn("[boot] secret store file is readable by group/other (mode %o); use 0600 — it holds access tokens", fi.Mode().Perm())
	}
}
