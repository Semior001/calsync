# calsync

calsync copies events from ICS feeds into dedicated native Google calendars.
Some apps, for example inyourface, read only native Google calendars. They
ignore ICS subscriptions added to Google, so each feed needs a real copy.
calsync keeps that copy: a background loop syncs every feed on an interval,
and a small web UI with Google sign-in adds, deletes and syncs the mappings
of feed to calendar.

Setup and deployment: [`docs/setup.md`](docs/setup.md). Sync rules and the
reasons behind them: [`docs/design.md`](docs/design.md). Privacy policy and
terms of service: [`docs/privacy-policy.md`](docs/privacy-policy.md),
[`docs/terms.md`](docs/terms.md).
