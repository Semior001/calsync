package mirror

import (
	"database/sql"
	"fmt"
	"net/http"
	"strings"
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

	busy := vevent("UID:busy@test", "DTSTART:20261216T090000Z", "DTEND:20261216T100000Z", "SUMMARY:Busy")
	busySeries := vevent("UID:series@test", "DTSTART;TZID=Europe/Berlin:20261207T100000",
		"DTEND;TZID=Europe/Berlin:20261207T110000", "RRULE:FREQ=WEEKLY;COUNT=4", "SUMMARY:Busy")
	byUID := func(w Week) map[string]Occurrence {
		return lo.KeyBy(w.Occurrences, func(o Occurrence) string { return o.UID })
	}

	t.Run("user details fill the title and mark the occurrence", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(busy, busySeries, single("a@test")), "")
		e.detail(t, filter.Detail{UID: "busy@test", Summary: "Lunch"})
		e.detail(t, filter.Detail{UID: "series@test", Key: "2026-12-21T09:00:00Z", Summary: "Retro"})

		w, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.NoError(t, err)
		got := byUID(w)
		require.Len(t, got, 3)
		assert.Equal(t, Occurrence{UID: "busy@test", Title: "Lunch", Start: got["busy@test"].Start,
			End: got["busy@test"].End, Status: StatusShown, Details: true}, got["busy@test"])
		assert.Equal(t, "Busy", got["series@test"].Title)
		assert.False(t, got["series@test"].Details, "the detail is for another occurrence")
		assert.False(t, got["a@test"].Details)

		w, err = e.syncer.Week(t.Context(), e.m.ID, day(21))
		require.NoError(t, err)
		require.Len(t, w.Occurrences, 1)
		o := w.Occurrences[0]
		assert.Equal(t, "2026-12-21T09:00:00Z", o.Key)
		assert.Equal(t, "Retro", o.Title)
		assert.True(t, o.Details)
		assert.Equal(t, StatusShown, o.Status)
		assert.Equal(t, time.Date(2026, 12, 21, 10, 0, 0, 0, berlin), o.Start)
		assert.Equal(t, time.Date(2026, 12, 21, 11, 0, 0, 0, berlin), o.End)
	})

	t.Run("series detail marks every occurrence", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(busySeries), "")
		e.detail(t, filter.Detail{UID: "series@test", Summary: "Standup"})
		e.detail(t, filter.Detail{UID: "series@test", Key: "2026-12-14T09:00:00Z", Summary: "Retro"})

		for d, want := range map[int]string{7: "Standup", 14: "Retro", 21: "Standup"} {
			w, err := e.syncer.Week(t.Context(), e.m.ID, day(d))
			require.NoError(t, err)
			require.Len(t, w.Occurrences, 1, "week of %d", d)
			assert.Equal(t, want, w.Occurrences[0].Title, "week of %d", d)
			assert.True(t, w.Occurrences[0].Details, "week of %d", d)
		}
	})

	t.Run("marker on manually hidden occurrences", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(busySeries), "")
		e.detail(t, filter.Detail{UID: "series@test", Key: "2026-12-21T09:00:00Z", Summary: "Retro"})
		e.hide(t, "series@test", "2026-12-21T09:00:00Z")

		w, err := e.syncer.Week(t.Context(), e.m.ID, day(21))
		require.NoError(t, err)
		require.Len(t, w.Occurrences, 1)
		o := w.Occurrences[0]
		assert.Equal(t, StatusManual, o.Status)
		assert.Equal(t, "2026-12-21T09:00:00Z", o.Key)
		assert.True(t, o.Details)

		e = newEnv(t)
		e.feed.set(vcal(busySeries), "")
		e.detail(t, filter.Detail{UID: "series@test", Summary: "Standup"})
		e.hide(t, "series@test", "")

		w, err = e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.NoError(t, err)
		require.Len(t, w.Occurrences, 1)
		o = w.Occurrences[0]
		assert.Equal(t, StatusManual, o.Status)
		assert.Empty(t, o.Key, "the key of the series hide")
		assert.True(t, o.Details)
	})

	t.Run("marker for an occurrence detail on a feed override", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(series, seriesOverride), "")
		e.detail(t, filter.Detail{UID: "series@test", Key: "2026-12-14T09:00:00Z", Location: "Room 1"})

		w, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.NoError(t, err)
		require.Len(t, w.Occurrences, 1)
		assert.Equal(t, "Moved", w.Occurrences[0].Title, "the feed title is real, so it stays")
		assert.True(t, w.Occurrences[0].Details)

		w, err = e.syncer.Week(t.Context(), e.m.ID, day(21))
		require.NoError(t, err)
		require.Len(t, w.Occurrences, 1)
		assert.False(t, w.Occurrences[0].Details, "only the occurrence of the detail")
	})

	t.Run("rules match the user title", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(busy, single("a@test")), "")
		e.detail(t, filter.Detail{UID: "busy@test", Summary: "Lunch"})
		r := e.addRule(t, title("lunch"))
		busyRule := e.addRule(t, title("Busy"))

		w, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.NoError(t, err)
		assert.Equal(t, map[string]int{r.ID: 1}, w.Matches)
		assert.NotContains(t, w.Matches, busyRule.ID, "the feed title does not match")
		o := byUID(w)["busy@test"]
		assert.Equal(t, StatusRule, o.Status)
		assert.Equal(t, "Lunch", o.Title)
		assert.True(t, o.Details, "a rule-hidden occurrence keeps its marker")

		e.sync(t)
		assert.Empty(t, e.copies("busy@test"), "sync hides what the week marks")
		assert.Len(t, e.copies("a@test"), 1)
	})

	t.Run("cached feed unchanged by details", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(busy, busySeries), "")
		e.detail(t, filter.Detail{UID: "busy@test", Summary: "Lunch", Description: "with Bob"})
		e.detail(t, filter.Detail{UID: "series@test", Key: "2026-12-21T09:00:00Z", Summary: "Retro"})

		for range 2 {
			w, err := e.syncer.Week(t.Context(), e.m.ID, day(21))
			require.NoError(t, err)
			require.Len(t, w.Occurrences, 1, "the synthesized override is not added twice")
			assert.Equal(t, "Retro", w.Occurrences[0].Title)
		}

		f, err := e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		require.Equal(t, 1, e.feed.requestCount(), "cached")
		assert.Empty(t, f.overrides, "no synthesized override in the cache")
		require.Len(t, f.masters, 2)
		for _, m := range f.masters {
			assert.Equal(t, "Busy", m.Summary, m.UID)
			assert.Empty(t, m.Description, m.UID)
		}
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

	for _, stored := range []bool{false, true} {
		t.Run(fmt.Sprintf("concurrent weeks do not write the cached feed, stored %t", stored), func(t *testing.T) {
			e := newEnv(t)
			// the parser appends EXDATEs one by one, so the slice has spare
			// capacity for the cancelled override's EXDATE
			e.feed.set(vcal(vevent("UID:series@test", "DTSTART;TZID=Europe/Berlin:20261207T100000",
				"DTEND;TZID=Europe/Berlin:20261207T110000", "RRULE:FREQ=DAILY;COUNT=30", "SUMMARY:Series",
				"EXDATE:20261207T090000Z", "EXDATE:20261208T090000Z", "EXDATE:20261209T090000Z"),
				vevent("UID:series@test", "RECURRENCE-ID;TZID=Europe/Berlin:20261215T100000", "STATUS:CANCELLED",
					"DTSTART;TZID=Europe/Berlin:20261215T100000", "DTEND;TZID=Europe/Berlin:20261215T110000")), "")
			if stored {
				e.sync(t)
			}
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
	}

	t.Run("fetch error is returned without the url", func(t *testing.T) {
		e := newEnv(t)
		e.feed.fail(http.StatusInternalServerError)

		_, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.EqualError(t, err, "load feed: fetch feed: unexpected status 500")
		assert.NotContains(t, err.Error(), "private-feed-token")
	})
	t.Run("details store error", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.execDB(t, `ALTER TABLE event_details RENAME TO broken`)

		_, err := e.syncer.Week(t.Context(), e.m.ID, day(14))
		require.Error(t, err)
		assert.True(t, strings.HasPrefix(err.Error(), "load filters: details: "), err.Error())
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
		e.syncer.feeds["stored"] = cachedFeed{hash: "h"}

		_, err := e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		assert.ElementsMatch(t, []string{e.m.ID, "live", "stored"}, lo.Keys(e.syncer.feeds))
	})

	t.Run("stored body: no live fetch and no google call", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), `"v1"`)
		e.sync(t)
		requests, calls := e.feed.requestCount(), len(e.cal.Calls())

		f, err := e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		assert.Equal(t, "Europe/Berlin", f.loc.String())
		require.Len(t, f.masters, 1)
		assert.Zero(t, f.expires, "kept until the hash or zone changes")
		assert.Equal(t, requests, e.feed.requestCount(), "no live fetch")
		assert.Len(t, e.cal.Calls(), calls, "no google call")
	})

	t.Run("after a restart the stored body is read, not fetched", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		m := e.sync(t)
		e.feed.fail(http.StatusInternalServerError)
		requests, calls := e.feed.requestCount(), len(e.cal.Calls())

		restarted := NewSyncer(e.syncer.Config)
		f, err := restarted.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		require.Len(t, f.masters, 1)
		assert.Equal(t, m.ContentHash, f.hash)
		assert.Equal(t, "Europe/Berlin", f.loc.String())
		assert.Equal(t, requests, e.feed.requestCount(), "no live fetch")
		assert.Len(t, e.cal.Calls(), calls, "no google call")
	})

	t.Run("delete removes the stored body", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.sync(t)
		_, err := e.store.FeedBodyHash(t.Context(), e.m.ID)
		require.NoError(t, err)

		require.NoError(t, e.syncer.Delete(t.Context(), e.m.ID))
		_, err = e.store.FeedBodyHash(t.Context(), e.m.ID)
		assert.ErrorIs(t, err, sql.ErrNoRows)
	})

	t.Run("same hash and zone reuse the entry", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		m := e.sync(t)
		_, err := e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		// another body under the same hash shows whether it was read again
		require.NoError(t, e.store.SaveFeedBody(t.Context(), e.m.ID, m.ContentHash,
			[]byte(vcal(single("a@test"), single("b@test")))))

		f, err := e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		assert.Len(t, f.masters, 1, "cached")
	})

	t.Run("new stored hash re-parses", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.sync(t)
		_, err := e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)

		e.feed.set(vcal(single("a@test"), single("b@test")), "")
		m := e.sync(t)
		f, err := e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		assert.Len(t, f.masters, 2)
		assert.Equal(t, m.ContentHash, f.hash)
	})

	t.Run("changed zone with the same hash re-parses", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.sync(t)
		f, err := e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		require.Equal(t, "Europe/Berlin", f.loc.String())

		e.execDB(t, `UPDATE mappings SET calendar_tz = 'Asia/Tokyo'`)
		f, err = e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		assert.Equal(t, "Asia/Tokyo", f.loc.String())
		assert.Equal(t, "Asia/Tokyo", f.tz)
	})

	t.Run("no stored body falls back to the live fetch", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")

		f, err := e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		require.Len(t, f.masters, 1)
		assert.Equal(t, 1, e.feed.requestCount())
		assert.NotZero(t, f.expires, "kept for the ttl")
		assert.Empty(t, f.hash)

		// a sync within the ttl stores a body, which wins over the live entry
		e.feed.set(vcal(single("a@test"), single("b@test")), "")
		m := e.sync(t)
		requests := e.feed.requestCount()
		f, err = e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		assert.Len(t, f.masters, 2)
		assert.Equal(t, m.ContentHash, f.hash)
		assert.Equal(t, requests, e.feed.requestCount(), "no live fetch")
	})

	t.Run("empty zone calls google once per miss, not on a hit", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.sync(t)
		e.execDB(t, `UPDATE mappings SET calendar_tz = ''`)
		zoneCalls := func() int { return lo.Count(e.cal.Calls(), "GET /calendar/v3/calendars/"+calID) }
		before := zoneCalls()

		for range 2 {
			f, err := e.syncer.feed(t.Context(), e.m.ID)
			require.NoError(t, err)
			assert.Equal(t, "Europe/Berlin", f.loc.String())
		}
		assert.Equal(t, before+1, zoneCalls())

		// another miss asks again: the zone is not cached on its own
		require.NoError(t, e.store.SaveFeedBody(t.Context(), e.m.ID, "other",
			[]byte(vcal(single("a@test"), single("b@test")))))
		_, err := e.syncer.feed(t.Context(), e.m.ID)
		require.NoError(t, err)
		assert.Equal(t, before+2, zoneCalls())
	})

	t.Run("invalid stored zone is an error with no google call", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.sync(t)
		e.execDB(t, `UPDATE mappings SET calendar_tz = 'Nowhere/Land'`)
		calls := len(e.cal.Calls())

		_, err := e.syncer.feed(t.Context(), e.m.ID)
		require.ErrorContains(t, err, `calendar location: load calendar time zone "Nowhere/Land"`)
		assert.Len(t, e.cal.Calls(), calls, "no google call")
		assert.NotContains(t, e.syncer.feeds, e.m.ID)
	})

	t.Run("failed body hash read is an error", func(t *testing.T) {
		e := newEnv(t)
		e.execDB(t, `DROP TABLE feed_bodies`)

		_, err := e.syncer.feed(t.Context(), e.m.ID)
		require.ErrorContains(t, err, "load feed body hash: ")
	})

	t.Run("stored body that does not parse is an error", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		m := e.sync(t)
		require.NoError(t, e.store.SaveFeedBody(t.Context(), e.m.ID, m.ContentHash,
			[]byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:x@test\r\nDTSTART:bogus\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")))

		_, err := e.syncer.feed(t.Context(), e.m.ID)
		require.ErrorContains(t, err, "parse stored feed: ")
		assert.NotContains(t, e.syncer.feeds, e.m.ID)
	})

	t.Run("corrupt stored body is an error", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.sync(t)
		e.execDB(t, `UPDATE feed_bodies SET body = x'00'`)

		_, err := e.syncer.feed(t.Context(), e.m.ID)
		require.ErrorContains(t, err, "load feed body: ")
		assert.NotContains(t, e.syncer.feeds, e.m.ID)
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
	t.Run("stored body: no live fetch and no google call", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test"), single("b@test")), "")
		e.sync(t)
		e.feed.fail(http.StatusInternalServerError)
		requests, calls := e.feed.requestCount(), len(e.cal.Calls())

		p, err := e.syncer.Preview(t.Context(), e.m.ID,
			filter.Rule{Match: filter.MatchAll, Conditions: []filter.Condition{title("b@")}}, from, to)
		require.NoError(t, err)
		assert.Equal(t, 2, p.Total)
		require.Len(t, p.Matches, 1)
		assert.Equal(t, "b@test", p.Matches[0].Event.Summary)
		assert.Equal(t, requests, e.feed.requestCount(), "no live fetch")
		assert.Len(t, e.cal.Calls(), calls, "no google call")
	})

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

func TestSyncer_Preview_Details(t *testing.T) {
	e := newEnv(t)
	e.feed.set(vcal(vevent("UID:busy@test", "DTSTART:20261216T090000Z", "DTEND:20261216T100000Z", "SUMMARY:Busy"),
		single("a@test")), "")
	e.detail(t, filter.Detail{UID: "busy@test", Summary: "Lunch"})
	from := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)

	p, err := e.syncer.Preview(t.Context(), e.m.ID, filter.Rule{Match: filter.MatchAll,
		Conditions: []filter.Condition{{Field: filter.FieldTitle, Op: filter.OpContains, Value: "lunch"}}},
		from, from.AddDate(0, 0, 7))
	require.NoError(t, err)
	assert.Equal(t, 2, p.Total)
	require.Len(t, p.Matches, 1)
	assert.Equal(t, "busy@test", p.Matches[0].Event.UID)
	assert.Equal(t, "Lunch", p.Matches[0].Event.Summary)

	e.execDB(t, `ALTER TABLE event_details RENAME TO broken`)
	_, err = e.syncer.Preview(t.Context(), e.m.ID, filter.Rule{Match: filter.MatchAll,
		Conditions: []filter.Condition{{Field: filter.FieldTitle, Op: filter.OpContains, Value: "lunch"}}},
		from, from.AddDate(0, 0, 7))
	require.Error(t, err)
	assert.True(t, strings.HasPrefix(err.Error(), "load details: "), err.Error())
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

func TestSyncer_FeedEvent(t *testing.T) {
	e := newEnv(t)
	e.feed.set(vcal(single("a@test"), series, seriesOverride), "")
	e.detail(t, filter.Detail{UID: "series@test", Summary: "Mine"})

	tests := map[string]struct {
		uid, key    string
		wantOK      bool
		wantSummary string
		wantRecur   string // RecurrenceID.Time in UTC, empty for none
	}{
		"single":                 {uid: "a@test", wantOK: true, wantSummary: "a@test"},
		"master":                 {uid: "series@test", wantOK: true, wantSummary: "Series"},
		"override in the feed":   {uid: "series@test", key: "2026-12-14T09:00:00Z", wantOK: true, wantSummary: "Moved", wantRecur: "2026-12-14T09:00:00Z"},
		"occurrence of a series": {uid: "series@test", key: "2026-12-21T09:00:00Z", wantOK: true, wantSummary: "Series", wantRecur: "2026-12-21T09:00:00Z"},
		"not an instance":        {uid: "series@test", key: "2026-12-22T09:00:00Z"},
		"key of a single event":  {uid: "a@test", key: "2026-12-16T09:00:00Z"},
		"missing uid":            {uid: "missing@test"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			ev, ok, err := e.syncer.FeedEvent(t.Context(), e.m.ID, tt.uid, tt.key)
			require.NoError(t, err)
			require.Equal(t, tt.wantOK, ok)
			if !ok {
				return
			}
			assert.Equal(t, tt.wantSummary, ev.Summary, "the raw feed event, no details")
			if tt.wantRecur == "" {
				assert.Nil(t, ev.RecurrenceID)
				return
			}
			require.NotNil(t, ev.RecurrenceID)
			assert.Equal(t, tt.wantRecur, ev.RecurrenceID.Time.UTC().Format(time.RFC3339))
		})
	}

	t.Run("stored body: the feed of the week view, no live fetch", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(single("a@test")), "")
		e.sync(t)
		e.feed.set(vcal(single("b@test")), "")
		requests, calls := e.feed.requestCount(), len(e.cal.Calls())

		ev, ok, err := e.syncer.FeedEvent(t.Context(), e.m.ID, "a@test", "")
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "a@test", ev.Summary)
		_, ok, err = e.syncer.FeedEvent(t.Context(), e.m.ID, "b@test", "")
		require.NoError(t, err)
		assert.False(t, ok, "not synced yet, so not in the week view either")
		assert.Equal(t, requests, e.feed.requestCount(), "no live fetch")
		assert.Len(t, e.cal.Calls(), calls, "no google call")
	})

	t.Run("fetch error", func(t *testing.T) {
		e := newEnv(t)
		e.feed.fail(http.StatusInternalServerError)
		_, _, err := e.syncer.FeedEvent(t.Context(), e.m.ID, "a@test", "")
		require.Error(t, err)
		assert.True(t, strings.HasPrefix(err.Error(), "load feed: "), err.Error())
		assert.NotContains(t, err.Error(), feedPath)
	})

	t.Run("occurrence of a series that does not expand", func(t *testing.T) {
		e := newEnv(t)
		e.feed.set(vcal(vevent("UID:bad@test", "DTSTART:20261207T090000Z", "DTEND:20261207T100000Z",
			"RRULE:FREQ=SOMETIMES", "SUMMARY:Busy")), "")
		_, _, err := e.syncer.FeedEvent(t.Context(), e.m.ID, "bad@test", "2026-12-14T09:00:00Z")
		require.Error(t, err)
		assert.True(t, strings.HasPrefix(err.Error(), "build occurrence: "), err.Error())
	})
}

func TestSyncer_DetailedEvent(t *testing.T) {
	e := newEnv(t)
	e.feed.set(vcal(single("a@test"), series, seriesOverride), "")
	ds := []filter.Detail{
		{UID: "series@test", Location: "Room 1", Description: "series"},
		{UID: "series@test", Key: "2026-12-21T09:00:00Z", Description: "occurrence"},
		{UID: "series@test", Key: "2026-12-28T09:00:00Z", Location: "other occurrence"},
		{UID: "a@test", Location: "other event"},
	}

	t.Run("master gets the series detail", func(t *testing.T) {
		feed, got, ok, err := e.syncer.DetailedEvent(t.Context(), e.m.ID, "series@test", "", ds)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Empty(t, feed.Location, "the feed event stays raw")
		assert.Equal(t, "Room 1", got.Location)
		assert.Equal(t, "series", got.Description)
		assert.Nil(t, got.RecurrenceID)
	})
	t.Run("occurrence merges its detail over the series", func(t *testing.T) {
		feed, got, ok, err := e.syncer.DetailedEvent(t.Context(), e.m.ID, "series@test", "2026-12-21T09:00:00Z", ds)
		require.NoError(t, err)
		require.True(t, ok)
		require.NotNil(t, feed.RecurrenceID)
		assert.Equal(t, "Room 1", got.Location)
		assert.Equal(t, "occurrence", got.Description)
		require.NotNil(t, got.RecurrenceID)
		assert.Equal(t, "2026-12-21T09:00:00Z", got.RecurrenceID.Time.UTC().Format(time.RFC3339))
	})
	t.Run("override in the feed", func(t *testing.T) {
		_, got, ok, err := e.syncer.DetailedEvent(t.Context(), e.m.ID, "series@test", "2026-12-14T09:00:00Z", ds)
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, "Moved", got.Summary)
		assert.Equal(t, "Room 1", got.Location)
	})
	t.Run("missing event", func(t *testing.T) {
		_, _, ok, err := e.syncer.DetailedEvent(t.Context(), e.m.ID, "missing@test", "", ds)
		require.NoError(t, err)
		assert.False(t, ok)
	})
	t.Run("fetch error", func(t *testing.T) {
		e := newEnv(t)
		e.feed.fail(http.StatusInternalServerError)
		_, _, _, err := e.syncer.DetailedEvent(t.Context(), e.m.ID, "a@test", "", nil)
		require.Error(t, err)
		assert.True(t, strings.HasPrefix(err.Error(), "load feed: "), err.Error())
	})
}
