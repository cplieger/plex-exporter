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
	"syscall"
	"time"

	"github.com/cplieger/go/core/envx"
	"github.com/cplieger/go/core/slogx"
	"github.com/cplieger/go/core/urlform"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/go/httpclient/v2"
	"github.com/cplieger/go/httpserver/v3"
	"github.com/cplieger/go/measure/v3"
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
	return httpserver.ListenAddr(envx.String(envx.K("LISTEN_ADDR")), ":9594")
}

// opsConfig is the listener at addr: the metrics, both probes on st, and the
// host names ALLOWED_HOSTS lists.
func opsConfig(addr string, metrics http.Handler, serving health.Signal, loops []health.Check) httpserver.OpsConfig {
	return httpserver.OpsConfig{
		Metrics:      metrics,
		Healthz:      probeHandler(serving, loops...),
		Readyz:       probeHandler(serving),
		Setting:      "LISTEN_ADDR",
		Addr:         addr,
		HostsSetting: "ALLOWED_HOSTS",
		Hosts:        httpserver.SplitHostSetting(envx.String(envx.K("ALLOWED_HOSTS"))),
	}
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

// probeHandler answers GET /healthz or GET /readyz: the serving verdict, and for
// /healthz each loop's too. Only a restart ends a loop that hangs, while the port
// goes on serving, so /readyz does not ask them.
func probeHandler(serving health.Signal, loops ...health.Check) http.Handler {
	return health.CheckHandler(append([]health.Check{{Signal: serving, Reason: notServingReason}}, loops...)...)
}

func run() int {
	slogx.Setup(slogx.Options{Cause: httpclient.CauseWord})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	listenAddr := listenAddr()
	opts, ok := startSettings(listenAddr)
	if !ok {
		return 1
	}

	client, err := plex.NewClient(opts)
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

	// st holds from the bind to the drain and reads nothing from Plex, so an
	// unreachable Plex never fails /healthz or /readyz.
	st := health.NewStatus()
	loops, err := health.NewLoops(health.NewStatus(), health.LoopsOptions{})
	if err != nil {
		slog.Error("cannot build the health state", "error", err)
		return 1
	}
	checks, err := ps.WatchLoops(loops)
	if err != nil {
		slog.Error("cannot build the health state", "error", err)
		return 1
	}
	// Before the listener, so no probe finds a loop whose lease has not begun.
	go func() { _ = loops.Run(ctx) }()
	ops, err := httpserver.ListenOps(ctx, opsConfig(listenAddr, metricsHandler(newRegistry(ps)), st, checks))
	if err != nil {
		slog.Error("cannot start the metrics listener", "error", err)
		return 1
	}

	st.Set(true)

	go ps.RunRefreshLoop(ctx)
	go ps.RunPruneLoop(ctx)
	go ps.RunSessionPollLoop(ctx)
	go ps.RunHistoryLoop(ctx)
	go ps.RunLibraryWalkLoop(ctx)

	slog.Info("starting metrics server", "addr", ops.Addr().String())
	// The ops listener outlives ctx by its own grace, so the verdict both
	// probes read flips at the signal and a probe answered during that window
	// reads 503.
	context.AfterFunc(ctx, func() {
		st.BeginDrain()
		slog.Info("shutting down", "cause", context.Cause(ctx))
	})
	if srvErr := httpserver.RunWithOps(ctx, ops); srvErr != nil {
		slog.Error("metrics server failed", "error", srvErr)
		return 1
	}
	return 0
}

// startSettings reads the settings and logs the first line of the start, or one
// ERROR line for each setting that stops it, where ok is false.
func startSettings(listenAddr string) (opts plex.Options, ok bool) {
	opts, unread := readSettings()
	refused := opts.Faults()
	// Of the address only the server is logged, and the path not at all: a Plex
	// URL copied from Plex Web can carry an X-Plex-Token query, and a miswired
	// Compose entry can put the token in either.
	if len(unread) == 0 {
		slog.Info("starting plex-exporter", "version", version,
			"server", urlform.LogOrigin(opts.ServerURL), "listen", listenAddr,
			"ca_cert_pinned", opts.CACertPath != "")
	}
	for _, err := range unread {
		slog.Error("startup config error", "error", err)
	}
	for _, err := range refused {
		slog.Error("cannot create plex client", "error", err)
	}
	return opts, len(unread)+len(refused) == 0
}

// readSettings reads what the Plex client needs. unread holds every setting that is
// missing or cannot be read, so one start is enough to find them all.
func readSettings() (opts plex.Options, unread []error) {
	note := func(err error) {
		if err != nil {
			unread = append(unread, err)
		}
	}
	var err error
	opts.ServerURL, err = envx.Require(envx.K("PLEX_URL"))
	note(err)
	// envx.Secret: the token may arrive via PLEX_TOKEN_FILE, keeping it out
	// of the container environment and docker inspect.
	opts.Token, err = envx.Secret(envx.K("PLEX_TOKEN"))
	note(err)
	opts.Proxy, err = envx.Proxy(httpclient.ProxyFunc)
	note(err)
	opts.CACertPath = envx.String(envx.K("PLEX_CA_CERT_PATH"))
	return opts, unread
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
