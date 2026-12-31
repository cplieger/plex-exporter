package main

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/plex-exporter/internal/plex"
	"github.com/cplieger/plexapi/v4"
	"github.com/cplieger/plexapi/v4/plextest"
)

// runMainEnv makes the test binary run the exporter's run() instead of the
// tests, so each start below gets a fresh process with no registry left
// from another start.
const runMainEnv = "PLEX_EXPORTER_TEST_RUN_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(runMainEnv) == "1" {
		os.Exit(run())
	}
	os.Exit(m.Run())
}

func TestOperatorFixable(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"bad token 401", &plexapi.StatusError{Code: 401, Path: "/media/providers"}, true},
		{"forbidden 403", &plexapi.StatusError{Code: 403, Path: "/"}, true},
		{"other 4xx", &plexapi.StatusError{Code: 400, Path: "/"}, true},
		{"503 is transient", &plexapi.StatusError{Code: 503, Path: "/"}, false},
		{"500 is transient", &plexapi.StatusError{Code: 500, Path: "/"}, false},
		{"429 rate limited is transient", &plexapi.StatusError{Code: 429, Path: "/"}, false},
		{"408 request timeout is transient", &plexapi.StatusError{Code: 408, Path: "/"}, false},
		{"a 404 no Plex server wrote", fmt.Errorf("fetching providers: %w", &plexapi.StatusError{Code: 404, Path: "/media/providers"}), true},
		{"a route this server does not serve needs an operator", fmt.Errorf("fetching providers: %w", plexapi.ErrRouteNotServed), true},
		{"an answer no Plex server sent", fmt.Errorf("fetching providers: %w", &plexapi.UnknownAnswerError{Method: "GET", Path: "/media/providers", Code: 200}), true},
		{"an HTML page in place of Plex's JSON", fmt.Errorf("fetching providers: %w", answerErr(t, "<html><body>502 Bad Gateway</body></html>")), true},
		{"a JSON answer whose envelope is the wrong type", fmt.Errorf("fetching providers: %w", answerErr(t, `{"MediaContainer":[]}`)), true},
		{"a 200 carrying no envelope at all", fmt.Errorf("fetching providers: %w", answerErr(t, `{}`)), true},
		{"a 200 carrying data after its JSON value", fmt.Errorf("fetching providers: %w", answerErr(t, `{"MediaContainer":{}}{"x":1}`)), true},
		{"an answer over the read cap", fmt.Errorf("fetching providers: %w", &plexapi.ResponseTooLargeError{Method: "GET", Path: "/media/providers", Limit: 1 << 20}), true},
		{"unknown CA", fmt.Errorf("plex GET /: %w", &url.Error{Op: "Get", URL: "https://plex:32400/", Err: x509.UnknownAuthorityError{}}), true},
		{"cert verification error", fmt.Errorf("plex GET /: %w", &url.Error{Op: "Get", URL: "https://plex:32400/", Err: &tls.CertificateVerificationError{Err: errors.New("x509: certificate has expired or is not yet valid")}}), true},
		{"a peer that does not speak TLS", fmt.Errorf("plex GET /: %w", &url.Error{Op: "Get", URL: "https://plex:32400/", Err: tls.RecordHeaderError{Msg: "first record does not look like a TLS handshake"}}), true},
		{"a fatal TLS alert", fmt.Errorf("plex GET /: %w", &url.Error{Op: "Get", URL: "https://plex:32400/", Err: &net.OpError{Op: "remote error", Err: errors.New("tls: certificate required")}}), true},
		{"plain HTTP answer to https", fmt.Errorf("plex GET /: %w", &url.Error{Op: "Get", URL: "https://plex:32400/", Err: http.ErrSchemeMismatch}), true},
		{"connection refused is transient", fmt.Errorf("plex GET /: %w", &url.Error{Op: "Get", URL: "http://127.0.0.1:1/", Err: &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}}), false},
		{"dns failure is transient", fmt.Errorf("plex GET /: %w", &url.Error{Op: "Get", URL: "https://plex:32400/", Err: &net.DNSError{Err: "no such host", Name: "plex", IsNotFound: true}}), false},
		{"wrapped 401", fmt.Errorf("fetching providers: %w", &plexapi.StatusError{Code: 401, Path: "/media/providers"}), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := operatorFixable(tt.err); got != tt.want {
				t.Errorf("operatorFixable(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

// answerErr returns the error the exporter's own client gives for a 200
// answer carrying body, so each row pins what plexapi returns for a real
// read rather than what encoding/json returns for the same bytes.
func answerErr(t *testing.T, body string) error {
	t.Helper()
	fp := plextest.New(t)
	fp.Answer(providersRoute, plextest.Answer{Body: body, Header: http.Header{"Content-Type": {"application/json"}}, Unmarked: true})
	c, err := plex.NewClient(plex.Options{ServerURL: fp.URL(), Token: masked.NewSecret(plextest.Token)})
	if err != nil {
		t.Fatalf("Setup: NewClient: %v", err)
	}
	_, err = c.Providers(t.Context())
	if err == nil {
		t.Fatalf("Setup: %q was read as a Plex answer", body)
	}
	return err
}

const providersRoute = "GET /media/providers?*"

var (
	emptyProviders = plextest.Answer{Body: `{"MediaContainer":{"friendlyName":"Plex","machineIdentifier":"id1","version":"1.0","MediaProvider":[]}}`}
	notServed      = plextest.Answer{Status: http.StatusNotFound, Body: "<html><head><title>Not Found</title></head><body><h1>404 Not Found</h1></body></html>"}
)

func newStartPlex(t *testing.T) *plextest.Server {
	t.Helper()
	fp := plextest.New(t)
	fp.SetIdentity(&plexapi.ServerIdentity{FriendlyName: "Plex", MachineIdentifier: "id1", Version: "1.0", Platform: "Linux", PlatformVersion: "6.1"})
	fp.Answer(providersRoute, emptyProviders)
	for _, key := range []string{"GET /statistics/resources?*", "GET /statistics/bandwidth?*", "GET /activities", "GET /updater/status", "GET /:/prefs"} {
		fp.Answer(key, notServed)
	}
	return fp
}

func refusingPlex(t *testing.T, refusal plextest.Answer) (url string, up func()) {
	t.Helper()
	fp := newStartPlex(t)
	fp.Answer(providersRoute, refusal)
	return fp.URL(), func() { fp.Answer(providersRoute, emptyProviders) }
}

// exporterProc is one exporter process started by startExporter.
type exporterProc struct {
	cmd    *exec.Cmd
	exited chan struct{}
	addr   string
	stderr strings.Builder
}

// freeAddr returns a loopback address with a port nothing listens on.
func freeAddr(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Setup: listen: %v", err)
	}
	addr := l.Addr().String()
	if err := l.Close(); err != nil {
		t.Fatalf("Setup: close: %v", err)
	}
	return addr
}

// startExporter runs the exporter with env as its only PLEX_*, LISTEN_ADDR
// and proxy settings, and stops it when the test ends.
func startExporter(t *testing.T, env map[string]string) *exporterProc {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "PLEX_") && !strings.HasPrefix(kv, "LISTEN_ADDR=") && !isProxySetting(kv) {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	// atexit_sleep_ms=0: under -race the child would otherwise sleep a second
	// at exit.
	cmd.Env = append(cmd.Env, runMainEnv+"=1", "GORACE=atexit_sleep_ms=0")
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	p := &exporterProc{cmd: cmd, exited: make(chan struct{}), addr: env["LISTEN_ADDR"]}
	cmd.Stderr = &p.stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("Setup: start exporter: %v", err)
	}
	go func() {
		_ = cmd.Wait()
		close(p.exited)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-p.exited
	})
	return p
}

// isProxySetting reports whether kv sets one of the proxy variables
// envx.Proxy reads, in either case.
func isProxySetting(kv string) bool {
	key, _, _ := strings.Cut(kv, "=")
	switch strings.ToUpper(key) {
	case "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY":
		return true
	}
	return false
}

// exitCode waits up to 20s for the process to exit and returns its code.
func (p *exporterProc) exitCode(t *testing.T) int {
	t.Helper()
	select {
	case <-p.exited:
		return p.cmd.ProcessState.ExitCode()
	case <-time.After(20 * time.Second):
		t.Fatalf("exporter still running after 20s; stderr:\n%s", p.dump())
		return -1
	}
}

// dump kills the process and returns its stderr. exec copies stderr on its
// own goroutine until the process exits, so reading it earlier races.
func (p *exporterProc) dump() string {
	_ = p.cmd.Process.Kill()
	<-p.exited
	return p.stderr.String()
}

// stop sends SIGTERM and returns the exit code.
func (p *exporterProc) stop(t *testing.T) int {
	t.Helper()
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM: %v", err)
	}
	return p.exitCode(t)
}

// get returns the status and body of GET path, or ok false when the
// exporter does not answer.
func (p *exporterProc) get(path string) (status int, body string, ok bool) {
	c := &http.Client{Timeout: 2 * time.Second}
	resp, err := c.Get("http://" + p.addr + path)
	if err != nil {
		return 0, "", false
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return 0, "", false
	}
	return resp.StatusCode, string(b), true
}

// waitMetrics polls /metrics until cond holds on its body, failing the
// test if the exporter exits or 20s pass first.
func (p *exporterProc) waitMetrics(t *testing.T, what string, cond func(string) bool) string {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	last := ""
	for time.Now().Before(deadline) {
		select {
		case <-p.exited:
			t.Fatalf("exporter exited with code %d while waiting for %s; stderr:\n%s",
				p.cmd.ProcessState.ExitCode(), what, p.stderr.String())
		default:
		}
		if status, body, ok := p.get("/metrics"); ok && status == http.StatusOK {
			last = body
			if cond(body) {
				return body
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s; last /metrics:\n%s\nstderr:\n%s", what, last, p.dump())
	return ""
}

// sampleValue returns the value of the series line that starts with
// series followed by a space.
func sampleValue(body, series string) (float64, bool) {
	re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(series) + ` (\S+)$`)
	m := re.FindStringSubmatch(body)
	if m == nil {
		return 0, false
	}
	v, err := strconv.ParseFloat(m[1], 64)
	return v, err == nil
}

// plexDown reports a page that names the failed Plex refresh as its cause.
func plexDown(body string) bool {
	reach, okReach := sampleValue(body, "plex_http_reachable")
	errs, okErrs := sampleValue(body, `plex_exporter_errors_total{type="refresh"}`)
	return okReach && reach == 0 && okErrs && errs >= 1
}

func plexUp(body string) bool {
	v, ok := sampleValue(body, "plex_http_reachable")
	return ok && v == 1
}

func TestRun_starts_degraded_on_plex_refusal(t *testing.T) {
	cases := []struct {
		plex   func(t *testing.T) (url string, up func())
		name   string
		logged string // what the line of the failed start says
	}{
		{name: "nothing listens", logged: `Nothing answers at the server's address and port." cause=refused`, plex: func(t *testing.T) (string, func()) {
			return "http://" + freeAddr(t), nil
		}},
		{name: "rejected token", logged: `401 Unauthorized"`, plex: func(t *testing.T) (string, func()) {
			return refusingPlex(t, plextest.Answer{Status: http.StatusUnauthorized})
		}},
		{name: "not found", logged: `404 Not Found`, plex: func(t *testing.T) (string, func()) {
			return refusingPlex(t, plextest.Answer{Status: http.StatusNotFound, Unmarked: true})
		}},
		{name: "untrusted certificate", logged: ` cause=tls`, plex: func(t *testing.T) (string, func()) {
			ts := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				t.Error("the exporter sent a request to a server whose certificate it does not trust")
			}))
			t.Cleanup(ts.Close)
			return ts.URL, nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plexURL, up := tc.plex(t)
			p := startExporter(t, map[string]string{
				"PLEX_URL": plexURL, "PLEX_TOKEN": plextest.Token, "LISTEN_ADDR": freeAddr(t),
			})
			p.waitMetrics(t, "plex_http_reachable 0 with a refresh error", plexDown)
			if status, _, ok := p.get(healthzPath); !ok || status != http.StatusOK {
				t.Errorf("%s = %d (answered %t), want 200 while serving", healthzPath, status, ok)
			}
			if status, _, ok := p.get("/readyz"); !ok || status != http.StatusOK {
				t.Errorf("/readyz = %d (answered %t), want 200 while Plex refuses", status, ok)
			}
			if up != nil {
				up()
				p.waitMetrics(t, "plex_http_reachable 1 after Plex answers", plexUp)
			}
			if code := p.stop(t); code != 0 {
				t.Errorf("exit code after SIGTERM = %d, want 0", code)
			}
			if out := p.stderr.String(); !strings.Contains(out, tc.logged) {
				t.Errorf("the log does not say %s:\n%s", tc.logged, out)
			}
		})
	}
}

// PLEX_URL's host is under .invalid, which never resolves (RFC 6761), so a
// request reaches the fake Plex only through the proxy.
func TestRun_sends_plex_requests_through_the_environment_proxy(t *testing.T) {
	fp := newStartPlex(t)
	var proxied atomic.Bool
	proxy := httptest.NewServer(&httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			if pr.In.URL.Host == "plex.invalid:32400" {
				proxied.Store(true)
			}
		},
		Transport: fp.Transport(),
	})
	t.Cleanup(proxy.Close)
	p := startExporter(t, map[string]string{
		"PLEX_URL": "http://plex.invalid:32400", "PLEX_TOKEN": plextest.Token, "LISTEN_ADDR": freeAddr(t),
		"HTTP_PROXY": proxy.URL,
	})
	p.waitMetrics(t, "plex_http_reachable 1 through the proxy", plexUp)
	if !proxied.Load() {
		t.Error("the proxy saw no request for PLEX_URL's host")
	}
	if code := p.stop(t); code != 0 {
		t.Errorf("exit code after SIGTERM = %d, want 0", code)
	}
}

func TestRun_exits_on_settings_the_user_must_fix(t *testing.T) {
	t.Run("unset PLEX_URL", func(t *testing.T) {
		p := startExporter(t, map[string]string{"PLEX_TOKEN": "test-token", "LISTEN_ADDR": freeAddr(t)})
		if code := p.exitCode(t); code == 0 {
			t.Errorf("exit code = 0, want non-zero")
		}
	})
	t.Run("malformed HTTPS_PROXY", func(t *testing.T) {
		const value = "proxy-secret-host:3128"
		p := startExporter(t, map[string]string{
			"PLEX_URL": "http://plex.invalid:32400", "PLEX_TOKEN": "test-token", "LISTEN_ADDR": freeAddr(t),
			"HTTPS_PROXY": value,
		})
		if code := p.exitCode(t); code == 0 {
			t.Errorf("exit code = 0, want non-zero")
		}
		logs := p.stderr.String()
		if !strings.Contains(logs, "HTTPS_PROXY") {
			t.Errorf("log does not name HTTPS_PROXY:\n%s", logs)
		}
		if strings.Contains(logs, "proxy-secret-host") {
			t.Errorf("log shows the proxy value:\n%s", logs)
		}
	})
	t.Run("unreadable PLEX_CA_CERT_PATH", func(t *testing.T) {
		p := startExporter(t, map[string]string{
			"PLEX_URL": "https://plex.invalid:32400/?X-Plex-Token=url-token-9f2e", "PLEX_TOKEN": "test-token", "LISTEN_ADDR": freeAddr(t),
			"PLEX_CA_CERT_PATH": "/run/secrets/plex-token-a1b2c3.pem",
		})
		if code := p.exitCode(t); code == 0 {
			t.Errorf("exit code = 0, want non-zero")
		}
		logs := p.stderr.String()
		if !strings.Contains(logs, "PLEX_CA_CERT_PATH: cannot read the CA file: no such file or directory") {
			t.Errorf("log does not name PLEX_CA_CERT_PATH and the reason:\n%s", logs)
		}
		for _, secret := range []string{"plex-token-a1b2c3", "url-token-9f2e"} {
			if strings.Contains(logs, secret) {
				t.Errorf("log shows %q from a setting's value:\n%s", secret, logs)
			}
		}
	})
	t.Run("several at once", func(t *testing.T) {
		for name, tc := range map[string]struct {
			env  map[string]string
			want []string
		}{
			"nothing set and a wrong proxy": {
				env:  map[string]string{"HTTPS_PROXY": "proxy-secret-host:3128", "PLEX_CA_CERT_PATH": "/none.pem"},
				want: []string{"PLEX_URL", "PLEX_TOKEN", "HTTPS_PROXY", "PLEX_CA_CERT_PATH"},
			},
			"values of the wrong form": {
				env:  map[string]string{"PLEX_URL": "plex-secret-host", "PLEX_TOKEN": "made up token", "PLEX_CA_CERT_PATH": "/none.pem"},
				want: []string{"invalid PLEX_URL", "invalid PLEX_TOKEN", "PLEX_CA_CERT_PATH"},
			},
		} {
			t.Run(name, func(t *testing.T) {
				tc.env["LISTEN_ADDR"] = freeAddr(t)
				p := startExporter(t, tc.env)
				if code := p.exitCode(t); code == 0 {
					t.Errorf("exit code = 0, want non-zero")
				}
				logs := p.stderr.String()
				for _, want := range tc.want {
					if !strings.Contains(logs, want) {
						t.Errorf("log does not name %s:\n%s", want, logs)
					}
				}
				if got := strings.Count(logs, "level=ERROR"); got != len(tc.want) {
					t.Errorf("ERROR lines = %d, want one for each of the %d settings:\n%s", got, len(tc.want), logs)
				}
				for _, secret := range []string{"secret-host", "made up"} {
					if strings.Contains(logs, secret) {
						t.Errorf("log shows %q from a setting's value:\n%s", secret, logs)
					}
				}
			})
		}
	})
	t.Run("busy port", func(t *testing.T) {
		fp := newStartPlex(t)
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("Setup: listen: %v", err)
		}
		t.Cleanup(func() { _ = l.Close() })
		p := startExporter(t, map[string]string{
			"PLEX_URL": fp.URL(), "PLEX_TOKEN": plextest.Token, "LISTEN_ADDR": l.Addr().String(),
		})
		if code := p.exitCode(t); code == 0 {
			t.Errorf("exit code = 0, want non-zero")
		}
	})
}

// A busy port or a refused setting ends each start, so the whole output can be read.
func TestRun_first_line_names_the_server_and_no_token(t *testing.T) {
	plexURL := newStartPlex(t).URL()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Setup: listen: %v", err)
	}
	t.Cleanup(func() { _ = l.Close() })
	const token = "made-up-token"
	cases := []struct{ name, plexURL, caPath, want string }{
		{"token in the query", "https://plex.example:32400/?X-Plex-Token=" + token, "", "server=https://plex.example:32400 "},
		{"token behind a forgotten slash", "https://plex.example&X-Plex-Token=" + token, "", `server="[url withheld]" `},
		{"token as the password", "http://user:" + token + "@192.0.2.5:32400", "", "server=http://192.0.2.5:32400 "},
		{"token in place of the address", token, "", `server="[url withheld]" `},
		{"the browser's address, and a token in place of the CA path", plexURL + "/web/index.html#!/server/0123/details?key=1", token, "server=" + plexURL + " listen=" + l.Addr().String() + " ca_cert_pinned=true"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := startExporter(t, map[string]string{
				"PLEX_URL": tc.plexURL, "PLEX_TOKEN": plextest.Token,
				"PLEX_CA_CERT_PATH": tc.caPath, "LISTEN_ADDR": l.Addr().String(),
			})
			p.exitCode(t)
			out := p.stderr.String()
			if first, _, _ := strings.Cut(out, "\n"); !strings.Contains(first, tc.want) {
				t.Errorf("first line = %q, want it to hold %q", first, tc.want)
			}
			if strings.Contains(out, token) {
				t.Errorf("the output shows the token:\n%s", out)
			}
		})
	}
}

var pageMeta = regexp.MustCompile(`(?m)^# (TYPE|HELP) (\S+) (.*)$`)

// pageFamilies returns each family's TYPE and HELP as the page states them.
func pageFamilies(body string) (types, helps map[string]string) {
	types, helps = map[string]string{}, map[string]string{}
	for _, m := range pageMeta.FindAllStringSubmatch(body, -1) {
		if m[1] == "TYPE" {
			types[m[2]] = m[3]
		} else {
			helps[m[2]] = m[3]
		}
	}
	return types, helps
}

// readLines returns the non-empty lines of a testdata file split on sep.
func readLines(t *testing.T, path, sep string) [][]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("Setup: read %s: %v", path, err)
	}
	var out [][]string
	for line := range strings.Lines(string(raw)) {
		if line = strings.TrimSuffix(line, "\n"); line != "" {
			out = append(out, strings.Split(line, sep))
		}
	}
	return out
}

// The page a running exporter serves carries none of the official Go
// client's handler families, and each exporter family it carries keeps its
// released TYPE and HELP. measure pins the Go runtime and process families.
func TestRun_metrics_page_families(t *testing.T) {
	fp := newStartPlex(t)
	p := startExporter(t, map[string]string{
		"PLEX_URL": fp.URL(), "PLEX_TOKEN": plextest.Token, "LISTEN_ADDR": freeAddr(t),
	})
	page := p.waitMetrics(t, "plex_http_reachable 1", plexUp)
	types, helps := pageFamilies(page)

	t.Run("build_info", func(t *testing.T) {
		if want := `plex_exporter_build_info{version="dev"} 1` + "\n"; !strings.Contains(page, want) {
			t.Errorf("page lacks %q from an unstamped build", want)
		}
	})

	t.Run("no_handler_families", func(t *testing.T) {
		for name := range types {
			if strings.HasPrefix(name, "promhttp_") {
				t.Errorf("page serves %s, want no promhttp_* family", name)
			}
		}
	})
	t.Run("compressed_on_request", func(t *testing.T) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+p.addr+"/metrics", http.NoBody)
		if err != nil {
			t.Fatalf("Setup: request: %v", err)
		}
		req.Header.Set("Accept-Encoding", "gzip")
		c := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableCompression: true}}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatalf("GET /metrics: %v", err)
		}
		defer resp.Body.Close()
		if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
			t.Errorf("Content-Encoding = %q, want gzip for a scraper that accepts it", got)
		}
	})
	t.Run("exporter_families", func(t *testing.T) {
		released := map[string][]string{}
		for _, fam := range readLines(t, "internal/metrics/testdata/families.golden", "\t") {
			released[fam[0]] = fam
		}
		seen := 0
		for name, typ := range types {
			if !strings.HasPrefix(name, "plex_") {
				continue
			}
			seen++
			want, ok := released[name]
			if !ok {
				t.Errorf("page serves %s, which internal/metrics/testdata/families.golden does not list", name)
				continue
			}
			if typ != want[1] || helps[name] != want[3] {
				t.Errorf("%s = TYPE %q HELP %q, want TYPE %q HELP %q", name, typ, helps[name], want[1], want[3])
			}
		}
		if seen == 0 {
			t.Error("page serves no plex_* family")
		}
	})
}
