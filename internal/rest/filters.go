package rest

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/samber/lo"

	"github.com/Semior001/calsync/internal/filter"
	"github.com/Semior001/calsync/internal/mirror"
	"github.com/Semior001/calsync/internal/store"
)

// actions of the week form
const (
	actionHide   = "hide"   // hide the selected occurrences
	actionSeries = "series" // hide the whole series of each
	actionUnhide = "unhide"
)

// filtersPage is the data of the filters page of one mapping.
type filtersPage struct {
	ID, Host, CalendarName string
	Rules                  []ruleRow
	Week, Prev, Next       string // Monday of the shown, previous and next week, YYYY-MM-DD
	Label                  string // the shown week, "21 - 27 Dec 2026"
	LastSync               string // "14:05", or "18 Dec 2026 14:05" before today; empty when never synced
	SyncError              string // failure of the last sync, empty after a successful one
	Error                  string // why the week could not be loaded
	Busy                   bool   // the sync queue was full after a hide
	Skipped                int    // imported details left out, their events not in the feed
	Grid                   weekGrid
}

// ruleRow is the summary of one rule.
type ruleRow struct {
	ID, Name, Summary string
	Enabled           bool
	Matches           int
	Counted           bool // Matches is known: the week loaded
}

// filters renders the rules and the week view of a mapping.
func (s *Server) filters(w http.ResponseWriter, r *http.Request, sess session) {
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	fp, err := s.filtersPage(r.Context(), m, r.URL.Query().Get("week"))
	if err != nil {
		s.internalError(w, r, "load filters page", err)
		return
	}
	// a rule save sends the browser here with busy=1 when the queue was full
	fp.Busy = r.URL.Query().Get("busy") == "1"
	// an import sends the number of details it left out
	if n, err := strconv.Atoi(r.URL.Query().Get("skipped")); err == nil && n > 0 {
		fp.Skipped = n
	}
	s.render(w, r, http.StatusOK, "layout", page{
		User: sess.Email, CSRF: s.csrfToken(sess), Version: s.Version, Filters: &fp,
	})
}

// hides applies the action of the week form to the selected events,
// triggers a sync and renders the week again. Each event value is
// "uid|key", see parseEvent.
func (s *Server) hides(w http.ResponseWriter, r *http.Request, sess session) {
	ctx := r.Context()
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	var apply func(h filter.Hide) error
	switch r.PostForm.Get("action") {
	case actionHide:
		apply = func(h filter.Hide) error { return s.Store.Hide(ctx, m.ID, h) }
	case actionSeries:
		apply = func(h filter.Hide) error { return s.Store.Hide(ctx, m.ID, filter.Hide{UID: h.UID}) }
	case actionUnhide:
		apply = func(h filter.Hide) error {
			// an event selected with hidden ones may have no hide
			if err := s.Store.Unhide(ctx, m.ID, h); !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			return nil
		}
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	hs := make([]filter.Hide, 0, len(r.PostForm["event"]))
	for _, v := range r.PostForm["event"] {
		h, ok := parseEvent(v)
		if !ok {
			http.Error(w, "bad event", http.StatusBadRequest)
			return
		}
		hs = append(hs, h)
	}

	for _, h := range hs {
		if err := apply(h); err != nil {
			s.internalError(w, r, "write hide", err)
			return
		}
	}

	// before the page, which may wait for a feed fetch or fail
	busy := len(hs) > 0 && !s.Syncer.Trigger(m.ID)
	fp, err := s.filtersPage(ctx, m, r.URL.Query().Get("week"))
	if err != nil {
		s.internalError(w, r, "load week", err)
		return
	}
	fp.Busy = busy
	s.render(w, r, http.StatusOK, "week", fp)
}

// parseEvent splits the "uid|key" value of a week event; a key never
// holds "|", a UID may. It reports false for a value with no UID.
func parseEvent(v string) (filter.Hide, bool) {
	i := strings.LastIndex(v, "|")
	if i <= 0 {
		return filter.Hide{}, false
	}
	return filter.Hide{UID: v[:i], Key: v[i+1:]}, true
}

// filtersPage loads the rules and the week of the week param of m, a
// YYYY-MM-DD date moved to its Monday; any other param is the current week
// in the calendar zone. A feed that cannot be loaded leaves the rules and
// sets the page error in place of the week.
func (s *Server) filtersPage(ctx context.Context, m store.Mapping, week string) (filtersPage, error) {
	rules, err := s.Store.Rules(ctx, m.ID)
	if err != nil {
		return filtersPage{}, fmt.Errorf("load rules: %w", err)
	}

	var monday time.Time // zero: Week takes the current week
	if d, perr := time.Parse(time.DateOnly, week); perr == nil {
		monday = mirror.WeekStart(d)
	}
	wk, err := s.Syncer.Week(ctx, m.ID, monday)
	switch {
	case err == nil:
		monday = wk.From
	case monday.IsZero():
		// the calendar zone is unknown without the week
		monday = mirror.WeekStart(time.Now().UTC())
	}
	fp := filtersPage{
		ID: m.ID, Host: feedHost(m), CalendarName: m.CalendarName,
		Week:  monday.Format(time.DateOnly),
		Prev:  monday.AddDate(0, 0, -7).Format(time.DateOnly),
		Next:  monday.AddDate(0, 0, 7).Format(time.DateOnly),
		Label: weekLabel(monday),
	}
	if !m.LastSync.IsZero() {
		// the week shows the feed of the last sync, so the time tells
		// the user how fresh it is; the stored zone keeps it in the
		// calendar zone also when the week failed
		loc := monday.Location()
		if m.CalendarTZ != "" {
			l, lerr := time.LoadLocation(m.CalendarTZ)
			switch {
			case lerr != nil:
				slog.WarnContext(ctx, "load calendar time zone", "mapping", m.ID, "tz", m.CalendarTZ, "error", lerr)
			default:
				loc = l
			}
		}
		fp.LastSync = lastSyncLabel(m.LastSync.In(loc), time.Now())
	}
	// sync stores the body before apply, so after a failed apply the week
	// is newer than the last sync time
	fp.SyncError = m.LastError
	if err != nil {
		slog.WarnContext(ctx, "load week", "mapping", m.ID, "error", err)
		fp.Error = feedError(err)
	}
	fp.Rules = lo.Map(rules, func(rl filter.Rule, _ int) ruleRow {
		return ruleRow{ID: rl.ID, Name: rl.Name, Summary: ruleSummary(rl), Enabled: rl.Enabled,
			Matches: wk.Matches[rl.ID], Counted: err == nil}
	})
	if err == nil {
		fp.Grid = newWeekGrid(wk, m.ID)
	}
	return fp, nil
}

// lastSyncLabel is the time of at, with the date when at is not on the
// day of now in the zone of at.
func lastSyncLabel(at, now time.Time) string {
	now = now.In(at.Location())
	if at.Year() == now.Year() && at.YearDay() == now.YearDay() {
		return at.Format("15:04")
	}
	return at.Format("2 Jan 2006 15:04")
}

// feedError is the page text for an error of the week or the preview;
// mirror errors carry no feed URL.
func feedError(err error) string {
	if errors.Is(err, mirror.ErrAccessRevoked) {
		return mirror.MsgAccessRevoked
	}
	return "Could not load the feed: " + err.Error()
}
