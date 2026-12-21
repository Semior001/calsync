package rest

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/samber/lo"

	"github.com/Semior001/calsync/internal/filter"
	"github.com/Semior001/calsync/internal/ics"
	"github.com/Semior001/calsync/internal/store"
)

// errEventGone is the form error for an event the feed no longer has.
const errEventGone = "This event is no longer in the feed."

// scopes of the details form
const (
	scopeOccurrence = "occurrence" // the detail of one occurrence
	scopeSeries     = "series"     // the detail of the whole series or single event
)

// detailsForm is the data of the details modal of one week event.
type detailsForm struct {
	ID, Week  string
	Event     string // the "uid|key" value of the week event
	Scope     string
	Recurring bool // the event is an occurrence, so it can have its own detail

	Summary, Location, Description string // the inputs

	Feed      *ics.Event // the feed event, nil when it could not be loaded
	Google    *ics.Event // the copy in Google with the details filled in
	FeedError string     // why Feed is nil
	Error     string
}

// detailsModal renders the details modal of the event param of the week
// view, with the stored detail of the scope param. With no scope param,
// an occurrence that has only a series detail opens the series scope, so
// the stored values show.
func (s *Server) detailsModal(w http.ResponseWriter, r *http.Request, sess session) {
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	q := r.URL.Query()
	h, ok := parseEvent(q.Get("event"))
	if !ok {
		http.Error(w, "bad event", http.StatusBadRequest)
		return
	}
	details, err := s.Store.Details(r.Context(), m.ID)
	if err != nil {
		s.internalError(w, r, "load details", err)
		return
	}

	param := q.Get("scope")
	_, occStored := findDetail(details, h.UID, h.Key)
	_, seriesStored := findDetail(details, h.UID, "")
	if param == "" && h.Key != "" && !occStored && seriesStored {
		param = scopeSeries
	}
	scope, ok := detailsScope(param, h.Key)
	if !ok {
		http.Error(w, "bad scope", http.StatusBadRequest)
		return
	}

	f := detailsForm{ID: m.ID, Week: q.Get("week"), Event: q.Get("event"), Scope: scope, Recurring: h.Key != ""}
	d, _ := findDetail(details, h.UID, f.key(h))
	f.Summary, f.Location, f.Description = d.Summary, d.Location, d.Description
	s.detailsPreview(r.Context(), m, h, &f, details)
	s.render(w, r, http.StatusOK, "details", f)
}

// saveDetails stores the detail of the details form, or deletes it when
// every field is empty, triggers a sync and renders the week again. A
// detail that does not validate, or names an event or occurrence the feed
// no longer has, renders the modal again with the error. A feed that
// cannot be loaded does not block the save.
func (s *Server) saveDetails(w http.ResponseWriter, r *http.Request, sess session) {
	ctx := r.Context()
	m, ok := s.ownMapping(w, r, sess)
	if !ok {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	h, ok := parseEvent(r.PostForm.Get("event"))
	if !ok {
		http.Error(w, "bad event", http.StatusBadRequest)
		return
	}
	scope, ok := detailsScope(r.PostForm.Get("scope"), h.Key)
	if !ok {
		http.Error(w, "bad scope", http.StatusBadRequest)
		return
	}

	f := detailsForm{
		ID:        m.ID,
		Week:      r.URL.Query().Get("week"),
		Event:     r.PostForm.Get("event"),
		Scope:     scope,
		Recurring: h.Key != "",
	}
	d := normalDetail(filter.Detail{UID: h.UID, Key: f.key(h), Summary: r.PostForm.Get("summary"),
		Location: r.PostForm.Get("location"), Description: r.PostForm.Get("description")})
	f.Summary, f.Location, f.Description = d.Summary, d.Location, d.Description

	if d.Empty() {
		err := s.Store.DeleteDetail(ctx, m.ID, d)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			s.internalError(w, r, "delete detail", err)
			return
		}
		// with no stored detail nothing changed, so nothing to sync
		s.detailsSaved(w, r, m, err == nil)
		return
	}

	f.Error = s.detailError(ctx, m.ID, d)
	if f.Error != "" {
		stored, err := s.Store.Details(ctx, m.ID)
		if err != nil {
			s.internalError(w, r, "load details", err)
			return
		}
		s.detailsPreview(ctx, m, h, &f, stored)
		s.render(w, r, http.StatusOK, "details", f)
		return
	}
	if err := s.Store.SaveDetail(ctx, m.ID, d); err != nil {
		s.internalError(w, r, "save detail", err)
		return
	}
	s.detailsSaved(w, r, m, true)
}

// normalDetail returns d with its fields trimmed and CRLF turned to LF,
// as the details form and import store it.
func normalDetail(d filter.Detail) filter.Detail {
	d.Summary = strings.TrimSpace(d.Summary)
	d.Location = strings.TrimSpace(d.Location)
	// browsers send textarea newlines as CRLF; Apply joins with LF
	d.Description = strings.TrimSpace(strings.ReplaceAll(d.Description, "\r\n", "\n"))
	return d
}

// msgCheck asks to check the detail field that err of filter.Detail.Validate
// names.
func msgCheck(err error) string {
	return "Check the " + err.Error() + "."
}

// detailError returns why detail d of mapping id cannot be saved, empty
// when it can. A stale week view or a crafted form may name an occurrence
// sync never builds: such a detail would stay stored with no way to open
// it.
func (s *Server) detailError(ctx context.Context, id string, d filter.Detail) string {
	if err := d.Validate(); err != nil {
		return msgCheck(err)
	}
	_, ok, err := s.Syncer.FeedEvent(ctx, id, d.UID, d.Key)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "check detail event", "mapping", id, "error", err)
		return ""
	case !ok:
		return errEventGone
	}
	return ""
}

// detailsSaved triggers a sync of m when changed and renders the week in
// place of the week the modal was opened from, closing the modal.
func (s *Server) detailsSaved(w http.ResponseWriter, r *http.Request, m store.Mapping, changed bool) {
	// before the page, which may wait for a feed fetch or fail
	busy := changed && !s.Syncer.Trigger(m.ID)
	fp, err := s.filtersPage(r.Context(), m, r.URL.Query().Get("week"))
	if err != nil {
		s.internalError(w, r, "load week", err)
		return
	}
	fp.Busy = busy
	// the form targets the modal, so a validation error replaces it
	w.Header().Set("HX-Retarget", "#week")
	w.Header().Set("HX-Reswap", "outerHTML")
	s.render(w, r, http.StatusOK, "details-saved", fp)
}

// detailsPreview fills the feed values of the event h and its copy in
// Google with the form's detail in place of the stored one of its scope.
// A feed that cannot be loaded or has no such event sets f.FeedError.
func (s *Server) detailsPreview(ctx context.Context, m store.Mapping, h filter.Hide, f *detailsForm, stored []filter.Detail) {
	form := filter.Detail{UID: h.UID, Key: f.key(h), Summary: f.Summary, Location: f.Location, Description: f.Description}
	details := append(lo.Reject(stored, func(d filter.Detail, _ int) bool {
		return d.UID == form.UID && d.Key == form.Key
	}), form)
	raw, ev, ok, err := s.Syncer.DetailedEvent(ctx, m.ID, h.UID, h.Key, details)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "load feed event", "mapping", m.ID, "error", err)
		f.FeedError = feedError(err)
		return
	case !ok:
		f.FeedError = errEventGone
		return
	}
	f.Feed, f.Google = &raw, &ev
}

// key is the detail key of the form's scope for the week event h.
func (f detailsForm) key(h filter.Hide) string {
	if f.Scope == scopeSeries {
		return ""
	}
	return h.Key
}

// ScopeURL is the URL of the modal of the form's event with scope.
func (f detailsForm) ScopeURL(scope string) string {
	return detailsURL(f.ID, f.Week, f.Event, scope)
}

// detailsURL is the URL of the details modal of mapping id for the week
// event value event, with no scope param when scope is empty. The query is
// encoded here: a UID may hold any character.
func detailsURL(id, week, event, scope string) string {
	q := url.Values{"week": {week}, "event": {event}}
	if scope != "" {
		q.Set("scope", scope)
	}
	return "/mappings/" + id + "/details?" + q.Encode()
}

// findDetail returns the detail in ds with uid and key.
func findDetail(ds []filter.Detail, uid, key string) (filter.Detail, bool) {
	return lo.Find(ds, func(d filter.Detail) bool { return d.UID == uid && d.Key == key })
}

// detailsScope returns the scope of the scope param for an event with
// key: an empty param is the occurrence, and an event with no key, not
// an occurrence, only has the series scope. It reports false for an
// unknown param. detailsModal turns an empty param into the series scope
// before this call when only a series detail is stored.
func detailsScope(v, key string) (string, bool) {
	switch v {
	case scopeSeries:
		return scopeSeries, true
	case "", scopeOccurrence:
		if key == "" {
			return scopeSeries, true
		}
		return scopeOccurrence, true
	default:
		return "", false
	}
}
