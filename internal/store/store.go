// Package store keeps users, feed mappings and their filters in SQLite.
package store

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"database/sql"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"

	"github.com/Semior001/calsync/internal/filter"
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
	FiltersHash  string    // filter.Set.Fingerprint of the filters the last successful sync applied
	CalendarTZ   string    // calendar time zone the last successful sync read, '' before one
	CreatedAt    time.Time
}

// SyncState is the outcome of a successful sync.
type SyncState struct {
	ETag         string
	LastModified string
	ContentHash  string
	LastSync     time.Time
	Note         string // non-fatal note shown to the user
	FiltersHash  string // filter.Set.Fingerprint of the filters the sync applied
	CalendarTZ   string // time zone of the target calendar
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
	m.ID = newID()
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

// newID returns a random hex ID.
func newID() string {
	id := make([]byte, 8)
	_, _ = rand.Read(id) // never returns an error
	return hex.EncodeToString(id)
}

const mappingColumns = `id, user_email, ics_url, calendar_id, calendar_name, etag,
	last_modified, content_hash, last_sync, last_error, note, filters_hash, calendar_tz, created_at`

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
		&m.LastModified, &m.ContentHash, &lastSync, &m.LastError, &m.Note, &m.FiltersHash, &m.CalendarTZ, &m.CreatedAt)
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
		last_sync = ?, note = ?, filters_hash = ?, calendar_tz = ?, last_error = '' WHERE id = ?`,
		st.ETag, st.LastModified, st.ContentHash, st.LastSync.UTC(), st.Note, st.FiltersHash, st.CalendarTZ, id)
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

// SaveFeedBody stores the feed body of mapping id gzipped, with its
// ics.Hash, in place of the previous one.
func (s *Store) SaveFeedBody(ctx context.Context, id, hash string, body []byte) error {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	if _, err := zw.Write(body); err != nil {
		return fmt.Errorf("gzip feed body: %w", err)
	}
	if err := zw.Close(); err != nil {
		return fmt.Errorf("close gzip: %w", err)
	}

	_, err := s.db.ExecContext(ctx, `INSERT INTO feed_bodies (mapping_id, hash, body) VALUES (?, ?, ?)
		ON CONFLICT (mapping_id) DO UPDATE SET hash = excluded.hash, body = excluded.body`,
		id, hash, buf.Bytes())
	if err != nil {
		return fmt.Errorf("upsert feed body %s: %w", id, err)
	}
	return nil
}

// FeedBodyHash returns the hash of the stored feed body of mapping id
// without reading the body; none wraps sql.ErrNoRows.
func (s *Store) FeedBodyHash(ctx context.Context, id string) (string, error) {
	var hash string
	err := s.db.QueryRowContext(ctx, `SELECT hash FROM feed_bodies WHERE mapping_id = ?`, id).Scan(&hash)
	if err != nil {
		return "", fmt.Errorf("select feed body hash %s: %w", id, err)
	}
	return hash, nil
}

// FeedBody returns the stored feed body of mapping id, gunzipped, and its
// hash; none wraps sql.ErrNoRows.
func (s *Store) FeedBody(ctx context.Context, id string) (hash string, body []byte, err error) {
	var gz []byte
	err = s.db.QueryRowContext(ctx, `SELECT hash, body FROM feed_bodies WHERE mapping_id = ?`, id).Scan(&hash, &gz)
	if err != nil {
		return "", nil, fmt.Errorf("select feed body %s: %w", id, err)
	}

	zr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return "", nil, fmt.Errorf("open gzip of feed body %s: %w", id, err)
	}
	if body, err = io.ReadAll(zr); err != nil {
		return "", nil, fmt.Errorf("gunzip feed body %s: %w", id, err)
	}
	return hash, body, nil
}

const ruleColumns = `id, mapping_id, name, enabled, match, conditions, created_at`

// Rules returns the rules of the mapping, oldest first.
func (s *Store) Rules(ctx context.Context, mappingID string) ([]filter.Rule, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+ruleColumns+` FROM filter_rules
		WHERE mapping_id = ? ORDER BY created_at, id`, mappingID)
	if err != nil {
		return nil, fmt.Errorf("select rules of %s: %w", mappingID, err)
	}
	defer func() { _ = rows.Close() }()

	var rs []filter.Rule
	for rows.Next() {
		r, err := scanRule(rows)
		if err != nil {
			return nil, fmt.Errorf("scan rule: %w", err)
		}
		rs = append(rs, r)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate rules: %w", err)
	}
	return rs, nil
}

// Rule returns the rule of the mapping by ID; a missing rule, or one of
// another mapping, wraps sql.ErrNoRows.
func (s *Store) Rule(ctx context.Context, mappingID, ruleID string) (filter.Rule, error) {
	r, err := scanRule(s.db.QueryRowContext(ctx, `SELECT `+ruleColumns+` FROM filter_rules
		WHERE mapping_id = ? AND id = ?`, mappingID, ruleID))
	if err != nil {
		return filter.Rule{}, fmt.Errorf("select rule %s: %w", ruleID, err)
	}
	return r, nil
}

func scanRule(row interface{ Scan(dest ...any) error }) (filter.Rule, error) {
	var (
		r     filter.Rule
		conds string
	)
	if err := row.Scan(&r.ID, &r.MappingID, &r.Name, &r.Enabled, &r.Match, &conds, &r.CreatedAt); err != nil {
		return filter.Rule{}, err
	}
	if err := json.Unmarshal([]byte(conds), &r.Conditions); err != nil {
		return filter.Rule{}, fmt.Errorf("decode conditions of rule %s: %w", r.ID, err)
	}
	return r, nil
}

// insertRule and upsertDetail are shared by the single saves and Import.
const (
	insertRule = `INSERT INTO filter_rules (id, mapping_id, name, enabled, match, conditions, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`
	upsertDetail = `INSERT INTO event_details
		(mapping_id, uid, key, summary, description, location) VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT (mapping_id, uid, key) DO UPDATE SET
		summary = excluded.summary, description = excluded.description, location = excluded.location`
)

// SaveRule inserts a rule with an empty ID under a new random ID, or
// updates the name, match and conditions of the rule with r.ID of mapping
// r.MappingID, and returns the stored rule. An update keeps Enabled, so it
// does not undo a SetRuleEnabled from another tab. An update of a missing
// rule, or one of another mapping, wraps sql.ErrNoRows.
func (s *Store) SaveRule(ctx context.Context, r filter.Rule) (filter.Rule, error) {
	conds, err := json.Marshal(r.Conditions)
	if err != nil {
		return filter.Rule{}, fmt.Errorf("encode conditions: %w", err)
	}

	if r.ID != "" {
		err = s.exec(ctx, `UPDATE filter_rules SET name = ?, match = ?, conditions = ?
			WHERE mapping_id = ? AND id = ?`, r.Name, r.Match, string(conds), r.MappingID, r.ID)
		if err != nil {
			return filter.Rule{}, fmt.Errorf("update rule %s: %w", r.ID, err)
		}
		return s.Rule(ctx, r.MappingID, r.ID)
	}

	r.ID = newID()
	r.CreatedAt = time.Now().UTC()
	_, err = s.db.ExecContext(ctx, insertRule, r.ID, r.MappingID, r.Name, r.Enabled, r.Match, string(conds), r.CreatedAt)
	if err != nil {
		return filter.Rule{}, fmt.Errorf("insert rule: %w", err)
	}
	return r, nil
}

// SetRuleEnabled turns the rule of the mapping on or off and leaves the
// rest of it as stored; a missing rule, or one of another mapping, wraps
// sql.ErrNoRows.
func (s *Store) SetRuleEnabled(ctx context.Context, mappingID, ruleID string, enabled bool) error {
	err := s.exec(ctx, `UPDATE filter_rules SET enabled = ? WHERE mapping_id = ? AND id = ?`, enabled, mappingID, ruleID)
	if err != nil {
		return fmt.Errorf("set enabled of rule %s: %w", ruleID, err)
	}
	return nil
}

// DeleteRule deletes the rule of the mapping; a missing rule, or one of
// another mapping, wraps sql.ErrNoRows.
func (s *Store) DeleteRule(ctx context.Context, mappingID, ruleID string) error {
	if err := s.exec(ctx, `DELETE FROM filter_rules WHERE mapping_id = ? AND id = ?`, mappingID, ruleID); err != nil {
		return fmt.Errorf("delete rule %s: %w", ruleID, err)
	}
	return nil
}

// Hides returns the manual hides of the mapping, ordered by UID and key.
func (s *Store) Hides(ctx context.Context, mappingID string) ([]filter.Hide, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT uid, key FROM event_hides
		WHERE mapping_id = ? ORDER BY uid, key`, mappingID)
	if err != nil {
		return nil, fmt.Errorf("select hides of %s: %w", mappingID, err)
	}
	defer func() { _ = rows.Close() }()

	var hs []filter.Hide
	for rows.Next() {
		var h filter.Hide
		if err = rows.Scan(&h.UID, &h.Key); err != nil {
			return nil, fmt.Errorf("scan hide: %w", err)
		}
		hs = append(hs, h)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate hides: %w", err)
	}
	return hs, nil
}

// Hide stores hide h of the mapping. Hiding twice is a no-op.
func (s *Store) Hide(ctx context.Context, mappingID string, h filter.Hide) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO event_hides (mapping_id, uid, key) VALUES (?, ?, ?)
		ON CONFLICT DO NOTHING`, mappingID, h.UID, h.Key)
	if err != nil {
		return fmt.Errorf("insert hide: %w", err)
	}
	return nil
}

// Unhide removes hide h of the mapping; a missing hide wraps
// sql.ErrNoRows.
func (s *Store) Unhide(ctx context.Context, mappingID string, h filter.Hide) error {
	err := s.exec(ctx, `DELETE FROM event_hides WHERE mapping_id = ? AND uid = ? AND key = ?`,
		mappingID, h.UID, h.Key)
	if err != nil {
		return fmt.Errorf("delete hide: %w", err)
	}
	return nil
}

// Details returns the event details of the mapping, ordered by UID and
// key.
func (s *Store) Details(ctx context.Context, mappingID string) ([]filter.Detail, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT uid, key, summary, description, location
		FROM event_details WHERE mapping_id = ? ORDER BY uid, key`, mappingID)
	if err != nil {
		return nil, fmt.Errorf("select details of %s: %w", mappingID, err)
	}
	defer func() { _ = rows.Close() }()

	var ds []filter.Detail
	for rows.Next() {
		var d filter.Detail
		if err = rows.Scan(&d.UID, &d.Key, &d.Summary, &d.Description, &d.Location); err != nil {
			return nil, fmt.Errorf("scan detail: %w", err)
		}
		ds = append(ds, d)
	}
	if err = rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate details: %w", err)
	}
	return ds, nil
}

// SaveDetail stores detail d of the mapping, replacing the stored detail
// of the same UID and key.
func (s *Store) SaveDetail(ctx context.Context, mappingID string, d filter.Detail) error {
	_, err := s.db.ExecContext(ctx, upsertDetail,
		mappingID, d.UID, d.Key, d.Summary, d.Description, d.Location)
	if err != nil {
		return fmt.Errorf("upsert detail: %w", err)
	}
	return nil
}

// DeleteDetail removes the detail of the mapping with the UID and key of
// d; a missing detail wraps sql.ErrNoRows.
func (s *Store) DeleteDetail(ctx context.Context, mappingID string, d filter.Detail) error {
	err := s.exec(ctx, `DELETE FROM event_details WHERE mapping_id = ? AND uid = ? AND key = ?`,
		mappingID, d.UID, d.Key)
	if err != nil {
		return fmt.Errorf("delete detail: %w", err)
	}
	return nil
}

// Import adds rules to the mapping under new random IDs and stores
// details, replacing stored details of the same UID and key, in one
// transaction: on error nothing is stored. Rules keep their Enabled flag
// and the order of the slice.
func (s *Store) Import(ctx context.Context, mappingID string, rules []filter.Rule, details []filter.Detail) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// Rules orders by created_at, so each rule gets its own later time
	now := time.Now().UTC()
	for i, r := range rules {
		conds, err := json.Marshal(r.Conditions)
		if err != nil {
			return fmt.Errorf("encode conditions of rule %d: %w", i, err)
		}
		_, err = tx.ExecContext(ctx, insertRule, newID(), mappingID, r.Name, r.Enabled, r.Match, string(conds),
			now.Add(time.Duration(i)*time.Microsecond))
		if err != nil {
			return fmt.Errorf("insert rule %d: %w", i, err)
		}
	}

	for i, d := range details {
		_, err = tx.ExecContext(ctx, upsertDetail,
			mappingID, d.UID, d.Key, d.Summary, d.Description, d.Location)
		if err != nil {
			return fmt.Errorf("upsert detail %d: %w", i, err)
		}
	}

	if err = tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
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
