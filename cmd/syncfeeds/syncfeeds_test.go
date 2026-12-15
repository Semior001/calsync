package syncfeeds

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/gofrs/flock"
	"github.com/samber/lo"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"google.golang.org/api/calendar/v3"

	"github.com/Semior001/calsync/cmd"
	"github.com/Semior001/calsync/internal/gcal"
	"github.com/Semior001/calsync/internal/gcal/gcaltest"
	"github.com/Semior001/calsync/internal/mirror"
)

const refreshToken = "refresh-1"

// env is a fake Google (token endpoint and Calendar API) reached through
// the ctx client, and a feed server.
type env struct {
	cal  *gcaltest.Server
	feed *httptest.Server
	ctx  context.Context
	dir  string // config directory
}

func newEnv(t *testing.T) *env {
	t.Helper()
	token := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" || r.FormValue("refresh_token") != refreshToken {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = fmt.Fprint(w, `{"error":"invalid_grant"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"access_token":"access","token_type":"Bearer","expires_in":3600}`)
	}))
	t.Cleanup(token.Close)

	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid, ok := map[string]string{"/a.ics": "a@test", "/b.ics": "b@test"}[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/calendar")
		_, _ = fmt.Fprintf(w, "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//calsync//test//EN\r\n"+
			"BEGIN:VEVENT\r\nDTSTAMP:20261201T000000Z\r\nUID:%s\r\nDTSTART:20261216T090000Z\r\n"+
			"DTEND:20261216T100000Z\r\nSUMMARY:%s\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n", uid, uid)
	}))
	t.Cleanup(feed.Close)

	cal := gcaltest.NewServer(t, 0)
	cal.AddCalendar(calendar.CalendarListEntry{Id: "user@example.com", Summary: "user@example.com",
		Primary: true, AccessRole: "owner", TimeZone: "Europe/Berlin"})

	hc := &http.Client{Transport: gcaltest.Rewrite{"oauth2.googleapis.com": token.URL, "www.googleapis.com": cal.URL}}
	return &env{cal: cal, feed: feed, ctx: context.WithValue(t.Context(), oauth2.HTTPClient, hc), dir: t.TempDir()}
}

// config writes a config with a feed per calendar name, served from path
// "/<name>.ics", and returns its path.
func (e *env) config(t *testing.T, names ...string) string {
	t.Helper()
	body := "google: {client_id: id, client_secret: shh}\nfeeds:\n"
	for _, n := range names {
		body += fmt.Sprintf("  - {id: %s, url: %q, calendar: %s}\n", n, e.feed.URL+"/"+n+".ics", n)
	}
	path := filepath.Join(e.dir, "config.yml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func (e *env) token(t *testing.T, tok string) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(e.dir, "token.json"),
		fmt.Appendf(nil, `{"refresh_token":%q}`, tok), 0o600))
}

func (e *env) run(path string) error {
	c := Command{ConfigOpts: cmd.ConfigOpts{Config: path}}
	c.Context = e.ctx
	return c.Execute(nil)
}

// uids returns the iCalUIDs and tags of the events in the calendar named name.
func (e *env) uids(t *testing.T, name string) map[string]string {
	t.Helper()
	gc, err := gcal.NewClient(t.Context(), http.DefaultClient, e.cal.Options()...)
	require.NoError(t, err)
	cals, err := gc.Calendars(t.Context(), true)
	require.NoError(t, err)
	cal, ok := lo.Find(cals, func(c gcal.Calendar) bool { return c.Name == name })
	if !ok {
		return nil
	}
	return lo.SliceToMap(e.cal.Events(cal.ID), func(ev calendar.Event) (string, string) {
		return ev.ICalUID, ev.ExtendedProperties.Private["calsync-mapping"]
	})
}

func assertExit1(t *testing.T, err error) {
	t.Helper()
	var code cmd.ErrCode
	assert.NotErrorAs(t, err, &code, "exit code 1 is the default")
}

func TestCommand_Execute(t *testing.T) {
	t.Run("imports every feed", func(t *testing.T) {
		e := newEnv(t)
		e.token(t, refreshToken)
		require.NoError(t, e.run(e.config(t, "a", "b")))
		assert.Equal(t, map[string]string{"a@test": "cli-a"}, e.uids(t, "a"))
		assert.Equal(t, map[string]string{"b@test": "cli-b"}, e.uids(t, "b"))

		lock := flock.New(filepath.Join(e.dir, "token.json.lock"))
		locked, err := lock.TryLock()
		require.NoError(t, err, "lock file next to the token file")
		assert.True(t, locked, "lock released after the run")
		require.NoError(t, lock.Unlock())
	})

	t.Run("corrupt token file", func(t *testing.T) {
		e := newEnv(t)
		require.NoError(t, os.WriteFile(filepath.Join(e.dir, "token.json"), []byte("{"), 0o600))
		err := e.run(e.config(t, "a"))
		require.ErrorContains(t, err, "load token: ")
		assert.NotContains(t, err.Error(), "calsync login")
		assertExit1(t, err)
		assert.Empty(t, e.cal.Calls())
	})

	t.Run("invalid config is a usage error", func(t *testing.T) {
		e := newEnv(t)
		path := filepath.Join(e.dir, "config.yml")
		require.NoError(t, os.WriteFile(path, []byte("google: {client_id: id}\n"), 0o600))
		err := e.run(path)
		var code cmd.ErrCode
		require.ErrorAs(t, err, &code)
		assert.Equal(t, cmd.ExitUsage, code)
		assert.Empty(t, e.cal.Calls())
	})

	t.Run("missing token file asks to log in", func(t *testing.T) {
		e := newEnv(t)
		err := e.run(e.config(t, "a"))
		require.ErrorIs(t, err, fs.ErrNotExist)
		assert.Contains(t, err.Error(), "run calsync login first")
		assertExit1(t, err)
		assert.Empty(t, e.cal.Calls())
	})

	t.Run("held lock skips the run", func(t *testing.T) {
		e := newEnv(t)
		e.token(t, refreshToken)
		path := e.config(t, "a")
		other := flock.New(filepath.Join(e.dir, "token.json.lock"))
		locked, err := other.TryLock()
		require.NoError(t, err)
		require.True(t, locked)
		t.Cleanup(func() { _ = other.Unlock() })

		var logs bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
		t.Cleanup(func() { slog.SetDefault(prev) })

		require.NoError(t, e.run(path))
		assert.Empty(t, e.cal.Calls(), "no sync while another run holds the lock")
		assert.Contains(t, logs.String(), `level=WARN msg="another sync holds the lock, skipping this run"`)
	})

	t.Run("revoked token asks to log in again", func(t *testing.T) {
		e := newEnv(t)
		e.token(t, "revoked")
		err := e.run(e.config(t, "a", "b"))
		require.ErrorIs(t, err, mirror.ErrAccessRevoked)
		assert.Contains(t, err.Error(), "run calsync login again")
		assertExit1(t, err)
		assert.Empty(t, e.cal.Calls())
	})

	t.Run("failing feed does not stop the next one", func(t *testing.T) {
		e := newEnv(t)
		e.token(t, refreshToken)
		err := e.run(e.config(t, "missing", "b"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "feed missing")
		assert.NotContains(t, err.Error(), e.feed.URL)
		assertExit1(t, err)
		assert.Equal(t, map[string]string{"b@test": "cli-b"}, e.uids(t, "b"))
	})
}
