package gcal

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/api/calendar/v3"
	"google.golang.org/api/googleapi"

	"github.com/Semior001/calsync/internal/gcal/gcaltest"
)

func newTestClient(t *testing.T, srv *gcaltest.Server) *Client {
	t.Helper()
	c, err := NewClient(t.Context(), srv.Client(), srv.Options()...)
	require.NoError(t, err)
	return c
}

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
	srv.AddCalendar(calendar.CalendarListEntry{Id: "a@group.calendar.google.com", Summary: "A", AccessRole: "owner", TimeZone: "Europe/Berlin"})
	c := newTestClient(t, srv)

	t.Run("calendar time zone", func(t *testing.T) {
		tz, err := c.TimeZone(t.Context(), "a@group.calendar.google.com")
		require.NoError(t, err)
		assert.Equal(t, "Europe/Berlin", tz)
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

		cal, err := c.CreateCalendar(t.Context(), "Team feed")
		require.NoError(t, err)
		assert.NotEmpty(t, cal.ID)
		assert.Equal(t, "Team feed", cal.Name)
		assert.False(t, cal.Primary)

		cals, err := c.Calendars(t.Context())
		require.NoError(t, err)
		assert.Equal(t, []Calendar{cal}, cals)
	})

	t.Run("api error is wrapped", func(t *testing.T) {
		srv := gcaltest.NewServer(t, 0)
		srv.Fail(http.MethodPost, "/calendar/v3/calendars", http.StatusForbidden)

		_, err := newTestClient(t, srv).CreateCalendar(t.Context(), "x")
		require.ErrorContains(t, err, "insert calendar: ")
		var gerr *googleapi.Error
		require.ErrorAs(t, err, &gerr)
		assert.Equal(t, http.StatusForbidden, gerr.Code)
	})
}
