// Package main is the calsync entrypoint.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/jessevdk/go-flags"

	"github.com/Semior001/calsync/cmd"
	"github.com/Semior001/calsync/cmd/login"
	"github.com/Semior001/calsync/cmd/serve"
	"github.com/Semior001/calsync/cmd/syncfeeds"
)

// version and buildDate are set at build time with -ldflags -X.
var (
	version   = "unknown"
	buildDate = "unknown"
)

type options struct {
	cmd.Options `group:"shared options"`

	Serve serve.Command     `command:"serve" description:"run the web UI and sync ICS feeds into Google calendars"`
	Login login.Command     `command:"login" description:"sign in to Google in a browser and save the refresh token for sync"`
	Sync  syncfeeds.Command `command:"sync"  description:"copy the ICS feeds of the config into Google calendars once and exit"`
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], &options{}, os.Stdout, os.Stderr)
	stop()
	if err == nil {
		return
	}

	fmt.Fprintf(os.Stderr, "calsync: %v\n", err)
	code := cmd.ErrCode(1)
	errors.As(err, &code)
	os.Exit(int(code))
}

// run parses args into opts and executes the selected command. Requested
// help goes to stdout; logs and the help after a usage error go to stderr.
func run(ctx context.Context, args []string, opts *options, stdout, stderr io.Writer) error {
	p := flags.NewParser(opts, flags.HelpFlag|flags.PassDoubleDash)
	p.CommandHandler = func(command flags.Commander, args []string) error {
		var lvl slog.Level
		if err := lvl.UnmarshalText([]byte(opts.LogLevel)); err != nil {
			return fmt.Errorf("parse log level: %w", err)
		}
		slog.SetDefault(slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: lvl})))

		if c, ok := command.(interface{ SetCommonOpts(cmd.CommonOpts) }); ok {
			c.SetCommonOpts(cmd.CommonOpts{Context: ctx, Stdout: stdout, Shared: opts.Options, Version: version, BuildDate: buildDate})
		}
		return command.Execute(args)
	}

	_, err := p.ParseArgs(args)
	var ferr *flags.Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &ferr) && errors.Is(ferr.Type, flags.ErrHelp):
		if _, werr := fmt.Fprintln(stdout, ferr.Message); werr != nil {
			return fmt.Errorf("write help: %w", werr)
		}
		return nil
	case errors.As(err, &ferr):
		p.WriteHelp(stderr)
		return fmt.Errorf("parse options: %w: %w", err, cmd.ExitUsage)
	default:
		return err
	}
}
