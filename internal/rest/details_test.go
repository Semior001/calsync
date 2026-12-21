package rest

import (
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Semior001/calsync/internal/filter"
	"github.com/Semior001/calsync/internal/store"
)

func TestServer_Details(t *testing.T) {
	const day2 = "2026-12-15T08:00:00Z" // the standup on Tuesday
	// newMapping makes an env with a mapping of the test user, so each case
	// starts with an empty sync queue
	newMapping := func(t *testing.T) (*env, store.Mapping, *atomic.Int32) {
		t.Helper()
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		var status atomic.Int32
		m := e.filtersMapping(t, testEmail, &status)
		return e, m, &status
	}
	get := func(t *testing.T, e *env, m store.Mapping, email, event, scope string) *http.Response {
		t.Helper()
		q := url.Values{"week": {"2026-12-16"}, "event": {event}, "scope": {scope}}
		return e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID+"/details?"+q.Encode(), email, nil))
	}
	post := func(t *testing.T, e *env, m store.Mapping, email string, form url.Values) *http.Response {
		t.Helper()
		return e.do(t, e.req(t, http.MethodPost, "/mappings/"+m.ID+"/details?week=2026-12-16", email, form))
	}
	details := func(t *testing.T, e *env, m store.Mapping) []filter.Detail {
		t.Helper()
		ds, err := e.store.Details(t.Context(), m.ID)
		require.NoError(t, err)
		return ds
	}
	save := func(t *testing.T, e *env, m store.Mapping, d filter.Detail) {
		t.Helper()
		require.NoError(t, e.store.SaveDetail(t.Context(), m.ID, d))
	}

	t.Run("form prefilled with the occurrence detail", func(t *testing.T) {
		e, m, _ := newMapping(t)
		save(t, e, m, filter.Detail{UID: "standup@test", Summary: "Daily", Location: "Room 1"})
		save(t, e, m, filter.Detail{UID: "standup@test", Key: day2, Description: "Demo day"})

		resp := get(t, e, m, testEmail, "standup@test|"+day2, "")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.True(t, strings.HasPrefix(b, `<dialog id="details"`), "only the modal is rendered")
		assert.Contains(t, b, `hx-on::load="this.showModal()"`)
		assert.Contains(t, b, `hx-post="/mappings/`+m.ID+`/details?week=2026-12-16"`)
		assert.Contains(t, b, `<input type="hidden" name="event" value="standup@test|`+day2+`">`)
		assert.Contains(t, b, `value="occurrence" checked`, "an empty scope is the occurrence")
		assert.Contains(t, b, `<input type="text" name="summary" value="">`)
		assert.Contains(t, b, `<textarea name="description" rows="4">Demo day</textarea>`)
		// the feed keeps its real title; the series location fills the empty one
		assert.Contains(t, b, "<dt>In the feed</dt>\n<dd>"+`<span class="details-title">Standup</span></dd>`)
		assert.Contains(t, b, "<dt>In Google</dt>\n<dd>"+`<span class="details-title">Standup</span>`+
			`<span class="details-location">Room 1</span><span class="details-description">Demo day</span></dd>`)
	})

	t.Run("series scope prefilled with the series detail", func(t *testing.T) {
		e, m, _ := newMapping(t)
		save(t, e, m, filter.Detail{UID: "standup@test", Summary: "Daily", Location: "Room 1"})
		save(t, e, m, filter.Detail{UID: "standup@test", Key: day2, Description: "Demo day"})

		resp := get(t, e, m, testEmail, "standup@test|"+day2, "series")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `value="series" checked`)
		assert.Contains(t, b, `<input type="text" name="summary" value="Daily">`)
		assert.Contains(t, b, `<input type="text" name="location" value="Room 1">`)
		assert.Contains(t, b, `<textarea name="description" rows="4"></textarea>`)
		assert.Contains(t, b, `hx-get="/mappings/`+m.ID+`/details?event=standup%40test%7C2026-12-15T08%3A00%3A00Z&amp;scope=occurrence&amp;week=2026-12-16"`)
		// sync merges the stored occurrence detail over the form's series values
		assert.Contains(t, b, "<dt>In Google</dt>\n<dd>"+`<span class="details-title">Standup</span>`+
			`<span class="details-location">Room 1</span><span class="details-description">Demo day</span></dd>`)
	})

	t.Run("occurrence with only a series detail opens the series scope", func(t *testing.T) {
		e, m, _ := newMapping(t)
		save(t, e, m, filter.Detail{UID: "standup@test", Summary: "Daily"})

		b := body(t, get(t, e, m, testEmail, "standup@test|"+day2, ""))
		assert.Contains(t, b, `value="series" checked`)
		assert.Contains(t, b, `<input type="text" name="summary" value="Daily">`)

		b = body(t, get(t, e, m, testEmail, "standup@test|"+day2, "occurrence"))
		assert.Contains(t, b, `value="occurrence" checked`, "an explicit scope wins")
		assert.Contains(t, b, `<input type="text" name="summary" value="">`)
	})

	t.Run("several selected events open the first", func(t *testing.T) {
		e, m, _ := newMapping(t)
		q := url.Values{"week": {"2026-12-16"}, "event": {"lunch@test|", "standup@test|" + day2}}
		resp := e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID+"/details?"+q.Encode(), testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `<input type="hidden" name="event" value="lunch@test|">`)
		assert.NotContains(t, b, `type="radio"`)
	})

	t.Run("single event has the series scope only", func(t *testing.T) {
		e, m, _ := newMapping(t)
		resp := get(t, e, m, testEmail, "lunch@test|", "occurrence")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `<input type="hidden" name="scope" value="series">`)
		assert.NotContains(t, b, `type="radio"`)
	})

	t.Run("generic feed title previews the user title", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		var status atomic.Int32
		m := e.feedMapping(t, testEmail, "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//calsync//test//EN\r\n"+
			"BEGIN:VEVENT\r\nUID:busy@test\r\nDTSTAMP:20261201T000000Z\r\nDTSTART:20261215T113000Z\r\n"+
			"DTEND:20261215T123000Z\r\nSUMMARY:Busy\r\nDESCRIPTION:From Outlook\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", &status)

		resp := post(t, e, m, testEmail, url.Values{"event": {"busy@test|"}, "scope": {"series"},
			"summary": {"Lunch"}, "description": {"Line 1\nLine 2"}, "location": {"bad\nline"}})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `<span class="details-title">Busy</span><span class="details-description">From Outlook</span>`)
		assert.Contains(t, b, `<span class="details-title">Lunch</span>`, "the posted values are previewed")
		assert.Contains(t, b, "<span class=\"details-description\">From Outlook\n\nLine 1\nLine 2</span>")
	})

	t.Run("feed error leaves the form", func(t *testing.T) {
		e, m, status := newMapping(t)
		status.Store(http.StatusInternalServerError)
		resp := get(t, e, m, testEmail, "lunch@test|", "")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `<p class="hint" role="status">Could not load the feed: `)
		assert.Contains(t, b, `name="summary"`)
		assert.NotContains(t, b, "secret-token")
	})

	t.Run("event no longer in the feed", func(t *testing.T) {
		e, m, _ := newMapping(t)
		resp := get(t, e, m, testEmail, "gone@test|", "")
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, body(t, resp), "This event is no longer in the feed.")
	})

	t.Run("save", func(t *testing.T) {
		e, m, _ := newMapping(t)
		resp := post(t, e, m, testEmail, url.Values{"event": {"standup@test|" + day2}, "scope": {"occurrence"},
			"summary": {"  Demo  "}, "location": {" Room 2 "}, "description": {"\n Agenda \n"}})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)

		assert.Equal(t, []filter.Detail{{UID: "standup@test", Key: day2, Summary: "Demo", Location: "Room 2",
			Description: "Agenda"}}, details(t, e, m), "trimmed")
		assert.True(t, e.srv.Syncer.Pending(m.ID), "sync triggered")
		assert.Equal(t, "#week", resp.Header.Get("HX-Retarget"))
		assert.Equal(t, "outerHTML", resp.Header.Get("HX-Reswap"))
		assert.True(t, strings.HasPrefix(b, `<section class="box" id="week"`), "the week is rendered")
		assert.Contains(t, b, `hx-post="/mappings/`+m.ID+`/hides?week=2026-12-14"`, "the same week")
		assert.Contains(t, b, `<dialog id="details" hx-swap-oob="delete"></dialog>`, "the modal is closed")
		assert.NotContains(t, b, "busy, try again")
	})

	t.Run("description line breaks are LF", func(t *testing.T) {
		e, m, _ := newMapping(t)
		resp := post(t, e, m, testEmail, url.Values{"event": {"lunch@test|"}, "description": {"Line 1\r\nLine 2\r\n"}})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, []filter.Detail{{UID: "lunch@test", Description: "Line 1\nLine 2"}}, details(t, e, m))
	})

	t.Run("event or occurrence not in the feed", func(t *testing.T) {
		e, m, _ := newMapping(t)
		for name, form := range map[string]url.Values{
			"unknown uid":        {"event": {"gone@test|"}, "summary": {"Gone"}},
			"not an occurrence":  {"event": {"standup@test|2026-12-15T09:00:00Z"}, "scope": {"occurrence"}, "summary": {"X"}},
			"occurrence of none": {"event": {"gone@test|" + day2}, "scope": {"occurrence"}, "summary": {"X"}},
		} {
			t.Run(name, func(t *testing.T) {
				resp := post(t, e, m, testEmail, form)
				require.Equal(t, http.StatusOK, resp.StatusCode)
				b := body(t, resp)
				assert.True(t, strings.HasPrefix(b, `<dialog id="details"`))
				assert.Contains(t, b, `<p class="form-error" role="alert">This event is no longer in the feed.</p>`)
			})
		}
		assert.Empty(t, details(t, e, m), "nothing written")
		assert.False(t, e.srv.Syncer.Pending(m.ID))
	})

	t.Run("feed error does not block the save", func(t *testing.T) {
		e, m, status := newMapping(t)
		status.Store(http.StatusInternalServerError)
		resp := post(t, e, m, testEmail, url.Values{"event": {"lunch@test|"}, "summary": {"Lunch"}})
		assert.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "#week", resp.Header.Get("HX-Retarget"), "saved, the modal is closed")
		assert.Equal(t, []filter.Detail{{UID: "lunch@test", Summary: "Lunch"}}, details(t, e, m))
	})

	t.Run("week error after a save", func(t *testing.T) {
		e, m, _ := newMapping(t)
		e.breakTable(t, "filter_rules")
		resp := post(t, e, m, testEmail, url.Values{"event": {"lunch@test|"}, "summary": {"Lunch"}})
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		assert.Equal(t, []filter.Detail{{UID: "lunch@test", Summary: "Lunch"}}, details(t, e, m), "stored")
	})

	t.Run("save the series of an occurrence", func(t *testing.T) {
		e, m, _ := newMapping(t)
		resp := post(t, e, m, testEmail, url.Values{"event": {"standup@test|" + day2}, "scope": {"series"},
			"summary": {"Daily"}})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, []filter.Detail{{UID: "standup@test", Summary: "Daily"}}, details(t, e, m))
	})

	t.Run("save updates in place", func(t *testing.T) {
		e, m, _ := newMapping(t)
		save(t, e, m, filter.Detail{UID: "lunch@test", Summary: "Old", Location: "Here"})
		resp := post(t, e, m, testEmail, url.Values{"event": {"lunch@test|"}, "summary": {"New"}})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, []filter.Detail{{UID: "lunch@test", Summary: "New"}}, details(t, e, m))
	})

	t.Run("clear deletes", func(t *testing.T) {
		e, m, _ := newMapping(t)
		save(t, e, m, filter.Detail{UID: "standup@test", Key: day2, Summary: "Demo"})
		save(t, e, m, filter.Detail{UID: "standup@test", Summary: "Daily"})
		resp := post(t, e, m, testEmail, url.Values{"event": {"standup@test|" + day2}, "scope": {"occurrence"},
			"summary": {"  "}})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, []filter.Detail{{UID: "standup@test", Summary: "Daily"}}, details(t, e, m),
			"only the detail of the scope")
		assert.True(t, e.srv.Syncer.Pending(m.ID))
		assert.Contains(t, body(t, resp), `<dialog id="details" hx-swap-oob="delete"></dialog>`)
	})

	t.Run("clear with no stored detail", func(t *testing.T) {
		e, m, _ := newMapping(t)
		resp := post(t, e, m, testEmail, url.Values{"event": {"lunch@test|"}, "scope": {"series"}})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Empty(t, details(t, e, m))
		assert.False(t, e.srv.Syncer.Pending(m.ID), "nothing changed, no sync")
		assert.Equal(t, "#week", resp.Header.Get("HX-Retarget"))
	})

	t.Run("validation error", func(t *testing.T) {
		e, m, _ := newMapping(t)
		resp := post(t, e, m, testEmail, url.Values{"event": {"lunch@test|"}, "summary": {"Lunch\nbreak"},
			"location": {"Café"}})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		b := body(t, resp)
		assert.Empty(t, details(t, e, m))
		assert.False(t, e.srv.Syncer.Pending(m.ID))
		assert.Empty(t, resp.Header.Get("HX-Retarget"), "the modal replaces itself")
		assert.True(t, strings.HasPrefix(b, `<dialog id="details"`))
		assert.Contains(t, b, `<p class="form-error" role="alert">Check the title: has a line break.</p>`)
		assert.Contains(t, b, `<input type="text" name="location" value="Café">`, "the input is kept")
	})

	t.Run("too long", func(t *testing.T) {
		e, m, _ := newMapping(t)
		resp := post(t, e, m, testEmail, url.Values{"event": {"lunch@test|"}, "location": {strings.Repeat("é", 1025)}})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, body(t, resp), "Check the location: too long: 1025 characters, at most 1024.")
		assert.Empty(t, details(t, e, m))
	})

	t.Run("busy", func(t *testing.T) {
		e, m, _ := newMapping(t)
		e.fillQueue()
		resp := post(t, e, m, testEmail, url.Values{"event": {"lunch@test|"}, "summary": {"Lunch"}})
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, body(t, resp), `<p class="hint" role="status">busy, try again</p>`)
		assert.Len(t, details(t, e, m), 1, "the detail is saved anyway")
		assert.False(t, e.srv.Syncer.Pending(m.ID))
	})

	t.Run("save error", func(t *testing.T) {
		e, m, _ := newMapping(t)
		e.breakTable(t, "event_details")
		resp := post(t, e, m, testEmail, url.Values{"event": {"lunch@test|"}, "summary": {"Lunch"}})
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		assert.False(t, e.srv.Syncer.Pending(m.ID))

		resp = post(t, e, m, testEmail, url.Values{"event": {"lunch@test|"}})
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode, "delete error")

		resp = post(t, e, m, testEmail, url.Values{"event": {"lunch@test|"}, "summary": {"Lunch\nbreak"}})
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode, "load error after a validation error")

		resp = get(t, e, m, testEmail, "lunch@test|", "")
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode, "load error")
	})

	t.Run("bad request", func(t *testing.T) {
		e, m, _ := newMapping(t)
		for name, tt := range map[string]struct{ event, scope string }{
			"no bar":        {event: "lunch@test", scope: "series"},
			"no uid":        {event: "|" + day2, scope: "occurrence"},
			"unknown scope": {event: "lunch@test|", scope: "all"},
		} {
			t.Run(name, func(t *testing.T) {
				assert.Equal(t, http.StatusBadRequest, get(t, e, m, testEmail, tt.event, tt.scope).StatusCode)
				resp := post(t, e, m, testEmail, url.Values{"event": {tt.event}, "scope": {tt.scope}, "summary": {"X"}})
				assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
			})
		}
		assert.Empty(t, details(t, e, m), "nothing written")
		assert.False(t, e.srv.Syncer.Pending(m.ID))
	})

	t.Run("other user's mapping", func(t *testing.T) {
		e, m, _ := newMapping(t)
		assert.Equal(t, http.StatusNotFound, get(t, e, m, otherEmail, "lunch@test|", "").StatusCode)
		resp := post(t, e, m, otherEmail, url.Values{"event": {"lunch@test|"}, "summary": {"Lunch"}})
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.Empty(t, details(t, e, m))
		assert.False(t, e.srv.Syncer.Pending(m.ID))
	})

	t.Run("csrf required", func(t *testing.T) {
		e, m, _ := newMapping(t)
		r := e.req(t, http.MethodPost, "/mappings/"+m.ID+"/details", testEmail,
			url.Values{"event": {"lunch@test|"}, "summary": {"Lunch"}})
		r.Header.Del(csrfHeader)
		assert.Equal(t, http.StatusForbidden, e.do(t, r).StatusCode)
		assert.Empty(t, details(t, e, m))
	})
}

func TestDetailsScope(t *testing.T) {
	tests := map[string]struct {
		v, key, want string
		ok           bool
	}{
		"series":              {v: "series", key: "k", want: scopeSeries, ok: true},
		"occurrence":          {v: "occurrence", key: "k", want: scopeOccurrence, ok: true},
		"empty is occurrence": {v: "", key: "k", want: scopeOccurrence, ok: true},
		"no key is series":    {v: "occurrence", key: "", want: scopeSeries, ok: true},
		"empty with no key":   {v: "", key: "", want: scopeSeries, ok: true},
		"unknown":             {v: "all", key: "k"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := detailsScope(tt.v, tt.key)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.want, got)
		})
	}
}
