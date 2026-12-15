package app

// IGAA token auto-refresher. The ~60-day Business
// Login token must never silently expire: refresh fires at ≥30d of age, the
// vault is written FIRST, and the in-memory holder commits only after the
// vault confirms. PER ACCOUNT: each manifest account refreshes independently
// (holder, age clock, in-flight guard, hourly cadence, retry latch,
// escalation ladder, vault-first write-back to its own tokenKey).
// Detached refresh work runs in guarded goroutines.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

// refreshURL: Meta's refresh endpoint — deliberately NO /vXX.0 segment.
const refreshURL = "https://graph.instagram.com/refresh_access_token"

// refreshEndpoint: refreshURL, or the test-only override (TEST_MODE, set by tests, never from the environment).
func refreshEndpoint() string {
	if config.TEST_MODE && config.IG_REFRESH_URL != "" {
		return config.IG_REFRESH_URL
	}
	return refreshURL
}

// vaultSelfTestKey: the vault key holding the refresher's own credential.
const vaultSelfTestKey = "REEL_DROP_VAULT_TOKEN"

// pageCollapseMs: escalation + failure pages collapse to one per day.
const pageCollapseMs = 24 * 3_600_000

// manualRefreshWindowMs: manual trigger rate limit.
const manualRefreshWindowMs = 60_000

// ── per-account meta keys + state maps ─────────────────────────────────────

func refreshMkey(act IgAccountContext, base string) string {
	return acctMetaKey(act.TokenAccountCtx, base)
}

func acctTag(act IgAccountContext) string {
	return fmt.Sprintf(" (account %q)", act.Slug)
}

var (
	refreshGuardMu  sync.Mutex
	refreshInFlight = map[string]bool{}
	lastCheckAtMs   = map[string]int64{}
	lastManualAtMs  = map[string]int64{}
	lastReadoptAtMs = map[string]int64{}
)

func isRefreshInFlight(act IgAccountContext) bool {
	refreshGuardMu.Lock()
	defer refreshGuardMu.Unlock()
	return refreshInFlight[act.Key]
}

// tryAcquireRefreshGuard: the per-account guard for every token-ADOPTING
// path. False = a refresh/heal/manual trigger owns the account right now.
func tryAcquireRefreshGuard(act IgAccountContext) bool {
	refreshGuardMu.Lock()
	defer refreshGuardMu.Unlock()
	if refreshInFlight[act.Key] {
		return false
	}
	refreshInFlight[act.Key] = true
	return true
}

func releaseRefreshGuard(act IgAccountContext) {
	refreshGuardMu.Lock()
	defer refreshGuardMu.Unlock()
	delete(refreshInFlight, act.Key)
}

// ── pure decision logic ────────────────────────────────────────────────────

func shouldRefresh(ageMs int64) bool {
	return ageMs >= config.REFRESH_AT_DAYS*86_400_000
}

func escalationLevel(ageDays int64) string { // "silent" | "warn" | "page"
	if ageDays >= config.ESCALATION_PAGE_DAYS {
		return "page"
	}
	if ageDays >= config.ESCALATION_WARN_DAYS {
		return "warn"
	}
	return "silent"
}

// noRotationBackstopMs: alert when the last successful rotation is >50d old.
const noRotationBackstopMs = 50 * 86_400_000

func noRotationBackstop(lastRefreshedAtMs, now int64) bool {
	return now-lastRefreshedAtMs > noRotationBackstopMs
}

// ── outcomes ───────────────────────────────────────────────────────────────

type RefreshResult struct {
	Status     string // refreshed | identical-token | skipped | meta-rejected | timeout | http-failed | vault-write-failed
	Reason     string // for skipped: not-due | no-token | vault-unavailable | vault-read-failed | vault-write-still-failing | login-facebook
	Message    string
	ExpiresIn  *int64
	VaultWrite string // "added" | "updated"
	Upstream   map[string]any
}

// ── escalation paging (daily-collapsed) ────────────────────────────────────

func maybeEscalate(act IgAccountContext, ageMs, now int64) {
	ageDays := ageMs / 86_400_000
	level := escalationLevel(ageDays)
	s := tokenState(act.TokenAccountCtx)
	rotationClock := s.FirstSeenAtMs
	if s.LastRefreshedAtMs != nil {
		rotationClock = *s.LastRefreshedAtMs
	}
	backstop := noRotationBackstop(rotationClock, now)
	if level == "silent" && !backstop {
		return
	}
	last := int64(0)
	if v, ok := getMeta(appCtx, refreshMkey(act, "token_last_escalation_at")); ok {
		last = parseInt64(v)
	}
	if now-last < pageCollapseMs {
		return
	}
	setMeta(appCtx, refreshMkey(act, "token_last_escalation_at"), itoa(now))
	tag := acctTag(act)
	var title, message string
	switch level {
	case "page":
		title = "IG token CRITICAL"
		message = fmt.Sprintf("IG token is %dd old — past the %dd hard line (expiry wall ~60d). Auto-refresh has not succeeded; a full re-auth may soon be the only recovery.", ageDays, config.ESCALATION_PAGE_DAYS)
	case "warn":
		title = "IG token aging"
		message = fmt.Sprintf("IG token is %dd old — past the %dd escalation line. Check why auto-refresh has not fired (docker logs reel-drop | grep token-refresh).", ageDays, config.ESCALATION_WARN_DAYS)
	default:
		title = "IG token not rotating"
		message = fmt.Sprintf("No successful IG token rotation in over 50d even though the age clock reads %dd — identical-token NO-OPs may be masking a stuck refresh path. Check docker logs reel-drop | grep token-refresh.", ageDays)
	}
	title += tag
	message += tag
	if backstop && level != "silent" {
		message += " The no-rotation backstop (>50d since the last successful rotation) fired as well."
	}
	goNotifyFail(title, message)
	if level == "page" {
		goNotifyAgents("Account token expiring", reasonText(ReasonTokenExpiring, "")+"\nAccount "+act.Slug+": publishing to it may stop soon.")
	}
}

// ── vault health: failure classification + collapsed paging ────────────────

func vaultReadFailKey(act *IgAccountContext) string {
	if act != nil {
		return refreshMkey(*act, "token_vault_read_fail_paged")
	}
	return "vault_selftest_read_fail_paged"
}

// noteVaultReadFailure: mid-run vault READ failure — page FAIL once per
// episode. act=nil marks every account (the global self-test episode).
func noteVaultReadFailure(act *IgAccountContext, message string) {
	if act != nil {
		setVaultOk(false, act.TokenAccountCtx)
	} else {
		for _, a := range manifestContexts() {
			setVaultOk(false, a.TokenAccountCtx)
		}
	}
	key := vaultReadFailKey(act)
	tag := ""
	if act != nil {
		tag = acctTag(*act)
	}
	if v, ok := getMeta(appCtx, key); ok && v == "1" {
		logWarn("[token-refresh] vault read failure%s (episode page already sent): %s", tag, redact(message))
		return
	}
	setMeta(appCtx, key, "1")
	goNotifyFail("Vault read failure",
		"reel-drop cannot read the vault — token auto-refresh is paused until reads succeed again"+tag+": "+redact(message))
	logError("[token-refresh] vault read failed%s: %s", tag, redact(message))
}

func clearVaultReadEpisode(act *IgAccountContext) {
	key := vaultReadFailKey(act)
	if _, ok := getMeta(appCtx, key); ok {
		deleteMetaMain(appCtx, key)
	}
}

// ── adoption machinery: the adoptRetryPending latch + collapsed episode page ─

func armAdoptRetryLatch(act IgAccountContext, now int64) {
	setMeta(appCtx, refreshMkey(act, "token_adopt_retry_next_ms"), itoa(now+config.REFRESH_CHECK_INTERVAL_MS))
}

func clearAdoptRetryLatch(act IgAccountContext) {
	key := refreshMkey(act, "token_adopt_retry_next_ms")
	if _, ok := getMeta(appCtx, key); ok {
		deleteMetaMain(appCtx, key)
	}
}

func adoptRetryNextAt(act IgAccountContext) int64 {
	v, _ := getMeta(appCtx, refreshMkey(act, "token_adopt_retry_next_ms"))
	return parseInt64(v)
}

func isAdoptRetryLatched(act IgAccountContext) bool {
	_, ok := getMeta(appCtx, refreshMkey(act, "token_adopt_retry_next_ms"))
	return ok
}

// pageAdoptionFailure: one collapsed FAIL per episode ("fail" or "190").
func pageAdoptionFailure(act IgAccountContext, kind, message string) {
	key := refreshMkey(act, "token_adopt_fail_paged")
	paged, has := getMeta(appCtx, key)
	if has && paged == "190" {
		return
	}
	if kind == "fail" && has {
		return
	}
	setMeta(appCtx, key, kind)
	title := "IG adopted-token refresh failing"
	if kind == "190" {
		title = "IG token invalid (190)"
	}
	goNotifyFail(title+acctTag(act), message)
}

// beginAdoptionEpisode: a genuinely NEW token starts a fresh paging episode.
func beginAdoptionEpisode(act IgAccountContext, token string) {
	fpKey := refreshMkey(act, "first_seen_fp")
	recorded, _ := getMeta(appCtx, fpKey)
	_, hasPaged := getMeta(appCtx, refreshMkey(act, "token_adopt_fail_paged"))
	if recorded != igTokenFp(token, act.TokenAccountCtx) && hasPaged {
		deleteMetaMain(appCtx, refreshMkey(act, "token_adopt_fail_paged"))
	}
}

// resolveAdoptionEpisode: a Meta-confirmed rotation answers the age question.
func resolveAdoptionEpisode(act IgAccountContext) {
	clearAdoptRetryLatch(act)
	if _, ok := getMeta(appCtx, refreshMkey(act, "token_adopt_fail_paged")); ok {
		deleteMetaMain(appCtx, refreshMkey(act, "token_adopt_fail_paged"))
	}
}

var tooYoungRe = regexp.MustCompile(`(?i)too young|at least 24|24\s*(hours|h)\b`)

func isTooYoungRejection(message string) bool { return tooYoungRe.MatchString(message) }

func pageVaultFailure(message string) {
	now := nowMs()
	last := int64(0)
	if v, ok := getMeta(appCtx, "token_vault_fail_last_at"); ok {
		last = parseInt64(v)
	}
	if now-last < pageCollapseMs {
		logError("[token-refresh] vault failure (page collapsed): %s", redact(message))
		return
	}
	setMeta(appCtx, "token_vault_fail_last_at", itoa(now))
	goNotifyFail("Vault self-test failed",
		"reel-drop cannot read/write the vault — token auto-refresh is DISABLED until fixed: "+redact(message))
	logError("[token-refresh] vault self-test failed: %s", redact(message))
}

// runVaultSelfTest: the boot self-test probe (armed-gated). Read the
// refresher's OWN token back (GET 200) and write it back with overwrite
// (207 with the key in `updated`).
func runVaultSelfTest(selfTestAtBoot bool, getTimeoutMs, writeTimeoutMs int64) bool {
	if !selfTestArmed() {
		if config.TOKEN_SELFTEST_ARMED {
			logInfo("token self-test: skipped (file backend)")
		} else {
			logInfo("token self-test: disarmed")
		}
		return false
	}
	v := newVaultClient(config.VAULT_BASE_URL, config.VAULT_TOKEN)
	row, err := v.GetSecret(config.VAULT_FOLDER, vaultSelfTestKey, getTimeoutMs)
	if err == nil && row == nil {
		err = &VaultError{Message: fmt.Sprintf("%s is missing from folder %q — run rollout steps (a)-(b)", vaultSelfTestKey, config.VAULT_FOLDER), Status: 404}
	}
	if err == nil {
		var r VaultBulkResult
		r, err = v.BulkUpsert(config.VAULT_FOLDER,
			[]map[string]string{{"key": vaultSelfTestKey, "value": row.Value}},
			[]string{vaultSelfTestKey}, writeTimeoutMs)
		if err == nil && !bulkWriteRecordedKey(r, vaultSelfTestKey) {
			err = &VaultError{Message: fmt.Sprintf("write-back of %s was not recorded (added=%d, updated=%d, skipped=%d, invalid=%d)",
				vaultSelfTestKey, len(r.Added), len(r.Updated), len(r.Skipped), len(r.Invalid)), Status: 207, Body: r}
		}
		if err == nil {
			for _, a := range manifestContexts() {
				setVaultOk(true, a.TokenAccountCtx)
			}
			clearVaultReadEpisode(nil)
			kind := "added"
			for _, k := range r.Updated {
				if k == vaultSelfTestKey {
					kind = "updated"
				}
			}
			logInfo("token self-test: ok (207 %s)", kind)
			return true
		}
	}
	for _, a := range manifestContexts() {
		setVaultOk(false, a.TokenAccountCtx)
	}
	var ve *VaultError
	if asError(err, &ve) && ve.Status != 0 {
		pageVaultFailure(ve.Message)
	} else if selfTestAtBoot {
		logError("[token-refresh] vault self-test failed (connectivity; boot sets banner only): %s", redact(err.Error()))
	} else {
		noteVaultReadFailure(nil, err.Error())
	}
	return false
}

// ── the refresh cycle (steps 1–5) ──────────────────────────────────────────

func runRefreshCycle(now int64, act *IgAccountContext, adoptionAttempt bool) RefreshResult {
	return runRefreshCycleInternal(now, act, adoptionAttempt, false)
}

func runRefreshCycleInternal(now int64, act *IgAccountContext, adoptionAttempt, forceAge bool) RefreshResult {
	if act == nil {
		panic("refresh: an account context is required")
	}
	metaTimeoutMs := config.REFRESH_HTTP_TIMEOUT_MS
	getTimeoutMs := config.VAULT_GET_TIMEOUT_MS
	writeTimeoutMs := config.VAULT_WRITE_TIMEOUT_MS

	// Facebook-login accounts: system-user tokens never expire.
	if act.Login == LoginFacebook {
		return RefreshResult{Status: "skipped", Reason: "login-facebook",
			Message: fmt.Sprintf("Account %q uses the facebook login route — its token does not expire, so no refresh applies.", act.Slug)}
	}

	current := currentIgAccessToken(act.TokenAccountCtx)
	if current == "" {
		return RefreshResult{Status: "skipped", Reason: "no-token"}
	}

	// Age gate (adoption attempts bypass it: post-adoption the clock reads 0d).
	if !adoptionAttempt && !forceAge {
		ageMs := now - tokenState(act.TokenAccountCtx).FirstSeenAtMs
		if !shouldRefresh(ageMs) {
			return RefreshResult{Status: "skipped", Reason: "not-due"}
		}
	}

	// 0. Vault health gate.
	if !tokenState(act.TokenAccountCtx).VaultOk && selfTestArmed() {
		if !runVaultSelfTest(false, getTimeoutMs, writeTimeoutMs) {
			if adoptionAttempt || isAdoptRetryLatched(*act) {
				armAdoptRetryLatch(*act, now)
			}
			return RefreshResult{Status: "skipped", Reason: "vault-unavailable"}
		}
	}

	// 1. Fresh vault read — out-of-band rotation detection.
	v := newVaultClient(config.VAULT_BASE_URL, config.VAULT_TOKEN)
	row, err := v.GetSecret(config.VAULT_FOLDER, act.TokenKey, getTimeoutMs)
	if err != nil {
		noteVaultReadFailure(act, err.Error())
		if adoptionAttempt || isAdoptRetryLatched(*act) {
			armAdoptRetryLatch(*act, now)
		}
		return RefreshResult{Status: "skipped", Reason: "vault-read-failed"}
	}
	setVaultOk(true, act.TokenAccountCtx)
	clearVaultReadEpisode(act)
	if row == nil {
		noteVaultReadFailure(act,
			fmt.Sprintf("%s is missing from folder %q (provision it? folder migration pending?)", act.TokenKey, config.VAULT_FOLDER))
		if adoptionAttempt || isAdoptRetryLatched(*act) {
			armAdoptRetryLatch(*act, now)
		}
		return RefreshResult{Status: "skipped", Reason: "vault-read-failed"}
	}
	vaultValue := row.Value
	adoptionPath := adoptionAttempt || isAdoptRetryLatched(*act)
	if vaultValue != current {
		if tokenState(act.TokenAccountCtx).PendingWrite {
			logWarn("[token-refresh] vault token differs while a pending write is outstanding%s — leaving adoption to the heal", acctTag(*act))
			return RefreshResult{Status: "skipped", Reason: "vault-write-still-failing", Message: "pending write outstanding"}
		}
		beginAdoptionEpisode(*act, vaultValue)
		applyToken(vaultValue, now, true, act.TokenAccountCtx)
		current = vaultValue
		adoptionPath = true
		logInfo("[token-refresh] out-of-band rotation detected%s — adopted vault token; unconditional refresh attempt follows (adopted age unknown)", acctTag(*act))
		goNotifyOk("IG token adopted",
			"adopted out-of-band rotated token"+acctTag(*act)+" — an unconditional refresh attempt follows because the adopted token's true age is unknown.")
	}

	// 2. Meta refresh (no version segment).
	req, _ := http.NewRequestWithContext(context.Background(), "GET", refreshEndpoint()+"?grant_type=ig_refresh_token&access_token="+url.QueryEscape(current), nil)
	body, status, _, fetchErr := fetchWithTimeout(defaultHTTPClient, req, metaTimeoutMs)
	if fetchErr != nil {
		message := fetchErr.Error()
		if adoptionPath {
			armAdoptRetryLatch(*act, now)
			pageAdoptionFailure(*act, "fail",
				fmt.Sprintf("Refresh attempt on the adopted token failed%s (%s); hourly retries are latched until a rotation lands.", acctTag(*act), redact(message)))
		}
		if isTimeoutError(fetchErr) {
			logWarn("[token-refresh] refresh request hung — aborted after %dms; retry next check", metaTimeoutMs)
			return RefreshResult{Status: "timeout"}
		}
		logWarn("[token-refresh] refresh HTTP failed: %s — retry next check", redact(message))
		return RefreshResult{Status: "http-failed", Message: redact(message)}
	}
	parsed := toJSON(body)
	errObj, _ := parsed["error"].(map[string]any)
	var errCode *int64
	if errObj != nil {
		if c, ok := errObj["code"].(float64); ok {
			ci := int64(c)
			errCode = &ci
		}
	}
	if status < 200 || status >= 300 || errObj != nil {
		message := fmt.Sprintf("refresh failed with HTTP %d", status)
		if m, ok := errObj["message"].(string); ok && m != "" {
			message = m
		}
		if adoptionPath {
			if errCode != nil && *errCode == 190 {
				clearAdoptRetryLatch(*act)
				pageAdoptionFailure(*act, "190",
					fmt.Sprintf("Meta rejected the adopted token as invalid (190)%s: %s. The token is dead — re-auth is the only recovery; consumer 190 paging owns the terminal state from here.", acctTag(*act), redact(message)))
				logError("[token-refresh] adopted token is invalid (190)%s: %s", acctTag(*act), redact(message))
				return RefreshResult{Status: "meta-rejected", Upstream: parsed, Message: redact(message)}
			}
			if status == 400 && isTooYoungRejection(message) {
				armAdoptRetryLatch(*act, now)
				logInfo("[token-refresh] adopted token too young to refresh (<24h)%s — latched hourly retry, no page", acctTag(*act))
				return RefreshResult{Status: "meta-rejected", Upstream: parsed, Message: redact(message)}
			}
			armAdoptRetryLatch(*act, now)
			pageAdoptionFailure(*act, "fail",
				fmt.Sprintf("Refresh attempt on the adopted token was rejected%s: %s; hourly retries are latched until a rotation lands.", acctTag(*act), redact(message)))
			logWarn("[token-refresh] Meta rejected the adopted-token refresh%s: %s", acctTag(*act), redact(message))
			return RefreshResult{Status: "meta-rejected", Upstream: parsed, Message: redact(message)}
		}
		logWarn("[token-refresh] Meta rejected the refresh%s: %s", acctTag(*act), redact(message))
		return RefreshResult{Status: "meta-rejected", Upstream: parsed, Message: redact(message)}
	}
	newToken, _ := parsed["access_token"].(string)
	if newToken == "" {
		if adoptionPath {
			armAdoptRetryLatch(*act, now)
			pageAdoptionFailure(*act, "fail",
				fmt.Sprintf("Refresh attempt on the adopted token returned a malformed response (no access_token)%s; hourly retries are latched until a rotation lands.", acctTag(*act)))
		}
		return RefreshResult{Status: "http-failed", Message: "refresh response contained no access_token"}
	}

	// Identical-token guard.
	if newToken == current {
		if adoptionPath {
			armAdoptRetryLatch(*act, now)
			logInfo("refresh returned identical token%s — no rotation (adopted token: latch kept, hourly probes continue)", acctTag(*act))
		} else {
			logInfo("refresh returned identical token%s — no rotation", acctTag(*act))
		}
		return RefreshResult{Status: "identical-token"}
	}

	var expiresIn *int64
	if e, ok := parsed["expires_in"].(float64); ok {
		ei := int64(e)
		expiresIn = &ei
		if ei < 45*86_400 {
			logWarn("[token-refresh] unusual expires_in %ds (< 45d)%s — watch for session invalidation", ei, acctTag(*act))
			warnKey := refreshMkey(*act, "token_expires_warn_last_at")
			lastWarn := int64(0)
			if v, ok := getMeta(appCtx, warnKey); ok {
				lastWarn = parseInt64(v)
			}
			if now-lastWarn >= pageCollapseMs {
				setMeta(appCtx, warnKey, itoa(now))
				goNotifyFail("IG token expires_in shortened",
					fmt.Sprintf("Meta granted expires_in %ds (< 45d) on refresh%s — watch for session invalidation.", ei, acctTag(*act)))
			}
		}
	}

	// 3. Vault FIRST.
	r, err := v.BulkUpsert(config.VAULT_FOLDER,
		[]map[string]string{{"key": act.TokenKey, "value": newToken}},
		[]string{act.TokenKey}, writeTimeoutMs)
	if err == nil && !bulkWriteRecordedKey(r, act.TokenKey) {
		err = &VaultError{Message: fmt.Sprintf("vault bulk write did not record %s (added=%d, updated=%d, skipped=%d, invalid=%d)",
			act.TokenKey, len(r.Added), len(r.Updated), len(r.Skipped), len(r.Invalid)), Status: 207, Body: r}
	}
	if err != nil {
		message := err.Error()
		// Keep the NEW token in memory; the stranded write is healed later.
		applyToken(newToken, now, false, act.TokenAccountCtx)
		setMeta(appCtx, refreshMkey(*act, "token_pending_write"),
			fmt.Sprintf(`{"value":%s,"pre_refresh_fp":%q,"first_seen_ms":%d,"expires_in":%s}`,
				jsonStr(newToken), igTokenFp(current, act.TokenAccountCtx), now, jsonNumOrNull(expiresIn)))
		setPendingWrite(true, act.TokenAccountCtx)
		setLastRefreshed(now, expiresIn, act.TokenAccountCtx)
		resolveAdoptionEpisode(*act)
		logError("[token-refresh] vault write failed after refresh%s: %s", acctTag(*act), redact(message))
		goNotifyFail("IG token refresh: vault write failed",
			fmt.Sprintf("A refreshed token is live in memory but the vault write failed%s; it will be retried every 15s tick and healed at boot. Error: %s", acctTag(*act), redact(message)))
		return RefreshResult{Status: "vault-write-failed", Message: redact(message)}
	}
	vaultWrite := "updated"
	vaultWriteSet := false
	for _, k := range r.Updated {
		if k == act.TokenKey {
			vaultWriteSet = true
		}
	}
	if !vaultWriteSet {
		vaultWrite = "added"
	}
	setVaultOk(true, act.TokenAccountCtx)
	clearVaultReadEpisode(act)

	// 4. Commit in memory + metas.
	applyToken(newToken, now, true, act.TokenAccountCtx)
	setLastRefreshed(now, expiresIn, act.TokenAccountCtx)
	clearPendingWrite(act.TokenAccountCtx)
	resolveAdoptionEpisode(*act)

	// 5. ntfy OK + log.
	fp8 := igTokenFp(newToken, act.TokenAccountCtx)
	if len(fp8) > 8 {
		fp8 = fp8[:8]
	}
	expiresText := "unknown"
	if expiresIn != nil {
		expiresText = itoa(*expiresIn)
	}
	logInfo("[token-refresh] token refreshed%s (fp %s…, expires_in %ss, vault %s)", acctTag(*act), fp8, expiresText, vaultWrite)
	goNotifyOk("IG token refreshed",
		fmt.Sprintf("The IG access token was rotated automatically%s (vault %s, expires_in %ss). Next refresh due in ~%dd.", acctTag(*act), vaultWrite, expiresText, config.REFRESH_AT_DAYS))
	return RefreshResult{Status: "refreshed", ExpiresIn: expiresIn, VaultWrite: vaultWrite}
}

func jsonStr(s string) string {
	q := strings.ReplaceAll(s, `\`, `\\`)
	q = strings.ReplaceAll(q, `"`, `\"`)
	return `"` + q + `"`
}

func jsonNumOrNull(n *int64) string {
	if n == nil {
		return "null"
	}
	return itoa(*n)
}

// ── conditional pending-write heal ─────────────────────────────────────────

type HealResult struct {
	Status     string // healed | adopted-remote | nothing-pending | cleared-invalid | kept-pending
	VaultWrite string
	Message    string
}

type pendingPayload struct {
	Value        string `json:"value"`
	PreRefreshFp string `json:"pre_refresh_fp"`
	FirstSeenMs  *int64 `json:"first_seen_ms"`
	ExpiresIn    *int64 `json:"expires_in"`
}

func healPendingWrite(now int64, act *IgAccountContext, adoptionAttemptFired bool) HealResult {
	pendingKey := refreshMkey(*act, "token_pending_write")
	raw, ok := getMeta(appCtx, pendingKey)
	if !ok {
		setPendingWrite(false, act.TokenAccountCtx)
		return HealResult{Status: "nothing-pending"}
	}
	var pending pendingPayload
	if err := json.Unmarshal([]byte(raw), &pending); err != nil || pending.Value == "" || pending.PreRefreshFp == "" {
		clearPendingWrite(act.TokenAccountCtx)
		logWarn("[token-refresh] %s was unparseable — flag cleared", pendingKey)
		return HealResult{Status: "cleared-invalid"}
	}
	v := newVaultClient(config.VAULT_BASE_URL, config.VAULT_TOKEN)

	commitFromFlag := func() int64 {
		seenAt := now
		if pending.FirstSeenMs != nil {
			seenAt = *pending.FirstSeenMs
		}
		applyToken(pending.Value, seenAt, true, act.TokenAccountCtx)
		setLastRefreshed(seenAt, pending.ExpiresIn, act.TokenAccountCtx)
		clearPendingWrite(act.TokenAccountCtx)
		return seenAt
	}

	row, err := v.GetSecret(config.VAULT_FOLDER, act.TokenKey, config.VAULT_GET_TIMEOUT_MS)
	if err != nil {
		return HealResult{Status: "kept-pending", Message: redact(err.Error())}
	}
	setVaultOk(true, act.TokenAccountCtx)
	clearVaultReadEpisode(act)
	vaultValue := ""
	if row != nil {
		vaultValue = row.Value
	}

	// State (1): the flag's write already landed.
	if vaultValue != "" && igTokenFp(vaultValue, act.TokenAccountCtx) == igTokenFp(pending.Value, act.TokenAccountCtx) {
		commitFromFlag()
		logInfo("[token-refresh] pending write had already landed%s — committed holder + clocks from the flag", acctTag(*act))
		goNotifyOk("IG token refresh healed",
			"The stranded vault write had already landed"+acctTag(*act)+"; the refreshed token and its true birthday are committed.")
		return HealResult{Status: "healed", VaultWrite: "already-landed"}
	}
	if vaultValue == "" {
		return HealResult{Status: "kept-pending", Message: "vault key missing (folder migration pending?)"}
	}
	// State (3): genuine out-of-band writer — adopt, NEVER clobber.
	if igTokenFp(vaultValue, act.TokenAccountCtx) != pending.PreRefreshFp {
		beginAdoptionEpisode(*act, vaultValue)
		applyToken(vaultValue, now, true, act.TokenAccountCtx)
		clearPendingWrite(act.TokenAccountCtx)
		logInfo("[token-refresh] pending write discarded%s — the vault holds a different (newer) token; adopted it", acctTag(*act))
		goNotifyOk("IG token adopted",
			"adopted out-of-band rotated token"+acctTag(*act)+" (a stranded pending write was discarded) — an unconditional refresh attempt follows because the adopted token's true age is unknown.")
		if !adoptionAttemptFired {
			attempt := runRefreshCycle(now, act, true)
			logInfo("[token-refresh] heal-state-3 adoption attempt: %s", attempt.Status)
		}
		return HealResult{Status: "adopted-remote"}
	}
	// State (2): EXPECTED — the vault still holds the pre-refresh token.
	r, err := v.BulkUpsert(config.VAULT_FOLDER,
		[]map[string]string{{"key": act.TokenKey, "value": pending.Value}},
		[]string{act.TokenKey}, config.VAULT_WRITE_TIMEOUT_MS)
	if err != nil {
		return HealResult{Status: "kept-pending", Message: redact(err.Error())}
	}
	if !bulkWriteRecordedKey(r, act.TokenKey) {
		return HealResult{Status: "kept-pending",
			Message: fmt.Sprintf("bulk write not recorded (added=%d, updated=%d, skipped=%d)", len(r.Added), len(r.Updated), len(r.Skipped))}
	}
	seenAt := commitFromFlag()
	setVaultOk(true, act.TokenAccountCtx)
	clearVaultReadEpisode(act)
	logInfo("[token-refresh] pending vault write healed%s — token birthday restored to %d", acctTag(*act), seenAt)
	goNotifyOk("IG token refresh healed",
		"The stranded vault write was replayed and committed"+acctTag(*act)+"; the pending-write episode is resolved.")
	vaultWrite := "added"
	for _, k := range r.Updated {
		if k == act.TokenKey {
			vaultWrite = "updated"
		}
	}
	return HealResult{Status: "healed", VaultWrite: vaultWrite}
}

// ── scheduler hook: guarded fire-and-forget spawn ──────────────────────────

type RefreshTickOutcome struct {
	Slug    string `json:"slug"`
	Outcome string `json:"outcome"`
}

// maybeRefreshTick: called from the scheduler tick. Spawns at most one
// detached goroutine PER ACCOUNT. Returns nil when nothing was spawned.
func maybeRefreshTick(now int64, act *IgAccountContext, healOnly, forceWindow bool, latchSlackMs int64, force bool) chan RefreshTickOutcome {
	defer func() {
		if r := recover(); r != nil {
			logError("[token-refresh] tick hook failed: %v", r)
		}
	}()
	if !config.TOKEN_AUTOREFRESH {
		return nil
	}
	if act.Login == LoginFacebook {
		return nil
	}
	if isRefreshInFlight(*act) {
		logInfo("[token-refresh] cycle already in flight%s — skipping this tick", acctTag(*act))
		return nil
	}
	out := make(chan RefreshTickOutcome, 1)
	if tokenState(act.TokenAccountCtx).PendingWrite {
		if !tryAcquireRefreshGuard(*act) {
			return nil
		}
		logInfo("[token-refresh] pending vault write%s — healing this tick", acctTag(*act))
		safeGo("refresh heal", func() {
			defer releaseRefreshGuard(*act)
			defer func() {
				if r := recover(); r != nil {
					logError("[token-refresh] heal crashed: %v", r)
					out <- RefreshTickOutcome{act.Slug, "crashed"}
				}
			}()
			res := healPendingWrite(now, act, false)
			logInfo("[token-refresh] heal outcome%s: %s", acctTag(*act), res.Status)
			out <- RefreshTickOutcome{act.Slug, "heal:" + res.Status}
		})
		return out
	}
	if currentIgAccessToken(act.TokenAccountCtx) == "" {
		return nil
	}

	latchNext := adoptRetryNextAt(*act)
	latchDue := latchNext > 0 && now >= latchNext-latchSlackMs
	hourlyOpen := !healOnly && (forceWindow || now-lastCheckAt(act) >= config.REFRESH_CHECK_INTERVAL_MS)
	if !hourlyOpen && !latchDue {
		return nil
	}

	ageMs := now - tokenState(act.TokenAccountCtx).FirstSeenAtMs
	if hourlyOpen {
		setLastCheck(act, now)
		maybeEscalate(*act, ageMs, now)
	}
	if !shouldRefresh(ageMs) && !latchDue {
		return nil
	}
	if latchDue {
		// Consume the latch: the next retry is hourly from THIS attempt.
		armAdoptRetryLatch(*act, now)
	}
	if !tryAcquireRefreshGuard(*act) {
		return nil
	}
	adoptionAttempt := latchDue || force
	safeGo("refresh cycle", func() {
		defer releaseRefreshGuard(*act)
		defer func() {
			if r := recover(); r != nil {
				logError("[token-refresh] cycle crashed: %v", r)
				out <- RefreshTickOutcome{act.Slug, "crashed"}
			}
		}()
		res := runRefreshCycle(now, act, adoptionAttempt)
		logInfo("[token-refresh] scheduled cycle outcome%s: %s", acctTag(*act), res.Status)
		out <- RefreshTickOutcome{act.Slug, res.Status}
	})
	return out
}

func lastCheckAt(act *IgAccountContext) int64 {
	refreshGuardMu.Lock()
	defer refreshGuardMu.Unlock()
	return lastCheckAtMs[act.Key]
}

func setLastCheck(act *IgAccountContext, now int64) {
	refreshGuardMu.Lock()
	defer refreshGuardMu.Unlock()
	lastCheckAtMs[act.Key] = now
}

// maybeRefreshTickAll: the scheduler tick's entry point — every manifest
// account refreshes independently.
func maybeRefreshTickAll(now int64, healOnly bool) {
	for _, act := range manifestContexts() {
		act := act
		maybeRefreshTick(now, &act, healOnly, false, 0, false)
	}
}

// notSpawnedOutcome: why refreshJobAll spawned nothing for an account.
func notSpawnedOutcome(act IgAccountContext) string {
	if isRefreshInFlight(act) {
		return "in-flight"
	}
	if currentIgAccessToken(act.TokenAccountCtx) == "" {
		return "no-token"
	}
	return "not-due"
}

// refreshJobAll: external scheduler token-refresh job — every manifest account,
// decision window forced open, awaited up to capMs.
func refreshJobAll(now, capMs int64) ([]RefreshTickOutcome, []string) {
	contexts := manifestContexts()
	var accounts []RefreshTickOutcome
	if !config.TOKEN_AUTOREFRESH {
		for _, act := range contexts {
			accounts = append(accounts, RefreshTickOutcome{act.Slug, "disabled"})
		}
		return accounts, nil
	}
	type running struct {
		slug string
		ch   chan RefreshTickOutcome
	}
	var runs []running
	for _, act := range contexts {
		act := act
		ch := maybeRefreshTick(now, &act, false, true, 300_000, false)
		if ch != nil {
			runs = append(runs, running{act.Slug, ch})
		} else {
			accounts = append(accounts, RefreshTickOutcome{act.Slug, notSpawnedOutcome(act)})
		}
	}
	if len(runs) == 0 {
		return accounts, nil
	}
	settled := map[string]RefreshTickOutcome{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, r := range runs {
		r := r
		wg.Add(1)
		safeGo("refresh wait", func() {
			defer wg.Done()
			select {
			case o := <-r.ch:
				mu.Lock()
				settled[r.slug] = o
				mu.Unlock()
			case <-time.After(time.Duration(capMs) * time.Millisecond):
			}
		})
	}
	wg.Wait()
	var pending []string
	for _, r := range runs {
		if o, ok := settled[r.slug]; ok {
			accounts = append(accounts, o)
		} else {
			pending = append(pending, r.slug)
		}
	}
	return accounts, pending
}

// ── manual trigger (POST /api/token/refresh, master-gated) ────────────────

// triggerManualRefresh: operator-triggered refresh (rate-limited 1/min).
func triggerManualRefresh(force bool, act *IgAccountContext) RefreshResult {
	if isRefreshInFlight(*act) {
		return RefreshResult{Status: "in-flight"}
	}
	now := nowMs()
	refreshGuardMu.Lock()
	if now-lastManualAtMs[act.Key] < manualRefreshWindowMs {
		refreshGuardMu.Unlock()
		return RefreshResult{Status: "rate-limited"}
	}
	lastManualAtMs[act.Key] = now
	refreshGuardMu.Unlock()

	if !tryAcquireRefreshGuard(*act) {
		return RefreshResult{Status: "in-flight"}
	}
	defer releaseRefreshGuard(*act)
	if tokenState(act.TokenAccountCtx).PendingWrite {
		healed := healPendingWrite(now, act, false)
		if tokenState(act.TokenAccountCtx).PendingWrite {
			message := "pending write could not be healed"
			if healed.Status == "kept-pending" {
				message = healed.Message
			}
			logWarn("[token-refresh] manual refresh refused%s — pending vault write still outstanding: %s", acctTag(*act), redact(message))
			return RefreshResult{Status: "skipped", Reason: "vault-write-still-failing", Message: redact(message)}
		}
	}
	return runRefreshCycleForce(now, act, force)
}

func runRefreshCycleForce(now int64, act *IgAccountContext, force bool) RefreshResult {
	if force {
		// Bypass ONLY the 30d age gate: run the cycle with the adoption-style
		// gate bypass but WITHOUT the adoption failure-class split. The force flag
		// is passed inline.
		return runRefreshCycleInternal(now, act, false, true)
	}
	return runRefreshCycle(now, act, false)
}

// ── 190 / 10-200 re-read ──────────────────────────────────────────────────

// readoptOnInvalid: a Graph 190 (or 10/200) made us re-read the account's
// vault key once and adopt it when it differs.
func readoptOnInvalid(act IgAccountContext, trigger string) string {
	if secretsBackendIsVault() && config.VAULT_TOKEN == "" {
		return "no-vault"
	}
	if tokenState(act.TokenAccountCtx).PendingWrite {
		return "pending-write"
	}
	if !tryAcquireRefreshGuard(act) {
		return "in-flight"
	}
	defer releaseRefreshGuard(act)
	now := nowMs()
	bookmark := act.Key + ":" + trigger
	refreshGuardMu.Lock()
	last, ok := lastReadoptAtMs[bookmark]
	if ok && now-last < config.READOPT_MIN_INTERVAL_MS {
		refreshGuardMu.Unlock()
		return "rate-limited"
	}
	lastReadoptAtMs[bookmark] = now
	refreshGuardMu.Unlock()
	v := newVaultClient(config.VAULT_BASE_URL, config.VAULT_TOKEN)
	row, err := v.GetSecret(config.VAULT_FOLDER, act.TokenKey, config.VAULT_GET_TIMEOUT_MS)
	if err != nil {
		refreshGuardMu.Lock()
		delete(lastReadoptAtMs, bookmark)
		refreshGuardMu.Unlock()
		logWarn("[token-refresh] re-read after %s%s failed: %s", trigger, acctTag(act), redact(err.Error()))
		return "vault-error"
	}
	setVaultOk(true, act.TokenAccountCtx)
	clearVaultReadEpisode(&act)
	if row == nil || row.Value == "" || row.Value == currentIgAccessToken(act.TokenAccountCtx) {
		return "unchanged"
	}
	anchor := adoptionAnchor(act.TokenAccountCtx, row.Value)
	beginAdoptionEpisode(act, row.Value)
	applyToken(row.Value, anchor, true, act.TokenAccountCtx)
	markTokenLoaded(act.Slug)
	if act.Login == LoginInstagram && config.TOKEN_AUTOREFRESH {
		setMeta(appCtx, refreshMkey(act, "token_adopt_retry_next_ms"), itoa(now))
	}
	logInfo("[token-refresh] adopted a replaced vault token after %s%s", trigger, acctTag(act))
	goNotifyOk("IG token adopted", "A Graph auth error made reel-drop re-read the vault; a different token was adopted"+acctTag(act)+".")
	goNotifyAgents("Token reloaded", "Account "+act.Slug+": a replaced Instagram token was picked up; retry what failed.")
	return "adopted"
}

// ── boot ─────────────────────────────────────────────────────────────────

// initManifestTokenHolders: full per-account token init at boot and on
// RECOVERY. Fail-soft: a broken vault degrades to disconnected accounts.
func initManifestTokenHolders(only []string, selfTest bool) {
	defer func() {
		if r := recover(); r != nil {
			logError("[tokenstore] manifest boot init failed: %v", r)
		}
	}()
	onlySet := map[string]bool{}
	for _, s := range only {
		onlySet[s] = true
	}
	var contexts []IgAccountContext
	for _, a := range manifestContexts() {
		if len(only) == 0 || onlySet[a.Slug] {
			contexts = append(contexts, a)
		}
	}
	if len(contexts) == 0 {
		return
	}
	if secretsBackendIsVault() && config.VAULT_TOKEN == "" {
		logError("[tokenstore] VAULT_TOKEN is missing — the multi-account manifest cannot be read/refreshed; accounts stay disconnected until it is provisioned")
		return
	}

	selfTestHealthy := true
	if selfTest {
		probeOk := runVaultSelfTest(true, config.VAULT_GET_TIMEOUT_MS, config.VAULT_WRITE_TIMEOUT_MS)
		selfTestHealthy = !selfTestArmed() || probeOk
	}

	v := newVaultClient(config.VAULT_BASE_URL, config.VAULT_TOKEN)
	for _, act := range contexts {
		act := act
		if !tryAcquireRefreshGuard(act) {
			logInfo("[tokenstore] account %q: a refresh is in flight — init deferred to the next revalidation", act.Slug)
			continue
		}
		func() {
			defer releaseRefreshGuard(act)
			readAnswered := false
			defer func() {
				if readAnswered || hasIgToken(act.TokenAccountCtx) {
					markTokenLoadAttempted(act.Slug)
				}
				clearRecoveryPending(act.Slug)
				if r := recover(); r != nil {
					setVaultOk(false, act.TokenAccountCtx)
					logWarn("[tokenstore] vault read failed at boot for account %q (%s): %v — account stays disconnected", act.Slug, vaultKeyLabel(act.TokenKey), r)
				}
			}()
			if act.Login == LoginFacebook {
				logInfo("[tokenstore] account %q: facebook login route — token refresh not applicable (system-user tokens do not expire)", act.Slug)
			}
			readOk := false
			bootAdoptionAttemptFired := false
			row, err := v.GetSecret(config.VAULT_FOLDER, act.TokenKey, config.VAULT_GET_TIMEOUT_MS)
			if err != nil {
				panic(err)
			}
			readAnswered = true
			if row != nil && row.Value != "" {
				readOk = true
				markTokenLoaded(act.Slug)
				if row.Value != currentIgAccessToken(act.TokenAccountCtx) {
					seenAt := adoptionAnchor(act.TokenAccountCtx, row.Value)
					beginAdoptionEpisode(act, row.Value)
					applyToken(row.Value, seenAt, true, act.TokenAccountCtx)
					days := (nowMs() - seenAt) / 86_400_000
					if days < 0 {
						days = 0
					}
					logInfo("[tokenstore] adopted vault token for account %q (age %dd)", act.Slug, days)
					goNotifyOk("IG token adopted",
						fmt.Sprintf("adopted out-of-band rotated token at boot (account %q) — an unconditional same-boot refresh attempt follows because the adopted token's true age is unknown.", act.Slug))
					if act.Login == LoginInstagram && config.TOKEN_AUTOREFRESH {
						bootAdoptionAttemptFired = true
						attempt := runRefreshCycle(nowMs(), &act, true)
						logInfo("[tokenstore] boot adoption attempt (account %q): %s", act.Slug, attempt.Status)
					}
				} else {
					logInfo("[tokenstore] vault token matches holder for account %q — keeping recorded age", act.Slug)
				}
			} else {
				logWarn("[tokenstore] account %q has no token in the vault (key %s) — disconnected until provisioned", act.Slug, vaultKeyLabel(act.TokenKey))
			}
			setVaultOk(readOk && selfTestHealthy, act.TokenAccountCtx)

			// Three-state heal of a stranded per-account pending write.
			if _, ok := getMeta(appCtx, refreshMkey(act, "token_pending_write")); ok {
				healed := healPendingWrite(nowMs(), &act, bootAdoptionAttemptFired)
				logInfo("[tokenstore] boot heal outcome (account %q): %s", act.Slug, healed.Status)
			}
		}()
	}
}
