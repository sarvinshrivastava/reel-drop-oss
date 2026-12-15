# reel-drop

A small self-hosted service that publishes Instagram Reels through Meta's official
[Content Publishing API](https://developers.facebook.com/docs/instagram-platform/content-publishing/).
An agent (or `curl`) uploads a video with a bearer token; the service validates it, serves it at a public
URL for Meta to fetch, creates the Reels container, waits for transcoding and publishes. It supports
scheduling, several Instagram accounts, trial reels, Instagram token auto-refresh, and a small ops dashboard.

It is not affiliated with or endorsed by Meta or Instagram. You need your own Meta app and an Instagram
professional (Business or Creator) account.

```
agent                    reel-drop                         Meta
─────                    ─────────                         ────
POST /api/reels ───────▶ save + ffprobe-validate
  (video bytes,            serve at public /v/<hex>.mp4
   Bearer token)           POST /{ig-id}/media ───────────▶ REELS container
                          poll status_code = FINISHED ◀─── transcode
                          POST /{ig-id}/media_publish ───▶ REEL IS LIVE
                          ◀── media id + permalink (ntfy ping ok)
```

**The one rule: publishing is never auto-retried after an unknown outcome.** A retry after a crash or a
timeout could post the same reel twice to a public account. A failed reel is retried only by an explicit
`POST /api/reels/:id/retry`, and a reel that already carries an Instagram media id is refused (check
Instagram, then `DELETE`).

## Quickstart

Requires Docker with Compose. The commands below try the service locally with placeholder Instagram
credentials (the account shows as connected, but publishing needs real ones: see
[Connecting an Instagram account](#connecting-an-instagram-account)).

<!-- quickstart:begin -->
```sh
mkdir -p secrets
cat > secrets/secrets.json <<'JSON'
{
  "REEL_DROP_IG_ACCOUNTS": [
    {"slug": "main", "label": "Main", "tokenKey": "IG_TOKEN_MAIN", "login": "instagram",
     "igUserId": "17841400000000000", "default": true}
  ],
  "IG_TOKEN_MAIN": "IGAA-replace-with-your-instagram-token"
}
JSON
chmod 700 secrets && chmod 600 secrets/secrets.json
export MASTER_TOKEN="$(openssl rand -hex 24)"
export PUBLIC_BASE_URL="http://localhost:3000"
docker compose up -d --build
```
<!-- quickstart:end -->

Then open <http://localhost:3000/> and log in with `$MASTER_TOKEN`, or check `curl -s localhost:3000/healthz`
(`ig_accounts.mode` should be `"manifest"`).

**Before you publish for real:**

- Replace the placeholder token and `igUserId` with yours.
- Set `PUBLIC_BASE_URL` to the **public https URL** of this service. Meta's servers download each video from
  `<PUBLIC_BASE_URL>/v/<id>.mp4`; with the default `http://localhost:3000` the API starts but every publish
  fails. Put a TLS reverse proxy in front of the loopback port, allow request bodies up to your
  `MAX_UPLOAD_BYTES` (300 MB by default; nginx needs `client_max_body_size 320m`) and set `TRUSTED_PROXY_IPS`
  to the proxy's address.
- The container runs as **root** and the secrets file is protected only by its permissions and the private
  directory it lives in. Keep `./secrets` private (`0700`, file `0600`).
- ntfy topics on a public server are credentials: use unguessable names (or run your own ntfy).
- Do not delete the data volume (`docker compose down -v`) while a token write is pending (see
  [Secret store](#secret-store)).

## Dashboard

`/` serves a live ops dashboard. The page itself holds no data: it asks for a token in the browser (stored in
`localStorage`).

- **Live logs**: every log line, polled every 2 s (also written to `/data/logs/` in the volume, rotated at 5 MB).
- **Reels table**: status (including `scheduled` with due time and countdown), uploader, target account (with a
  filter), publish duration, errors. Actions: open on Instagram, retry (failed only), reschedule and cancel
  (scheduled only), delete.
- **Stats**: published/scheduled/failed counts, last-24 h publishes, average publish time, per-agent breakdown.
- **Connection pills**: one per Instagram account (username or `slug: no token`) and a `manifest: invalid` pill
  when the account manifest cannot be used.

`/console/` is where the master token creates, scopes, rotates and revokes per-agent tokens.

## API

All `/api/*` routes require `Authorization: Bearer <token>`. Create per-agent tokens in the console: each agent
uses its own, and every reel carries an `uploader` label so it is visible which agent posted what. The master
token (`MASTER_TOKEN`, at least 8 characters) is for the operator; agent tokens are at least 32 characters. The
interactive OpenAPI reference is served at `/docs/`.

| Method | Path | What it does |
|---|---|---|
| `POST` | `/api/reels` | Upload a video as the raw request body. Direct uploads are ffprobe-validated **synchronously**: an out-of-spec video (codec, duration, fps, …) gets `422` with a JSON `errors` array and nothing is stored or published. A valid upload returns `202` and a reel id immediately; publishing runs in the background. Optional `?publish_at=` stores the reel as `scheduled` (see [Scheduling](#scheduling)); optional `?account=<slug>` targets one manifest account (omitted → the default, unknown → `400` naming it). |
| `GET` | `/api/reels` | Recent history, newest first (50 by default, `HISTORY_LIMIT`). |
| `GET` | `/api/reels/:id` | Status: `scheduled` → `processing` → `published` or `failed` (plus `publish_at`, `permalink`, `error`, `uploader`, `account`). |
| `POST` | `/api/reels/:id/retry` | Re-run a reel whose status is exactly `failed`. An immediate, off-schedule publish **to the same account**. Reels that carry an Instagram media id are refused (`400`): the media may already be live. |
| `POST` | `/api/reels/:id/schedule` | Reschedule a `scheduled` reel: `{"publish_at": "<ISO-8601 with offset or epoch ms>"}`. |
| `DELETE` | `/api/reels/:id` | Deletes the Instagram post (best effort, with the owning account's token; needs `instagram_manage_contents`) and the local file. Also the **cancel** for a scheduled reel. `409` while publishing. |
| `DELETE` | `/api/instagram/media/:media_id?confirm=<media_id>&account=<slug>` | Deletes any reel on a connected account by its media id. `confirm` must repeat the id. Reels only; Facebook-login accounts only. |
| `GET` | `/api/account` | Connected account, granted scopes, 24 h publish quota. Master/admin callers also get the token-lifecycle card; `?account=<slug>` selects an account. |
| `POST` | `/api/token/refresh` | **Master only.** Trigger the Instagram token refresh (1/min per account, `?account=<slug>`). `?force=1` skips the 30-day age check but never Meta's 24 h minimum. |
| `GET` | `/v/:file` | **Public.** The uploaded video; Meta fetches it from here. Names are 32-character unguessable hex. |
| `GET` | `/healthz` | Public health check. |
| `GET` | `/healthz/sched` | Public scheduler heartbeat: `503 {stalled: true}` when the tick loop stalls. Point an uptime monitor at it. |

### Upload examples

```bash
# From a file
curl -X POST "$BASE/api/reels?caption=Hello" \
  -H "Authorization: Bearer $TOKEN" -H "Content-Type: video/mp4" --data-binary @reel.mp4

# From a public video URL (skips the upload; Meta fetches it)
curl -X POST "$BASE/api/reels?video_url=https://cdn.example.com/reel.mp4" \
  -H "Authorization: Bearer $TOKEN"

# Schedule instead of publishing now (ISO-8601 with offset, or epoch ms)
curl -X POST "$BASE/api/reels?video_url=https://cdn.example.com/reel.mp4&publish_at=2026-09-26T18:30:00%2B05:30" \
  -H "Authorization: Bearer $TOKEN"

# Poll
curl -H "Authorization: Bearer $TOKEN" "$BASE/api/reels/<id>"

# Publish to a specific account
curl -X POST "$BASE/api/reels?video_url=https://cdn.example.com/reel.mp4&account=second" \
  -H "Authorization: Bearer $TOKEN"
```

Optional query parameters on `POST /api/reels`: `filename`, `share_to_feed` (default `true`; `"false"`, `"0"`,
`"no"`, `"off"` count as false), `cover_url`, `thumb_offset_ms`, `publish_at`, `account`. Captions over 2200
characters or a negative `thumb_offset_ms` are `422`; an unparseable `video_url` is `400`.

## Scheduling

`?publish_at=` turns "publish now" into "publish at that instant". The reel is stored as `scheduled` (the video is
already validated) and a 15 s scheduler tick claims due reels and runs the normal publish flow. Meta containers
expire after 24 h, so nothing reaches Meta earlier.

**Accepted input, and the 400/422 split**

- ISO 8601 **with an explicit offset** (`2026-09-26T18:30:00Z`, `2026-09-26T18:30:00+05:30`) or **epoch
  milliseconds** (13–15 digits). `+` decodes as a space in query strings: send `+05:30` as `%2B05:30`, or use
  epoch ms.
- `400` = unparseable. `422` = parseable but invalid: no offset, at or before now + 30 s, or beyond the horizon
  (**30 days** for direct uploads, `MAX_SCHEDULE_HORIZON_DAYS`; **24 h** for `video_url`).

**Lateness is measured at claim time.** Up to 60 minutes late (`SCHEDULE_MAX_LATE_MIN`) the reel is published
anyway and the lateness is logged. Later than that it is failed with a missed-window error and **one collapsed
notification** per tick: the service never publishes a pile of reels hours late. The concurrency cap (2) is per
account, so one account's backlog cannot delay another's. There is deliberately no schedule-time quota check;
firing into an exhausted 24 h quota fails the reel loudly and `retry` does the right thing later. Retry is an
immediate publish and clears the old schedule.

**Watchdog:** `GET /healthz/sched` returns `200 {tick_age_ms}` normally and `503 {stalled: true}` when the last
tick is older than `SCHEDULER_STALL_MS` (default 3 minutes).

## Trial reels

Instagram **trial reels** are shown only to non-followers until graduated (in the Instagram app, or automatically
with `graduation=SS_PERFORMANCE`). reel-drop sends Meta's `trial_params={"graduation_strategy": …}` on the
container; the rest is the normal publish flow.

- `POST /api/trial-reels` takes the `POST /api/reels` parameters plus `graduation=MANUAL|SS_PERFORMANCE` (default
  `MANUAL`). `share_to_feed` is rejected. The same sub-routes exist under `/api/trial-reels` (`GET` list,
  `/scheduled`, `/:id`, `/:id/retry`, `/:id/schedule`, `/:id/cover`, `/:id/frame`, `DELETE /:id`). `GET /api/reels`
  never lists trial reels, and `graduation`/`trial` parameters on `POST /api/reels` are a `400`: a trial intent can
  never publish a public reel by accident. If Meta rejects the trial the reel fails; it is never published normally.
- **Separate queue per account**: `MAX_TRIAL_SCHEDULED_PER_ACCOUNT` scheduled (default 4) and
  `TRIAL_MAX_CONCURRENT_PUBLISHES` concurrent (default 2). Trial and normal reels share Instagram's 24 h quota.
- **Follower minimum**: only accounts with at least `TRIAL_MIN_FOLLOWERS` followers (default 200) may create,
  retry or publish a trial reel. The count is read live from Instagram and cached; when it cannot be read the
  check fails closed (`503 trial_followers_unverified`, `Retry-After: 30`). Below the minimum is a final
  `403 trial_min_followers`.
- **Outcome rule**: a trial reel whose publish may have been sent is never proven "not live" from the recent-posts
  list; retry and `DELETE` refuse unless Instagram's container status shows `PUBLISHED` (the master can pass
  `?force=1`).
- **Rollback hazard**: an image from before trial support would publish scheduled, queued, resumed or retried trial
  reels as normal public reels. Before rolling back to such an image, in this order: (1) stop the container; (2) save
  the ids with
  `SELECT id FROM reels WHERE trial_strategy IS NOT NULL AND status IN ('scheduled','queued','processing','failed')`;
  (3) quarantine them to `deleted` (`failed` stays retryable on old images):
  `UPDATE reels SET status='deleted', terminal_at=CAST(strftime('%s','now') AS INTEGER)*1000,
  updated_at=CAST(strftime('%s','now') AS INTEGER)*1000, error='trial reel quarantined for rollback: ' ||
  COALESCE(error,'') WHERE trial_strategy IS NOT NULL AND status IN ('scheduled','queued','processing','failed')`;
  (4) deploy the older image. Afterwards check the saved ids on Instagram: a quarantined reel whose publish was
  already sent may be live, and `deleted` drops that flag.

## Constraints (Meta's, enforced upstream)

- Video: MP4/MOV, H.264/HEVC, AAC audio up to 48 kHz, 23–60 fps, width up to 1920, 3 s–15 min, up to 300 MB.
  reel-drop validates locally with ffprobe so failures are instant and readable.
- API-published posts per rolling 24 h are quota-limited; `/api/account` shows the live number.
- The video URL must be publicly fetchable, which is why `/v/` is public.
- Publishing is immediate once it starts (seconds after `FINISHED`), or at `publish_at` when scheduled.

## Multiple Instagram accounts

Each reel targets exactly one account. Accounts are configured by a **manifest** in the secret store (key
`REEL_DROP_IG_ACCOUNTS`) that reel-drop reads but never writes. It is re-read live (60 s cache,
`IG_ACCOUNTS_CACHE_MS`), so a new account appears within one or two minutes without a restart.

```json
[
  {"slug": "main", "label": "Main", "tokenKey": "IG_TOKEN_MAIN", "login": "instagram", "igUserId": "17841400000000000", "default": true},
  {"slug": "second", "label": "My Second Account", "tokenKey": "IG_TOKEN_SECOND", "login": "facebook"}
]
```

- `slug`: unique, lowercase `[a-z0-9-]+`, **stable forever** (API parameter, database column, dashboard).
- `label`: display name (default: the slug).
- `tokenKey`: the exact key in the secret store that holds that account's long-lived token. Never guessed.
- `login`: `"instagram"` (IGAA… Business-Login tokens, graph.instagram.com) or `"facebook"` (EAA… system-user
  tokens, graph.facebook.com); omitted means `"facebook"`.
- `igUserId`: optional; when absent it is resolved through the login route on first publish and cached.
- `default`: on at most one entry; with none, the first entry is the default.

**There is no single-account mode.** A missing manifest, an invalid one (unparseable JSON, bad or duplicate slugs,
a missing `tokenKey`, more than one `default`) or an unreadable store pauses publishing, comments and insights and
notifies you; the state is shown on `/healthz` (`ig_accounts`) and the dashboard. The service never crashes over
a bad manifest. A copy of the last good manifest is kept in the local database so that a store that is
unreachable at boot does not stop the service from coming up in manifest mode.

- `POST /api/reels?account=<slug>` targets an account. An account whose token is missing returns `503` naming it
  and its key; other accounts are unaffected.
- Scheduling, retry and delete are account-aware: a retry republishes to the **same** account, delete uses the
  owning account's token, and a reel whose account was removed from the manifest is never silently republished
  elsewhere.
- **Facebook-login accounts never refresh** (their system-user tokens do not expire).

## Connecting an Instagram account

Until an account has a token, uploads for it are rejected with instructions.

**Facebook-login route** (system-user tokens from Meta Business Suite never expire):

1. In the Instagram app, switch the target account to **Business or Creator** (free).
2. Link it to a Facebook Page.
3. In [Meta Business Suite](https://business.facebook.com) the app and the Page must be assets of the same
   business; add the Page to the system user (Assign Assets → Pages → Full control).
4. System Users → the user → *Generate new token* → your app → scopes `instagram_basic`,
   `instagram_content_publish`, `instagram_manage_contents` (enables DELETE), `pages_show_list`,
   `pages_read_engagement`.
5. Put the token in the secret store under the manifest's `tokenKey`, with `"login": "facebook"`.

**Instagram-login route** (no Facebook Page; 60-day token that this service refreshes): provision a Business
Login for Instagram token with `instagram_business_content_publish`, store it under the manifest's `tokenKey` and
use `"login": "instagram"`. Comments need `instagram_business_manage_comments` (Instagram login) or
`instagram_manage_comments` + `pages_read_engagement` (Facebook login).

`GET /api/account` verifies the connection: username, scopes, quota, and whether the publish scope is present.

### Token auto-refresh (Instagram-login accounts)

Every Instagram-login account refreshes independently, starting 30 days in (`REFRESH_AT_DAYS`; Meta requires the
token to be at least 24 h old and unexpired). `REEL_DROP_TOKEN_AUTOREFRESH=off` disables the loop for all
accounts; the manual `POST /api/token/refresh` stays available.

- **Store first**: the new token is written to the secret store before it is committed in memory, so a restart
  never regresses to an older value.
- If the refreshed token comes back **identical** it is a no-op: nothing is written and nobody is paged.
- If the store holds a **different** token than the one in memory (an out-of-band rotation), it is adopted and an
  unconditional refresh attempt runs in the same cycle.
- If the store write fails after a successful refresh, the new token stays live in memory, the value is kept in
  the local database (`token_pending_write`), one failure notification goes out and the write is retried on every
  tick and healed at boot.
- **Escalation**: silent below 45 days, a daily failure notification from 45 days, a hard page from 55 days (five
  days before the ~60 day expiry), plus a backstop when no successful rotation has landed in over 50 days.
- A successful refresh is not proof of token health: revocation or a lost scope surfaces as Graph errors
  `190`/`10`/`200` in the publish paths.

## Secret store

Only the account manifest and each account's Instagram token live in the secret store. `SECRETS_BACKEND` picks
where: `file` (the default in this repository's `docker-compose.yml`) keeps them in one JSON file; `vault` talks to
an HTTP secrets manager (`VAULT_BASE_URL`, `VAULT_TOKEN`, `VAULT_FOLDER`) that exposes
`GET /api/secrets/<folder>/<key>` and `POST /api/secrets/bulk`. When `SECRETS_BACKEND` is unset the binary
defaults to `vault`.

```sh
SECRETS_BACKEND=file
SECRETS_FILE=/data/secrets.json   # default <DATA_DIR>/secrets.json (the compose file uses /secrets/secrets.json)
```

`secrets.json` is an object. Keys are bare names. A value is a string or, for the manifest, a real JSON array
(see the quickstart for a complete example).

- **Rotated tokens are written back** to the file after every refresh, so it must be writable. Mount its
  **directory**, not the file: the write is a temp file plus rename, which a single-file bind mount refuses.
- **One writer: this service.** The file is re-read on every use, so hand edits are picked up, but a save made
  while a refresh is writing can lose one of the two. Reload the file in your editor right before saving.
- Limits: at most 1 MiB, and `SECRETS_FILE` must not be a symlink (rotation refuses to replace one, which also
  rules out Kubernetes or compose secret mounts: copy the file into a writable directory instead).
- Anything that is not a JSON object of strings/objects/arrays (empty file, truncated edit, `null`) is an error,
  never an empty store, and the file is not overwritten while it is unreadable. A missing file is fine for reads;
  the first token write creates it with mode `0600`.
- An existing file keeps its mode and owner when rewritten. A `0644` file keeps its tokens world-readable: use `0600`.
- The vault self-test (`REEL_DROP_TOKEN_SELFTEST_ARMED`) is skipped on the file backend and no `VAULT_TOKEN` is needed.
- The dashboard and API still say "vault" in a few messages; they mean the configured store.

**Switching backend.** The cached manifest is dropped on the next boot and each account's refresh state is rebuilt
from the new store. If a refreshed token never reached the old store (meta key
`token_acct_<slug>_token_pending_write` is set), boot is refused and names the key. Read it, put the token into
the new store, delete the row, restart. The image has no `sqlite3`: stop the service, then use a throwaway
container (never delete `/data` while a write is pending: that token is the only copy):

```sh
docker run --rm -v reel-drop-data:/data alpine sh -c \
  'apk add -q sqlite && sqlite3 /data/reel-drop.db "select key, value from meta where key like \"token_acct_%_token_pending_write\""'
```

Then delete the row the same way (`delete from meta where key = '<the key printed above>'`) and start the service.

## External scheduler callbacks (optional)

`SCHEDULERS_EXTERNAL` (a comma list of `publish`, `refresh`, `insights`, `storage` or `all`) lets an external
scheduler drive those loops instead of the in-process timers. The scheduler calls back into
`/internal/plr/*` with `X-PLR-Run-Id` / `X-PLR-Token` headers and `PLR_CALLBACK_TOKEN`; the service reports
completion to `PLR_BASE_URL`. It is off by default (`PLR_BASE_URL` is empty and the in-process timers run), and
the service refuses to start if `SCHEDULERS_EXTERNAL` is set without `PLR_BASE_URL`. Peers listed in
`TRUSTED_PROXY_IPS` are refused on those routes.

## Design decisions

- **No auto-retry on unknown outcomes.** A crash mid-publish flags the reel `failed` with a "check Instagram
  manually" note. After a restart, a reel that was mid-publish with no container created is marked safe to retry;
  one with a container is marked "check Instagram manually".
- **Public `/v/` URLs are unguessable**, and files are deleted `FILE_RETENTION_HOURS` (24) after the reel reaches a
  terminal state. Database records survive.
- `video_url` uploads skip local validation; Meta's own (slower, terser) validation applies.
- Outbound Meta calls have hard 30 s timeouts. ntfy pings have their own deadline (`NTFY_TIMEOUT_MS`, 10 s) and
  are sent only after the reel's outcome is recorded.

## Development

```sh
cd go
go build ./...
golangci-lint run
go test -race ./...            # -race needs cgo; the tests use a fake ffprobe, no ffmpeg needed
go run ./scripts/genopenapi    # regenerates internal/app/openapi.json; CI checks it is up to date
sh scripts/check-globals.sh
```

The service is Go (`net/http`), pure-Go SQLite (`modernc.org/sqlite`, no cgo), with the dashboards embedded via
`go:embed`. The Go module lives in `go/`, so releases are tagged `go/vX.Y.Z`. It builds for Linux and macOS only.
CI is [`.github/workflows/ci-go.yml`](.github/workflows/ci-go.yml). See [AGENTS.md](./AGENTS.md) for a map of the code.

## License

[MIT](./LICENSE). Third-party notices are in [NOTICE](./NOTICE).
