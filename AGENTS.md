# AGENTS.md

See [README.md](./README.md) for the full API and design notes.

Quick orientation for coding agents:

- **Stack**: Go (`go/`), `net/http`, pure-Go SQLite (`modernc.org/sqlite`, no cgo), dashboards embedded with
  `go:embed` (`go/internal/app/public/`). Entry point `go/cmd/reeldrop`; the service code is `go/internal/app`,
  storage `go/internal/db` and `go/internal/insightsdb`, the Meta Graph client `go/internal/graph`, the secret
  store `go/internal/vault`.
- **Data**: named volume `reel-drop-data` → `/data` (database, `videos/`, logs).
- **The one rule that matters**: publishing is never auto-retried on an unknown outcome — a wrong retry
  double-posts to a public Instagram account. Failed reels are retried only explicitly, through
  `POST /api/reels/:id/retry`. Before changing the publish path, re-read this rule, the README's API section and
  its Scheduling section.
- **Scheduler**: `?publish_at=` (ISO-8601 with offset, or epoch ms) stores a reel `scheduled`; a 15 s tick claims
  due reels (cap 2 per account) through conditional writes, so a concurrent cancel or reschedule always wins, and
  every `startPublish` call (scheduler tick, server create, publisher) stays fire-and-forget (never awaited).
  More than 60 minutes late at claim time means a missed-window `failed` plus one collapsed notification
  (page-and-stop, never flood-publish hours late); a retry is an immediate off-schedule publish. Watchdog:
  `GET /healthz/sched`.
- **Tokens are per agent**: created in the console (`/console/`) by the master token and stored hashed in SQLite;
  every reel carries an `uploader` label. `MASTER_TOKEN` is the operator's token (label `master`).
- **Multi-account** (`go/internal/app/accounts.go`): the key `REEL_DROP_IG_ACCOUNTS` in the secret store holds a
  JSON array of `{slug, label, tokenKey, login, igUserId, default}`. There is no single-account mode: a missing or
  invalid manifest pauses publishing and is surfaced on `/healthz` (`ig_accounts`); it never crashes the service.
  The registry is read live from the secret store (60 s TTL, stale-while-revalidate; the scheduler tick keeps it
  warm) with a last-good copy persisted in the meta table (`ig_accounts_manifest_cached`) so an unreachable store
  at boot stays in manifest mode instead of publishing to the wrong account.
- **Per-account everything**: tokens live in per-account holders (tokenstore keyed by slug, `token_acct_<slug>_*`
  meta keys — build every one with `acctMetaKey` in `tokenstore.go`, never an inline template); each account's
  refresh cycle, latch and ladder is independent (Facebook-login accounts never refresh); the scheduler cap is per
  account; a disconnected account `503`s uploads naming itself and its key; reels store their account slug and
  claims pin NULL rows to the default slug. Retry and DELETE use the reel's own account; a removed account is never
  silently swapped. Instagram Graph calls go through `go/internal/graph/instagram.go` with the account context —
  never a bare token.
- **Secret store** (`go/internal/vault`): `SECRETS_BACKEND=file|vault`. `vault.Store` has two implementations, the
  HTTP `Client` and the JSON `FileStore` (`SECRETS_FILE`); token write-back works on both. A backend switch while a
  token write is pending refuses boot (`reconcileSecretsBackend`). See the README's Secret store section.
- **Trial reels** (`POST /api/trial-reels`, `reels.trial_strategy`): Meta `trial_params` on the container; its own
  scheduled cap and concurrency bucket per account. The cap bucket (`<slug>#trial`) is for `activePublishes`
  counting only; every database write, pin and access check uses the plain slug. Only accounts with at least
  `TRIAL_MIN_FOLLOWERS` (200) followers may create, retry or publish one (fail closed). A trial reel is never
  published as a normal one, and a sent trial publish is an unknown outcome unless the container shows `PUBLISHED`.
- **Before pushing**, run the CI steps from `.github/workflows/ci-go.yml` in `go/`: `go build ./...`,
  `golangci-lint run`, `go test -race ./...`, `go run ./scripts/genopenapi` (then
  `git diff --exit-code -- internal/app/openapi.json`) and `sh scripts/check-globals.sh`. Multi-account coverage
  lives in `go/internal/app/*_test.go` (a fake store and a fake Graph through injectable seams). Tests must never
  send to real ntfy topics: stub `ntfy.HTTPClient`. `golden_http_test.go` pins the black-box responses of 24 routes
  (auth, statics, health, external-scheduler gates) against `testdata/golden/*`.
- `/` is the ops dashboard; it reads `/api/logs` (in-memory ring buffer, persisted to `/data/logs/`) and `/api/stats`.
- `/v/:file` must stay public (Meta fetches videos from it) but unguessable; a reverse proxy in front must allow
  uploads of `MAX_UPLOAD_BYTES` (about 300 MB).
