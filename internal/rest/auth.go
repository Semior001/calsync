package rest

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/calendar/v3"

	"github.com/Semior001/calsync/internal/redact"
)

const (
	sessionCookie = "calsync_session"
	stateCookie   = "calsync_state"
	csrfHeader    = "X-CSRF-Token"
	csrfField     = "csrf"

	sessionTTL = 30 * 24 * time.Hour
	stateTTL   = 10 * time.Minute

	// MAC prefixes keep a value signed for one use from passing as another.
	macSession = "session|"
	macState   = "state|"
	macCSRF    = "csrf|"
)

var errBadSignature = errors.New("bad signature")

// session is the payload of the session cookie.
type session struct {
	Email string    `json:"email"`
	Exp   time.Time `json:"exp"`
	Nonce string    `json:"nonce"`
}

// oauthState is the payload of the state cookie set by login.
type oauthState struct {
	State    string    `json:"state"`
	Verifier string    `json:"verifier"`
	Exp      time.Time `json:"exp"`
}

// login redirects to Google, keeping the state and PKCE verifier in a
// short-lived signed cookie.
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	st := oauthState{State: rand.Text(), Verifier: oauth2.GenerateVerifier(), Exp: time.Now().Add(stateTTL)}
	val, err := s.sign(macState, st)
	if err != nil {
		s.internalError(w, r, "sign state", err)
		return
	}
	http.SetCookie(w, s.cookie(stateCookie, val, "/auth/", stateTTL))

	cfg := *s.OAuth
	cfg.Scopes = []string{"openid", "email", calendar.CalendarScope}
	http.Redirect(w, r, cfg.AuthCodeURL(st.State, oauth2.AccessTypeOffline, oauth2.ApprovalForce,
		oauth2.S256ChallengeOption(st.Verifier)), http.StatusFound)
}

// callback completes the sign-in: it checks the state, exchanges the code,
// checks the account and the granted scopes, stores the refresh token and
// starts a session.
func (s *Server) callback(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	var st oauthState
	c, err := r.Cookie(stateCookie)
	if err == nil {
		err = s.verify(macState, c.Value, &st)
	}
	http.SetCookie(w, s.cookie(stateCookie, "", "/auth/", -1))
	q := r.URL.Query()
	if err != nil || time.Now().After(st.Exp) || !hmac.Equal([]byte(q.Get("state")), []byte(st.State)) {
		s.message(w, r, http.StatusBadRequest, "Sign-in expired", "The sign-in request is invalid or expired.")
		return
	}
	if q.Get("code") == "" {
		s.message(w, r, http.StatusBadRequest, "Sign-in cancelled", "Google did not complete the sign-in.")
		return
	}

	tok, err := s.OAuth.Exchange(ctx, q.Get("code"), oauth2.VerifierOption(st.Verifier))
	if err != nil {
		slog.WarnContext(ctx, "exchange oauth code", "error", err)
		s.message(w, r, http.StatusBadGateway, "Sign-in failed", "Google did not accept the sign-in.")
		return
	}

	email, err := s.userEmail(r, tok)
	if err != nil {
		slog.WarnContext(ctx, "get user email", "error", err)
		s.message(w, r, http.StatusBadGateway, "Sign-in failed", "Could not read the Google account.")
		return
	}
	if email == "" || !s.Allowed.Contains(email) {
		slog.InfoContext(ctx, "sign-in rejected", "email", email)
		s.message(w, r, http.StatusForbidden, "Access denied", "This Google account is not allowed to use calsync.")
		return
	}

	scope, _ := tok.Extra("scope").(string)
	if !slices.Contains(strings.Fields(scope), calendar.CalendarScope) {
		s.message(w, r, http.StatusForbidden, "Calendar access needed",
			"calsync needs access to your Google calendars. Sign in again and grant calendar access.")
		return
	}

	if tok.RefreshToken == "" {
		_, err = s.Store.User(ctx, email)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			s.message(w, r, http.StatusForbidden, "Sign in again",
				"Google did not grant offline access. Sign in again to continue.")
			return
		case err != nil:
			s.internalError(w, r, "load user", err)
			return
		}
	}
	if err = s.Store.UpsertUser(ctx, email, redact.Secret(tok.RefreshToken)); err != nil {
		s.internalError(w, r, "store user", err)
		return
	}

	val, err := s.sign(macSession, session{Email: email, Exp: time.Now().Add(sessionTTL), Nonce: rand.Text()})
	if err != nil {
		s.internalError(w, r, "sign session", err)
		return
	}
	http.SetCookie(w, s.cookie(sessionCookie, val, "/", sessionTTL))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// userEmail returns the lowercased email of the token's account, or empty
// when Google has not verified it.
func (s *Server) userEmail(r *http.Request, tok *oauth2.Token) (string, error) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, s.UserInfoURL, http.NoBody)
	if err != nil {
		return "", fmt.Errorf("make request: %w", err)
	}
	resp, err := s.OAuth.Client(r.Context(), tok).Do(req)
	if err != nil {
		return "", fmt.Errorf("do request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("userinfo status %d", resp.StatusCode)
	}

	var info struct {
		Email         string `json:"email"`
		EmailVerified bool   `json:"email_verified"`
	}
	if err = json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return "", fmt.Errorf("decode userinfo: %w", err)
	}
	if !info.EmailVerified {
		return "", nil
	}
	return strings.ToLower(info.Email), nil
}

// logout ends the session.
func (s *Server) logout(w http.ResponseWriter, r *http.Request, _ session) {
	http.SetCookie(w, s.cookie(sessionCookie, "", "/", -1))
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// requireUser runs next with the session of a signed-in, still allowed
// user, and requires a valid CSRF token on requests that change state.
func (s *Server) requireUser(next func(http.ResponseWriter, *http.Request, session)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		sess, ok := s.session(r)
		if !ok {
			// htmx does not swap a 401; reloading shows the login page and
			// stops a pending row from polling forever
			if r.Header.Get("HX-Request") == "true" {
				w.Header().Set("HX-Refresh", "true")
			}
			http.Error(w, "sign in required", http.StatusUnauthorized)
			return
		}

		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			token := r.Header.Get(csrfHeader)
			if token == "" {
				token = r.PostFormValue(csrfField)
			}
			if !hmac.Equal([]byte(token), []byte(s.csrfToken(sess))) {
				http.Error(w, "invalid csrf token", http.StatusForbidden)
				return
			}
		}
		next(w, r, sess)
	}
}

// session returns the request's session when its cookie is valid, not
// expired, and its email is still allowed.
func (s *Server) session(r *http.Request) (session, bool) {
	c, err := r.Cookie(sessionCookie)
	if err != nil {
		return session{}, false
	}
	var sess session
	if err = s.verify(macSession, c.Value, &sess); err != nil {
		return session{}, false
	}
	if time.Now().After(sess.Exp) || !s.Allowed.Contains(sess.Email) {
		return session{}, false
	}
	return sess, true
}

// csrfToken returns the CSRF token bound to the session.
func (s *Server) csrfToken(sess session) string {
	return base64.RawURLEncoding.EncodeToString(s.mac(macCSRF + sess.Nonce))
}

// cookie makes an HttpOnly, SameSite=Lax cookie, Secure when the public
// URL is https. A negative ttl deletes the cookie.
func (s *Server) cookie(name, value, path string, ttl time.Duration) *http.Cookie {
	maxAge := int(ttl.Seconds())
	if ttl < 0 {
		maxAge = -1
	}
	return &http.Cookie{ //nolint:gosec // Secure follows the public URL scheme so plain-http local runs keep working
		Name:     name,
		Value:    value,
		Path:     path,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   s.URL.Scheme == "https",
		SameSite: http.SameSiteLaxMode,
	}
}

// sign encodes v as base64url JSON followed by "." and the MAC of prefix
// and the encoded payload.
func (s *Server) sign(prefix string, v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", fmt.Errorf("marshal: %w", err)
	}
	payload := base64.RawURLEncoding.EncodeToString(b)
	return payload + "." + base64.RawURLEncoding.EncodeToString(s.mac(prefix+payload)), nil
}

// verify checks a value made by sign with the same prefix and decodes its
// payload into v.
func (s *Server) verify(prefix, value string, v any) error {
	payload, sig, ok := strings.Cut(value, ".")
	if !ok {
		return errBadSignature
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil || !hmac.Equal(got, s.mac(prefix+payload)) {
		return errBadSignature
	}
	b, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return fmt.Errorf("decode payload: %w", err)
	}
	if err = json.Unmarshal(b, v); err != nil {
		return fmt.Errorf("unmarshal payload: %w", err)
	}
	return nil
}

func (s *Server) mac(msg string) []byte {
	h := hmac.New(sha256.New, []byte(s.Secret))
	_, _ = h.Write([]byte(msg))
	return h.Sum(nil)
}
