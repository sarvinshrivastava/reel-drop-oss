package graph

// Insights reads over reel-drop's one Graph
// client. ID-SPACE DISCIPLINE: media ids ONLY come from the
// /{ig-user-id}/media edge enumeration.

import (
	"fmt"
	"math"
	"net/url"
	"strconv"
)

// igReadTimeoutMs: sweep reads are bounded tighter than publishes.
const igReadTimeoutMs = 15_000

// H1: media pages carry nested insights and timed out at 15 s with 100 per
// page (prod sweep notes): smaller pages, a longer read and one retry.
const (
	igMediaPageSize      = 25
	igMediaReadTimeoutMs = 45_000
	igMediaPageRetries   = 1
	// PAGING_MAX_PAGES was sized for pages of 100; keep its reach in media.
	igMediaPagesPerLegacyPage = 100 / igMediaPageSize
)

// igGet: GET through the shared client. A missing token or transport failure
// becomes a transient error (retry next sweep).
func igGet(act IgAccountContext, path string, params map[string]string) (map[string]any, error) {
	return igGetWith(act, path, params, igReadTimeoutMs, 0)
}

// igGetWith: igGet with its own read timeout, retrying a transport failure
// (timeout, reset) up to `retries` times. Graph errors are never retried: BUC
// and auth codes must halt the sweep at once.
func igGetWith(act IgAccountContext, path string, params map[string]string, timeoutMs int64, retries int) (map[string]any, error) {
	if !hasIgToken(act.TokenAccountCtx) {
		return nil, NewIgAPIError(fmt.Sprintf("no token for %s", vaultKeyLabel(act.TokenKey)), IgTransient)
	}
	var res map[string]any
	var err error
	for attempt := 0; ; attempt++ {
		res, err = Call(act, "GET", path, params, timeoutMs)
		var ie *InstagramError
		if err == nil || asError(err, &ie) || attempt >= retries {
			break
		}
	}
	if err != nil {
		var ie *InstagramError
		if asError(err, &ie) {
			return nil, err
		}
		// A *url.Error's text embeds the request URL, which carries access_token
		// (X2): keep only the cause, and redact for good measure.
		cause := err
		var ue *url.Error
		if asError(err, &ue) {
			cause = ue.Err
		}
		return nil, NewIgAPIError(fmt.Sprintf("Transport failure calling %s: %s", path, redact(cause.Error())), IgTransient)
	}
	return res, nil
}

// ----------------------------------------------------------------- mapping

type AccountNode struct {
	Username       *string
	FollowersCount *int64
	FollowsCount   *int64
	MediaCount     *int64
}

type igNormalizedMedia struct {
	ID               string
	MediaProductType *string
	MediaType        *string
	Timestamp        *int64
	Permalink        *string
	Caption          *string
	LikeCount        *int64
	CommentsCount    *int64
	Insights         map[string]*float64
}

func igToNum(v any) *float64 {
	if v == nil || v == "" {
		return nil
	}
	switch n := v.(type) {
	case float64:
		return &n
	case string:
		f, err := strconv.ParseFloat(n, 64)
		if err != nil {
			return nil
		}
		return &f
	}
	return nil
}

// igMapInsightsData: insights.data[].name → value. Missing metric → nil,
// NEVER 0 (the API returns an empty data set instead of 0).
func igMapInsightsData(data any) map[string]*float64 {
	out := map[string]*float64{}
	arr, ok := data.([]any)
	if !ok {
		return out
	}
	for _, entry := range arr {
		em, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		name, _ := em["name"].(string)
		if name == "" {
			continue
		}
		var value any
		if tv, ok := em["total_value"].(map[string]any); ok {
			value = tv["value"]
		}
		if value == nil {
			if vals, ok := em["values"].([]any); ok && len(vals) > 0 {
				if v0, ok := vals[0].(map[string]any); ok {
					value = v0["value"]
				}
			}
		}
		out[name] = igToNum(value)
	}
	return out
}

func igMapMediaNode(obj map[string]any) igNormalizedMedia {
	m := igNormalizedMedia{ID: fmt.Sprintf("%v", obj["id"])}
	if s, ok := obj["media_product_type"].(string); ok {
		m.MediaProductType = &s
	}
	if s, ok := obj["media_type"].(string); ok {
		m.MediaType = &s
	}
	m.Timestamp = parseIgTimestamp(obj["timestamp"])
	if s, ok := obj["permalink"].(string); ok {
		m.Permalink = &s
	}
	if s, ok := obj["caption"].(string); ok {
		m.Caption = &s
	}
	m.LikeCount = ToI64Ptr(igToNum(obj["like_count"]))
	m.CommentsCount = ToI64Ptr(igToNum(obj["comments_count"]))
	var insightsData any
	if ins, ok := obj["insights"].(map[string]any); ok {
		insightsData = ins["data"]
	}
	m.Insights = igMapInsightsData(insightsData)
	return m
}

func ToI64Ptr(f *float64) *int64 {
	if f == nil {
		return nil
	}
	// Round half away from zero (R10): Graph numbers are stored as given and
	// Graph sends integers; truncation would turn 12.6 into 12.
	n := int64(math.Round(*f))
	return &n
}

// IsReelMedia: media_product_type === 'REELS'; media_type=VIDEO fallback.
func IsReelMedia(m igNormalizedMedia) bool {
	if m.MediaProductType != nil {
		return *m.MediaProductType == "REELS"
	}
	return m.MediaType != nil && *m.MediaType == "VIDEO"
}

const igFullMediaFields = "id,media_product_type,media_type,timestamp,permalink,caption," +
	"insights.metric(views,reach,likes,comments,saved,shares,total_interactions)"

const igDegradedMediaFields = "id,media_product_type,media_type,timestamp,permalink,caption,like_count,comments_count"

// igExtractAfterParam: pull the `after` cursor out of a paging.next URL.
func igExtractAfterParam(nextURL string) string {
	if nextURL == "" {
		return ""
	}
	u, err := url.Parse(nextURL)
	if err != nil {
		return ""
	}
	return u.Query().Get("after")
}

// ------------------------------------------------------------------ reads

// AccountNodeRead: 1. account node — needs only instagram_business_basic.
func AccountNodeRead(act IgAccountContext, igUserID string) (*AccountNode, error) {
	body, err := igGet(act, "/"+igUserID, map[string]string{"fields": "username,followers_count,follows_count,media_count"})
	if err != nil {
		return nil, err
	}
	n := &AccountNode{
		FollowersCount: ToI64Ptr(igToNum(body["followers_count"])),
		FollowsCount:   ToI64Ptr(igToNum(body["follows_count"])),
		MediaCount:     ToI64Ptr(igToNum(body["media_count"])),
	}
	if s, ok := body["username"].(string); ok {
		n.Username = &s
	}
	return n, nil
}

type igMediaPageResult struct {
	Data  []igNormalizedMedia
	Next  string
	After string
}

func igMediaPage(act IgAccountContext, igUserID, fields string, limit int64, after string) (*igMediaPageResult, error) {
	if limit <= 0 {
		limit = igMediaPageSize
	}
	params := map[string]string{"fields": fields, "limit": strconv.FormatInt(limit, 10)}
	if after != "" {
		params["after"] = after
	}
	body, err := igGetWith(act, "/"+igUserID+"/media", params, igMediaReadTimeoutMs, igMediaPageRetries)
	if err != nil {
		return nil, err
	}
	out := &igMediaPageResult{}
	if data, ok := body["data"].([]any); ok {
		for _, m := range data {
			mm, ok := m.(map[string]any)
			if !ok {
				continue
			}
			idStr, _ := mm["id"].(string)
			if idStr == "" {
				continue // an id-less node can't be addressed
			}
			out.Data = append(out.Data, igMapMediaNode(mm))
		}
	}
	if paging, ok := body["paging"].(map[string]any); ok {
		if s, ok := paging["next"].(string); ok {
			out.Next = s
		}
		if cursors, ok := paging["cursors"].(map[string]any); ok {
			if s, ok := cursors["after"].(string); ok {
				out.After = s
			}
		}
	}
	return out, nil
}

type igMediaWalk struct {
	Media  []igNormalizedMedia
	Pages  int
	Capped bool
	Failed error // the page error that ended the walk early
}

// ListAllMedia: 2. full media walk following paging.next.
func ListAllMedia(act IgAccountContext, igUserID, mode string, maxPages int) igMediaWalk {
	fields := igFullMediaFields
	if mode != "full" {
		fields = igDegradedMediaFields
	}
	var out igMediaWalk
	after := ""
	for {
		out.Pages++
		page, err := igMediaPage(act, igUserID, fields, 0, after)
		if err != nil {
			var ie *InstagramError
			if asError(err, &ie) {
				out.Failed = err
			} else {
				out.Failed = NewIgAPIError(err.Error(), IgTransient)
			}
			return out
		}
		out.Media = append(out.Media, page.Data...)
		after = page.After
		if after == "" {
			after = igExtractAfterParam(page.Next)
		}
		if after == "" {
			return out
		}
		if out.Pages >= maxPages*igMediaPagesPerLegacyPage {
			out.Capped = true
			return out
		}
	}
}

// AccountInsights: 3. account insights (period=day, total_value).
func AccountInsights(act IgAccountContext, igUserID string) (map[string]*float64, error) {
	body, err := igGet(act, "/"+igUserID+"/insights", map[string]string{
		"metric": "views,reach,accounts_engaged", "period": "day", "metric_type": "total_value",
	})
	if err != nil {
		return nil, err
	}
	return igMapInsightsData(body["data"]), nil
}

// ReelInsights: 4. reel-specific metrics, per REELS media only.
func ReelInsights(act IgAccountContext, mediaID string) (map[string]*float64, error) {
	body, err := igGet(act, "/"+mediaID+"/insights", map[string]string{
		"metric": "ig_reels_avg_watch_time,ig_reels_video_view_total_time,reels_skip_rate",
	})
	if err != nil {
		return nil, err
	}
	return igMapInsightsData(body["data"]), nil
}

// Me: self-seed — resolve the account id from the token (IGAA shape).
func Me(act IgAccountContext) (string, *string, error) {
	body, err := igGet(act, "/me", map[string]string{"fields": "user_id,username"})
	if err != nil {
		return "", nil, err
	}
	userID := body["user_id"]
	if userID == nil {
		userID = body["id"]
	}
	if userID == nil {
		return "", nil, NewIgAPIError("/me returned no user id", IgTransient)
	}
	var username *string
	if s, ok := body["username"].(string); ok {
		username = &s
	}
	return fmt.Sprintf("%v", userID), username, nil
}
