package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/httpserver/v3"
)

type fixedSignal bool

func (s fixedSignal) Healthy() bool { return bool(s) }

// serveOps starts the listener run() builds on a port of 127.0.0.1, and
// returns its address.
func serveOps(t *testing.T, serving fixedSignal, loops ...health.Check) string {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	metrics := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	ops, err := httpserver.ListenOps(ctx, opsConfig("127.0.0.1:0", metrics, serving, loops))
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

// A loop that hangs needs a restart, so /healthz says so. The port still serves what
// the other loops read, so /readyz does not.
func TestAStoppedLoopFailsHealthzAlone(t *testing.T) {
	addr := serveOps(t, true,
		health.Check{Signal: fixedSignal(true), Name: "refresh", Reason: "the loop that reads the Plex server has stopped"},
		health.Check{Signal: fixedSignal(false), Name: "history", Reason: "the loop that reads the watch history has stopped"})
	status, _, body := request(t, http.MethodGet, addr, "/healthz", "")
	if status != http.StatusServiceUnavailable || !strings.Contains(body, "the loop that reads the watch history has stopped") || strings.Contains(body, "Plex server") {
		t.Errorf("GET /healthz = %d %s, want 503 and the stopped loop alone", status, body)
	}
	if status, _, body := request(t, http.MethodGet, addr, "/readyz", ""); status != http.StatusOK {
		t.Errorf("GET /readyz = %d %s, want 200", status, body)
	}
}

func TestProbeHandler(t *testing.T) {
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
		{name: "GET /readyz while ready", method: http.MethodGet, path: "/readyz", serving: true, wantStatus: http.StatusOK, wantJSON: "ok"},
		{name: "GET /readyz while not ready", method: http.MethodGet, path: "/readyz", wantStatus: http.StatusServiceUnavailable, wantJSON: "unhealthy", wantReasons: []string{"plex-exporter is starting or shutting down"}},
		{name: "HEAD /readyz while ready", method: http.MethodHead, path: "/readyz", serving: true, wantStatus: http.StatusOK},
		{name: "POST /readyz is refused", method: http.MethodPost, path: "/readyz", serving: true, wantStatus: http.StatusMethodNotAllowed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			status, header, body := request(t, tc.method, serveOps(t, fixedSignal(tc.serving)), tc.path, "")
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

func TestAllowedHosts(t *testing.T) {
	t.Setenv("ALLOWED_HOSTS", "other.example, plex-exporter")
	addr := serveOps(t, true)
	for host, want := range map[string]int{
		"plex-exporter:9594": http.StatusOK,
		"192.0.2.10:9594":    http.StatusOK,
		"attacker.example":   http.StatusForbidden,
	} {
		if status, _, body := request(t, http.MethodGet, addr, "/metrics", host); status != want {
			t.Errorf("Host %q = %d %q, want %d", host, status, body, want)
		} else if want == http.StatusForbidden && !strings.Contains(body, "ALLOWED_HOSTS") {
			t.Errorf("Host %q: %q, want the setting to change", host, body)
		}
	}
}
