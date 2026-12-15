# Golden HTTP outcomes

One JSON file per scenario id of `golden_http_test.go` (24), plus `flows/` (see below).

Provenance: recorded in October 2026 from the original TS service with the parity D1 black-box
harness, then ported
here unchanged except:

- `S1-appjs.json`: body byte count 20392 -> 21132 on 2026-12-14, because the dashboard grew with the
  trial-reels UI (2026-12-08). Both the TS copy and the Go copy
  serve 21132 bytes.

The 4 S1-* pages (`S1-root`, `S1-console`, `S1-insights`, `S1-appjs`) were re-recorded on 2026-12-14
(R1, test hardening): their body is now `<N bytes sha256:HEX>` of the bytes this Go service serves
(after the allowlisted R32 docs-link strip) instead of the byte count only, so a same-size edit is
detected. The hash covers current Go output, not the TS output. An empty body (the S2 redirects) stays
`<0 bytes non-JSON>`.

Rules: a golden is changed only on purpose, in its own commit whose message names the id and the
reason. Never change routing code to make a golden pass. To re-record, run
`GOLDEN_UPDATE=<comma list of ids> go test -run Golden ./internal/app` from `go/` (ids: `S1-*` scenario
ids and `flows/*` flow ids only; refused when `CI` is set; a golden whose own status check fails is not
written), then review `git diff -- internal/app/testdata/golden`.

## flows/

`flows/F1.json` .. `F5.json` pin stateful multi-request flows (`golden_flow_test.go`): agents
create/rotate, validation refusals, upload size caps, a disconnected account, scheduled create/cancel.
These are characterization goldens recorded from the CURRENT Go service (there is no TS reference for
them). To keep them from being circular, every step also carries its own expected status and a cite in
the test, checked separately from the golden. Recorded values are normalised: reel ids become `r_<n>`,
numbers under keys ending `_at` or `_ms` become `"<time>"` (this also masks non-time `_ms` numbers
such as `thumb_offset_ms`), a `token` value becomes `"<token>"`, and only the step's named response
headers are kept.
