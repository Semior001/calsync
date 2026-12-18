package serve

import (
	"context"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Semior001/calsync/cmd"
	"github.com/Semior001/calsync/internal/redact"
)

func newCommand(ctx context.Context, t *testing.T) Command {
	t.Helper()
	c := Command{
		URL:           "https://calsync.example.com",
		SessionSecret: "0123456789abcdef0123456789abcdef",
		AllowedEmails: []string{"user@example.com"},
		Listen:        "127.0.0.1:0",
		DBPath:        filepath.Join(t.TempDir(), "calsync.db"),
		SyncInterval:  time.Hour,
	}
	c.Google.ClientID = "client"
	c.Google.ClientSecret = "client-secret"
	c.Google.Rate = 5
	c.Context = ctx
	return c
}

// freeAddr returns a local address with a port that was free a moment ago.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}

func TestCommand_Execute(t *testing.T) {
	t.Run("serves the UI until context cancel", func(t *testing.T) {
		for name, tt := range map[string]struct{ url, callback string }{
			"host":           {url: "https://calsync.example.com", callback: "https://calsync.example.com/auth/callback"},
			"trailing slash": {url: "https://calsync.example.com/", callback: "https://calsync.example.com/auth/callback"},
			"path prefix":    {url: "https://example.com/calsync/", callback: "https://example.com/calsync/auth/callback"},
		} {
			t.Run(name, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				c := newCommand(ctx, t)
				c.URL, c.Listen = tt.url, freeAddr(t)

				errCh := make(chan error, 1)
				go func() { errCh <- c.Execute(nil) }()

				client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
				get := func(path string) (*http.Response, string) {
					resp, err := client.Get("http://" + c.Listen + path)
					if err != nil {
						return nil, ""
					}
					defer resp.Body.Close()
					b, _ := io.ReadAll(resp.Body)
					return resp, string(b)
				}
				require.Eventually(t, func() bool { resp, _ := get("/"); return resp != nil }, 5*time.Second, 10*time.Millisecond)

				resp, b := get("/")
				require.NotNil(t, resp)
				assert.Equal(t, http.StatusOK, resp.StatusCode)
				assert.Contains(t, b, `href="/auth/login"`)

				resp, _ = get("/auth/login")
				require.NotNil(t, resp)
				require.Equal(t, http.StatusFound, resp.StatusCode)
				loc, err := url.Parse(resp.Header.Get("Location"))
				require.NoError(t, err)
				assert.Equal(t, tt.callback, loc.Query().Get("redirect_uri"))
				assert.Equal(t, "client", loc.Query().Get("client_id"))

				cancel()
				select {
				case err := <-errCh:
					require.NoError(t, err)
				case <-time.After(5 * time.Second):
					t.Fatal("Execute did not return after cancel")
				}
			})
		}
	})

	t.Run("listen error", func(t *testing.T) {
		c := newCommand(t.Context(), t)
		c.Listen = "bad-address"
		err := c.Execute(nil)
		require.Error(t, err)
		assert.ErrorContains(t, err, "run server")
	})

	t.Run("bad db path", func(t *testing.T) {
		c := newCommand(t.Context(), t)
		c.DBPath = filepath.Join(t.TempDir(), "missing", "calsync.db")
		err := c.Execute(nil)
		require.Error(t, err)
		assert.ErrorContains(t, err, "open store")
	})

	tbl := []struct {
		name, url string
		interval  time.Duration
		rate      float64
		wantErr   string
	}{
		{name: "unparsable url", url: "http://bad host", interval: time.Hour, rate: 5, wantErr: "parse url"},
		{name: "relative url", url: "/calsync", interval: time.Hour, rate: 5, wantErr: "must be absolute"},
		{name: "unsupported scheme", url: "ftp://calsync.example.com", interval: time.Hour, rate: 5, wantErr: "must be absolute"},
		{name: "zero interval", url: "https://calsync.example.com", interval: 0, rate: 5, wantErr: "must be positive"},
		{name: "negative interval", url: "https://calsync.example.com", interval: -time.Minute, rate: 5, wantErr: "must be positive"},
		{name: "zero rate", url: "https://calsync.example.com", interval: time.Hour, rate: 0, wantErr: "google rate"},
		{name: "negative rate", url: "https://calsync.example.com", interval: time.Hour, rate: -1, wantErr: "google rate"},
		{name: "NaN rate", url: "https://calsync.example.com", interval: time.Hour, rate: math.NaN(), wantErr: "google rate"},
	}
	for _, tt := range tbl {
		t.Run(tt.name, func(t *testing.T) {
			c := newCommand(t.Context(), t)
			c.URL, c.SyncInterval, c.Google.Rate = tt.url, tt.interval, tt.rate
			err := c.Execute(nil)
			require.ErrorIs(t, err, cmd.ExitUsage)
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}

	for name, tt := range map[string]struct {
		secret  redact.Secret
		emails  []string
		wantErr string
	}{
		"empty secret":       {secret: "", emails: []string{"a@example.com"}, wantErr: "session secret must be at least 32"},
		"short secret":       {secret: "0123456789abcdef0123456789abcde", emails: []string{"a@example.com"}, wantErr: "session secret must be at least 32"},
		"empty email list":   {secret: "0123456789abcdef0123456789abcdef", emails: []string{""}, wantErr: "at least one account"},
		"only blank entries": {secret: "0123456789abcdef0123456789abcdef", emails: []string{" ", ""}, wantErr: "at least one account"},
	} {
		t.Run(name, func(t *testing.T) {
			c := newCommand(t.Context(), t)
			c.SessionSecret, c.AllowedEmails = tt.secret, tt.emails
			err := c.Execute(nil)
			require.ErrorIs(t, err, cmd.ExitUsage)
			assert.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestCommand_allowedEmails(t *testing.T) {
	c := Command{AllowedEmails: []string{"a@example.com", " b@example.com", "", "c@example.com "}}
	assert.Equal(t, []string{"a@example.com", "b@example.com", "c@example.com"}, c.allowedEmails())
}
