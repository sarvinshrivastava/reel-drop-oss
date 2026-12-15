package app

import (
	"context"
	"errors"
	"testing"
	"time"
)

func strp(s string) *string { return &s }

const txDeadline = 2 * time.Second

// TestTxPaths_NoDeadlock: every transaction / full-sync path that nests a DB
// helper must complete. On the delivered port each of these hung (X1).
func TestTxPaths_NoDeadlock(t *testing.T) {
	cases := []struct {
		name string
		fn   func(t *testing.T)
	}{
		{"immediate upload admission", func(t *testing.T) {
			if !claimIdempotencyKey(appCtx, "master", "k1", "fp", "n1", nowMs(), 0, 0) {
				t.Fatal("claim failed")
			}
			err := withTx(appCtx, func(ctx context.Context) error {
				if publishAdmission(ctx, "acct", true, false) != "processing" {
					t.Error("admission should be processing on an empty account")
				}
				if err := insertReel(ctx, ReelInsert{ID: "r-imm", Uploader: "master", Account: strp("acct"), Status: "processing"}); err != nil {
					return err
				}
				if !linkIdempotencyKey(ctx, "master", "k1", "n1", "r-imm") {
					t.Error("link failed")
				}
				return nil
			})
			if err != nil || getReel(appCtx, "r-imm") == nil {
				t.Fatalf("tx err=%v, reel missing", err)
			}
		}},
		{"queued upload", func(t *testing.T) {
			ok, err := insertReelQueuedWithinCap(appCtx, ReelInsert{ID: "r-q", Uploader: "master", Account: strp("acct")}, 5, true)
			if err != nil || !ok {
				t.Fatalf("ok=%v err=%v", ok, err)
			}
		}},
		{"scheduled upload", func(t *testing.T) {
			pa := nowMs() + 3600_000
			ok, err := insertReelWithinCap(appCtx, ReelInsert{ID: "r-s", Uploader: "master", Account: strp("acct"), Status: "scheduled", PublishAt: &pa}, 5, true)
			if err != nil || !ok {
				t.Fatalf("ok=%v err=%v", ok, err)
			}
		}},
		{"publish marker", func(t *testing.T) {
			_ = insertReel(appCtx, ReelInsert{ID: "r-m", Uploader: "master", Account: strp("acct")})
			err := withFullSync(appCtx, func(ctx context.Context) error {
				updateReelMap(ctx, "r-m", map[string]any{"publish_sent_at": int64(42)})
				return nil
			})
			if r := getReel(appCtx, "r-m"); err != nil || r == nil || r.PublishSentAt == nil || *r.PublishSentAt != 42 {
				t.Fatalf("marker not written: err=%v", err)
			}
		}},
		{"retry", func(t *testing.T) {
			_ = insertReel(appCtx, ReelInsert{ID: "r-r", Uploader: "master", Account: strp("acct"), StoredName: strp("x.mp4")})
			updateReelMap(appCtx, "r-r", map[string]any{"status": "failed"})
			var armed bool
			err := withTx(appCtx, func(ctx context.Context) error {
				where := publishAdmission(ctx, "acct", true, false)
				armed = armRetry(ctx, "r-r", PublishSnap{}, false, "acct", where)
				return nil
			})
			if err != nil || !armed {
				t.Fatalf("armed=%v err=%v", armed, err)
			}
		}},
		{"NULL-account migration", func(t *testing.T) {
			_ = insertReel(appCtx, ReelInsert{ID: "r-null", Uploader: "master"})
			migrateNullAccountsOnce("acct")
			if r := getReel(appCtx, "r-null"); r == nil || r.Account == nil || *r.Account != "acct" {
				t.Fatal("NULL account not assigned")
			}
			if _, ok := getMeta(appCtx, nullMigrationFlag); !ok {
				t.Fatal("migration flag not set")
			}
		}},
		{"agent import", func(t *testing.T) {
			err := withTx(appCtx, func(ctx context.Context) error {
				if !insertAgentTokenRow(ctx, "a1", "h1", []string{}, nowMs(), true) {
					t.Error("insert failed")
				}
				return nil
			})
			if err != nil || len(listAgentTokenRows(appCtx)) != 1 {
				t.Fatalf("err=%v", err)
			}
		}},
		{"prune terminal reels", func(t *testing.T) {
			_ = insertReel(appCtx, ReelInsert{ID: "r-old", Uploader: "agent-x", Account: strp("acct")})
			updateReelMap(appCtx, "r-old", map[string]any{"status": "failed", "terminal_at": int64(1)})
			if n := pruneTerminalReels(appCtx, nowMs(), 100, nowMs()); n != 1 {
				t.Fatalf("pruned %d, want 1", n)
			}
			if !uploaderLabelInUse(appCtx, "agent-x") {
				t.Fatal("pruned uploader label not retired")
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			newTestDB(t)
			within(t, txDeadline, c.name, func() { c.fn(t) })
		})
	}
}

// A helper called inside a transaction must run on the transaction (it sees
// the uncommitted write) and its write must vanish on rollback.
func TestPoolCallInsideTxUsesTx(t *testing.T) {
	newTestDB(t)
	boom := errors.New("boom")
	within(t, txDeadline, "tx", func() {
		err := withTx(appCtx, func(ctx context.Context) error {
			_ = insertReel(ctx, ReelInsert{ID: "r1", Uploader: "master"})
			if getReel(ctx, "r1") == nil {
				t.Error("read inside tx did not see the tx write")
			}
			return boom
		})
		if !errors.Is(err, boom) {
			t.Errorf("err=%v", err)
		}
	})
	if getReel(appCtx, "r1") != nil {
		t.Fatal("write survived rollback")
	}
}

func TestWithFullSyncInsideTxErrors(t *testing.T) {
	newTestDB(t)
	var inner error
	within(t, txDeadline, "tx", func() {
		_ = withTx(appCtx, func(ctx context.Context) error {
			inner = withFullSync(ctx, func(context.Context) error { return nil })
			return nil
		})
	})
	if !errors.Is(inner, errFullSyncInTx) {
		t.Fatalf("got %v, want errFullSyncInTx", inner)
	}
}

func TestWithTxInsideFullSyncErrors(t *testing.T) {
	newTestDB(t)
	var inner error
	within(t, txDeadline, "fullsync", func() {
		_ = withFullSync(appCtx, func(ctx context.Context) error {
			inner = withTx(ctx, func(context.Context) error { return nil })
			return nil
		})
	})
	if !errors.Is(inner, errTxInFullSync) {
		t.Fatalf("got %v, want errTxInFullSync", inner)
	}
}

// An inner withTx failure that the outer callback propagates rolls back the
// outer unit (a nested transaction's failure propagates to the outer one).
func TestNestedTxErrorRollsBackOuter(t *testing.T) {
	newTestDB(t)
	boom := errors.New("inner")
	var err error
	within(t, txDeadline, "tx", func() {
		err = withTx(appCtx, func(ctx context.Context) error {
			_ = insertReel(ctx, ReelInsert{ID: "outer", Uploader: "master"})
			return withTx(ctx, func(ctx context.Context) error {
				_ = insertReel(ctx, ReelInsert{ID: "inner", Uploader: "master"})
				return boom
			})
		})
	})
	if !errors.Is(err, boom) || getReel(appCtx, "outer") != nil || getReel(appCtx, "inner") != nil {
		t.Fatalf("err=%v; outer or inner write survived", err)
	}
}

// An inner failure the outer callback ignores still rolls everything back and
// surfaces as errRolledBack (never a silent partial commit).
func TestWithTxRollbackOnlyReturnsError(t *testing.T) {
	newTestDB(t)
	var err error
	within(t, txDeadline, "tx", func() {
		err = withTx(appCtx, func(ctx context.Context) error {
			_ = insertReel(ctx, ReelInsert{ID: "outer", Uploader: "master"})
			_ = withTx(ctx, func(context.Context) error { return errors.New("ignored") })
			return nil
		})
	})
	if !errors.Is(err, errRolledBack) || getReel(appCtx, "outer") != nil {
		t.Fatalf("err=%v; want errRolledBack and no row", err)
	}
}

// A request context cancelled mid-transaction (client disconnect) must not
// roll the upload back.
func TestUploadTxSurvivesClientDisconnect(t *testing.T) {
	newTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	var err error
	within(t, txDeadline, "tx", func() {
		err = withTx(ctx, func(ctx context.Context) error {
			if err := insertReel(ctx, ReelInsert{ID: "a", Uploader: "master"}); err != nil {
				return err
			}
			cancel()
			if err := insertReel(ctx, ReelInsert{ID: "b", Uploader: "master"}); err != nil {
				return err
			}
			if !linkIdempotencyKey(ctx, "master", "none", "none", "b") {
				return nil // no claim row: link is a no-op here; the statement itself must not fail
			}
			return nil
		})
	})
	if err != nil || getReel(appCtx, "a") == nil || getReel(appCtx, "b") == nil {
		t.Fatalf("err=%v; rows lost after cancel", err)
	}
}

func TestReleaseClaimAfterClientDisconnect(t *testing.T) {
	newTestDB(t)
	if !claimIdempotencyKey(appCtx, "master", "k", "fp", "n", nowMs(), 0, 0) {
		t.Fatal("claim failed")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	releaseIdempotencyClaim(ctx, "master", "k", "n")
	if getIdempotencyRow(appCtx, "master", "k") != nil {
		t.Fatal("claim not released on a cancelled context")
	}
}

func readSynchronous(t *testing.T) int64 {
	t.Helper()
	q, release := dbFor(appCtx)
	defer release()
	var v int64
	if err := q.QueryRowContext(appCtx, "PRAGMA synchronous").Scan(&v); err != nil {
		t.Fatalf("pragma: %v", err)
	}
	return v
}

func TestFullSyncResetsPragmaAfterCancel(t *testing.T) {
	newTestDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	within(t, txDeadline, "fullsync", func() {
		_ = withFullSync(ctx, func(_ context.Context) error {
			cancel()
			return errors.New("fail after cancel")
		})
	})
	if v := readSynchronous(t); v != 1 {
		t.Fatalf("synchronous=%d after withFullSync, want 1 (NORMAL)", v)
	}
}

func TestWithFullSyncConnReturnedToPool(t *testing.T) {
	newTestDB(t)
	within(t, txDeadline, "fullsync then pool", func() {
		_ = withFullSync(appCtx, func(ctx context.Context) error {
			setMeta(ctx, "k", "v")
			return nil
		})
		if v, ok := getMeta(appCtx, "k"); !ok || v != "v" {
			t.Errorf("meta=%q ok=%v", v, ok)
		}
	})
	if v := readSynchronous(t); v != 1 {
		t.Fatalf("synchronous=%d, want 1", v)
	}
}

func TestWithTxPanicRollsBackAndUnlocks(t *testing.T) {
	newTestDB(t)
	func() {
		defer func() { _ = recover() }()
		_ = withTx(appCtx, func(ctx context.Context) error {
			_ = insertReel(ctx, ReelInsert{ID: "p", Uploader: "master"})
			panic("boom")
		})
	}()
	within(t, txDeadline, "after panic", func() {
		if getReel(appCtx, "p") != nil {
			t.Error("write survived a panic")
		}
	})
}
