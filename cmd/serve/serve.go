// Package serve implements `calsync serve`: the web UI and the sync loop.
package serve

import (
	"time"

	"github.com/Semior001/calsync/cmd"
	"github.com/Semior001/calsync/internal/redact"
)

// Command runs the web UI and the background sync loop.
type Command struct {
	Google struct {
		ClientID     string        `long:"client-id"     env:"CLIENT_ID"     required:"true" description:"OAuth client id of the Google Cloud project"`
		ClientSecret redact.Secret `long:"client-secret" env:"CLIENT_SECRET" required:"true" description:"OAuth client secret of the Google Cloud project"` //nolint:gosec // intentional secret field
	} `group:"google" namespace:"google" env-namespace:"GOOGLE"`

	URL           string        `long:"url"            env:"URL"            required:"true"                 description:"public URL of the web UI; the OAuth callback is <url>/auth/callback"`
	SessionSecret redact.Secret `long:"session-secret" env:"SESSION_SECRET" required:"true"                 description:"secret signing the session cookie"` //nolint:gosec // intentional secret field
	AllowedEmails []string      `long:"allowed-emails" env:"ALLOWED_EMAILS" required:"true" env-delim:","   description:"Google account email allowed to sign in, repeatable"`
	Listen        string        `long:"listen"         env:"LISTEN"         default:":8080"                 description:"address of the HTTP server"`
	DBPath        string        `long:"db-path"        env:"DB_PATH"        default:"/data/calsync.db"      description:"path to the SQLite database"`
	SyncInterval  time.Duration `long:"sync-interval"  env:"SYNC_INTERVAL"  default:"15m"                   description:"interval between syncs of all mappings"`

	cmd.CommonOpts
}

// Execute runs the server until the context is done.
func (c Command) Execute([]string) error {
	return nil
}
