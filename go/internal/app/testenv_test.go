package app

import (
	"path/filepath"
	"testing"
	"time"
)

// newTestDB points the package config at a fresh temp DATA_DIR and opens both
// SQLite databases (reel-drop.db and insights.db) there. The handles are closed
// in t.Cleanup. Shared by every slice's tests: keep the name and behaviour stable.
// Package globals are shared, so tests that use it must not call t.Parallel().
func newTestDB(t *testing.T) string {
	t.Helper()
	resetServerContexts()
	dir := t.TempDir()
	config.DATA_DIR = dir
	config.DB_PATH = filepath.Join(dir, "reel-drop.db")
	config.INSIGHTS_DB_PATH = filepath.Join(dir, "insights.db")
	config.VIDEOS_DIR = filepath.Join(dir, "videos")
	config.LOGS_DIR = filepath.Join(dir, "logs")
	if err := openDb(); err != nil {
		t.Fatalf("openDb: %v", err)
	}
	if err := igOpenInsightsDb(config.INSIGHTS_DB_PATH); err != nil {
		t.Fatalf("igOpenInsightsDb: %v", err)
	}
	t.Cleanup(func() {
		igCloseDb()
		closeMainDB()
	})
	return dir
}

// within fails the test when fn does not return inside d. Used so a
// reintroduced lock nesting errors instead of hanging the suite. The goroutine
// is leaked on failure (it is blocked forever by design of the bug).
func within(t *testing.T, d time.Duration, name string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s: did not return within %s (lock nesting / deadlock)", name, d)
	}
}
