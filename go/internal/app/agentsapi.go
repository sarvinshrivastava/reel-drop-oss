package app

// Master-only agent-token API (the console's
// backend). Every op is audited to the ops ntfy (label + action; never a
// secret).

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
)

type APIResult struct {
	Status int
	Body   map[string]any
}

func apiFail(status int, errText string) APIResult {
	return APIResult{Status: status, Body: map[string]any{"error": errText}}
}

func agentRow(info *AgentInfo, live map[string]bool) map[string]any {
	scopes := sortedSet(info.Scopes)
	var missing []string
	if live != nil {
		for _, s := range scopes {
			if !live[s] {
				missing = append(missing, s)
			}
		}
	} else {
		missing = []string{}
	}
	if scopes == nil {
		scopes = []string{}
	}
	return map[string]any{
		"label":          info.Label,
		"scopes":         scopes,
		"scopes_missing": nonNil(missing),
		"created_at":     info.CreatedAt,
		"rotated_at":     info.RotatedAt,
		"revoked_at":     info.RevokedAt,
		"last_used_at":   info.LastUsedAt,
	}
}

func auditToken(action, label, detail string) {
	if detail != "" {
		logInfo("[agents] token %s: %s (%s)", action, label, detail)
		safeGo("notify agent token", func() { notifyOk("Agent token "+action, label+": "+detail) })
	} else {
		logInfo("[agents] token %s: %s", action, label)
		safeGo("notify agent token", func() { notifyOk("Agent token "+action, label) })
	}
}

// tryCreateAgentToken: a racing create hits the UNIQUE label; surface it as
// an error instead of a panic.
func tryCreateAgentToken(label string, scopes []string) (string, *AgentInfo, error) {
	return createAgentToken(label, scopes)
}

func scopesDetail(scopes []string) string {
	s := joinStrings(scopes, ", ")
	if s == "" {
		s = "(none)"
	}
	return "scopes " + s
}

var uniqueConstraintRe = regexp.MustCompile(`(?i)UNIQUE|constraint`)

// parseScopes: a `scopes` body field → deduped slug list, or an error result.
func parseScopesBody(raw any) ([]string, *APIResult) {
	arr, ok := raw.([]any)
	if !ok {
		r := apiFail(400, "scopes must be an array of account slugs.")
		return nil, &r
	}
	var strs []string
	for _, v := range arr {
		s, ok := v.(string)
		if !ok {
			r := apiFail(400, "scopes must be an array of account slugs.")
			return nil, &r
		}
		strs = append(strs, s)
	}
	return normalizeScopes(strs), nil
}

func rejectUnknown(slugs []string, live map[string]bool) *APIResult {
	var unknown []string
	for _, s := range slugs {
		if !live[s] {
			unknown = append(unknown, s)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	r := apiFail(400, "Unknown account(s): "+joinStrings(unknown, ", ")+".")
	return &r
}

func listAgentsAPI() APIResult {
	live := liveManifestSlugs()
	reg := registrySnapshot()
	var rows []any
	for _, a := range listAgents() {
		rows = append(rows, agentRow(a, live))
	}
	if rows == nil {
		rows = []any{}
	}
	var accounts []any
	if reg.Mode == "manifest" {
		for _, a := range reg.Accounts {
			accounts = append(accounts, map[string]any{"slug": a.Slug, "label": a.Label})
		}
	}
	if accounts == nil {
		accounts = []any{}
	}
	return APIResult{Status: 200, Body: map[string]any{
		"agents":             rows,
		"pending_import":     pendingBridgeLabels(),
		"accounts":           accounts,
		"accounts_available": reg.Mode == "manifest",
		"store_available":    !agentStoreUnavailable(),
	}}
}

func createAgentAPI(body map[string]any) APIResult {
	if agentStoreUnavailable() {
		return apiFail(503, "agent token store unavailable — retry shortly.")
	}
	label, _ := body["label"].(string)
	label = strings.TrimSpace(label)
	if !newLabelRe.MatchString(label) {
		return apiFail(400, "label must be 1–64 chars: lowercase letters, digits, '-' or '_' (starting with a letter or digit).")
	}
	if isReservedLabel(label) {
		return apiFail(400, fmt.Sprintf("label %q is reserved.", label))
	}
	if agentInfo(label) != nil {
		return apiFail(409, fmt.Sprintf("label %q already exists (labels are never reused, even after revoke).", label))
	}
	if isBridgeAgent(label) {
		return apiFail(409, fmt.Sprintf("label %q is a not-yet-imported env agent — it is imported automatically.", label))
	}
	if uploaderLabelInUse(appCtx, label) {
		return apiFail(409, fmt.Sprintf("label %q already attributes existing reels — pick another.", label))
	}
	scopes, errRes := parseScopesBody(body["scopes"])
	if errRes != nil {
		return *errRes
	}
	live := liveManifestSlugs()
	if live == nil {
		return apiFail(503, "Instagram accounts are unavailable — scopes can't be validated. Retry after recovery.")
	}
	if r := rejectUnknown(scopes, live); r != nil {
		return *r
	}
	secret, info, createErr := tryCreateAgentToken(label, scopes)
	if createErr != nil {
		if uniqueConstraintRe.MatchString(createErr.Error()) {
			return apiFail(409, fmt.Sprintf("label %q already exists.", label))
		}
		panic(createErr)
	}
	auditToken("created", label, scopesDetail(scopes))
	out := agentRow(info, live)
	out["token"] = secret
	return APIResult{Status: 201, Body: out}
}

func setScopesAPI(label string, body map[string]any) APIResult {
	info := agentInfo(label)
	if info == nil {
		return apiFail(404, "Not found")
	}
	if info.RevokedAt != nil {
		return apiFail(409, fmt.Sprintf("token %q is revoked.", label))
	}
	scopes, errRes := parseScopesBody(body["scopes"])
	if errRes != nil {
		return *errRes
	}
	// New slugs must be live; stored slugs may stay even if they left the manifest.
	var added []string
	for _, s := range scopes {
		if !info.Scopes[s] {
			added = append(added, s)
		}
	}
	if len(added) > 0 {
		live := liveManifestSlugs()
		if live == nil {
			return apiFail(503, "Instagram accounts are unavailable — new accounts can't be validated. Removing accounts still works.")
		}
		if r := rejectUnknown(added, live); r != nil {
			return *r
		}
	}
	next := setAgentScopes(label, scopes)
	if next == nil {
		return apiFail(409, fmt.Sprintf("token %q is revoked.", label))
	}
	auditToken("scopes edited", label, scopesDetail(scopes))
	return APIResult{Status: 200, Body: agentRow(next, liveManifestSlugs())}
}

func rotateAgentAPI(label string) APIResult {
	info := agentInfo(label)
	if info == nil {
		return apiFail(404, "Not found")
	}
	if info.RevokedAt != nil {
		return apiFail(409, fmt.Sprintf("token %q is revoked.", label))
	}
	secret, rotated := rotateAgentToken(label)
	if rotated == nil {
		return apiFail(409, fmt.Sprintf("token %q is revoked.", label))
	}
	auditToken("rotated", label, "")
	out := agentRow(rotated, liveManifestSlugs())
	out["token"] = secret
	return APIResult{Status: 200, Body: out}
}

func revokeAgentAPI(label string) APIResult {
	before := agentInfo(label)
	if before == nil {
		return apiFail(404, "Not found")
	}
	info := revokeAgentToken(label)
	if before.RevokedAt == nil {
		auditToken("revoked", label, "")
	}
	return APIResult{Status: 200, Body: agentRow(info, liveManifestSlugs())}
}

func promptAgentAPI(label string) APIResult {
	info := agentInfo(label)
	if info == nil {
		return apiFail(404, "Not found")
	}
	if info.RevokedAt != nil {
		return apiFail(409, fmt.Sprintf("token %q is revoked.", label))
	}
	reg := registrySnapshot()
	labels := map[string]string{}
	if reg.Mode == "manifest" {
		for _, a := range reg.Accounts {
			labels[a.Slug] = a.Label
		}
	}
	var accounts []promptAccount
	for _, slug := range sortedSet(info.Scopes) {
		l, ok := labels[slug]
		if !ok {
			if reg.Mode == "manifest" {
				continue // not in the live manifest
			}
			l = slug
		}
		accounts = append(accounts, promptAccount{Slug: slug, Label: l})
	}
	return APIResult{Status: 200, Body: map[string]any{
		"label":             label,
		"prompt":            buildAgentPrompt(label, accounts),
		"token_placeholder": tokenPlaceholder,
	}}
}
