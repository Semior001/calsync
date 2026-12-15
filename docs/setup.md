# Setup

`calsync serve` needs a Google Cloud project with an OAuth client, a public
URL behind a TLS proxy and a place for its SQLite database. `calsync sync`
runs on a device from cron and needs only the Google Cloud project, see
"Sync from a device with cron".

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
`calsync serve --help` prints the current list. `LOG_LEVEL` is shared by
all commands. `login` and `sync` take their options from the config file,
see "Sync from a device with cron".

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
| `LOG_LEVEL` | `--log-level` | `info` | `debug`, `info`, `warn` or `error`; all commands |

`ALLOWED_EMAILS` is checked on every request and before every sync. When an
email is removed and calsync restarts, that user is signed out at once and
their mappings stop syncing. Their mappings and events stay until they are
added back and delete them.

Changing `SESSION_SECRET` signs everyone out. Stored refresh tokens stay
valid.

## Deploy with docker compose

The image is `ghcr.io/semior001/calsync`. Tags: `main` and `sha-<commit>`
for every push to `main`, `vX.Y.Z` and `latest` for release tags. A weekly
`cleanup` workflow keeps the 10 newest `sha-*` images and deletes untagged
ones. To pin a version, use `vX.Y.Z`.

`docker-compose.yml` in the repo runs the `main` image:

1. Copy `docker-compose.yml` to the host, e.g. `/srv/calsync/`.
2. Next to it, write `.env` with `GOOGLE_CLIENT_ID`, `GOOGLE_CLIENT_SECRET`,
   `URL`, `SESSION_SECRET` and `ALLOWED_EMAILS`. `.env.example` lists them.
   Optional: `SYNC_INTERVAL`, `LOG_LEVEL`, and `CALSYNC_PORT`, the host port
   of the web UI (default `8080`). Compose binds it to `127.0.0.1` only, so
   plain HTTP is not reachable from other hosts.
3. `docker compose up -d`.
4. Point the TLS reverse proxy for `URL` at `127.0.0.1:<CALSYNC_PORT>`. A
   proxy on another host or in a container network needs a different
   `ports` entry in `docker-compose.yml`.

Compose fails to start when a required variable is missing. The database
lives in the `data` volume at `/data/calsync.db`. The container runs as
UID 1000, which owns `/data`.

calsync serves plain HTTP. Put it behind a proxy that terminates TLS: the
session cookie is only marked `Secure` when `URL` is `https`.

## Updater entry

The `images` workflow builds every push to `main` and then calls
`https://upd.semior.dev/update/calsync/<UPDATER_TOKEN>?async=1`. Two things
make this work:

- The GitHub repository secret `UPDATER_TOKEN` holds the updater key.
- The updater on the host has a `calsync` task that pulls the image and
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

## Run locally

Needs Go 1.27 or later and [Task](https://taskfile.dev). Without Task:
`set -a; . ./.env; set +a; go run . serve`.

1. Create a second OAuth client, or add `http://localhost:8080/auth/callback`
   as a redirect URI of the existing one.
2. `cp .env.example .env` and fill it in. It sets `URL=http://localhost:8080`
   and `DB_PATH=./calsync.db`.
3. `task run -- serve`.

## Sync from a device with cron

Some feeds carry event names only when fetched from a corporate device. A
server cannot reach them. For such feeds, each device runs `calsync sync`
from cron. It copies the feeds listed in a YAML file into Google calendars
and exits. It needs no server, no database and no public URL.

### Desktop OAuth client

In the same Google Cloud project, create a second OAuth client of type
"Desktop app". The "Web application" client of `serve` does not work: it
allows only its registered redirect URI, and `calsync login` redirects to
`http://127.0.0.1:<random port>/callback`. The consent screen setup above
applies as is; the CLI asks for the calendar scope only.

### Install

Needs Go 1.27 or later:

```sh
go install github.com/Semior001/calsync@latest
```

`@latest` is the newest release tag. Until a release includes `calsync
sync`, install `@main`. A `go install` build reports its version as
`unknown`.

### Config file

```yaml
google:
  client_id: 123.apps.googleusercontent.com
  client_secret: GOCSPX-...
token_file: token.json   # relative to the config file's directory; default token.json
feeds:
  - id: work-laptop      # [a-z0-9-]{1,64}, unique in the file
    url: https://outlook.office365.com/owa/calendar/.../calendar.ics
    calendar: Work (laptop)
```

- `google` holds the Desktop app client.
- `token_file` is where `calsync login` saves the refresh token. A relative
  path is resolved against the config file's directory, not the working
  directory.
- Each feed has an `id`, a `url` (`http`, `https` or `webcal`) and the name
  of its `calendar`. IDs and calendar names must be unique in the file.
- Unknown keys are an error.

The file holds feed URLs and the client secret, and the token file holds
the refresh token. Keep both readable by your user only, for example
`chmod 600`. calsync writes the token file with mode 0600 and creates its
directory with mode 0700.

| env | flag | default | description |
|---|---|---|---|
| `CONFIG` | `--config` | required | path of the YAML config, for `login` and `sync` |
| `LOG_LEVEL` | `--log-level` | `info` | `debug`, `info`, `warn` or `error` |

A missing, unreadable or invalid config exits with code 2; other failures
exit 1. Errors name a feed by its ID or its position, never by its URL.
`login` checks the whole config, feeds included, so write the feeds before
you sign in.

### Sign in once

```sh
calsync login --config ~/.config/calsync/config.yml
```

calsync prints a Google consent URL and waits. Open it in a browser on the
same device and allow access to the calendars. Google then redirects to
calsync's loopback listener, and calsync saves the refresh token to
`token_file`. Run `login` again when `sync` reports "run calsync login
again", for example after you revoke calsync in your Google account.

The consent screen must be "In production": in "Testing" Google expires the
refresh token after 7 days.

### Run from cron

Run `calsync sync` once by hand and check the calendars. Then add a
crontab line (`crontab -e`):

```
HTTPS_PROXY=http://proxy.corp.example:3128
LOG_LEVEL=warn
*/15 * * * * $HOME/go/bin/calsync sync --config $HOME/.config/calsync/config.yml
```

Cron mails any output of a job and ignores its exit code. At the default
level `info`, every run logs a line per feed, so set `LOG_LEVEL=warn`.
Then cron mails only failures (`calsync: ...` on stderr) and warnings,
such as skipped events or a held lock.

- Cron does not inherit your shell environment. When the device needs a
  proxy, set `HTTPS_PROXY` (and `HTTP_PROXY`, `NO_PROXY` if needed) in the
  crontab, as above. Use the full path of the binary.
- A run fetches every feed in full and syncs the feeds one after another.
  A failed feed does not stop the others. The run exits 1 when any feed
  failed, for wrappers and monitoring.
- A missing token file exits 1 with "run calsync login first".
- A run takes the lock file `<token_file>.lock`. A run that finds it held
  by an earlier run logs a warning and exits 0. The lock file stays after
  the run. Do not delete it: runs exclude each other through it.

For each feed, `sync` looks for a calendar with the feed's name among the
secondary calendars you own, hidden ones included. It never writes to your
primary calendar, even with the same name. A calendar shared with you is
skipped unless you got "Make changes and manage sharing" on it: Google then
lists you as an owner too, and `sync` can match it. When there is no such
calendar, `sync` creates one in the time zone of your primary calendar,
before it fetches the feed. A feed whose first fetch fails still leaves an
empty calendar.

### One device, one set of IDs and calendars

Give each device its own feed IDs and its own calendar names. Do not point
a `calsync serve` mapping at a calendar that a device syncs into. calsync
cannot check this across devices, nor between a device and `serve`. Two
writers into one calendar skip each other's events as "UID already in
calendar" at best.

### Stateless edge cases

`sync` keeps no state on the device: Google holds the only copy of what was
imported. Some changes therefore need a manual clean-up. In each case the
remedy is to delete the calendar in Google; the next run creates it again
when the feed is still configured.

- A feed removed from the config leaves its events in place. Nothing
  purges them.
- A feed emptied on purpose fails every run with "feed is empty, nothing
  deleted".
- A feed `id` renamed while its calendar stays the same skips every event:
  the old events carry the old ID. The run logs a warning with the skipped
  count.
- A calendar renamed in Google is not found by name, so the next run
  creates a new calendar. The renamed one keeps stale events.
- Two owned calendars with the feed's name fail that feed on every run.
  This happens when you create one by hand, or when a run crashes or loses
  the response right after it created the calendar. Delete one of them.
