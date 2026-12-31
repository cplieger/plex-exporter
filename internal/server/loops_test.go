package server

import (
	"context"
	"net/http"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/plex-exporter/internal/library"
	"github.com/cplieger/plexapi/v4"
)

// watched starts the exporter's loops but those named in without, each under its
// lease, and returns the names of the ones that count as stopped at a call.
func watched(t *testing.T, srv *Server, without ...string) (stopped func() []string) {
	t.Helper()
	loops, err := health.NewLoops(health.NewStatus(), health.LoopsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	checks, err := srv.WatchLoops(loops)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	t.Cleanup(func() { stop(); synctest.Wait() })
	go func() { _ = loops.Run(ctx) }()
	for name, run := range map[string]func(context.Context){
		"refresh": srv.RunRefreshLoop, "sessions": srv.RunSessionPollLoop, "prune": srv.RunPruneLoop,
		"history": srv.RunHistoryLoop, "library_walk": srv.RunLibraryWalkLoop,
	} {
		if !slices.Contains(without, name) {
			go run(ctx)
		}
	}
	return func() (names []string) {
		for _, c := range checks {
			if !c.Signal.Healthy() {
				names = append(names, c.Name)
			}
		}
		return names
	}
}

// A Plex that holds every request open stops no loop: each read ends at its limit.
func TestLoopsTurnWhilePlexHangs(t *testing.T) {
	capture.Default(t)
	synctest.Test(t, func(t *testing.T) {
		fp := newFakePlex(t)
		fp.setStep(func(r *http.Request, _ http.RoundTripper) (*http.Response, error) {
			<-r.Context().Done()
			return nil, context.Cause(r.Context())
		})
		srv := New(fp.client(t))
		srv.Libraries = []library.Library{movies}
		srv.background.sectionsRead = true
		stopped := watched(t, srv)
		for range 3 * 60 * 4 {
			time.Sleep(15 * time.Second)
			if names := stopped(); len(names) != 0 {
				t.Fatalf("while Plex hangs, %v count as stopped after %v", names, time.Since(time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)))
			}
		}
	})
}

// A poll that spends both of its limits, on the list and on the details after it.
func TestTheSessionLoopTurnsThroughASlowListAndHangingDetails(t *testing.T) {
	capture.Default(t)
	synctest.Test(t, func(t *testing.T) {
		fp := newRefreshPlex(t, "")
		fp.SetSessions(playingRow("s1", "700", plexapi.PlayerPlaying))
		slowly(fp, 29*time.Second, "/status/sessions")
		fp.Hang("GET /library/metadata/700")
		stopped := watched(t, New(fp.client(t)))
		for range 30 * 60 {
			time.Sleep(time.Second)
			if names := stopped(); len(names) != 0 {
				t.Fatalf("during a slow poll of the sessions %v count as stopped", names)
			}
		}
		if readsOf(fp, "GET /library/metadata/700") == 0 {
			t.Error("Setup: no poll read the details")
		}
	})
}

// Loops that have nothing to do for hours turn too.
func TestIdleLoopsTurn(t *testing.T) {
	capture.Default(t)
	synctest.Test(t, func(t *testing.T) {
		fp := newRefreshPlex(t, "")
		srv := New(fp.client(t))
		// The two that read every 5 seconds are never idle, and slow the test down.
		busy := []string{"refresh", "sessions"}
		stopped := watched(t, srv, busy...)
		time.Sleep(5 * time.Minute)
		for range 26 * 60 {
			time.Sleep(time.Minute)
			if names := stopped(); !slices.Equal(names, busy) {
				t.Fatalf("%v count as stopped beside an idle Plex, want only %v, which do not run", names, busy)
			}
		}
	})
}

func TestALoopThatStopsIsNamed(t *testing.T) {
	capture.Default(t)
	for name, after := range map[string]time.Duration{
		"refresh": 90 * time.Second, "sessions": 75 * time.Second, "prune": 3 * time.Minute,
		"history": 23 * time.Minute, "library_walk": 13 * time.Minute,
	} {
		synctest.Test(t, func(t *testing.T) {
			srv := New(newRefreshPlex(t, "").client(t))
			stopped := watched(t, srv, name)
			synctest.Wait()
			if names := stopped(); len(names) != 0 {
				t.Errorf("at the start %v count as stopped", names)
			}
			time.Sleep(after - time.Second)
			if names := stopped(); len(names) != 0 {
				t.Errorf("without the loop %s, %v count as stopped before %v", name, names, after)
			}
			time.Sleep(2 * time.Second)
			if names := stopped(); !slices.Equal(names, []string{name}) {
				t.Errorf("without the loop %s, %v count as stopped after %v", name, names, after)
			}
		})
	}
}
