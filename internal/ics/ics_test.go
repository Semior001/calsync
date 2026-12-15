package ics

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParse(t *testing.T) {
	loc := func(name string) *time.Location {
		l, err := time.LoadLocation(name)
		require.NoError(t, err)
		return l
	}
	berlin, ny, tokyo, la := loc("Europe/Berlin"), loc("America/New_York"), loc("Asia/Tokyo"), loc("America/Los_Angeles")

	utc := func(s string) Time {
		tm, err := time.Parse("2006-01-02 15:04", s)
		require.NoError(t, err)
		return Time{Time: tm, TZID: "UTC"}
	}
	zoned := func(l *time.Location, s string) Time {
		tm, err := time.ParseInLocation("2006-01-02 15:04", s, l)
		require.NoError(t, err)
		return Time{Time: tm, TZID: l.String()}
	}
	floating := func(s string) Time {
		tm, err := time.Parse("2006-01-02 15:04", s)
		require.NoError(t, err)
		return Time{Time: tm, Floating: true}
	}
	date := func(s string) Time { return Time{Date: s} }
	ptr := func(tm Time) *Time { return &tm }

	tests := []struct {
		file string
		want []Event
	}{
		{file: "simple.ics", want: []Event{
			{
				UID: "simple-1@test", Summary: "Standup, daily", Description: "line one\nline two", Location: "Room 1",
				Start: utc("2026-12-16 09:00"), End: utc("2026-12-16 10:00"), Status: "CONFIRMED", Sequence: 3,
			},
			{
				UID: "simple-2@test", Summary: "Review",
				Start: utc("2026-12-17 09:00"), End: utc("2026-12-17 10:30"), Status: "CONFIRMED",
			},
			{
				UID: "simple-3@test", Summary: "Reminder",
				Start: utc("2026-12-18 09:00"), End: utc("2026-12-18 09:00"), Status: "CONFIRMED",
			},
		}},
		{file: "recurring.ics", want: []Event{{
			UID: "rec-1@test", Summary: "Weekly", Status: "CONFIRMED",
			Start: zoned(berlin, "2026-12-07 10:00"), End: zoned(berlin, "2026-12-07 11:00"),
			RRules: []string{
				"RRULE:FREQ=WEEKLY;BYDAY=MO;COUNT=10",
				"RDATE;TZID=Europe/Berlin:20261209T100000,20261211T100000",
			},
			ExDates: []Time{
				zoned(berlin, "2026-12-14 10:00"), zoned(berlin, "2026-12-21 10:00"), zoned(berlin, "2026-12-28 10:00"),
			},
		}}},
		{file: "recurring_utc.ics", want: []Event{{
			UID: "rec-utc@test", Summary: "Daily UTC", Status: "CONFIRMED",
			Start: utc("2026-12-07 08:00"), End: utc("2026-12-07 08:30"),
			RRules:  []string{"RRULE:FREQ=DAILY;UNTIL=20261231T080000Z", "RDATE:20270105T080000Z"},
			ExDates: []Time{utc("2026-12-10 08:00")},
		}}},
		{file: "override.ics", want: []Event{
			{
				UID: "series@test", Summary: "Series", Status: "CONFIRMED",
				Start: zoned(berlin, "2026-12-07 10:00"), End: zoned(berlin, "2026-12-07 11:00"),
				RRules: []string{"RRULE:FREQ=WEEKLY;COUNT=4"},
			},
			{
				UID: "series@test", Summary: "Series (moved)", Status: "CONFIRMED", Sequence: 1,
				Start: zoned(berlin, "2026-12-14 12:00"), End: zoned(berlin, "2026-12-14 13:00"),
				RecurrenceID: ptr(zoned(berlin, "2026-12-14 10:00")),
			},
		}},
		{file: "cancelled.ics", want: []Event{
			{
				UID: "gone@test", Summary: "Gone", Status: "CANCELLED",
				Start: utc("2026-12-16 09:00"), End: utc("2026-12-16 10:00"),
			},
			{
				UID: "series@test", Summary: "Daily", Status: "CONFIRMED",
				Start: date("2026-12-07"), End: date("2026-12-08"),
				RRules: []string{"RRULE:FREQ=DAILY;COUNT=5"},
			},
			{
				UID: "series@test", Summary: "Daily", Status: "CANCELLED",
				Start: date("2026-12-09"), End: date("2026-12-10"),
				RecurrenceID: ptr(date("2026-12-09")),
			},
		}},
		{file: "allday.ics", want: []Event{
			{
				UID: "allday@test", Summary: "Holidays", Status: "CONFIRMED",
				Start: date("2026-12-24"), End: date("2026-12-27"),
			},
			{
				UID: "allday-dur@test", Summary: "Week off", Status: "CONFIRMED",
				Start: date("2026-12-30"), End: date("2027-01-06"),
				RRules:  []string{"RRULE:FREQ=YEARLY"},
				ExDates: []Time{date("2027-12-30")},
			},
		}},
		{file: "allday_no_end.ics", want: []Event{{
			UID: "noend@test", Summary: "New Year's Eve", Status: "CONFIRMED",
			Start: date("2026-12-31"), End: date("2027-01-01"),
		}}},
		{file: "floating.ics", want: []Event{{
			UID: "float@test", Summary: "Wake up", Status: "CONFIRMED",
			Start: floating("2026-12-16 08:00"), End: floating("2026-12-16 09:00"),
			RRules:  []string{"RRULE:FREQ=DAILY;COUNT=3"},
			ExDates: []Time{floating("2026-12-17 08:00")},
		}}},
		{file: "floating_xwr.ics", want: []Event{
			{
				UID: "float-xwr@test", Summary: "Breakfast", Status: "CONFIRMED",
				Start: zoned(tokyo, "2026-12-16 08:00"), End: zoned(tokyo, "2026-12-16 09:00"),
				ExDates: []Time{zoned(tokyo, "2026-12-17 08:00")},
			},
			{
				UID: "float-xwr-utc@test", Summary: "Call", Status: "CONFIRMED",
				Start: utc("2026-12-16 12:00"), End: utc("2026-12-16 13:00"),
			},
		}},
		{file: "tentative_transparent.ics", want: []Event{
			{
				UID: "maybe@test", Summary: "Maybe", Status: "TENTATIVE", Transparent: true,
				Start: utc("2026-12-16 09:00"), End: utc("2026-12-16 10:00"),
			},
			{
				UID: "busy@test", Summary: "Busy", Status: "CONFIRMED",
				Start: utc("2026-12-16 11:00"), End: utc("2026-12-16 12:00"),
			},
		}},
		{file: "timezones.ics", want: []Event{
			{
				UID: "ny@test", Summary: "New York", Status: "CONFIRMED",
				Start: zoned(ny, "2026-12-16 09:00"), End: zoned(ny, "2026-12-16 10:00"),
			},
			{
				// standard offset +0100 from the VTIMEZONE
				UID: "custom@test", Summary: "Custom", Status: "CONFIRMED",
				Start: utc("2026-12-16 08:00"), End: utc("2026-12-16 09:00"),
				RRules:  []string{"RRULE:FREQ=WEEKLY;COUNT=2", "RDATE:20261218T080000Z"},
				ExDates: []Time{utc("2026-12-23 08:00")},
			},
			{
				// no VTIMEZONE: wall clock taken as UTC
				UID: "unknown@test", Summary: "Unknown", Status: "CONFIRMED",
				Start: utc("2026-12-16 09:00"), End: utc("2026-12-16 10:00"),
			},
		}},
		{file: "rdate.ics", want: []Event{
			{
				UID: "rdate-date@test", Summary: "All day", Status: "CONFIRMED",
				Start: date("2026-12-07"), End: date("2026-12-08"),
				RRules: []string{"RRULE:FREQ=WEEKLY;COUNT=2", "RDATE;VALUE=DATE:20261209,20261211"},
			},
			{
				UID: "rdate-floating@test", Summary: "Floating", Status: "CONFIRMED",
				Start: floating("2026-12-07 10:00"), End: floating("2026-12-07 11:00"),
				RRules: []string{"RDATE:20261209T100000"},
			},
			{
				UID: "rdate-utc@test", Summary: "UTC", Status: "CONFIRMED",
				Start: utc("2026-12-07 10:00"), End: utc("2026-12-07 11:00"),
				RRules: []string{"RDATE:20261209T100000Z,20261211T100000Z"},
			},
			{
				UID: "rdate-period@test", Summary: "Period", Status: "CONFIRMED",
				Start: utc("2026-12-07 10:00"), End: utc("2026-12-07 11:00"),
				RRules: []string{"RDATE;VALUE=PERIOD:20261209T100000Z/PT1H"},
			},
		}},
		{file: "zones_edge.ics", want: []Event{
			{
				// a VTIMEZONE with only DAYLIGHT gives its offset +0300
				UID: "daylight-only@test", Summary: "Summer", Status: "CONFIRMED",
				Start: utc("2026-12-16 06:00"), End: utc("2026-12-16 07:00"),
			},
			{
				// X-WR-TIMEZONE that does not resolve is ignored
				UID: "bad-xwr@test", Summary: "Still floating", Status: "CONFIRMED",
				Start: floating("2026-12-16 08:00"), End: floating("2026-12-16 09:00"),
			},
		}},
		{file: "windows_tz.ics", want: []Event{
			{
				UID: "outlook@test", Summary: "Outlook sync", Status: "CONFIRMED",
				Start: zoned(berlin, "2026-12-16 09:00"), End: zoned(berlin, "2026-12-16 09:30"),
				RRules:  []string{"RRULE:FREQ=WEEKLY;BYDAY=WE"},
				ExDates: []Time{zoned(berlin, "2026-12-23 09:00")},
			},
			{
				UID: "outlook-pst@test", Summary: "West coast", Status: "CONFIRMED",
				Start: zoned(la, "2026-12-16 09:00"), End: zoned(la, "2026-12-16 10:00"),
			},
		}},
	}

	for _, tt := range tests {
		t.Run(tt.file, func(t *testing.T) {
			f, err := os.Open(filepath.Join("testdata", tt.file))
			require.NoError(t, err)
			defer f.Close()

			got, err := Parse(f)
			require.NoError(t, err)
			require.Len(t, got, len(tt.want))
			for i := range tt.want {
				assertEvent(t, tt.want[i], got[i])
			}
		})
	}
}

// assertEvent compares events with time.Time.Equal semantics, and checks
// that zoned times carry the location their TZID names.
func assertEvent(t *testing.T, want, got Event) {
	t.Helper()

	assertTime := func(field string, want, got Time) {
		t.Helper()
		assert.Equal(t, want.Date, got.Date, "%s date", field)
		assert.Equal(t, want.TZID, got.TZID, "%s tzid", field)
		assert.Equal(t, want.Floating, got.Floating, "%s floating", field)
		assert.True(t, want.Time.Equal(got.Time), "%s: want %s, got %s", field, want.Time, got.Time)
		if got.TZID != "" {
			assert.Equal(t, got.TZID, got.Time.Location().String(), "%s location", field)
		}
	}

	assert.Equal(t, want.UID, got.UID)
	assert.Equal(t, want.Summary, got.Summary)
	assert.Equal(t, want.Description, got.Description)
	assert.Equal(t, want.Location, got.Location)
	assert.Equal(t, want.Status, got.Status)
	assert.Equal(t, want.Transparent, got.Transparent)
	assert.Equal(t, want.Sequence, got.Sequence)
	assert.Equal(t, want.RRules, got.RRules)
	assertTime("start", want.Start, got.Start)
	assertTime("end", want.End, got.End)
	require.Len(t, got.ExDates, len(want.ExDates))
	for i := range want.ExDates {
		assertTime("exdate", want.ExDates[i], got.ExDates[i])
	}
	if want.RecurrenceID == nil {
		assert.Nil(t, got.RecurrenceID)
		return
	}
	require.NotNil(t, got.RecurrenceID)
	assertTime("recurrence-id", *want.RecurrenceID, *got.RecurrenceID)
}

func TestParse_Errors(t *testing.T) {
	cal := func(lines ...string) string {
		all := append([]string{"BEGIN:VCALENDAR", "VERSION:2.0", "PRODID:-//test//EN"}, lines...)
		return strings.Join(append(all, "END:VCALENDAR"), "\r\n") + "\r\n"
	}
	event := func(lines ...string) string {
		all := append([]string{"BEGIN:VEVENT", "UID:e@test", "DTSTAMP:20261201T000000Z"}, lines...)
		return cal(append(all, "END:VEVENT")...)
	}

	tests := []struct {
		name, body, wantErr string
	}{
		{name: "empty", body: "", wantErr: "no END:VCALENDAR"},
		{name: "garbage", body: "<html>not a calendar</html>", wantErr: "no END:VCALENDAR"},
		{
			name:    "truncated",
			body:    strings.TrimSuffix(event("DTSTART:20261216T090000Z"), "END:VEVENT\r\nEND:VCALENDAR\r\n"),
			wantErr: "no END:VCALENDAR",
		},
		{name: "no vcalendar", body: "BEGIN:VEVENT\r\nEND:VCALENDAR\r\n", wantErr: "parse calendar"},
		{name: "missing uid", body: cal("BEGIN:VEVENT", "DTSTART:20261216T090000Z", "END:VEVENT"), wantErr: "missing UID"},
		{name: "missing dtstart", body: event("SUMMARY:x"), wantErr: "missing DTSTART"},
		{name: "bad dtstart", body: event("DTSTART:2026-12-16"), wantErr: "parse DTSTART"},
		{name: "bad utc dtstart", body: event("DTSTART:20261216T9Z"), wantErr: "parse DTSTART"},
		{name: "bad local dtstart", body: event("DTSTART;TZID=UTC:20261216T9"), wantErr: "parse DTSTART"},
		{name: "bad dtend", body: event("DTSTART:20261216T090000Z", "DTEND:soon"), wantErr: "parse DTEND"},
		{name: "bad duration", body: event("DTSTART:20261216T090000Z", "DURATION:1H"), wantErr: "parse DURATION"},
		{name: "bad exdate", body: event("DTSTART:20261216T090000Z", "EXDATE:x"), wantErr: "parse EXDATE"},
		{name: "bad rdate", body: event("DTSTART:20261216T090000Z", "RDATE:x"), wantErr: "parse RDATE"},
		{
			name:    "bad recurrence-id",
			body:    event("DTSTART:20261216T090000Z", "RECURRENCE-ID:x"),
			wantErr: "parse RECURRENCE-ID",
		},
		{
			name:    "bad timezone offset",
			body:    cal("BEGIN:VTIMEZONE", "TZID:X", "BEGIN:STANDARD", "TZOFFSETTO:1", "END:STANDARD", "END:VTIMEZONE"),
			wantErr: "read timezone",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Parse(strings.NewReader(tt.body))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}

	t.Run("event uid in error", func(t *testing.T) {
		_, err := Parse(strings.NewReader(event("DTSTART:bad")))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `"e@test"`)
	})

	t.Run("read error", func(t *testing.T) {
		_, err := Parse(errReader{})
		require.ErrorIs(t, err, errRead)
	})
}

func TestParse_Lenient(t *testing.T) {
	body := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"VERSION:2.0",
		"BEGIN:VEVENT",
		"UID:a@test",
		"DTSTART:20261216T090000Z",
		"SEQUENCE:not-a-number",
		"RDATE;VALUE=PERIOD:20261220T090000Z/PT1H",
		"END:VEVENT",
		"X-STRAY-PROPERTY:between components",
		"BEGIN:VTODO",
		"UID:todo@test",
		"END:VTODO",
		"END:VCALENDAR",
	}, "\r\n")

	got, err := Parse(strings.NewReader(body))
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "a@test", got[0].UID)
	assert.Zero(t, got[0].Sequence)
	assert.Equal(t, []string{"RDATE;VALUE=PERIOD:20261220T090000Z/PT1H"}, got[0].RRules)
}

func TestParse_EndNotAfterStart(t *testing.T) {
	tests := []struct {
		name      string
		lines     []string
		wantStart string
		wantEnd   string
	}{
		{name: "all-day end on start", lines: []string{"DTSTART;VALUE=DATE:20261216", "DTEND;VALUE=DATE:20261216"},
			wantStart: "2026-12-16", wantEnd: "2026-12-17"},
		{name: "all-day end before start", lines: []string{"DTSTART;VALUE=DATE:20261216", "DTEND;VALUE=DATE:20261210"},
			wantStart: "2026-12-16", wantEnd: "2026-12-17"},
		{name: "timed end before start", lines: []string{"DTSTART:20261216T090000Z", "DTEND:20261216T080000Z"},
			wantStart: "2026-12-16 09:00", wantEnd: "2026-12-16 09:00"},
		{name: "negative duration", lines: []string{"DTSTART;TZID=Europe/Berlin:20261216T090000", "DURATION:-PT1H"},
			wantStart: "2026-12-16 09:00", wantEnd: "2026-12-16 09:00"},
		{name: "floating end before start", lines: []string{"DTSTART:20261216T090000", "DTEND:20261216T083000"},
			wantStart: "2026-12-16 09:00", wantEnd: "2026-12-16 09:00"},
		{name: "timed end on start kept", lines: []string{"DTSTART:20261216T090000Z", "DTEND:20261216T090000Z"},
			wantStart: "2026-12-16 09:00", wantEnd: "2026-12-16 09:00"},
		{name: "valid all-day kept", lines: []string{"DTSTART;VALUE=DATE:20261216", "DTEND;VALUE=DATE:20261218"},
			wantStart: "2026-12-16", wantEnd: "2026-12-18"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			lines := append([]string{"BEGIN:VCALENDAR", "BEGIN:VEVENT", "UID:e@test"}, tt.lines...)
			body := strings.Join(append(lines, "END:VEVENT", "END:VCALENDAR"), "\r\n")

			got, err := Parse(strings.NewReader(body))
			require.NoError(t, err)
			require.Len(t, got, 1)
			format := func(v Time) string {
				if v.Date != "" {
					return v.Date
				}
				return v.Time.Format("2006-01-02 15:04")
			}
			assert.Equal(t, tt.wantStart, format(got[0].Start))
			assert.Equal(t, tt.wantEnd, format(got[0].End))
			assert.Equal(t, got[0].Start.TZID, got[0].End.TZID)
		})
	}
}

func TestParse_DSTDuration(t *testing.T) {
	// days in DURATION are nominal: 09:00 stays 09:00 across the DST switch
	body := strings.Join([]string{
		"BEGIN:VCALENDAR",
		"BEGIN:VEVENT",
		"UID:dst@test",
		"DTSTART;TZID=Europe/Berlin:20270327T090000",
		"DURATION:P1DT1H",
		"END:VEVENT",
		"END:VCALENDAR",
	}, "\r\n")

	got, err := Parse(strings.NewReader(body))
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "2027-03-28 10:00", got[0].End.Time.Format("2006-01-02 15:04"))
	// the spring-forward day has 23 hours, plus PT1H
	assert.Equal(t, 24*time.Hour, got[0].End.Time.Sub(got[0].Start.Time))
}

func TestParseDuration(t *testing.T) {
	tests := []struct {
		in      string
		days    int
		d       time.Duration
		wantErr bool
	}{
		{in: "PT1H30M", d: 90 * time.Minute},
		{in: "PT45S", d: 45 * time.Second},
		{in: "P1D", days: 1},
		{in: "P2W", days: 14},
		{in: "P1DT12H", days: 1, d: 12 * time.Hour},
		{in: "+PT1M", d: time.Minute},
		{in: "-PT15M", d: -15 * time.Minute},
		{in: "-P1D", days: -1},
		{in: "P", wantErr: true},
		{in: "1H", wantErr: true},
		{in: "PT", wantErr: true},
		{in: "P1DT", wantErr: true},
		{in: "PH", wantErr: true},
		{in: "P1H", wantErr: true},
		{in: "PT1D", wantErr: true},
		{in: "PT1", wantErr: true},
		{in: "P1X", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			days, d, err := parseDuration(tt.in)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.days, days)
			assert.Equal(t, tt.d, d)
		})
	}
}

func TestParseUTCOffset(t *testing.T) {
	tests := []struct {
		in      string
		want    int
		wantErr bool
	}{
		{in: "+0100", want: 3600},
		{in: "-0500", want: -5 * 3600},
		{in: "+0530", want: 5*3600 + 30*60},
		{in: "-001530", want: -(15*60 + 30)},
		{in: "0100", wantErr: true},
		{in: "+01", wantErr: true},
		{in: "+01x0", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := parseUTCOffset(tt.in)
			if tt.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestLoadZone(t *testing.T) {
	tests := []struct {
		in, want string
		ok       bool
	}{
		{in: "Europe/Berlin", want: "Europe/Berlin", ok: true},
		{in: "UTC", want: "UTC", ok: true},
		{in: "W. Europe Standard Time", want: "Europe/Berlin", ok: true},
		{in: "Eastern Standard Time", want: "America/New_York", ok: true},
		{in: "Tokyo Standard Time", want: "Asia/Tokyo", ok: true},
		{in: "", ok: false},
		{in: "Local", ok: false},
		{in: "Mars Standard Time", ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			loc, ok := loadZone(tt.in)
			require.Equal(t, tt.ok, ok)
			if !ok {
				return
			}
			assert.Equal(t, tt.want, loc.String())
		})
	}
}

// TestLoadZone_WindowsTable checks every Windows name of the table: a typo
// in its IANA name would fall back to UTC without an error.
func TestLoadZone_WindowsTable(t *testing.T) {
	for _, name := range []string{
		"Dateline Standard Time", "UTC-11", "Hawaiian Standard Time", "Alaskan Standard Time",
		"Pacific Standard Time", "US Mountain Standard Time", "Mountain Standard Time",
		"Central America Standard Time", "Central Standard Time", "Canada Central Standard Time",
		"Central Standard Time (Mexico)", "SA Pacific Standard Time", "Eastern Standard Time",
		"US Eastern Standard Time", "Atlantic Standard Time", "SA Western Standard Time",
		"Newfoundland Standard Time", "E. South America Standard Time", "Argentina Standard Time",
		"UTC", "Coordinated Universal Time", "GMT Standard Time", "Greenwich Standard Time",
		"W. Europe Standard Time", "Central Europe Standard Time", "Romance Standard Time",
		"Central European Standard Time", "W. Central Africa Standard Time", "GTB Standard Time",
		"E. Europe Standard Time", "FLE Standard Time", "Israel Standard Time",
		"South Africa Standard Time", "Egypt Standard Time", "Turkey Standard Time",
		"Russian Standard Time", "Arab Standard Time", "Iran Standard Time", "Arabian Standard Time",
		"Pakistan Standard Time", "India Standard Time", "Nepal Standard Time",
		"Central Asia Standard Time", "West Asia Standard Time", "Ekaterinburg Standard Time",
		"SE Asia Standard Time", "China Standard Time", "Singapore Standard Time",
		"Taipei Standard Time", "Tokyo Standard Time", "Korea Standard Time",
		"AUS Central Standard Time", "AUS Eastern Standard Time", "E. Australia Standard Time",
		"Tasmania Standard Time", "New Zealand Standard Time",
	} {
		_, ok := loadZone(name)
		assert.True(t, ok, name)
	}
}

func TestHash(t *testing.T) {
	at := time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)
	base := func() Event {
		return Event{
			UID: "e@test", Summary: "s", Description: "d", Location: "l",
			Start:        Time{Time: at, TZID: "UTC"},
			End:          Time{Time: at.Add(time.Hour), TZID: "UTC"},
			RRules:       []string{"RRULE:FREQ=DAILY"},
			ExDates:      []Time{{Time: at.AddDate(0, 0, 1), TZID: "UTC"}},
			RecurrenceID: &Time{Time: at, TZID: "UTC"},
			Status:       StatusConfirmed,
			Sequence:     1,
		}
	}
	hash := func(t *testing.T, events ...Event) string {
		t.Helper()
		h, err := Hash(events)
		require.NoError(t, err)
		return h
	}

	t.Run("order does not matter", func(t *testing.T) {
		a, b := base(), base()
		b.UID = "other@test"
		assert.Equal(t, hash(t, a, b), hash(t, b, a))
	})

	t.Run("nil and empty hash equal", func(t *testing.T) {
		assert.Equal(t, hash(t), hash(t, []Event{}...))
	})

	t.Run("dtstamp does not matter", func(t *testing.T) {
		body, err := os.ReadFile(filepath.Join("testdata", "simple.ics"))
		require.NoError(t, err)
		restamped := strings.ReplaceAll(string(body), "DTSTAMP:20261201T000000Z", "DTSTAMP:20261215T123456Z")
		require.NotEqual(t, string(body), restamped)

		first, err := Parse(strings.NewReader(string(body)))
		require.NoError(t, err)
		second, err := Parse(strings.NewReader(restamped))
		require.NoError(t, err)
		assert.Equal(t, hash(t, first...), hash(t, second...))
	})

	t.Run("attendees, alarms and event x-props do not matter", func(t *testing.T) {
		feed := func(extra ...string) string {
			head := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:a@test\r\n" +
				"DTSTART:20261216T090000Z\r\nDTEND:20261216T100000Z\r\nSUMMARY:s\r\n"
			return head + strings.Join(extra, "\r\n") + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
		}
		plain, err := Parse(strings.NewReader(feed()))
		require.NoError(t, err)
		extra, err := Parse(strings.NewReader(feed(
			"ATTENDEE;CN=Bob:mailto:bob@test",
			"X-MICROSOFT-CDO-BUSYSTATUS:BUSY",
			"BEGIN:VALARM", "ACTION:DISPLAY", "TRIGGER:-PT15M", "END:VALARM",
		)))
		require.NoError(t, err)
		assert.Equal(t, hash(t, plain...), hash(t, extra...))
	})

	t.Run("imported field changes the hash", func(t *testing.T) {
		tests := []struct {
			name   string
			change func(*Event)
		}{
			{name: "uid", change: func(e *Event) { e.UID = "x" }},
			{name: "summary", change: func(e *Event) { e.Summary = "x" }},
			{name: "description", change: func(e *Event) { e.Description = "x" }},
			{name: "location", change: func(e *Event) { e.Location = "x" }},
			{name: "start", change: func(e *Event) { e.Start.Time = e.Start.Time.Add(time.Minute) }},
			{name: "end", change: func(e *Event) { e.End.Time = e.End.Time.Add(time.Minute) }},
			{name: "date", change: func(e *Event) { e.Start.Date = "2026-12-17" }},
			{name: "rrules", change: func(e *Event) { e.RRules = []string{"RRULE:FREQ=WEEKLY"} }},
			{name: "exdates", change: func(e *Event) { e.ExDates = nil }},
			{name: "recurrence id", change: func(e *Event) { e.RecurrenceID = nil }},
			{name: "status", change: func(e *Event) { e.Status = StatusTentative }},
			{name: "transparent", change: func(e *Event) { e.Transparent = true }},
			{name: "sequence", change: func(e *Event) { e.Sequence = 2 }},
			{name: "tzid with the same instant", change: func(e *Event) { e.Start.TZID = "Etc/UTC" }},
			{name: "floating", change: func(e *Event) { e.Start.Floating = true }},
		}
		want := hash(t, base())
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				ev := base()
				tt.change(&ev)
				assert.NotEqual(t, want, hash(t, ev))
			})
		}
	})

	t.Run("year out of range", func(t *testing.T) {
		body := strings.Join([]string{
			"BEGIN:VCALENDAR",
			"BEGIN:VEVENT",
			"UID:far@test",
			"DTSTART:99991231T230000Z",
			"DURATION:P2D",
			"END:VEVENT",
			"END:VCALENDAR",
		}, "\r\n")
		events, err := Parse(strings.NewReader(body))
		require.NoError(t, err)

		_, err = Hash(events)
		require.ErrorContains(t, err, "encode event far@test: ")
	})
}

var errRead = errors.New("read failed")

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errRead }
