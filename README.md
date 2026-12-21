<div align="center">

<img src="docs/images/logo.svg" alt="" width="96">

# calsync

**Turn any ICS feed into real Google Calendar events, and keep them in sync.**

[![ci](https://github.com/Semior001/calsync/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/Semior001/calsync/actions/workflows/ci.yml)

[Features](#features) · [How to use it](#how-to-use-it) · [Run your own](#run-your-own) · [Documentation](#more-documentation)

<img src="docs/images/feeds.png" alt="The calsync feed list: four feeds, each copied into its own Google calendar" width="800">

</div>

## Why

Many services publish a calendar only as an ICS feed: Outlook, school
timetables, sports clubs, booking systems. Google Calendar can subscribe to
such a feed, but some apps that read your Google calendars ignore these
subscriptions. They see only calendars that hold real Google events.

calsync makes those real events. It reads each feed on a schedule and
imports its events into a Google calendar that you choose. When an event
changes or leaves the feed, calsync updates or deletes its copy.

## Features

- **Native events.** Copies are ordinary Google events, so every app that
  reads your calendar sees them.
- **Automatic sync.** Feeds sync every 15 minutes by default, or at once
  with "Sync now".
- **Week view.** See what a feed holds and hide one event or a whole series.
- **Rules.** Hide events by title, length, free or busy, all-day or
  repeating, with a live preview.
- **Your own details.** Give a bare "Busy" block a title, a location and a
  description.
- **Safe for your calendar.** calsync changes and deletes only the events it
  imported.
- **Small to host.** One Go binary, one SQLite file, one container.

## How to use it

### Add a feed

1. Open calsync and sign in with your Google account. Only accounts that
   the operator allows can sign in.
2. Click "Add feed". Paste the ICS feed URL and pick a calendar. The
   default, "New calendar...", creates a new Google calendar for the feed.
3. Click "Add feed" in the form. calsync imports the feed at once and then
   syncs it on a schedule.

<img src="docs/images/add-feed.png" alt="The form that adds a feed" width="720">

"Sync now" syncs a feed at once. The trash button ("Delete feed") removes
the feed and deletes every event calsync imported for it.

<details>
<summary><b>What the row and its status mean</b></summary>

Each row shows the feed host, the target calendar, the time of the last
sync and its status. The arrow between the feed and the calendar shows the
sync state: solid green when synced, moving blue dashes while syncing,
broken red with a cross on an error.

The last sync shows as relative time as of page load, for example
"5 min ago". Hover over it to see the exact time in UTC.

An error shows as the word "Error" with an info icon. Hover over the icon
to read the full text.

| Status | Meaning |
|---|---|
| `Synced` (green) | The last sync worked. |
| `Syncing...` (blue, with a spinner) | A sync is queued or running. The row updates when it ends. |
| `busy, try again` (grey) | The sync queue is full. Click "Sync now" again later. |
| `N events skipped: UID already in calendar` (red) | The calendar already holds events with the same ID that this feed did not create. calsync leaves them alone and skips the feed's copies. |
| `N events skipped: rejected by Google` (red) | Google refused these events, for example because of a bad time range. The other events still sync. |
| `Error`: `Google access revoked or expired, sign in again` | Sign in again to restore the sync. |
| `Error` with any other text | The last sync failed, for example because the feed returned an error. calsync tries again on the next sync. |

</details>

### Choose what gets copied

"Filters" on a feed row opens the feed one week at a time. A badge on the
button counts the rules of the feed. Select events, then:

- "Hide" hides one occurrence, "Hide whole series" hides every occurrence.
- "Unhide" brings them back.

<img src="docs/images/week.png" alt="The week view with copied events, events hidden by hand and events hidden by a rule" width="720">

The week view shows the feed of the last sync. "Sync now" on the feed row
gets a fresh copy. "Last sync failed" shows the error when the last sync did
not complete.

### Hide events with rules

"Add rule" opens the rule builder. A rule hides every event that matches its
conditions, and the preview shows what it hides in the next 7 days. The
checkbox of a rule turns it on or off.

<img src="docs/images/rule.png" alt="The rule builder with a preview of the events the rule hides" width="720">

Conditions test whether the title contains a text or not, free or busy,
timed or all-day, the length, and whether the event repeats. "all" or "any"
sets how they combine.

### Add your own details

Some feeds, such as many work calendars, publish only "Busy". Select one
event and press "Details" to add your own title, location and description,
for this occurrence or the whole series.

<img src="docs/images/details.png" alt="The event details dialog, showing the event in the feed and in Google" width="720">

<details>
<summary><b>How details combine with the feed and the rules</b></summary>

- The feed wins where it has real data. Your title replaces only a generic
  title such as "Busy". Your location fills only an empty one. Your
  description goes below the feed's.
- Clear every field and save to remove the details.
- An event hidden by a rule is a button that opens its details.
- Title rules match the title after your details fill it in. A rule that
  hides a whole series also hides an occurrence you titled.

</details>

### Move filters between feeds

"Export rules and details" downloads the rules and details of a feed as a
JSON file. "Import" adds the rules of such a file to a feed and replaces its
details of the same events.

- Hides are not in the file.
- A file with one bad entry stores nothing and shows why.
- Details for events not in this feed are left out, and the page says how
  many.

A save or import applies at once and starts a sync. "busy, try again" means
the sync queue was full: the change applies on the next scheduled sync.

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

You need Docker, a Google Cloud project with an OAuth client, and an HTTPS
URL on a domain you own for the sign-in callback. The host can stay on an
intranet.

1. Create the OAuth client as [`docs/setup.md`](docs/setup.md#google-cloud-project)
   describes.
2. Put [`docker-compose.yml`](docker-compose.yml) on the host, with a `.env`
   next to it:

   ```sh
   GOOGLE_CLIENT_ID=<client-id>.apps.googleusercontent.com
   GOOGLE_CLIENT_SECRET=<client-secret>
   URL=https://calsync.example.com
   SESSION_SECRET=<output of: openssl rand -hex 32>
   ALLOWED_EMAILS=you@example.com
   ```

3. Start it, then point your TLS reverse proxy at `127.0.0.1:8080`:

   ```sh
   docker compose up -d
   ```

[`docs/setup.md`](docs/setup.md) lists every option and covers backups,
upgrades and local runs.

## More documentation

- [`docs/setup.md`](docs/setup.md): Google Cloud setup, configuration,
  deployment.
- [`docs/design.md`](docs/design.md): sync rules and the reasons behind
  them.
- [`docs/privacy-policy.md`](docs/privacy-policy.md): what calsync stores
  and how it uses Google data.
- [`docs/terms.md`](docs/terms.md): terms of service.

## License

[MIT](LICENSE)
