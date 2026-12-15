package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/calendar/v3"

	"github.com/Semior001/calsync/internal/redact"
)

const header = `google:
  client_id: id.apps.googleusercontent.com
  client_secret: shh
`

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func TestLoad(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		tokenFile func(dir string) string
		feeds     []Feed
	}{
		{
			name: "default token file",
			body: header + `feeds:
  - id: work-laptop
    url: https://example.com/cal.ics
    calendar: Work (laptop)
`,
			tokenFile: func(dir string) string { return filepath.Join(dir, "token.json") },
			feeds:     []Feed{{ID: "work-laptop", URL: "https://example.com/cal.ics", Calendar: "Work (laptop)"}},
		},
		{
			name: "relative token file",
			body: header + `token_file: sub/tok.json
feeds:
  - {id: a, url: "http://example.com/a.ics", calendar: A}
`,
			tokenFile: func(dir string) string { return filepath.Join(dir, "sub", "tok.json") },
			feeds:     []Feed{{ID: "a", URL: "http://example.com/a.ics", Calendar: "A"}},
		},
		{
			name:      "id of 64 characters",
			body:      header + "feeds: [{id: " + strings.Repeat("a", 64) + `, url: "https://example.com/a.ics", calendar: A}]`,
			tokenFile: func(dir string) string { return filepath.Join(dir, "token.json") },
			feeds:     []Feed{{ID: strings.Repeat("a", 64), URL: "https://example.com/a.ics", Calendar: "A"}},
		},
		{
			name: "absolute token file and webcal",
			body: header + `token_file: /var/lib/calsync/token.json
feeds:
  - {id: a, url: "webcal://example.com/a.ics", calendar: A}
  - {id: b-2, url: "HTTPS://example.com/b.ics", calendar: B}
`,
			tokenFile: func(string) string { return "/var/lib/calsync/token.json" },
			feeds: []Feed{
				{ID: "a", URL: "webcal://example.com/a.ics", Calendar: "A"},
				{ID: "b-2", URL: "HTTPS://example.com/b.ics", Calendar: "B"},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeConfig(t, tt.body)
			c, err := Load(path)
			require.NoError(t, err)
			assert.Equal(t, "id.apps.googleusercontent.com", c.Google.ClientID)
			assert.Equal(t, redact.Secret("shh"), c.Google.ClientSecret)
			assert.Equal(t, tt.tokenFile(filepath.Dir(path)), c.TokenFile)
			assert.Equal(t, tt.feeds, c.Feeds)
		})
	}
}

func TestLoad_Errors(t *testing.T) {
	const feed = `feeds:
  - {id: a, url: "https://secret-host.example/secret-path.ics", calendar: A}
`
	tests := []struct {
		name string
		body string
		want string
	}{
		{name: "empty file", body: "", want: "google.client_id is required"},
		{name: "no client id", body: "google: {client_secret: s}\n" + feed, want: "google.client_id is required"},
		{name: "no client secret", body: "google: {client_id: i}\n" + feed, want: "google.client_secret is required"},
		{name: "no feeds", body: header, want: "at least one feed is required"},
		{
			name: "bad id",
			body: header + `feeds: [{id: Work, url: "https://secret-host.example/secret-path.ics", calendar: A}]`,
			want: "feed 1: id must match",
		},
		{name: "empty id", body: header + `feeds: [{url: "https://secret-host.example/secret-path.ics", calendar: A}]`, want: "feed 1: id must match"},
		{
			name: "long id",
			body: header + `feeds: [{id: ` + strings.Repeat("a", 65) + `, url: "https://secret-host.example/secret-path.ics", calendar: A}]`,
			want: "feed 1: id must match",
		},
		{
			name: "duplicate id",
			body: header + feed + `  - {id: a, url: "https://secret-host.example/secret-path.ics", calendar: B}`,
			want: `feed "a": duplicate id`,
		},
		{name: "no url", body: header + `feeds: [{id: a, calendar: A}]`, want: `feed "a": url must be`},
		{
			name: "relative url",
			body: header + `feeds: [{id: a, url: "secret-host.example/secret-path.ics", calendar: A}]`,
			want: `feed "a": url must be`,
		},
		{
			name: "ftp url",
			body: header + `feeds: [{id: a, url: "ftp://secret-host.example/secret-path.ics", calendar: A}]`,
			want: `feed "a": url must be`,
		},
		{
			name: "unparsable url",
			body: header + `feeds: [{id: a, url: "https://secret-host.example/secret-path%zz", calendar: A}]`,
			want: `feed "a": url must be`,
		},
		{name: "no calendar", body: header + `feeds: [{id: a, url: "https://secret-host.example/secret-path.ics"}]`, want: `feed "a": calendar is required`},
		{
			name: "duplicate calendar",
			body: header + feed + `  - {id: b, url: "https://secret-host.example/secret-path.ics", calendar: A}`,
			want: `feed "b": calendar "A" is used by another feed`,
		},
		{name: "unknown field", body: header + feed + "extra: 1\n", want: "decode config: unknown field or wrong type at line 6"},
		{
			name: "url as bare list item",
			body: header + "feeds:\n  - https://secret-host.example/secret-path.ics\n",
			want: "decode config: unknown field or wrong type at line 5",
		},
		{
			name: "url as map key",
			body: header + "feeds:\n  - id: a\n    https://secret-host.example/secret-path.ics: x\n    calendar: A\n",
			want: "decode config: unknown field or wrong type at line 6",
		},
		{name: "syntax error", body: header + "feeds: [\n", want: "decode config: invalid yaml at line"},
		{
			name: "url as unknown alias",
			body: header + "feeds:\n  - id: a\n    url: *secret-host\n    calendar: A\n",
			want: "decode config: invalid yaml",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(writeConfig(t, tt.body))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
			assert.NotContains(t, err.Error(), "secret-host")
			assert.NotContains(t, err.Error(), "secret-path")
		})
	}

	t.Run("missing file", func(t *testing.T) {
		_, err := Load(filepath.Join(t.TempDir(), "nope.yml"))
		require.ErrorIs(t, err, fs.ErrNotExist)
	})
}

func TestConfig_OAuth(t *testing.T) {
	c := Config{Google: Google{ClientID: "id", ClientSecret: "shh"}}
	o := c.OAuth()
	assert.Equal(t, "id", o.ClientID)
	assert.Equal(t, "shh", o.ClientSecret)
	assert.Equal(t, google.Endpoint, o.Endpoint)
	assert.Equal(t, []string{calendar.CalendarScope}, o.Scopes)
}

func TestConfig_Token(t *testing.T) {
	t.Run("round trip", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "state")
		c := Config{TokenFile: filepath.Join(dir, "token.json")}
		require.NoError(t, c.SaveToken("raw-refresh"))

		b, err := os.ReadFile(c.TokenFile)
		require.NoError(t, err)
		assert.JSONEq(t, `{"refresh_token":"raw-refresh"}`, string(b))

		fi, err := os.Stat(c.TokenFile)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o600), fi.Mode().Perm())
		di, err := os.Stat(dir)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0o700), di.Mode().Perm())

		tok, err := c.LoadToken()
		require.NoError(t, err)
		assert.Equal(t, redact.Secret("raw-refresh"), tok)

		require.NoError(t, c.SaveToken("second"))
		tok, err = c.LoadToken()
		require.NoError(t, err)
		assert.Equal(t, redact.Secret("second"), tok)

		entries, err := os.ReadDir(dir)
		require.NoError(t, err)
		assert.Len(t, entries, 1, "no temp files left")
	})

	t.Run("missing file", func(t *testing.T) {
		c := Config{TokenFile: filepath.Join(t.TempDir(), "token.json")}
		_, err := c.LoadToken()
		require.ErrorIs(t, err, fs.ErrNotExist)
	})

	t.Run("empty token in file", func(t *testing.T) {
		c := Config{TokenFile: filepath.Join(t.TempDir(), "token.json")}
		require.NoError(t, os.WriteFile(c.TokenFile, []byte(`{"refresh_token":""}`), 0o600))
		_, err := c.LoadToken()
		require.ErrorContains(t, err, "has no refresh token")
	})

	t.Run("broken file", func(t *testing.T) {
		c := Config{TokenFile: filepath.Join(t.TempDir(), "token.json")}
		require.NoError(t, os.WriteFile(c.TokenFile, []byte(`{`), 0o600))
		_, err := c.LoadToken()
		require.ErrorContains(t, err, "decode token file")
	})

	t.Run("save empty token", func(t *testing.T) {
		c := Config{TokenFile: filepath.Join(t.TempDir(), "token.json")}
		require.ErrorContains(t, c.SaveToken(""), "empty refresh token")
		_, err := os.Stat(c.TokenFile)
		require.ErrorIs(t, err, fs.ErrNotExist)
	})
}
