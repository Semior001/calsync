package rest

import (
	"bytes"
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/calendar/v3"

	"github.com/Semior001/calsync/internal/filter"
	"github.com/Semior001/calsync/internal/ics"
	"github.com/Semior001/calsync/internal/mirror"
	"github.com/Semior001/calsync/internal/redact"
	"github.com/Semior001/calsync/internal/store"
)

// filtersFeed is a feed of the week from Monday 2026-12-14 in Berlin: a
// daily standup, a free lunch, a two-day all-day offsite and a noise event.
const filtersFeed = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//calsync//test//EN\r\n" +
	"BEGIN:VEVENT\r\nUID:standup@test\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=Europe/Berlin:20261214T090000\r\n" +
	"DTEND;TZID=Europe/Berlin:20261214T091500\r\nRRULE:FREQ=DAILY;COUNT=5\r\nSUMMARY:Standup\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:lunch@test\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261215T113000Z\r\n" +
	"DTEND:20261215T123000Z\r\nTRANSP:TRANSPARENT\r\nSUMMARY:Lunch\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:offsite@test\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;VALUE=DATE:20261216\r\n" +
	"DTEND;VALUE=DATE:20261218\r\nSUMMARY:Offsite\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:noise@test\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261216T130000Z\r\n" +
	"DTEND:20261216T140000Z\r\nSUMMARY:Noise\r\nEND:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

// filtersMapping stores a mapping of email to a feed served by a test
// server, which answers with status, and its Berlin calendar.
func (e *env) filtersMapping(t *testing.T, email string, status *atomic.Int32) store.Mapping {
	t.Helper()
	return e.feedMapping(t, email, filtersFeed, status)
}

// feedMapping is filtersMapping with the feed body cal.
func (e *env) feedMapping(t *testing.T, email, cal string, status *atomic.Int32) store.Mapping {
	t.Helper()
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if s := int(status.Load()); s != 0 {
			w.WriteHeader(s)
			return
		}
		_, _ = w.Write([]byte(cal))
	}))
	t.Cleanup(feed.Close)
	e.cal.AddCalendar(calendar.CalendarListEntry{Id: "feed-cal", Summary: "Feed", AccessRole: "owner",
		TimeZone: "Europe/Berlin"})
	m, err := e.store.CreateMapping(t.Context(), store.Mapping{
		UserEmail: email, ICSURL: redact.Secret(feed.URL + "/private/secret-token.ics"),
		CalendarID: "feed-cal", CalendarName: "Feed",
	})
	require.NoError(t, err)
	return m
}

func (e *env) rule(t *testing.T, mappingID, name string, enabled bool, conds ...filter.Condition) filter.Rule {
	t.Helper()
	r, err := e.store.SaveRule(t.Context(), filter.Rule{MappingID: mappingID, Name: name, Enabled: enabled,
		Match: filter.MatchAll, Conditions: conds})
	require.NoError(t, err)
	return r
}

// breakTable renames a store table, so the queries on it fail.
func (e *env) breakTable(t *testing.T, table string) {
	t.Helper()
	db, err := sql.Open("sqlite", e.dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), `ALTER TABLE `+table+` RENAME TO `+table+`_broken`)
	require.NoError(t, err)
}

func TestServer_Filters(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	e.users(t)
	var status atomic.Int32
	m := e.filtersMapping(t, testEmail, &status)
	noise := e.rule(t, m.ID, "Noise", true, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "noise"})
	free := e.rule(t, m.ID, "Free", false,
		filter.Condition{Field: filter.FieldShow, Op: filter.OpIs, Value: filter.ShowFree},
		filter.Condition{Field: filter.FieldLength, Op: filter.OpAtLeast, Value: "60"})
	require.NoError(t, e.store.Hide(t.Context(), m.ID, filter.Hide{UID: "standup@test", Key: "2026-12-15T08:00:00Z"}))
	path := "/mappings/" + m.ID + "/filters"
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)

	t.Run("rules and week", func(t *testing.T) {
		resp := e.do(t, e.req(t, http.MethodGet, path+"?week=2026-12-16", testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)

		assert.Contains(t, b, `<h1>Filters</h1>`)
		assert.Contains(t, b, `<span class="host">127.0.0.1</span>`)
		assert.NotContains(t, b, "secret-token")

		// rule rows
		assert.Contains(t, b, `href="/mappings/`+m.ID+`/rules/new"`)
		assert.Contains(t, b, `value="true" checked hx-post="/mappings/`+m.ID+`/rules/`+noise.ID+`/enabled"`)
		assert.Contains(t, b, `value="true" hx-post="/mappings/`+m.ID+`/rules/`+free.ID+`/enabled"`, "disabled rule unchecked")
		assert.Contains(t, b, `<span class="rule-name">Noise</span><span class="rule-summary">Title contains &#34;noise&#34;</span>`)
		assert.Contains(t, b, `<span class="rule-summary">Shown as free and length is at least 1 h</span>`)
		assert.Equal(t, 2, strings.Count(b, "Matches 1 event this week"), "the disabled rule is counted too")
		assert.Contains(t, b, `href="/mappings/`+m.ID+`/rules/`+free.ID+`">Edit</a>`)

		// export and import
		assert.Contains(t, b, `<a class="button" href="/mappings/`+m.ID+`/filters/export" download>`)
		assert.Contains(t, b, `<form class="import-form" hx-post="/mappings/`+m.ID+`/filters/import" hx-encoding="multipart/form-data" hx-target="#import-error" hx-swap="outerHTML" hx-indicator="find button[type=submit]">`)
		assert.Contains(t, b, `<input type="file" id="import-file" name="file" accept=".json,application/json" required>`)
		assert.Contains(t, b, `<div id="import-error"></div>`)

		// navigation
		assert.Contains(t, b, `<span class="week-label">14 - 20 Dec 2026</span>`)
		assert.Contains(t, b, `href="/mappings/`+m.ID+`/filters?week=2026-12-07" aria-label="Previous week"`)
		assert.Contains(t, b, `href="/mappings/`+m.ID+`/filters?week=2026-12-21" aria-label="Next week"`)
		assert.Contains(t, b, `href="/mappings/`+m.ID+`/filters">Today</a>`)

		// week grid
		assert.Contains(t, b, `<div class="week-grid" style="--hours: 10; --shown-hours: 10; --shown-skip: 0">`)
		assert.Contains(t, b, `<label class="ev is-shown ev-short" style="--top: 1; --len: 0.25">`+
			"\n"+`<input type="checkbox" name="event" value="standup@test|2026-12-14T08:00:00Z" class="visually-hidden recurring">`)
		assert.Contains(t, b, `<label class="ev is-manual ev-short" style="--top: 1; --len: 0.25">`+
			"\n"+`<input type="checkbox" name="event" value="standup@test|2026-12-15T08:00:00Z" class="visually-hidden recurring hidden-by-you">`)
		assert.Contains(t, b, `value="lunch@test|" class="visually-hidden">`)
		assert.Contains(t, b, `<span class="ev-time">12:30-13:30</span>`)
		assert.Contains(t, b, `<label class="ev is-shown" style="grid-column: 4 / span 2; grid-row: 1; --shown-lane: 1">`)
		assert.Contains(t, b, `<button type="button" class="ev is-rule" title="Hidden by rule Noise" hx-sync="this:drop" `+
			`hx-get="/mappings/`+m.ID+`/details?event=noise%40test%7C&amp;week=2026-12-14"`)
		assert.NotContains(t, b, `value="noise@test|`, "rule-hidden events have no checkbox")
		assert.Contains(t, b, `<input type="checkbox" id="show-hidden" checked hx-preserve="true"`)
		assert.Contains(t, b, `hx-post="/mappings/`+m.ID+`/hides?week=2026-12-14"`)
	})

	t.Run("week param moved to its Monday", func(t *testing.T) {
		resp := e.do(t, e.req(t, http.MethodGet, path+"?week=2026-11-08", testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `<span class="week-label">2 - 8 Nov 2026</span>`)
		assert.Contains(t, b, `hx-post="/mappings/`+m.ID+`/hides?week=2026-11-02"`)
	})

	for _, param := range []string{"", "?week=nope", "?week=2026-11-02T00:00:00Z"} {
		t.Run("current week in the calendar zone for "+param, func(t *testing.T) {
			// the label before and after the request, so a run across
			// midnight passes
			label := func() string { return weekLabel(mirror.WeekStart(time.Now().In(berlin))) }
			before := label()
			resp := e.do(t, e.req(t, http.MethodGet, path+param, testEmail, nil))
			after := label()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			b := body(t, resp)
			assert.True(t, strings.Contains(b, `<span class="week-label">`+before+`</span>`) ||
				strings.Contains(b, `<span class="week-label">`+after+`</span>`), "want %q", before)
		})
	}

	t.Run("feed fetch error", func(t *testing.T) {
		// a new env, so the week view has no cached feed
		e2 := newEnv(t, "https://calsync.example.com")
		e2.users(t)
		var st atomic.Int32
		st.Store(http.StatusInternalServerError)
		m2 := e2.filtersMapping(t, testEmail, &st)
		e2.rule(t, m2.ID, "Noise", true, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "noise"})

		resp := e2.do(t, e2.req(t, http.MethodGet, "/mappings/"+m2.ID+"/filters", testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `<p class="form-error" role="alert">Could not load the feed: `)
		assert.Contains(t, b, "500")
		assert.NotContains(t, b, "secret-token")
		assert.Contains(t, b, `<span class="rule-name">Noise</span>`, "rules still shown")
		assert.NotContains(t, b, "Matches", "no count without the week")
		assert.NotContains(t, b, `class="week"`)
	})

	t.Run("revoked access asks to sign in", func(t *testing.T) {
		e2 := newEnv(t, "https://calsync.example.com")
		e2.users(t)
		var st atomic.Int32
		m2 := e2.filtersMapping(t, testEmail, &st)
		e2.google.revoked = true

		resp := e2.do(t, e2.req(t, http.MethodGet, "/mappings/"+m2.ID+"/filters", testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `<p class="form-error" role="alert">`+mirror.MsgAccessRevoked+`</p>`)
		assert.NotContains(t, b, "invalid_grant")
	})

	t.Run("invalid stored rule still renders the rule and the week", func(t *testing.T) {
		e2 := newEnv(t, "https://calsync.example.com")
		e2.users(t)
		var st atomic.Int32
		m2 := e2.filtersMapping(t, testEmail, &st)
		e2.rule(t, m2.ID, "Broken", true, filter.Condition{Field: "size", Op: filter.OpIs, Value: "red"})

		resp := e2.do(t, e2.req(t, http.MethodGet, "/mappings/"+m2.ID+"/filters?week=2026-12-14", testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `<span class="rule-name">Broken</span><span class="rule-summary">Size is &#34;red&#34;</span>`)
		assert.Contains(t, b, "Matches 0 events this week")
		assert.Contains(t, b, `value="noise@test|"`, "the week renders")
		assert.NotContains(t, b, "form-error")
	})

	t.Run("rules load error", func(t *testing.T) {
		e2 := newEnv(t, "https://calsync.example.com")
		e2.users(t)
		var st atomic.Int32
		m2 := e2.filtersMapping(t, testEmail, &st)
		e2.breakTable(t, "filter_rules")

		resp := e2.do(t, e2.req(t, http.MethodGet, "/mappings/"+m2.ID+"/filters", testEmail, nil))
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	})

	t.Run("other user's mapping", func(t *testing.T) {
		resp := e.do(t, e.req(t, http.MethodGet, path, otherEmail, nil))
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		resp = e.do(t, e.req(t, http.MethodGet, "/mappings/nope/filters", testEmail, nil))
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	})

	t.Run("signed out", func(t *testing.T) {
		resp := e.do(t, httptest.NewRequest(http.MethodGet, path, http.NoBody))
		assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	})
}

func TestServer_IndexRuleCountError(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	e.users(t)
	m := e.mapping(t, testEmail, "cal-1", "Work")
	e.breakTable(t, "filter_rules")

	resp := e.do(t, e.req(t, http.MethodGet, "/", testEmail, nil))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	b := body(t, resp)
	assert.Contains(t, b, `<a class="button" href="/mappings/`+m.ID+`/filters">Filters</a>`, "the row renders without a badge")
	assert.NotContains(t, b, `class="badge"`)
}

func TestServer_FiltersNoRules(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	e.users(t)
	var status atomic.Int32
	m := e.filtersMapping(t, testEmail, &status)

	resp := e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID+"/filters?week=2026-12-14", testEmail, nil))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	b := body(t, resp)
	assert.Contains(t, b, `<p class="box-empty">No rules yet.</p>`)
	assert.Contains(t, b, `value="noise@test|"`, "nothing hidden")
}

func TestServer_Hides(t *testing.T) {
	// newMapping makes an env with a mapping of the test user, so each case
	// starts with an empty sync queue
	newMapping := func(t *testing.T) (*env, store.Mapping) {
		t.Helper()
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		var status atomic.Int32
		m := e.filtersMapping(t, testEmail, &status)
		return e, m
	}
	post := func(t *testing.T, e *env, m store.Mapping, email, action string, events ...string) *http.Response {
		t.Helper()
		return e.do(t, e.req(t, http.MethodPost, "/mappings/"+m.ID+"/hides?week=2026-12-16", email,
			url.Values{"action": {action}, "event": events}))
	}
	hides := func(t *testing.T, e *env, m store.Mapping) []filter.Hide {
		t.Helper()
		hs, err := e.store.Hides(t.Context(), m.ID)
		require.NoError(t, err)
		return hs
	}
	const day2 = "2026-12-15T08:00:00Z" // the standup on Tuesday

	t.Run("hide", func(t *testing.T) {
		e, m := newMapping(t)
		resp := post(t, e, m, testEmail, "hide", "standup@test|"+day2, "lunch@test|")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)

		assert.Equal(t, []filter.Hide{{UID: "lunch@test"}, {UID: "standup@test", Key: day2}}, hides(t, e, m),
			"a single event is hidden by (uid, '')")
		assert.True(t, e.srv.Syncer.Pending(m.ID), "sync triggered")
		assert.True(t, strings.HasPrefix(b, `<section class="box" id="week"`), "only the week is rendered")
		assert.NotContains(t, b, "<h1>Filters</h1>")
		assert.Contains(t, b, `hx-post="/mappings/`+m.ID+`/hides?week=2026-12-14"`, "the same week")
		assert.Contains(t, b, `value="standup@test|`+day2+`" class="visually-hidden recurring hidden-by-you">`)
		assert.Contains(t, b, `value="standup@test|2026-12-14T08:00:00Z" class="visually-hidden recurring">`)
		assert.Contains(t, b, `value="lunch@test|" class="visually-hidden hidden-by-you">`)
		assert.NotContains(t, b, "busy, try again")
	})

	t.Run("hide whole series", func(t *testing.T) {
		e, m := newMapping(t)
		resp := post(t, e, m, testEmail, "series", "standup@test|"+day2)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)

		assert.Equal(t, []filter.Hide{{UID: "standup@test"}}, hides(t, e, m))
		assert.True(t, e.srv.Syncer.Pending(m.ID))
		assert.Equal(t, 5, strings.Count(b, `value="standup@test|" class="visually-hidden hidden-by-you">`),
			"every instance carries the series hide")
	})

	t.Run("unhide an occurrence", func(t *testing.T) {
		e, m := newMapping(t)
		require.NoError(t, e.store.Hide(t.Context(), m.ID, filter.Hide{UID: "standup@test", Key: day2}))
		resp := post(t, e, m, testEmail, "unhide", "standup@test|"+day2)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)

		assert.Empty(t, hides(t, e, m))
		assert.True(t, e.srv.Syncer.Pending(m.ID))
		assert.Contains(t, b, `<label class="ev is-shown ev-short" style="--top: 1; --len: 0.25">`+
			"\n"+`<input type="checkbox" name="event" value="standup@test|`+day2+`" class="visually-hidden recurring">`)
		assert.NotContains(t, b, `class="ev is-manual"`)
	})

	t.Run("unhide a series-hidden instance", func(t *testing.T) {
		e, m := newMapping(t)
		require.NoError(t, e.store.Hide(t.Context(), m.ID, filter.Hide{UID: "standup@test", Key: ""}))
		require.NoError(t, e.store.Hide(t.Context(), m.ID, filter.Hide{UID: "lunch@test", Key: ""}))
		resp := post(t, e, m, testEmail, "unhide", "standup@test|")
		require.Equal(t, http.StatusOK, resp.StatusCode)

		assert.Equal(t, []filter.Hide{{UID: "lunch@test"}}, hides(t, e, m), "only the series hide is deleted")
		assert.Contains(t, body(t, resp), `value="standup@test|`+day2+`" class="visually-hidden recurring">`)
	})

	t.Run("unhide with a shown event selected", func(t *testing.T) {
		e, m := newMapping(t)
		require.NoError(t, e.store.Hide(t.Context(), m.ID, filter.Hide{UID: "lunch@test", Key: ""}))
		resp := post(t, e, m, testEmail, "unhide", "noise@test|", "lunch@test|")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Empty(t, hides(t, e, m))
	})

	t.Run("uid with a bar", func(t *testing.T) {
		e, m := newMapping(t)
		resp := post(t, e, m, testEmail, "hide", "a|b@test|"+day2, "c|d@test|")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, []filter.Hide{{UID: "a|b@test", Key: day2}, {UID: "c|d@test"}}, hides(t, e, m))
	})

	t.Run("busy", func(t *testing.T) {
		e, m := newMapping(t)
		e.fillQueue()
		resp := post(t, e, m, testEmail, "hide", "lunch@test|")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, body(t, resp), `<p class="hint" role="status">busy, try again</p>`)
		assert.Equal(t, []filter.Hide{{UID: "lunch@test"}}, hides(t, e, m), "the hide is saved anyway")
		assert.False(t, e.srv.Syncer.Pending(m.ID))
	})

	t.Run("week load error after the write still triggers the sync", func(t *testing.T) {
		e, m := newMapping(t)
		e.breakTable(t, "filter_rules")
		resp := post(t, e, m, testEmail, "hide", "lunch@test|")
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		assert.Equal(t, []filter.Hide{{UID: "lunch@test"}}, hides(t, e, m))
		assert.True(t, e.srv.Syncer.Pending(m.ID), "triggered before the page")
	})

	t.Run("hide write error", func(t *testing.T) {
		e, m := newMapping(t)
		e.breakTable(t, "event_hides")
		resp := post(t, e, m, testEmail, "hide", "lunch@test|")
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		assert.False(t, e.srv.Syncer.Pending(m.ID))
	})

	t.Run("nothing selected", func(t *testing.T) {
		e, m := newMapping(t)
		resp := post(t, e, m, testEmail, "hide")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Empty(t, hides(t, e, m))
		assert.False(t, e.srv.Syncer.Pending(m.ID), "no write, no sync")
	})

	t.Run("bad request", func(t *testing.T) {
		e, m := newMapping(t)
		for name, tt := range map[string]struct{ action, event string }{
			"unknown action": {action: "delete", event: "lunch@test|"},
			"no bar":         {action: "hide", event: "lunch@test"},
			"no uid":         {action: "hide", event: "|" + day2},
		} {
			t.Run(name, func(t *testing.T) {
				resp := post(t, e, m, testEmail, tt.action, "noise@test|", tt.event)
				assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			})
		}
		assert.Empty(t, hides(t, e, m), "nothing written")
		assert.False(t, e.srv.Syncer.Pending(m.ID))
	})

	t.Run("other user's mapping", func(t *testing.T) {
		e, m := newMapping(t)
		resp := post(t, e, m, otherEmail, "hide", "lunch@test|")
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.Empty(t, hides(t, e, m))
		assert.False(t, e.srv.Syncer.Pending(m.ID))
	})
}

func TestWeekLabel(t *testing.T) {
	tests := map[string]string{
		"2026-12-14": "14 - 20 Dec 2026",
		"2026-09-28": "28 Sep - 4 Oct 2026",
		"2026-12-28": "28 Dec 2026 - 3 Jan 2027",
	}
	for monday, want := range tests {
		d, err := time.Parse(time.DateOnly, monday)
		require.NoError(t, err)
		assert.Equal(t, want, weekLabel(d))
	}
}

func TestRuleSummary(t *testing.T) {
	c := func(f filter.Field, op filter.Op, v string) filter.Condition {
		return filter.Condition{Field: f, Op: op, Value: v}
	}
	tests := map[string]struct {
		rule filter.Rule
		want string
	}{
		"none": {rule: filter.Rule{}, want: "No conditions"},
		"all": {rule: filter.Rule{Match: filter.MatchAll, Conditions: []filter.Condition{
			c(filter.FieldKind, filter.OpIs, filter.KindAllDay), c(filter.FieldShow, filter.OpIs, filter.ShowBusy),
			c(filter.FieldLength, filter.OpAtLeast, "1440"),
		}}, want: "Kind is all-day and shown as busy and length is at least 1 day"},
		"any": {rule: filter.Rule{Match: filter.MatchAny, Conditions: []filter.Condition{
			c(filter.FieldTitle, filter.OpNotContains, "x"), c(filter.FieldRepeats, filter.OpIs, filter.RepeatsYes),
			c(filter.FieldRepeats, filter.OpIs, filter.RepeatsNo), c(filter.FieldKind, filter.OpIs, filter.KindTimed),
		}}, want: `Title does not contain "x" or repeats or does not repeat or kind is timed`},
		"lengths": {rule: filter.Rule{Conditions: []filter.Condition{
			c(filter.FieldLength, filter.OpAtMost, "90"), c(filter.FieldLength, filter.OpAtMost, "120"),
			c(filter.FieldLength, filter.OpAtMost, "2880"), c(filter.FieldLength, filter.OpAtMost, "0"),
		}}, want: "Length is at most 90 min and length is at most 2 h and length is at most 2 days and length is at most 0 min"},
		"invalid shown raw": {rule: filter.Rule{Conditions: []filter.Condition{
			c("color", filter.OpIs, "red"), c(filter.FieldLength, filter.OpAtLeast, "long"),
			c(filter.FieldShow, filter.OpIs, "maybe"),
		}}, want: `Color is "red" and length at_least "long" and show is "maybe"`},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, ruleSummary(tt.rule))
		})
	}
}

func TestNewWeekGrid(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	at := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, berlin) }
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, berlin) }

	g := newWeekGrid(mirror.Week{From: day(14), Occurrences: []mirror.Occurrence{
		{UID: "early", Start: at(15, 6, 30), End: at(15, 7, 0), Status: mirror.StatusShown},
		{UID: "late", Start: at(16, 22, 0), End: at(17, 1, 0), Status: mirror.StatusShown},
		{UID: "before", Start: at(13, 23, 0), End: at(14, 9, 0), Status: mirror.StatusShown},
		{UID: "o1", Start: at(17, 10, 0), End: at(17, 11, 0), Status: mirror.StatusShown},
		{UID: "o2", Start: at(17, 10, 30), End: at(17, 11, 30), Status: mirror.StatusShown},
		{UID: "o3", Start: at(17, 11, 0), End: at(17, 12, 0), Status: mirror.StatusShown},
		{UID: "o4", Start: at(17, 13, 0), End: at(17, 13, 0), Status: mirror.StatusShown},
		{UID: "o5", Start: at(17, 13, 10), End: at(17, 14, 0), Status: mirror.StatusShown},
		{UID: "o6", Start: at(17, 15, 0), End: at(17, 16, 0), Status: mirror.StatusShown},
		{UID: "a", Start: day(13), End: day(16), AllDay: true, Status: mirror.StatusShown},
		{UID: "b", Start: day(15), End: day(16), AllDay: true, Status: mirror.StatusShown},
		{UID: "c", Start: day(16), End: day(22), AllDay: true, Status: mirror.StatusShown},
		{UID: "d", Start: day(20), End: day(21), AllDay: true, Status: mirror.StatusShown},
		{UID: "a&b|c", Key: "2026-12-18", Start: day(18), End: day(19), AllDay: true, Status: mirror.StatusRule,
			Details: true},
	}}, "m1")

	assert.Equal(t, 0, g.FirstHour, "events before 8 widen the grid")
	assert.Equal(t, 24, g.HourCount, "an event past midnight runs to the end of the day")
	require.Len(t, g.Hours, 24)
	assert.Equal(t, hourMark{Label: "06:00", At: 6}, g.Hours[6])
	assert.Equal(t, []string{"Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"},
		[]string{g.Days[0].Name, g.Days[1].Name, g.Days[2].Name, g.Days[3].Name, g.Days[4].Name, g.Days[5].Name, g.Days[6].Name})
	assert.True(t, g.Days[5].Weekend)
	assert.False(t, g.Days[4].Weekend)
	assert.Equal(t, 20, g.Days[6].Num)

	require.Len(t, g.Days[0].Events, 1)
	assert.Equal(t, weekEvent{Value: "before|", Time: "23:00-09:00", Status: mirror.StatusShown, Top: "0", Len: "9", Slots: 1, ShownSlots: 1,
		DetailsURL: "/mappings/m1/details?event=before%7C&week=2026-12-14"},
		g.Days[0].Events[0], "an event from the week before starts at the top")
	require.Len(t, g.Days[1].Events, 1)
	assert.Equal(t, "6.5", g.Days[1].Events[0].Top)
	assert.Equal(t, "0.5", g.Days[1].Events[0].Len)
	assert.True(t, g.Days[1].Events[0].Short, "a 30 minute event has no room for two lines")
	assert.False(t, g.Days[2].Events[0].Short)
	require.Len(t, g.Days[2].Events, 1)
	assert.Equal(t, "22", g.Days[2].Events[0].Top)
	assert.Equal(t, "2", g.Days[2].Events[0].Len, "cut at midnight")

	// overlapping events side by side; a zero-length one covers its
	// min-height
	type slot struct{ Slot, Slots int }
	slots := map[string]slot{}
	for _, ev := range g.Days[3].Events {
		slots[strings.TrimSuffix(ev.Value, "|")] = slot{ev.Slot, ev.Slots}
	}
	assert.Equal(t, map[string]slot{
		"o1": {Slot: 0, Slots: 2}, "o2": {Slot: 1, Slots: 2}, "o3": {Slot: 0, Slots: 2},
		"o4": {Slot: 0, Slots: 2}, "o5": {Slot: 1, Slots: 2},
		"o6": {Slot: 0, Slots: 1},
	}, slots)
	assert.Empty(t, g.Days[4].Events)

	type place struct{ Col, Span, Lane int }
	places := map[string]place{}
	for _, ev := range g.AllDay {
		places[strings.TrimSuffix(ev.Value, "|")] = place{ev.Col, ev.Span, ev.Lane}
	}
	assert.Equal(t, map[string]place{
		"a":                {Col: 2, Span: 2, Lane: 1}, // from the week before
		"b":                {Col: 3, Span: 1, Lane: 2},
		"c":                {Col: 4, Span: 5, Lane: 1}, // past the week
		"d":                {Col: 8, Span: 1, Lane: 2},
		"a&b|c|2026-12-18": {Col: 6, Span: 1, Lane: 2},
	}, places)

	detailed, ok := lo.Find(g.AllDay, func(ev weekEvent) bool { return ev.Details })
	require.True(t, ok)
	assert.True(t, detailed.Recurring)
	assert.Equal(t, "/mappings/m1/details?event=a%26b%7Cc%7C2026-12-18&week=2026-12-14", detailed.DetailsURL,
		"the event is encoded into the query")
}

func TestNewWeekGrid_ShownLayout(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	at := func(d, h, m int) time.Time { return time.Date(2026, 12, d, h, m, 0, 0, time.UTC) }
	g := newWeekGrid(mirror.Week{From: day(14), Occurrences: []mirror.Occurrence{
		{UID: "early", Start: at(14, 5, 0), End: at(14, 6, 0), Status: mirror.StatusManual},
		{UID: "late", Start: at(14, 20, 0), End: at(14, 21, 0), Status: mirror.StatusRule},
		{UID: "seven", Start: at(14, 7, 0), End: at(14, 7, 30), Status: mirror.StatusShown},
		{UID: "manual", Start: at(15, 9, 0), End: at(15, 12, 0), Status: mirror.StatusManual},
		{UID: "rule", Start: at(15, 9, 0), End: at(15, 12, 0), Status: mirror.StatusRule},
		{UID: "x", Start: at(15, 9, 30), End: at(15, 10, 0), Status: mirror.StatusShown},
		{UID: "y", Start: at(15, 9, 30), End: at(15, 10, 30), Status: mirror.StatusShown},
		{UID: "z", Start: at(15, 11, 0), End: at(15, 11, 30), Status: mirror.StatusShown},
		{UID: "hidden day", Start: day(14), End: day(16), AllDay: true, Status: mirror.StatusManual},
		{UID: "shown day", Start: day(15), End: day(16), AllDay: true, Status: mirror.StatusShown},
	}}, "m1")

	assert.Equal(t, 5, g.FirstHour)
	assert.Equal(t, 16, g.HourCount)
	assert.Equal(t, 2, g.ShownSkip, "the shown layout starts at 7")
	assert.Equal(t, 11, g.ShownHours, "and ends at 18")
	extra := lo.FilterMap(g.Hours, func(h hourMark, _ int) (string, bool) { return h.Label, h.Extra })
	assert.Equal(t, []string{"05:00", "06:00", "18:00", "19:00", "20:00"}, extra)

	type slots struct{ Slot, Slots, ShownSlot, ShownSlots int }
	got := map[string]slots{}
	for _, ev := range g.Days[1].Events {
		got[strings.TrimSuffix(ev.Value, "|")] = slots{ev.Slot, ev.Slots, ev.ShownSlot, ev.ShownSlots}
	}
	assert.Equal(t, map[string]slots{
		"manual": {0, 4, 0, 0}, "rule": {1, 4, 0, 0},
		"x": {2, 4, 0, 2}, "y": {3, 4, 1, 2}, "z": {2, 4, 0, 1},
	}, got)

	require.Len(t, g.AllDay, 2)
	assert.Equal(t, 0, g.AllDay[0].ShownLane)
	assert.Equal(t, 2, g.AllDay[1].Lane)
	assert.Equal(t, 1, g.AllDay[1].ShownLane)

	var buf bytes.Buffer
	require.NoError(t, pages.ExecuteTemplate(&buf, "filters", filtersPage{Grid: g}))
	assert.Contains(t, buf.String(), `--hours: 16; --shown-hours: 11; --shown-skip: 2"`)
	assert.Contains(t, buf.String(), `--slot: 3; --slots: 4; --shown-slot: 1; --shown-slots: 2"`)
	assert.Contains(t, buf.String(), `grid-row: 2; --shown-lane: 1"`)
	assert.Contains(t, buf.String(), `<span class="extra" style="--at: 0">05:00</span>`)
}

func TestFiltersTemplate(t *testing.T) {
	render := func(t *testing.T, fp filtersPage) string {
		t.Helper()
		var buf bytes.Buffer
		require.NoError(t, pages.ExecuteTemplate(&buf, "filters", fp))
		return buf.String()
	}
	ev := func(status mirror.Status, value string) weekEvent {
		return weekEvent{Value: value, Title: "T", Time: "09:00-10:00", Status: status, Rule: "R", Top: "1", Len: "1"}
	}
	side := ev(mirror.StatusShown, "side|")
	side.Slot, side.Slots = 1, 2
	ruled := ev(mirror.StatusRule, "r|")
	ruled.DetailsURL = "/mappings/m1/details?event=r%7C&week=2026-12-14"
	detailed := ev(mirror.StatusShown, "d|")
	detailed.Details = true
	b := render(t, filtersPage{ID: "m1", Week: "2026-12-14", Rules: []ruleRow{{ID: "r1", Name: "R", Enabled: true}},
		Grid: weekGrid{Days: []weekDay{{Name: "Mon", Num: 14, Events: []weekEvent{
			ev(mirror.StatusShown, "s|"), ev(mirror.StatusManual, "y|k"), ruled, side, detailed,
		}}}}})

	assert.Equal(t, 4, strings.Count(b, `name="event"`), "rule-hidden instance has no checkbox")
	assert.Contains(t, b, `<label class="ev is-shown" style="--top: 1; --len: 1; --slot: 1; --slots: 2">`)
	assert.Contains(t, b, `hx-swap="none" hx-on::response-error="this.checked = !this.checked"`,
		"a failed toggle flips the box back")
	assert.Contains(t, b, `<input type="checkbox" id="show-hidden" checked hx-preserve="true"`,
		"the toggle keeps its state across the week swap")
	assert.Contains(t, b, `.forEach(i => i.checked = false)`, "hiding hidden events unselects them")
	assert.NotContains(t, b, `value="r|"`)
	assert.Contains(t, b, `<button type="button" class="ev is-rule" title="Hidden by rule R" hx-sync="this:drop" `+
		`hx-get="/mappings/m1/details?event=r%7C&amp;week=2026-12-14" hx-target="body" hx-swap="beforeend" `+
		`style="--top: 1; --len: 1">`, "a rule-hidden instance opens its details once")
	assert.Contains(t, b, `<span class="visually-hidden">, hidden by a rule, edit details</span>`)
	assert.Contains(t, b, `<button type="button" class="act-details" hx-sync="this:drop" hx-get="/mappings/m1/details?week=2026-12-14" `+
		`hx-include="closest form" hx-target="body" hx-swap="beforeend">Details</button>`)
	assert.Contains(t, b, `hx-on:change="this.dataset.one = this.querySelectorAll('input[name=event]:checked').length === 1"`,
		"the details action shows for one selected event")
	assert.Equal(t, 1, strings.Count(b, `<span class="details-mark" aria-hidden="true"></span>`),
		"only the detailed event is marked")
	assert.Contains(t, b, `value="d|" class="visually-hidden">
<span class="ev-title">T</span><span class="ev-time">09:00-10:00</span>`+
		`<span class="details-mark" aria-hidden="true"></span><span class="visually-hidden">, with your details</span>`)
	assert.Contains(t, b, `<span class="visually-hidden">, hidden by you</span>`)
	assert.NotContains(t, b, "ZgotmplZ", "styles pass the template escaper")

	t.Run("error replaces the week", func(t *testing.T) {
		b := render(t, filtersPage{ID: "m1", Error: "Could not load the feed: status 500"})
		assert.Contains(t, b, `<p class="form-error" role="alert">Could not load the feed: status 500</p>`)
		assert.NotContains(t, b, `<form class="week"`)
	})
}

// previewFeed repeats daily from 2026-01-01 without end, so any 7 days
// from midnight UTC hold 7 of each: a busy standup, a free one-hour lunch
// and a free two-hour focus block.
const previewFeed = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//calsync//test//EN\r\n" +
	"BEGIN:VEVENT\r\nUID:standup@test\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20260101T090000Z\r\n" +
	"DTEND:20260101T091500Z\r\nRRULE:FREQ=DAILY\r\nSUMMARY:Standup\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:lunch@test\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20260101T120000Z\r\n" +
	"DTEND:20260101T130000Z\r\nRRULE:FREQ=DAILY\r\nTRANSP:TRANSPARENT\r\nSUMMARY:Lunch\r\nEND:VEVENT\r\n" +
	"BEGIN:VEVENT\r\nUID:focus@test\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20260101T140000Z\r\n" +
	"DTEND:20260101T160000Z\r\nRRULE:FREQ=DAILY\r\nTRANSP:TRANSPARENT\r\nSUMMARY:Focus\r\nEND:VEVENT\r\n" +
	"END:VCALENDAR\r\n"

// ruleForm is a rule builder form; conds are field, op, value, unit
// quadruples, indexed in order.
func ruleForm(name, match string, conds ...string) url.Values {
	f := url.Values{"name": {name}, "match": {match}}
	for i := 0; i+3 < len(conds); i += 4 {
		p := fmt.Sprintf("cond-%d-", i/4)
		f.Set(p+"field", conds[i])
		f.Set(p+"op", conds[i+1])
		f.Set(p+"value", conds[i+2])
		if conds[i+3] != "" {
			f.Set(p+"unit", conds[i+3])
		}
	}
	return f
}

func TestServer_RulePages(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	e.users(t)
	var status atomic.Int32
	m := e.filtersMapping(t, testEmail, &status)
	rl, err := e.store.SaveRule(t.Context(), filter.Rule{MappingID: m.ID, Name: "Long free", Enabled: true,
		Match: filter.MatchAny, Conditions: []filter.Condition{
			{Field: filter.FieldShow, Op: filter.OpIs, Value: filter.ShowFree},
			{Field: filter.FieldLength, Op: filter.OpAtLeast, Value: "120"},
		}})
	require.NoError(t, err)
	other := e.mapping(t, otherEmail, "other-cal", "Other")
	foreign := e.rule(t, other.ID, "Foreign", true, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "x"})

	t.Run("new", func(t *testing.T) {
		resp := e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID+"/rules/new", testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, "<h1>New rule</h1>")
		assert.Contains(t, b, `href="/mappings/`+m.ID+`/filters"><svg`)
		assert.Contains(t, b, "Filters for 127.0.0.1</a>")
		assert.Contains(t, b, `hx-post="/mappings/`+m.ID+`/rules" hx-target="#rule-error"`)
		assert.Contains(t, b, `<option value="all" selected>all</option>`)
		assert.Contains(t, b, `<select name="cond-0-field" class="cond-field" aria-label="Field" hx-get="/mappings/`+m.ID+`/rules/condition?i=0"`)
		assert.Contains(t, b, `<option value="title" selected>Title</option>`)
		assert.Contains(t, b, `<input type="text" name="cond-0-value" aria-label="Text" value=""`)
		assert.Contains(t, b, `hx-get="/mappings/`+m.ID+`/rules/condition?i=1&amp;add=1"`)
		assert.Contains(t, b, `<p class="rule-sentence" id="rule-sentence">Hide events where title contains &#34;&#34;.</p>`)
		assert.Contains(t, b, `hx-post="/mappings/`+m.ID+`/rules/preview" hx-trigger="load, `+
			`change[!target.classList.contains('cond-field')] from:#rule-form, rule-changed from:body"`,
			"a field change waits for its row")
		assert.Contains(t, b, `<select name="cond-0-field" class="cond-field"`)
		assert.NotContains(t, b, "Delete rule")
	})

	t.Run("edit", func(t *testing.T) {
		resp := e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID+"/rules/"+rl.ID, testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, "<h1>Edit rule</h1>")
		assert.Contains(t, b, `hx-post="/mappings/`+m.ID+`/rules/`+rl.ID+`" hx-target="#rule-error"`)
		assert.Contains(t, b, `<input type="text" name="name" value="Long free" required>`)
		assert.Contains(t, b, `<option value="any" selected>any</option>`)
		assert.Contains(t, b, `<option value="free" selected>Free</option>`)
		assert.Contains(t, b, `<option value="at_least" selected>is at least</option>`)
		assert.Contains(t, b, `<input type="number" name="cond-1-value" aria-label="Amount" value="2"`)
		assert.Contains(t, b, `<option value="h" selected>hours</option>`)
		assert.Contains(t, b, `condition?i=2&amp;add=1`)
		assert.Contains(t, b, "Hide events where shown as free or length is at least 2 h.")
		assert.Contains(t, b, `hx-delete="/mappings/`+m.ID+`/rules/`+rl.ID+`"`)
	})

	t.Run("not found", func(t *testing.T) {
		for name, tt := range map[string]struct{ path, email string }{
			"rule of another mapping":    {path: "/mappings/" + m.ID + "/rules/" + foreign.ID, email: testEmail},
			"missing rule":               {path: "/mappings/" + m.ID + "/rules/nope", email: testEmail},
			"other user's mapping, new":  {path: "/mappings/" + m.ID + "/rules/new", email: otherEmail},
			"other user's mapping, edit": {path: "/mappings/" + m.ID + "/rules/" + rl.ID, email: otherEmail},
		} {
			t.Run(name, func(t *testing.T) {
				resp := e.do(t, e.req(t, http.MethodGet, tt.path, tt.email, nil))
				assert.Equal(t, http.StatusNotFound, resp.StatusCode)
			})
		}
	})
}

func TestServer_ConditionRow(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	e.users(t)
	m := e.mapping(t, testEmail, "cal-1", "Work")
	get := func(t *testing.T, query, email string) *http.Response {
		t.Helper()
		return e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID+"/rules/condition?"+query, email, nil))
	}

	tests := map[string]struct {
		field string
		hint  bool // the details hint of a title condition
		want  []string
	}{
		"title": {field: "title", hint: true, want: []string{`<option value="title" selected>Title</option>`,
			`<option value="contains" selected>contains</option>`, `<option value="not_contains">does not contain</option>`,
			`<input type="text" name="cond-3-value"`}},
		"show": {field: "show", want: []string{`<option value="show" selected>Shown as</option>`,
			`<option value="is" selected>is</option>`, `<select name="cond-3-value" aria-label="Value">`,
			`<option value="free" selected>Free</option>`, `<option value="busy">Busy</option>`}},
		"kind": {field: "kind", want: []string{`<option value="timed" selected>Timed</option>`,
			`<option value="allday">All-day</option>`}},
		"length": {field: "length", want: []string{`<option value="at_least" selected>is at least</option>`,
			`<option value="at_most">is at most</option>`, `<input type="number" name="cond-3-value" aria-label="Amount" value="1"`,
			`<select name="cond-3-unit" aria-label="Unit">`, `<option value="h" selected>hours</option>`}},
		"repeats": {field: "repeats", want: []string{`<option value="yes" selected>Yes</option>`, `<option value="no">No</option>`}},
		"unknown": {field: "color", hint: true, want: []string{`<option value="title" selected>Title</option>`}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			resp := get(t, "i=3&field="+tt.field, testEmail)
			require.Equal(t, http.StatusOK, resp.StatusCode)
			assert.Equal(t, "rule-changed", resp.Header.Get("HX-Trigger-After-Settle"), "after the row is swapped in")
			assert.Empty(t, resp.Header.Get("HX-Trigger"))
			b := body(t, resp)
			assert.True(t, strings.HasPrefix(b, `<li class="condition">`), b)
			assert.Contains(t, b, `<select name="cond-3-field" class="cond-field" aria-label="Field" hx-get="/mappings/`+m.ID+`/rules/condition?i=3"`)
			for _, w := range tt.want {
				assert.Contains(t, b, w)
			}
			assert.NotContains(t, b, "add-condition", "no button without add")
			if tt.hint {
				assert.Contains(t, b, `<p class="hint cond-hint">Matches the title after your event details are filled in.</p>`)
				return
			}
			assert.NotContains(t, b, "cond-hint", "the details hint is for the title only")
		})
	}

	t.Run("field from the select's own name", func(t *testing.T) {
		resp := get(t, "i=2&cond-2-field=kind", testEmail)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, body(t, resp), `<option value="kind" selected>Kind</option>`)
	})

	t.Run("add renders the next button out of band", func(t *testing.T) {
		resp := get(t, "i=4&add=1", testEmail)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `name="cond-4-field"`)
		assert.Contains(t, b, `<option value="title" selected>Title</option>`)
		assert.Contains(t, b, `hx-get="/mappings/`+m.ID+`/rules/condition?i=5&amp;add=1" hx-target="#conditions" hx-swap="beforeend" hx-swap-oob="true">`)
	})

	t.Run("bad index", func(t *testing.T) {
		assert.Equal(t, http.StatusBadRequest, get(t, "i=x", testEmail).StatusCode)
		assert.Equal(t, http.StatusBadRequest, get(t, "i=-1", testEmail).StatusCode)
	})

	t.Run("other user's mapping", func(t *testing.T) {
		assert.Equal(t, http.StatusNotFound, get(t, "i=0", otherEmail).StatusCode)
	})
}

func TestServer_RuleWrites(t *testing.T) {
	// newMapping makes an env with a mapping of the test user and a rule
	// of another user's mapping, so each case starts with an empty queue
	newMapping := func(t *testing.T) (e *env, m store.Mapping, foreign filter.Rule) {
		t.Helper()
		e = newEnv(t, "https://calsync.example.com")
		e.users(t)
		m = e.mapping(t, testEmail, "cal-1", "Work")
		other := e.mapping(t, otherEmail, "cal-2", "Other")
		foreign = e.rule(t, other.ID, "Foreign", true, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "x"})
		return e, m, foreign
	}
	rules := func(t *testing.T, e *env, mappingID string) []filter.Rule {
		t.Helper()
		rs, err := e.store.Rules(t.Context(), mappingID)
		require.NoError(t, err)
		return rs
	}
	send := func(t *testing.T, e *env, method, path, email string, form url.Values) *http.Response {
		t.Helper()
		return e.do(t, e.req(t, method, path, email, form))
	}

	t.Run("create", func(t *testing.T) {
		e, m, _ := newMapping(t)
		resp := send(t, e, http.MethodPost, "/mappings/"+m.ID+"/rules", testEmail, ruleForm(" Long free ", "all",
			"show", "is", "free", "",
			"length", "at_least", "90", "min",
			"length", "at_most", "2", "d"))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "/mappings/"+m.ID+"/filters", resp.Header.Get("HX-Redirect"))
		assert.True(t, e.srv.Syncer.Pending(m.ID), "sync triggered")

		rs := rules(t, e, m.ID)
		require.Len(t, rs, 1)
		assert.Equal(t, "Long free", rs[0].Name)
		assert.True(t, rs[0].Enabled, "a new rule is enabled")
		assert.Equal(t, filter.MatchAll, rs[0].Match)
		assert.Equal(t, []filter.Condition{
			{Field: filter.FieldShow, Op: filter.OpIs, Value: filter.ShowFree},
			{Field: filter.FieldLength, Op: filter.OpAtLeast, Value: "90"},
			{Field: filter.FieldLength, Op: filter.OpAtMost, Value: "2880"},
		}, rs[0].Conditions)
	})

	t.Run("busy", func(t *testing.T) {
		e, m, _ := newMapping(t)
		e.fillQueue()
		resp := send(t, e, http.MethodPost, "/mappings/"+m.ID+"/rules", testEmail,
			ruleForm("R", "all", "kind", "is", "allday", ""))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "/mappings/"+m.ID+"/filters?busy=1", resp.Header.Get("HX-Redirect"))
		assert.Len(t, rules(t, e, m.ID), 1, "the rule is saved anyway")
	})

	t.Run("validation errors", func(t *testing.T) {
		tests := map[string]struct {
			form url.Values
			msg  string
		}{
			"no name":       {form: ruleForm(" ", "all", "kind", "is", "allday", ""), msg: "Enter a name for the rule."},
			"no conditions": {form: ruleForm("R", "all"), msg: "Add a condition."},
			"empty title":   {form: ruleForm("R", "all", "title", "contains", " ", ""), msg: "Enter the text of the title condition."},
			"bad amount": {form: ruleForm("R", "all", "length", "at_least", "1.5", "h"),
				msg: "Enter the length as a whole number of minutes, hours or days."},
			"negative amount": {form: ruleForm("R", "all", "length", "at_least", "-1", "h"),
				msg: "Enter the length as a whole number of minutes, hours or days."},
			"bad unit": {form: ruleForm("R", "all", "length", "at_least", "1", "weeks"),
				msg: "Enter the length as a whole number of minutes, hours or days."},
			"huge amount": {form: ruleForm("R", "all", "length", "at_least", "9223372036854775807", "min"),
				msg: "Enter a length of at most 10 years."},
			"over ten years": {form: ruleForm("R", "all", "length", "at_least", "3661", "d"),
				msg: "Enter a length of at most 10 years."},
			"bad match": {form: ruleForm("R", "some", "kind", "is", "allday", ""),
				msg: `Check the conditions: unknown match &#34;some&#34;</p>`},
			"unknown field": {form: ruleForm("R", "all", "color", "is", "red", ""),
				msg: `Check the conditions: condition 0: unknown field &#34;color&#34;</p>`},
		}
		e, m, _ := newMapping(t)
		for name, tt := range tests {
			t.Run(name, func(t *testing.T) {
				resp := send(t, e, http.MethodPost, "/mappings/"+m.ID+"/rules", testEmail, tt.form)
				require.Equal(t, http.StatusOK, resp.StatusCode)
				assert.Empty(t, resp.Header.Get("HX-Redirect"))
				assert.Contains(t, body(t, resp), `<div id="rule-error"><p class="form-error" role="alert">`+tt.msg)
			})
		}
		assert.Empty(t, rules(t, e, m.ID), "nothing saved")
		assert.False(t, e.srv.Syncer.Pending(m.ID), "no sync")
	})

	t.Run("update", func(t *testing.T) {
		e, m, _ := newMapping(t)
		rl := e.rule(t, m.ID, "Old", false, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "x"})
		resp := send(t, e, http.MethodPost, "/mappings/"+m.ID+"/rules/"+rl.ID, testEmail,
			ruleForm("New", "any", "title", "not_contains", "y", "", "repeats", "is", "no", ""))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "/mappings/"+m.ID+"/filters", resp.Header.Get("HX-Redirect"))
		assert.True(t, e.srv.Syncer.Pending(m.ID))

		rs := rules(t, e, m.ID)
		require.Len(t, rs, 1)
		assert.Equal(t, rl.ID, rs[0].ID)
		assert.Equal(t, "New", rs[0].Name)
		assert.False(t, rs[0].Enabled, "an update keeps the enabled flag")
		assert.Equal(t, filter.MatchAny, rs[0].Match)
		assert.Equal(t, []filter.Condition{
			{Field: filter.FieldTitle, Op: filter.OpNotContains, Value: "y"},
			{Field: filter.FieldRepeats, Op: filter.OpIs, Value: filter.RepeatsNo},
		}, rs[0].Conditions)
	})

	t.Run("delete", func(t *testing.T) {
		e, m, _ := newMapping(t)
		rl := e.rule(t, m.ID, "R", true, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "x"})
		resp := send(t, e, http.MethodDelete, "/mappings/"+m.ID+"/rules/"+rl.ID, testEmail, nil)
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "/mappings/"+m.ID+"/filters", resp.Header.Get("HX-Redirect"))
		assert.Empty(t, rules(t, e, m.ID))
		assert.True(t, e.srv.Syncer.Pending(m.ID))
	})

	t.Run("enable and disable", func(t *testing.T) {
		e, m, _ := newMapping(t)
		rl := e.rule(t, m.ID, "R", true, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "x"})
		path := "/mappings/" + m.ID + "/rules/" + rl.ID + "/enabled"

		resp := send(t, e, http.MethodPost, path, testEmail, url.Values{})
		require.Equal(t, http.StatusNoContent, resp.StatusCode)
		assert.False(t, rules(t, e, m.ID)[0].Enabled, "an unchecked box sends no field")
		assert.True(t, e.srv.Syncer.Pending(m.ID))

		resp = send(t, e, http.MethodPost, path, testEmail, url.Values{"enabled": {"true"}})
		require.Equal(t, http.StatusNoContent, resp.StatusCode)
		got := rules(t, e, m.ID)[0]
		assert.True(t, got.Enabled)
		assert.Equal(t, rl.Conditions, got.Conditions, "nothing else changes")
	})

	t.Run("enable a deleted rule", func(t *testing.T) {
		e, m, _ := newMapping(t)
		resp := send(t, e, http.MethodPost, "/mappings/"+m.ID+"/rules/gone/enabled", testEmail, url.Values{"enabled": {"true"}})
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.False(t, e.srv.Syncer.Pending(m.ID))
	})

	t.Run("enable with a full queue", func(t *testing.T) {
		e, m, _ := newMapping(t)
		rl := e.rule(t, m.ID, "R", false, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "x"})
		e.fillQueue()
		resp := send(t, e, http.MethodPost, "/mappings/"+m.ID+"/rules/"+rl.ID+"/enabled", testEmail, url.Values{"enabled": {"true"}})
		require.Equal(t, http.StatusNoContent, resp.StatusCode)
		assert.Empty(t, body(t, resp), "no busy text: the box swaps nothing")
		assert.True(t, rules(t, e, m.ID)[0].Enabled, "saved anyway")
	})

	t.Run("update of a rule deleted after the load", func(t *testing.T) {
		e, m, _ := newMapping(t)
		rl := e.rule(t, m.ID, "R", true, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "x"})
		// the rule goes between ownRule and SaveRule
		db, err := sql.Open("sqlite", e.dbPath)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		_, err = db.ExecContext(t.Context(), `CREATE TRIGGER gone BEFORE UPDATE ON filter_rules
			BEGIN DELETE FROM filter_rules WHERE id = OLD.id; SELECT RAISE(IGNORE); END`)
		require.NoError(t, err)

		resp := send(t, e, http.MethodPost, "/mappings/"+m.ID+"/rules/"+rl.ID, testEmail,
			ruleForm("New", "all", "kind", "is", "allday", ""))
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.False(t, e.srv.Syncer.Pending(m.ID))
	})

	t.Run("rule of another user's mapping", func(t *testing.T) {
		e, m, foreign := newMapping(t)
		base := "/mappings/" + m.ID + "/rules/" + foreign.ID
		for name, tt := range map[string]struct {
			method, path string
			form         url.Values
		}{
			"update":  {method: http.MethodPost, path: base, form: ruleForm("Mine", "all", "kind", "is", "allday", "")},
			"delete":  {method: http.MethodDelete, path: base},
			"enabled": {method: http.MethodPost, path: base + "/enabled"},
		} {
			t.Run(name, func(t *testing.T) {
				resp := send(t, e, tt.method, tt.path, testEmail, tt.form)
				assert.Equal(t, http.StatusNotFound, resp.StatusCode)
			})
		}
		got, err := e.store.Rule(t.Context(), foreign.MappingID, foreign.ID)
		require.NoError(t, err)
		assert.Equal(t, foreign.Name, got.Name, "unchanged")
		assert.True(t, got.Enabled)
		assert.False(t, e.srv.Syncer.Pending(m.ID))
		assert.False(t, e.srv.Syncer.Pending(foreign.MappingID))
	})

	t.Run("other user's mapping", func(t *testing.T) {
		e, m, _ := newMapping(t)
		rl := e.rule(t, m.ID, "R", true, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "x"})
		for name, tt := range map[string]struct{ method, path string }{
			"create":  {method: http.MethodPost, path: "/mappings/" + m.ID + "/rules"},
			"update":  {method: http.MethodPost, path: "/mappings/" + m.ID + "/rules/" + rl.ID},
			"delete":  {method: http.MethodDelete, path: "/mappings/" + m.ID + "/rules/" + rl.ID},
			"enabled": {method: http.MethodPost, path: "/mappings/" + m.ID + "/rules/" + rl.ID + "/enabled"},
			"preview": {method: http.MethodPost, path: "/mappings/" + m.ID + "/rules/preview"},
		} {
			t.Run(name, func(t *testing.T) {
				resp := send(t, e, tt.method, tt.path, otherEmail, ruleForm("Theirs", "all", "kind", "is", "allday", ""))
				assert.Equal(t, http.StatusNotFound, resp.StatusCode)
			})
		}
		rs := rules(t, e, m.ID)
		require.Len(t, rs, 1)
		assert.Equal(t, "R", rs[0].Name)
		assert.True(t, rs[0].Enabled)
		assert.False(t, e.srv.Syncer.Pending(m.ID))
	})
}

func TestServer_FiltersBusy(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	e.users(t)
	var status atomic.Int32
	m := e.filtersMapping(t, testEmail, &status)

	resp := e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID+"/filters?busy=1", testEmail, nil))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body(t, resp), `<p class="hint" role="status">busy, try again</p>`)

	resp = e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID+"/filters", testEmail, nil))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.NotContains(t, body(t, resp), "busy, try again")
}

func TestServer_FiltersLastSync(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	page := func(t *testing.T, e *env, m store.Mapping) string {
		t.Helper()
		resp := e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID+"/filters", testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		return body(t, resp)
	}

	t.Run("never synced", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		var status atomic.Int32
		m := e.filtersMapping(t, testEmail, &status)
		assert.NotContains(t, page(t, e, m), "Last sync")
	})

	t.Run("unchanged feed shows the time of the last sync", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		var status atomic.Int32
		m := e.filtersMapping(t, testEmail, &status)
		require.NoError(t, e.srv.Syncer.SyncMapping(t.Context(), m.ID))
		first, err := e.store.Mapping(t.Context(), m.ID)
		require.NoError(t, err)

		// back-date the first sync, so the unchanged second one must move it
		at := time.Now().Add(-48 * time.Hour)
		require.NoError(t, e.store.RecordSync(t.Context(), m.ID, store.SyncState{ContentHash: first.ContentHash,
			LastSync: at, FiltersHash: first.FiltersHash, CalendarTZ: first.CalendarTZ}))
		older := page(t, e, m)
		assert.Contains(t, older, `<p class="hint last-sync">Last sync `+
			lastSyncLabel(at.In(berlin), time.Now())+`</p>`)
		assert.Contains(t, older, `Last sync `+at.In(berlin).Format("2 Jan 2006 15:04"), "older sync shows the date")

		require.NoError(t, e.srv.Syncer.SyncMapping(t.Context(), m.ID))
		second, err := e.store.Mapping(t.Context(), m.ID)
		require.NoError(t, err)
		require.Equal(t, first.ContentHash, second.ContentHash, "feed unchanged")
		require.True(t, second.LastSync.After(at))
		assert.Contains(t, page(t, e, second), `<p class="hint last-sync">Last sync `+
			lastSyncLabel(second.LastSync.In(berlin), time.Now())+`</p>`)
	})

	t.Run("failed week shows the last sync in the calendar zone", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		var status atomic.Int32
		status.Store(http.StatusInternalServerError)
		m := e.filtersMapping(t, testEmail, &status)
		// 23:30 UTC is 00:30 the next day in Berlin
		at := time.Date(2026, 12, 1, 23, 30, 0, 0, time.UTC)
		require.NoError(t, e.store.RecordSync(t.Context(), m.ID, store.SyncState{LastSync: at,
			CalendarTZ: "Europe/Berlin"}))

		got := page(t, e, m)
		assert.Contains(t, got, "Could not load the feed: ")
		assert.Contains(t, got, `<p class="hint last-sync">Last sync 2 Dec 2026 00:30</p>`)
	})

	t.Run("invalid stored zone falls back to the week zone", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		var status atomic.Int32
		status.Store(http.StatusInternalServerError)
		m := e.filtersMapping(t, testEmail, &status)
		at := time.Date(2026, 12, 1, 23, 30, 0, 0, time.UTC)
		require.NoError(t, e.store.RecordSync(t.Context(), m.ID, store.SyncState{LastSync: at,
			CalendarTZ: "Nowhere/Zone"}))

		assert.Contains(t, page(t, e, m), `<p class="hint last-sync">Last sync 1 Dec 2026 23:30</p>`)
	})

	t.Run("failed sync is shown", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		var status atomic.Int32
		m := e.filtersMapping(t, testEmail, &status)
		require.NoError(t, e.srv.Syncer.SyncMapping(t.Context(), m.ID))
		assert.NotContains(t, page(t, e, m), "Last sync failed")

		require.NoError(t, e.store.RecordError(t.Context(), m.ID, "apply events: boom"))
		assert.Contains(t, page(t, e, m), `<p class="form-error sync-error" role="alert">Last sync failed: apply events: boom</p>`)
	})
}

func TestLastSyncLabel(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	now := time.Date(2026, 12, 21, 23, 30, 0, 0, time.UTC) // 00:30 on the 22nd in Berlin
	tests := map[string]struct {
		at   time.Time
		want string
	}{
		"today":              {at: time.Date(2026, 12, 22, 0, 5, 0, 0, berlin), want: "00:05"},
		"yesterday":          {at: time.Date(2026, 12, 21, 23, 55, 0, 0, berlin), want: "21 Dec 2026 23:55"},
		"same day last year": {at: time.Date(2025, 12, 22, 9, 0, 0, 0, berlin), want: "22 Dec 2025 09:00"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, lastSyncLabel(tt.at, now))
		})
	}
}

func TestServer_RulePreview(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	e.users(t)
	var status atomic.Int32
	m := e.feedMapping(t, testEmail, previewFeed, &status)
	today := func() time.Time {
		now := time.Now().UTC()
		return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	}
	// previewOn returns the preview and the UTC day it was made on; a
	// request across midnight is made again
	previewOn := func(t *testing.T, form url.Values) (string, time.Time) {
		t.Helper()
		for {
			day := today()
			resp := e.do(t, e.req(t, http.MethodPost, "/mappings/"+m.ID+"/rules/preview", testEmail, form))
			require.Equal(t, http.StatusOK, resp.StatusCode)
			if b := body(t, resp); today().Equal(day) {
				return b, day
			}
		}
	}
	preview := func(t *testing.T, form url.Values) string {
		t.Helper()
		b, _ := previewOn(t, form)
		return b
	}
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)

	t.Run("cap and counts", func(t *testing.T) {
		b, today := previewOn(t, ruleForm("", "all", "show", "is", "free", "", "length", "at_least", "1", "h"))
		assert.Contains(t, b, `<p class="rule-sentence" id="rule-sentence" hx-swap-oob="true">`+
			`Hide events where shown as free and length is at least 1 h.</p>`)
		assert.Contains(t, b, "Hides 14 of 21 events in the next 7 days")
		assert.Equal(t, 5, strings.Count(b, `<li><span class="preview-title">`), "5 listed at most")
		lunch := today.Add(12 * time.Hour).In(berlin).Format("Mon 2 Jan 15:04")
		assert.Contains(t, b, `<li><span class="preview-title">Lunch</span><span class="preview-when">`+lunch+`, 1 h, free</span></li>`)
		assert.Contains(t, b, `<span class="preview-when">`+today.Add(14*time.Hour).In(berlin).Format("Mon 2 Jan 15:04")+`, 2 h, free</span>`)
		assert.Contains(t, b, `<p class="preview-more"><span>and 9 more</span><a href="/mappings/`+m.ID+
			`/filters?week=`+today.Format(time.DateOnly)+`">See in week view</a></p>`)
		assert.NotContains(t, b, "Standup")
	})

	t.Run("any", func(t *testing.T) {
		b := preview(t, ruleForm("", "any", "title", "contains", "STAND", "", "length", "at_least", "2", "h"))
		assert.Contains(t, b, "Hide events where title contains &#34;STAND&#34; or length is at least 2 h.")
		assert.Contains(t, b, "Hides 14 of 21 events")
		assert.Contains(t, b, "and 9 more")
	})

	t.Run("few", func(t *testing.T) {
		b := preview(t, ruleForm("", "all", "title", "contains", "focus", "", "length", "at_most", "120", "min"))
		assert.Contains(t, b, "Hides 7 of 21 events")
		assert.Equal(t, 5, strings.Count(b, `<span class="preview-title">Focus</span>`))
		assert.Contains(t, b, "and 2 more")
	})

	t.Run("nothing", func(t *testing.T) {
		b := preview(t, ruleForm("", "all", "kind", "is", "allday", ""))
		assert.Contains(t, b, "Hides 0 of 21 events")
		assert.Contains(t, b, "This rule hides nothing in the next 7 days.")
		assert.NotContains(t, b, "preview-more")
	})

	t.Run("incomplete rule", func(t *testing.T) {
		b := preview(t, ruleForm("", "all", "title", "contains", "", ""))
		assert.Contains(t, b, `<p class="box-empty">Enter the text of the title condition.</p>`)
		assert.Contains(t, b, `Hide events where title contains &#34;&#34;.`)
		assert.NotContains(t, b, "Hides")

		b = preview(t, ruleForm("", "all"))
		assert.Contains(t, b, `id="rule-sentence" hx-swap-oob="true">Add a condition to start.</p>`)
		assert.Contains(t, b, `<p class="box-empty">Add a condition.</p>`)
	})

	t.Run("feed error", func(t *testing.T) {
		e2 := newEnv(t, "https://calsync.example.com")
		e2.users(t)
		var st atomic.Int32
		st.Store(http.StatusInternalServerError)
		m2 := e2.feedMapping(t, testEmail, previewFeed, &st)
		resp := e2.do(t, e2.req(t, http.MethodPost, "/mappings/"+m2.ID+"/rules/preview", testEmail,
			ruleForm("", "all", "kind", "is", "allday", "")))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `<p class="form-error" role="alert">Could not load the feed: `)
		assert.NotContains(t, b, "secret-token")
	})

	t.Run("revoked access asks to sign in", func(t *testing.T) {
		e2 := newEnv(t, "https://calsync.example.com")
		e2.users(t)
		var st atomic.Int32
		m2 := e2.feedMapping(t, testEmail, previewFeed, &st)
		e2.google.revoked = true
		resp := e2.do(t, e2.req(t, http.MethodPost, "/mappings/"+m2.ID+"/rules/preview", testEmail,
			ruleForm("", "all", "kind", "is", "allday", "")))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, body(t, resp), `<p class="form-error" role="alert">`+mirror.MsgAccessRevoked+`</p>`)
	})
}

func TestParseRule(t *testing.T) {
	f := url.Values{
		"name": {"R"}, "match": {"all"},
		"cond-10-field": {"length"}, "cond-10-op": {"at_most"}, "cond-10-value": {"3"}, "cond-10-unit": {"h"},
		"cond-2-field": {"title"}, "cond-2-op": {"contains"}, "cond-2-value": {"a"},
		"cond-x-field": {"kind"}, "3-field": {"kind"}, "other": {"y"},
	}
	rl, msg := parseRule(f)
	assert.Empty(t, msg)
	assert.Equal(t, []filter.Condition{
		{Field: filter.FieldTitle, Op: filter.OpContains, Value: "a"},
		{Field: filter.FieldLength, Op: filter.OpAtMost, Value: "180"},
	}, rl.Conditions, "ordered by index, gaps and bad indexes skipped")
}

func TestNewPreviewItem(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	berlinDay := func(m time.Month, d int) time.Time { return time.Date(2027, m, d, 0, 0, 0, 0, berlin) }
	tests := map[string]struct {
		in   ics.Instance
		want previewItem
	}{
		"timed": {in: ics.Instance{Event: ics.Event{Summary: "S"}, Start: day(21).Add(9 * time.Hour),
			End: day(21).Add(9*time.Hour + 15*time.Minute)}, want: previewItem{Title: "S", When: "Mon 21 Dec 09:00", Meta: "15 min, busy"}},
		"all day": {in: ics.Instance{Event: ics.Event{Summary: "X", Transparent: true}, Start: day(24), End: day(25), AllDay: true},
			want: previewItem{Title: "X", When: "Thu 24 Dec, all day", Meta: "1 day, free"}},
		"days": {in: ics.Instance{Event: ics.Event{Summary: "F"}, Start: day(21), End: day(26), AllDay: true},
			want: previewItem{Title: "F", When: "Mon 21 Dec - Fri 25 Dec, all day", Meta: "5 days, busy"}},
		"day of a dst change": {in: ics.Instance{Event: ics.Event{Summary: "D"}, Start: berlinDay(3, 28),
			End: berlinDay(3, 29), AllDay: true}, want: previewItem{Title: "D", When: "Sun 28 Mar, all day", Meta: "1 day, busy"}},
		"days across a dst change": {in: ics.Instance{Event: ics.Event{Summary: "W"}, Start: berlinDay(3, 26),
			End: berlinDay(3, 31), AllDay: true},
			want: previewItem{Title: "W", When: "Fri 26 Mar - Tue 30 Mar, all day", Meta: "5 days, busy"}},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tt.want, newPreviewItem(tt.in))
		})
	}
}
