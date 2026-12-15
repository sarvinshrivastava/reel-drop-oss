package app

// Account registry — the operator-written manifest
// of Instagram accounts (vault key REEL_DROP_IG_ACCOUNTS), read LIVE from
// the vault. The manifest is MANDATORY. TTL cache (stale-while-revalidate);
// Concurrent refreshes are serialized: callers block on a single in-flight call.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
)

const igAccountsManifestKey = "REEL_DROP_IG_ACCOUNTS"

const manifestCacheKey = "ig_accounts_manifest_cached"
const manifestCacheAtKey = "ig_accounts_manifest_cached_at"
const verdictKey = "ig_accounts_last_verdict"
const unavailableSinceKey = "accounts_unavailable_since"
const nullMigrationFlag = "oneshot_null_account_migration_v1"
const nullMigrationIDsKey = "oneshot_null_account_migration_v1_ids"

var slugRe = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

type ManifestEntry struct {
	Slug      string       `json:"slug"`
	Label     string       `json:"label"`
	TokenKey  string       `json:"tokenKey"`
	Login     IgLoginRoute `json:"login"`
	IgUserID  string       `json:"igUserId,omitempty"`
	IsDefault bool         `json:"default"`
}

type Registry struct {
	Mode        string // "manifest" | "unavailable"
	Error       string
	Reason      string // "manifest_missing" | "manifest_invalid" | "vault_unreachable"
	Accounts    []ManifestEntry
	DefaultSlug string
	Source      string // "vault" | "cache" | "absent"
}

func contextFor(entry ManifestEntry) IgAccountContext {
	return IgAccountContext{
		TokenAccountCtx: TokenAccountCtx{
			Key:      entry.Slug,
			TokenKey: entry.TokenKey,
			Login:    entry.Login,
			IgUserID: entry.IgUserID,
		},
		Slug:      entry.Slug,
		Label:     entry.Label,
		IsDefault: entry.IsDefault,
	}
}

// ── manifest parsing (pure) ────────────────────────────────────────────────

// parseManifest: STRICT — any structural problem invalidates the WHOLE manifest.
func parseManifest(raw string) ([]ManifestEntry, string, error) {
	var parsed []map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil, "", fmt.Errorf("manifest is not valid JSON: %s", err.Error())
	}
	if parsed == nil {
		return nil, "", errors.New("manifest must be a JSON array of account objects")
	}
	if len(parsed) == 0 {
		return nil, "", errors.New("manifest is an empty array — at least one account is required")
	}
	var accounts []ManifestEntry
	seenSlugs := map[string]bool{}
	explicitDefaults := 0
	for i, entry := range parsed {
		slug, _ := entry["slug"].(string)
		if !slugRe.MatchString(slug) {
			return nil, "", fmt.Errorf("manifest entry %d has an invalid slug %q — slugs are lowercase [a-z0-9-]+", i, slug)
		}
		if seenSlugs[slug] {
			return nil, "", fmt.Errorf("manifest has duplicate slug %q", slug)
		}
		seenSlugs[slug] = true
		tokenKey, _ := entry["tokenKey"].(string)
		tokenKey = strings.TrimSpace(tokenKey)
		if tokenKey == "" {
			return nil, "", fmt.Errorf("manifest entry %q has no tokenKey — set it to the EXACT vault key holding this account's token", slug)
		}
		login := LoginFacebook
		if lv, present := entry["login"]; present && lv != nil {
			ls, _ := lv.(string)
			if ls != "instagram" && ls != "facebook" {
				return nil, "", fmt.Errorf("manifest entry %q has login %q — use \"instagram\" or \"facebook\"", slug, ls)
			}
			login = IgLoginRoute(ls)
		}
		label := slug
		if l, ok := entry["label"].(string); ok && strings.TrimSpace(l) != "" {
			label = strings.TrimSpace(l)
		}
		var igUserID string
		if u, ok := entry["igUserId"].(string); ok {
			igUserID = strings.TrimSpace(u)
		}
		isDefault, _ := entry["default"].(bool)
		if isDefault {
			explicitDefaults++
		}
		accounts = append(accounts, ManifestEntry{
			Slug: slug, Label: label, TokenKey: tokenKey, Login: login, IgUserID: igUserID, IsDefault: isDefault,
		})
	}
	if explicitDefaults > 1 {
		return nil, "", fmt.Errorf("manifest marks %d entries default:true — at most ONE entry may be the default", explicitDefaults)
	}
	if explicitDefaults == 1 {
		for _, a := range accounts {
			if a.IsDefault {
				return accounts, a.Slug, nil
			}
		}
	}
	accounts[0].IsDefault = true
	return accounts, accounts[0].Slug, nil
}

// ── registry state ─────────────────────────────────────────────────────────

var (
	registryMu              sync.Mutex
	registryReadMu          sync.Mutex // serializes vault reads (single-flight, blocking)
	revalidateMu            sync.Mutex
	revalidateRunning       bool
	regCached               *Registry
	regCachedAtMs           int64
	loadedTokenSlugs        = map[string]bool{}
	warnedNoToken           = map[string]bool{}
	tokenLoadAttempted      = map[string]bool{}
	recoveryPending         = map[string]bool{}
	recoverySelfTestPending bool
	unavailableStreak       int64
	manifestStreak          int64
	firstUnavailableAtMs    int64
	agentImportFailPaged    bool
	manifestVault           vaultClient
)

func accountsVault() vaultClient {
	registryMu.Lock()
	defer registryMu.Unlock()
	if manifestVault == nil {
		manifestVault = newVaultClient(config.VAULT_BASE_URL, config.VAULT_TOKEN)
	}
	return manifestVault
}

func unavailableReg(reason, errText, source string) *Registry {
	if source == "" {
		source = "absent"
	}
	return &Registry{Mode: "unavailable", Reason: reason, Error: errText, Source: source}
}

func readCachedManifest() *Registry {
	raw, ok := getMeta(appCtx, manifestCacheKey)
	if !ok {
		return nil
	}
	accounts, defaultSlug, err := parseManifest(raw)
	if err != nil {
		return nil
	}
	return &Registry{Mode: "manifest", Accounts: accounts, DefaultSlug: defaultSlug, Source: "cache"}
}

func persistManifest(raw string) {
	setMeta(appCtx, manifestCacheKey, raw)
	setMeta(appCtx, manifestCacheAtKey, itoa(nowMs()))
}

func setVerdict(v string) { setMeta(appCtx, verdictKey, v) }

// readManifestFromVault: one live vault read → the next registry state.
// Does NOT install the result — callers pass it to setRegistry.
func readManifestFromVault() *Registry {
	if secretsBackendIsVault() && config.VAULT_TOKEN == "" {
		return unavailableReg("vault_unreachable", "VAULT_TOKEN is not configured — the manifest cannot be read", "")
	}
	row, err := accountsVault().GetSecret(config.VAULT_FOLDER, igAccountsManifestKey, config.VAULT_GET_TIMEOUT_MS)
	if err != nil {
		// Unreachable is NOT proof of absence: serve the last-good copy only
		// when the last DEFINITIVE verdict was "ok" (or absent with a valid cache).
		message := err.Error()
		verdict, _ := getMeta(appCtx, verdictKey)
		cachedReg := readCachedManifest()
		if cachedReg != nil && (verdict == "ok" || verdict == "") {
			if verdict == "" {
				setVerdict("ok")
			}
			logWarn("[accounts] vault unreachable (%s) — serving the last-good manifest from the local cache", redact(message))
			return cachedReg
		}
		return unavailableReg("vault_unreachable", "vault unreachable and no usable cached manifest: "+message, "cache")
	}
	if row == nil {
		// Definitive 404: drop the persisted copy so a removed manifest cannot resurrect.
		setVerdict("missing")
		deleteMetaMain(appCtx, manifestCacheKey)
		deleteMetaMain(appCtx, manifestCacheAtKey)
		return unavailableReg("manifest_missing",
			fmt.Sprintf("vault key %s/%s does not exist", config.VAULT_FOLDER, igAccountsManifestKey), "vault")
	}
	accounts, defaultSlug, perr := parseManifest(row.Value)
	if perr != nil {
		setVerdict("invalid")
		logError("[accounts] INVALID manifest (%s) — publishing paused: %s", igAccountsManifestKey, perr.Error())
		return unavailableReg("manifest_invalid", perr.Error(), "vault")
	}
	setVerdict("ok")
	persistManifest(row.Value)
	return &Registry{Mode: "manifest", Accounts: accounts, DefaultSlug: defaultSlug, Source: "vault"}
}

// setRegistry: the single entry point for a new registry state.
func setRegistry(next *Registry) *Registry {
	registryMu.Lock()
	prev := regCached
	regCached = next
	regCachedAtMs = nowMs()
	registryMu.Unlock()

	if next.Mode == "manifest" && next.Source == "vault" && next.DefaultSlug != "" {
		migrateNullAccountsOnce(next.DefaultSlug)
	}
	if prev != nil && prev.Mode == "unavailable" && next.Mode == "manifest" {
		registryMu.Lock()
		recoveryPending = map[string]bool{}
		for _, a := range next.Accounts {
			recoveryPending[a.Slug] = true
		}
		recoverySelfTestPending = true
		tokenLoadAttempted = map[string]bool{}
		loadedTokenSlugs = map[string]bool{}
		registryMu.Unlock()
		var slugs []string
		for _, a := range next.Accounts {
			slugs = append(slugs, a.Slug)
		}
		logInfo("[accounts] accounts available again (%s) — re-initialising tokens", joinStrings(slugs, ", "))
	}
	trackEpisode(next)
	if next.Mode == "manifest" {
		var slugs []string
		for _, a := range next.Accounts {
			slugs = append(slugs, a.Slug)
		}
		func() {
			defer func() {
				if r := recover(); r != nil {
					logError("[accounts] agent token import failed (retried on the next read): %v", r)
					registryMu.Lock()
					paged := agentImportFailPaged
					agentImportFailPaged = true
					registryMu.Unlock()
					if !paged {
						goNotifyFail("Agent token import failed", fmt.Sprintf("%v", r))
					}
				}
			}()
			importEnvAgentsOnce(slugs)
		}()
	}
	return next
}

// trackEpisode: damped transition notices. An episode OPENS after 2
// consecutive unavailable reads >= one cache TTL apart and CLOSES after 2
// consecutive manifest reads.
func trackEpisode(reg *Registry) {
	now := nowMs()
	since, sinceOk := getMeta(appCtx, unavailableSinceKey)
	registryMu.Lock()
	if reg.Mode == "unavailable" {
		manifestStreak = 0
		if unavailableStreak == 0 {
			firstUnavailableAtMs = now
		}
		unavailableStreak++
		open := !sinceOk && unavailableStreak >= 2 && now-firstUnavailableAtMs >= config.IG_ACCOUNTS_CACHE_MS
		registryMu.Unlock()
		if open {
			setMeta(appCtx, unavailableSinceKey, itoa(now))
			cls := reg.Reason
			if cls == "" {
				cls = "vault_unreachable"
			}
			errText := reg.Error
			if errText == "" {
				errText = cls
			}
			goNotifyFail("IG accounts unavailable", "Publishing, comments and insights are paused: "+redact(errText))
			goNotifyAgents("Publishing paused",
				reasonText(AgentReasonClass(cls), "")+
					fmt.Sprintf("\nUploads and comments return 503; scheduled reels wait and are failed if more than %d min late.", config.SCHEDULE_MAX_LATE_MIN))
		}
		return
	}
	unavailableStreak = 0
	manifestStreak++
	closeEpisode := sinceOk && manifestStreak >= 2
	registryMu.Unlock()
	if closeEpisode {
		deleteMetaMain(appCtx, unavailableSinceKey)
		goNotifyOk("IG accounts available", "Publishing, comments and insights resumed.")
		goNotifyAgents("Publishing resumed", "Accounts are available again; uploads and scheduled reels proceed.")
	}
	_ = since
}

// migrateNullAccountsOnce: assign pre-multi-account reels to the default
// account, only from a LIVE vault manifest.
func migrateNullAccountsOnce(defaultSlug string) {
	defer func() {
		if r := recover(); r != nil {
			logError("[accounts] NULL-account migration failed (retried on the next read): %v", r)
			goNotifyFail("NULL-account migration failed", fmt.Sprintf("%v", r))
		}
	}()
	if _, ok := getMeta(appCtx, nullMigrationFlag); ok {
		return
	}
	var ids []string
	if err := withTx(appCtx, func(ctx context.Context) error {
		ids = assignNullAccounts(ctx, defaultSlug)
		b, _ := json.Marshal(ids)
		setMeta(ctx, nullMigrationIDsKey, string(b))
		setMeta(ctx, nullMigrationFlag, itoa(nowMs()))
		return nil
	}); err != nil {
		panic(err)
	}
	if len(ids) > 0 {
		logInfo("[accounts] assigned %d account-less reel(s) to %q: %s", len(ids), defaultSlug, joinStrings(ids, ", "))
		goNotifyAgents("Old reels assigned",
			fmt.Sprintf("%d reel(s) from before multi-account now belong to account %s.", len(ids), defaultSlug))
	}
}

// nullMigrationDone: true once the NULL-account migration has run.
func nullMigrationDone() bool {
	_, ok := getMeta(appCtx, nullMigrationFlag)
	return ok
}

// readAndSet: single-flight vault read + install (blocking).
func readAndSet() *Registry {
	registryReadMu.Lock()
	defer registryReadMu.Unlock()
	return setRegistry(readManifestFromVault())
}

// getRegistry: fresh cache → it; cold → one shared inline read; stale →
// serve cached and spawn a revalidation (stale-while-revalidate).
func getRegistry() *Registry {
	registryMu.Lock()
	cached, at := regCached, regCachedAtMs
	registryMu.Unlock()
	if cached != nil && nowMs()-at < config.IG_ACCOUNTS_CACHE_MS {
		return cached
	}
	if cached == nil {
		return readAndSet()
	}
	spawnRevalidation()
	return cached
}

// registrySnapshot: synchronous snapshot (tick and cap math must not block).
func registrySnapshot() *Registry {
	registryMu.Lock()
	defer registryMu.Unlock()
	if regCached == nil {
		return unavailableReg("vault_unreachable", "account registry not read yet", "")
	}
	return regCached
}

// revalidateRegistry: one live read + token work, single-flight.
func revalidateRegistry() *Registry {
	revalidateMu.Lock()
	if revalidateRunning {
		revalidateMu.Unlock()
		return registrySnapshot()
	}
	revalidateRunning = true
	revalidateMu.Unlock()
	defer func() {
		revalidateMu.Lock()
		revalidateRunning = false
		revalidateMu.Unlock()
	}()

	reg := readAndSet()
	if reg.Mode != "manifest" {
		return reg
	}
	live := map[string]bool{}
	for _, a := range reg.Accounts {
		live[a.Slug] = true
	}
	registryMu.Lock()
	for slug := range recoveryPending {
		if !live[slug] {
			delete(recoveryPending, slug)
		}
	}
	pending := copyBoolMap(recoveryPending) // D9: a copy — clearRecoveryPending deletes from the live map
	selfTest := recoverySelfTestPending
	registryMu.Unlock()
	if len(pending) > 0 {
		var only []string
		for s := range pending {
			only = append(only, s)
		}
		initManifestTokenHolders(only, selfTest)
		registryMu.Lock()
		recoverySelfTestPending = false
		registryMu.Unlock()
	}
	loadNewAccountTokens(reg, pending)
	return reg
}

func spawnRevalidation() {
	safeGo("registry revalidation", func() {
		defer func() {
			if r := recover(); r != nil {
				logWarn("[accounts] registry revalidation failed: %v", r)
			}
		}()
		revalidateRegistry()
	})
}

// maybeRefreshRegistry: scheduler-tick hook (fire-and-forget, guarded).
func maybeRefreshRegistry() {
	registryMu.Lock()
	at := regCachedAtMs
	registryMu.Unlock()
	if nowMs()-at < config.IG_ACCOUNTS_CACHE_MS {
		return
	}
	revalidateMu.Lock()
	running := revalidateRunning
	revalidateMu.Unlock()
	if running {
		return
	}
	spawnRevalidation()
}

// ── token-load bookkeeping ─────────────────────────────────────────────────

func markTokenLoaded(slug string) {
	registryMu.Lock()
	defer registryMu.Unlock()
	loadedTokenSlugs[slug] = true
	delete(warnedNoToken, slug)
}

func markTokenLoadAttempted(slug string) {
	registryMu.Lock()
	defer registryMu.Unlock()
	tokenLoadAttempted[slug] = true
}

func tokenLoadWasAttempted(slug string) bool {
	registryMu.Lock()
	defer registryMu.Unlock()
	return tokenLoadAttempted[slug]
}

func copyBoolMap(m map[string]bool) map[string]bool {
	out := make(map[string]bool, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func clearRecoveryPending(slug string) {
	registryMu.Lock()
	defer registryMu.Unlock()
	delete(recoveryPending, slug)
}

// loadNewAccountTokens: vault-read the token for every manifest account not
// adopted yet and adopt it. A MISSING key stays retryable.
func loadNewAccountTokens(reg *Registry, exclude map[string]bool) {
	if reg.Mode != "manifest" {
		return
	}
	for _, entry := range reg.Accounts {
		registryMu.Lock()
		loaded := loadedTokenSlugs[entry.Slug]
		registryMu.Unlock()
		if loaded || exclude[entry.Slug] {
			continue
		}
		act := contextFor(entry)
		if !tryAcquireRefreshGuard(act) {
			continue // a refresh owns this account right now
		}
		func() {
			defer releaseRefreshGuard(act)
			row, err := accountsVault().GetSecret(config.VAULT_FOLDER, entry.TokenKey, config.VAULT_GET_TIMEOUT_MS)
			if err != nil {
				if hasIgToken(act.TokenAccountCtx) {
					markTokenLoadAttempted(entry.Slug)
				}
				registryMu.Lock()
				delete(loadedTokenSlugs, entry.Slug)
				registryMu.Unlock()
				logWarn("[accounts] could not load token for account %q: %s", entry.Slug, redact(err.Error()))
				return
			}
			markTokenLoadAttempted(entry.Slug)
			if row == nil {
				registryMu.Lock()
				warned := warnedNoToken[entry.Slug]
				warnedNoToken[entry.Slug] = true
				registryMu.Unlock()
				if !warned {
					logWarn("[accounts] account %q has no token yet (vault key %s) — it will report disconnected until provisioned", entry.Slug, vaultKeyLabel(entry.TokenKey))
					goNotifyAgents("Account has no token",
						reasonText(ReasonTokenMissing, "")+"\nAccount "+entry.Slug+": uploads to it return 503 until a token is provisioned.")
				}
				return
			}
			markTokenLoaded(entry.Slug)
			applyToken(row.Value, adoptionAnchor(act.TokenAccountCtx, row.Value), true, act.TokenAccountCtx)
			logInfo("[accounts] adopted token for account %q (%s)", entry.Slug, entry.Label)
			if act.Login == LoginInstagram && config.TOKEN_AUTOREFRESH {
				attempt := runRefreshCycle(nowMs(), &act, true)
				logInfo("[accounts] new-account adoption attempt (%s): %s", entry.Slug, attempt.Status)
			}
		}()
	}
}

// ── resolution ─────────────────────────────────────────────────────────────

type ResolvedAccount struct {
	OK     bool
	Ctx    *IgAccountContext
	Status int
	Error  string
	Hint   string
}

// resolveAccount: slug "" → the default. Unknown slug → 400 naming it;
// registry unavailable → 503 (sanitised).
func resolveAccount(slug string) ResolvedAccount {
	reg := getRegistry()
	if reg.Mode == "unavailable" {
		reason := reg.Reason
		if reason == "" {
			reason = "vault_unreachable"
		}
		return ResolvedAccount{OK: false, Status: 503, Error: "Instagram accounts unavailable: " + reasonText(AgentReasonClass(reason), "")}
	}
	if slug == "" {
		for _, a := range reg.Accounts {
			if a.Slug == reg.DefaultSlug {
				ctx := contextFor(a)
				return ResolvedAccount{OK: true, Ctx: &ctx}
			}
		}
	}
	for _, a := range reg.Accounts {
		if a.Slug == slug {
			ctx := contextFor(a)
			return ResolvedAccount{OK: true, Ctx: &ctx}
		}
	}
	var slugs []string
	for _, a := range reg.Accounts {
		slugs = append(slugs, a.Slug)
	}
	return ResolvedAccount{
		OK:     false,
		Status: 400,
		Error:  fmt.Sprintf("Unknown account %q. Configured accounts: %s.", slug, joinStrings(slugs, ", ")),
		Hint:   fmt.Sprintf("Omit ?account= to use the default (%q).", reg.DefaultSlug),
	}
}

// manifestContexts: contexts for every manifest account (tick/boot/status).
func manifestContexts() []IgAccountContext {
	reg := registrySnapshot()
	if reg.Mode != "manifest" {
		return nil
	}
	var out []IgAccountContext
	for _, a := range reg.Accounts {
		out = append(out, contextFor(a))
	}
	return out
}

func contextBySlug(slug string) *IgAccountContext {
	reg := registrySnapshot()
	if reg.Mode != "manifest" {
		return nil
	}
	for _, a := range reg.Accounts {
		if a.Slug == slug {
			ctx := contextFor(a)
			return &ctx
		}
	}
	return nil
}

func defaultContextSync() *IgAccountContext {
	reg := registrySnapshot()
	if reg.Mode != "manifest" {
		return nil
	}
	for _, a := range reg.Accounts {
		if a.Slug == reg.DefaultSlug {
			ctx := contextFor(a)
			return &ctx
		}
	}
	return nil
}

// manifestStatus: health/dashboard surfacing block (never a secret).
func manifestStatus() map[string]any {
	reg := registrySnapshot()
	var slugs []string
	for _, a := range reg.Accounts {
		slugs = append(slugs, a.Slug)
	}
	out := map[string]any{
		"mode":            reg.Mode,
		"source":          reg.Source,
		"accounts":        slugs,
		"default_account": reg.DefaultSlug,
	}
	if reg.Reason != "" {
		out["reason"] = reg.Reason
	}
	if reg.Error != "" {
		out["error"] = reg.Error
	}
	return out
}

func vaultKeyLabel(tokenKey string) string {
	return config.VAULT_FOLDER + "/" + tokenKey
}

// disconnectedBody: the 503 body for an account with no token.
func disconnectedBody(act IgAccountContext) map[string]any {
	return map[string]any{
		"error": fmt.Sprintf("Instagram account %q is not connected", act.Slug),
		"hint": fmt.Sprintf("No token found for account %q (vault key %s). Add the token to the secrets manager — it is picked up within ~%ds (or restart the service).",
			act.Slug, vaultKeyLabel(act.TokenKey), (config.IG_ACCOUNTS_CACHE_MS+999)/1000),
		"account": act.Slug,
	}
}

// initAccountRegistry: boot hook — read once (fail-soft) and load tokens.
func initAccountRegistry() *Registry {
	defer func() {
		if r := recover(); r != nil {
			logError("[accounts] registry boot failed: %v", r)
			setRegistry(unavailableReg("vault_unreachable", fmt.Sprintf("registry boot failed: %v", r), ""))
		}
	}()
	reg := readAndSet()
	if reg.Mode == "manifest" {
		var desc []string
		for _, a := range reg.Accounts {
			d := a.Slug
			if a.IsDefault {
				d += " (default)"
			}
			desc = append(desc, d)
		}
		logInfo("[accounts] manifest: %s (source: %s)", joinStrings(desc, ", "), reg.Source)
		loadNewAccountTokens(reg, nil)
	} else {
		logError("[accounts] accounts UNAVAILABLE at boot — publishing paused: %s", redact(reg.Error))
	}
	return reg
}
