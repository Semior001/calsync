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

## What calsync changes in your calendars

- calsync tags each event it imports. It changes and deletes only events
  with its own tag. Events you created yourself stay untouched.
- Use a separate calendar for each feed. calsync deletes its copy of an
  event when the event leaves the feed, so a shared calendar is harder to
  follow.
- An empty feed deletes nothing. When a feed that had events comes back
  empty, calsync shows an error and keeps the events. Delete the feed in
  calsync to remove them.

## Run your own

calsync is a single Go binary with a SQLite database. It ships as the
container image `ghcr.io/semior001/calsync`. You need a Google Cloud
project with an OAuth client, and an HTTPS URL on a domain you own for the
sign-in callback. The host can stay on an intranet.

[`docs/setup.md`](docs/setup.md) describes the Google Cloud setup, the
configuration and a Docker Compose deployment.

## Sync from a device

Some feeds carry event names only when fetched from a corporate device. For
them, calsync has a CLI mode with no server and no database. `calsync
login` signs in once, and cron runs `calsync sync`. It copies the feeds
listed in a YAML file into Google calendars that it finds or creates by
name, then exits. [`docs/setup.md`](docs/setup.md) describes the setup.

## More documentation

- [`docs/setup.md`](docs/setup.md): Google Cloud setup, configuration,
  deployment.
- [`docs/design.md`](docs/design.md): sync rules and the reasons behind
  them.
- [`docs/privacy-policy.md`](docs/privacy-policy.md): what calsync stores
  and how it uses Google data.
- [`docs/terms.md`](docs/terms.md): terms of service.
