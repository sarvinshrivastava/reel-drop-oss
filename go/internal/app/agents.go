package app

// Agent tokens — per-agent bearer secrets with
// Instagram-account scopes. Storage is reel-drop.db agent_tokens (only the
// SHA-256 of each secret). Auth and scope checks read ONLY the in-memory
// maps; token ops write the DB first, then mutate the live maps.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"sort"
	"sync"
)

const agentImportFlag = "agents_env_import_v1"

var reservedLabels = map[string]bool{"master": true, "admin": true, "none": true}

var newLabelRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

type AgentInfo struct {
	Label      string
	Hash       string
	Scopes     map[string]bool
	CreatedAt  int64
	RotatedAt  *int64
	RevokedAt  *int64
	LastUsedAt *int64
}

var (
	agentsMu         sync.Mutex
	byHash           = map[string]string{}
	byLabel          = map[string]*AgentInfo{}
	loadedOnce       bool
	storeUnavailable bool
	envMemo          *envParse
	invalidEnvPaged  bool
	importDoneMemo   bool
	lastTouched      = map[string]int64{}
)

type envParse struct {
	ok     bool
	tokens map[string]string
	err    string
}

// ── hashing / secrets ──────────────────────────────────────────────────────

func hashToken(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// newSecret: "rdt_" + 32 random bytes, base64url (256-bit).
func newSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return "rdt_" + base64.RawURLEncoding.EncodeToString(b)
}

// normalizeScopes: deduped and sorted.
func normalizeScopes(scopes []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range scopes {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// ── cache ──────────────────────────────────────────────────────────────────

func parseScopes(raw, label string) map[string]bool {
	out := map[string]bool{}
	var v []any
	if err := json.Unmarshal([]byte(raw), &v); err == nil {
		for _, x := range v {
			if s, ok := x.(string); ok {
				out[s] = true
			}
		}
		return out
	}
	logWarn("[agents] token %q has unreadable scopes — treated as none until edited", label)
	return out
}

// loadAgents: rebuild the maps from the DB; swap only on success.
func loadAgents() bool {
	rows, err := listAgentTokenRowsErr(appCtx)
	if err != nil {
		agentsMu.Lock()
		storeUnavailable = true
		agentsMu.Unlock()
		logError("[agents] could not load agent tokens (keeping the last-good set): %s", redact(err.Error()))
		return false
	}
	nextHash := map[string]string{}
	nextLabel := map[string]*AgentInfo{}
	for _, row := range rows {
		info := &AgentInfo{
			Label:      row.Label,
			Hash:       row.TokenHash,
			Scopes:     parseScopes(row.Scopes, row.Label),
			CreatedAt:  row.CreatedAt,
			RotatedAt:  row.RotatedAt,
			RevokedAt:  row.RevokedAt,
			LastUsedAt: row.LastUsedAt,
		}
		nextLabel[row.Label] = info
		if row.RevokedAt == nil {
			nextHash[row.TokenHash] = row.Label
		}
	}
	agentsMu.Lock()
	byHash = nextHash
	byLabel = nextLabel
	loadedOnce = true
	storeUnavailable = false
	agentsMu.Unlock()
	return true
}

func ensureLoaded() {
	agentsMu.Lock()
	need := !loadedOnce && !storeUnavailable
	agentsMu.Unlock()
	if need {
		loadAgents()
	}
}

// agentStoreUnavailable: true while the store has never loaded or its last reload failed.
func agentStoreUnavailable() bool {
	agentsMu.Lock()
	defer agentsMu.Unlock()
	return storeUnavailable || !loadedOnce
}

// retryAgentLoadIfNeeded: tick hook; retry a failed/never-done load.
func retryAgentLoadIfNeeded() {
	if agentStoreUnavailable() {
		loadAgents()
	}
}

func agentByHash(hash string) string {
	agentsMu.Lock()
	defer agentsMu.Unlock()
	return byHash[hash]
}

func agentInfo(label string) *AgentInfo {
	agentsMu.Lock()
	defer agentsMu.Unlock()
	return byLabel[label]
}

// listAgents: in DB order (created_at, label), as the in-memory map's insertion order (R2).
func listAgents() []*AgentInfo {
	agentsMu.Lock()
	defer agentsMu.Unlock()
	out := make([]*AgentInfo, 0, len(byLabel))
	for _, v := range byLabel {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].CreatedAt != out[j].CreatedAt {
			return out[i].CreatedAt < out[j].CreatedAt
		}
		return out[i].Label < out[j].Label
	})
	return out
}

// ── import + env bridge ────────────────────────────────────────────────────

// envAgents: AGENT_TOKENS parsed once per process; invalid → never a throw.
func envAgents() envParse {
	agentsMu.Lock()
	defer agentsMu.Unlock()
	if envMemo != nil {
		return *envMemo
	}
	tokens, err := parseAgentTokens()
	if err != nil {
		envMemo = &envParse{ok: false, err: err.Error()}
	} else {
		envMemo = &envParse{ok: true, tokens: tokens}
	}
	return *envMemo
}

// importDone: the import flag; once seen set it is memoised.
func importDone() bool {
	agentsMu.Lock()
	if importDoneMemo {
		agentsMu.Unlock()
		return true
	}
	agentsMu.Unlock()
	done, _ := importDoneOrUnknown()
	return done
}

// importDoneOrUnknown: (done, known). known is false when the flag can't be
// read (unknown): callers then close the bridge and defer.
func importDoneOrUnknown() (bool, bool) {
	agentsMu.Lock()
	if importDoneMemo {
		agentsMu.Unlock()
		return true, true
	}
	agentsMu.Unlock()
	_, ok, err := getMetaE(appCtx, agentImportFlag)
	if err != nil {
		return false, false
	}
	if ok {
		agentsMu.Lock()
		importDoneMemo = true
		agentsMu.Unlock()
	}
	return ok, true
}

// importNotDone: true only when the flag is known to be unset
// (`importDoneOrUnknown() === false`).
func importNotDone() bool {
	done, known := importDoneOrUnknown()
	return known && !done
}

// envBridgeLabel: pre-import bridge — an env AGENT_TOKENS secret still
// authenticates (as its label) until the one-time import ran.
func envBridgeLabel(presented string) string {
	if !importNotDone() {
		return ""
	}
	env := envAgents()
	if !env.ok {
		return ""
	}
	// Deterministic order (Go map iteration is random).
	labels := make([]string, 0, len(env.tokens))
	for l := range env.tokens {
		labels = append(labels, l)
	}
	sort.Strings(labels)
	for _, label := range labels {
		if agentInfo(label) != nil {
			continue
		}
		if tokenEqual(presented, env.tokens[label]) {
			return label
		}
	}
	return ""
}

// pendingBridgeLabels: env labels still served by the bridge (console "pending").
func pendingBridgeLabels() []string {
	if !importNotDone() {
		return []string{}
	}
	env := envAgents()
	if !env.ok {
		return []string{}
	}
	out := []string{}
	for l := range env.tokens {
		if agentInfo(l) == nil {
			out = append(out, l)
		}
	}
	sort.Strings(out)
	return out
}

// isBridgeAgent: an env-bridge agent right now (pre-import, no DB row)?
func isBridgeAgent(label string) bool {
	if agentInfo(label) != nil {
		return false
	}
	if !importNotDone() {
		return false
	}
	env := envAgents()
	if !env.ok {
		return false
	}
	_, ok := env.tokens[label]
	return ok
}

// importEnvAgentsOnce: one-time import of env AGENT_TOKENS, scoped to slugs.
// Idempotent via AGENT_IMPORT_FLAG. Invalid env: one ops page per process,
// flag left unset.
func importEnvAgentsOnce(slugs []string) {
	if importDone() {
		return
	}
	env := envAgents()
	if !env.ok {
		agentsMu.Lock()
		paged := invalidEnvPaged
		invalidEnvPaged = true
		agentsMu.Unlock()
		if !paged {
			logError("[agents] AGENT_TOKENS import skipped: %s", env.err)
			safeGo("notify agent import failed", func() {
				notifyFail("Agent token import failed", env.err+" Fix or delete REEL_DROP_AGENT_TOKENS in the vault.")
			})
		}
		return
	}
	scopes := normalizeScopes(slugs)
	now := nowMs()
	var imported, skipped, duplicateSecret []string
	ensureLoaded()
	labels := make([]string, 0, len(env.tokens))
	for l := range env.tokens {
		labels = append(labels, l)
	}
	sort.Strings(labels)
	// Snapshot before the transaction: inside it dbMu is held, and agentInfo
	// takes agentsMu (lock order agentsMu → dbMu, plan §2.2).
	existing := map[string]bool{}
	for _, l := range labels {
		existing[l] = agentInfo(l) != nil
	}
	_ = withTx(appCtx, func(ctx context.Context) error {
		for _, label := range labels {
			token := env.tokens[label]
			// An agent token equal to MASTER_TOKEN would resolve as that
			// agent (hash hits come first) — never import it.
			if config.MASTER_TOKEN != "" && token == config.MASTER_TOKEN {
				duplicateSecret = append(duplicateSecret, label)
				continue
			}
			if insertAgentTokenRow(ctx, label, hashToken(token), scopes, now, true) {
				imported = append(imported, label)
			} else if existing[label] {
				skipped = append(skipped, label)
			} else {
				duplicateSecret = append(duplicateSecret, label)
			}
		}
		setMeta(ctx, agentImportFlag, itoa(now))
		return nil
	})
	loadAgents()
	if len(labels) > 0 {
		joinOr := func(xs []string) string {
			if len(xs) == 0 {
				return "(none)"
			}
			return joinStrings(xs, ", ")
		}
		logInfo("[agents] imported env agent tokens: %s; skipped: %s; duplicate secret: %s",
			joinOr(imported), joinOr(skipped), joinOr(duplicateSecret))
		msg := "Imported " + itoa(int64(len(imported))) + ": " + joinOr(imported) + " (scopes: " + joinStrings(scopes, ", ") + ")."
		if len(skipped) > 0 {
			msg += " Skipped (label exists): " + joinStrings(skipped, ", ") + "."
		}
		if len(duplicateSecret) > 0 {
			msg += " NOT imported (its secret is already another token's — create a new token for it): " + joinStrings(duplicateSecret, ", ") + "."
		}
		msg += " Remove REEL_DROP_AGENT_TOKENS from the vault once verified."
		safeGo("notify agent import", func() { notifyOk("Agent tokens imported", msg) })
	}
}

func joinStrings(xs []string, sep string) string {
	out := ""
	for i, x := range xs {
		if i > 0 {
			out += sep
		}
		out += x
	}
	return out
}

// ── token ops (DB first, then the live maps) ───────────────────────────────

func isReservedLabel(label string) bool { return reservedLabels[label] }

// Token ops write the DB and update the live maps under one agentsMu hold
// (X9): both happen in one critical section, so a rotate racing a revoke can
// never leave a superseded or revoked hash authenticating. Lock order
// agentsMu → dbMu (plan §2.2); the DB write is local SQLite only.

// createAgentToken: caller validated label + scopes. Returns the secret, or the
// insert error (UNIQUE label/hash) with the maps untouched (surfaces as a 409).
func createAgentToken(label string, scopes []string) (string, *AgentInfo, error) {
	secret := newSecret()
	hash := hashToken(secret)
	now := nowMs()
	sorted := normalizeScopes(scopes)
	agentsMu.Lock()
	defer agentsMu.Unlock()
	if err := insertAgentTokenRowErr(appCtx, label, hash, sorted, now); err != nil {
		return "", nil, err
	}
	scopeSet := map[string]bool{}
	for _, s := range sorted {
		scopeSet[s] = true
	}
	info := &AgentInfo{Label: label, Hash: hash, Scopes: scopeSet, CreatedAt: now}
	byLabel[label] = info
	byHash[hash] = label
	return secret, info, nil
}

func setAgentScopes(label string, scopes []string) *AgentInfo {
	agentsMu.Lock()
	defer agentsMu.Unlock()
	info := byLabel[label]
	if info == nil || info.RevokedAt != nil {
		return nil
	}
	sorted := normalizeScopes(scopes)
	if !setAgentTokenScopes(appCtx, label, sorted) {
		return nil
	}
	scopeSet := map[string]bool{}
	for _, s := range sorted {
		scopeSet[s] = true
	}
	next := *info
	next.Scopes = scopeSet
	byLabel[label] = &next
	return &next
}

func rotateAgentToken(label string) (string, *AgentInfo) {
	agentsMu.Lock()
	defer agentsMu.Unlock()
	info := byLabel[label]
	if info == nil || info.RevokedAt != nil {
		return "", nil
	}
	secret := newSecret()
	hash := hashToken(secret)
	now := nowMs()
	if !setAgentTokenHash(appCtx, label, hash, now) {
		return "", nil
	}
	next := *info
	next.Hash = hash
	next.RotatedAt = &now
	delete(byHash, info.Hash)
	byHash[hash] = label
	byLabel[label] = &next
	return secret, &next
}

func revokeAgentToken(label string) *AgentInfo {
	agentsMu.Lock()
	defer agentsMu.Unlock()
	info := byLabel[label]
	if info == nil {
		return nil
	}
	if info.RevokedAt != nil {
		return info
	}
	now := nowMs()
	revokeAgentTokenRow(appCtx, label, now)
	next := *info
	next.RevokedAt = &now
	delete(byHash, info.Hash)
	byLabel[label] = &next
	return &next
}

// ── last used ──────────────────────────────────────────────────────────────

const lastUsedEveryMs int64 = 60_000

// touchLastUsed: best-effort, <=1 write/min/label; never fails the request.
func touchLastUsed(label string) {
	now := nowMs()
	agentsMu.Lock()
	prev, ok := lastTouched[label]
	if ok && now-prev < lastUsedEveryMs {
		agentsMu.Unlock()
		return
	}
	lastTouched[label] = now
	agentsMu.Unlock()
	touchAgentTokenRow(appCtx, label, now)
	agentsMu.Lock()
	if info := byLabel[label]; info != nil {
		next := *info
		next.LastUsedAt = &now
		byLabel[label] = &next
	}
	agentsMu.Unlock()
}

// ── scheduler gate ─────────────────────────────────────────────────────────

// uploaderMayPublish: may a scheduled reel by uploader publish on account?
// "defer": the store is unavailable — neither claim nor fail;
// "yes": no uploader, master, retired admin, or a live agent whose STORED
// scopes include account; "no": revoked, unscoped, or no row post-import.
func uploaderMayPublish(uploader *string, account string) string {
	ensureLoaded()
	if agentStoreUnavailable() {
		return "defer"
	}
	if uploader == nil || *uploader == "master" || *uploader == "admin" {
		return "yes"
	}
	if info := agentInfo(*uploader); info != nil {
		if info.RevokedAt == nil && info.Scopes[account] {
			return "yes"
		}
		return "no"
	}
	done, known := importDoneOrUnknown()
	if !known {
		return "defer"
	}
	if done {
		return "no"
	}
	return "yes"
}
