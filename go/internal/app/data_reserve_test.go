package app

import (
	"testing"
	"time"
)

// R28 prep: the publish slot is registered by reserveActive (inside the
// admission/claim DB scope, wired by the coordinator) and the pipeline starts
// after commit with startPublish. beforeStartPublish lets tests hold the gap.
func TestReserveActiveThenStartPublish(t *testing.T) {
	newTestDB(t)
	g := tDataNewFakeGraph(t)
	tDataSetupAccount(t, g)
	tDataInsertReel(t, "r-res", "reserve")

	if !reserveActive("r-res", tDataSlug) {
		t.Fatal("reserveActive refused a fresh reel")
	}
	if reserveActive("r-res", tDataSlug) {
		t.Fatal("reserveActive registered the same reel twice")
	}
	if n := activePublishCountFor(tDataSlug); n != 1 {
		t.Fatalf("slot count after reserve = %d, want 1 (counted before the pipeline starts)", n)
	}

	hooked := make(chan string, 1)
	prev := beforeStartPublish
	beforeStartPublish = func(id string) { hooked <- id }
	t.Cleanup(func() { beforeStartPublish = prev })

	startPublish("r-res")
	select {
	case id := <-hooked:
		if id != "r-res" {
			t.Fatalf("hook got %q", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("beforeStartPublish was not called")
	}
	if r := tDataWaitStatus(t, "r-res", 5*time.Second); r.Status != "published" {
		t.Fatalf("status = %s", r.Status)
	}
	if n := activePublishCountFor(tDataSlug); n != 0 {
		t.Fatalf("slot not released after the pipeline: %d", n)
	}
}

// releaseActive undoes a reservation whose DB scope failed.
func TestReleaseActiveUndoesReservation(t *testing.T) {
	newTestDB(t)
	g := tDataNewFakeGraph(t)
	tDataSetupAccount(t, g)
	if !reserveActive("r-undo", tDataSlug) {
		t.Fatal("reserve failed")
	}
	releaseActive("r-undo")
	if isReelActive("r-undo") || activePublishCountFor(tDataSlug) != 0 {
		t.Fatal("reservation still counted after releaseActive")
	}
}
