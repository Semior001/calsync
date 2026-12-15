package login

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"google.golang.org/api/calendar/v3"

	"github.com/Semior001/calsync/cmd"
	"github.com/Semior001/calsync/internal/gcal/gcaltest"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yml")
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	return path
}

func TestCommand_Execute(t *testing.T) {
	t.Run("invalid config is a usage error", func(t *testing.T) {
		for name, path := range map[string]string{
			"missing file": filepath.Join(t.TempDir(), "absent.yml"),
			"no feeds":     writeConfig(t, "google: {client_id: id, client_secret: shh}\n"),
		} {
			t.Run(name, func(t *testing.T) {
				var out strings.Builder
				c := Command{ConfigOpts: cmd.ConfigOpts{Config: path}}
				c.Context, c.Stdout = t.Context(), &out
				err := c.Execute(nil)
				require.Error(t, err)
				var code cmd.ErrCode
				require.ErrorAs(t, err, &code)
				assert.Equal(t, cmd.ExitUsage, code)
				assert.Empty(t, out.String(), "no consent url before the config is valid")
			})
		}
	})

	t.Run("signs in and saves the token", func(t *testing.T) {
		path := writeConfig(t, loginConfig)
		out, err := signIn(t, path, url.Values{"code": {"auth-code"}})
		require.NoError(t, err)
		tokenFile := filepath.Join(filepath.Dir(path), "state", "token.json")
		assert.Contains(t, out, tokenFile)
		assert.NotContains(t, out, "refresh-1")

		b, err := os.ReadFile(tokenFile) //nolint:gosec // test file in t.TempDir
		require.NoError(t, err)
		var tf struct {
			RefreshToken string `json:"refresh_token"`
		}
		require.NoError(t, json.Unmarshal(b, &tf))
		assert.Equal(t, "refresh-1", tf.RefreshToken)
	})

	t.Run("failed sign-in keeps the saved token", func(t *testing.T) {
		path := writeConfig(t, loginConfig)
		tokenFile := filepath.Join(filepath.Dir(path), "state", "token.json")
		require.NoError(t, os.MkdirAll(filepath.Dir(tokenFile), 0o700))
		require.NoError(t, os.WriteFile(tokenFile, []byte(`{"refresh_token":"old"}`), 0o600))

		_, err := signIn(t, path, url.Values{"error": {"access_denied"}})
		require.ErrorContains(t, err, "login: authorization denied: access_denied")
		var code cmd.ErrCode
		assert.NotErrorAs(t, err, &code, "exit code 1 is the default")

		b, err := os.ReadFile(tokenFile) //nolint:gosec // test file in t.TempDir
		require.NoError(t, err)
		assert.JSONEq(t, `{"refresh_token":"old"}`, string(b))
	})
}

const loginConfig = `google: {client_id: id, client_secret: shh}
token_file: state/token.json
feeds:
  - {id: a, url: "https://example.com/a.ics", calendar: A}
`

// signIn runs the login command with the config at path against a fake
// token endpoint, answers the consent with q plus the state, and returns
// the output after the consent URL and the command's error.
func signIn(t *testing.T, path string, q url.Values) (string, error) {
	t.Helper()
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" || r.FormValue("code") != "auth-code" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":"access","token_type":"Bearer","expires_in":3600,"refresh_token":"refresh-1","scope":%q}`,
			calendar.CalendarScope)
	}))
	t.Cleanup(tokenSrv.Close)
	hc := &http.Client{Transport: gcaltest.Rewrite{"oauth2.googleapis.com": tokenSrv.URL}}
	ctx := context.WithValue(t.Context(), oauth2.HTTPClient, hc)

	pr, pw := io.Pipe()
	c := Command{ConfigOpts: cmd.ConfigOpts{Config: path}}
	c.Context, c.Stdout = ctx, pw
	done := make(chan error, 1)
	go func() {
		err := c.Execute(nil)
		_ = pw.CloseWithError(io.EOF)
		done <- err
	}()

	var consent *url.URL
	var err error
	sc := bufio.NewScanner(pr)
	for sc.Scan() {
		if strings.HasPrefix(sc.Text(), "https://") {
			consent, err = url.Parse(sc.Text())
			require.NoError(t, err)
			break
		}
	}
	require.NotNil(t, consent, "consent url in output")
	var rest strings.Builder
	copied := make(chan struct{})
	go func() { _, _ = io.Copy(&rest, pr); close(copied) }()
	assert.Equal(t, "accounts.google.com", consent.Host)

	redirect, err := url.Parse(consent.Query().Get("redirect_uri"))
	require.NoError(t, err)
	q.Set("state", consent.Query().Get("state"))
	redirect.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, redirect.String(), http.NoBody)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	err = <-done
	<-copied
	return rest.String(), err
}
