package rest

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/calendar/v3"

	"github.com/Semior001/calsync/internal/store"
)

const (
	otherEmail = "other@example.com"
	feedURL    = "https://feeds.example.com/private/secret-token.ics"
)

// req makes a request signed in as email, with the CSRF header on
// requests that change state and form as the body.
func (e *env) req(t *testing.T, method, target, email string, form url.Values) *http.Request {
	t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: e.sessionValue(t, email)})
	if method != http.MethodGet {
		r.Header.Set(csrfHeader, e.srv.csrfToken(session{Nonce: "nonce"}))
	}
	return r
}

// fillQueue triggers syncs of made-up mappings until the queue is full.
func (e *env) fillQueue() {
	i := 0
	for e.srv.Syncer.Trigger(fmt.Sprintf("filler-%d", i)) {
		i++
	}
}

// users stores both test users with a refresh token.
func (e *env) users(t *testing.T) {
	t.Helper()
	require.NoError(t, e.store.UpsertUser(t.Context(), testEmail, "refresh-1"))
	require.NoError(t, e.store.UpsertUser(t.Context(), otherEmail, "refresh-2"))
}

func (e *env) mapping(t *testing.T, email, calID, calName string) store.Mapping {
	t.Helper()
	m, err := e.store.CreateMapping(t.Context(), store.Mapping{
		UserEmail: email, ICSURL: feedURL, CalendarID: calID, CalendarName: calName,
	})
	require.NoError(t, err)
	return m
}

func TestServer_Index(t *testing.T) {
	t.Run("signed out shows login", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		resp := e.do(t, httptest.NewRequest(http.MethodGet, "/", http.NoBody))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `href="/auth/login"`)
		assert.NotContains(t, b, `id="mappings"`)
		assert.NotContains(t, b, "hx-headers")
		assert.Equal(t, "DENY", resp.Header.Get("X-Frame-Options"))
	})

	t.Run("lists own mappings", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		synced := e.mapping(t, testEmail, "cal-synced", "Synced cal")
		require.NoError(t, e.store.RecordSync(t.Context(), synced.ID, store.SyncState{
			LastSync: time.Date(2026, 12, 1, 10, 30, 0, 0, time.UTC), Note: "2 events skipped: rejected by Google",
		}))
		failed := e.mapping(t, testEmail, "cal-failed", "Failed cal")
		require.NoError(t, e.store.RecordError(t.Context(), failed.ID, "fetch feed: status 500"))
		e.mapping(t, otherEmail, "cal-other", "Other user cal")

		resp := e.do(t, e.req(t, http.MethodGet, "/", testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)

		assert.Contains(t, b, `id="mapping-`+synced.ID+`"`)
		assert.Contains(t, b, "Synced cal")
		assert.Contains(t, b, "2026-12-01 10:30:00 UTC")
		assert.Contains(t, b, `id="mapping-`+failed.ID+`"`)
		assert.Contains(t, b, "fetch feed: status 500")
		assert.Contains(t, b, `<span class="error">2 events skipped: rejected by Google</span>`)
		assert.Contains(t, b, "never")
		assert.Contains(t, b, "<td>feeds.example.com</td>")
		assert.NotContains(t, b, "secret-token", "feed shown by host only")
		assert.NotContains(t, b, "Other user cal")
		assert.Contains(t, b, `hx-headers='{"X-CSRF-Token": "`+e.srv.csrfToken(session{Nonce: "nonce"})+`"}'`)
		assert.Contains(t, b, `name="csrf" value="`+e.srv.csrfToken(session{Nonce: "nonce"})+`"`)
		assert.Contains(t, b, testEmail)
		assert.Contains(t, b, "v-test")
	})
}

func TestServer_NewForm(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	e.users(t)
	e.cal.AddCalendar(calendar.CalendarListEntry{Id: "primary-cal", Summary: "Me", Primary: true, AccessRole: "owner"})
	e.cal.AddCalendar(calendar.CalendarListEntry{Id: "work-cal", Summary: "Work", AccessRole: "writer"})
	e.cal.AddCalendar(calendar.CalendarListEntry{Id: "holidays", Summary: "Holidays", AccessRole: "reader"})
	e.cal.AddCalendar(calendar.CalendarListEntry{Id: "used-cal", Summary: "Used", AccessRole: "owner"})
	e.mapping(t, otherEmail, "used-cal", "Used")

	resp := e.do(t, e.req(t, http.MethodGet, "/mappings/new", testEmail, nil))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	b := body(t, resp)

	assert.Contains(t, b, `<option value="new" selected>New calendar...</option>`)
	assert.Contains(t, b, `<option value="primary-cal">Me (primary, not recommended)</option>`)
	assert.Contains(t, b, `<option value="work-cal">Work</option>`)
	assert.Contains(t, b, `<option value="used-cal" disabled>Used (in use)</option>`)
	assert.NotContains(t, b, "Holidays", "read-only calendars are not offered")
	assert.Contains(t, b, `name="calendar_name"`)
	assert.Contains(t, b, "dedicated calendar")

	t.Run("google error shown in form", func(t *testing.T) {
		e.cal.Fail(http.MethodGet, "/calendar/v3/users/me/calendarList", http.StatusInternalServerError)
		resp := e.do(t, e.req(t, http.MethodGet, "/mappings/new", testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, body(t, resp), "Could not load your calendars")
	})
}

func TestServer_CreateMapping(t *testing.T) {
	post := func(t *testing.T, e *env, form url.Values) string {
		t.Helper()
		resp := e.do(t, e.req(t, http.MethodPost, "/mappings", testEmail, form))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return body(t, resp)
	}
	newEnvWithCalendars := func(t *testing.T) *env {
		t.Helper()
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		e.cal.AddCalendar(calendar.CalendarListEntry{Id: testEmail, Summary: "Me", Primary: true, AccessRole: "owner", TimeZone: "Asia/Almaty"})
		e.cal.AddCalendar(calendar.CalendarListEntry{Id: "work-cal", Summary: "Work", AccessRole: "writer"})
		e.cal.AddCalendar(calendar.CalendarListEntry{Id: "holidays", Summary: "Holidays", AccessRole: "reader"})
		return e
	}

	t.Run("existing calendar", func(t *testing.T) {
		e := newEnvWithCalendars(t)
		b := post(t, e, url.Values{"url": {feedURL}, "calendar": {"work-cal"}})

		ms, err := e.store.UserMappings(t.Context(), testEmail)
		require.NoError(t, err)
		require.Len(t, ms, 1)
		assert.Equal(t, "work-cal", ms[0].CalendarID)
		assert.Equal(t, "Work", ms[0].CalendarName)
		assert.Equal(t, feedURL, string(ms[0].ICSURL))
		assert.True(t, e.srv.Syncer.Pending(ms[0].ID), "first sync triggered")

		assert.Contains(t, b, `hx-swap-oob="beforeend:#mappings"`)
		assert.Contains(t, b, `id="mapping-`+ms[0].ID+`"`)
		assert.Contains(t, b, "syncing...")
		assert.NotContains(t, b, "<form", "form closed")
		assert.NotContains(t, b, "secret-token")
		assert.Equal(t, []string{"Bearer access-refresh-1"}, lo.Uniq(e.cal.Tokens()), "calls use the user's own token")
	})

	t.Run("full queue shows busy on the new row", func(t *testing.T) {
		e := newEnvWithCalendars(t)
		e.fillQueue()
		b := post(t, e, url.Values{"url": {feedURL}, "calendar": {"work-cal"}})

		ms, err := e.store.UserMappings(t.Context(), testEmail)
		require.NoError(t, err)
		require.Len(t, ms, 1, "mapping saved; the next tick syncs it")
		assert.Contains(t, b, "busy, try again")
		assert.NotContains(t, b, "hx-trigger")
	})

	t.Run("new calendar", func(t *testing.T) {
		e := newEnvWithCalendars(t)
		post(t, e, url.Values{"url": {"webcal://feeds.example.com/a.ics"}, "calendar": {"new"}, "calendar_name": {" Team feed "}})

		ms, err := e.store.UserMappings(t.Context(), testEmail)
		require.NoError(t, err)
		require.Len(t, ms, 1)
		assert.Equal(t, "Team feed", ms[0].CalendarName)
		cal := e.cal.Calendar(ms[0].CalendarID)
		require.NotNil(t, cal, "calendar created in google")
		assert.Equal(t, "Team feed", cal.Summary)
		assert.Equal(t, "Asia/Almaty", cal.TimeZone, "zone of the primary calendar")
	})

	t.Run("new calendar deleted when the feed cannot be saved", func(t *testing.T) {
		e := newEnvWithCalendars(t)
		db, err := sql.Open("sqlite", e.dbPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		_, err = db.ExecContext(t.Context(), `CREATE TRIGGER fail_insert BEFORE INSERT ON mappings
			BEGIN SELECT RAISE(ABORT, 'disk full'); END`)
		require.NoError(t, err)

		b := post(t, e, url.Values{"url": {feedURL}, "calendar": {"new"}, "calendar_name": {"Team feed"}})
		assert.Contains(t, b, "Could not save the feed")
		cals := lo.Filter(e.cal.Calls(), func(c string, _ int) bool { return strings.HasPrefix(c, "DELETE /calendar/v3/calendars/") })
		require.Len(t, cals, 1, "the new calendar is deleted")
		id := strings.TrimPrefix(cals[0], "DELETE /calendar/v3/calendars/")
		assert.Contains(t, id, "@group.calendar.google.com")
		assert.Nil(t, e.cal.Calendar(id))
	})

	t.Run("google failures shown in form", func(t *testing.T) {
		const noToken = "no-token@example.com"
		tests := map[string]struct {
			email string
			setup func(e *env)
			form  url.Values
			want  string
		}{
			"no stored token": {
				email: noToken,
				setup: func(e *env) { e.srv.Allowed = append(e.srv.Allowed, noToken) },
				form:  url.Values{"url": {feedURL}, "calendar": {"work-cal"}},
				want:  "Could not reach Google Calendar, sign in again.",
			},
			"create calendar fails": {
				setup: func(e *env) { e.cal.Fail(http.MethodPost, "/calendar/v3/calendars", http.StatusInternalServerError) },
				form:  url.Values{"url": {feedURL}, "calendar": {"new"}, "calendar_name": {"Team"}},
				want:  "Could not create the calendar, try again.",
			},
			"list calendars fails": {
				setup: func(e *env) {
					e.cal.Fail(http.MethodGet, "/calendar/v3/users/me/calendarList", http.StatusInternalServerError)
				},
				form: url.Values{"url": {feedURL}, "calendar": {"work-cal"}},
				want: "Could not load your calendars, try again.",
			},
		}
		for name, tt := range tests {
			t.Run(name, func(t *testing.T) {
				e := newEnvWithCalendars(t)
				tt.setup(e)
				email := lo.CoalesceOrEmpty(tt.email, testEmail)
				resp := e.do(t, e.req(t, http.MethodPost, "/mappings", email, tt.form))
				require.Equal(t, http.StatusOK, resp.StatusCode)
				assert.Contains(t, body(t, resp), tt.want)
				ms, err := e.store.UserMappings(t.Context(), email)
				require.NoError(t, err)
				assert.Empty(t, ms)
			})
		}
	})

	t.Run("calendar already used", func(t *testing.T) {
		e := newEnvWithCalendars(t)
		e.mapping(t, otherEmail, "work-cal", "Work")
		b := post(t, e, url.Values{"url": {feedURL}, "calendar": {"work-cal"}})

		assert.Contains(t, b, "already used by another feed")
		assert.Contains(t, b, `value="`+feedURL+`"`, "input kept")
		ms, err := e.store.UserMappings(t.Context(), testEmail)
		require.NoError(t, err)
		assert.Empty(t, ms)
	})

	tests := map[string]struct {
		form url.Values
		want string
	}{
		"empty url":          {form: url.Values{"calendar": {"work-cal"}}, want: "must be an http, https or webcal URL"},
		"ftp url":            {form: url.Values{"url": {"ftp://feeds.example.com/a.ics"}, "calendar": {"work-cal"}}, want: "must be an http, https or webcal URL"},
		"no host":            {form: url.Values{"url": {"https://"}, "calendar": {"work-cal"}}, want: "must be an http, https or webcal URL"},
		"not a url":          {form: url.Values{"url": {"feeds example"}, "calendar": {"work-cal"}}, want: "must be an http, https or webcal URL"},
		"new without name":   {form: url.Values{"url": {feedURL}, "calendar": {"new"}}, want: "Enter a name"},
		"read-only calendar": {form: url.Values{"url": {feedURL}, "calendar": {"holidays"}}, want: "Choose a calendar you can write to"},
		"unknown calendar":   {form: url.Values{"url": {feedURL}, "calendar": {"nope"}}, want: "Choose a calendar you can write to"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			e := newEnvWithCalendars(t)
			b := post(t, e, tt.form)
			assert.Contains(t, b, `<p class="error">`)
			assert.Contains(t, b, tt.want)
			assert.Contains(t, b, `<option value="work-cal"`, "form re-rendered with calendars")
			lists := lo.Filter(e.cal.Calls(), func(c string, _ int) bool { return strings.HasPrefix(c, "GET /calendar/v3/users/me/calendarList") })
			assert.Len(t, lists, 1, "calendars listed once")
			ms, err := e.store.UserMappings(t.Context(), testEmail)
			require.NoError(t, err)
			assert.Empty(t, ms)
		})
	}
}

func tagged(uid, mappingID string) calendar.Event {
	return calendar.Event{
		ICalUID:            uid,
		Summary:            uid,
		ExtendedProperties: &calendar.EventExtendedProperties{Private: map[string]string{"calsync-mapping": mappingID}},
	}
}

func TestServer_DeleteMapping(t *testing.T) {
	t.Run("removes tagged events and row", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		e.cal.AddCalendar(calendar.CalendarListEntry{Id: "feed-cal", Summary: "Feed", AccessRole: "owner"})
		m := e.mapping(t, testEmail, "feed-cal", "Feed")
		e.cal.AddEvent("feed-cal", tagged("a@feed", m.ID))
		e.cal.AddEvent("feed-cal", tagged("b@feed", m.ID))
		e.cal.AddEvent("feed-cal", calendar.Event{ICalUID: "own@me", Summary: "own"})

		resp := e.do(t, e.req(t, http.MethodDelete, "/mappings/"+m.ID, testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Empty(t, body(t, resp))

		evs := e.cal.Events("feed-cal")
		require.Len(t, evs, 1)
		assert.Equal(t, "own@me", evs[0].ICalUID)
		_, err := e.store.Mapping(t.Context(), m.ID)
		require.ErrorIs(t, err, sql.ErrNoRows)
	})

	t.Run("purge failure keeps the row", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		e.cal.AddCalendar(calendar.CalendarListEntry{Id: "feed-cal", Summary: "Feed", AccessRole: "owner"})
		m := e.mapping(t, testEmail, "feed-cal", "Feed")
		e.cal.AddEvent("feed-cal", tagged("a@feed", m.ID))
		e.cal.Fail(http.MethodGet, "/calendar/v3/calendars/feed-cal/events", http.StatusInternalServerError)

		resp := e.do(t, e.req(t, http.MethodDelete, "/mappings/"+m.ID, testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `id="mapping-`+m.ID+`"`)
		assert.Contains(t, b, "Could not delete the imported events")

		_, err := e.store.Mapping(t.Context(), m.ID)
		require.NoError(t, err)
		assert.Len(t, e.cal.Events("feed-cal"), 1)
	})

	t.Run("revoked access asks to sign in", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		m := e.mapping(t, testEmail, "feed-cal", "Feed")
		e.google.revoked = true

		resp := e.do(t, e.req(t, http.MethodDelete, "/mappings/"+m.ID, testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, "sign in again to delete")
		assert.NotContains(t, b, "try again")
		_, err := e.store.Mapping(t.Context(), m.ID)
		require.NoError(t, err)
	})
}

func TestServer_SyncMapping(t *testing.T) {
	t.Run("pending row polls itself", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		m := e.mapping(t, testEmail, "feed-cal", "Feed")

		resp := e.do(t, e.req(t, http.MethodPost, "/mappings/"+m.ID+"/sync", testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `hx-get="/mappings/`+m.ID+`" hx-trigger="every 2s"`)
		assert.Contains(t, b, "syncing...")
		assert.True(t, e.srv.Syncer.Pending(m.ID))

		resp = e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID, testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, body(t, resp), `hx-trigger="every 2s"`, "row keeps polling while pending")
	})

	t.Run("full queue shows busy", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		m := e.mapping(t, testEmail, "feed-cal", "Feed")
		e.fillQueue()

		resp := e.do(t, e.req(t, http.MethodPost, "/mappings/"+m.ID+"/sync", testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, "busy, try again")
		assert.NotContains(t, b, "hx-trigger")
		assert.False(t, e.srv.Syncer.Pending(m.ID))
	})

	t.Run("synced row stops polling", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		m := e.mapping(t, testEmail, "feed-cal", "Feed")

		resp := e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID, testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.NotContains(t, b, "hx-trigger")
		assert.Contains(t, b, "<span>ok</span>")
	})
}

func TestServer_OtherUsersMapping(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	e.users(t)
	m := e.mapping(t, otherEmail, "feed-cal", "Feed")
	e.cal.AddEvent("feed-cal", tagged("a@feed", m.ID))

	tests := map[string]struct{ method, path string }{
		"get":     {method: http.MethodGet, path: "/mappings/" + m.ID},
		"sync":    {method: http.MethodPost, path: "/mappings/" + m.ID + "/sync"},
		"delete":  {method: http.MethodDelete, path: "/mappings/" + m.ID},
		"missing": {method: http.MethodGet, path: "/mappings/nope"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			resp := e.do(t, e.req(t, tt.method, tt.path, testEmail, nil))
			assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		})
	}

	_, err := e.store.Mapping(t.Context(), m.ID)
	require.NoError(t, err, "mapping kept")
	assert.Len(t, e.cal.Events("feed-cal"), 1, "events kept")
	assert.False(t, e.srv.Syncer.Pending(m.ID), "no sync triggered")
}

func TestServer_OwnMappingStoreError(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	require.NoError(t, e.store.Close())
	resp := e.do(t, e.req(t, http.MethodGet, "/mappings/some-id", testEmail, nil))
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
}

func TestServer_Static(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	tests := map[string]string{
		"/static/htmx.min.js": "var htmx=",
		"/static/style.css":   "htmx-indicator",
	}
	for path, want := range tests {
		t.Run(path, func(t *testing.T) {
			resp := e.do(t, httptest.NewRequest(http.MethodGet, path, http.NoBody))
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Contains(t, body(t, resp), want)
		})
	}
}

func TestServer_StaticIndicatorScope(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	resp := e.do(t, httptest.NewRequest(http.MethodGet, "/static/style.css", http.NoBody))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	// a descendant selector lights the indicator on every request of an
	// ancestor, such as a pending row polling its state
	assert.NotRegexp(t, `\.htmx-request\s+\.htmx-indicator`, body(t, resp))
}
