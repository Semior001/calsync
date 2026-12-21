package mirror

import (
	"errors"
	"fmt"
	"time"

	"github.com/Semior001/calsync/internal/filter"
	"github.com/Semior001/calsync/internal/gcal"
	"github.com/Semior001/calsync/internal/ics"
)

// withDetails returns the output of splitEvents with the user's details
// filled in. Each event gets the occurrence detail merged over the series
// detail, applied once to the raw feed event. An occurrence detail with no
// override in the feed adds one, built from the first master of the UID.
// Occurrence keys are gcal.OriginalStart in the calendar zone loc. The
// input slices are never written: the week view passes its cached feed.
// An occurrence detail whose series cannot be expanded is skipped, so one
// bad series does not fail the sync; skipped joins the reasons.
func withDetails(masters, overrides []ics.Event, details []filter.Detail, loc *time.Location) (resMasters, resOverrides []ics.Event, skipped error) {
	if len(details) == 0 {
		return masters, overrides, nil
	}

	series := map[string]filter.Detail{}
	occurrences := map[filter.Hide]filter.Detail{}
	for _, d := range details {
		if d.Key == "" {
			series[d.UID] = d
			continue
		}
		occurrences[filter.Hide{UID: d.UID, Key: d.Key}] = d
	}

	first := map[string]ics.Event{} // raw first master of each UID, the one filterEvents keeps
	resMasters = make([]ics.Event, 0, len(masters))
	for _, m := range masters {
		if _, dup := first[m.UID]; !dup {
			first[m.UID] = m
		}
		resMasters = append(resMasters, series[m.UID].Apply(m))
	}

	covered := map[filter.Hide]bool{}
	resOverrides = make([]ics.Event, 0, len(overrides))
	for _, o := range overrides {
		k := filter.Hide{UID: o.UID, Key: gcal.OriginalStart(*o.RecurrenceID, loc)}
		covered[k] = true
		resOverrides = append(resOverrides, occurrences[k].Over(series[o.UID]).Apply(o))
	}

	var errs []error
	for _, d := range details {
		m, ok := first[d.UID]
		if d.Key == "" || covered[filter.Hide{UID: d.UID, Key: d.Key}] || !ok {
			continue
		}
		o, ok, err := occurrence(m, d.Key, loc)
		if err != nil {
			// Google rejects the bad series anyway
			errs = append(errs, fmt.Errorf("detail %q %q: %w", d.UID, d.Key, err))
			continue
		}
		if !ok {
			continue
		}
		resOverrides = append(resOverrides, d.Over(series[d.UID]).Apply(o))
	}
	return resMasters, resOverrides, errors.Join(errs...)
}

// occurrence returns an override of master m for its instance with key, a
// copy of m at that instance. It reports false when key is neither a date
// nor an RFC 3339 instant, or names no instance of m, or m does not repeat.
func occurrence(m ics.Event, key string, loc *time.Location) (ics.Event, bool, error) {
	if len(m.RRules) == 0 {
		return ics.Event{}, false, nil
	}
	var at time.Time
	date, dateErr := time.ParseInLocation(time.DateOnly, key, loc)
	instant, instantErr := time.Parse(time.RFC3339, key)
	switch {
	case dateErr == nil:
		at = date
	case instantErr == nil:
		at = instant
	default:
		return ics.Event{}, false, nil
	}

	// m alone, so its EXDATEs remove the instance
	insts, err := ics.Expand([]ics.Event{m}, at.Add(-24*time.Hour), at.Add(24*time.Hour), loc)
	if err != nil {
		return ics.Event{}, false, fmt.Errorf("expand series: %w", err)
	}
	for _, in := range insts {
		if gcal.OriginalStart(in.Original, loc) != key {
			continue
		}
		// Original keeps the form of DTSTART (zone, floating, date), which
		// the instance's time.Time in loc loses
		orig := in.Original
		o := m
		o.RRules, o.ExDates = nil, nil
		o.RecurrenceID, o.Start, o.End = &orig, orig, orig
		switch {
		case orig.Floating:
			// a floating end is a wall clock: adding the length to the wall
			// start is an hour off for an instance across a DST change in loc
			e := in.End.In(loc)
			o.End.Time = time.Date(e.Year(), e.Month(), e.Day(), e.Hour(), e.Minute(), e.Second(), e.Nanosecond(), time.UTC)
			return o, true, nil
		case orig.Date == "":
			o.End.Time = orig.Time.Add(in.End.Sub(in.Start))
			return o, true, nil
		}
		d, err := time.Parse(time.DateOnly, orig.Date)
		if err != nil {
			return ics.Event{}, false, fmt.Errorf("parse instance date %q: %w", orig.Date, err)
		}
		o.End.Date = d.AddDate(0, 0, ics.DaysBetween(in.Start, in.End)).Format(time.DateOnly)
		return o, true, nil
	}
	return ics.Event{}, false, nil
}
