// Package rest serves the web UI: Google sign-in and the feed mappings.
package rest

import (
	"context"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/oauth2"

	"github.com/Semior001/calsync/internal/redact"
	"github.com/Semior001/calsync/internal/store"
)

// shutdownTimeout bounds how long Run waits for open requests on shutdown.
const shutdownTimeout = 10 * time.Second

// Server is the HTTP server of the web UI.
type Server struct {
	Store       *store.Store
	OAuth       *oauth2.Config
	UserInfoURL string        // OpenID Connect userinfo endpoint
	URL         *url.URL      // public URL of the web UI
	Allowed     []string      // emails allowed to sign in, matched ignoring case
	Secret      redact.Secret // signs cookies and CSRF tokens
}

// Run serves HTTP on listen until ctx is done, then drains open requests.
func (s *Server) Run(ctx context.Context, listen string) error {
	srv := &http.Server{
		Addr:              listen,
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

	select {
	case err := <-errCh:
		return fmt.Errorf("listen and serve: %w", err)
	case <-ctx.Done():
	}

	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil {
		return fmt.Errorf("shutdown: %w", err)
	}
	if err := <-errCh; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /auth/login", s.login)
	mux.HandleFunc("GET /auth/callback", s.callback)
	mux.HandleFunc("POST /auth/logout", s.requireUser(s.logout))
	return frameDeny(mux)
}

// frameDeny forbids rendering any page in a frame (clickjacking).
func frameDeny(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}

var messageTmpl = template.Must(template.New("message").Parse(`<!DOCTYPE html>
<html lang="en">
<head><meta charset="utf-8"><title>calsync</title></head>
<body>
<h1>{{.Title}}</h1>
<p>{{.Text}}</p>
<p><a href="/auth/login">Sign in again</a></p>
</body>
</html>
`))

// message renders a page telling the user why sign-in did not go through.
func message(w http.ResponseWriter, status int, title, text string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := messageTmpl.Execute(w, struct{ Title, Text string }{title, text}); err != nil {
		slog.Warn("render message page", "error", err)
	}
}
