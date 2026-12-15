// Package ics fetches and parses iCalendar feeds.
package ics

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/Semior001/calsync/internal/redact"
)

// ErrTooLarge is returned when a feed body exceeds Fetcher.MaxSize.
var ErrTooLarge = errors.New("feed too large")

var errBadRedirect = errors.New("redirect to an invalid location")

// Fetcher downloads ICS feeds.
type Fetcher struct {
	Client  *http.Client
	MaxSize int64 // maximum body size in bytes
}

// Feed is the result of a fetch.
type Feed struct {
	Body         []byte
	ETag         string
	LastModified string
	NotModified  bool // the server answered 304, Body is empty
}

// Fetch downloads the feed at u, sending etag and lastModified as
// conditional headers when set. The URL may carry a token, so it never
// appears in the returned error.
func (f *Fetcher) Fetch(ctx context.Context, u redact.Secret, etag, lastModified string) (Feed, error) {
	// url.Error embeds the URL, keep only its cause
	stripURL := func(err error) error {
		ue, ok := errors.AsType[*url.Error](err)
		if !ok {
			return err
		}
		// net/http quotes a Location header it cannot parse, and a redirect
		// target may carry a token too
		if strings.Contains(ue.Err.Error(), "Location header") {
			return errBadRedirect
		}
		return ue.Err
	}

	parsed, err := url.Parse(string(u))
	if err != nil {
		return Feed{}, fmt.Errorf("parse url: %w", stripURL(err))
	}

	switch strings.ToLower(parsed.Scheme) {
	case "webcal":
		parsed.Scheme = "https"
	case "http", "https":
	default:
		return Feed{}, fmt.Errorf("unsupported url scheme %q", parsed.Scheme)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsed.String(), http.NoBody)
	if err != nil {
		return Feed{}, fmt.Errorf("build request: %w", stripURL(err))
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	if lastModified != "" {
		req.Header.Set("If-Modified-Since", lastModified)
	}

	resp, err := f.Client.Do(req)
	if err != nil {
		return Feed{}, fmt.Errorf("get feed: %w", stripURL(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotModified {
		return Feed{NotModified: true}, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return Feed{}, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, f.MaxSize+1))
	if err != nil {
		return Feed{}, fmt.Errorf("read body: %w", stripURL(err))
	}
	if int64(len(body)) > f.MaxSize {
		return Feed{}, fmt.Errorf("check size: %w: over %d bytes", ErrTooLarge, f.MaxSize)
	}

	return Feed{
		Body:         body,
		ETag:         resp.Header.Get("ETag"),
		LastModified: resp.Header.Get("Last-Modified"),
	}, nil
}
