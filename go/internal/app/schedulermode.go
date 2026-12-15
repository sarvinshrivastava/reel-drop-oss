package app

// Scheduler mode: which schedulers
// external scheduler drives (SCHEDULERS_EXTERNAL) and which PLR callback
// tokens are usable.

import "strings"

var schedulerNames = []string{"publish", "refresh", "insights", "storage"}

const minPlrTokenChars = 32

// parseExternal: "publish, insights" → (names, invalid). "all" = every name.
func parseExternal(raw string) (names map[string]bool, invalid []string) {
	names = map[string]bool{}
	for _, item := range strings.Split(raw, ",") {
		n := strings.ToLower(strings.TrimSpace(item))
		if n == "" {
			continue
		}
		if n == "all" {
			for _, s := range schedulerNames {
				names[s] = true
			}
			continue
		}
		ok := false
		for _, s := range schedulerNames {
			if s == n {
				ok = true
				break
			}
		}
		if ok {
			names[n] = true
		} else {
			invalid = append(invalid, strings.TrimSpace(item))
		}
	}
	return names, invalid
}

// usableToken: a token is usable when it is >= 32 chars; else counts as "".
func usableToken(raw string) string {
	if len(raw) >= minPlrTokenChars {
		return raw
	}
	return ""
}

// plrTokens: main = usableToken(main); next = usableToken(next), "" when equal.
func plrTokens() (main, next string) {
	main = usableToken(config.PLR_CALLBACK_TOKEN)
	next = usableToken(config.PLR_CALLBACK_TOKEN_NEXT)
	if next == main {
		next = ""
	}
	return main, next
}

func plrConfigProblems() []string {
	var problems []string
	requested, _ := parseExternal(config.SCHEDULERS_EXTERNAL)
	main := config.PLR_CALLBACK_TOKEN
	next := config.PLR_CALLBACK_TOKEN_NEXT
	if main != "" && usableToken(main) == "" {
		problems = append(problems, "PLR_CALLBACK_TOKEN is shorter than 32 chars — treated as unset.")
	}
	if len(requested) > 0 && usableToken(main) == "" {
		names := make([]string, 0, len(requested))
		for _, s := range schedulerNames {
			if requested[s] {
				names = append(names, s)
			}
		}
		problems = append(problems, "PLR token missing: SCHEDULERS_EXTERNAL asks for "+strings.Join(names, ", ")+
			" but PLR_CALLBACK_TOKEN is not usable — those schedulers run in-process.")
	}
	if next != "" && usableToken(next) == "" {
		problems = append(problems, "PLR_CALLBACK_TOKEN_NEXT is shorter than 32 chars — ignored.")
	} else if next != "" && next == main {
		problems = append(problems, "PLR_CALLBACK_TOKEN_NEXT equals PLR_CALLBACK_TOKEN — ignored (delete the stale _NEXT vault key).")
	}
	return problems
}

// isExternal: false for every name while the main token is "" (missing or
// short — the in-process timers keep running).
func isExternal(name string) bool {
	m, _ := plrTokens()
	if m == "" {
		return false
	}
	names, _ := parseExternal(config.SCHEDULERS_EXTERNAL)
	return names[name]
}

func externalRequested() map[string]bool {
	names, _ := parseExternal(config.SCHEDULERS_EXTERNAL)
	return names
}
