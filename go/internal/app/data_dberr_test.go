package app

import (
	"strings"
	"testing"
)

func tDataExec(t *testing.T, sqlText string, args ...any) {
	t.Helper()
	q, release := dbFor(appCtx)
	defer release()
	if _, err := q.ExecContext(appCtx, sqlText, args...); err != nil {
		t.Fatalf("exec %q: %v", sqlText, err)
	}
}

// X18: a DB fault is an error (the error becomes a 500), never "not found".
func TestGetReelEReportsDBError(t *testing.T) {
	newTestDB(t)
	r, err := getReelE(appCtx, "missing")
	if r != nil || err != nil {
		t.Fatalf("missing reel: got %v, %v; want nil, nil", r, err)
	}
	tDataExec(t, "DROP TABLE reels")
	cursor := tDataLogCursor()
	if _, err := getReelE(appCtx, "any"); err == nil {
		t.Fatal("getReelE on a broken DB returned no error")
	}
	if getReel(appCtx, "any") != nil {
		t.Fatal("getReel on a broken DB returned a row")
	}
	if logs := tDataLogsAfter(cursor); !strings.Contains(logs, "[db]") {
		t.Fatalf("getReel swallowed the DB error silently: %q", logs)
	}
}

func TestGetMetaEReportsDBError(t *testing.T) {
	newTestDB(t)
	if _, ok, err := getMetaE(appCtx, "absent"); ok || err != nil {
		t.Fatalf("absent key: ok=%v err=%v", ok, err)
	}
	setMeta(appCtx, "k", "v")
	if v, ok, err := getMetaE(appCtx, "k"); v != "v" || !ok || err != nil {
		t.Fatalf("present key: %q %v %v", v, ok, err)
	}
	tDataExec(t, "DROP TABLE meta")
	if _, _, err := getMetaE(appCtx, "k"); err == nil {
		t.Fatal("getMetaE on a broken DB returned no error")
	}
}

// An unreadable reel row is logged, not dropped silently.
func TestQueryReelsLogsScanError(t *testing.T) {
	newTestDB(t)
	tDataInsertReel(t, "r-bad", "c")
	tDataExec(t, "UPDATE reels SET created_at = 'not-a-number' WHERE id = 'r-bad'")
	cursor := tDataLogCursor()
	_ = listProcessingReels(appCtx)
	if logs := tDataLogsAfter(cursor); !strings.Contains(logs, "[db]") || !strings.Contains(logs, "unreadable") {
		t.Fatalf("scan error not logged: %q", logs)
	}
}

// A DB fault during a retry answers 500 (the error reaches the H2 handler).
func TestRetryReelDBErrorIs500(t *testing.T) {
	newTestDB(t)
	tDataExec(t, "DROP TABLE reels")
	res := retryReel("any", false)
	if res.OK || res.Status != 500 {
		t.Fatalf("retryReel on a broken DB = %+v, want status 500", res)
	}
}
