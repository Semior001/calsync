// Package serve implements `calsync serve`: the web UI and the sync loop.
package serve

import (
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/samber/lo"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"

	"github.com/Semior001/calsync/cmd"
	"github.com/Semior001/calsync/internal/ics"
	"github.com/Semior001/calsync/internal/mirror"
	"github.com/Semior001/calsync/internal/redact"
	"github.com/Semior001/calsync/internal/rest"
	"github.com/Semior001/calsync/internal/store"
)

const (
	minSecretLen = 32       // bytes of SESSION_SECRET, as `openssl rand -hex 16` gives
	maxFeedSize  = 10 << 20 // 10 MiB
	fetchTimeout = time.Minute
	userInfoURL  = "https://openidconnect.googleapis.com/v1/userinfo"
)

// Command runs the web UI and the background sync loop.
type Command struct {
	Google struct {
		ClientID     string        `long:"client-id"     env:"CLIENT_ID"     required:"true" description:"OAuth client id of the Google Cloud project"`
		ClientSecret redact.Secret `long:"client-secret" env:"CLIENT_SECRET" required:"true" description:"OAuth client secret of the Google Cloud project"` //nolint:gosec // intentional secret field
		Rate         float64       `long:"rate"          env:"RATE"          default:"5"     description:"Calendar API requests per second, shared by all users"`
	} `group:"google" namespace:"google" env-namespace:"GOOGLE"`

	URL           string        `long:"url"            env:"URL"            required:"true"                 description:"public URL of the web UI; the OAuth callback is <url>/auth/callback"`
	SessionSecret redact.Secret `long:"session-secret" env:"SESSION_SECRET" required:"true"                 description:"secret signing the session cookie, at least 32 characters"` //nolint:gosec // intentional secret field
	AllowedEmails []string      `long:"allowed-emails" env:"ALLOWED_EMAILS" required:"true" env-delim:","   description:"Google account email allowed to sign in, repeatable"`
	Listen        string        `long:"listen"         env:"LISTEN"         default:":8080"                 description:"address of the HTTP server"`
	DBPath        string        `long:"db-path"        env:"DB_PATH"        default:"/data/calsync.db"      description:"path to the SQLite database"`
	SyncInterval  time.Duration `long:"sync-interval"  env:"SYNC_INTERVAL"  default:"15m"                   description:"interval between syncs of all mappings"`

	cmd.CommonOpts
}

// Execute runs the server and the sync loop until the context is done.
func (c Command) Execute([]string) error {
	u, err := url.Parse(c.URL)
	if err != nil {
		return fmt.Errorf("parse url: %w: %w", err, cmd.ExitUsage)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("url %q must be absolute http(s): %w", c.URL, cmd.ExitUsage)
	}
	if c.SyncInterval <= 0 {
		return fmt.Errorf("sync interval %s must be positive: %w", c.SyncInterval, cmd.ExitUsage)
	}
	if math.IsNaN(c.Google.Rate) || c.Google.Rate <= 0 {
		return fmt.Errorf("google rate %g must be positive: %w", c.Google.Rate, cmd.ExitUsage)
	}
	// go-flags accepts a set but empty variable, and an empty key signs
	// sessions anyone can forge
	if len(c.SessionSecret) < minSecretLen {
		return fmt.Errorf("session secret must be at least %d characters: %w", minSecretLen, cmd.ExitUsage)
	}
	allowed := c.allowedEmails()
	if len(allowed) == 0 {
		return fmt.Errorf("allowed emails must name at least one account: %w", cmd.ExitUsage)
	}

	st, err := store.Open(c.Context, c.DBPath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() {
		if err := st.Close(); err != nil {
			slog.Warn("close store", "error", err)
		}
	}()

	oauth := &oauth2.Config{
		ClientID:     c.Google.ClientID,
		ClientSecret: string(c.Google.ClientSecret),
		Endpoint:     google.Endpoint,
		RedirectURL:  u.JoinPath("auth", "callback").String(),
	}
	syncer := mirror.NewSyncer(mirror.Config{
		Store:    st,
		OAuth:    oauth,
		Fetcher:  &ics.Fetcher{Client: &http.Client{Timeout: fetchTimeout}, MaxSize: maxFeedSize},
		Interval: c.SyncInterval,
		Allowed:  allowed,
		Limiter:  rate.NewLimiter(rate.Limit(c.Google.Rate), 1), // burst 1: no spikes above GOOGLE_RATE
	})
	srv := &rest.Server{
		Store:       st,
		OAuth:       oauth,
		UserInfoURL: userInfoURL,
		URL:         u,
		Allowed:     allowed,
		Secret:      c.SessionSecret,
		Syncer:      syncer,
		Version:     c.Version,
	}

	g, ctx := errgroup.WithContext(c.Context)
	g.Go(func() error {
		syncer.Run(ctx)
		return nil
	})
	g.Go(func() error { return srv.Run(ctx, c.Listen) })
	if err := g.Wait(); err != nil {
		return fmt.Errorf("run server: %w", err)
	}
	return nil
}

// allowedEmails returns AllowedEmails trimmed, without empty entries, so
// "a@x, b@x" allows both accounts.
func (c Command) allowedEmails() []string {
	return lo.Compact(lo.Map(c.AllowedEmails, func(e string, _ int) string { return strings.TrimSpace(e) }))
}
