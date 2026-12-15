package app

// Comments API — a live pass-through to the Graph
// API (no storage). Handlers are HTTP-agnostic and return {Status, Body}.
// Writes are NEVER retried (a comment is not idempotent at Meta): any write
// whose outcome Meta did not confirm answers 504.

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
)

type CommentResult struct {
	Status int
	Body   map[string]any
}

var reelIDRe = regexp.MustCompile(`^[a-f0-9]{32}$`)
var mediaIDRe = regexp.MustCompile(`^\d{1,30}$`)

const maxMessageChars = 2200
const maxAfterChars = 512

func commentFail(status int, body map[string]any) CommentResult {
	return CommentResult{Status: status, Body: body}
}

// ── input validation ───────────────────────────────────────────────────────

func validateMessage(v any) (string, *CommentResult) {
	s, ok := v.(string)
	if !ok {
		r := commentFail(400, map[string]any{"error": "message is required (a string)."})
		return "", &r
	}
	message := strings.TrimSpace(s)
	if message == "" {
		r := commentFail(400, map[string]any{"error": "message is empty."})
		return "", &r
	}
	// UTF-16 code units, as JavaScript's `message.length` (X6).
	if n := utf16Len(message); n > maxMessageChars {
		r := commentFail(400, map[string]any{"error": fmt.Sprintf("message is %d characters; Instagram allows at most %d.", n, maxMessageChars)})
		return "", &r
	}
	return message, nil
}

func parseCommentLimit(raw string) (int64, *CommentResult) {
	if strings.TrimSpace(raw) == "" {
		return 25, nil
	}
	// Number(raw) must be an integer 1–50 ("05", "5.0", " 5 " pass; R13).
	f := igJSNumber(raw)
	if !igIsInteger(f) || f < 1 || f > 50 {
		r := commentFail(400, map[string]any{"error": "limit must be an integer 1–50."})
		return 0, &r
	}
	return int64(f), nil
}

func parseCommentAfter(raw string) (string, *CommentResult) {
	if strings.TrimSpace(raw) == "" {
		return "", nil
	}
	if len(raw) > maxAfterChars {
		r := commentFail(400, map[string]any{"error": "after is not a valid cursor."})
		return "", &r
	}
	return raw, nil
}

// pickAccount: `account` may come from the query OR the body — never both.
func pickAccount(queryAccount *string, bodyAccount any) (*string, *CommentResult) {
	if queryAccount != nil && strings.TrimSpace(*queryAccount) == "" {
		r := commentFail(400, map[string]any{"error": "account parameter is empty — omit it, or pass one of your accounts."})
		return nil, &r
	}
	if queryAccount != nil && isPresent(bodyAccount) {
		r := commentFail(400, map[string]any{"error": "pass account once (query or body, not both)."})
		return nil, &r
	}
	if bodyAccount != nil {
		s, ok := bodyAccount.(string)
		if !ok {
			r := commentFail(400, map[string]any{"error": "account must be a string."})
			return nil, &r
		}
		if strings.TrimSpace(s) == "" {
			r := commentFail(400, map[string]any{"error": "account is empty — omit it, or pass one of your accounts."})
			return nil, &r
		}
		trimmed := strings.TrimSpace(s)
		return &trimmed, nil
	}
	if queryAccount != nil {
		trimmed := strings.TrimSpace(*queryAccount)
		return &trimmed, nil
	}
	return nil, nil
}

// ── account + target resolution ────────────────────────────────────────────

func commentsDisconnected(ctx IgAccountContext) CommentResult {
	return commentFail(503, disconnectedBody(ctx))
}

func accountCtxFrom(agent string, queryAccount *string, bodyAccount any) (*IgAccountContext, *CommentResult) {
	slug, errRes := pickAccount(queryAccount, bodyAccount)
	if errRes != nil {
		return nil, errRes
	}
	return resolveCommentAccountCtx(agent, slug)
}

func resolveCommentAccountCtx(agent string, slug *string) (*IgAccountContext, *CommentResult) {
	s := ""
	if slug != nil {
		s = *slug
	}
	target := resolveAccountFor(agent, s)
	if !target.OK {
		body := map[string]any{"error": target.Error}
		if target.Hint != "" {
			body["hint"] = target.Hint
		}
		status := target.Status
		if status == 0 {
			status = 400
		}
		r := commentFail(status, body)
		return nil, &r
	}
	if !hasIgToken(target.Ctx.TokenAccountCtx) {
		r := commentsDisconnected(*target.Ctx)
		return nil, &r
	}
	return target.Ctx, nil
}

type commentTarget struct {
	Ctx     IgAccountContext
	MediaID string
}

func resolveCommentTarget(agent string, reelID, mediaID any, account *string) (*commentTarget, *CommentResult) {
	hasReel := isPresent(reelID)
	hasMedia := isPresent(mediaID)
	if hasReel == hasMedia {
		return nil, &CommentResult{400, map[string]any{"error": "pass exactly one of reel_id or media_id."}}
	}

	if hasMedia {
		s, ok := mediaID.(string)
		if !ok {
			return nil, &CommentResult{400, map[string]any{"error": "media_id must be a string."}}
		}
		id := strings.TrimSpace(s)
		if !mediaIDRe.MatchString(id) {
			return nil, &CommentResult{400, map[string]any{"error": "media_id must be a numeric Instagram media id."}}
		}
		ctx, errRes := resolveCommentAccountCtx(agent, account)
		if errRes != nil {
			return nil, errRes
		}
		if owned := verifyMediaOwner(agent, *ctx, id); owned != nil {
			return nil, owned
		}
		return &commentTarget{Ctx: *ctx, MediaID: id}, nil
	}

	reelIDStr, _ := reelID.(string)
	reelIDStr = strings.TrimSpace(reelIDStr)
	if !reelIDRe.MatchString(reelIDStr) {
		return nil, &CommentResult{400, map[string]any{"error": "reel_id must be a reel-drop reel id (32 hex)."}}
	}
	reel := getReel(appCtx, reelIDStr)
	if reel == nil || !canSeeReel(agent, strVal(reel.Account)) {
		return nil, &CommentResult{404, map[string]any{"error": "Not found"}}
	}
	if reel.Status == "deleted" {
		return nil, &CommentResult{409, map[string]any{"error": "reel was deleted."}}
	}
	if reel.IgMediaID == nil {
		return nil, &CommentResult{409, map[string]any{"error": fmt.Sprintf("reel is %s, not on Instagram.", reel.Status)}}
	}
	if account != nil && *account != strVal(reel.Account) {
		return nil, &CommentResult{400, map[string]any{"error": fmt.Sprintf("reel %s belongs to account %q, not %q.", reelIDStr, strVal(reel.Account), *account)}}
	}
	target := resolveAccount(strVal(reel.Account))
	if !target.OK {
		if target.Status == 503 {
			return nil, &CommentResult{503, map[string]any{"error": target.Error}}
		}
		return nil, &CommentResult{409, map[string]any{"error": fmt.Sprintf("account %q is no longer configured.", strVal(reel.Account))}}
	}
	ctx := target.Ctx
	if !hasIgToken(ctx.TokenAccountCtx) {
		r := commentsDisconnected(*ctx)
		return nil, &r
	}
	edgeMediaID, errRes := edgeIDForReel(*ctx, reel)
	if errRes != nil {
		return nil, errRes
	}
	return &commentTarget{Ctx: *ctx, MediaID: edgeMediaID}, nil
}

// edgeIDForReel: the Graph media id comments address for a reel-drop reel.
func edgeIDForReel(ctx IgAccountContext, reel *Reel) (string, *CommentResult) {
	if ctx.Login == LoginFacebook {
		return *reel.IgMediaID, nil
	}
	if reel.IgEdgeMediaID != nil && *reel.IgEdgeMediaID != "" {
		return *reel.IgEdgeMediaID, nil
	}
	reelLite := ReelLite{Permalink: reel.Permalink, Caption: reel.Caption, PublishedAt: reel.PublishedAt}

	// Tier 2: the insights poller's media rows for this account.
	if insightsState() == InsightsOn {
		if row := igGetActiveAccountBySlug(ctx.Slug); row != nil {
			var medias []MediaLite
			for _, m := range igListRecentMediaRows(row.ID, 200) {
				ts := m.Timestamp
				medias = append(medias, MediaLite{ID: m.EdgeMediaID, Permalink: m.Permalink, Caption: m.Caption, TimestampMs: ts, MediaProductType: m.MediaProductType})
			}
			if hit := matchMediaForOwnReel(ctx.Slug, reel.ID, reelLite, medias); hit != nil {
				setReelEdgeMediaID(appCtx, reel.ID, hit.Media.ID)
				return hit.Media.ID, nil
			}
		}
	}

	// Tier 3: one page of the account's recent media, live.
	recent, errRes := commentRead(ctx, func() ([]RecentMediaItem, error) {
		account, err := getAccount(ctx)
		if err != nil {
			return nil, err
		}
		return listRecentMedia(ctx, account.ID, 50)
	})
	if errRes != nil {
		return "", errRes
	}
	var medias []MediaLite
	for _, m := range recent {
		medias = append(medias, MediaLite{ID: m.ID, Permalink: m.Permalink, Caption: m.Caption, TimestampMs: m.TimestampMs, MediaProductType: m.MediaProductType})
	}
	if hit := matchMediaForOwnReel(ctx.Slug, reel.ID, reelLite, medias); hit != nil {
		setReelEdgeMediaID(appCtx, reel.ID, hit.Media.ID)
		return hit.Media.ID, nil
	}
	return "", &CommentResult{409, map[string]any{"error": "the reel was not found among the account's 50 most recent posts — pass media_id instead."}}
}

// ── ownership (scope checks for facebook-login accounts) ───────────────────

const ownedTTLMs = 24 * 3_600_000
const ownNameOkMs = 10 * 60_000
const ownNameRetryMs = 60_000
const lruMax = 1000

var (
	ownershipMu     sync.Mutex
	ownedMedia      = map[string]int64{} // slug:mediaId → verified at
	ownedMediaOrder []string
	commentToMedia  = map[string]string{}
	ctmOrder        []string
	ownNames        = map[string]struct {
		name          *string
		nextRefreshAt int64
	}{}
)

// lruTouch: delete + set: a set moves the key to the back; the
// front (least recently set) is evicted past lruMax (R12). Caller holds ownershipMu.
func lruTouch(order []string, key string, existed bool) []string {
	if existed {
		for i, k := range order {
			if k == key {
				order = append(order[:i:i], order[i+1:]...)
				break
			}
		}
	}
	return append(order, key)
}

func lruSetOwned(key string, value int64) {
	ownershipMu.Lock()
	defer ownershipMu.Unlock()
	_, existed := ownedMedia[key]
	ownedMediaOrder = lruTouch(ownedMediaOrder, key, existed)
	ownedMedia[key] = value
	if len(ownedMediaOrder) > lruMax {
		delete(ownedMedia, ownedMediaOrder[0])
		ownedMediaOrder = ownedMediaOrder[1:]
	}
}

func lruSetCtm(key, value string) {
	ownershipMu.Lock()
	defer ownershipMu.Unlock()
	_, existed := commentToMedia[key]
	ctmOrder = lruTouch(ctmOrder, key, existed)
	commentToMedia[key] = value
	if len(ctmOrder) > lruMax {
		delete(commentToMedia, ctmOrder[0])
		ctmOrder = ctmOrder[1:]
	}
}

// ownNameRefresh: one in-flight username refresh per account, shared by
// concurrent callers (R24).
type ownNameRefresh struct {
	done   chan struct{}
	result *string
}

var ownNameRefreshes = map[string]*ownNameRefresh{}

func needsOwnershipCheck(agent string, ctx IgAccountContext) bool {
	return !isMaster(agent) && ctx.Login == LoginFacebook
}

func ownedRecently(ctx IgAccountContext, mediaID string) bool {
	ownershipMu.Lock()
	defer ownershipMu.Unlock()
	at, ok := ownedMedia[ctx.Slug+":"+mediaID]
	return ok && nowMs()-at < ownedTTLMs
}

// ownUsername: the account's own username (cached; refreshed ≤ every 10 min
// on success, 60 s after a failure).
func ownUsername(ctx IgAccountContext, force bool) *string {
	now := nowMs()
	ownershipMu.Lock()
	state, ok := ownNames[ctx.Slug]
	if !ok {
		var name *string
		if info := cachedAccountInfo(ctx); info != nil && info.Username != "" {
			n := info.Username
			name = &n
		}
		state = struct {
			name          *string
			nextRefreshAt int64
		}{name, 0}
		ownNames[ctx.Slug] = state
	}
	if state.name != nil && !force {
		ownershipMu.Unlock()
		return state.name
	}
	if pending := ownNameRefreshes[ctx.Slug]; pending != nil {
		ownershipMu.Unlock()
		<-pending.done // concurrent mismatches share ONE refresh
		return pending.result
	}
	if now < state.nextRefreshAt {
		ownershipMu.Unlock()
		return state.name
	}
	prev := state.name
	state.name = prev
	state.nextRefreshAt = now + ownNameRetryMs
	ownNames[ctx.Slug] = state
	pending := &ownNameRefresh{done: make(chan struct{}), result: prev}
	ownNameRefreshes[ctx.Slug] = pending
	ownershipMu.Unlock()
	defer func() {
		ownershipMu.Lock()
		delete(ownNameRefreshes, ctx.Slug)
		ownershipMu.Unlock()
		close(pending.done)
	}()

	r, errRes := commentRead(ctx, func() (*string, error) {
		id := ctx.IgUserID
		if id == "" {
			if info := cachedAccountInfo(ctx); info != nil {
				id = info.ID
			}
		}
		if id == "" {
			account, err := getAccount(ctx)
			if err != nil {
				return nil, err
			}
			id = account.ID
		}
		return objectUsername(ctx, id)
	})
	if errRes == nil && r != nil {
		ownershipMu.Lock()
		ownNames[ctx.Slug] = struct {
			name          *string
			nextRefreshAt int64
		}{r, nowMs() + ownNameOkMs}
		ownershipMu.Unlock()
		pending.result = r
		return r
	}
	return prev
}

func sameName(a, b *string) bool {
	return a != nil && b != nil && strings.EqualFold(*a, *b)
}

// ownerMatches: nil = owned; else the response to return.
func ownerMatches(ctx IgAccountContext, mediaID string, username *string) *CommentResult {
	own := ownUsername(ctx, false)
	if own == nil {
		return &CommentResult{502, map[string]any{"error": "could not verify ownership — retry later."}}
	}
	if !sameName(own, username) {
		own = ownUsername(ctx, true)
		if !sameName(own, username) {
			return &CommentResult{404, map[string]any{"error": "Not found"}}
		}
	}
	lruSetOwned(ctx.Slug+":"+mediaID, nowMs())
	return nil
}

func verifyMediaOwner(agent string, ctx IgAccountContext, mediaID string) *CommentResult {
	if !needsOwnershipCheck(agent, ctx) || ownedRecently(ctx, mediaID) {
		return nil
	}
	username, errRes := commentRead(ctx, func() (*string, error) {
		return objectUsername(ctx, mediaID)
	})
	if errRes != nil {
		return errRes
	}
	return ownerMatches(ctx, mediaID, username)
}

func verifyCommentOwner(agent string, ctx IgAccountContext, commentID string) *CommentResult {
	if !needsOwnershipCheck(agent, ctx) {
		return nil
	}
	key := ctx.Slug + ":" + commentID
	ownershipMu.Lock()
	cachedMediaID, ok := commentToMedia[key]
	ownershipMu.Unlock()
	if ok {
		return verifyMediaOwner(agent, ctx, cachedMediaID)
	}
	mediaID, username, errRes := func() (string, *string, *CommentResult) {
		type out struct {
			mid string
			un  *string
		}
		r, errRes := commentRead(ctx, func() (out, error) {
			mid, un, err := commentMedia(ctx, commentID)
			return out{mid, un}, err
		})
		if errRes != nil {
			return "", nil, errRes
		}
		return r.mid, r.un, nil
	}()
	if errRes != nil {
		return errRes
	}
	if mediaID == "" {
		logWarn("[comments] comment %s: Graph returned no media — refusing (cannot verify ownership)", commentID)
		return &CommentResult{404, map[string]any{"error": "Not found"}}
	}
	lruSetCtm(key, mediaID)
	if ownedRecently(ctx, mediaID) {
		return nil
	}
	return ownerMatches(ctx, mediaID, username)
}

// ── limiters ───────────────────────────────────────────────────────────────

var (
	commentLimiterMu sync.Mutex
	commentWrites    = map[string][]int64{}
	commentReads     = map[string][]int64{}
)

// tryAcquireComment: 0 = acquired; >0 = retry after (s).
func tryAcquireComment(window map[string][]int64, ctx IgAccountContext, limit int64) int64 {
	now := nowMs()
	commentLimiterMu.Lock()
	defer commentLimiterMu.Unlock()
	var recent []int64
	for _, t := range window[ctx.Key] {
		if now-t < 60_000 {
			recent = append(recent, t)
		}
	}
	if int64(len(recent)) >= limit {
		window[ctx.Key] = recent
		oldest := recent[0]
		retry := (oldest + 60_000 - now + 999) / 1000
		if retry < 1 {
			retry = 1
		}
		return retry
	}
	recent = append(recent, now)
	window[ctx.Key] = recent
	return 0
}

// ── Graph error mapping ────────────────────────────────────────────────────

func requiredScopes(ctx IgAccountContext) []string {
	if ctx.Login == LoginInstagram {
		return []string{"instagram_business_manage_comments"}
	}
	return []string{"instagram_manage_comments", "pages_read_engagement"}
}

type graphErrorResult struct {
	Res   CommentResult
	Retry bool
}

// graphError: map a Graph failure. First match wins. Writes never retry.
func graphError(err error, ctx IgAccountContext, kind string) graphErrorResult {
	unconfirmed := func() graphErrorResult {
		if kind == "write" {
			return graphErrorResult{commentFail(504, map[string]any{"error": "Instagram did not confirm the outcome.", "hint": "may have been applied — GET before retrying"}), false}
		}
		return graphErrorResult{commentFail(504, map[string]any{"error": "Instagram did not answer in time."}), false}
	}
	var ie *InstagramError
	if isTimeoutError(err) || !asError(err, &ie) {
		return unconfirmed()
	}
	httpStatus := int64(0)
	if ie.HTTPStatus != nil {
		httpStatus = int64(*ie.HTTPStatus)
	}
	code := int64(-1)
	if ie.Code != nil {
		code = *ie.Code
	}
	if httpStatus >= 500 || code == 1 || code == 2 {
		return unconfirmed()
	}
	if code == 190 {
		result := readoptOnInvalid(ctx, "190")
		return graphErrorResult{commentFail(503, map[string]any{
			"error":          fmt.Sprintf("Instagram account %q is disconnected (token rejected).", ctx.Slug),
			"vault_key":      vaultKeyLabel(ctx.TokenKey),
			"token_reloaded": result == "adopted",
		}), kind == "read" && result == "adopted"}
	}
	if code == 368 {
		return graphErrorResult{commentFail(429, map[string]any{"blocked": true, "error": redact(ie.Message)}), false}
	}
	if (code > 0 && rateLimitCodes[code]) || httpStatus == 429 {
		minutes := int64(0)
		for _, b := range ie.Buc {
			if b.EstimatedTimeToRegainAccess != nil && *b.EstimatedTimeToRegainAccess > minutes {
				minutes = *b.EstimatedTimeToRegainAccess
			}
		}
		retryAfter := int64(60)
		if minutes > 0 {
			retryAfter = minutes * 60
		}
		return graphErrorResult{commentFail(429, map[string]any{"error": redact(ie.Message), "retry_after_s": retryAfter}), false}
	}
	if code == 10 || code == 200 {
		result := readoptOnInvalid(ctx, "scope")
		return graphErrorResult{commentFail(403, map[string]any{
			"error":           fmt.Sprintf("missing permission or object not owned by account %q", ctx.Slug),
			"required_scopes": requiredScopes(ctx),
			"token_reloaded":  result == "adopted",
			"hint":            "after re-granting scopes, write the new token to the vault — it is re-read on the next 403 (≤1/h) or at restart",
			"meta":            redact(ie.Message),
		}), false}
	}
	if code == 100 {
		if ie.Kind == IgWrongIDSpace {
			return graphErrorResult{commentFail(404, map[string]any{"error": fmt.Sprintf("not found for account %q (wrong account or id)", ctx.Slug)}), false}
		}
		return graphErrorResult{commentFail(400, map[string]any{"error": redact(ie.Message)}), false}
	}
	if kind == "read" {
		return graphErrorResult{commentFail(502, map[string]any{"error": redact(ie.Message)}), false}
	}
	return unconfirmed()
}

// commentRead: a read with the one allowed retry (after a 190 adopted a new token).
func commentRead[T any](ctx IgAccountContext, fn func() (T, error)) (T, *CommentResult) {
	var zero T
	if retryAfter := tryAcquireComment(commentReads, ctx, config.COMMENTS_READS_PER_MIN); retryAfter > 0 {
		return zero, &CommentResult{429, map[string]any{"error": fmt.Sprintf("comment read limit reached for account %q.", ctx.Slug), "retry_after_s": retryAfter}}
	}
	value, err := fn()
	if err == nil {
		return value, nil
	}
	mapped := graphError(err, ctx, "read")
	if !mapped.Retry {
		return zero, &mapped.Res
	}
	value, err = fn()
	if err == nil {
		return value, nil
	}
	mapped2 := graphError(err, ctx, "read")
	return zero, &mapped2.Res
}

// commentWrite: limiter, exactly one Graph call, audit line, no retry.
func commentWrite[T any](ctx IgAccountContext, agent, action, target string, fn func() (T, error), ok func(T) CommentResult) CommentResult {
	if retryAfter := tryAcquireComment(commentWrites, ctx, config.COMMENTS_WRITES_PER_MIN); retryAfter > 0 {
		return commentFail(429, map[string]any{"error": fmt.Sprintf("comment write limit reached for account %q.", ctx.Slug), "retry_after_s": retryAfter})
	}
	var res CommentResult
	value, err := fn()
	if err != nil {
		res = graphError(err, ctx, "write").Res
	} else {
		res = ok(value)
	}
	outcome := itoa(int64(res.Status))
	if id, okID := res.Body["id"]; okID {
		outcome = fmt.Sprintf("%v", id)
	}
	logInfo("[comments] agent=%s account=%s action=%s target=%s → %s", agent, ctx.Slug, action, target, outcome)
	return res
}

// ── handlers ───────────────────────────────────────────────────────────────

// handleListComments: GET /api/comments?media_id|reel_id&account&limit&after&replies=1
func handleListComments(q map[string]string, agent string) CommentResult {
	limit, errRes := parseCommentLimit(q["limit"])
	if errRes != nil {
		return *errRes
	}
	after, errRes := parseCommentAfter(q["after"])
	if errRes != nil {
		return *errRes
	}
	var acct *string
	if v, ok := q["account"]; ok {
		acct = &v
	}
	slug, pickErr := pickAccount(acct, nil)
	if pickErr != nil {
		return *pickErr
	}
	var reelID, mediaID any
	if v, ok := q["reel_id"]; ok && v != "" {
		reelID = v
	}
	if v, ok := q["media_id"]; ok && v != "" {
		mediaID = v
	}
	t, resErr := resolveCommentTarget(agent, reelID, mediaID, slug)
	if resErr != nil {
		return *resErr
	}
	withReplies := q["replies"] == "1" || q["replies"] == "true"
	page, readErr := commentRead(t.Ctx, func() (IgCommentPage, error) {
		return listComments(t.Ctx, t.MediaID, limit, after, withReplies)
	})
	if readErr != nil {
		return *readErr
	}
	return CommentResult{200, map[string]any{
		"account": t.Ctx.Slug, "media_id": t.MediaID,
		"comments": nonNil(page.Data), "paging": map[string]any{"after": page.After},
	}}
}

// handleCreateComment: POST /api/comments {media_id|reel_id, message, account?}
func handleCreateComment(q map[string]string, body map[string]any, agent string) CommentResult {
	message, msgErr := validateMessage(body["message"])
	if msgErr != nil {
		return *msgErr
	}
	var acct *string
	if v, ok := q["account"]; ok {
		acct = &v
	}
	slug, pickErr := pickAccount(acct, body["account"])
	if pickErr != nil {
		return *pickErr
	}
	t, resErr := resolveCommentTarget(agent, body["reel_id"], body["media_id"], slug)
	if resErr != nil {
		return *resErr
	}
	return commentWrite(t.Ctx, agent, "comment", t.MediaID,
		func() (string, error) { return createCommentGraph(t.Ctx, t.MediaID, message) },
		func(id string) CommentResult {
			return CommentResult{201, map[string]any{"id": id, "account": t.Ctx.Slug, "media_id": t.MediaID}}
		})
}

// handleListReplies: GET /api/comments/:id/replies?account&limit&after
func handleListReplies(commentID string, q map[string]string, agent string) CommentResult {
	limit, errRes := parseCommentLimit(q["limit"])
	if errRes != nil {
		return *errRes
	}
	after, errRes := parseCommentAfter(q["after"])
	if errRes != nil {
		return *errRes
	}
	var acct *string
	if v, ok := q["account"]; ok {
		acct = &v
	}
	ctx, resErr := accountCtxFrom(agent, acct, nil)
	if resErr != nil {
		return *resErr
	}
	if owned := verifyCommentOwner(agent, *ctx, commentID); owned != nil {
		return *owned
	}
	page, readErr := commentRead(*ctx, func() (IgCommentPage, error) {
		return listRepliesGraph(*ctx, commentID, limit, after)
	})
	if readErr != nil {
		return *readErr
	}
	return CommentResult{200, map[string]any{
		"account": ctx.Slug, "comment_id": commentID,
		"replies": nonNil(page.Data), "paging": map[string]any{"after": page.After},
	}}
}

// handleCreateReply: POST /api/comments/:id/replies {message, account?}
func handleCreateReply(commentID string, q map[string]string, body map[string]any, agent string) CommentResult {
	message, msgErr := validateMessage(body["message"])
	if msgErr != nil {
		return *msgErr
	}
	var acct *string
	if v, ok := q["account"]; ok {
		acct = &v
	}
	ctx, resErr := accountCtxFrom(agent, acct, body["account"])
	if resErr != nil {
		return *resErr
	}
	if owned := verifyCommentOwner(agent, *ctx, commentID); owned != nil {
		return *owned
	}
	return commentWrite(*ctx, agent, "reply", commentID,
		func() (string, error) { return createReplyGraph(*ctx, commentID, message) },
		func(id string) CommentResult {
			return CommentResult{201, map[string]any{"id": id, "account": ctx.Slug, "parent_id": commentID}}
		})
}

// handleHideComment: POST /api/comments/:id/hide {hidden, account?}
func handleHideComment(commentID string, q map[string]string, body map[string]any, agent string) CommentResult {
	hidden, ok := body["hidden"].(bool)
	if !ok {
		return commentFail(400, map[string]any{"error": "hidden must be true or false."})
	}
	var acct *string
	if v, ok := q["account"]; ok {
		acct = &v
	}
	ctx, resErr := accountCtxFrom(agent, acct, body["account"])
	if resErr != nil {
		return *resErr
	}
	if owned := verifyCommentOwner(agent, *ctx, commentID); owned != nil {
		return *owned
	}
	action := "unhide"
	if hidden {
		action = "hide"
	}
	return commentWrite(*ctx, agent, action, commentID,
		func() (bool, error) { return true, setCommentHidden(*ctx, commentID, hidden) },
		func(bool) CommentResult {
			return CommentResult{200, map[string]any{"id": commentID, "hidden": hidden}}
		})
}

// handleDeleteComment: DELETE /api/comments/:id?account (master only).
func handleDeleteComment(commentID string, q map[string]string, agent string) CommentResult {
	var acct *string
	if v, ok := q["account"]; ok {
		acct = &v
	}
	ctx, resErr := accountCtxFrom(agent, acct, nil)
	if resErr != nil {
		return *resErr
	}
	return commentWrite(*ctx, agent, "delete", commentID,
		func() (bool, error) { return true, deleteCommentGraph(*ctx, commentID) },
		func(bool) CommentResult {
			return CommentResult{200, map[string]any{"id": commentID, "deleted": true}}
		})
}

var _ = sort.Strings // (kept for parity helpers)
