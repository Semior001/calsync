package ics

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	ical "github.com/arran4/golang-ical"
	"github.com/samber/lo"
)

// Layouts of iCalendar DATE and DATE-TIME values.
const (
	LayoutDate  = "20060102"
	LayoutUTC   = "20060102T150405Z"
	LayoutLocal = "20060102T150405"
)

// Status is the STATUS of an event.
type Status string

// Event statuses; an event without STATUS is confirmed.
const (
	StatusConfirmed Status = "CONFIRMED"
	StatusTentative Status = "TENTATIVE"
	StatusCancelled Status = "CANCELLED"
)

var (
	errTruncated      = errors.New("malformed calendar: no END:VCALENDAR at the end")
	errMissingUID     = errors.New("missing UID")
	errMissingDTSTART = errors.New("missing DTSTART")
)

// Event is a VEVENT of a feed.
type Event struct {
	UID, Summary, Description, Location string
	Start, End                          Time     // End is derived from DURATION or Start when DTEND is absent
	RRules                              []string // raw RRULE and RDATE lines, TZID normalised
	ExDates                             []Time
	RecurrenceID                        *Time // set for overrides of a recurring event
	Status                              Status
	Transparent                         bool // TRANSP:TRANSPARENT, shown as free
	Sequence                            int
}

// MinutesADay is a day in minutes, the unit of Event.Minutes.
const MinutesADay = 24 * 60

// Minutes is the length of ev. An all-day event counts whole days by date,
// whatever the DST of the zone it is read in.
func (ev Event) Minutes() (int, error) {
	if ev.Start.Date == "" {
		return int(ev.End.Time.Sub(ev.Start.Time) / time.Minute), nil
	}
	days, err := ev.days()
	if err != nil {
		return 0, err
	}
	return days * MinutesADay, nil
}

// days is the number of dates an all-day event covers.
func (ev Event) days() (int, error) {
	s, err := time.Parse(time.DateOnly, ev.Start.Date)
	if err != nil {
		return 0, fmt.Errorf("parse start date %q: %w", ev.Start.Date, err)
	}
	e, err := time.Parse(time.DateOnly, ev.End.Date)
	if err != nil {
		return 0, fmt.Errorf("parse end date %q: %w", ev.End.Date, err)
	}
	return DaysBetween(s, e), nil
}

// Time is a DATE or DATE-TIME value of a feed.
type Time struct {
	Date     string    // YYYY-MM-DD for all-day values, empty otherwise
	Time     time.Time // timed values; wall clock in time.UTC when Floating
	TZID     string    // IANA name, "UTC" for Z times, empty when floating or all-day
	Floating bool      // no TZID and no Z: wall-clock time, resolved by the consumer
}

// add shifts t by nominal days and an exact duration.
func (t Time) add(days int, d time.Duration) (Time, error) {
	if t.Date == "" {
		t.Time = t.Time.AddDate(0, 0, days).Add(d)
		return t, nil
	}
	date, err := time.Parse(time.DateOnly, t.Date)
	if err != nil {
		return Time{}, fmt.Errorf("parse date %q: %w", t.Date, err)
	}
	t.Date = date.AddDate(0, 0, days).Format(time.DateOnly)
	return t, nil
}

// Hash returns the hex sha256 of events, independent of their order.
// Feeds restamp DTSTAMP on every fetch, so only the fields calsync imports
// are hashed. It fails for a time with a year outside 0-9999.
func Hash(events []Event) (string, error) {
	lines := make([]string, 0, len(events))
	for _, ev := range events {
		b, err := json.Marshal(ev)
		if err != nil {
			return "", fmt.Errorf("encode event %s: %w", ev.UID, err)
		}
		lines = append(lines, string(b))
	}
	slices.Sort(lines)
	// JSON escapes newlines, so the joined list is unambiguous
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:]), nil
}

// Parse reads a VCALENDAR and returns its events, overrides included.
// One malformed event fails the whole feed: skipping it would delete its
// copy from the calendar.
func Parse(r io.Reader) ([]Event, error) {
	body, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("read calendar: %w", err)
	}

	// the parser accepts a cut-off body without error, and a truncated feed
	// would look like deleted events
	const end = "END:VCALENDAR"
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) < len(end) || !strings.EqualFold(string(trimmed[len(trimmed)-len(end):]), end) {
		return nil, errTruncated
	}

	cal, err := ical.ParseCalendarWithOptions(bytes.NewReader(body),
		// properties between components occur in real feeds and are harmless
		ical.WithUnknownPropertyHandler(ical.AcceptUnknownPropertyHandler))
	if err != nil {
		return nil, fmt.Errorf("parse calendar: %w", err)
	}

	z := zones{offsets: map[string]int{}}
	for _, p := range cal.CalendarProperties {
		if p.IANAToken != string(ical.PropertyXWRTimezone) {
			continue
		}
		if loc, ok := loadZone(p.Value); ok {
			z.calendar = loc
		}
	}

	events := make([]Event, 0, len(cal.Components))
	// every VTIMEZONE is read before events, a feed may list it after them
	for _, c := range cal.Components {
		tz, ok := c.(*ical.VTimezone)
		if !ok {
			continue
		}
		if err = z.addOffset(tz); err != nil {
			return nil, fmt.Errorf("read timezone: %w", err)
		}
	}

	for _, ve := range cal.Events() {
		ev, err := z.event(ve)
		if err != nil {
			return nil, fmt.Errorf("parse event %q: %w", ve.Id(), err)
		}
		events = append(events, ev)
	}
	return events, nil
}

// zones resolves time values against the time zones of one feed.
type zones struct {
	calendar *time.Location // X-WR-TIMEZONE, applied to floating times; nil when absent
	offsets  map[string]int // standard UTC offset in seconds of each VTIMEZONE, by TZID
}

// addOffset records the standard offset of a VTIMEZONE, used for a TZID that
// is neither an IANA nor a known Windows name.
func (z zones) addOffset(tz *ical.VTimezone) error {
	id := tz.GetProperty(ical.ComponentPropertyTzid)
	if id == nil {
		return nil
	}

	var std, dst *ical.IANAProperty
	for _, sub := range tz.Components {
		switch sub := sub.(type) {
		case *ical.Standard:
			std = sub.GetProperty(ical.ComponentProperty(ical.PropertyTzoffsetto))
		case *ical.Daylight:
			dst = sub.GetProperty(ical.ComponentProperty(ical.PropertyTzoffsetto))
		}
	}
	if std == nil {
		std = dst
	}
	if std == nil {
		return nil
	}

	off, err := parseUTCOffset(strings.TrimSpace(std.Value))
	if err != nil {
		return fmt.Errorf("parse offset of %q: %w", id.Value, err)
	}
	z.offsets[id.Value] = off
	return nil
}

func (z zones) event(ve *ical.VEvent) (Event, error) {
	text := func(p ical.ComponentProperty) string {
		if prop := ve.GetProperty(p); prop != nil {
			return strings.TrimSpace(prop.Value)
		}
		return ""
	}

	ev := Event{
		UID:         text(ical.ComponentPropertyUniqueId),
		Summary:     text(ical.ComponentPropertySummary),
		Description: text(ical.ComponentPropertyDescription),
		Location:    text(ical.ComponentPropertyLocation),
		Status:      Status(strings.ToUpper(text(ical.ComponentPropertyStatus))),
		Transparent: strings.EqualFold(text(ical.ComponentPropertyTransp), "TRANSPARENT"),
	}
	if ev.UID == "" {
		return Event{}, errMissingUID
	}
	if ev.Status == "" {
		ev.Status = StatusConfirmed
	}
	// SEQUENCE only orders updates, a broken one is not worth failing the feed
	ev.Sequence, _ = strconv.Atoi(text(ical.ComponentPropertySequence))

	dtstart := ve.GetProperty(ical.ComponentPropertyDtStart)
	if dtstart == nil {
		return Event{}, errMissingDTSTART
	}
	var err error
	if ev.Start, err = z.parse(dtstart.Value, dtstart.ICalParameters); err != nil {
		return Event{}, fmt.Errorf("parse DTSTART: %w", err)
	}
	if ev.End, err = z.end(ve, ev.Start); err != nil {
		return Event{}, fmt.Errorf("event end: %w", err)
	}
	// Google rejects an end before the start, and an all-day end on the
	// start date (timeRangeEmpty)
	switch {
	case ev.Start.Date != "" && ev.End.Date != "" && ev.End.Date <= ev.Start.Date:
		if ev.End, err = ev.Start.add(1, 0); err != nil {
			return Event{}, fmt.Errorf("fix DTEND: %w", err)
		}
	case ev.Start.Date == "" && ev.End.Date == "" && ev.Start.Floating == ev.End.Floating &&
		ev.End.Time.Before(ev.Start.Time):
		ev.End = ev.Start
	}

	if rid := ve.GetProperty(ical.ComponentPropertyRecurrenceId); rid != nil {
		t, err := z.parse(rid.Value, rid.ICalParameters)
		if err != nil {
			return Event{}, fmt.Errorf("parse RECURRENCE-ID: %w", err)
		}
		ev.RecurrenceID = &t
	}

	for _, p := range ve.Properties {
		switch ical.ComponentProperty(p.IANAToken) {
		case ical.ComponentPropertyRrule:
			ev.RRules = append(ev.RRules, "RRULE:"+strings.TrimSpace(p.Value))
		case ical.ComponentPropertyRdate:
			line, err := z.rdate(p.BaseProperty)
			if err != nil {
				return Event{}, fmt.Errorf("parse RDATE: %w", err)
			}
			ev.RRules = append(ev.RRules, line)
		case ical.ComponentPropertyExdate:
			for v := range strings.SplitSeq(p.Value, ",") {
				t, err := z.parse(v, p.ICalParameters)
				if err != nil {
					return Event{}, fmt.Errorf("parse EXDATE: %w", err)
				}
				ev.ExDates = append(ev.ExDates, t)
			}
		}
	}

	return ev, nil
}

// end returns DTEND, or DTSTART plus DURATION. Without either, an all-day
// event lasts one day and a timed one ends at its start (RFC 5545 3.6.1).
func (z zones) end(ve *ical.VEvent, start Time) (Time, error) {
	if dtend := ve.GetProperty(ical.ComponentPropertyDtEnd); dtend != nil {
		t, err := z.parse(dtend.Value, dtend.ICalParameters)
		if err != nil {
			return Time{}, fmt.Errorf("parse DTEND: %w", err)
		}
		return t, nil
	}

	if dur := ve.GetProperty(ical.ComponentPropertyDuration); dur != nil {
		days, d, err := parseDuration(strings.TrimSpace(dur.Value))
		if err != nil {
			return Time{}, fmt.Errorf("parse DURATION: %w", err)
		}
		return start.add(days, d)
	}

	if start.Date != "" {
		return start.add(1, 0)
	}
	return start, nil
}

// parse converts a DATE or DATE-TIME value with its parameters.
func (z zones) parse(value string, params map[string][]string) (Time, error) {
	param := func(name string) string {
		if v := params[name]; len(v) > 0 {
			return strings.TrimSpace(v[0])
		}
		return ""
	}

	value = strings.TrimSpace(value)
	if strings.EqualFold(param("VALUE"), "DATE") || !strings.Contains(value, "T") {
		d, err := time.Parse(LayoutDate, value)
		if err != nil {
			return Time{}, fmt.Errorf("parse date %q: %w", value, err)
		}
		return Time{Date: d.Format(time.DateOnly)}, nil
	}

	if strings.HasSuffix(value, "Z") {
		t, err := time.Parse(LayoutUTC, value)
		if err != nil {
			return Time{}, fmt.Errorf("parse utc time %q: %w", value, err)
		}
		return Time{Time: t, TZID: "UTC"}, nil
	}

	wall, err := time.Parse(LayoutLocal, value)
	if err != nil {
		return Time{}, fmt.Errorf("parse local time %q: %w", value, err)
	}
	inLoc := func(loc *time.Location) Time {
		return Time{
			Time: time.Date(wall.Year(), wall.Month(), wall.Day(), wall.Hour(), wall.Minute(), wall.Second(), 0, loc),
			TZID: loc.String(),
		}
	}

	tzid := param("TZID")
	switch {
	case tzid != "":
		if loc, ok := loadZone(tzid); ok {
			return inLoc(loc), nil
		}
		// unknown zone: a fixed standard offset from its VTIMEZONE, so the
		// instant is right outside DST; UTC wall clock when there is none
		return Time{Time: wall.Add(-time.Duration(z.offsets[tzid]) * time.Second), TZID: "UTC"}, nil
	case z.calendar != nil:
		return inLoc(z.calendar), nil
	default:
		return Time{Time: wall, Floating: true}, nil
	}
}

// rdate renders an RDATE line with its TZID normalised the same way as
// DTSTART. PERIOD values are kept as they are.
func (z zones) rdate(p ical.BaseProperty) (string, error) {
	if v := p.ICalParameters["VALUE"]; len(v) > 0 && strings.EqualFold(v[0], "PERIOD") {
		return "RDATE;VALUE=PERIOD:" + strings.TrimSpace(p.Value), nil
	}

	values := strings.Split(p.Value, ",")
	times := make([]Time, 0, len(values))
	for _, v := range values {
		t, err := z.parse(v, p.ICalParameters)
		if err != nil {
			return "", err
		}
		times = append(times, t)
	}

	join := func(format func(Time) string) string {
		return strings.Join(lo.Map(times, func(t Time, _ int) string { return format(t) }), ",")
	}

	first := times[0]
	switch {
	case first.Date != "":
		return "RDATE;VALUE=DATE:" + join(func(t Time) string { return strings.ReplaceAll(t.Date, "-", "") }), nil
	case first.TZID == "UTC":
		return "RDATE:" + join(func(t Time) string { return t.Time.UTC().Format(LayoutUTC) }), nil
	case first.TZID != "":
		return "RDATE;TZID=" + first.TZID + ":" + join(func(t Time) string { return t.Time.Format(LayoutLocal) }), nil
	default:
		return "RDATE:" + join(func(t Time) string { return t.Time.Format(LayoutLocal) }), nil
	}
}

// parseDuration parses an RFC 5545 DURATION into nominal days (weeks and
// days, which follow wall-clock time across DST) and an exact duration.
func parseDuration(s string) (days int, d time.Duration, err error) {
	neg := false
	switch {
	case strings.HasPrefix(s, "-"):
		neg, s = true, s[1:]
	case strings.HasPrefix(s, "+"):
		s = s[1:]
	}
	if !strings.HasPrefix(s, "P") || len(s) == 1 {
		return 0, 0, fmt.Errorf("bad duration %q", s)
	}

	inTime, timeElem, num, digits := false, false, 0, false
	for _, r := range s[1:] {
		if r >= '0' && r <= '9' {
			num, digits = num*10+int(r-'0'), true
			continue
		}
		if r == 'T' && !inTime && !digits {
			inTime = true
			continue
		}
		if !digits {
			return 0, 0, fmt.Errorf("bad duration %q: no number before %q", s, r)
		}
		switch {
		case !inTime && r == 'W':
			days += 7 * num
		case !inTime && r == 'D':
			days += num
		case inTime && r == 'H':
			d, timeElem = d+time.Duration(num)*time.Hour, true
		case inTime && r == 'M':
			d, timeElem = d+time.Duration(num)*time.Minute, true
		case inTime && r == 'S':
			d, timeElem = d+time.Duration(num)*time.Second, true
		default:
			return 0, 0, fmt.Errorf("bad duration %q: unexpected %q", s, r)
		}
		num, digits = 0, false
	}
	if digits {
		return 0, 0, fmt.Errorf("bad duration %q: trailing number", s)
	}
	// RFC 5545 requires at least one element after T
	if inTime && !timeElem {
		return 0, 0, fmt.Errorf("bad duration %q: no element after T", s)
	}

	if neg {
		return -days, -d, nil
	}
	return days, d, nil
}
