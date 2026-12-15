package app

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
)

func tTrialIDs(body string) []string {
	var out struct {
		Reels []struct {
			ID string `json:"id"`
		} `json:"reels"`
	}
	_ = json.Unmarshal([]byte(body), &out)
	ids := []string{}
	for _, r := range out.Reels {
		ids = append(ids, r.ID)
	}
	sort.Strings(ids)
	return ids
}

func tTrialSorted(ids ...string) []string {
	out := append([]string(nil), ids...)
	sort.Strings(out)
	return out
}

func tTrialCursor(t *testing.T, body string) (string, map[string]any) {
	t.Helper()
	raw, _ := tTrialMap(body)["next_cursor"].(string)
	if raw == "" {
		t.Fatalf("no next_cursor in %s", body)
	}
	b, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		t.Fatal(err)
	}
	var c map[string]any
	_ = json.Unmarshal(b, &c)
	return raw, c
}

// (10) /api/reels lists normal reels, /api/trial-reels lists trial reels.
func TestTrialListPartition(t *testing.T) {
	srv, _ := tTrialEnv(t)
	pa := nowMs() + 3_600_000
	n1, n2, t1, t2 := newReelID(), newReelID(), newReelID(), newReelID()
	tTrialInsert(t, n1, "failed", tTrialSlug(), "", 0)
	tTrialInsert(t, t1, "failed", tTrialSlug(), "MANUAL", 0)
	tTrialInsert(t, n2, "scheduled", tTrialSlug(), "", pa)
	tTrialInsert(t, t2, "scheduled", tTrialSlug(), "SS_PERFORMANCE", pa)

	get := func(path string) []string {
		res, body := tHttpDo(t, srv, "GET", path, tHttpMaster, nil, nil)
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d %s", path, res.StatusCode, body)
		}
		return tTrialIDs(body)
	}
	cases := []struct {
		path string
		want []string
	}{
		{"/api/reels", tTrialSorted(n1, n2)},
		{"/api/trial-reels", tTrialSorted(t1, t2)},
		{"/api/reels/scheduled", tTrialSorted(n2)},
		{"/api/trial-reels/scheduled", tTrialSorted(t2)},
		{"/api/reels?status=failed", tTrialSorted(n1)},
		{"/api/trial-reels?status=failed", tTrialSorted(t1)},
		{"/api/reels?status=scheduled", tTrialSorted(n2)},
		{"/api/trial-reels?status=scheduled", tTrialSorted(t2)},
	}
	for _, c := range cases {
		if got := get(c.path); fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s = %v, want %v", c.path, got, c.want)
		}
	}
}

// (10) Cursors never cross lists; a normal cursor hash is the pre-change hash.
func TestTrialListCursors(t *testing.T) {
	srv, _ := tTrialEnv(t)
	pa := nowMs() + 3_600_000
	for i := 0; i < 3; i++ {
		tTrialInsert(t, newReelID(), "failed", tTrialSlug(), "", 0)
		tTrialInsert(t, newReelID(), "failed", tTrialSlug(), "MANUAL", 0)
		tTrialInsert(t, newReelID(), "scheduled", tTrialSlug(), "", pa+int64(i))
		tTrialInsert(t, newReelID(), "scheduled", tTrialSlug(), "MANUAL", pa+int64(i))
	}

	for _, c := range []struct{ normal, trial string }{
		{"/api/reels?limit=1", "/api/trial-reels?limit=1"},
		{"/api/reels/scheduled?limit=1", "/api/trial-reels/scheduled?limit=1"},
	} {
		res, body := tHttpDo(t, srv, "GET", c.normal, tHttpMaster, nil, nil)
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d %s", c.normal, res.StatusCode, body)
		}
		nCursor, nParts := tTrialCursor(t, body)
		res, body = tHttpDo(t, srv, "GET", c.trial, tHttpMaster, nil, nil)
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d %s", c.trial, res.StatusCode, body)
		}
		tCursor, tParts := tTrialCursor(t, body)

		// The hash is the 6-part form with no trial discriminator for the normal list.
		statuses := any(nil)
		if strings.Contains(c.normal, "scheduled") {
			statuses = []string{"scheduled"}
		}
		wantNormal := listFilterHash([]any{statuses, nil, "*", nil, nil, nil})
		wantTrial := listFilterHash([]any{statuses, nil, "*", nil, nil, nil, "trial"})
		if nParts["h"] != wantNormal {
			t.Errorf("%s: normal cursor h = %v, want the pre-change hash %s", c.normal, nParts["h"], wantNormal)
		}
		if tParts["h"] != wantTrial || wantTrial == wantNormal {
			t.Errorf("%s: trial cursor h = %v, want %s", c.trial, tParts["h"], wantTrial)
		}

		// Own list: the cursor works.
		if res, body := tHttpDo(t, srv, "GET", c.normal+"&cursor="+nCursor, tHttpMaster, nil, nil); res.StatusCode != 200 {
			t.Errorf("%s own cursor: %d %s", c.normal, res.StatusCode, body)
		}
		if res, body := tHttpDo(t, srv, "GET", c.trial+"&cursor="+tCursor, tHttpMaster, nil, nil); res.StatusCode != 200 {
			t.Errorf("%s own cursor: %d %s", c.trial, res.StatusCode, body)
		}
		// Replayed on the other list: rejected exactly like a cursor of another listing.
		res, body = tHttpDo(t, srv, "GET", c.normal+"&cursor="+tCursor, tHttpMaster, nil, nil)
		if res.StatusCode != 400 || !strings.Contains(body, "cursor belongs to a different listing") {
			t.Errorf("trial cursor on %s: %d %s", c.normal, res.StatusCode, body)
		}
		res, body = tHttpDo(t, srv, "GET", c.trial+"&cursor="+nCursor, tHttpMaster, nil, nil)
		if res.StatusCode != 400 || !strings.Contains(body, "cursor belongs to a different listing") {
			t.Errorf("normal cursor on %s: %d %s", c.trial, res.StatusCode, body)
		}
	}
}

// (11) On the trial prefix a non-trial reel, an unknown id and an out-of-scope
// trial reel all answer the same 404.
func TestTrialPrefix404Uniform(t *testing.T) {
	srv, _ := tTrialEnv(t)
	agent := tTrialAgent(t, srv, "scoped-bot", tDataSlug)

	normalID, trialOut, unknownID := newReelID(), newReelID(), newReelID()
	tTrialInsert(t, normalID, "failed", tTrialSlug(), "", 0)
	other := "other-acct"
	tTrialInsert(t, trialOut, "failed", &other, "MANUAL", 0)

	type ep struct{ method, suffix, body string }
	endpoints := []ep{
		{"GET", "", ""}, {"DELETE", "", ""}, {"POST", "/retry", ""},
		{"POST", "/schedule", `{}`}, {"POST", "/cover", `{}`}, {"GET", "/frame", ""},
	}
	const want = `{"error":"Not found"}`
	check := func(label, token, id string, e ep, query string) {
		t.Helper()
		var rd *strings.Reader
		if e.body != "" {
			rd = strings.NewReader(e.body)
		}
		var res tHttpRes
		var body string
		path := "/api/trial-reels/" + id + e.suffix + query
		if rd != nil {
			res, body = tHttpDo(t, srv, e.method, path, token, rd, map[string]string{"content-type": "application/json"})
		} else {
			res, body = tHttpDo(t, srv, e.method, path, token, nil, nil)
		}
		if res.StatusCode != 404 || strings.TrimSpace(body) != want {
			t.Errorf("%s %s %s%s: %d %s, want 404 %s", label, e.method, e.suffix, query, res.StatusCode, body, want)
		}
	}
	for _, e := range endpoints {
		for _, q := range []string{"", "?force=1"} {
			check("master/non-trial", tHttpMaster, normalID, e, q)
			check("master/unknown", tHttpMaster, unknownID, e, q)
			check("agent/non-trial", agent, normalID, e, q)
			check("agent/unknown", agent, unknownID, e, q)
			check("agent/out-of-scope trial", agent, trialOut, e, q)
		}
	}
	if r := getReel(appCtx, normalID); r.Status != "failed" {
		t.Fatalf("a trial-prefix request changed a normal reel: %s", r.Status)
	}
	// The normal prefix keeps its own retry answer for an unknown id.
	res, body := tHttpDo(t, srv, "POST", "/api/reels/"+unknownID+"/retry", tHttpMaster, nil, nil)
	if res.StatusCode != 400 || strings.TrimSpace(body) != `{"error":"not found"}` {
		t.Fatalf("/api/reels retry unknown: %d %s", res.StatusCode, body)
	}
}
