package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/cplieger/go/httpserver/v3"
)

type fixedSignal bool

func (s fixedSignal) Healthy() bool { return bool(s) }

// withHosts is hostPolicy with ALLOWED_HOSTS set to allowed, logging to log.
func withHosts(t *testing.T, allowed string, log io.Writer) *httpserver.HostPolicy {
	t.Helper()
	t.Setenv("ALLOWED_HOSTS", allowed)
	return hostPolicy(slog.New(slog.NewTextHandler(log, nil)))
}

// serveOps starts the listener run() builds, over a 127.0.0.1 port with hosts
// as its Host allowlist, and returns its address.
func serveOps(t *testing.T, serving fixedSignal, hosts *httpserver.HostPolicy) string {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	ops, err := httpserver.ListenOps(ctx, httpserver.OpsConfig{
		Metrics:    http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
		Healthz:    healthzHandler(serving),
		Readyz:     readyzHandler(serving),
		Setting:    "LISTEN_ADDR",
		Addr:       "127.0.0.1:0",
		HostPolicy: func() *httpserver.HostPolicy { return hosts },
	})
	if err != nil {
		cancel()
		t.Fatalf("Setup: ListenOps: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- httpserver.RunWithOps(ctx, ops) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("RunWithOps = %v", err)
		}
	})
	return ops.Addr().String()
}

// request answers the status, headers and body of one call, so no caller holds
// an open response.
func request(t *testing.T, method, addr, path, host string) (status int, header http.Header, body string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, "http://"+addr+path, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	if host != "" {
		req.Host = host
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	raw, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header, string(raw)
}

func TestHealthzHandler(t *testing.T) {
	cases := []struct {
		name        string
		method      string
		path        string
		wantReasons []string
		serving     bool
		wantStatus  int
		wantJSON    string
	}{
		{name: "GET while serving", method: http.MethodGet, path: "/healthz", serving: true, wantStatus: http.StatusOK, wantJSON: "ok"},
		{name: "GET while not serving", method: http.MethodGet, path: "/healthz", wantStatus: http.StatusServiceUnavailable, wantJSON: "unhealthy", wantReasons: []string{"plex-exporter is starting or shutting down"}},
		{name: "HEAD while serving", method: http.MethodHead, path: "/healthz", serving: true, wantStatus: http.StatusOK},
		{name: "POST is refused", method: http.MethodPost, path: "/healthz", serving: true, wantStatus: http.StatusMethodNotAllowed},
		{name: "the old path is gone", method: http.MethodGet, path: "/api/health", serving: true, wantStatus: http.StatusNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, header, body := request(t, tc.method, serveOps(t, fixedSignal(tc.serving), withHosts(t, "", io.Discard)), tc.path, "")
			if status != tc.wantStatus {
				t.Fatalf("%s %s = %d, want %d", tc.method, tc.path, status, tc.wantStatus)
			}
			if tc.wantJSON == "" {
				return
			}
			for name, want := range map[string]string{"Content-Type": "application/json", "Cache-Control": "no-store"} {
				if got := header.Get(name); got != want {
					t.Errorf("%s = %q, want %q", name, got, want)
				}
			}
			var got struct {
				Status  string   `json:"status"`
				Reasons []string `json:"reasons"`
			}
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Fatalf("body %q is not JSON: %v", body, err)
			}
			if got.Status != tc.wantJSON || !slices.Equal(got.Reasons, tc.wantReasons) {
				t.Errorf("body = %q, want status %q and reasons %q", body, tc.wantJSON, tc.wantReasons)
			}
		})
	}
}

// TestReadyzHandler reads /readyz on the served listener: 200 with no body
// while ready, 503 otherwise, never cached.
func TestReadyzHandler(t *testing.T) {
	cases := []struct {
		name       string
		method     string
		ready      bool
		wantStatus int
	}{
		{name: "GET while ready", method: http.MethodGet, ready: true, wantStatus: http.StatusOK},
		{name: "GET while not ready", method: http.MethodGet, wantStatus: http.StatusServiceUnavailable},
		{name: "HEAD while ready", method: http.MethodHead, ready: true, wantStatus: http.StatusOK},
		{name: "POST is refused", method: http.MethodPost, ready: true, wantStatus: http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, header, body := request(t, tc.method, serveOps(t, fixedSignal(tc.ready), withHosts(t, "", io.Discard)), "/readyz", "")
			if status != tc.wantStatus {
				t.Fatalf("%s /readyz = %d, want %d", tc.method, status, tc.wantStatus)
			}
			if status == http.StatusMethodNotAllowed {
				return
			}
			if body != "" {
				t.Errorf("body = %q, want none", body)
			}
			if got := header.Get("Cache-Control"); got != "no-store" {
				t.Errorf("Cache-Control = %q, want no-store", got)
			}
		})
	}
}

func TestAllowedHosts(t *testing.T) {
	t.Run("the setting splits on commas", func(t *testing.T) {
		if got := withHosts(t, "", io.Discard).Size(); got != 0 {
			t.Errorf("unset ALLOWED_HOSTS lists %d hosts, want 0", got)
		}
		if got := withHosts(t, "plex-exporter, scrape.example", io.Discard).Size(); got != 2 {
			t.Errorf("ALLOWED_HOSTS lists %d hosts, want 2", got)
		}
	})
	t.Run("unset serves only this host's own requests", func(t *testing.T) {
		addr := serveOps(t, true, withHosts(t, "", io.Discard))
		if status, _, _ := request(t, http.MethodGet, addr, "/healthz", ""); status != http.StatusOK {
			t.Errorf("a loopback request with an unset ALLOWED_HOSTS = %d, want 200", status)
		}
		wantRefused(t, addr, "plex-exporter")
	})
	t.Run("a listed name or address is served on any port", func(t *testing.T) {
		addr := serveOps(t, true, withHosts(t, "plex-exporter,192.0.2.10", io.Discard))
		for _, host := range []string{"plex-exporter", "plex-exporter:9594", "192.0.2.10:9594"} {
			if status, _, _ := request(t, http.MethodGet, addr, "/metrics", host); status != http.StatusOK {
				t.Errorf("Host %q = %d, want 200", host, status)
			}
		}
		wantRefused(t, addr, "attacker.example")
	})
	t.Run("an entry no Host can match is dropped and logged by position", func(t *testing.T) {
		var log strings.Builder
		addr := serveOps(t, true, withHosts(t, "plex-exporter,http://plex-exporter:9594", &log))
		if status, _, _ := request(t, http.MethodGet, addr, "/metrics", "plex-exporter"); status != http.StatusOK {
			t.Errorf("Host plex-exporter beside a dropped entry = %d, want 200", status)
		}
		wantRefused(t, addr, "attacker.example")
		if got := log.String(); !strings.Contains(got, "ALLOWED_HOSTS") || !strings.Contains(got, "positions=[2]") || strings.Contains(got, "http://") {
			t.Errorf("start log = %q, want ALLOWED_HOSTS and position 2 without the entry's text", got)
		}
	})
}

// wantRefused asks /metrics with host and wants the 403 host_not_allowed
// refusal.
func wantRefused(t *testing.T, addr, host string) {
	t.Helper()
	status, _, body := request(t, http.MethodGet, addr, "/metrics", host)
	if status != http.StatusForbidden || !strings.Contains(body, "host_not_allowed") {
		t.Errorf("Host %q = %d %q, want 403 host_not_allowed", host, status, body)
	}
}
