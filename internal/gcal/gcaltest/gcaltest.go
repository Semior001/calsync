// Package gcaltest is an in-memory fake of the Google Calendar API for tests.
package gcaltest

import (
	"bytes"
	"encoding/base32"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/api/calendar/v3"
	"google.golang.org/api/option"
)

const basePath = "/calendar/v3"

// Server fakes the Calendar API endpoints calsync uses.
type Server struct {
	*httptest.Server

	mu        sync.Mutex
	calendars []*calendar.CalendarListEntry // in calendarList order
	events    map[string][]*calendar.Event  // by calendar ID, in insertion order
	pageSize  int
	failures  map[string]*Failure // by "METHOD path"
	calls     []string
	tokens    []string // Authorization header of each request
	nextID    int
}

// Failure is an error the fake answers instead of serving a request.
type Failure struct {
	Status int
	Reason string // errors[].reason of the error body, e.g. "rateLimitExceeded"
	Query  string // when set, only requests whose raw query contains it fail
	Body   string // when set, only requests whose body contains it fail
	Times  int    // how many requests fail, 0 means all
}

// NewServer starts a fake closed at the end of the test. pageSize limits
// list results per page, 0 means no paging.
func NewServer(t testing.TB, pageSize int) *Server {
	s := &Server{pageSize: pageSize, failures: map[string]*Failure{}, events: map[string][]*calendar.Event{}}

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+basePath+"/users/me/calendarList", s.listCalendars)
	mux.HandleFunc("GET "+basePath+"/calendars/{calID}", s.getCalendar)
	mux.HandleFunc("POST "+basePath+"/calendars", s.insertCalendar)
	mux.HandleFunc("DELETE "+basePath+"/calendars/{calID}", s.deleteCalendar)
	mux.HandleFunc("POST "+basePath+"/calendars/{calID}/events/import", s.importEvent)
	mux.HandleFunc("GET "+basePath+"/calendars/{calID}/events", s.listEvents)
	mux.HandleFunc("DELETE "+basePath+"/calendars/{calID}/events/{eventID}", s.deleteEvent)

	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeError(w, http.StatusBadRequest, "", err.Error())
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		s.mu.Lock()
		s.calls = append(s.calls, key)
		s.tokens = append(s.tokens, r.Header.Get("Authorization"))
		f := s.failures[key]
		fail := f != nil && strings.Contains(r.URL.RawQuery, f.Query) && bytes.Contains(body, []byte(f.Body))
		if fail && f.Times > 0 {
			f.Times--
			if f.Times == 0 {
				delete(s.failures, key)
			}
		}
		s.mu.Unlock()
		if fail {
			writeError(w, f.Status, f.Reason, "injected failure")
			return
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(s.Close)
	return s
}

// Options points a calendar client at the fake.
func (s *Server) Options() []option.ClientOption {
	return []option.ClientOption{option.WithEndpoint(s.URL + basePath + "/")}
}

// AddCalendar adds a calendar to the user's calendar list.
func (s *Server) AddCalendar(e calendar.CalendarListEntry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calendars = append(s.calendars, &e)
}

// Calendar returns the calendar with the given ID, nil when absent.
func (s *Server) Calendar(id string) *calendar.CalendarListEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.find(id)
}

// AddEvent stores e in calendar calID as is, e.g. an event the user created
// by hand, and returns its ID.
func (s *Server) AddEvent(calID string, e calendar.Event) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	e.Id = fmt.Sprintf("evt%d", s.nextID)
	s.events[calID] = append(s.events[calID], &e)
	return e.Id
}

// Events returns copies of the events in calendar calID.
func (s *Server) Events(calID string) []calendar.Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	res := make([]calendar.Event, 0, len(s.events[calID]))
	for _, e := range s.events[calID] {
		res = append(res, *e)
	}
	return res
}

// Fail makes every request with this method and path (e.g.
// "GET /calendar/v3/calendars/x") answer with status.
func (s *Server) Fail(method, path string, status int) {
	s.Inject(method, path, Failure{Status: status})
}

// Inject makes requests with this method and path answer with f. It
// replaces an earlier failure of the same method and path.
func (s *Server) Inject(method, path string, f Failure) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[method+" "+path] = &f
}

// Tokens returns the Authorization header of every request received so far.
func (s *Server) Tokens() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.tokens...)
}

// Calls returns "METHOD path" of every request received so far.
func (s *Server) Calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func (s *Server) find(id string) *calendar.CalendarListEntry {
	for _, c := range s.calendars {
		if c.Id == id {
			return c
		}
	}
	return nil
}

func (s *Server) listCalendars(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	var items []*calendar.CalendarListEntry
	for _, c := range s.calendars {
		if r.URL.Query().Get("minAccessRole") == "writer" && c.AccessRole != "writer" && c.AccessRole != "owner" {
			continue
		}
		items = append(items, c)
	}

	items, next, ok := page(w, r, items, s.pageSize)
	if !ok {
		return
	}
	writeJSON(w, calendar.CalendarList{Items: items, NextPageToken: next})
}

func (s *Server) getCalendar(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	id := r.PathValue("calID")
	c := s.find(id)
	if id == "primary" {
		if i := slices.IndexFunc(s.calendars, func(c *calendar.CalendarListEntry) bool { return c.Primary }); i >= 0 {
			c = s.calendars[i]
		}
	}
	if c == nil {
		writeError(w, http.StatusNotFound, "", "Not Found")
		return
	}
	writeJSON(w, calendar.Calendar{Id: c.Id, Summary: c.Summary, TimeZone: c.TimeZone})
}

func (s *Server) deleteCalendar(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	id := r.PathValue("calID")
	if s.find(id) == nil {
		writeError(w, http.StatusNotFound, "", "Not Found")
		return
	}
	s.calendars = slices.DeleteFunc(s.calendars, func(c *calendar.CalendarListEntry) bool { return c.Id == id })
	delete(s.events, id)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) insertCalendar(w http.ResponseWriter, r *http.Request) {
	var req calendar.Calendar
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "", err.Error())
		return
	}
	if req.Summary == "" {
		writeError(w, http.StatusBadRequest, "", "Missing title.")
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	s.nextID++
	tz := req.TimeZone
	if tz == "" {
		tz = "UTC"
	}
	c := &calendar.CalendarListEntry{
		Id:         fmt.Sprintf("cal-%d@group.calendar.google.com", s.nextID),
		Summary:    req.Summary,
		TimeZone:   tz,
		AccessRole: "owner",
	}
	s.calendars = append(s.calendars, c)
	writeJSON(w, calendar.Calendar{Id: c.Id, Summary: c.Summary, TimeZone: c.TimeZone})
}

func (s *Server) importEvent(w http.ResponseWriter, r *http.Request) {
	var req calendar.Event
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "", err.Error())
		return
	}
	if req.ICalUID == "" || req.Start == nil || req.End == nil {
		writeError(w, http.StatusBadRequest, "", "Missing iCalUID, start or end.")
		return
	}
	// Google expands a recurrence in the start time zone and refuses to guess it
	if len(req.Recurrence) > 0 && req.Start.DateTime != "" && req.Start.TimeZone == "" {
		writeError(w, http.StatusBadRequest, "", "Missing time zone definition for start time.")
		return
	}
	orig, err := originalStart(req.OriginalStartTime)
	if err != nil {
		writeError(w, http.StatusBadRequest, "", err.Error())
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	calID := r.PathValue("calID")
	if s.find(calID) == nil {
		writeError(w, http.StatusNotFound, "", "Not Found")
		return
	}
	if req.Status == "" {
		req.Status = "confirmed"
	}

	// import upserts by iCalUID and, for an exception, the instance it replaces
	events := s.events[calID]
	idx := slices.IndexFunc(events, func(e *calendar.Event) bool {
		o, _ := originalStart(e.OriginalStartTime)
		return e.ICalUID == req.ICalUID && o == orig
	})
	// Google keeps the ID of an event it upserts
	switch idx {
	case -1:
		req.Id = eventID(req.ICalUID, orig)
		s.events[calID] = append(events, &req)
	default:
		req.Id = events[idx].Id
		events[idx] = &req
	}

	if orig != "" {
		if m := slices.IndexFunc(s.events[calID], func(e *calendar.Event) bool {
			return e.ICalUID == req.ICalUID && e.OriginalStartTime == nil
		}); m >= 0 {
			req.RecurringEventId = s.events[calID][m].Id
		}
	}
	writeJSON(w, req)
}

func (s *Server) listEvents(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	calID := r.PathValue("calID")
	if s.find(calID) == nil {
		writeError(w, http.StatusNotFound, "", "Not Found")
		return
	}

	q := r.URL.Query()
	// calsync lists masters and exceptions as stored, never expanded
	// instances or deleted events
	if q.Get("singleEvents") == "true" || q.Get("showDeleted") == "true" {
		writeError(w, http.StatusBadRequest, "", "fake supports only singleEvents=false and showDeleted=false")
		return
	}
	var items []*calendar.Event
	for _, e := range s.events[calID] {
		if uid := q.Get("iCalUID"); uid != "" && e.ICalUID != uid {
			continue
		}
		if !matchesPrivate(e, q["privateExtendedProperty"]) {
			continue
		}
		items = append(items, e)
	}

	items, next, ok := page(w, r, items, s.pageSize)
	if !ok {
		return
	}
	writeJSON(w, calendar.Events{Items: items, NextPageToken: next})
}

func (s *Server) deleteEvent(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	calID, id := r.PathValue("calID"), r.PathValue("eventID")
	events := s.events[calID]
	if !slices.ContainsFunc(events, func(e *calendar.Event) bool { return e.Id == id }) {
		writeError(w, http.StatusNotFound, "", "Not Found")
		return
	}
	// deleting a master deletes its exceptions too
	s.events[calID] = slices.DeleteFunc(events, func(e *calendar.Event) bool {
		return e.Id == id || e.RecurringEventId == id
	})
	w.WriteHeader(http.StatusNoContent)
}

// eventID derives an event ID from the iCalUID the way Google does, as seen
// in real data: "_" + lowercase base32hex of the iCalUID for a master, plus
// "_" + the original start (UTC instant or date) for an exception. orig is
// the normalised originalStart, empty for a master.
func eventID(iCalUID, orig string) string {
	id := "_" + strings.ToLower(base32.HexEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte(iCalUID)))
	if orig == "" {
		return id
	}
	return id + "_" + strings.NewReplacer("-", "", ":", "").Replace(orig)
}

// matchesPrivate reports whether e has every "key=value" private property.
func matchesPrivate(e *calendar.Event, props []string) bool {
	for _, p := range props {
		k, v, _ := strings.Cut(p, "=")
		if e.ExtendedProperties == nil || e.ExtendedProperties.Private[k] != v {
			return false
		}
	}
	return true
}

// originalStart normalises an originalStartTime for comparison: the date, or
// the UTC instant. Empty for nil.
func originalStart(t *calendar.EventDateTime) (string, error) {
	switch {
	case t == nil:
		return "", nil
	case t.Date != "":
		return t.Date, nil
	}
	at, err := time.Parse(time.RFC3339, t.DateTime)
	if err != nil {
		return "", fmt.Errorf("bad originalStartTime %q: %w", t.DateTime, err)
	}
	return at.UTC().Format(time.RFC3339), nil
}

// page cuts items to the page the request asks for. On a bad page token it
// writes the error and returns false.
func page[T any](w http.ResponseWriter, r *http.Request, items []T, size int) (res []T, next string, ok bool) {
	start := 0
	if tok := r.URL.Query().Get("pageToken"); tok != "" {
		n, err := strconv.Atoi(tok)
		if err != nil || n < 0 || n > len(items) {
			writeError(w, http.StatusBadRequest, "", "bad page token")
			return nil, "", false
		}
		start = n
	}
	if size > 0 && len(items)-start > size {
		return items[start : start+size], strconv.Itoa(start + size), true
	}
	return items[start:], "", true
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// writeError writes a Calendar API error body; reason may be empty.
func writeError(w http.ResponseWriter, status int, reason, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	body := map[string]any{"code": status, "message": msg}
	if reason != "" {
		body["errors"] = []map[string]any{{"reason": reason, "message": msg}}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"error": body})
}
