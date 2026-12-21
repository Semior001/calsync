// Package mirror copies ICS feeds into Google calendars.
package mirror

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/samber/lo"
	"golang.org/x/oauth2"
	"golang.org/x/time/rate"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"

	"github.com/Semior001/calsync/internal/allowlist"
	"github.com/Semior001/calsync/internal/filter"
	"github.com/Semior001/calsync/internal/gcal"
	"github.com/Semior001/calsync/internal/ics"
	"github.com/Semior001/calsync/internal/redact"
	"github.com/Semior001/calsync/internal/store"
)

// MsgAccessRevoked is the user-facing text for ErrAccessRevoked, stored as
// the last error of a mapping whose owner's refresh token Google no longer
// accepts.
const MsgAccessRevoked = "Google access revoked or expired, sign in again"

// syncTimeout bounds the Google and feed calls of one sync or delete, so a
// hung connection cannot hold the mutex and stop the worker; a large feed
// takes a few minutes.
const syncTimeout = 15 * time.Minute

// triggerQueue is how many "sync now" requests may wait for the worker.
const triggerQueue = 16

// ErrAccessRevoked means Google rejected the user's refresh token; the user
// has to sign in again.
var ErrAccessRevoked = errors.New("refresh token rejected: invalid_grant")

var errEmptyFeed = errors.New("feed is empty, nothing deleted")

// Config holds the dependencies of a Syncer.
type Config struct {
	Store        *store.Store
	OAuth        *oauth2.Config
	Fetcher      *ics.Fetcher
	CalendarOpts []option.ClientOption // e.g. the endpoint of a fake API
	Limiter      *rate.Limiter         // paces every Calendar API request, shared by all users
	Interval     time.Duration
	Allowed      allowlist.Emails // emails whose mappings are synced
}

// Syncer copies the feed of each mapping into its calendar. Operations on
// mappings run one at a time, so a delete never races with a sync.
type Syncer struct {
	Config

	mu sync.Mutex // held for every per-mapping operation

	trigger chan string // mapping IDs to sync now, read by Run

	pendingMu sync.Mutex
	pending   map[string]triggerState // mapping IDs with a triggered sync queued or running

	// feeds caches the parsed feed of each mapping for the week view; the
	// mutex guards the map only, never a fetch, store read or parse
	feedsMu sync.Mutex
	feeds   map[string]cachedFeed
}

// triggerState is the progress of a triggered sync: queued until started; rerun
// asks for one more sync after the running one, for a trigger that came
// after the running sync loaded the filters.
type triggerState struct{ started, rerun bool }

// NewSyncer makes a Syncer.
func NewSyncer(cfg Config) *Syncer {
	return &Syncer{Config: cfg, trigger: make(chan string, triggerQueue), pending: map[string]triggerState{},
		feeds: map[string]cachedFeed{}}
}

// Run syncs every mapping now and on each tick of Interval, and the
// mappings passed to Trigger in between, one at a time, until ctx is done.
func (s *Syncer) Run(ctx context.Context) {
	s.syncAll(ctx)

	tick := time.NewTicker(s.Interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			s.syncAll(ctx)
		case id := <-s.trigger:
			s.syncTriggered(ctx, id)
		}
	}
}

// Trigger queues mapping id for a sync and marks it pending. A mapping
// already queued is not queued again: that sync has not loaded its filters
// yet. A mapping whose triggered sync runs gets one more sync after it,
// without a queue slot. It returns false, marking nothing, when the queue
// is full.
func (s *Syncer) Trigger(id string) bool {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	if st, ok := s.pending[id]; ok {
		if st.started {
			s.pending[id] = triggerState{started: true, rerun: true}
		}
		return true
	}
	select {
	case s.trigger <- id:
		s.pending[id] = triggerState{}
		return true
	default:
		return false
	}
}

// Pending reports whether mapping id waits for a triggered sync or runs it.
func (s *Syncer) Pending(id string) bool {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	_, ok := s.pending[id]
	return ok
}

// syncAll syncs every mapping; a failure of one mapping does not stop the
// others.
func (s *Syncer) syncAll(ctx context.Context) {
	ms, err := s.Store.AllMappings(ctx)
	if err != nil {
		slog.ErrorContext(ctx, "list mappings", "error", err)
		return
	}
	for _, m := range ms {
		if ctx.Err() != nil {
			return
		}
		if err = s.SyncMapping(ctx, m.ID); err != nil {
			slog.ErrorContext(ctx, "sync mapping", "mapping", m.ID, "error", err)
		}
	}
}

// syncTriggered syncs mapping id, again while it is triggered during the
// sync, then clears its pending mark. It runs on the Run goroutine, the
// only reader of s.trigger, so a rerun is never queued: a blocking send
// would deadlock on a full queue.
func (s *Syncer) syncTriggered(ctx context.Context, id string) {
	s.pendingMu.Lock()
	s.pending[id] = triggerState{started: true}
	s.pendingMu.Unlock()

	// rerun clears a rerun mark and reports it, or drops the entry
	rerun := func() bool {
		s.pendingMu.Lock()
		defer s.pendingMu.Unlock()
		if st, ok := s.pending[id]; ok && st.rerun && ctx.Err() == nil {
			s.pending[id] = triggerState{started: true}
			return true
		}
		delete(s.pending, id)
		return false
	}

	for {
		if err := s.SyncMapping(ctx, id); err != nil {
			slog.ErrorContext(ctx, "sync triggered mapping", "mapping", id, "error", err)
		}
		if !rerun() {
			return
		}
	}
}

// SyncMapping syncs mapping id. A failed sync is stored as the mapping's
// last error, keeping the previous feed state so the next run retries; the
// returned error is only about the store. A deleted mapping, or one whose
// owner is not in Allowed, is skipped.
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
	if !s.Allowed.Contains(m.UserEmail) {
		return nil
	}

	recordError := func(serr error) error {
		slog.WarnContext(ctx, "sync failed", "mapping", id, "error", serr)
		msg := serr.Error()
		if errors.Is(serr, ErrAccessRevoked) {
			msg = MsgAccessRevoked
		}
		if err := s.Store.RecordError(ctx, id, msg); err != nil {
			return fmt.Errorf("record error: %w", err)
		}
		return nil
	}

	sctx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()
	st, err := s.sync(sctx, m)
	if err != nil {
		return recordError(err)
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

	ctx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()

	m, err := s.Store.Mapping(ctx, id)
	if err != nil {
		return fmt.Errorf("load mapping: %w", err)
	}

	gc, err := s.Calendar(ctx, m.UserEmail)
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
	if err = gc.DeleteEvents(ctx, m.CalendarID, tagged); err != nil {
		return fmt.Errorf("purge events: %w", err)
	}

	if err = s.Store.DeleteMapping(ctx, id); err != nil {
		return fmt.Errorf("delete mapping: %w", err)
	}

	s.feedsMu.Lock()
	delete(s.feeds, id)
	s.feedsMu.Unlock()

	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()
	delete(s.pending, id)
	return nil
}

// filterSet loads the rules, hides and details of mapping id.
func (s *Syncer) filterSet(ctx context.Context, id string) (filter.Set, error) {
	rules, err := s.Store.Rules(ctx, id)
	if err != nil {
		return filter.Set{}, fmt.Errorf("rules: %w", err)
	}
	hides, err := s.Store.Hides(ctx, id)
	if err != nil {
		return filter.Set{}, fmt.Errorf("hides: %w", err)
	}
	details, err := s.Store.Details(ctx, id)
	if err != nil {
		return filter.Set{}, fmt.Errorf("details: %w", err)
	}
	return filter.Set{Rules: rules, Hides: hides, Details: details}, nil
}

// sync copies the feed of m, with the user's details and less the events
// its filters hide, into its calendar and returns the state to store.
func (s *Syncer) sync(ctx context.Context, m store.Mapping) (store.SyncState, error) {
	set, err := s.filterSet(ctx, m.ID)
	if err != nil {
		return store.SyncState{}, fmt.Errorf("load filters: %w", err)
	}
	if err = set.Validate(); err != nil {
		return store.SyncState{}, fmt.Errorf("validate filters: %w", err)
	}
	// filters changed since the last sync apply to the whole feed, even an
	// unchanged one; a write during this sync differs from fp, so the next
	// sync applies it
	fp := set.Fingerprint()
	refilter := fp != m.FiltersHash

	gc, err := s.Calendar(ctx, m.UserEmail)
	if err != nil {
		return store.SyncState{}, fmt.Errorf("calendar client: %w", err)
	}

	tz, err := gc.TimeZone(ctx, m.CalendarID)
	if err != nil {
		return store.SyncState{}, fmt.Errorf("calendar time zone: %w", err)
	}
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return store.SyncState{}, fmt.Errorf("load calendar time zone %q: %w", tz, err)
	}

	etag, lastModified := m.ETag, m.LastModified
	if refilter {
		etag, lastModified = "", ""
	}
	feed, err := s.Fetcher.Fetch(ctx, m.ICSURL, etag, lastModified)
	if err != nil {
		return store.SyncState{}, fmt.Errorf("fetch feed: %w", err)
	}

	// an unchanged feed keeps the note of the sync that applied it
	unchanged := store.SyncState{ETag: m.ETag, LastModified: m.LastModified, ContentHash: m.ContentHash,
		LastSync: time.Now(), Note: m.Note, FiltersHash: fp, CalendarTZ: tz}
	if feed.NotModified {
		// a 304 to a fetch without validators applied no filters: keep the
		// old fingerprint, so the next sync tries again
		if refilter {
			unchanged.FiltersHash = m.FiltersHash
		}
		// a sync that failed after storing its body leaves a body the
		// calendar does not hold; without validators the next fetch is a
		// 200 that stores the applied feed again
		stored, err := s.Store.FeedBodyHash(ctx, m.ID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return store.SyncState{}, fmt.Errorf("check feed body hash: %w", err)
		}
		if stored != m.ContentHash {
			unchanged.ETag, unchanged.LastModified = "", ""
		}
		return unchanged, nil
	}

	events, err := ics.Parse(bytes.NewReader(feed.Body))
	if err != nil {
		return store.SyncState{}, fmt.Errorf("parse feed: %w", err)
	}

	hash, err := ics.Hash(events)
	if err != nil {
		return store.SyncState{}, fmt.Errorf("hash events: %w", err)
	}
	// the week view reads the body sync fetched; it is saved before the
	// unchanged-hash return, so a mapping applied before bodies were stored
	// gets one, and before any calendar change, so the page shows the feed
	// even when apply fails
	saveBody := func() error {
		stored, err := s.Store.FeedBodyHash(ctx, m.ID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("load feed body hash: %w", err)
		}
		if stored == hash {
			return nil
		}
		if err = s.Store.SaveFeedBody(ctx, m.ID, hash, feed.Body); err != nil {
			return fmt.Errorf("save feed body: %w", err)
		}
		return nil
	}
	// an empty feed is saved only once the empty-feed guard lets it through;
	// one equal to the applied hash already passed it
	if len(events) > 0 || hash == m.ContentHash {
		if err := saveBody(); err != nil {
			return store.SyncState{}, fmt.Errorf("store feed: %w", err)
		}
	}
	if hash == m.ContentHash && !refilter {
		unchanged.ETag, unchanged.LastModified = feed.ETag, feed.LastModified
		return unchanged, nil
	}

	masters, overrides := splitEvents(ctx, m.ID, events)
	// details first, so title rules see the user's title
	masters, overrides, detailErr := withDetails(masters, overrides, set.Details, loc)
	if detailErr != nil {
		slog.WarnContext(ctx, "event details skipped", "mapping", m.ID, "error", detailErr)
	}
	kept := filterEvents(masters, overrides, set, loc)

	t := target{gc: gc, loc: loc, Target: gcal.Target{CalendarID: m.CalendarID, TimeZone: tz, MappingID: m.ID}}
	// the guard checks the unfiltered feed: a rule hiding every event still
	// deletes the copies
	tagged, err := t.listTagged(ctx, events)
	if err != nil {
		return store.SyncState{}, err
	}
	// the guard kept the copies of a non-empty feed; past it, an empty feed
	// is what Google ends up with, so the week view shows it too
	if len(events) == 0 {
		if err = saveBody(); err != nil {
			return store.SyncState{}, fmt.Errorf("store empty feed: %w", err)
		}
	}

	// a half-applied feed must be applied again even if it comes back
	// unchanged, so its validators and hash are dropped before the first
	// calendar change; a successful sync stores them again
	if err = s.Store.ResetFeed(ctx, m.ID); err != nil {
		return store.SyncState{}, fmt.Errorf("reset feed state: %w", err)
	}

	skipped, rejected, err := t.apply(ctx, kept.masters, kept.overrides, tagged)
	if err != nil {
		return store.SyncState{}, fmt.Errorf("apply events: %w", err)
	}

	return store.SyncState{ETag: feed.ETag, LastModified: feed.LastModified, ContentHash: hash, LastSync: time.Now(),
		Note: notes(skipped, rejected), FiltersHash: fp, CalendarTZ: tz}, nil
}

// notes describes the feed events a sync skipped; empty when none were.
func notes(skipped, rejected int) string {
	res := make([]string, 0, 2)
	if skipped > 0 {
		res = append(res, fmt.Sprintf("%d events skipped: UID already in calendar", skipped))
	}
	if rejected > 0 {
		res = append(res, fmt.Sprintf("%d events skipped: rejected by Google", rejected))
	}
	return strings.Join(res, ", ")
}

// instance identifies an event in a calendar: a master has an empty
// originalStart, an exception the normalised instance it replaces.
type instance struct{ uid, originalStart string }

// target is the calendar a sync writes to, with the owner's client.
type target struct {
	gcal.Target
	gc  *gcal.Client
	loc *time.Location // of Target.TimeZone
}

// listTagged lists the events tagged with the mapping. It refuses parsed
// feed events that are empty while tagged events exist.
func (t target) listTagged(ctx context.Context, events []ics.Event) ([]gcal.Event, error) {
	tagged, err := t.gc.Tagged(ctx, t.CalendarID, t.MappingID)
	if err != nil {
		return nil, fmt.Errorf("list tagged events: %w", err)
	}

	// a broken upstream returning an empty calendar must not wipe the copy
	if len(events) == 0 && len(tagged) > 0 {
		return nil, errEmptyFeed
	}
	return tagged, nil
}

// apply brings the tagged events of the mapping in line with the feed
// masters and overrides. It returns how many feed events the UID guard
// skipped and how many Google rejected.
func (t target) apply(ctx context.Context, masters, overrides []ics.Event, tagged []gcal.Event) (skipped, rejected int, err error) {
	// keyed by the hashed UID, the one Google lists for our copies
	live := make(map[instance]bool, len(masters)+len(overrides))
	for _, ev := range masters {
		live[instance{uid: t.ICalUID(ev.UID)}] = true
	}
	for _, ev := range overrides {
		live[instance{uid: t.ICalUID(ev.UID), originalStart: gcal.OriginalStart(*ev.RecurrenceID, t.loc)}] = true
	}

	if err = t.resetSeries(ctx, live, tagged); err != nil {
		return 0, 0, fmt.Errorf("reset series: %w", err)
	}

	ours := lo.SliceToMap(tagged, func(e gcal.Event) (string, bool) { return e.ICalUID, true })
	// UIDs whose master is not in the calendar, so their overrides are not
	// imported either
	absent := map[string]bool{}
	for _, ev := range masters {
		if !ours[t.ICalUID(ev.UID)] {
			// an invite from the feed already in the calendar carries the feed UID
			existing, err := t.gc.ByUID(ctx, t.CalendarID, ev.UID)
			if err != nil {
				return 0, 0, fmt.Errorf("check uid: %w", err)
			}
			if lo.ContainsBy(existing, func(e gcal.Event) bool { return e.Mapping != t.MappingID }) {
				slog.InfoContext(ctx, "event skipped, uid already in calendar", "mapping", t.MappingID, "uid", ev.UID)
				absent[ev.UID] = true
				skipped++
				continue
			}
		}
		imported, err := t.importEvent(ctx, ev)
		if err != nil {
			return 0, 0, fmt.Errorf("import master: %w", err)
		}
		if !imported {
			absent[ev.UID] = true
			rejected++
		}
	}
	for _, ev := range overrides {
		if absent[ev.UID] {
			continue
		}
		imported, err := t.importEvent(ctx, ev)
		if err != nil {
			return 0, 0, fmt.Errorf("import override: %w", err)
		}
		if !imported {
			rejected++
		}
	}

	removed := lo.Filter(tagged, func(e gcal.Event, _ int) bool { return !live[instance{uid: e.ICalUID}] })
	if err = t.gc.DeleteEvents(ctx, t.CalendarID, removed); err != nil {
		return 0, 0, fmt.Errorf("delete removed events: %w", err)
	}
	return skipped, rejected, nil
}

// resetSeries deletes each series that lost an override, so it is imported
// again: re-importing the master keeps the exception.
func (t target) resetSeries(ctx context.Context, live map[instance]bool, tagged []gcal.Event) error {
	reset := map[string]bool{}
	for _, e := range tagged {
		if e.OriginalStart != "" && live[instance{uid: e.ICalUID}] &&
			!live[instance{uid: e.ICalUID, originalStart: e.OriginalStart}] {
			reset[e.ICalUID] = true
		}
	}
	toReset := lo.Filter(tagged, func(e gcal.Event, _ int) bool { return reset[e.ICalUID] })
	return t.gc.DeleteEvents(ctx, t.CalendarID, toReset)
}

// importEvent imports ev and reports whether Google took it. A 400 is about
// the event itself: it is skipped, so one bad event does not block the rest
// of the feed.
func (t target) importEvent(ctx context.Context, ev ics.Event) (bool, error) {
	err := t.gc.Import(ctx, t.Target, ev)
	if gerr, ok := errors.AsType[*googleapi.Error](err); ok && gerr.Code == http.StatusBadRequest {
		slog.WarnContext(ctx, "event rejected by google", "mapping", t.MappingID, "uid", ev.UID, "error", err)
		return false, nil
	}
	return err == nil, err
}

// splitEvents returns the live masters and overrides of a feed. Cancelled
// masters are dropped, a cancelled override becomes an EXDATE of its master
// so the instance is never imported, and an override without a recurring
// master is skipped: Google has no instance for it to replace.
func splitEvents(ctx context.Context, mappingID string, events []ics.Event) (masters, overrides []ics.Event) {
	idx := map[string]int{}
	for _, ev := range events {
		if ev.RecurrenceID != nil || ev.Status == ics.StatusCancelled {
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
		case len(masters[i].RRules) == 0:
			slog.InfoContext(ctx, "override of a non-recurring master skipped", "mapping", mappingID, "uid", ev.UID)
		case ev.Status == ics.StatusCancelled:
			// clipped, so the feed's slice is never written through: the
			// week view splits a cached feed
			masters[i].ExDates = append(slices.Clip(masters[i].ExDates), *ev.RecurrenceID)
		default:
			overrides = append(overrides, ev)
		}
	}
	return masters, overrides
}

// Calendar makes a Calendar client acting as user email. A refresh token
// Google no longer accepts gives ErrAccessRevoked.
func (s *Syncer) Calendar(ctx context.Context, email string) (*gcal.Client, error) {
	u, err := s.Store.User(ctx, email)
	if err != nil {
		return nil, fmt.Errorf("load user: %w", err)
	}
	return s.newCalendar(ctx, u.RefreshToken)
}

// newCalendar makes a Calendar client from a refresh token; it is the one
// place that builds one. A refresh token Google no longer accepts gives
// ErrAccessRevoked.
func (c Config) newCalendar(ctx context.Context, refresh redact.Secret) (*gcal.Client, error) {
	ts := c.OAuth.TokenSource(ctx, &oauth2.Token{RefreshToken: string(refresh)})
	// refresh now, so a revoked token is told apart from API errors
	if _, err := ts.Token(); err != nil {
		if rerr, ok := errors.AsType[*oauth2.RetrieveError](err); ok && rerr.ErrorCode == "invalid_grant" {
			return nil, ErrAccessRevoked
		}
		return nil, fmt.Errorf("refresh access token: %w", err)
	}

	gc, err := gcal.NewClient(ctx, oauth2.NewClient(ctx, ts), c.Limiter, c.CalendarOpts...)
	if err != nil {
		return nil, fmt.Errorf("new calendar client: %w", err)
	}
	return gc, nil
}
