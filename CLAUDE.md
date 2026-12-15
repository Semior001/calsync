# calsync

Copies ICS feeds into native Google calendars. Sync rules and the reasons
behind them: `docs/design.md`. Operator guide: `docs/setup.md`. Keep both in
sync when behaviour, options or deployment change.

## Layout

- `main.go` - entrypoint; `run(ctx, args, opts, stdout, stderr)` is testable, exit
  codes travel as `cmd.ErrCode` (`cmd.ExitUsage = 2`).
- `cmd/cmd.go` - shared options (`LOG_LEVEL`), `ConfigOpts` (`CONFIG`, for `login` and `sync`), `CommonOpts` (incl. `Stdout`),
  and the feed fetch limits `MaxFeedSize` / `FetchTimeout` used by `serve`
  and `sync`.
- `cmd/serve` - `calsync serve`: validates options, wires store, syncer and
  HTTP server, runs them under one errgroup.
- `cmd/login` - `calsync login`: loopback sign-in, saves the refresh token
  to the token file.
- `cmd/syncfeeds` - `calsync sync` (named to avoid shadowing `sync`): loads
  config and token, takes `<token file>.lock`, runs `mirror.Once`.
- `internal/store` - SQLite (`modernc.org/sqlite`), embedded migrations in
  `migrations/*.sql`, version in `PRAGMA user_version`. A new migration is a
  new numbered file; never edit an applied one.
- `internal/ics` - feed fetch (conditional GET, size cap, URL-free errors)
  and parse into `ics.Event`, with TZID normalisation in `tz.go`.
  `ics.Hash` is the feed hash over parsed events.
- `internal/gcal` - Calendar API client: calendars, import, tagged listing,
  delete, rate-limit retry. Owns the tag key and the EXDATE /
  `originalStartTime` rendering. `Calendars` returns the access role, which
  `mirror.Once` uses to match owned calendars; `sync` lists hidden ones too.
- `internal/mirror` - the sync logic: `Syncer.Run` loop, `Trigger`,
  `SyncMapping`, `Delete`, and `Once`, the stateless CLI sync of a feed
  list. Sync semantics live here, not in `rest`.
  `newCalendar` is the one place that builds a Calendar client;
  `Syncer.Calendar` loads the user and calls it.
- `internal/rest` - web UI (Go templates, vendored htmx and Geist font in
  `web/`), Google sign-in, session and CSRF, mapping handlers.
- `internal/config` - YAML config of the CLI (strict decoding, URL-free
  errors), `OAuth()`, token file load and save (0600, temp file plus
  rename).
- `internal/desktopauth` - installed-app OAuth: loopback listener on
  `127.0.0.1`, state, PKCE, refresh token. Needs a "Desktop app" client.
- `internal/redact` - `redact.Secret` for every secret and every ICS URL.
- `internal/allowlist` - `allowlist.Emails`, the `ALLOWED_EMAILS` match shared
  by sign-in and sync.

## Rules

- ICS URLs and tokens are `redact.Secret`. Never put a URL in an error or a
  log line; `ics.Fetch` rewraps `net/http` errors for this reason.
- Every sync or delete of a mapping runs under `Syncer.mu`. Do not add a
  second path that touches a mapping's events outside it. The CLI path is
  `mirror.Once`: its tags are `cli-<feed id>`, a namespace no `serve`
  mapping ID can enter, so it never touches a mapping's events.
  `cmd/syncfeeds` runs `Once` under the per-device lock
  `<token file>.lock`; do not run `Once` outside it.
- Only events tagged with the mapping's ID are deleted. A change to listing
  or deleting must keep that scope and the UID guard (`docs/design.md`,
  "Collision guards").
- A parse failure must fail the whole feed: skipping an event deletes its
  copy.
- Do not add a field calsync does not import (`DTSTAMP`, attendees) to
  `ics.Event`. `ics.Hash` encodes every field, so such a field re-imports
  on every tick.
  A change to `Event` or `Time` re-imports every mapping once
  (`docs/design.md`, "Feed state").
- Form errors in `rest` return 200, since htmx 2 does not swap 4xx.
- Scope `htmx-request` styles to the requesting element, never an ancestor
  (`button.htmx-request .spinner`): pending rows poll, so the `<tr>` gets
  `htmx-request` too. `TestServer_StaticIndicatorScope` guards it.
- Colours live only in `style.css` `:root` tokens; templates colour svgs
  through classes (`TestTemplates_NoHexColors`). Text colours are at least
  4.5:1 on ground, surface and `--error-tint`; `--on-accent` goes only on
  the accent. `TestServer_StaticTextContrast` guards it; add a new text
  background to its list.
- The empty state is CSS-only (`.feeds:not(:has(#mappings tr))`). Always
  render `#mappings`, even with no rows: the add response appends to it out
  of band. Keep `#new-mapping` outside `.list` and `.empty`.

## Tests

- `go test -race ./...` and `golangci-lint run` (`task test`, `task lint`).
- `task run -- serve` runs with `.env`; `task build` builds `./bin/calsync`;
  `task docker:build` builds the `:local` image.
- Always pass `-f docker-bake.hcl` to `docker buildx bake`: without it bake
  also reads `docker-compose.yml` and fails on its required env vars.
- Calendar API: `internal/gcal/gcaltest` is an in-memory fake over
  `httptest.Server`. Point a client at it with `Options()`; inject errors
  with `Fail` or `Inject` (status, reason, query match, count). `gcal`, `mirror` and `rest` tests use it; there are no mocks
  of our own types. `cmd` tests reach it through `gcaltest.Rewrite`, a
  transport that routes Google's real hosts to test servers, put into the
  ctx under `oauth2.HTTPClient`. The fake encodes assumptions about Google listed in
  `docs/design.md`; change both together.
- ICS parsing: fixtures in `internal/ics/testdata/*.ics`, one per case
  (recurrence, overrides, cancelled, all-day, time zones, Windows TZIDs).
- Fetch and Google OAuth endpoints are faked with `httptest`.
- Store tests use a real SQLite file in `t.TempDir()`.
