package ics

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExpand(t *testing.T) {
	loc := func(name string) *time.Location {
		l, err := time.LoadLocation(name)
		require.NoError(t, err)
		return l
	}
	berlin, tokyo := loc("Europe/Berlin"), loc("Asia/Tokyo")
	day := func(l *time.Location, s string) time.Time {
		d, err := time.ParseInLocation(time.DateOnly, s, l)
		require.NoError(t, err)
		return d
	}
	// each instance as "uid start end original", times in RFC 3339 in the
	// expansion location, all-day values as dates
	show := func(in Instance) string {
		orig := in.Original.Date
		switch {
		case orig != "":
		case in.Original.Floating:
			orig = in.Original.Time.Format(LayoutLocal) + " floating"
		default:
			orig = in.Original.Time.Format(time.RFC3339) + " " + in.Original.TZID
		}
		if in.AllDay {
			return in.Event.UID + " " + in.Start.Format(time.DateOnly) + " " + in.End.Format(time.DateOnly) + " " + orig
		}
		return in.Event.UID + " " + in.Start.Format(time.RFC3339) + " " + in.End.Format(time.RFC3339) + " " + orig
	}

	tests := []struct {
		name, file string
		loc        *time.Location
		from, to   string
		want       []string
	}{
		{
			name: "weekly series keeps its wall clock across DST", file: "expand-weekly.ics", loc: berlin,
			from: "2026-10-19", to: "2026-11-02",
			want: []string{
				"weekly@test 2026-10-21T10:00:00+02:00 2026-10-21T11:00:00+02:00 2026-10-21T10:00:00+02:00 Europe/Berlin",
				"weekly@test 2026-10-28T10:00:00+01:00 2026-10-28T11:00:00+01:00 2026-10-28T10:00:00+01:00 Europe/Berlin",
			},
		},
		{
			name: "infinite series far from its start", file: "expand-weekly.ics", loc: berlin,
			from: "2030-01-07", to: "2030-01-14",
			want: []string{
				"weekly@test 2030-01-09T10:00:00+01:00 2030-01-09T11:00:00+01:00 2030-01-09T10:00:00+01:00 Europe/Berlin",
			},
		},
		{
			name: "window before the series", file: "expand-weekly.ics", loc: berlin,
			from: "2026-10-12", to: "2026-10-19",
		},
		{
			name: "EXDATE removes an instant and a date at the series' time of day", file: "expand-exdate.ics", loc: time.UTC,
			from: "2026-12-01", to: "2027-01-01",
			want: []string{
				"exdate@test 2026-12-07T10:00:00Z 2026-12-07T11:00:00Z 2026-12-07T10:00:00Z UTC",
				"exdate@test 2026-12-28T10:00:00Z 2026-12-28T11:00:00Z 2026-12-28T10:00:00Z UTC",
			},
		},
		{
			name: "override moved within the window", file: "expand-override.ics", loc: berlin,
			from: "2026-12-14", to: "2026-12-21",
			want: []string{
				"moved@test 2026-12-15T12:00:00+01:00 2026-12-15T13:00:00+01:00 2026-12-14T10:00:00+01:00 Europe/Berlin",
			},
		},
		{
			name: "override moved out of the window still removes its instance", file: "expand-override.ics", loc: berlin,
			from: "2026-12-07", to: "2026-12-15",
			want: []string{
				"moved@test 2026-12-07T10:00:00+01:00 2026-12-07T11:00:00+01:00 2026-12-07T10:00:00+01:00 Europe/Berlin",
			},
		},
		{
			name: "override moved into the window from outside", file: "expand-override.ics", loc: berlin,
			from: "2026-12-15", to: "2026-12-22",
			want: []string{
				"moved@test 2026-12-15T12:00:00+01:00 2026-12-15T13:00:00+01:00 2026-12-14T10:00:00+01:00 Europe/Berlin",
				"moved@test 2026-12-21T10:00:00+01:00 2026-12-21T11:00:00+01:00 2026-12-21T10:00:00+01:00 Europe/Berlin",
			},
		},
		{
			name: "zero-length instance at from is in, at to is out, an instance ending at from is out", file: "expand-zero-length.ics", loc: time.UTC,
			from: "2026-12-14", to: "2026-12-21",
			want: []string{"at-from@test 2026-12-14T00:00:00Z 2026-12-14T00:00:00Z 2026-12-14T00:00:00Z UTC"},
		},
		{
			// in UTC the values fall on Sunday, in their own zone on Monday
			name: "timed EXDATE and RECURRENCE-ID on an all-day series name their date in their own zone",
			file: "expand-allday-timed-exdate.ics", loc: time.UTC, from: "2026-12-14", to: "2027-01-04",
			want: []string{
				"allday-timed@test 2026-12-14 2026-12-15 2026-12-14",
				"allday-timed@test 2026-12-29 2026-12-30 2026-12-28T00:00:00+01:00 Europe/Berlin",
			},
		},
		{
			name: "date EXDATE on a TZID series after a DST change", file: "expand-exdate-dst.ics", loc: berlin,
			from: "2026-10-19", to: "2026-11-09",
			want: []string{
				"dst@test 2026-10-21T10:00:00+02:00 2026-10-21T11:00:00+02:00 2026-10-21T10:00:00+02:00 Europe/Berlin",
				"dst@test 2026-11-04T10:00:00+01:00 2026-11-04T11:00:00+01:00 2026-11-04T10:00:00+01:00 Europe/Berlin",
			},
		},
		{
			name: "DTSTART the RRULE does not generate is an instance", file: "expand-dtstart-off-rule.ics", loc: time.UTC,
			from: "2026-12-14", to: "2027-01-04",
			want: []string{
				"offrule@test 2026-12-15T10:00:00Z 2026-12-15T11:00:00Z 2026-12-15T10:00:00Z UTC",
				"offrule@test 2026-12-21T10:00:00Z 2026-12-21T11:00:00Z 2026-12-21T10:00:00Z UTC",
				"offrule@test 2026-12-28T10:00:00Z 2026-12-28T11:00:00Z 2026-12-28T10:00:00Z UTC",
			},
		},
		{
			name: "all-day multi-day series overlapping the window start", file: "expand-allday.ics", loc: berlin,
			from: "2026-12-15", to: "2026-12-22",
			want: []string{
				"trip@test 2026-12-14 2026-12-16 2026-12-14",
				"trip@test 2026-12-21 2026-12-23 2026-12-21",
			},
		},
		{
			name: "all-day series ending at the window start is out", file: "expand-allday.ics", loc: berlin,
			from: "2026-12-16", to: "2026-12-21",
		},
		{
			name: "Windows TZID series", file: "windows_tz.ics", loc: berlin,
			from: "2026-12-14", to: "2027-01-04",
			want: []string{
				"outlook@test 2026-12-16T09:00:00+01:00 2026-12-16T09:30:00+01:00 2026-12-16T09:00:00+01:00 Europe/Berlin",
				"outlook-pst@test 2026-12-16T18:00:00+01:00 2026-12-16T19:00:00+01:00 2026-12-16T09:00:00-08:00 America/Los_Angeles",
				"outlook@test 2026-12-30T09:00:00+01:00 2026-12-30T09:30:00+01:00 2026-12-30T09:00:00+01:00 Europe/Berlin",
			},
		},
		{
			name: "floating series is read in the location", file: "floating.ics", loc: tokyo,
			from: "2026-12-14", to: "2026-12-21",
			want: []string{
				"float@test 2026-12-16T08:00:00+09:00 2026-12-16T09:00:00+09:00 20261216T080000 floating",
				"float@test 2026-12-18T08:00:00+09:00 2026-12-18T09:00:00+09:00 20261218T080000 floating",
			},
		},
		{
			name: "RDATE PERIOD values carry their own end", file: "expand-period.ics", loc: time.UTC,
			from: "2026-12-07", to: "2026-12-14",
			want: []string{
				"period@test 2026-12-07T10:00:00Z 2026-12-07T11:00:00Z 2026-12-07T10:00:00Z UTC",
				"period@test 2026-12-09T10:00:00Z 2026-12-09T12:00:00Z 2026-12-09T10:00:00Z UTC",
				"period@test 2026-12-11T10:00:00Z 2026-12-11T10:30:00Z 2026-12-11T10:00:00Z UTC",
			},
		},
		{
			name: "RDATE dates and RRULE together", file: "rdate.ics", loc: time.UTC,
			from: "2026-12-07", to: "2026-12-08",
			want: []string{
				"rdate-date@test 2026-12-07 2026-12-08 2026-12-07",
				"rdate-floating@test 2026-12-07T10:00:00Z 2026-12-07T11:00:00Z 20261207T100000 floating",
				"rdate-period@test 2026-12-07T10:00:00Z 2026-12-07T11:00:00Z 2026-12-07T10:00:00Z UTC",
				"rdate-utc@test 2026-12-07T10:00:00Z 2026-12-07T11:00:00Z 2026-12-07T10:00:00Z UTC",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := os.Open(filepath.Join("testdata", tt.file))
			require.NoError(t, err)
			defer f.Close()
			events, err := Parse(f)
			require.NoError(t, err)

			got, err := Expand(events, day(tt.loc, tt.from), day(tt.loc, tt.to), tt.loc)
			require.NoError(t, err)
			if len(tt.want) == 0 {
				assert.Empty(t, got)
				return
			}
			shown := make([]string, 0, len(got))
			for _, in := range got {
				shown = append(shown, show(in))
			}
			assert.Equal(t, tt.want, shown)
		})
	}
}

func TestExpand_RDateAllDayCount(t *testing.T) {
	f, err := os.Open(filepath.Join("testdata", "rdate.ics"))
	require.NoError(t, err)
	defer f.Close()
	events, err := Parse(f)
	require.NoError(t, err)

	got, err := Expand(events[:1], time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), time.UTC)
	require.NoError(t, err)
	dates := make([]string, 0, len(got))
	for _, in := range got {
		dates = append(dates, in.Original.Date)
	}
	assert.Equal(t, []string{"2026-12-07", "2026-12-09", "2026-12-11", "2026-12-14"}, dates)
}

func TestExpand_InvalidRRule(t *testing.T) {
	f, err := os.Open(filepath.Join("testdata", "expand-invalid.ics"))
	require.NoError(t, err)
	defer f.Close()
	events, err := Parse(f)
	require.NoError(t, err)

	_, err = Expand(events, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), time.UTC)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `expand event "bad@test": parse RRULE`)
}

func TestExpand_InvalidRDate(t *testing.T) {
	// Parse renders RDATE lines it read, so only a built event has a bad one
	ev := Event{UID: "bad@test", Start: Time{Time: time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC), TZID: "UTC"},
		End: Time{Time: time.Date(2026, 12, 7, 11, 0, 0, 0, time.UTC), TZID: "UTC"}, RRules: []string{"RDATE:someday"}}
	_, err := Expand([]Event{ev}, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), time.UTC)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `expand event "bad@test": parse RDATE`)
}

func TestMinutes(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)

	t.Run("event", func(t *testing.T) {
		start := time.Date(2026, 3, 28, 9, 0, 0, 0, berlin)
		tests := []struct {
			name    string
			ev      Event
			want    int
			wantErr bool
		}{
			{"timed", Event{Start: Time{Time: start, TZID: "Europe/Berlin"},
				End: Time{Time: start.Add(90 * time.Minute), TZID: "Europe/Berlin"}}, 90, false},
			// 2026-03-29 has 23 hours in Berlin, an all-day event still counts whole days
			{"all-day over DST", Event{Start: Time{Date: "2026-03-28"}, End: Time{Date: "2026-03-30"}}, 2 * MinutesADay, false},
			{"bad start date", Event{Start: Time{Date: "2026-13-01"}, End: Time{Date: "2026-03-30"}}, 0, true},
			{"bad end date", Event{Start: Time{Date: "2026-03-28"}, End: Time{Date: "2026-13-01"}}, 0, true},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				got, err := tt.ev.Minutes()
				if tt.wantErr {
					require.Error(t, err)
					return
				}
				require.NoError(t, err)
				assert.Equal(t, tt.want, got)
			})
		}
	})

	t.Run("instance", func(t *testing.T) {
		mid := func(d int) time.Time { return time.Date(2026, 3, d, 0, 0, 0, 0, berlin) }
		assert.Equal(t, 2*MinutesADay, Instance{Start: mid(28), End: mid(30), AllDay: true}.Minutes())
		assert.Equal(t, 23*60, Instance{Start: mid(29), End: mid(30)}.Minutes())
	})

	t.Run("days between", func(t *testing.T) {
		a := time.Date(2026, 12, 21, 23, 30, 0, 0, berlin)
		b := time.Date(2026, 12, 23, 0, 15, 0, 0, time.UTC)
		assert.Equal(t, 2, DaysBetween(a, b))
		assert.Equal(t, -2, DaysBetween(b, a))
	})
}

func TestSeriesKey(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	timed := Time{Time: time.Date(2026, 12, 1, 10, 30, 0, 0, berlin), TZID: "Europe/Berlin"}
	allDay := Time{Date: "2026-12-01"}

	tests := []struct {
		name  string
		start Time
		x     Time
		loc   *time.Location
		want  string
	}{
		{name: "timed on timed", start: timed, x: Time{Time: time.Date(2026, 12, 8, 10, 30, 0, 0, berlin), TZID: "Europe/Berlin"},
			loc: time.UTC, want: "2026-12-08T09:30:00Z"},
		{name: "date on timed takes the series time of day", start: timed, x: Time{Date: "2026-12-08"}, loc: time.UTC,
			want: "2026-12-08T09:30:00Z"},
		{name: "floating on timed", start: timed, x: Time{Time: time.Date(2026, 12, 8, 10, 30, 0, 0, time.UTC), Floating: true},
			loc: berlin, want: "2026-12-08T09:30:00Z"},
		{name: "date on all-day", start: allDay, x: Time{Date: "2026-12-08"}, loc: time.UTC, want: "2026-12-08"},
		{name: "timed on all-day", start: allDay, x: Time{Time: time.Date(2026, 12, 8, 0, 30, 0, 0, berlin), TZID: "Europe/Berlin"},
			loc: time.UTC, want: "2026-12-08"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, SeriesKey(tt.start, tt.x, tt.loc))
		})
	}
}
