// Package store keeps users and feed mappings in SQLite.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/Semior001/calsync/internal/redact"
)

//go:embed migrations/*.sql
var migrations embed.FS

// ErrCalendarTaken is returned when a calendar is already used by a mapping.
var ErrCalendarTaken = errors.New("calendar already used by a mapping")

// User is a signed-in Google account.
type User struct {
	Email        string
	RefreshToken redact.Secret
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// Mapping copies one ICS feed into one Google calendar.
type Mapping struct {
	ID           string
	UserEmail    string
	ICSURL       redact.Secret
	CalendarID   string
	CalendarName string
	ETag         string
	LastModified string
	ContentHash  string
	LastSync     time.Time // zero when never synced
	LastError    string    // failure of the last sync, empty after a successful one
	Note         string    // non-fatal note of the last applied feed, kept while it is unchanged
	CreatedAt    time.Time
}

// SyncState is the outcome of a successful sync.
type SyncState struct {
	ETag         string
	LastModified string
	ContentHash  string
	LastSync     time.Time
	Note         string // non-fatal note shown to the user
}

// Store is a SQLite-backed store.
type Store struct {
	db *sql.DB
}

// Open opens the database at path and applies pending migrations.
func Open(ctx context.Context, path string) (*Store, error) {
	q := url.Values{}
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Set("_time_format", "sqlite")

	// the DSN is a SQLite URI: escape the path, or a '?', '#' or '%' in it
	// would end or alter it
	db, err := sql.Open("sqlite", "file:"+(&url.URL{Path: path}).EscapedPath()+"?"+q.Encode())
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	s := &Store{db: db}
	if err = s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// migrate applies the embedded migrations newer than PRAGMA user_version,
// each in its own transaction together with the version bump.
func (s *Store) migrate(ctx context.Context) error {
	files, err := fs.Glob(migrations, "migrations/*.sql")
	if err != nil {
		return fmt.Errorf("list migrations: %w", err)
	}

	var current int
	if err = s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}

	for i, name := range files {
		version := i + 1
		if version <= current {
			continue
		}

		body, err := migrations.ReadFile(name)
		if err != nil {
			return fmt.Errorf("read %s: %w", name, err)
		}

		if err = s.apply(ctx, version, string(body)); err != nil {
			return fmt.Errorf("apply %s: %w", name, err)
		}
	}
	return nil
}

func (s *Store) apply(ctx context.Context, version int, body string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err = tx.ExecContext(ctx, body); err != nil {
		return fmt.Errorf("exec: %w", err)
	}
	if _, err = tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
		return fmt.Errorf("set user_version: %w", err)
	}
	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// UpsertUser stores the user's refresh token. An empty token never
// overwrites a stored one, since Google omits it on repeated consents.
func (s *Store) UpsertUser(ctx context.Context, email string, refreshToken redact.Secret) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO users (email, refresh_token, created_at, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (email) DO UPDATE SET
			refresh_token = CASE WHEN excluded.refresh_token = '' THEN users.refresh_token
				ELSE excluded.refresh_token END,
			updated_at = excluded.updated_at`,
		email, string(refreshToken), now, now)
	if err != nil {
		return fmt.Errorf("upsert user: %w", err)
	}
	return nil
}

// User returns the user by email; a missing user wraps sql.ErrNoRows.
func (s *Store) User(ctx context.Context, email string) (User, error) {
	var (
		u     User
		token string
	)
	err := s.db.QueryRowContext(ctx,
		`SELECT email, refresh_token, created_at, updated_at FROM users WHERE email = ?`, email).
		Scan(&u.Email, &token, &u.CreatedAt, &u.UpdatedAt)
	if err != nil {
		return User{}, fmt.Errorf("select user: %w", err)
	}
	u.RefreshToken = redact.Secret(token)
	return u, nil
}

// CreateMapping inserts a mapping with a new random ID and returns it.
// A calendar already used by another mapping returns ErrCalendarTaken.
func (s *Store) CreateMapping(ctx context.Context, m Mapping) (Mapping, error) {
	id := make([]byte, 8)
	_, _ = rand.Read(id) // never returns an error
	m.ID = hex.EncodeToString(id)
	m.CreatedAt = time.Now().UTC()

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO mappings (id, user_email, ics_url, calendar_id, calendar_name, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`,
		m.ID, m.UserEmail, string(m.ICSURL), m.CalendarID, m.CalendarName, m.CreatedAt)

	if serr, ok := errors.AsType[*sqlite.Error](err); ok && serr.Code() == sqlite3.SQLITE_CONSTRAINT_UNIQUE {
		return Mapping{}, fmt.Errorf("insert mapping: %w", ErrCalendarTaken)
	}
	if err != nil {
		return Mapping{}, fmt.Errorf("insert mapping: %w", err)
	}
	return m, nil
}

const mappingColumns = `id, user_email, ics_url, calendar_id, calendar_name, etag,
	last_modified, content_hash, last_sync, last_error, note, created_at`

// Mapping returns the mapping by ID; a missing mapping wraps sql.ErrNoRows.
func (s *Store) Mapping(ctx context.Context, id string) (Mapping, error) {
	m, err := scanMapping(s.db.QueryRowContext(ctx,
		`SELECT `+mappingColumns+` FROM mappings WHERE id = ?`, id))
	if err != nil {
		return Mapping{}, fmt.Errorf("select mapping %s: %w", id, err)
	}
	return m, nil
}

// UserMappings returns the user's mappings, oldest first.
func (s *Store) UserMappings(ctx context.Context, email string) ([]Mapping, error) {
	ms, err := s.mappings(ctx, `SELECT `+mappingColumns+` FROM mappings
		WHERE user_email = ? ORDER BY created_at, id`, email)
	if err != nil {
		return nil, fmt.Errorf("select user mappings: %w", err)
	}
	return ms, nil
}

// AllMappings returns every mapping, oldest first.
func (s *Store) AllMappings(ctx context.Context) ([]Mapping, error) {
	ms, err := s.mappings(ctx, `SELECT `+mappingColumns+` FROM mappings ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("select all mappings: %w", err)
	}
	return ms, nil
}

func (s *Store) mappings(ctx context.Context, query string, args ...any) ([]Mapping, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var ms []Mapping
	for rows.Next() {
		m, err := scanMapping(rows)
		if err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		ms = append(ms, m)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate: %w", err)
	}
	return ms, nil
}

func scanMapping(row interface{ Scan(dest ...any) error }) (Mapping, error) {
	var (
		m        Mapping
		icsURL   string
		lastSync sql.NullTime
	)
	err := row.Scan(&m.ID, &m.UserEmail, &icsURL, &m.CalendarID, &m.CalendarName, &m.ETag,
		&m.LastModified, &m.ContentHash, &lastSync, &m.LastError, &m.Note, &m.CreatedAt)
	if err != nil {
		return Mapping{}, err
	}
	m.ICSURL = redact.Secret(icsURL)
	m.LastSync = lastSync.Time
	return m, nil
}

// DeleteMapping deletes the mapping; a missing mapping wraps sql.ErrNoRows.
func (s *Store) DeleteMapping(ctx context.Context, id string) error {
	if err := s.exec(ctx, `DELETE FROM mappings WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete mapping %s: %w", id, err)
	}
	return nil
}

// RecordSync stores the outcome of a successful sync and its note, and
// clears the last error.
func (s *Store) RecordSync(ctx context.Context, id string, st SyncState) error {
	err := s.exec(ctx, `UPDATE mappings SET etag = ?, last_modified = ?, content_hash = ?,
		last_sync = ?, note = ?, last_error = '' WHERE id = ?`,
		st.ETag, st.LastModified, st.ContentHash, st.LastSync.UTC(), st.Note, id)
	if err != nil {
		return fmt.Errorf("record sync %s: %w", id, err)
	}
	return nil
}

// RecordError stores a failed sync, keeping the previous sync state, so the
// next run retries, and its note.
func (s *Store) RecordError(ctx context.Context, id, msg string) error {
	if err := s.exec(ctx, `UPDATE mappings SET last_error = ? WHERE id = ?`, msg, id); err != nil {
		return fmt.Errorf("record error %s: %w", id, err)
	}
	return nil
}

// ResetFeed forgets the ETag, Last-Modified and hash of mapping id. A sync
// calls it before it changes the calendar, so a sync cut off halfway, even
// by a crash, makes the next run apply the feed in full.
func (s *Store) ResetFeed(ctx context.Context, id string) error {
	if err := s.exec(ctx, `UPDATE mappings SET etag = '', last_modified = '', content_hash = '' WHERE id = ?`, id); err != nil {
		return fmt.Errorf("reset feed %s: %w", id, err)
	}
	return nil
}

// exec runs a statement that must affect a row; none wraps sql.ErrNoRows.
func (s *Store) exec(ctx context.Context, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("exec: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("rows affected: %w", err)
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}
