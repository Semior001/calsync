package mirror

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/samber/lo"
	"golang.org/x/oauth2"
	"google.golang.org/api/option"

	"github.com/Semior001/calsync/internal/gcal"
	"github.com/Semior001/calsync/internal/ics"
	"github.com/Semior001/calsync/internal/redact"
)

// cliTagPrefix starts the tag of every CLI feed. A serve mapping ID is hex,
// and "l" and "i" are not hex digits, so the two never share a tag.
const cliTagPrefix = "cli-"

var (
	errAmbiguousCalendar = errors.New("more than one owned calendar has this name")
	errNoPrimary         = errors.New("no primary calendar in the calendar list")
)

// Feed is an ICS feed copied into the owned calendar named Calendar.
type Feed struct {
	ID       string
	URL      redact.Secret
	Calendar string
}

// Once copies a list of feeds into Google calendars without local state:
// every run fetches each feed in full and compares it with the tagged events.
type Once struct {
	OAuth        *oauth2.Config
	Fetcher      *ics.Fetcher
	CalendarOpts []option.ClientOption // e.g. the endpoint of a fake API
}

// Run syncs feeds one after another with the user's refresh token. A failed feed
// does not stop the others; the failures are returned joined, each wrapped
// with its feed ID, and are not logged. The loop stops at ErrAccessRevoked,
// which every later feed would hit too, and when ctx is done.
func (o *Once) Run(ctx context.Context, refresh redact.Secret, feeds []Feed) error {
	var errs []error
	for _, f := range feeds {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		err := o.syncFeed(ctx, refresh, f)
		if err == nil {
			continue
		}
		errs = append(errs, fmt.Errorf("feed %s: %w", f.ID, err))
		// a feed cut short by ctx already carries ctx's error
		if errors.Is(err, ErrAccessRevoked) || ctx.Err() != nil {
			break
		}
	}
	return errors.Join(errs...)
}

// syncFeed copies feed f into its calendar. Every call runs under one
// deadline, so the client is built here: a token source keeps the ctx it
// was made with.
func (o *Once) syncFeed(ctx context.Context, refresh redact.Secret, f Feed) error {
	ctx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()

	gc, err := newCalendar(ctx, o.OAuth, refresh, o.CalendarOpts)
	if err != nil {
		return fmt.Errorf("calendar client: %w", err)
	}

	cal, err := o.calendar(ctx, gc, f.Calendar)
	if err != nil {
		return fmt.Errorf("resolve calendar %q: %w", f.Calendar, err)
	}

	feed, err := o.Fetcher.Fetch(ctx, f.URL, "", "")
	if err != nil {
		return fmt.Errorf("fetch feed: %w", err)
	}

	events, err := ics.Parse(bytes.NewReader(feed.Body))
	if err != nil {
		return fmt.Errorf("parse feed: %w", err)
	}

	t := target{gc: gc, Target: gcal.Target{CalendarID: cal.ID, TimeZone: cal.TimeZone, MappingID: cliTagPrefix + f.ID}}
	tagged, err := t.listTagged(ctx, events)
	if err != nil {
		return err
	}

	skipped, rejected, err := t.apply(ctx, events, tagged)
	if err != nil {
		return fmt.Errorf("apply events: %w", err)
	}

	// a feed ID renamed while keeping the calendar skips every UID, so the
	// note must stand out
	if note := notes(skipped, rejected); note != "" {
		slog.WarnContext(ctx, "feed synced with skipped events", "feed", f.ID, "events", len(events), "note", note)
		return nil
	}
	slog.InfoContext(ctx, "feed synced", "feed", f.ID, "events", len(events))
	return nil
}

// calendar returns the owned secondary calendar named name, creating it in
// the primary calendar's time zone when there is none. The primary
// calendar and calendars shared by others are never matched.
func (o *Once) calendar(ctx context.Context, gc *gcal.Client, name string) (gcal.Calendar, error) {
	// a hidden calendar must still match, or a second one would be created
	cals, err := gc.Calendars(ctx, true)
	if err != nil {
		return gcal.Calendar{}, fmt.Errorf("calendar list: %w", err)
	}

	owned := lo.Filter(cals, func(c gcal.Calendar, _ int) bool {
		return c.AccessRole == gcal.RoleOwner && !c.Primary && c.Name == name
	})
	if len(owned) > 1 {
		return gcal.Calendar{}, errAmbiguousCalendar
	}
	if len(owned) == 1 {
		return owned[0], nil
	}

	primary, ok := lo.Find(cals, func(c gcal.Calendar) bool { return c.Primary })
	if !ok {
		return gcal.Calendar{}, errNoPrimary
	}
	cal, err := gc.CreateCalendar(ctx, name, primary.TimeZone)
	if err != nil {
		return gcal.Calendar{}, fmt.Errorf("create calendar: %w", err)
	}
	slog.InfoContext(ctx, "calendar created", "calendar", name)
	return cal, nil
}
