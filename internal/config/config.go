// Package config loads the YAML config of the CLI sync and keeps its refresh token file.
package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/samber/lo"
	"go.yaml.in/yaml/v3"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"google.golang.org/api/calendar/v3"

	"github.com/Semior001/calsync/internal/redact"
)

// Config is the CLI sync configuration.
type Config struct {
	Google    Google `yaml:"google"`
	TokenFile string `yaml:"token_file"`
	Feeds     []Feed `yaml:"feeds"`
}

// Google is the OAuth client of type "Desktop app".
type Google struct {
	ClientID     string        `yaml:"client_id"`
	ClientSecret redact.Secret `yaml:"client_secret"`
}

// Feed is one ICS feed and the name of the calendar it is copied into.
type Feed struct {
	ID       string        `yaml:"id"`
	URL      redact.Secret `yaml:"url"`
	Calendar string        `yaml:"calendar"`
}

// Load reads, decodes and validates the config at path. A relative
// TokenFile is resolved against the config file's directory.
// Errors never contain a feed URL.
func Load(path string) (Config, error) {
	b, err := os.ReadFile(path) //nolint:gosec // the path is the operator's own config file
	if err != nil {
		return Config{}, fmt.Errorf("read config: %w", err)
	}

	// yaml quotes values in many errors (a wrong-typed value, a whole
	// unknown key, an alias name), and any of them may be a feed URL, so
	// only the line numbers are kept
	decodeError := func(err error) error {
		var te *yaml.TypeError
		if errors.As(err, &te) {
			lines := lo.Map(te.Errors, func(msg string, _ int) string {
				line, _, _ := strings.Cut(msg, ":")
				return line
			})
			return fmt.Errorf("unknown field or wrong type at %s", strings.Join(lines, ", "))
		}
		if m := regexp.MustCompile(`^yaml: (line \d+)`).FindStringSubmatch(err.Error()); m != nil {
			return fmt.Errorf("invalid yaml at %s", m[1])
		}
		return errors.New("invalid yaml")
	}

	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err = dec.Decode(&c); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("decode config: %w", decodeError(err))
	}

	if c.TokenFile == "" {
		c.TokenFile = "token.json"
	}
	if !filepath.IsAbs(c.TokenFile) {
		c.TokenFile = filepath.Join(filepath.Dir(path), c.TokenFile)
	}

	if err = c.validate(); err != nil {
		return Config{}, fmt.Errorf("validate config: %w", err)
	}
	return c, nil
}

func (c Config) validate() error {
	if c.Google.ClientID == "" {
		return errors.New("google.client_id is required")
	}
	if c.Google.ClientSecret == "" {
		return errors.New("google.client_secret is required")
	}
	if len(c.Feeds) == 0 {
		return errors.New("at least one feed is required")
	}

	idRe := regexp.MustCompile(`^[a-z0-9-]{1,64}$`)
	ids := make(map[string]bool, len(c.Feeds))
	calendars := make(map[string]bool, len(c.Feeds))
	for i, f := range c.Feeds {
		if !idRe.MatchString(f.ID) {
			return fmt.Errorf("feed %d: id must match [a-z0-9-]{1,64}", i+1)
		}
		if ids[f.ID] {
			return fmt.Errorf("feed %q: duplicate id", f.ID)
		}
		ids[f.ID] = true

		// the url.Parse error quotes the URL, so it is not wrapped
		u, err := url.Parse(string(f.URL))
		if err != nil || u.Host == "" || !lo.Contains([]string{"http", "https", "webcal"}, strings.ToLower(u.Scheme)) {
			return fmt.Errorf("feed %q: url must be an absolute http, https or webcal URL", f.ID)
		}

		if f.Calendar == "" {
			return fmt.Errorf("feed %q: calendar is required", f.ID)
		}
		if calendars[f.Calendar] {
			return fmt.Errorf("feed %q: calendar %q is used by another feed", f.ID, f.Calendar)
		}
		calendars[f.Calendar] = true
	}
	return nil
}

// OAuth returns the OAuth client config with the Calendar scope.
func (c Config) OAuth() *oauth2.Config {
	return &oauth2.Config{
		ClientID:     c.Google.ClientID,
		ClientSecret: string(c.Google.ClientSecret),
		Endpoint:     google.Endpoint,
		Scopes:       []string{calendar.CalendarScope},
	}
}

// tokenFile is the JSON layout of the token file. The field is a plain
// string: a redact.Secret would be written as its placeholder.
type tokenFile struct {
	RefreshToken string `json:"refresh_token"`
}

// LoadToken reads the refresh token. A missing file wraps fs.ErrNotExist.
func (c Config) LoadToken() (redact.Secret, error) {
	b, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return "", fmt.Errorf("read token file: %w", err)
	}
	var tf tokenFile
	if err = json.Unmarshal(b, &tf); err != nil {
		return "", fmt.Errorf("decode token file %s: %w", c.TokenFile, err)
	}
	if tf.RefreshToken == "" {
		return "", fmt.Errorf("token file %s has no refresh token", c.TokenFile)
	}
	return redact.Secret(tf.RefreshToken), nil
}

// SaveToken writes the refresh token with mode 0600, creating the parent
// directory with mode 0700. It writes a temp file and renames it, so a
// crash never leaves a partial token file.
func (c Config) SaveToken(tok redact.Secret) error {
	if tok == "" {
		return errors.New("empty refresh token")
	}
	b, err := json.Marshal(tokenFile{RefreshToken: string(tok)})
	if err != nil {
		return fmt.Errorf("encode token: %w", err)
	}

	dir := filepath.Dir(c.TokenFile)
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create token directory: %w", err)
	}
	// CreateTemp creates the file with mode 0600
	f, err := os.CreateTemp(dir, ".token-*")
	if err != nil {
		return fmt.Errorf("create temp token file: %w", err)
	}
	defer func() { _ = os.Remove(f.Name()) }() // no-op after a successful rename

	if _, err = f.Write(b); err != nil {
		_ = f.Close()
		return fmt.Errorf("write temp token file: %w", err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("close temp token file: %w", err)
	}
	if err = os.Rename(f.Name(), c.TokenFile); err != nil {
		return fmt.Errorf("rename temp token file: %w", err)
	}
	return nil
}
