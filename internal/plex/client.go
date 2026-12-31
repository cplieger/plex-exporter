// Package plex adapts the shared github.com/cplieger/plexapi/v4 client for the
// exporter. The transport — header-borne token, refuse-all redirects,
// same-origin path guard, CA pinning, transparent retry with Retry-After
// honoring, bounded reads — is the library's; this package owns the
// exporter's construction shape (env-derived CA path, retry counter metric).
package plex

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/httpclient/v2"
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
	retries := new(atomic.Int64)
	apiOpts := []plexapi.Option{
		plexapi.WithMaxAttempts(defaultMaxAttempts),
		plexapi.WithBaseDelay(defaultRetryBaseDelay),
		plexapi.WithTimeout(defaultRequestTimeout),
		plexapi.WithMaxListRows(maxListRows),
		plexapi.WithProxy(opts.Proxy),
		plexapi.WithObserver(httpclient.Observer{Attempt: func(a httpclient.Attempt) {
			if a.Wait > 0 {
				retries.Add(1)
			}
		}}),
	}
	if opts.CACertPath != "" {
		pemBytes, err := httpclient.ReadCAFile("PLEX_CA_CERT_PATH", opts.CACertPath)
		if err != nil {
			return nil, err
		}
		apiOpts = append(apiOpts, plexapi.WithCACertPEM(pemBytes))
	}
	api, err := plexapi.New(opts.ServerURL, opts.Token, apiOpts...)
	if err != nil {
		return nil, settingError(err)
	}
	return &Client{Client: api, retries: retries}, nil
}

// Faults names every value NewClient would refuse, where NewClient stops at the
// first. An empty address or token is left out: whoever reads the settings says so.
func (o *Options) Faults() (faults []error) {
	quiet := plexapi.WithLogger(slog.New(slog.DiscardHandler))
	if o.CACertPath != "" {
		if _, err := httpclient.ReadCAFile("PLEX_CA_CERT_PATH", o.CACertPath); err != nil {
			faults = append(faults, err)
		}
	}
	// The library judges the address before the token, so each goes in beside one
	// that is right.
	if o.ServerURL != "" {
		if _, err := plexapi.New(o.ServerURL, masked.NewSecret("placeholder"), quiet); err != nil {
			faults = append(faults, settingError(err))
		}
	}
	if !o.Token.IsZero() {
		if _, err := plexapi.New("http://localhost", o.Token, quiet); err != nil {
			faults = append(faults, settingError(err))
		}
	}
	return faults
}

// errInvalidServerURL names the setting of an address plexapi.New refused.
var errInvalidServerURL = errors.New("invalid PLEX_URL")

// settingError names the setting behind a refusal of plexapi.New, and why.
// Neither value stands in it.
func settingError(err error) error {
	bad, ok := errors.AsType[*httpclient.BaseURLError](err)
	switch {
	case !ok:
		return fmt.Errorf("invalid PLEX_TOKEN: %w", err)
	case bad.Reason == httpclient.BaseURLUserInfo:
		// The library's sentence sends the login to a setting, and this app has none for it.
		return fmt.Errorf("%w: take the user name and password out of the address, since the exporter signs in with PLEX_TOKEN alone, and write any other @ in it as %%40", errInvalidServerURL)
	default:
		return fmt.Errorf("%w: %w", errInvalidServerURL, bad)
	}
}

// Retries returns the cumulative number of HTTP retries this client scheduled
// across all requests (the plex_http_retries_total metric).
func (c *Client) Retries() int64 {
	if c.retries == nil {
		return 0
	}
	return c.retries.Load()
}
