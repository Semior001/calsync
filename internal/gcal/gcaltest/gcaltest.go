// Package gcaltest is an in-memory fake of the Google Calendar API for tests.
package gcaltest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"

	"google.golang.org/api/calendar/v3"
	"google.golang.org/api/option"
)

const basePath = "/calendar/v3"

// Server fakes the Calendar API endpoints calsync uses.
type Server struct {
	*httptest.Server

	mu        sync.Mutex
	calendars []*calendar.CalendarListEntry // in calendarList order
	pageSize  int
	failures  map[string]int // "METHOD path" -> status
	calls     []string
	nextID    int
}

// NewServer starts a fake closed at the end of the test. pageSize limits
// list results per page, 0 means no paging.
func NewServer(t testing.TB, pageSize int) *Server {
	s := &Server{pageSize: pageSize, failures: map[string]int{}}

	mux := http.NewServeMux()
	mux.HandleFunc("GET "+basePath+"/users/me/calendarList", s.listCalendars)
	mux.HandleFunc("GET "+basePath+"/calendars/{calID}", s.getCalendar)
	mux.HandleFunc("POST "+basePath+"/calendars", s.insertCalendar)

	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.Path
		s.mu.Lock()
		s.calls = append(s.calls, key)
		status, fail := s.failures[key]
		s.mu.Unlock()
		if fail {
			writeError(w, status, "injected failure")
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

// Fail makes every request with this method and path (e.g.
// "GET /calendar/v3/calendars/x") answer with status.
func (s *Server) Fail(method, path string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failures[method+" "+path] = status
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

	start := 0
	if tok := r.URL.Query().Get("pageToken"); tok != "" {
		n, err := strconv.Atoi(tok)
		if err != nil || n < 0 || n > len(items) {
			writeError(w, http.StatusBadRequest, "bad page token")
			return
		}
		start = n
	}

	resp := calendar.CalendarList{Items: items[start:]}
	if s.pageSize > 0 && len(items)-start > s.pageSize {
		resp.Items = items[start : start+s.pageSize]
		resp.NextPageToken = strconv.Itoa(start + s.pageSize)
	}
	writeJSON(w, resp)
}

func (s *Server) getCalendar(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	c := s.find(r.PathValue("calID"))
	if c == nil {
		writeError(w, http.StatusNotFound, "Not Found")
		return
	}
	writeJSON(w, calendar.Calendar{Id: c.Id, Summary: c.Summary, TimeZone: c.TimeZone})
}

func (s *Server) insertCalendar(w http.ResponseWriter, r *http.Request) {
	var req calendar.Calendar
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if req.Summary == "" {
		writeError(w, http.StatusBadRequest, "Missing title.")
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

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"code": status, "message": msg},
	})
}
