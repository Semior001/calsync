package desktopauth

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"google.golang.org/api/calendar/v3"

	"github.com/Semior001/calsync/internal/redact"
)

func tokenBody(refresh, scope string) string {
	return fmt.Sprintf(`{"access_token":"access","token_type":"Bearer","expires_in":3600,"refresh_token":%q,"scope":%q}`,
		refresh, scope)
}

// tokenServer fakes the Google token endpoint and records the last request form.
type tokenServer struct {
	*httptest.Server
	body string

	mu   sync.Mutex
	form url.Values
}

func newTokenServer(t *testing.T, body string) *tokenServer {
	t.Helper()
	ts := &tokenServer{body: body}
	ts.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" {
			http.NotFound(w, r)
			return
		}
		_ = r.ParseForm()
		ts.mu.Lock()
		ts.form = r.PostForm
		ts.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		// Google answers a rejected exchange with 400 and an error body
		if strings.Contains(ts.body, `"error"`) {
			w.WriteHeader(http.StatusBadRequest)
		}
		_, _ = fmt.Fprint(w, ts.body)
	}))
	t.Cleanup(ts.Close)
	return ts
}

func (ts *tokenServer) lastForm() url.Values {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return ts.form
}

type loginResult struct {
	tok redact.Secret
	err error
}

// login starts Login in a goroutine and returns the parsed consent URL
// read from its output.
func login(ctx context.Context, t *testing.T, cfg *oauth2.Config) (consent *url.URL, done <-chan loginResult) {
	t.Helper()
	pr, pw := io.Pipe()
	ch := make(chan loginResult, 1)
	go func() {
		tok, err := Login(ctx, cfg, pw)
		_ = pw.CloseWithError(io.EOF)
		ch <- loginResult{tok: tok, err: err}
	}()

	sc := bufio.NewScanner(pr)
	for sc.Scan() {
		if !strings.HasPrefix(sc.Text(), "https://") {
			continue
		}
		u, err := url.Parse(sc.Text())
		require.NoError(t, err)
		go func() { _, _ = io.Copy(io.Discard, pr) }()
		return u, ch
	}
	res := <-ch
	require.FailNow(t, "no consent url in output", "login error: %v", res.err)
	return nil, nil
}

func oauthConfig(ts *tokenServer) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     "client-id",
		ClientSecret: "client-secret",
		Endpoint: oauth2.Endpoint{
			AuthURL:   "https://accounts.example.com/auth",
			TokenURL:  ts.URL + "/token",
			AuthStyle: oauth2.AuthStyleInParams,
		},
		Scopes: []string{calendar.CalendarScope},
	}
}

// callback sends the browser redirect to the loopback listener.
func callback(t *testing.T, consent *url.URL, path string, q url.Values) (status int, body string) {
	t.Helper()
	redirect, err := url.Parse(consent.Query().Get("redirect_uri"))
	require.NoError(t, err)
	redirect.Path = path
	redirect.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, redirect.String(), http.NoBody)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return resp.StatusCode, string(b)
}

func valid(consent *url.URL) url.Values {
	return url.Values{"state": {consent.Query().Get("state")}, "code": {"auth-code"}}
}

func TestLogin(t *testing.T) {
	t.Run("success", func(t *testing.T) {
		ts := newTokenServer(t, tokenBody("refresh-1", "openid "+calendar.CalendarScope))
		cfg := oauthConfig(ts)
		consent, done := login(t.Context(), t, cfg)

		q := consent.Query()
		assert.Equal(t, "accounts.example.com", consent.Host)
		assert.Equal(t, "offline", q.Get("access_type"))
		assert.Equal(t, "consent", q.Get("prompt"))
		assert.Equal(t, "S256", q.Get("code_challenge_method"))
		assert.NotEmpty(t, q.Get("state"))
		assert.Equal(t, calendar.CalendarScope, q.Get("scope"))
		redirect, err := url.Parse(q.Get("redirect_uri"))
		require.NoError(t, err)
		assert.Equal(t, "http", redirect.Scheme)
		assert.Equal(t, "127.0.0.1", redirect.Hostname())
		assert.Equal(t, "/callback", redirect.Path)

		status, body := callback(t, consent, "/callback", valid(consent))
		assert.Equal(t, http.StatusOK, status)
		assert.Contains(t, body, "return to the terminal")
		assert.NotContains(t, body, "refresh-1")
		assert.NotContains(t, body, "auth-code")

		res := <-done
		require.NoError(t, res.err)
		assert.Equal(t, redact.Secret("refresh-1"), res.tok)
		assert.Empty(t, cfg.RedirectURL, "caller's config is unchanged")

		form := ts.lastForm()
		assert.Equal(t, "auth-code", form.Get("code"))
		assert.Equal(t, q.Get("redirect_uri"), form.Get("redirect_uri"))
		sum := sha256.Sum256([]byte(form.Get("code_verifier")))
		assert.Equal(t, q.Get("code_challenge"), base64.RawURLEncoding.EncodeToString(sum[:]),
			"token exchange sends the verifier of the challenge")
	})

	t.Run("other paths do not end the wait", func(t *testing.T) {
		ts := newTokenServer(t, tokenBody("refresh-1", calendar.CalendarScope))
		consent, done := login(t.Context(), t, oauthConfig(ts))

		status, _ := callback(t, consent, "/favicon.ico", nil)
		assert.Equal(t, http.StatusNotFound, status)
		status, _ = callback(t, consent, "/", valid(consent))
		assert.Equal(t, http.StatusNotFound, status)

		status, _ = callback(t, consent, "/callback", valid(consent))
		assert.Equal(t, http.StatusOK, status)
		res := <-done
		require.NoError(t, res.err)
		assert.Equal(t, redact.Secret("refresh-1"), res.tok)
	})

	t.Run("wrong state does not end the wait", func(t *testing.T) {
		for name, q := range map[string]url.Values{
			"code":  {"state": {"wrong"}, "code": {"auth-code"}},
			"error": {"state": {"wrong"}, "error": {"access_denied"}},
			"none":  {"code": {"auth-code"}},
		} {
			t.Run(name, func(t *testing.T) {
				ts := newTokenServer(t, tokenBody("refresh-1", calendar.CalendarScope))
				consent, done := login(t.Context(), t, oauthConfig(ts))

				status, _ := callback(t, consent, "/callback", q)
				assert.Equal(t, http.StatusBadRequest, status)

				status, _ = callback(t, consent, "/callback", valid(consent))
				assert.Equal(t, http.StatusOK, status)
				res := <-done
				require.NoError(t, res.err)
				assert.Equal(t, redact.Secret("refresh-1"), res.tok)
			})
		}
	})

	t.Run("errors", func(t *testing.T) {
		tests := map[string]struct {
			token   string
			query   func(state string) url.Values
			wantErr string
		}{
			"access denied": {
				token:   tokenBody("refresh-1", calendar.CalendarScope),
				query:   func(s string) url.Values { return url.Values{"state": {s}, "error": {"access_denied"}} },
				wantErr: "authorization denied: access_denied",
			},
			"no code": {
				token:   tokenBody("refresh-1", calendar.CalendarScope),
				query:   func(s string) url.Values { return url.Values{"state": {s}} },
				wantErr: "authorization response has no code",
			},
			"no calendar scope": {
				token:   tokenBody("refresh-1", "openid email"),
				query:   func(s string) url.Values { return url.Values{"state": {s}, "code": {"auth-code"}} },
				wantErr: "calendar access not granted",
			},
			"no refresh token": {
				token:   tokenBody("", calendar.CalendarScope),
				query:   func(s string) url.Values { return url.Values{"state": {s}, "code": {"auth-code"}} },
				wantErr: "no refresh token",
			},
			"exchange rejected": {
				token:   `{"error":"invalid_grant"}`,
				query:   func(s string) url.Values { return url.Values{"state": {s}, "code": {"auth-code"}} },
				wantErr: "exchange code",
			},
		}
		for name, tt := range tests {
			t.Run(name, func(t *testing.T) {
				ts := newTokenServer(t, tt.token)
				consent, done := login(t.Context(), t, oauthConfig(ts))

				status, body := callback(t, consent, "/callback", tt.query(consent.Query().Get("state")))
				assert.Equal(t, http.StatusOK, status)
				assert.Contains(t, body, "terminal")

				res := <-done
				require.Error(t, res.err)
				assert.Contains(t, res.err.Error(), tt.wantErr)
				assert.NotContains(t, res.err.Error(), "refresh-1")
				assert.Empty(t, res.tok)
			})
		}
	})

	t.Run("second callback does not change the result", func(t *testing.T) {
		// the token endpoint holds the exchange, so the listener is still
		// open for a browser reload
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			<-release
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, tokenBody("refresh-"+r.FormValue("code"), calendar.CalendarScope))
		}))
		t.Cleanup(srv.Close)
		closeRelease := sync.OnceFunc(func() { close(release) })
		t.Cleanup(closeRelease)
		consent, done := login(t.Context(), t, oauthConfig(&tokenServer{Server: srv}))

		status, _ := callback(t, consent, "/callback", valid(consent))
		assert.Equal(t, http.StatusOK, status)
		reload := url.Values{"state": {consent.Query().Get("state")}, "code": {"other-code"}}
		status, body := callback(t, consent, "/callback", reload)
		assert.Equal(t, http.StatusOK, status)
		assert.Contains(t, body, "terminal")

		closeRelease()
		res := <-done
		require.NoError(t, res.err)
		assert.Equal(t, redact.Secret("refresh-auth-code"), res.tok, "first code exchanged")
	})

	t.Run("exchange has a deadline", func(t *testing.T) {
		ts := newTokenServer(t, tokenBody("refresh-1", calendar.CalendarScope))
		tr := &deadlineTransport{}
		ctx := context.WithValue(t.Context(), oauth2.HTTPClient, &http.Client{Transport: tr})
		consent, done := login(ctx, t, oauthConfig(ts))

		start := time.Now()
		status, _ := callback(t, consent, "/callback", valid(consent))
		assert.Equal(t, http.StatusOK, status)
		res := <-done
		require.NoError(t, res.err)

		tr.mu.Lock()
		defer tr.mu.Unlock()
		require.False(t, tr.deadline.IsZero(), "exchange without deadline")
		assert.WithinDuration(t, start.Add(exchangeTimeout), tr.deadline, 10*time.Second)
	})

	t.Run("ctx cancelled while waiting", func(t *testing.T) {
		ts := newTokenServer(t, tokenBody("refresh-1", calendar.CalendarScope))
		ctx, cancel := context.WithCancel(t.Context())
		_, done := login(ctx, t, oauthConfig(ts))
		cancel()

		res := <-done
		require.ErrorIs(t, res.err, context.Canceled)
		assert.Empty(t, res.tok)
		assert.Nil(t, ts.lastForm(), "no token exchange")
	})
}

// deadlineTransport records the deadline of the last request.
type deadlineTransport struct {
	mu       sync.Mutex
	deadline time.Time
}

func (d *deadlineTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	dl, _ := r.Context().Deadline()
	d.mu.Lock()
	d.deadline = dl
	d.mu.Unlock()
	return http.DefaultTransport.RoundTrip(r)
}
