package db

import (
	"context"
	"reflect"
	"testing"
)

// '_' must be literal (a LIKE pattern would treat it as a wildcard), and a prefix never
// matches keys that merely sort after it.
func TestListMetaKeysWithPrefix(t *testing.T) {
	newPlanEnv(t)
	ctx := context.Background()
	for _, k := range []string{"token_acct_a_x", "token_acct_my_slug_x", "token_acctZ", "token_acc", "token_other", "zzz"} {
		SetMeta(ctx, k, "v")
	}
	got, err := ListMetaKeysWithPrefix(ctx, "token_acct_")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"token_acct_a_x", "token_acct_my_slug_x"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("keys = %v, want %v", got, want)
	}
	if none, _ := ListMetaKeysWithPrefix(ctx, "nope_"); len(none) != 0 {
		t.Fatalf("no match returned %v", none)
	}
	// An empty prefix lists everything and must not panic; a prefix of 0xFF bytes has no upper bound.
	if all, err := ListMetaKeysWithPrefix(ctx, ""); err != nil || len(all) != 6 {
		t.Fatalf("empty prefix = %v, %v, want all 6 keys", all, err)
	}
	SetMeta(ctx, "\xff\xffk", "v")
	if hi, err := ListMetaKeysWithPrefix(ctx, "\xff"); err != nil || len(hi) != 1 {
		t.Fatalf("0xFF prefix = %v, %v, want 1 key", hi, err)
	}
}
