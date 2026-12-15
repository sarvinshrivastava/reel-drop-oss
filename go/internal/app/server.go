package app

// The HTTP surface.

import (
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed public
var publicFS embed.FS

func apiJSON(w http.ResponseWriter, status int, body any, extraHeaders ...map[string]string) {
	jsonResponse(w, status, body, extraHeaders...)
}

func masterOnly(w http.ResponseWriter) {
	apiJSON(w, 403, map[string]any{"error": "This endpoint needs the master token."})
}

func notOwn(w http.ResponseWriter) {
	apiJSON(w, 403, map[string]any{"error": "Only the uploader or the master token can change this reel."})
}

func commentResponse(w http.ResponseWriter, r CommentResult) {
	apiJSON(w, r.Status, r.Body)
}

// ── auth ──────────────────────────────────────────────────────────────────

// authenticate: bearer → agent label, or writes the failure response.
func authenticate(w http.ResponseWriter, r *http.Request, peer *string) (string, bool) {
	ip := clientIP(r, "unknown", peer)
	header := r.Header.Get("Authorization")
	token := ""
	if strings.HasPrefix(header, "Bearer ") {
		token = strings.TrimSpace(strings.TrimPrefix(header, "Bearer "))
	}
	resolved := resolveAgent(token, ip)
	if resolved.Agent != "" {
		return resolved.Agent, true
	}
	if resolved.Rejected {
		logWarn("[auth] rejected request from %s to %s", ip, r.URL.EscapedPath())
		apiJSON(w, 401, map[string]any{"error": "Unauthorized"})
		return "", false
	}
	if resolved.Limited {
		apiJSON(w, 429, map[string]any{"error": "Too many failed attempts. Try again shortly."})
		return "", false
	}
	apiJSON(w, 503, map[string]any{"error": "auth store unavailable — retry shortly"})
	return "", false
}

// requireAccountToken: per-account disconnected gate (503 naming it + its
// vault key). Nil = the account has a token.
func requireAccountToken(w http.ResponseWriter, act IgAccountContext) bool {
	if hasIgToken(act.TokenAccountCtx) {
		return false
	}
	apiJSON(w, 503, disconnectedBody(act))
	return true
}

const maxCaptionChars = 2200 // Meta's limit

// publish_at must be at least this far in the future (clock skew, transport).
const scheduleSoonToleranceMs = 30_000

// parsePublishAt: the 400/422 rule for publish_at (create + reschedule).
// Returns value, or writes the response and returns ok=false.
func parsePublishAt(w http.ResponseWriter, raw string, horizonMs int64, isVideoURL bool, futureError string) (int64, bool) {
	v, errKind := parseInstant(raw)
	if errKind == "unparseable" {
		apiJSON(w, 400, map[string]any{"error": "publish_at is not a parseable date. Use ISO 8601 with a timezone offset, or epoch MILLISECONDS (13–15 digits — a 10-digit epoch-seconds value will not parse)."})
		return 0, false
	}
	if errKind == "no_offset" {
		apiJSON(w, 422, map[string]any{"error": "publish_at must include a timezone offset (e.g. \"2026-09-26T18:30:00Z\" or \"2026-09-26T18:30:00+05:30\"). Offset-less timestamps are ambiguous across servers and browsers."})
		return 0, false
	}
	if v <= nowMs()+scheduleSoonToleranceMs {
		apiJSON(w, 422, map[string]any{"error": futureError})
		return 0, false
	}
	if v > nowMs()+horizonMs {
		msg := fmt.Sprintf("publish_at is beyond the scheduling horizon of %d hours.", horizonMs/3_600_000)
		if isVideoURL && horizonMs < scheduleHorizonMs() {
			msg += " video_url reels are capped tighter because presigned/remote URLs rot — POST the file directly to schedule further ahead."
		}
		apiJSON(w, 422, map[string]any{"error": msg})
		return 0, false
	}
	return v, true
}

// maxSafeMs: Number.MAX_SAFE_INTEGER. Larger offsets cannot round-trip as an
// int64 millisecond value; they are refused instead of overflowing (X22).
const maxSafeMs = 9_007_199_254_740_991

// coverChoice: the parsed cover. thumbRaw is the offset exactly as received
// (a JS number, possibly fractional), used for the idempotency fingerprint;
// thumbMs is what the DB stores.
type coverChoice struct {
	thumbMs  *int64
	thumbRaw *float64
	coverURL *string
}

// parseCoverChoice: exactly one of cover_at, thumb_offset_ms, cover_url.
// ok=false means a response was written.
func parseCoverChoice(w http.ResponseWriter, coverAt, thumbOffsetMsRaw, coverURL string) (coverChoice, bool) {
	var given []string
	if isPresent(coverAt) {
		given = append(given, "cover_at")
	}
	if isPresent(thumbOffsetMsRaw) {
		given = append(given, "thumb_offset_ms")
	}
	if isPresent(coverURL) {
		given = append(given, "cover_url")
	}
	if len(given) > 1 {
		apiJSON(w, 400, map[string]any{"error": fmt.Sprintf("Pass only one of cover_at, thumb_offset_ms, cover_url (got %s). Meta ignores the frame offset when cover_url is set.", strings.Join(given, " + "))})
		return coverChoice{}, false
	}
	if isPresent(coverAt) {
		ms := parseCoverAt(coverAt)
		if ms == nil {
			apiJSON(w, 422, map[string]any{"error": "cover_at must be seconds (e.g. 12.5) or a timecode MM:SS(.mmm) / HH:MM:SS(.mmm)."})
			return coverChoice{}, false
		}
		raw := float64(*ms)
		return coverChoice{thumbMs: ms, thumbRaw: &raw}, true
	}
	if isPresent(thumbOffsetMsRaw) {
		// Number(String(v).trim()), finite and >= 0 (X22: NaN/Inf refused
		// before any integer conversion; beyond 2^53 refused, never overflowed).
		ms, ok := jsNumber(thumbOffsetMsRaw)
		if !ok || math.IsInf(ms, 0) || ms < 0 || ms > maxSafeMs {
			apiJSON(w, 422, map[string]any{"error": "thumb_offset_ms must be a non-negative number of milliseconds."})
			return coverChoice{}, false
		}
		v := int64(ms)
		return coverChoice{thumbMs: &v, thumbRaw: &ms}, true
	}
	if isPresent(coverURL) {
		parsed, ok := parsePublicURL(w, strings.TrimSpace(coverURL), "cover_url")
		if !ok {
			return coverChoice{}, false
		}
		return coverChoice{coverURL: &parsed}, true
	}
	return coverChoice{}, true
}

// parsePublicURL: a URL Meta's servers fetch: http(s) only.
func parsePublicURL(w http.ResponseWriter, raw, field string) (string, bool) {
	u, ok := parseWebURL(raw)
	if !ok {
		apiJSON(w, 400, map[string]any{"error": field + " is not a valid URL."})
		return "", false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		apiJSON(w, 400, map[string]any{"error": field + " must be http(s) and publicly reachable by Meta's servers."})
		return "", false
	}
	return u.String(), true
}

// ── static dashboard shells ───────────────────────────────────────────────

var staticSecurityHeaders = map[string]string{
	"content-security-policy": "default-src 'self'; img-src 'self' data:; object-src 'none'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'",
	"x-frame-options":         "DENY",
	"x-content-type-options":  "nosniff",
	"referrer-policy":         "no-referrer",
}

func serveStatic(w http.ResponseWriter, p string) {
	rel := p
	if rel == "/" || rel == "" {
		rel = "index.html"
	} else {
		rel = strings.TrimLeft(rel, "/")
	}
	if strings.Contains(rel, "..") {
		http.Error(w, "Not found", 404)
		return
	}
	data, err := fs.ReadFile(publicFS, "public/"+rel)
	if err != nil {
		http.Error(w, "Not found", 404)
		return
	}
	for k, v := range staticSecurityHeaders {
		w.Header().Set(k, v)
	}
	switch {
	case strings.HasSuffix(rel, ".html"):
		w.Header().Set("content-type", "text/html;charset=utf-8")
	case strings.HasSuffix(rel, ".js"):
		w.Header().Set("content-type", "text/javascript;charset=utf-8")
	case strings.HasSuffix(rel, ".css"):
		w.Header().Set("content-type", "text/css;charset=utf-8")
	default:
		w.Header().Set("content-type", "application/octet-stream")
	}
	w.WriteHeader(200)
	_, _ = w.Write(data) //nolint:gosec // G705: embedded static shell from publicFS, not request data
}

// ── reel projection ───────────────────────────────────────────────────────

func publicReel(reel *Reel) map[string]any {
	var coverAtS *float64
	if reel.ThumbOffsetMs != nil {
		v := float64(*reel.ThumbOffsetMs) / 1000
		coverAtS = &v
	}
	liveUnconfirmed := reel.LiveUnconfirmed != nil && *reel.LiveUnconfirmed == 1
	var hasLocalVideo any
	if reel.Status == "scheduled" || reel.Status == "queued" {
		hasLocalVideo = reel.StoredName != nil && fileExists(joinPath(config.VIDEOS_DIR, *reel.StoredName))
	} else {
		hasLocalVideo = nil
	}
	return map[string]any{
		"id":                  reel.ID,
		"status":              reel.Status,
		"uploader":            reel.Uploader,
		"account":             reel.Account,
		"caption":             reel.Caption,
		"filename":            reel.Filename,
		"size_bytes":          reel.SizeBytes,
		"permalink":           reel.Permalink,
		"ig_media_id":         reel.IgMediaID,
		"error":               reel.Error,
		"live_unconfirmed":    liveUnconfirmed,
		"created_at":          reel.CreatedAt,
		"published_at":        reel.PublishedAt,
		"publish_at":          reel.PublishAt,
		"updated_at":          reel.UpdatedAt,
		"share_to_feed":       reel.ShareToFeed == 1,
		"trial":               reel.TrialStrategy != nil,
		"graduation_strategy": reel.TrialStrategy,
		"cover_at_s":          coverAtS,
		"has_cover_url":       reel.CoverURL != nil,
		"has_local_video":     hasLocalVideo,
		"poll":                reelBasePath(reel.TrialStrategy != nil) + reel.ID,
	}
}

// reelBasePath: the by-id URL prefix of a normal or a trial reel.
func reelBasePath(trial bool) string {
	if trial {
		return "/api/trial-reels/"
	}
	return "/api/reels/"
}

// isTrialRoute: the request came in under /api/trial-reels.
func isTrialRoute(r *http.Request) bool { return isTrialPath(r.URL.EscapedPath()) }

// isTrialPath: the one trial-prefix test, shared by the mux and the handlers (exact or "/"-bounded).
func isTrialPath(p string) bool {
	return p == "/api/trial-reels" || strings.HasPrefix(p, "/api/trial-reels/")
}

// trialIntentKey: a raw-query KEY (split on '&' and ';', which URL.Query() drops silently) that looks like trial
// intent: any case, any key containing "trial" or "graduation". Values are never inspected (a caption may say "trial").
func trialIntentKey(rawQuery string) (string, bool) {
	for _, key := range rawQueryKeys(rawQuery) {
		lk := strings.ToLower(key)
		if strings.Contains(lk, "trial") || strings.Contains(lk, "graduation") {
			return key, true
		}
	}
	return "", false
}

// rawQueryKeys: every key of the raw query, split on '&' and ';' (URL.Query() drops ';' pairs silently), decoded once.
func rawQueryKeys(rawQuery string) []string {
	var keys []string
	for _, pair := range strings.FieldsFunc(rawQuery, func(c rune) bool { return c == '&' || c == ';' }) {
		key, _, _ := strings.Cut(pair, "=")
		if dec, err := url.QueryUnescape(key); err == nil {
			key = dec
		}
		keys = append(keys, key)
	}
	return keys
}

// hasQueryKeyFold: whether the query carries `key` in any letter case (Go's q.Get is case-sensitive,
// and trial intent must not slip past a guard because of a capital letter).
func hasQueryKeyFold(q url.Values, keys ...string) (string, bool) {
	for k := range q {
		lk := strings.ToLower(k)
		for _, want := range keys {
			if lk == want {
				return k, true
			}
		}
	}
	return "", false
}

var reelStatuses = map[string]bool{
	"processing": true, "queued": true, "scheduled": true,
	"published": true, "failed": true, "deleted": true,
}

// A list cursor: sort mode, filter hash, sort value and id of the last row.
type listCursor struct {
	M  string `json:"m"`
	H  string `json:"h"`
	V  int64  `json:"v"`
	ID string `json:"id"`
}

func encodeCursor(c listCursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

var cursorIDRe = regexp.MustCompile(`^[a-f0-9]{32}$`)

func decodeCursor(raw string) *listCursor {
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return nil
	}
	// A cursor requires v to be a number (and m, h, id strings): a cursor
	// without v is malformed, not v=0 (R14).
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil
	}
	if _, ok := fields["v"].(float64); !ok {
		return nil
	}
	var c listCursor
	if err := json.Unmarshal(data, &c); err != nil {
		return nil
	}
	if c.M == "" || c.H == "" || c.ID == "" || !cursorIDRe.MatchString(c.ID) {
		return nil
	}
	return &c
}

// GET /api/reels — filtered, keyset-paged listing.
func handleListReels(w http.ResponseWriter, r *http.Request, agent string) {
	q := r.URL.Query()
	filter := ReelFilter{Limit: config.HISTORY_LIMIT}
	// /api/reels lists normal reels only, /api/trial-reels trial reels only.
	trialList := isTrialRoute(r)
	filter.Trial = &trialList

	status := q.Get("status")
	var statusesHash any // statuses is null when absent (an all-blank list hashes as [])
	if status != "" && strings.TrimSpace(status) != "" {
		seen := map[string]bool{}
		var list []string
		for _, s := range strings.Split(status, ",") {
			s = strings.TrimSpace(s)
			if s == "" || seen[s] {
				continue
			}
			seen[s] = true
			list = append(list, s)
		}
		var bad []string
		for _, s := range list {
			if !reelStatuses[s] {
				bad = append(bad, s)
			}
		}
		if len(bad) > 0 {
			allowed := []string{"processing", "queued", "scheduled", "published", "failed", "deleted"}
			apiJSON(w, 400, map[string]any{"error": fmt.Sprintf("Unknown status %s. Use %s.", strings.Join(bad, ", "), strings.Join(allowed, ", "))})
			return
		}
		sort.Strings(list)
		filter.Statuses = list
		statusesHash = nonNil(list)
	}

	account := q.Get("account")
	if _, present := q["account"]; present { // present-but-empty counts as present, so ?account= is a 400 (R14)
		if !slugRe.MatchString(strings.TrimSpace(account)) {
			apiJSON(w, 400, map[string]any{"error": "account must be an account slug."})
			return
		}
		a := strings.TrimSpace(account)
		filter.Account = &a
	}
	// Agents list every reel on their accounts only.
	var scopeList []string
	if !isMaster(agent) {
		scopeList = sortedSet(liveScopes(agent))
		if filter.Account != nil {
			found := false
			for _, s := range scopeList {
				if s == *filter.Account {
					found = true
					break
				}
			}
			if !found {
				apiJSON(w, 400, map[string]any{"error": unknownAccountError(*filter.Account, scopeList)})
				return
			}
		}
		filter.Accounts = scopeList
	}

	uploader := strings.TrimSpace(q.Get("uploader"))
	if uploader != "" {
		if uploader == "none" {
			filter.UploaderSet = true
			filter.UploaderNull = true
		} else {
			filter.UploaderSet = true
			filter.Uploader = &uploader
		}
	}

	for _, p := range [][2]string{{"publish_from", "from"}, {"publish_to", "to"}} {
		raw := q.Get(p[0])
		if raw == "" || strings.TrimSpace(raw) == "" {
			continue
		}
		v, errKind := parseInstant(raw)
		if errKind != "" {
			apiJSON(w, 400, map[string]any{"error": p[0] + " must be ISO 8601 with a timezone offset, or epoch milliseconds."})
			return
		}
		if p[1] == "from" {
			filter.PublishFrom = &v
		} else {
			filter.PublishTo = &v
		}
	}

	limitRaw := q.Get("limit")
	if limitRaw != "" && strings.TrimSpace(limitRaw) != "" {
		// Number(limitRaw) + Number.isInteger semantics: " 5", "5.0", "1e2" are valid (R14).
		f, ok := jsNumber(limitRaw)
		if !ok || !jsIsInteger(f) || f < 1 || f > 200 {
			apiJSON(w, 400, map[string]any{"error": "limit must be an integer 1–200."})
			return
		}
		filter.Limit = int64(f)
	}

	mode := reelListMode(filter.Statuses)
	var uploaderHash any = "*"
	if filter.UploaderSet {
		if filter.UploaderNull {
			uploaderHash = nil
		} else {
			uploaderHash = *filter.Uploader
		}
	}
	var scopeHash any // null for master, the (possibly empty) list for agents
	if !isMaster(agent) {
		scopeHash = nonNil(scopeList)
	}
	hashParts := []any{statusesHash, strPtrOrNil(filter.Account), uploaderHash, i64PtrOrNil(filter.PublishFrom), i64PtrOrNil(filter.PublishTo), scopeHash}
	if trialList {
		// Only the trial list carries the discriminator, so a cursor never crosses lists
		// and every non-trial hash is byte-identical to before.
		hashParts = append(hashParts, "trial")
	}
	filterHash := listFilterHash(hashParts)

	cursorRaw := q.Get("cursor")
	if cursorRaw != "" && strings.TrimSpace(cursorRaw) != "" {
		c := decodeCursor(strings.TrimSpace(cursorRaw))
		if c == nil {
			apiJSON(w, 400, map[string]any{"error": "cursor is malformed."})
			return
		}
		if c.M != mode || c.H != filterHash {
			apiJSON(w, 400, map[string]any{"error": "cursor belongs to a different listing — repeat the same filters, or start over without cursor."})
			return
		}
		filter.After = &struct {
			V  int64
			ID string
		}{c.V, c.ID}
	}

	rows, hasMore := listReelsFiltered(appCtx, filter)
	var nextCursor any
	if hasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		v := last.CreatedAt
		if mode == "scheduled" && last.PublishAt != nil {
			v = *last.PublishAt
		}
		nextCursor = encodeCursor(listCursor{M: mode, H: filterHash, V: v, ID: last.ID})
	}
	out := []map[string]any{}
	for _, row := range rows {
		out = append(out, publicReel(row))
	}
	apiJSON(w, 200, map[string]any{"reels": out, "next_cursor": nextCursor})
}

// ── video file serving (public; Meta's servers fetch from here) ──────────

func contentTypeFor(name string) string {
	if strings.HasSuffix(strings.ToLower(name), ".mov") {
		return "video/quicktime"
	}
	return "video/mp4"
}

// ── small response helpers ────────────────────────────────────────────────

// scheduledLimitResponse: 409 when slug already holds scheduledCapFor(trial) reels of that queue.
func scheduledLimitResponse(w http.ResponseWriter, slug string, isDefault, trial bool) bool {
	capN := scheduledCapFor(trial)
	count := countScheduledForAccount(appCtx, slug, isDefault, trial)
	if count < capN {
		return false
	}
	freeAt := nextSlotFreeAt(appCtx, slug, isDefault, trial, count, capN)
	freeAtMs := nowMs()
	if freeAt != nil {
		freeAtMs = *freeAt
	}
	retryAfterS := (freeAtMs - nowMs() + 999) / 1000
	if retryAfterS < 60 {
		retryAfterS = 60
	}
	apiJSON(w, 409, map[string]any{
		"error":           fmt.Sprintf("Account %q already has %d scheduled %sreels (limit %d). The next slot frees when one publishes, or cancel one of the scheduled reels you uploaded.", slug, count, queueWord(trial), capN),
		"code":            "scheduled_limit",
		"queue":           queueName(trial),
		"scheduled_count": count,
		"scheduled_limit": capN,
		"retry_after_s":   retryAfterS,
	}, map[string]string{"Retry-After": strconv.FormatInt(retryAfterS, 10)})
	return true
}

// refusalResponse: a refused retry/admission as a response.
func refusalResponse(w http.ResponseWriter, result RetryResult) {
	body := map[string]any{}
	for k, v := range result.Extra {
		body[k] = v
	}
	body["error"] = result.Error
	if result.Code != "" {
		body["code"] = result.Code
	}
	if result.Queue != "" {
		body["queue"] = result.Queue
	}
	var headers map[string]string
	if result.RetryAfterS > 0 {
		body["retry_after_s"] = result.RetryAfterS
		headers = map[string]string{"Retry-After": strconv.FormatInt(result.RetryAfterS, 10)}
	}
	status := result.Status
	if status == 0 {
		status = 400
	}
	apiJSON(w, status, body, headers)
}

func accountBusyResponse(w http.ResponseWriter, slug string, trial bool) {
	refusalResponse(w, accountBusy(slug, trial))
}

func queueName(trial bool) string {
	if trial {
		return "trial"
	}
	return "normal"
}

func queueWord(trial bool) string {
	if trial {
		return "trial "
	}
	return ""
}

// forceParam: ?force=1 (master only): the flag, or a 403 was written.
func forceParam(w http.ResponseWriter, r *http.Request, agent string) (bool, bool) {
	force := r.URL.Query().Get("force") == "1"
	if force && !isMaster(agent) {
		apiJSON(w, 403, map[string]any{"error": "force=1 is master-only (an operator must check Instagram first)."})
		return false, false
	}
	return force, true
}

// tooManyInFlight: this token already has inflightCap() uploads streaming.
func tooManyInFlight(w http.ResponseWriter) {
	apiJSON(w, 429, map[string]any{
		"error":         fmt.Sprintf("Too many uploads in flight for this token (limit %d) — wait for one to finish.", inflightCap()),
		"code":          "uploads_in_flight",
		"retry_after_s": 30,
	}, map[string]string{"Retry-After": "30"})
}

// storageFull: 507 — no room even after evicting failed/deleted files.
func storageFull(w http.ResponseWriter) {
	if lastReserveRefusal() == "disk_floor" {
		free, _ := freeDiskBytes()
		reportDiskFloor(free)
	} else {
		reportVideoStorageFull(videoUsageBytes(), videoBudgetBytes())
	}
	apiJSON(w, 507, map[string]any{
		"error":         "Storage is full — try again later (ops has been notified).",
		"retry_after_s": storageFullRetryS,
	}, map[string]string{"Retry-After": strconv.FormatInt(storageFullRetryS, 10)})
}

// ── create reel ───────────────────────────────────────────────────────────

func newReelID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func handleCreateReel(w http.ResponseWriter, r *http.Request, agent string) {
	q := r.URL.Query()
	// Trial intent is decided before anything else (even the account): it must never
	// publish publicly by accident, and trial reels take no share_to_feed.
	trialRoute := isTrialRoute(r)
	var trialStrategy string
	if trialRoute {
		if _, has := hasQueryKeyFold(q, "share_to_feed"); has {
			apiJSON(w, 400, map[string]any{"error": "share_to_feed is not accepted for trial reels."})
			return
		}
		// graduation in any letter case, exactly once, well-formed (a ';'-split pair never reaches q).
		var gradKeys []string
		for _, k := range rawQueryKeys(r.URL.RawQuery) {
			if strings.ToLower(k) == "graduation" {
				gradKeys = append(gradKeys, k)
			}
		}
		if len(gradKeys) > 1 || (len(gradKeys) == 1 && len(q[gradKeys[0]]) != 1) {
			apiJSON(w, 400, map[string]any{"error": "graduation must be given exactly once, as graduation=MANUAL or graduation=SS_PERFORMANCE."})
			return
		}
		trialStrategy = "MANUAL"
		if len(gradKeys) == 1 {
			trialStrategy = strings.ToUpper(strings.TrimSpace(q.Get(gradKeys[0])))
			if !validTrialStrategy(trialStrategy) {
				apiJSON(w, 400, map[string]any{"error": "graduation must be MANUAL or SS_PERFORMANCE."})
				return
			}
		}
	} else {
		if k, has := trialIntentKey(r.URL.RawQuery); has {
			apiJSON(w, 400, map[string]any{"error": fmt.Sprintf("%s is only valid on POST /api/trial-reels — this route publishes a normal public reel.", k)})
			return
		}
	}
	rawAccount := q.Get("account")
	if raw := q["account"]; raw != nil && strings.TrimSpace(rawAccount) == "" {
		apiJSON(w, 400, map[string]any{"error": "account parameter is empty — omit it, or pass one of your accounts."})
		return
	}
	target := resolveAccountFor(agent, strings.TrimSpace(rawAccount))
	if !target.OK || target.Ctx == nil {
		status := target.Status
		if status == 0 {
			status = 400
		}
		body := map[string]any{"error": target.Error}
		if target.Hint != "" {
			body["hint"] = target.Hint
		}
		apiJSON(w, status, body)
		return
	}
	act := *target.Ctx
	if requireAccountToken(w, act) {
		return
	}

	caption := q.Get("caption")
	sourceURLRaw := q.Get("video_url")
	// filename defaults to "reel.mp4": only an ABSENT filename defaults.
	filename := "reel.mp4"
	if _, ok := q["filename"]; ok {
		filename = q.Get("filename")
	}
	stf := strings.ToLower(q.Get("share_to_feed"))
	shareToFeed := stf != "false" && stf != "0" && stf != "no" && stf != "off"
	if trialRoute {
		shareToFeed = false
	}

	// A caption is mandatory: no reel reaches Instagram without one.
	if strings.TrimSpace(caption) == "" {
		apiJSON(w, 400, map[string]any{"error": fmt.Sprintf("caption is required — pass ?caption=<text> (1–%d characters).", maxCaptionChars)})
		return
	}
	// X6: measured in UTF-16 code units, exactly as JavaScript's caption.length.
	if n := utf16Len(caption); n > maxCaptionChars {
		apiJSON(w, 422, map[string]any{"error": fmt.Sprintf("Caption is %d characters; Instagram allows at most %d.", n, maxCaptionChars)})
		return
	}
	cover, ok := parseCoverChoice(w, q.Get("cover_at"), q.Get("thumb_offset_ms"), q.Get("cover_url"))
	if !ok {
		return
	}
	thumbOffsetMs, coverURL := cover.thumbMs, cover.coverURL

	// publish_at: an empty/whitespace param means "absent".
	publishAtRaw := q.Get("publish_at")
	var publishAt *int64
	if strings.TrimSpace(publishAtRaw) != "" {
		isVideoURL := sourceURLRaw != ""
		horizon := scheduleHorizonMs()
		if isVideoURL {
			horizon = videoURLHorizonMs()
		}
		v, ok := parsePublishAt(w, publishAtRaw, horizon, isVideoURL,
			"publish_at must be in the future — omit publish_at to publish immediately.")
		if !ok {
			return
		}
		publishAt = &v
	}

	// Idempotency-Key (optional): decided before the body is read.
	declared := r.Header.Get("Content-Length")
	if declared == "" {
		declared = "chunked"
	}
	var publishAtPart any
	if publishAt != nil {
		publishAtPart = *publishAt
	}
	var thumbPart any
	if cover.thumbRaw != nil {
		thumbPart = *cover.thumbRaw
	}
	var coverPart any
	if coverURL != nil {
		coverPart = *coverURL
	}
	var sourcePart any // "" when present but empty, null when absent
	if _, ok := q["video_url"]; ok {
		sourcePart = sourceURLRaw
	}
	idemParts := []any{
		act.Slug, caption, publishAtPart, sourcePart, filename, declared, thumbPart, coverPart, shareToFeed,
	}
	if trialRoute {
		// Appended only for trial requests, so every non-trial fingerprint is unchanged.
		idemParts = append(idemParts, trialStrategy)
	}
	claim, claimed := claimIdempotency(w, r, agent, idemParts)
	if !claimed {
		return
	}
	defer func() {
		if claim != nil {
			releaseIdempotencyClaim(appCtx, agent, claim.key, claim.nonce)
		}
	}()
	// Follower gate (trial only): after the replay check and claim, so a replay of an
	// existing reel is never refused; a refusal releases the claim through the defer above.
	if trialRoute {
		if g := trialFollowerGate(act); !g.OK {
			refusalResponse(w, g)
			return
		}
	}
	createReel(w, r, agent, act, newReelParams{
		caption: caption, sourceURLRaw: sourceURLRaw, filename: filename,
		shareToFeed: shareToFeed, coverURL: coverURL, thumbOffsetMs: thumbOffsetMs, publishAt: publishAt,
		trialStrategy: trialStrategy,
	}, claim)
}

// ── idempotency ───────────────────────────────────────────────────────────

type idemClaim struct {
	key   string
	nonce string
}

const (
	idemTTLMs   = 86_400_000
	idemStaleMs = 3_600_000
)

var idemKeyRe = regexp.MustCompile(`^[\x20-\x7e]{1,200}$`)

type errIdempotencyLost struct{}

func (e errIdempotencyLost) Error() string { return "idempotency claim lost" }

func idempotencyInProgress(w http.ResponseWriter, trial bool) {
	list := strings.TrimSuffix(reelBasePath(trial), "/")
	apiJSON(w, 409, map[string]any{
		"error":         "An upload with this Idempotency-Key is still in progress — poll GET " + list + " before trying again.",
		"code":          "idempotency_in_progress",
		"retry_after_s": 30,
	}, map[string]string{"Retry-After": "30"})
}

// claimIdempotency: nil claim = no header; ok=false = a response was written.
func claimIdempotency(w http.ResponseWriter, r *http.Request, agent string, parts []any) (*idemClaim, bool) {
	// Present-but-empty is a 400, not "absent" (X17).
	if len(r.Header.Values("Idempotency-Key")) == 0 {
		return nil, true
	}
	key := r.Header.Get("Idempotency-Key")
	if !idemKeyRe.MatchString(key) {
		apiJSON(w, 400, map[string]any{"error": "Idempotency-Key must be 1–200 printable ASCII characters."})
		return nil, false
	}
	fingerprint := idempotencyFingerprint(parts)
	now := nowMs()
	row := getIdempotencyRow(appCtx, agent, key)
	// A stale unlinked claim is taken over BEFORE the fingerprint comparison.
	live := row != nil && row.CreatedAt >= now-idemTTLMs &&
		(row.ReelID != nil || row.CreatedAt >= now-idemStaleMs)
	if row != nil && live {
		if row.Fingerprint != fingerprint {
			apiJSON(w, 422, map[string]any{
				"error": "This Idempotency-Key was used for a different upload in the last 24 h — use a new key per upload.",
				"code":  "idempotency_key_reused",
			})
			return nil, false
		}
		if row.ReelID == nil {
			idempotencyInProgress(w, isTrialRoute(r))
			return nil, false
		}
		reel, okR := reelOr500(w, *row.ReelID)
		if !okR {
			return nil, false
		}
		if reel == nil || !canSeeReel(agent, strVal(reel.Account)) {
			apiJSON(w, 404, map[string]any{"error": "Not found"})
			return nil, false
		}
		body := publicReel(reel)
		body["idempotent_replay"] = true
		apiJSON(w, 200, body, map[string]string{"location": reelBasePath(reel.TrialStrategy != nil) + reel.ID})
		return nil, false
	}
	nonceBytes := make([]byte, 8)
	rand.Read(nonceBytes)
	nonce := hex.EncodeToString(nonceBytes)
	if !claimIdempotencyKey(appCtx, agent, key, fingerprint, nonce, now, now-idemStaleMs, now-idemTTLMs) {
		idempotencyInProgress(w, isTrialRoute(r))
		return nil, false
	}
	return &idemClaim{key: key, nonce: nonce}, true
}

// idempotencyFingerprint: sha256 hex of JSON.stringify(parts), byte-identical
// to JSON.stringify (jsonJS), so keys claimed before a cutover replay after it (X17).
func idempotencyFingerprint(parts []any) string {
	b, err := jsonJS(parts)
	if err != nil {
		b = nil
	}
	return sha256Hex(string(b))
}

// listFilterHash: the 16-hex filter binding of a list cursor.
func listFilterHash(parts []any) string {
	b, err := jsonJS(parts)
	if err != nil {
		b = nil
	}
	return sha256Hex(string(b))[:16]
}

type newReelParams struct {
	caption       string
	sourceURLRaw  string
	filename      string
	shareToFeed   bool
	coverURL      *string
	thumbOffsetMs *int64
	publishAt     *int64
	trialStrategy string // "" = normal reel
}

// createReel: the upload after its parameters were validated (and its
// Idempotency-Key claimed): the caps, the body, the insert.
func createReel(w http.ResponseWriter, r *http.Request, agent string, act IgAccountContext, p newReelParams, idem *idemClaim) {
	trial := p.trialStrategy != ""
	if p.publishAt != nil {
		// Count cap, check 1 — before the body is read.
		if scheduledLimitResponse(w, act.Slug, act.IsDefault, trial) {
			return
		}
	} else if publishAdmission(appCtx, act.Slug, act.IsDefault, trial) == "busy" {
		accountBusyResponse(w, act.Slug, trial)
		return
	}

	id := newReelID()
	var storedName *string
	var sourceURL *string
	var sizeBytes *int64

	if p.sourceURLRaw != "" {
		parsed, ok := parsePublicURL(w, p.sourceURLRaw, "video_url")
		if !ok {
			return
		}
		sourceURL = &parsed
	} else {
		// An empty body is handed to the handler as no body (fixed length 0;
		// a zero-byte chunked body is caught after the copy below).
		if r.ContentLength == 0 {
			noVideoBody(w)
			return
		}
		declared := r.ContentLength // -1 = chunked
		if declared > maxRequestBodyBytes() {
			// Bun refuses a body over maxRequestBodySize itself: bare 413 (X20).
			w.WriteHeader(413)
			return
		}
		if declared > config.MAX_UPLOAD_BYTES {
			apiJSON(w, 413, map[string]any{"error": fmt.Sprintf("Video exceeds the %dMB upload limit (Meta's reel limit is 300MB).", config.MAX_UPLOAD_BYTES/1024/1024)})
			return
		}
		ext := "mp4"
		if idx := strings.LastIndex(p.filename, "."); idx >= 0 {
			cand := strings.ToLower(strings.TrimSpace(p.filename[idx+1:]))
			if matched, _ := regexp.MatchString(`^[a-z0-9]{1,5}$`, cand); matched {
				ext = cand
			}
		}
		name := id + "." + ext
		storedName = &name
		dest := joinPath(config.VIDEOS_DIR, name)
		slot := acquireUploadSlot(agent)
		if slot == nil {
			tooManyInFlight(w)
			return
		}
		defer slot()
		need := declared
		if need <= 0 {
			need = config.MAX_UPLOAD_BYTES
		}
		room := reserveVideoRoom(name, need)
		if room == nil {
			storageFull(w)
			return
		}
		defer room.Release()
		cw := wrapLimitWriter(dest, maxRequestBodyBytes()+1)
		// X12: each read pushes the idle deadline (Bun idleTimeout); X20: a
		// chunked body over the server cap stops at the cap like Bun.
		_, err := io.Copy(cw, newIdleReader(w, r, maxRequestBodyBytes()))
		_ = cw.Close()
		if errors.Is(err, errBodyTooLarge) {
			_ = os.Remove(dest)
			w.WriteHeader(413)
			return
		}
		if err != nil {
			_ = os.Remove(dest)
			uploadFailed(w, id, err)
			return
		}
		st, err := os.Stat(dest)
		if err != nil {
			_ = os.Remove(dest)
			uploadFailed(w, id, err)
			return
		}
		size := st.Size()
		if size == 0 {
			_ = os.Remove(dest)
			noVideoBody(w)
			return
		}
		if size > config.MAX_UPLOAD_BYTES {
			_ = os.Remove(dest)
			apiJSON(w, 413, map[string]any{"error": fmt.Sprintf("Video is %.1fMB; the upload limit is %dMB.", float64(size)/1024/1024, config.MAX_UPLOAD_BYTES/1024/1024)})
			return
		}
		sizeBytes = &size
		// Post-write budget check: the file now counts at its real size.
		room.Release()
		settled := reserveVideoRoom(name, 0)
		if settled == nil {
			_ = os.Remove(dest)
			storageFull(w)
			return
		}
		settled.Release()
		// Validate synchronously so a bad video is rejected at request time.
		spec, err := probeVideo(dest)
		if err != nil {
			_ = os.Remove(dest)
			message := "Video rejected: " + err.Error()
			apiJSON(w, 422, map[string]any{"error": message, "errors": []string{message}})
			return
		}
		report := validateReelSpec(spec, size, p.thumbOffsetMs)
		if len(report.Warnings) > 0 {
			logInfo("[upload] %s warnings: %s", id, strings.Join(report.Warnings, " | "))
		}
		if len(report.Errors) > 0 {
			_ = os.Remove(dest)
			apiJSON(w, 422, map[string]any{"error": "Video rejected: " + strings.Join(report.Errors, " "), "errors": report.Errors})
			return
		}
	}

	// Never leave an orphaned file when no row is inserted.
	discardUpload := func() {
		if storedName != nil {
			_ = os.Remove(joinPath(config.VIDEOS_DIR, *storedName))
		}
	}

	if isShuttingDown() {
		discardUpload()
		apiJSON(w, 503, map[string]any{"error": "The service is restarting — retry in a minute.", "code": "shutting_down", "retry_after_s": 30},
			map[string]string{"Retry-After": "30"})
		return
	}
	// The token may have lost this account while the body streamed.
	if !inScope(agent, act.Slug) {
		discardUpload()
		apiJSON(w, 403, map[string]any{"error": fmt.Sprintf("This token no longer has access to account %q.", act.Slug)})
		return
	}

	row := ReelInsert{
		ID:            id,
		Caption:       &p.caption,
		Filename:      &p.filename,
		StoredName:    storedName,
		SourceURL:     sourceURL,
		SizeBytes:     sizeBytes,
		ShareToFeed:   p.shareToFeed,
		CoverURL:      p.coverURL,
		ThumbOffsetMs: p.thumbOffsetMs,
		Uploader:      agent,
		Account:       &act.Slug,
		PublishAt:     p.publishAt,
	}
	if trial {
		row.TrialStrategy = &p.trialStrategy
	}
	var status string
	reserved := false
	txErr := withTx(r.Context(), func(ctx context.Context) error {
		if p.publishAt == nil {
			switch publishAdmission(ctx, act.Slug, act.IsDefault, trial) {
			case "processing":
				row.Status = "processing"
				if err := insertReel(ctx, row); err != nil {
					return err
				}
				// R28: the publish slot is taken inside the admission scope (under dbMu),
				// so a concurrent upload or tick claim sees it; released if the tx fails.
				reserved = reserveActive(id, bucketFor(act.Slug, trial))
				status = "processing"
			case "queued":
				ok, err := insertReelQueuedWithinCap(ctx, row, config.MAX_QUEUED_PER_ACCOUNT, act.IsDefault)
				if err != nil {
					return err
				}
				if !ok {
					status = "busy"
					return nil
				}
				status = "queued"
			default:
				status = "busy"
				return nil
			}
		} else {
			row.Status = "scheduled"
			ok, err := insertReelWithinCap(ctx, row, scheduledCapFor(trial), act.IsDefault)
			if err != nil {
				return err
			}
			if !ok {
				status = "full"
				return nil
			}
			status = "scheduled"
		}
		if idem != nil && !linkIdempotencyKey(ctx, agent, idem.key, idem.nonce, id) {
			return errIdempotencyLost{}
		}
		return nil
	})
	if txErr != nil {
		if reserved {
			releaseActive(id)
		}
		discardUpload()
		var lost errIdempotencyLost
		if errors.As(txErr, &lost) {
			idempotencyInProgress(w, trial)
			return
		}
		logError("[upload] %s insert failed: %v", id, txErr)
		internalError(w)
		return
	}
	if status == "busy" || status == "full" {
		discardUpload()
		if status == "busy" {
			accountBusyResponse(w, act.Slug, trial)
			return
		}
		if !scheduledLimitResponse(w, act.Slug, act.IsDefault, trial) {
			apiJSON(w, 409, map[string]any{"error": "Scheduled-reel limit reached.", "code": "scheduled_limit", "queue": queueName(trial)})
		}
		return
	}

	var note string
	switch status {
	case "processing":
		// background; agents poll GET /api/reels/:id. The slot was reserved in the tx (R28).
		if reserved {
			startPublish(id)
		}
		note = "Publishing in background. Poll the 'poll' URL."
	case "queued":
		logInfo("[upload] %s queued — account %s is busy", id, act.Slug)
		note = "Queued: the account is already publishing. It starts when a slot frees. Poll the 'poll' URL."
	default:
		logInfo("[upload] %s scheduled for %s", id, isoMs(*p.publishAt))
		note = "Scheduled. The 'poll' URL will show progress at publish time."
	}

	fresh, okR := reelOr500(w, id)
	if !okR {
		return
	}
	body := publicReel(fresh)
	body["note"] = note
	apiJSON(w, 202, body, map[string]string{"location": reelBasePath(trial) + id})
}

// noVideoBody: the answer when the request has no body.
func noVideoBody(w http.ResponseWriter) {
	apiJSON(w, 400, map[string]any{"error": "No video: POST the file as the request body, or pass ?video_url="})
}

// internalError: the generic 500 (H2 / R29). Never put error text in it.
func internalError(w http.ResponseWriter) {
	apiJSON(w, 500, map[string]any{"error": "Internal error"})
}

// uploadFailed: a 500 for an upload that could not be stored. The error
// (which names the file under DATA_DIR) is logged, not returned (X21).
func uploadFailed(w http.ResponseWriter, id string, err error) {
	logError("[upload] %s could not be stored: %v", id, err)
	apiJSON(w, 500, map[string]any{"error": "Upload failed: the video could not be stored."})
}

// testRouteHook: nil in production; tests use it to inject a panic inside the
// router's recover scope.
var testRouteHook func(*http.Request)

// wrapLimitWriter: create the destination file with a hard byte cap.
func wrapLimitWriter(dest string, maxBytes int64) io.WriteCloser {
	f, err := os.Create(dest) //nolint:gosec // G304: dest is VIDEOS_DIR/<server-generated 32-hex>.<ext matched ^[a-z0-9]{1,5}$>
	if err != nil {
		return &failWriter{err: err}
	}
	return &capWriter{f: f, remaining: maxBytes}
}

type failWriter struct{ err error }

func (w *failWriter) Write(_ []byte) (int, error) { return 0, w.err }
func (w *failWriter) Close() error                { return w.err }

type capWriter struct {
	f         *os.File
	remaining int64
}

func (w *capWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.remaining {
		n, err := w.f.Write(p[:w.remaining])
		w.remaining -= int64(n)
		if err == nil {
			err = io.ErrShortWrite
		}
		return n, err
	}
	n, err := w.f.Write(p)
	w.remaining -= int64(n)
	return n, err
}

func (w *capWriter) Close() error { return w.f.Close() }

// ── /api/account ──────────────────────────────────────────────────────────

func handleAccount(w http.ResponseWriter, agent string, requestedSlug string) {
	privileged := isMaster(agent)
	target := resolveAccountFor(agent, requestedSlug)
	if !target.OK || target.Ctx == nil {
		if target.Status == 503 {
			// Accounts unavailable: 200 so the dashboard still renders its banner.
			body := map[string]any{"connected": false, "mode": "unavailable", "error": target.Error}
			if privileged {
				body["manifest"] = manifestStatus()
			}
			apiJSON(w, 200, body)
			return
		}
		body := map[string]any{"error": target.Error}
		if target.Hint != "" {
			body["hint"] = target.Hint
		}
		apiJSON(w, 400, body)
		return
	}
	act := *target.Ctx
	tokenFields := func() map[string]any {
		if !privileged {
			return map[string]any{}
		}
		s := tokenState(act.TokenAccountCtx)
		return map[string]any{
			"token_age_days":    tokenAgeDays(act.TokenAccountCtx, nowMs()),
			"last_refreshed_at": s.LastRefreshedAtMs,
			"vault_ok":          s.VaultOk,
			"vault_write_ok":    s.VaultOk && !s.PendingWrite,
		}
	}
	reg := getRegistry()
	accountsArray := func() []map[string]any {
		out := []map[string]any{}
		if reg == nil || reg.Mode != "manifest" {
			return out
		}
		var visibleSlugs map[string]bool
		if !privileged {
			visibleSlugs = liveScopes(agent)
		}
		for _, entry := range reg.Accounts {
			if visibleSlugs != nil && !visibleSlugs[entry.Slug] {
				continue
			}
			ctx := contextFor(entry)
			cached := cachedAccountInfo(ctx)
			connected := hasIgToken(ctx.TokenAccountCtx)
			base := map[string]any{
				"slug":        entry.Slug,
				"label":       entry.Label,
				"login_route": string(entry.Login),
				"connected":   connected,
			}
			if privileged {
				base["default"] = entry.IsDefault
			}
			if cached != nil {
				if cached.Username != "" {
					base["username"] = cached.Username
				}
				base["account_id"] = cached.ID
			}
			if privileged {
				s := tokenState(ctx.TokenAccountCtx)
				base["token_age_days"] = tokenAgeDays(ctx.TokenAccountCtx, nowMs())
				base["last_refreshed_at"] = s.LastRefreshedAtMs
				base["vault_ok"] = s.VaultOk
				base["vault_write_ok"] = s.VaultOk && !s.PendingWrite
			}
			out = append(out, base)
		}
		return out
	}
	manifestFields := func() map[string]any {
		if !privileged {
			return map[string]any{"accounts": accountsArray()}
		}
		status := manifestStatus()
		if reg == nil || reg.Mode != "manifest" {
			return map[string]any{"manifest": status}
		}
		return map[string]any{
			"default_account": reg.DefaultSlug,
			"accounts":        accountsArray(),
			"manifest":        status,
		}
	}
	if !hasIgToken(act.TokenAccountCtx) {
		body := map[string]any{
			"connected":   false,
			"login_route": string(act.Login),
			"account":     act.Slug,
			"message": fmt.Sprintf("No token found for account %q (vault key %s). Add the token to the secrets manager — it is picked up within ~%ds.",
				act.Slug, vaultKeyLabel(act.TokenKey), (config.IG_ACCOUNTS_CACHE_MS+999)/1000),
		}
		for k, v := range manifestFields() {
			body[k] = v
		}
		for k, v := range tokenFields() {
			body[k] = v
		}
		apiJSON(w, 503, body)
		return
	}
	account, err := getAccount(act)
	if err != nil {
		errMsg := "Instagram request failed — retry later."
		if privileged {
			// X2: Go's *url.Error text carries the request URL, and the Graph
			// GET URL carries access_token — never return it unredacted.
			errMsg = redact(err.Error())
		}
		body := map[string]any{
			"connected":     false,
			"account_slug":  act.Slug,
			"account_label": act.Label,
			"error":         errMsg,
		}
		for k, v := range manifestFields() {
			body[k] = v
		}
		for k, v := range tokenFields() {
			body[k] = v
		}
		apiJSON(w, 502, body)
		return
	}
	info, _ := accountInfo(act, account.ID)
	scopes := tokenScopes(act)
	limit := publishingLimit(act, account.ID)
	hasPublishScope := len(scopes) == 0
	for _, s := range scopes {
		if s == "instagram_content_publish" || s == "instagram_business_content_publish" {
			hasPublishScope = true
			break
		}
	}
	username := account.Username
	if info != nil {
		if un, ok := info["username"].(string); ok && un != "" {
			username = un
		}
	}
	acctBody := map[string]any{"id": account.ID, "username": username}
	if info != nil {
		if v, ok := info["followers_count"]; ok {
			acctBody["followers_count"] = v
		}
		if v, ok := info["media_count"]; ok {
			acctBody["media_count"] = v
		}
	}
	body := map[string]any{
		"connected":            true,
		"login_route":          string(act.Login),
		"account_slug":         act.Slug,
		"account_label":        act.Label,
		"account":              acctBody,
		"scopes":               scopes,
		"publish_scope_ok":     hasPublishScope,
		"publishing_limit_24h": limit,
	}
	for k, v := range manifestFields() {
		body[k] = v
	}
	for k, v := range tokenFields() {
		body[k] = v
	}
	apiJSON(w, 200, body)
}

// ── /api/agents (master) ─────────────────────────────────────────────────

var agentsRouteRe = regexp.MustCompile(`^/api/agents/([^/]+)(?:/(scopes|rotate|prompt))?$`)

func handleAgentsRoute(w http.ResponseWriter, r *http.Request, pathname string) {
	reply := func(res APIResult) { apiJSON(w, res.Status, res.Body) }
	if pathname == "/api/agents" {
		if r.Method == http.MethodGet {
			reply(listAgentsAPI())
			return
		}
		if r.Method == http.MethodPost {
			body := readJSONBody(r)
			if !body.OK {
				apiJSON(w, body.Status, map[string]any{"error": body.ErrorMsg})
				return
			}
			reply(createAgentAPI(body.Value))
			return
		}
		apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
		return
	}
	m := agentsRouteRe.FindStringSubmatch(pathname)
	if m == nil {
		apiJSON(w, 404, map[string]any{"error": "Not found"})
		return
	}
	label, err := urlPathUnescape(m[1])
	if err != nil {
		apiJSON(w, 404, map[string]any{"error": "Not found"})
		return
	}
	sub := m[2]
	if sub == "" {
		if r.Method != http.MethodDelete {
			apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
			return
		}
		reply(revokeAgentAPI(label))
		return
	}
	if sub == "prompt" {
		if r.Method != http.MethodGet {
			apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
			return
		}
		reply(promptAgentAPI(label))
		return
	}
	if sub == "scopes" {
		if r.Method != http.MethodPut {
			apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
			return
		}
		body := readJSONBody(r)
		if !body.OK {
			apiJSON(w, body.Status, map[string]any{"error": body.ErrorMsg})
			return
		}
		reply(setScopesAPI(label, body.Value))
		return
	}
	if r.Method != http.MethodPost {
		apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
		return
	}
	reply(rotateAgentAPI(label))
}

// ── /api/token/refresh (master) ──────────────────────────────────────────

// refreshResponse: map a manual-refresh outcome onto the HTTP surface.
func refreshResponse(w http.ResponseWriter, result RefreshResult, act IgAccountContext) {
	tag := map[string]any{"account": act.Slug}
	// X2: transport errors embed the refresh URL (access_token in the query).
	result.Message = redact(result.Message)
	switch result.Status {
	case "refreshed":
		apiJSON(w, 200, map[string]any{
			"result": "refreshed", "account": act.Slug,
			"expires_in": result.ExpiresIn, "vault_write": result.VaultWrite,
			"token_age_days": tokenAgeDays(act.TokenAccountCtx, nowMs()),
		})
	case "identical-token":
		apiJSON(w, 200, map[string]any{
			"result": "no-op", "reason": "identical-token", "account": act.Slug,
			"note": "refresh returned identical token — no rotation",
		})
	case "skipped":
		apiJSON(w, 200, map[string]any{"result": "skipped", "reason": result.Reason, "message": result.Message, "account": act.Slug})
	case "meta-rejected":
		apiJSON(w, 502, map[string]any{"result": "meta-rejected", "error": result.Message, "upstream": result.Upstream, "account": act.Slug})
	case "timeout":
		apiJSON(w, 504, map[string]any{"result": "timeout", "error": "Meta refresh request hung and was aborted at the timeout.", "account": act.Slug})
	case "http-failed":
		apiJSON(w, 502, map[string]any{"result": "http-failed", "error": result.Message, "account": act.Slug})
	case "vault-write-failed":
		apiJSON(w, 502, map[string]any{
			"result": "vault-write-failed", "error": result.Message, "account": act.Slug,
			"note": "The refreshed token is live in memory; the vault write will be retried every tick and healed at boot.",
		})
	default:
		apiJSON(w, 500, map[string]any{"result": result.Status, "account": act.Slug})
	}
	_ = tag
}

func handleTokenRefresh(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	forceRaw := strings.ToLower(q.Get("force"))
	force := forceRaw == "1" || forceRaw == "true"
	target := resolveAccount(strings.TrimSpace(q.Get("account")))
	if !target.OK || target.Ctx == nil {
		status := target.Status
		if status == 0 {
			status = 400
		}
		body := map[string]any{"error": target.Error}
		if target.Hint != "" {
			body["hint"] = target.Hint
		}
		apiJSON(w, status, body)
		return
	}
	act := target.Ctx
	result := triggerManualRefresh(force, act)
	logInfo("[token-refresh] audit: manual trigger (account %s) force=%d → %s", act.Slug, boolInt(force), result.Status)
	switch result.Status {
	case "in-flight":
		apiJSON(w, 409, map[string]any{"error": "A token refresh is already in flight — try again in a moment."})
	case "rate-limited":
		apiJSON(w, 429, map[string]any{"error": "Rate limited: one manual token refresh per minute."})
	default:
		refreshResponse(w, result, *act)
	}
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func urlPathUnescape(s string) (string, error) { return url.PathUnescape(s) }

// ── delete reel ───────────────────────────────────────────────────────────

func inFlightResponse(w http.ResponseWriter) {
	apiJSON(w, 409, map[string]any{"error": "Publish is in flight. Wait for a terminal status before deleting."})
}

// containerDeleteCheck: a reel with an Instagram container but no media id
// may be live: ask Instagram first. Nil refusal = safe to delete.
func containerDeleteCheck(w http.ResponseWriter, reel *Reel, force bool) (refused bool, live bool) {
	liveUnconfirmed := reel.LiveUnconfirmed != nil && *reel.LiveUnconfirmed == 1
	if liveUnconfirmed {
		if force {
			return false, true
		}
		apiJSON(w, 409, map[string]any{
			"error": "This reel is live on Instagram (no media id was recorded, so it cannot be removed from here). " +
				"Remove the post on Instagram, then master may DELETE with ?force=1.",
			"code": "live_on_instagram",
		})
		return true, false
	}
	target := resolveAccount(strVal(reel.Account))
	if !target.OK && target.Status == 503 {
		apiJSON(w, 503, map[string]any{"error": target.Error + " — retry the delete after recovery."})
		return true, false
	}
	var outcome Outcome
	if target.OK && target.Ctx != nil {
		act := *target.Ctx
		outcome = resolveOutcome(reel, act, true, func() (string, error) {
			a, err := getAccount(act)
			if err != nil {
				return "", err
			}
			return a.ID, nil
		})
	} else {
		outcome = Outcome{Kind: "unknown", Reason: fmt.Sprintf("account %q is no longer configured", strVal(reel.Account))}
	}
	if outcome.Kind == "wait" {
		apiJSON(w, 409, map[string]any{
			"error":         "Instagram may still be finishing an earlier publish of this reel — try again later.",
			"code":          "outcome_pending",
			"retry_after_s": outcome.RetryAfterS,
		}, map[string]string{"Retry-After": strconv.FormatInt(outcome.RetryAfterS, 10)})
		return true, false
	}
	if outcome.Kind == "not_sent" || outcome.Kind == "new_container" {
		return false, false
	}
	if force {
		return false, outcome.Kind == "live"
	}
	if outcome.Kind == "live" {
		apiJSON(w, 409, map[string]any{
			"error": "This reel is live on Instagram (no media id was recorded, so it cannot be removed from here). " +
				"Remove the post on Instagram, then master may DELETE with ?force=1.",
			"code": "live_on_instagram",
		})
		return true, false
	}
	apiJSON(w, 409, map[string]any{
		"error": fmt.Sprintf("Cannot confirm with Instagram that this reel is not live (%s). Check Instagram; master may DELETE with ?force=1.", outcome.Reason),
		"code":  "outcome_unknown",
	})
	return true, false
}

func handleDeleteReel(w http.ResponseWriter, id string, force bool) {
	reel, okR := reelOr500(w, id)
	if !okR {
		return
	}
	if reel == nil {
		apiJSON(w, 404, map[string]any{"error": "Not found"})
		return
	}
	if isReelActive(id) {
		inFlightResponse(w)
		return
	}
	var expect *deleteExpect
	if reel.IgMediaID == nil {
		expect = &deleteExpect{Status: reel.Status}
	}
	// Already deleted: a repeat is local only, no second Instagram check.
	if reel.IgMediaID == nil && reel.IgContainerID != nil && reel.Status != "deleted" {
		refused, live := containerDeleteCheck(w, reel, force)
		if refused {
			return
		}
		if isReelActive(id) {
			inFlightResponse(w)
			return
		}
		expect.Publish = &struct {
			Snap            PublishSnap
			LiveUnconfirmed bool
		}{
			Snap:            PublishSnap{Container: reel.IgContainerID, Marker: reel.PublishSentAt},
			LiveUnconfirmed: live,
		}
	}

	var deletedOnInstagram *bool
	var deleteNote string
	// Best-effort IG deletion for ANY reel carrying a media id.
	if reel.IgMediaID != nil {
		target := resolveAccount(strVal(reel.Account))
		if target.OK && target.Ctx != nil {
			ok := deleteMedia(*target.Ctx, *reel.IgMediaID)
			deletedOnInstagram = &ok
		} else if target.Status == 503 {
			apiJSON(w, 503, map[string]any{"error": target.Error + " — retry the delete after recovery."})
			return
		} else {
			if reel.Account != nil {
				deleteNote = fmt.Sprintf("Local record deleted, but account %q is no longer configured — delete the post on Instagram manually.", *reel.Account)
			} else {
				deleteNote = "Local record deleted, but the IG account cannot be resolved — delete the post on Instagram manually."
			}
		}
	}
	// Status first, then the file (conditional on the row still being deleted).
	if !markReelDeleted(appCtx, id, deletedOnInstagram != nil && *deletedOnInstagram, expect) {
		if isReelActive(id) {
			inFlightResponse(w)
			return
		}
		apiJSON(w, 409, map[string]any{"error": "The reel changed while this delete ran — reload and retry.", "code": "conflict"})
		return
	}
	if reel.StoredName != nil {
		removeFileIfReleased(id, *reel.StoredName, []string{"deleted"})
	}
	var doi any
	if deletedOnInstagram != nil {
		doi = *deletedOnInstagram
	}
	fresh, okR := reelOr500(w, id)
	if !okR {
		return
	}
	body := publicReel(fresh)
	body["deleted_from_instagram"] = doi
	note := deleteNote
	if note == "" && expect != nil && expect.Publish != nil && expect.Publish.LiveUnconfirmed {
		note = "Local record deleted. The post may still be live on Instagram — remove it there."
	}
	if note == "" && deletedOnInstagram != nil && !*deletedOnInstagram {
		note = "Local record deleted, but Instagram delete failed (token may lack instagram_manage_contents)."
	}
	if note != "" {
		body["note"] = note
	}
	apiJSON(w, 200, body)
}

// ── cover ─────────────────────────────────────────────────────────────────

// POST /api/reels/:id/cover — change a SCHEDULED reel's cover.
func handleSetCover(w http.ResponseWriter, r *http.Request, id string) {
	body := readJSONBody(r)
	if !body.OK {
		apiJSON(w, body.Status, map[string]any{"error": body.ErrorMsg})
		return
	}
	v := body.Value
	reset := v["reset"] == true
	var kinds []string
	for _, k := range []string{"cover_at", "thumb_offset_ms", "cover_url"} {
		if isPresent(v[k]) {
			kinds = append(kinds, k)
		}
	}
	if (reset && len(kinds) > 0) || (!reset && len(kinds) != 1) {
		apiJSON(w, 400, map[string]any{"error": "Pass exactly one of cover_at, thumb_offset_ms, cover_url — or {\"reset\": true} alone."})
		return
	}

	reel, okR := reelOr500(w, id)
	if !okR {
		return
	}
	if reel == nil {
		apiJSON(w, 404, map[string]any{"error": "Not found"})
		return
	}
	if reel.Status != "scheduled" {
		apiJSON(w, 400, map[string]any{"error": fmt.Sprintf("Only scheduled reels can change their cover — this reel is %s.", reel.Status)})
		return
	}

	var thumbOffsetMs *int64
	var coverURL *string
	if !reset {
		cover, ok := parseCoverChoice(w, strFromAny(v["cover_at"]), strFromAny(v["thumb_offset_ms"]), strFromAny(v["cover_url"]))
		if !ok {
			return
		}
		thumbOffsetMs, coverURL = cover.thumbMs, cover.coverURL
		// Bounds against the stored file when we have it.
		if thumbOffsetMs != nil && reel.StoredName != nil {
			spec, err := probeVideoCached(*reel.StoredName, joinPath(config.VIDEOS_DIR, *reel.StoredName))
			if err == nil {
				report := validateReelSpec(spec, 0, thumbOffsetMs)
				for _, e := range report.Errors {
					if strings.HasPrefix(e, "Cover frame") {
						apiJSON(w, 422, map[string]any{"error": e})
						return
					}
				}
			}
		}
	}
	if !setReelCover(appCtx, id, thumbOffsetMs, coverURL) {
		apiJSON(w, 409, map[string]any{"error": "Concurrent modification, retry."})
		return
	}
	fresh, okR := reelOr500(w, id)
	if !okR {
		return
	}
	apiJSON(w, 200, publicReel(fresh))
}

// strFromAny: String(v) for a JSON body value that isPresent() — numbers
// become their JS text, so {"thumb_offset_ms": 1500} sets the offset (X19).
// Absent values stay "" (undefined, which isPresent rejects).
func strFromAny(v any) string {
	if v == nil {
		return ""
	}
	return jsString(v)
}

// ── frame preview ─────────────────────────────────────────────────────────

var (
	framesMu       sync.Mutex
	framesInFlight int
)

const maxFramesInFlight = 2

var digitsRe = regexp.MustCompile(`^\d+$`)

// GET /api/reels/:id/frame?at=<s|timecode> | ?at_ms=<ms> — one JPEG frame.
func handleFrame(w http.ResponseWriter, r *http.Request, id string) {
	q := r.URL.Query()
	atRaw := q.Get("at")
	atMsRaw := q.Get("at_ms")
	_, hasAt := q["at"]
	_, hasAtMs := q["at_ms"]
	// Presence is checked, not value: ?at= is a 400 (R14).
	if hasAt && hasAtMs {
		apiJSON(w, 400, map[string]any{"error": "Pass at or at_ms, not both."})
		return
	}
	var atMs *int64
	if hasAt {
		atMs = parseCoverAt(atRaw)
	} else if hasAtMs && digitsRe.MatchString(strings.TrimSpace(atMsRaw)) {
		v := parseInt64(strings.TrimSpace(atMsRaw))
		atMs = &v
	}
	if atMs == nil {
		apiJSON(w, 400, map[string]any{"error": "Pass ?at=<seconds|MM:SS|HH:MM:SS> or ?at_ms=<milliseconds>."})
		return
	}

	reel, okR := reelOr500(w, id)
	if !okR {
		return
	}
	if reel == nil {
		apiJSON(w, 404, map[string]any{"error": "Not found"})
		return
	}
	noLocal := func() {
		apiJSON(w, 409, map[string]any{"error": "No local video for this reel (video_url reel, or the file was cleaned up)."})
	}
	if reel.StoredName == nil {
		noLocal()
		return
	}
	filePath := joinPath(config.VIDEOS_DIR, *reel.StoredName)
	if !fileExists(filePath) {
		noLocal()
		return
	}

	framesMu.Lock()
	if framesInFlight >= maxFramesInFlight {
		framesMu.Unlock()
		apiJSON(w, 429, map[string]any{"error": "Too many frame previews in flight — retry shortly."})
		return
	}
	framesInFlight++
	framesMu.Unlock()
	defer func() {
		framesMu.Lock()
		framesInFlight--
		framesMu.Unlock()
	}()

	spec, err := probeVideoCached(*reel.StoredName, filePath)
	if err != nil {
		if fileExists(filePath) {
			apiJSON(w, 500, map[string]any{"error": "frame extraction failed"})
		} else {
			noLocal()
		}
		return
	}
	durationMs := spec.VideoDurationMs
	// durationMs 0 = ffprobe reported no duration: let ffmpeg decide.
	if durationMs > 0 && *atMs >= durationMs {
		apiJSON(w, 422, map[string]any{"error": fmt.Sprintf("at must be within the video (0 – %.3fs).", float64(durationMs)/1000)})
		return
	}
	bytes, err := extractFrame(filePath, *atMs)
	if err != nil || len(bytes) == 0 {
		if err == nil && len(bytes) == 0 {
			apiJSON(w, 422, map[string]any{"error": "No frame at that time."})
			return
		}
		if fileExists(filePath) {
			apiJSON(w, 500, map[string]any{"error": "frame extraction failed"})
		} else {
			noLocal()
		}
		return
	}
	w.Header().Set("content-type", "image/jpeg")
	w.Header().Set("cache-control", "private, max-age=300")
	w.WriteHeader(200)
	_, _ = w.Write(bytes)
}

// ── reschedule ────────────────────────────────────────────────────────────

func handleRescheduleReel(w http.ResponseWriter, r *http.Request, id string) {
	parsedBody := readJSONBody(r)
	if !parsedBody.OK {
		apiJSON(w, parsedBody.Status, map[string]any{"error": parsedBody.ErrorMsg})
		return
	}
	raw, ok := parsedBody.Value["publish_at"].(string)
	if !ok {
		apiJSON(w, 400, map[string]any{"error": "publish_at is required and must be a string."})
		return
	}

	reel, okR := reelOr500(w, id)
	if !okR {
		return
	}
	if reel == nil {
		apiJSON(w, 404, map[string]any{"error": "Not found"})
		return
	}
	if reel.Status != "scheduled" {
		apiJSON(w, 400, map[string]any{"error": fmt.Sprintf("Only scheduled reels can be rescheduled — this reel is %s.", reel.Status)})
		return
	}

	isVideoURL := reel.SourceURL != nil
	horizon := scheduleHorizonMs()
	if isVideoURL {
		horizon = videoURLHorizonMs()
	}
	v, ok2 := parsePublishAt(w, raw, horizon, isVideoURL, "publish_at must be in the future.")
	if !ok2 {
		return
	}

	if !rescheduleReel(appCtx, id, v) {
		apiJSON(w, 409, map[string]any{"error": "Concurrent modification, retry."})
		return
	}
	fresh, okR := reelOr500(w, id)
	if !okR {
		return
	}
	body := publicReel(fresh)
	body["note"] = fmt.Sprintf("Scheduled for %s.", isoMs(v)) // Date#toISOString (R4)
	apiJSON(w, 200, body)
}

// ── the server ────────────────────────────────────────────────────────────

var (
	reelPathRe       = regexp.MustCompile(`^/api/reels/([a-f0-9]{32})$`)
	reelRetryPathRe  = regexp.MustCompile(`^/api/reels/([a-f0-9]{32})/retry$`)
	reelSchedPathRe  = regexp.MustCompile(`^/api/reels/([a-f0-9]{32})/schedule$`)
	reelCoverPathRe  = regexp.MustCompile(`^/api/reels/([a-f0-9]{32})/cover$`)
	reelFramePathRe  = regexp.MustCompile(`^/api/reels/([a-f0-9]{32})/frame$`)
	igMediaDelPathRe = regexp.MustCompile(`^/api/instagram/media/(\d{1,30})$`)
	repliesPathRe    = regexp.MustCompile(`^/api/comments/(\d{1,30})/replies$`)
	hidePathRe       = regexp.MustCompile(`^/api/comments/(\d{1,30})/hide$`)
	commentPathRe    = regexp.MustCompile(`^/api/comments/(\d{1,30})$`)
)

func queryMap(r *http.Request) map[string]string {
	out := map[string]string{}
	for k, v := range r.URL.Query() {
		if len(v) > 0 {
			out[k] = v[0]
		}
	}
	return out
}

func peerOf(r *http.Request) *string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return nil
	}
	return &host
}

// reelGate: a reel on an account outside the caller's scope answers EXACTLY
// like a missing one.
// On the trial prefix (trial=true) a non-trial reel is just as "missing".
func reelGate(w http.ResponseWriter, agent, id string, change, trial bool) *Reel {
	reel, okR := reelOr500(w, id)
	if !okR {
		return nil
	}
	if reel == nil || !canSeeReel(agent, strVal(reel.Account)) || (trial && reel.TrialStrategy == nil) {
		apiJSON(w, 404, map[string]any{"error": "Not found"})
		return nil
	}
	if change && !canChangeReel(agent, strVal(reel.Account), strVal(reel.Uploader)) {
		notOwn(w)
		return nil
	}
	return reel
}

func startServer() *http.Server {
	_ = os.MkdirAll(config.VIDEOS_DIR, 0o755) //nolint:gosec // G301: mode must stay readable by older retained Go images sharing the volume
	mux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pathname := r.URL.EscapedPath()
		// /api/trial-reels/... shares every /api/reels/... branch below; trialRoute makes
		// the by-id gates and the list treat only trial reels as present.
		trialRoute := false
		if isTrialPath(pathname) {
			trialRoute = true
			pathname = "/api/reels" + strings.TrimPrefix(pathname, "/api/trial-reels")
		}
		peer := peerOf(r)
		// X12: Bun's idle timeout also covers a request whose body stalls.
		// Small bodies are read under this one deadline; uploads refresh it
		// on every read (newIdleReader).
		_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(httpIdleTimeout))

		// Shutting down: nothing new may start — reads and /v/ keep serving.
		if isShuttingDown() && strings.HasPrefix(pathname, "/api/") && r.Method != http.MethodGet && r.Method != http.MethodHead {
			apiJSON(w, 503, map[string]any{"error": "The service is restarting — retry in a minute.", "code": "shutting_down", "retry_after_s": 30},
				map[string]string{"Retry-After": "30"})
			return
		}

		defer func() {
			if rec := recover(); rec != nil {
				// H2 (R29, deliberate: no detail leaks): the detail goes to
				// the redacted log only; callers get a generic body.
				logError("[server] unhandled error on %s %s: %v", r.Method, pathname, rec)
				internalError(w)
			}
		}()
		if testRouteHook != nil {
			testRouteHook(r)
		}

		// external scheduler callbacks: their own gate and shutdown handling.
		if strings.HasPrefix(pathname, "/internal/plr/") {
			handlePlrRoute(w, r, pathname, peer)
			return
		}

		// ── public routes ─────────────────────────────────────────────
		if r.Method == http.MethodGet && pathname == "/healthz" {
			apiJSON(w, 200, map[string]any{
				"status": "ok", "service": config.SERVICE_NAME, "time": nowMs(),
				"ig_accounts": manifestStatus(),
			})
			return
		}
		if r.Method == http.MethodGet && pathname == "/healthz/sched" {
			if isShuttingDown() {
				apiJSON(w, 200, map[string]any{"draining": true})
				return
			}
			// Any DB error → 503, never a 500 or a masked 200: a broken DB IS a
			// stalled scheduler (X18).
			stalled := func() { apiJSON(w, 503, map[string]any{"stalled": true}) }
			lastTick, ok, err := getMetaE(appCtx, "scheduler_last_tick")
			if err != nil {
				stalled()
				return
			}
			if !ok {
				startedAt, ok2, err := getMetaE(appCtx, "scheduler_started_at")
				if err != nil {
					stalled()
					return
				}
				if !ok2 {
					apiJSON(w, 200, map[string]any{"tick_age_ms": nil})
					return
				}
				if nowMs()-parseInt64(startedAt) >= config.SCHEDULER_STALL_MS {
					apiJSON(w, 503, map[string]any{"stalled": true})
					return
				}
				apiJSON(w, 200, map[string]any{"tick_age_ms": nil})
				return
			}
			age := nowMs() - parseInt64(lastTick)
			if age > config.SCHEDULER_STALL_MS {
				apiJSON(w, 503, map[string]any{"stalled": true})
			} else {
				apiJSON(w, 200, map[string]any{"tick_age_ms": age})
			}
			return
		}
		if r.Method == http.MethodGet && (pathname == "/" || pathname == "") {
			serveStatic(w, "/")
			return
		}
		if r.Method == http.MethodGet && (pathname == "/app.js" || pathname == "/style.css" || pathname == "/util.js") {
			serveStatic(w, pathname)
			return
		}
		if r.Method == http.MethodGet && pathname == "/insights" {
			w.Header().Set("location", "/insights/")
			w.WriteHeader(301)
			return
		}
		if r.Method == http.MethodGet && pathname == "/insights/" {
			serveStatic(w, "/insights/index.html")
			return
		}
		if r.Method == http.MethodGet && (pathname == "/insights/app.js" || pathname == "/insights/style.css") {
			serveStatic(w, pathname)
			return
		}
		if r.Method == http.MethodGet && pathname == "/console" {
			w.Header().Set("location", "/console/")
			w.WriteHeader(301)
			return
		}
		if r.Method == http.MethodGet && pathname == "/console/" {
			serveStatic(w, "/console/index.html")
			return
		}
		if r.Method == http.MethodGet && (pathname == "/console/app.js" || pathname == "/console/style.css") {
			serveStatic(w, pathname)
			return
		}
		// API reference (R32, Go-only): the document, and the sandboxed read-only docs page.
		if r.Method == http.MethodGet && pathname == "/openapi.json" {
			serveOpenapi(w)
			return
		}
		if r.Method == http.MethodGet && pathname == "/docs" {
			w.Header().Set("location", "/docs/")
			w.WriteHeader(301)
			return
		}
		if r.Method == http.MethodGet && isDocsPath(pathname) {
			serveDocsFile(w, r, pathname)
			return
		}
		if r.Method == http.MethodGet && pathname == "/healthz/insights" {
			status, body := insightsHealth()
			apiJSON(w, status, body)
			return
		}
		if pathname == "/api/logs" {
			if r.Method != http.MethodGet {
				apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
				return
			}
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			if !isMaster(agent) {
				masterOnly(w)
				return
			}
			cursor := parseInt64(r.URL.Query().Get("cursor"))
			lines, next := logsSince(cursor, 250)
			apiJSON(w, 200, map[string]any{"lines": nonNil(lines), "next": next})
			return
		}
		if pathname == "/api/stats" {
			if r.Method != http.MethodGet {
				apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
				return
			}
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			if !isMaster(agent) {
				masterOnly(w)
				return
			}
			apiJSON(w, 200, reelStats(appCtx))
			return
		}
		if pathname == "/api/storage" {
			if r.Method != http.MethodGet {
				apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
				return
			}
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			if !isMaster(agent) {
				masterOnly(w)
				return
			}
			apiJSON(w, 200, storageReport())
			return
		}
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && strings.HasPrefix(pathname, "/v/") {
			serveVideoFile(w, r, pathname[3:])
			return
		}

		// ── agent API ─────────────────────────────────────────────────
		if pathname == "/api/reels" {
			if r.Method == http.MethodPost {
				agent, ok := authenticate(w, r, peer)
				if !ok {
					return
				}
				handleCreateReel(w, r, agent)
				return
			}
			if r.Method == http.MethodGet {
				agent, ok := authenticate(w, r, peer)
				if !ok {
					return
				}
				handleListReels(w, r, agent)
				return
			}
			apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
			return
		}

		if pathname == "/api/reels/scheduled" {
			if r.Method != http.MethodGet {
				apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
				return
			}
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			q := r.URL.Query()
			q.Set("status", "scheduled")
			r.URL.RawQuery = q.Encode()
			handleListReels(w, r, agent)
			return
		}

		if m := reelPathRe.FindStringSubmatch(pathname); m != nil {
			id := m[1]
			if r.Method == http.MethodGet {
				agent, ok := authenticate(w, r, peer)
				if !ok {
					return
				}
				reel := reelGate(w, agent, id, false, trialRoute)
				if reel == nil {
					return
				}
				apiJSON(w, 200, publicReel(reel))
				return
			}
			if r.Method == http.MethodDelete {
				agent, ok := authenticate(w, r, peer)
				if !ok {
					return
				}
				if reelGate(w, agent, id, true, trialRoute) == nil {
					return
				}
				force, ok := forceParam(w, r, agent)
				if !ok {
					return
				}
				handleDeleteReel(w, id, force)
				return
			}
			apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
			return
		}

		if m := reelRetryPathRe.FindStringSubmatch(pathname); m != nil {
			if r.Method != http.MethodPost {
				apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
				return
			}
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			retryID := m[1]
			row, okR := reelOr500(w, retryID)
			if !okR {
				return
			}
			if row == nil || !canSeeReel(agent, strVal(row.Account)) || (trialRoute && row.TrialStrategy == nil) {
				if trialRoute {
					apiJSON(w, 404, map[string]any{"error": "Not found"})
				} else {
					apiJSON(w, 400, map[string]any{"error": "not found"})
				}
				return
			}
			if !canChangeReel(agent, strVal(row.Account), strVal(row.Uploader)) {
				notOwn(w)
				return
			}
			target := resolveAccount(strVal(row.Account))
			if target.OK && target.Ctx != nil {
				if requireAccountToken(w, *target.Ctx) {
					return
				}
			}
			force, ok := forceParam(w, r, agent)
			if !ok {
				return
			}
			result := retryReel(retryID, force)
			if !result.OK {
				refusalResponse(w, result)
				return
			}
			fresh, okR := reelOr500(w, retryID)
			if !okR {
				return
			}
			body := publicReel(fresh)
			if result.Queued {
				body["note"] = "Retry queued: the account is already publishing. It starts when a slot frees."
			} else {
				body["note"] = "Retry started in background."
			}
			apiJSON(w, 202, body)
			return
		}

		if m := reelSchedPathRe.FindStringSubmatch(pathname); m != nil {
			if r.Method != http.MethodPost {
				apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
				return
			}
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			// No account gate: rescheduling is a DB-only operation.
			if reelGate(w, agent, m[1], true, trialRoute) == nil {
				return
			}
			handleRescheduleReel(w, r, m[1])
			return
		}

		if m := reelCoverPathRe.FindStringSubmatch(pathname); m != nil {
			if r.Method != http.MethodPost {
				apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
				return
			}
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			if reelGate(w, agent, m[1], true, trialRoute) == nil {
				return
			}
			handleSetCover(w, r, m[1])
			return
		}

		if m := reelFramePathRe.FindStringSubmatch(pathname); m != nil {
			if r.Method != http.MethodGet {
				apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
				return
			}
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			if reelGate(w, agent, m[1], false, trialRoute) == nil {
				return
			}
			handleFrame(w, r, m[1])
			return
		}

		if pathname == "/api/account" {
			if r.Method != http.MethodGet {
				apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
				return
			}
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			rawAccount := r.URL.Query().Get("account")
			if raw := r.URL.Query()["account"]; raw != nil && strings.TrimSpace(rawAccount) == "" {
				apiJSON(w, 400, map[string]any{"error": "account parameter is empty — omit it, or pass one of your accounts."})
				return
			}
			handleAccount(w, agent, strings.TrimSpace(rawAccount))
			return
		}

		// ── master: agent tokens (the console's backend) ─────────────
		if pathname == "/api/agents" || strings.HasPrefix(pathname, "/api/agents/") {
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			if !isMaster(agent) {
				masterOnly(w)
				return
			}
			handleAgentsRoute(w, r, pathname)
			return
		}

		if pathname == "/api/token/refresh" {
			if r.Method != http.MethodPost {
				apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
				return
			}
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			if !isMaster(agent) {
				apiJSON(w, 403, map[string]any{"error": "Only the master token may trigger a token refresh."})
				return
			}
			handleTokenRefresh(w, r)
			return
		}

		if m := igMediaDelPathRe.FindStringSubmatch(pathname); m != nil {
			if r.Method != http.MethodDelete {
				apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
				return
			}
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			commentResponse(w, handleDeleteIgMedia(queryMap(r), m[1], agent))
			return
		}

		// ── comments (live pass-through) ────────────────────────────────
		if pathname == "/api/comments" {
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			if r.Method == http.MethodGet {
				commentResponse(w, handleListComments(queryMap(r), agent))
				return
			}
			if r.Method == http.MethodPost {
				body := readJSONBody(r)
				if !body.OK {
					apiJSON(w, body.Status, map[string]any{"error": body.ErrorMsg})
					return
				}
				commentResponse(w, handleCreateComment(queryMap(r), body.Value, agent))
				return
			}
			apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
			return
		}
		if m := repliesPathRe.FindStringSubmatch(pathname); m != nil {
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			if r.Method == http.MethodGet {
				commentResponse(w, handleListReplies(m[1], queryMap(r), agent))
				return
			}
			if r.Method == http.MethodPost {
				body := readJSONBody(r)
				if !body.OK {
					apiJSON(w, body.Status, map[string]any{"error": body.ErrorMsg})
					return
				}
				commentResponse(w, handleCreateReply(m[1], queryMap(r), body.Value, agent))
				return
			}
			apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
			return
		}
		if m := hidePathRe.FindStringSubmatch(pathname); m != nil {
			if r.Method != http.MethodPost {
				apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
				return
			}
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			body := readJSONBody(r)
			if !body.OK {
				apiJSON(w, body.Status, map[string]any{"error": body.ErrorMsg})
				return
			}
			commentResponse(w, handleHideComment(m[1], queryMap(r), body.Value, agent))
			return
		}
		if m := commentPathRe.FindStringSubmatch(pathname); m != nil {
			if r.Method != http.MethodDelete {
				apiJSON(w, 405, map[string]any{"error": "Method not allowed"})
				return
			}
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			if !isMaster(agent) {
				apiJSON(w, 403, map[string]any{"error": "Only the master token may delete comments."})
				return
			}
			commentResponse(w, handleDeleteComment(m[1], queryMap(r), agent))
			return
		}

		// ── insights API ─────────────────────────────────────────────
		if pathname == "/api/insights" {
			w.Header().Set("location", "/api/insights/")
			w.WriteHeader(301)
			return
		}
		if strings.HasPrefix(pathname, "/api/insights/") {
			agent, ok := authenticate(w, r, peer)
			if !ok {
				return
			}
			state := insightsState()
			if state != "on" {
				body := map[string]any{"error": fmt.Sprintf("insights %s", string(state))}
				if reason := insightsReason(); reason != "" {
					body["reason"] = reason
				}
				apiJSON(w, 503, body)
				return
			}
			handleInsightsAPI(w, r, "/api/"+strings.TrimPrefix(pathname, "/api/insights/"), agent)
			return
		}

		apiJSON(w, 404, map[string]any{"error": "Not found"})
	})

	return &http.Server{
		Addr:              fmt.Sprintf(":%d", config.PORT),
		Handler:           mux,
		ReadHeaderTimeout: 30 * time.Second,
		// POST /api/token/refresh awaits the refresh cycle (worst case ≈31s)
		// to return the outcome; 120 s also outlives external scheduler's 90 s
		// keep-alive.
		IdleTimeout:    120 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}
}

// reelOr500 reads a reel for a handler. A DB fault answers the generic 500 and
// returns ok=false (getReel throws on a DB fault, which the catch-all turns into a 500; X18).
// A missing reel returns (nil, true) so the caller keeps its own 404/400 answer.
func reelOr500(w http.ResponseWriter, id string) (*Reel, bool) {
	r, err := getReelE(appCtx, id)
	if err != nil {
		logError("[api] reel %s read failed: %s", id, redact(err.Error()))
		internalError(w)
		return nil, false
	}
	return r, true
}
