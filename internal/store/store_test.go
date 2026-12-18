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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
			ContentHash: "h1", LastSync: at, Note: "2 events skipped"}))
		m, err := s.Mapping(ctx, a1.ID)
		require.NoError(t, err)
		assert.Equal(t, `"e1"`, m.ETag)
		assert.Equal(t, "Mon, 14 Dec 2026 10:00:00 GMT", m.LastModified)
		assert.Equal(t, "h1", m.ContentHash)
		assert.True(t, at.Equal(m.LastSync))
		assert.Equal(t, "2 events skipped", m.Note)
		assert.Empty(t, m.LastError, "a successful sync clears the error")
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
