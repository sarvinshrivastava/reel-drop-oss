package app

// The publish pipeline for a single reel —
// validate → resolve account → quota → create container → poll → publish →
// permalink → ntfy. A crash mid-flight leaves a "processing" record; the
// next boot resumes it only when its publish was provably never sent.

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// reelId → per-account cap bucket (the account slug).
var (
	activePublishesMu sync.Mutex
	activePublishes   = map[string]string{}
)

const reprobeRetryMs = 10 * 60_000

type accountCacheKeySet struct{ fp, id, username, resolvedAt string }

func accountCacheKeys(act IgAccountContext) accountCacheKeySet {
	return accountCacheKeySet{
		fp:         acctMetaKey(act.TokenAccountCtx, "account_fp"),
		id:         acctMetaKey(act.TokenAccountCtx, "account_id"),
		username:   acctMetaKey(act.TokenAccountCtx, "account_username"),
		resolvedAt: acctMetaKey(act.TokenAccountCtx, "account_resolved_at"),
	}
}

// invalidateAccountCache: force the next getAccount to re-resolve.
func invalidateAccountCache(act IgAccountContext) {
	deleteMetaMain(appCtx, accountCacheKeys(act).fp)
}

type resolvedIGAccount struct {
	ID       string
	Username string
}

// getAccount: resolve + cache the IG account id (and username) for the
// account's token, keyed to a token+login-route fingerprint.
func getAccount(act IgAccountContext) (*resolvedIGAccount, error) {
	keys := accountCacheKeys(act)
	fp := igTokenFp(currentIgAccessToken(act.TokenAccountCtx), act.TokenAccountCtx)
	cachedID, _ := getMeta(appCtx, keys.id)
	var cached *resolvedIGAccount
	if v, ok := getMeta(appCtx, keys.fp); ok && v == fp && cachedID != "" {
		un, _ := getMeta(appCtx, keys.username)
		cached = &resolvedIGAccount{ID: cachedID, Username: un}
	}
	resolvedAt := int64(0)
	if v, ok := getMeta(appCtx, keys.resolvedAt); ok {
		resolvedAt = parseInt64(v)
	}
	if cached != nil && nowMs()-resolvedAt < config.SCOPE_REPROBE_MS {
		return cached, nil
	}
	id, username, err := resolveAccountID(act)
	if err != nil {
		if cached == nil {
			return nil, err
		}
		// Back off: re-check again in ~10 min, not on every call.
		setMeta(appCtx, keys.resolvedAt, itoa(nowMs()-config.SCOPE_REPROBE_MS+reprobeRetryMs))
		return cached, nil
	}
	resolved := &resolvedIGAccount{ID: id, Username: username}
	// Recompute the fingerprint AFTER the resolve: a token rotation mid-call
	// must not persist a mixed-provenance cache entry.
	if igTokenFp(currentIgAccessToken(act.TokenAccountCtx), act.TokenAccountCtx) == fp {
		setMeta(appCtx, keys.fp, fp)
		setMeta(appCtx, keys.id, resolved.ID)
		setMeta(appCtx, keys.username, resolved.Username)
		setMeta(appCtx, keys.resolvedAt, itoa(nowMs()))
	}
	return resolved, nil
}

// contextForReel: the reel's recorded account slug → live registry; NULL →
// default. nil when not in the manifest / unavailable — callers fail loudly.
func contextForReel(reel *Reel) *IgAccountContext {
	if reel.Account != nil {
		return contextBySlug(*reel.Account)
	}
	return defaultContextSync()
}

// cachedAccountInfo: cheap cached id/username for dashboard pills.
func cachedAccountInfo(act IgAccountContext) *resolvedIGAccount {
	keys := accountCacheKeys(act)
	id, _ := getMeta(appCtx, keys.id)
	if id == "" {
		return nil
	}
	un, _ := getMeta(appCtx, keys.username)
	return &resolvedIGAccount{ID: id, Username: un}
}

func videoURLFor(reel *Reel) string {
	if reel.SourceURL != nil && *reel.SourceURL != "" {
		return *reel.SourceURL
	}
	return trimRightSlashes(config.PUBLIC_BASE_URL) + "/v/" + strVal(reel.StoredName)
}

// errContainerLive: the container shows PUBLISHED — the reel is live; never publish again.
var errContainerLive = errors.New("Instagram shows this reel live (container PUBLISHED) but no media id was recorded") //nolint:staticcheck // ST1005: user-facing reel error, wording kept stable

func waitForContainer(act IgAccountContext, containerID string) error {
	deadline := nowMs() + config.CONTAINER_POLL_TIMEOUT_MS
	for {
		statusCode, status, err := containerStatus(act, containerID)
		if err != nil {
			return err
		}
		if statusCode == "" {
			raw := status
			if raw == "" {
				raw = "none"
			}
			return newInstagramError(fmt.Sprintf("Meta returned no status_code for the container (raw status: %s) — malformed response.", raw), nil, nil, nil, nil, nil)
		}
		switch statusCode {
		case "FINISHED":
			return nil
		case "PUBLISHED":
			return errContainerLive
		case "EXPIRED":
			return newInstagramError("Container expired (containers must be published within 24h).", nil, nil, nil, nil, nil)
		case "ERROR":
			raw := status
			if raw == "" {
				raw = "unknown"
			}
			return newInstagramError(fmt.Sprintf("Meta could not process the video (status: %s). Check codec/audio specs — see https://developers.facebook.com/docs/instagram-platform/instagram-graph-api/reference/ig-user/media", raw), nil, nil, nil, nil, nil)
		}
		if nowMs() > deadline {
			return newInstagramError(fmt.Sprintf("Transcode did not finish within %ds of polling.", config.CONTAINER_POLL_TIMEOUT_MS/1000), nil, nil, nil, nil, nil)
		}
		time.Sleep(time.Duration(config.CONTAINER_POLL_INTERVAL_MS) * time.Millisecond)
	}
}

func disconnectedError(act IgAccountContext) string {
	return fmt.Sprintf("account %q has no publishing token (vault key %s) — nothing was sent to Instagram. Provision the token, then retry.", act.Slug, vaultKeyLabel(act.TokenKey))
}

func runPublish(reelID string) error {
	reel, err := getReelE(appCtx, reelID)
	if err != nil {
		return fmt.Errorf("reading reel: %w", err)
	}
	if reel == nil {
		return nil
	}
	act := contextForReel(reel)
	if act == nil {
		reg := registrySnapshot()
		unavailableNow := reg.Mode == "unavailable"
		var errText string
		if unavailableNow {
			reason := reg.Reason
			if reason == "" {
				reason = "vault_unreachable"
			}
			errText = fmt.Sprintf("Instagram accounts unavailable (%s) — nothing was sent to Instagram. Retry after recovery.", reason)
		} else {
			errText = fmt.Sprintf("Account %q is no longer configured in the account manifest — nothing was sent to Instagram. Re-add the account, or DELETE this reel.", strVal(reel.Account))
		}
		updateReelMap(appCtx, reelID, map[string]any{"status": "failed", "error": errText})
		notifyFail("Reel publish failed", fmt.Sprintf("Reel %s: %s", reelID, errText))
		cls := ReasonOther
		if unavailableNow {
			cls = AgentReasonClass(reg.Reason)
		}
		notifyAgents("Reel failed", reelLine(reel)+"\n"+reasonText(cls, ""))
		logError("[publish] %s failed: %s", reelID, errText)
		return nil
	}

	fail := func(e error) error {
		if errors.Is(e, ErrShutdownAbort) {
			return e
		}
		if errors.Is(e, errContainerLive) {
			errText := "Live on Instagram (the container shows PUBLISHED) but no media id was recorded. Do NOT retry. Remove the post on Instagram if unwanted, then DELETE with ?force=1 (master)."
			updateReelMap(appCtx, reelID, map[string]any{"status": "failed", "error": errText, "live_unconfirmed": int64(1)})
			notifyFail("Reel live, media id unknown", fmt.Sprintf("Reel %s: %s", reelID, errText))
			notifyAgents("Reel failed", reelLine(reel)+"\n"+reasonText(ReasonLiveUnconfirmed, ""))
			logError("[publish] %s: %s", reelID, errText)
			return nil
		}
		if isWrongIDSpace(e) {
			invalidateAccountCache(*act)
		}
		var msg string
		var igErr *InstagramError
		if asError(e, &igErr) {
			msg = "Graph API error"
			if igErr.Code != nil {
				msg += fmt.Sprintf(" (%d)", *igErr.Code)
			}
			msg += ": " + igErr.Message
		} else {
			msg = e.Error()
		}
		errText := msg
		reread := getReel(appCtx, reelID)
		rereadFailed := false
		noticeRow := reread
		switch {
		case reread == nil:
			rereadFailed = true
		case reread.IgMediaID != nil:
			errText = msg + " NOTE: Instagram returned a media id — the reel is live. Do NOT retry; DELETE it if unwanted."
		case reread.IgContainerID != nil && reread.PublishSentAt != nil && *reread.PublishSentAt == 0 &&
			reread.PublishMarkerContainer != nil && *reread.PublishMarkerContainer == *reread.IgContainerID:
			errText = msg + " Nothing was published (the publish step was never sent) — safe to retry."
			cp := *reread
			cp.IgContainerID = nil
			noticeRow = &cp
		case reread.IgContainerID != nil:
			errText = msg + " NOTE: the publish may have reached Instagram. A retry first checks with Instagram and is refused while the outcome is unclear."
		}
		errText = redact(errText)
		updateReelMap(appCtx, reelID, map[string]any{"status": "failed", "error": errText})
		notifyFail("Reel publish failed", fmt.Sprintf("Reel %s: %s", reelID, errText))
		if rereadFailed {
			// Cannot prove nothing reached Meta: say unknown_outcome.
			unknown := "unknown"
			noticeRow = &Reel{ID: reelID, IgContainerID: &unknown}
		}
		_, text := agentReason(noticeRow, e)
		notifyAgents("Reel failed", reelLine(reel)+"\n"+text)
		logError("[publish] %s failed: %s", reelID, errText)
		return nil
	}

	// Caption gate.
	if reel.Caption == nil || trimSpaceStr(*reel.Caption) == "" {
		return fail(&PublishError{Reason: ReasonCaptionMissing, Message: captionRequiredError})
	}
	// Trial gate: an unrecognised strategy fails before any container use; a trial
	// reel is never published as a normal one.
	if reel.TrialStrategy != nil && !validTrialStrategy(*reel.TrialStrategy) {
		return fail(&PublishError{Reason: ReasonOther, Message: fmt.Sprintf("Unknown trial strategy %q — nothing was sent to Instagram.", *reel.TrialStrategy)})
	}
	// Disconnected guard.
	if !hasIgToken(act.TokenAccountCtx) {
		return fail(&PublishError{Reason: ReasonTokenMissing, Message: disconnectedError(*act)})
	}
	// Follower gate: a trial reel only goes out for an account with enough followers. Runs
	// before any Instagram write, so a refusal never sends anything; covers scheduled, queued,
	// resumed and retried reels, including rows created before the API gate existed.
	if reel.TrialStrategy != nil {
		if g := trialFollowerGate(*act); !g.OK {
			msg := g.Error
			if g.Status == 503 {
				msg = fmt.Sprintf("Trial reel not published: the follower count of %s could not be verified (it must be at least %d) — retry it with POST /retry.", act.Slug, config.TRIAL_MIN_FOLLOWERS)
			}
			return fail(&PublishError{Reason: ReasonOther, Message: msg})
		}
	}
	// Local spec validation (direct uploads only).
	if reel.StoredName != nil && *reel.StoredName != "" {
		filePath := filepath.Join(config.VIDEOS_DIR, *reel.StoredName)
		spec, err := probeVideo(filePath)
		if err != nil {
			return fail(err)
		}
		var thumb *int64
		if reel.CoverURL == nil {
			thumb = reel.ThumbOffsetMs
		}
		report := validateReelSpec(spec, i64Val(reel.SizeBytes), thumb)
		if len(report.Warnings) > 0 {
			logInfo("[publish] %s warnings: %s", reelID, joinStrings(report.Warnings, " | "))
		}
		if len(report.Errors) > 0 {
			detail := joinStrings(report.Errors, " ")
			return fail(&PublishError{Reason: ReasonVideoRejected, Message: "Video rejected: " + detail, Detail: detail})
		}
	}
	// Account + quota.
	account, err := getAccount(*act)
	if err != nil {
		return fail(err)
	}
	limit := publishingLimit(*act, account.ID)
	if limit != nil && limit.QuotaTotal != nil && *limit.QuotaTotal > 0 && limit.QuotaUsed >= *limit.QuotaTotal { // a zero quota_total counts as unset (R20)
		return fail(&PublishError{Reason: ReasonQuotaExhausted, Message: fmt.Sprintf("Graph API error: Instagram 24h API publish quota exhausted (%d/%d). The quota resets within 24h; retry then.", limit.QuotaUsed, *limit.QuotaTotal)})
	}
	// Container (a guarded retry/resume may have kept one).
	containerID := strVal(reel.IgContainerID)
	if containerID == "" {
		containerID, err = createReelsContainer(*act, account.ID, videoURLFor(reel), reel.Caption, reel.ShareToFeed == 1, reel.CoverURL, reel.ThumbOffsetMs, strVal(reel.TrialStrategy))
		if err != nil {
			return fail(err)
		}
		updateReelMap(appCtx, reelID, map[string]any{"ig_container_id": containerID, "publish_sent_at": int64(0), "publish_marker_container": containerID})
	}
	if err := waitForContainer(*act, containerID); err != nil {
		return fail(err)
	}
	// Publish — never after a shutdown began. The marker lands durably FIRST.
	if isShuttingDown() {
		return ErrShutdownAbort
	}
	if err := withFullSync(appCtx, func(ctx context.Context) error {
		updateReelMap(ctx, reelID, map[string]any{"publish_sent_at": nowMs(), "publish_marker_container": containerID})
		return nil
	}); err != nil {
		return fail(err)
	}
	mediaID, err := publishContainer(*act, account.ID, containerID)
	if err != nil {
		return fail(err)
	}
	// Persist the media id in its OWN write before anything else can fail.
	updateReelMap(appCtx, reelID, map[string]any{"ig_media_id": mediaID})
	permalink := mediaPermalink(*act, mediaID)
	pubFields := map[string]any{
		"status": "published", "ig_media_id": mediaID,
		"published_at": nowMs(), "error": nil,
	}
	if permalink != nil {
		pubFields["permalink"] = *permalink
	} else {
		pubFields["permalink"] = nil
	}
	updateReelMap(appCtx, reelID, pubFields)
	if reel.StoredName != nil && *reel.StoredName != "" {
		removeFileIfReleased(reelID, *reel.StoredName, []string{"published"})
	}
	where := account.ID
	if info, err := accountInfo(*act, account.ID); err == nil {
		if un, ok := info["username"].(string); ok && un != "" {
			where = "@" + un
		}
	}
	if where == account.ID && account.Username != "" {
		where = "@" + account.Username
	}
	acctTag := fmt.Sprintf(" [account %s]", act.Slug)
	if reel.TrialStrategy != nil {
		acctTag += " [trial]"
	}
	link := "(check Instagram)"
	if permalink != nil && *permalink != "" {
		link = *permalink
	}
	notifyOk("Reel published", fmt.Sprintf("Reel %s is live on %s%s: %s", reelID, where, acctTag, link))
	logInfo("[publish] %s published as %s%s", reelID, mediaID, acctTag)
	return nil
}

// beforeStartPublish is a test hook called by startPublish before the
// pipeline goroutine starts (nil in production).
var beforeStartPublish func(id string)

// trialBucketSuffix: the in-memory concurrency bucket of an account's trial
// reels is "<slug>#trial". A cap bucket is used ONLY for activePublishes
// counting and reserveActive; every DB write, pin, access check and message
// takes the plain slug ('#' is not a legal slug character, so no collision).
const trialBucketSuffix = "#trial"

func bucketFor(slug string, trial bool) string {
	if trial {
		return slug + trialBucketSuffix
	}
	return slug
}

// capFor: the concurrent-publish cap of a cap bucket.
func capFor(bucket string) int {
	if strings.HasSuffix(bucket, trialBucketSuffix) {
		return int(config.TRIAL_MAX_CONCURRENT_PUBLISHES)
	}
	return int(config.SCHEDULE_MAX_CONCURRENT_PUBLISHES)
}

func validTrialStrategy(s string) bool { return s == "MANUAL" || s == "SS_PERFORMANCE" }

// reserveActive registers reelID in the per-account active set (`bucket` is
// the account slug). Callers run it inside the same DB scope as the admission
// or claim that chose `processing` (plan §2.2, R28), so a concurrent upload or
// tick sees the slot as taken. false = already active.
func reserveActive(reelID, bucket string) bool {
	activePublishesMu.Lock()
	defer activePublishesMu.Unlock()
	if _, ok := activePublishes[reelID]; ok {
		return false
	}
	activePublishes[reelID] = bucket
	return true
}

// releaseActive undoes reserveActive when the reserving DB scope failed.
func releaseActive(reelID string) {
	activePublishesMu.Lock()
	delete(activePublishes, reelID)
	activePublishesMu.Unlock()
}

// startPublish runs the pipeline for a reserved reel in the background (after
// the reserving scope committed). The slot is released when it ends.
func startPublish(reelID string) {
	if hook := beforeStartPublish; hook != nil {
		hook(reelID)
	}
	safeGo("publish "+reelID, func() {
		defer func() {
			releaseActive(reelID)
			if r := recover(); r != nil {
				if err, ok := r.(error); ok && errors.Is(err, ErrShutdownAbort) {
					logInfo("[publish] %s left processing for the next process (shutdown before the publish step)", reelID)
					return
				}
				logError("[publish] %s crashed outside its error path: %s", reelID, redact(fmt.Sprint(r)))
			}
		}()
		if err := runPublish(reelID); err != nil {
			if errors.Is(err, ErrShutdownAbort) {
				logInfo("[publish] %s left processing for the next process (shutdown before the publish step)", reelID)
				return
			}
			logError("[publish] %s crashed outside its error path: %s", reelID, redact(err.Error()))
		}
	})
}

func isReelActive(reelID string) bool {
	activePublishesMu.Lock()
	defer activePublishesMu.Unlock()
	_, ok := activePublishes[reelID]
	return ok
}

func activePublishCount() int {
	activePublishesMu.Lock()
	defer activePublishesMu.Unlock()
	return len(activePublishes)
}

func activePublishCountFor(bucket string) int {
	activePublishesMu.Lock()
	defer activePublishesMu.Unlock()
	n := 0
	for _, b := range activePublishes {
		if b == bucket {
			n++
		}
	}
	return n
}

// drainActivePublishes: wait up to timeoutMs for in-flight publishes.
func drainActivePublishes(timeoutMs int64) []string {
	deadline := nowMs() + timeoutMs
	for activePublishCount() > 0 && nowMs() < deadline {
		time.Sleep(100 * time.Millisecond)
	}
	activePublishesMu.Lock()
	defer activePublishesMu.Unlock()
	out := make([]string, 0, len(activePublishes))
	for id := range activePublishes {
		out = append(out, id)
	}
	return out
}

// publishAdmission: where a new immediate publish goes on `slug`. Straight to
// `processing` only while the account has a free slot AND nobody is queued
// (FIFO); else `queued` up to MAX_QUEUED_PER_ACCOUNT; else `busy`.
func publishAdmission(ctx context.Context, slug string, isDefault, trial bool) string {
	queued := countQueuedForAccount(ctx, slug, isDefault, trial)
	bucket := bucketFor(slug, trial)
	if queued == 0 && activePublishCountFor(bucket) < capFor(bucket) {
		return "processing"
	}
	if queued < config.MAX_QUEUED_PER_ACCOUNT {
		return "queued"
	}
	return "busy"
}

const restartMaybeSent = "Service restarted mid-publish; the publish may have reached Instagram. A retry first checks with Instagram and is refused while the outcome is unclear."
const restartLive = "Service restarted after Instagram returned a media id — the reel is live. Do NOT retry; DELETE it if unwanted."

// convertOrphanedProcessing: boot-time reconciliation of `processing` reels.
func convertOrphanedProcessing(now int64) {
	deadline := now - config.SCHEDULE_MAX_LATE_MIN*60_000
	var live, unknown, safe []string
	for _, o := range listProcessingReels(appCtx) {
		if isReelActive(o.ID) {
			continue
		}
		possiblySent := i64Val(o.PublishSentAt) > 0 ||
			(o.IgContainerID != nil && (o.PublishSentAt == nil || strVal(o.PublishMarkerContainer) != *o.IgContainerID))
		if o.IgMediaID != nil || possiblySent {
			isLive := o.IgMediaID != nil
			errText := restartMaybeSent
			if isLive {
				errText = restartLive
			}
			if convertOrphanFailed(appCtx, o.ID, errText) {
				if isLive {
					live = append(live, o.ID)
				} else {
					unknown = append(unknown, o.ID)
				}
				kind := "outcome unknown"
				if isLive {
					kind = "live"
				}
				logWarn("[boot] reel %s was mid-publish at restart; flagged failed (%s)", o.ID, kind)
			}
			continue
		}
		anchor := i64Val(o.PublishAt)
		if anchor == 0 {
			anchor = i64Val(o.ProcessingSince)
		}
		if anchor == 0 {
			anchor = o.CreatedAt
		}
		if anchor <= deadline {
			if convertOrphanFailed(appCtx, o.ID, resumeMissedError()) {
				safe = append(safe, o.ID)
				logWarn("[boot] reel %s was mid-flight at restart; too late to resume — failed (nothing was sent)", o.ID)
			}
			continue
		}
		if convertOrphanQueued(appCtx, o.ID, anchor) {
			logInfo("[boot] reel %s was mid-flight at restart; queued to resume (nothing was sent)", o.ID)
		}
	}
	if len(live)+len(unknown)+len(safe) > 0 {
		var parts []string
		if len(live) > 0 {
			parts = append(parts, reasonText(ReasonRestartLive, ""))
			for _, id := range live {
				parts = append(parts, reelLineByID(id))
			}
			goNotifyFail("Reels live after a restart", fmt.Sprintf("%d reel(s) hold a media id but were mid-publish: %s", len(live), joinStrings(live, ", ")))
		}
		if len(unknown) > 0 {
			parts = append(parts, reasonText(ReasonUnknownOutcome, ""))
			for _, id := range unknown {
				parts = append(parts, reelLineByID(id))
			}
		}
		if len(safe) > 0 {
			parts = append(parts, reasonText(ReasonRestartBeforeSend, ""))
			for _, id := range safe {
				parts = append(parts, reelLineByID(id))
			}
		}
		goNotifyAgents("Reels interrupted by a restart", joinStrings(parts, "\n"))
	}
}

// RetryResult: outcome of a retry attempt.
type RetryResult struct {
	OK          bool
	Status      int
	Error       string
	Code        string
	RetryAfterS int64
	Queued      bool
	Queue       string         // "trial" | "normal" on account_busy
	Extra       map[string]any // extra body fields (never overwrite error/code/queue/retry_after_s)
}

// retryReel: retry a FAILED reel. A reel with an Instagram container is
// checked with Instagram first: a possibly-live publish is never repeated.
// `force` (master only) overrides an UNKNOWN outcome — never PUBLISHED.
func retryReel(reelID string, force bool) RetryResult {
	reel, err := getReelE(appCtx, reelID)
	if err != nil {
		// A DB fault here answers a generic 500 (H2).
		logError("[retry] reading reel %s failed: %s", reelID, redact(err.Error()))
		return RetryResult{OK: false, Status: 500, Error: "Internal error"}
	}
	if reel == nil {
		return RetryResult{OK: false, Error: "not found"}
	}
	if isReelActive(reelID) {
		return RetryResult{OK: false, Error: "already processing"}
	}
	switch reel.Status {
	case "published":
		return RetryResult{OK: false, Error: "already published"}
	case "deleted":
		return RetryResult{OK: false, Error: "reel was deleted; upload again"}
	case "failed":
	default:
		return RetryResult{OK: false, Error: "only failed reels can be retried"}
	}
	if reel.IgMediaID != nil {
		return RetryResult{OK: false, Error: "This reel already has an Instagram media id — it may already be live. Check Instagram manually; DELETE it instead of retrying."}
	}
	if i64Val(reel.LiveUnconfirmed) == 1 {
		return liveRefusal()
	}
	if reel.SourceURL == nil && reel.StoredName == nil {
		return RetryResult{OK: false, Error: "local video file was cleaned up; upload again"}
	}
	if reel.Caption == nil || trimSpaceStr(*reel.Caption) == "" {
		return RetryResult{OK: false, Error: "caption required; upload again with a caption"}
	}
	if registrySnapshot().Mode == "unavailable" {
		return RetryResult{OK: false, Status: 503, Error: "accounts unavailable — retry after recovery"}
	}
	account := strVal(reel.Account)
	if account == "" {
		if !nullMigrationDone() {
			return RetryResult{OK: false, Status: 503, Error: "accounts migrating — retry shortly"}
		}
		def := defaultContextSync()
		if def == nil {
			return RetryResult{OK: false, Status: 503, Error: "accounts unavailable — retry after recovery"}
		}
		account = def.Slug
	} else if contextBySlug(account) == nil {
		return RetryResult{OK: false, Error: fmt.Sprintf("Account %q is no longer configured in the account manifest — re-add it (to retry against it) or DELETE this reel.", account)}
	}
	snap := PublishSnap{Container: reel.IgContainerID, Marker: reel.PublishSentAt}
	keepContainer := false
	if snap.Container != nil {
		act := contextBySlug(account)
		if act == nil {
			return RetryResult{OK: false, Status: 503, Error: "accounts unavailable — retry after recovery"}
		}
		outcome := resolveOutcome(reel, *act, true, func() (string, error) {
			a, err := getAccount(*act)
			if err != nil {
				return "", err
			}
			return a.ID, nil
		})
		switch outcome.Kind {
		case "live":
			refusal := liveRefusal()
			if markLiveUnconfirmed(appCtx, reelID, snap, refusal.Error) {
				goNotifyFail("Reel live, media id unknown", fmt.Sprintf("Reel %s: %s", reelID, refusal.Error))
				goNotifyAgents("Reel live", reelLine(reel)+"\n"+reasonText(ReasonLiveUnconfirmed, ""))
			}
			return refusal
		case "wait":
			return RetryResult{OK: false, Status: 409, Code: "outcome_pending", RetryAfterS: outcome.RetryAfterS,
				Error: fmt.Sprintf("Instagram may still be finishing the earlier publish — retry in %d min.", (outcome.RetryAfterS+59)/60)}
		case "unknown":
			if !force {
				return RetryResult{OK: false, Status: 409, Code: "outcome_unknown",
					Error: fmt.Sprintf("Cannot confirm with Instagram that the earlier attempt did not go live (%s). Check Instagram; if nothing was posted, master may retry with ?force=1.", outcome.Reason)}
			}
			// Forced: a fresh container only when Instagram says the old one
			// does not exist AND the account itself resolves.
			gone := false
			if outcome.NotFound {
				if a, err := getAccount(*act); err == nil {
					if _, err := accountInfo(*act, a.ID); err == nil {
						gone = true
					}
				}
			}
			keepContainer = !gone
		default:
			keepContainer = outcome.Kind == "not_sent"
		}
	}
	if reel.TrialStrategy != nil {
		// Follower gate, keyed on the row (so /api/reels/:id/retry on a trial row is gated too),
		// after every existing refusal and before the retry is armed. ?force does not bypass it.
		act := contextBySlug(account)
		if act == nil {
			return trialUnverified(account, config.TRIAL_MIN_FOLLOWERS, "no account context")
		}
		if g := trialFollowerGate(*act); !g.OK {
			return g
		}
	}
	if isReelActive(reelID) {
		return RetryResult{OK: false, Error: "already processing"}
	}
	if isShuttingDown() {
		return RetryResult{OK: false, Status: 503, Code: "shutting_down", Error: "The service is restarting — retry in a minute."}
	}
	trial := reel.TrialStrategy != nil
	isDefault := false
	if c := contextBySlug(account); c != nil {
		isDefault = c.IsDefault
	}
	var armed string
	if err := withTx(appCtx, func(ctx context.Context) error {
		where := publishAdmission(ctx, account, isDefault, trial)
		if where == "busy" {
			armed = "busy"
			return nil
		}
		if where == "processing" && !reserveActive(reelID, bucketFor(account, trial)) {
			armed = "conflict"
			return nil
		}
		if armRetry(ctx, reelID, snap, keepContainer, account, where) {
			armed = where
		} else {
			if where == "processing" {
				releaseActive(reelID)
			}
			armed = "conflict"
		}
		return nil
	}); err != nil {
		if armed == "processing" {
			releaseActive(reelID)
		}
		logError("[retry] arming reel %s failed: %s", reelID, redact(err.Error()))
		return RetryResult{OK: false, Status: 500, Error: "Internal error"}
	}
	switch armed {
	case "busy":
		return accountBusy(account, trial)
	case "conflict":
		return RetryResult{OK: false, Status: 409, Code: "conflict", Error: "The reel changed while checking with Instagram — reload and retry."}
	case "processing":
		startPublish(reelID)
	}
	return RetryResult{OK: true, Queued: armed == "queued"}
}

// accountBusy: 429 — the account's publish slots and its queue are full.
func accountBusy(slug string, trial bool) RetryResult {
	return RetryResult{OK: false, Status: 429, Code: "account_busy", RetryAfterS: 60, Queue: queueName(trial),
		Error: fmt.Sprintf("Account %q is busy: %d %spublishes running and %d queued. Try again in a minute.", slug, capFor(bucketFor(slug, trial)), queueWord(trial), config.MAX_QUEUED_PER_ACCOUNT)}
}

// liveRefusal: 409 live_on_instagram — never retried (force cannot override).
func liveRefusal() RetryResult {
	return RetryResult{OK: false, Status: 409, Code: "live_on_instagram",
		Error: "This reel is live on Instagram (the container showed PUBLISHED) but no media id was recorded. Do not retry. DELETE removes only the local record — remove the post on Instagram first."}
}
