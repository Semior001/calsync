# calsync

calsync copies events from ICS feeds into native Google calendars and keeps
the copies up to date.

![calsync feed list](docs/images/feeds.png)

## Why

Many services publish a calendar only as an ICS feed: Outlook, school
timetables, sports clubs, booking systems. Google Calendar can subscribe to
such a feed, but some apps that read your Google calendars ignore these
subscriptions. They see only calendars that hold real Google events.

calsync makes those real events. It reads each feed on a schedule and
imports its events into a Google calendar that you choose. When an event
changes or leaves the feed, calsync updates or deletes its copy.

## How to use it

1. Open calsync and sign in with your Google account. Only accounts that
   the operator allows can sign in.
2. Click "Add feed". Paste the ICS feed URL and pick a calendar. The
   default, "New calendar...", creates a new Google calendar for the feed.
3. Click "Add feed" in the form. calsync imports the feed at once and then
   syncs it on a schedule, every 15 minutes by default.

![adding a feed](docs/images/add-feed.png)

Each row shows the feed host, the target calendar, the time of the last
sync and its status. The last sync shows as relative time, for example
"5 min ago". Hover over it to see the exact time in UTC. The relative time
is as of page load: reload the page to update it. A line with an
arrow between the feed and the calendar shows the sync state: solid green
when synced, moving blue dashes while syncing, broken red with a cross on an
error.

| Status | Meaning |
|---|---|
| `Synced` (green) | The last sync worked. |
| `Syncing...` (blue, with a spinner) | A sync is queued or running. The row updates when it ends. |
| `busy, try again` (grey) | The sync queue is full. Click "Sync now" again later. |
| `N events skipped: UID already in calendar` (red) | The calendar already holds events with the same ID that this feed did not create. calsync leaves them alone and skips the feed's copies. |
| `N events skipped: rejected by Google` (red) | Google refused these events, for example because of a bad time range. The other events still sync. |
| `Google access revoked or expired, sign in again` (red) | Sign in again to restore the sync. |
| any other red text | The last sync failed, for example because the feed returned an error. calsync tries again on the next sync. |

"Sync now" syncs a feed at once. The trash button ("Delete feed") removes
the feed and deletes every event calsync imported for it. A button shows a
spinner and is disabled while its request runs.

### Filters

"Filters" on a feed row opens the filters of the feed. A badge on the
button counts its rules.

- The week view shows the feed one week at a time. Select events, then
  "Hide" hides one occurrence, "Hide whole series" hides every occurrence,
  and "Unhide" brings them back. "Show hidden events" shows or hides the
  hidden ones in the view.
- The week view shows the feed of the last sync. "Last sync" under the
  heading gives its time, with the date when it is not today. "Sync now"
  on the feed row gets a fresh copy. "Last sync failed" shows the error
  when the last sync did not complete.
- "Add rule" opens the rule builder. A rule hides every event that matches
  its conditions: title contains or does not contain a text, shown as free
  or busy, timed or all-day, length at least or at most, repeats or not.
  "all" or "any" sets how the conditions combine. The preview shows what
  the rule hides in the next 7 days.
- The checkbox of a rule turns it on or off.
- Select one event and press "Details" to add your own title, location and
  description. "This occurrence" or "Whole series" sets where they apply.
  The feed wins where it has real data: your title replaces only a generic
  title such as "Busy", your location fills only an empty one, and your
  description goes below the feed's. Clear every field and save to remove
  the details. An event hidden by a rule is a button that opens its
  details. The week view marks events with your details. Title rules match
  the title after your details fill it in. A rule that hides a whole
  series also hides an occurrence you titled.
- "Export rules and details" downloads the rules and details of the feed
  as a JSON file. "Import" adds the rules of such a file to the feed and
  replaces its details of the same events. Hides are not in the file. A
  file with one bad entry stores nothing and shows why. Details for
  events not in this feed are left out, and the page says how many.

A save or import applies at once and starts a sync. "busy, try again" means the sync
queue was full: the change applies on the next scheduled sync.

## What calsync changes in your calendars

- calsync tags each event it imports. It changes and deletes only events
  with its own tag. Events you created yourself stay untouched.
- Use a separate calendar for each feed. calsync deletes its copy of an
  event when the event leaves the feed, so a shared calendar is harder to
  follow.
- An empty feed deletes nothing. When a feed that had events comes back
  empty, calsync shows an error and keeps the events. Delete the feed in
  calsync to remove them.
- Hiding an event deletes its copy on the next sync. Unhiding it imports
  it again.
- A change to the rules, hides or event details of a feed imports the
  whole feed again once. This brings back copies you deleted by hand in
  Google.
- Event details change only the Google copy, never the feed. An
  occurrence detail turns that occurrence into a separate exception in
  Google.
- An invalid rule stops the sync of its feed. The row then shows an error
  with the ID of the rule.

## Run your own

calsync is a single Go binary with a SQLite database. It ships as the
container image `ghcr.io/semior001/calsync`. You need a Google Cloud
project with an OAuth client, and an HTTPS URL on a domain you own for the
sign-in callback. The host can stay on an intranet.

[`docs/setup.md`](docs/setup.md) describes the Google Cloud setup, the
configuration and a Docker Compose deployment.

## More documentation

- [`docs/setup.md`](docs/setup.md): Google Cloud setup, configuration,
  deployment.
- [`docs/design.md`](docs/design.md): sync rules and the reasons behind
  them.
- [`docs/privacy-policy.md`](docs/privacy-policy.md): what calsync stores
  and how it uses Google data.
- [`docs/terms.md`](docs/terms.md): terms of service.
