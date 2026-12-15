package app

// Account scopes. Every agent token is granted a set
// of Instagram accounts (manifest slugs); that grant decides what the agent
// sees and does everywhere. `master` (MASTER_TOKEN) sees everything.
// Anything outside scope answers exactly like a missing thing (404, or the
// unknown-slug 400), so ids and slugs cannot be probed.

import "sort"

func isMaster(agent string) bool { return agent == "master" }

// liveManifestSlugs: the live manifest's slugs, or nil while unavailable.
func liveManifestSlugs() map[string]bool {
	reg := registrySnapshot()
	if reg.Mode != "manifest" {
		return nil
	}
	out := map[string]bool{}
	for _, a := range reg.Accounts {
		out[a.Slug] = true
	}
	return out
}

func sortedSet(s map[string]bool) []string {
	out := make([]string, 0, len(s))
	for k := range s {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// unknownAccountError: lists only the agent's own accounts.
func unknownAccountError(slug string, mine []string) string {
	mineStr := joinStrings(mine, ", ")
	if mineStr == "" {
		mineStr = "(none)"
	}
	return "Unknown account \"" + slug + "\". Your accounts: " + mineStr + "."
}

// liveScopes: stored scopes ∩ the live manifest. While accounts are
// unavailable the stored scopes stand. A pre-import env-bridge agent gets
// every live account.
func liveScopes(agent string) map[string]bool {
	live := liveManifestSlugs()
	if isBridgeAgent(agent) {
		if live == nil {
			return map[string]bool{}
		}
		return live
	}
	info := agentInfo(agent)
	if info == nil || info.RevokedAt != nil {
		return map[string]bool{}
	}
	out := map[string]bool{}
	if live == nil {
		for s := range info.Scopes {
			out[s] = true
		}
		return out
	}
	for s := range info.Scopes {
		if live[s] {
			out[s] = true
		}
	}
	return out
}

func inScope(agent, slug string) bool {
	if isMaster(agent) {
		return true
	}
	return slug != "" && liveScopes(agent)[slug]
}

func canSeeReel(agent string, account string) bool {
	return inScope(agent, account)
}

func canChangeReel(agent, account, uploader string) bool {
	return isMaster(agent) || (canSeeReel(agent, account) && uploader == agent)
}

// resolveAccountFor: the account an agent acts on. Master: resolveAccount.
// An agent: a named slug must be in scope; no slug → its only account.
func resolveAccountFor(agent, slug string) ResolvedAccount {
	if isMaster(agent) {
		return resolveAccount(slug)
	}
	if registrySnapshot().Mode == "unavailable" {
		return resolveAccount(slug) // the existing 503
	}
	mine := sortedSet(liveScopes(agent))
	if slug != "" {
		found := false
		for _, m := range mine {
			if m == slug {
				found = true
				break
			}
		}
		if !found {
			return ResolvedAccount{OK: false, Status: 400, Error: unknownAccountError(slug, mine)}
		}
		return resolveAccount(slug)
	}
	if len(mine) == 1 {
		return resolveAccount(mine[0])
	}
	if len(mine) == 0 {
		return ResolvedAccount{OK: false, Status: 400, Error: "No Instagram accounts are assigned to this token."}
	}
	return ResolvedAccount{OK: false, Status: 400, Error: "Pass account (one of: " + joinStrings(mine, ", ") + ")."}
}
