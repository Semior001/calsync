package mirror

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"golang.org/x/time/rate"
	"google.golang.org/api/calendar/v3"

	"github.com/Semior001/calsync/internal/filter"
	"github.com/Semior001/calsync/internal/gcal"
	"github.com/Semior001/calsync/internal/gcal/gcaltest"
	"github.com/Semior001/calsync/internal/ics"
	"github.com/Semior001/calsync/internal/redact"
	"github.com/Semior001/calsync/internal/store"
)

const (
	calID        = "feed-cal"
	email        = "user@example.com"
	refreshToken = "refresh-secret-token"
	feedPath     = "/feeds/private-feed-token.ics"
)

// feedServer serves an ICS body, answering 304 when the ETag matches.
type feedServer struct {
	*httptest.Server

	mu           sync.Mutex
	body         string
	etag         string
	lastModified string
	status       int // overrides the response status when set
	notModified  int // 304 answers sent so far
	requests     int // requests answered so far

	// when set, a request signals entered and waits for release
	entered, release chan struct{}
}

// hold makes the next requests block until the returned func is called.
func (f *feedServer) hold() (entered <-chan struct{}, release func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// the release func closes its own channel, so a later hold does not
	// redirect it
	rel := make(chan struct{})
	f.entered, f.release = make(chan struct{}, 1), rel
	return f.entered, sync.OnceFunc(func() { close(rel) })
}

func (f *feedServer) set(body, etag string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.body, f.etag, f.status = body, etag, 0
}

// setLastModified serves body with a Last-Modified date and no ETag.
func (f *feedServer) setLastModified(body, lastModified string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.body, f.etag, f.lastModified, f.status = body, "", lastModified, 0
}

func (f *feedServer) requestCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.requests
}

func (f *feedServer) notModifiedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.notModified
}

func (f *feedServer) fail(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = status
}

// tokenServer is a fake Google token endpoint.
type tokenServer struct {
	*httptest.Server

	mu     sync.Mutex
	status int
	body   string
}

func (s *tokenServer) set(status int, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.body = status, body
}

type env struct {
	store  *store.Store
	cal    *gcaltest.Server
	feed   *feedServer
	token  *tokenServer
	syncer *Syncer
	m      store.Mapping
	dbPath string
}

func newEnv(t *testing.T) *env {
	t.Helper()

	feed := &feedServer{}
	feed.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		feed.mu.Lock()
		entered, release := feed.entered, feed.release
		feed.mu.Unlock()
		if entered != nil {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}

		feed.mu.Lock()
		defer feed.mu.Unlock()
		feed.requests++
		if r.URL.Path != feedPath {
			http.NotFound(w, r)
			return
		}
		if feed.status != 0 {
			w.WriteHeader(feed.status)
			return
		}
		if feed.etag != "" {
			if r.Header.Get("If-None-Match") == feed.etag {
				feed.notModified++
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", feed.etag)
		}
		if feed.lastModified != "" {
			if r.Header.Get("If-Modified-Since") == feed.lastModified {
				feed.notModified++
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("Last-Modified", feed.lastModified)
		}
		_, _ = fmt.Fprint(w, feed.body)
	}))
	t.Cleanup(feed.Close)

	tok := &tokenServer{status: http.StatusOK}
	tok.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok.mu.Lock()
		defer tok.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(tok.status)
		if tok.body != "" {
			_, _ = fmt.Fprint(w, tok.body)
			return
		}
		// the access token names the refresh token, so calendar calls show
		// whose credentials they use
		_, _ = fmt.Fprintf(w, `{"access_token":"access-%s","token_type":"Bearer","expires_in":3600}`,
			r.PostFormValue("refresh_token"))
	}))
	t.Cleanup(tok.Close)

	cal := gcaltest.NewServer(t, 0)
	cal.AddCalendar(calendar.CalendarListEntry{Id: calID, Summary: "Feed", AccessRole: "owner", TimeZone: "Europe/Berlin"})

	dbPath := filepath.Join(t.TempDir(), "calsync.db")
	st, err := store.Open(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(t, st.UpsertUser(t.Context(), email, refreshToken))
	m, err := st.CreateMapping(t.Context(), store.Mapping{
		UserEmail: email, ICSURL: redact.Secret(feed.URL + feedPath), CalendarID: calID, CalendarName: "Feed",
	})
	require.NoError(t, err)

	s := NewSyncer(Config{
		Store: st,
		OAuth: &oauth2.Config{
			ClientID: "client", ClientSecret: "client-secret",
			Endpoint: oauth2.Endpoint{TokenURL: tok.URL, AuthStyle: oauth2.AuthStyleInParams},
		},
		Fetcher:      &ics.Fetcher{Client: feed.Client(), MaxSize: 1 << 20},
		CalendarOpts: cal.Options(),
		Limiter:      rate.NewLimiter(rate.Inf, 1),
		Allowed:      []string{email},
	})
	return &env{store: st, cal: cal, feed: feed, token: tok, syncer: s, m: m, dbPath: dbPath}
}

// sync syncs the mapping and returns its stored state.
func (e *env) sync(t *testing.T) store.Mapping {
	t.Helper()
	require.NoError(t, e.syncer.SyncMapping(t.Context(), e.m.ID))
	m, err := e.store.Mapping(t.Context(), e.m.ID)
	require.NoError(t, err)
	return m
}

// eventCalls counts the requests to the events endpoints so far.
func (e *env) eventCalls() int {
	n := 0
	for _, c := range e.cal.Calls() {
		if strings.Contains(c, "/events") {
			n++
		}
	}
	return n
}

func (e *env) events() []calendar.Event { return e.cal.Events(calID) }

func (e *env) byUID(uid string) []calendar.Event {
	var res []calendar.Event
	for _, ev := range e.events() {
		if ev.ICalUID == uid {
			res = append(res, ev)
		}
	}
	return res
}

// icalUID returns the iCalUID of the mapping's copy of feed UID uid.
func (e *env) icalUID(uid string) string {
	return gcal.Target{MappingID: e.m.ID}.ICalUID(uid)
}

// copies returns the events calsync imported for feed UID uid.
func (e *env) copies(uid string) []calendar.Event {
	return e.byUID(e.icalUID(uid))
}

// importBody matches the import request body of the copy of feed UID uid.
func (e *env) importBody(uid string) string {
	return `"iCalUID":"` + e.icalUID(uid) + `"`
}

func vcal(events ...string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//calsync//test//EN\r\n" + strings.Join(events, "") + "END:VCALENDAR\r\n"
}

func vevent(lines ...string) string {
	return "BEGIN:VEVENT\r\nDTSTAMP:20261201T000000Z\r\n" + strings.Join(lines, "\r\n") + "\r\nEND:VEVENT\r\n"
}

func single(uid string) string {
	return vevent("UID:"+uid, "DTSTART:20261216T090000Z", "DTEND:20261216T100000Z", "SUMMARY:"+uid)
}

var (
	series = vevent("UID:series@test", "DTSTART;TZID=Europe/Berlin:20261207T100000",
		"DTEND;TZID=Europe/Berlin:20261207T110000", "RRULE:FREQ=WEEKLY;COUNT=4", "SUMMARY:Series")
	seriesOverride = vevent("UID:series@test", "RECURRENCE-ID;TZID=Europe/Berlin:20261214T100000",
		"DTSTART;TZID=Europe/Berlin:20261214T120000", "DTEND;TZID=Europe/Berlin:20261214T130000", "SUMMARY:Moved")
)

// tagFor returns the extended properties calsync puts on the copies of
// mapping id.
func tagFor(id string) *calendar.EventExtendedProperties {
	return &calendar.EventExtendedProperties{Private: map[string]string{"calsync-mapping": id}}
}

func tagOf(ev calendar.Event) string {
	if ev.ExtendedProperties == nil {
		return ""
	}
	return ev.ExtendedProperties.Private["calsync-mapping"]
}

func TestSyncer_SyncMapping(t *testing.T) {
	t.Run("first sync imports all", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), series, seriesOverride), `"v1"`)

		m := e.sync(t)
		assert.Empty(t, m.LastError)
		assert.Equal(t, `"v1"`, m.ETag)
		assert.NotEmpty(t, m.ContentHash)
		assert.WithinDuration(t, time.Now(), m.LastSync, time.Minute)

		events := e.events()
		require.Len(t, events, 3)
		for _, ev := range events {
			assert.Equal(t, e.m.ID, tagOf(ev), ev.ICalUID)
		}
		assert.Equal(t, e.icalUID("a@test"), events[0].ICalUID)
		assert.Equal(t, []string{"RRULE:FREQ=WEEKLY;COUNT=4"}, events[1].Recurrence)
		assert.Equal(t, "Moved", events[2].Summary)
		assert.Equal(t, &calendar.EventDateTime{DateTime: "2026-12-14T09:00:00Z", TimeZone: "Europe/Berlin"}, events[2].OriginalStartTime)
		assert.Equal(t, events[1].Id, events[2].RecurringEventId)
	})

	t.Run("304 skips", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), `"v1"`)
		first := e.sync(t)
		calls := e.eventCalls()

		m := e.sync(t)
		assert.Equal(t, 1, e.feed.notModifiedCount(), "etag sent, feed answered 304")
		assert.Equal(t, calls, e.eventCalls(), "no event calls on 304")
		assert.Empty(t, m.LastError)
		assert.Equal(t, `"v1"`, m.ETag)
		assert.Equal(t, first.ContentHash, m.ContentHash)
		assert.False(t, m.LastSync.Before(first.LastSync))
	})

	t.Run("last-modified stored and sent", func(t *testing.T) {
		e := newEnv(t)
		const lm = "Tue, 15 Dec 2026 10:00:00 GMT"
		e.feed.setLastModified(vcal(single("a@test")), lm)
		first := e.sync(t)
		assert.Equal(t, lm, first.LastModified)
		assert.Empty(t, first.ETag)
		calls := e.eventCalls()

		m := e.sync(t)
		assert.Equal(t, 1, e.feed.notModifiedCount(), "If-Modified-Since sent, feed answered 304")
		assert.Equal(t, calls, e.eventCalls())
		assert.Equal(t, lm, m.LastModified)
	})

	t.Run("same hash stores the new validators", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), `"v1"`)
		first := e.sync(t)
		calls := e.eventCalls()

		e.feed.set(vcal(single("a@test")), `"v2"`)
		m := e.sync(t)
		assert.Zero(t, e.feed.notModifiedCount(), "new etag, so a full answer")
		assert.Equal(t, calls, e.eventCalls(), "same body, nothing imported")
		assert.Equal(t, `"v2"`, m.ETag)
		assert.Equal(t, first.ContentHash, m.ContentHash)
	})

	t.Run("same hash keeps the skip note", func(t *testing.T) {
		e := newEnv(t)
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "a@test", Summary: "Mine"})
		e.feed.set(vcal(single("a@test")), "")
		require.Equal(t, "1 events skipped: UID already in calendar", e.sync(t).Note)
		assert.Equal(t, "1 events skipped: UID already in calendar", e.sync(t).Note)
	})

	t.Run("calendar calls use the owner's refresh token", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.sync(t)
		assert.Equal(t, []string{"Bearer access-" + refreshToken}, lo.Uniq(e.cal.Tokens()))
	})

	t.Run("owner not allowed is skipped", func(t *testing.T) {
		e := newEnv(t)
		e.syncer.Allowed = []string{"other@example.com"}
		e.feed.set(vcal(single("a@test")), "")
		m := e.sync(t)
		assert.True(t, m.LastSync.IsZero())
		assert.Empty(t, e.cal.Calls())
	})

	t.Run("override of a non-recurring master skipped", func(t *testing.T) {
		e := newEnv(t)
		override := vevent("UID:a@test", "RECURRENCE-ID:20261216T090000Z",
			"DTSTART:20261216T110000Z", "DTEND:20261216T120000Z", "SUMMARY:Moved")
		cancelled := vevent("UID:b@test", "RECURRENCE-ID:20261216T090000Z",
			"DTSTART:20261216T090000Z", "STATUS:CANCELLED")
		e.feed.set(vcal(single("a@test"), override, single("b@test"), cancelled), "")

		m := e.sync(t)
		assert.Empty(t, m.LastError)
		events := e.events()
		require.Len(t, events, 2)
		for _, ev := range events {
			assert.Nil(t, ev.OriginalStartTime, ev.ICalUID)
			assert.Empty(t, ev.Recurrence, "no EXDATE without a rule: %s", ev.ICalUID)
		}
	})

	t.Run("feed with the same events skips", func(t *testing.T) {
		body := vcal(single("a@test"), series, seriesOverride)
		tests := []struct {
			name, second string
		}{
			{name: "restamped", second: strings.ReplaceAll(body, "DTSTAMP:20261201T000000Z", "DTSTAMP:20261215T120000Z")},
			{name: "reordered", second: vcal(seriesOverride, single("a@test"), series)},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				require.NotEqual(t, body, tt.second)
				e := newEnv(t)
				e.feed.set(body, "")
				first := e.sync(t)
				require.Empty(t, first.LastError)
				calls := e.eventCalls()

				e.feed.set(tt.second, "")
				m := e.sync(t)
				assert.Zero(t, e.feed.notModifiedCount(), "no validators, so a full answer")
				assert.Equal(t, calls, e.eventCalls(), "same events, no import or list")
				assert.Empty(t, m.LastError)
				assert.Equal(t, first.ContentHash, m.ContentHash)
			})
		}
	})

	t.Run("unparseable feed fails and deletes nothing", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), `"v1"`)
		first := e.sync(t)
		require.Empty(t, first.LastError)

		e.feed.set("not a calendar", `"v2"`)
		m := e.sync(t)
		assert.Contains(t, m.LastError, "parse feed: ")
		assert.Equal(t, `"v1"`, m.ETag)
		assert.Equal(t, first.ContentHash, m.ContentHash)
		assert.Len(t, e.copies("a@test"), 1)
	})

	t.Run("unhashable feed fails and deletes nothing", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), `"v1"`)
		first := e.sync(t)
		require.Empty(t, first.LastError)
		calls := e.eventCalls()

		e.feed.set(vcal(vevent("UID:far@test", "DTSTART:99991231T230000Z", "DURATION:P2D")), `"v2"`)
		m := e.sync(t)
		assert.Contains(t, m.LastError, "hash events: encode event far@test: ")
		assert.Equal(t, `"v1"`, m.ETag)
		assert.Equal(t, first.ContentHash, m.ContentHash)
		assert.Len(t, e.copies("a@test"), 1)
		assert.Equal(t, calls, e.eventCalls(), "no list, import or delete")
	})

	t.Run("unchanged feed keeps the skip note", func(t *testing.T) {
		e := newEnv(t)
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "a@test", Summary: "Mine"})
		e.feed.set(vcal(single("a@test")), `"v1"`)
		require.Equal(t, "1 events skipped: UID already in calendar", e.sync(t).Note)
		assert.Equal(t, "1 events skipped: UID already in calendar", e.sync(t).Note)
	})

	t.Run("skip note survives a failed fetch of the same feed", func(t *testing.T) {
		e := newEnv(t)
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "a@test", Summary: "Mine"})
		e.feed.set(vcal(single("a@test")), `"v1"`)
		require.Equal(t, "1 events skipped: UID already in calendar", e.sync(t).Note)

		e.feed.fail(http.StatusInternalServerError)
		require.Equal(t, "fetch feed: unexpected status 500", e.sync(t).LastError)

		e.feed.set(vcal(single("a@test")), `"v1"`)
		m := e.sync(t)
		assert.Empty(t, m.LastError)
		assert.Equal(t, "1 events skipped: UID already in calendar", m.Note)
	})

	t.Run("removed uid deleted", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), single("b@test"), series, seriesOverride), "")
		e.sync(t)
		require.Len(t, e.events(), 4)

		e.feed.set(vcal(single("a@test")), "")
		m := e.sync(t)
		assert.Empty(t, m.LastError)
		events := e.events()
		require.Len(t, events, 1)
		assert.Equal(t, e.icalUID("a@test"), events[0].ICalUID)
	})

	t.Run("untagged event with same uid skipped and untouched", func(t *testing.T) {
		e := newEnv(t)
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "a@test", Summary: "Mine", Start: &calendar.EventDateTime{Date: "2026-12-01"}})
		e.feed.set(vcal(single("a@test"), single("b@test")), "")

		m := e.sync(t)
		assert.Equal(t, "1 events skipped: UID already in calendar", m.Note)
		mine := e.byUID("a@test")
		require.Len(t, mine, 1)
		assert.Equal(t, "Mine", mine[0].Summary)
		assert.Empty(t, tagOf(mine[0]))
		assert.Empty(t, e.copies("a@test"))
		assert.Len(t, e.copies("b@test"), 1)
	})

	t.Run("untagged event with other uid untouched", func(t *testing.T) {
		e := newEnv(t)
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "other@test", Summary: "Mine"})
		e.feed.set(vcal(single("a@test")), "")
		e.sync(t)
		e.feed.set(vcal(single("b@test")), "")
		e.sync(t)

		assert.Len(t, e.byUID("other@test"), 1)
		assert.Empty(t, e.copies("a@test"))
		assert.Len(t, e.copies("b@test"), 1)
	})

	t.Run("cancelled master deleted", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), series, seriesOverride), "")
		e.sync(t)
		require.Len(t, e.copies("series@test"), 2)

		cancelled := strings.Replace(series, "SUMMARY:Series", "STATUS:CANCELLED", 1)
		e.feed.set(vcal(single("a@test"), cancelled, seriesOverride), "")
		m := e.sync(t)
		assert.Empty(t, m.LastError)
		assert.Empty(t, e.copies("series@test"))
		assert.Len(t, e.copies("a@test"), 1)
	})

	t.Run("cancelled master never imported", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(vevent("UID:gone@test", "DTSTART:20261216T090000Z", "STATUS:CANCELLED")), "")
		assert.Empty(t, e.sync(t).LastError)
		assert.Empty(t, e.events())
	})

	t.Run("cancelled override becomes exdate", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(series, strings.Replace(seriesOverride, "SUMMARY:Moved", "STATUS:CANCELLED", 1)), "")
		e.sync(t)

		events := e.events()
		require.Len(t, events, 1)
		assert.Equal(t, []string{"RRULE:FREQ=WEEKLY;COUNT=4", "EXDATE:20261214T090000Z"}, events[0].Recurrence)
	})

	t.Run("override without master skipped", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), seriesOverride), "")
		m := e.sync(t)
		assert.Empty(t, m.LastError)
		events := e.events()
		require.Len(t, events, 1)
		assert.Equal(t, e.icalUID("a@test"), events[0].ICalUID)
	})

	t.Run("override removed from feed re-imports the series without it", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(series, seriesOverride, single("a@test")), "")
		e.sync(t)
		require.Len(t, e.copies("series@test"), 2)
		masterID := e.copies("a@test")[0].Id

		e.feed.set(vcal(series, single("a@test")), "")
		m := e.sync(t)
		assert.Empty(t, m.LastError)
		copies := e.copies("series@test")
		require.Len(t, copies, 1)
		assert.Nil(t, copies[0].OriginalStartTime)
		assert.Equal(t, "Series", copies[0].Summary)
		deletes := lo.Filter(e.cal.Calls(), func(c string, _ int) bool { return strings.HasPrefix(c, http.MethodDelete) })
		assert.Len(t, deletes, 1, "only the series reset, the master deletes its override")
		assert.Equal(t, masterID, e.copies("a@test")[0].Id, "other copies untouched")
	})

	t.Run("upgrade replaces feed-UID copies with hashed-UID copies", func(t *testing.T) {
		e := newEnv(t)
		tag := tagFor(e.m.ID)
		master := e.cal.AddEvent(calID, calendar.Event{ICalUID: "series@test", Summary: "Series",
			Recurrence: []string{"RRULE:FREQ=WEEKLY;COUNT=4"}, ExtendedProperties: tag,
			Start: &calendar.EventDateTime{DateTime: "2026-12-07T10:00:00+01:00", TimeZone: "Europe/Berlin"},
			End:   &calendar.EventDateTime{DateTime: "2026-12-07T11:00:00+01:00", TimeZone: "Europe/Berlin"}})
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "series@test", Summary: "Moved", RecurringEventId: master,
			OriginalStartTime:  &calendar.EventDateTime{DateTime: "2026-12-14T09:00:00Z", TimeZone: "Europe/Berlin"},
			ExtendedProperties: tag})
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "a@test", Summary: "a@test", ExtendedProperties: tag})
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "dropped@test", Summary: "Dropped", ExtendedProperties: tag})
		e.feed.set(vcal(series, seriesOverride, single("a@test")), "")

		m := e.sync(t)
		assert.Empty(t, m.LastError)
		assert.Empty(t, m.Note, "own feed-UID copies do not trip the guard")
		for _, uid := range []string{"series@test", "a@test", "dropped@test"} {
			assert.Empty(t, e.byUID(uid), "feed-UID copy of %s left", uid)
		}
		assert.Empty(t, e.copies("dropped@test"))
		copies := e.copies("series@test")
		require.Len(t, copies, 2)
		assert.Nil(t, copies[0].OriginalStartTime)
		assert.Equal(t, "Moved", copies[1].Summary)
		assert.Equal(t, &calendar.EventDateTime{DateTime: "2026-12-14T09:00:00Z", TimeZone: "Europe/Berlin"}, copies[1].OriginalStartTime)
		assert.Equal(t, copies[0].Id, copies[1].RecurringEventId)
		assert.Len(t, e.copies("a@test"), 1)
		assert.Len(t, e.events(), 3, "nothing duplicated")
	})

	// seedOld adds copies of single events as calsync tagged them before the
	// hashed UID: under the feed UID
	seedOld := func(e *env, uids ...string) {
		tag := tagFor(e.m.ID)
		for _, uid := range uids {
			e.cal.AddEvent(calID, calendar.Event{ICalUID: uid, Summary: uid, ExtendedProperties: tag})
		}
	}

	t.Run("upgrade stopped midway keeps the old copies until the next run", func(t *testing.T) {
		e := newEnv(t)
		seedOld(e, "a@test", "b@test")
		e.feed.set(vcal(single("a@test"), single("b@test")), "")
		e.cal.Inject(http.MethodPost, "/calendar/v3/calendars/"+calID+"/events/import",
			gcaltest.Failure{Status: http.StatusInternalServerError, Body: e.importBody("b@test"), Times: 1})

		require.Contains(t, e.sync(t).LastError, "import master: ")
		assert.Len(t, e.byUID("a@test"), 1, "old copy kept")
		assert.Len(t, e.byUID("b@test"), 1, "old copy kept")
		assert.Len(t, e.copies("a@test"), 1, "new copy side by side")
		assert.Empty(t, e.copies("b@test"))

		assert.Empty(t, e.sync(t).LastError)
		assert.Empty(t, e.byUID("a@test"))
		assert.Empty(t, e.byUID("b@test"))
		assert.Len(t, e.copies("a@test"), 1)
		assert.Len(t, e.copies("b@test"), 1)
		assert.Len(t, e.events(), 2, "nothing duplicated")
	})

	t.Run("upgrade deletes the old copy of a rejected event", func(t *testing.T) {
		e := newEnv(t)
		seedOld(e, "a@test", "bad@test")
		e.feed.set(vcal(single("a@test"), single("bad@test")), "")
		e.cal.Inject(http.MethodPost, "/calendar/v3/calendars/"+calID+"/events/import",
			gcaltest.Failure{Status: http.StatusBadRequest, Body: e.importBody("bad@test")})

		assert.Equal(t, "1 events skipped: rejected by Google", e.sync(t).Note)
		assert.Empty(t, e.byUID("bad@test"), "documented loss: the feed-UID copy is not live")
		assert.Empty(t, e.copies("bad@test"))
		assert.Len(t, e.copies("a@test"), 1)
	})

	t.Run("master skipped by the guard skips its overrides", func(t *testing.T) {
		e := newEnv(t)
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "series@test", Summary: "Mine"})
		e.feed.set(vcal(series, seriesOverride, single("a@test")), "")

		m := e.sync(t)
		assert.Equal(t, "1 events skipped: UID already in calendar", m.Note)
		mine := e.byUID("series@test")
		require.Len(t, mine, 1)
		assert.Equal(t, "Mine", mine[0].Summary)
		assert.Empty(t, e.copies("series@test"), "no master, no override")
		assert.Len(t, e.copies("a@test"), 1)
	})

	t.Run("event of another mapping with same uid skipped", func(t *testing.T) {
		e := newEnv(t)
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "a@test", Summary: "Other",
			ExtendedProperties: tagFor("other")})
		e.feed.set(vcal(single("a@test")), "")

		assert.Equal(t, "1 events skipped: UID already in calendar", e.sync(t).Note)
		assert.Equal(t, "Other", e.byUID("a@test")[0].Summary)
		assert.Empty(t, e.copies("a@test"))
	})

	t.Run("copy of another mapping under its own hash is left alone", func(t *testing.T) {
		// a second instance with its own database imports under its own
		// mapping ID, so each instance keeps its copies
		e := newEnv(t)
		other := gcal.Target{MappingID: "other"}
		otherTag := tagFor("other")
		otherID := e.cal.AddEvent(calID, calendar.Event{ICalUID: other.ICalUID("a@test"), Summary: "Other",
			ExtendedProperties: otherTag})
		otherMaster := e.cal.AddEvent(calID, calendar.Event{ICalUID: other.ICalUID("series@test"), Summary: "Other series",
			Recurrence: []string{"RRULE:FREQ=WEEKLY;COUNT=4"}, ExtendedProperties: otherTag,
			Start: &calendar.EventDateTime{DateTime: "2026-12-07T10:00:00+01:00", TimeZone: "Europe/Berlin"},
			End:   &calendar.EventDateTime{DateTime: "2026-12-07T11:00:00+01:00", TimeZone: "Europe/Berlin"}})
		otherOverride := e.cal.AddEvent(calID, calendar.Event{ICalUID: other.ICalUID("series@test"), Summary: "Other moved",
			RecurringEventId:   otherMaster,
			OriginalStartTime:  &calendar.EventDateTime{DateTime: "2026-12-14T09:00:00Z", TimeZone: "Europe/Berlin"},
			ExtendedProperties: otherTag})
		e.feed.set(vcal(single("a@test"), series, seriesOverride), "")

		assert.Empty(t, e.sync(t).Note)
		copies := e.copies("a@test")
		require.Len(t, copies, 1)
		assert.Equal(t, e.m.ID, tagOf(copies[0]))
		assert.Equal(t, "a@test", copies[0].Summary)
		assert.Len(t, e.copies("series@test"), 2)

		assertOther := func() {
			others := e.byUID(other.ICalUID("a@test"))
			require.Len(t, others, 1)
			assert.Equal(t, otherID, others[0].Id)
			assert.Equal(t, "other", tagOf(others[0]))
			assert.Equal(t, "Other", others[0].Summary)

			series := e.byUID(other.ICalUID("series@test"))
			require.Len(t, series, 2)
			assert.Equal(t, []string{otherMaster, otherOverride}, lo.Map(series, func(ev calendar.Event, _ int) string { return ev.Id }))
			assert.Equal(t, []string{"Other series", "Other moved"}, lo.Map(series, func(ev calendar.Event, _ int) string { return ev.Summary }))
			assert.Equal(t, []string{"other", "other"}, lo.Map(series, func(ev calendar.Event, _ int) string { return tagOf(ev) }))
		}
		assertOther()

		// covers the tag scope of Delete, not the salt: Delete lists by tag,
		// so the other copies survive whatever their iCalUID
		t.Run("deleting this mapping keeps the other copy", func(t *testing.T) {
			require.NoError(t, e.syncer.Delete(t.Context(), e.m.ID))
			assert.Empty(t, e.copies("a@test"))
			assert.Empty(t, e.copies("series@test"))
			assertOther()
		})
	})

	t.Run("copy under this mapping's hash is updated in place", func(t *testing.T) {
		// an instance that runs from a copy of the database shares the
		// mapping ID, so it overwrites the same copy under the same tag
		e := newEnv(t)
		id := e.cal.AddEvent(calID, calendar.Event{ICalUID: e.icalUID("a@test"), Summary: "Stale", ExtendedProperties: tagFor(e.m.ID)})
		e.feed.set(vcal(single("a@test")), "")

		assert.Empty(t, e.sync(t).Note)
		copies := e.copies("a@test")
		require.Len(t, copies, 1)
		assert.Equal(t, id, copies[0].Id)
		assert.Equal(t, "a@test", copies[0].Summary)
		assert.Equal(t, e.m.ID, tagOf(copies[0]))
	})

	t.Run("empty feed with tagged events deletes nothing", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		first := e.sync(t)

		e.feed.set(vcal(), "")
		m := e.sync(t)
		assert.Equal(t, "feed is empty, nothing deleted", m.LastError)
		assert.Equal(t, first.ContentHash, m.ContentHash)
		assert.Len(t, e.events(), 1)
	})

	t.Run("empty feed without tagged events is fine", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(), "")
		assert.Empty(t, e.sync(t).LastError)
	})

	t.Run("recurring UTC event imported with time zone", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(vevent("UID:utc@test", "DTSTART:20261207T080000Z", "DTEND:20261207T083000Z", "RRULE:FREQ=DAILY;COUNT=3")), "")
		assert.Empty(t, e.sync(t).LastError)
		events := e.events()
		require.Len(t, events, 1)
		assert.Equal(t, &calendar.EventDateTime{DateTime: "2026-12-07T08:00:00Z", TimeZone: "UTC"}, events[0].Start)
	})
}

// execDB runs a statement on the env's database outside the store.
func (e *env) execDB(t *testing.T, query string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+e.dbPath)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), query)
	require.NoError(t, err)
}

// feedBody returns the stored feed body of the mapping.
func (e *env) feedBody(t *testing.T) (hash, body string) {
	t.Helper()
	hash, b, err := e.store.FeedBody(t.Context(), e.m.ID)
	require.NoError(t, err)
	return hash, string(b)
}

// writeCalls returns the calendar API requests that are not reads.
func (e *env) writeCalls() []string {
	return lo.Filter(e.cal.Calls(), func(c string, _ int) bool { return !strings.HasPrefix(c, http.MethodGet) })
}

func TestSyncer_SyncMapping_FeedBody(t *testing.T) {
	t.Run("200 stores the body and zone", func(t *testing.T) {
		e := newEnv(t)
		body := vcal(single("a@test"))
		e.feed.set(body, `"v1"`)

		m := e.sync(t)
		assert.Equal(t, "Europe/Berlin", m.CalendarTZ)
		hash, stored := e.feedBody(t)
		assert.Equal(t, m.ContentHash, hash)
		assert.Equal(t, body, stored)
	})

	t.Run("304 writes no body and stores the zone", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), `"v1"`)
		e.sync(t)
		// a body hash no sync computes, so a write would show
		e.execDB(t, `UPDATE feed_bodies SET hash = 'marker'`)
		e.execDB(t, `UPDATE mappings SET calendar_tz = ''`)

		m := e.sync(t)
		require.Equal(t, 1, e.feed.notModifiedCount())
		assert.Equal(t, "Europe/Berlin", m.CalendarTZ)
		hash, err := e.store.FeedBodyHash(t.Context(), e.m.ID)
		require.NoError(t, err)
		assert.Equal(t, "marker", hash)
	})

	t.Run("hash equal to the stored body hash writes no body and stores the zone", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), `"v1"`)
		first := e.sync(t)
		// the same hash with another body shows whether the body was written
		require.NoError(t, e.store.SaveFeedBody(t.Context(), e.m.ID, first.ContentHash, []byte("marker")))
		e.execDB(t, `UPDATE mappings SET calendar_tz = ''`)

		e.feed.set(vcal(single("a@test")), `"v2"`)
		m := e.sync(t)
		require.Zero(t, e.feed.notModifiedCount())
		assert.Equal(t, "Europe/Berlin", m.CalendarTZ)
		_, stored := e.feedBody(t)
		assert.Equal(t, "marker", stored)
	})

	t.Run("changed feed replaces the body", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), `"v1"`)
		first := e.sync(t)

		body := vcal(single("a@test"), single("b@test"))
		e.feed.set(body, `"v2"`)
		m := e.sync(t)
		require.NotEqual(t, first.ContentHash, m.ContentHash)
		hash, stored := e.feedBody(t)
		assert.Equal(t, m.ContentHash, hash)
		assert.Equal(t, body, stored)
	})

	t.Run("failed apply still stores the new body", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), `"v1"`)
		e.sync(t)

		body := vcal(single("a@test"), single("b@test"))
		e.feed.set(body, `"v2"`)
		e.cal.Fail(http.MethodPost, "/calendar/v3/calendars/"+calID+"/events/import", http.StatusForbidden)
		m := e.sync(t)
		require.Contains(t, m.LastError, "apply events: ")
		_, stored := e.feedBody(t)
		assert.Equal(t, body, stored)
	})

	t.Run("matching content hash without a body row stores the body and imports nothing", func(t *testing.T) {
		e := newEnv(t)
		body := vcal(single("a@test"))
		e.feed.set(body, `"v1"`)
		first := e.sync(t)
		// the state after the upgrade: applied feed, no body, no validators
		e.execDB(t, `DELETE FROM feed_bodies`)
		e.execDB(t, `UPDATE mappings SET etag = '', last_modified = ''`)
		imports := e.importCalls()

		m := e.sync(t)
		assert.Empty(t, m.LastError)
		assert.Equal(t, first.ContentHash, m.ContentHash)
		assert.Equal(t, imports, e.importCalls(), "no import call")
		hash, stored := e.feedBody(t)
		assert.Equal(t, first.ContentHash, hash)
		assert.Equal(t, body, stored)
	})

	t.Run("empty feed the guard rejects keeps the previous body", func(t *testing.T) {
		e := newEnv(t)
		body := vcal(single("a@test"))
		e.feed.set(body, "")
		first := e.sync(t)

		e.feed.set(vcal(), "")
		require.Contains(t, e.sync(t).LastError, errEmptyFeed.Error())
		hash, stored := e.feedBody(t)
		assert.Equal(t, first.ContentHash, hash)
		assert.Equal(t, body, stored)
	})

	t.Run("empty feed with no copies replaces the body", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		// the rule hides every event, so no copy is tagged
		e.addRule(t, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "@test"})
		e.sync(t)
		require.Empty(t, e.events())

		empty := vcal()
		e.feed.set(empty, "")
		m := e.sync(t)
		require.Empty(t, m.LastError)
		hash, stored := e.feedBody(t)
		assert.Equal(t, m.ContentHash, hash)
		assert.Equal(t, empty, stored)
	})

	t.Run("applied empty feed without a body row stores the body", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(), "")
		first := e.sync(t)
		// the state after the upgrade: applied empty feed, no body
		e.execDB(t, `DELETE FROM feed_bodies`)

		m := e.sync(t)
		require.Empty(t, m.LastError)
		hash, _ := e.feedBody(t)
		assert.Equal(t, first.ContentHash, hash)
	})

	t.Run("304 after a failed sync drops the validators", func(t *testing.T) {
		e := newEnv(t)
		body := vcal(single("a@test"))
		e.feed.set(body, `"v1"`)
		first := e.sync(t)

		// the new body is stored, then listing the copies fails
		e.feed.set(vcal(single("a@test"), single("b@test")), `"v2"`)
		e.cal.Inject(http.MethodGet, "/calendar/v3/calendars/"+calID+"/events", gcaltest.Failure{
			Status: http.StatusInternalServerError, Times: 1})
		failed := e.sync(t)
		require.NotEmpty(t, failed.LastError)
		require.Equal(t, `"v1"`, failed.ETag)

		e.feed.set(body, `"v1"`)
		m := e.sync(t)
		require.Equal(t, 1, e.feed.notModifiedCount())
		assert.Empty(t, m.ETag, "the stored body is not the applied feed")

		m = e.sync(t)
		assert.Equal(t, 1, e.feed.notModifiedCount(), "fetched without validators")
		assert.Equal(t, `"v1"`, m.ETag)
		hash, stored := e.feedBody(t)
		assert.Equal(t, first.ContentHash, hash)
		assert.Equal(t, body, stored)
	})

	t.Run("empty first feed stores its body", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(), "")
		m := e.sync(t)
		require.Empty(t, m.LastError)
		hash, _ := e.feedBody(t)
		assert.Equal(t, m.ContentHash, hash)
	})

	t.Run("failed body hash read fails the sync before any calendar write", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.execDB(t, `DROP TABLE feed_bodies`)

		m := e.sync(t)
		assert.Contains(t, m.LastError, "load feed body hash: ")
		assert.Empty(t, e.writeCalls())
	})

	t.Run("failed body write fails the sync before any calendar write", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		// the hash read works, the write fails
		e.execDB(t, `CREATE TRIGGER fail_body BEFORE INSERT ON feed_bodies BEGIN SELECT RAISE(ABORT, 'no space'); END`)

		m := e.sync(t)
		assert.Contains(t, m.LastError, "save feed body: ")
		assert.Empty(t, m.ContentHash)
		assert.Empty(t, e.writeCalls())
		assert.Empty(t, e.events())
	})
}

func TestSyncer_SyncMapping_CancelledOverride(t *testing.T) {
	tests := []struct {
		name             string
		master, override string
		cancelled        string
		exdate           string
	}{
		{
			name: "TZID series",
			master: vevent("UID:s@test", "DTSTART;TZID=America/New_York:20261207T100000",
				"DTEND;TZID=America/New_York:20261207T110000", "RRULE:FREQ=DAILY;COUNT=5"),
			override: vevent("UID:s@test", "RECURRENCE-ID;TZID=America/New_York:20261209T100000",
				"DTSTART;TZID=America/New_York:20261209T120000", "SUMMARY:Moved"),
			cancelled: vevent("UID:s@test", "RECURRENCE-ID;TZID=America/New_York:20261209T100000",
				"DTSTART;TZID=America/New_York:20261209T100000", "STATUS:CANCELLED"),
			exdate: "EXDATE:20261209T150000Z",
		},
		{
			name:      "floating series in the calendar zone",
			master:    vevent("UID:s@test", "DTSTART:20261207T100000", "DTEND:20261207T110000", "RRULE:FREQ=DAILY;COUNT=5"),
			override:  vevent("UID:s@test", "RECURRENCE-ID:20261209T100000", "DTSTART:20261209T120000", "SUMMARY:Moved"),
			cancelled: vevent("UID:s@test", "RECURRENCE-ID:20261209T100000", "DTSTART:20261209T100000", "STATUS:CANCELLED"),
			exdate:    "EXDATE:20261209T090000Z",
		},
		{
			name: "all-day series",
			master: vevent("UID:s@test", "DTSTART;VALUE=DATE:20261207", "DTEND;VALUE=DATE:20261208",
				"RRULE:FREQ=DAILY;COUNT=5"),
			override: vevent("UID:s@test", "RECURRENCE-ID;VALUE=DATE:20261209", "DTSTART;VALUE=DATE:20261210",
				"SUMMARY:Moved"),
			cancelled: vevent("UID:s@test", "RECURRENCE-ID;VALUE=DATE:20261209", "DTSTART;VALUE=DATE:20261209",
				"STATUS:CANCELLED"),
			exdate: "EXDATE;VALUE=DATE:20261209",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.feed.set(vcal(tt.master, tt.override), "")
			require.Empty(t, e.sync(t).LastError)
			require.Len(t, e.events(), 2, "master and its exception")

			e.feed.set(vcal(tt.master, tt.cancelled), "")
			require.Empty(t, e.sync(t).LastError)
			events := e.events()
			require.Len(t, events, 1, "the exception is gone")
			assert.Equal(t, []string{"RRULE:FREQ=DAILY;COUNT=5", tt.exdate}, events[0].Recurrence)
		})
	}
}

func TestSyncer_SyncMapping_Errors(t *testing.T) {
	t.Run("fetch error stored and old etag kept", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), `"v1"`)
		first := e.sync(t)

		e.feed.fail(http.StatusInternalServerError)
		m := e.sync(t)
		assert.Equal(t, "fetch feed: unexpected status 500", m.LastError)
		assert.Equal(t, `"v1"`, m.ETag)
		assert.Equal(t, first.ContentHash, m.ContentHash)
		assert.Equal(t, first.LastSync, m.LastSync)
		assert.Len(t, e.events(), 1)
	})

	t.Run("invalid_grant stored as sign-in message", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.token.set(http.StatusBadRequest, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`)

		m := e.sync(t)
		assert.Equal(t, "Google access revoked or expired, sign in again", m.LastError)
		assert.Empty(t, e.cal.Calls())
	})

	t.Run("stored error and logs contain no ics url or token", func(t *testing.T) {
		var logs bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
		t.Cleanup(func() { slog.SetDefault(prev) })

		for name, setup := range map[string]func(e *env){
			"feed unreachable":  func(e *env) { e.feed.Close() },
			"feed status":       func(e *env) { e.feed.fail(http.StatusNotFound) },
			"token server down": func(e *env) { e.token.set(http.StatusInternalServerError, `{"error":"internal"}`) },
		} {
			t.Run(name, func(t *testing.T) {
				e := newEnv(t)
				setup(e)
				m := e.sync(t)
				require.NotEmpty(t, m.LastError)
				assert.NotContains(t, m.LastError, "private-feed-token")
				assert.NotContains(t, m.LastError, refreshToken)
				assert.NotContains(t, m.LastError, "client-secret")
			})
		}

		require.Contains(t, logs.String(), "sync failed", "failures are logged")
		assert.NotContains(t, logs.String(), "private-feed-token")
		assert.NotContains(t, logs.String(), refreshToken)
		assert.NotContains(t, logs.String(), "client-secret")
	})

	t.Run("calendar api error stored", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.cal.Fail(http.MethodPost, "/calendar/v3/calendars/"+calID+"/events/import", http.StatusForbidden)

		m := e.sync(t)
		assert.Contains(t, m.LastError, "import master: import event a@test: ")
		assert.Empty(t, m.ContentHash, "hash not stored, so the next run retries")
	})

	t.Run("calendar api step failures stored", func(t *testing.T) {
		const events = "/calendar/v3/calendars/" + calID + "/events"
		tests := map[string]struct {
			prepare func(e *env) // runs after a first good sync
			method  string
			path    string
			failure gcaltest.Failure
			want    string
			applied bool // the step runs after the calendar may have changed
		}{
			"time zone": {
				method: http.MethodGet, path: "/calendar/v3/calendars/" + calID,
				failure: gcaltest.Failure{Status: http.StatusNotFound}, want: "calendar time zone: ",
			},
			"tagged": {
				method: http.MethodGet, path: events,
				failure: gcaltest.Failure{Status: http.StatusInternalServerError, Query: "privateExtendedProperty"},
				want:    "list tagged events: ",
			},
			"uid check": {
				method: http.MethodGet, path: events,
				failure: gcaltest.Failure{Status: http.StatusInternalServerError, Query: "iCalUID"},
				want:    "check uid: ", applied: true,
			},
			"reset series": {
				prepare: func(e *env) { e.feed.set(vcal(series, single("a@test")), "") },
				method:  http.MethodDelete, path: events + "/",
				failure: gcaltest.Failure{Status: http.StatusInternalServerError},
				want:    "reset series: ", applied: true,
			},
			"delete removed": {
				prepare: func(e *env) { e.feed.set(vcal(series, seriesOverride), "") },
				method:  http.MethodDelete, path: events + "/",
				failure: gcaltest.Failure{Status: http.StatusInternalServerError},
				want:    "delete removed events: ", applied: true,
			},
		}
		for name, tt := range tests {
			t.Run(name, func(t *testing.T) {
				e := newEnv(t)
				e.feed.set(vcal(series, seriesOverride, single("a@test")), "")
				first := e.sync(t)
				require.Empty(t, first.LastError)

				e.feed.set(vcal(series, seriesOverride, single("a@test"), single("b@test")), "")
				if tt.prepare != nil {
					tt.prepare(e)
				}
				path := tt.path
				if strings.HasSuffix(path, "/") {
					// fail the delete of the event the step removes
					uid := "series@test"
					if name == "delete removed" {
						uid = "a@test"
					}
					path += e.copies(uid)[0].Id
				}
				e.cal.Inject(tt.method, path, tt.failure)

				m := e.sync(t)
				assert.Contains(t, m.LastError, tt.want)
				if tt.applied {
					assert.Empty(t, m.ContentHash, "hash dropped, so the next run applies the feed in full")
					return
				}
				assert.Equal(t, first.ContentHash, m.ContentHash, "hash kept, so the next run retries")
			})
		}
	})

	t.Run("half-applied sync is applied again when the old feed returns", func(t *testing.T) {
		e := newEnv(t)
		feedA := vcal(series, seriesOverride, single("a@test"))
		e.feed.set(feedA, `"a"`)
		require.Empty(t, e.sync(t).LastError)
		require.Len(t, e.copies("series@test"), 2)

		// the override is gone, so the series is reset, and its import fails
		e.feed.set(vcal(series, single("a@test")), `"b"`)
		e.cal.Inject(http.MethodPost, "/calendar/v3/calendars/"+calID+"/events/import",
			gcaltest.Failure{Status: http.StatusInternalServerError, Body: e.importBody("series@test"), Times: 1})
		m := e.sync(t)
		require.Contains(t, m.LastError, "import master: ")
		require.Empty(t, e.copies("series@test"), "reset deleted the series")
		assert.Empty(t, m.ETag)
		assert.Empty(t, m.ContentHash)

		e.feed.set(feedA, `"a"`)
		m = e.sync(t)
		assert.Empty(t, m.LastError)
		assert.Len(t, e.copies("series@test"), 2, "series and override restored")
	})

	t.Run("sync cancelled mid-apply is applied again when the old feed returns", func(t *testing.T) {
		e := newEnv(t)
		feedA := vcal(series, seriesOverride, single("a@test"))
		e.feed.set(feedA, `"a"`)
		require.Empty(t, e.sync(t).LastError)
		require.Len(t, e.copies("series@test"), 2)

		// shutdown lands right after the reset deleted the series
		e.feed.set(vcal(series, single("a@test")), `"b"`)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		ctx = context.WithValue(ctx, oauth2.HTTPClient,
			&http.Client{Transport: &cancelTransport{method: http.MethodDelete, cancel: cancel}})
		require.ErrorIs(t, e.syncer.SyncMapping(ctx, e.m.ID), context.Canceled, "error not recorded on a cancelled ctx")
		require.Empty(t, e.copies("series@test"), "reset deleted the series")
		m := e.mapping(t, e.m.ID)
		assert.Empty(t, m.ETag)
		assert.Empty(t, m.ContentHash)

		e.feed.set(feedA, `"a"`)
		m = e.sync(t)
		assert.Empty(t, m.LastError)
		assert.Len(t, e.copies("series@test"), 2, "series and override restored")
	})

	t.Run("event rejected by google is skipped and counted", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), single("gone@test")), "")
		require.Empty(t, e.sync(t).LastError)

		bad := vevent("UID:bad@test", "DTSTART;TZID=Europe/Berlin:20261207T100000",
			"DTEND;TZID=Europe/Berlin:20261207T110000", "RRULE:FREQ=WEEKLY;COUNT=4", "SUMMARY:Bad")
		badOverride := vevent("UID:bad@test", "RECURRENCE-ID;TZID=Europe/Berlin:20261214T100000",
			"DTSTART;TZID=Europe/Berlin:20261214T120000", "DTEND;TZID=Europe/Berlin:20261214T130000")
		e.feed.set(vcal(bad, badOverride, single("a@test"), single("new@test")), "")
		e.cal.Inject(http.MethodPost, "/calendar/v3/calendars/"+calID+"/events/import",
			gcaltest.Failure{Status: http.StatusBadRequest, Reason: "timeRangeEmpty", Body: e.importBody("bad@test")})

		m := e.sync(t)
		assert.Equal(t, "1 events skipped: rejected by Google", m.Note)
		assert.NotEmpty(t, m.ContentHash)
		assert.Len(t, e.copies("a@test"), 1)
		assert.Len(t, e.copies("new@test"), 1, "events after the rejected one imported")
		assert.Empty(t, e.copies("gone@test"), "removed events deleted")
		assert.Empty(t, e.copies("bad@test"))
		imports := lo.Filter(e.cal.Calls(), func(c string, _ int) bool { return strings.HasSuffix(c, "/events/import") })
		assert.Len(t, imports, 2+3, "the override of a rejected master is not sent")

		assert.Equal(t, "1 events skipped: rejected by Google", e.sync(t).Note, "note kept while the feed is unchanged")
	})

	t.Run("server error on one import still fails the sync", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), single("b@test")), "")
		e.cal.Inject(http.MethodPost, "/calendar/v3/calendars/"+calID+"/events/import",
			gcaltest.Failure{Status: http.StatusInternalServerError, Body: e.importBody("a@test")})

		m := e.sync(t)
		assert.Contains(t, m.LastError, "import master: import event a@test: ")
		assert.Empty(t, e.copies("b@test"))
	})

	t.Run("guard and rejection notes joined", func(t *testing.T) {
		e := newEnv(t)
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "taken@test"})
		e.feed.set(vcal(single("taken@test"), single("bad@test")), "")
		e.cal.Inject(http.MethodPost, "/calendar/v3/calendars/"+calID+"/events/import",
			gcaltest.Failure{Status: http.StatusBadRequest, Body: e.importBody("bad@test")})

		assert.Equal(t, "1 events skipped: UID already in calendar, 1 events skipped: rejected by Google", e.sync(t).Note)
	})

	t.Run("mapping deleted between listing and sync is skipped", func(t *testing.T) {
		e := newEnv(t)
		require.NoError(t, e.store.DeleteMapping(t.Context(), e.m.ID))
		require.NoError(t, e.syncer.SyncMapping(t.Context(), e.m.ID))
		assert.Empty(t, e.cal.Calls())
	})
}

// deadlineTransport records whether each request carried a context deadline.
type deadlineTransport struct {
	mu        sync.Mutex
	deadlines []time.Time // zero for a request without deadline
}

func (d *deadlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	dl, _ := r.Context().Deadline()
	d.mu.Lock()
	d.deadlines = append(d.deadlines, dl)
	d.mu.Unlock()
	return http.DefaultTransport.RoundTrip(r)
}

// cancelTransport calls cancel once a request with method is answered.
type cancelTransport struct {
	method string
	cancel context.CancelFunc
}

func (c *cancelTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(r)
	if r.Method == c.method {
		c.cancel()
	}
	return resp, err
}

func TestSyncer_Timeout(t *testing.T) {
	assertBounded := func(t *testing.T, d *deadlineTransport, start time.Time) {
		t.Helper()
		d.mu.Lock()
		defer d.mu.Unlock()
		require.NotEmpty(t, d.deadlines)
		for _, dl := range d.deadlines {
			require.False(t, dl.IsZero(), "request without deadline")
			assert.WithinDuration(t, start.Add(syncTimeout), dl, time.Minute)
		}
	}

	t.Run("sync", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		tr := &deadlineTransport{}
		e.syncer.Fetcher = &ics.Fetcher{Client: &http.Client{Transport: tr}, MaxSize: 1 << 20}
		// token refresh and Calendar API calls go through the client in the context
		ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: tr})

		start := time.Now()
		require.NoError(t, e.syncer.SyncMapping(ctx, e.m.ID))
		assert.Len(t, tr.deadlines, 6, "token, time zone, feed, tagged, uid check, import")
		assertBounded(t, tr, start)
	})

	t.Run("delete", func(t *testing.T) {
		e := newEnv(t)
		tr := &deadlineTransport{}
		ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: tr})

		start := time.Now()
		require.NoError(t, e.syncer.Delete(ctx, e.m.ID))
		assert.Len(t, tr.deadlines, 2, "token, tagged")
		assertBounded(t, tr, start)
	})
}

func TestSyncer_CalendarLimiter(t *testing.T) {
	e := newEnv(t)
	lim := rate.NewLimiter(rate.Every(time.Minute), 1)
	require.True(t, lim.Allow())
	e.syncer.Limiter = lim

	gc, err := e.syncer.Calendar(t.Context(), email)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, err = gc.TimeZone(ctx, calID)
	require.ErrorContains(t, err, "would exceed context deadline", "the client waits on the configured limiter")
	assert.Empty(t, e.cal.Calls())
}

func TestSyncer_Delete(t *testing.T) {
	t.Run("purges only its tagged events, then the row, and clears pending", func(t *testing.T) {
		e := newEnv(t)
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "mine@test"})
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "other@test",
			ExtendedProperties: tagFor("other")})
		e.feed.set(vcal(single("a@test"), series, seriesOverride), "")
		e.sync(t)
		require.Len(t, e.events(), 5)
		require.True(t, e.syncer.Trigger(e.m.ID))

		require.NoError(t, e.syncer.Delete(t.Context(), e.m.ID))
		events := e.events()
		require.Len(t, events, 2)
		assert.Equal(t, "mine@test", events[0].ICalUID)
		assert.Equal(t, "other@test", events[1].ICalUID)
		_, err := e.store.Mapping(t.Context(), e.m.ID)
		require.ErrorContains(t, err, "no rows")
		assert.False(t, e.syncer.Pending(e.m.ID))
	})

	t.Run("purge failure keeps the row", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.sync(t)
		id := e.events()[0].Id
		e.cal.Fail(http.MethodDelete, "/calendar/v3/calendars/"+calID+"/events/"+id, http.StatusInternalServerError)

		err := e.syncer.Delete(t.Context(), e.m.ID)
		require.ErrorContains(t, err, "purge events: delete "+e.icalUID("a@test")+": ")
		_, err = e.store.Mapping(t.Context(), e.m.ID)
		require.NoError(t, err)
		assert.Len(t, e.events(), 1)
	})

	t.Run("calendar deleted in google", func(t *testing.T) {
		e := newEnv(t)
		e.cal.Fail(http.MethodGet, "/calendar/v3/calendars/"+calID+"/events", http.StatusNotFound)
		require.NoError(t, e.syncer.Delete(t.Context(), e.m.ID))
		_, err := e.store.Mapping(t.Context(), e.m.ID)
		require.ErrorContains(t, err, "no rows")
	})

	t.Run("unknown mapping", func(t *testing.T) {
		e := newEnv(t)
		require.ErrorContains(t, e.syncer.Delete(t.Context(), "missing"), "load mapping: ")
	})

	t.Run("revoked access keeps the row", func(t *testing.T) {
		e := newEnv(t)
		e.token.set(http.StatusBadRequest, `{"error":"invalid_grant"}`)
		require.ErrorIs(t, e.syncer.Delete(t.Context(), e.m.ID), ErrAccessRevoked)
		_, err := e.store.Mapping(t.Context(), e.m.ID)
		require.NoError(t, err)
	})
}

// addMapping adds a mapping of owner into a new calendar calID, reading
// the feed at path of the test feed server.
func (e *env) addMapping(t *testing.T, owner, calID, path string) store.Mapping {
	t.Helper()
	e.cal.AddCalendar(calendar.CalendarListEntry{Id: calID, Summary: calID, AccessRole: "owner", TimeZone: "UTC"})
	require.NoError(t, e.store.UpsertUser(t.Context(), owner, refreshToken))
	m, err := e.store.CreateMapping(t.Context(), store.Mapping{
		UserEmail: owner, ICSURL: redact.Secret(e.feed.URL + path), CalendarID: calID, CalendarName: calID,
	})
	require.NoError(t, err)
	return m
}

// mapping returns the stored state of mapping id.
func (e *env) mapping(t *testing.T, id string) store.Mapping {
	t.Helper()
	m, err := e.store.Mapping(t.Context(), id)
	require.NoError(t, err)
	return m
}

// run starts the sync loop, stopped at the end of the test. The returned
// channel is closed when Run returns.
func (e *env) run(t *testing.T) (cancel context.CancelFunc, done <-chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	ch := make(chan struct{})
	go func() {
		defer close(ch)
		e.syncer.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-ch
	})
	return cancel, ch
}

func TestSyncer_Run(t *testing.T) {
	const wait, tick = 5 * time.Second, 10 * time.Millisecond

	t.Run("trigger syncs one mapping", func(t *testing.T) {
		e := newEnv(t)
		e.syncer.Interval, e.syncer.Allowed = time.Hour, []string{"USER@example.com"}
		e.feed.set(vcal(single("a@test")), "")
		e.run(t)
		require.Eventually(t, func() bool { return len(e.events()) == 1 }, wait, tick, "initial sync")

		e.feed.set(vcal(single("a@test"), single("b@test")), "")
		require.True(t, e.syncer.Trigger(e.m.ID))
		require.Eventually(t, func() bool { return len(e.events()) == 2 && !e.syncer.Pending(e.m.ID) }, wait, tick)
	})

	t.Run("full queue returns false and marks nothing pending", func(t *testing.T) {
		e := newEnv(t)
		for i := range triggerQueue {
			id := fmt.Sprintf("m%d", i)
			require.True(t, e.syncer.Trigger(id))
			assert.True(t, e.syncer.Pending(id))
		}
		assert.False(t, e.syncer.Trigger("extra"))
		assert.False(t, e.syncer.Pending("extra"))
	})

	t.Run("repeat trigger keeps one queued sync and the pending mark", func(t *testing.T) {
		e := newEnv(t)
		require.True(t, e.syncer.Trigger(e.m.ID))
		require.True(t, e.syncer.Trigger(e.m.ID))
		assert.Len(t, e.syncer.trigger, 1, "queued once")
		assert.True(t, e.syncer.Pending(e.m.ID))
	})

	t.Run("trigger of a deleted mapping clears pending", func(t *testing.T) {
		e := newEnv(t)
		e.syncer.Interval = time.Hour
		require.True(t, e.syncer.Trigger("missing"))
		e.run(t)
		require.Eventually(t, func() bool { return !e.syncer.Pending("missing") }, wait, tick)
	})

	t.Run("failing mapping records error while next one syncs", func(t *testing.T) {
		e := newEnv(t)
		e.syncer.Interval, e.syncer.Allowed = time.Hour, []string{email}
		bad := e.addMapping(t, email, "bad-cal", "/missing.ics")
		e.feed.set(vcal(single("a@test")), "")
		e.run(t)

		require.Eventually(t, func() bool {
			return e.mapping(t, bad.ID).LastError != "" && !e.mapping(t, e.m.ID).LastSync.IsZero()
		}, wait, tick)
		assert.Equal(t, "fetch feed: unexpected status 404", e.mapping(t, bad.ID).LastError)
		assert.Empty(t, e.mapping(t, e.m.ID).LastError)
		assert.Len(t, e.events(), 1)
	})

	t.Run("owner removed from allowlist is skipped", func(t *testing.T) {
		e := newEnv(t)
		e.syncer.Interval, e.syncer.Allowed = time.Hour, []string{email}
		other := e.addMapping(t, "other@example.com", "other-cal", feedPath)
		e.feed.set(vcal(single("a@test")), "")
		// triggers run in order after the initial pass, so once both are
		// no longer pending the skipped mapping had every chance to sync
		require.True(t, e.syncer.Trigger(other.ID))
		require.True(t, e.syncer.Trigger(e.m.ID))
		e.run(t)

		require.Eventually(t, func() bool {
			return !e.syncer.Pending(other.ID) && !e.syncer.Pending(e.m.ID)
		}, wait, tick)
		assert.False(t, e.mapping(t, e.m.ID).LastSync.IsZero())
		assert.True(t, e.mapping(t, other.ID).LastSync.IsZero())
		assert.Empty(t, e.cal.Events("other-cal"))
	})

	t.Run("delete during a running sync leaves no tagged events", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), series, seriesOverride), "")
		entered, release := e.feed.hold()
		t.Cleanup(release)

		synced := make(chan error, 1)
		go func() { synced <- e.syncer.SyncMapping(t.Context(), e.m.ID) }()
		<-entered

		var deleted atomic.Bool
		deleteErr := make(chan error, 1)
		go func() {
			deleteErr <- e.syncer.Delete(t.Context(), e.m.ID)
			deleted.Store(true)
		}()
		require.Never(t, deleted.Load, 100*time.Millisecond, tick, "delete waits for the running sync")

		release()
		require.NoError(t, <-synced)
		require.NoError(t, <-deleteErr)
		assert.Empty(t, e.events())
		_, err := e.store.Mapping(t.Context(), e.m.ID)
		require.ErrorContains(t, err, "no rows")
	})

	t.Run("returns after cancel", func(t *testing.T) {
		e := newEnv(t)
		e.syncer.Interval, e.syncer.Allowed = tick, []string{email}
		e.feed.set(vcal(single("a@test")), "")
		cancel, done := e.run(t)

		// each pass reads the calendar time zone once: initial plus two ticks
		passes := func() int { return lo.Count(e.cal.Calls(), "GET /calendar/v3/calendars/"+calID) }
		require.Eventually(t, func() bool { return passes() >= 3 }, wait, tick)
		cancel()
		select {
		case <-done:
		case <-time.After(wait):
			t.Fatal("Run did not return after cancel")
		}
	})
}

func TestTarget_ListTagged(t *testing.T) {
	newTarget := func(t *testing.T, e *env) target {
		t.Helper()
		gc, err := e.syncer.Calendar(t.Context(), email)
		require.NoError(t, err)
		loc, err := time.LoadLocation("Europe/Berlin")
		require.NoError(t, err)
		return target{gc: gc, loc: loc, Target: gcal.Target{CalendarID: calID, TimeZone: "Europe/Berlin", MappingID: e.m.ID}}
	}

	t.Run("empty feed with tagged events", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.sync(t)
		require.Len(t, e.events(), 1)

		_, err := newTarget(t, e).listTagged(t.Context(), nil)
		require.ErrorIs(t, err, errEmptyFeed)
	})

	t.Run("empty feed without tagged events", func(t *testing.T) {
		e := newEnv(t)
		tagged, err := newTarget(t, e).listTagged(t.Context(), nil)
		require.NoError(t, err)
		assert.Empty(t, tagged)
	})

	t.Run("events and tagged", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.sync(t)

		events, err := ics.Parse(strings.NewReader(vcal(single("a@test"), single("b@test"))))
		require.NoError(t, err)
		tagged, err := newTarget(t, e).listTagged(t.Context(), events)
		require.NoError(t, err)
		assert.Equal(t, []string{e.icalUID("a@test")}, lo.Map(tagged, func(ev gcal.Event, _ int) string { return ev.ICalUID }))
	})
}

func TestNotes(t *testing.T) {
	tests := []struct {
		name              string
		skipped, rejected int
		want              string
	}{
		{name: "none", want: ""},
		{name: "skipped", skipped: 2, want: "2 events skipped: UID already in calendar"},
		{name: "rejected", rejected: 1, want: "1 events skipped: rejected by Google"},
		{name: "both", skipped: 2, rejected: 1,
			want: "2 events skipped: UID already in calendar, 1 events skipped: rejected by Google"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, notes(tt.skipped, tt.rejected))
		})
	}
}

// hide stores a manual hide of the env's mapping.
func (e *env) hide(t *testing.T, uid, key string) {
	t.Helper()
	require.NoError(t, e.store.Hide(t.Context(), e.m.ID, filter.Hide{UID: uid, Key: key}))
}

// addRule stores an enabled rule of the env's mapping matching all conds.
func (e *env) addRule(t *testing.T, conds ...filter.Condition) filter.Rule {
	t.Helper()
	r, err := e.store.SaveRule(t.Context(), filter.Rule{MappingID: e.m.ID, Name: "rule", Enabled: true,
		Match: filter.MatchAll, Conditions: conds})
	require.NoError(t, err)
	return r
}

// detail stores detail d of the env's mapping.
func (e *env) detail(t *testing.T, d filter.Detail) {
	t.Helper()
	require.NoError(t, e.store.SaveDetail(t.Context(), e.m.ID, d))
}

// importCalls counts the import requests so far.
func (e *env) importCalls() int {
	return lo.Count(e.cal.Calls(), "POST /calendar/v3/calendars/"+calID+"/events/import")
}

func TestSyncer_SyncMapping_Filters(t *testing.T) {
	timed := filter.Condition{Field: filter.FieldKind, Op: filter.OpIs, Value: filter.KindTimed}

	t.Run("hidden single event not imported and its copy deleted", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), single("b@test")), "")
		e.sync(t)
		require.Len(t, e.copies("b@test"), 1)

		e.hide(t, "b@test", "")
		m := e.sync(t)
		assert.Empty(t, m.LastError)
		assert.Empty(t, e.copies("b@test"))
		assert.Len(t, e.copies("a@test"), 1)
		assert.NotEmpty(t, m.FiltersHash)
	})

	t.Run("hidden series drops the master and its overrides", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), series, seriesOverride), "")
		e.sync(t)
		require.Len(t, e.copies("series@test"), 2)

		e.hide(t, "series@test", "")
		e.sync(t)
		assert.Empty(t, e.copies("series@test"))
		assert.Len(t, e.copies("a@test"), 1)
	})

	t.Run("occurrence hide adds an exdate", func(t *testing.T) {
		e := newEnv(t)
		e.hide(t, "series@test", "2026-12-21T09:00:00Z")
		e.feed.set(vcal(series), "")
		e.sync(t)

		copies := e.copies("series@test")
		require.Len(t, copies, 1)
		assert.Equal(t, []string{"RRULE:FREQ=WEEKLY;COUNT=4", "EXDATE:20261221T090000Z"}, copies[0].Recurrence)
	})

	t.Run("occurrence hide of an override deletes it and resets the series", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(series, seriesOverride), "")
		e.sync(t)
		require.Len(t, e.copies("series@test"), 2)

		e.hide(t, "series@test", "2026-12-14T09:00:00Z")
		e.sync(t)
		copies := e.copies("series@test")
		require.Len(t, copies, 1)
		assert.Equal(t, []string{"RRULE:FREQ=WEEKLY;COUNT=4", "EXDATE:20261214T090000Z"}, copies[0].Recurrence)
	})

	t.Run("rule hiding everything deletes all copies", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), series, seriesOverride), "")
		e.sync(t)
		require.Len(t, e.events(), 3)

		e.addRule(t, timed)
		m := e.sync(t)
		assert.Empty(t, m.LastError, "the empty-feed guard checks the unfiltered feed")
		assert.Empty(t, e.events())
	})

	t.Run("unhide re-imports", func(t *testing.T) {
		e := newEnv(t)
		e.hide(t, "a@test", "")
		e.feed.set(vcal(single("a@test")), "")
		e.sync(t)
		require.Empty(t, e.copies("a@test"))

		require.NoError(t, e.store.Unhide(t.Context(), e.m.ID, filter.Hide{UID: "a@test", Key: ""}))
		m := e.sync(t)
		assert.Len(t, e.copies("a@test"), 1)
		assert.Empty(t, m.FiltersHash, "no filters left")
	})

	t.Run("hide changed between syncs applies while the feed answers 304", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), single("b@test")), `"v1"`)
		e.sync(t)

		e.hide(t, "b@test", "")
		m := e.sync(t)
		assert.Zero(t, e.feed.notModifiedCount(), "fetched without validators")
		assert.Empty(t, e.copies("b@test"))
		assert.Equal(t, `"v1"`, m.ETag)

		calls := e.eventCalls()
		m2 := e.sync(t)
		assert.Equal(t, 1, e.feed.notModifiedCount(), "filters applied, validators sent again")
		assert.Equal(t, calls, e.eventCalls())
		assert.Equal(t, m.FiltersHash, m2.FiltersHash)
	})

	t.Run("rule added and disabled between syncs applies while the feed answers 304", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), single("b@test")), `"v1"`)
		e.sync(t)

		r := e.addRule(t, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "b@"})
		m := e.sync(t)
		assert.Zero(t, e.feed.notModifiedCount(), "fetched without validators")
		assert.Empty(t, e.copies("b@test"))
		assert.NotEmpty(t, m.FiltersHash)

		require.NoError(t, e.store.SetRuleEnabled(t.Context(), e.m.ID, r.ID, false))
		m = e.sync(t)
		assert.Zero(t, e.feed.notModifiedCount(), "fetched without validators again")
		assert.Len(t, e.copies("b@test"), 1)
		assert.Empty(t, m.FiltersHash, "a disabled rule is no filter")

		e.sync(t)
		assert.Equal(t, 1, e.feed.notModifiedCount(), "back to the 304 skip")
	})

	t.Run("304 to a refilter fetch keeps the old fingerprint", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), single("b@test")), `"v1"`)
		e.sync(t)

		e.hide(t, "b@test", "")
		e.feed.fail(http.StatusNotModified) // a server that ignores the missing validators
		m := e.sync(t)
		assert.Empty(t, m.LastError)
		assert.Empty(t, m.FiltersHash, "nothing was filtered")
		require.Len(t, e.copies("b@test"), 1)

		e.feed.set(vcal(single("a@test"), single("b@test")), `"v1"`)
		m = e.sync(t)
		assert.NotEmpty(t, m.FiltersHash)
		assert.Empty(t, e.copies("b@test"), "applied by the next sync")
	})

	t.Run("hide written during a sync is applied by the next sync", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), single("b@test")), `"v1"`)
		entered, release := e.feed.hold()
		t.Cleanup(release)

		synced := make(chan error, 1)
		go func() { synced <- e.syncer.SyncMapping(t.Context(), e.m.ID) }()
		<-entered
		e.hide(t, "b@test", "")
		release()
		require.NoError(t, <-synced)
		m := e.mapping(t, e.m.ID)
		assert.Empty(t, m.FiltersHash, "the running sync used the filters it loaded")
		require.Len(t, e.copies("b@test"), 1)

		e.sync(t)
		assert.Empty(t, e.copies("b@test"))
	})

	t.Run("invalid rule errors before any fetch", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		r := e.addRule(t, filter.Condition{Field: "size", Op: filter.OpIs, Value: "red"})

		m := e.sync(t)
		assert.Equal(t, `validate filters: rule `+r.ID+`: condition 0: unknown field "size"`, m.LastError)
		assert.Zero(t, e.feed.requestCount())
		assert.Empty(t, e.cal.Calls())
		assert.True(t, m.LastSync.IsZero())
	})

	t.Run("store errors on loading the filters", func(t *testing.T) {
		for table, want := range map[string]string{"filter_rules": "load filters: rules: ",
			"event_hides": "load filters: hides: ", "event_details": "load filters: details: "} {
			t.Run(table, func(t *testing.T) {
				e := newEnv(t)
				e.feed.set(vcal(single("a@test")), "")
				db, err := sql.Open("sqlite", e.dbPath)
				require.NoError(t, err)
				t.Cleanup(func() { _ = db.Close() })
				_, err = db.ExecContext(t.Context(), `ALTER TABLE `+table+` RENAME TO broken`)
				require.NoError(t, err)

				m := e.sync(t)
				assert.True(t, strings.HasPrefix(m.LastError, want), m.LastError)
				assert.Zero(t, e.feed.requestCount())
			})
		}
	})

	t.Run("unknown calendar zone fails the sync", func(t *testing.T) {
		e := newEnv(t)
		e.cal.AddCalendar(calendar.CalendarListEntry{Id: "bad-tz", Summary: "Bad", AccessRole: "owner", TimeZone: "Nowhere/Land"})
		m, err := e.store.CreateMapping(t.Context(), store.Mapping{UserEmail: email,
			ICSURL: redact.Secret(e.feed.URL + feedPath), CalendarID: "bad-tz", CalendarName: "Bad"})
		require.NoError(t, err)
		e.feed.set(vcal(vevent("UID:f@test", "DTSTART:20261207T100000", "DTEND:20261207T110000",
			"RRULE:FREQ=WEEKLY;COUNT=4", "SUMMARY:Float"),
			vevent("UID:f@test", "RECURRENCE-ID:20261214T100000", "DTSTART:20261214T120000",
				"DTEND:20261214T130000", "SUMMARY:Moved")), "")
		require.NoError(t, e.store.Hide(t.Context(), m.ID, filter.Hide{UID: "f@test", Key: "2026-12-21T09:00:00Z"}))

		require.NoError(t, e.syncer.SyncMapping(t.Context(), m.ID))
		got := e.mapping(t, m.ID)
		assert.True(t, strings.HasPrefix(got.LastError, `load calendar time zone "Nowhere/Land": `), got.LastError)
		assert.Empty(t, e.cal.Events("bad-tz"))
	})

	t.Run("no filters keep the 304 skip", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), `"v1"`)
		e.sync(t)
		calls := e.eventCalls()

		m := e.sync(t)
		assert.Equal(t, 1, e.feed.notModifiedCount())
		assert.Equal(t, calls, e.eventCalls())
		assert.Empty(t, m.FiltersHash)
	})

	for _, etag := range []string{`"v1"`, ""} {
		t.Run(fmt.Sprintf("unchanged feed with filters imports nothing again, etag %q", etag), func(t *testing.T) {
			e := newEnv(t)
			e.addRule(t, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "b@"})
			e.hide(t, "series@test", "2026-12-21T09:00:00Z")
			e.feed.set(vcal(single("a@test"), single("b@test"), series), etag)
			first := e.sync(t)
			require.Empty(t, first.LastError)
			require.NotEmpty(t, first.FiltersHash)
			require.Empty(t, e.copies("b@test"))
			imports := e.importCalls()
			require.Positive(t, imports)

			m := e.sync(t)
			assert.Equal(t, imports, e.importCalls(), "no import on the second sync")
			assert.Equal(t, first.FiltersHash, m.FiltersHash)
			if etag != "" {
				assert.Equal(t, 1, e.feed.notModifiedCount())
			}
		})
	}
}

func TestSyncer_Trigger_Rerun(t *testing.T) {
	const wait, tick = 5 * time.Second, 10 * time.Millisecond

	// recv waits for a held feed request, so a regression fails instead of
	// hanging until the package timeout
	recv := func(t *testing.T, ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(wait):
			t.Fatal("no feed request")
		}
	}
	// start runs the loop after its initial sync of a@test and b@test, and
	// holds the feed, so the next sync blocks in its fetch
	start := func(t *testing.T) (e *env, entered <-chan struct{}, release func()) {
		t.Helper()
		e = newEnv(t)
		e.syncer.Interval = time.Hour
		e.feed.set(vcal(single("a@test"), single("b@test")), "")
		e.run(t)
		require.Eventually(t, func() bool { return !e.mapping(t, e.m.ID).LastSync.IsZero() }, wait, tick, "initial sync")
		entered, release = e.feed.hold()
		t.Cleanup(release)
		return e, entered, release
	}

	t.Run("hide during a triggered sync is applied by one rerun", func(t *testing.T) {
		e, entered, release := start(t)
		before := e.feed.requestCount()

		require.True(t, e.syncer.Trigger(e.m.ID))
		recv(t, entered)
		e.hide(t, "b@test", "")
		require.True(t, e.syncer.Trigger(e.m.ID))
		require.True(t, e.syncer.Trigger(e.m.ID))

		// the rerun blocks too, so Pending is seen between the two syncs
		entered2, release2 := e.feed.hold()
		t.Cleanup(release2)
		release()
		recv(t, entered2)
		assert.True(t, e.syncer.Pending(e.m.ID), "pending across the rerun")
		release2()

		require.Eventually(t, func() bool { return !e.syncer.Pending(e.m.ID) }, wait, tick)
		assert.Empty(t, e.copies("b@test"), "applied without a periodic tick")
		assert.Len(t, e.copies("a@test"), 1)
		assert.Equal(t, before+2, e.feed.requestCount(), "exactly one more sync")
		require.Never(t, func() bool { return e.feed.requestCount() != before+2 }, 100*time.Millisecond, tick)
	})

	t.Run("trigger of a queued mapping asks for no rerun", func(t *testing.T) {
		e, entered, release := start(t)
		other := e.addMapping(t, email, "cal-2", feedPath)
		before := e.feed.requestCount()

		require.True(t, e.syncer.Trigger(e.m.ID))
		recv(t, entered) // the loop is busy, so other stays queued
		require.True(t, e.syncer.Trigger(other.ID))
		require.True(t, e.syncer.Trigger(other.ID))
		release()

		require.Eventually(t, func() bool { return !e.syncer.Pending(other.ID) }, wait, tick)
		assert.Equal(t, before+2, e.feed.requestCount(), "one sync of each mapping")
		require.Never(t, func() bool { return e.feed.requestCount() != before+2 }, 100*time.Millisecond, tick)
	})

	t.Run("trigger during a run returns true with a full queue", func(t *testing.T) {
		e, entered, release := start(t)
		require.True(t, e.syncer.Trigger(e.m.ID))
		recv(t, entered)
		for i := range triggerQueue {
			require.True(t, e.syncer.Trigger(fmt.Sprintf("m%d", i)))
		}
		require.False(t, e.syncer.Trigger("extra"), "queue is full")

		assert.True(t, e.syncer.Trigger(e.m.ID))
		assert.Len(t, e.syncer.trigger, triggerQueue, "no queue slot used")
		release()
		require.Eventually(t, func() bool { return !e.syncer.Pending(e.m.ID) }, wait, tick)
	})

	t.Run("delete after the rerun leaves no entry", func(t *testing.T) {
		e, entered, release := start(t)
		before := e.feed.requestCount()
		require.True(t, e.syncer.Trigger(e.m.ID))
		recv(t, entered)
		require.True(t, e.syncer.Trigger(e.m.ID), "rerun requested")

		// the rerun holds the sync mutex in its fetch, so Delete runs after it
		entered2, release2 := e.feed.hold()
		t.Cleanup(release2)
		release()
		recv(t, entered2)
		deleted := make(chan error, 1)
		go func() { deleted <- e.syncer.Delete(t.Context(), e.m.ID) }()
		release2()
		require.NoError(t, <-deleted)

		require.Eventually(t, func() bool {
			e.syncer.pendingMu.Lock()
			defer e.syncer.pendingMu.Unlock()
			return len(e.syncer.pending) == 0
		}, wait, tick)
		assert.Equal(t, before+2, e.feed.requestCount(), "the sync and its rerun")
		assert.Empty(t, e.events())
		_, err := e.store.Mapping(t.Context(), e.m.ID)
		require.ErrorIs(t, err, sql.ErrNoRows)
	})

	t.Run("cancel ends the reruns", func(t *testing.T) {
		e := newEnv(t)
		e.syncer.Interval = time.Hour
		e.feed.set(vcal(single("a@test")), "")
		cancel, done := e.run(t)
		require.Eventually(t, func() bool { return !e.mapping(t, e.m.ID).LastSync.IsZero() }, wait, tick, "initial sync")
		entered, release := e.feed.hold()
		t.Cleanup(release)
		before := e.feed.requestCount()

		require.True(t, e.syncer.Trigger(e.m.ID))
		recv(t, entered)
		require.True(t, e.syncer.Trigger(e.m.ID), "rerun requested")
		cancel()
		release()

		select {
		case <-done:
		case <-time.After(wait):
			t.Fatal("run did not stop")
		}
		assert.False(t, e.syncer.Pending(e.m.ID), "the entry is dropped")
		assert.Equal(t, before+1, e.feed.requestCount(), "no rerun after cancel")
	})
}

func TestSyncer_SyncMapping_Details(t *testing.T) {
	busy := vevent("UID:busy@test", "DTSTART:20261216T090000Z", "DTEND:20261216T100000Z", "SUMMARY:Busy")
	busySeries := vevent("UID:series@test", "DTSTART;TZID=Europe/Berlin:20261207T100000",
		"DTEND;TZID=Europe/Berlin:20261207T110000", "RRULE:FREQ=WEEKLY;COUNT=4", "SUMMARY:Busy")
	const occKey = "2026-12-21T09:00:00Z"

	t.Run("busy event imported with the user's details", func(t *testing.T) {
		e := newEnv(t)
		e.detail(t, filter.Detail{UID: "busy@test", Summary: "Lunch", Location: "Canteen", Description: "with Bob"})
		e.feed.set(vcal(busy, single("a@test")), "")
		m := e.sync(t)
		require.Empty(t, m.LastError)
		assert.NotEmpty(t, m.FiltersHash)

		copies := e.copies("busy@test")
		require.Len(t, copies, 1)
		assert.Equal(t, "Lunch", copies[0].Summary)
		assert.Equal(t, "Canteen", copies[0].Location)
		assert.Equal(t, "with Bob", copies[0].Description)
		assert.Equal(t, "a@test", e.copies("a@test")[0].Summary)
	})

	t.Run("detail saved re-imports an unchanged feed", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(busy), `"v1"`)
		first := e.sync(t)
		require.Equal(t, "Busy", e.copies("busy@test")[0].Summary)

		e.detail(t, filter.Detail{UID: "busy@test", Summary: "Lunch"})
		m := e.sync(t)
		assert.Zero(t, e.feed.notModifiedCount(), "fetched without validators")
		assert.NotEqual(t, first.FiltersHash, m.FiltersHash)
		assert.Equal(t, "Lunch", e.copies("busy@test")[0].Summary)
	})

	t.Run("occurrence detail adds an exception, removing it resets the series", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(busySeries), "")
		e.sync(t)
		copies := e.copies("series@test")
		require.Len(t, copies, 1)
		masterID := copies[0].Id

		e.detail(t, filter.Detail{UID: "series@test", Key: occKey, Summary: "Retro"})
		e.sync(t)
		copies = e.copies("series@test")
		require.Len(t, copies, 2)
		assert.Equal(t, masterID, copies[0].Id, "master kept, no reset")
		assert.Equal(t, "Busy", copies[0].Summary)
		assert.Equal(t, "Retro", copies[1].Summary)
		assert.Equal(t, &calendar.EventDateTime{DateTime: occKey, TimeZone: "Europe/Berlin"}, copies[1].OriginalStartTime)
		assert.Equal(t, masterID, copies[1].RecurringEventId)

		require.NoError(t, e.store.DeleteDetail(t.Context(), e.m.ID, filter.Detail{UID: "series@test", Key: occKey}))
		e.sync(t)
		copies = e.copies("series@test")
		require.Len(t, copies, 1)
		assert.Nil(t, copies[0].OriginalStartTime)
		assert.Equal(t, "Busy", copies[0].Summary)
	})

	t.Run("title rule hides an event by the user's title", func(t *testing.T) {
		e := newEnv(t)
		e.detail(t, filter.Detail{UID: "busy@test", Summary: "Lunch"})
		e.addRule(t, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "lunch"})
		e.feed.set(vcal(busy, single("a@test")), "")
		m := e.sync(t)
		require.Empty(t, m.LastError)
		assert.Empty(t, e.copies("busy@test"))
		assert.Len(t, e.copies("a@test"), 1)
	})

	t.Run("occurrence hide wins over an occurrence detail", func(t *testing.T) {
		e := newEnv(t)
		e.detail(t, filter.Detail{UID: "series@test", Key: occKey, Summary: "Retro"})
		e.hide(t, "series@test", occKey)
		e.feed.set(vcal(busySeries), "")
		e.sync(t)

		copies := e.copies("series@test")
		require.Len(t, copies, 1)
		assert.Equal(t, []string{"RRULE:FREQ=WEEKLY;COUNT=4", "EXDATE:20261221T090000Z"}, copies[0].Recurrence)
	})

	t.Run("rule hides a synthesized override by the user's title", func(t *testing.T) {
		e := newEnv(t)
		e.detail(t, filter.Detail{UID: "series@test", Key: occKey, Summary: "Retro"})
		e.addRule(t, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "retro"})
		e.feed.set(vcal(busySeries), "")
		m := e.sync(t)
		require.Empty(t, m.LastError)

		copies := e.copies("series@test")
		require.Len(t, copies, 1, "no exception copy")
		assert.Equal(t, "Busy", copies[0].Summary)
		assert.Equal(t, []string{"RRULE:FREQ=WEEKLY;COUNT=4", "EXDATE:20261221T090000Z"}, copies[0].Recurrence)
	})

	t.Run("synthesized override of an all-day series", func(t *testing.T) {
		e := newEnv(t)
		e.detail(t, filter.Detail{UID: "trip@test", Key: "2026-12-15", Summary: "Trip"})
		e.feed.set(vcal(vevent("UID:trip@test", "DTSTART;VALUE=DATE:20261208", "DTEND;VALUE=DATE:20261209",
			"RRULE:FREQ=WEEKLY;COUNT=4", "SUMMARY:Busy")), "")
		m := e.sync(t)
		require.Empty(t, m.LastError)

		copies := e.copies("trip@test")
		require.Len(t, copies, 2)
		assert.Equal(t, "Trip", copies[1].Summary)
		assert.Equal(t, &calendar.EventDateTime{Date: "2026-12-15"}, copies[1].OriginalStartTime)
		assert.Equal(t, copies[0].Id, copies[1].RecurringEventId)
	})

	t.Run("synthesized override of a floating series", func(t *testing.T) {
		e := newEnv(t)
		e.detail(t, filter.Detail{UID: "gym@test", Key: "2026-12-14T09:00:00Z", Summary: "Gym"})
		e.feed.set(vcal(vevent("UID:gym@test", "DTSTART:20261207T100000", "DTEND:20261207T110000",
			"RRULE:FREQ=WEEKLY;COUNT=4", "SUMMARY:Busy")), "")
		m := e.sync(t)
		require.Empty(t, m.LastError)

		copies := e.copies("gym@test")
		require.Len(t, copies, 2)
		assert.Equal(t, "Gym", copies[1].Summary)
		assert.Equal(t, &calendar.EventDateTime{DateTime: "2026-12-14T09:00:00Z", TimeZone: "Europe/Berlin"},
			copies[1].OriginalStartTime)
		assert.Equal(t, copies[0].Id, copies[1].RecurringEventId)
	})

	t.Run("invalid detail errors before any fetch", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(busy), "")
		e.detail(t, filter.Detail{UID: "busy@test", Summary: "Lunch\nbreak"})

		m := e.sync(t)
		assert.True(t, strings.HasPrefix(m.LastError, `validate filters: detail "busy@test" "": `), m.LastError)
		assert.Zero(t, e.feed.requestCount())
		assert.Empty(t, e.cal.Calls())
		assert.True(t, m.LastSync.IsZero())
	})
}
