package plex

import (
	"cmp"
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/plexapi/v4"
	"github.com/cplieger/plexapi/v4/plextest"
)

// The HTTP transport (retry, redirects, status mapping) is
// github.com/cplieger/plexapi/v4 and is tested there; these tests
// pin only the exporter's adapter layer on top of it.

func TestNewClient_refused_setting_is_named_and_never_quoted(t *testing.T) {
	const secret = "sentinel"
	for _, tc := range []struct{ name, url, token, setting, says string }{
		{"no scheme", secret, "tok", "PLEX_URL", "in full"},
		{"other scheme", "ftp://plex:32400/" + secret, "tok", "PLEX_URL", "http://"},
		{"no host", "http://:32400/" + secret, "tok", "PLEX_URL", "host"},
		{"login in the address", "http://bob:" + secret + "@plex:32400", "tok", "PLEX_URL", "PLEX_TOKEN alone"},
		{"address copied from a browser", "http://plex:32400/?X-Plex-Token=" + secret, "tok", "PLEX_URL", "a ? or a #"},
		{"no token", "http://plex:32400", "", "PLEX_TOKEN", "empty"},
		{"token with a space", "http://plex:32400", secret + " x", "PLEX_TOKEN", "a space"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewClient(Options{ServerURL: tc.url, Token: masked.NewSecret(tc.token)})
			if err == nil {
				t.Fatal("NewClient succeeded, want an error")
			}
			msg := err.Error()
			if !strings.HasPrefix(msg, "invalid "+tc.setting+": ") || !strings.Contains(msg, tc.says) {
				t.Errorf("NewClient error = %q, want it to begin with %s and to say %q", msg, tc.setting, tc.says)
			}
			if strings.Contains(msg, secret) {
				t.Errorf("NewClient error = %q quotes the value", msg)
			}
		})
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
	fp := plextest.New(t)
	busy := plextest.Answer{Status: http.StatusServiceUnavailable}
	fp.Queue("GET /", busy, busy, plextest.Answer{Body: `{"MediaContainer":{"machineIdentifier":"m"}}`})
	c, err := NewClient(Options{ServerURL: fp.URL(), Token: masked.NewSecret(plextest.Token)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Identity(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := c.Retries(); got != 2 {
		t.Errorf("Retries() = %d, want 2 (plex_http_retries_total contract)", got)
	}
}

func TestNewClient_a_retried_request_waits_for_its_own_slot(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		t.Run(fmt.Sprintf("retry wait cancelled %t", cancelled), func(t *testing.T) {
			fp := plextest.New(t)
			fp.Queue("GET /", plextest.Answer{Status: http.StatusServiceUnavailable}, plextest.Answer{Body: `{"MediaContainer":{"machineIdentifier":"m"}}`})
			c, err := NewClient(Options{ServerURL: fp.URL(), Token: masked.NewSecret(plextest.Token)})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			asked, permits := make(chan struct{}, 4), make(chan struct{})
			wait := func(ctx context.Context) {
				asked <- struct{}{}
				select {
				case <-permits:
				case <-ctx.Done():
				}
			}
			done := make(chan error, 1)
			go func() {
				_, err := c.Identity(plexapi.Paced(ctx, wait))
				done <- err
			}()
			awaitSlot := func(try string, sent int) {
				t.Helper()
				select {
				case <-asked:
				case err := <-done:
					t.Fatalf("Identity() returned %v before the %s asked for its slot", err, try)
				case <-time.After(10 * time.Second):
					t.Fatalf("the %s never asked for its slot", try)
				}
				if n := len(fp.Requests()); n != sent {
					t.Fatalf("%d requests while the %s waits for its slot, want %d", n, try, sent)
				}
			}
			grant := func(try string) {
				t.Helper()
				select {
				case permits <- struct{}{}:
				case err := <-done:
					t.Fatalf("Identity() returned %v before the %s took its permit", err, try)
				case <-time.After(10 * time.Second):
					t.Fatalf("the %s never took its permit", try)
				}
			}
			awaitSlot("first try", 0)
			grant("first try")
			awaitSlot("retry", 1)
			sent := 2
			if cancelled {
				cancel()
				sent = 1
			} else {
				grant("retry")
			}
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("Identity() never returned")
			}
			if cancelled != (err != nil) {
				t.Errorf("Identity() error = %v, want one only when the retry's wait is cancelled", err)
			}
			if n, r := len(fp.Requests()), c.Retries(); n != sent || r != 1 {
				t.Errorf("requests = %d, Retries() = %d, want %d and 1: a scheduled retry counts", n, r, sent)
			}
		})
	}
}

func TestClient_Retries_nil_safe(t *testing.T) {
	c := &Client{}
	if got := c.Retries(); got != 0 {
		t.Errorf("Retries() on zero-value client = %d, want 0", got)
	}
}

func TestNewClient_list_row_cap_covers_the_walk_bound(t *testing.T) {
	const advertised = 500_000 // the documented library read limit
	fp := plextest.New(t)
	fp.Queue("GET /library/sections/1/all?*",
		plextest.Answer{Body: fmt.Sprintf(`{"MediaContainer":{"totalSize":%d,"Metadata":[{"ratingKey":"1"}]}}`, advertised)},
		plextest.Answer{Body: fmt.Sprintf(`{"MediaContainer":{"totalSize":%d,"Metadata":[]}}`, advertised)})
	c, err := NewClient(Options{ServerURL: fp.URL(), Token: masked.NewSecret(plextest.Token)})
	if err != nil {
		t.Fatal(err)
	}
	var end error
	for _, err := range c.WalkSectionItems(t.Context(), "1", 0, plexapi.Page{Size: 1}) {
		end = err
	}
	ire, ok := errors.AsType[*plexapi.IncompleteReadError](end)
	if !ok || ire.Stop != plexapi.StopBelowTotal {
		t.Errorf("walk end = %v, want StopBelowTotal from the second page, not the row cap", end)
	}
	var starts []string
	for _, line := range fp.Requests() {
		u, err := url.Parse(strings.TrimPrefix(line, "GET "))
		if err != nil {
			t.Fatalf("request line %q: %v", line, err)
		}
		starts = append(starts, cmp.Or(u.Query().Get("X-Plex-Container-Start"), "0"))
	}
	if !slices.Equal(starts, []string{"0", "1"}) {
		t.Errorf("page starts = %q, want [0 1]: the second page follows the first row", starts)
	}
}

// The address that a browser shows on Plex's own page is the one people copy.
func TestNewClient_TakesTheBrowsersAddress(t *testing.T) {
	c, err := NewClient(Options{ServerURL: "http://plex:32400/web/index.html#!/server/0123/details?key=1", Token: masked.NewSecret("test-token")})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	if got := c.BaseURL().String(); got != "http://plex:32400" {
		t.Errorf("the client asks %s, want http://plex:32400", got)
	}
}
