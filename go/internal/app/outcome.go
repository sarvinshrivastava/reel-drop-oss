package app

// What happened to a reel's earlier publish attempt?
// Asked before a retry, resume or DELETE of a reel with a container but no
// media id — the one rule: a container whose publish MAY have been sent is
// never re-published on a guess.

import (
	"fmt"
)

type Outcome struct {
	Kind        string // "live" | "not_sent" | "new_container" | "wait" | "unknown"
	RetryAfterS int64
	Reason      string
	NotFound    bool
}

const crossCheckGraceMs = 60_000

// resolveOutcome: classify the reel's earlier attempt.
func resolveOutcome(reel *Reel, act IgAccountContext, crossCheck bool, igUserIDFn func() (string, error)) Outcome {
	if reel.IgMediaID != nil {
		return Outcome{Kind: "live"}
	}
	container := strVal(reel.IgContainerID)
	if container == "" {
		return Outcome{Kind: "new_container"}
	}
	now := nowMs()
	marker := reel.PublishSentAt
	// Marker 0 proves "not sent" only for the container it was written with.
	notSent := marker != nil && *marker == 0 && strVal(reel.PublishMarkerContainer) == container

	statusCode, _, err := containerStatus(act, container)
	if err != nil {
		notFound := false
		var ie *InstagramError
		if asError(err, &ie) && ie.Code != nil && *ie.Code == 100 && ie.Subcode != nil && *ie.Subcode == 33 {
			notFound = true
		}
		return Outcome{Kind: "unknown", Reason: "Instagram status lookup failed: " + redact(err.Error()), NotFound: notFound}
	}
	switch statusCode {
	case "PUBLISHED":
		return Outcome{Kind: "live"}
	case "ERROR", "EXPIRED":
		return Outcome{Kind: "new_container"}
	case "IN_PROGRESS":
		if notSent {
			return Outcome{Kind: "not_sent"}
		}
		return Outcome{Kind: "wait", RetryAfterS: 300}
	case "FINISHED":
		if notSent {
			return Outcome{Kind: "not_sent"}
		}
	default:
		return Outcome{Kind: "unknown", Reason: fmt.Sprintf("Instagram reported an unrecognised container status (%s)", orCode(statusCode))}
	}

	// FINISHED, and the publish may have been sent: look for the post itself.
	if !crossCheck {
		return Outcome{Kind: "unknown", Reason: "the publish may have been sent"}
	}
	if strVal(reel.PublishMarkerContainer) != container {
		return Outcome{Kind: "unknown", Reason: "the container predates the publish marker"}
	}
	if reel.TrialStrategy != nil {
		// Trial reels are shown only to non-followers: the recent-posts listing cannot be trusted to
		// show them, so "not in the list" never proves "not live". Master ?force=1 overrides.
		return Outcome{Kind: "unknown", Reason: "trial reels may not be listed on the account, so the check cannot prove it was not posted"}
	}
	if reel.ShareToFeed == 0 {
		return Outcome{Kind: "unknown", Reason: "feed-hidden reels may not be listed, so the check cannot prove it was not posted"}
	}
	sentAt := reel.CreatedAt
	if marker != nil {
		sentAt = *marker
	}
	if waitMs := sentAt + config.CROSSCHECK_SETTLE_MS - now; waitMs > 0 {
		return Outcome{Kind: "wait", RetryAfterS: (waitMs + 999) / 1000}
	}
	anchor := min64(sentAt, reel.CreatedAt) - crossCheckGraceMs
	igUserID, err := igUserIDFn()
	if err != nil {
		return Outcome{Kind: "unknown", Reason: "could not list recent posts: " + redact(err.Error())}
	}
	items, hasNext, err := listRecentMediaPage(act, igUserID, 50)
	if err != nil {
		return Outcome{Kind: "unknown", Reason: "could not list recent posts: " + redact(err.Error())}
	}
	for _, m := range items {
		if m.TimestampMs == nil {
			return Outcome{Kind: "unknown", Reason: "a recent post has no timestamp"}
		}
	}
	oldest := int64(1<<62 - 1)
	for _, m := range items {
		if *m.TimestampMs < oldest {
			oldest = *m.TimestampMs
		}
	}
	if oldest > anchor && hasNext {
		return Outcome{Kind: "unknown", Reason: "too many posts since the upload to check them all"}
	}
	// An empty listing proves nothing by itself.
	if len(items) == 0 && !hasNext {
		count := int64(-1)
		if info, err := accountInfo(act, igUserID); err == nil {
			if c, ok := info["media_count"].(float64); ok {
				count = int64(c)
			}
		}
		if count != 0 {
			return Outcome{Kind: "unknown", Reason: "the recent-posts listing came back empty"}
		}
	}
	var since []RecentMediaItem
	for _, m := range items {
		if *m.TimestampMs >= anchor {
			since = append(since, m)
		}
	}
	for _, m := range since {
		if m.MediaProductType == nil {
			return Outcome{Kind: "unknown", Reason: "a recent post has no media type"}
		}
	}
	for _, m := range since {
		if normCaption(m.Caption) == normCaption(reel.Caption) {
			return Outcome{Kind: "unknown", Reason: "a post with the same caption was published since the upload"}
		}
	}
	for _, m := range since {
		if *m.MediaProductType == "REELS" && !matchPublishedReel(act.Slug, MediaLite{ID: m.ID, Permalink: m.Permalink, Caption: m.Caption, TimestampMs: m.TimestampMs, MediaProductType: m.MediaProductType}) {
			return Outcome{Kind: "unknown", Reason: "a reel posted since the upload is not one reel-drop knows about"}
		}
	}
	return Outcome{Kind: "not_sent"}
}

func orCode(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
