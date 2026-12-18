package mirror

import (
	"slices"
	"time"

	"github.com/samber/lo"

	"github.com/Semior001/calsync/internal/filter"
	"github.com/Semior001/calsync/internal/gcal"
	"github.com/Semior001/calsync/internal/ics"
)

// filtered is a split feed after the mapping's filters.
type filtered struct {
	masters, overrides []ics.Event // what sync imports
	hidden             []hiddenEvent
	// occurrence hides added to their master as EXDATEs, for instances the
	// feed has no override for
	applied []filter.Hide
}

// hiddenEvent is a master or override the filters removed.
type hiddenEvent struct {
	ev     ics.Event
	reason reason
}

// reason says why an event is hidden: by rule, or by the user's hide when
// rule is nil.
type reason struct {
	rule *filter.Rule
	hide filter.Hide
}

// filterEvents applies set to the output of splitEvents. A hidden master
// takes its overrides with it. A hidden override, and an occurrence hide of
// an instance with no override, become EXDATEs of the master. Occurrence
// keys are gcal.OriginalStart in the calendar zone loc. A user's hide wins
// over a rule, so the user can always find and remove it.
func filterEvents(masters, overrides []ics.Event, set filter.Set, loc *time.Location) filtered {
	rules := lo.Filter(set.Rules, func(r filter.Rule, _ int) bool { return r.Enabled })
	if len(rules) == 0 && len(set.Hides) == 0 {
		return filtered{masters: masters, overrides: overrides}
	}

	hides := lo.SliceToMap(set.Hides, func(h filter.Hide) (filter.Hide, bool) { return h, true })
	why := func(ev ics.Event, key string) (reason, bool) {
		if h := (filter.Hide{UID: ev.UID, Key: key}); hides[h] {
			return reason{hide: h}, true
		}
		for i := range rules {
			if rules[i].Matches(ev) {
				return reason{rule: &rules[i]}, true
			}
		}
		return reason{}, false
	}

	res := filtered{}
	kept := map[string]int{} // UID to index in res.masters, the first master like splitEvents
	hiddenMasters := map[string]reason{}
	for _, m := range masters {
		if r, ok := why(m, ""); ok {
			res.hidden = append(res.hidden, hiddenEvent{ev: m, reason: r})
			hiddenMasters[m.UID] = r
			continue
		}
		if _, dup := kept[m.UID]; !dup {
			kept[m.UID] = len(res.masters)
		}
		res.masters = append(res.masters, m)
	}

	// occurrences the feed has an override for, kept or hidden
	covered := map[filter.Hide]bool{}
	for _, o := range overrides {
		i, ok := kept[o.UID]
		if !ok {
			res.hidden = append(res.hidden, hiddenEvent{ev: o, reason: hiddenMasters[o.UID]})
			continue
		}
		key := gcal.OriginalStart(*o.RecurrenceID, loc)
		covered[filter.Hide{UID: o.UID, Key: key}] = true
		r, hide := why(o, key)
		if !hide {
			res.overrides = append(res.overrides, o)
			continue
		}
		res.hidden = append(res.hidden, hiddenEvent{ev: o, reason: r})
		// clipped, so the feed's slice is never written through
		res.masters[i].ExDates = append(slices.Clip(res.masters[i].ExDates), *o.RecurrenceID)
	}

	res.applyOccurrenceHides(set.Hides, kept, covered, loc)
	return res
}

// applyOccurrenceHides adds an EXDATE for each occurrence hide of a kept
// series that has no override for it, unless the series already excludes
// the instance. A hide on a master without RRULE is ignored: Google rejects
// an EXDATE without one.
func (f *filtered) applyOccurrenceHides(hides []filter.Hide, kept map[string]int, covered map[filter.Hide]bool, loc *time.Location) {
	// keys of the instances each series already excludes, read the way
	// the EXDATE line of an import renders them
	excluded := map[string]map[string]bool{}
	exclusions := func(m ics.Event) map[string]bool {
		if keys, ok := excluded[m.UID]; ok {
			return keys
		}
		keys := lo.SliceToMap(m.ExDates, func(x ics.Time) (string, bool) { return ics.SeriesKey(m.Start, x, loc), true })
		excluded[m.UID] = keys
		return keys
	}
	// the EXDATE value of a key: a date, or an RFC 3339 instant in UTC; a
	// key of neither form matches nothing
	hideTime := func(key string) (ics.Time, bool) {
		if _, err := time.Parse(time.DateOnly, key); err == nil {
			return ics.Time{Date: key}, true
		}
		if t, err := time.Parse(time.RFC3339, key); err == nil {
			return ics.Time{Time: t.UTC(), TZID: "UTC"}, true
		}
		return ics.Time{}, false
	}

	for _, h := range hides {
		i, ok := kept[h.UID]
		if h.Key == "" || !ok || covered[h] || len(f.masters[i].RRules) == 0 {
			continue
		}
		x, ok := hideTime(h.Key)
		if !ok {
			continue
		}
		m := &f.masters[i]
		keys := exclusions(*m)
		key := ics.SeriesKey(m.Start, x, loc)
		if keys[key] {
			continue
		}
		keys[key] = true
		m.ExDates = append(slices.Clip(m.ExDates), x)
		f.applied = append(f.applied, h)
	}
}
