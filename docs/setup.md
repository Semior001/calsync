# Setup

calsync needs a Google Cloud project with an OAuth client, a public URL
behind a TLS proxy and a place for its SQLite database.

## Google Cloud project

1. Create a project in the [Google Cloud console](https://console.cloud.google.com/).
2. Enable the Google Calendar API: APIs & Services, Library, "Google
   Calendar API", Enable.
3. Configure the OAuth consent screen (Google Auth Platform):
   - User type "External", so personal Google accounts can sign in.
   - Branding: publishing needs a privacy policy link. Use the files in
     this repo: `https://github.com/Semior001/calsync/blob/main/docs/privacy-policy.md`
     and `https://github.com/Semior001/calsync/blob/main/docs/terms.md`.
     Add `github.com` to the authorized domains if the console asks for it.
     Do not upload a logo: it triggers the verification requirement.
   - Scopes: `openid`, `email` and `https://www.googleapis.com/auth/calendar`.
     calsync asks for them at sign-in; listing them here shows them on the
     consent screen.
   - Publishing status "In production". In "Testing" Google expires refresh
     tokens after 7 days, and every mapping then fails with "Google access
     revoked or expired, sign in again".
   - The calendar scope is sensitive. Without Google's verification, the
     consent screen shows an "unverified app" warning. Users pass it with
     "Advanced" and "Go to ...". This is fine for the few users of one
     deployment.
4. Create an OAuth client: Clients (or Credentials), Create client, type
   "Web application".
   - Authorized redirect URI: `<URL>/auth/callback`, for example
     `https://calsync.example.com/auth/callback`. It must match `URL`
     exactly, scheme and port included.
   - Copy the client ID and the client secret into `GOOGLE_CLIENT_ID` and
     `GOOGLE_CLIENT_SECRET`.

Sign-in asks for offline access with forced consent, so Google returns a
refresh token every time. calsync stores it and syncs in the background with
it. A user who revokes calsync in their Google account signs in again to
restore the sync.

## Configuration

Every option is a flag of `calsync serve` and an environment variable.
`calsync serve --help` prints the current list.

| env | flag | default | description |
|---|---|---|---|
| `GOOGLE_CLIENT_ID` | `--google.client-id` | required | OAuth client ID |
| `GOOGLE_CLIENT_SECRET` | `--google.client-secret` | required | OAuth client secret |
| `URL` | `--url` | required | public URL of the web UI, absolute `http` or `https`; the OAuth callback is `<URL>/auth/callback`; cookies are `Secure` when it is `https` |
| `SESSION_SECRET` | `--session-secret` | required | signs the session, state and CSRF values; at least 32 characters, random, e.g. `openssl rand -hex 32` |
| `ALLOWED_EMAILS` | `--allowed-emails` | required | Google accounts allowed to sign in, case-insensitive. Env: comma-separated; spaces around an entry are trimmed and empty entries dropped. Flag: one email per `--allowed-emails`, repeat it. At least one account is required |
| `LISTEN` | `--listen` | `:8080` | address of the HTTP server |
| `DB_PATH` | `--db-path` | `/data/calsync.db` | path of the SQLite database |
| `SYNC_INTERVAL` | `--sync-interval` | `15m` | interval between syncs of all mappings, must be positive; a short interval is cheap for unchanged feeds, see "Feed state" in `docs/design.md` |
| `GOOGLE_RATE` | `--google.rate` | `5` | Calendar API requests per second, must be positive; one limit shared by all users. The Cloud console quotas "Queries per minute" and "Queries per minute per user" are per minute: divide the lower one by 60 and keep a margin. A large first sync needs about calls / `GOOGLE_RATE` seconds; keep that under the 15-minute sync deadline: 800 calls at 1 per second do not fit |
| `LOG_LEVEL` | `--log-level` | `info` | `debug`, `info`, `warn` or `error` |

`ALLOWED_EMAILS` is checked on every request and before every sync. When an
email is removed and calsync restarts, that user is signed out at once and
their mappings stop syncing. Their mappings and events stay until they are
added back and delete them.

Changing `SESSION_SECRET` signs everyone out. Stored refresh tokens stay
valid.

## Deploy with docker compose

The image is `ghcr.io/semior001/calsync`. Tags: `main` and `sha-<commit>`
for every push to `main`, `vX.Y.Z` and `latest` for release tags. A release
tag on the head of `main` also moves `main`. A weekly
`cleanup` workflow keeps the 10 newest `sha-*` images and deletes untagged
ones. To pin a version, use `vX.Y.Z`.

`docker-compose.yml` in the repo runs the `main` image:

1. Copy `docker-compose.yml` to the host, e.g. `/srv/calsync/`.
2. Next to it, write `.env` with `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET`,
   `URL`, `SESSION_SECRET` and `ALLOWED_EMAILS`. `.env.example` lists them.
   Optional: `SYNC_INTERVAL`, `GOOGLE_RATE`, `LOG_LEVEL`, and
   `CALSYNC_PORT`, the host port of the web UI (default `8080`). Compose
   binds it to `127.0.0.1` only, so plain HTTP is not reachable from other
   hosts.
3. `docker compose up -d`.
4. Point the TLS reverse proxy for `URL` at `127.0.0.1:<CALSYNC_PORT>`. A
   proxy on another host or in a container network needs a different
   `ports` entry in `docker-compose.yml`.

Compose fails to start when a required variable is missing. The database
lives in the `data` volume at `/data/calsync.db`. The container runs as
UID 1000, which owns `/data`.

Back up `/data`. A lost database loses the mapping IDs. A mapping added
again then imports a second set of copies, and calsync never deletes the
old set. After a loss, delete the old calendar or its events before you
add the mapping again.

calsync serves plain HTTP. Put it behind a proxy that terminates TLS: the
session cookie is only marked `Secure` when `URL` is `https`.

## Upgrade to hashed event UIDs

The version with migration `0003` imports events under a hashed UID (see
"Import by iCalUID" in `docs/design.md`). No operator action is needed.

- The first sync after the upgrade imports every mapping again and replaces
  all copies.
- Event IDs change, so calendar clients download the events again.
- Old and new copies show side by side until that sync finishes.
- A rate limit slows the first sync and does not fail it: calsync paces
  its requests at `GOOGLE_RATE` and backs off when Google still asks it
  to.
- A sync stopped midway, for example by a restart, leaves duplicates. The
  next complete run removes them.
- A rollback to the previous version needs no action. That version keeps
  the hashed copies until a feed changes. Then it replaces them with
  feed-UID copies, again with duplicates until the sync finishes.
- An upgrade again after a rollback does not run `0003` again. A mapping
  whose feed changed during the rollback keeps its feed-UID copies until
  the feed changes again. To replace them now, delete the mapping and add
  it again.

## Event filters

Migration `0004` adds the filter tables and the `filters_hash` column. It
runs at start, like every migration. No operator action is needed.

- Mappings without filters sync as before, with their `304` and hash skips.
- A rule or hide change imports the whole feed of its mapping once on the
  next sync. A large feed costs hundreds of Calendar API calls then.
- That sync also brings back events deleted by hand in Google.
- An invalid stored rule fails the sync of its mapping before the fetch.
  The row shows the error with the rule ID. Fix or delete the rule on the
  filters page.
- The filters page shows the feed of the last sync, not a live fetch. The
  "Last sync" line under the week heading gives its time, with the date
  when it is not today. Press "Sync now" on the mapping row for a fresh
  copy.
- After a failed sync the filters page shows "Last sync failed" with the
  error. The week can then show a newer feed than the "Last sync" time.

## Upgrade to the feed cache

Migration `0005` stores the feed body and the calendar time zone for the
filters page. No operator action is needed.

- It clears the stored `ETag` and `Last-Modified`, so the next sync fetches
  every feed in full once. Nothing is imported again: the feed hash stays.
- Until a mapping has synced once, its filters page fetches the feed live.
- The database grows by one gzipped feed body per mapping.

## Event details

The `0006_details.sql` migration adds the `event_details` table. It runs
at start; no operator action is needed. Mappings without details do not
import again.

- A rollback to the previous version keeps the table but ignores it. Each
  mapping with details imports once without them. An upgrade again
  imports it once more with them.

To add details to an event:

1. Open the filters page of the mapping.
2. Select one event in the week view and press "Details". An event hidden
   by a rule is a button of its own; press it.
3. Pick "This occurrence" or "Whole series". A single event has only the
   series.
4. Fill in the title, location or description and press "Save". The form
   shows the feed values and the event as Google will get it.

- The feed wins where it has real data. The title replaces only a generic
  feed title such as "Busy". The location fills only an empty one. The
  description goes below the feed's.
- Occurrence fields win over series fields.
- To remove details, clear every field and press "Save".
- "Details" on an occurrence opens "Whole series" when only the series
  has details.
- A save of an event or occurrence that is no longer in the feed shows
  "This event is no longer in the feed." and stores nothing. A detail
  whose occurrence leaves the feed later stays stored but does nothing;
  it is not shown and cannot be opened. Delete the mapping to remove it.
- Details apply before the filters. A title rule matches the title after
  your details, so a rule can hide an event you titled.
- A rule that hides a series also hides its occurrences, even one whose
  occurrence detail gives it a title the rule does not match. To keep that
  occurrence, give the whole series a title the rule does not match, or
  hide the other occurrences one by one.
- A save imports the whole feed of the mapping once, like a filter change.
- The week view marks events with details ("Your details" in the legend),
  also when the feed's values win over every field.

## Automatic deploy

The `deploy` job of the `images` workflow calls an updater webhook after
every push to `main` and after a release tag on the head of `main`. It
runs only in the upstream repository. To deploy a fork the same way:

- Change the webhook URL in the job and its `github.repository` check.
- Put the updater key in the GitHub repository secret `UPDATER_TOKEN`.
- Give the updater on the host a `calsync` task that pulls the image and
  recreates the container, for example:

  ```yaml
  tasks:
    - name: calsync
      command: |
        cd /srv/calsync
        docker compose pull calsync
        docker compose up -d calsync
  ```

The ghcr package must be readable by the host: make it public, or log the
host into `ghcr.io` with a token that has `read:packages`.

## Releases

Push an annotated tag `vX.Y.Z` whose message holds the release notes:
`git tag -a v1.2.3 -F notes.md && git push origin v1.2.3`. The `images`
workflow publishes the image, then creates the GitHub release with the
tag message as its notes. A lightweight tag fails the release job.

The page footer shows the version: `vX.Y.Z` for a release, and
`vX.Y.Z-N-g<commit>` for a `main` build N commits after it.

## Run locally

Needs Go 1.27 or later and [Task](https://taskfile.dev). Without Task:
`set -a; . ./.env; set +a; go run . serve`.

1. Create a second OAuth client, or add `http://localhost:8080/auth/callback`
   as a redirect URI of the existing one.
2. `cp .env.example .env` and fill it in. It sets `URL=http://localhost:8080`
   and `DB_PATH=./calsync.db`.
3. `task run -- serve`.
