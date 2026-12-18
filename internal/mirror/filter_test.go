package mirror

import (
	"cmp"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Semior001/calsync/internal/filter"
	"github.com/Semior001/calsync/internal/ics"
)

func TestFilterEvents(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	at := func(day, hour, minute int) ics.Time {
		return ics.Time{Time: time.Date(2026, 12, day, hour, minute, 0, 0, berlin), TZID: "Europe/Berlin"}
	}
	floating := func(day, hour int) ics.Time {
		return ics.Time{Time: time.Date(2026, 12, day, hour, 0, 0, 0, time.UTC), Floating: true}
	}
	date := func(day int) ics.Time {
		return ics.Time{Date: time.Date(2026, 12, day, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)}
	}
	utc := func(day, hour int) ics.Time {
		return ics.Time{Time: time.Date(2026, 12, day, hour, 0, 0, 0, time.UTC), TZID: "UTC"}
	}
	weekly := []string{"RRULE:FREQ=WEEKLY"}

	series := ics.Event{UID: "s", Summary: "Standup", Start: at(1, 10, 0), End: at(1, 10, 30), RRules: weekly}
	exdated := func(ev ics.Event, x ...ics.Time) ics.Event {
		ev.ExDates = append(ev.ExDates, x...)
		return ev
	}
	override := func(ev ics.Event, rid, start ics.Time, summary string) ics.Event {
		return ics.Event{UID: ev.UID, Summary: summary, Start: start, End: start, RecurrenceID: &rid}
	}
	moved := override(series, at(8, 10, 0), at(8, 12, 0), "Standup")
	renamed := override(series, at(15, 10, 0), at(15, 10, 0), "Planning")
	single := ics.Event{UID: "one", Summary: "Lunch", Start: at(2, 12, 0), End: at(2, 13, 0)}
	floatSeries := ics.Event{UID: "f", Summary: "Gym", Start: floating(1, 10), End: floating(1, 11), RRules: weekly}
	floatOverride := override(floatSeries, floating(8, 10), floating(8, 12), "Gym")
	allDay := ics.Event{UID: "a", Summary: "Holiday", Start: date(1), End: date(2), RRules: weekly}

	standupRule := filter.Rule{ID: "r1", Name: "no standups", Enabled: true, Match: filter.MatchAll,
		Conditions: []filter.Condition{{Field: filter.FieldTitle, Op: filter.OpContains, Value: "standup"}}}
	planningRule := filter.Rule{ID: "r2", Name: "no planning", Enabled: true, Match: filter.MatchAll,
		Conditions: []filter.Condition{{Field: filter.FieldTitle, Op: filter.OpContains, Value: "planning"}}}
	disabled := standupRule
	disabled.Enabled = false
	hide := func(uid, key string) filter.Hide { return filter.Hide{UID: uid, Key: key} }

	tests := []struct {
		name      string
		masters   []ics.Event
		overrides []ics.Event
		set       filter.Set
		loc       *time.Location
		want      filtered
	}{
		{
			name: "no filters keeps the feed", masters: []ics.Event{series, single}, overrides: []ics.Event{moved},
			set:  filter.Set{Rules: []filter.Rule{disabled}},
			want: filtered{masters: []ics.Event{series, single}, overrides: []ics.Event{moved}},
		},
		{
			name: "hidden master takes an override the rule does not match", masters: []ics.Event{series, single},
			overrides: []ics.Event{renamed}, set: filter.Set{Rules: []filter.Rule{standupRule}},
			want: filtered{masters: []ics.Event{single}, hidden: []hiddenEvent{
				{ev: series, reason: reason{rule: &standupRule}},
				{ev: renamed, reason: reason{rule: &standupRule}},
			}},
		},
		{
			name: "rule-hidden override becomes an exdate", masters: []ics.Event{series},
			overrides: []ics.Event{moved, renamed}, set: filter.Set{Rules: []filter.Rule{planningRule}},
			want: filtered{masters: []ics.Event{exdated(series, at(15, 10, 0))}, overrides: []ics.Event{moved},
				hidden: []hiddenEvent{{ev: renamed, reason: reason{rule: &planningRule}}}},
		},
		{
			name: "occurrence hide on a moved override", masters: []ics.Event{series}, overrides: []ics.Event{moved},
			set: filter.Set{Hides: []filter.Hide{hide("s", "2026-12-08T09:00:00Z")}},
			want: filtered{masters: []ics.Event{exdated(series, at(8, 10, 0))},
				hidden: []hiddenEvent{{ev: moved, reason: reason{hide: hide("s", "2026-12-08T09:00:00Z")}}}},
		},
		{
			name: "occurrence hide wins over a rule", masters: []ics.Event{series}, overrides: []ics.Event{renamed},
			set: filter.Set{Rules: []filter.Rule{planningRule}, Hides: []filter.Hide{hide("s", "2026-12-15T09:00:00Z")}},
			want: filtered{masters: []ics.Event{exdated(series, at(15, 10, 0))},
				hidden: []hiddenEvent{{ev: renamed, reason: reason{hide: hide("s", "2026-12-15T09:00:00Z")}}}},
		},
		{
			name: "occurrence hide on a floating override matches in the calendar zone", masters: []ics.Event{floatSeries},
			overrides: []ics.Event{floatOverride}, loc: berlin,
			set: filter.Set{Hides: []filter.Hide{hide("f", "2026-12-08T09:00:00Z")}},
			want: filtered{masters: []ics.Event{exdated(floatSeries, floating(8, 10))},
				hidden: []hiddenEvent{{ev: floatOverride, reason: reason{hide: hide("f", "2026-12-08T09:00:00Z")}}}},
		},
		{
			name: "occurrence hide on a floating series without override", masters: []ics.Event{floatSeries},
			loc: berlin, set: filter.Set{Hides: []filter.Hide{hide("f", "2026-12-15T09:00:00Z")}},
			want: filtered{masters: []ics.Event{exdated(floatSeries, utc(15, 9))},
				applied: []filter.Hide{hide("f", "2026-12-15T09:00:00Z")}},
		},
		{
			name: "occurrence hide on an all-day series", masters: []ics.Event{allDay},
			set:  filter.Set{Hides: []filter.Hide{hide("a", "2026-12-08")}},
			want: filtered{masters: []ics.Event{exdated(allDay, date(8))}, applied: []filter.Hide{hide("a", "2026-12-08")}},
		},
		{
			name: "occurrence hide without override adds an exdate", masters: []ics.Event{series}, overrides: []ics.Event{moved},
			set: filter.Set{Hides: []filter.Hide{hide("s", "2026-12-22T09:00:00Z")}},
			want: filtered{masters: []ics.Event{exdated(series, utc(22, 9))}, overrides: []ics.Event{moved},
				applied: []filter.Hide{hide("s", "2026-12-22T09:00:00Z")}},
		},
		{
			name: "series hide", masters: []ics.Event{series, single}, overrides: []ics.Event{moved},
			set: filter.Set{Hides: []filter.Hide{hide("s", "")}},
			want: filtered{masters: []ics.Event{single}, hidden: []hiddenEvent{
				{ev: series, reason: reason{hide: hide("s", "")}},
				{ev: moved, reason: reason{hide: hide("s", "")}},
			}},
		},
		{
			name: "hide of a single event", masters: []ics.Event{series, single},
			set:  filter.Set{Hides: []filter.Hide{hide("one", "")}},
			want: filtered{masters: []ics.Event{series}, hidden: []hiddenEvent{{ev: single, reason: reason{hide: hide("one", "")}}}},
		},
		{
			name: "occurrence hide on a non-recurring master is ignored", masters: []ics.Event{single},
			set:  filter.Set{Hides: []filter.Hide{hide("one", "2026-12-02T11:00:00Z")}},
			want: filtered{masters: []ics.Event{single}},
		},
		{
			name: "occurrence hide with a malformed key is ignored", masters: []ics.Event{series},
			set:  filter.Set{Hides: []filter.Hide{hide("s", "next tuesday")}},
			want: filtered{masters: []ics.Event{series}},
		},
		{
			name: "occurrence hide on a key the feed excludes", masters: []ics.Event{exdated(series, at(8, 10, 0))},
			set:  filter.Set{Hides: []filter.Hide{hide("s", "2026-12-08T09:00:00Z")}},
			want: filtered{masters: []ics.Event{exdated(series, at(8, 10, 0))}},
		},
		{
			name: "feed excludes the key with a date on a timed series", masters: []ics.Event{exdated(series, date(8))},
			set:  filter.Set{Hides: []filter.Hide{hide("s", "2026-12-08T09:00:00Z")}},
			want: filtered{masters: []ics.Event{exdated(series, date(8))}},
		},
		{
			name: "duplicate master uids: exdates go to the first", masters: []ics.Event{series, series},
			set: filter.Set{Hides: []filter.Hide{hide("s", "2026-12-22T09:00:00Z")}},
			want: filtered{masters: []ics.Event{exdated(series, utc(22, 9)), series},
				applied: []filter.Hide{hide("s", "2026-12-22T09:00:00Z")}},
		},
		{
			name: "feed excludes the key with a time on an all-day series", masters: []ics.Event{exdated(allDay, at(8, 0, 30))},
			set:  filter.Set{Hides: []filter.Hide{hide("a", "2026-12-08")}},
			want: filtered{masters: []ics.Event{exdated(allDay, at(8, 0, 30))}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, filterEvents(tt.masters, tt.overrides, tt.set, cmp.Or(tt.loc, time.UTC)))
		})
	}

	t.Run("feed events are not changed", func(t *testing.T) {
		master := exdated(series, at(29, 10, 0))
		master.ExDates = append(make([]ics.Time, 0, 4), master.ExDates...) // room to append in place
		masters := []ics.Event{master}
		filterEvents(masters, []ics.Event{renamed}, filter.Set{Rules: []filter.Rule{planningRule},
			Hides: []filter.Hide{hide("s", "2026-12-22T09:00:00Z")}}, time.UTC)
		assert.Equal(t, []ics.Time{at(29, 10, 0)}, masters[0].ExDates)
		assert.Equal(t, ics.Time{}, master.ExDates[:cap(master.ExDates)][1])
	})
}
