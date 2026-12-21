package store

import (
	"context"
	"database/sql"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Semior001/calsync/internal/filter"
	"github.com/Semior001/calsync/internal/redact"
)

func openStore(t *testing.T) (s *Store, path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "calsync.db")
	s, err := Open(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func TestOpen_MigrationsIdempotent(t *testing.T) {
	ctx := t.Context()
	s, path := openStore(t)
	require.NoError(t, s.UpsertUser(ctx, "a@example.com", "rt"))
	require.NoError(t, s.Close())

	s, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	var version int
	require.NoError(t, s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version))
	files, err := migrations.ReadDir("migrations")
	require.NoError(t, err)
	assert.Equal(t, len(files), version)

	u, err := s.User(ctx, "a@example.com")
	require.NoError(t, err)
	assert.Equal(t, redact.Secret("rt"), u.RefreshToken)
}

// openAtVersionWithUser builds a database at path with the first n migrations
// applied and user a@x inserted, and returns it without the later ones.
func openAtVersionWithUser(t *testing.T, path string, n int) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	require.NoError(t, err)
	s := &Store{db: db}
	files, err := fs.Glob(migrations, "migrations/*.sql")
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(files), n)
	for i, name := range files[:n] {
		body, err := migrations.ReadFile(name)
		require.NoError(t, err)
		require.NoError(t, s.apply(t.Context(), i+1, string(body)))
	}
	now := time.Now().UTC()
	_, err = s.db.ExecContext(t.Context(), `INSERT INTO users (email, refresh_token, created_at, updated_at) VALUES ('a@x', 'rt', ?, ?)`, now, now)
	require.NoError(t, err)
	return s
}

func TestOpen_NoteMigration(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "calsync.db")

	// a version 1 database, as the first release left it
	s := openAtVersionWithUser(t, path, 1)
	now := time.Now().UTC()
	for id, lastError := range map[string]string{
		"skip":   "2 events skipped: UID already in calendar",
		"reject": "1 events skipped: rejected by Google",
		"both":   "1 events skipped: UID already in calendar, 3 events skipped: rejected by Google",
		"error":  "fetch feed: unexpected status 500",
		"clean":  "",
	} {
		_, err := s.db.ExecContext(ctx, `INSERT INTO mappings (id, user_email, ics_url, calendar_id, calendar_name, last_error, created_at)
			VALUES (?, 'a@x', 'https://x.test/f.ics', ?, 'n', ?, ?)`, id, "cal-"+id, lastError, now)
		require.NoError(t, err)
	}
	require.NoError(t, s.db.Close())

	s, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	tests := []struct{ id, lastError, note string }{
		{id: "skip", note: "2 events skipped: UID already in calendar"},
		{id: "reject", note: "1 events skipped: rejected by Google"},
		{id: "both", note: "1 events skipped: UID already in calendar, 3 events skipped: rejected by Google"},
		{id: "error", lastError: "fetch feed: unexpected status 500"},
		{id: "clean"},
	}
	for _, tt := range tests {
		m, err := s.Mapping(ctx, tt.id)
		require.NoError(t, err, tt.id)
		assert.Equal(t, tt.lastError, m.LastError, tt.id)
		assert.Equal(t, tt.note, m.Note, tt.id)
	}
}

func TestOpen_ShortUIDsMigration(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "calsync.db")

	// a version 2 database with feed state set
	s := openAtVersionWithUser(t, path, 2)
	now := time.Now().UTC().Truncate(time.Second)
	_, err := s.db.ExecContext(ctx, `INSERT INTO mappings (id, user_email, ics_url, calendar_id, calendar_name,
			etag, last_modified, content_hash, last_sync, last_error, note, created_at)
		VALUES ('m', 'a@x', 'https://x.test/f.ics', 'cal-m', 'n', '"e1"', 'Mon, 01 Jan 2026 00:00:00 GMT', 'h1', ?, 'boom', 'a note', ?)`,
		now, now)
	require.NoError(t, err)
	require.NoError(t, s.db.Close())

	s, err = Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	m, err := s.Mapping(ctx, "m")
	require.NoError(t, err)
	assert.Empty(t, m.ETag)
	assert.Empty(t, m.LastModified)
	assert.Empty(t, m.ContentHash)
	assert.Equal(t, "a@x", m.UserEmail)
	assert.Equal(t, redact.Secret("https://x.test/f.ics"), m.ICSURL)
	assert.Equal(t, "cal-m", m.CalendarID)
	assert.Equal(t, "n", m.CalendarName)
	assert.True(t, now.Equal(m.LastSync), "last sync %v", m.LastSync)
	assert.Equal(t, "boom", m.LastError)
	assert.Equal(t, "a note", m.Note)
}

func TestOpen_FiltersMigration(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "calsync.db")

	// a version 3 database with feed state set
	s := openAtVersionWithUser(t, path, 3)
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `INSERT INTO mappings (id, user_email, ics_url, calendar_id, calendar_name,
			etag, content_hash, created_at)
		VALUES ('m', 'a@x', 'https://x.test/f.ics', 'cal-m', 'n', '"e1"', 'h1', ?)`, now)
	require.NoError(t, err)
	require.NoError(t, s.db.Close())

	s, err = Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	m, err := s.Mapping(ctx, "m")
	require.NoError(t, err)
	// 0005 clears the ETag; the content hash is the feed state both keep
	assert.Equal(t, "h1", m.ContentHash, "feed state kept: no filters is the fingerprint ''")
	assert.Empty(t, m.FiltersHash)

	rs, err := s.Rules(ctx, "m")
	require.NoError(t, err)
	assert.Empty(t, rs)
	hs, err := s.Hides(ctx, "m")
	require.NoError(t, err)
	assert.Empty(t, hs)
}

func TestOpen_FeedCacheMigration(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "calsync.db")

	// a version 4 database with feed state set
	s := openAtVersionWithUser(t, path, 4)
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `INSERT INTO mappings (id, user_email, ics_url, calendar_id, calendar_name,
			etag, last_modified, content_hash, filters_hash, created_at)
		VALUES ('m', 'a@x', 'https://x.test/f.ics', 'cal-m', 'n', '"e1"', 'Mon, 01 Jan 2026 00:00:00 GMT', 'h1', 'f1', ?)`, now)
	require.NoError(t, err)
	require.NoError(t, s.db.Close())

	s, err = Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })

	m, err := s.Mapping(ctx, "m")
	require.NoError(t, err)
	assert.Empty(t, m.ETag, "validators cleared, so the next fetch is a 200")
	assert.Empty(t, m.LastModified)
	assert.Equal(t, "h1", m.ContentHash, "content hash kept, so nothing is imported again")
	assert.Equal(t, "f1", m.FiltersHash)
	assert.Empty(t, m.CalendarTZ)

	_, err = s.FeedBodyHash(ctx, "m")
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func TestOpen_Pragmas(t *testing.T) {
	s, _ := openStore(t)
	var fk int
	require.NoError(t, s.db.QueryRowContext(t.Context(), "PRAGMA foreign_keys").Scan(&fk))
	assert.Equal(t, 1, fk)
	var mode string
	require.NoError(t, s.db.QueryRowContext(t.Context(), "PRAGMA journal_mode").Scan(&mode))
	assert.Equal(t, "wal", mode)
}

func TestOpen_BadPath(t *testing.T) {
	_, err := Open(t.Context(), filepath.Join(t.TempDir(), "missing", "dir", "calsync.db"))
	require.Error(t, err)
}

func TestUsers(t *testing.T) {
	ctx := t.Context()

	t.Run("not found", func(t *testing.T) {
		s, _ := openStore(t)
		_, err := s.User(ctx, "nobody@example.com")
		require.ErrorIs(t, err, sql.ErrNoRows)
	})

	t.Run("round trip", func(t *testing.T) {
		s, _ := openStore(t)
		require.NoError(t, s.UpsertUser(ctx, "a@example.com", "rt1"))
		u, err := s.User(ctx, "a@example.com")
		require.NoError(t, err)
		assert.Equal(t, "a@example.com", u.Email)
		assert.Equal(t, redact.Secret("rt1"), u.RefreshToken)
		assert.WithinDuration(t, time.Now(), u.CreatedAt, time.Minute)
		assert.Equal(t, u.CreatedAt, u.UpdatedAt)
	})

	t.Run("new token replaces old", func(t *testing.T) {
		s, _ := openStore(t)
		require.NoError(t, s.UpsertUser(ctx, "a@example.com", "rt1"))
		require.NoError(t, s.UpsertUser(ctx, "a@example.com", "rt2"))
		u, err := s.User(ctx, "a@example.com")
		require.NoError(t, err)
		assert.Equal(t, redact.Secret("rt2"), u.RefreshToken)
	})

	t.Run("empty token keeps old", func(t *testing.T) {
		s, _ := openStore(t)
		require.NoError(t, s.UpsertUser(ctx, "a@example.com", "rt1"))
		before, err := s.User(ctx, "a@example.com")
		require.NoError(t, err)
		require.NoError(t, s.UpsertUser(ctx, "a@example.com", ""))
		u, err := s.User(ctx, "a@example.com")
		require.NoError(t, err)
		assert.Equal(t, redact.Secret("rt1"), u.RefreshToken)
		assert.Equal(t, before.CreatedAt, u.CreatedAt)
		assert.False(t, u.UpdatedAt.Before(before.UpdatedAt))
	})
}

func TestMappings(t *testing.T) {
	ctx := t.Context()
	// seed opens a store of its own for each subtest, with mappings a1 and a2
	// of user a and b1 of user b, created in that order
	seed := func(t *testing.T) (s *Store, a1, a2, b1 Mapping) {
		t.Helper()
		s, _ = openStore(t)
		require.NoError(t, s.UpsertUser(ctx, "a@example.com", "rt"))
		require.NoError(t, s.UpsertUser(ctx, "b@example.com", "rt"))
		create := func(email, id string) Mapping {
			m, err := s.CreateMapping(ctx, Mapping{UserEmail: email, ICSURL: redact.Secret("https://x.test/" + id + ".ics"),
				CalendarID: "cal-" + id, CalendarName: strings.ToUpper(id)})
			require.NoError(t, err)
			return m
		}
		return s, create("a@example.com", "a1"), create("a@example.com", "a2"), create("b@example.com", "b1")
	}

	t.Run("create", func(t *testing.T) {
		_, a1, a2, _ := seed(t)
		// gcal.Target.ICalUID hashes "<mapping ID>/<feed UID>", which is
		// unambiguous only while the ID has no "/"
		assert.Regexp(t, `^[0-9a-f]{16}$`, a1.ID)
		assert.False(t, a1.CreatedAt.IsZero())
		assert.NotEqual(t, a1.ID, a2.ID)
	})

	t.Run("get", func(t *testing.T) {
		s, a1, _, _ := seed(t)
		m, err := s.Mapping(ctx, a1.ID)
		require.NoError(t, err)
		assert.Equal(t, a1.ID, m.ID)
		assert.Equal(t, "a@example.com", m.UserEmail)
		assert.Equal(t, redact.Secret("https://x.test/a1.ics"), m.ICSURL)
		assert.Equal(t, "cal-a1", m.CalendarID)
		assert.Equal(t, "A1", m.CalendarName)
		assert.True(t, m.LastSync.IsZero())
		assert.Empty(t, m.LastError)
		assert.Empty(t, m.FiltersHash)
		assert.Empty(t, m.CalendarTZ)
		assert.True(t, a1.CreatedAt.Equal(m.CreatedAt))
	})

	t.Run("user mappings", func(t *testing.T) {
		s, a1, a2, _ := seed(t)
		ms, err := s.UserMappings(ctx, "a@example.com")
		require.NoError(t, err)
		require.Len(t, ms, 2)
		assert.Equal(t, []string{a1.ID, a2.ID}, []string{ms[0].ID, ms[1].ID})

		ms, err = s.UserMappings(ctx, "nobody@example.com")
		require.NoError(t, err)
		assert.Empty(t, ms)
	})

	t.Run("all mappings oldest first", func(t *testing.T) {
		s, a1, a2, b1 := seed(t)
		ms, err := s.AllMappings(ctx)
		require.NoError(t, err)
		require.Len(t, ms, 3)
		assert.Equal(t, []string{a1.ID, a2.ID, b1.ID}, []string{ms[0].ID, ms[1].ID, ms[2].ID})
	})

	t.Run("record sync", func(t *testing.T) {
		s, a1, _, _ := seed(t)
		require.NoError(t, s.RecordError(ctx, a1.ID, "boom"))
		at := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
		require.NoError(t, s.RecordSync(ctx, a1.ID, SyncState{ETag: `"e1"`, LastModified: "Mon, 14 Dec 2026 10:00:00 GMT",
			ContentHash: "h1", LastSync: at, Note: "2 events skipped", FiltersHash: "f1", CalendarTZ: "Europe/Berlin"}))
		m, err := s.Mapping(ctx, a1.ID)
		require.NoError(t, err)
		assert.Equal(t, "f1", m.FiltersHash)
		assert.Equal(t, "Europe/Berlin", m.CalendarTZ)
		assert.Equal(t, `"e1"`, m.ETag)
		assert.Equal(t, "Mon, 14 Dec 2026 10:00:00 GMT", m.LastModified)
		assert.Equal(t, "h1", m.ContentHash)
		assert.True(t, at.Equal(m.LastSync))
		assert.Equal(t, "2 events skipped", m.Note)
		assert.Empty(t, m.LastError, "a successful sync clears the error")

		require.NoError(t, s.RecordSync(ctx, a1.ID, SyncState{ETag: `"e1"`, ContentHash: "h1", LastSync: at}))
		m, err = s.Mapping(ctx, a1.ID)
		require.NoError(t, err)
		assert.Empty(t, m.FiltersHash, "no filters recorded as ''")
		assert.Empty(t, m.CalendarTZ, "RecordSync writes the whole state")
	})

	t.Run("record error keeps sync state", func(t *testing.T) {
		s, a1, _, _ := seed(t)
		require.NoError(t, s.RecordSync(ctx, a1.ID, SyncState{ETag: `"e1"`, ContentHash: "h1", LastSync: time.Now(),
			Note: "1 events skipped"}))
		require.NoError(t, s.RecordError(ctx, a1.ID, "fetch: status 500"))
		m, err := s.Mapping(ctx, a1.ID)
		require.NoError(t, err)
		assert.Equal(t, "fetch: status 500", m.LastError)
		assert.Equal(t, "1 events skipped", m.Note, "note of the applied feed kept")
		assert.Equal(t, `"e1"`, m.ETag)
		assert.Equal(t, "h1", m.ContentHash)
		assert.False(t, m.LastSync.IsZero())
	})

	t.Run("reset feed forgets feed state", func(t *testing.T) {
		s, a1, _, _ := seed(t)
		require.NoError(t, s.RecordSync(ctx, a1.ID, SyncState{ETag: `"e1"`, LastModified: "Mon, 14 Dec 2026 10:00:00 GMT",
			ContentHash: "h1", LastSync: time.Now(), Note: "1 events skipped"}))
		require.NoError(t, s.ResetFeed(ctx, a1.ID))
		m, err := s.Mapping(ctx, a1.ID)
		require.NoError(t, err)
		assert.Empty(t, m.ETag)
		assert.Empty(t, m.LastModified)
		assert.Empty(t, m.ContentHash)
		assert.Equal(t, "1 events skipped", m.Note, "note kept")
		assert.False(t, m.LastSync.IsZero(), "last good sync time kept")
		require.ErrorIs(t, s.ResetFeed(ctx, "missing"), sql.ErrNoRows)
	})

	t.Run("duplicate calendar", func(t *testing.T) {
		s, _, _, _ := seed(t)
		_, err := s.CreateMapping(ctx, Mapping{UserEmail: "b@example.com", ICSURL: "https://x.test/dup.ics",
			CalendarID: "cal-a1", CalendarName: "dup"})
		require.ErrorIs(t, err, ErrCalendarTaken)
	})

	t.Run("unknown user", func(t *testing.T) {
		s, _, _, _ := seed(t)
		_, err := s.CreateMapping(ctx, Mapping{UserEmail: "nobody@example.com", ICSURL: "https://x.test/n.ics",
			CalendarID: "cal-n", CalendarName: "N"})
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrCalendarTaken)
		assert.Contains(t, err.Error(), "FOREIGN KEY")
	})

	t.Run("delete", func(t *testing.T) {
		s, a1, a2, _ := seed(t)
		require.NoError(t, s.DeleteMapping(ctx, a2.ID))
		_, err := s.Mapping(ctx, a2.ID)
		require.ErrorIs(t, err, sql.ErrNoRows)
		_, err = s.Mapping(ctx, a1.ID)
		require.NoError(t, err, "other mappings kept")
	})

	t.Run("not found", func(t *testing.T) {
		s, _, _, _ := seed(t)
		_, err := s.Mapping(ctx, "missing")
		require.ErrorIs(t, err, sql.ErrNoRows)
		require.ErrorIs(t, s.DeleteMapping(ctx, "missing"), sql.ErrNoRows)
		require.ErrorIs(t, s.RecordSync(ctx, "missing", SyncState{LastSync: time.Now()}), sql.ErrNoRows)
		require.ErrorIs(t, s.RecordError(ctx, "missing", "x"), sql.ErrNoRows)
	})
}

func TestOpen_PathWithURISpecials(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a?b#c%d")
	require.NoError(t, os.Mkdir(dir, 0o700))
	path := filepath.Join(dir, "calsync.db")

	s, err := Open(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, s.UpsertUser(t.Context(), "a@example.com", "rt"))
	require.NoError(t, s.Close())

	_, err = os.Stat(path)
	require.NoError(t, err, "database created at the exact path")
}

func TestStore_ContextCanceled(t *testing.T) {
	s, _ := openStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := s.AllMappings(ctx)
	require.Error(t, err)
}

func TestFilters(t *testing.T) {
	ctx := t.Context()
	// seed opens a store of its own for each subtest, with mapping a of user
	// a and mapping b of user b
	seed := func(t *testing.T) (s *Store, a, b Mapping) {
		t.Helper()
		s, _ = openStore(t)
		require.NoError(t, s.UpsertUser(ctx, "a@example.com", "rt"))
		require.NoError(t, s.UpsertUser(ctx, "b@example.com", "rt"))
		a, err := s.CreateMapping(ctx, Mapping{UserEmail: "a@example.com", ICSURL: "https://x.test/a.ics",
			CalendarID: "cal-a", CalendarName: "A"})
		require.NoError(t, err)
		b, err = s.CreateMapping(ctx, Mapping{UserEmail: "b@example.com", ICSURL: "https://x.test/b.ics",
			CalendarID: "cal-b", CalendarName: "B"})
		require.NoError(t, err)
		return s, a, b
	}
	rule := func(mappingID, name string) filter.Rule {
		return filter.Rule{MappingID: mappingID, Name: name, Enabled: true, Match: filter.MatchAny,
			Conditions: []filter.Condition{
				{Field: filter.FieldTitle, Op: filter.OpContains, Value: "standup"},
				{Field: filter.FieldLength, Op: filter.OpAtLeast, Value: "60"},
			}}
	}

	t.Run("rule round trip", func(t *testing.T) {
		s, a, _ := seed(t)
		saved, err := s.SaveRule(ctx, rule(a.ID, "noise"))
		require.NoError(t, err)
		assert.Regexp(t, `^[0-9a-f]{16}$`, saved.ID)
		assert.False(t, saved.CreatedAt.IsZero())

		got, err := s.Rule(ctx, a.ID, saved.ID)
		require.NoError(t, err)
		assert.Equal(t, saved.ID, got.ID)
		assert.Equal(t, a.ID, got.MappingID)
		assert.Equal(t, "noise", got.Name)
		assert.True(t, got.Enabled)
		assert.Equal(t, filter.MatchAny, got.Match)
		assert.Equal(t, rule(a.ID, "").Conditions, got.Conditions)
		assert.True(t, saved.CreatedAt.Equal(got.CreatedAt))
	})

	t.Run("update", func(t *testing.T) {
		s, a, _ := seed(t)
		saved, err := s.SaveRule(ctx, rule(a.ID, "noise"))
		require.NoError(t, err)

		upd := saved
		upd.Name = "renamed"
		upd.Enabled = false // ignored: SetRuleEnabled owns it
		upd.Match = filter.MatchAll
		upd.Conditions = []filter.Condition{{Field: filter.FieldShow, Op: filter.OpIs, Value: filter.ShowFree}}
		upd.CreatedAt = time.Time{}
		got, err := s.SaveRule(ctx, upd)
		require.NoError(t, err)
		assert.Equal(t, saved.ID, got.ID)
		assert.Equal(t, "renamed", got.Name)
		assert.True(t, got.Enabled, "enabled kept")
		assert.Equal(t, filter.MatchAll, got.Match)
		assert.Equal(t, upd.Conditions, got.Conditions)
		assert.True(t, saved.CreatedAt.Equal(got.CreatedAt), "creation time kept")

		rs, err := s.Rules(ctx, a.ID)
		require.NoError(t, err)
		require.Len(t, rs, 1)
		assert.Equal(t, "renamed", rs[0].Name)
	})

	t.Run("set enabled", func(t *testing.T) {
		s, a, b := seed(t)
		saved, err := s.SaveRule(ctx, rule(a.ID, "noise"))
		require.NoError(t, err)

		require.NoError(t, s.SetRuleEnabled(ctx, a.ID, saved.ID, false))
		got, err := s.Rule(ctx, a.ID, saved.ID)
		require.NoError(t, err)
		assert.False(t, got.Enabled)
		assert.Equal(t, saved.Name, got.Name, "the rest kept")
		assert.Equal(t, saved.Conditions, got.Conditions)

		require.NoError(t, s.SetRuleEnabled(ctx, a.ID, saved.ID, true))
		got, err = s.Rule(ctx, a.ID, saved.ID)
		require.NoError(t, err)
		assert.True(t, got.Enabled)

		require.ErrorIs(t, s.SetRuleEnabled(ctx, a.ID, "missing", true), sql.ErrNoRows)
		require.ErrorIs(t, s.SetRuleEnabled(ctx, b.ID, saved.ID, false), sql.ErrNoRows, "rule of another mapping")
	})

	t.Run("rules oldest first", func(t *testing.T) {
		s, a, b := seed(t)
		r1, err := s.SaveRule(ctx, rule(a.ID, "first"))
		require.NoError(t, err)
		_, err = s.SaveRule(ctx, rule(b.ID, "other mapping"))
		require.NoError(t, err)
		r2, err := s.SaveRule(ctx, rule(a.ID, "second"))
		require.NoError(t, err)
		// same creation time: the ID breaks the tie; an hour back, so r3 sorts
		// last even if the wall clock steps back between inserts
		_, err = s.db.ExecContext(ctx, `UPDATE filter_rules SET created_at = ? WHERE mapping_id = ?`,
			r1.CreatedAt.Add(-time.Hour), a.ID)
		require.NoError(t, err)
		r3, err := s.SaveRule(ctx, rule(a.ID, "third"))
		require.NoError(t, err)

		rs, err := s.Rules(ctx, a.ID)
		require.NoError(t, err)
		require.Len(t, rs, 3)
		first, second := r1.ID, r2.ID
		if second < first {
			first, second = second, first
		}
		assert.Equal(t, []string{first, second, r3.ID}, []string{rs[0].ID, rs[1].ID, rs[2].ID})

		rs, err = s.Rules(ctx, "missing")
		require.NoError(t, err)
		assert.Empty(t, rs)
	})

	t.Run("delete rule", func(t *testing.T) {
		s, a, _ := seed(t)
		r1, err := s.SaveRule(ctx, rule(a.ID, "first"))
		require.NoError(t, err)
		r2, err := s.SaveRule(ctx, rule(a.ID, "second"))
		require.NoError(t, err)
		require.NoError(t, s.DeleteRule(ctx, a.ID, r1.ID))
		_, err = s.Rule(ctx, a.ID, r1.ID)
		require.ErrorIs(t, err, sql.ErrNoRows)
		require.ErrorIs(t, s.DeleteRule(ctx, a.ID, r1.ID), sql.ErrNoRows)
		_, err = s.Rule(ctx, a.ID, r2.ID)
		require.NoError(t, err, "other rules kept")
	})

	t.Run("rule of another mapping", func(t *testing.T) {
		s, a, b := seed(t)
		rb, err := s.SaveRule(ctx, rule(b.ID, "theirs"))
		require.NoError(t, err)

		_, err = s.Rule(ctx, a.ID, rb.ID)
		require.ErrorIs(t, err, sql.ErrNoRows)

		upd := rb
		upd.MappingID = a.ID
		upd.Name = "stolen"
		_, err = s.SaveRule(ctx, upd)
		require.ErrorIs(t, err, sql.ErrNoRows)

		require.ErrorIs(t, s.DeleteRule(ctx, a.ID, rb.ID), sql.ErrNoRows)

		got, err := s.Rule(ctx, b.ID, rb.ID)
		require.NoError(t, err, "rule kept")
		assert.Equal(t, "theirs", got.Name)
		assert.Equal(t, b.ID, got.MappingID)
	})

	t.Run("rule of a missing mapping", func(t *testing.T) {
		s, _, _ := seed(t)
		_, err := s.SaveRule(ctx, rule("missing", "x"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FOREIGN KEY")
	})

	t.Run("hides", func(t *testing.T) {
		s, a, b := seed(t)
		require.NoError(t, s.Hide(ctx, a.ID, filter.Hide{UID: "u2", Key: ""}))
		require.NoError(t, s.Hide(ctx, a.ID, filter.Hide{UID: "u1", Key: "2026-12-18T10:00:00Z"}))
		require.NoError(t, s.Hide(ctx, a.ID, filter.Hide{UID: "u1", Key: ""}))
		require.NoError(t, s.Hide(ctx, b.ID, filter.Hide{UID: "u1", Key: ""}))

		hs, err := s.Hides(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, []filter.Hide{{UID: "u1"}, {UID: "u1", Key: "2026-12-18T10:00:00Z"}, {UID: "u2"}}, hs)

		require.NoError(t, s.Unhide(ctx, a.ID, filter.Hide{UID: "u1", Key: ""}))
		hs, err = s.Hides(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, []filter.Hide{{UID: "u1", Key: "2026-12-18T10:00:00Z"}, {UID: "u2"}}, hs,
			"only the series hide removed")

		require.ErrorIs(t, s.Unhide(ctx, a.ID, filter.Hide{UID: "u1", Key: ""}), sql.ErrNoRows)
		require.ErrorIs(t, s.Unhide(ctx, a.ID, filter.Hide{UID: "missing", Key: ""}), sql.ErrNoRows)

		hs, err = s.Hides(ctx, b.ID)
		require.NoError(t, err)
		assert.Equal(t, []filter.Hide{{UID: "u1"}}, hs, "hides of another mapping kept")
	})

	t.Run("duplicate hide", func(t *testing.T) {
		s, a, _ := seed(t)
		require.NoError(t, s.Hide(ctx, a.ID, filter.Hide{UID: "u1", Key: "2026-12-18"}))
		require.NoError(t, s.Hide(ctx, a.ID, filter.Hide{UID: "u1", Key: "2026-12-18"}))
		hs, err := s.Hides(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, []filter.Hide{{UID: "u1", Key: "2026-12-18"}}, hs)
	})

	t.Run("hide of a missing mapping", func(t *testing.T) {
		s, _, _ := seed(t)
		err := s.Hide(ctx, "missing", filter.Hide{UID: "u1", Key: ""})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FOREIGN KEY")
	})

	t.Run("cascade on mapping delete", func(t *testing.T) {
		s, a, b := seed(t)
		_, err := s.SaveRule(ctx, rule(a.ID, "a rule"))
		require.NoError(t, err)
		rb, err := s.SaveRule(ctx, rule(b.ID, "b rule"))
		require.NoError(t, err)
		require.NoError(t, s.Hide(ctx, a.ID, filter.Hide{UID: "u1", Key: ""}))
		require.NoError(t, s.Hide(ctx, b.ID, filter.Hide{UID: "u1", Key: ""}))

		require.NoError(t, s.DeleteMapping(ctx, a.ID))

		var n int
		require.NoError(t, s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM filter_rules WHERE mapping_id = ?`, a.ID).Scan(&n))
		assert.Zero(t, n, "rules deleted")
		require.NoError(t, s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM event_hides WHERE mapping_id = ?`, a.ID).Scan(&n))
		assert.Zero(t, n, "hides deleted")

		rs, err := s.Rules(ctx, b.ID)
		require.NoError(t, err)
		require.Len(t, rs, 1)
		assert.Equal(t, rb.ID, rs[0].ID)
		hs, err := s.Hides(ctx, b.ID)
		require.NoError(t, err)
		assert.Len(t, hs, 1)
	})
}

func TestFeedBodies(t *testing.T) {
	ctx := t.Context()
	// seed opens a store of its own for each subtest, with mappings a and b
	seed := func(t *testing.T) (s *Store, a, b Mapping) {
		t.Helper()
		s, _ = openStore(t)
		require.NoError(t, s.UpsertUser(ctx, "a@example.com", "rt"))
		a, err := s.CreateMapping(ctx, Mapping{UserEmail: "a@example.com", ICSURL: "https://x.test/a.ics",
			CalendarID: "cal-a", CalendarName: "A"})
		require.NoError(t, err)
		b, err = s.CreateMapping(ctx, Mapping{UserEmail: "a@example.com", ICSURL: "https://x.test/b.ics",
			CalendarID: "cal-b", CalendarName: "B"})
		require.NoError(t, err)
		return s, a, b
	}
	body := []byte(strings.Repeat("BEGIN:VEVENT\r\nSUMMARY:standup\r\nEND:VEVENT\r\n", 100))

	t.Run("none", func(t *testing.T) {
		s, a, _ := seed(t)
		_, err := s.FeedBodyHash(ctx, a.ID)
		require.ErrorIs(t, err, sql.ErrNoRows)
		_, _, err = s.FeedBody(ctx, a.ID)
		require.ErrorIs(t, err, sql.ErrNoRows)
	})

	t.Run("round trip", func(t *testing.T) {
		s, a, b := seed(t)
		require.NoError(t, s.SaveFeedBody(ctx, a.ID, "h1", body))

		hash, err := s.FeedBodyHash(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "h1", hash)

		hash, got, err := s.FeedBody(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "h1", hash)
		assert.Equal(t, body, got)

		var stored []byte
		require.NoError(t, s.db.QueryRowContext(ctx,
			`SELECT body FROM feed_bodies WHERE mapping_id = ?`, a.ID).Scan(&stored))
		assert.Less(t, len(stored), len(body), "stored gzipped")

		_, err = s.FeedBodyHash(ctx, b.ID)
		require.ErrorIs(t, err, sql.ErrNoRows, "other mappings have no body")
	})

	t.Run("upsert replaces", func(t *testing.T) {
		s, a, _ := seed(t)
		require.NoError(t, s.SaveFeedBody(ctx, a.ID, "h1", body))
		require.NoError(t, s.SaveFeedBody(ctx, a.ID, "h2", []byte("new body")))

		hash, got, err := s.FeedBody(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "h2", hash)
		assert.Equal(t, []byte("new body"), got)

		var n int
		require.NoError(t, s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM feed_bodies WHERE mapping_id = ?`, a.ID).Scan(&n))
		assert.Equal(t, 1, n)
	})

	t.Run("missing mapping", func(t *testing.T) {
		s, _, _ := seed(t)
		err := s.SaveFeedBody(ctx, "missing", "h1", body)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FOREIGN KEY")
	})

	t.Run("cascade on mapping delete", func(t *testing.T) {
		s, a, b := seed(t)
		require.NoError(t, s.SaveFeedBody(ctx, a.ID, "h1", body))
		require.NoError(t, s.SaveFeedBody(ctx, b.ID, "h2", body))

		require.NoError(t, s.DeleteMapping(ctx, a.ID))

		var n int
		require.NoError(t, s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM feed_bodies WHERE mapping_id = ?`, a.ID).Scan(&n))
		assert.Zero(t, n, "body deleted")
		hash, err := s.FeedBodyHash(ctx, b.ID)
		require.NoError(t, err, "other bodies kept")
		assert.Equal(t, "h2", hash)
	})

	t.Run("reset feed keeps the body", func(t *testing.T) {
		s, a, _ := seed(t)
		require.NoError(t, s.SaveFeedBody(ctx, a.ID, "h1", body))
		require.NoError(t, s.ResetFeed(ctx, a.ID))
		hash, err := s.FeedBodyHash(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, "h1", hash)
	})

	t.Run("corrupt body", func(t *testing.T) {
		tests := []struct {
			name    string
			corrupt func(stored []byte) []byte
		}{
			{name: "not a gzip header", corrupt: func([]byte) []byte { return []byte("not gzip") }},
			{name: "truncated gzip stream", corrupt: func(stored []byte) []byte { return stored[:len(stored)/2] }},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				s, a, _ := seed(t)
				require.NoError(t, s.SaveFeedBody(ctx, a.ID, "h1", body))
				var stored []byte
				require.NoError(t, s.db.QueryRowContext(ctx,
					`SELECT body FROM feed_bodies WHERE mapping_id = ?`, a.ID).Scan(&stored))
				_, err := s.db.ExecContext(ctx, `UPDATE feed_bodies SET body = ? WHERE mapping_id = ?`,
					tt.corrupt(stored), a.ID)
				require.NoError(t, err)
				_, _, err = s.FeedBody(ctx, a.ID)
				require.Error(t, err)
			})
		}
	})
}

func TestDetails(t *testing.T) {
	ctx := t.Context()
	// seed opens a store of its own for each subtest, with mappings a and b
	seed := func(t *testing.T) (s *Store, a, b Mapping) {
		t.Helper()
		s, _ = openStore(t)
		require.NoError(t, s.UpsertUser(ctx, "a@example.com", "rt"))
		a, err := s.CreateMapping(ctx, Mapping{UserEmail: "a@example.com", ICSURL: "https://x.test/a.ics",
			CalendarID: "cal-a", CalendarName: "A"})
		require.NoError(t, err)
		b, err = s.CreateMapping(ctx, Mapping{UserEmail: "a@example.com", ICSURL: "https://x.test/b.ics",
			CalendarID: "cal-b", CalendarName: "B"})
		require.NoError(t, err)
		return s, a, b
	}

	t.Run("save, update and list", func(t *testing.T) {
		s, a, b := seed(t)
		u2 := filter.Detail{UID: "u2", Summary: "Lunch"}
		occ := filter.Detail{UID: "u1", Key: "2026-12-18T10:00:00Z", Description: "agenda"}
		series := filter.Detail{UID: "u1", Summary: "Standup", Location: "Room 1"}
		require.NoError(t, s.SaveDetail(ctx, a.ID, u2))
		require.NoError(t, s.SaveDetail(ctx, a.ID, occ))
		require.NoError(t, s.SaveDetail(ctx, a.ID, series))
		require.NoError(t, s.SaveDetail(ctx, b.ID, filter.Detail{UID: "u1", Summary: "other"}))

		ds, err := s.Details(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, []filter.Detail{series, occ, u2}, ds, "ordered by UID and key")

		series = filter.Detail{UID: "u1", Summary: "Daily", Description: "notes"}
		require.NoError(t, s.SaveDetail(ctx, a.ID, series))
		ds, err = s.Details(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, []filter.Detail{series, occ, u2}, ds, "updated in place, location cleared")

		ds, err = s.Details(ctx, b.ID)
		require.NoError(t, err)
		assert.Equal(t, []filter.Detail{{UID: "u1", Summary: "other"}}, ds, "details of another mapping kept")
	})

	t.Run("none", func(t *testing.T) {
		s, a, _ := seed(t)
		ds, err := s.Details(ctx, a.ID)
		require.NoError(t, err)
		assert.Empty(t, ds)
	})

	t.Run("delete", func(t *testing.T) {
		s, a, b := seed(t)
		require.NoError(t, s.SaveDetail(ctx, a.ID, filter.Detail{UID: "u1", Summary: "S"}))
		require.NoError(t, s.SaveDetail(ctx, a.ID, filter.Detail{UID: "u1", Key: "2026-12-18", Summary: "O"}))
		require.NoError(t, s.SaveDetail(ctx, b.ID, filter.Detail{UID: "u1", Summary: "S"}))

		require.NoError(t, s.DeleteDetail(ctx, a.ID, filter.Detail{UID: "u1"}))
		ds, err := s.Details(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, []filter.Detail{{UID: "u1", Key: "2026-12-18", Summary: "O"}}, ds)

		require.ErrorIs(t, s.DeleteDetail(ctx, a.ID, filter.Detail{UID: "u1"}), sql.ErrNoRows)
		require.ErrorIs(t, s.DeleteDetail(ctx, a.ID, filter.Detail{UID: "missing"}), sql.ErrNoRows)

		ds, err = s.Details(ctx, b.ID)
		require.NoError(t, err)
		assert.Len(t, ds, 1, "details of another mapping kept")
	})

	t.Run("detail of a missing mapping", func(t *testing.T) {
		s, _, _ := seed(t)
		err := s.SaveDetail(ctx, "missing", filter.Detail{UID: "u1", Summary: "S"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FOREIGN KEY")
	})

	t.Run("cascade on mapping delete", func(t *testing.T) {
		s, a, b := seed(t)
		require.NoError(t, s.SaveDetail(ctx, a.ID, filter.Detail{UID: "u1", Summary: "S"}))
		require.NoError(t, s.SaveDetail(ctx, b.ID, filter.Detail{UID: "u1", Summary: "S"}))

		require.NoError(t, s.DeleteMapping(ctx, a.ID))

		var n int
		require.NoError(t, s.db.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM event_details WHERE mapping_id = ?`, a.ID).Scan(&n))
		assert.Zero(t, n, "details deleted")
		ds, err := s.Details(ctx, b.ID)
		require.NoError(t, err)
		assert.Len(t, ds, 1)
	})
}

func TestImport(t *testing.T) {
	ctx := t.Context()
	// seed opens a store of its own for each subtest, with mappings a and b
	seed := func(t *testing.T) (s *Store, path string, a, b Mapping) {
		t.Helper()
		s, path = openStore(t)
		require.NoError(t, s.UpsertUser(ctx, "a@example.com", "rt"))
		a, err := s.CreateMapping(ctx, Mapping{UserEmail: "a@example.com", ICSURL: "https://x.test/a.ics",
			CalendarID: "cal-a", CalendarName: "A"})
		require.NoError(t, err)
		b, err = s.CreateMapping(ctx, Mapping{UserEmail: "a@example.com", ICSURL: "https://x.test/b.ics",
			CalendarID: "cal-b", CalendarName: "B"})
		require.NoError(t, err)
		return s, path, a, b
	}
	rule := func(name string, enabled bool) filter.Rule {
		return filter.Rule{Name: name, Enabled: enabled, Match: filter.MatchAll,
			Conditions: []filter.Condition{{Field: filter.FieldTitle, Op: filter.OpContains, Value: name}}}
	}

	t.Run("merges rules and details", func(t *testing.T) {
		s, _, a, b := seed(t)
		old, err := s.SaveRule(ctx, filter.Rule{MappingID: a.ID, Name: "old", Enabled: true, Match: filter.MatchAny,
			Conditions: []filter.Condition{{Field: filter.FieldTitle, Op: filter.OpContains, Value: "old"}}})
		require.NoError(t, err)
		require.NoError(t, s.SaveDetail(ctx, a.ID, filter.Detail{UID: "u1", Summary: "Old"}))
		require.NoError(t, s.SaveDetail(ctx, a.ID, filter.Detail{UID: "u2", Summary: "Kept"}))

		err = s.Import(ctx, a.ID, []filter.Rule{rule("c", true), rule("a", false), rule("b", true)},
			[]filter.Detail{
				{UID: "u1", Summary: "New", Location: "Room"},
				{UID: "u3", Key: "2026-12-18T10:00:00Z", Description: "agenda"},
			})
		require.NoError(t, err)

		rs, err := s.Rules(ctx, a.ID)
		require.NoError(t, err)
		require.Len(t, rs, 4)
		assert.Equal(t, []string{"old", "c", "a", "b"}, lo.Map(rs, func(r filter.Rule, _ int) string { return r.Name }), "existing first, then file order")
		assert.Equal(t, old.ID, rs[0].ID)
		for _, r := range rs[1:] {
			assert.Regexp(t, `^[0-9a-f]{16}$`, r.ID)
			assert.NotEqual(t, old.ID, r.ID)
			assert.Equal(t, a.ID, r.MappingID)
			assert.Equal(t, filter.MatchAll, r.Match)
			assert.Equal(t, []filter.Condition{{Field: filter.FieldTitle, Op: filter.OpContains, Value: r.Name}},
				r.Conditions)
		}
		assert.Equal(t, []bool{true, true, false, true},
			[]bool{rs[0].Enabled, rs[1].Enabled, rs[2].Enabled, rs[3].Enabled}, "enabled kept")

		ds, err := s.Details(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, []filter.Detail{
			{UID: "u1", Summary: "New", Location: "Room"},
			{UID: "u2", Summary: "Kept"},
			{UID: "u3", Key: "2026-12-18T10:00:00Z", Description: "agenda"},
		}, ds)

		rs, err = s.Rules(ctx, b.ID)
		require.NoError(t, err)
		assert.Empty(t, rs, "other mapping untouched")
	})

	t.Run("duplicate detail, last one wins", func(t *testing.T) {
		s, _, a, _ := seed(t)
		err := s.Import(ctx, a.ID, nil, []filter.Detail{
			{UID: "u1", Summary: "first"},
			{UID: "u1", Summary: "second"},
		})
		require.NoError(t, err)
		ds, err := s.Details(ctx, a.ID)
		require.NoError(t, err)
		assert.Equal(t, []filter.Detail{{UID: "u1", Summary: "second"}}, ds)
	})

	t.Run("empty", func(t *testing.T) {
		s, _, a, _ := seed(t)
		require.NoError(t, s.Import(ctx, a.ID, nil, nil))
	})

	t.Run("failure after a write rolls back", func(t *testing.T) {
		s, path, a, _ := seed(t)
		existing, err := s.SaveRule(ctx, filter.Rule{MappingID: a.ID, Name: "existing", Enabled: true,
			Match: filter.MatchAll, Conditions: []filter.Condition{{Field: filter.FieldTitle, Op: filter.OpContains, Value: "x"}}})
		require.NoError(t, err)

		db, err := sql.Open("sqlite", path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		_, err = db.ExecContext(ctx, `ALTER TABLE event_details RENAME TO event_details_broken`)
		require.NoError(t, err)

		err = s.Import(ctx, a.ID, []filter.Rule{rule("a", true), rule("b", true)},
			[]filter.Detail{{UID: "u1", Summary: "S"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "upsert detail 0")

		rs, err := s.Rules(ctx, a.ID)
		require.NoError(t, err)
		require.Len(t, rs, 1, "no new rules")
		assert.Equal(t, existing.ID, rs[0].ID)
	})

	t.Run("missing mapping", func(t *testing.T) {
		s, _, _, _ := seed(t)
		err := s.Import(ctx, "missing", []filter.Rule{rule("a", true)}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "FOREIGN KEY")
	})
}
