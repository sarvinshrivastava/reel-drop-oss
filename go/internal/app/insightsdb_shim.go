package app

import "github.com/sarvinshrivastava/reel-drop-oss/go/internal/insightsdb"

// Aliases kept for the app's call sites; the code lives in internal/insightsdb.

var emptyIgMetrics = insightsdb.EmptyIgMetrics
var igAppendAccountSeries = insightsdb.AppendAccountSeries
var igAppendSnapshot = insightsdb.AppendSnapshot
var igClaimSlug = insightsdb.ClaimSlug
var igCloseDb = insightsdb.CloseDb
var igCountAccountSeries = insightsdb.CountAccountSeries
var igCountMedia = insightsdb.CountMedia
var igCountMediaForAccount = insightsdb.CountMediaForAccount
var igCountSnapshots = insightsdb.CountSnapshots
var igCountSweepsSince = insightsdb.CountSweepsSince
var igDeleteMeta = insightsdb.DeleteMeta
var igExpireAccountSeries = insightsdb.ExpireAccountSeries
var igExpireSnapshots = insightsdb.ExpireSnapshots
var igExpireSweeps = insightsdb.ExpireSweeps
var igGetAccount = insightsdb.GetAccount
var igGetAccountByIgUserID = insightsdb.GetAccountByIgUserID
var igGetAccountBySlug = insightsdb.GetAccountBySlug
var igGetActiveAccountBySlug = insightsdb.GetActiveAccountBySlug
var igGetMedia = insightsdb.GetMedia
var igGetMediaByEdgeID = insightsdb.GetMediaByEdgeID
var igGetMeta = insightsdb.GetMeta
var igInsertSweepRow = insightsdb.InsertSweepRow
var igLastSweepFor = insightsdb.LastSweepFor
var igLatestAccountSeries = insightsdb.LatestAccountSeries
var igLatestSnapshot = insightsdb.LatestSnapshot
var igListAccountSeries = insightsdb.ListAccountSeries
var igListAccounts = insightsdb.ListAccounts
var igListActiveAccounts = insightsdb.ListActiveAccounts
var igListMedia = insightsdb.ListMedia
var igListRecentMediaRows = insightsdb.ListRecentMediaRows
var igListSnapshots = insightsdb.ListSnapshots
var igListSweeps = insightsdb.ListSweeps
var igMaxBackoffUntil = insightsdb.MaxBackoffUntil
var igMetaBackoffUntil = insightsdb.MetaBackoffUntil
var igMetaBootProbeAt = insightsdb.MetaBootProbeAt
var igMetaScopeState = insightsdb.MetaScopeState
var igMetaSweepState = insightsdb.MetaSweepState
var igOpenInsightsDb = insightsdb.OpenInsightsDb
var igRecentViewsFor = insightsdb.RecentViewsFor
var igSeriesForMetric = insightsdb.SeriesForMetric
var igSetAccountActive = insightsdb.SetAccountActive
var igSetMeta = insightsdb.SetMeta
var igShouldAppendAccountSeries = insightsdb.ShouldAppendAccountSeries
var igShouldAppendSnapshot = insightsdb.ShouldAppendSnapshot
var igThinSnapshots = insightsdb.ThinSnapshots
var igUpdateAccountProfile = insightsdb.UpdateAccountProfile
var igUpsertAccountByIdentity = insightsdb.UpsertAccountByIdentity
var igUpsertMedia = insightsdb.UpsertMedia
var igWithDb = insightsdb.WithDb

type IgAccount = insightsdb.Account
type IgAccountSeriesRow = insightsdb.AccountSeriesRow
type IgMedia = insightsdb.Media
type IgSweepRow = insightsdb.SweepRow
type igWriteError = insightsdb.WriteError

var igMetricColumns = insightsdb.MetricColumns

// The insights store logs through the app's redacted log ring.
func init() { insightsdb.LogError = logError }
