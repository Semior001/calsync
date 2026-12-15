// Package mirror copies ICS feeds into Google calendars.
package mirror

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/samber/lo"
	"golang.org/x/oauth2"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"github.com/Semior001/calsync/internal/gcal"
	"github.com/Semior001/calsync/internal/ics"
	"github.com/Semior001/calsync/internal/store"
)

// msgAccessRevoked is stored for a mapping whose owner's refresh token
// Google no longer accepts.
const msgAccessRevoked = "Google access revoked or expired, sign in again"

// skipNote ends the note stored when the UID guard skipped events.
const skipNote = " events skipped: UID already in calendar"

var (
	errAccessRevoked = errors.New("refresh token rejected: invalid_grant")
	errEmptyFeed     = errors.New("feed is empty, nothing deleted")
)

// Config holds the dependencies of a Syncer.
type Config struct {
	Store        *store.Store
	OAuth        *oauth2.Config
	Fetcher      *ics.Fetcher
	CalendarOpts []option.ClientOption // e.g. the endpoint of a fake API
	Interval     time.Duration
	Allowed      []string // emails whose mappings are synced
}

// Syncer copies the feed of each mapping into its calendar. Operations on
// mappings run one at a time, so a delete never races with a sync.
type Syncer struct {
	Config

	mu sync.Mutex // held for every per-mapping operation

	pendingMu sync.Mutex
	pending   map[string]bool // mapping IDs waiting for a triggered sync
}

// NewSyncer makes a Syncer.
func NewSyncer(cfg Config) *Syncer {
	return &Syncer{Config: cfg, pending: map[string]bool{}}
}

// SyncMapping syncs mapping id. A failed sync is stored as the mapping's
// last error, keeping the previous feed state so the next run retries; the
// returned error is only about the store. A deleted mapping is skipped.
func (s *Syncer) SyncMapping(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	m, err := s.Store.Mapping(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("load mapping: %w", err)
	}

	st, err := s.sync(ctx, m)
	if err != nil {
		slog.WarnContext(ctx, "sync failed", "mapping", id, "error", err)
		msg := err.Error()
		if errors.Is(err, errAccessRevoked) {
			msg = msgAccessRevoked
		}
		if err = s.Store.RecordError(ctx, id, msg); err != nil {
			return fmt.Errorf("record error: %w", err)
		}
		return nil
	}

	if err = s.Store.RecordSync(ctx, id, st); err != nil {
		return fmt.Errorf("record sync: %w", err)
	}
	return nil
}

// Delete removes the events imported for mapping id, then the mapping.
// When purging fails the mapping is kept, so the user can retry.
func (s *Syncer) Delete(ctx context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	m, err := s.Store.Mapping(ctx, id)
	if err != nil {
		return fmt.Errorf("load mapping: %w", err)
	}

	gc, err := s.calendar(ctx, m.UserEmail)
	if err != nil {
		return fmt.Errorf("calendar client: %w", err)
	}

	tagged, err := gc.Tagged(ctx, m.CalendarID, m.ID)
	// a calendar deleted in Google has nothing left to purge
	if gerr, ok := errors.AsType[*googleapi.Error](err); ok && gerr.Code == http.StatusNotFound {
		tagged, err = nil, nil
	}
	if err != nil {
		return fmt.Errorf("list tagged events: %w", err)
	}
	if err = deleteEvents(ctx, gc, m.CalendarID, tagged); err != nil {
		return fmt.Errorf("purge events: %w", err)
	}

	if err = s.Store.DeleteMapping(ctx, id); err != nil {
		return fmt.Errorf("delete mapping: %w", err)
	}

	s.pendingMu.Lock()
	delete(s.pending, id)
	s.pendingMu.Unlock()
	return nil
}

// sync copies the feed of m into its calendar and returns the state to store.
func (s *Syncer) sync(ctx context.Context, m store.Mapping) (store.SyncState, error) {
	gc, err := s.calendar(ctx, m.UserEmail)
	if err != nil {
		return store.SyncState{}, fmt.Errorf("calendar client: %w", err)
	}

	tz, err := gc.TimeZone(ctx, m.CalendarID)
	if err != nil {
		return store.SyncState{}, fmt.Errorf("calendar time zone: %w", err)
	}

	feed, err := s.Fetcher.Fetch(ctx, m.ICSURL, m.ETag, m.LastModified)
	if err != nil {
		return store.SyncState{}, fmt.Errorf("fetch feed: %w", err)
	}

	// an unchanged feed keeps the skip note of the sync that imported it
	unchanged := store.SyncState{ETag: m.ETag, LastModified: m.LastModified, ContentHash: m.ContentHash, LastSync: time.Now()}
	if strings.HasSuffix(m.LastError, skipNote) {
		unchanged.Note = m.LastError
	}
	if feed.NotModified {
		return unchanged, nil
	}

	sum := sha256.Sum256(feed.Body)
	hash := hex.EncodeToString(sum[:])
	if hash == m.ContentHash {
		unchanged.ETag, unchanged.LastModified = feed.ETag, feed.LastModified
		return unchanged, nil
	}

	events, err := ics.Parse(bytes.NewReader(feed.Body))
	if err != nil {
		return store.SyncState{}, fmt.Errorf("parse feed: %w", err)
	}

	tagged, err := gc.Tagged(ctx, m.CalendarID, m.ID)
	if err != nil {
		return store.SyncState{}, fmt.Errorf("list tagged events: %w", err)
	}

	// a broken upstream returning an empty calendar must not wipe the copy
	if len(events) == 0 && len(tagged) > 0 {
		return store.SyncState{}, errEmptyFeed
	}

	skipped, err := s.apply(ctx, gc, m, tz, events, tagged)
	if err != nil {
		return store.SyncState{}, err
	}

	st := store.SyncState{ETag: feed.ETag, LastModified: feed.LastModified, ContentHash: hash, LastSync: time.Now()}
	if skipped > 0 {
		st.Note = fmt.Sprintf("%d%s", skipped, skipNote)
	}
	return st, nil
}

// instance identifies an event in a calendar: a master has an empty
// originalStart, an exception the normalised instance it replaces.
type instance struct{ uid, originalStart string }

// apply brings the tagged events of m in line with the feed events and
// returns how many feed events the UID guard skipped.
func (s *Syncer) apply(ctx context.Context, gc *gcal.Client, m store.Mapping, tz string,
	events []ics.Event, tagged []gcal.Event) (skipped int, err error) {
	masters, overrides := splitEvents(ctx, m.ID, events)

	live := make(map[instance]bool, len(masters)+len(overrides))
	for _, ev := range masters {
		live[instance{uid: ev.UID}] = true
	}
	for _, ev := range overrides {
		orig, err := gcal.OriginalStart(*ev.RecurrenceID, tz)
		if err != nil {
			return 0, fmt.Errorf("override %s: %w", ev.UID, err)
		}
		live[instance{uid: ev.UID, originalStart: orig}] = true
	}

	// a series that lost an override is deleted and imported again, since
	// re-importing the master keeps the exception
	reset := map[string]bool{}
	for _, e := range tagged {
		if e.OriginalStart != "" && live[instance{uid: e.ICalUID}] &&
			!live[instance{uid: e.ICalUID, originalStart: e.OriginalStart}] {
			reset[e.ICalUID] = true
		}
	}
	toReset := lo.Filter(tagged, func(e gcal.Event, _ int) bool { return reset[e.ICalUID] })
	if err = deleteEvents(ctx, gc, m.CalendarID, toReset); err != nil {
		return 0, fmt.Errorf("reset series: %w", err)
	}

	ours := lo.SliceToMap(tagged, func(e gcal.Event) (string, bool) { return e.ICalUID, true })
	foreign := map[string]bool{}
	for _, ev := range masters {
		if !ours[ev.UID] {
			existing, err := gc.ByUID(ctx, m.CalendarID, ev.UID)
			if err != nil {
				return 0, fmt.Errorf("check uid: %w", err)
			}
			if lo.ContainsBy(existing, func(e gcal.Event) bool { return e.Mapping != m.ID }) {
				slog.InfoContext(ctx, "event skipped, uid already in calendar", "mapping", m.ID, "uid", ev.UID)
				foreign[ev.UID] = true
				skipped++
				continue
			}
		}
		if err = gc.Import(ctx, m.CalendarID, m.ID, tz, ev); err != nil {
			return 0, fmt.Errorf("import master: %w", err)
		}
	}
	for _, ev := range overrides {
		if foreign[ev.UID] {
			continue
		}
		if err = gc.Import(ctx, m.CalendarID, m.ID, tz, ev); err != nil {
			return 0, fmt.Errorf("import override: %w", err)
		}
	}

	removed := lo.Filter(tagged, func(e gcal.Event, _ int) bool { return !live[instance{uid: e.ICalUID}] })
	if err = deleteEvents(ctx, gc, m.CalendarID, removed); err != nil {
		return 0, fmt.Errorf("delete removed events: %w", err)
	}
	return skipped, nil
}

// splitEvents returns the live masters and overrides of a feed. Cancelled
// masters are dropped, a cancelled override becomes an EXDATE of its master
// so the instance is never imported, and an override without a master is
// skipped.
func splitEvents(ctx context.Context, mappingID string, events []ics.Event) (masters, overrides []ics.Event) {
	idx := map[string]int{}
	for _, ev := range events {
		if ev.RecurrenceID != nil || ev.Status == "CANCELLED" {
			continue
		}
		if _, dup := idx[ev.UID]; !dup {
			idx[ev.UID] = len(masters)
		}
		masters = append(masters, ev)
	}

	for _, ev := range events {
		if ev.RecurrenceID == nil {
			continue
		}
		i, ok := idx[ev.UID]
		switch {
		case !ok:
			slog.InfoContext(ctx, "override without master skipped", "mapping", mappingID, "uid", ev.UID)
		case ev.Status == "CANCELLED":
			masters[i].ExDates = append(masters[i].ExDates, *ev.RecurrenceID)
		default:
			overrides = append(overrides, ev)
		}
	}
	return masters, overrides
}

// deleteEvents deletes events from calendar calID. An exception whose
// master is deleted too goes with it and is not deleted on its own.
func deleteEvents(ctx context.Context, gc *gcal.Client, calID string, events []gcal.Event) error {
	ids := lo.SliceToMap(events, func(e gcal.Event) (string, bool) { return e.ID, true })
	for _, e := range events {
		if e.RecurringEventID != "" && ids[e.RecurringEventID] {
			continue
		}
		if err := gc.Delete(ctx, calID, e.ID); err != nil {
			return fmt.Errorf("delete %s: %w", e.ICalUID, err)
		}
	}
	return nil
}

// calendar makes a Calendar client acting as user email.
func (s *Syncer) calendar(ctx context.Context, email string) (*gcal.Client, error) {
	u, err := s.Store.User(ctx, email)
	if err != nil {
		return nil, fmt.Errorf("load user: %w", err)
	}

	ts := s.OAuth.TokenSource(ctx, &oauth2.Token{RefreshToken: string(u.RefreshToken)})
	// refresh now, so a revoked token is told apart from API errors
	if _, err = ts.Token(); err != nil {
		if rerr, ok := errors.AsType[*oauth2.RetrieveError](err); ok && rerr.ErrorCode == "invalid_grant" {
			return nil, errAccessRevoked
		}
		return nil, fmt.Errorf("refresh access token: %w", err)
	}

	gc, err := gcal.NewClient(ctx, oauth2.NewClient(ctx, ts), s.CalendarOpts...)
	if err != nil {
		return nil, fmt.Errorf("new calendar client: %w", err)
	}
	return gc, nil
}
