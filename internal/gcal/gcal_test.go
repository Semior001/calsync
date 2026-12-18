package gcal

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
	"google.golang.org/api/calendar/v3"
	"google.golang.org/api/googleapi"

	"github.com/Semior001/calsync/internal/gcal/gcaltest"
	"github.com/Semior001/calsync/internal/ics"
)

func newTestClient(t *testing.T, srv *gcaltest.Server) *Client {
	t.Helper()
	c, err := NewClient(t.Context(), srv.Client(), rate.NewLimiter(rate.Inf, 1), srv.Options()...)
	require.NoError(t, err)
	return c
}

// exchangeUID is an Exchange UID: a hex-encoded blob of 112 characters.
const exchangeUID = "040000008200E00074C5B7101A82E00800000000" +
	"A1B2C3D4A1B2C3D4A1B2C3D4A1B2C3D4A1B2C3D4A1B2C3D4A1B2C3D4A1B2C3D4A1B2C3D4"

func TestClient_Calendars(t *testing.T) {
	t.Run("only writable calendars across pages", func(t *testing.T) {
		srv := gcaltest.NewServer(t, 2)
		srv.AddCalendar(calendar.CalendarListEntry{Id: "me@example.com", Summary: "Me", Primary: true, AccessRole: "owner", TimeZone: "Europe/Berlin"})
		srv.AddCalendar(calendar.CalendarListEntry{Id: "holidays", Summary: "Holidays", AccessRole: "reader", TimeZone: "UTC"})
		srv.AddCalendar(calendar.CalendarListEntry{Id: "busy", Summary: "Busy", AccessRole: "freeBusyReader"})
		srv.AddCalendar(calendar.CalendarListEntry{Id: "shared", Summary: "Shared", AccessRole: "writer", TimeZone: "UTC"})
		srv.AddCalendar(calendar.CalendarListEntry{Id: "work", Summary: "Work", AccessRole: "owner", TimeZone: "Asia/Almaty"})

		cals, err := newTestClient(t, srv).Calendars(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []Calendar{
			{ID: "me@example.com", Name: "Me", Primary: true, TimeZone: "Europe/Berlin"},
			{ID: "shared", Name: "Shared", TimeZone: "UTC"},
			{ID: "work", Name: "Work", TimeZone: "Asia/Almaty"},
		}, cals)
		assert.Len(t, srv.Calls(), 2, "three writable calendars with page size 2 take two pages")
	})

	t.Run("api error is wrapped", func(t *testing.T) {
		srv := gcaltest.NewServer(t, 0)
		srv.Fail(http.MethodGet, "/calendar/v3/users/me/calendarList", http.StatusInternalServerError)

		_, err := newTestClient(t, srv).Calendars(t.Context())
		require.ErrorContains(t, err, "list calendars: ")
		var gerr *googleapi.Error
		require.ErrorAs(t, err, &gerr)
		assert.Equal(t, http.StatusInternalServerError, gerr.Code)
	})
}

func TestClient_TimeZone(t *testing.T) {
	srv := gcaltest.NewServer(t, 0)
	srv.AddCalendar(calendar.CalendarListEntry{Id: "me@example.com", Primary: true, AccessRole: "owner", TimeZone: "Asia/Almaty"})
	srv.AddCalendar(calendar.CalendarListEntry{Id: "a@group.calendar.google.com", Summary: "A", AccessRole: "owner", TimeZone: "Europe/Berlin"})
	c := newTestClient(t, srv)

	t.Run("calendar time zone", func(t *testing.T) {
		tz, err := c.TimeZone(t.Context(), "a@group.calendar.google.com")
		require.NoError(t, err)
		assert.Equal(t, "Europe/Berlin", tz)
	})

	t.Run("primary calendar", func(t *testing.T) {
		tz, err := c.TimeZone(t.Context(), "primary")
		require.NoError(t, err)
		assert.Equal(t, "Asia/Almaty", tz)
	})

	t.Run("unknown calendar", func(t *testing.T) {
		_, err := c.TimeZone(t.Context(), "missing")
		require.ErrorContains(t, err, "get calendar missing: ")
		var gerr *googleapi.Error
		require.ErrorAs(t, err, &gerr)
		assert.Equal(t, http.StatusNotFound, gerr.Code)
	})
}

func TestClient_CreateCalendar(t *testing.T) {
	t.Run("returns the new calendar", func(t *testing.T) {
		srv := gcaltest.NewServer(t, 0)
		c := newTestClient(t, srv)

		cal, err := c.CreateCalendar(t.Context(), "Team feed", "Asia/Almaty")
		require.NoError(t, err)
		assert.NotEmpty(t, cal.ID)
		assert.Equal(t, "Team feed", cal.Name)
		assert.Equal(t, "Asia/Almaty", cal.TimeZone, "time zone sent on insert")
		assert.False(t, cal.Primary)

		cals, err := c.Calendars(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []Calendar{cal}, cals)
	})

	t.Run("api error is wrapped", func(t *testing.T) {
		srv := gcaltest.NewServer(t, 0)
		srv.Fail(http.MethodPost, "/calendar/v3/calendars", http.StatusForbidden)

		_, err := newTestClient(t, srv).CreateCalendar(t.Context(), "x", "UTC")
		require.ErrorContains(t, err, "insert calendar: ")
		var gerr *googleapi.Error
		require.ErrorAs(t, err, &gerr)
		assert.Equal(t, http.StatusForbidden, gerr.Code)
	})
}

func TestClient_Import(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	const calID = "feed@group.calendar.google.com"
	m1 := Target{MappingID: "m1"}

	tests := []struct {
		name string
		tz   string
		ev   ics.Event
		want calendar.Event
	}{
		{
			name: "timed recurring with TZID",
			tz:   "Asia/Almaty",
			ev: ics.Event{
				UID: "rec-1@test", Summary: "Weekly", Description: "notes", Location: "Room 1", Status: "CONFIRMED", Sequence: 3,
				Start:   ics.Time{Time: time.Date(2026, 12, 7, 10, 0, 0, 0, berlin), TZID: "Europe/Berlin"},
				End:     ics.Time{Time: time.Date(2026, 12, 7, 11, 0, 0, 0, berlin), TZID: "Europe/Berlin"},
				RRules:  []string{"RRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=10", "RDATE;TZID=Europe/Berlin:20261209T100000"},
				ExDates: []ics.Time{{Time: time.Date(2026, 12, 14, 10, 0, 0, 0, berlin), TZID: "Europe/Berlin"}, {Date: "2026-12-21"}},
			},
			want: calendar.Event{
				ICalUID: m1.ICalUID("rec-1@test"), Summary: "Weekly", Description: "notes", Location: "Room 1", Sequence: 3,
				Status: "confirmed", Transparency: "opaque",
				Start: &calendar.EventDateTime{DateTime: "2026-12-07T10:00:00+01:00", TimeZone: "Europe/Berlin"},
				End:   &calendar.EventDateTime{DateTime: "2026-12-07T11:00:00+01:00", TimeZone: "Europe/Berlin"},
				Recurrence: []string{
					"RRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=10",
					"RDATE;TZID=Europe/Berlin:20261209T100000",
					"EXDATE:20261214T090000Z,20261221T090000Z",
				},
			},
		},
		{
			name: "all-day series",
			ev: ics.Event{
				UID: "day@test", Summary: "Holiday", Status: "CONFIRMED",
				Start:   ics.Time{Date: "2026-12-24"},
				End:     ics.Time{Date: "2026-12-25"},
				RRules:  []string{"RRULE:FREQ=YEARLY"},
				ExDates: []ics.Time{{Date: "2027-12-24"}, {Time: time.Date(2028, 12, 24, 0, 0, 0, 0, time.UTC), TZID: "UTC"}},
			},
			want: calendar.Event{
				ICalUID: m1.ICalUID("day@test"), Summary: "Holiday", Status: "confirmed", Transparency: "opaque",
				Start:      &calendar.EventDateTime{Date: "2026-12-24"},
				End:        &calendar.EventDateTime{Date: "2026-12-25"},
				Recurrence: []string{"RRULE:FREQ=YEARLY", "EXDATE;VALUE=DATE:20271224,20281224"},
			},
		},
		{
			name: "recurring UTC event gets a time zone",
			ev: ics.Event{
				UID: "utc@test", Status: "CONFIRMED",
				Start:  ics.Time{Time: time.Date(2026, 12, 7, 9, 0, 0, 0, time.UTC), TZID: "UTC"},
				End:    ics.Time{Time: time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC), TZID: "UTC"},
				RRules: []string{"RRULE:FREQ=DAILY;COUNT=3"},
			},
			want: calendar.Event{
				ICalUID: m1.ICalUID("utc@test"), Status: "confirmed", Transparency: "opaque",
				Start:      &calendar.EventDateTime{DateTime: "2026-12-07T09:00:00Z", TimeZone: "UTC"},
				End:        &calendar.EventDateTime{DateTime: "2026-12-07T10:00:00Z", TimeZone: "UTC"},
				Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=3"},
			},
		},
		{
			name: "floating series in calendar zone",
			tz:   "Europe/Berlin",
			ev: ics.Event{
				UID: "float@test", Status: "CONFIRMED",
				Start:   ics.Time{Time: time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC), Floating: true},
				End:     ics.Time{Time: time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC), Floating: true},
				RRules:  []string{"RRULE:FREQ=DAILY;COUNT=3"},
				ExDates: []ics.Time{{Time: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), Floating: true}},
			},
			want: calendar.Event{
				ICalUID: m1.ICalUID("float@test"), Status: "confirmed", Transparency: "opaque",
				Start:      &calendar.EventDateTime{DateTime: "2026-12-07T10:00:00", TimeZone: "Europe/Berlin"},
				End:        &calendar.EventDateTime{DateTime: "2026-12-07T11:00:00", TimeZone: "Europe/Berlin"},
				Recurrence: []string{"RRULE:FREQ=DAILY;COUNT=3", "EXDATE:20261208T090000Z"},
			},
		},
		{
			name: "floating without calendar zone falls back to UTC",
			ev: ics.Event{
				UID: "float-utc@test", Status: "CONFIRMED",
				Start: ics.Time{Time: time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC), Floating: true},
				End:   ics.Time{Time: time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC), Floating: true},
			},
			want: calendar.Event{
				ICalUID: m1.ICalUID("float-utc@test"), Status: "confirmed", Transparency: "opaque",
				Start: &calendar.EventDateTime{DateTime: "2026-12-07T10:00:00", TimeZone: "UTC"},
				End:   &calendar.EventDateTime{DateTime: "2026-12-07T11:00:00", TimeZone: "UTC"},
			},
		},
		{
			name: "tentative and transparent",
			ev: ics.Event{
				UID: "tt@test", Status: "TENTATIVE", Transparent: true,
				Start: ics.Time{Date: "2026-12-10"},
				End:   ics.Time{Date: "2026-12-11"},
			},
			want: calendar.Event{
				ICalUID: m1.ICalUID("tt@test"), Status: "tentative", Transparency: "transparent",
				Start: &calendar.EventDateTime{Date: "2026-12-10"},
				End:   &calendar.EventDateTime{Date: "2026-12-11"},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := gcaltest.NewServer(t, 0)
			srv.AddCalendar(calendar.CalendarListEntry{Id: calID, AccessRole: "owner"})

			require.NoError(t, newTestClient(t, srv).Import(t.Context(), Target{CalendarID: calID, TimeZone: tt.tz, MappingID: "m1"}, tt.ev))

			events := srv.Events(calID)
			require.Len(t, events, 1)
			got := events[0]
			assert.NotEmpty(t, got.Id)
			got.Id = ""
			tt.want.ExtendedProperties = &calendar.EventExtendedProperties{Private: map[string]string{"calsync-mapping": "m1"}}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestClient_ImportPerMapping(t *testing.T) {
	const calID = "feed"
	srv := gcaltest.NewServer(t, 0)
	srv.AddCalendar(calendar.CalendarListEntry{Id: calID, AccessRole: "owner"})
	c := newTestClient(t, srv)
	ev := ics.Event{UID: "a@test", Start: ics.Time{Date: "2026-12-10"}, End: ics.Time{Date: "2026-12-11"}}
	a := Target{CalendarID: calID, MappingID: "m1"}
	b := Target{CalendarID: calID, MappingID: "m2"}

	require.NoError(t, c.Import(t.Context(), a, ev))
	require.NoError(t, c.Import(t.Context(), b, ev))

	events := srv.Events(calID)
	require.Len(t, events, 2)
	assert.Equal(t, a.ICalUID("a@test"), events[0].ICalUID)
	assert.Equal(t, "m1", events[0].ExtendedProperties.Private["calsync-mapping"])
	assert.Equal(t, b.ICalUID("a@test"), events[1].ICalUID)
	assert.Equal(t, "m2", events[1].ExtendedProperties.Private["calsync-mapping"])
}

func TestClient_ImportOverride(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	const calID = "feed"

	srv := gcaltest.NewServer(t, 0)
	srv.AddCalendar(calendar.CalendarListEntry{Id: calID, AccessRole: "owner"})
	c := newTestClient(t, srv)

	master := ics.Event{
		UID: "rec@test", Summary: "Weekly", Status: "CONFIRMED",
		Start:  ics.Time{Time: time.Date(2026, 12, 7, 10, 0, 0, 0, berlin), TZID: "Europe/Berlin"},
		End:    ics.Time{Time: time.Date(2026, 12, 7, 11, 0, 0, 0, berlin), TZID: "Europe/Berlin"},
		RRules: []string{"RRULE:FREQ=WEEKLY;COUNT=4"},
	}
	override := ics.Event{
		UID: "rec@test", Summary: "Moved", Status: "CONFIRMED",
		Start:        ics.Time{Time: time.Date(2026, 12, 14, 12, 0, 0, 0, berlin), TZID: "Europe/Berlin"},
		End:          ics.Time{Time: time.Date(2026, 12, 14, 13, 0, 0, 0, berlin), TZID: "Europe/Berlin"},
		RRules:       []string{"RRULE:FREQ=WEEKLY;COUNT=4"}, // ignored on an override
		RecurrenceID: &ics.Time{Time: time.Date(2026, 12, 14, 10, 0, 0, 0, berlin), TZID: "Europe/Berlin"},
	}
	require.NoError(t, c.Import(t.Context(), Target{CalendarID: calID, TimeZone: "UTC", MappingID: "m1"}, master))
	require.NoError(t, c.Import(t.Context(), Target{CalendarID: calID, TimeZone: "UTC", MappingID: "m1"}, override))

	events := srv.Events(calID)
	require.Len(t, events, 2)
	assert.Nil(t, events[0].OriginalStartTime)
	assert.Equal(t, &calendar.EventDateTime{DateTime: "2026-12-14T09:00:00Z", TimeZone: "Europe/Berlin"}, events[1].OriginalStartTime)
	assert.Empty(t, events[1].Recurrence)
	assert.Equal(t, "Moved", events[1].Summary)
	assert.Equal(t, events[0].Id, events[1].RecurringEventId)

	t.Run("repeat import updates instead of duplicating", func(t *testing.T) {
		master.Summary = "Weekly v2"
		override.Summary = "Moved v2"
		require.NoError(t, c.Import(t.Context(), Target{CalendarID: calID, TimeZone: "UTC", MappingID: "m1"}, master))
		require.NoError(t, c.Import(t.Context(), Target{CalendarID: calID, TimeZone: "UTC", MappingID: "m1"}, override))

		again := srv.Events(calID)
		require.Len(t, again, 2)
		assert.Equal(t, events[0].Id, again[0].Id)
		assert.Equal(t, "Weekly v2", again[0].Summary)
		assert.Equal(t, events[1].Id, again[1].Id)
		assert.Equal(t, "Moved v2", again[1].Summary)
	})

	t.Run("floating and all-day overrides", func(t *testing.T) {
		require.NoError(t, c.Import(t.Context(), Target{CalendarID: calID, TimeZone: "Europe/Berlin", MappingID: "m1"}, ics.Event{
			UID: "float@test", Status: "CONFIRMED",
			Start:        ics.Time{Time: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC), Floating: true},
			End:          ics.Time{Time: time.Date(2026, 12, 8, 13, 0, 0, 0, time.UTC), Floating: true},
			RecurrenceID: &ics.Time{Time: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), Floating: true},
		}))
		require.NoError(t, c.Import(t.Context(), Target{CalendarID: calID, TimeZone: "", MappingID: "m1"}, ics.Event{
			UID: "day@test", Status: "CONFIRMED",
			Start:        ics.Time{Date: "2026-12-26"},
			End:          ics.Time{Date: "2026-12-27"},
			RecurrenceID: &ics.Time{Date: "2026-12-25"},
		}))

		events := srv.Events(calID)
		require.Len(t, events, 4)
		assert.Equal(t, &calendar.EventDateTime{DateTime: "2026-12-08T09:00:00Z", TimeZone: "Europe/Berlin"}, events[2].OriginalStartTime)
		assert.Equal(t, &calendar.EventDateTime{Date: "2026-12-25"}, events[3].OriginalStartTime)
	})
}

func TestOriginalStart(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)

	tests := []struct {
		name string
		rid  ics.Time
		tz   string
		want string
	}{
		{name: "date", rid: ics.Time{Date: "2026-12-25"}, tz: "Europe/Berlin", want: "2026-12-25"},
		{name: "TZID", rid: ics.Time{Time: time.Date(2026, 12, 14, 10, 0, 0, 0, berlin), TZID: "Europe/Berlin"}, tz: "UTC", want: "2026-12-14T09:00:00Z"},
		{name: "floating in calendar zone", rid: ics.Time{Time: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), Floating: true}, tz: "Europe/Berlin", want: "2026-12-08T09:00:00Z"},
		{name: "floating without calendar zone", rid: ics.Time{Time: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), Floating: true}, want: "2026-12-08T10:00:00Z"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := OriginalStart(tt.rid, tt.tz)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}

	t.Run("unknown calendar zone", func(t *testing.T) {
		_, err := OriginalStart(ics.Time{Time: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC), Floating: true}, "Nowhere/Land")
		require.ErrorContains(t, err, `load calendar time zone "Nowhere/Land"`)
	})
}

func TestTarget_ICalUID(t *testing.T) {
	tgt := Target{CalendarID: "feed", TimeZone: "UTC", MappingID: "3f9a0c7e5b21d864"}
	// a change to the hash re-keys every copy and needs a migration that
	// clears the feed state
	assert.Equal(t, "jcd6ndv93nt6v2fp3p6h", tgt.ICalUID(exchangeUID))

	tests := []struct {
		name string
		uid  string
	}{
		{name: "empty", uid: ""},
		{name: "short", uid: "probe0000"},
		{name: "email-like", uid: "abc-123@example.com"},
		{name: "exchange", uid: exchangeUID},
	}
	hashes := make([]string, 0, len(tests))
	for _, tt := range tests {
		hashes = append(hashes, tgt.ICalUID(tt.uid))
		t.Run(tt.name, func(t *testing.T) {
			got := tgt.ICalUID(tt.uid)
			assert.Regexp(t, `^[0-9a-v]{20}$`, got)
		})
	}

	t.Run("different UIDs differ", func(t *testing.T) {
		assert.Len(t, lo.Uniq(hashes), len(tests))
	})

	t.Run("same UID under two mappings differs", func(t *testing.T) {
		assert.NotEqual(t, tgt.ICalUID(exchangeUID), Target{MappingID: "a1b2c3d4e5f60718"}.ICalUID(exchangeUID))
	})

	t.Run("only the mapping ID is hashed", func(t *testing.T) {
		other := Target{CalendarID: "other", TimeZone: "Asia/Almaty", MappingID: tgt.MappingID}
		assert.Equal(t, tgt.ICalUID(exchangeUID), other.ICalUID(exchangeUID))
	})
}

func TestClient_ImportErrors(t *testing.T) {
	const calID = "feed"
	ev := ics.Event{UID: "a@test", Start: ics.Time{Date: "2026-12-10"}, End: ics.Time{Date: "2026-12-11"}}

	t.Run("api error is wrapped", func(t *testing.T) {
		srv := gcaltest.NewServer(t, 0)
		srv.AddCalendar(calendar.CalendarListEntry{Id: calID, AccessRole: "owner"})
		srv.Fail(http.MethodPost, "/calendar/v3/calendars/feed/events/import", http.StatusForbidden)

		err := newTestClient(t, srv).Import(t.Context(), Target{CalendarID: calID, TimeZone: "", MappingID: "m1"}, ev)
		require.ErrorContains(t, err, "import event a@test: ")
		var gerr *googleapi.Error
		require.ErrorAs(t, err, &gerr)
		assert.Equal(t, http.StatusForbidden, gerr.Code)
	})

	t.Run("unknown calendar time zone", func(t *testing.T) {
		srv := gcaltest.NewServer(t, 0)
		err := newTestClient(t, srv).Import(t.Context(), Target{CalendarID: calID, TimeZone: "Nowhere/City", MappingID: "m1"}, ev)
		require.ErrorContains(t, err, `load calendar time zone "Nowhere/City"`)
		assert.Empty(t, srv.Calls())
	})

	t.Run("fake rejects a recurring event without start time zone", func(t *testing.T) {
		srv := gcaltest.NewServer(t, 0)
		srv.AddCalendar(calendar.CalendarListEntry{Id: calID, AccessRole: "owner"})
		c := newTestClient(t, srv)

		_, err := c.svc.Events.Import(calID, &calendar.Event{
			ICalUID:    "r@test",
			Start:      &calendar.EventDateTime{DateTime: "2026-12-07T10:00:00Z"},
			End:        &calendar.EventDateTime{DateTime: "2026-12-07T11:00:00Z"},
			Recurrence: []string{"RRULE:FREQ=DAILY"},
		}).Context(t.Context()).Do()
		var gerr *googleapi.Error
		require.ErrorAs(t, err, &gerr)
		assert.Equal(t, http.StatusBadRequest, gerr.Code)
		assert.Empty(t, srv.Events(calID))
	})
}

func TestClient_ByUID(t *testing.T) {
	const calID = "feed"
	srv := gcaltest.NewServer(t, 0)
	srv.AddCalendar(calendar.CalendarListEntry{Id: calID, AccessRole: "owner"})
	c := newTestClient(t, srv)

	handID := srv.AddEvent(calID, calendar.Event{ICalUID: "hand@test", Summary: "by hand"})
	srv.AddEvent(calID, calendar.Event{ICalUID: "other@test"})
	srv.AddEvent(calID, calendar.Event{ICalUID: "tagged@test", ExtendedProperties: &calendar.EventExtendedProperties{
		Private: map[string]string{"calsync-mapping": "m1"},
	}})

	t.Run("finds untagged event", func(t *testing.T) {
		events, err := c.ByUID(t.Context(), calID, "hand@test")
		require.NoError(t, err)
		assert.Equal(t, []Event{{ID: handID, ICalUID: "hand@test"}}, events)
	})

	t.Run("reports the mapping of a tagged event", func(t *testing.T) {
		events, err := c.ByUID(t.Context(), calID, "tagged@test")
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.Equal(t, "m1", events[0].Mapping)
	})

	t.Run("absent uid", func(t *testing.T) {
		events, err := c.ByUID(t.Context(), calID, "missing@test")
		require.NoError(t, err)
		assert.Empty(t, events)
	})

	t.Run("api error is wrapped", func(t *testing.T) {
		_, err := c.ByUID(t.Context(), "missing", "hand@test")
		require.ErrorContains(t, err, "list events with uid hand@test: ")
	})
}

func TestClient_Tagged(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	const calID = "feed"

	srv := gcaltest.NewServer(t, 2)
	srv.AddCalendar(calendar.CalendarListEntry{Id: calID, AccessRole: "owner"})
	c := newTestClient(t, srv)

	srv.AddEvent(calID, calendar.Event{ICalUID: "hand@test"})
	srv.AddEvent(calID, calendar.Event{ICalUID: "foreign@test", ExtendedProperties: &calendar.EventExtendedProperties{
		Private: map[string]string{"other": "m1"},
	}})
	day := func(uid, date string) ics.Event {
		return ics.Event{UID: uid, Start: ics.Time{Date: date}, End: ics.Time{Date: date}}
	}
	require.NoError(t, c.Import(t.Context(), Target{CalendarID: calID, TimeZone: "", MappingID: "m2"}, day("m2@test", "2026-12-10")))
	for _, uid := range []string{"a@test", "b@test"} {
		require.NoError(t, c.Import(t.Context(), Target{CalendarID: calID, TimeZone: "", MappingID: "m1"}, day(uid, "2026-12-10")))
	}
	require.NoError(t, c.Import(t.Context(), Target{CalendarID: calID, TimeZone: "", MappingID: "m1"}, ics.Event{
		UID: "rec@test", RRules: []string{"RRULE:FREQ=DAILY"},
		Start: ics.Time{Time: time.Date(2026, 12, 7, 10, 0, 0, 0, berlin), TZID: "Europe/Berlin"},
		End:   ics.Time{Time: time.Date(2026, 12, 7, 11, 0, 0, 0, berlin), TZID: "Europe/Berlin"},
	}))
	require.NoError(t, c.Import(t.Context(), Target{CalendarID: calID, TimeZone: "", MappingID: "m1"}, ics.Event{
		UID:          "rec@test",
		Start:        ics.Time{Time: time.Date(2026, 12, 8, 12, 0, 0, 0, berlin), TZID: "Europe/Berlin"},
		End:          ics.Time{Time: time.Date(2026, 12, 8, 13, 0, 0, 0, berlin), TZID: "Europe/Berlin"},
		RecurrenceID: &ics.Time{Time: time.Date(2026, 12, 8, 10, 0, 0, 0, berlin), TZID: "Europe/Berlin"},
	}))
	require.NoError(t, c.Import(t.Context(), Target{CalendarID: calID, TimeZone: "", MappingID: "m1"}, ics.Event{
		UID: "day@test", Start: ics.Time{Date: "2026-12-26"}, End: ics.Time{Date: "2026-12-27"},
		RecurrenceID: &ics.Time{Date: "2026-12-25"},
	}))

	events, err := c.Tagged(t.Context(), calID, "m1")
	require.NoError(t, err)
	m1 := Target{MappingID: "m1"}
	for i := range events {
		assert.NotEmpty(t, events[i].ID)
		events[i].ID = ""
	}
	require.Len(t, events, 5)
	assert.NotEmpty(t, events[3].RecurringEventID)
	events[3].RecurringEventID = ""
	assert.Equal(t, []Event{
		{ICalUID: m1.ICalUID("a@test"), Mapping: "m1"},
		{ICalUID: m1.ICalUID("b@test"), Mapping: "m1"},
		{ICalUID: m1.ICalUID("rec@test"), Mapping: "m1"},
		{ICalUID: m1.ICalUID("rec@test"), OriginalStart: "2026-12-08T09:00:00Z", Mapping: "m1"},
		{ICalUID: m1.ICalUID("day@test"), OriginalStart: "2026-12-25", Mapping: "m1"},
	}, events)

	t.Run("api error is wrapped", func(t *testing.T) {
		_, err := c.Tagged(t.Context(), "missing", "m1")
		require.ErrorContains(t, err, "list events of mapping m1: ")
	})
}

func TestClient_DeleteCalendar(t *testing.T) {
	srv := gcaltest.NewServer(t, 0)
	srv.AddCalendar(calendar.CalendarListEntry{Id: "keep", AccessRole: "owner"})
	srv.AddCalendar(calendar.CalendarListEntry{Id: "gone", AccessRole: "owner"})
	c := newTestClient(t, srv)

	t.Run("removes the calendar", func(t *testing.T) {
		require.NoError(t, c.DeleteCalendar(t.Context(), "gone"))
		assert.Nil(t, srv.Calendar("gone"))
		assert.NotNil(t, srv.Calendar("keep"))
	})

	t.Run("api error is wrapped", func(t *testing.T) {
		err := c.DeleteCalendar(t.Context(), "never-existed")
		require.ErrorContains(t, err, "delete calendar never-existed: ")
		var gerr *googleapi.Error
		require.ErrorAs(t, err, &gerr)
		assert.Equal(t, http.StatusNotFound, gerr.Code)
	})
}

func TestClient_Delete(t *testing.T) {
	const calID = "feed"
	srv := gcaltest.NewServer(t, 0)
	srv.AddCalendar(calendar.CalendarListEntry{Id: calID, AccessRole: "owner"})
	c := newTestClient(t, srv)

	keep := srv.AddEvent(calID, calendar.Event{ICalUID: "keep@test"})
	gone := srv.AddEvent(calID, calendar.Event{ICalUID: "gone@test"})

	t.Run("removes the event", func(t *testing.T) {
		require.NoError(t, c.Delete(t.Context(), calID, gone))
		events := srv.Events(calID)
		require.Len(t, events, 1)
		assert.Equal(t, keep, events[0].Id)
	})

	t.Run("missing event is ok", func(t *testing.T) {
		require.NoError(t, c.Delete(t.Context(), calID, "never-existed"))
		assert.Equal(t, "DELETE /calendar/v3/calendars/feed/events/never-existed", srv.Calls()[len(srv.Calls())-1])
	})

	t.Run("410 gone is ok", func(t *testing.T) {
		srv.Fail(http.MethodDelete, "/calendar/v3/calendars/feed/events/x410", http.StatusGone)
		require.NoError(t, c.Delete(t.Context(), calID, "x410"))
	})

	t.Run("other api error is wrapped", func(t *testing.T) {
		srv.Fail(http.MethodDelete, "/calendar/v3/calendars/feed/events/x500", http.StatusInternalServerError)
		err := c.Delete(t.Context(), calID, "x500")
		require.ErrorContains(t, err, "delete event x500: ")
		var gerr *googleapi.Error
		require.ErrorAs(t, err, &gerr)
		assert.Equal(t, http.StatusInternalServerError, gerr.Code)
	})
}

func TestClient_DeleteEvents(t *testing.T) {
	const calID = "feed"
	srv := gcaltest.NewServer(t, 0)
	srv.AddCalendar(calendar.CalendarListEntry{Id: calID, AccessRole: "owner"})
	c := newTestClient(t, srv)

	master := srv.AddEvent(calID, calendar.Event{ICalUID: "rec@test"})
	srv.AddEvent(calID, calendar.Event{ICalUID: "rec@test", RecurringEventId: master})
	lone := srv.AddEvent(calID, calendar.Event{ICalUID: "lone@test", RecurringEventId: "other-master"})
	keep := srv.AddEvent(calID, calendar.Event{ICalUID: "keep@test"})

	all, err := c.ByUID(t.Context(), calID, "rec@test")
	require.NoError(t, err)
	loneEv, err := c.ByUID(t.Context(), calID, "lone@test")
	require.NoError(t, err)

	before := len(srv.Calls())
	require.NoError(t, c.DeleteEvents(t.Context(), calID, append(all, loneEv...)))

	events := srv.Events(calID)
	require.Len(t, events, 1)
	assert.Equal(t, keep, events[0].Id)
	assert.Equal(t, []string{
		"DELETE /calendar/v3/calendars/feed/events/" + master,
		"DELETE /calendar/v3/calendars/feed/events/" + lone,
	}, srv.Calls()[before:], "an exception goes with its master, one without it is deleted alone")

	t.Run("error names the uid", func(t *testing.T) {
		id := srv.AddEvent(calID, calendar.Event{ICalUID: "bad@test"})
		srv.Fail(http.MethodDelete, "/calendar/v3/calendars/feed/events/"+id, http.StatusInternalServerError)
		err := c.DeleteEvents(t.Context(), calID, []Event{{ID: id, ICalUID: "bad@test"}})
		require.ErrorContains(t, err, "delete bad@test: delete event "+id+": ")
	})
}

func TestClient_RateLimitRetry(t *testing.T) {
	const path = "/calendar/v3/calendars/feed"
	newSrv := func(t *testing.T) (*gcaltest.Server, *Client) {
		t.Helper()
		srv := gcaltest.NewServer(t, 0)
		srv.AddCalendar(calendar.CalendarListEntry{Id: "feed", AccessRole: "owner", TimeZone: "UTC"})
		return srv, newTestClient(t, srv)
	}
	calls := func(srv *gcaltest.Server) int {
		n := 0
		for _, c := range srv.Calls() {
			if c == http.MethodGet+" "+path {
				n++
			}
		}
		return n
	}

	tests := []struct {
		name    string
		failure gcaltest.Failure
		calls   int
		wantErr bool
	}{
		{name: "429 retried", failure: gcaltest.Failure{Status: http.StatusTooManyRequests, Times: 1}, calls: 2},
		{name: "403 rate limit retried",
			failure: gcaltest.Failure{Status: http.StatusForbidden, Reason: "rateLimitExceeded", Times: 2}, calls: 3},
		{name: "403 user rate limit retried",
			failure: gcaltest.Failure{Status: http.StatusForbidden, Reason: "userRateLimitExceeded", Times: 1}, calls: 2},
		{name: "retries past three attempts",
			failure: gcaltest.Failure{Status: http.StatusTooManyRequests, Times: 3}, calls: 4},
		{name: "403 without rate limit reason not retried",
			failure: gcaltest.Failure{Status: http.StatusForbidden, Reason: "forbidden"}, calls: 1, wantErr: true},
		{name: "500 not retried", failure: gcaltest.Failure{Status: http.StatusInternalServerError}, calls: 1, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			srv, c := newSrv(t)
			srv.Inject(http.MethodGet, path, tt.failure)

			tz, err := c.TimeZone(t.Context(), "feed")
			assert.Equal(t, tt.calls, calls(srv))
			if tt.wantErr {
				var gerr *googleapi.Error
				require.ErrorAs(t, err, &gerr)
				assert.Equal(t, tt.failure.Status, gerr.Code)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, "UTC", tz)
		})
	}

	t.Run("stops before a wait past the deadline", func(t *testing.T) {
		t.Parallel()
		srv, c := newSrv(t)
		srv.Inject(http.MethodGet, path, gcaltest.Failure{Status: http.StatusTooManyRequests})
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
		defer cancel()

		_, err := c.TimeZone(ctx, "feed")
		var gerr *googleapi.Error
		require.ErrorAs(t, err, &gerr, "the last API error is returned")
		assert.Equal(t, http.StatusTooManyRequests, gerr.Code)
		assert.Equal(t, 2, calls(srv), "one wait of 1s fits, the next of 2s does not")
		assert.Less(t, time.Since(start), 1200*time.Millisecond, "returned after the 1s wait, well before the deadline")
	})

	t.Run("stops waiting on cancel", func(t *testing.T) {
		t.Parallel()
		srv, c := newSrv(t)
		srv.Inject(http.MethodGet, path, gcaltest.Failure{Status: http.StatusTooManyRequests})
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		time.AfterFunc(100*time.Millisecond, cancel)

		start := time.Now()
		_, err := c.TimeZone(ctx, "feed")
		var gerr *googleapi.Error
		require.ErrorAs(t, err, &gerr, "the last API error is returned")
		assert.Equal(t, http.StatusTooManyRequests, gerr.Code)
		assert.Equal(t, 1, calls(srv))
		assert.Less(t, time.Since(start), retryBase, "backoff cut short")
	})

	t.Run("event import retried", func(t *testing.T) {
		t.Parallel()
		srv, c := newSrv(t)
		srv.Inject(http.MethodPost, path+"/events/import", gcaltest.Failure{Status: http.StatusTooManyRequests, Times: 1})

		ev := ics.Event{UID: "a@test", Start: ics.Time{Date: "2026-12-16"}, End: ics.Time{Date: "2026-12-17"}}
		require.NoError(t, c.Import(t.Context(), Target{CalendarID: "feed", TimeZone: "UTC", MappingID: "m1"}, ev))
		assert.Len(t, srv.Events("feed"), 1)
	})
}

func TestClient_Throttle(t *testing.T) {
	newSrv := func(t *testing.T, lim *rate.Limiter) (*gcaltest.Server, *Client) {
		t.Helper()
		srv := gcaltest.NewServer(t, 0)
		srv.AddCalendar(calendar.CalendarListEntry{Id: "feed", AccessRole: "owner", TimeZone: "UTC"})
		c, err := NewClient(t.Context(), srv.Client(), lim, srv.Options()...)
		require.NoError(t, err)
		return srv, c
	}
	// spent is a limiter whose only token is taken, so the next wait lasts a minute
	spent := func(t *testing.T) *rate.Limiter {
		t.Helper()
		lim := rate.NewLimiter(rate.Every(time.Minute), 1)
		require.True(t, lim.Allow())
		return lim
	}

	t.Run("paces requests", func(t *testing.T) {
		t.Parallel()
		srv, c := newSrv(t, rate.NewLimiter(rate.Every(50*time.Millisecond), 1))
		start := time.Now()
		for range 4 {
			_, err := c.TimeZone(t.Context(), "feed")
			require.NoError(t, err)
		}
		assert.GreaterOrEqual(t, time.Since(start), 150*time.Millisecond)
		assert.Len(t, srv.Calls(), 4)
	})

	t.Run("cancel while waiting", func(t *testing.T) {
		t.Parallel()
		srv, c := newSrv(t, spent(t))
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(50*time.Millisecond, cancel)

		_, err := c.TimeZone(ctx, "feed")
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, srv.Calls())
	})

	t.Run("deadline before next token", func(t *testing.T) {
		t.Parallel()
		srv, c := newSrv(t, spent(t))
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()

		start := time.Now()
		_, err := c.TimeZone(ctx, "feed")
		require.ErrorContains(t, err, "wait rate limiter")
		require.ErrorContains(t, err, "would exceed context deadline")
		assert.Less(t, time.Since(start), 500*time.Millisecond, "returns at once")
		assert.Empty(t, srv.Calls())
	})

	t.Run("caller's transport unchanged", func(t *testing.T) {
		t.Parallel()
		srv := gcaltest.NewServer(t, 0)
		hc := srv.Client()
		tr := hc.Transport
		_, err := NewClient(t.Context(), hc, rate.NewLimiter(rate.Inf, 1), srv.Options()...)
		require.NoError(t, err)
		assert.Equal(t, tr, hc.Transport)
	})

	t.Run("client without transport", func(t *testing.T) {
		t.Parallel()
		srv := gcaltest.NewServer(t, 0)
		srv.AddCalendar(calendar.CalendarListEntry{Id: "feed", AccessRole: "owner", TimeZone: "UTC"})
		c, err := NewClient(t.Context(), &http.Client{}, rate.NewLimiter(rate.Inf, 1), srv.Options()...)
		require.NoError(t, err)

		tz, err := c.TimeZone(t.Context(), "feed")
		require.NoError(t, err, "the default transport reaches the server")
		assert.Equal(t, "UTC", tz)
		assert.Len(t, srv.Calls(), 1)
	})

	t.Run("body closed when the wait fails", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		body := &closeRecorder{Reader: strings.NewReader("{}")}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://calendar.invalid", body)
		require.NoError(t, err)

		resp, err := throttle{base: http.DefaultTransport, lim: spent(t)}.RoundTrip(req)
		require.ErrorContains(t, err, "wait rate limiter")
		assert.Nil(t, resp)
		assert.True(t, body.closed)
	})
}

// closeRecorder is a request body that records whether it was closed.
type closeRecorder struct {
	io.Reader
	closed bool
}

func (r *closeRecorder) Close() error {
	r.closed = true
	return nil
}

func TestRetryStop(t *testing.T) {
	start := time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC)
	withDeadline := func(dl time.Time) context.Context {
		ctx, cancel := context.WithDeadline(t.Context(), dl)
		t.Cleanup(cancel)
		return ctx
	}
	tests := []struct {
		name string
		ctx  context.Context
		want time.Time
	}{
		{name: "no deadline", ctx: t.Context(), want: start.Add(2 * time.Minute)},
		{name: "deadline before the window", ctx: withDeadline(start.Add(time.Minute)), want: start.Add(time.Minute)},
		{name: "deadline after the window", ctx: withDeadline(start.Add(time.Hour)), want: start.Add(2 * time.Minute)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, retryStop(tt.ctx, start))
		})
	}
}

func TestNextRetryDelay(t *testing.T) {
	tests := []struct {
		name     string
		in, want time.Duration
	}{
		{name: "doubles", in: time.Second, want: 2 * time.Second},
		{name: "doubles below the cap", in: 8 * time.Second, want: 16 * time.Second},
		{name: "reaches the cap", in: 16 * time.Second, want: 32 * time.Second},
		{name: "stays at the cap", in: 32 * time.Second, want: 32 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, nextRetryDelay(tt.in))
		})
	}
}

func TestFake_RejectsExpandedListing(t *testing.T) {
	srv := gcaltest.NewServer(t, 0)
	srv.AddCalendar(calendar.CalendarListEntry{Id: "feed", AccessRole: "owner"})
	c := newTestClient(t, srv)
	for _, call := range []*calendar.EventsListCall{
		c.svc.Events.List("feed").SingleEvents(true),
		c.svc.Events.List("feed").ShowDeleted(true),
	} {
		_, err := call.Do()
		var gerr *googleapi.Error
		require.ErrorAs(t, err, &gerr)
		assert.Equal(t, http.StatusBadRequest, gerr.Code)
	}
	_, err := c.Tagged(t.Context(), "feed", "m1")
	require.NoError(t, err, "calsync lists with singleEvents=false and showDeleted=false")
}

func TestClient_ImportShortIDs(t *testing.T) {
	srv := gcaltest.NewServer(t, 0)
	srv.AddCalendar(calendar.CalendarListEntry{Id: "feed", AccessRole: "owner"})
	c := newTestClient(t, srv)
	tgt := Target{CalendarID: "feed", TimeZone: "UTC", MappingID: "m1"}
	require.Len(t, exchangeUID, 112)

	for _, ev := range []ics.Event{
		{
			UID: exchangeUID, Status: "CONFIRMED",
			Start:  ics.Time{Time: time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC), TZID: "UTC"},
			End:    ics.Time{Time: time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC), TZID: "UTC"},
			RRules: []string{"RRULE:FREQ=WEEKLY;COUNT=4"},
		},
		{
			UID: exchangeUID, Status: "CONFIRMED",
			Start:        ics.Time{Time: time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC), TZID: "UTC"},
			End:          ics.Time{Time: time.Date(2026, 12, 14, 13, 0, 0, 0, time.UTC), TZID: "UTC"},
			RecurrenceID: &ics.Time{Time: time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC), TZID: "UTC"},
		},
		{
			UID: exchangeUID, Status: "CONFIRMED",
			Start:        ics.Time{Date: "2026-12-26"},
			End:          ics.Time{Date: "2026-12-27"},
			RecurrenceID: &ics.Time{Date: "2026-12-25"},
		},
	} {
		require.NoError(t, c.Import(t.Context(), tgt, ev))
	}

	// "_" + base32hex of the hashed iCalUID, as Google derives it
	const id = "_epi76obicdj34rr1d5p34r39eln6eebh"
	events := srv.Events("feed")
	require.Len(t, events, 3)
	assert.Equal(t, id, events[0].Id)
	assert.Equal(t, id+"_20261214T100000Z", events[1].Id)
	assert.Equal(t, id+"_20261225", events[2].Id)
	assert.Equal(t, id, events[1].RecurringEventId)
	assert.Equal(t, []int{33, 50, 42}, lo.Map(events, func(e calendar.Event, _ int) int { return len(e.Id) }))
	for _, e := range events {
		assert.Equal(t, tgt.ICalUID(exchangeUID), e.ICalUID)
	}
}

// TestFake_EventIDs guards the Google event ID model in gcaltest, which
// docs/design.md lists; change both together.
func TestFake_EventIDs(t *testing.T) {
	srv := gcaltest.NewServer(t, 0)
	srv.AddCalendar(calendar.CalendarListEntry{Id: "feed", AccessRole: "owner"})
	c := newTestClient(t, srv)
	tgt := Target{CalendarID: "feed", TimeZone: "UTC", MappingID: "m1"}

	t.Run("added events keep unique evtN ids", func(t *testing.T) {
		a := srv.AddEvent("feed", calendar.Event{ICalUID: "x"})
		b := srv.AddEvent("feed", calendar.Event{ICalUID: "x"})
		assert.Regexp(t, `^evt\d+$`, a)
		assert.Regexp(t, `^evt\d+$`, b)
		assert.NotEqual(t, a, b)
	})

	t.Run("upsert keeps the existing id", func(t *testing.T) {
		added := srv.AddEvent("feed", calendar.Event{ICalUID: tgt.ICalUID("kept@test")})
		require.NoError(t, c.Import(t.Context(), tgt, ics.Event{
			UID: "kept@test", Status: "CONFIRMED", Summary: "New",
			Start: ics.Time{Time: time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC), TZID: "UTC"},
			End:   ics.Time{Time: time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC), TZID: "UTC"},
		}))
		got := lo.Filter(srv.Events("feed"), func(e calendar.Event, _ int) bool { return e.ICalUID == tgt.ICalUID("kept@test") })
		require.Len(t, got, 1)
		assert.Equal(t, added, got[0].Id)
		assert.Equal(t, "New", got[0].Summary)
	})
}
