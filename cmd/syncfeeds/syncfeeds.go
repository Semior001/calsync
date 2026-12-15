// Package syncfeeds implements `calsync sync`: a one-shot copy of the
// feeds in the YAML config into Google calendars, meant to run from cron.
// The name avoids shadowing the standard library sync package.
package syncfeeds

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"

	"github.com/gofrs/flock"
	"github.com/samber/lo"

	"github.com/Semior001/calsync/cmd"
	"github.com/Semior001/calsync/internal/config"
	"github.com/Semior001/calsync/internal/ics"
	"github.com/Semior001/calsync/internal/mirror"
)

// Command syncs every configured feed once and exits.
type Command struct {
	cmd.ConfigOpts
	cmd.CommonOpts
}

// Execute loads the config and the token, takes the per-device lock and
// syncs the feeds. A run that finds the lock held does nothing.
func (c Command) Execute([]string) error {
	cfg, err := config.Load(c.Config)
	if err != nil {
		return fmt.Errorf("load config: %w: %w", err, cmd.ExitUsage)
	}

	tok, err := cfg.LoadToken()
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return fmt.Errorf("load token, run calsync login first: %w", err)
	case err != nil:
		return fmt.Errorf("load token: %w", err)
	}

	// the lock and the cli- tag namespace keep runs on one device apart,
	// as Syncer.mu does for serve
	lock := flock.New(cfg.TokenFile+".lock", flock.SetPermissions(0o600))
	locked, err := lock.TryLock()
	if err != nil {
		return fmt.Errorf("lock %s: %w", lock.Path(), err)
	}
	if !locked {
		slog.Warn("another sync holds the lock, skipping this run", "lock", lock.Path())
		return nil
	}
	defer func() {
		if err := lock.Unlock(); err != nil {
			slog.Warn("unlock", "lock", lock.Path(), "error", err)
		}
	}()

	once := mirror.Once{
		OAuth:   cfg.OAuth(),
		Fetcher: &ics.Fetcher{Client: &http.Client{Timeout: cmd.FetchTimeout}, MaxSize: cmd.MaxFeedSize},
	}
	feeds := lo.Map(cfg.Feeds, func(f config.Feed, _ int) mirror.Feed {
		return mirror.Feed{ID: f.ID, URL: f.URL, Calendar: f.Calendar}
	})
	err = once.Run(c.Context, tok, feeds)
	switch {
	case errors.Is(err, mirror.ErrAccessRevoked):
		return fmt.Errorf("sync feeds, run calsync login again: %w", err)
	case err != nil:
		return fmt.Errorf("sync feeds: %w", err)
	}
	return nil
}
