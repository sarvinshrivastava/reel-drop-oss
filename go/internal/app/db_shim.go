package app

import "github.com/sarvinshrivastava/reel-drop-oss/go/internal/db"

// Aliases kept for the app's call sites; the code lives in internal/db.

var armRetry = db.ArmRetry
var assignNullAccounts = db.AssignNullAccounts
var claimIdempotencyKey = db.ClaimIdempotencyKey
var claimQueuedReel = db.ClaimQueuedReel
var claimScheduledReel = db.ClaimScheduledReel
var closeMainDB = db.Close
var convertOrphanFailed = db.ConvertOrphanFailed
var convertOrphanQueued = db.ConvertOrphanQueued
var countQueuedForAccount = db.CountQueuedForAccount
var countScheduledForAccount = db.CountScheduledForAccount
var dbFor = db.For
var deleteMetaMain = db.DeleteMetaMain
var dueScheduledReels = db.DueScheduledReels
var failMissedReel = db.FailMissedReel
var failMissedResumedReel = db.FailMissedResumedReel
var failQueuedReel = db.FailQueuedReel
var failScheduledReel = db.FailScheduledReel
var getIdempotencyRow = db.GetIdempotencyRow
var getMeta = db.GetMeta
var getMetaE = db.GetMetaE
var listMetaKeysWithPrefix = db.ListMetaKeysWithPrefix
var getReel = db.GetReel
var reelsByMediaID = db.ReelsByMediaID
var getReelE = db.GetReelE
var insertAgentTokenRow = db.InsertAgentTokenRow
var insertReel = db.InsertReel
var insertReelQueuedWithinCap = db.InsertReelQueuedWithinCap
var insertReelWithinCap = db.InsertReelWithinCap
var linkIdempotencyKey = db.LinkIdempotencyKey
var listAgentTokenRows = db.ListAgentTokenRows
var listCaptionlessScheduled = db.ListCaptionlessScheduled
var listEvictableFiles = db.ListEvictableFiles
var listEvictableNames = db.ListEvictableNames
var listJanitorFiles = db.ListJanitorFiles
var listMatchableReels = db.ListMatchableReels
var listProcessingReels = db.ListProcessingReels
var listReelsFiltered = db.ListReelsFiltered
var listStoredNames = db.ListStoredNames
var markLiveUnconfirmed = db.MarkLiveUnconfirmed
var markReelDeleted = db.MarkReelDeleted
var nextSlotFreeAt = db.NextSlotFreeAt
var pruneIdempotencyKeys = db.PruneIdempotencyKeys
var pruneTerminalReels = db.PruneTerminalReels
var queuedReels = db.QueuedReels
var reelListMode = db.ReelListMode
var reelStats = db.ReelStats
var releaseIdempotencyClaim = db.ReleaseIdempotencyClaim
var releaseStoredName = db.ReleaseStoredName
var rescheduleReel = db.RescheduleReel
var resumeMissedError = db.ResumeMissedError
var revokeAgentTokenRow = db.RevokeAgentTokenRow
var setAgentTokenHash = db.SetAgentTokenHash
var setAgentTokenScopes = db.SetAgentTokenScopes
var setMeta = db.SetMeta
var setReelCover = db.SetReelCover
var setReelEdgeMediaID = db.SetReelEdgeMediaID
var touchAgentTokenRow = db.TouchAgentTokenRow
var updateReelMap = db.UpdateReelMap
var uploaderLabelInUse = db.UploaderLabelInUse
var withFullSync = db.WithFullSync
var withTx = db.WithTx

type AgentTokenRow = db.AgentTokenRow
type PublishSnap = db.PublishSnap
type Reel = db.Reel
type ReelFilter = db.ReelFilter
type ReelInsert = db.ReelInsert
type dbQuerier = db.Querier
type deleteExpect = db.DeleteExpect

var errFullSyncInTx = db.ErrFullSyncInTx
var errRolledBack = db.ErrRolledBack
var errTxInFullSync = db.ErrTxInFullSync

func openDb() error { return db.Open(config.DB_PATH) }

// The db package logs through the app's redacted log ring and reads the late window from config.
func init() {
	db.LogInfo = logInfo
	db.LogWarn = logWarn
	db.LogError = logError
	db.MaxLateMin = func() int64 { return config.SCHEDULE_MAX_LATE_MIN }
}
