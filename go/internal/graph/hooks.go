package graph

import (
	"errors"
	"net/http"

	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/platform/secure"
)

// Config is the Graph part of the app config.
type Config struct {
	TestMode                          bool
	BaseURLInstagram, BaseURLFacebook string // honoured only in test mode
	APIVersion                        string
}

// Hooks the app sets (internal/app/graph_shim.go), read per call: config, the swappable HTTP client,
// the token holder, the vault key label and the redacted log ring.
var (
	Settings      = func() Config { return Config{APIVersion: "v23.0"} }
	HTTPClient    = func() *http.Client { return http.DefaultClient }
	CurrentToken  = func(TokenAccountCtx) string { return "" }
	VaultKeyLabel = func(tokenKey string) string { return tokenKey }
	LogInfo       = func(string, ...any) {}
	LogWarn       = func(string, ...any) {}
)

func currentIgAccessToken(ctx TokenAccountCtx) string { return CurrentToken(ctx) }
func hasIgToken(ctx TokenAccountCtx) bool             { return CurrentToken(ctx) != "" }
func vaultKeyLabel(tokenKey string) string            { return VaultKeyLabel(tokenKey) }
func logInfo(format string, args ...any)              { LogInfo(format, args...) }
func logWarn(format string, args ...any)              { LogWarn(format, args...) }
func redact(s string) string                          { return secure.Redact(s) }

func asError[T any](err error, target *T) bool { return errors.As(err, target) }
