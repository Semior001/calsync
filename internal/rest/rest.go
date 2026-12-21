// Package rest serves the web UI: Google sign-in and the feed mappings.
package rest

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"time"

	"golang.org/x/oauth2"

	"github.com/Semior001/calsync/internal/allowlist"
	"github.com/Semior001/calsync/internal/mirror"
	"github.com/Semior001/calsync/internal/redact"
	"github.com/Semior001/calsync/internal/store"
)

// shutdownTimeout bounds how long Run waits for open requests on shutdown.
const shutdownTimeout = 10 * time.Second

// Server is the HTTP server of the web UI.
type Server struct {
	Store       *store.Store
	OAuth       *oauth2.Config
	UserInfoURL string           // OpenID Connect userinfo endpoint
	URL         *url.URL         // public URL of the web UI
	Allowed     allowlist.Emails // emails allowed to sign in
	Secret      redact.Secret    // signs cookies and CSRF tokens

	Syncer  *mirror.Syncer // syncs mappings and makes the users' Calendar clients
	Version string         // shown in the page footer
}

// Run serves HTTP on listen until ctx is done, then drains open requests.
// Requests do not inherit the cancellation of ctx, so a running delete or
// create finishes during the drain.
func (s *Server) Run(ctx context.Context, listen string) error {
	srv := &http.Server{
		Addr:              listen,
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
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
	mux.HandleFunc("GET /{$}", s.index)
	mux.HandleFunc("GET /mappings/new", s.requireUser(s.newForm))
	mux.HandleFunc("POST /mappings", s.requireUser(s.createMapping))
	mux.HandleFunc("GET /mappings/{id}", s.requireUser(s.getMapping))
	mux.HandleFunc("GET /mappings/{id}/filters", s.requireUser(s.filters))
	mux.HandleFunc("GET /mappings/{id}/filters/export", s.requireUser(s.exportFilters))
	// the cap comes before requireUser, whose CSRF fallback parses the body
	mux.HandleFunc("POST /mappings/{id}/filters/import", limitBody(maxImportBytes, s.requireUser(s.importFilters)))
	mux.HandleFunc("POST /mappings/{id}/hides", s.requireUser(s.hides))
	mux.HandleFunc("GET /mappings/{id}/details", s.requireUser(s.detailsModal))
	mux.HandleFunc("POST /mappings/{id}/details", s.requireUser(s.saveDetails))
	mux.HandleFunc("GET /mappings/{id}/rules/new", s.requireUser(s.newRule))
	mux.HandleFunc("GET /mappings/{id}/rules/condition", s.requireUser(s.conditionRow))
	mux.HandleFunc("POST /mappings/{id}/rules/preview", s.requireUser(s.previewRule))
	mux.HandleFunc("POST /mappings/{id}/rules", s.requireUser(s.createRule))
	mux.HandleFunc("GET /mappings/{id}/rules/{rid}", s.requireUser(s.editRule))
	mux.HandleFunc("POST /mappings/{id}/rules/{rid}", s.requireUser(s.updateRule))
	mux.HandleFunc("DELETE /mappings/{id}/rules/{rid}", s.requireUser(s.deleteRule))
	mux.HandleFunc("POST /mappings/{id}/rules/{rid}/enabled", s.requireUser(s.ruleEnabled))
	mux.HandleFunc("POST /mappings/{id}/sync", s.requireUser(s.syncMapping))
	mux.HandleFunc("DELETE /mappings/{id}", s.requireUser(s.deleteMapping))

	static, _ := fs.Sub(webFS, "web") // cannot fail: "web" is a valid path
	mux.Handle("GET /static/", http.FileServerFS(static))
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

// limitBody caps the request body of next at n bytes.
func limitBody(n int64, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, n)
		next(w, r)
	}
}
