// Package plex adapts the shared github.com/cplieger/plexapi/v4 client for the
// exporter. The transport — header-borne token, refuse-all redirects,
// same-origin path guard, CA pinning, transparent retry with Retry-After
// honoring, bounded reads — is the library's; this package owns the
// exporter's construction shape (env-derived CA path, retry counter metric).
package plex

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/cplieger/go/filesafe"
	"github.com/cplieger/go/masked"
	"github.com/cplieger/plexapi/v4"
)

const (
	defaultMaxAttempts    = 3
	defaultRetryBaseDelay = 100 * time.Millisecond
	// defaultRequestTimeout bounds a request only when the caller's context
	// has no deadline; the library never undercuts a caller deadline.
	defaultRequestTimeout = 30 * time.Second
	// maxListRows is the documented 500,000-item library read limit, which
	// plexapi enforces from the first answer's count.
	maxListRows = 500_000
)

// Client is the exporter's Plex client: the library client plus the
// cumulative retry counter surfaced as plex_http_retries_total.
type Client struct {
	*plexapi.Client
	retries *atomic.Int64
}

// Options configures NewClient.
type Options struct {
	// Proxy chooses the proxy for each request; nil dials Plex direct.
	Proxy func(*http.Request) (*url.URL, error)
	// ServerURL is the Plex server base URL. Required; plexapi.New
	// validates it at construction.
	ServerURL string
	// Token authenticates every request (X-Plex-Token).
	Token masked.Secret
	// CACertPath, when non-empty, pins the PEM file at that path as the
	// sole TLS trust anchor (verification stays ON) — the recommended
	// setup for a self-signed Plex. Empty uses the OS trust store (right
	// for *.plex.direct and plain http URLs).
	CACertPath string
}

// NewClient returns a Client configured by opts.
func NewClient(opts Options) (*Client, error) {
	if opts.Token.IsZero() {
		return nil, errors.New("plex: Options.Token must not be empty")
	}
	retries := new(atomic.Int64)
	apiOpts := []plexapi.Option{
		plexapi.WithMaxAttempts(defaultMaxAttempts),
		plexapi.WithBaseDelay(defaultRetryBaseDelay),
		plexapi.WithTimeout(defaultRequestTimeout),
		plexapi.WithMaxListRows(maxListRows),
		plexapi.WithProxy(opts.Proxy),
		plexapi.WithOnRetry(func(int, *http.Request, *http.Response, error) {
			retries.Add(1)
		}),
	}
	if opts.CACertPath != "" {
		// filesafe renders no path in its errors (its NameError keeps the path
		// for FailedName alone), and a miswired Compose entry can fill the path
		// with the token, so the setting is named and never its value.
		pemBytes, err := filesafe.ReadBounded(context.Background(), opts.CACertPath, maxCACertSize)
		if err != nil {
			return nil, fmt.Errorf("cannot read PLEX_CA_CERT_PATH: %w", err)
		}
		apiOpts = append(apiOpts, plexapi.WithCACertPEM(pemBytes))
	}
	api, err := plexapi.New(opts.ServerURL, opts.Token, apiOpts...)
	if err != nil {
		return nil, err
	}
	return &Client{Client: api, retries: retries}, nil
}

// maxCACertSize caps the PLEX_CA_CERT_PATH read at 1 MB; a CA bundle is a
// few KB.
const maxCACertSize = 1_000_000

// Retries returns the cumulative number of HTTP retry attempts across all
// requests on this client (the plex_http_retries_total metric).
func (c *Client) Retries() int64 {
	if c.retries == nil {
		return 0
	}
	return c.retries.Load()
}
