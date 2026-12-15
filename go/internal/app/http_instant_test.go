package app

import (
	"encoding/json"
	"os"
	"testing"
)

// X20: publish_at / publish_from / publish_to accept exactly what the original
// parseInstant accepted (vectors recorded from the original JavaScript logic).
func TestParseInstantGolden(t *testing.T) {
	raw, err := os.ReadFile("testdata/instant_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var vecs []struct {
		Raw   string `json:"raw"`
		Value *int64 `json:"value"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &vecs); err != nil {
		t.Fatal(err)
	}
	for _, v := range vecs {
		got, errKind := parseInstant(v.Raw)
		if v.Value != nil {
			if errKind != "" || got != *v.Value {
				t.Errorf("%q: got %d/%q, want %d", v.Raw, got, errKind, *v.Value)
			}
		} else if errKind != v.Error {
			t.Errorf("%q: got %d/%q, want error %q", v.Raw, got, errKind, v.Error)
		}
	}
}
