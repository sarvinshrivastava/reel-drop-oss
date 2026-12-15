package app

// Matching a reel-drop reel to an Instagram media
// object. The media_publish id is a DIFFERENT id space from the
// /{ig-user-id}/media edge id, so matching is by (1) permalink shortcode,
// (2) the UNIQUE REEL within ±10 min with identical normalised caption,
// (3) no match. Every match is exact enough to persist.
//
// Adaptation: the matcher takes the account slug directly (it only needs
// the slug, not a full IgAccountContext).

import (
	"regexp"
	"strings"
)

type MediaLite struct {
	ID               string
	Permalink        *string
	Caption          *string
	TimestampMs      *int64
	MediaProductType *string
}

type ReelLite struct {
	Permalink   *string
	Caption     *string
	PublishedAt *int64
}

const matchWindowMs int64 = 10 * 60_000

var shortcodeRe = regexp.MustCompile(`/(?:reel|reels|p)/([A-Za-z0-9_-]+)`)

// shortcode: the /reel/<code>, /reels/<code> or /p/<code> of a permalink.
func shortcode(permalink *string) string {
	if permalink == nil {
		return ""
	}
	m := shortcodeRe.FindStringSubmatch(*permalink)
	if m == nil {
		return ""
	}
	return m[1]
}

// normCaption: NULL and "" are the same (no caption); ends are trimmed.
func normCaption(s *string) string {
	if s == nil {
		return ""
	}
	return strings.TrimSpace(*s)
}

type mediaMatch struct {
	Media MediaLite
	Via   string // "shortcode" | "time+caption"
}

func matchMediaForReel(reel ReelLite, medias []MediaLite) *mediaMatch {
	code := shortcode(reel.Permalink)
	if code != "" {
		for _, m := range medias {
			if shortcode(m.Permalink) == code {
				return &mediaMatch{m, "shortcode"}
			}
		}
	}
	if reel.PublishedAt == nil {
		return nil
	}
	anchor := *reel.PublishedAt
	var candidates []MediaLite
	for _, m := range medias {
		if m.MediaProductType == nil || *m.MediaProductType != "REELS" || m.TimestampMs == nil {
			continue
		}
		d := *m.TimestampMs - anchor
		if d < 0 {
			d = -d
		}
		if d <= matchWindowMs && normCaption(m.Caption) == normCaption(reel.Caption) {
			candidates = append(candidates, m)
		}
	}
	if len(candidates) == 1 {
		return &mediaMatch{candidates[0], "time+caption"}
	}
	return nil
}

// matchMediaForOwnReel: unique on BOTH sides — a time+caption hit another of
// the account's published reels also matches is ambiguous → nil.
func matchMediaForOwnReel(accountSlug string, reelID string, reel ReelLite, medias []MediaLite) *mediaMatch {
	hit := matchMediaForReel(reel, medias)
	if hit == nil || hit.Via == "shortcode" {
		return hit
	}
	for _, r := range listMatchableReels(appCtx, accountSlug) {
		if r.ID == reelID {
			continue
		}
		if matchMediaForReel(ReelLite{r.Permalink, r.Caption, r.PublishedAt}, []MediaLite{hit.Media}) != nil {
			return nil
		}
	}
	return hit
}

// matchPublishedReel: did reel-drop publish this media (for this account)?
func matchPublishedReel(accountSlug string, media MediaLite) bool {
	for _, reel := range listMatchableReels(appCtx, accountSlug) {
		if matchMediaForReel(ReelLite{reel.Permalink, reel.Caption, reel.PublishedAt}, []MediaLite{media}) != nil {
			return true
		}
	}
	return false
}
