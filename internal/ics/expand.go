package ics

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/teambition/rrule-go"
)

// Instance is one occurrence of an event.
type Instance struct {
	Event      Event     // the master or override the instance comes from
	Start, End time.Time // midnight in the expansion location for all-day instances
	AllDay     bool
	// Original is the start of the instance in its series: the
	// RECURRENCE-ID of an override, the generated start of a master's
	// instance, DTSTART of a single event
	Original Time
}

// Minutes is the length of in. An all-day instance counts whole days by
// date, whatever the DST of its zone.
func (in Instance) Minutes() int {
	if in.AllDay {
		return DaysBetween(in.Start, in.End) * MinutesADay
	}
	return int(in.End.Sub(in.Start) / time.Minute)
}

// DaysBetween is the number of days from the date of a to the date of b,
// each read in its own location, whatever their clocks.
func DaysBetween(a, b time.Time) int {
	da := time.Date(a.Year(), a.Month(), a.Day(), 0, 0, 0, 0, time.UTC)
	db := time.Date(b.Year(), b.Month(), b.Day(), 0, 0, 0, 0, time.UTC)
	return int(db.Sub(da) / (24 * time.Hour))
}

// Expand returns the instances of events that overlap [from, to), sorted by
// start, in loc. An event with a RecurrenceID is an override: it replaces the
// instance of its master with the same original start, wherever the
// override moved it. Floating times and all-day dates are read in loc.
// An instance matches an EXDATE or an override the way Google reads the
// EXDATE line of an import: a date on a timed series means the series'
// time of day, a timed value on an all-day series means its date.
func Expand(events []Event, from, to time.Time, loc *time.Location) ([]Instance, error) {
	overlaps := func(s, e time.Time) bool {
		return s.Before(to) && (e.After(from) || s.Equal(e) && !s.Before(from))
	}

	rids := map[string][]Time{}
	for _, ev := range events {
		if ev.RecurrenceID != nil {
			rids[ev.UID] = append(rids[ev.UID], *ev.RecurrenceID)
		}
	}

	var res []Instance
	for _, ev := range events {
		if ev.RecurrenceID != nil {
			s, e := ev.Start.Instant(loc), ev.End.Instant(loc)
			if overlaps(s, e) {
				res = append(res, Instance{Event: ev, Start: s.In(loc), End: e.In(loc), AllDay: ev.Start.Date != "", Original: *ev.RecurrenceID})
			}
			continue
		}

		insts, err := ev.instances(rids[ev.UID], from, to, loc)
		if err != nil {
			return nil, fmt.Errorf("expand event %q: %w", ev.UID, err)
		}
		for _, in := range insts {
			if overlaps(in.Start, in.End) {
				in.Start, in.End = in.Start.In(loc), in.End.In(loc)
				res = append(res, in)
			}
		}
	}

	slices.SortStableFunc(res, func(a, b Instance) int {
		return cmp.Or(a.Start.Compare(b.Start), cmp.Compare(a.Event.UID, b.Event.UID))
	})
	return res, nil
}

// instances returns the instances of a master that may overlap [from, to),
// without the ones its EXDATEs and the overrides with RECURRENCE-ID rids
// remove.
func (ev Event) instances(rids []Time, from, to time.Time, loc *time.Location) ([]Instance, error) {
	days, d := 1, ev.End.Instant(loc).Sub(ev.Start.Instant(loc))
	if n, err := ev.days(); err == nil && n > 0 {
		days = n
	}
	inst := func(orig Time, end *Time) Instance {
		in := Instance{Event: ev, Start: orig.Instant(loc), AllDay: orig.Date != "", Original: orig}
		switch {
		case end != nil:
			in.End = end.Instant(loc)
		case orig.Date != "":
			in.End = in.Start.AddDate(0, 0, days)
		default:
			in.End = in.Start.Add(d)
		}
		return in
	}

	if len(ev.RRules) == 0 {
		return []Instance{inst(ev.Start, nil)}, nil
	}

	removed := map[string]bool{}
	for _, x := range slices.Concat(ev.ExDates, rids) {
		removed[SeriesKey(ev.Start, x, loc)] = true
	}
	// candidates start up to one instance length and a day of zone offsets
	// around the window, the overlap check in Expand trims them
	lo, hi := from.Add(-d-time.Duration(days)*24*time.Hour-26*time.Hour), to.Add(26*time.Hour)

	res := []Instance{}
	seen := map[string]bool{}
	add := func(orig Time, end *Time) {
		key := SeriesKey(ev.Start, orig, loc)
		if removed[key] || seen[key] {
			return
		}
		seen[key] = true
		res = append(res, inst(orig, end))
	}

	// DTSTART is always the first instance (RFC 5545 3.8.5.3)
	add(ev.Start, nil)
	for _, line := range ev.RRules {
		if strings.HasPrefix(line, "RDATE") {
			dates, err := parseRDate(line)
			if err != nil {
				return nil, fmt.Errorf("parse RDATE: %w", err)
			}
			for _, rd := range dates {
				add(rd.start, rd.end)
			}
			continue
		}
		starts, err := ev.ruleStarts(line, lo, hi)
		if err != nil {
			return nil, fmt.Errorf("parse RRULE: %w", err)
		}
		for _, s := range starts {
			add(s, nil)
		}
	}
	return res, nil
}

// ruleStarts returns the starts the RRULE line generates between lo and hi,
// in the form of DTSTART. All-day and floating series recur on the wall
// clock, so they are generated in UTC, which has no DST.
func (ev Event) ruleStarts(line string, lo, hi time.Time) ([]Time, error) {
	start, wrap := ev.Start.Time, func(t time.Time) Time { return Time{Time: t, TZID: ev.Start.TZID} }
	switch {
	case ev.Start.Date != "":
		d, err := time.Parse(time.DateOnly, ev.Start.Date)
		if err != nil {
			return nil, fmt.Errorf("parse start date %q: %w", ev.Start.Date, err)
		}
		start, wrap = d, func(t time.Time) Time { return Time{Date: t.Format(time.DateOnly)} }
	case ev.Start.Floating:
		wrap = func(t time.Time) Time { return Time{Time: t, Floating: true} }
	}

	opt, err := rrule.StrToROptionInLocation(line, start.Location())
	if err != nil {
		return nil, fmt.Errorf("parse %q: %w", line, err)
	}
	opt.Dtstart = start
	r, err := rrule.NewRRule(*opt)
	if err != nil {
		return nil, fmt.Errorf("build %q: %w", line, err)
	}

	times := r.Between(lo, hi, true)
	res := make([]Time, 0, len(times))
	for _, t := range times {
		res = append(res, wrap(t))
	}
	return res, nil
}

// rdate is one RDATE value: a start, and an end for a PERIOD value.
type rdate struct {
	start Time
	end   *Time
}

// parseRDate reads an RDATE line as zones.rdate renders it. A PERIOD value
// keeps no TZID, so a period start without Z is floating.
func parseRDate(line string) ([]rdate, error) {
	head, values, ok := strings.Cut(line, ":")
	if !ok {
		return nil, fmt.Errorf("no value in %q", line)
	}
	params := map[string][]string{}
	for _, p := range strings.Split(head, ";")[1:] {
		k, v, _ := strings.Cut(p, "=")
		params[strings.ToUpper(k)] = []string{v}
	}
	period := len(params["VALUE"]) > 0 && strings.EqualFold(params["VALUE"][0], "PERIOD")
	if period {
		delete(params, "VALUE")
	}

	z := zones{}
	res := []rdate{}
	for v := range strings.SplitSeq(values, ",") {
		if !period {
			t, err := z.parse(v, params)
			if err != nil {
				return nil, err
			}
			res = append(res, rdate{start: t})
			continue
		}

		sv, ev, ok := strings.Cut(v, "/")
		if !ok {
			return nil, fmt.Errorf("no end in period %q", v)
		}
		start, err := z.parse(sv, params)
		if err != nil {
			return nil, fmt.Errorf("period start: %w", err)
		}
		if strings.HasPrefix(strings.TrimLeft(ev, "+-"), "P") {
			days, d, err := parseDuration(ev)
			if err != nil {
				return nil, fmt.Errorf("period duration: %w", err)
			}
			end, err := start.add(days, d)
			if err != nil {
				return nil, fmt.Errorf("period end by duration: %w", err)
			}
			res = append(res, rdate{start: start, end: &end})
			continue
		}
		end, err := z.parse(ev, params)
		if err != nil {
			return nil, fmt.Errorf("period end: %w", err)
		}
		res = append(res, rdate{start: start, end: &end})
	}
	return res, nil
}

// SeriesKey identifies the instance that the value x (an EXDATE, a
// RECURRENCE-ID or a generated start) names in a series starting at start:
// its date (YYYY-MM-DD) for an all-day series, its UTC instant (RFC 3339)
// otherwise. The EXDATE lines of an import are rendered from it, so the week
// view reads EXDATEs exactly as Google applies them.
func SeriesKey(start, x Time, loc *time.Location) string {
	if start.Date != "" {
		if x.Date != "" {
			return x.Date
		}
		return x.Instant(loc).Format(time.DateOnly)
	}
	if x.Date == "" {
		return x.Instant(loc).UTC().Format(time.RFC3339)
	}
	// a date names the instance at the series' time of day
	d, err := time.Parse(time.DateOnly, x.Date)
	if err != nil {
		return x.Date
	}
	first := start.Instant(loc)
	return time.Date(d.Year(), d.Month(), d.Day(), first.Hour(), first.Minute(), first.Second(), 0, first.Location()).
		UTC().Format(time.RFC3339)
}

// Instant resolves t: a floating wall clock is read in loc, a date is its
// midnight in loc.
func (t Time) Instant(loc *time.Location) time.Time {
	w := t.Time
	switch {
	case t.Date != "":
		d, err := time.Parse(time.DateOnly, t.Date)
		if err != nil {
			return time.Time{}
		}
		return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, loc)
	case t.Floating:
		return time.Date(w.Year(), w.Month(), w.Day(), w.Hour(), w.Minute(), w.Second(), 0, loc)
	default:
		return w
	}
}
