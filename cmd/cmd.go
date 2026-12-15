// Package cmd holds the options and exit codes shared by all calsync commands.
package cmd

import (
	"context"
	"strconv"
	"time"
)

// ErrCode is an error carrying the process exit code; main exits with it.
type ErrCode int

// Error returns the exit code as text.
func (e ErrCode) Error() string { return "exit code " + strconv.Itoa(int(e)) }

// ExitUsage is the exit code for invalid command line usage.
const ExitUsage ErrCode = 2

// Limits of one ICS feed fetch, shared by the commands that sync feeds.
const (
	MaxFeedSize  = 10 << 20 // 10 MiB
	FetchTimeout = time.Minute
)

// Options are the options shared by every command.
type Options struct {
	LogLevel string `long:"log-level" env:"LOG_LEVEL" default:"info" choice:"debug" choice:"info" choice:"warn" choice:"error" description:"log level"` //nolint:staticcheck // go-flags takes repeated choice tags
}

// CommonOpts is embedded by every command and set by main before Execute.
type CommonOpts struct {
	Context   context.Context
	Shared    Options `no-flag:"true"`
	Version   string
	BuildDate string
}

// SetCommonOpts sets the common options.
func (c *CommonOpts) SetCommonOpts(cc CommonOpts) { *c = cc }
