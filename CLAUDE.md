# calsync

Copies ICS feeds into native Google calendars. Sync rules and the reasons
behind them: `docs/design.md`. Operator guide: `docs/setup.md`. Keep both in
sync when behaviour, options or deployment change.

## Layout

- `main.go` - entrypoint; `run(ctx, args, opts, stdout, stderr)` is testable, exit
  codes travel as `cmd.ErrCode` (`cmd.ExitUsage = 2`).
- `cmd/cmd.go` - shared options (`LOG_LEVEL`) and `CommonOpts`.
- `cmd/serve` - `calsync serve`: validates options, wires store, syncer and
  HTTP server, runs them under one errgroup.
- `internal/store` - SQLite (`modernc.org/sqlite`), embedded migrations in
  `migrations/*.sql`, version in `PRAGMA user_version`. A new migration is a
  new numbered file; never edit an applied one. `feed_bodies` holds the
  gzipped feed body sync last fetched, with its `ics.Hash`, and
  `mappings.calendar_tz` the calendar zone, for the week view.
- `internal/ics` - feed fetch (conditional GET, size cap, URL-free errors)
  and parse into `ics.Event`, with TZID normalisation in `tz.go`.
  `ics.Hash` is the feed hash over parsed events. `ics.Expand` expands
  masters and overrides into `ics.Instance` within `[from, to)` for the
  week view and preview (`github.com/teambition/rrule-go`; RDATE PERIOD
  values are parsed by calsync). `ics.SeriesKey` matches EXDATEs and
  overrides to instances; `gcal` renders the EXDATE line from it.
- `internal/gcal` - Calendar API client: calendars, import, tagged listing,
  delete. Every request waits on the shared `rate.Limiter` (`throttle`
  transport); a rate-limited call backs off until the context deadline or
  2 minutes. Owns the tag key, the EXDATE /
  `originalStartTime` rendering and the iCalUID hash
  (`gcal.Target.ICalUID`, over mapping ID and feed UID): copies are imported
  and matched by the hash. Only the UID guard looks up the feed UID.
- `internal/mirror` - the sync logic: `Syncer.Run` loop, `Trigger` (with
  a rerun mark for a trigger during the mapping's own sync), `SyncMapping`,
  `Delete`, and the filters: `filterEvents` (`filter.go`), `Week`,
  `Preview`, `FeedEvent` and `DetailedEvent` (`events.go`). `withDetails` (`details.go`)
  fills in the user's event details and synthesizes an override for an
  occurrence detail. Sync semantics live here, not in `rest`.
  `Config.newCalendar` is the one place that builds a Calendar client,
  with `Config.Limiter`; `Syncer.Calendar` loads the user and calls it.
- `internal/filter` - rules (`Rule`, `Condition`), hides (`Hide`), event
  details (`Detail` with `Over`, `Apply` and `Validate`) and `Set` with
  `Validate` and `Fingerprint`. Pure evaluation over one `ics.Event`, no
  time zones. Stored in `filter_rules`, `event_hides` and `event_details`.
- `internal/rest` - web UI (Go templates, vendored htmx and Geist font in
  `web/`), Google sign-in, session and CSRF, mapping handlers, and the
  filters page and hides (`filters.go`, `filters.html`), the event
  details modal (`details.go`, `details.html`), the week grid
  layout (`week.go`), the rule builder (`rules.go`, `rule.html`) and the
  filters file export and import (`transfer.go`). Rule
  builder inputs are indexed `cond-N-field/op/value/unit` (`condName`);
  a successful save or import answers `HX-Redirect`,
  with `?busy=1` when `Trigger` returns false; an import adds
  `?skipped=N` for details left out. `normalDetail` trims a detail for
  the details form and import.
- `internal/redact` - `redact.Secret` for every secret and every ICS URL.
- `internal/allowlist` - `allowlist.Emails`, the `ALLOWED_EMAILS` match shared
  by sign-in and sync.

## Rules

- ICS URLs and tokens are `redact.Secret`. Never put a URL in an error or a
  log line; `ics.Fetch` rewraps `net/http` errors for this reason.
- Every sync or delete of a mapping runs under `Syncer.mu`. Do not add a
  second path that touches a mapping's events outside it.
- Only events tagged with the mapping's ID are deleted. A change to listing
  or deleting must keep that scope and the UID guard (`docs/design.md`,
  "Collision guards").
- The UID guard (`ByUID` in `mirror.apply`) looks up the feed UID on
  purpose: it finds feed events already in the calendar, for example
  Outlook invites. Do not switch it to `Target.ICalUID`.
- `gcal.Target.ICalUID` decides the identity of every copy. It hashes the
  mapping ID with the feed UID. A change to it needs a migration that
  clears the feed state, like `0003` (`docs/design.md`, "Import by
  iCalUID").
- `mirror.filterEvents` is the only place that decides which events are
  hidden. Sync imports its output and `Week` runs it, so the week view
  shows what sync imports. `Preview` only matches one unsaved rule.
- Event details apply before `filterEvents` in sync, `Week` and `Preview`,
  all through `mirror.withDetails`, so title rules see the user title.
  Merge with `occ.Over(series)`, then call `Apply` once on the raw feed
  event; never `Apply` twice (`docs/design.md`, "Event details").
- The week view code (`events`, `Week`, `Preview`, `FeedEvent`,
  `DetailedEvent`) never takes `Syncer.mu` and never writes events or
  the store. Only sync writes
  `feed_bodies` and `calendar_tz`. The week view parses the stored body and caches it in
  memory keyed by (feed hash, stored zone), with no TTL; a mapping with no
  stored body falls back to a live fetch kept for `feedTTL`. The cache has
  its own mutex, never held during a store read, fetch or parse.
- A parse failure must fail the whole feed: skipping an event deletes its
  copy.
- Do not add a field calsync does not import (`DTSTAMP`, attendees) to
  `ics.Event`. `ics.Hash` encodes every field, so such a field re-imports
  on every tick.
  A change to `Event` or `Time` re-imports every mapping once
  (`docs/design.md`, "Feed state").
- Rule checks that do not depend on the form go in `rest.checkRule`.
  `parseRule` and import both call it, so an imported rule passes the
  same checks as a saved one.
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
  of our own types. The fake encodes assumptions about Google listed in
  `docs/design.md`; change both together. It derives the ID of an imported
  event from the `iCalUID` like Google does; `AddEvent` events keep `evtN`.
  Copies carry `Target.ICalUID(uid)`, not the feed UID: in `mirror` tests
  use `env.icalUID(uid)`, `env.copies(uid)` and `env.importBody(uid)`,
  which hash with the env's mapping ID.
  `gcal.NewClient` and `mirror.Config` need a limiter: tests pass
  `rate.NewLimiter(rate.Inf, 1)`. Throttle tests use a slow limiter and
  take its token with `lim.Allow()`.
- ICS parsing: fixtures in `internal/ics/testdata/*.ics`, one per case
  (recurrence, overrides, cancelled, all-day, time zones, Windows TZIDs).
- Fetch and Google OAuth endpoints are faked with `httptest`.
- Store tests use a real SQLite file in `t.TempDir()`.
