package main

import (
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/plex-exporter/internal/server"
)

// dockerfileInstructions returns the Dockerfile's instructions as fields, one
// slice per line that starts an instruction.
func dockerfileInstructions(t *testing.T) [][]string {
	t.Helper()
	b, err := os.ReadFile("Dockerfile")
	if err != nil {
		t.Fatalf("read Dockerfile: %v", err)
	}
	var out [][]string
	for line := range strings.SplitSeq(string(b), "\n") {
		if fields := strings.Fields(line); len(fields) > 0 && !strings.HasPrefix(fields[0], "#") {
			out = append(out, fields)
		}
	}
	return out
}

// TestDockerfileExposesTheDefaultListenPort pins EXPOSE to the port the
// exporter binds when LISTEN_ADDR is unset, so `docker run -P` and tools that
// read the image's ports find the listener.
func TestDockerfileExposesTheDefaultListenPort(t *testing.T) {
	t.Setenv("LISTEN_ADDR", "")
	_, port, err := net.SplitHostPort(listenAddr())
	if err != nil {
		t.Fatalf("default LISTEN_ADDR: %v", err)
	}
	for _, f := range dockerfileInstructions(t) {
		if f[0] == "EXPOSE" {
			if !slices.Contains(f[1:], port) {
				t.Errorf("EXPOSE lists %v, want the default listen port %s", f[1:], port)
			}
			return
		}
	}
	t.Errorf("Dockerfile has no EXPOSE, want EXPOSE %s", port)
}

// healthcheckTiming reads --interval, --retries and --start-period off the
// Dockerfile's HEALTHCHECK.
func healthcheckTiming(t *testing.T) (interval time.Duration, retries int, startPeriod time.Duration) {
	t.Helper()
	for _, f := range dockerfileInstructions(t) {
		if f[0] != "HEALTHCHECK" {
			continue
		}
		for _, field := range f[1:] {
			name, value, ok := strings.Cut(field, "=")
			if !ok {
				continue
			}
			switch name {
			case "--interval":
				interval = mustParseDuration(t, name, value)
			case "--start-period":
				startPeriod = mustParseDuration(t, name, value)
			case "--retries":
				n, err := strconv.Atoi(value)
				if err != nil {
					t.Fatalf("HEALTHCHECK --retries=%q: %v", value, err)
				}
				retries = n
			}
		}
	}
	if interval == 0 || retries == 0 {
		t.Fatalf("Dockerfile HEALTHCHECK gives interval %v and retries %d, want both named", interval, retries)
	}
	return interval, retries, startPeriod
}

func mustParseDuration(t *testing.T, flag, value string) time.Duration {
	t.Helper()
	d, err := time.ParseDuration(value)
	if err != nil {
		t.Fatalf("HEALTHCHECK %s=%q: %v", flag, value, err)
	}
	return d
}

// TestStartupBudgetFitsTheHealthcheck pins the startup reads against the point
// the image healthcheck calls the container unhealthy. Nothing listens until
// Refresh returns, so each probe is refused at connect rather than spending
// --timeout, which leaves the retries running on --interval alone;
// --start-period only delays the first probe, so it is reported and not
// counted as margin.
func TestStartupBudgetFitsTheHealthcheck(t *testing.T) {
	t.Parallel()
	interval, retries, startPeriod := healthcheckTiming(t)
	budget := server.StartupBudget()
	unhealthyAt := time.Duration(retries) * interval
	if budget >= unhealthyAt {
		t.Errorf("startup budget %v, healthcheck unhealthy at %v (--interval=%v x --retries=%d, --start-period=%v), margin %v: the budget must stay strictly under it, so either the budget or the HEALTHCHECK moved",
			budget, unhealthyAt, interval, retries, startPeriod, unhealthyAt-budget)
	}
}

// build argument into main.version, which an unstamped build reports as "dev".
func TestDockerfileStampsTheVersion(t *testing.T) {
	t.Parallel()
	if version != "dev" {
		t.Errorf("unstamped version = %q, want dev", version)
	}
	var hasArg, stamps bool
	for _, f := range dockerfileInstructions(t) {
		line := strings.Join(f, " ")
		if f[0] == "ARG" && slices.Contains(f[1:], "BUILD_VERSION=dev") {
			hasArg = true
		}
		if strings.Contains(line, "go build") && strings.Contains(line, "-X main.version=${BUILD_VERSION}") {
			stamps = true
		}
	}
	if !hasArg {
		t.Error("Dockerfile declares no ARG BUILD_VERSION=dev")
	}
	if !stamps {
		t.Error("Dockerfile's go build does not set -X main.version=${BUILD_VERSION}")
	}
}
