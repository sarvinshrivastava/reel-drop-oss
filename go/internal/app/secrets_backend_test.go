package app

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/vault"
)

func tSecretsResetStore(t *testing.T) {
	t.Helper()
	registryMu.Lock()
	manifestVault = nil
	registryMu.Unlock()
	t.Cleanup(func() {
		registryMu.Lock()
		manifestVault = nil
		registryMu.Unlock()
	})
}

func tSecretsFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "secrets.json")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAssertConfigSecretsBackend(t *testing.T) {
	cases := []struct {
		name    string
		set     func(c *Config)
		wantErr string
	}{
		{"default vault needs token", func(c *Config) { c.SECRETS_BACKEND = "vault"; c.VAULT_TOKEN = "" }, "VAULT_TOKEN is missing"},
		{"file backend needs no vault token", func(c *Config) { c.SECRETS_BACKEND = "file"; c.VAULT_TOKEN = "" }, ""},
		{"unknown backend", func(c *Config) { c.SECRETS_BACKEND = "s3" }, "SECRETS_BACKEND must be vault or file"},
		{"file path is a directory", func(c *Config) { c.SECRETS_BACKEND = "file"; c.SECRETS_FILE = os.TempDir() }, "not a directory"},
		{"external scheduler needs url", func(c *Config) {
			c.SECRETS_BACKEND = "file"
			c.PLR_BASE_URL = ""
			c.SCHEDULERS_EXTERNAL = "publish"
		}, "needs PLR_BASE_URL"},
		{"empty plr url is fine without externals", func(c *Config) {
			c.SECRETS_BACKEND = "file"
			c.PLR_BASE_URL = ""
			c.SCHEDULERS_EXTERNAL = ""
		}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tDataWithConfig(t, func(c *Config) {
				tDataValidConfig(c)
				c.SECRETS_FILE = filepath.Join(t.TempDir(), "secrets.json")
				tc.set(c)
			})
			err := assertConfig()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected refusal: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestPlrPostWithoutURLIsNoop(t *testing.T) {
	tDataWithConfig(t, func(c *Config) { c.PLR_BASE_URL = "" })
	if got := plrPost("/x", "t", nil); got != 0 {
		t.Fatalf("plrPost with no URL = %d, want 0", got)
	}
}

// The default backend still talks to the HTTP vault exactly as before.
func TestDefaultBackendIsHTTPVault(t *testing.T) {
	var gotAuth, gotPath, postPath, postBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			postPath, postBody = r.URL.Path, string(b)
			w.WriteHeader(207)
			_, _ = w.Write([]byte(`{"added":[],"updated":["K"],"skipped":[],"invalid":[]}`))
			return
		}
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		_ = json.NewEncoder(w).Encode(map[string]string{"key": "K", "value": "v"})
	}))
	defer srv.Close()
	tDataWithConfig(t, func(c *Config) {
		c.SECRETS_BACKEND = "vault"
		c.VAULT_BASE_URL, c.VAULT_TOKEN = srv.URL, "vt"
	})
	tSecretsResetStore(t)
	s := newVaultClient(config.VAULT_BASE_URL, config.VAULT_TOKEN)
	if _, ok := s.(*vault.Client); !ok {
		t.Fatalf("default backend is %T, want *vault.Client", s)
	}
	if row, err := s.GetSecret("reel-drop", "K", 2000); err != nil || row == nil || row.Value != "v" {
		t.Fatalf("GetSecret = %v, %v", row, err)
	}
	if gotPath != "/api/secrets/reel-drop/K" || gotAuth != "Bearer vt" {
		t.Fatalf("request = %s auth %q, want /api/secrets/reel-drop/K with Bearer vt", gotPath, gotAuth)
	}
	if _, err := s.BulkUpsert("reel-drop", []map[string]string{{"key": "K", "value": "v2"}}, []string{"K"}, 2000); err != nil {
		t.Fatal(err)
	}
	if postPath != "/api/secrets/bulk" || !tJSONEqual(postBody, `{"folder":"reel-drop","secrets":[{"key":"K","value":"v2"}],"overwrite":["K"]}`) {
		t.Fatalf("bulk request = %s %s", postPath, postBody)
	}
}

// File backend, no VAULT_TOKEN: the manifest (an object value) is read, mode is manifest.
func TestFileBackendReadsManifest(t *testing.T) {
	path := tSecretsFile(t, `{"REEL_DROP_IG_ACCOUNTS": `+tGoldenManifest+`}`)
	tDataWithConfig(t, func(c *Config) {
		c.SECRETS_BACKEND, c.SECRETS_FILE = "file", path
		c.VAULT_TOKEN, c.VAULT_BASE_URL = "", ""
	})
	tSecretsResetStore(t)
	newTestDB(t)
	reg := readManifestFromVault()
	if reg.Mode != "manifest" || len(reg.Accounts) != 2 || reg.DefaultSlug != "acct-a" {
		t.Fatalf("registry = %+v, want manifest with 2 accounts, default acct-a", reg)
	}
}

func TestSelfTestIsVaultOnly(t *testing.T) {
	tDataWithConfig(t, func(c *Config) { c.TOKEN_SELFTEST_ARMED = true; c.SECRETS_BACKEND = "file" })
	if selfTestArmed() {
		t.Fatal("self-test must be off on the file backend")
	}
	if runVaultSelfTest(false, 1000, 1000) {
		t.Fatal("self-test probe must report not-run on the file backend")
	}
	config.SECRETS_BACKEND = "vault"
	if !selfTestArmed() {
		t.Fatal("self-test must stay armed on the vault backend")
	}
}

func TestReconcileSecretsBackend(t *testing.T) {
	setup := func(t *testing.T, backend string) {
		t.Helper()
		newTestDB(t)
		tDataWithConfig(t, func(c *Config) { c.SECRETS_BACKEND = backend })
	}
	t.Run("first boot records vault and keeps the cache", func(t *testing.T) {
		setup(t, "vault")
		setMeta(appCtx, manifestCacheKey, "[]")
		if err := reconcileSecretsBackend(); err != nil {
			t.Fatal(err)
		}
		if v, _ := getMeta(appCtx, secretsBackendKey); v != "vault" {
			t.Fatalf("secrets_backend = %q", v)
		}
		if _, ok := getMeta(appCtx, manifestCacheKey); !ok {
			t.Fatal("cache must survive an unchanged backend")
		}
	})
	t.Run("switch clears the cached manifest and verdict", func(t *testing.T) {
		setup(t, "file")
		setMeta(appCtx, manifestCacheKey, "[]")
		setMeta(appCtx, manifestCacheAtKey, "1")
		setMeta(appCtx, verdictKey, "ok")
		if err := reconcileSecretsBackend(); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{manifestCacheKey, manifestCacheAtKey, verdictKey} {
			if _, ok := getMeta(appCtx, k); ok {
				t.Fatalf("%s survived a backend switch", k)
			}
		}
		if v, _ := getMeta(appCtx, secretsBackendKey); v != "file" {
			t.Fatalf("secrets_backend = %q, want file", v)
		}
	})
	t.Run("switch with a pending write refuses and changes nothing", func(t *testing.T) {
		setup(t, "file")
		// slug containing "_" must still be found (LIKE would treat it as a wildcard).
		pendingKey := acctMetaKey(TokenAccountCtx{Key: "my_slug"}, "token_pending_write")
		setMeta(appCtx, pendingKey, "SECRET-TOKEN-VALUE")
		setMeta(appCtx, manifestCacheKey, "[]")
		err := reconcileSecretsBackend()
		if err == nil || !strings.Contains(err.Error(), pendingKey) {
			t.Fatalf("err = %v, want a refusal naming the meta key", err)
		}
		if strings.Contains(err.Error(), "SECRET-TOKEN-VALUE") {
			t.Fatal("refusal leaks the pending token value")
		}
		if _, ok := getMeta(appCtx, secretsBackendKey); ok {
			t.Fatal("secrets_backend must not be written on refusal")
		}
		if _, ok := getMeta(appCtx, manifestCacheKey); !ok {
			t.Fatal("cache must be untouched on refusal")
		}
	})
	t.Run("legacy unprefixed pending write also refuses a switch", func(t *testing.T) {
		setup(t, "file")
		setMeta(appCtx, "token_pending_write", "SECRET-TOKEN-VALUE")
		err := reconcileSecretsBackend()
		if err == nil || !strings.Contains(err.Error(), "token_pending_write") || strings.Contains(err.Error(), "SECRET-TOKEN-VALUE") {
			t.Fatalf("err = %v, want a refusal naming token_pending_write and no value", err)
		}
	})
	t.Run("pending write with an unchanged backend boots", func(t *testing.T) {
		setup(t, "vault")
		setMeta(appCtx, secretsBackendKey, "vault")
		setMeta(appCtx, acctMetaKey(TokenAccountCtx{Key: "a"}, "token_pending_write"), "x")
		if err := reconcileSecretsBackend(); err != nil {
			t.Fatalf("unchanged backend must boot with a pending write: %v", err)
		}
	})
}

// File backend end to end: a forced refresh reads the token from the file, calls Graph, and the
// rotated token is written back to the file (no VAULT_TOKEN, self-test armed but ignored).
func TestFileBackendRefreshWritesBack(t *testing.T) {
	newTestDB(t)
	g := tDataNewFakeGraph(t)
	act := tDataSetupAccount(t, g)
	act.Login = LoginInstagram
	path := tSecretsFile(t, `{"IG_TOKEN_A": "`+tDataToken+`", "OTHER": "keep"}`)
	tDataWithConfig(t, func(c *Config) {
		c.SECRETS_BACKEND, c.SECRETS_FILE = "file", path
		c.VAULT_TOKEN, c.VAULT_BASE_URL = "", ""
		c.TOKEN_SELFTEST_ARMED = true
	})
	tSecretsResetStore(t)
	t.Cleanup(func() { tPlrDrainBackground(t) }) // runs before the config restore (LIFO)

	res := runRefreshCycleForce(nowMs(), &act, true)
	if res.Status == "vault-unavailable" || res.Status == "http-failed" {
		t.Fatalf("status = %q (%s)", res.Status, res.Message)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatalf("file is not valid JSON after write-back: %v", err)
	}
	if m["IG_TOKEN_A"] != g.RefreshToken {
		t.Fatalf("file token = %q (status %q: %s), want the refreshed token", m["IG_TOKEN_A"], res.Status, res.Message)
	}
	if m["OTHER"] != "keep" {
		t.Fatal("other keys must survive the write-back")
	}
}

// acctMetaKeyAffixes must describe exactly the keys acctMetaKey builds, or the boot scan misses them.
func TestAcctMetaKeyAffixesMatchAcctMetaKey(t *testing.T) {
	prefix, suffix := acctMetaKeyAffixes("token_pending_write")
	for _, slug := range []string{"a", "my_slug", "daily-main"} {
		if got, want := acctMetaKey(TokenAccountCtx{Key: slug}, "token_pending_write"), prefix+slug+suffix; got != want {
			t.Fatalf("acctMetaKey = %q, affixes build %q", got, want)
		}
	}
}

func TestSecretsBackendConfigFromEnv(t *testing.T) {
	cases := []struct{ name, backend, file, wantBackend, wantFile string }{
		{"unset", "", "", "vault", "/data/secrets.json"},
		{"trim and case", "  FILE ", " /x/s.json ", "file", "/x/s.json"},
		{"bogus kept for assertConfig to refuse", "bogus", "", "bogus", "/data/secrets.json"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			saved := config
			t.Cleanup(func() { config = saved })
			t.Setenv("DATA_DIR", "/data")
			t.Setenv("SECRETS_BACKEND", tc.backend)
			t.Setenv("SECRETS_FILE", tc.file)
			loadConfig()
			if config.SECRETS_BACKEND != tc.wantBackend || config.SECRETS_FILE != tc.wantFile {
				t.Fatalf("backend=%q file=%q, want %q %q", config.SECRETS_BACKEND, config.SECRETS_FILE, tc.wantBackend, tc.wantFile)
			}
		})
	}
}

// Boot token adoption on the file backend: no VAULT_TOKEN, self-test armed. The token comes from
// the file and the account is healthy (VaultOk), not stuck on the vault-only guards.
func TestFileBackendBootAdoptsToken(t *testing.T) {
	newTestDB(t)
	g := tDataNewFakeGraph(t)
	act := tDataSetupAccount(t, g)
	const fileToken = "IGAAfromfile0123456789abcdefXYZ"
	path := tSecretsFile(t, `{"IG_TOKEN_A": "`+fileToken+`"}`)
	tDataWithConfig(t, func(c *Config) {
		c.SECRETS_BACKEND, c.SECRETS_FILE = "file", path
		c.VAULT_TOKEN, c.VAULT_BASE_URL = "", ""
		c.TOKEN_SELFTEST_ARMED = true
	})
	tSecretsResetStore(t)
	t.Cleanup(func() { tPlrDrainBackground(t) })

	initManifestTokenHolders(nil, true)
	if got := currentIgAccessToken(act.TokenAccountCtx); got != fileToken {
		t.Fatalf("adopted token = %q, want the one in the file", got)
	}
	if !tokenState(act.TokenAccountCtx).VaultOk {
		t.Fatal("VaultOk is false on the file backend")
	}
}

// A hand-edited token in the file is picked up after a Graph 190 (re-adopt), not "no-vault".
func TestFileBackendReadoptsHandEditedToken(t *testing.T) {
	newTestDB(t)
	g := tDataNewFakeGraph(t)
	act := tDataSetupAccount(t, g)
	const edited = "IGAAhandedited0123456789abcdefQ"
	path := tSecretsFile(t, `{"IG_TOKEN_A": "`+edited+`"}`)
	tDataWithConfig(t, func(c *Config) {
		c.SECRETS_BACKEND, c.SECRETS_FILE = "file", path
		c.VAULT_TOKEN, c.VAULT_BASE_URL = "", ""
		c.TOKEN_AUTOREFRESH = false
	})
	tSecretsResetStore(t)
	t.Cleanup(func() { tPlrDrainBackground(t) })

	if got := readoptOnInvalid(act, "test"); got == "no-vault" || got == "vault-error" {
		t.Fatalf("readoptOnInvalid = %q on the file backend", got)
	}
	if got := currentIgAccessToken(act.TokenAccountCtx); got != edited {
		t.Fatalf("token after re-adopt = %q, want the hand-edited one", got)
	}
}

func tJSONEqual(a, b string) bool {
	var x, y any
	if json.Unmarshal([]byte(a), &x) != nil || json.Unmarshal([]byte(b), &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}
