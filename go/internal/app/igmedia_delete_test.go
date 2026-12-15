package app

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// tIgDel: stubs the two Graph seams the delete uses; returns the ids deleteMedia saw.
type tIgDelStub struct {
	user, kind *string
	infoErr    error
	delOK      bool
	delErr     error
	deleted    []string
	infoCalls  int
}

func tIgDelInstall(t *testing.T, s *tIgDelStub) {
	t.Helper()
	pi, pd := mediaInfo, deleteMediaE
	mediaInfo = func(_ IgAccountContext, _ string) (*string, *string, error) {
		s.infoCalls++
		return s.user, s.kind, s.infoErr
	}
	deleteMediaE = func(_ IgAccountContext, id string) (bool, error) {
		s.deleted = append(s.deleted, id)
		return s.delOK, s.delErr
	}
	t.Cleanup(func() { mediaInfo, deleteMediaE = pi, pd })
	mediaDeletes = map[string][]int64{}
}

func tIgStr(s string) *string { return &s }

func tIgSetMedia(t *testing.T, reelID, media string) {
	t.Helper()
	tHttpExec(t, "UPDATE reels SET ig_media_id = '"+media+"' WHERE id = '"+reelID+"'")
}

func TestIgMediaDelete(t *testing.T) {
	srv, _ := tTrialEnv(t)
	own := ownUsername(*resolveAccount(tDataSlug).Ctx, true)
	if own == nil {
		t.Fatal("no own username")
	}
	st := &tIgDelStub{user: own, kind: tIgStr("REELS"), delOK: true}
	tIgDelInstall(t, st)
	const id = "17900000000000001"
	path := "/api/instagram/media/" + id

	t.Run("requires auth", func(t *testing.T) {
		res, _ := tHttpDo(t, srv, "DELETE", path+"?confirm="+id, "", nil, nil)
		if res.StatusCode != 401 {
			t.Fatalf("got %d", res.StatusCode)
		}
	})
	t.Run("wrong method", func(t *testing.T) {
		res, _ := tHttpDo(t, srv, "GET", path, tHttpMaster, nil, nil)
		if res.StatusCode != 405 {
			t.Fatalf("got %d", res.StatusCode)
		}
	})
	t.Run("confirm missing or different is refused before any Instagram call", func(t *testing.T) {
		for _, q := range []string{"", "?confirm=1", "?confirm=" + id + "9"} {
			res, body := tHttpDo(t, srv, "DELETE", path+q, tHttpMaster, nil, nil)
			if res.StatusCode != 400 || tTrialMap(body)["code"] != "confirm_required" {
				t.Fatalf("%q: %d %s", q, res.StatusCode, body)
			}
		}
		if st.infoCalls != 0 || len(st.deleted) != 0 {
			t.Fatalf("Graph was called: %d %v", st.infoCalls, st.deleted)
		}
	})
	t.Run("not a reel is refused", func(t *testing.T) {
		st.kind = tIgStr("FEED")
		defer func() { st.kind = tIgStr("REELS") }()
		res, body := tHttpDo(t, srv, "DELETE", path+"?confirm="+id, tHttpMaster, nil, nil)
		if res.StatusCode != 409 || tTrialMap(body)["code"] != "not_a_reel" || len(st.deleted) != 0 {
			t.Fatalf("%d %s deleted=%v", res.StatusCode, body, st.deleted)
		}
	})
	t.Run("unknown kind fails closed", func(t *testing.T) {
		st.kind = nil
		defer func() { st.kind = tIgStr("REELS") }()
		res, _ := tHttpDo(t, srv, "DELETE", path+"?confirm="+id, tHttpMaster, nil, nil)
		if res.StatusCode != 409 || len(st.deleted) != 0 {
			t.Fatalf("%d deleted=%v", res.StatusCode, st.deleted)
		}
	})
	t.Run("unreadable media is not deleted", func(t *testing.T) {
		st.infoErr = errors.New("boom")
		defer func() { st.infoErr = nil }()
		res, _ := tHttpDo(t, srv, "DELETE", path+"?confirm="+id, tHttpMaster, nil, nil)
		if res.StatusCode < 400 || len(st.deleted) != 0 {
			t.Fatalf("%d deleted=%v", res.StatusCode, st.deleted)
		}
	})
	t.Run("instagram refusing leaves local records alone", func(t *testing.T) {
		tTrialInsert(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa01", "published", tTrialSlug(), "", 0)
		tIgSetMedia(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa01", id)
		st.delOK = false
		defer func() { st.delOK = true }()
		res, body := tHttpDo(t, srv, "DELETE", path+"?confirm="+id, tHttpMaster, nil, nil)
		m := tTrialMap(body)
		if res.StatusCode != 502 || m["deleted_from_instagram"] != false {
			t.Fatalf("%d %s", res.StatusCode, body)
		}
		if r := getReel(appCtx, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa01"); r == nil || r.Status != "published" {
			t.Fatalf("reel changed: %+v", r)
		}
	})
	t.Run("success deletes on Instagram and marks the local reel", func(t *testing.T) {
		st.deleted = nil
		res, body := tHttpDo(t, srv, "DELETE", path+"?confirm="+id, tHttpMaster, nil, nil)
		m := tTrialMap(body)
		if res.StatusCode != 200 || m["deleted_from_instagram"] != true {
			t.Fatalf("%d %s", res.StatusCode, body)
		}
		if len(st.deleted) != 1 || st.deleted[0] != id {
			t.Fatalf("deleted=%v", st.deleted)
		}
		ids, _ := m["reel_ids"].([]any)
		if len(ids) != 1 || ids[0] != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa01" {
			t.Fatalf("reel_ids=%v", m["reel_ids"])
		}
		if r := getReel(appCtx, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaa01"); r == nil || r.Status != "deleted" {
			t.Fatalf("reel not deleted: %+v", r)
		}
	})
	t.Run("a reel not posted through reel-drop deletes with no local record", func(t *testing.T) {
		st.deleted = nil
		other := "17900000000000002"
		res, body := tHttpDo(t, srv, "DELETE", "/api/instagram/media/"+other+"?confirm="+other, tHttpMaster, nil, nil)
		ids, _ := tTrialMap(body)["reel_ids"].([]any)
		if res.StatusCode != 200 || len(ids) != 0 || len(st.deleted) != 1 {
			t.Fatalf("%d %s %v", res.StatusCode, body, st.deleted)
		}
	})
	t.Run("a reel mid-publish is refused", func(t *testing.T) {
		tTrialInsert(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbb02", "processing", tTrialSlug(), "", 0)
		other := "17900000000000003"
		tIgSetMedia(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbb02", other)
		tTrialReserve(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbb02", tDataSlug)
		st.deleted = nil
		res, _ := tHttpDo(t, srv, "DELETE", "/api/instagram/media/"+other+"?confirm="+other, tHttpMaster, nil, nil)
		if res.StatusCode != 409 || len(st.deleted) != 0 {
			t.Fatalf("%d deleted=%v", res.StatusCode, st.deleted)
		}
	})
	t.Run("an agent cannot delete another account's media", func(t *testing.T) {
		agent := tTrialAgent(t, srv, "del-bot", tDataSlug)
		st.user = tIgStr("somebody-else")
		defer func() { st.user = own }()
		st.deleted = nil
		res, _ := tHttpDo(t, srv, "DELETE", path+"?confirm="+id, agent, nil, nil)
		if res.StatusCode != 404 || len(st.deleted) != 0 {
			t.Fatalf("%d deleted=%v", res.StatusCode, st.deleted)
		}
	})
	t.Run("an agent deletes its own account's reel", func(t *testing.T) {
		agent := tTrialAgent(t, srv, "del-bot2", tDataSlug)
		st.deleted = nil
		res, body := tHttpDo(t, srv, "DELETE", path+"?confirm="+id, agent, nil, nil)
		if res.StatusCode != 200 || len(st.deleted) != 1 {
			t.Fatalf("%d %s", res.StatusCode, body)
		}
	})
	t.Run("an unconfirmed delete is 504, not nothing-changed", func(t *testing.T) {
		st.delErr = context.DeadlineExceeded
		defer func() { st.delErr = nil }()
		res, body := tHttpDo(t, srv, "DELETE", path+"?confirm="+id, tHttpMaster, nil, nil)
		if res.StatusCode != 504 || strings.Contains(body, "Nothing changed") {
			t.Fatalf("%d %s", res.StatusCode, body)
		}
	})
	t.Run("empty account is refused", func(t *testing.T) {
		res, _ := tHttpDo(t, srv, "DELETE", path+"?confirm="+id+"&account=", tHttpMaster, nil, nil)
		if res.StatusCode != 400 {
			t.Fatalf("%d", res.StatusCode)
		}
	})
	t.Run("master cannot delete media of a sibling account", func(t *testing.T) {
		mediaDeletes = map[string][]int64{}
		st.user = tIgStr("somebody-else")
		defer func() { st.user = own }()
		st.deleted = nil
		res, _ := tHttpDo(t, srv, "DELETE", path+"?confirm="+id, tHttpMaster, nil, nil)
		if res.StatusCode != 404 || len(st.deleted) != 0 {
			t.Fatalf("%d deleted=%v", res.StatusCode, st.deleted)
		}
	})
	t.Run("a local row of another account is left alone", func(t *testing.T) {
		mediaDeletes = map[string][]int64{}
		other := "17900000000000004"
		acc := "some-other-account"
		tTrialInsert(t, "cccccccccccccccccccccccccccccc03", "published", &acc, "", 0)
		tIgSetMedia(t, "cccccccccccccccccccccccccccccc03", other)
		st.deleted = nil
		res, body := tHttpDo(t, srv, "DELETE", "/api/instagram/media/"+other+"?confirm="+other, tHttpMaster, nil, nil)
		ids, _ := tTrialMap(body)["reel_ids"].([]any)
		if res.StatusCode != 200 || len(ids) != 0 {
			t.Fatalf("%d %s", res.StatusCode, body)
		}
		if r := getReel(appCtx, "cccccccccccccccccccccccccccccc03"); r == nil || r.Status != "published" {
			t.Fatalf("other account's reel changed: %+v", r)
		}
	})
	t.Run("rate limit", func(t *testing.T) {
		mediaDeletes = map[string][]int64{}
		st.deleted = nil
		last := 0
		for i := 0; i < igMediaDeletesPerMin+1; i++ {
			res, _ := tHttpDo(t, srv, "DELETE", path+"?confirm="+id, tHttpMaster, nil, nil)
			last = res.StatusCode
		}
		if last != 429 || len(st.deleted) != igMediaDeletesPerMin {
			t.Fatalf("last=%d deleted=%d", last, len(st.deleted))
		}
	})
}
