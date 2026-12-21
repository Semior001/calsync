package rest

import (
	"bytes"
	"database/sql"
	"fmt"
	"io/fs"
	"math"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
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

// upload makes a multipart request signed in as email, with the CSRF
// header and content as the "file" field.
func (e *env) upload(t *testing.T, target, email string, content []byte) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile("file", "filters.json")
	require.NoError(t, err)
	_, err = fw.Write(content)
	require.NoError(t, err)
	require.NoError(t, mw.Close())
	r := httptest.NewRequest(http.MethodPost, target, &buf)
	r.Header.Set("Content-Type", mw.FormDataContentType())
	r.AddCookie(&http.Cookie{Name: sessionCookie, Value: e.sessionValue(t, email)})
	r.Header.Set(csrfHeader, e.srv.csrfToken(session{Nonce: "nonce"}))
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
		assert.Contains(t, b, `<a class="button primary" href="/auth/login">Sign in with Google</a>`)
		assert.Equal(t, 1, strings.Count(b, `class="wordmark`), "one wordmark, no header")
		assert.Contains(t, b, "Copy ICS feeds into your Google calendars.")
		assert.Regexp(t, `<svg class="login-sketch"[^>]*aria-hidden="true"`, b, "sketch is decorative")
		assert.NotContains(t, b, `id="mappings"`)
		assert.NotContains(t, b, "hx-headers")
		assert.NotContains(t, b, "Sign out", "no header when signed out")
		assert.NotContains(t, b, `action="/auth/logout"`)
		assert.Contains(t, b, `href="https://github.com/Semior001/calsync/blob/main/docs/privacy-policy.md"`)
		assert.Contains(t, b, `href="https://github.com/Semior001/calsync/blob/main/docs/terms.md"`)
		assert.Contains(t, b, "v-test")
		assert.Equal(t, "DENY", resp.Header.Get("X-Frame-Options"))
	})

	t.Run("signed in without feeds", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		resp := e.do(t, e.req(t, http.MethodGet, "/", testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `<header class="site-header">`)
		assert.Contains(t, b, "<span>"+testEmail+"</span>")
		assert.Contains(t, b, `<form class="logout" method="post" action="/auth/logout">`)
		assert.Contains(t, b, `<button type="submit">Sign out</button>`)
		assert.Contains(t, b, `href="https://github.com/Semior001/calsync/blob/main/docs/privacy-policy.md"`)
		// the empty state is CSS-only, and the add response appends to
		// #mappings out of band, so the table is rendered without rows
		assert.Regexp(t, `<tbody id="mappings">\s*</tbody>`, b)
		assert.Contains(t, b, `<div class="empty">`)
		form := strings.Index(b, `<div id="new-mapping"></div>`)
		list := strings.Index(b, `<div class="list">`)
		empty := strings.Index(b, `<div class="empty">`)
		require.NotEqual(t, -1, form)
		assert.Less(t, form, list, "form slot outside and before the list, so CSS hiding the list keeps it")
		assert.Less(t, form, empty, "form slot outside and before the empty state")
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
		assert.Regexp(t, `<td class="last-sync" title="2026-12-01 10:30:00 UTC">\d+ days ago</td>`, b)
		assert.Contains(t, b, `id="mapping-`+failed.ID+`"`)
		assert.Contains(t, b, "fetch feed: status 500")
		assert.Contains(t, b, `<td class="status">2 events skipped: rejected by Google</td>`)
		assert.Contains(t, b, `<td class="last-sync">never</td>`, "no title when never synced")
		assert.Contains(t, b, `<td class="feed">feeds.example.com</td>`)
		assert.Contains(t, b, "<h1>Your feeds</h1>")
		assert.Contains(t, b, `<div class="empty">`)
		assert.Contains(t, b, `hx-get="/mappings/new" hx-target="#new-mapping" hx-disabled-elt="this">`+spinner+`Add feed</button>`)
		assert.NotContains(t, b, "secret-token", "feed shown by host only")
		assert.NotContains(t, b, "Other user cal")
		assert.Contains(t, b, `hx-headers='{"X-CSRF-Token": "`+e.srv.csrfToken(session{Nonce: "nonce"})+`"}'`)
		assert.Contains(t, b, `name="csrf" value="`+e.srv.csrfToken(session{Nonce: "nonce"})+`"`)
		assert.Contains(t, b, testEmail)
		assert.Contains(t, b, "v-test")
	})

	t.Run("filters link with rule count", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		none := e.mapping(t, testEmail, "cal-none", "No rules")
		two := e.mapping(t, testEmail, "cal-two", "Two rules")
		e.rule(t, two.ID, "Free", true)
		e.rule(t, two.ID, "Off", false)

		resp := e.do(t, e.req(t, http.MethodGet, "/", testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `<a class="button" href="/mappings/`+none.ID+`/filters">Filters</a>`)
		assert.Contains(t, b, `<a class="button" href="/mappings/`+two.ID+`/filters">Filters<span class="badge">2</span></a>`,
			"disabled rules count too")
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
	assert.Contains(t, b, `hx-indicator="find button[type=submit]" hx-disabled-elt="find button[type=submit], find button[type=button]"`,
		"Cancel is disabled too, so it cannot empty the form while the response is on its way; find matches one element, so each button gets its own")
	assert.Contains(t, b, `<h2>Add a feed</h2>`)
	assert.Contains(t, b, `<button type="submit" class="primary">`+spinner+`Add feed</button>`)
	assert.Contains(t, b, `<button type="button" hx-on:click="document.getElementById('new-mapping').replaceChildren()">Cancel</button>`)
	assert.NotContains(t, b, `<label hidden>`, "name field shown while a new calendar is selected")
	assert.Contains(t, b, `hx-on:change="this.form.elements.calendar_name.parentElement.hidden = this.value !== 'new'"`)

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
		assert.Contains(t, b, `class="is-syncing"`)
		assert.Contains(t, b, "Syncing...")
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
		assert.Contains(t, b, `<label hidden>New calendar name`, "name field hidden while an existing calendar is selected")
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
			assert.Contains(t, b, `<p class="form-error" role="alert">`)
			assert.Less(t, strings.Index(b, `class="form-error"`), strings.Index(b, `class="fields"`), "error above the fields")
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
		assert.Contains(t, b, "Syncing...")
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
		assert.Contains(t, b, `<td class="status">Synced</td>`)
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
	tests := []struct {
		path, contentType string
		contains          string // empty for binary files, whose body is not checked
	}{
		{path: "/static/htmx.min.js", contentType: "text/javascript", contains: "var htmx="},
		{path: "/static/style.css", contentType: "text/css", contains: `url("fonts/Geist-Variable.woff2")`},
		{path: "/static/fonts/Geist-Variable.woff2", contentType: "font/woff2"},
		{path: "/static/fonts/OFL.txt", contentType: "text/plain", contains: "SIL Open Font License"},
	}
	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			resp := e.do(t, httptest.NewRequest(http.MethodGet, tt.path, http.NoBody))
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.True(t, strings.HasPrefix(resp.Header.Get("Content-Type"), tt.contentType),
				"content type %q", resp.Header.Get("Content-Type"))
			if tt.contains != "" {
				assert.Contains(t, body(t, resp), tt.contains)
			}
		})
	}
}

func TestServer_StaticIndicatorScope(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	resp := e.do(t, httptest.NewRequest(http.MethodGet, "/static/style.css", http.NoBody))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	css := body(t, resp)

	// a rule on an ancestor's htmx-request lights the spinner on every
	// request of that ancestor, such as a pending row polling its state
	assert.Equal(t, 1, strings.Count(css, "htmx-request"))
	assert.Contains(t, css, "button.htmx-request .spinner {")
}

func TestServer_StaticActionsAligned(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	resp := e.do(t, httptest.NewRequest(http.MethodGet, "/static/style.css", http.NoBody))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	css := body(t, resp)

	// on the baseline the text-less icon button sits higher than "Sync now"
	rule := regexp.MustCompile(`(?m)^\.actions button \{[^}]*\}`).FindString(css)
	require.NotEmpty(t, rule)
	assert.Contains(t, rule, "vertical-align: middle")
}

func TestServer_StaticSpinnerReducedMotion(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	resp := e.do(t, httptest.NewRequest(http.MethodGet, "/static/style.css", http.NoBody))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	css := body(t, resp)

	// a still spinner reads as a hung page; Windows reports reduced motion
	// whenever its animation effects are off
	rules := regexp.MustCompile(`\.spinner \{[^}]*\}`).FindAllString(css, -1)
	require.NotEmpty(t, rules)
	for _, r := range rules {
		assert.NotContains(t, r, "animation: none", r)
	}
}

func TestServer_StaticActionLinkAligned(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	resp := e.do(t, httptest.NewRequest(http.MethodGet, "/static/style.css", http.NoBody))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	css := body(t, resp)

	// the Filters link is an inline-flex control like the buttons, so it
	// needs the same alignment and row height
	rules := regexp.MustCompile(`(?m)^[^{}\n]*\.actions \.button[^{]*\{[^}]*\}`).FindAllString(css, -1)
	require.NotEmpty(t, rules)
	assert.Contains(t, strings.Join(rules, "\n"), "vertical-align: middle")
	assert.Contains(t, strings.Join(rules, "\n"), "height: var(--control-row)")
}

func TestServer_StaticTextContrast(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	resp := e.do(t, httptest.NewRequest(http.MethodGet, "/static/style.css", http.NoBody))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	css := body(t, resp)

	tokens := map[string]string{}
	for _, m := range regexp.MustCompile(`--([a-z-]+):\s*(#[0-9A-Fa-f]{6});`).FindAllStringSubmatch(css, -1) {
		tokens[m[1]] = m[2]
	}
	luminance := func(hex string) float64 {
		var r, g, b int
		_, err := fmt.Sscanf(hex, "#%02x%02x%02x", &r, &g, &b)
		require.NoError(t, err, hex)
		lin := func(c int) float64 {
			v := float64(c) / 255
			if v <= 0.03928 {
				return v / 12.92
			}
			return math.Pow((v+0.055)/1.055, 2.4)
		}
		return 0.2126*lin(r) + 0.7152*lin(g) + 0.0722*lin(b)
	}
	contrast := func(a, b string) float64 {
		la, lb := luminance(a), luminance(b)
		return (max(la, lb) + 0.05) / (min(la, lb) + 0.05)
	}

	// text sits on the page, a panel, an error tint or a week view event;
	// --on-accent only on the accent of primary buttons
	backgrounds := []string{tokens["ground"], tokens["surface"], tokens["error-tint"],
		tokens["event-tint"], tokens["you-tint"], tokens["rule-tint"]}
	decls := regexp.MustCompile(`(?:^|[\s;{])color:\s*([^;}]+)`).FindAllStringSubmatch(css, -1)
	require.NotEmpty(t, decls)
	for _, d := range decls {
		value := strings.TrimSpace(d[1])
		if value == "inherit" || value == "currentColor" {
			continue
		}
		fg, bgs := value, backgrounds
		if name, ok := strings.CutPrefix(value, "var(--"); ok {
			fg = tokens[strings.TrimSuffix(name, ")")]
		}
		if value == "var(--on-accent)" {
			bgs = []string{tokens["accent"], tokens["accent-hover"]}
		}
		for _, bg := range bgs {
			assert.GreaterOrEqual(t, contrast(fg, bg), 4.5, "color %s on %s", value, bg)
		}
	}
}

func TestTemplates_NoHexColors(t *testing.T) {
	// colors come from the style.css tokens, so a palette change reaches
	// the inline svgs too
	files, err := fs.Glob(webFS, "web/*.html")
	require.NoError(t, err)
	require.NotEmpty(t, files)
	for _, f := range files {
		b, err := fs.ReadFile(webFS, f)
		require.NoError(t, err)
		assert.NotRegexp(t, `#[0-9A-Fa-f]{3,6}\b`, string(b), f)
	}
}

const spinner = `<span class="spinner" aria-hidden="true"></span>`

func TestRowTemplate(t *testing.T) {
	tests := map[string]struct {
		row          row
		class, state string
		tail         string // the end of the status cell, when state is not all of it
	}{
		"ok":      {row: row{}, class: "is-ok", state: "Synced"},
		"pending": {row: row{Pending: true, LastError: "old", Note: "n"}, class: "is-syncing", state: spinner + "Syncing..."},
		"busy":    {row: row{Busy: true, Pending: true}, class: "is-busy", state: "busy, try again"},
		"error": {row: row{Error: "could not delete", Busy: true, Pending: true}, class: "is-error", state: `Error<span class="error-info" tabindex="0" title="could not delete"><svg`,
			tail: `<span class="visually-hidden">: could not delete</span></span></td>`},
		"last error": {row: row{LastError: "fetch feed: status 500", Note: "n"}, class: "is-error", state: `Error<span class="error-info" tabindex="0" title="fetch feed: status 500"><svg`,
			tail: `<span class="visually-hidden">: fetch feed: status 500</span></span></td>`},
		"note": {row: row{Note: "2 events skipped"}, class: "is-note", state: "2 events skipped"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			tt.row.ID = "m1"
			var buf bytes.Buffer
			require.NoError(t, pages.ExecuteTemplate(&buf, "row", tt.row))
			b := buf.String()
			assert.Contains(t, b, `<tr id="mapping-m1" class="`+tt.class+`"`)
			if tt.tail == "" {
				tt.tail = `</td>`
			}
			assert.Contains(t, b, `<td class="status">`+tt.state)
			assert.Contains(t, b, tt.tail)
			assert.Contains(t, b, `aria-label="Delete feed"`)
			// CSS draws the state from the tr class on these paths
			assert.Contains(t, b, `<td class="connector" aria-hidden="true"><svg`)
			assert.Contains(t, b, `<path class="line" `)
			assert.Contains(t, b, `<path class="cross" `)
		})
	}

	t.Run("request controls", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, pages.ExecuteTemplate(&buf, "row", row{ID: "m1", Pending: true}))
		b := buf.String()
		// both buttons share the row's lock with its poll, so no request can
		// swap the row out while another one runs; each disables both, so
		// Sync now cannot abort a confirmed Delete
		assert.Contains(t, b, `hx-swap="outerHTML" hx-sync="closest tr:replace" hx-disabled-elt="#mapping-m1 button">`+spinner+`Sync now</button>`)
		assert.Contains(t, b, `hx-sync="closest tr:replace" hx-disabled-elt="#mapping-m1 button">`+spinner+`<svg`,
			"delete aborts and queues the row's polls, so a poll cannot swap out the button mid-delete")
		assert.NotContains(t, b, "hx-indicator", "buttons get htmx-request themselves")
	})

	t.Run("filters link", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, pages.ExecuteTemplate(&buf, "row", row{ID: "m1"}))
		assert.Contains(t, buf.String(), `<a class="button" href="/mappings/m1/filters">Filters</a>`, "no badge without rules")

		buf.Reset()
		require.NoError(t, pages.ExecuteTemplate(&buf, "row", row{ID: "m1", Rules: 2}))
		assert.Contains(t, buf.String(), `<a class="button" href="/mappings/m1/filters">Filters<span class="badge">2</span></a>`)
	})

	t.Run("last sync title", func(t *testing.T) {
		var buf bytes.Buffer
		require.NoError(t, pages.ExecuteTemplate(&buf, "row",
			row{ID: "m1", LastSync: "5 min ago", LastSyncAt: "2026-12-01 10:30:00 UTC"}))
		assert.Contains(t, buf.String(), `<td class="last-sync" title="2026-12-01 10:30:00 UTC">5 min ago</td>`)
	})
}

func TestAgo(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	tests := map[string]struct {
		before time.Duration
		want   string
	}{
		"same time":      {before: 0, want: "just now"},
		"future":         {before: -time.Hour, want: "just now"},
		"under a minute": {before: 59 * time.Second, want: "just now"},
		"one minute":     {before: time.Minute, want: "1 min ago"},
		"minutes":        {before: 42*time.Minute + 30*time.Second, want: "42 min ago"},
		"under an hour":  {before: 59*time.Minute + 59*time.Second, want: "59 min ago"},
		"one hour":       {before: time.Hour, want: "1 h ago"},
		"hours":          {before: 5*time.Hour + 59*time.Minute, want: "5 h ago"},
		"under a day":    {before: 23*time.Hour + 59*time.Minute, want: "23 h ago"},
		"one day":        {before: 24 * time.Hour, want: "1 day ago"},
		"under two days": {before: 47*time.Hour + 59*time.Minute, want: "1 day ago"},
		"two days":       {before: 48 * time.Hour, want: "2 days ago"},
		"many days":      {before: 30*24*time.Hour + time.Hour, want: "30 days ago"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, ago(now.Add(-tt.before), now))
		})
	}
}
