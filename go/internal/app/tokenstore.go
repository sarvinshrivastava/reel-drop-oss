package app

// Mutable holder for the IG access tokens, one
// per manifest account. config is read-once-frozen, but IG tokens ROTATE at
// runtime, so every consumer reads the token from HERE.

import (
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"sync"
)

type TokenState struct {
	Current           string
	FirstSeenAtMs     int64
	LastRefreshedAtMs *int64
	VaultOk           bool
	PendingWrite      bool
}

var (
	tokenStatesMu sync.Mutex
	tokenStates   = map[string]*TokenState{}
)

// acctMetaKey: THE per-account meta key formula (tokenstore, refresh and the
// publisher's account-id cache all build token_acct_<slug>_<base> here).
func acctMetaKey(ctx TokenAccountCtx, base string) string {
	return "token_acct_" + ctx.Key + "_" + base
}

// acctMetaKeyAffixes: the prefix and suffix every acctMetaKey(ctx, base) has, for scanning meta
// keys when no account context exists yet. Kept beside acctMetaKey so the template lives in one place.
func acctMetaKeyAffixes(base string) (prefix, suffix string) {
	return "token_acct_", "_" + base
}

func tokenMetaKeys(ctx TokenAccountCtx) (firstSeen, firstSeenFp, lastRefreshed, expiresIn, pendingWrite string) {
	return acctMetaKey(ctx, "first_seen"),
		acctMetaKey(ctx, "first_seen_fp"),
		acctMetaKey(ctx, "last_refreshed"),
		acctMetaKey(ctx, "expires_in"),
		acctMetaKey(ctx, "token_pending_write")
}

// safeMeta: a meta read that survives a not-yet-open DB (degrades to absent).
func safeMeta(key string) (string, bool) {
	defer func() { _ = recover() }()
	return getMeta(appCtx, key)
}

func safeSetMeta(key, value string) {
	defer func() {
		if r := recover(); r != nil {
			logWarn("[tokenstore] could not persist %s: %v", key, r)
		}
	}()
	setMeta(appCtx, key, value)
}

// igTokenFp: the one token fingerprint formula: sha256(token|login).
func igTokenFp(token string, ctx TokenAccountCtx) string {
	sum := sha256.Sum256([]byte(token + "|" + string(ctx.Login)))
	return hex.EncodeToString(sum[:])
}

// ensureState: lazy init; the holder starts EMPTY (disconnected). NEVER
// persist a placeholder here.
func ensureState(ctx TokenAccountCtx) *TokenState {
	tokenStatesMu.Lock()
	defer tokenStatesMu.Unlock()
	if s, ok := tokenStates[ctx.Key]; ok {
		return s
	}
	firstSeen, firstSeenFpKey, lastRefreshed, _, pendingWrite := tokenMetaKeys(ctx)
	_ = firstSeenFpKey
	firstSeenAt := nowMs()
	if recorded, ok := safeMeta(firstSeen); ok {
		if n, err := strconv.ParseInt(recorded, 10, 64); err == nil && n != 0 {
			firstSeenAt = n
		}
	}
	var lastRef *int64
	if recorded, ok := safeMeta(lastRefreshed); ok {
		if n, err := strconv.ParseInt(recorded, 10, 64); err == nil && n != 0 {
			lastRef = &n
		}
	}
	_, hasPending := safeMeta(pendingWrite)
	s := &TokenState{
		Current:           "",
		FirstSeenAtMs:     firstSeenAt,
		LastRefreshedAtMs: lastRef,
		VaultOk:           false,
		PendingWrite:      hasPending,
	}
	tokenStates[ctx.Key] = s
	return s
}

// tokenState: a consistent copy of the holder, read under tokenStatesMu (X5:
// refresh and adoption write the holder while Graph calls read it).
func tokenState(ctx TokenAccountCtx) TokenState {
	s := ensureState(ctx)
	tokenStatesMu.Lock()
	defer tokenStatesMu.Unlock()
	cp := *s
	if s.LastRefreshedAtMs != nil {
		v := *s.LastRefreshedAtMs
		cp.LastRefreshedAtMs = &v
	}
	return cp
}

// currentIgAccessToken: the token every Graph call must use. "" = not provisioned.
func currentIgAccessToken(ctx TokenAccountCtx) string { return tokenState(ctx).Current }

func hasIgToken(ctx TokenAccountCtx) bool { return currentIgAccessToken(ctx) != "" }

// tokenAgeDays: token age in whole days (never negative — clocks skew).
func tokenAgeDays(ctx TokenAccountCtx, now int64) int64 {
	d := (now - tokenState(ctx).FirstSeenAtMs) / 86_400_000
	if d < 0 {
		return 0
	}
	return d
}

// applyToken: adopt a token string as current. persistFirstSeen=false records
// the adoption in memory ONLY (a failed vault write for a refreshed token).
func applyToken(token string, firstSeenAtMs int64, persistFirstSeen bool, ctx TokenAccountCtx) {
	s := ensureState(ctx)
	firstSeen, firstSeenFp, _, _, _ := tokenMetaKeys(ctx)
	tokenStatesMu.Lock()
	s.Current = token
	s.FirstSeenAtMs = firstSeenAtMs
	tokenStatesMu.Unlock()
	if persistFirstSeen {
		safeSetMeta(firstSeen, strconv.FormatInt(firstSeenAtMs, 10))
		safeSetMeta(firstSeenFp, igTokenFp(token, ctx))
	}
}

// setLastRefreshed: record a Meta refresh outcome (success and pending-write paths).
func setLastRefreshed(refreshedAtMs int64, expiresInSec *int64, ctx TokenAccountCtx) {
	s := ensureState(ctx)
	_, _, lastRefreshed, expiresIn, _ := tokenMetaKeys(ctx)
	tokenStatesMu.Lock()
	s.LastRefreshedAtMs = &refreshedAtMs
	tokenStatesMu.Unlock()
	safeSetMeta(lastRefreshed, strconv.FormatInt(refreshedAtMs, 10))
	if expiresInSec != nil {
		safeSetMeta(expiresIn, strconv.FormatInt(*expiresInSec, 10))
	}
}

func setVaultOk(ok bool, ctx TokenAccountCtx) {
	s := ensureState(ctx)
	tokenStatesMu.Lock()
	s.VaultOk = ok
	tokenStatesMu.Unlock()
}

func setPendingWrite(pending bool, ctx TokenAccountCtx) {
	s := ensureState(ctx)
	tokenStatesMu.Lock()
	s.PendingWrite = pending
	tokenStatesMu.Unlock()
}

func clearPendingWrite(ctx TokenAccountCtx) {
	setPendingWrite(false, ctx)
	_, _, _, _, pendingWrite := tokenMetaKeys(ctx)
	deleteMetaMain(appCtx, pendingWrite)
}

// adoptionAnchor: when the recorded fingerprint belongs to the token being
// adopted, its age is proven — anchor to the last rotation instant; else now.
func adoptionAnchor(ctx TokenAccountCtx, token string) int64 {
	_, firstSeenFp, lastRefreshed, _, _ := tokenMetaKeys(ctx)
	recordedFp, _ := safeMeta(firstSeenFp)
	var lastRef *int64
	if recorded, ok := safeMeta(lastRefreshed); ok {
		if n, err := strconv.ParseInt(recorded, 10, 64); err == nil && n != 0 {
			lastRef = &n
		}
	}
	if recordedFp == igTokenFp(token, ctx) && lastRef != nil {
		return *lastRef
	}
	return nowMs()
}
