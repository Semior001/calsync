package mirror

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"google.golang.org/api/calendar/v3"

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

	mu     sync.Mutex
	body   string
	etag   string
	status int // overrides the response status when set
}

func (f *feedServer) set(body, etag string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.body, f.etag, f.status = body, etag, 0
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
}

func newEnv(t *testing.T) *env {
	t.Helper()

	feed := &feedServer{}
	feed.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		feed.mu.Lock()
		defer feed.mu.Unlock()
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
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", feed.etag)
		}
		_, _ = fmt.Fprint(w, feed.body)
	}))
	t.Cleanup(feed.Close)

	tok := &tokenServer{status: http.StatusOK, body: `{"access_token":"access","token_type":"Bearer","expires_in":3600}`}
	tok.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok.mu.Lock()
		defer tok.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(tok.status)
		_, _ = fmt.Fprint(w, tok.body)
	}))
	t.Cleanup(tok.Close)

	cal := gcaltest.NewServer(t, 0)
	cal.AddCalendar(calendar.CalendarListEntry{Id: calID, Summary: "Feed", AccessRole: "owner", TimeZone: "Europe/Berlin"})

	st, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "calsync.db"))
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
	})
	return &env{store: st, cal: cal, feed: feed, token: tok, syncer: s, m: m}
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
		assert.Equal(t, "a@test", events[0].ICalUID)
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
		assert.Equal(t, calls, e.eventCalls(), "no event calls on 304")
		assert.Empty(t, m.LastError)
		assert.Equal(t, `"v1"`, m.ETag)
		assert.Equal(t, first.ContentHash, m.ContentHash)
		assert.False(t, m.LastSync.Before(first.LastSync))
	})

	t.Run("same hash skips without parsing", func(t *testing.T) {
		e := newEnv(t)
		const body = "not a calendar"
		sum := sha256.Sum256([]byte(body))
		require.NoError(t, e.store.RecordSync(t.Context(), e.m.ID, store.SyncState{ContentHash: hex.EncodeToString(sum[:]), LastSync: time.Now()}))
		e.feed.set(body, "")

		m := e.sync(t)
		assert.Empty(t, m.LastError, "unparseable body with a known hash is not parsed")
		assert.Zero(t, e.eventCalls())
	})

	t.Run("unchanged feed keeps the skip note", func(t *testing.T) {
		e := newEnv(t)
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "a@test", Summary: "Mine"})
		e.feed.set(vcal(single("a@test")), `"v1"`)
		require.Equal(t, "1 events skipped: UID already in calendar", e.sync(t).LastError)
		assert.Equal(t, "1 events skipped: UID already in calendar", e.sync(t).LastError)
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
		assert.Equal(t, "a@test", events[0].ICalUID)
	})

	t.Run("untagged event with same uid skipped and untouched", func(t *testing.T) {
		e := newEnv(t)
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "a@test", Summary: "Mine", Start: &calendar.EventDateTime{Date: "2026-12-01"}})
		e.feed.set(vcal(single("a@test"), single("b@test")), "")

		m := e.sync(t)
		assert.Equal(t, "1 events skipped: UID already in calendar", m.LastError)
		mine := e.byUID("a@test")
		require.Len(t, mine, 1)
		assert.Equal(t, "Mine", mine[0].Summary)
		assert.Empty(t, tagOf(mine[0]))
		assert.Len(t, e.byUID("b@test"), 1)
	})

	t.Run("untagged event with other uid untouched", func(t *testing.T) {
		e := newEnv(t)
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "other@test", Summary: "Mine"})
		e.feed.set(vcal(single("a@test")), "")
		e.sync(t)
		e.feed.set(vcal(single("b@test")), "")
		e.sync(t)

		assert.Len(t, e.byUID("other@test"), 1)
		assert.Empty(t, e.byUID("a@test"))
		assert.Len(t, e.byUID("b@test"), 1)
	})

	t.Run("cancelled master deleted", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), series, seriesOverride), "")
		e.sync(t)
		require.Len(t, e.byUID("series@test"), 2)

		cancelled := strings.Replace(series, "SUMMARY:Series", "STATUS:CANCELLED", 1)
		e.feed.set(vcal(single("a@test"), cancelled, seriesOverride), "")
		m := e.sync(t)
		assert.Empty(t, m.LastError)
		assert.Empty(t, e.byUID("series@test"))
		assert.Len(t, e.byUID("a@test"), 1)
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
		assert.Equal(t, "a@test", events[0].ICalUID)
	})

	t.Run("override removed from feed re-imports the series without it", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(series, seriesOverride), "")
		e.sync(t)
		require.Len(t, e.events(), 2)

		e.feed.set(vcal(series), "")
		m := e.sync(t)
		assert.Empty(t, m.LastError)
		events := e.events()
		require.Len(t, events, 1)
		assert.Nil(t, events[0].OriginalStartTime)
		assert.Equal(t, "Series", events[0].Summary)
	})

	t.Run("master skipped by the guard skips its overrides", func(t *testing.T) {
		e := newEnv(t)
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "series@test", Summary: "Mine"})
		e.feed.set(vcal(series, seriesOverride, single("a@test")), "")

		m := e.sync(t)
		assert.Equal(t, "1 events skipped: UID already in calendar", m.LastError)
		mine := e.byUID("series@test")
		require.Len(t, mine, 1)
		assert.Equal(t, "Mine", mine[0].Summary)
		assert.Len(t, e.byUID("a@test"), 1)
	})

	t.Run("event of another mapping with same uid skipped", func(t *testing.T) {
		e := newEnv(t)
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "a@test", Summary: "Other",
			ExtendedProperties: &calendar.EventExtendedProperties{Private: map[string]string{"calsync-mapping": "other"}}})
		e.feed.set(vcal(single("a@test")), "")

		assert.Equal(t, "1 events skipped: UID already in calendar", e.sync(t).LastError)
		assert.Equal(t, "Other", e.byUID("a@test")[0].Summary)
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

	t.Run("stored error contains no ics url or token", func(t *testing.T) {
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
	})

	t.Run("calendar api error stored", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.cal.Fail(http.MethodPost, "/calendar/v3/calendars/"+calID+"/events/import", http.StatusForbidden)

		m := e.sync(t)
		assert.Contains(t, m.LastError, "import master: import event a@test: ")
		assert.Empty(t, m.ContentHash, "hash not stored, so the next run retries")
	})

	t.Run("mapping deleted between listing and sync is skipped", func(t *testing.T) {
		e := newEnv(t)
		require.NoError(t, e.store.DeleteMapping(t.Context(), e.m.ID))
		require.NoError(t, e.syncer.SyncMapping(t.Context(), e.m.ID))
		assert.Empty(t, e.cal.Calls())
	})
}

func TestSyncer_Delete(t *testing.T) {
	t.Run("purges only its tagged events, then the row, and clears pending", func(t *testing.T) {
		e := newEnv(t)
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "mine@test"})
		e.cal.AddEvent(calID, calendar.Event{ICalUID: "other@test",
			ExtendedProperties: &calendar.EventExtendedProperties{Private: map[string]string{"calsync-mapping": "other"}}})
		e.feed.set(vcal(single("a@test"), series, seriesOverride), "")
		e.sync(t)
		require.Len(t, e.events(), 5)
		e.syncer.pending[e.m.ID] = true

		require.NoError(t, e.syncer.Delete(t.Context(), e.m.ID))
		events := e.events()
		require.Len(t, events, 2)
		assert.Equal(t, "mine@test", events[0].ICalUID)
		assert.Equal(t, "other@test", events[1].ICalUID)
		_, err := e.store.Mapping(t.Context(), e.m.ID)
		require.ErrorContains(t, err, "no rows")
		assert.False(t, e.syncer.pending[e.m.ID])
	})

	t.Run("purge failure keeps the row", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.sync(t)
		id := e.events()[0].Id
		e.cal.Fail(http.MethodDelete, "/calendar/v3/calendars/"+calID+"/events/"+id, http.StatusInternalServerError)

		err := e.syncer.Delete(t.Context(), e.m.ID)
		require.ErrorContains(t, err, "purge events: delete a@test: ")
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
		require.ErrorIs(t, e.syncer.Delete(t.Context(), e.m.ID), errAccessRevoked)
		_, err := e.store.Mapping(t.Context(), e.m.ID)
		require.NoError(t, err)
	})
}
