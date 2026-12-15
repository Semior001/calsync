// Package gcal manages calendars and events through the Google Calendar API.
package gcal

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/samber/lo"
	"google.golang.org/api/calendar/v3"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"github.com/Semior001/calsync/internal/ics"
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

// NewClient makes a Client that sends requests through hc, which must
// already carry the user's credentials. opts may override the endpoint.
func NewClient(ctx context.Context, hc *http.Client, opts ...option.ClientOption) (*Client, error) {
	opts = append([]option.ClientOption{option.WithHTTPClient(hc)}, opts...)
	svc, err := calendar.NewService(ctx, opts...)
	if err != nil {
		return nil, fmt.Errorf("new calendar service: %w", err)
	}
	return &Client{svc: svc}, nil
}

// Calendars lists the calendars the user can write to.
func (c *Client) Calendars(ctx context.Context) ([]Calendar, error) {
	var res []Calendar
	err := c.svc.CalendarList.List().MinAccessRole("writer").Pages(ctx, func(page *calendar.CalendarList) error {
		for _, e := range page.Items {
			res = append(res, Calendar{ID: e.Id, Name: e.Summary, Primary: e.Primary, TimeZone: e.TimeZone})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list calendars: %w", err)
	}
	return res, nil
}

// TimeZone returns the time zone of the calendar calID.
func (c *Client) TimeZone(ctx context.Context, calID string) (string, error) {
	cal, err := c.svc.Calendars.Get(calID).Context(ctx).Do()
	if err != nil {
		return "", fmt.Errorf("get calendar %s: %w", calID, err)
	}
	return cal.TimeZone, nil
}

// CreateCalendar creates a secondary calendar named name.
func (c *Client) CreateCalendar(ctx context.Context, name string) (Calendar, error) {
	cal, err := c.svc.Calendars.Insert(&calendar.Calendar{Summary: name}).Context(ctx).Do()
	if err != nil {
		return Calendar{}, fmt.Errorf("insert calendar: %w", err)
	}
	return Calendar{ID: cal.Id, Name: cal.Summary, TimeZone: cal.TimeZone}, nil
}

// tagKey is the private extended property marking events calsync imported;
// its value is the mapping ID.
const tagKey = "calsync-mapping"

// Event is an event already in a calendar.
type Event struct {
	ID, ICalUID      string
	RecurringEventID string // master event ID for an exception, empty otherwise
	// OriginalStart is the replaced instance of an exception: YYYY-MM-DD for
	// all-day series, the RFC 3339 UTC instant for timed ones. Empty otherwise.
	OriginalStart string
	Mapping       string // ID of the mapping that imported the event, empty when not tagged
}

// Import creates or updates the copy of ev in calendar calID, tagged with
// mappingID. tz is the calendar time zone, used for floating times.
func (c *Client) Import(ctx context.Context, calID, mappingID, tz string, ev ics.Event) error {
	// a floating time needs a zone, and Google rejects a recurring event
	// without one
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return fmt.Errorf("load calendar time zone %q: %w", tz, err)
	}

	ce := &calendar.Event{
		ICalUID:            ev.UID,
		Summary:            ev.Summary,
		Description:        ev.Description,
		Location:           ev.Location,
		Start:              eventTime(ev.Start, tz),
		End:                eventTime(ev.End, tz),
		Sequence:           int64(ev.Sequence),
		Status:             "confirmed",
		Transparency:       "opaque",
		ExtendedProperties: &calendar.EventExtendedProperties{Private: map[string]string{tagKey: mappingID}},
	}
	if ev.Status == "TENTATIVE" {
		ce.Status = "tentative"
	}
	if ev.Transparent {
		ce.Transparency = "transparent"
	}

	if ev.RecurrenceID != nil {
		ce.OriginalStartTime = originalStartTime(*ev.RecurrenceID, tz, loc)
	} else {
		ce.Recurrence = append(ce.Recurrence, ev.RRules...)
		if len(ev.ExDates) > 0 {
			ce.Recurrence = append(ce.Recurrence, exdate(ev.Start, ev.ExDates, loc))
		}
	}

	if _, err = c.svc.Events.Import(calID, ce).Context(ctx).Do(); err != nil {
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
	err := c.svc.Events.Delete(calID, eventID).Context(ctx).Do()
	if gerr, ok := errors.AsType[*googleapi.Error](err); ok &&
		(gerr.Code == http.StatusNotFound || gerr.Code == http.StatusGone) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("delete event %s: %w", eventID, err)
	}
	return nil
}

func (c *Client) list(ctx context.Context, call *calendar.EventsListCall) ([]Event, error) {
	var res []Event
	err := call.ShowDeleted(false).SingleEvents(false).Pages(ctx, func(page *calendar.Events) error {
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
func originalStartTime(rid ics.Time, tz string, loc *time.Location) *calendar.EventDateTime {
	if rid.Date != "" {
		return &calendar.EventDateTime{Date: rid.Date}
	}
	zone := rid.TZID
	if rid.Floating {
		zone = tz
	}
	return &calendar.EventDateTime{DateTime: instant(rid, loc).UTC().Format(time.RFC3339), TimeZone: zone}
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
	if tz == "" {
		tz = "UTC"
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return "", fmt.Errorf("load calendar time zone %q: %w", tz, err)
	}
	return instant(rid, loc).UTC().Format(time.RFC3339), nil
}

// exdate renders the EXDATE line of a series: dates for an all-day series,
// UTC instants for a timed one, so the values match the series' instances.
func exdate(start ics.Time, exdates []ics.Time, loc *time.Location) string {
	if start.Date != "" {
		return "EXDATE;VALUE=DATE:" + strings.Join(lo.Map(exdates, func(x ics.Time, _ int) string {
			if x.Date != "" {
				return strings.ReplaceAll(x.Date, "-", "")
			}
			return instant(x, loc).Format("20060102")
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
		return at.UTC().Format("20060102T150405Z")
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
