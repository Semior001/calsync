# Contributing

Bug reports, ideas and pull requests are welcome. For a large change, open
an issue first so we can agree on the approach.

## Before you open a pull request

- Read [`docs/design.md`](docs/design.md). It explains the sync rules and
  why they exist. A change to sync, filters or event identity must keep
  them, or update the document with the reason.
- `task test` runs `go test -race ./...`. `task lint` runs `golangci-lint`.
  Both must pass. CI runs the same checks.
- Every new behaviour and every fixed bug comes with a test. Calendar API
  tests use the in-memory fake in `internal/gcal/gcaltest`.
- Keep [`docs/setup.md`](docs/setup.md) and `docs/design.md` in sync when
  behaviour, options or deployment change.
- [`CLAUDE.md`](CLAUDE.md) lists the code layout and the rules the code
  follows. It is written for coding agents, but it is the shortest guide
  for people too.

## Commits

One logical change per commit. Prefix the subject with its kind: `feat:`,
`fix:`, `refactor:`, `docs:`, `test:` or `chore:`.

## Feed URLs are secrets

An ICS feed URL often contains a private token. Never put a real one in an
issue, a test fixture, a log line or an error message.

## Security issues

Do not open a public issue. See [`SECURITY.md`](SECURITY.md).
