package rest

import (
	"cmp"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/samber/lo"

	"github.com/Semior001/calsync/internal/ics"
	"github.com/Semior001/calsync/internal/mirror"
)

// first and last hour the week grid always shows; events outside widen it
const (
	gridFirstHour = 8
	gridLastHour  = 18
)

// weekGrid is the week view: an all-day lane and a column of timed
// events per day.
type weekGrid struct {
	Days      []weekDay
	AllDay    []weekEvent
	Hours     []hourMark
	FirstHour int
	HourCount int // hours the timed area shows
	// the timed area with hidden events off: hours cut from its top, and
	// the hours left
	ShownSkip, ShownHours int
}

type weekDay struct {
	Name    string // "Mon"
	Num     int    // day of month
	Weekend bool
	Events  []weekEvent
}

type hourMark struct {
	Label string
	At    int  // hours from the top of the grid
	Extra bool // only hidden events need this hour
}

// weekEvent is one occurrence in the grid.
type weekEvent struct {
	Value      string // form value, "uid|key"
	Title      string
	Time       string // "09:00-09:15", empty for all-day
	Status     mirror.Status
	Rule       string
	Recurring  bool
	Details    bool   // the user stored a detail for it
	DetailsURL string // the details modal of the occurrence
	// timed: position in hours from the top of the grid, and the column
	// among the overlapping events of its day, of Slots
	Top, Len    string
	Slot, Slots int
	// the same among the shown events only, for "Show hidden events" off
	ShownSlot, ShownSlots int
	Short                 bool // title and time on one line, see shortLen
	// all-day: grid column (the labels are column 1, so Monday is 2),
	// days covered and lane
	Col, Span, Lane int
	ShownLane       int // lane among the shown events only
}

// weekLabel names the week from monday: "21 - 27 Dec 2026",
// "28 Sep - 4 Oct 2026" or "28 Dec 2026 - 3 Jan 2027".
func weekLabel(monday time.Time) string {
	sunday := monday.AddDate(0, 0, 6)
	switch {
	case monday.Month() == sunday.Month():
		return fmt.Sprintf("%d - %s", monday.Day(), sunday.Format("2 Jan 2006"))
	case monday.Year() == sunday.Year():
		return fmt.Sprintf("%s - %s", monday.Format("2 Jan"), sunday.Format("2 Jan 2006"))
	default:
		return fmt.Sprintf("%s - %s", monday.Format("2 Jan 2006"), sunday.Format("2 Jan 2006"))
	}
}

// newWeekGrid lays out the occurrences of wk: all-day ones in lanes across
// the days they cover, timed ones in the column of the day they start,
// cut at midnight, side by side when they overlap. The hours shown cover
// gridFirstHour to gridLastHour and every timed event. Shown events also
// get a layout without the hidden ones: the page toggles between the two in
// CSS. id is the mapping of the details URLs.
func newWeekGrid(wk mirror.Week, id string) weekGrid {
	g := weekGrid{Days: make([]weekDay, 7)}
	dayStarts := make([]time.Time, 8)
	for i := range dayStarts {
		dayStarts[i] = wk.From.AddDate(0, 0, i)
	}
	for i := range g.Days {
		d := dayStarts[i]
		g.Days[i] = weekDay{Name: d.Format("Mon"), Num: d.Day(),
			Weekend: d.Weekday() == time.Saturday || d.Weekday() == time.Sunday}
	}
	minutes := func(t time.Time) int { return t.Hour()*60 + t.Minute() }

	var (
		allDay      []*weekEvent
		timedEvents []*timedEvent
	)
	first, last := gridFirstHour*60, gridLastHour*60
	shownFirst, shownLast := first, last
	for _, o := range wk.Occurrences {
		ev := weekEvent{Value: o.UID + "|" + o.Key, Title: o.Title, Status: o.Status, Rule: o.Rule,
			Recurring: o.Key != "", Details: o.Details}
		ev.DetailsURL = detailsURL(id, wk.From.Format(time.DateOnly), ev.Value, "")

		if o.AllDay {
			col := max(ics.DaysBetween(wk.From, o.Start), 0)
			ev.Col, ev.Span = col+2, max(min(ics.DaysBetween(wk.From, o.End), 7)-col, 1)
			allDay = append(allDay, &ev)
			continue
		}

		start := o.Start
		if start.Before(wk.From) {
			start = wk.From
		}
		day := ics.DaysBetween(wk.From, start)
		if day < 0 || day > 6 {
			continue
		}
		from, to := minutes(start), 24*60
		if o.End.Before(dayStarts[day+1]) {
			to = max(minutes(o.End), from)
		}
		ev.Time = o.Start.Format("15:04") + "-" + o.End.Format("15:04")
		first, last = min(first, from/60*60), max(last, (to+59)/60*60)
		if o.Status == mirror.StatusShown {
			shownFirst, shownLast = min(shownFirst, from/60*60), max(shownLast, (to+59)/60*60)
		}
		timedEvents = append(timedEvents, &timedEvent{day: day, from: from, to: to, ev: ev})
	}

	shownAllDay := lo.Filter(allDay, func(ev *weekEvent, _ int) bool { return ev.Status == mirror.StatusShown })
	packLanes(shownAllDay)
	for _, ev := range shownAllDay {
		ev.ShownLane = ev.Lane
	}
	packLanes(allDay)
	g.AllDay = lo.FromSlicePtr(allDay)

	shownTimed := lo.Filter(timedEvents, func(t *timedEvent, _ int) bool { return t.ev.Status == mirror.StatusShown })
	packSlots(shownTimed)
	for _, t := range shownTimed {
		t.ev.ShownSlot, t.ev.ShownSlots = t.ev.Slot, t.ev.Slots
	}
	packSlots(timedEvents)

	g.FirstHour, g.HourCount = first/60, (last-first)/60
	g.ShownSkip, g.ShownHours = (shownFirst-first)/60, (shownLast-shownFirst)/60
	hours := func(mins int) string { return strconv.FormatFloat(float64(mins)/60, 'f', -1, 64) }
	for _, t := range timedEvents {
		t.ev.Top, t.ev.Len = hours(t.from-first), hours(t.to-t.from)
		// two 14px lines with padding and border need 32px, 40 minutes
		// at the 48px --hour of style.css
		const shortLen = 40
		t.ev.Short = t.to-t.from < shortLen
		g.Days[t.day].Events = append(g.Days[t.day].Events, t.ev)
	}
	for h := range g.HourCount {
		g.Hours = append(g.Hours, hourMark{Label: fmt.Sprintf("%02d:00", g.FirstHour+h), At: h,
			Extra: h < g.ShownSkip || h >= g.ShownSkip+g.ShownHours})
	}
	return g
}

// timedEvent is a timed occurrence in the column of its day.
type timedEvent struct {
	day, from, to int // minutes from the day's midnight
	ev            weekEvent
}

// packLanes sorts all-day events by their first day and puts each in the
// first lane free on it.
func packLanes(evs []*weekEvent) {
	slices.SortStableFunc(evs, func(a, b *weekEvent) int { return a.Col - b.Col })
	var laneEnds []int // first free column of each lane
	for i, ev := range evs {
		_, lane, ok := lo.FindIndexOf(laneEnds, func(end int) bool { return end <= ev.Col })
		if !ok {
			lane, laneEnds = len(laneEnds), append(laneEnds, 0)
		}
		laneEnds[lane], evs[i].Lane = ev.Col+ev.Span, lane+1
	}
}

// packSlots sorts timed events by day and start and places them side by
// side. A cluster is a run of a day's events that overlap one another;
// each takes the first free slot in it and the cluster's slot count, so no
// event covers another.
func packSlots(evs []*timedEvent) {
	slices.SortStableFunc(evs, func(a, b *timedEvent) int { return cmp.Or(a.day-b.day, a.from-b.from) })
	const minLen = 20 // minutes the min-height of a block covers
	var (
		cluster  []int // indexes in evs
		slotEnds []int // end of the last event in each slot
		end      int   // end of the cluster
	)
	closeCluster := func() {
		for _, i := range cluster {
			evs[i].ev.Slots = len(slotEnds)
		}
		cluster, slotEnds, end = cluster[:0], slotEnds[:0], 0
	}
	for i, t := range evs {
		if len(cluster) > 0 && (t.day != evs[cluster[0]].day || t.from >= end) {
			closeCluster()
		}
		to := max(t.to, t.from+minLen)
		_, slot, ok := lo.FindIndexOf(slotEnds, func(e int) bool { return e <= t.from })
		if !ok {
			slot, slotEnds = len(slotEnds), append(slotEnds, 0)
		}
		slotEnds[slot], evs[i].ev.Slot = to, slot
		end = max(end, to)
		cluster = append(cluster, i)
	}
	closeCluster()
}
