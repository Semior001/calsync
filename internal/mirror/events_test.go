package mirror

import (
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Semior001/calsync/internal/filter"
	"github.com/Semior001/calsync/internal/ics"
)

func TestSyncer_Week(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	title := func(s string) filter.Condition {
		return filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: s}
	}
	// brief keeps the fields a test compares
	type brief struct {
		UID, Key string
		Status   Status
		Rule     string
	}
	briefs := func(w Week) []brief {
		return lo.Map(w.Occurrences, func(o Occurrence, _ int) brief {
			return brief{UID: o.UID, Key: o.Key, Status: o.Status, Rule: o.Rule}
		})
	}

	t.Run("status per occurrence", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), single("b@test"), series, seriesOverride), "")
		e.addRule(t, title("b@"))
		e.hide(t, "a@test", "")

		w, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.NoError(t, err)
		assert.Equal(t, time.Date(2026, 12, 14, 0, 0, 0, 0, berlin), w.From)
		assert.Equal(t, []brief{
			{UID: "series@test", Key: "2026-12-14T09:00:00Z", Status: StatusShown},
			{UID: "a@test", Status: StatusManual},
			{UID: "b@test", Status: StatusRule, Rule: "rule"},
		}, briefs(w))

		moved := w.Occurrences[0]
		assert.Equal(t, "Moved", moved.Title)
		assert.Equal(t, time.Date(2026, 12, 14, 12, 0, 0, 0, berlin), moved.Start)
		assert.Equal(t, time.Date(2026, 12, 14, 13, 0, 0, 0, berlin), moved.End)
		assert.Equal(t, berlin, moved.Start.Location())
		assert.False(t, moved.AllDay)
	})

	t.Run("hidden master with an override the rule does not match matches sync", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), series, seriesOverride), "")
		e.addRule(t, title("Series"))

		w, err := e.syncer.Week(t.Context(), e.m.ID, day(7))
		require.NoError(t, err)
		assert.Equal(t, []brief{{UID: "series@test", Key: "2026-12-07T09:00:00Z", Status: StatusRule, Rule: "rule"}},
			briefs(w))
		w, err = e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.NoError(t, err)
		assert.Equal(t, []brief{
			{UID: "series@test", Key: "2026-12-14T09:00:00Z", Status: StatusRule, Rule: "rule"},
			{UID: "a@test", Status: StatusShown},
		}, briefs(w))
		assert.Equal(t, "Moved", w.Occurrences[0].Title)

		m := e.sync(t)
		require.Empty(t, m.LastError)
		assert.Empty(t, e.copies("series@test"), "sync hides the override too")
		assert.Len(t, e.copies("a@test"), 1)
	})

	t.Run("hidden plain occurrence stays with status you and its key", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(series), "")
		e.hide(t, "series@test", "2026-12-21T09:00:00Z")

		w, err := e.syncer.Week(t.Context(), e.m.ID, day(21))
		require.NoError(t, err)
		assert.Equal(t, []brief{{UID: "series@test", Key: "2026-12-21T09:00:00Z", Status: StatusManual}}, briefs(w))

		e.sync(t)
		copies := e.copies("series@test")
		require.Len(t, copies, 1)
		assert.Contains(t, copies[0].Recurrence, "EXDATE:20261221T090000Z", "sync imports what the week shows")
	})

	t.Run("occurrence the feed already excludes is not shown", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(vevent("UID:series@test", "DTSTART;TZID=Europe/Berlin:20261207T100000",
			"DTEND;TZID=Europe/Berlin:20261207T110000", "RRULE:FREQ=WEEKLY;COUNT=4", "EXDATE:20261221T090000Z",
			"SUMMARY:Series")), "")
		e.hide(t, "series@test", "2026-12-21T09:00:00Z")

		w, err := e.syncer.Week(t.Context(), e.m.ID, day(21))
		require.NoError(t, err)
		assert.Empty(t, w.Occurrences)
	})

	t.Run("series-hidden occurrences carry key ''", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(series, seriesOverride), "")
		e.hide(t, "series@test", "")

		for _, d := range []int{7, 14} {
			w, err := e.syncer.Week(t.Context(), e.m.ID, day(d))
			require.NoError(t, err)
			assert.Equal(t, []brief{{UID: "series@test", Status: StatusManual}}, briefs(w), "week of %d", d)
		}
	})

	t.Run("hidden override by occurrence hide", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(series, seriesOverride), "")
		e.hide(t, "series@test", "2026-12-14T09:00:00Z")

		w, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.NoError(t, err)
		assert.Equal(t, []brief{{UID: "series@test", Key: "2026-12-14T09:00:00Z", Status: StatusManual}}, briefs(w))
		assert.Equal(t, "Moved", w.Occurrences[0].Title)
	})

	t.Run("non-recurring occurrence carries key ''", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")

		w, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.NoError(t, err)
		assert.Equal(t, []brief{{UID: "a@test", Status: StatusShown}}, briefs(w))
	})

	t.Run("per-rule counts include events another rule hides", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), single("b@test"), series), "")
		r1 := e.addRule(t, title("b@"))
		r2 := e.addRule(t, title("@test"))
		r3 := e.addRule(t, title("Series"))
		off, err := e.store.SaveRule(t.Context(), filter.Rule{MappingID: e.m.ID, Name: "off", Match: filter.MatchAll,
			Conditions: []filter.Condition{title("a@")}})
		require.NoError(t, err)

		w, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.NoError(t, err)
		assert.Equal(t, map[string]int{r1.ID: 1, r2.ID: 2, r3.ID: 1, off.ID: 1}, w.Matches)
	})

	t.Run("per-rule counts count instances", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(vevent("UID:daily@test", "DTSTART;TZID=Europe/Berlin:20261214T100000",
			"DTEND;TZID=Europe/Berlin:20261214T110000", "RRULE:FREQ=DAILY;COUNT=10", "SUMMARY:Daily")), "")
		r := e.addRule(t, title("Daily"))

		w, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.NoError(t, err)
		assert.Equal(t, map[string]int{r.ID: 7}, w.Matches)
	})

	t.Run("rule-hidden override of a kept series", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(series, seriesOverride), "")
		e.addRule(t, title("Moved"))

		w, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.NoError(t, err)
		assert.Equal(t, []brief{{UID: "series@test", Key: "2026-12-14T09:00:00Z", Status: StatusRule, Rule: "rule"}}, briefs(w))
		w, err = e.syncer.Week(t.Context(), e.m.ID, day(21))
		require.NoError(t, err)
		assert.Equal(t, []brief{{UID: "series@test", Key: "2026-12-21T09:00:00Z", Status: StatusShown}}, briefs(w))

		e.sync(t)
		copies := e.copies("series@test")
		require.Len(t, copies, 1, "the override is not imported")
		assert.Contains(t, copies[0].Recurrence, "EXDATE:20261214T090000Z")
	})

	t.Run("occurrence hide of an all-day series", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(vevent("UID:allday@test", "DTSTART;VALUE=DATE:20261214", "DTEND;VALUE=DATE:20261215",
			"RRULE:FREQ=WEEKLY;COUNT=4", "SUMMARY:Allday")), "")

		w, err := e.syncer.Week(t.Context(), e.m.ID, day(21))
		require.NoError(t, err)
		require.Equal(t, []brief{{UID: "allday@test", Key: "2026-12-21", Status: StatusShown}}, briefs(w))
		e.hide(t, "allday@test", w.Occurrences[0].Key)

		w, err = e.syncer.Week(t.Context(), e.m.ID, day(21))
		require.NoError(t, err)
		assert.Equal(t, []brief{{UID: "allday@test", Key: "2026-12-21", Status: StatusManual}}, briefs(w))

		e.sync(t)
		copies := e.copies("allday@test")
		require.Len(t, copies, 1)
		assert.Contains(t, copies[0].Recurrence, "EXDATE;VALUE=DATE:20261221", "sync drops what the week marks")
	})

	t.Run("occurrence hide of a floating series", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(vevent("UID:float@test", "DTSTART:20261214T100000", "DTEND:20261214T110000",
			"RRULE:FREQ=DAILY;COUNT=3", "SUMMARY:Float")), "")

		w, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.NoError(t, err)
		require.Len(t, w.Occurrences, 3)
		assert.Equal(t, "2026-12-15T09:00:00Z", w.Occurrences[1].Key, "the wall clock in the calendar zone")
		e.hide(t, "float@test", w.Occurrences[1].Key)

		w, err = e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.NoError(t, err)
		assert.Equal(t, []Status{StatusShown, StatusManual, StatusShown},
			lo.Map(w.Occurrences, func(o Occurrence, _ int) Status { return o.Status }))

		e.sync(t)
		copies := e.copies("float@test")
		require.Len(t, copies, 1)
		assert.Contains(t, copies[0].Recurrence, "EXDATE:20261215T090000Z")
	})

	t.Run("invalid stored rule does not fail the week", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.addRule(t, filter.Condition{Field: "size", Op: filter.OpIs, Value: "red"})

		w, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.NoError(t, err, "the user must be able to open the page and fix the rule")
		assert.Equal(t, []brief{{UID: "a@test", Status: StatusShown}}, briefs(w))
		assert.Empty(t, w.Matches)
	})

	t.Run("zero start is the current week in the calendar zone", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		monday := func() time.Time {
			now := time.Now().In(berlin)
			d := now.AddDate(0, 0, -((int(now.Weekday()) + 6) % 7))
			return time.Date(d.Year(), d.Month(), d.Day(), 0, 0, 0, 0, berlin)
		}
		before := monday()
		w, err := e.syncer.Week(t.Context(), e.m.ID, time.Time{})
		after := monday()
		require.NoError(t, err)
		assert.True(t, w.From.Equal(before) || w.From.Equal(after), "got %s, want %s", w.From, before)
	})

	t.Run("empty week", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), series), "")
		e.addRule(t, title("a@"))

		w, err := e.syncer.Week(t.Context(), e.m.ID, time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC))
		require.NoError(t, err)
		assert.Empty(t, w.Occurrences)
		assert.Empty(t, w.Matches)
	})

	t.Run("returns while a sync holds the mutex", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.syncer.mu.Lock()
		defer e.syncer.mu.Unlock()

		done := make(chan error, 1)
		go func() {
			_, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
			done <- err
		}()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("week waits for the sync mutex")
		}
	})

	t.Run("concurrent weeks do not write the cached feed", func(t *testing.T) {
		e := newEnv(t)
		// the parser appends EXDATEs one by one, so the slice has spare
		// capacity for the cancelled override's EXDATE
		e.feed.set(vcal(vevent("UID:series@test", "DTSTART;TZID=Europe/Berlin:20261207T100000",
			"DTEND;TZID=Europe/Berlin:20261207T110000", "RRULE:FREQ=DAILY;COUNT=30", "SUMMARY:Series",
			"EXDATE:20261207T090000Z", "EXDATE:20261208T090000Z", "EXDATE:20261209T090000Z"),
			vevent("UID:series@test", "RECURRENCE-ID;TZID=Europe/Berlin:20261215T100000", "STATUS:CANCELLED",
				"DTSTART;TZID=Europe/Berlin:20261215T100000", "DTEND;TZID=Europe/Berlin:20261215T110000")), "")
		_, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.NoError(t, err)

		type result struct {
			w   Week
			err error
		}
		results := make(chan result, 8)
		var wg sync.WaitGroup
		for range cap(results) {
			wg.Go(func() {
				w, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
				results <- result{w: w, err: err}
			})
		}
		wg.Wait() // -race reports a write to the cached EXDATEs
		close(results)
		for r := range results {
			require.NoError(t, r.err)
			assert.Len(t, r.w.Occurrences, 6, "the cancelled one is excluded")
		}
	})

	t.Run("fetch error is returned without the url", func(t *testing.T) {
		e := newEnv(t)
		e.feed.fail(http.StatusInternalServerError)

		_, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.EqualError(t, err, "load feed: fetch feed: unexpected status 500")
		assert.NotContains(t, err.Error(), "private-feed-token")
	})
}

func TestSyncer_Feed_Cache(t *testing.T) {
	t.Run("hit within the ttl, refetch after", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), `"v1"`)

		f, err := e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		assert.Equal(t, "Europe/Berlin", f.loc.String())
		require.Len(t, f.masters, 1)

		e.feed.set(vcal(single("a@test"), single("b@test")), `"v1"`)
		f, err = e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		assert.Len(t, f.masters, 1, "cached")
		assert.Equal(t, 1, e.feed.requestCount())

		e.syncer.feeds[e.m.ID] = cachedFeed{expires: time.Now().Add(-time.Second)}
		f, err = e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		assert.Len(t, f.masters, 2, "fetched again")
		assert.Equal(t, 2, e.feed.requestCount())
		assert.Zero(t, e.feed.notModifiedCount(), "fetched without validators")
	})

	t.Run("failed fetch is not cached", func(t *testing.T) {
		e := newEnv(t)
		e.feed.fail(http.StatusInternalServerError)
		_, err := e.syncer.feed(t.Context(), e.m.ID)
		require.Error(t, err)
		assert.NotContains(t, e.syncer.feeds, e.m.ID)

		e.feed.set(vcal(single("a@test")), "")
		f, err := e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		assert.Len(t, f.masters, 1)
		assert.Equal(t, 2, e.feed.requestCount(), "fetched again")
	})

	t.Run("expired entries dropped on insert", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.syncer.feeds["gone"] = cachedFeed{expires: time.Now().Add(-time.Second)}
		e.syncer.feeds["live"] = cachedFeed{expires: time.Now().Add(time.Minute)}

		_, err := e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{e.m.ID, "live"}, lo.Keys(e.syncer.feeds))
	})

	t.Run("delete drops the entry", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		_, err := e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		require.Contains(t, e.syncer.feeds, e.m.ID)

		require.NoError(t, e.syncer.Delete(t.Context(), e.m.ID))
		assert.NotContains(t, e.syncer.feeds, e.m.ID)
	})
}

func TestSyncer_Preview(t *testing.T) {
	from := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	to := from.AddDate(0, 0, 7)
	title := func(s string) filter.Condition {
		return filter.Condition{Field: filter.FieldTitle, Op: filter.OpContains, Value: s}
	}

	tests := []struct {
		name string
		rule filter.Rule
		want []string
	}{
		{name: "any", rule: filter.Rule{Match: filter.MatchAny, Conditions: []filter.Condition{title("a@"), title("Moved")}},
			want: []string{"Moved", "a@test"}},
		{name: "all", rule: filter.Rule{Match: filter.MatchAll, Conditions: []filter.Condition{title("a@"), title("Moved")}}},
		{name: "all, both hold", rule: filter.Rule{Match: filter.MatchAll, Conditions: []filter.Condition{title("@test"), title("b@")}},
			want: []string{"b@test"}},
		{name: "hidden by another filter still counts",
			rule: filter.Rule{Match: filter.MatchAll, Conditions: []filter.Condition{title("c@")}}, want: []string{"c@test"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t)
			e.feed.set(vcal(single("a@test"), single("b@test"), single("c@test"), series, seriesOverride), "")
			e.addRule(t, title("c@"))
			e.hide(t, "c@test", "")

			p, err := e.syncer.Preview(t.Context(), e.m.ID, tt.rule, from, to)
			require.NoError(t, err)
			assert.Equal(t, 4, p.Total)
			got := lo.Map(p.Matches, func(in ics.Instance, _ int) string { return in.Event.Summary })
			if len(tt.want) == 0 {
				assert.Empty(t, got)
				return
			}
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestWeekStart(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	require.NoError(t, err)
	tests := map[string]struct {
		in   time.Time
		want string
	}{
		"monday":          {in: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC), want: "2026-12-14"},
		"sunday":          {in: time.Date(2026, 12, 20, 23, 59, 0, 0, time.UTC), want: "2026-12-14"},
		"across the year": {in: time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC), want: "2026-12-28"},
		// Sunday 23:30 UTC; the date in its own zone counts
		"monday in berlin":    {in: time.Date(2026, 12, 14, 0, 30, 0, 0, berlin), want: "2026-12-14"},
		"across a DST change": {in: time.Date(2026, 3, 29, 12, 0, 0, 0, berlin), want: "2026-03-23"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got := WeekStart(tt.in)
			assert.Equal(t, tt.want, got.Format(time.DateOnly))
			assert.Equal(t, tt.in.Location(), got.Location())
			assert.Zero(t, got.Hour()*60+got.Minute())
		})
	}
}
