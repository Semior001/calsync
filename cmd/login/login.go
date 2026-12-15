// Package login implements `calsync login`: a one-time browser sign-in
// that saves the refresh token used by `calsync sync`.
package login

import (
	"fmt"

	"github.com/Semior001/calsync/cmd"
	"github.com/Semior001/calsync/internal/config"
	"github.com/Semior001/calsync/internal/desktopauth"
)

// Command signs in to Google and saves the refresh token to the token file.
type Command struct {
	cmd.ConfigOpts
	cmd.CommonOpts
}

// Execute loads the config, runs the loopback sign-in and saves the token.
func (c Command) Execute([]string) error {
	cfg, err := config.Load(c.Config)
	if err != nil {
		return fmt.Errorf("load config: %w: %w", err, cmd.ExitUsage)
	}

	tok, err := desktopauth.Login(c.Context, cfg.OAuth(), c.Stdout)
	if err != nil {
		return fmt.Errorf("login: %w", err)
	}
	if err = cfg.SaveToken(tok); err != nil {
		return fmt.Errorf("save token: %w", err)
	}
	if _, err = fmt.Fprintf(c.Stdout, "Signed in, refresh token saved to %s\n", cfg.TokenFile); err != nil {
		return fmt.Errorf("write result: %w", err)
	}
	return nil
}
