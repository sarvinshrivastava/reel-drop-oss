package app

import (
	"errors"
	"net/http"
	"testing"
)

// H1: prod sweeps on one account failed 170 times with "Transport failure
// calling /…/media: The operation timed out (kept 0 media)" — page size 100
// with nested insights against a 15 s read timeout and no retry. Pages are 25,
// the media read timeout 45 s, and a transport failure is retried once.

func tIgMediaCounting(calls *int, limits *[]string, answers ...tIgRoute) tIgRoute {
	return func(r *http.Request) (*http.Response, error) {
		*calls++
		*limits = append(*limits, r.URL.Query().Get("limit"))
		i := *calls - 1
		if i >= len(answers) {
			i = len(answers) - 1
		}
		return answers[i](r)
	}
}

func tIgTimeout() tIgRoute {
	return func(*http.Request) (*http.Response, error) { return nil, errors.New("context deadline exceeded") }
}

const tIgOneMedia = `{"data":[{"id":"m1","media_product_type":"FEED","media_type":"IMAGE","timestamp":"2026-10-01T00:00:00+0000","like_count":3,"comments_count":1}]}`

func TestSweepMediaPageRetriesTransportFailureOnce(t *testing.T) {
	newTestDB(t)
	calls, limits := 0, []string{}
	tIgGraph(t, tIgMerge(tIgHealthyGraph, map[string]tIgRoute{
		"/111/media": tIgMediaCounting(&calls, &limits, tIgTimeout(), tIgOK(tIgOneMedia)),
	}))
	acc, ctx := tIgAccount(t, 1, "acct", "111")
	out := igSweepAccountSafe(acc, nowMs(), true, ctx)
	if out.Status != "ok" {
		t.Fatalf("status %q, want ok after one retried timeout", out.Status)
	}
	if calls != 2 {
		t.Fatalf("/media calls = %d, want 2 (one timeout + one retry)", calls)
	}
	rows := tIgSweepRows(t, 1)
	// R9 still holds: the failed attempt is not counted (probe + insights + one page).
	if len(rows) == 0 || rows[0].HTTPCalls == nil || *rows[0].HTTPCalls != 3 {
		t.Fatalf("sweep row %+v, want http_calls 3", rows)
	}
}

func TestSweepMediaPageGivesUpAfterOneRetry(t *testing.T) {
	newTestDB(t)
	calls, limits := 0, []string{}
	tIgGraph(t, tIgMerge(tIgHealthyGraph, map[string]tIgRoute{
		"/111/media": tIgMediaCounting(&calls, &limits, tIgTimeout()),
	}))
	acc, ctx := tIgAccount(t, 1, "acct", "111")
	out := igSweepAccountSafe(acc, nowMs(), true, ctx)
	if out.Status != "error" {
		t.Fatalf("status %q, want error after two timeouts", out.Status)
	}
	if calls != 2 {
		t.Fatalf("/media calls = %d, want exactly 2", calls)
	}
}

// Graph errors are never retried: BUC and auth codes must halt the sweep at once.
func TestSweepMediaPageDoesNotRetryGraphErrors(t *testing.T) {
	newTestDB(t)
	calls, limits := 0, []string{}
	tIgGraph(t, tIgMerge(tIgHealthyGraph, map[string]tIgRoute{
		"/111/media": tIgMediaCounting(&calls, &limits, func(*http.Request) (*http.Response, error) {
			return tIgJSON(500, `{"error":{"message":"An unknown error occurred","code":1}}`, nil), nil
		}),
	}))
	acc, ctx := tIgAccount(t, 1, "acct", "111")
	igSweepAccountSafe(acc, nowMs(), true, ctx)
	if calls != 1 {
		t.Fatalf("/media calls = %d, want 1 (no retry on a Graph error)", calls)
	}
}

// Pages of 25; PAGING_MAX_PAGES keeps its old reach (pages of 100), so the
// walk may fetch 4× as many pages and still covers the same media.
func TestSweepMediaPageSizeAndCap(t *testing.T) {
	newTestDB(t)
	old := config.PAGING_MAX_PAGES
	config.PAGING_MAX_PAGES = 1
	t.Cleanup(func() { config.PAGING_MAX_PAGES = old })
	calls, limits := 0, []string{}
	endless := tIgOK(`{"data":[{"id":"m1","media_product_type":"FEED","media_type":"IMAGE","timestamp":"2026-10-01T00:00:00+0000"}],"paging":{"cursors":{"after":"c"},"next":"https://graph.instagram.com/v23.0/111/media?after=c"}}`)
	tIgGraph(t, tIgMerge(tIgHealthyGraph, map[string]tIgRoute{
		"/111/media": tIgMediaCounting(&calls, &limits, endless),
	}))
	acc, ctx := tIgAccount(t, 1, "acct", "111")
	igSweepAccountSafe(acc, nowMs(), true, ctx)
	if calls != 4 {
		t.Fatalf("/media pages = %d, want 4 (PAGING_MAX_PAGES=1 × 100/25)", calls)
	}
	for i, l := range limits {
		if l != "25" {
			t.Fatalf("page %d limit=%q, want 25", i, l)
		}
	}
}
