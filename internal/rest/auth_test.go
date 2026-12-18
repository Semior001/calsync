package rest

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	"golang.org/x/time/rate"
	"google.golang.org/api/calendar/v3"

	"github.com/Semior001/calsync/internal/gcal/gcaltest"
	"github.com/Semior001/calsync/internal/ics"
	"github.com/Semior001/calsync/internal/mirror"
	"github.com/Semior001/calsync/internal/redact"
	"github.com/Semior001/calsync/internal/store"
)

const (
	testEmail = "user@example.com"
	authURL   = "https://accounts.example.com/auth"
	allScopes = "openid https://www.googleapis.com/auth/userinfo.email " + calendar.CalendarScope
)

// google fakes the Google token and userinfo endpoints.
type google struct {
	*httptest.Server

	mu             sync.Mutex
	token          string // token endpoint response body
	userinfo       string // userinfo endpoint response body
	userinfoStatus int    // userinfo response status, 0 means 200
	verifier       string // code_verifier of the last exchange
	revoked        bool   // a refresh answers invalid_grant

	// when set, a refresh signals entered and waits for release
	entered, release chan struct{}
}

func (g *google) set(token, userinfo string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.token, g.userinfo = token, userinfo
}

func tokenBody(refresh, scope string) string {
	return fmt.Sprintf(`{"access_token":"access","token_type":"Bearer","expires_in":3600,"refresh_token":%q,"scope":%q}`,
		refresh, scope)
}

func userinfoBody(email string, verified bool) string {
	return fmt.Sprintf(`{"email":%q,"email_verified":%t}`, email, verified)
}

type env struct {
	srv    *Server
	h      http.Handler
	store  *store.Store
	google *google
	cal    *gcaltest.Server
	dbPath string
}

func newEnv(t *testing.T, publicURL string) *env {
	t.Helper()

	g := &google{token: tokenBody("refresh-1", allScopes), userinfo: userinfoBody("User@Example.com", true)}
	g.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		entered, release := g.entered, g.release
		g.mu.Unlock()
		if entered != nil && r.PostFormValue("grant_type") == "refresh_token" {
			entered <- struct{}{}
			<-release
		}

		g.mu.Lock()
		defer g.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			if r.PostFormValue("grant_type") == "refresh_token" && g.revoked {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = fmt.Fprint(w, `{"error":"invalid_grant"}`)
				return
			}
			if r.PostFormValue("grant_type") == "refresh_token" {
				// the access token names the refresh token, so calendar calls
				// show whose credentials they use
				_, _ = fmt.Fprintf(w, `{"access_token":"access-%s","token_type":"Bearer","expires_in":3600}`,
					r.PostFormValue("refresh_token"))
				return
			}
			g.verifier = r.PostFormValue("code_verifier")
			_, _ = fmt.Fprint(w, g.token)
		case "/userinfo":
			if r.Header.Get("Authorization") != "Bearer access" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if g.userinfoStatus != 0 {
				w.WriteHeader(g.userinfoStatus)
			}
			_, _ = fmt.Fprint(w, g.userinfo)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(g.Close)

	dbPath := filepath.Join(t.TempDir(), "calsync.db")
	st, err := store.Open(t.Context(), dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })

	u, err := url.Parse(publicURL)
	require.NoError(t, err)

	s := &Server{
		Store: st,
		OAuth: &oauth2.Config{
			ClientID: "client", ClientSecret: "client-secret",
			Endpoint:    oauth2.Endpoint{AuthURL: authURL, TokenURL: g.URL + "/token", AuthStyle: oauth2.AuthStyleInParams},
			RedirectURL: publicURL + "/auth/callback",
		},
		UserInfoURL: g.URL + "/userinfo",
		URL:         u,
		Allowed:     []string{"USER@example.com", "other@example.com"},
		Secret:      "session-secret",
	}
	cal := gcaltest.NewServer(t, 0)
	s.Version = "v-test"
	s.Syncer = mirror.NewSyncer(mirror.Config{
		Store: st, OAuth: s.OAuth, Fetcher: &ics.Fetcher{Client: http.DefaultClient, MaxSize: 1 << 20},
		CalendarOpts: cal.Options(), Limiter: rate.NewLimiter(rate.Inf, 1), Interval: time.Hour, Allowed: s.Allowed,
	})
	return &env{srv: s, h: s.routes(), store: st, google: g, cal: cal, dbPath: dbPath}
}

func (e *env) do(t *testing.T, req *http.Request) *http.Response {
	t.Helper()
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec.Result()
}

func findCookie(resp *http.Response, name string) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// login starts a sign-in and returns the state cookie and redirect URL.
func (e *env) login(t *testing.T) (*http.Cookie, *url.URL) {
	t.Helper()
	resp := e.do(t, httptest.NewRequest(http.MethodGet, "/auth/login", http.NoBody))
	require.Equal(t, http.StatusFound, resp.StatusCode)
	c := findCookie(resp, stateCookie)
	require.NotNil(t, c)
	loc, err := url.Parse(resp.Header.Get("Location"))
	require.NoError(t, err)
	return c, loc
}

// callback completes a sign-in started by login.
func (e *env) callback(t *testing.T) *http.Response {
	t.Helper()
	c, loc := e.login(t)
	req := httptest.NewRequest(http.MethodGet,
		"/auth/callback?code=code-1&state="+url.QueryEscape(loc.Query().Get("state")), http.NoBody)
	req.AddCookie(c)
	return e.do(t, req)
}

func body(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(b)
}

func (e *env) assertNoUser(t *testing.T) {
	t.Helper()
	_, err := e.store.User(t.Context(), testEmail)
	require.ErrorIs(t, err, sql.ErrNoRows)
}

func TestServer_Login(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	c, loc := e.login(t)

	assert.Equal(t, authURL, loc.Scheme+"://"+loc.Host+loc.Path)
	q := loc.Query()
	assert.Equal(t, "client", q.Get("client_id"))
	assert.Equal(t, "https://calsync.example.com/auth/callback", q.Get("redirect_uri"))
	assert.Equal(t, "code", q.Get("response_type"))
	assert.Equal(t, "offline", q.Get("access_type"))
	assert.Equal(t, "consent", q.Get("prompt"))
	assert.Equal(t, "openid email "+calendar.CalendarScope, q.Get("scope"))
	assert.Equal(t, "S256", q.Get("code_challenge_method"))
	assert.NotEmpty(t, q.Get("code_challenge"))
	assert.NotEmpty(t, q.Get("state"))

	var st oauthState
	require.NoError(t, e.srv.verify(macState, c.Value, &st))
	assert.Equal(t, q.Get("state"), st.State)
	assert.Equal(t, oauth2.S256ChallengeFromVerifier(st.Verifier), q.Get("code_challenge"))
	assert.Equal(t, "/auth/", c.Path)
	assert.True(t, c.HttpOnly)
	assert.Equal(t, http.SameSiteLaxMode, c.SameSite)
}

func TestServer_Callback(t *testing.T) {
	t.Run("happy path", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		c, loc := e.login(t)
		req := httptest.NewRequest(http.MethodGet,
			"/auth/callback?code=code-1&state="+url.QueryEscape(loc.Query().Get("state")), http.NoBody)
		req.AddCookie(c)
		resp := e.do(t, req)

		require.Equal(t, http.StatusSeeOther, resp.StatusCode)
		assert.Equal(t, "/", resp.Header.Get("Location"))

		sum := sha256.Sum256([]byte(e.google.verifier))
		assert.Equal(t, loc.Query().Get("code_challenge"), base64.RawURLEncoding.EncodeToString(sum[:]),
			"token exchange sends the verifier of the challenge")

		sc := findCookie(resp, sessionCookie)
		require.NotNil(t, sc)
		assert.True(t, sc.HttpOnly)
		assert.Equal(t, "/", sc.Path)
		assert.Equal(t, int(sessionTTL.Seconds()), sc.MaxAge)
		var sess session
		require.NoError(t, e.srv.verify(macSession, sc.Value, &sess))
		assert.Equal(t, testEmail, sess.Email, "email lowercased")
		assert.NotEmpty(t, sess.Nonce)

		stc := findCookie(resp, stateCookie)
		require.NotNil(t, stc)
		assert.Equal(t, -1, stc.MaxAge, "state cookie cleared")

		u, err := e.store.User(t.Context(), testEmail)
		require.NoError(t, err)
		assert.Equal(t, redact.Secret("refresh-1"), u.RefreshToken)
	})

	t.Run("bad state", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		c, loc := e.login(t)
		state := loc.Query().Get("state")

		tampered := *c
		tampered.Value = strings.Replace(c.Value, ".", "x.", 1)

		expired, err := e.srv.sign(macState, oauthState{State: state, Verifier: "v", Exp: time.Now().Add(-time.Minute)})
		require.NoError(t, err)

		tests := map[string]struct {
			state  string
			cookie *http.Cookie
		}{
			"state mismatch":   {state: "other", cookie: c},
			"no cookie":        {state: state},
			"tampered cookie":  {state: state, cookie: &tampered},
			"expired cookie":   {state: state, cookie: &http.Cookie{Name: stateCookie, Value: expired}},
			"session as state": {state: state, cookie: &http.Cookie{Name: stateCookie, Value: e.sessionValue(t, testEmail)}},
		}
		for name, tt := range tests {
			t.Run(name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodGet, "/auth/callback?code=code-1&state="+url.QueryEscape(tt.state), http.NoBody)
				if tt.cookie != nil {
					req.AddCookie(tt.cookie)
				}
				resp := e.do(t, req)
				assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
				assert.Nil(t, findCookie(resp, sessionCookie))
				e.assertNoUser(t)
			})
		}
	})

	t.Run("not allowlisted", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.google.set(tokenBody("refresh-1", allScopes), userinfoBody("stranger@example.com", true))
		resp := e.callback(t)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		b := body(t, resp)
		assert.Contains(t, b, `<link rel="stylesheet" href="/static/style.css">`)
		assert.Contains(t, b, `<meta name="viewport"`)
		assert.Contains(t, b, "<h1>Access denied</h1>")
		assert.Contains(t, b, "<p>This Google account is not allowed to use calsync.</p>")
		assert.Contains(t, b, `<a class="button primary" href="/auth/login">Sign in again</a>`)
		assert.Nil(t, findCookie(resp, sessionCookie))
		_, err := e.store.User(t.Context(), "stranger@example.com")
		require.ErrorIs(t, err, sql.ErrNoRows)
	})

	t.Run("unverified email", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.google.set(tokenBody("refresh-1", allScopes), userinfoBody(testEmail, false))
		resp := e.callback(t)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		assert.Nil(t, findCookie(resp, sessionCookie))
		e.assertNoUser(t)
	})

	t.Run("calendar scope not granted", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.google.set(tokenBody("refresh-1", "openid email"), userinfoBody(testEmail, true))
		resp := e.callback(t)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		assert.Contains(t, body(t, resp), "grant calendar access")
		assert.Nil(t, findCookie(resp, sessionCookie))
		e.assertNoUser(t)
	})

	t.Run("no refresh token keeps the stored one", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		require.NoError(t, e.store.UpsertUser(t.Context(), testEmail, "stored-token"))
		e.google.set(tokenBody("", allScopes), userinfoBody(testEmail, true))
		resp := e.callback(t)
		assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
		assert.NotNil(t, findCookie(resp, sessionCookie))
		u, err := e.store.User(t.Context(), testEmail)
		require.NoError(t, err)
		assert.Equal(t, redact.Secret("stored-token"), u.RefreshToken)
	})

	t.Run("no refresh token and none stored", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		e.google.set(tokenBody("", allScopes), userinfoBody(testEmail, true))
		resp := e.callback(t)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		assert.Contains(t, body(t, resp), "Sign in again")
		assert.Nil(t, findCookie(resp, sessionCookie))
		e.assertNoUser(t)
	})

	t.Run("google errors", func(t *testing.T) {
		tests := map[string]struct {
			token, userinfo string
			userinfoStatus  int
		}{
			"exchange rejected": {token: `{"error":"invalid_grant"}`, userinfo: userinfoBody(testEmail, true)},
			"userinfo garbage":  {token: tokenBody("refresh-1", allScopes), userinfo: `not json`},
			"userinfo status": {token: tokenBody("refresh-1", allScopes), userinfo: userinfoBody(testEmail, true),
				userinfoStatus: http.StatusInternalServerError},
		}
		for name, tt := range tests {
			t.Run(name, func(t *testing.T) {
				e := newEnv(t, "https://calsync.example.com")
				e.google.set(tt.token, tt.userinfo)
				e.google.userinfoStatus = tt.userinfoStatus
				resp := e.callback(t)
				assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
				assert.Nil(t, findCookie(resp, sessionCookie))
				e.assertNoUser(t)
			})
		}
	})

	t.Run("missing code", func(t *testing.T) {
		e := newEnv(t, "https://calsync.example.com")
		c, loc := e.login(t)
		req := httptest.NewRequest(http.MethodGet,
			"/auth/callback?error=access_denied&state="+url.QueryEscape(loc.Query().Get("state")), http.NoBody)
		req.AddCookie(c)
		resp := e.do(t, req)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
		e.assertNoUser(t)
	})
}

func (e *env) sessionValue(t *testing.T, email string) string {
	t.Helper()
	v, err := e.srv.sign(macSession, session{Email: email, Exp: time.Now().Add(time.Hour), Nonce: "nonce"})
	require.NoError(t, err)
	return v
}

func TestServer_RequireUser(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	var got session
	h := e.srv.requireUser(func(w http.ResponseWriter, _ *http.Request, sess session) {
		got = sess
		w.WriteHeader(http.StatusNoContent)
	})
	csrf := e.srv.csrfToken(session{Nonce: "nonce"})

	expired, err := e.srv.sign(macSession, session{Email: testEmail, Exp: time.Now().Add(-time.Minute), Nonce: "nonce"})
	require.NoError(t, err)
	stateSigned, err := e.srv.sign(macState, session{Email: testEmail, Exp: time.Now().Add(time.Hour), Nonce: "nonce"})
	require.NoError(t, err)
	valid := e.sessionValue(t, testEmail)
	payload, sig, _ := strings.Cut(valid, ".")
	forged, err := e.srv.sign(macSession, session{Email: "other@example.com", Exp: time.Now().Add(time.Hour)})
	require.NoError(t, err)
	forgedPayload, _, _ := strings.Cut(forged, ".")

	tests := map[string]struct {
		method, cookie, header, form string
		want                         int
	}{
		"get with session":          {method: http.MethodGet, cookie: valid, want: http.StatusNoContent},
		"no cookie":                 {method: http.MethodGet, want: http.StatusUnauthorized},
		"garbage cookie":            {method: http.MethodGet, cookie: "garbage", want: http.StatusUnauthorized},
		"tampered payload":          {method: http.MethodGet, cookie: forgedPayload + "." + sig, want: http.StatusUnauthorized},
		"tampered signature":        {method: http.MethodGet, cookie: payload + ".AAAA", want: http.StatusUnauthorized},
		"expired session":           {method: http.MethodGet, cookie: expired, want: http.StatusUnauthorized},
		"signed for another use":    {method: http.MethodGet, cookie: stateSigned, want: http.StatusUnauthorized},
		"email not allowed anymore": {method: http.MethodGet, cookie: e.sessionValue(t, "gone@example.com"), want: http.StatusUnauthorized},
		"post without csrf":         {method: http.MethodPost, cookie: valid, want: http.StatusForbidden},
		"post with wrong csrf":      {method: http.MethodPost, cookie: valid, header: "wrong", want: http.StatusForbidden},
		"post with csrf header":     {method: http.MethodPost, cookie: valid, header: csrf, want: http.StatusNoContent},
		"post with csrf field":      {method: http.MethodPost, cookie: valid, form: csrf, want: http.StatusNoContent},
		"delete with csrf header":   {method: http.MethodDelete, cookie: valid, header: csrf, want: http.StatusNoContent},
		"delete without csrf":       {method: http.MethodDelete, cookie: valid, want: http.StatusForbidden},
		"csrf of another session": {method: http.MethodPost, cookie: valid,
			header: e.srv.csrfToken(session{Nonce: "other"}), want: http.StatusForbidden},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got = session{}
			form := url.Values{}
			if tt.form != "" {
				form.Set(csrfField, tt.form)
			}
			req := httptest.NewRequest(tt.method, "/x", strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			if tt.cookie != "" {
				req.AddCookie(&http.Cookie{Name: sessionCookie, Value: tt.cookie})
			}
			if tt.header != "" {
				req.Header.Set(csrfHeader, tt.header)
			}
			rec := httptest.NewRecorder()
			h(rec, req)
			assert.Equal(t, tt.want, rec.Code)
			if tt.want == http.StatusNoContent {
				assert.Equal(t, testEmail, got.Email)
			}
		})
	}

	t.Run("htmx request without session reloads the page", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/x", http.NoBody)
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		h(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Equal(t, "true", rec.Header().Get("HX-Refresh"), "htmx reloads instead of polling on")
	})

	t.Run("plain request without session is not told to refresh", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodGet, "/x", http.NoBody))
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
		assert.Empty(t, rec.Header().Get("HX-Refresh"))
	})

	t.Run("allowlist change locks the user out", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/x", http.NoBody)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: valid})
		prev := e.srv.Allowed
		e.srv.Allowed = []string{"other@example.com"}
		t.Cleanup(func() { e.srv.Allowed = prev })
		rec := httptest.NewRecorder()
		h(rec, req)
		assert.Equal(t, http.StatusUnauthorized, rec.Code)
	})
}

func TestServer_Logout(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	sess := e.sessionValue(t, testEmail)

	t.Run("without csrf", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPost, "/auth/logout", http.NoBody)
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sess})
		resp := e.do(t, req)
		assert.Equal(t, http.StatusForbidden, resp.StatusCode)
		assert.Nil(t, findCookie(resp, sessionCookie))
	})

	t.Run("with csrf field", func(t *testing.T) {
		form := url.Values{csrfField: {e.srv.csrfToken(session{Nonce: "nonce"})}}
		req := httptest.NewRequest(http.MethodPost, "/auth/logout", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.AddCookie(&http.Cookie{Name: sessionCookie, Value: sess})
		resp := e.do(t, req)
		assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
		c := findCookie(resp, sessionCookie)
		require.NotNil(t, c)
		assert.Equal(t, -1, c.MaxAge)
		assert.Empty(t, c.Value)
	})
}

func TestServer_SecureCookies(t *testing.T) {
	tests := map[string]struct {
		url  string
		want bool
	}{
		"https": {url: "https://calsync.example.com", want: true},
		"http":  {url: "http://localhost:8080", want: false},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, tt.url)
			c, _ := e.login(t)
			assert.Equal(t, tt.want, c.Secure, "state cookie")

			resp := e.callback(t)
			sc := findCookie(resp, sessionCookie)
			require.NotNil(t, sc)
			assert.Equal(t, tt.want, sc.Secure, "session cookie")
		})
	}
}

func TestServer_FrameDeny(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")
	for _, path := range []string{"/auth/login", "/auth/callback", "/missing"} {
		t.Run(path, func(t *testing.T) {
			resp := e.do(t, httptest.NewRequest(http.MethodGet, path, http.NoBody))
			assert.Equal(t, "DENY", resp.Header.Get("X-Frame-Options"))
			assert.Equal(t, "frame-ancestors 'none'", resp.Header.Get("Content-Security-Policy"))
		})
	}
}

func TestServer_Run(t *testing.T) {
	e := newEnv(t, "https://calsync.example.com")

	start := func(t *testing.T) (addr string, cancel context.CancelFunc, done <-chan error) {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr = l.Addr().String()
		require.NoError(t, l.Close())

		ctx, cancel := context.WithCancel(t.Context())
		ch := make(chan error, 1)
		go func() { ch <- e.srv.Run(ctx, addr) }()
		require.Eventually(t, func() bool {
			resp, err := http.Get("http://" + addr + "/static/style.css")
			if err != nil {
				return false
			}
			_ = resp.Body.Close()
			return resp.StatusCode == http.StatusOK
		}, 5*time.Second, 10*time.Millisecond, "server answers")
		return addr, cancel, ch
	}
	wait := func(t *testing.T, done <-chan error) {
		t.Helper()
		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("Run did not return after cancel")
		}
	}

	t.Run("stops on cancel", func(t *testing.T) {
		_, cancel, done := start(t)
		cancel()
		wait(t, done)
	})

	t.Run("drains a running request without canceling it", func(t *testing.T) {
		require.NoError(t, e.store.UpsertUser(t.Context(), testEmail, "refresh-1"))
		e.cal.AddCalendar(calendar.CalendarListEntry{Id: "work-cal", Summary: "Work", AccessRole: "owner"})
		entered, release := make(chan struct{}), make(chan struct{})
		e.google.mu.Lock()
		e.google.entered, e.google.release = entered, release
		e.google.mu.Unlock()

		addr, cancel, done := start(t)
		cookie := &http.Cookie{Name: sessionCookie, Value: e.sessionValue(t, testEmail)}
		type result struct {
			status int
			body   string
		}
		got := make(chan result, 1)
		go func() {
			req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/mappings/new", http.NoBody)
			req.AddCookie(cookie)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				got <- result{body: err.Error()}
				return
			}
			defer resp.Body.Close()
			b, _ := io.ReadAll(resp.Body)
			got <- result{status: resp.StatusCode, body: string(b)}
		}()

		<-entered // the request waits for the token refresh
		cancel()
		time.Sleep(50 * time.Millisecond) // let shutdown start
		close(release)

		res := <-got
		assert.Equal(t, http.StatusOK, res.status)
		assert.Contains(t, res.body, `<option value="work-cal">Work</option>`, "request finished with its context alive")
		assert.NotContains(t, res.body, "Could not reach Google Calendar")
		wait(t, done)
	})

	t.Run("bad listen address", func(t *testing.T) {
		err := e.srv.Run(t.Context(), "bad-address")
		require.Error(t, err)
	})
}
