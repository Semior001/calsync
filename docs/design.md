# Design

calsync copies ICS feeds into native Google calendars. This document lists
the sync rules and why they are so. The code is in `internal/mirror` (sync),
`internal/ics` (fetch and parse), `internal/gcal` (Calendar API) and
`internal/filter` (event filters).

## Parts

- One binary, one command: `calsync serve`. It runs the SQLite store, the
  sync loop and the HTTP server, all bound to the signal context.
- A mapping is one ICS URL and one Google calendar, owned by the user who
  added it. Each sync acts with the owner's stored refresh token.
- The sync loop is one goroutine. It syncs all mappings at start and on each
  tick of `SYNC_INTERVAL`, and handles "sync now" requests in between. So a
  mapping never syncs twice at once.
- One rate limiter paces every Calendar API request, at `GOOGLE_RATE` per
  second with a burst of 1. All users, the sync loop and the web UI share
  it, as they share the project quota. Page fetches and retries count too,
  as Google counts them. A request waits for its token until its context
  ends. A web UI request has only the request context, so a low rate can
  hold it a long time.
- A call that still hits a rate limit (429, or 403 `rateLimitExceeded` /
  `userRateLimitExceeded`) is retried with backoff. The wait starts at 1s
  and doubles up to 32s. The retries stop when the next wait would pass the
  context deadline or 2 minutes after the first attempt, whichever is
  earlier. Then the call returns the last error. So calsync slows down on a
  rate limit and does not fail at once. A web UI call, for example a
  calendar list or create, has no deadline. It waits up to 2 minutes and
  then fails.
- One sync or delete may take at most 15 minutes. The Google calls, the
  token refresh and the feed fetch share this deadline. So a hung connection
  cannot hold the mutex and stop the loop; the sync fails and the next run
  starts again. A large first sync needs about calls / `GOOGLE_RATE`
  seconds. When that passes 15 minutes, the next limiter wait fails at once
  with "would exceed context deadline": 800 calls at 1 per second do not
  fit.
- "Sync now" goes through a queue of 16. When it is full, the row shows
  "busy, try again" and nothing is queued. A mapping already queued is not
  queued again: its sync has not loaded the filters yet. A trigger during a
  running triggered sync of the same mapping runs it once more after it
  ends, without a queue slot (see "Filters"). A new mapping that finds the
  queue full syncs on the next tick.
- Mappings of an owner not in `ALLOWED_EMAILS` are not synced.
- The sync package is `internal/mirror`, not `internal/sync`, so it does not
  shadow the standard library `sync`.

## Import by iCalUID

Events are written with `events.import`. Google upserts an imported event by
its `iCalUID`, so a repeat sync updates the copy and does not duplicate it.
calsync stores no event IDs: Google is the record of what exists.

A copy's `iCalUID` is not the feed UID but `Target.ICalUID(feed UID)`: the
first 20 characters of the lowercase base32hex sha256 of
`<mapping ID>/<feed UID>`. The mapping ID is in the hash, so two instances
with separate databases on one calendar never share an `iCalUID`. Neither
can then overwrite or delete the copies of the other. Google
derives the event ID from the `iCalUID`. Exchange UIDs have about 112
characters. A copy under the feed UID gets an ID of 181 characters for a
master and 198 for an exception. InYourFace fails the whole account sync on
such IDs.
`events.import` rejects a client-set `id`, so a shorter `iCalUID` is the
only fix. With the hash, a master ID has 33 characters and an exception ID
at most 50. calsync computes the hash again on every sync, so it still
stores no IDs. A change to the hash gives every copy a new identity. It
needs a migration that clears the feed state, like `0003`. Without it, a
feed that is unchanged keeps the old copies until the feed changes.

Errors and log lines name the feed UID. `DeleteEvents` errors name the
hashed `iCalUID`, since a listed copy has no feed UID.

Every imported event carries a private extended property
`calsync-mapping=<mapping ID>`, the tag. calsync lists and deletes only
events with its own mapping's tag. Events that a user or another app adds to
the calendar are never deleted.

## Collision guards

`events.import` with a UID that already exists overwrites that event and
puts the tag on it. A later sync could then delete it. calsync imports under
the hashed UID, so only this mapping's copies carry it. Three guards keep
calsync apart from events it did not create:

1. One mapping per calendar. `calendar_id` is UNIQUE in the store, and the
   add form disables calendars that already have a mapping. Two feeds
   therefore never fight over one calendar.
2. UID check. Before the import of a UID that this mapping has not tagged
   yet, calsync looks up the feed UID with `events.list?iCalUID=`. A feed
   event can already be in the calendar, for example as an Outlook invite.
   When any event with the feed UID is untagged or tagged by another
   mapping, calsync skips the UID and its overrides, so the event is not
   duplicated. The row then shows "N events skipped: UID already in
   calendar". The note stays while the feed is unchanged. calsync's own
   copies from before the hashed UID carry this mapping's tag, so they never
   cause a skip. Limits:
   - A second calsync instance on the same calendar, for example a local
     `task run`, imports its own copies. The UID check does not catch it,
     so the calendar shows duplicates. Neither instance changes or deletes
     the copies of the other, since the hash covers the mapping ID. This
     holds only for instances with separate databases. An instance that runs
     from a copy of the database shares the mapping IDs. It overwrites the
     same copies, which carry the same tag. When either instance deletes
     the mapping, the copies are deleted too. The other instance does not
     bring them back until the feed changes, since its stored hash still
     matches. Never point two instances at one calendar.
   - A lost database loses the mapping IDs. A mapping added again gets a
     new ID, so it imports a second set of copies. The UID check looks up
     the feed UID, so it does not see the old copies. No mapping owns their
     tag, so calsync never deletes them. Back up `/data`. After a loss,
     delete the old calendar or its copies before you add the mapping
     again.
   - An invite with the feed UID that arrives after calsync imported its
     copy is not detected. The copy has a different `iCalUID`, so both
     show. This happens only in a calendar that gets invites, mostly the
     primary calendar.
3. The primary calendar is labelled "not recommended" in the add form, and
   the form defaults to a new calendar. A new calendar gets the time zone of
   the user's primary calendar, so floating feed times are read in the
   user's zone. A dedicated calendar per feed keeps
   calsync's events apart from the user's own.

## Sync steps

For each mapping:

1. Reload the mapping. A mapping deleted meanwhile is skipped. Load its
   rules, hides and event details, validate them and compute the filter
   fingerprint.
   An invalid rule fails the sync here, before any Google call or fetch.
2. Refresh the owner's access token, build a Calendar client and read the
   calendar time zone.
3. Fetch the feed with the stored `ETag` and `Last-Modified`. A `304` ends
   the sync as a success. When the fingerprint differs from the stored one,
   the fetch sends no validators. When a `304` arrives and the stored feed
   body hash differs from the stored hash, the sync drops the validators:
   a failed sync stored a body the calendar does not hold, and the next
   `200` stores the applied feed again.
4. Parse the feed and hash the parsed events. When the feed has events, or
   its hash equals the stored hash (an empty feed then already passed the
   guard), and the hash differs from the hash of the stored feed body, store the
   gzipped body (see "Week view and preview"). A failed write fails the
   sync before any calendar change. Then compare the hash with the stored
   hash. Equal ends the sync as a success, unless the fingerprint differs
   from the stored one.
5. List the tagged events. Zero parsed events while tagged events exist is
   an error (see "Empty feed"). The check uses the parsed feed before the
   filters. An empty feed that passes the check stores its body here.
6. Drop cancelled masters. Turn each cancelled override into an EXDATE of
   its master. Then fill in the event details (see "Event details") and
   apply the filters (see "Filters").
7. Clear the stored `ETag`, `Last-Modified` and hash. Build the live set of
   (hashed UID, RECURRENCE-ID) pairs.
8. Delete each series that lost an override (see "Override reset").
9. Import masters, then overrides. Overrides without a master in the feed
   are skipped (see "Rejected events" for events Google refuses).
10. Delete tagged events whose `iCalUID` is not the hashed UID of a feed
    event.
11. Store `ETag`, `Last-Modified`, hash, filter fingerprint, sync time,
    calendar time zone and the note of skipped events, and clear
    `last_error`. A sync that ends at step 3 or 4 keeps the stored note,
    since the applied feed is the same. It still stores the fingerprint,
    the sync time and the time zone it read.

The note is kept in its own `note` column, apart from `last_error`. The
row shows the error when there is one, else the note. A failed sync does
not touch the note.

Any error stores `last_error` on the mapping. The loop goes on with the next
mapping. An error before step 7 keeps the old `ETag`, `Last-Modified` and
hash, so the next run retries. A sync stopped in steps 8 to 10 may leave the
calendar half changed, for example a series deleted by the reset and not
imported again. Step 7 already cleared `ETag`, `Last-Modified` and hash, so
this also holds for a shutdown or a crash. The next run applies the feed in
full, also when the feed comes back unchanged. Step 7 does not touch the
stored feed body: a body with the same hash is not written again.

## Rejected events

An event can parse and still be refused by Google. When an import gets a
`400`, the problem is the event itself. calsync skips that event and its
overrides, imports the rest and deletes removed events. The row then shows
"N events skipped: rejected by Google". The note stays while the feed is
unchanged. A skipped event that was imported before keeps its old copy.
An exception: a copy from before the hashed UID carries the feed UID. When
its event is skipped on the first sync after the upgrade, step 10 deletes
that copy.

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

Migration `0003` clears `ETag`, `Last-Modified` and hash of every mapping
once. The first sync after it imports each event under its hashed UID, and
step 10 deletes the copies with the feed UID. Clearing only the hash is not
enough: a feed that answers `304` ends the sync at step 3, before the hash
check.

Migration `0005` clears `ETag` and `Last-Modified` of every mapping once and
keeps the hash. Sync stores the feed body only after a `200`, so a feed with
validators would answer `304` forever and never get a body. The next fetch
after the migration is a `200`; its body is stored, and the equal hash ends
the sync at step 4, so nothing is imported again.

The filters are not in the hash, since they are not feed content.
`filters_hash` stores the fingerprint of the filters the last successful
sync applied. When the current fingerprint differs, the sync fetches
without validators and skips the hash check (see "Filters"). No rules, no
hides and no event details give the fingerprint `''`, so a mapping without
filters keeps its `304` and hash skips. The price of a filter change: the next sync imports
the whole feed again, hundreds of calls for a large feed. It also brings
back events deleted by hand in Google.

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

Event details follow the same rule. A new occurrence detail adds an
exception: it is imported as an override with `originalStartTime`, and the
master stays. When the user removes an occurrence detail, or its instance
leaves the series, the tagged exception is no longer live. The override
reset then deletes the series and imports it again without it.

## Filters

A user can keep events of a feed out of its calendar. A hidden event is not
imported. A copy made before the hide is deleted by step 10, as for an
event removed from the feed. Each mapping has two kinds of filters:

- Rules: a name, an enabled flag, a match mode `all` or `any`, and a flat
  list of conditions. An event is hidden when an enabled rule matches it.
  Conditions test the title (contains, does not contain, case-insensitive),
  free or busy, timed or all-day, the length in minutes, and whether the
  event repeats. An override counts as repeating. An empty title value
  never matches. A rule with no conditions is invalid, since under `all` it
  would hide every event.
- Hides: the user picks events in the week view and hides one occurrence or
  a whole series. A hide is (UID, key). The key `''` hides a series or a
  single event. Otherwise the key is the occurrence key. Unhide deletes the
  hide.

`internal/filter` evaluates rules over one `ics.Event`, validates them and
computes the fingerprint. It knows no time zones; keys are opaque strings
there. Rules and hides are in `filter_rules` and `event_hides`. Both cascade
when the mapping is deleted.

Event details apply before the filters (see "Event details"). A title rule
sees the title after the user's details fill it in. So a rule can hide a
"Busy" event that the user titled "Lunch".

### Occurrence key

The key of an occurrence is `gcal.OriginalStart` of its original start
(RECURRENCE-ID) in the calendar zone. It is a date for an all-day series and
an RFC 3339 UTC instant for a timed one. It is never the displayed start of
a moved override. A non-recurring event always has the key `''`.

### Filter step

`filterEvents` in `internal/mirror` is the only place that decides what is
hidden. It runs right after the cancelled events are split off. Sync
imports its output and the week view runs it too, so the week view shows
what sync imports.

- A hidden master, by a rule or a series hide, takes all its overrides with
  it.
- A hidden override, by a rule or an occurrence hide, becomes an EXDATE of
  its master, like a cancelled override. The override reset then deletes
  the series and imports it again.
- An occurrence hide with no override in the feed adds an EXDATE to the
  master. It is skipped when the master already excludes that instance,
  so no EXDATE is added twice. Each existing EXDATE is compared the way the
  import renders it (`ics.SeriesKey`): a date on a timed series means the
  series' time of day; a timed value on an all-day series means its date in
  its own zone, or the calendar zone for a floating value.
- An occurrence hide on a master without RRULE is ignored, for example a
  stale hide after a series became a single event. Google rejects an
  EXDATE without RRULE. A key that is neither a date nor RFC 3339 is
  ignored too.
- A user's hide wins over a rule as the reason, so the user can always find
  and remove the hide.
- No enabled rules and no hides return the feed untouched.

The empty-feed guard checks the feed before the filters. A rule that hides
every event therefore still deletes the copies.

### Filter fingerprint

The fingerprint is a sha256 over the match mode and conditions of each
enabled rule, over each hide and over each event detail, in a fixed order.
A detail adds one line with its UID, key, title, description and location,
each quoted. A set with no details gives the same fingerprint as before
details existed, so those mappings do not import again after the upgrade.
No rules, no hides and no details give `''`. Rule names, IDs and
disabled rules are left out: a rename or a toggle of a rule that is
already off changes nothing in Google. It must not cost a full re-import.

A filter write does not clear the feed state. A running sync would write
its old `ETag` and hash back after the clear, and the change would be lost
until the feed changes. The sync instead stores the fingerprint it used. A
write during a sync always differs from it, so the next sync applies the
write, also when the feed answers `304`. Rule and hide writes are plain
statements with no tie to the feed state.

A server can answer `304` to the fetch without validators. Nothing is
filtered then, so the sync keeps the old fingerprint and the next sync
tries again.

The enable checkbox writes only the enabled flag, and a rule save writes
only name, match and conditions. A toggle in one tab and an edit in
another do not undo each other.

Sync validates the stored rules, enabled or not, before the Calendar client
and the fetch. An invalid rule (unknown field or operator, bad value) fails
the sync with an error that names the rule. Nothing is fetched, reset or
deleted.

### Saves and "Sync now"

A rule or hide save applies at once and triggers a sync. When the queue is
full, the page shows "busy, try again"; the fingerprint applies the change
on the next tick anyway. A second hide a few seconds after the first must
not wait for the tick. So a trigger while the triggered sync of the same
mapping runs sets a rerun mark. After the sync, the loop runs it once more
and keeps the row pending meanwhile. The rerun does not use a queue slot:
the loop is the only reader of the queue, so a send from it could
deadlock on a full queue. A delete drops the mark; a rerun after it finds
no mapping and does nothing.

### Week view and preview

The filters page shows one week of the feed. Each occurrence has a status:
`shown`, `manual` (hidden by the user) or `rule` (with the rule name).
Occurrences hidden by a rule cannot be selected. Each of them is a button
that opens the details form instead. Otherwise a user who titles an event
"Lunch" and has a rule "title contains lunch" could no longer edit or
remove that detail. `Week` expands the feed
without the EXDATEs that occurrence hides added, so a hidden occurrence
still shows with "Show hidden events" on and can be unhidden. Each rule
shows how many occurrences of the week it matches, enabled or not, also
when another rule hides them.

`shown` means "not hidden by calsync". An event that the UID guard skips or
Google rejects also shows as `shown`.

The rule builder previews an unsaved rule: "Hides N of M events in the next
7 days". N counts the instances the rule matches, also when other filters
hide them. M counts all instances.

- The week view reads the feed body that sync stored, not the feed URL.
  Sync fetches every feed on each tick anyway, so a live fetch, a token
  refresh and a Google call on each page open would only add wait. The
  store keeps one gzipped body per mapping in `feed_bodies`, with its
  hash, and the calendar time zone in `mappings.calendar_tz`. Only sync
  writes them.
- The page then shows the feed of the last sync: at most one tick old, the
  same as the Google copy. The page shows "Last sync" with the time of the
  last successful sync, also of a `304` or an unchanged feed. "Sync now"
  gets a fresh copy.
- The body is stored before apply. After a failed apply the page can show
  a newer feed than the "Last sync" time; a "Last sync failed" line under
  it shows the error of the failed sync.
- "Last sync" is in the stored calendar zone, also when the week fails to
  load.
- The parsed feed stays in memory, keyed by the stored hash and the stored
  zone. Each page open reads only the mapping row and the body hash. A new
  hash or zone parses the body again. An entry has no TTL: it stays until
  the hash or zone changes, the mapping is deleted or the server restarts.
  So each mapping opened in the filters page keeps its parsed feed in
  memory, about the size of the raw feed. This is accepted for a few
  users. A week read racing a delete can add the entry of the deleted
  mapping again; it is never read and goes at restart.
- No TTL option: a TTL only makes the first open after expiry slow again,
  and the hash already tells when the entry is stale.
- A mapping with no stored body (before its first sync, or a feed the
  empty-feed guard rejected on its first sync) falls back to a live fetch without validators, cached for
  5 minutes. Each insert drops expired live entries.
- The time zone is the stored one. It is empty before the first successful
  sync; then the week view asks Google on each cache miss, not on each
  page.
- The cache has its own mutex. It guards only the map and is never held
  during a store read, a fetch or a parse, so one slow feed does not block
  other pages.
- The week view and the preview never take the sync mutex and never write
  events or the store. So a filters page never waits behind a sync.
- The current week of the week view is the Monday of today in the calendar
  zone; `Week` picks it when the page has no week param. The preview
  takes "today" as the UTC date: the web layer does not know the calendar
  zone. Its window is 7 days from today's UTC midnight.
- The week view and the preview read EXDATEs and RECURRENCE-IDs with
  `ics.SeriesKey`, the function the EXDATE line of an import is rendered
  from.
- Timed events that overlap in a day share its width side by side, so
  each can be selected.
- Hidden events take no space when "Show hidden events" is off. The page
  carries a second layout of the shown events only (slots, all-day lanes
  and hours), and CSS switches to it.
- `Week` and `Preview` fill in the event details on a copy of the cached
  feed before they expand it and match rules, as sync does. The week view
  shows the title after the details and marks each occurrence with a
  series or occurrence detail ("Your details" in the legend).
- The details modal takes the feed event from `DetailedEvent`, which
  reads the same cached feed as `Week`. So the feed values in the form
  match the week view. It runs `withDetails` with the form's detail in
  place of the stored one of its scope, so the Google preview merges as
  sync does.
- The week view does not validate the rules. An invalid condition never
  matches, and a failed page would block the fix of the rule.

## Event details

Corporate feeds are often busy-only: Outlook publishes `SUMMARY:Busy` and
no description or location. A user can attach a title, a location and a
description to a feed event. calsync imports them into the Google copy.

- A detail is keyed like a hide: (UID, key) per mapping, in the
  `event_details` table, cascading on mapping delete. The key `''` is the
  whole series or a single event. Otherwise it is the occurrence key.
- The feed wins where it has real data:
  - title: the user title replaces the feed title only when that is
    generic. Generic titles, trimmed and case-insensitive: empty, `busy`,
    `tentative`, `free`, `out of office`, `working elsewhere`;
  - location: the user location fills only an empty feed location;
  - description: the user description goes below the feed description,
    after a blank line. With no feed description it is the whole text.
- Merge order: the non-empty fields of the occurrence detail replace the
  series fields (`Detail.Over`). The result is applied once to the raw
  feed event (`Detail.Apply`). Applying the series detail first would make
  the feed title non-generic and append the description twice.
- `mirror.withDetails` runs in sync, `Week` and `Preview` before
  `filterEvents` and rule matching. It returns new slices and never writes
  its input, since the week view passes its cached feed.
- An occurrence detail with no override in the feed synthesizes one from
  the first raw master of the UID, the one `filterEvents` keeps:
  - the master alone is expanded over one day around the key, so its
    EXDATEs remove the instance. The instance is the one whose
    `gcal.OriginalStart` equals the key;
  - `RECURRENCE-ID` and start take the original start of the instance, so
    the form of the master's DTSTART (TZID, floating or date) is kept;
  - the end keeps the instance length, also for an RDATE PERIOD; an
    all-day instance keeps its number of days;
  - every other field comes from the master, without RRULE and EXDATE.
- An occurrence detail is ignored on a master without RRULE or RDATE, for
  a key that is neither a date nor RFC 3339, and for a key that is not an
  instance of the series (an EXDATE, or a stale key).
- An `ics.Expand` error (a bad RRULE) skips the detail. `withDetails`
  returns the joined errors with UID and key; sync logs them once with
  the mapping ID, `Week` and `Preview` drop them. One detail must not fail
  the sync; Google rejects such an event anyway (see "Rejected events").
- An occurrence detail does not bring back an occurrence of a series a
  rule hides. `filterEvents` hides a master with all its overrides, and a
  synthesized override is one of them. The week view shows such an
  occurrence as hidden by the rule, with the user's title. Keeping the
  series with only the matching instances as EXDATEs would change
  `filterEvents`; it waits for a user who needs it.
- The save handler rejects a key `FeedEvent` does not resolve: a stale
  week view or a crafted form would otherwise store a detail no view can
  open. A feed that cannot be loaded does not block the save. A detail
  whose instance later leaves the series stays stored and in the
  fingerprint, does nothing and is not shown; deleting the mapping
  removes it.
- The marker ("Your details") means a detail is stored for the
  occurrence, not that it changed a field: the feed may win over every
  field.
- An occurrence hide wins over an occurrence detail: the hidden instance is
  not imported.
- Details are in the filter fingerprint, so a save imports the feed again
  without touching the feed state. `ics.Event` and `ics.Hash` do not
  change.
- Limits, in runes after trimming spaces: title 1024, location 1024,
  description 8192. Title and location are one line. A detail with every
  field empty is invalid; the form deletes the detail instead. The form
  turns CRLF line breaks of the description into LF.
- The limits are calsync's, not Google's: Google's limit on the event
  description is not verified here. The feed description plus the user
  description can be longer than 8192 runes. If Google rejects the merged
  event, sync counts it as rejected (see "Rejected events"); for a master
  this drops the whole series.
- Patching the Google copy after import was rejected. Each re-import
  replaces the copy by `Target.ICalUID`, so a patch would be lost and
  would need its own state.
- Deferred: a per-mapping toggle "my details win over the feed". It would
  be one column and one branch in `Detail.Apply`. It waits for a feed
  that publishes real data the user wants to override.

## Import and export of filters

The filters page exports the rules and event details of a mapping as one
JSON file. Another mapping, for example one of the same feed in another
calendar, imports it. The format lives in `internal/rest/transfer.go`.
It is a UI file, not a domain type.

```json
{
  "version": 1,
  "rules": [{"name": "...", "enabled": true, "match": "all",
             "conditions": [{"field": "title", "op": "contains", "value": "x"}]}],
  "details": [{"uid": "...", "key": "", "summary": "...",
               "location": "...", "description": "..."}]
}
```

- The file holds only rules and details. Rule IDs, the mapping ID,
  creation times, hides, the feed URL, the calendar and the feed state
  stay out.
- Import is all or nothing. Every entry is checked first, as the forms
  check it. One bad entry rejects the file with its index and name
  (`Rule 3 "standup"`, `Detail 2`), and nothing is stored. Rule checks
  that do not depend on the form live in `rest.checkRule`, which the rule
  form and import share.
  `Set.Validate` is not enough: it names rules by ID, which a file lacks.
- Rules are added next to the existing ones, in file order, under new
  IDs, with their `enabled` flag. Each rule gets its own later
  `created_at`, since `Store.Rules` orders by it. A file imported twice
  adds its rules twice.
- A detail overwrites the stored detail with the same UID and key. Other
  stored details stay. Within one file the last detail of a UID and key
  wins.
- Details are normalised like the details form: trimmed, CRLF to LF. An
  empty UID and an empty detail are rejected; the form deletes an empty
  detail, a file cannot.
- A detail whose event is not in the feed is left out, and the filters
  page shows how many (`?skipped=N`). Such an orphan could not be opened
  or deleted in the UI. Stored details are never removed when their event
  leaves the feed, so an export often carries orphans; rejecting them
  would make old exports fail to import, even into their own mapping.
- A file with details needs the feed: when it cannot be loaded, import
  stores nothing and shows the feed error. Unlike the details form, it
  does not skip the check, since that would store orphans in bulk. The
  first failure stops the check, so a feed that is down is fetched once
  per import, not once per detail. A loaded feed is cached, so the
  details after the first do not fetch again.
- `Store.Import` writes the rules and details in one transaction. It runs
  outside `Syncer.mu`, like the rule and detail saves. A successful
  import triggers a sync; the fingerprint change imports the feed again.
- The file is strict: unknown fields at any level, a value of the wrong
  type and text after the JSON object reject it, and `version` must be 1.
  The request body, multipart envelope included, is capped at 1 MiB.
  Every error in the upload or the file renders with status 200, since
  htmx 2 does not swap 4xx.
- The route applies the cap before `requireUser`, since its CSRF fallback
  (`r.PostFormValue`) parses the whole multipart body.

## Empty feed

A broken upstream can return a valid but empty calendar. Without a guard,
calsync would delete every copied event. So zero parsed events while tagged
events exist is an error: "feed is empty, nothing deleted".

A feed emptied on purpose stays in this state. The way out is to delete the
mapping, which purges its events.

An empty feed the guard rejects stores no body. The filters page keeps
showing the previous body, as Google keeps the previous copies. An empty
feed with no tagged copies (for example, rules hide every event) passes the
guard and stores its body, so the page shows the empty feed Google ends up
with.

Two related parse rules keep a bad feed from deleting events:

- A body that does not end with `END:VCALENDAR` is an error. A truncated
  download would otherwise parse as a shorter feed.
- An event without UID or DTSTART, or with an unparsable time, fails the
  whole feed. Skipping it would delete its copy.

## Delete a mapping

Delete removes every event tagged with the mapping, then the mapping row. The
stored feed body, rules, hides and details cascade with the row, and the in-memory
feed of the week view is dropped. If the purge fails, the row stays and
shows the error, so the user can retry.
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
| importing a master again with an EXDATE added or removed, and no override for it, removes or restores that instance | delete the series and import it again, like the override reset |
| a rate-limited call answers 429, or 403 with `errors[].reason` `rateLimitExceeded` or `userRateLimitExceeded` | retry every 403 with a reason ending in `RateLimitExceeded` |

The fake also models Google's event ID rule. Real data confirms this rule,
so it is not an open assumption:

- master: `_` plus the lowercase base32hex of the `iCalUID` bytes, no
  padding
- timed exception: the master ID plus `_` and the original start in UTC,
  as `20060102T150405Z`
- all-day exception: the master ID plus `_` and the original date, as
  `20060102`

Real data also confirmed that `events.import` rejects a client-set `id`
("Invalid resource id value").
