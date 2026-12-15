package app

import (
	"fmt"
	"math"
	"sync"
)

// Follower-count gate for trial reels: only accounts with at least
// config.TRIAL_MIN_FOLLOWERS followers may create, retry or publish one.
//
// One cache entry per slug. Every live result REPLACES the entry, so a live
// below-minimum count always supersedes an older pass. The count (not a pass flag)
// is stored and compared with the current minimum on every read.
const (
	trialPassTTLMs   = 10 * 60_000 // a passing count is trusted this long
	trialBelowTTLMs  = 60_000      // a below-minimum count is trusted this long (spares Graph quota)
	trialStaleMaxMs  = 60 * 60_000 // stale-allow: only a pass, only this old at most
	trialFailTTLMs   = 30_000      // an unreadable count is not re-read sooner than this
	trialRetryAfterS = int64(30)
)

type trialFollowerEntry struct {
	id      string
	n       int64
	at      int64 // when the count was read (the TTL anchor)
	started int64 // when the request that read it began (orders concurrent writers)
}

var (
	trialFollowersMu sync.Mutex
	trialFollowers   = map[string]trialFollowerEntry{}
	// trialFailedAt: when a live read last failed for a slug with no usable pass. For
	// trialFailTTLMs the gate answers 503 without calling Graph again, so a client looping on
	// an unreadable account does not burn the account's shared Graph budget.
	trialFailedAt = map[string]int64{}
)

func trialMinMessage(slug string, followers, minF int64) string {
	return fmt.Sprintf("Trial reels need an account with at least %d followers — %s has %d.", minF, slug, followers)
}

// trialBelow: the 403. Logged only when the count was just read live, so a client looping on a
// cached refusal does not flood the log.
func trialBelow(slug string, followers, minF int64, live bool) RetryResult {
	if live {
		logWarn("[trial-gate] %s refused: %d followers, minimum %d", slug, followers, minF)
	}
	return RetryResult{Status: 403, Code: "trial_min_followers", Error: trialMinMessage(slug, followers, minF),
		Extra: map[string]any{"account": slug, "followers": followers, "min_followers": minF}}
}

func trialUnverified(slug string, minF int64, why string) RetryResult {
	logWarn("[trial-gate] %s unverified: %s", slug, redact(why))
	return RetryResult{Status: 503, Code: "trial_followers_unverified", RetryAfterS: trialRetryAfterS,
		Error: fmt.Sprintf("Could not verify that %s has at least %d followers (needed for trial reels) — retry shortly.", slug, minF),
		Extra: map[string]any{"account": slug, "min_followers": minF}}
}

// followersOf: the live followers_count, or a reason it is unusable.
func followersOf(act IgAccountContext, id string) (int64, error) {
	info, err := accountInfo(act, id)
	if err != nil {
		return 0, fmt.Errorf("read followers_count: %w", err)
	}
	f, ok := info["followers_count"].(float64)
	if !ok || f < 0 || f > 1e12 || f != math.Trunc(f) {
		return 0, fmt.Errorf("followers_count missing or not a sane non-negative integer")
	}
	return int64(f), nil
}

// trialFollowerGate: OK=true allows; otherwise the RetryResult is the refusal (403
// below the minimum, 503 when the count cannot be verified — fail closed).
func trialFollowerGate(act IgAccountContext) RetryResult {
	minF := config.TRIAL_MIN_FOLLOWERS
	account, err := getAccount(act)
	if err != nil {
		return trialUnverified(act.Slug, minF, err.Error())
	}
	now := nowMs()
	trialFollowersMu.Lock()
	e, have := trialFollowers[act.Slug]
	failedAt := trialFailedAt[act.Slug]
	trialFollowersMu.Unlock()
	same := have && e.id == account.ID
	// A clock that stepped backwards makes the age negative: treat the entry as expired.
	age := now - e.at
	if age < 0 {
		same = false
	}
	if same && e.n >= minF && age < trialPassTTLMs {
		return RetryResult{OK: true}
	}
	if same && e.n < minF && age < trialBelowTTLMs {
		return trialBelow(act.Slug, e.n, minF, false)
	}
	// Stale may only allow: a pass for this IG id seen within the last hour.
	stalePass := same && e.n >= minF && age < trialStaleMaxMs
	if !stalePass && failedAt > 0 && now-failedAt >= 0 && now-failedAt < trialFailTTLMs {
		return trialUnverified(act.Slug, minF, "recent failed read (not retried yet)")
	}
	n, err := followersOf(act, account.ID)
	if err != nil {
		if stalePass {
			return RetryResult{OK: true}
		}
		trialFollowersMu.Lock()
		trialFailedAt[act.Slug] = now
		trialFollowersMu.Unlock()
		return trialUnverified(act.Slug, minF, err.Error())
	}
	// Stamp after the read, and never replace an entry another request wrote since this one
	// started (a slower, older answer must not clobber a newer one).
	trialFollowersMu.Lock()
	if cur, ok := trialFollowers[act.Slug]; !ok || cur.started <= now {
		trialFollowers[act.Slug] = trialFollowerEntry{id: account.ID, n: n, at: nowMs(), started: now}
	}
	delete(trialFailedAt, act.Slug)
	trialFollowersMu.Unlock()
	if n < minF {
		return trialBelow(act.Slug, n, minF, true)
	}
	return RetryResult{OK: true}
}
