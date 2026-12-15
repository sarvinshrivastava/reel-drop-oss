package insightsdb

import (
	"database/sql"
	"strconv"
	"strings"
	"time"

	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/db"
	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/platform/secure"
)

// LogError is set by the app (internal/app/insightsdb_shim.go) to its redacted log ring.
var LogError = func(string, ...any) {}

func logError(format string, args ...any) { LogError(format, args...) }

func nowMs() int64 { return time.Now().UnixMilli() }

func redact(text string) string { return secure.Redact(text) }

type dbQuerier = db.Querier
type noCancel = db.NoCancel

func placeholders(n int) string { return db.Placeholders(n) }

func ensureIncrementalVacuum(h *sql.DB, path string) { db.EnsureIncrementalVacuum(h, path) }

func parseInt64(s string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	return n
}

func joinStrings(xs []string, sep string) string { return strings.Join(xs, sep) }

// SetMaxIdleConns changes the open handle's idle-connection limit (test seam: 0 forces a fresh
// connection per use, proving the DSN pragmas apply to every connection).
func SetMaxIdleConns(n int) {
	igDBMu.Lock()
	defer igDBMu.Unlock()
	if igDB != nil {
		igDB.SetMaxIdleConns(n)
	}
}
