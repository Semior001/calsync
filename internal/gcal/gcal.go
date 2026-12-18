// Package gcal manages calendars and events through the Google Calendar API.
package gcal

import (
	"context"
	"crypto/sha256"
	"encoding/base32"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/samber/lo"
	"golang.org/x/time/rate"
	"google.golang.org/api/calendar/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"github.com/Semior001/calsync/internal/ics"
)

// tagKey is the private extended property marking events calsync imported;
// its value is the mapping ID.
const tagKey = "calsync-mapping"

// retryBase, retryMaxDelay and retryWindow shape the backoff of a
// rate-limited call: waits double from 1s up to 32s, and retries stop once
// the next wait would pass the context deadline or 2 minutes from the start.
const (
	retryBase     = time.Second
	retryMaxDelay = 32 * time.Second
	retryWindow   = 2 * time.Minute
)

// Client calls the Google Calendar API on behalf of one user.
type Client struct {
	svc *calendar.Service
}

// Calendar is a calendar the user can write to.
type Calendar struct {
	ID       string
	Name     string
	Primary  bool
	TimeZone string
}

// Event is an event already in a calendar.
type Event struct {
	ID, ICalUID      string
	RecurringEventID string // master event ID for an exception, empty otherwise
	// OriginalStart is the replaced instance of an exception: YYYY-MM-DD for
	// all-day series, the RFC 3339 UTC instant for timed ones. Empty otherwise.
	OriginalStart string
	Mapping       string // ID of the mapping that imported the event, empty when not tagged
}

// Target is where Import writes: a calendar, its time zone, used for
// floating times, and the mapping whose tag the events get.
type Target struct {
	CalendarID string
	TimeZone   string
	MappingID  string
}

// ICalUID is the iCalUID an event with feed UID uid is imported under by
// the mapping of t. A short hash keeps Google's derived event ID short, and
// salting it with MappingID keeps instances apart; see docs/design.md,
// "Import by iCalUID".
func (t Target) ICalUID(uid string) string {
	sum := sha256.Sum256([]byte(t.MappingID + "/" + uid))
	enc := base32.HexEncoding.WithPadding(base32.NoPadding).EncodeToString(sum[:])
	return strings.ToLower(enc[:20])
}

// NewClient makes a Client that sends requests through hc, which must
// already carry the user's credentials, each after a token from lim. hc
// itself is not changed. opts may override the endpoint.
func NewClient(ctx context.Context, hc *http.Client, lim *rate.Limiter, opts ...option.ClientOption) (*Client, error) {
	base := hc.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	throttled := *hc
	throttled.Transport = throttle{base: base, lim: lim}
	opts = append([]option.ClientOption{option.WithHTTPClient(&throttled)}, opts...)
	svc, err := calendar.NewService(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("new calendar service: %w", err)
	}
	return &Client{svc: svc}, nil
}

// throttle sends each request after a token from lim, so every request to
// the API counts: listing pages and retries included, as Google counts them.
type throttle struct {
	base http.RoundTripper
	lim  *rate.Limiter
}

func (t throttle) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.lim.Wait(req.Context()); err != nil {
		// a RoundTripper closes the body even on error
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("wait rate limiter: %w", err)
	}
	return t.base.RoundTrip(req)
}

// Calendars lists the calendars the user can write to.
func (c *Client) Calendars(ctx context.Context) ([]Calendar, error) {
	var res []Calendar
	err := retry(ctx, func() error {
		res = nil
		return c.svc.CalendarList.List().MinAccessRole("writer").Pages(ctx, func(page *calendar.CalendarList) error {
			res = append(res, lo.Map(page.Items, func(e *calendar.CalendarListEntry, _ int) Calendar {
				return Calendar{ID: e.Id, Name: e.Summary, Primary: e.Primary, TimeZone: e.TimeZone}
			})...)
			return nil
		})
	})
	if err != nil {
		return nil, fmt.Errorf("list calendars: %w", err)
	}
	return res, nil
}

// TimeZone returns the time zone of the calendar calID; "primary" names
// the user's primary calendar.
func (c *Client) TimeZone(ctx context.Context, calID string) (string, error) {
	var cal *calendar.Calendar
	err := retry(ctx, func() (err error) {
		cal, err = c.svc.Calendars.Get(calID).Context(ctx).Do()
		return err
	})
	if err != nil {
		return "", fmt.Errorf("get calendar %s: %w", calID, err)
	}
	return cal.TimeZone, nil
}

// CreateCalendar creates a secondary calendar named name in time zone tz.
func (c *Client) CreateCalendar(ctx context.Context, name, tz string) (Calendar, error) {
	var cal *calendar.Calendar
	err := retry(ctx, func() (err error) {
		cal, err = c.svc.Calendars.Insert(&calendar.Calendar{Summary: name, TimeZone: tz}).Context(ctx).Do()
		return err
	})
	if err != nil {
		return Calendar{}, fmt.Errorf("insert calendar: %w", err)
	}
	return Calendar{ID: cal.Id, Name: cal.Summary, TimeZone: cal.TimeZone}, nil
}

// DeleteCalendar deletes the secondary calendar calID with its events.
func (c *Client) DeleteCalendar(ctx context.Context, calID string) error {
	err := retry(ctx, func() error { return c.svc.Calendars.Delete(calID).Context(ctx).Do() })
	if err != nil {
		return fmt.Errorf("delete calendar %s: %w", calID, err)
	}
	return nil
}

// Import creates or updates the copy of ev in the calendar of t, tagged
// with the mapping of t.
func (c *Client) Import(ctx context.Context, t Target, ev ics.Event) error {
	tz, loc, err := calendarZone(t.TimeZone)
	if err != nil {
		return fmt.Errorf("calendar zone: %w", err)
	}

	ce := &calendar.Event{
		ICalUID:            t.ICalUID(ev.UID),
		Summary:            ev.Summary,
		Description:        ev.Description,
		Location:           ev.Location,
		Start:              eventTime(ev.Start, tz),
		End:                eventTime(ev.End, tz),
		Sequence:           int64(ev.Sequence),
		Status:             "confirmed",
		Transparency:       "opaque",
		ExtendedProperties: &calendar.EventExtendedProperties{Private: map[string]string{tagKey: t.MappingID}},
	}
	if ev.Status == ics.StatusTentative {
		ce.Status = "tentative"
	}
	if ev.Transparent {
		ce.Transparency = "transparent"
	}

	if ev.RecurrenceID != nil {
		if ce.OriginalStartTime, err = originalStartTime(*ev.RecurrenceID, tz); err != nil {
			return fmt.Errorf("original start: %w", err)
		}
	} else {
		ce.Recurrence = append(ce.Recurrence, ev.RRules...)
		if len(ev.ExDates) > 0 {
			ce.Recurrence = append(ce.Recurrence, exdate(ev.Start, ev.ExDates, loc))
		}
	}

	err = retry(ctx, func() error {
		_, err := c.svc.Events.Import(t.CalendarID, ce).Context(ctx).Do()
		return err
	})
	if err != nil {
		return fmt.Errorf("import event %s: %w", ev.UID, err)
	}
	return nil
}

// ByUID lists the events of calendar calID with iCalendar UID uid, tagged
// or not: a master and its exceptions.
func (c *Client) ByUID(ctx context.Context, calID, uid string) ([]Event, error) {
	res, err := c.list(ctx, c.svc.Events.List(calID).ICalUID(uid))
	if err != nil {
		return nil, fmt.Errorf("list events with uid %s: %w", uid, err)
	}
	return res, nil
}

// Tagged lists the events of calendar calID imported for mappingID, masters
// and exceptions as separate items.
func (c *Client) Tagged(ctx context.Context, calID, mappingID string) ([]Event, error) {
	res, err := c.list(ctx, c.svc.Events.List(calID).PrivateExtendedProperty(tagKey+"="+mappingID))
	if err != nil {
		return nil, fmt.Errorf("list events of mapping %s: %w", mappingID, err)
	}
	return res, nil
}

// Delete removes event eventID from calendar calID. An event that is
// already gone is not an error.
func (c *Client) Delete(ctx context.Context, calID, eventID string) error {
	err := retry(ctx, func() error { return c.svc.Events.Delete(calID, eventID).Context(ctx).Do() })
	if gerr, ok := errors.AsType[*googleapi.Error](err); ok &&
		(gerr.Code == http.StatusNotFound || gerr.Code == http.StatusGone) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete event %s: %w", eventID, err)
	}
	return nil
}

// DeleteEvents deletes events from calendar calID. An exception whose
// master is deleted too goes with it and is not deleted on its own.
func (c *Client) DeleteEvents(ctx context.Context, calID string, events []Event) error {
	ids := lo.SliceToMap(events, func(e Event) (string, bool) { return e.ID, true })
	for _, e := range events {
		if e.RecurringEventID != "" && ids[e.RecurringEventID] {
			continue
		}
		if err := c.Delete(ctx, calID, e.ID); err != nil {
			return fmt.Errorf("delete %s: %w", e.ICalUID, err)
		}
	}
	return nil
}

func (c *Client) list(ctx context.Context, call *calendar.EventsListCall) ([]Event, error) {
	var res []Event
	err := retry(ctx, func() error {
		res = nil
		return call.ShowDeleted(false).SingleEvents(false).Pages(ctx, func(page *calendar.Events) error {
			res = append(res, lo.Map(page.Items, func(e *calendar.Event, _ int) Event {
				ev := Event{ID: e.Id, ICalUID: e.ICalUID, RecurringEventID: e.RecurringEventId}
				if e.ExtendedProperties != nil {
					ev.Mapping = e.ExtendedProperties.Private[tagKey]
				}
				if o := e.OriginalStartTime; o != nil {
					ev.OriginalStart = o.Date
					if t, err := time.Parse(time.RFC3339, o.DateTime); err == nil {
						ev.OriginalStart = t.UTC().Format(time.RFC3339)
					}
				}
				return ev
			})...)
			return nil
		})
	})
	if err != nil {
		return nil, err
	}
	return res, nil
}

// eventTime converts a feed time. A floating time keeps its wall clock and
// takes the calendar zone tz.
func eventTime(t ics.Time, tz string) *calendar.EventDateTime {
	switch {
	case t.Date != "":
		return &calendar.EventDateTime{Date: t.Date}
	case t.Floating:
		return &calendar.EventDateTime{DateTime: t.Time.Format("2006-01-02T15:04:05"), TimeZone: tz}
	default:
		return &calendar.EventDateTime{DateTime: t.Time.Format(time.RFC3339), TimeZone: t.TZID}
	}
}

// originalStartTime is the instance an override replaces, in the same form
// as the master's start: a date for all-day series, an instant otherwise.
// It is built from OriginalStart, so both always agree.
func originalStartTime(rid ics.Time, tz string) (*calendar.EventDateTime, error) {
	key, err := OriginalStart(rid, tz)
	if err != nil {
		return nil, err
	}
	switch {
	case rid.Date != "":
		return &calendar.EventDateTime{Date: key}, nil
	case rid.Floating:
		return &calendar.EventDateTime{DateTime: key, TimeZone: tz}, nil
	default:
		return &calendar.EventDateTime{DateTime: key, TimeZone: rid.TZID}, nil
	}
}

// OriginalStart is the Event.OriginalStart of the exception that an
// override with RECURRENCE-ID rid becomes in a calendar with time zone tz.
func OriginalStart(rid ics.Time, tz string) (string, error) {
	if rid.Date != "" {
		return rid.Date, nil
	}
	if !rid.Floating {
		return rid.Time.UTC().Format(time.RFC3339), nil
	}
	_, loc, err := calendarZone(tz)
	if err != nil {
		return "", err
	}
	return instant(rid, loc).UTC().Format(time.RFC3339), nil
}

// calendarZone returns the zone name and location for a calendar time zone.
// An empty zone is UTC: a floating time needs a zone, and Google rejects a
// recurring event without one.
func calendarZone(tz string) (string, *time.Location, error) {
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return "", nil, fmt.Errorf("load calendar time zone %q: %w", tz, err)
	}
	return tz, loc, nil
}

// retry runs call again with exponential backoff while Google answers with
// a rate limit error, until retryStop or the context ends. The stop rule
// ignores the limiter wait inside the next attempt, so near the deadline that
// attempt may fail in the limiter instead of with a rate limit.
func retry(ctx context.Context, call func() error) error {
	stop := retryStop(ctx, time.Now())
	delay := retryBase
	for {
		err := call()
		if err == nil || !rateLimited(err) || time.Now().Add(delay).After(stop) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(delay):
		}
		delay = nextRetryDelay(delay)
	}
}

// retryStop is the time after which retry starting at start waits no more:
// the earlier of the context deadline and retryWindow after start.
func retryStop(ctx context.Context, start time.Time) time.Time {
	stop := start.Add(retryWindow)
	if dl, ok := ctx.Deadline(); ok && dl.Before(stop) {
		return dl
	}
	return stop
}

// nextRetryDelay doubles the wait d, up to retryMaxDelay.
func nextRetryDelay(d time.Duration) time.Duration {
	return min(d*2, retryMaxDelay)
}

// rateLimited reports whether err is a Calendar API rate limit: 429, or
// 403 with reason rateLimitExceeded or userRateLimitExceeded.
func rateLimited(err error) bool {
	gerr, ok := errors.AsType[*googleapi.Error](err)
	switch {
	case !ok:
		return false
	case gerr.Code == http.StatusTooManyRequests:
		return true
	case gerr.Code != http.StatusForbidden:
		return false
	}
	return lo.ContainsBy(gerr.Errors, func(e googleapi.ErrorItem) bool {
		return e.Reason == "rateLimitExceeded" || e.Reason == "userRateLimitExceeded"
	})
}

// exdate renders the EXDATE line of a series: dates for an all-day series,
// UTC instants for a timed one, so the values match the series' instances.
func exdate(start ics.Time, exdates []ics.Time, loc *time.Location) string {
	if start.Date != "" {
		return "EXDATE;VALUE=DATE:" + strings.Join(lo.Map(exdates, func(x ics.Time, _ int) string {
			if x.Date != "" {
				return strings.ReplaceAll(x.Date, "-", "")
			}
			return instant(x, loc).Format(ics.LayoutDate)
		}), ",")
	}

	first := instant(start, loc)
	return "EXDATE:" + strings.Join(lo.Map(exdates, func(x ics.Time, _ int) string {
		at := instant(x, loc)
		if x.Date != "" {
			// a date excludes the instance starting at the series' time of day
			d, err := time.Parse(time.DateOnly, x.Date)
			if err == nil {
				at = time.Date(d.Year(), d.Month(), d.Day(), first.Hour(), first.Minute(), first.Second(), 0, first.Location())
			}
		}
		return at.UTC().Format(ics.LayoutUTC)
	}), ",")
}

// instant resolves a timed value; a floating wall clock is read in loc.
func instant(t ics.Time, loc *time.Location) time.Time {
	if !t.Floating {
		return t.Time
	}
	w := t.Time
	return time.Date(w.Year(), w.Month(), w.Day(), w.Hour(), w.Minute(), w.Second(), 0, loc)
}
