package graph

// Instagram Graph API client (official Content
// Publishing API — no scraping). Two hosts, per Meta's two login routes.
// Every call takes the publishing account's context; the token is read from
// THAT account's holder at call time.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/platform/httpx"
)

func HostFor(login IgLoginRoute) string {
	if login == LoginInstagram {
		if Settings().TestMode && Settings().BaseURLInstagram != "" {
			return strings.TrimRight(Settings().BaseURLInstagram, "/")
		}
		return "https://graph.instagram.com"
	}
	if Settings().TestMode && Settings().BaseURLFacebook != "" {
		return strings.TrimRight(Settings().BaseURLFacebook, "/")
	}
	return "https://graph.facebook.com"
}

func baseFor(act IgAccountContext) string {
	return HostFor(act.Login) + "/" + Settings().APIVersion
}

// ------------------------------------------------------------------ errors

type IgFailureKind string

const (
	IgDisconnected       IgFailureKind = "disconnected"
	IgRateLimited        IgFailureKind = "rate_limited"
	IgNoInsightsScope    IgFailureKind = "no_insights_scope"
	IgWrongIDSpace       IgFailureKind = "wrong_id_space"
	IgMetricNotSupported IgFailureKind = "metric_not_supported"
	IgTransient          IgFailureKind = "transient"
)

var RateLimitCodes = map[int64]bool{4: true, 17: true, 32: true, 613: true, 80002: true}

var permissionRe = regexp.MustCompile(`(?i)permission`)
var metricRe = regexp.MustCompile(`(?i)metric`)

// ClassifyIgError: ONE classifier for every Graph caller, in this exact order.
func ClassifyIgError(code, subcode *int64, message string, httpStatus *int) IgFailureKind {
	if code != nil && *code == 190 {
		return IgDisconnected
	}
	if (code != nil && RateLimitCodes[*code]) || (httpStatus != nil && *httpStatus == 429) {
		return IgRateLimited
	}
	if code != nil && (*code == 10 || *code == 200) && permissionRe.MatchString(message) {
		return IgNoInsightsScope
	}
	if code != nil && *code == 100 && subcode != nil && *subcode == 33 {
		return IgWrongIDSpace
	}
	if code != nil && *code == 100 && metricRe.MatchString(message) {
		return IgMetricNotSupported
	}
	return IgTransient
}

type BucUsage struct {
	Type                        *string `json:"type"`
	CallCount                   *int64  `json:"call_count"`
	TotalCputime                *int64  `json:"total_cputime"`
	TotalTime                   *int64  `json:"total_time"`
	EstimatedTimeToRegainAccess *int64  `json:"estimated_time_to_regain_access"`
}

// parseBucHeader: X-Business-Use-Case-Usage JSON keyed by IG user id.
func parseBucHeader(raw string) []BucUsage {
	if raw == "" {
		return nil
	}
	var parsed map[string][]BucUsage
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return nil
	}
	var out []BucUsage
	for _, arr := range parsed {
		out = append(out, arr...)
	}
	return out
}

// parseIgTimestamp: ISO-8601 → epoch ms; Meta emits offsets like "+0000"
// (no colon), which RFC3339 parsing rejects — normalize first.
func parseIgTimestamp(raw any) *int64 {
	s, ok := raw.(string)
	if !ok || s == "" {
		return nil
	}
	try := func(v string) *int64 {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			ms := t.UnixMilli()
			return &ms
		}
		return nil
	}
	if ms := try(s); ms != nil {
		return ms
	}
	re := regexp.MustCompile(`([+-]\d{2})(\d{2})$`)
	if ms := try(re.ReplaceAllString(s, "$1:$2")); ms != nil {
		return ms
	}
	return nil
}

type InstagramError struct {
	Message    string
	Code       *int64
	Type       *string
	Subcode    *int64
	HTTPStatus *int
	Buc        []BucUsage
	Kind       IgFailureKind
}

func (e *InstagramError) Error() string { return e.Message }

func NewInstagramError(message string, code *int64, typ *string, subcode *int64, httpStatus *int, buc []BucUsage) *InstagramError {
	return &InstagramError{
		Message: message, Code: code, Type: typ, Subcode: subcode,
		HTTPStatus: httpStatus, Buc: buc,
		Kind: ClassifyIgError(code, subcode, message, httpStatus),
	}
}

// NewIgAPIError: an InstagramError with an explicit kind — for failures the
// caller classifies itself (transport errors, missing tokens, partial walks).
func NewIgAPIError(message string, kind IgFailureKind) *InstagramError {
	return &InstagramError{Message: message, Kind: kind}
}

func IsWrongIDSpace(err error) bool {
	var ie *InstagramError
	if asError(err, &ie) {
		return ie.Kind == IgWrongIDSpace
	}
	return false
}

// Call: thin HTTP wrapper — URL-encodes params, surfaces Graph errors
// readably, bounds every call. The access token always comes from the
// TARGET ACCOUNT's holder.
func Call(act IgAccountContext, method, path string, params map[string]string, timeoutMs int64) (map[string]any, error) {
	if timeoutMs <= 0 {
		timeoutMs = 30_000
	}
	u, err := url.Parse(baseFor(act) + path)
	if err != nil {
		return nil, err
	}
	form := url.Values{}
	for k, v := range params {
		form.Set(k, v)
	}
	form.Set("access_token", currentIgAccessToken(act.TokenAccountCtx))
	var body *strings.Reader
	if method == "GET" || method == "DELETE" {
		u.RawQuery = form.Encode()
		body = strings.NewReader("")
	} else {
		body = strings.NewReader(form.Encode())
	}
	req, err := http.NewRequestWithContext(context.Background(), method, u.String(), body)
	if err != nil {
		return nil, err
	}
	if method == "POST" {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	respBody, status, headers, err := httpx.Fetch(HTTPClient(), req, timeoutMs)
	if err != nil {
		return nil, err
	}
	buc := parseBucHeader(headers.Get("x-business-use-case-usage"))
	if len(buc) > 0 && buc[0].CallCount != nil {
		logInfo("[ig] BUC call_count=%d%%", *buc[0].CallCount)
	}
	jsonBody := httpx.ToJSON(respBody)

	if status < 200 || status >= 300 || jsonBody["error"] != nil {
		var eCode, eSub *int64
		var eType *string
		eMsg := fmt.Sprintf("Graph API %s %s failed with HTTP %d", method, path, status)
		if eobj, ok := jsonBody["error"].(map[string]any); ok {
			if m, ok := eobj["message"].(string); ok {
				eMsg = m
			}
			if c, ok := eobj["code"].(float64); ok {
				ci := int64(c)
				eCode = &ci
			}
			if s, ok := eobj["error_subcode"].(float64); ok {
				si := int64(s)
				eSub = &si
			}
			if t, ok := eobj["type"].(string); ok {
				eType = &t
			}
		}
		return nil, NewInstagramError(eMsg, eCode, eType, eSub, &status, buc)
	}
	return jsonBody, nil
}

// ResolveAccountID: the IG professional account this account's token can
// publish to. A pinned id (manifest igUserId) short-circuits discovery.
func ResolveAccountID(act IgAccountContext) (id string, username string, err error) {
	pinned := act.IgUserID
	if pinned != "" {
		info, err := Call(act, "GET", "/"+pinned, map[string]string{"fields": "username"}, 0)
		if err == nil {
			if u, ok := info["username"].(string); ok {
				username = u
			}
		}
		return pinned, username, nil
	}

	if act.Login == LoginInstagram {
		meRes, err := Call(act, "GET", "/me", map[string]string{"fields": "user_id,username"}, 0)
		if err != nil {
			return "", "", err
		}
		id, _ = meRes["user_id"].(string)
		if id == "" {
			return "", "", NewInstagramError(
				"Token did not return a user_id. Is it an Instagram Business Login token for a professional account?",
				nil, nil, nil, nil, nil)
		}
		username, _ = meRes["username"].(string)
		return id, username, nil
	}

	pages, err := Call(act, "GET", "/me/accounts", map[string]string{"fields": "name,instagram_business_account{id,username}"}, 0)
	if err != nil {
		return "", "", err
	}
	list, _ := pages["data"].([]any)
	type igAcc struct{ id, username, page string }
	var igAccounts []igAcc
	var names []string
	for _, p := range list {
		pm, _ := p.(map[string]any)
		if pm == nil {
			continue
		}
		name, _ := pm["name"].(string)
		names = append(names, name)
		if ig, ok := pm["instagram_business_account"].(map[string]any); ok {
			if idv, ok := ig["id"].(string); ok && idv != "" {
				un, _ := ig["username"].(string)
				igAccounts = append(igAccounts, igAcc{idv, un, name})
			}
		}
	}
	if len(igAccounts) == 0 {
		joined := strings.Join(names, ", ")
		if joined == "" {
			joined = "none"
		}
		return "", "", NewInstagramError(
			fmt.Sprintf("No Instagram professional account is linked to any Page this token can see (pages: %s). Link the IG account to a Facebook Page and grant the system user access to that Page.", joined),
			nil, nil, nil, nil, nil)
	}
	if len(igAccounts) > 1 {
		var described []string
		for _, a := range igAccounts {
			un := a.username
			if un == "" {
				un = a.id
			}
			described = append(described, fmt.Sprintf("@%s (Page %q)", un, a.page))
		}
		return "", "", NewInstagramError(
			fmt.Sprintf("Multiple Instagram accounts are visible to this token: %s. Set igUserId on this account's manifest entry to pick one explicitly.", strings.Join(described, ", ")),
			nil, nil, nil, nil, nil)
	}
	return igAccounts[0].id, igAccounts[0].username, nil
}

// AccountInfo: display info, for GET /api/account.
func AccountInfo(act IgAccountContext, accountID string) (map[string]any, error) {
	return Call(act, "GET", "/"+accountID, map[string]string{"fields": "username,followers_count,media_count"}, 0)
}

// TokenScopes: scopes granted to the token (best-effort).
func TokenScopes(act IgAccountContext) []string {
	res, err := Call(act, "GET", "/me/permissions", nil, 0)
	if err != nil {
		return nil
	}
	var out []string
	if arr, ok := res["data"].([]any); ok {
		for _, p := range arr {
			if pm, ok := p.(map[string]any); ok {
				if s, ok := pm["permission"].(string); ok {
					out = append(out, s)
				}
			}
		}
	}
	return out
}

type PublishingLimit struct {
	QuotaTotal *int64 `json:"quota_total,omitempty"`
	QuotaUsed  int64  `json:"quota_used"`
}

// FetchPublishingLimit: current 24h publishing quota; failure = "unknown" (nil).
func FetchPublishingLimit(act IgAccountContext, accountID string) *PublishingLimit {
	res, err := Call(act, "GET", "/"+accountID+"/content_publishing_limit", nil, 0)
	if err != nil {
		return nil
	}
	num := func(v any) (int64, bool) {
		switch t := v.(type) {
		case float64:
			return int64(t), true
		case string:
			n, err := strconv.ParseInt(t, 10, 64)
			return n, err == nil
		}
		return 0, false
	}
	if total, ok := num(res["quota_total"]); ok && res["quota_total"] != nil {
		used, _ := num(res["quota_used"])
		return &PublishingLimit{QuotaTotal: &total, QuotaUsed: used}
	}
	if arr, ok := res["data"].([]any); ok && len(arr) > 0 {
		if row, ok := arr[0].(map[string]any); ok {
			total, tok := num(row["quota_total"])
			used, _ := num(row["quota_used"])
			var tp *int64
			if tok && total > 0 {
				tp = &total
			}
			return &PublishingLimit{QuotaTotal: tp, QuotaUsed: used}
		}
	}
	return nil
}

// CreateReelsContainer: step 1 — a REELS media container for a public video URL.
func CreateReelsContainer(act IgAccountContext, accountID, videoURL string, caption *string, shareToFeed bool, coverURL *string, thumbOffsetMs *int64, trialStrategy string) (string, error) {
	params := map[string]string{"media_type": "REELS", "video_url": videoURL}
	if caption != nil && *caption != "" {
		params["caption"] = *caption
	}
	if trialStrategy != "" {
		// Trial reels: Meta takes trial_params as a JSON string and share_to_feed is omitted.
		tp, mErr := json.Marshal(map[string]string{"graduation_strategy": trialStrategy})
		if mErr != nil {
			return "", fmt.Errorf("marshal trial_params: %w", mErr)
		}
		params["trial_params"] = string(tp)
	} else if shareToFeed {
		params["share_to_feed"] = "true"
	}
	if coverURL != nil && *coverURL != "" {
		params["cover_url"] = *coverURL
	} else if thumbOffsetMs != nil {
		params["thumb_offset"] = strconv.FormatInt(*thumbOffsetMs, 10)
	}
	res, err := Call(act, "POST", "/"+accountID+"/media", params, 0)
	if err != nil {
		return "", err
	}
	id, _ := res["id"].(string)
	if id == "" {
		return "", NewInstagramError("Container creation returned no id", nil, nil, nil, nil, nil)
	}
	return id, nil
}

func ContainerStatus(act IgAccountContext, containerID string) (statusCode string, status string, err error) {
	res, err := Call(act, "GET", "/"+containerID, map[string]string{"fields": "status_code,status"}, 0)
	if err != nil {
		return "", "", err
	}
	statusCode, _ = res["status_code"].(string)
	status, _ = res["status"].(string)
	return statusCode, status, nil
}

// PublishContainer: step 3 — publish a FINISHED container. Returns the media id.
func PublishContainer(act IgAccountContext, accountID, containerID string) (string, error) {
	res, err := Call(act, "POST", "/"+accountID+"/media_publish", map[string]string{"creation_id": containerID}, 0)
	if err != nil {
		return "", err
	}
	id, _ := res["id"].(string)
	if id == "" {
		return "", NewInstagramError("Publish returned no media id", nil, nil, nil, nil, nil)
	}
	return id, nil
}

func MediaPermalink(act IgAccountContext, mediaID string) *string {
	res, err := Call(act, "GET", "/"+mediaID, map[string]string{"fields": "permalink"}, 0)
	if err != nil {
		return nil
	}
	if p, ok := res["permalink"].(string); ok && p != "" {
		return &p
	}
	return nil
}

// DeleteMediaE: DeleteMedia that returns the Graph error (an unconfirmed outcome
// must not read as a refusal). ok is false with a nil error when Instagram answered
// without success.
func DeleteMediaE(act IgAccountContext, mediaID string) (bool, error) {
	res, err := Call(act, "DELETE", "/"+mediaID, nil, 0)
	if err != nil {
		logWarn("[ig] deleting media %s failed: %s", mediaID, redact(err.Error()))
		return false, err
	}
	ok, _ := res["success"].(bool)
	return ok, nil
}

// DeleteMedia: best-effort (needs instagram_manage_contents).
func DeleteMedia(act IgAccountContext, mediaID string) bool {
	res, err := Call(act, "DELETE", "/"+mediaID, nil, 0)
	if err != nil {
		logWarn("[ig] deleting media %s failed: %s", mediaID, redact(err.Error()))
		return false
	}
	ok, _ := res["success"].(bool)
	return ok
}

// ── comments ───────────────────────────────────────────────────────────────

type IgComment struct {
	ID             string         `json:"id"`
	Text           string         `json:"text"`
	Timestamp      string         `json:"timestamp"`
	Username       *string        `json:"username,omitempty"`
	LikeCount      *int64         `json:"like_count,omitempty"`
	Hidden         *bool          `json:"hidden,omitempty"`
	ParentID       *string        `json:"parent_id,omitempty"`
	Replies        *IgCommentPage `json:"replies,omitempty"`
	HasMoreReplies bool           `json:"has_more_replies,omitempty"`
}

type IgCommentPage struct {
	Data  []IgComment `json:"data"`
	After *string     `json:"after"`
}

const commentFields = "id,text,timestamp,username,like_count,hidden,parent_id"

func NextCursor(paging any) *string {
	pm, _ := paging.(map[string]any)
	if pm == nil {
		return nil
	}
	nextStr, hasNext := pm["next"].(string)
	cursors, _ := pm["cursors"].(map[string]any)
	after, _ := cursors["after"].(string)
	if hasNext && nextStr != "" && after != "" {
		return &after
	}
	return nil
}

func toIgComment(raw map[string]any) IgComment {
	c := IgComment{Text: "", Timestamp: ""}
	if v, ok := raw["id"]; ok {
		c.ID = fmt.Sprintf("%v", v)
	}
	if v, ok := raw["text"].(string); ok {
		c.Text = v
	}
	if v, ok := raw["timestamp"].(string); ok {
		c.Timestamp = v
	}
	if v, ok := raw["username"].(string); ok {
		c.Username = &v
	}
	if v, ok := raw["like_count"].(float64); ok {
		n := int64(v)
		c.LikeCount = &n
	}
	if v, ok := raw["hidden"].(bool); ok {
		c.Hidden = &v
	}
	if v, ok := raw["parent_id"].(string); ok {
		c.ParentID = &v
	}
	if replies, ok := raw["replies"].(map[string]any); ok {
		if data, ok := replies["data"].([]any); ok {
			page := &IgCommentPage{After: NextCursor(replies["paging"])}
			for _, r := range data {
				if rm, ok := r.(map[string]any); ok {
					page.Data = append(page.Data, toIgComment(rm))
				}
			}
			c.Replies = page
			c.HasMoreReplies = page.After != nil
		}
	}
	return c
}

func commentPage(jsonBody map[string]any) IgCommentPage {
	page := IgCommentPage{After: NextCursor(jsonBody["paging"])}
	if data, ok := jsonBody["data"].([]any); ok {
		for _, r := range data {
			if rm, ok := r.(map[string]any); ok {
				page.Data = append(page.Data, toIgComment(rm))
			}
		}
	}
	return page
}

// ListComments: GET /{media}/comments — one page (<=50), newest first.
func ListComments(act IgAccountContext, mediaID string, limit int64, after string, withReplies bool) (IgCommentPage, error) {
	fields := commentFields
	if withReplies {
		fields = commentFields + ",replies{" + commentFields + "}"
	}
	params := map[string]string{"fields": fields, "limit": strconv.FormatInt(limit, 10)}
	if after != "" {
		params["after"] = after
	}
	res, err := Call(act, "GET", "/"+mediaID+"/comments", params, 0)
	if err != nil {
		return IgCommentPage{}, err
	}
	return commentPage(res), nil
}

func ListRepliesGraph(act IgAccountContext, commentID string, limit int64, after string) (IgCommentPage, error) {
	params := map[string]string{"fields": commentFields, "limit": strconv.FormatInt(limit, 10)}
	if after != "" {
		params["after"] = after
	}
	res, err := Call(act, "GET", "/"+commentID+"/replies", params, 0)
	if err != nil {
		return IgCommentPage{}, err
	}
	return commentPage(res), nil
}

// createdID: a 2xx without an id is an UNCONFIRMED write.
func createdID(res map[string]any, what string) (string, error) {
	id, _ := res["id"].(string)
	if id == "" {
		return "", NewInstagramError("Graph answered without a "+what+" id", nil, nil, nil, nil, nil)
	}
	return id, nil
}

func CreateCommentGraph(act IgAccountContext, mediaID, message string) (string, error) {
	res, err := Call(act, "POST", "/"+mediaID+"/comments", map[string]string{"message": message}, 0)
	if err != nil {
		return "", err
	}
	return createdID(res, "comment")
}

func CreateReplyGraph(act IgAccountContext, commentID, message string) (string, error) {
	res, err := Call(act, "POST", "/"+commentID+"/replies", map[string]string{"message": message}, 0)
	if err != nil {
		return "", err
	}
	return createdID(res, "reply")
}

func SetCommentHidden(act IgAccountContext, commentID string, hidden bool) error {
	v := "false"
	if hidden {
		v = "true"
	}
	_, err := Call(act, "POST", "/"+commentID, map[string]string{"hide": v}, 0)
	return err
}

func DeleteCommentGraph(act IgAccountContext, commentID string) error {
	_, err := Call(act, "DELETE", "/"+commentID, nil, 0)
	return err
}

type RecentMediaItem struct {
	ID               string  `json:"id"`
	Permalink        *string `json:"permalink"`
	Caption          *string `json:"caption"`
	TimestampMs      *int64  `json:"timestampMs"`
	MediaProductType *string `json:"media_product_type"`
}

func mapRecentMedia(data []any) []RecentMediaItem {
	var out []RecentMediaItem
	for _, m := range data {
		mm, _ := m.(map[string]any)
		if mm == nil {
			continue
		}
		item := RecentMediaItem{TimestampMs: parseIgTimestamp(mm["timestamp"])}
		if v, ok := mm["id"]; ok {
			item.ID = fmt.Sprintf("%v", v)
		}
		if v, ok := mm["permalink"].(string); ok {
			item.Permalink = &v
		}
		if v, ok := mm["caption"].(string); ok {
			item.Caption = &v
		}
		if v, ok := mm["media_product_type"].(string); ok {
			item.MediaProductType = &v
		}
		out = append(out, item)
	}
	return out
}

// ListRecentMedia: one page of the account's recent media (edge ids).
func ListRecentMedia(act IgAccountContext, igUserID string, limit int64) ([]RecentMediaItem, error) {
	res, err := Call(act, "GET", "/"+igUserID+"/media", map[string]string{
		"fields": "id,permalink,caption,timestamp,media_product_type",
		"limit":  strconv.FormatInt(limit, 10),
	}, 0)
	if err != nil {
		return nil, err
	}
	data, _ := res["data"].([]any)
	return mapRecentMedia(data), nil
}

// ListRecentMediaPage: one page plus whether Graph has more (paging.next).
func ListRecentMediaPage(act IgAccountContext, igUserID string, limit int64) ([]RecentMediaItem, bool, error) {
	res, err := Call(act, "GET", "/"+igUserID+"/media", map[string]string{
		"fields": "id,permalink,caption,timestamp,media_product_type",
		"limit":  strconv.FormatInt(limit, 10),
	}, 0)
	if err != nil {
		return nil, false, err
	}
	data, _ := res["data"].([]any)
	paging, _ := res["paging"].(map[string]any)
	nextStr, _ := paging["next"].(string)
	return mapRecentMedia(data), nextStr != "", nil
}

// ObjectUsername: GET /{id}?fields=username (facebook login only).
func ObjectUsername(act IgAccountContext, id string) (*string, error) {
	res, err := Call(act, "GET", "/"+id, map[string]string{"fields": "username"}, 0)
	if err != nil {
		return nil, err
	}
	if u, ok := res["username"].(string); ok && u != "" {
		return &u, nil
	}
	return nil, nil
}

// MediaInfo: GET /{media}?fields=username,media_product_type — who owns a media
// object and what kind it is (REELS, FEED, STORY…). Either may be nil.
func MediaInfo(act IgAccountContext, id string) (username, productType *string, err error) {
	res, err := Call(act, "GET", "/"+id, map[string]string{"fields": "username,media_product_type"}, 0)
	if err != nil {
		return nil, nil, err
	}
	if u, ok := res["username"].(string); ok && u != "" {
		username = &u
	}
	if t, ok := res["media_product_type"].(string); ok && t != "" {
		productType = &t
	}
	return username, productType, nil
}

// CommentMedia: GET /{comment}?fields=media{id,username} — the post a comment sits on.
func CommentMedia(act IgAccountContext, commentID string) (mediaID string, username *string, err error) {
	res, err := Call(act, "GET", "/"+commentID, map[string]string{"fields": "media{id,username}"}, 0)
	if err != nil {
		return "", nil, err
	}
	media, _ := res["media"].(map[string]any)
	if media == nil {
		return "", nil, nil
	}
	mediaID, _ = media["id"].(string)
	if mediaID == "" {
		return "", nil, nil
	}
	if u, ok := media["username"].(string); ok && u != "" {
		username = &u
	}
	return mediaID, username, nil
}
