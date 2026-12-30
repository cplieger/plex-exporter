package server

import (
	"context"
	"log/slog"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plexapi/v4/plextest"
)

// Plex can refuse one read and answer the other, so one loop never waits for the other.
func TestRefusedToken_holds_back_only_its_own_loop(t *testing.T) {
	capture.Default(t)
	synctest.Test(t, func(t *testing.T) {
		fp := newRefreshPlex(t, "")
		fp.Answer(providersRoute, plextest.Answer{Status: http.StatusUnauthorized})
		fp.Answer("GET /status/sessions", plextest.Answer{Body: `{"MediaContainer":{"size":0}}`})
		srv := New(fp.client(t))
		srv.Pace = nil
		ctx, stop := context.WithCancel(t.Context())
		defer synctest.Wait()
		defer stop()
		go srv.RunRefreshLoop(ctx)
		go srv.RunSessionPollLoop(ctx)
		time.Sleep(time.Hour)
		synctest.Wait()
		if n := readsOf(fp, "GET /status/sessions"); n < 700 {
			t.Errorf("the sessions were read %d times in an hour, want one for each of 720 ticks", n)
		}
		if got, _ := valueOf(t, srv, metrics.DescSessionPollReachable, nil); got != 1 {
			t.Errorf("the sessions are reachable = %v while Plex answers them, want 1", got)
		}
	})
}

func TestRefusedToken_is_sent_ever_less_and_comes_back(t *testing.T) {
	logs := capture.Default(t)
	synctest.Test(t, func(t *testing.T) {
		refused := plextest.Answer{Status: http.StatusUnauthorized}
		fp := newRefreshPlex(t, "")
		fp.Answer(providersRoute, refused)
		fp.Answer("GET /status/sessions", refused)
		srv := New(fp.client(t))
		srv.Pace = nil
		ctx, stop := context.WithCancel(t.Context())
		defer synctest.Wait()
		defer stop()
		go srv.RunRefreshLoop(ctx)
		go srv.RunSessionPollLoop(ctx)

		time.Sleep(time.Hour)
		synctest.Wait()
		// 5, 10, 20, 40, 80 and 160 seconds, then 5 minutes each.
		for _, line := range []string{"GET /media/providers", "GET /status/sessions"} {
			if n := readsOf(fp, line); n < 15 || n > 18 {
				t.Errorf("%s sent a refused token %d times in an hour, want about 17", line, n)
			}
		}
		for _, typ := range []string{"refresh", "sessions_fetch"} {
			if got, _ := valueOf(t, srv, metrics.DescErrors, map[string]string{"type": typ}); got < 700 {
				t.Errorf("plex_exporter_errors_total{type=%s} = %v after an hour, want one for each of 720 ticks", typ, got)
			}
		}
		if got := logs.CountLevel(slog.LevelError, "refresh failed"); got != 1 {
			t.Errorf("ERROR refresh failed logged %d times, want 1", got)
		}

		fp.Answer(providersRoute, libraryProviders(""))
		fp.Answer("GET /status/sessions", plextest.Answer{Body: `{"MediaContainer":{"size":0}}`})
		time.Sleep(refusedWaitLongest + 2*sessionPollInterval)
		synctest.Wait()
		if got, _ := valueOf(t, srv, metrics.DescHTTPReachable, nil); got != 1 {
			t.Errorf("plex_http_reachable = %v once Plex takes the token again, want 1", got)
		}
		if got, _ := valueOf(t, srv, metrics.DescSessionPollReachable, nil); got != 1 {
			t.Errorf("the sessions are reachable = %v once Plex takes the token again, want 1", got)
		}
	})
}
