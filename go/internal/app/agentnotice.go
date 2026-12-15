package app

// Agent-facing failure wording. Agent notices go
// to one shared ntfy topic, so they carry a FIXED reason class plus, at
// most, a short Meta/validation message — never raw errors, tokens, captions
// or URLs. Classification is typed, never matched on message text.

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

type AgentReasonClass string

const (
	ReasonUnknownOutcome    AgentReasonClass = "unknown_outcome"
	ReasonLiveUnconfirmed   AgentReasonClass = "live_unconfirmed"
	ReasonRestartLive       AgentReasonClass = "restart_live"
	ReasonRestartBeforeSend AgentReasonClass = "restart_before_send"
	ReasonManifestMissing   AgentReasonClass = "manifest_missing"
	ReasonManifestInvalid   AgentReasonClass = "manifest_invalid"
	ReasonVaultUnreachable  AgentReasonClass = "vault_unreachable"
	ReasonTokenMissing      AgentReasonClass = "token_missing"
	ReasonTokenExpired      AgentReasonClass = "token_expired"
	ReasonTokenExpiring     AgentReasonClass = "token_expiring" //nolint:gosec // G101 false positive: a reason-class name, not a credential
	ReasonCaptionMissing    AgentReasonClass = "caption_missing"
	ReasonVideoRejected     AgentReasonClass = "video_rejected"
	ReasonQuotaExhausted    AgentReasonClass = "quota_exhausted"
	ReasonMissedWindow      AgentReasonClass = "missed_window"
	ReasonAccessRemoved     AgentReasonClass = "access_removed"
	ReasonInstagramRejected AgentReasonClass = "instagram_rejected"
	ReasonStorageFull       AgentReasonClass = "storage_full"
	ReasonOther             AgentReasonClass = "other"
)

// PublishError: a publish-path failure that already knows its agent class.
type PublishError struct {
	Reason  AgentReasonClass
	Message string
	Detail  string
}

func (e *PublishError) Error() string { return e.Message }

const detailMax = 160

var reasonTexts = map[AgentReasonClass]string{ //nolint:gosec // G101 false positive: user-facing reason texts
	ReasonUnknownOutcome:    "unknown_outcome — the post may already be live. Do NOT upload it again. A retry is safe to ask for: it checks with Instagram first and is refused while the outcome is unclear.",
	ReasonLiveUnconfirmed:   "live_unconfirmed — the post is live on Instagram but its id was not recorded. Do NOT retry or upload it again; ops has been paged.",
	ReasonRestartLive:       "restart_live — the post went live (Instagram returned its id) but the service restarted before recording it as published. Do NOT retry or upload it again.",
	ReasonRestartBeforeSend: "restart_before_send — nothing was posted. Safe to retry.",
	ReasonManifestMissing:   "manifest_missing — the account list is missing. Uploads are paused; ops has been paged.",
	ReasonManifestInvalid:   "manifest_invalid — the account list is invalid. Uploads are paused; ops has been paged.",
	ReasonVaultUnreachable:  "vault_unreachable — the secrets store is unreachable. Uploads are paused; ops has been paged.",
	ReasonTokenMissing:      "token_missing — the account has no Instagram token. Ops has been paged.",
	ReasonTokenExpired:      "token_expired — the account's Instagram token was rejected. Ops has been paged.",
	ReasonTokenExpiring:     "token_expiring — the account's Instagram token is close to expiry and auto-refresh has not succeeded. Ops has been paged.",
	ReasonCaptionMissing:    "caption_missing — upload it again with a caption.",
	ReasonVideoRejected:     "video_rejected",
	ReasonQuotaExhausted:    "quota_exhausted — the account's 24h publishing quota is used up. Retry later.",
	ReasonMissedWindow:      "missed_window — it was too late to publish at its slot. Retry to publish now.",
	ReasonAccessRemoved:     "access_removed — the uploading token was revoked or lost this account. Nothing was sent.",
	ReasonInstagramRejected: "instagram_rejected",
	ReasonStorageFull:       "storage_full — the server's video storage is full. Uploads answer 507; retry after the Retry-After delay. Ops has been paged.",
	ReasonOther:             "other — ops has the details.",
}

var urlRe = regexp.MustCompile(`(?i)https?://\S+`)
var spaceRe = regexp.MustCompile(`\s+`)

func clipDetail(s string) string {
	one := strings.TrimSpace(spaceRe.ReplaceAllString(urlRe.ReplaceAllString(s, "<url>"), " "))
	r := []rune(one)
	if len(r) > detailMax {
		return string(r[:detailMax-1]) + "…"
	}
	return one
}

// reasonText: text for a known class (+ optional short detail where allowed).
func reasonText(cls AgentReasonClass, detail string) string {
	if (cls == ReasonVideoRejected || cls == ReasonInstagramRejected) && detail != "" {
		return string(cls) + ": " + clipDetail(detail)
	}
	return reasonTexts[cls]
}

// agentReason: classify a publish failure for agents. First match wins:
//  1. the re-read row shows Meta already holds a container/media → unknown_outcome
//  2. a typed PublishError → its own class
//  3. Graph 190 → token_expired; any other Graph error → instagram_rejected
//  4. anything else → other
func agentReason(row *Reel, err error) (AgentReasonClass, string) {
	if row != nil && (row.IgContainerID != nil || row.IgMediaID != nil) {
		return ReasonUnknownOutcome, reasonText(ReasonUnknownOutcome, "")
	}
	var pe *PublishError
	if ok := asError(err, &pe); ok {
		return pe.Reason, reasonText(pe.Reason, pe.Detail)
	}
	var ie *InstagramError
	if ok := asError(err, &ie); ok {
		if ie.Code != nil && *ie.Code == 190 {
			return ReasonTokenExpired, reasonText(ReasonTokenExpired, "")
		}
		return ReasonInstagramRejected, reasonText(ReasonInstagramRejected, ie.Message)
	}
	return ReasonOther, reasonText(ReasonOther, "")
}

// reelLine: one agent line for a reel. Ids, uploader, account, publish_at only.
func reelLine(reel *Reel) string {
	when := ""
	if reel.PublishAt != nil {
		when = " · " + time.UnixMilli(*reel.PublishAt).UTC().Format(time.RFC3339)
	}
	uploader := "unknown"
	if reel.Uploader != nil {
		uploader = *reel.Uploader
	}
	account := "default"
	if reel.Account != nil {
		account = *reel.Account
	}
	trial := ""
	if reel.TrialStrategy != nil {
		trial = " [trial]"
	}
	return fmt.Sprintf("%s · %s · %s%s%s", reel.ID, uploader, account, when, trial)
}

func reelLineByID(id string) string {
	if reel := getReel(appCtx, id); reel != nil {
		return reelLine(reel)
	}
	return id
}

const maxNoticeReels = 20

// collapsedLines: one line per item, capped, then "+N more".
func collapsedLines(items []*Reel) []string {
	var lines []string
	for i, r := range items {
		if i >= maxNoticeReels {
			lines = append(lines, fmt.Sprintf("+%d more", len(items)-maxNoticeReels))
			break
		}
		lines = append(lines, reelLine(r))
	}
	return lines
}

const captionRequiredError = "Caption is required — nothing was sent to Instagram. Upload it again with a caption."
