package mirror

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"google.golang.org/api/calendar/v3"

	"github.com/Semior001/calsync/internal/gcal"
	"github.com/Semior001/calsync/internal/gcal/gcaltest"
	"github.com/Semior001/calsync/internal/ics"
	"github.com/Semior001/calsync/internal/redact"
)

const (
	primaryID   = "user@example.com"
	primaryZone = "America/New_York"
)

// onceEnv is the test env with a primary calendar and a Once sharing the
// syncer's OAuth, fetcher and fake API.
type onceEnv struct {
	*env
	once *Once
}

func newOnceEnv(t *testing.T) *onceEnv {
	t.Helper()
	e := newEnv(t)
	e.cal.AddCalendar(calendar.CalendarListEntry{Id: primaryID, Summary: email, Primary: true,
		AccessRole: "owner", TimeZone: primaryZone})
	return &onceEnv{env: e, once: &Once{OAuth: e.syncer.OAuth, Fetcher: e.syncer.Fetcher,
		CalendarOpts: e.syncer.CalendarOpts}}
}

// feedAt is a CLI feed served by the env's feed server; a path other than
// feedPath gives a missing feed.
func (e *onceEnv) feedAt(id, name, path string) Feed {
	return Feed{ID: id, URL: redact.Secret(e.feed.URL + path), Calendar: name}
}

func (e *onceEnv) run(t *testing.T, feeds ...Feed) error {
	t.Helper()
	return e.once.Run(t.Context(), refreshToken, feeds)
}

// calendars returns the calendars named name in the fake.
func (e *onceEnv) calendars(t *testing.T, name string) []gcal.Calendar {
	t.Helper()
	gc, err := gcal.NewClient(t.Context(), http.DefaultClient, e.cal.Options()...)
	require.NoError(t, err)
	cals, err := gc.Calendars(t.Context(), true)
	require.NoError(t, err)
	return lo.Filter(cals, func(c gcal.Calendar, _ int) bool { return c.Name == name })
}

// captureLogs sends the default logger to the returned buffer until the
// test ends.
func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &logs
}

func (e *onceEnv) calendarCalls(method string) int {
	return lo.CountBy(e.cal.Calls(), func(c string) bool { return c == method+" /calendar/v3/calendars" })
}

func TestOnce_Run(t *testing.T) {
	t.Run("first run creates the calendar in the primary zone, then reuses it", func(t *testing.T) {
		e := newOnceEnv(t)
		e.feed.set(vcal(single("a@test"), single("b@test")), `"v1"`)
		f := e.feedAt("laptop", "Work", feedPath)

		require.NoError(t, e.run(t, f))
		cals := e.calendars(t, "Work")
		require.Len(t, cals, 1)
		assert.Equal(t, primaryZone, cals[0].TimeZone)
		assert.Equal(t, "owner", cals[0].AccessRole)
		events := e.cal.Events(cals[0].ID)
		require.Len(t, events, 2)
		for _, ev := range events {
			assert.Equal(t, "cli-laptop", tagOf(ev))
		}
		assert.Equal(t, 0, e.feed.notModifiedCount(), "no validators sent")

		require.NoError(t, e.run(t, f))
		assert.Len(t, e.calendars(t, "Work"), 1)
		assert.Equal(t, 1, e.calendarCalls(http.MethodPost), "calendar created once")
		assert.Equal(t, events, e.cal.Events(cals[0].ID))
		assert.Equal(t, 0, e.feed.notModifiedCount(), "no validators sent")

		e.feed.set(vcal(single("a@test")), `"v2"`)
		require.NoError(t, e.run(t, f))
		assert.Equal(t, []string{"a@test"},
			lo.Map(e.cal.Events(cals[0].ID), func(ev calendar.Event, _ int) string { return ev.ICalUID }))
	})

	t.Run("name of the primary calendar creates a new calendar", func(t *testing.T) {
		e := newOnceEnv(t)
		e.feed.set(vcal(single("a@test")), "")

		require.NoError(t, e.run(t, e.feedAt("laptop", email, feedPath)))
		assert.Empty(t, e.cal.Events(primaryID))
		cals := e.calendars(t, email)
		require.Len(t, cals, 2)
		created, ok := lo.Find(cals, func(c gcal.Calendar) bool { return !c.Primary })
		require.True(t, ok)
		assert.Len(t, e.cal.Events(created.ID), 1)
	})

	t.Run("shared writer calendar is not used", func(t *testing.T) {
		e := newOnceEnv(t)
		e.cal.AddCalendar(calendar.CalendarListEntry{Id: "shared", Summary: "Team", AccessRole: "writer", TimeZone: "UTC"})
		e.feed.set(vcal(single("a@test")), "")

		require.NoError(t, e.run(t, e.feedAt("laptop", "Team", feedPath)))
		assert.Empty(t, e.cal.Events("shared"))
		assert.Len(t, e.calendars(t, "Team"), 2)
	})

	t.Run("hidden owned calendar is reused", func(t *testing.T) {
		e := newOnceEnv(t)
		e.cal.AddCalendar(calendar.CalendarListEntry{Id: "hidden", Summary: "Work", AccessRole: "owner", TimeZone: "UTC", Hidden: true})
		e.feed.set(vcal(single("a@test")), "")

		require.NoError(t, e.run(t, e.feedAt("laptop", "Work", feedPath)))
		assert.Len(t, e.cal.Events("hidden"), 1)
		assert.Equal(t, 0, e.calendarCalls(http.MethodPost), "no second calendar")
	})

	t.Run("calendar list error fails that feed only", func(t *testing.T) {
		e := newOnceEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.cal.Inject(http.MethodGet, "/calendar/v3/users/me/calendarList", gcaltest.Failure{Status: http.StatusInternalServerError, Times: 1})

		err := e.run(t, e.feedAt("first", "Feed", feedPath), e.feedAt("second", "Feed", feedPath))
		require.ErrorContains(t, err, `feed first: resolve calendar "Feed": calendar list: `)
		assert.NotContains(t, err.Error(), "feed second")
		assert.Len(t, e.events(), 1)
	})

	t.Run("create calendar error fails that feed only", func(t *testing.T) {
		e := newOnceEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.cal.Inject(http.MethodPost, "/calendar/v3/calendars", gcaltest.Failure{Status: http.StatusForbidden, Times: 1})

		err := e.run(t, e.feedAt("new", "New", feedPath), e.feedAt("ok", "Feed", feedPath))
		require.ErrorContains(t, err, `feed new: resolve calendar "New": create calendar: `)
		assert.NotContains(t, err.Error(), "feed ok")
		assert.Empty(t, e.calendars(t, "New"))
		assert.Len(t, e.events(), 1)
	})

	t.Run("import error fails that feed only", func(t *testing.T) {
		e := newOnceEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.cal.Inject(http.MethodPost, "/calendar/v3/calendars/"+calID+"/events/import",
			gcaltest.Failure{Status: http.StatusInternalServerError, Times: 1})

		err := e.run(t, e.feedAt("first", "Feed", feedPath), e.feedAt("second", "Feed", feedPath))
		require.ErrorContains(t, err, "feed first: apply events: ")
		assert.NotContains(t, err.Error(), "feed second")
		assert.Equal(t, []string{"cli-second"}, lo.Map(e.events(), func(ev calendar.Event, _ int) string { return tagOf(ev) }))
	})

	t.Run("event rejected by google is skipped with a warning", func(t *testing.T) {
		logs := captureLogs(t)
		e := newOnceEnv(t)
		e.feed.set(vcal(single("bad@test"), single("a@test")), "")
		e.cal.Inject(http.MethodPost, "/calendar/v3/calendars/"+calID+"/events/import",
			gcaltest.Failure{Status: http.StatusBadRequest, Reason: "timeRangeEmpty", Body: `"iCalUID":"bad@test"`})

		require.NoError(t, e.run(t, e.feedAt("laptop", "Feed", feedPath)))
		assert.Equal(t, []string{"a@test"}, lo.Map(e.events(), func(ev calendar.Event, _ int) string { return ev.ICalUID }))
		assert.Contains(t, logs.String(), `level=WARN msg="feed synced with skipped events" feed=laptop`)
		assert.Contains(t, logs.String(), `note="1 events skipped: rejected by Google"`)
	})

	t.Run("duplicate owned names fail that feed only", func(t *testing.T) {
		e := newOnceEnv(t)
		e.cal.AddCalendar(calendar.CalendarListEntry{Id: "dup-1", Summary: "Dup", AccessRole: "owner", TimeZone: "UTC"})
		e.cal.AddCalendar(calendar.CalendarListEntry{Id: "dup-2", Summary: "Dup", AccessRole: "owner", TimeZone: "UTC"})
		e.feed.set(vcal(single("a@test")), "")

		err := e.run(t, e.feedAt("dup", "Dup", feedPath), e.feedAt("ok", "Feed", feedPath))
		require.ErrorIs(t, err, errAmbiguousCalendar)
		require.ErrorContains(t, err, "feed dup: ")
		assert.NotContains(t, err.Error(), "feed ok")
		assert.Empty(t, e.cal.Events("dup-1"))
		assert.Empty(t, e.cal.Events("dup-2"))
		assert.Len(t, e.events(), 1)
	})

	t.Run("events of a serve mapping and untagged events are kept", func(t *testing.T) {
		e := newOnceEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		require.NoError(t, e.syncer.SyncMapping(t.Context(), e.m.ID))
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "manual@test"})

		e.feed.set(vcal(single("b@test")), "")
		require.NoError(t, e.run(t, e.feedAt("laptop", "Feed", feedPath)))

		tags := lo.SliceToMap(e.events(), func(ev calendar.Event) (string, string) { return ev.ICalUID, tagOf(ev) })
		assert.Equal(t, map[string]string{"a@test": e.m.ID, "manual@test": "", "b@test": "cli-laptop"}, tags)
	})

	t.Run("failing feed does not stop the next", func(t *testing.T) {
		e := newOnceEnv(t)
		e.feed.set(vcal(single("a@test")), "")

		err := e.run(t, e.feedAt("broken", "Broken", "/missing.ics"), e.feedAt("ok", "Feed", feedPath))
		require.ErrorContains(t, err, "feed broken: fetch feed: ")
		assert.NotContains(t, err.Error(), e.feed.URL)
		assert.NotContains(t, err.Error(), "missing.ics")
		assert.Len(t, e.events(), 1)
	})

	t.Run("revoked token stops the loop", func(t *testing.T) {
		e := newOnceEnv(t)
		e.token.set(http.StatusBadRequest, `{"error":"invalid_grant"}`)

		err := e.run(t, e.feedAt("one", "Feed", feedPath), e.feedAt("two", "Feed", feedPath))
		require.ErrorIs(t, err, ErrAccessRevoked)
		assert.Equal(t, "feed one: calendar client: "+ErrAccessRevoked.Error(), err.Error())
		assert.Empty(t, e.cal.Calls())
	})

	t.Run("cancelled parent ctx stops before the next feed", func(t *testing.T) {
		e := newOnceEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Transport: &importCancelTransport{cancel: cancel}})

		err := e.once.Run(ctx, refreshToken, []Feed{e.feedAt("one", "Feed", feedPath), e.feedAt("two", "Second", feedPath)})
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, e.calendars(t, "Second"))
		assert.NotContains(t, err.Error(), "feed two")
	})

	t.Run("feed cancelled midway is reported once", func(t *testing.T) {
		e := newOnceEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx = context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Transport: &importCancelTransport{cancel: cancel, before: true}})

		err := e.once.Run(ctx, refreshToken, []Feed{e.feedAt("one", "Feed", feedPath), e.feedAt("two", "Second", feedPath)})
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, "feed one: ")
		assert.Equal(t, 1, strings.Count(err.Error(), context.Canceled.Error()), err.Error())
		assert.NotContains(t, err.Error(), "feed two")
	})

	t.Run("empty feed does not wipe events", func(t *testing.T) {
		e := newOnceEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		f := e.feedAt("laptop", "Feed", feedPath)
		require.NoError(t, e.run(t, f))

		e.feed.set(vcal(), "")
		err := e.run(t, f)
		require.ErrorIs(t, err, errEmptyFeed)
		assert.Len(t, e.events(), 1)
	})

	t.Run("unparseable feed fails and deletes nothing", func(t *testing.T) {
		e := newOnceEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		f := e.feedAt("laptop", "Feed", feedPath)
		require.NoError(t, e.run(t, f))

		e.feed.set("not a calendar", "")
		err := e.run(t, f)
		require.ErrorContains(t, err, "feed laptop: parse feed: ")
		assert.Len(t, e.events(), 1)
	})

	t.Run("errors and logs contain no feed url or token", func(t *testing.T) {
		logs := captureLogs(t)

		for name, setup := range map[string]func(e *onceEnv){
			"feed unreachable":  func(e *onceEnv) { e.feed.Close() },
			"feed status":       func(e *onceEnv) { e.feed.fail(http.StatusNotFound) },
			"token server down": func(e *onceEnv) { e.token.set(http.StatusInternalServerError, `{"error":"internal"}`) },
			"revoked token":     func(e *onceEnv) { e.token.set(http.StatusBadRequest, `{"error":"invalid_grant"}`) },
		} {
			t.Run(name, func(t *testing.T) {
				e := newOnceEnv(t)
				setup(e)
				err := e.run(t, e.feedAt("laptop", "Feed", feedPath))
				require.Error(t, err)
				assert.NotContains(t, err.Error(), "private-feed-token")
				assert.NotContains(t, err.Error(), refreshToken)
				assert.NotContains(t, err.Error(), "client-secret")
			})
		}

		t.Run("success and skipped note", func(t *testing.T) {
			e := newOnceEnv(t)
			e.feed.set(vcal(single("a@test"), single("b@test")), "")
			require.NoError(t, e.run(t, e.feedAt("laptop", "Feed", feedPath)))
			// a renamed feed ID skips every UID and logs the note at Warn
			require.NoError(t, e.run(t, e.feedAt("renamed", "Feed", feedPath)))
		})

		require.Contains(t, logs.String(), "feed synced", "results are logged")
		require.Contains(t, logs.String(), `level=WARN msg="feed synced with skipped events" feed=renamed`,
			"skipped note logged at Warn")
		assert.NotContains(t, logs.String(), "private-feed-token")
		assert.NotContains(t, logs.String(), refreshToken)
		assert.NotContains(t, logs.String(), "client-secret")
	})

	t.Run("no primary calendar fails the creation", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		o := &Once{OAuth: e.syncer.OAuth, Fetcher: e.syncer.Fetcher, CalendarOpts: e.syncer.CalendarOpts}

		err := o.Run(t.Context(), refreshToken, []Feed{{ID: "x", URL: redact.Secret(e.feed.URL + feedPath), Calendar: "New"}})
		require.ErrorIs(t, err, errNoPrimary)
	})
}

// importCancelTransport calls cancel once an event import is answered, or
// before it is sent when before is set.
type importCancelTransport struct {
	cancel context.CancelFunc
	before bool
}

func (c *importCancelTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	isImport := strings.HasSuffix(r.URL.Path, "/events/import")
	if isImport && c.before {
		c.cancel()
	}
	resp, err := http.DefaultTransport.RoundTrip(r)
	if isImport && !c.before {
		c.cancel()
	}
	return resp, err
}

func TestOnce_Timeout(t *testing.T) {
	e := newOnceEnv(t)
	e.feed.set(vcal(single("a@test")), "")
	tr := &deadlineTransport{}
	e.once.Fetcher = &ics.Fetcher{Client: &http.Client{Transport: tr}, MaxSize: 1 << 20}
	ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: tr})

	start := time.Now()
	require.NoError(t, e.once.Run(ctx, refreshToken, []Feed{e.feedAt("laptop", "Feed", feedPath), e.feedAt("new", "New", feedPath)}))
	assert.Equal(t, 1, e.calendarCalls(http.MethodPost), "calendar created")

	tr.mu.Lock()
	defer tr.mu.Unlock()
	// each feed gets its own client, so each asks for a token
	require.Len(t, tr.deadlines, 6+7, "per feed: token, calendar list, (insert,) feed, tagged, uid check, import")
	for _, dl := range tr.deadlines {
		require.False(t, dl.IsZero(), "request without deadline")
		assert.WithinDuration(t, start.Add(syncTimeout), dl, time.Minute)
	}
}
