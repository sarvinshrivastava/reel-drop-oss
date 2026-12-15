package app

// Insights HTTP API, mounted under
// /api/insights/*. Auth is reel-drop's: every route is token-gated; POST
// /api/insights/sweeps/now is master/admin only.

import (
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strconv"
)

// tokenSourceBlock: where the tokens come from now (never a direct vault read).
func igTokenSourceBlock() map[string]any {
	src := "absent"
	if snap := registrySnapshot(); snap != nil {
		src = snap.Source
	}
	return map[string]any{"source": src}
}

var (
	igMediaPathRe         = regexp.MustCompile(`^/api/media/(\d+)$`)
	igSeriesPathRe        = regexp.MustCompile(`^/api/series/(\d+)$`)
	igAccountSeriesPathRe = regexp.MustCompile(`^/api/account/(\d+)/series$`)
)

// handleInsightsAPI: paths arrive rewritten to the original /api/... shape.
func handleInsightsAPI(w http.ResponseWriter, r *http.Request, path, agent string) {
	master := isMaster(agent)
	mine := map[string]bool(nil)
	if !master {
		mine = liveScopes(agent)
	}
	visible := func(a *IgAccount) bool {
		if a == nil {
			return false
		}
		if master {
			return true
		}
		return a.IsActive == 1 && a.Slug != nil && mine[*a.Slug]
	}
	scopedIDs := func() []int64 {
		if master {
			return nil
		}
		var ids []int64
		for _, a := range igListActiveAccounts() {
			a := a
			if visible(&a) {
				ids = append(ids, a.ID)
			}
		}
		return ids
	}
	mediaVisible := func(m *IgMedia) bool {
		if m == nil {
			return false
		}
		return visible(igGetAccount(m.AccountID))
	}

	// Ops views (sweep notes carry raw errors; totals span every account).
	if (path == "/api/stats" || path == "/api/sweeps") && !master {
		jsonResponse(w, 403, map[string]any{"error": "This endpoint needs the master token."})
		return
	}

	if path == "/api/accounts" && r.Method == http.MethodGet {
		now := nowMs()
		var accounts []map[string]any
		for _, a := range igListActiveAccounts() {
			a := a
			if !visible(&a) {
				continue
			}
			last := igLastSweepSummary(a.ID)
			if !master && last != nil {
				delete(last, "note")
			}
			entry := map[string]any{
				"id":          a.ID,
				"label":       a.Label,
				"slug":        a.Slug,
				"ig_user_id":  a.IgUserID,
				"username":    a.Username,
				"is_active":   a.IsActive == 1,
				"created_at":  a.CreatedAt,
				"media_count": igCountMediaForAccount(a.ID),
				"last_sweep":  last,
			}
			if master {
				entry["token_source"] = a.TokenSource
			}
			state := igAccountRuntimeState(a.ID, now)
			entry["sweep_state"] = state.SweepState
			entry["scope_state"] = state.ScopeState
			entry["backoff_until_ms"] = state.BackoffUntilMs
			entry["boot_probe_at_ms"] = state.BootProbeAtMs
			accounts = append(accounts, entry)
		}
		if accounts == nil {
			accounts = []map[string]any{}
		}
		body := map[string]any{"accounts": accounts}
		if master {
			body["vault"] = igTokenSourceBlock()
			body["manifest"] = manifestStatus()
		}
		jsonResponse(w, 200, body)
		return
	}

	if path == "/api/media" && r.Method == http.MethodGet {
		filter, ok := igAccountFilter(w, r)
		if !ok {
			return
		}
		if !master && filter != nil && !visible(igGetAccount(*filter)) {
			jsonResponse(w, 404, map[string]any{"error": "Account not found"})
			return
		}
		limit := igIntParam(r, "limit", 50, 1, 200)
		offset := igIntParam(r, "offset", 0, 0, 1<<53)
		var accountIDs []int64
		if filter == nil {
			accountIDs = scopedIDs()
		}
		media := igListMedia(filter, accountIDs, limit, offset)
		var ids []int64
		for _, m := range media {
			ids = append(ids, m.ID)
		}
		recent := igRecentViewsFor(ids)
		out := []map[string]any{}
		for _, m := range media {
			// latest: the metrics plus captured_at, or null.
			var latest any
			if m.Latest != nil && m.LatestAt != nil {
				lm := make(map[string]any, len(igMetricColumns)+1)
				for _, c := range igMetricColumns {
					lm[c] = (*m.Latest)[c]
				}
				lm["captured_at"] = *m.LatestAt
				latest = lm
			}
			out = append(out, map[string]any{
				"id":                 m.ID,
				"account_id":         m.AccountID,
				"edge_media_id":      m.EdgeMediaID,
				"permalink":          m.Permalink,
				"media_product_type": m.MediaProductType,
				"media_type":         m.MediaType,
				"timestamp":          m.Timestamp,
				"caption":            m.Caption,
				"first_seen_at":      m.FirstSeenAt,
				"last_polled_at":     m.LastPolledAt,
				"latest":             latest,
				"recent_views":       nonNil(recent[m.ID]),
			})
		}
		jsonResponse(w, 200, map[string]any{"media": out})
		return
	}

	if mm := igMediaPathRe.FindStringSubmatch(path); mm != nil && r.Method == http.MethodGet {
		id, _ := strconv.ParseInt(mm[1], 10, 64)
		media := igGetMedia(id)
		if media == nil || !mediaVisible(media) {
			jsonResponse(w, 404, map[string]any{"error": "Media not found"})
			return
		}
		jsonResponse(w, 200, map[string]any{"media": media, "snapshots": nonNil(igListSnapshots(media.ID))})
		return
	}

	if sm := igSeriesPathRe.FindStringSubmatch(path); sm != nil && r.Method == http.MethodGet {
		id, _ := strconv.ParseInt(sm[1], 10, 64)
		media := igGetMedia(id)
		if media == nil || !mediaVisible(media) {
			jsonResponse(w, 404, map[string]any{"error": "Media not found"})
			return
		}
		metric := r.URL.Query().Get("metric")
		if metric == "" {
			jsonResponse(w, 400, map[string]any{"error": "metric is required", "allowed": igMetricColumns})
			return
		}
		valid := false
		for _, c := range igMetricColumns {
			if c == metric {
				valid = true
				break
			}
		}
		if !valid {
			jsonResponse(w, 400, map[string]any{"error": fmt.Sprintf("unknown metric '%s'", metric), "allowed": igMetricColumns})
			return
		}
		jsonResponse(w, 200, map[string]any{"media_id": media.ID, "metric": metric, "series": nonNil(igSeriesForMetric(media.ID, metric))})
		return
	}

	if am := igAccountSeriesPathRe.FindStringSubmatch(path); am != nil && r.Method == http.MethodGet {
		id, _ := strconv.ParseInt(am[1], 10, 64)
		account := igGetAccount(id)
		if account == nil || !visible(account) {
			jsonResponse(w, 404, map[string]any{"error": "Account not found"})
			return
		}
		limit := igIntParam(r, "limit", 90, 1, 500)
		jsonResponse(w, 200, map[string]any{"account_id": account.ID, "series": nonNil(igListAccountSeries(account.ID, limit))})
		return
	}

	if path == "/api/stats" && r.Method == http.MethodGet {
		now := nowMs()
		accounts := igListActiveAccounts()
		var ids []int64
		var perAccount []map[string]any
		for _, a := range accounts {
			ids = append(ids, a.ID)
			perAccount = append(perAccount, map[string]any{
				"account_id": a.ID, "label": a.Label, "latest_series": igLatestAccountSeries(a.ID),
			})
		}
		if perAccount == nil {
			perAccount = []map[string]any{}
		}
		jsonResponse(w, 200, map[string]any{
			"service":              config.SERVICE_NAME,
			"now":                  now,
			"poll_interval_ms":     config.POLL_INTERVAL_MS,
			"sweeps_24h":           igCountSweepsSince(now - 86_400_000),
			"snapshots_total":      igCountSnapshots(),
			"media_total":          igCountMedia(),
			"accounts_total":       len(accounts),
			"account_series_total": igCountAccountSeries(ids),
			"vault":                igTokenSourceBlock(),
			"manifest":             manifestStatus(),
			"sweep_last_ok_ms":     igNumMeta(igMetaSweepLastOk()),
			"per_account":          perAccount,
		})
		return
	}

	if path == "/api/sweeps" && r.Method == http.MethodGet {
		limit := igIntParam(r, "limit", 50, 1, 500)
		filter, ok := igAccountFilter(w, r)
		if !ok {
			return
		}
		jsonResponse(w, 200, map[string]any{"sweeps": nonNil(igListSweeps(limit, filter))})
		return
	}

	if path == "/api/sweeps/now" && r.Method == http.MethodPost {
		if !isMaster(agent) {
			jsonResponse(w, 403, map[string]any{"error": "Only the master token may trigger a sweep."})
			return
		}
		var accountID *int64
		if raw, present := igQueryParam(r.URL, "account_id"); present {
			// Present (even empty) → Number(raw) must be a positive integer.
			f := igJSNumber(raw)
			if !igIsInteger(f) || f <= 0 {
				jsonResponse(w, 400, map[string]any{"error": "account_id must be a positive integer"})
				return
			}
			id := int64(f)
			account := igGetAccount(id)
			if account == nil {
				jsonResponse(w, 404, map[string]any{"error": "Account not found"})
				return
			}
			if account.Slug == nil || contextBySlug(*account.Slug) == nil {
				jsonResponse(w, 409, map[string]any{"error": "account not in current manifest"})
				return
			}
			accountID = &id
		}
		if igIsSweepBusy() {
			jsonResponse(w, 409, map[string]any{"busy": true})
			return
		}
		// Fire-and-forget: the route answers immediately.
		safeGo("manual sweep", func() { igTriggerSweep(accountID, true) })
		jsonResponse(w, 202, map[string]any{"started": true, "account_id": accountID})
		return
	}

	jsonResponse(w, 404, map[string]any{"error": "Not found"})
}

// igIntParam: Number(param ?? dflt),
// truncated and clamped to [min, max]; non-finite → dflt. A present but empty
// param is Number("") = 0, clamped to min (R13).
func igIntParam(r *http.Request, name string, dflt, minV, maxV int) int {
	raw, ok := igQueryParam(r.URL, name)
	if !ok {
		return dflt
	}
	f := igJSNumber(raw)
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return dflt
	}
	t := math.Trunc(f)
	if t < float64(minV) {
		return minV
	}
	if t > float64(maxV) {
		return maxV
	}
	return int(t)
}

// igAccountFilter: optional ?account_id= filter: absent → nil (no filter);
// not an integer → 400; ≤ 0 → no filter.
func igAccountFilter(w http.ResponseWriter, r *http.Request) (*int64, bool) {
	raw, ok := igQueryParam(r.URL, "account_id")
	if !ok {
		return nil, true
	}
	f := igJSNumber(raw) // Number(raw) + Number.isInteger semantics
	if !igIsInteger(f) {
		jsonResponse(w, 400, map[string]any{"error": "account_id must be an integer"})
		return nil, false
	}
	if f <= 0 {
		return nil, true
	}
	id := int64(f)
	return &id, true
}

// igLastSweepSummary: the account's most recent sweep, projected.
func igLastSweepSummary(accountID int64) map[string]any {
	last := igLastSweepFor(accountID)
	if last == nil {
		return nil
	}
	return map[string]any{
		"id":                 last.ID,
		"status":             last.Status,
		"started_at":         last.StartedAt,
		"finished_at":        last.FinishedAt,
		"http_calls":         last.HTTPCalls,
		"media_seen":         last.MediaSeen,
		"snapshots_appended": last.SnapshotsAppended,
		"note":               last.Note,
	}
}

// insightsHealth: GET /healthz/insights (uptime watchdog for the poller).
func insightsHealth() (status int, body map[string]any) {
	state := insightsState()
	// The read is wrapped in a recover: an unusable insights
	// DB answers 503 {stalled:true}, never a dropped connection (R7).
	defer func() {
		if r := recover(); r != nil {
			logWarn("[insights] /healthz/insights read failed: %s", redact(fmt.Sprint(r)))
			status, body = 503, map[string]any{"insights": string(state), "stalled": true}
		}
	}()
	if state != "on" {
		body := map[string]any{"insights": string(state)}
		if r := insightsReason(); r != "" {
			body["reason"] = r
		}
		return 503, body
	}
	health := igSchedHealth(nowMs())
	if health.State == "stalled" {
		return 503, map[string]any{"insights": string(state), "stalled": true,
			"state": health.State, "sweep_last_ok_ms": health.SweepLastOkMs, "backoff_until_ms": health.BackoffUntilMs}
	}
	return 200, map[string]any{"insights": string(state),
		"state": health.State, "sweep_last_ok_ms": health.SweepLastOkMs, "backoff_until_ms": health.BackoffUntilMs}
}
