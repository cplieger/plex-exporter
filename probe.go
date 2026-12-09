package main

import (
	"io"
	"time"

	"github.com/cplieger/go/health/v2/probe"
)

// probeHealth is `plex-exporter health`: it exits 0 only when /healthz
// answers 2xx within timeout, so a listener that no longer answers fails.
func probeHealth(stderr io.Writer, listenAddr string, timeout time.Duration) int {
	return probe.CheckSetting(stderr, timeout, "LISTEN_ADDR", listenAddr, healthzPath)
}
