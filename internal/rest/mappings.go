package rest

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/samber/lo"

	"github.com/Semior001/calsync/internal/gcal"
	"github.com/Semior001/calsync/internal/mirror"
	"github.com/Semior001/calsync/internal/redact"
	"github.com/Semior001/calsync/internal/store"
)

// newCalendar is the calendar form value asking to create a calendar.
const newCalendar = "new"

// msgNoClient is the form error when the user's Calendar client cannot be
// built, mostly a revoked refresh token.
const msgNoClient = "Could not reach Google Calendar, sign in again."

//go:embed web
var webFS embed.FS

var pages = template.Must(template.ParseFS(webFS, "web/*.html"))

// page is the data of the full page.
type page struct {
	User, CSRF, Version string
	Rows                []row
	Filters             *filtersPage // set on the filters page of a mapping
	Rule                *rulePage    // set on the rule builder
}

// row is the data of one mapping row.
type row struct {
	ID, Host, CalendarName, LastError, Note string
	LastSync                                string // relative time, "never" when never synced
	LastSyncAt                              string // exact UTC time, empty when never synced
	Pending                                 bool
	Busy                                    bool   // the sync queue was full
	Error                                   string // failure of the last action on the row
	Rules                                   int    // rule count for the Filters badge
}

// form is the data of the add-mapping form.
type form struct {
	URL, Calendar, Name, Error string
	Calendars                  []formCalendar
}

type formCalendar struct {
	ID, Name                string
	Primary, Used, Selected bool
}

// index renders the mappings of the signed-in user, or the login page.
func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	p := page{Version: s.Version}
	sess, ok := s.session(r)
	if !ok {
		s.render(w, r, http.StatusOK, "layout", p)
		return
	}

	ms, err := s.Store.UserMappings(r.Context(), sess.Email)
	if err != nil {
		s.internalError(w, r, "list user mappings", err)
		return
	}
	p.User, p.CSRF = sess.Email, s.csrfToken(sess)
	p.Rows = lo.Map(ms, func(m store.Mapping, _ int) row { return s.row(r.Context(), m) })
	s.render(w, r, http.StatusOK, "layout", p)
}

// newForm renders the add-mapping form.
func (s *Server) newForm(w http.ResponseWriter, r *http.Request, sess session) {
	f := form{Calendar: newCalendar}
	gc, ok := s.formClient(w, r, sess, f)
	if !ok {
		return
	}
	s.render(w, r, http.StatusOK, "new", s.form(r.Context(), gc, f))
}

// formClient makes the user's Calendar client for the add-mapping form. On
// failure it renders f with the error and returns false.
func (s *Server) formClient(w http.ResponseWriter, r *http.Request, sess session, f form) (*gcal.Client, bool) {
	gc, err := s.Syncer.Calendar(r.Context(), sess.Email)
	if err != nil {
		slog.WarnContext(r.Context(), "calendar client", "error", err)
		f.Error = msgNoClient
		s.render(w, r, http.StatusOK, "new", f)
		return nil, false
	}
	return gc, true
}

// createMapping validates the form, creates the calendar when asked,
// stores the mapping, triggers its first sync and returns its row.
func (s *Server) createMapping(w http.ResponseWriter, r *http.Request, sess session) {
	ctx := r.Context()
	f := form{
		URL:      strings.TrimSpace(r.PostFormValue("url")),
		Calendar: r.PostFormValue("calendar"),
		Name:     strings.TrimSpace(r.PostFormValue("calendar_name")),
	}
	gc, ok := s.formClient(w, r, sess, f)
	if !ok {
		return
	}
	// the calendars of the form are listed once, here or by fail
	listed := false
	fail := func(msg string) {
		f.Error = msg
		if !listed {
			f = s.form(ctx, gc, f)
		}
		s.render(w, r, http.StatusOK, "new", f)
	}

	u, err := url.Parse(f.URL)
	if err != nil || u.Host == "" || !lo.Contains([]string{"http", "https", "webcal"}, strings.ToLower(u.Scheme)) {
		fail("Feed URL must be an http, https or webcal URL.")
		return
	}
	if f.Calendar == newCalendar && f.Name == "" {
		fail("Enter a name for the new calendar.")
		return
	}

	if f.Calendar != newCalendar {
		// the chosen calendar must be one the form offers
		if f, listed = s.form(ctx, gc, f), true; f.Error != "" {
			s.render(w, r, http.StatusOK, "new", f)
			return
		}
	}

	cal, msg := s.pickCalendar(ctx, gc, f)
	if msg != "" {
		fail(msg)
		return
	}

	m, err := s.Store.CreateMapping(ctx, store.Mapping{
		UserEmail: sess.Email, ICSURL: redact.Secret(f.URL), CalendarID: cal.ID, CalendarName: cal.Name,
	})
	if err != nil && f.Calendar == newCalendar {
		// the calendar was made for this feed only, do not leave it behind
		if derr := gc.DeleteCalendar(context.WithoutCancel(ctx), cal.ID); derr != nil {
			slog.WarnContext(ctx, "delete calendar of unsaved feed", "calendar", cal.ID, "error", derr)
		}
	}
	if errors.Is(err, store.ErrCalendarTaken) {
		fail("This calendar is already used by another feed, choose another one.")
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "create mapping", "error", err)
		fail("Could not save the feed, try again.")
		return
	}

	// the form container is emptied; the row is appended to the table out of band
	s.render(w, r, http.StatusOK, "created", s.triggeredRow(ctx, m))
}

// pickCalendar returns the calendar chosen in f, creating it when asked;
// an existing calendar is looked up in the listed f.Calendars. A choice
// the user has to change returns the message to show instead.
func (s *Server) pickCalendar(ctx context.Context, gc *gcal.Client, f form) (cal gcal.Calendar, msg string) {
	if f.Calendar == newCalendar {
		// set the zone of the primary calendar, so floating feed times are
		// read in the user's zone whatever Google's default for a new calendar
		tz, err := gc.TimeZone(ctx, "primary")
		if err != nil {
			slog.WarnContext(ctx, "primary calendar time zone", "error", err)
			return gcal.Calendar{}, "Could not create the calendar, try again."
		}
		created, err := gc.CreateCalendar(ctx, f.Name, tz)
		if err != nil {
			slog.WarnContext(ctx, "create calendar", "error", err)
			return gcal.Calendar{}, "Could not create the calendar, try again."
		}
		return created, ""
	}

	chosen, ok := lo.Find(f.Calendars, func(c formCalendar) bool { return c.ID == f.Calendar })
	if !ok {
		return gcal.Calendar{}, "Choose a calendar you can write to."
	}
	return gcal.Calendar{ID: chosen.ID, Name: chosen.Name}, ""
}

// getMapping renders the row of a mapping.
func (s *Server) getMapping(w http.ResponseWriter, r *http.Request, sess session) {
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	s.render(w, r, http.StatusOK, "row", s.row(r.Context(), m))
}

// syncMapping triggers a sync and renders the row, pending or busy.
func (s *Server) syncMapping(w http.ResponseWriter, r *http.Request, sess session) {
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	s.render(w, r, http.StatusOK, "row", s.triggeredRow(r.Context(), m))
}

// deleteMapping removes the mapping and its events and renders nothing, so
// the row disappears; on failure it renders the row with the error.
func (s *Server) deleteMapping(w http.ResponseWriter, r *http.Request, sess session) {
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	if err := s.Syncer.Delete(r.Context(), m.ID); err != nil {
		slog.WarnContext(r.Context(), "delete mapping", "mapping", m.ID, "error", err)
		rw := s.row(r.Context(), m)
		rw.Error = "Could not delete the imported events, try again."
		if errors.Is(err, mirror.ErrAccessRevoked) {
			rw.Error = mirror.MsgAccessRevoked + " to delete."
		}
		s.render(w, r, http.StatusOK, "row", rw)
	}
}

// ownMapping loads the mapping of the path's ID; a missing mapping or one
// of another user is answered with 404.
func (s *Server) ownMapping(w http.ResponseWriter, r *http.Request, sess session) (store.Mapping, bool) {
	m, err := s.Store.Mapping(r.Context(), r.PathValue("id"))
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !strings.EqualFold(m.UserEmail, sess.Email)) {
		http.NotFound(w, r)
		return store.Mapping{}, false
	}
	if err != nil {
		s.internalError(w, r, "load mapping", err)
		return store.Mapping{}, false
	}
	return m, true
}

// form fills f with the user's writable calendars, marking those already
// used by a mapping. A failure is shown as the form error.
func (s *Server) form(ctx context.Context, gc *gcal.Client, f form) form {
	cals, err := gc.Calendars(ctx)
	if err != nil {
		slog.WarnContext(ctx, "list calendars", "error", err)
		f.Error = "Could not load your calendars, try again."
		return f
	}
	ms, err := s.Store.AllMappings(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "list mappings", "error", err)
		f.Error = "Could not load your feeds, try again."
		return f
	}

	used := lo.SliceToMap(ms, func(m store.Mapping) (string, bool) { return m.CalendarID, true })
	f.Calendars = lo.Map(cals, func(c gcal.Calendar, _ int) formCalendar {
		return formCalendar{ID: c.ID, Name: c.Name, Primary: c.Primary, Used: used[c.ID], Selected: c.ID == f.Calendar}
	})
	return f
}

// row makes the row data of m. A failure to count the rules only drops the
// badge, so the row still renders.
func (s *Server) row(ctx context.Context, m store.Mapping) row {
	rw := row{ID: m.ID, Host: feedHost(m), CalendarName: m.CalendarName, LastSync: "never", LastError: m.LastError,
		Note: m.Note, Pending: s.Syncer.Pending(m.ID)}
	rules, err := s.Store.Rules(ctx, m.ID)
	if err != nil {
		slog.WarnContext(ctx, "count rules", "mapping", m.ID, "error", err)
	}
	rw.Rules = len(rules)
	if !m.LastSync.IsZero() {
		rw.LastSync = ago(m.LastSync, time.Now())
		rw.LastSyncAt = m.LastSync.UTC().Format(time.DateTime + " UTC")
	}
	return rw
}

// feedHost is the host of m's feed; the feed is shown by host only, since
// the URL often carries a secret token.
func feedHost(m store.Mapping) string {
	u, err := url.Parse(string(m.ICSURL))
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// ago tells how long before now t was, in the coarsest unit that fits;
// a t after now is "just now".
func ago(t, now time.Time) string {
	const day = 24 * time.Hour
	d := now.Sub(t)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", d/time.Minute)
	case d < day:
		return fmt.Sprintf("%d h ago", d/time.Hour)
	case d < 2*day:
		return "1 day ago"
	default:
		return fmt.Sprintf("%d days ago", d/day)
	}
}

// triggeredRow triggers a sync of m and makes its row, pending or busy.
func (s *Server) triggeredRow(ctx context.Context, m store.Mapping) row {
	rw := s.row(ctx, m)
	rw.Pending = s.Syncer.Trigger(m.ID)
	rw.Busy = !rw.Pending
	return rw
}

// render executes the named template as an HTML response with status.
func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := pages.ExecuteTemplate(w, name, data); err != nil {
		slog.WarnContext(r.Context(), "render template", "template", name, "error", err)
	}
}

// message renders a page telling the user why sign-in did not go through.
func (s *Server) message(w http.ResponseWriter, r *http.Request, status int, title, text string) {
	s.render(w, r, status, "message", struct{ Title, Text string }{title, text})
}

// internalError logs err under msg and answers 500.
func (s *Server) internalError(w http.ResponseWriter, r *http.Request, msg string, err error) {
	slog.ErrorContext(r.Context(), msg, "error", err)
	http.Error(w, "internal error", http.StatusInternalServerError)
}
