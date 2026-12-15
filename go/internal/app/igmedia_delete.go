package app

import (
	"fmt"
	"strings"
)

// DELETE /api/instagram/media/:media_id?account=<slug>&confirm=<media_id>
//
// Removes ONE reel from the connected Instagram account by its Instagram media id,
// whether or not it was posted through reel-drop. A reel-drop record that carries the
// same media id is marked deleted too. Unlike DELETE /api/reels/:id this never touches
// a publish: it only deletes something that already exists on the page.

const igMediaDeletesPerMin = 10

var mediaDeletes = map[string][]int64{} // account key → delete times (guarded by commentLimiterMu)

func handleDeleteIgMedia(q map[string]string, mediaID, agent string) CommentResult {
	if !mediaIDRe.MatchString(mediaID) {
		return CommentResult{400, map[string]any{"error": "media_id must be a numeric Instagram media id."}}
	}
	// The id appears in the path AND in ?confirm=, so a stale or mistyped id cannot delete a post.
	if q["confirm"] != mediaID {
		return CommentResult{400, map[string]any{
			"error": "pass ?confirm=<media_id> with the same id to confirm this delete.",
			"code":  "confirm_required",
		}}
	}
	var acct *string
	if v, ok := q["account"]; ok {
		acct = &v
	}
	ctx, errRes := accountCtxFrom(agent, acct, nil)
	if errRes != nil {
		return *errRes
	}
	// Instagram's media delete is a Facebook Login feature only.
	if ctx.Login != LoginFacebook {
		return CommentResult{409, map[string]any{
			"error":   fmt.Sprintf("account %q is connected through Instagram Login, which cannot delete posts through the API — delete it in the Instagram app.", ctx.Slug),
			"code":    "delete_unsupported_login",
			"account": ctx.Slug,
		}}
	}
	if retryAfter := tryAcquireComment(mediaDeletes, *ctx, igMediaDeletesPerMin); retryAfter > 0 {
		return CommentResult{429, map[string]any{"error": fmt.Sprintf("delete limit reached for account %q.", ctx.Slug), "retry_after_s": retryAfter}}
	}

	// One read: owner and kind. An unreadable or foreign id never reaches the delete.
	type info struct{ user, kind *string }
	got, readErr := commentRead(*ctx, func() (info, error) {
		u, k, err := mediaInfo(*ctx, mediaID)
		return info{u, k}, err
	})
	if readErr != nil {
		return *readErr
	}
	// Master too: a system-user token can see sibling accounts' media.
	if bad := ownerMatches(*ctx, mediaID, got.user); bad != nil {
		return *bad
	}
	if got.kind == nil || !strings.EqualFold(*got.kind, "REELS") {
		shown := "unknown"
		if got.kind != nil {
			shown = *got.kind
		}
		return CommentResult{409, map[string]any{
			"error":              "only reels can be deleted here (this media is not a reel).",
			"code":               "not_a_reel",
			"media_product_type": shown,
		}}
	}

	// Local records for this media: refuse while one is mid-publish.
	all, dbErr := reelsByMediaID(appCtx, mediaID)
	if dbErr != nil {
		logError("[ig-delete] reading local reels for media %s failed: %s", mediaID, redact(dbErr.Error()))
		return CommentResult{500, map[string]any{"error": "Internal error"}}
	}
	var rows []*Reel
	for _, r := range all {
		if r.Account == nil || *r.Account == ctx.Slug { // never touch another account's rows
			rows = append(rows, r)
		}
	}
	for _, r := range rows {
		if isReelActive(r.ID) {
			return CommentResult{409, map[string]any{"error": "Publish is in flight. Wait for a terminal status before deleting."}}
		}
	}

	ok, delErr := deleteMediaE(*ctx, mediaID)
	logInfo("[ig-delete] agent=%s account=%s media=%s → %t err=%t", agent, ctx.Slug, mediaID, ok, delErr != nil)
	if delErr != nil {
		// A timeout or 5xx may have been applied: 504 "may have been applied", never "nothing changed".
		return graphError(delErr, *ctx, "write").Res
	}
	if !ok {
		return CommentResult{502, map[string]any{
			"error":                  "Instagram did not delete the post (the token may lack instagram_manage_contents, or Instagram refused). Nothing changed here.",
			"code":                   "instagram_delete_failed",
			"media_id":               mediaID,
			"account":                ctx.Slug,
			"deleted_from_instagram": false,
		}}
	}

	var reelIDs, unmarked []string
	for _, r := range rows {
		if markReelDeleted(appCtx, r.ID, true, nil) {
			reelIDs = append(reelIDs, r.ID)
			if r.StoredName != nil {
				removeFileIfReleased(r.ID, *r.StoredName, []string{"deleted"})
			}
		} else {
			unmarked = append(unmarked, r.ID)
			logWarn("[ig-delete] media %s deleted on Instagram but local reel %s could not be marked deleted", mediaID, r.ID)
		}
	}
	body := map[string]any{
		"account":                ctx.Slug,
		"media_id":               mediaID,
		"deleted_from_instagram": true,
		"reel_ids":               nonNil(reelIDs),
	}
	if len(unmarked) > 0 {
		body["unmarked_reel_ids"] = unmarked
		body["note"] = "Deleted on Instagram, but these local records could not be marked deleted (a publish was still finishing): DELETE them by reel id."
	}
	return CommentResult{200, body}
}
