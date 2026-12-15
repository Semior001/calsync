package main

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jessevdk/go-flags"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Semior001/calsync/cmd"
	"github.com/Semior001/calsync/internal/redact"
)

// clearEnv unsets every env var the options read, so the developer's
// environment does not leak into the parse.
func clearEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"LOG_LEVEL", "GOOGLE_CLIENT_ID", "GOOGLE_CLIENT_SECRET", "URL", "SESSION_SECRET",
		"ALLOWED_EMAILS", "LISTEN", "DB_PATH", "SYNC_INTERVAL", "CONFIG",
	} {
		t.Setenv(k, "")
		require.NoError(t, os.Unsetenv(k))
	}
}

func TestRun_ServeFromEnv(t *testing.T) {
	clearEnv(t)
	dbPath := filepath.Join(t.TempDir(), "calsync.db")
	for k, v := range map[string]string{
		"LOG_LEVEL":            "debug",
		"GOOGLE_CLIENT_ID":     "cid",
		"GOOGLE_CLIENT_SECRET": "csecret",
		"URL":                  "https://calsync.example.com",
		"SESSION_SECRET":       "0123456789abcdef0123456789abcdef",
		"ALLOWED_EMAILS":       "a@example.com,b@example.com",
		"LISTEN":               "127.0.0.1:0",
		"DB_PATH":              dbPath,
		"SYNC_INTERVAL":        "5m",
	} {
		t.Setenv(k, v)
	}

	// t.Setenv above already keeps this test out of parallel runs
	prevVersion, prevBuildDate := version, buildDate
	t.Cleanup(func() { version, buildDate = prevVersion, prevBuildDate })
	version, buildDate = "v9.9.9", "2026-01-01T00:00:00Z"
	// run sets a debug logger as the default; later tests get the old one
	prevLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	// serve runs until the context is done
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	var opts options
	require.NoError(t, run(ctx, []string{"serve"}, &opts, io.Discard, io.Discard))

	s := opts.Serve
	assert.Equal(t, "debug", s.Shared.LogLevel)
	assert.Equal(t, "cid", s.Google.ClientID)
	assert.Equal(t, redact.Secret("csecret"), s.Google.ClientSecret)
	assert.Equal(t, "https://calsync.example.com", s.URL)
	assert.Equal(t, redact.Secret("0123456789abcdef0123456789abcdef"), s.SessionSecret)
	assert.Equal(t, []string{"a@example.com", "b@example.com"}, s.AllowedEmails)
	assert.Equal(t, "127.0.0.1:0", s.Listen)
	assert.Equal(t, dbPath, s.DBPath)
	assert.Equal(t, 5*time.Minute, s.SyncInterval)
	assert.NotNil(t, s.Context)
	assert.Equal(t, "v9.9.9", s.Version)
	assert.Equal(t, "2026-01-01T00:00:00Z", s.BuildDate)
}

func TestRun_ServeDefaults(t *testing.T) {
	clearEnv(t)
	// parse only: serve with the defaults would open /data/calsync.db
	var opts options
	p := flags.NewParser(&opts, flags.HelpFlag|flags.PassDoubleDash)
	p.CommandHandler = func(flags.Commander, []string) error { return nil }
	_, err := p.ParseArgs([]string{
		"serve", "--google.client-id", "cid", "--google.client-secret", "cs",
		"--url", "http://localhost:8080", "--session-secret", "ss", "--allowed-emails", "a@example.com",
	})
	require.NoError(t, err)

	s := opts.Serve
	assert.Equal(t, "info", opts.LogLevel)
	assert.Equal(t, ":8080", s.Listen)
	assert.Equal(t, "/data/calsync.db", s.DBPath)
	assert.Equal(t, 15*time.Minute, s.SyncInterval)
	assert.Equal(t, []string{"a@example.com"}, s.AllowedEmails)
}

func TestRun_Errors(t *testing.T) {
	full := map[string]string{
		"--google.client-id":     "cid",
		"--google.client-secret": "cs",
		"--url":                  "http://localhost",
		"--session-secret":       "ss",
		"--allowed-emails":       "a@example.com",
	}
	without := func(skip string) []string {
		args := []string{"serve"}
		for k, v := range full {
			if k != skip {
				args = append(args, k, v)
			}
		}
		return args
	}

	tests := []struct {
		name     string
		args     []string
		flagsErr flags.ErrorType
	}{
		{name: "unknown command", args: []string{"bogus"}, flagsErr: flags.ErrUnknownCommand},
		{name: "no command", args: nil, flagsErr: flags.ErrCommandRequired},
		{name: "bad log level", args: append([]string{"--log-level", "loud"}, without("")...), flagsErr: flags.ErrInvalidChoice},
		{name: "bad sync interval", args: append(without(""), "--sync-interval", "soon"), flagsErr: flags.ErrMarshal},
		{name: "serve without client id", args: without("--google.client-id"), flagsErr: flags.ErrRequired},
		{name: "serve without client secret", args: without("--google.client-secret"), flagsErr: flags.ErrRequired},
		{name: "serve without url", args: without("--url"), flagsErr: flags.ErrRequired},
		{name: "serve without session secret", args: without("--session-secret"), flagsErr: flags.ErrRequired},
		{name: "serve without allowed emails", args: without("--allowed-emails"), flagsErr: flags.ErrRequired},
		{name: "login without config", args: []string{"login"}, flagsErr: flags.ErrRequired},
		{name: "sync without config", args: []string{"sync"}, flagsErr: flags.ErrRequired},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearEnv(t)
			var usage strings.Builder
			err := run(t.Context(), tt.args, &options{}, io.Discard, &usage)
			require.Error(t, err)

			var code cmd.ErrCode
			require.ErrorAs(t, err, &code)
			assert.Equal(t, cmd.ExitUsage, code)

			var ferr *flags.Error
			require.ErrorAs(t, err, &ferr)
			assert.Equal(t, tt.flagsErr, ferr.Type)
			assert.NotEmpty(t, usage.String())
		})
	}
}

func TestRun_LoginFromEnv(t *testing.T) {
	clearEnv(t)
	path := filepath.Join(t.TempDir(), "absent.yml")
	t.Setenv("CONFIG", path)
	prevLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	// a missing config fails before the sign-in starts
	var stdout strings.Builder
	var opts options
	err := run(t.Context(), []string{"login"}, &opts, &stdout, io.Discard)
	var code cmd.ErrCode
	require.ErrorAs(t, err, &code)
	assert.Equal(t, cmd.ExitUsage, code)

	assert.Equal(t, path, opts.Login.Config)
	assert.Same(t, &stdout, opts.Login.Stdout)
	assert.NotNil(t, opts.Login.Context)
}

func TestRun_Help(t *testing.T) {
	clearEnv(t)
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "top level", args: []string{"--help"}, want: "serve"},
		{name: "serve", args: []string{"serve", "--help"}, want: "--allowed-emails"},
		{name: "login listed", args: []string{"--help"}, want: "  login  sign in"},
		{name: "login", args: []string{"login", "--help"}, want: "--config"},
		{name: "sync listed", args: []string{"--help"}, want: "  sync   copy the ICS feeds"},
		{name: "sync", args: []string{"sync", "--help"}, want: "--config"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr strings.Builder
			require.NoError(t, run(t.Context(), tt.args, &options{}, &stdout, &stderr))
			assert.Contains(t, stdout.String(), "Usage:")
			assert.Contains(t, stdout.String(), tt.want)
			assert.Empty(t, stderr.String())
		})
	}
}
