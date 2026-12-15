// Package gcal manages calendars and events through the Google Calendar API.
package gcal

import (
	"context"
	"fmt"
	"net/http"

	"google.golang.org/api/calendar/v3"
	"google.golang.org/api/option"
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
