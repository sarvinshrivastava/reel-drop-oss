package app

// Local video files under VIDEOS_DIR — usage
// accounting and every removal. DB first, file second: a crash in between
// leaves an orphan file (collected by the janitor), never a row pointing at
// a missing file.

import (
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
)

// storedNameRe: the shape of every stored upload name: `<reel id>.<ext>`.
var storedNameRe = regexp.MustCompile(`(?i)^[a-f0-9]{32}\.[a-z0-9]{1,5}$`)

const orphanMinAgeMs = 3_600_000

// In-flight uploads: stored name → bytes reserved for it.
var (
	reservationsMu sync.Mutex
	reservations   = map[string]reservation{}
	statfsWarned   bool
	lastRefusal    string // "" | "budget" | "disk_floor"
)

type reservation struct {
	bytes int64
	token int64
}

var reservationSeq int64

// reserveMu serializes reserveVideoRoom (X11).
var reserveMu sync.Mutex

// freeDiskBytes: free bytes on the volume holding VIDEOS_DIR. 0 with
// ok=false when statfs fails: the floor check is skipped (warned once).
func freeDiskBytes() (int64, bool) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(config.VIDEOS_DIR, &st); err != nil {
		reservationsMu.Lock()
		if !statfsWarned {
			statfsWarned = true
			logWarn("[storage] free-disk check unavailable (%s) — the disk floor is not enforced", err.Error())
		}
		reservationsMu.Unlock()
		return 0, false
	}
	return int64(st.Bavail) * int64(st.Bsize), true //nolint:gosec // G115: statfs block counts and size fit in int64 on any real filesystem
}

// lastReserveRefusal: why the last reserveVideoRoom answered nil.
func lastReserveRefusal() string {
	reservationsMu.Lock()
	defer reservationsMu.Unlock()
	return lastRefusal
}

// unwrittenReserved: bytes other in-flight uploads reserved but not written.
func unwrittenReserved(exclude string) int64 {
	reservationsMu.Lock()
	defer reservationsMu.Unlock()
	var sum int64
	for name, r := range reservations {
		if name == exclude {
			continue
		}
		var written int64
		if st, err := os.Stat(filepath.Join(config.VIDEOS_DIR, name)); err == nil {
			written = st.Size()
		}
		if r.bytes-written > 0 {
			sum += r.bytes - written
		}
	}
	return sum
}

type regularFile struct {
	Name    string
	Size    int64
	MtimeMs int64
}

// listRegularFiles: regular files in `dir` (an absent dir is empty).
func listRegularFiles(dir string) []regularFile {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []regularFile
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		out = append(out, regularFile{Name: e.Name(), Size: info.Size(), MtimeMs: info.ModTime().UnixMilli()})
	}
	return out
}

// usageBytes: bytes used by VIDEOS_DIR, counting each in-flight upload ONCE
// at its worst case. `exclude`'s reservation is ignored.
func usageBytes(exclude string) int64 {
	sizes := map[string]int64{}
	for _, f := range listRegularFiles(config.VIDEOS_DIR) {
		sizes[f.Name] = f.Size
	}
	reservationsMu.Lock()
	defer reservationsMu.Unlock()
	var sum int64
	for name, size := range sizes {
		if _, ok := reservations[name]; !ok || name == exclude {
			sum += size
		}
	}
	for name, r := range reservations {
		if name == exclude {
			continue
		}
		s := sizes[name]
		if r.bytes > s {
			s = r.bytes
		}
		sum += s
	}
	return sum
}

func videoUsageBytes() int64 { return usageBytes("") }

func videoFileCount() int { return len(listRegularFiles(config.VIDEOS_DIR)) }

func videoBudgetBytes() int64 { return config.STORAGE_VIDEO_BUDGET_BYTES }

func reservedVideoBytes() int64 {
	reservationsMu.Lock()
	defer reservationsMu.Unlock()
	var sum int64
	for _, r := range reservations {
		sum += r.bytes
	}
	return sum
}

// VideoReservation: releases only this reservation (idempotent).
type VideoReservation struct {
	name  string
	token int64
}

func (r *VideoReservation) Release() {
	reservationsMu.Lock()
	defer reservationsMu.Unlock()
	if cur, ok := reservations[r.name]; ok && cur.token == r.token {
		delete(reservations, r.name)
	}
}

// reserveVideoRoom: reserve `need` bytes for the upload stored as
// `storedName`. Evicts failed/deleted files (oldest terminal first) until it
// fits; nothing left to evict → nil (the caller answers 507).
//
// X11: reserveMu holds the whole measure → evict → reserve sequence with no
// yield in between. Lock order: reserveMu →
// dbMu (eviction writes) → reservationsMu; no network call under it.
func reserveVideoRoom(storedName string, need int64) *VideoReservation {
	reserveMu.Lock()
	defer reserveMu.Unlock()
	reservationsMu.Lock()
	lastRefusal = ""
	reservationsMu.Unlock()
	budget := videoBudgetBytes()
	floor := config.STORAGE_MIN_FREE_BYTES
	usage := usageBytes(storedName)
	free, freeOK := freeDiskBytes()
	// Host disk after this upload and every other in-flight one is written.
	diskShort := func(f int64, ok bool) bool {
		return floor > 0 && ok && f-unwrittenReserved(storedName)-need < floor
	}
	if usage+need > budget || diskShort(free, freeOK) {
		// Pre-check: if evicting everything still could not make room, evict nothing.
		sizes := map[string]int64{}
		for _, f := range listRegularFiles(config.VIDEOS_DIR) {
			sizes[f.Name] = f.Size
		}
		var evictable int64
		for _, n := range listEvictableNames(appCtx) {
			evictable += sizes[n]
		}
		if usage-evictable+need > budget {
			reservationsMu.Lock()
			lastRefusal = "budget"
			reservationsMu.Unlock()
			return nil
		}
		if freeOK && diskShort(free+evictable, true) {
			reservationsMu.Lock()
			lastRefusal = "disk_floor"
			reservationsMu.Unlock()
			return nil
		}
	}
	tried := map[string]bool{}
	for {
		budgetOK := usageBytes(storedName)+need <= budget
		f, ok := freeDiskBytes()
		if budgetOK && !diskShort(f, ok) {
			reservationsMu.Lock()
			reservationSeq++
			tok := reservationSeq
			reservations[storedName] = reservation{bytes: need, token: tok}
			reservationsMu.Unlock()
			return &VideoReservation{name: storedName, token: tok}
		}
		var next *struct {
			ID         string
			StoredName string
		}
		for _, c := range listEvictableFiles(appCtx, 10) {
			c := c
			if !tried[c.ID] {
				next = &c
				break
			}
		}
		if next == nil {
			reservationsMu.Lock()
			if budgetOK {
				lastRefusal = "disk_floor"
			} else {
				lastRefusal = "budget"
			}
			reservationsMu.Unlock()
			return nil
		}
		tried[next.ID] = true
		if removeFileIfReleased(next.ID, next.StoredName, []string{"failed", "deleted"}) {
			logInfo("[storage] evicted the video file of reel %s to make room for an upload", next.ID)
		}
	}
}

// removeFileIfReleased: remove a reel's file iff its row still holds
// `storedName` in one of `statuses`. Never panics on rm failure (the orphan
// pass retries). True ⇔ the row gave up the file.
func removeFileIfReleased(id, storedName string, statuses []string) bool {
	if !releaseStoredName(appCtx, id, storedName, statuses) {
		return false
	}
	if err := os.Remove(filepath.Join(config.VIDEOS_DIR, storedName)); err != nil && !os.IsNotExist(err) {
		logWarn("[files] could not remove %s (orphan pass retries): %s", storedName, err.Error())
	}
	invalidateProbeCache(storedName)
	return true
}

// sweepVideoFiles: the janitor — published reels' files, failed/deleted
// files past retention, orphan files older than an hour. Returns removals.
func sweepVideoFiles(now int64, inFlight map[string]bool) int {
	if inFlight == nil {
		reservationsMu.Lock()
		inFlight = map[string]bool{}
		for name := range reservations {
			inFlight[name] = true
		}
		reservationsMu.Unlock()
	}
	removed := 0
	cutoff := now - config.FILE_RETENTION_HOURS*3_600_000
	for _, row := range listJanitorFiles(appCtx, cutoff) {
		if row.StoredName == nil {
			continue
		}
		if removeFileIfReleased(row.ID, *row.StoredName, []string{row.Status}) {
			removed++
			logInfo("[cleanup] removed video file for %s reel %s", row.Status, row.ID)
		}
	}
	known := listStoredNames(appCtx)
	for _, f := range listRegularFiles(config.VIDEOS_DIR) {
		if !storedNameRe.MatchString(f.Name) || known[f.Name] || inFlight[f.Name] {
			continue
		}
		if f.MtimeMs >= now-orphanMinAgeMs {
			continue
		}
		if err := os.Remove(filepath.Join(config.VIDEOS_DIR, f.Name)); err != nil && !os.IsNotExist(err) {
			logWarn("[cleanup] could not remove orphan %s: %s", f.Name, err.Error())
			continue
		}
		invalidateProbeCache(f.Name)
		removed++
		logInfo("[cleanup] removed orphan video file %s", f.Name)
	}
	return removed
}
