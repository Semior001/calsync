package rest

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/calendar/v3"

	"github.com/Semior001/calsync/internal/filter"
	"github.com/Semior001/calsync/internal/store"
)

func TestServer_ExportFilters(t *testing.T) {
	t.Run("rules and details", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		m := e.mapping(t, testEmail, "feed-cal", "Feed")
		e.rule(t, m.ID, "standups", true, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "Standup"})
		e.rule(t, m.ID, "long", false, filter.Condition{Field: filter.FieldLength, Op: filter.OpAtLeast, Value: "120"},
			filter.Condition{Field: filter.FieldShow, Op: filter.OpIs, Value: filter.ShowFree})
		require.NoError(t, e.store.SaveDetail(t.Context(), m.ID, filter.Detail{UID: "a@feed", Summary: "Focus",
			Location: "Room 1", Description: "line 1\nline 2"}))
		require.NoError(t, e.store.SaveDetail(t.Context(), m.ID, filter.Detail{UID: "b@feed", Key: "20261214T090000Z",
			Summary: "One-off"}))
		require.NoError(t, e.store.Hide(t.Context(), m.ID, filter.Hide{UID: "c@feed"}))

		resp := e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID+"/filters/export", testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
		assert.Equal(t, `attachment; filename=calsync-filters-feeds.example.com.json`,
			resp.Header.Get("Content-Disposition"))

		b := body(t, resp)
		assert.JSONEq(t, `{
			"version": 1,
			"rules": [
				{"name": "standups", "enabled": true, "match": "all",
					"conditions": [{"field": "title", "op": "contains", "value": "Standup"}]},
				{"name": "long", "enabled": false, "match": "all",
					"conditions": [{"field": "length", "op": "at_least", "value": "120"},
						{"field": "show", "op": "is", "value": "free"}]}
			],
			"details": [
				{"uid": "a@feed", "key": "", "summary": "Focus", "location": "Room 1", "description": "line 1\nline 2"},
				{"uid": "b@feed", "key": "20261214T090000Z", "summary": "One-off", "location": "", "description": ""}
			]
		}`, b)
		assert.NotContains(t, b, m.ID)
		assert.NotContains(t, b, "c@feed", "no hides")
		assert.NotContains(t, b, "secret-token", "no feed URL")
	})

	t.Run("empty", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		m := e.mapping(t, testEmail, "feed-cal", "Feed")

		resp := e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID+"/filters/export", testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.JSONEq(t, `{"version": 1, "rules": [], "details": []}`, body(t, resp))
	})

	t.Run("other user's mapping", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		m := e.mapping(t, otherEmail, "feed-cal", "Feed")
		e.rule(t, m.ID, "standups", true, filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: "Standup"})

		resp := e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID+"/filters/export", testEmail, nil))
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		assert.NotContains(t, body(t, resp), "standups")
	})

	for _, table := range []string{"filter_rules", "event_details"} {
		t.Run("store error "+table, func(t *testing.T) {
			e := newEnv(t, "https://calsync.example.com")
			e.users(t)
			m := e.mapping(t, testEmail, "feed-cal", "Feed")
			e.breakTable(t, table)

			resp := e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID+"/filters/export", testEmail, nil))
			assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		})
	}
}

func TestServer_ImportFilters(t *testing.T) {
	const day2 = "2026-12-15T08:00:00Z" // the standup on Tuesday
	titleRule := `{"name": "standups", "enabled": true, "match": "all",
		"conditions": [{"field": "title", "op": "contains", "value": "Standup"}]}`
	// setup makes an env with a mapping of the filters feed, one stored
	// rule and two stored details; status sets the feed response
	setup := func(t *testing.T) (*env, store.Mapping, *atomic.Int32) {
		t.Helper()
		e := newEnv(t, "https://calsync.example.com")
		e.users(t)
		status := &atomic.Int32{}
		m := e.filtersMapping(t, testEmail, status)
		e.rule(t, m.ID, "stored", true, filter.Condition{Field: filter.FieldKind, Op: filter.OpIs, Value: filter.KindAllDay})
		require.NoError(t, e.store.SaveDetail(t.Context(), m.ID, filter.Detail{UID: "lunch@test", Summary: "Old lunch"}))
		require.NoError(t, e.store.SaveDetail(t.Context(), m.ID, filter.Detail{UID: "noise@test", Summary: "Noise"}))
		return e, m, status
	}
	path := func(m store.Mapping) string { return "/mappings/" + m.ID + "/filters/import" }
	stored := func(t *testing.T, e *env, id string) ([]filter.Rule, []filter.Detail) {
		t.Helper()
		rs, err := e.store.Rules(t.Context(), id)
		require.NoError(t, err)
		ds, err := e.store.Details(t.Context(), id)
		require.NoError(t, err)
		return rs, ds
	}
	type ruleView struct {
		Name       string
		Enabled    bool
		Match      filter.Match
		Conditions []filter.Condition
	}
	views := func(rs []filter.Rule) []ruleView {
		return lo.Map(rs, func(r filter.Rule, _ int) ruleView {
			return ruleView{Name: r.Name, Enabled: r.Enabled, Match: r.Match, Conditions: r.Conditions}
		})
	}

	t.Run("merge", func(t *testing.T) {
		e, m, _ := setup(t)
		file := `{"version": 1,
			"rules": [` + titleRule + `,
				{"name": "long", "enabled": false, "match": "any",
					"conditions": [{"field": "length", "op": "at_least", "value": "120"}]}],
			"details": [
				{"uid": "lunch@test", "key": "", "summary": "New lunch", "location": "", "description": ""},
				{"uid": "standup@test", "key": "` + day2 + `", "summary": "", "location": "Room 2", "description": ""}]}`
		resp := e.do(t, e.upload(t, path(m), testEmail, []byte(file)))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "/mappings/"+m.ID+"/filters", resp.Header.Get("HX-Redirect"))
		assert.True(t, e.srv.Syncer.Pending(m.ID), "sync triggered")

		rs, ds := stored(t, e, m.ID)
		assert.Equal(t, []ruleView{
			{Name: "stored", Enabled: true, Match: filter.MatchAll,
				Conditions: []filter.Condition{{Field: filter.FieldKind, Op: filter.OpIs, Value: filter.KindAllDay}}},
			{Name: "standups", Enabled: true, Match: filter.MatchAll,
				Conditions: []filter.Condition{{Field: filter.FieldTitle, Op: filter.OpContains, Value: "Standup"}}},
			{Name: "long", Enabled: false, Match: filter.MatchAny,
				Conditions: []filter.Condition{{Field: filter.FieldLength, Op: filter.OpAtLeast, Value: "120"}}},
		}, views(rs), "added after the stored rule in file order, enabled kept")
		assert.ElementsMatch(t, []filter.Detail{
			{UID: "lunch@test", Summary: "New lunch"},
			{UID: "noise@test", Summary: "Noise"},
			{UID: "standup@test", Key: day2, Location: "Room 2"},
		}, ds, "same UID and key overwritten, others kept")
	})

	t.Run("orphan details left out", func(t *testing.T) {
		e, m, _ := setup(t)
		file := `{"version": 1, "rules": [], "details": [
			{"uid": "gone@test", "key": "", "summary": "Gone", "location": "", "description": ""},
			{"uid": "lunch@test", "key": "", "summary": "New lunch", "location": "", "description": ""},
			{"uid": "standup@test", "key": "2020-01-01T08:00:00Z", "summary": "Old", "location": "", "description": ""}]}`
		resp := e.do(t, e.upload(t, path(m), testEmail, []byte(file)))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "/mappings/"+m.ID+"/filters?skipped=2", resp.Header.Get("HX-Redirect"))

		_, ds := stored(t, e, m.ID)
		assert.ElementsMatch(t, []filter.Detail{
			{UID: "lunch@test", Summary: "New lunch"},
			{UID: "noise@test", Summary: "Noise"},
		}, ds)

		resp = e.do(t, e.req(t, http.MethodGet, resp.Header.Get("HX-Redirect"), testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Contains(t, body(t, resp), "Import left out 2 details: their events are not in this feed.")
	})

	t.Run("skipped not a positive number", func(t *testing.T) {
		e, m, _ := setup(t)
		for _, v := range []string{"-3", "0", "two"} {
			resp := e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID+"/filters?skipped="+v, testEmail, nil))
			require.Equal(t, http.StatusOK, resp.StatusCode, v)
			assert.NotContains(t, body(t, resp), "Import left out", v)
		}
	})

	t.Run("rules with the feed down", func(t *testing.T) {
		e, m, status := setup(t)
		status.Store(http.StatusInternalServerError)
		resp := e.do(t, e.upload(t, path(m), testEmail, []byte(`{"version": 1, "rules": [`+titleRule+`]}`)))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "/mappings/"+m.ID+"/filters", resp.Header.Get("HX-Redirect"))
		rs, _ := stored(t, e, m.ID)
		assert.Len(t, rs, 2)
	})

	t.Run("length at the cap", func(t *testing.T) {
		e, m, _ := setup(t)
		file := `{"version": 1, "rules": [{"name": "R", "enabled": true, "match": "all",
			"conditions": [{"field": "length", "op": "at_least", "value": "5270400"}]}]}`
		resp := e.do(t, e.upload(t, path(m), testEmail, []byte(file)))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NotEmpty(t, resp.Header.Get("HX-Redirect"))
		rs, _ := stored(t, e, m.ID)
		require.Len(t, rs, 2)
		assert.Equal(t, "5270400", rs[1].Conditions[0].Value)
	})

	t.Run("store error", func(t *testing.T) {
		e, m, _ := setup(t)
		e.breakTable(t, "filter_rules")
		resp := e.do(t, e.upload(t, path(m), testEmail, []byte(`{"version": 1, "rules": [`+titleRule+`]}`)))
		assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
		assert.False(t, e.srv.Syncer.Pending(m.ID), "no sync")
	})

	t.Run("busy", func(t *testing.T) {
		e, m, _ := setup(t)
		e.fillQueue()
		resp := e.do(t, e.upload(t, path(m), testEmail, []byte(`{"version": 1, "rules": [`+titleRule+`]}`)))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		assert.Equal(t, "/mappings/"+m.ID+"/filters?busy=1", resp.Header.Get("HX-Redirect"))
	})

	t.Run("round trip", func(t *testing.T) {
		e, m, _ := setup(t)
		require.NoError(t, e.store.SaveDetail(t.Context(), m.ID, filter.Detail{UID: "standup@test", Key: day2,
			Description: "line 1\nline 2"}))
		// the same feed into another calendar
		e.cal.AddCalendar(calendar.CalendarListEntry{Id: "feed-cal-2", Summary: "Feed 2", AccessRole: "owner",
			TimeZone: "Europe/Berlin"})
		m2, err := e.store.CreateMapping(t.Context(), store.Mapping{UserEmail: testEmail, ICSURL: m.ICSURL,
			CalendarID: "feed-cal-2", CalendarName: "Feed 2"})
		require.NoError(t, err)

		resp := e.do(t, e.req(t, http.MethodGet, "/mappings/"+m.ID+"/filters/export", testEmail, nil))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		resp = e.do(t, e.upload(t, path(m2), testEmail, []byte(body(t, resp))))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.Equal(t, "/mappings/"+m2.ID+"/filters", resp.Header.Get("HX-Redirect"))

		rs, ds := stored(t, e, m.ID)
		rs2, ds2 := stored(t, e, m2.ID)
		assert.Equal(t, views(rs), views(rs2))
		assert.Equal(t, ds, ds2)
	})

	t.Run("detail normalised", func(t *testing.T) {
		e, m, _ := setup(t)
		file := `{"version": 1, "rules": [], "details": [{"uid": "lunch@test", "key": "",
			"summary": "  Lunch  ", "location": " Canteen ", "description": "\r\n a\r\nb \r\n"}]}`
		resp := e.do(t, e.upload(t, path(m), testEmail, []byte(file)))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		require.NotEmpty(t, resp.Header.Get("HX-Redirect"))

		_, ds := stored(t, e, m.ID)
		d, ok := findDetail(ds, "lunch@test", "")
		require.True(t, ok)
		assert.Equal(t, "Lunch", d.Summary)
		assert.Equal(t, "Canteen", d.Location)
		assert.Equal(t, "a\nb", d.Description)
	})

	t.Run("errors", func(t *testing.T) {
		// valid is a file with a good rule and detail before the bad entry,
		// so a stored nothing shows the import is all or nothing
		valid := func(rule, detail string) string {
			rules, details := titleRule, `{"uid": "lunch@test", "key": "", "summary": "New", "location": "", "description": ""}`
			if rule != "" {
				rules += "," + rule
			}
			if detail != "" {
				details += "," + detail
			}
			return `{"version": 1, "rules": [` + rules + `], "details": [` + details + `]}`
		}
		cond := func(field, op, value string) string {
			return `{"field": "` + field + `", "op": "` + op + `", "value": "` + value + `"}`
		}
		rule := func(name string, conds ...string) string {
			return `{"name": "` + name + `", "enabled": true, "match": "all", "conditions": [` +
				strings.Join(conds, ",") + `]}`
		}
		detail := func(uid, key, summary string) string {
			return `{"uid": "` + uid + `", "key": "` + key + `", "summary": "` + summary +
				`", "location": "", "description": ""}`
		}
		tests := map[string]struct {
			req    func(t *testing.T, e *env, m store.Mapping) *http.Request
			msg    string
			status int32 // of the feed
		}{
			"bad multipart": {
				req: func(t *testing.T, e *env, m store.Mapping) *http.Request {
					r := e.req(t, http.MethodPost, path(m), testEmail, nil)
					r.Body = io.NopCloser(strings.NewReader("garbage"))
					r.Header.Set("Content-Type", "multipart/form-data; boundary=x")
					return r
				},
				msg: "Could not read the upload.",
			},
			"not multipart": {
				req: func(t *testing.T, e *env, m store.Mapping) *http.Request {
					return e.req(t, http.MethodPost, path(m), testEmail, url.Values{"x": {"y"}})
				},
				msg: "Could not read the upload.",
			},
			"no file": {
				req: func(t *testing.T, e *env, m store.Mapping) *http.Request {
					var buf bytes.Buffer
					mw := multipart.NewWriter(&buf)
					require.NoError(t, mw.WriteField("x", "y"))
					require.NoError(t, mw.Close())
					r := e.upload(t, path(m), testEmail, nil)
					r.Body = io.NopCloser(&buf)
					r.ContentLength = int64(buf.Len())
					r.Header.Set("Content-Type", mw.FormDataContentType())
					return r
				},
				msg: "Choose a file to import.",
			},
			"too large": {
				req: func(t *testing.T, e *env, m store.Mapping) *http.Request {
					return e.upload(t, path(m), testEmail, bytes.Repeat([]byte(" "), maxImportBytes))
				},
				msg: "The file is too large: at most 1 MiB.",
			},
			"bad json":      {msg: "The file is not a calsync filters file: unexpected EOF"},
			"unknown field": {msg: `The file is not a calsync filters file: json: unknown field &#34;hides&#34;`},
			"unknown rule field": {
				msg: `The file is not a calsync filters file: json: unknown field &#34;id&#34;`,
			},
			"unknown condition field": {
				msg: `The file is not a calsync filters file: json: unknown field &#34;color&#34;`,
			},
			"wrong type":          {msg: "The file is not a calsync filters file: wrong type of version."},
			"trailing data":       {msg: "The file is not a calsync filters file: text after the end."},
			"wrong version":       {msg: "The file has version 2, calsync reads version 1."},
			"empty name":          {msg: `Rule 2: Enter a name for the rule.`},
			"whitespace name":     {msg: `Rule 2: Enter a name for the rule.`},
			"empty title":         {msg: `Rule 2 &#34;R&#34;: Enter the text of the title condition.`},
			"over ten years":      {msg: `Rule 2 &#34;R&#34;: Enter a length of at most 10 years.`},
			"length in hours":     {msg: `Rule 2 &#34;R&#34;: Check the conditions: condition 0: bad value &#34;1h&#34; for length: want minutes`},
			"negative length":     {msg: `Rule 2 &#34;R&#34;: Check the conditions: condition 0: bad value &#34;-1&#34; for length: want minutes`},
			"unknown field value": {msg: `Rule 2 &#34;R&#34;: Check the conditions: condition 0: unknown field &#34;color&#34;`},
			"no conditions":       {msg: `Rule 2 &#34;R&#34;: Add a condition.`},
			"bad match":           {msg: `Rule 2 &#34;R&#34;: Check the conditions: unknown match &#34;some&#34;`},
			"empty uid":           {msg: "Detail 2 has no event UID."},
			"empty detail":        {msg: "Detail 2 has no title, location or description."},
			"feed down": {
				msg:    "Details are checked against the feed. Could not load the feed: load feed: fetch feed: unexpected status 500",
				status: http.StatusInternalServerError,
			},
		}
		files := map[string]string{
			"bad json":      `{"version": 1, "rules": [`,
			"unknown field": `{"version": 1, "rules": [], "details": [], "hides": []}`,
			"unknown rule field": `{"version": 1, "rules": [{"id": "r1", "name": "R", "enabled": true, "match": "all",
				"conditions": [` + cond("kind", "is", "allday") + `]}]}`,
			"unknown condition field": `{"version": 1, "rules": [{"name": "R", "enabled": true, "match": "all",
				"conditions": [{"field": "kind", "op": "is", "value": "allday", "color": "red"}]}]}`,
			"wrong type":          `{"version": "1", "rules": [], "details": []}`,
			"trailing data":       `{"version": 1, "rules": [], "details": []} {"version": 1}`,
			"wrong version":       `{"version": 2, "rules": [], "details": []}`,
			"empty name":          valid(rule("", cond("kind", "is", "allday")), ""),
			"whitespace name":     valid(rule("  ", cond("kind", "is", "allday")), ""),
			"empty title":         valid(rule("R", cond("title", "contains", " ")), ""),
			"over ten years":      valid(rule("R", cond("length", "at_least", "5270401")), ""),
			"length in hours":     valid(rule("R", cond("length", "at_least", "1h")), ""),
			"negative length":     valid(rule("R", cond("length", "at_least", "-1")), ""),
			"unknown field value": valid(rule("R", cond("color", "is", "red")), ""),
			"no conditions":       valid(rule("R"), ""),
			"bad match":           valid(`{"name": "R", "enabled": true, "match": "some", "conditions": [`+cond("kind", "is", "allday")+`]}`, ""),
			"empty uid":           valid("", detail("", "", "X")),
			"empty detail":        valid("", detail("lunch@test", "", " ")),
			"feed down":           valid("", detail("lunch@test", "", "X")),
		}
		for name, tt := range tests {
			t.Run(name, func(t *testing.T) {
				e, m, status := setup(t)
				status.Store(tt.status)
				before, beforeDetails := stored(t, e, m.ID)
				req := e.upload(t, path(m), testEmail, []byte(files[name]))
				if tt.req != nil {
					req = tt.req(t, e, m)
				}
				resp := e.do(t, req)
				require.Equal(t, http.StatusOK, resp.StatusCode)
				assert.Empty(t, resp.Header.Get("HX-Redirect"))
				assert.Contains(t, body(t, resp), `<div id="import-error"><p class="form-error" role="alert">`+tt.msg+`</p>`)

				rs, ds := stored(t, e, m.ID)
				assert.Equal(t, before, rs, "no rule stored")
				assert.Equal(t, beforeDetails, ds, "no detail stored")
				assert.False(t, e.srv.Syncer.Pending(m.ID), "no sync")
			})
		}
	})

	t.Run("no csrf", func(t *testing.T) {
		e, m, _ := setup(t)
		req := e.upload(t, path(m), testEmail, []byte(`{"version": 1, "rules": [`+titleRule+`]}`))
		req.Header.Del(csrfHeader)
		resp := e.do(t, req)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		rs, _ := stored(t, e, m.ID)
		assert.Len(t, rs, 1, "nothing imported")
	})

	t.Run("form csrf over the cap", func(t *testing.T) {
		e, m, _ := setup(t)
		// the token in the form, which requireUser parses, and a valid file
		// padded over the cap
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		require.NoError(t, mw.WriteField(csrfField, e.srv.csrfToken(session{Nonce: "nonce"})))
		fw, err := mw.CreateFormFile("file", "filters.json")
		require.NoError(t, err)
		_, err = fw.Write([]byte(`{"version": 1, "rules": [` + titleRule + `]}` + strings.Repeat(" ", maxImportBytes)))
		require.NoError(t, err)
		require.NoError(t, mw.Close())
		req := e.upload(t, path(m), testEmail, nil)
		req.Header.Del(csrfHeader)
		req.Body = io.NopCloser(&buf)
		req.ContentLength = int64(buf.Len())
		req.Header.Set("Content-Type", mw.FormDataContentType())

		resp := e.do(t, req)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		rs, _ := stored(t, e, m.ID)
		assert.Len(t, rs, 1, "nothing imported")
	})

	t.Run("other user's mapping", func(t *testing.T) {
		e, m, _ := setup(t)
		resp := e.do(t, e.upload(t, path(m), otherEmail, []byte(`{"version": 1, "rules": [`+titleRule+`]}`)))
		assert.Equal(t, http.StatusNotFound, resp.StatusCode)
		rs, _ := stored(t, e, m.ID)
		assert.Len(t, rs, 1, "nothing imported")
	})
}
