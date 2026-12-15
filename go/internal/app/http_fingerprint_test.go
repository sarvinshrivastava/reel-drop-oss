package app

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// tHttpVector: one golden vector produced by JavaScript JSON.stringify
// (testdata/fingerprint_vectors.json; generator kept outside the repo).
type tHttpVector struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Parts  []any  `json:"parts"`
	JSON   string `json:"json"`
	SHA256 string `json:"sha256"`
}

func tHttpVectors(t *testing.T, kind string) []tHttpVector {
	t.Helper()
	raw, err := os.ReadFile("testdata/fingerprint_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var all []tHttpVector
	if err := json.Unmarshal(raw, &all); err != nil {
		t.Fatal(err)
	}
	var out []tHttpVector
	for _, v := range all {
		if v.Kind == kind {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		t.Fatalf("no %s vectors", kind)
	}
	return out
}

// X17: the idempotency fingerprint hashes exactly what JSON.stringify produces.
func TestFingerprintGolden(t *testing.T) {
	for _, v := range tHttpVectors(t, "fingerprint") {
		if got := idempotencyFingerprint(v.Parts); got != v.SHA256 {
			b, _ := jsonJS(v.Parts)
			t.Errorf("%s: fingerprint %s, want %s\n go: %s\n ts: %s", v.Name, got, v.SHA256, b, v.JSON)
		}
	}
}

// X17: the list-cursor filter hash matches the original, so previously issued cursors keep working.
func TestCursorHashGolden(t *testing.T) {
	for _, v := range tHttpVectors(t, "cursor") {
		if got := listFilterHash(v.Parts); got != v.SHA256 {
			b, _ := jsonJS(v.Parts)
			t.Errorf("%s: hash %s, want %s\n go: %s\n ts: %s", v.Name, got, v.SHA256, b, v.JSON)
		}
	}
}

// X17: a present but empty Idempotency-Key is a 400 (regex), not "absent".
func TestEmptyIdempotencyKey400(t *testing.T) {
	srv := tHttpEnv(t)
	req := "/api/reels?caption=hi&publish_at=" + tHttpFutureISO()
	res, body := tHttpDo(t, srv, "POST", req, tHttpMaster, strings.NewReader("v"), map[string]string{"Idempotency-Key": ""})
	if res.StatusCode != 400 || !strings.Contains(body, "Idempotency-Key must be") {
		t.Fatalf("status %d %s", res.StatusCode, body)
	}
}

// X17 end to end: an empty ?video_url= and an empty ?filename= hash as ""
// (present but empty), not as null / the default name.
func TestFingerprintPartsFromQuery(t *testing.T) {
	srv := tHttpEnv(t)
	key := map[string]string{"Idempotency-Key": "k-1", "content-type": "video/mp4"}
	path := "/api/reels?caption=hi&publish_at=" + tHttpFutureISO() + "&video_url=&filename="
	res, body := tHttpDo(t, srv, "POST", path, tHttpMaster, strings.NewReader("video-bytes"), key)
	if res.StatusCode != 202 {
		t.Fatalf("first upload: %d %s", res.StatusCode, body)
	}
	row := getIdempotencyRow(appCtx, "master", "k-1")
	if row == nil {
		t.Fatal("no idempotency row")
	}
	var reel map[string]any
	_ = json.Unmarshal([]byte(body), &reel)
	publishAt := int64(reel["publish_at"].(float64))
	want := idempotencyFingerprint([]any{tHttpSlug, "hi", publishAt, "", "", "11", nil, nil, true})
	if row.Fingerprint != want {
		t.Fatalf("fingerprint %s, want the TS form %s", row.Fingerprint, want)
	}
}
