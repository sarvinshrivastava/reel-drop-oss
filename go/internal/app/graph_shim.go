package app

import (
	"net/http"

	"github.com/sarvinshrivastava/reel-drop-oss/go/internal/graph"
)

// Aliases kept for the app's call sites; the Graph client lives in internal/graph.

type IgLoginRoute = graph.IgLoginRoute
type TokenAccountCtx = graph.TokenAccountCtx
type IgAccountContext = graph.IgAccountContext
type IgCommentPage = graph.IgCommentPage
type InstagramError = graph.InstagramError
type RecentMediaItem = graph.RecentMediaItem
type igAccountNode = graph.AccountNode

const (
	LoginFacebook  = graph.LoginFacebook
	LoginInstagram = graph.LoginInstagram
)

var accountInfo = graph.AccountInfo
var commentMedia = graph.CommentMedia
var containerStatus = graph.ContainerStatus
var createCommentGraph = graph.CreateCommentGraph
var createReelsContainer = graph.CreateReelsContainer
var createReplyGraph = graph.CreateReplyGraph
var deleteCommentGraph = graph.DeleteCommentGraph
var deleteMedia = graph.DeleteMedia
var deleteMediaE = graph.DeleteMediaE
var hostFor = graph.HostFor
var igAccountInsights = graph.AccountInsights
var igAccountNodeRead = graph.AccountNodeRead
var igCall = graph.Call
var igIsReelMedia = graph.IsReelMedia
var igListAllMedia = graph.ListAllMedia
var igMe = graph.Me
var igReelInsights = graph.ReelInsights
var isWrongIDSpace = graph.IsWrongIDSpace
var listComments = graph.ListComments
var listRecentMedia = graph.ListRecentMedia
var listRecentMediaPage = graph.ListRecentMediaPage
var listRepliesGraph = graph.ListRepliesGraph
var mediaPermalink = graph.MediaPermalink
var newIgAPIError = graph.NewIgAPIError
var newInstagramError = graph.NewInstagramError
var mediaInfo = graph.MediaInfo
var objectUsername = graph.ObjectUsername
var publishContainer = graph.PublishContainer
var publishingLimit = graph.FetchPublishingLimit
var resolveAccountID = graph.ResolveAccountID
var setCommentHidden = graph.SetCommentHidden
var toI64Ptr = graph.ToI64Ptr
var tokenScopes = graph.TokenScopes
var IgDisconnected = graph.IgDisconnected
var IgMetricNotSupported = graph.IgMetricNotSupported
var IgNoInsightsScope = graph.IgNoInsightsScope
var IgRateLimited = graph.IgRateLimited
var IgTransient = graph.IgTransient
var IgWrongIDSpace = graph.IgWrongIDSpace
var rateLimitCodes = graph.RateLimitCodes

func init() {
	graph.Settings = func() graph.Config {
		return graph.Config{TestMode: config.TEST_MODE, BaseURLInstagram: config.GRAPH_BASE_URL_INSTAGRAM,
			BaseURLFacebook: config.GRAPH_BASE_URL_FACEBOOK, APIVersion: config.IG_API_VERSION}
	}
	graph.HTTPClient = func() *http.Client { return defaultHTTPClient }
	graph.CurrentToken = currentIgAccessToken
	graph.VaultKeyLabel = vaultKeyLabel
	graph.LogInfo = logInfo
	graph.LogWarn = logWarn
}
