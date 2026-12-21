package mirror

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/samber/lo"

	"github.com/Semior001/calsync/internal/filter"
	"github.com/Semior001/calsync/internal/gcal"
	"github.com/Semior001/calsync/internal/ics"
	"github.com/Semior001/calsync/internal/store"
)

// feedTTL is how long the week view reuses a fetched feed.
const feedTTL = 5 * time.Minute

// Status says whether calsync hides an occurrence and why.
type Status string

// Occurrence statuses. Shown means calsync does not hide it: an event the
// UID guard skips or Google rejects is shown too.
const (
	StatusShown  Status = "shown"
	StatusManual Status = "manual" // hidden by the user
	StatusRule   Status = "rule"
)

// Occurrence is one instance of a feed event in the week view.
type Occurrence struct {
	UID string
	// Key is the filter.Hide key the actions on the occurrence use: the
	// key of the hide behind StatusManual, otherwise its original start as
	// gcal.OriginalStart renders it, empty for a non-recurring event
	Key        string
	Title      string
	Start, End time.Time // in the calendar zone
	AllDay     bool
	Status     Status
	Rule       string // name of the rule that hides it, for StatusRule
}

// Week is the feed of a mapping over seven days, with the filters applied
// the way sync applies them.
type Week struct {
	From        time.Time // midnight of the first day in the calendar zone
	Occurrences []Occurrence
	Matches     map[string]int // rule ID to the occurrences the rule matches, hidden or not
}

// Preview is what an unsaved rule would hide.
type Preview struct {
	Matches []ics.Instance
	Total   int // all instances in the window
}

// cachedFeed is a feed split by splitEvents, with the time zone of its
// calendar. Nothing writes to its events: filterEvents clips the slices it
// appends to.
type cachedFeed struct {
	// hash and tz identify an entry parsed from the stored body: the hash
	// of the body and the stored calendar zone, '' when none
	hash, tz           string
	masters, overrides []ics.Event
	loc                *time.Location
	expires            time.Time // of an entry fetched live, zero for a stored body
}

// WeekStart returns midnight of the Monday of the week of the date of t,
// in the location of t.
func WeekStart(t time.Time) time.Time {
	d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	return d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
}

// feed returns the split feed of mapping id and its calendar time zone.
// It parses the body the last sync stored and keeps it until the stored
// hash or zone changes; a mapping with no stored body yet is fetched
// live without validators and kept for feedTTL. It never takes s.mu, so
// the week view does not wait behind a sync.
func (s *Syncer) feed(ctx context.Context, id string) (cachedFeed, error) {
	m, err := s.Store.Mapping(ctx, id)
	if err != nil {
		return cachedFeed{}, fmt.Errorf("load mapping: %w", err)
	}
	hash, err := s.Store.FeedBodyHash(ctx, id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return s.liveFeed(ctx, m)
	case err != nil:
		return cachedFeed{}, fmt.Errorf("load feed body hash: %w", err)
	}

	s.feedsMu.Lock()
	f, ok := s.feeds[id]
	s.feedsMu.Unlock()
	if ok && f.hash == hash && f.tz == m.CalendarTZ {
		return f, nil
	}

	// a sync may replace the body after the hash read, so the entry takes
	// the hash read with the body
	hash, body, err := s.Store.FeedBody(ctx, id)
	if err != nil {
		return cachedFeed{}, fmt.Errorf("load feed body: %w", err)
	}
	loc, err := s.location(ctx, m)
	if err != nil {
		return cachedFeed{}, fmt.Errorf("calendar location: %w", err)
	}
	evs, err := ics.Parse(bytes.NewReader(body))
	if err != nil {
		return cachedFeed{}, fmt.Errorf("parse stored feed: %w", err)
	}
	f = cachedFeed{hash: hash, tz: m.CalendarTZ, loc: loc}
	f.masters, f.overrides = splitEvents(ctx, id, evs)
	s.cacheFeed(id, f)
	return f, nil
}

// liveFeed returns the feed of mapping m fetched without validators,
// cached for feedTTL, for a mapping sync has not stored a body for.
func (s *Syncer) liveFeed(ctx context.Context, m store.Mapping) (cachedFeed, error) {
	s.feedsMu.Lock()
	f, ok := s.feeds[m.ID]
	s.feedsMu.Unlock()
	if ok && time.Now().Before(f.expires) {
		return f, nil
	}

	loc, err := s.location(ctx, m)
	if err != nil {
		return cachedFeed{}, fmt.Errorf("calendar location: %w", err)
	}
	feed, err := s.Fetcher.Fetch(ctx, m.ICSURL, "", "")
	if err != nil {
		return cachedFeed{}, fmt.Errorf("fetch feed: %w", err)
	}
	evs, err := ics.Parse(bytes.NewReader(feed.Body))
	if err != nil {
		return cachedFeed{}, fmt.Errorf("parse feed: %w", err)
	}

	f = cachedFeed{loc: loc, expires: time.Now().Add(feedTTL)}
	f.masters, f.overrides = splitEvents(ctx, m.ID, evs)
	s.cacheFeed(m.ID, f)
	return f, nil
}

// location returns the calendar zone of mapping m: the one the last
// successful sync stored, or Google's before one.
func (s *Syncer) location(ctx context.Context, m store.Mapping) (*time.Location, error) {
	tz := m.CalendarTZ
	if tz == "" {
		gc, err := s.Calendar(ctx, m.UserEmail)
		if err != nil {
			return nil, fmt.Errorf("calendar client: %w", err)
		}
		if tz, err = gc.TimeZone(ctx, m.CalendarID); err != nil {
			return nil, fmt.Errorf("calendar time zone: %w", err)
		}
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("load calendar time zone %q: %w", tz, err)
	}
	return loc, nil
}

// cacheFeed keeps f as the feed of mapping id and drops expired live
// entries, so one added for a deleted mapping does not stay.
func (s *Syncer) cacheFeed(id string, f cachedFeed) {
	now := time.Now()
	s.feedsMu.Lock()
	defer s.feedsMu.Unlock()
	for k, c := range s.feeds {
		if !c.expires.IsZero() && !now.Before(c.expires) {
			delete(s.feeds, k)
		}
	}
	s.feeds[id] = f
}

// Week returns the occurrences of mapping id in the seven days from the
// date of start in the calendar zone; a zero start is the Monday of the
// current week there. It runs the filter step of sync, so it shows what
// sync imports, and keeps occurrences hidden by the user visible with
// their status, so they can be unhidden.
func (s *Syncer) Week(ctx context.Context, id string, start time.Time) (Week, error) {
	f, err := s.feed(ctx, id)
	if err != nil {
		return Week{}, fmt.Errorf("load feed: %w", err)
	}
	rules, err := s.Store.Rules(ctx, id)
	if err != nil {
		return Week{}, fmt.Errorf("load rules: %w", err)
	}
	hides, err := s.Store.Hides(ctx, id)
	if err != nil {
		return Week{}, fmt.Errorf("load hides: %w", err)
	}
	kept := filterEvents(f.masters, f.overrides, filter.Set{Rules: rules, Hides: hides}, f.loc)

	// the split feed, not the filtered one: filterEvents only adds
	// EXDATEs, and the instances they remove are shown with their status
	from := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, f.loc)
	if start.IsZero() {
		from = WeekStart(time.Now().In(f.loc))
	}
	insts, err := ics.Expand(slices.Concat(f.masters, f.overrides), from, from.AddDate(0, 0, 7), f.loc)
	if err != nil {
		return Week{}, fmt.Errorf("expand events: %w", err)
	}

	// hidden masters by (uid, ''), hidden overrides by (uid, original start)
	hidden := make(map[filter.Hide]reason, len(kept.hidden))
	for _, h := range kept.hidden {
		key := ""
		if h.ev.RecurrenceID != nil {
			key = gcal.OriginalStart(*h.ev.RecurrenceID, f.loc)
		}
		hidden[filter.Hide{UID: h.ev.UID, Key: key}] = h.reason
	}
	applied := lo.SliceToMap(kept.applied, func(h filter.Hide) (filter.Hide, bool) { return h, true })
	recurring := map[string]bool{}
	for _, m := range f.masters {
		recurring[m.UID] = recurring[m.UID] || len(m.RRules) > 0
	}

	res := Week{From: from, Occurrences: make([]Occurrence, 0, len(insts)), Matches: map[string]int{}}
	for _, in := range insts {
		for _, r := range rules {
			if r.Matches(in.Event) {
				res.Matches[r.ID]++
			}
		}

		o := Occurrence{UID: in.Event.UID, Title: in.Event.Summary, Start: in.Start, End: in.End,
			AllDay: in.AllDay, Status: StatusShown}
		if recurring[o.UID] {
			o.Key = gcal.OriginalStart(in.Original, f.loc)
		}

		r, ok := hidden[filter.Hide{UID: o.UID}]
		if !ok && in.Event.RecurrenceID != nil {
			r, ok = hidden[filter.Hide{UID: o.UID, Key: o.Key}]
		}
		switch {
		case ok && r.rule != nil:
			o.Status, o.Rule = StatusRule, r.rule.Name
		case ok:
			o.Status, o.Key = StatusManual, r.hide.Key
		case applied[filter.Hide{UID: o.UID, Key: o.Key}]:
			o.Status = StatusManual
		}
		res.Occurrences = append(res.Occurrences, o)
	}
	return res, nil
}

// Preview returns the instances of mapping id in [from, to) that rule
// matches, whether or not other filters hide them, and the count of all
// instances there. The rule may be unsaved; the caller validates it.
func (s *Syncer) Preview(ctx context.Context, id string, rule filter.Rule, from, to time.Time) (Preview, error) {
	f, err := s.feed(ctx, id)
	if err != nil {
		return Preview{}, fmt.Errorf("load feed: %w", err)
	}
	insts, err := ics.Expand(slices.Concat(f.masters, f.overrides), from, to, f.loc)
	if err != nil {
		return Preview{}, fmt.Errorf("expand events: %w", err)
	}
	return Preview{
		Matches: lo.Filter(insts, func(in ics.Instance, _ int) bool { return rule.Matches(in.Event) }),
		Total:   len(insts),
	}, nil
}
