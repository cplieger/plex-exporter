// Package main is the composition root for plex-exporter: env parsing,
// construction, the HTTP listener and goroutine launch. Business logic
// lives under internal/.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/cplieger/go/envx/v3"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/go/slogx"
	"github.com/cplieger/plex-exporter/internal/plex"
	"github.com/cplieger/plex-exporter/internal/server"
	"github.com/cplieger/plexapi/v4"
)

// healthzPath is the health route; the image's healthcheck and the
// documented probes ask it.
const healthzPath = "/healthz"

const notServingReason = "plex-exporter is starting or shutting down"

// healthProbeTimeout sits inside the Dockerfile's 5s HEALTHCHECK --timeout, so
// a hung listener fails the check with a written reason instead of a kill.
const healthProbeTimeout = 4 * time.Second

// version is the release this binary was built as, set with
// -ldflags "-X main.version=<tag>"; a build without it reports "dev".
var version = "dev"

func main() {
	if len(os.Args) > 1 && os.Args[1] == "health" {
		// net/http logs a peer's stray bytes through the default logger, which
		// would put the answering server's text in the health log.
		log.SetOutput(io.Discard)
		os.Exit(probeHealth(os.Stderr, listenAddr(), healthProbeTimeout))
	}
	os.Exit(run())
}

func listenAddr() string {
	return httpserver.ListenAddr(envx.String("LISTEN_ADDR"), ":9594")
}

// hostPolicy is the metrics port's Host allowlist, parsed from ALLOWED_HOSTS
// with the ops listener's loopback exemption. An entry no Host can match is
// dropped and logged to logger by its one-based position, never its text, which
// can hold a credential; the other entries still apply.
func hostPolicy(logger *slog.Logger) *httpserver.HostPolicy {
	policy, refused := httpserver.ParseHostSetting("ALLOWED_HOSTS", httpserver.SplitHostSetting(envx.String("ALLOWED_HOSTS")), httpserver.WithLoopbackExempt(true))
	if len(refused.Setting) > 0 {
		positions := make([]int, len(refused.Setting))
		for i, index := range refused.Setting {
			positions[i] = index + 1
		}
		logger.Warn("ALLOWED_HOSTS entries dropped: give a bare host name or IP address, with no scheme, path or CIDR prefix",
			"setting", "ALLOWED_HOSTS", "positions", positions)
	}
	return policy
}

// newRegistry builds the /metrics registry: the exporter's families, and the
// Go runtime and process families every measure registry serves.
func newRegistry(ps *server.Server) *measure.Registry {
	reg := measure.NewRegistry("")
	reg.MustRegister(ps.Collector(version))
	return reg
}

// metricsHandler serves reg's page, gzipped for a scraper that asks.
func metricsHandler(reg *measure.Registry) http.Handler {
	return httpserver.Gzip(httpserver.WithGzipTypes("text/plain"))(reg.Handler())
}

// healthzHandler answers GET /healthz from the serving verdict.
func healthzHandler(serving health.Signal) http.Handler {
	return health.CheckHandler(health.Check{Signal: serving, Reason: notServingReason})
}

// readyzHandler answers GET /readyz from ready: 200 or 503, with no body.
func readyzHandler(ready health.Signal) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if !ready.Healthy() {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	})
}

func run() int {
	slogx.Setup(slogx.Options{})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	plexURL, err := envx.Require("PLEX_URL")
	if err != nil {
		slog.Error("startup config error", "error", err)
		return 1
	}
	// envx.Secret: the token may arrive via PLEX_TOKEN_FILE, keeping it out
	// of the container environment and docker inspect.
	plexToken, err := envx.Secret("PLEX_TOKEN")
	if err != nil {
		slog.Error("startup config error", "error", err)
		return 1
	}
	proxy, err := envx.Proxy(httpclient.ProxyFunc)
	if err != nil {
		slog.Error("startup config error", "error", err)
		return 1
	}
	listenAddr := listenAddr()
	hosts := hostPolicy(slog.Default())

	caCertPath := envx.String("PLEX_CA_CERT_PATH")
	// Neither value is logged: a Plex URL copied from Plex Web can carry an
	// X-Plex-Token query, and a miswired Compose entry can put the token in
	// the CA path.
	slog.Info("starting plex-exporter", "version", version,
		"server", "configured", "listen", listenAddr,
		"ca_cert_pinned", caCertPath != "")

	client, err := plex.NewClient(plex.Options{
		ServerURL: plexURL, Token: plexToken, CACertPath: caCertPath, Proxy: proxy,
	})
	if err != nil {
		slog.Error("cannot create plex client", "error", err)
		return 1
	}
	ps := server.New(client)

	if refreshErr := ps.Refresh(ctx); refreshErr != nil {
		if ctx.Err() != nil {
			// ctx.Err() is non-nil here only on signal cancellation (the metrics
			// server has not started yet, so nothing else can cancel ctx); the
			// inner Refresh deadline leaves the parent ctx.Err() nil, so a
			// genuinely slow Plex still falls through to the degraded-start path.
			slog.Info("shutdown requested during startup", "cause", context.Cause(ctx))
			return 0
		}
		// Every Plex failure starts degraded: plex_http_reachable 0 and the
		// refresh error count carry it until RunRefreshLoop reaches Plex.
		// The level tells the reader whether to act.
		if operatorFixable(refreshErr) {
			slog.Error("cannot connect to plex server", "error", refreshErr)
		} else {
			slog.Warn("initial plex connection failed; starting in degraded state", "error", refreshErr)
		}
		ps.StartDegraded(refreshErr)
	} else {
		ps.SetHTTPReachable(true)
		ps.SetSessionsReachable(true)
		slog.Info("connected to plex server",
			"name", ps.Name, "version", ps.Version,
			"libraries", len(ps.Libraries))
	}

	go ps.RunRefreshLoop(ctx)

	st := health.NewStatus()
	// ready holds from the bind to the drain and reads nothing from Plex, so
	// an unreachable Plex never fails /readyz.
	var ready atomic.Bool
	ops, err := httpserver.ListenOps(ctx, httpserver.OpsConfig{
		Metrics:    metricsHandler(newRegistry(ps)),
		Healthz:    healthzHandler(st),
		Readyz:     readyzHandler(health.SignalFunc(ready.Load)),
		Setting:    "LISTEN_ADDR",
		Addr:       listenAddr,
		HostPolicy: func() *httpserver.HostPolicy { return hosts },
	})
	if err != nil {
		slog.Error("cannot start the metrics listener", "error", err)
		return 1
	}

	st.Set(true)
	ready.Store(true)

	go ps.Sessions.RunPruneLoop(ctx)
	go ps.RunSessionPollLoop(ctx)
	go ps.RunHistoryLoop(ctx)
	go ps.RunLibraryWalkLoop(ctx)

	slog.Info("starting metrics server", "addr", ops.Addr().String())
	// The ops listener outlives ctx by its own grace, so both verdicts flip at
	// the signal and a probe answered during that window reads 503.
	context.AfterFunc(ctx, func() {
		ready.Store(false)
		st.BeginDrain()
		slog.Info("shutting down", "cause", context.Cause(ctx))
	})
	if srvErr := httpserver.RunWithOps(ctx, ops); srvErr != nil {
		slog.Error("metrics server failed", "error", srvErr)
		return 1
	}
	return 0
}

// operatorFixable reports whether an initial Plex Refresh error will not
// resolve without operator action: plexapi.IsConfigError (a missing or wrong
// token, a 404 Plex did not write), an unserved route, an answer no Plex
// server sent, a *json.SyntaxError or *json.UnmarshalTypeError body, one over
// the read cap, or a TLS failure httpclient.CauseOf names. Transient
// connectivity (dial/DNS/timeout, a 5xx) is not.
func operatorFixable(err error) bool {
	if plexapi.IsConfigError(err) {
		return true
	}
	// Server.Refresh owns which reads fail it: an unserved route means a proxy or an old Plex.
	if errors.Is(err, plexapi.ErrRouteNotServed) {
		return true
	}
	// Both reads that can fail Server.Refresh are route calls, so the only unknown
	// answer this arm can see is the permanent code-200 kind.
	if plexapi.IsUnknownAnswer(err) {
		return true
	}
	_, badSyntax := errors.AsType[*json.SyntaxError](err)
	_, badType := errors.AsType[*json.UnmarshalTypeError](err)
	_, tooLarge := errors.AsType[*plexapi.ResponseTooLargeError](err)
	if badSyntax || badType || tooLarge {
		return true
	}
	return httpclient.CauseOf(err) == httpclient.CauseTLS
}
