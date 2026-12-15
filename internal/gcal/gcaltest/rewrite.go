package gcaltest

import (
	"fmt"
	"net/http"
	"net/url"
)

// Rewrite is an http.RoundTripper that sends requests for each host in the
// map to the test server at the mapped URL, e.g. "www.googleapis.com" to
// the fake's URL. Put a client with it into a ctx under oauth2.HTTPClient
// to reach test servers through code that calls Google by its real hosts.
type Rewrite map[string]string

// RoundTrip sends r to the test server mapped to its host.
func (rw Rewrite) RoundTrip(r *http.Request) (*http.Response, error) {
	raw, ok := rw[r.URL.Host]
	if !ok {
		return nil, fmt.Errorf("unexpected host %s", r.URL.Host)
	}
	target, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("parse target of %s: %w", r.URL.Host, err)
	}
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host, r.Host = target.Scheme, target.Host, target.Host
	return http.DefaultTransport.RoundTrip(r)
}
