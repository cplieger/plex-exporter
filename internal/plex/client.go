// Package plex adapts the shared github.com/cplieger/plexapi/v4 client for the
// exporter. The library owns the requests: the token in a header, redirects,
// retries and bounded reads. This package owns the http.Client that carries
// them (proxy, CA file, time limits) and the retry counter metric.
package plex

import (
	"log/slog"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/outbound/httpclient"
	"github.com/cplieger/go/outbound/rest"
	"github.com/cplieger/plexapi/v4"
)

const (
	defaultMaxAttempts    = 3
	defaultRetryBaseDelay = 100 * time.Millisecond
	// requestTimeout bounds one try of a request and answerTimeout its wait
	// for Plex to begin the answer. The caller's context bounds the whole.
	requestTimeout = 2 * time.Minute
	answerTimeout  = 15 * time.Second
	// rateLimitWait is the longest wait before a request Plex answered with 429
	// is sent again.
	rateLimitWait = 5 * time.Second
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
	way := []httpclient.TransportOption{httpclient.WithProxy(opts.Proxy), httpclient.WithHeaderTimeout(answerTimeout)}
	transport := httpclient.Transport(way...)
	if opts.CACertPath != "" {
		pem, err := httpclient.ReadCAFile("PLEX_CA_CERT_PATH", opts.CACertPath)
		if err != nil {
			return nil, err
		}
		if transport, err = httpclient.CATransport(pem, way...); err != nil {
			return nil, err
		}
	}

	retries := new(atomic.Int64)
	api, err := plexapi.New(opts.ServerURL, opts.Token,
		&http.Client{Transport: transport, Timeout: requestTimeout},
		httpclient.WithMaxAttempts(defaultMaxAttempts),
		httpclient.WithBaseDelay(defaultRetryBaseDelay),
		httpclient.WithRateLimitRetry(rateLimitWait),
		// The caller logs a read that failed in the end.
		httpclient.WithExhaustedLevel(slog.LevelDebug),
		httpclient.WithObserver(httpclient.Observer{Attempt: func(a httpclient.Attempt) {
			if a.Wait > 0 {
				retries.Add(1)
			}
		}}))
	if err != nil {
		return nil, err
	}
	api.MaxListRows = maxListRows
	if api.Unencrypted() {
		slog.Warn(rest.InTheClear, "service", "plex")
	}
	return &Client{Client: api, retries: retries}, nil
}

// Retries returns the cumulative number of HTTP retries this client scheduled
// across all requests (the plex_http_retries_total metric).
func (c *Client) Retries() int64 {
	if c.retries == nil {
		return 0
	}
	return c.retries.Load()
}
