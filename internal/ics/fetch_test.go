package ics

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Semior001/calsync/internal/redact"
)

func TestFetcher_Fetch(t *testing.T) {
	const body = "BEGIN:VCALENDAR\r\nEND:VCALENDAR\r\n"

	t.Run("200 returns body and validators", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Empty(t, r.Header.Get("If-None-Match"))
			assert.Empty(t, r.Header.Get("If-Modified-Since"))
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Last-Modified", "Mon, 14 Dec 2026 10:00:00 GMT")
			_, _ = w.Write([]byte(body))
		}))
		defer ts.Close()

		f := &Fetcher{Client: ts.Client(), MaxSize: 1024}
		feed, err := f.Fetch(t.Context(), redact.Secret(ts.URL+"/cal.ics"), "", "")
		require.NoError(t, err)
		assert.Equal(t, Feed{
			Body:         []byte(body),
			ETag:         `"v1"`,
			LastModified: "Mon, 14 Dec 2026 10:00:00 GMT",
		}, feed)
	})

	t.Run("conditional headers sent, 304 not modified", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, `"v1"`, r.Header.Get("If-None-Match"))
			assert.Equal(t, "Mon, 14 Dec 2026 10:00:00 GMT", r.Header.Get("If-Modified-Since"))
			w.WriteHeader(http.StatusNotModified)
		}))
		defer ts.Close()

		f := &Fetcher{Client: ts.Client(), MaxSize: 1024}
		feed, err := f.Fetch(t.Context(), redact.Secret(ts.URL), `"v1"`, "Mon, 14 Dec 2026 10:00:00 GMT")
		require.NoError(t, err)
		assert.Equal(t, Feed{NotModified: true}, feed)
	})

	t.Run("webcal rewritten to https", func(t *testing.T) {
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "/cal.ics", r.URL.Path)
			_, _ = w.Write([]byte(body))
		}))
		defer ts.Close()

		f := &Fetcher{Client: ts.Client(), MaxSize: 1024}
		u := "webcal://" + strings.TrimPrefix(ts.URL, "https://") + "/cal.ics"
		feed, err := f.Fetch(t.Context(), redact.Secret(u), "", "")
		require.NoError(t, err)
		assert.Equal(t, []byte(body), feed.Body)
	})

	t.Run("body at the cap is accepted", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(strings.Repeat("a", 16)))
		}))
		defer ts.Close()

		f := &Fetcher{Client: ts.Client(), MaxSize: 16}
		feed, err := f.Fetch(t.Context(), redact.Secret(ts.URL), "", "")
		require.NoError(t, err)
		assert.Len(t, feed.Body, 16)
	})

	t.Run("body over the cap is an error", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(strings.Repeat("a", 17)))
		}))
		defer ts.Close()

		f := &Fetcher{Client: ts.Client(), MaxSize: 16}
		_, err := f.Fetch(t.Context(), redact.Secret(ts.URL), "", "")
		require.ErrorIs(t, err, ErrTooLarge)
	})

	t.Run("non-2xx status is an error without url", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
		}))
		defer ts.Close()

		f := &Fetcher{Client: ts.Client(), MaxSize: 1024}
		_, err := f.Fetch(t.Context(), redact.Secret(ts.URL+"/cal.ics?token=s3cr3t"), "", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "500")
		assert.NotContains(t, err.Error(), "s3cr3t")
		assert.NotContains(t, err.Error(), ts.URL)
	})

	t.Run("connection error contains no url or token", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := ln.Addr().String()
		require.NoError(t, ln.Close())

		f := &Fetcher{Client: http.DefaultClient, MaxSize: 1024}
		_, err = f.Fetch(t.Context(), redact.Secret("http://"+addr+"/private/s3cr3t/cal.ics?token=t0k3n"), "", "")
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "s3cr3t")
		assert.NotContains(t, err.Error(), "t0k3n")
		assert.NotContains(t, err.Error(), "/private")
	})

	t.Run("canceled context is reported", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
		defer ts.Close()

		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		f := &Fetcher{Client: ts.Client(), MaxSize: 1024}
		_, err := f.Fetch(ctx, redact.Secret(ts.URL+"/?token=t0k3n"), "", "")
		require.ErrorIs(t, err, context.Canceled)
		assert.NotContains(t, err.Error(), "t0k3n")
	})

	t.Run("bad redirect location contains no token", func(t *testing.T) {
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", "http://[::1/redirect/t0k3n")
			w.WriteHeader(http.StatusFound)
		}))
		defer ts.Close()

		f := &Fetcher{Client: ts.Client(), MaxSize: 1024}
		_, err := f.Fetch(t.Context(), redact.Secret(ts.URL+"/cal.ics"), "", "")
		require.ErrorIs(t, err, errBadRedirect)
		assert.NotContains(t, err.Error(), "t0k3n")
	})

	t.Run("invalid url errors contain no token", func(t *testing.T) {
		f := &Fetcher{Client: http.DefaultClient, MaxSize: 1024}
		for _, u := range []string{"ftp://host/t0k3n.ics", "http://host/\x7ft0k3n", "http://[::1/t0k3n"} {
			_, err := f.Fetch(t.Context(), redact.Secret(u), "", "")
			require.Error(t, err, u)
			assert.NotContains(t, err.Error(), "t0k3n", u)
		}
	})
}
