# Design

calsync copies ICS feeds into native Google calendars. This document lists
the sync rules and why they are so. The code is in `internal/mirror` (sync),
`internal/ics` (fetch and parse) and `internal/gcal` (Calendar API).

## Parts

- One binary, three commands. `calsync serve` runs the SQLite store, the
  sync loop and the HTTP server, all bound to the signal context.
  `calsync login` and `calsync sync` are the CLI mode for devices (see
  "CLI sync"). The rest of this section and the sections up to "CLI sync"
  describe `serve`.
- A mapping is one ICS URL and one Google calendar, owned by the user who
  added it. Each sync acts with the owner's stored refresh token.
- The sync loop is one goroutine. It syncs all mappings at start and on each
  tick of `SYNC_INTERVAL`, and handles "sync now" requests in between. So a
  mapping never syncs twice at once, and calsync does not burst the Google
  rate limits. A call that still hits one (429, or 403 `rateLimitExceeded` /
  `userRateLimitExceeded`) is retried twice, after 1s and 2s. After that the
  sync fails and the next run starts again.
- One sync or delete may take at most 15 minutes. The Google calls, the
  token refresh and the feed fetch share this deadline. So a hung connection
  cannot hold the mutex and stop the loop; the sync fails and the next run
  starts again.
- "Sync now" goes through a queue of 16. When it is full, the row shows
  "busy, try again" and nothing is queued. A mapping already queued is not
  queued again. A new mapping that finds the queue full syncs on the next
  tick.
- Mappings of an owner not in `ALLOWED_EMAILS` are not synced.
- The sync package is `internal/mirror`, not `internal/sync`, so it does not
  shadow the standard library `sync`.

## Import by iCalUID

Events are written with `events.import`. Google upserts an imported event by
its `iCalUID`, so a repeat sync updates the copy and does not duplicate it.
calsync stores no event IDs: Google is the record of what exists.

Every imported event carries a private extended property
`calsync-mapping=<mapping ID>`, the tag. calsync lists and deletes only
events with its own mapping's tag. Events that a user or another app adds to
the calendar are never deleted.

## Collision guards

`events.import` with a UID that already exists overwrites that event and
puts the tag on it. A later sync could then delete it. Three guards stop
calsync from taking over events it did not create:

1. One mapping per calendar. `calendar_id` is UNIQUE in the store, and the
   add form disables calendars that already have a mapping. Two feeds
   therefore never fight over one calendar.
2. UID check. Before the import of a UID that this mapping has not tagged
   yet, calsync looks it up with `events.list?iCalUID=`. When any event with
   that UID is untagged or tagged by another mapping, calsync skips the UID
   and its overrides. The row then shows "N events skipped: UID already in
   calendar". The note stays while the feed is unchanged.
3. The primary calendar is labelled "not recommended" in the add form, and
   the form defaults to a new calendar. A new calendar gets the time zone of
   the user's primary calendar, so floating feed times are read in the
   user's zone. A dedicated calendar per feed keeps
   calsync's events apart from the user's own.

## Sync steps

For each mapping:

1. Reload the mapping. A mapping deleted meanwhile is skipped.
2. Refresh the owner's access token, build a Calendar client and read the
   calendar time zone.
3. Fetch the feed with the stored `ETag` and `Last-Modified`. A `304` ends
   the sync as a success.
4. Parse the feed, then compare the hash of the parsed events with the
   stored hash. Equal ends the sync as a success.
5. List the tagged events. Zero parsed events while tagged events exist is
   an error (see "Empty feed").
6. Drop cancelled masters. Turn each cancelled override into an EXDATE of
   its master.
7. Clear the stored `ETag`, `Last-Modified` and hash. Build the live set of
   (UID, RECURRENCE-ID) pairs.
8. Delete each series that lost an override (see "Override reset").
9. Import masters, then overrides. Overrides without a master in the feed
   are skipped (see "Rejected events" for events Google refuses).
10. Delete tagged events whose UID is not in the feed.
11. Store `ETag`, `Last-Modified`, hash, sync time and the note of skipped
    events, and clear `last_error`. A sync that ends at step 3 or 4 keeps
    the stored note, since the applied feed is the same.

The note is kept in its own `note` column, apart from `last_error`. The
row shows the error when there is one, else the note. A failed sync does
not touch the note.

Any error stores `last_error` on the mapping. The loop goes on with the next
mapping. An error before step 7 keeps the old `ETag`, `Last-Modified` and
hash, so the next run retries. A sync stopped in steps 8 to 10 may leave the
calendar half changed, for example a series deleted by the reset and not
imported again. Step 7 already cleared `ETag`, `Last-Modified` and hash, so
this also holds for a shutdown or a crash. The next run applies the feed in
full, also when the feed comes back unchanged.

## Rejected events

An event can parse and still be refused by Google. When an import gets a
`400`, the problem is the event itself. calsync skips that event and its
overrides, imports the rest and deletes removed events. The row then shows
"N events skipped: rejected by Google". The note stays while the feed is
unchanged. A skipped event that was imported before keeps its old copy.

Other import errors still fail the sync: `401`, `403`, `404`, `5xx`, rate
limits after the retries, and a timeout. They are not about one event.

The parser fixes the most common cause, an end before the start, before
import. An all-day event that ends on or before its start date lasts one
day. A timed event that ends before its start ends at its start.

## Feed state: ETag, Last-Modified, hash

The `ETag` and `Last-Modified` headers make a conditional GET possible. Many
feed servers support neither, so calsync also stores a hash of the feed.
An equal hash skips the sync. Large feeds otherwise cost hundreds of
Calendar API calls per tick.

The hash is a sha256 over the parsed events, not over the raw body. Outlook
feeds send no `ETag` or `Last-Modified`. They also set `DTSTAMP` to the fetch
time on every event, so the raw body never repeats. The parsed events hold
only the fields calsync imports. `DTSTAMP`, event order, attendees, alarms
and event-level `X-` properties do not change the hash. `X-WR-TIMEZONE` and
`VTIMEZONE` do, since they change the parsed times. An unchanged feed then
costs a fetch, a parse and one `calendars.get`.

Two masters with the same UID import in feed order, so the last one wins.
A feed that only swaps them keeps the earlier winner.

A stored hash from an older version, or from before an `Event` field change,
never matches. Each mapping then imports its feed once more.

An event with a year outside 0-9999 cannot be hashed. The whole feed then
fails at the hash step on every tick, and nothing is deleted.

The price: an event deleted by hand in Google comes back only when an
imported field of the feed changes. A new `DTSTAMP` alone does not bring it
back. "Sync now" does not help, since the feed is still unchanged. To force
it back, delete the mapping and add it again. The same holds for events
skipped by the UID check or rejected by Google: calsync tries them again
only when an imported field changes. A change of the Google calendar's time
zone is not in the hash either. Floating times keep the old zone until an
imported field changes.

## Cancelled events

- A cancelled master (`STATUS:CANCELLED` without RECURRENCE-ID) is not
  imported. When it was imported before, step 10 deletes it, as for a
  removed event.
- An override (cancelled or not) of a master without RRULE or RDATE is
  skipped: Google has no instance for it to replace.
- A cancelled override becomes an EXDATE of its master. Its instance then
  never exists in Google. Importing a cancelled instance would depend on
  how Google treats a cancelled exception; an EXDATE is deterministic.

## Override reset

When a feed removes an override, the instance must go back to the series
rule. Re-importing the master keeps its existing exceptions, so the old
override would stay. calsync deletes such a series, master and exceptions,
and imports it again in the same sync.

## Empty feed

A broken upstream can return a valid but empty calendar. Without a guard,
calsync would delete every copied event. So zero parsed events while tagged
events exist is an error: "feed is empty, nothing deleted".

A feed emptied on purpose stays in this state. The way out is to delete the
mapping, which purges its events.

Two related parse rules keep a bad feed from deleting events:

- A body that does not end with `END:VCALENDAR` is an error. A truncated
  download would otherwise parse as a shorter feed.
- An event without UID or DTSTART, or with an unparsable time, fails the
  whole feed. Skipping it would delete its copy.

## Delete a mapping

Delete removes every event tagged with the mapping, then the mapping row. If
the purge fails, the row stays and shows the error, so the user can retry.
When the calendar itself was deleted in Google, there is nothing to purge and
the row is deleted.

Delete and sync take the same mutex. A delete during a running sync waits
for it to finish, so the sync cannot import events after the purge. With a
large feed the request can take a while. The delete button shows a spinner
and stays disabled meanwhile. This is accepted for a few users.

calsync does not delete the Google calendar itself, also not one it
created. The one exception: when the add form creates a calendar and then
cannot save the mapping, it deletes that new, empty calendar.

When the owner's Google access is revoked, delete cannot purge. The row then
asks the user to sign in again.

## Time zones

- A `TZID` that is an IANA name is used as is.
- A Windows zone name (Outlook and Exchange feeds) maps to its IANA name
  through a table of common zones.
- Any other `TZID` falls back to a fixed UTC offset: the `STANDARD` offset of
  the feed's `VTIMEZONE`, or UTC when there is none. Limitation: a recurring
  event in such a zone can shift by one hour across DST.
- A time with `Z` gets time zone `UTC`.
- A floating time (no `TZID`, no `Z`) takes the calendar-level
  `X-WR-TIMEZONE` when it resolves. Otherwise it stays a wall-clock time and
  gets the Google calendar's time zone.
- Google rejects a recurring event without a start time zone. A recurring
  event always gets one, `UTC` at worst.
- EXDATE values and an override's `originalStartTime` are rendered in the
  form of the master's start: dates for an all-day series, UTC instants for
  a timed one. A date EXDATE on a timed series excludes the instance at the
  series' time of day.
- The binary embeds the zone database (`time/tzdata`), so the image needs no
  zoneinfo package.

## Errors and secrets

- ICS URLs often carry a secret token. In memory they are `redact.Secret`,
  so they never reach logs or stored errors. The UI shows the host only.
  `net/http` errors embed the URL, so fetch errors are rewrapped without it.
  Connection errors keep `host:port`.
- Refresh tokens, the client secret and the session secret are
  `redact.Secret` too.
- SQLite keeps ICS URLs and refresh tokens in plain text. Protect the data
  volume like a secret.
- A refresh token that Google rejects (`invalid_grant`) is stored as "Google
  access revoked or expired, sign in again". Sign-in stores the new token.

## Web UI and auth

- Sign-in uses Google OAuth with PKCE and a signed state cookie. calsync
  asks for `openid`, `email` and the calendar scope, with offline access and
  forced consent. It requires a verified email in `ALLOWED_EMAILS`
  (case-insensitive) and a granted calendar scope.
- An empty refresh token never overwrites a stored one. A sign-in that gives
  no refresh token while none is stored asks the user to sign in again.
- The session is an HMAC-signed cookie, valid 30 days. `SESSION_SECRET`
  must have at least 32 characters; calsync refuses to start otherwise.
- A request from htmx without a valid session gets `HX-Refresh: true`, so
  the page reloads to the login page and a pending row stops polling. The allowlist is
  checked on every request, so an email removed from `ALLOWED_EMAILS` loses
  access as soon as calsync restarts with the new list.
- Every POST and DELETE needs a CSRF token bound to the session.
- Pages forbid framing (`X-Frame-Options: DENY`).
- Form errors return 200 with the form rendered again, since htmx 2 does not
  swap 4xx responses by default.
- The UI makes no third-party requests. htmx and the Geist font (OFL,
  licence in `web/static/fonts/OFL.txt`) are vendored and served from
  `/static/`.
- Request indicators are scoped to the element that sends the request, never
  to an ancestor. The only `htmx-request` selector is
  `button.htmx-request .spinner`. A pending row polls its own state, so htmx
  puts `htmx-request` on the `<tr>`; an ancestor-scoped rule would light the
  row's buttons on every poll. The add-feed form points `hx-indicator` at
  its submit button and disables both its buttons while it submits, so
  Cancel cannot empty the form before the response swaps in. Each button
  that sends a request is disabled while it runs (`hx-disabled-elt`).
  In htmx 2.0.4 `find` matches one element and `this` works only alone, so
  a selector that must reach several buttons lists each or uses plain CSS.
- Sync now and Delete carry `hx-sync="closest tr:replace"`, so they share
  the row's lock with its poll. Each aborts an in-flight poll of its row
  and queues later polls, so no swap can pull a button out mid-request.
  Either request disables both buttons of the row: a Sync now that aborted
  a confirmed Delete would cancel the purge halfway.
- The empty state is CSS-only (`.feeds:not(:has(#mappings tr))`). The
  page always renders `#mappings`, even with no rows, since the add
  response appends to it out of band.
- The last sync time is relative as of render. Only pending rows re-render,
  so an open page keeps the time it loaded with; a reload updates it.

## SSRF

The server fetches any `http`, `https` or `webcal` URL that a signed-in user
adds. Private and LAN addresses stay allowed, so LAN feeds work. This is
accepted because only allowlisted users can add URLs. A feed body is capped
at 10 MiB and a fetch at one minute.

## CLI sync

Some feeds carry event names only when fetched from a corporate device. A
server cannot reach them, so each device runs `calsync sync` from cron. It
reads a YAML config, syncs every feed once and exits. The code is in
`cmd/syncfeeds`, `cmd/login`, `internal/config`, `internal/desktopauth` and
`mirror.Once`. The parse, the tagged listing, the empty-feed guard and the
apply steps are the same code as in `serve`.

### Stateless run

A device keeps no database. Google is the only state, as in "Import by
iCalUID". Compared with "Sync steps":

- step 3: the feed is fetched in full, without `ETag` or `Last-Modified`;
- step 4: the feed is parsed, but no hash is computed or stored, so an
  unchanged feed is applied again;
- step 7 and 11: nothing is stored. A sync stopped halfway is repaired by
  the next run, since every run applies the feed in full.

The cost is more Calendar API calls per run. An event deleted by hand in
Google comes back on the next run.

### Tag namespace

CLI events get the tag `calsync-mapping=cli-<feed id>`. A `serve` mapping
ID is hex, and `l` and `i` are not hex digits, so a CLI tag never equals a
`serve` ID. A CLI run never lists or deletes the events of a `serve`
mapping, and the reverse. The UID check (guard 2) treats each side's events
as tagged by another mapping.

### Calendar by name

A feed names its calendar. `sync` matches only secondary calendars with
access role `owner`, not primary. The list includes calendars the user hid
(`showHidden`), or a hidden calendar would be created again. So a name never
targets the primary calendar or a calendar shared read-only or with "Make
changes to events", which is guard 3 for the CLI. A calendar shared with
"Make changes and manage sharing" also has access role `owner` for the
sharee, so it can match. Deletes stay scoped to the `cli-` tag, so the
owner's events are safe, but the feed's events land in that calendar. When
no owned calendar has the name, `sync` creates one in the primary
calendar's time zone, before the feed is fetched: a feed whose first fetch
fails still leaves an empty calendar. Floating feed times are read in the
resolved calendar's own zone. Two owned calendars with the same name fail
that feed: calsync cannot tell which one is meant.

### Deadline and lock

Each feed syncs under its own 15-minute deadline, as a `serve` sync does.
The token refresh, the calendar list, the feed fetch and every Calendar
call of that feed share it. The Calendar client is built per feed for this
reason: a token source keeps the context it was built with. The cost is one
token refresh and one calendar list per feed.

A run takes a non-blocking file lock, `<token file>.lock` with mode 0600. A
run that finds it held logs a warning and exits 0. The lock file is never
removed: a waiting run would then lock the deleted file while a new run
locks a fresh one. The feeds of one run sync
one after another. The lock and the `cli-` namespace together stand in for
`Syncer.mu`: no two syncs touch the same tag at once.

A failed feed does not stop the others. The run returns all feed errors,
each prefixed with the feed ID, and exits 1. A cancelled run stops after
the current feed, whose error already carries the cancellation. A revoked refresh token
(`invalid_grant`) stops the run at once, since every feed would fail the
same way, and asks to run `calsync login` again.

### Sign-in

`calsync login` uses the installed-app OAuth flow. It listens on
`127.0.0.1:<random port>`, prints the consent URL and waits for the
redirect to `/callback`. It uses state and PKCE (S256), asks for the
calendar scope only, with offline access and forced consent. A callback
with a wrong state gets 400 and does not end the wait; other paths get 404,
since browsers also request `/favicon.ico`. The callback page only says to
return to the terminal: it is written before the code exchange, which runs
under a 1-minute deadline. Login fails when the calendar scope is not
granted or Google returns no refresh token. The token goes to a JSON file
with mode 0600, written to a temp file and renamed.

This needs an OAuth client of type "Desktop app". A "Web application"
client allows only its registered redirect URIs.

### Config errors

Feed URLs are `redact.Secret`, as in `serve`. Config errors refer to a feed
by its ID or position. A YAML error is cut down to its line numbers: yaml
quotes the offending value, a whole unknown key or an alias name, and any
of them may be a URL. `login` loads the same config, so it needs valid
feeds too.

### Guard 1 per device

Within one config file, feed IDs and calendar names are unique, so guard 1
holds for one device. calsync cannot check it across devices, nor between a
device and the `serve` add form. The operator guide asks for one set of
IDs and calendar names per device. Guard 2 still protects the events when
this rule is broken.

### Stateless edge cases

Without stored state, some changes leave events behind or block a feed.
The remedy in each case is to delete the calendar in Google.

- A feed removed from the config leaves its `cli-<id>` events in place.
  Nothing purges them.
- A feed emptied on purpose fails every run on the empty-feed guard.
- A feed `id` renamed while its calendar stays makes guard 2 skip every UID
  as owned by `cli-<old id>`. The skipped-count note is logged at Warn
  level, so this is visible.
- A calendar renamed in Google is not found by name. The next run creates a
  new calendar, and the old one keeps stale events.
- A same-named calendar shared with manage rights counts as owned, see
  "Calendar by name".
- A lost `calendars.insert` response, or a crash after the insert, can
  leave two owned calendars with one name. That feed then fails every run
  until one of them is deleted.

## Unverified Calendar API assumptions

The tests run against `internal/gcal/gcaltest`, a fake of the Calendar API.
The fake encodes assumptions about Google's behaviour that need a check
against the real API. Each one has a fallback:

| assumption | fallback |
|---|---|
| `events.import` updates an existing event when the feed changes without a SEQUENCE bump | delete and import the UID again |
| importing an override (same iCalUID plus `originalStartTime`) creates an exception of the series | import overrides as separate events with a derived UID |
| importing a master again keeps its existing exceptions | import overrides again after every master import |
| importing a UID again after it was deleted brings it back | import with a bumped SEQUENCE |
| `privateExtendedProperty` filtering works on imported events | list all events and filter in calsync |
| `events.list` with `singleEvents=false` returns tagged exceptions as separate items with `recurringEventId` | list with `singleEvents=true` per tagged UID |
| a calendar created with `calendars.insert` is listed by `calendarList.list` with access role `owner` | match by a calendar ID kept in a file next to the token |
| a rate-limited call answers 429, or 403 with `errors[].reason` `rateLimitExceeded` or `userRateLimitExceeded` | retry every 403 with a reason ending in `RateLimitExceeded` |
