package mirror

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Semior001/calsync/internal/filter"
	"github.com/Semior001/calsync/internal/ics"
)

func TestWithDetails(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	at := func(month time.Month, day, hour int) ics.Time {
		return ics.Time{Time: time.Date(2026, month, day, hour, 0, 0, 0, berlin), TZID: "Europe/Berlin"}
	}
	utc := func(day, hour int) ics.Time {
		return ics.Time{Time: time.Date(2026, 12, day, hour, 0, 0, 0, time.UTC), TZID: "UTC"}
	}
	floating := func(day, hour int) ics.Time {
		return ics.Time{Time: time.Date(2026, 12, day, hour, 0, 0, 0, time.UTC), Floating: true}
	}
	date := func(day int) ics.Time {
		return ics.Time{Date: time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)}
	}
	weekly := []string{"RRULE:FREQ=WEEKLY;COUNT=6"}

	// Berlin leaves summer time on 25 October, between the 19th and the 26th
	series := ics.Event{UID: "s", Summary: "Busy", Description: "feed text", Start: at(10, 19, 10),
		End: at(10, 19, 11), RRules: weekly, ExDates: []ics.Time{at(11, 9, 10)}}
	rid := at(10, 26, 10)
	override := ics.Event{UID: "s", Summary: "Busy", Start: at(10, 26, 12), End: at(10, 26, 13), RecurrenceID: &rid}
	single := ics.Event{UID: "one", Summary: "Standup", Start: utc(2, 9), End: utc(2, 10)}

	detail := func(uid, key, summary string) filter.Detail {
		return filter.Detail{UID: uid, Key: key, Summary: summary}
	}
	// keys as gcal.OriginalStart renders them in Berlin
	const (
		overrideKey = "2026-10-26T09:00:00Z" // 10:00 CET
		afterDST    = "2026-11-02T09:00:00Z" // 10:00 CET
		beforeDST   = "2026-10-19T08:00:00Z" // 10:00 CEST, the first instance
	)

	sameTime := func(t *testing.T, want, got ics.Time) {
		t.Helper()
		assert.Equal(t, want.Date, got.Date)
		assert.Equal(t, want.TZID, got.TZID)
		assert.Equal(t, want.Floating, got.Floating)
		assert.True(t, want.Time.Equal(got.Time), "want %s, got %s", want.Time, got.Time)
	}

	t.Run("no details returns the input", func(t *testing.T) {
		masters, overrides := []ics.Event{series}, []ics.Event{override}
		m, o, err := withDetails(masters, overrides, nil, berlin)
		require.NoError(t, err)
		assert.Equal(t, masters, m)
		assert.Equal(t, overrides, o)
	})

	t.Run("series detail applies to masters and overrides without their own", func(t *testing.T) {
		d := filter.Detail{UID: "s", Summary: "Sync", Location: "Room 1", Description: "agenda"}
		m, o, err := withDetails([]ics.Event{series, single}, []ics.Event{override}, []filter.Detail{d}, berlin)
		require.NoError(t, err)
		require.Len(t, m, 2)
		assert.Equal(t, "Sync", m[0].Summary)
		assert.Equal(t, "Room 1", m[0].Location)
		assert.Equal(t, "feed text\n\nagenda", m[0].Description)
		assert.Equal(t, single, m[1], "other UID untouched")
		require.Len(t, o, 1)
		assert.Equal(t, "Sync", o[0].Summary)
		assert.Equal(t, "agenda", o[0].Description)
	})

	t.Run("occurrence detail on a feed override", func(t *testing.T) {
		m, o, err := withDetails([]ics.Event{series}, []ics.Event{override},
			[]filter.Detail{detail("s", overrideKey, "Moved sync")}, berlin)
		require.NoError(t, err)
		assert.Equal(t, "Busy", m[0].Summary)
		require.Len(t, o, 1)
		assert.Equal(t, "Moved sync", o[0].Summary)
		sameTime(t, at(10, 26, 12), o[0].Start)
	})

	t.Run("occurrence detail merges over the series detail", func(t *testing.T) {
		ds := []filter.Detail{
			{UID: "s", Summary: "Sync", Location: "Room 1", Description: "series"},
			{UID: "s", Key: overrideKey, Summary: "Retro", Description: "occurrence"},
		}
		m, o, err := withDetails([]ics.Event{series}, []ics.Event{override}, ds, berlin)
		require.NoError(t, err)
		assert.Equal(t, "Sync", m[0].Summary)
		require.Len(t, o, 1)
		assert.Equal(t, "Retro", o[0].Summary)
		assert.Equal(t, "Room 1", o[0].Location)
		assert.Equal(t, "occurrence", o[0].Description, "appended once, the occurrence text wins")
	})

	t.Run("synthesized override for a zoned series across a DST change", func(t *testing.T) {
		ds := []filter.Detail{{UID: "s", Summary: "Sync"}, detail("s", afterDST, "Retro"), detail("s", beforeDST, "Kickoff")}
		m, o, err := withDetails([]ics.Event{series}, nil, ds, berlin)
		require.NoError(t, err)
		assert.Equal(t, "Sync", m[0].Summary)
		require.Len(t, o, 2)

		assert.Equal(t, "Retro", o[0].Summary)
		require.NotNil(t, o[0].RecurrenceID)
		sameTime(t, at(11, 2, 10), *o[0].RecurrenceID)
		sameTime(t, at(11, 2, 10), o[0].Start)
		sameTime(t, at(11, 2, 11), o[0].End)
		assert.Nil(t, o[0].RRules)
		assert.Nil(t, o[0].ExDates)
		assert.Equal(t, "feed text", o[0].Description)

		assert.Equal(t, "Kickoff", o[1].Summary)
		sameTime(t, at(10, 19, 10), *o[1].RecurrenceID)
		sameTime(t, at(10, 19, 11), o[1].End)
	})

	t.Run("synthesized override for a floating series", func(t *testing.T) {
		gym := ics.Event{UID: "f", Summary: "Busy", Start: floating(1, 10), End: floating(1, 11), RRules: weekly}
		_, o, err := withDetails([]ics.Event{gym}, nil, []filter.Detail{detail("f", "2026-12-08T09:00:00Z", "Gym")}, berlin)
		require.NoError(t, err)
		require.Len(t, o, 1)
		assert.Equal(t, "Gym", o[0].Summary)
		sameTime(t, floating(8, 10), *o[0].RecurrenceID)
		sameTime(t, floating(8, 10), o[0].Start)
		sameTime(t, floating(8, 11), o[0].End)
	})

	t.Run("synthesized override for a floating instance across a DST change", func(t *testing.T) {
		wall := func(day, hour, minute int) ics.Time {
			return ics.Time{Time: time.Date(2026, 3, day, hour, minute, 0, 0, time.UTC), Floating: true}
		}
		night := ics.Event{UID: "n", Summary: "Busy", Start: wall(22, 1, 30), End: wall(22, 3, 30), RRules: weekly}
		// 01:30 CET on 29 March; Berlin enters summer time at 02:00, so the
		// two hours end at 04:30 on the wall clock
		_, o, err := withDetails([]ics.Event{night}, nil, []filter.Detail{detail("n", "2026-03-29T00:30:00Z", "Shift")}, berlin)
		require.NoError(t, err)
		require.Len(t, o, 1)
		sameTime(t, wall(29, 1, 30), o[0].Start)
		sameTime(t, wall(29, 4, 30), o[0].End)
	})

	t.Run("synthesized override for an all-day series", func(t *testing.T) {
		trip := ics.Event{UID: "a", Summary: "Busy", Start: date(1), End: date(3), RRules: weekly}
		_, o, err := withDetails([]ics.Event{trip}, nil, []filter.Detail{detail("a", "2026-12-15", "Trip")}, berlin)
		require.NoError(t, err)
		require.Len(t, o, 1)
		assert.Equal(t, "Trip", o[0].Summary)
		assert.Equal(t, date(15), *o[0].RecurrenceID)
		assert.Equal(t, date(15), o[0].Start)
		assert.Equal(t, date(17), o[0].End)
	})

	t.Run("synthesized override for an RDATE-only series keeps the period end", func(t *testing.T) {
		rdates := ics.Event{UID: "r", Summary: "Busy", Start: utc(1, 10), End: utc(1, 11),
			RRules: []string{"RDATE;VALUE=PERIOD:20261208T100000Z/20261208T130000Z"}}
		_, o, err := withDetails([]ics.Event{rdates}, nil, []filter.Detail{detail("r", "2026-12-08T10:00:00Z", "Workshop")}, berlin)
		require.NoError(t, err)
		require.Len(t, o, 1)
		assert.Equal(t, "Workshop", o[0].Summary)
		sameTime(t, utc(8, 10), *o[0].RecurrenceID)
		sameTime(t, utc(8, 13), o[0].End)
	})

	t.Run("skipped occurrence details", func(t *testing.T) {
		ds := []filter.Detail{
			detail("one", "2026-12-02T09:00:00Z", "single has no occurrences"),
			detail("s", "next week", "bad key"),
			detail("s", "2026-11-09T09:00:00Z", "exdate"),
			detail("s", "2026-11-02T10:00:00Z", "not an instance"),
			detail("s", "2026-11-02", "date key on a timed series"),
			detail("s", "2027-03-01T09:00:00Z", "after the series"),
			detail("gone", "2026-11-02T09:00:00Z", "no master"),
		}
		m, o, err := withDetails([]ics.Event{series, single}, nil, ds, berlin)
		require.NoError(t, err)
		assert.Equal(t, []ics.Event{series, single}, m)
		assert.Empty(t, o)
	})

	t.Run("expand error skips the detail and keeps the feed", func(t *testing.T) {
		bad := series
		bad.RRules = []string{"RRULE:FREQ=SOMETIMES"}
		ds := []filter.Detail{{UID: "s", Summary: "Sync"}, detail("s", afterDST, "Retro")}
		m, o, err := withDetails([]ics.Event{bad}, nil, ds, berlin)
		require.Error(t, err)
		assert.True(t, strings.HasPrefix(err.Error(), `detail "s" "`+afterDST+`": expand series: `), err.Error())
		require.Len(t, m, 1)
		assert.Equal(t, "Sync", m[0].Summary, "the series detail still applies")
		assert.Empty(t, o)
	})

	t.Run("several masters of one UID synthesize from the first", func(t *testing.T) {
		second := series
		second.Summary, second.Description = "Second", ""
		_, o, err := withDetails([]ics.Event{series, second}, nil, []filter.Detail{detail("s", afterDST, "Retro")}, berlin)
		require.NoError(t, err)
		require.Len(t, o, 1)
		assert.Equal(t, "feed text", o[0].Description)
	})

	t.Run("input slices unchanged", func(t *testing.T) {
		masters, overrides := []ics.Event{series, single}, []ics.Event{override}
		wantMasters, wantOverrides := slices.Clone(masters), slices.Clone(overrides)
		exdates := slices.Clone(series.ExDates)
		ds := []filter.Detail{
			{UID: "s", Summary: "Sync", Location: "Room"},
			detail("s", overrideKey, "Retro"),
			detail("s", afterDST, "Planning"),
			detail("one", "", "Lunch"),
		}
		m, o, err := withDetails(masters, overrides, ds, berlin)
		require.NoError(t, err)
		require.Len(t, o, 2)
		assert.Equal(t, "Sync", m[0].Summary)
		assert.Equal(t, wantMasters, masters)
		assert.Equal(t, wantOverrides, overrides)
		assert.Equal(t, exdates, masters[0].ExDates)
		assert.Equal(t, "Busy", override.Summary)
	})
}
