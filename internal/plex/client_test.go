package plex

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cplieger/go/masked"
	"github.com/cplieger/plexapi/v4"
)

// The HTTP transport (retry, redirects, status mapping) is
// github.com/cplieger/plexapi/v4 and is tested there; these tests
// pin only the exporter's adapter layer on top of it.

func newTestClient(serverURL string, token masked.Secret, hc *http.Client) (*Client, error) {
	api, err := plexapi.New(serverURL, token, plexapi.WithHTTPClient(hc))
	if err != nil {
		return nil, err
	}
	return &Client{Client: api}, nil
}

func TestNewClient_invalid_url_returns_error(t *testing.T) {
	for _, u := range []string{"ftp://plex:32400", "http://", "://bad"} {
		if _, err := NewClient(Options{ServerURL: u, Token: masked.NewSecret("tok")}); err == nil {
			t.Errorf("NewClient(%q) succeeded, want error", u)
		}
	}
}

func TestNewClient_empty_token_errors(t *testing.T) {
	if _, err := NewClient(Options{ServerURL: "https://plex:32400"}); err == nil {
		t.Error("NewClient with an empty Token succeeded, want error (the struct must not soften the old compile-time requirement into a silent zero value)")
	}
}

func TestNewClient_ca_cert_path_missing_file_errors(t *testing.T) {
	_, err := NewClient(Options{ServerURL: "https://plex:32400", Token: masked.NewSecret("tok"), CACertPath: filepath.Join(t.TempDir(), "nope.pem")})
	if err == nil {
		t.Fatal("missing CA file accepted")
	}
	if got := err.Error(); !strings.Contains(got, "PLEX_CA_CERT_PATH") {
		t.Errorf("error %q should name PLEX_CA_CERT_PATH", got)
	}
}

// TestNewClient_ca_read_error_never_quotes_the_path pins that a failed CA
// read names the setting and a reason but never the path: a miswired
// Compose entry can put the token where the path belongs. The too-large
// fixture is sized from the documented 1 MiB limit.
func TestNewClient_ca_read_error_never_quotes_the_path(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "plex-token-a1b2c3-bundle.pem")
	if err := os.WriteFile(big, make([]byte, 1<<20+1), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct{ path, want string }{
		"missing":   {filepath.Join(dir, "plex-token-a1b2c3.pem"), "PLEX_CA_CERT_PATH: cannot read the CA file: no such file or directory"},
		"directory": {dir, "PLEX_CA_CERT_PATH: the CA file is not a regular file"},
		"too large": {big, "PLEX_CA_CERT_PATH: the CA file is larger than 1 MiB"},
		"relative":  {"plex-token-a1b2c3.pem", "PLEX_CA_CERT_PATH: the CA file path is not a valid absolute path"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := NewClient(Options{ServerURL: "https://plex:32400", Token: masked.NewSecret("tok"), CACertPath: tc.path})
			if err == nil {
				t.Fatalf("CA path %s accepted", name)
			}
			if got := err.Error(); got != tc.want {
				t.Errorf("error = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNewClient_ca_cert_path_invalid_pem_errors(t *testing.T) {
	p := filepath.Join(t.TempDir(), "junk.pem")
	if err := os.WriteFile(p, []byte("not a pem"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := NewClient(Options{ServerURL: "https://plex:32400", Token: masked.NewSecret("tok"), CACertPath: p})
	if err == nil {
		t.Fatal("garbage PEM accepted")
	}
	if want := "PLEX_CA_CERT_PATH: the CA file holds no PEM certificate"; err.Error() != want {
		t.Errorf("error = %q, want %q", err.Error(), want)
	}
}

func TestNewClient_ca_cert_pins_tls(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"MediaContainer":{"machineIdentifier":"m","friendlyName":"pinned"}}`))
	}))
	defer ts.Close()
	p := filepath.Join(t.TempDir(), "ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ts.Certificate().Raw})
	if err := os.WriteFile(p, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := NewClient(Options{ServerURL: ts.URL, Token: masked.NewSecret("tok"), CACertPath: p})
	if err != nil {
		t.Fatal(err)
	}
	id, err := c.Identity(t.Context())
	if err != nil || id.FriendlyName != "pinned" {
		t.Errorf("Identity over pinned TLS = %+v, %v", id, err)
	}
}

func TestNewClient_sends_through_the_given_proxy(t *testing.T) {
	var host atomic.Value
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host.Store(r.URL.Host)
		_, _ = w.Write([]byte(`{"MediaContainer":{"machineIdentifier":"m","friendlyName":"proxied"}}`))
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	c, err := NewClient(Options{ServerURL: "http://plex.invalid:32400", Token: masked.NewSecret("tok"), Proxy: http.ProxyURL(proxyURL)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Identity(t.Context()); err != nil {
		t.Fatalf("Identity through the proxy: %v", err)
	}
	if got, _ := host.Load().(string); got != "plex.invalid:32400" {
		t.Errorf("proxy saw host %q, want plex.invalid:32400", got)
	}
}

func TestNewClient_counts_retries(t *testing.T) {
	var calls atomic.Int32
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()
	c, err := NewClient(Options{ServerURL: ts.URL, Token: masked.NewSecret("tok")})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Get(t.Context(), "/x", nil); err != nil {
		t.Fatal(err)
	}
	if got := c.Retries(); got != 2 {
		t.Errorf("Retries() = %d, want 2 (plex_http_retries_total contract)", got)
	}
}

func TestClient_Retries_nil_safe(t *testing.T) {
	c := &Client{}
	if got := c.Retries(); got != 0 {
		t.Errorf("Retries() on zero-value client = %d, want 0", got)
	}
}

func TestGet_populates_StatusError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer ts.Close()
	c, err := newTestClient(ts.URL, masked.NewSecret("tok"), ts.Client())
	if err != nil {
		t.Fatal(err)
	}
	got := c.Get(t.Context(), "/x", nil)
	var statusErr *plexapi.StatusError
	if !errors.As(got, &statusErr) || statusErr.Code != http.StatusUnauthorized {
		t.Errorf("err = %v, want *plexapi.StatusError 401", got)
	}
	if !plexapi.IsConfigError(got) {
		t.Error("401 should classify as a config error")
	}
}

func TestCountSectionItems(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("X-Plex-Container-Size") != "1" || q.Get("X-Plex-Container-Start") != "0" || q.Get("type") != "4" {
			t.Errorf("missing container paging params: %v", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`{"MediaContainer":{"totalSize":4360}}`))
	}))
	defer ts.Close()
	c, err := newTestClient(ts.URL, masked.NewSecret("tok"), ts.Client())
	if err != nil {
		t.Fatal(err)
	}
	got, err := c.CountSectionItems(t.Context(), plexapi.RatingKey("1"), 4)
	if err != nil || got != 4360 {
		t.Errorf("CountSectionItems = (%d, %v), want 4360", got, err)
	}
}

func TestCountSectionItems_propagates_error(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer ts.Close()
	c, err := newTestClient(ts.URL, masked.NewSecret("tok"), ts.Client())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CountSectionItems(t.Context(), plexapi.RatingKey("1"), 0); err == nil {
		t.Error("nil error on 502")
	}
}

func TestCountSectionItems_rejects_non_numeric_section(t *testing.T) {
	c, err := newTestClient("http://plex:32400", masked.NewSecret("tok"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.CountSectionItems(t.Context(), plexapi.RatingKey("1; DROP"), 4); err == nil {
		t.Error("non-numeric section id accepted")
	}
}

func TestGet_timeout_bounds_stalled_request(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		<-release
	}))
	defer ts.Close()
	defer close(release) // must unblock the handler before ts.Close, which waits on it
	c, err := newTestClient(ts.URL, masked.NewSecret("tok"), ts.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := c.Get(ctx, "/x", nil); err == nil {
		t.Fatal("stalled Get returned nil error")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("stalled Get took %v, deadline not honored", elapsed)
	}
}

// A section advertising more rows than plexapi's default cap but fewer than
// the walk's own bound is paged on rather than refused at the first answer.
func TestNewClient_list_row_cap_covers_the_walk_bound(t *testing.T) {
	const advertised = plexapi.DefaultMaxListRows + 1
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("X-Plex-Container-Start") != "0" {
			fmt.Fprintf(w, `{"MediaContainer":{"totalSize":%d,"Metadata":[]}}`, advertised)
			return
		}
		fmt.Fprintf(w, `{"MediaContainer":{"totalSize":%d,"Metadata":[{"ratingKey":"1"}]}}`, advertised)
	}))
	defer ts.Close()
	c, err := NewClient(Options{ServerURL: ts.URL, Token: masked.NewSecret("tok")})
	if err != nil {
		t.Fatal(err)
	}
	var end error
	for _, err := range c.WalkSectionItems(t.Context(), "1", 0, plexapi.Page{Size: 1}, nil) {
		end = err
	}
	ire, ok := errors.AsType[*plexapi.IncompleteReadError](end)
	if !ok || ire.Stop != plexapi.StopBelowTotal {
		t.Errorf("walk end = %v, want StopBelowTotal from the second page, not the row cap", end)
	}
}
