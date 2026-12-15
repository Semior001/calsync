// Package desktopauth runs the installed-app OAuth flow with a loopback redirect.
package desktopauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"
	"google.golang.org/api/calendar/v3"

	"github.com/Semior001/calsync/internal/redact"
)

const (
	exchangeTimeout = time.Minute     // bounds the code exchange with Google
	shutdownTimeout = 5 * time.Second // bounds writing the callback page on return
)

// Login prints the consent URL to out, waits for Google to redirect the
// browser to a loopback listener and exchanges the code for a refresh
// token. The OAuth client must be of type "Desktop app": only it accepts
// a loopback redirect URI on any port. cfg is not modified.
func Login(ctx context.Context, cfg *oauth2.Config, out io.Writer) (redact.Secret, error) {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("listen on loopback: %w", err)
	}

	oc := *cfg
	oc.RedirectURL = fmt.Sprintf("http://%s/callback", ln.Addr())
	state, verifier := rand.Text(), oauth2.GenerateVerifier()

	type result struct {
		code string
		err  error
	}
	results := make(chan result, 1)

	page := func(w http.ResponseWriter, status int, title, text string) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(status)
		_, _ = fmt.Fprintf(w, "<!DOCTYPE html><title>calsync: %[1]s</title><h1>%[1]s</h1><p>%[2]s</p>", title, text)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /callback", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		// a request without our state is not the redirect we wait for, even
		// with error=, so it does not end the wait
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
			page(w, http.StatusBadRequest, "Invalid request", "This sign-in request is unknown.")
			return
		}

		res := result{code: q.Get("code")}
		switch {
		case q.Get("error") != "":
			res.err = fmt.Errorf("authorization denied: %s", q.Get("error"))
			page(w, http.StatusOK, "Sign-in failed", "Google did not complete the sign-in. Return to the terminal.")
		case res.code == "":
			res.err = errors.New("authorization response has no code")
			page(w, http.StatusOK, "Sign-in failed", "Google did not complete the sign-in. Return to the terminal.")
		default:
			// the code is not exchanged yet, so this page cannot report success
			page(w, http.StatusOK, "Sign-in received", "You can close this page and return to the terminal to see the result.")
		}

		select {
		case results <- res:
		default: // a result is already taken
		}
	})

	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() {
		// Shutdown waits for the callback page to be written
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()

	authURL := oc.AuthCodeURL(state, oauth2.AccessTypeOffline, oauth2.ApprovalForce, oauth2.S256ChallengeOption(verifier))
	if _, err = fmt.Fprintf(out, "Open this URL in a browser to sign in:\n%s\n", authURL); err != nil {
		return "", fmt.Errorf("write consent url: %w", err)
	}

	var res result
	select {
	case <-ctx.Done():
		return "", fmt.Errorf("wait for authorization: %w", ctx.Err())
	case res = <-results:
	}
	if res.err != nil {
		return "", res.err
	}
	return exchange(ctx, &oc, res.code, verifier)
}

// exchange trades the authorization code for a refresh token and checks
// that the calendar scope was granted.
func exchange(ctx context.Context, oc *oauth2.Config, code, verifier string) (redact.Secret, error) {
	// the wait for the code may last as long as the user takes, the exchange may not
	ctx, cancel := context.WithTimeout(ctx, exchangeTimeout)
	defer cancel()
	tok, err := oc.Exchange(ctx, code, oauth2.VerifierOption(verifier))
	if err != nil {
		return "", fmt.Errorf("exchange code: %w", err)
	}
	scope, _ := tok.Extra("scope").(string)
	if !slices.Contains(strings.Fields(scope), calendar.CalendarScope) {
		return "", errors.New("calendar access not granted, sign in again and allow access to the calendars")
	}
	if tok.RefreshToken == "" {
		return "", errors.New("google returned no refresh token")
	}
	return redact.Secret(tok.RefreshToken), nil
}
