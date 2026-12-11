package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/plex-exporter/internal/library"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plex-exporter/internal/plex"
	"github.com/cplieger/plex-exporter/internal/sessions"
)

func TestRefreshResources_updates_host_metrics(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/statistics/resources" {
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsResources":[
				{"hostCpuUtilization":25.0,"hostMemoryUtilization":50.0},
				{"hostCpuUtilization":42.0,"hostMemoryUtilization":65.0}
			]}}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)
	srv.refreshResources(t.Context())

	srv.mu.Lock()
	cpu := srv.HostCPU
	mem := srv.HostMem
	read := srv.ResourcesRead
	srv.mu.Unlock()

	// API returns percentages (0-100); code divides by 100 to get ratios.
	if cpu != 0.42 {
		t.Errorf("hostCPU = %v, want 0.42", cpu)
	}
	if mem != 0.65 {
		t.Errorf("hostMem = %v, want 0.65", mem)
	}
	if !read {
		t.Error("ResourcesRead = false after a sample was applied, want true")
	}
}

// The log follows recordDeadlineMiss's own predicate: a deadline that passed
// is a fault, counted and warned about, and a cancelled refresh is the
// shutdown every other read in this package logs at Debug.
func TestRefreshResources_ended_context_logs_the_end_it_had(t *testing.T) {
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, expiredCancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	t.Cleanup(expiredCancel)
	for _, tc := range []struct {
		ctx        context.Context
		name       string
		message    string
		level      slog.Level
		wantMisses float64
		wantWarns  int
	}{
		{cancelled, "the caller cancelled the refresh", "plex pass statistics skipped, context ended", slog.LevelDebug, 0, 0},
		{expired, "the refresh deadline passed", "plex pass statistics skipped, deadline passed", slog.LevelWarn, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := capture.Default(t)
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"MediaContainer":{"StatisticsResources":[{"hostCpuUtilization":42,"hostMemoryUtilization":65}]}}`)
			}))
			defer ts.Close()
			srv := New(newTestClient(t, ts))

			srv.refreshResources(tc.ctx)

			srv.mu.Lock()
			misses := srv.deadlineMisses["resources"]
			errs := srv.ErrorCounts["resources"]
			srv.mu.Unlock()
			if got := logs.CountLevel(tc.level, tc.message); got != 1 {
				t.Errorf("%q at %v logged %d times, want 1", tc.message, tc.level, got)
			}
			if got := logs.CountLevel(slog.LevelWarn, "plex pass statistics skipped"); got != tc.wantWarns {
				t.Errorf("WARN records naming the skipped read = %d, want %d: a shutdown is no operator's to act on", got, tc.wantWarns)
			}
			if misses != tc.wantMisses {
				t.Errorf("resources deadline misses = %v, want %v", misses, tc.wantMisses)
			}
			if errs != 0 {
				t.Errorf("resources errors = %v, want 0: a read the caller ended failed nothing", errs)
			}
		})
	}
}

func TestRefreshResources_empty_stats_no_update(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/statistics/resources" {
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsResources":[]}}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)
	srv.HostCPU = 0.99
	srv.refreshResources(t.Context())

	srv.mu.Lock()
	cpu := srv.HostCPU
	read := srv.ResourcesRead
	errs := srv.ErrorCounts["resources"]
	srv.mu.Unlock()

	if cpu != 0.99 {
		t.Errorf("hostCPU = %v, want 0.99 (unchanged)", cpu)
	}
	if read {
		t.Error("ResourcesRead = true after an empty answer, want false: no value was applied")
	}
	if errs != 0 {
		t.Errorf("resources errors = %v, want 0: an empty answer and a no-sample window are the same answer, so neither records a type", errs)
	}
}

func TestRefreshResources_404_no_update(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Plex-Protocol", "1.0")
		w.WriteHeader(http.StatusNotFound)
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)
	srv.HostCPU = 0.11
	srv.HostMem = 0.22
	srv.refreshResources(t.Context())

	srv.mu.Lock()
	cpu := srv.HostCPU
	mem := srv.HostMem
	read := srv.ResourcesRead
	errs := srv.ErrorCounts["resources"]
	srv.mu.Unlock()

	if cpu != 0.11 {
		t.Errorf("hostCPU = %v, want 0.11 (unchanged after 404)", cpu)
	}
	if mem != 0.22 {
		t.Errorf("hostMem = %v, want 0.22 (unchanged after 404)", mem)
	}
	if read {
		t.Error("ResourcesRead = true after a 404, want false")
	}
	if errs != 0 {
		t.Errorf("resources errors = %v, want 0: a 404 Plex wrote on the route is a server without Plex Pass, not a failed read", errs)
	}
}

// A 404 records no type on these two reads whichever way it arrives: Plex's
// own says the server has no Plex Pass, and the markerless one of a proxy or
// a wrong PLEX_URL reaches an operator through updater_fetch and prefs_fetch,
// whose cadence is 15 minutes rather than this read's 5 seconds. A refused
// token still names the read, which is its only channel.
func TestRefreshStatistics_quiet_on_a_404_and_name_a_refused_token(t *testing.T) {
	for _, tc := range []struct {
		name    string
		fetch   string
		refresh func(*Server, context.Context)
		status  int
		marker  bool
		want    float64
	}{
		{"resources, a 404 no Plex server wrote", "resources", (*Server).refreshResources, http.StatusNotFound, false, 0},
		{"resources, a route Plex does not serve", "resources", (*Server).refreshResources, http.StatusNotFound, true, 0},
		{"resources, a token Plex refused", "resources", (*Server).refreshResources, http.StatusUnauthorized, true, 1},
		{"bandwidth, a 404 no Plex server wrote", "bandwidth", (*Server).refreshBandwidth, http.StatusNotFound, false, 0},
		{"bandwidth, a route Plex does not serve", "bandwidth", (*Server).refreshBandwidth, http.StatusNotFound, true, 0},
		{"bandwidth, a token Plex refused", "bandwidth", (*Server).refreshBandwidth, http.StatusUnauthorized, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.marker {
					w.Header().Set("X-Plex-Protocol", "1.0")
				}
				w.WriteHeader(tc.status)
			}))
			defer ts.Close()

			srv := New(newTestClient(t, ts))
			tc.refresh(srv, t.Context())

			srv.mu.Lock()
			defer srv.mu.Unlock()
			if n := srv.ErrorCounts[tc.fetch]; n != tc.want {
				t.Errorf("%s errors = %v, want %v", tc.fetch, n, tc.want)
			}
		})
	}
}

func TestRefreshBandwidth(t *testing.T) {
	tests := []struct {
		name         string
		json         string
		initAt       int
		wantTransmit float64
		wantErrors   float64
		wantLastAt   int
		wantRead     bool
	}{
		{
			name:         "accumulates_bytes",
			json:         `{"MediaContainer":{"StatisticsBandwidth":[{"bytes":100,"at":1000},{"bytes":200,"at":2000},{"bytes":300,"at":3000}]}}`,
			initAt:       1500,
			wantTransmit: 500,
			wantLastAt:   3000,
			wantRead:     true,
		},
		{
			name:         "404_no_update",
			json:         "",
			initAt:       42,
			wantTransmit: 999,
			wantErrors:   0,
			wantLastAt:   42,
			wantRead:     false,
		},
		{
			name:         "empty_stats",
			json:         `{"MediaContainer":{"StatisticsBandwidth":[]}}`,
			initAt:       100,
			wantTransmit: 0,
			wantErrors:   0,
			wantLastAt:   100,
			wantRead:     false,
		},
		{
			name:         "exact_boundary_not_counted",
			json:         `{"MediaContainer":{"StatisticsBandwidth":[{"bytes":100,"at":1000},{"bytes":200,"at":2000}]}}`,
			initAt:       1000,
			wantTransmit: 200,
			wantLastAt:   2000,
			wantRead:     true,
		},
		{
			name:         "all_old_entries_skipped",
			json:         `{"MediaContainer":{"StatisticsBandwidth":[{"bytes":100,"at":500},{"bytes":200,"at":1000}]}}`,
			initAt:       1000,
			wantTransmit: 0,
			wantLastAt:   1000,
			wantRead:     true,
		},
		{
			name:         "negative_inversion",
			json:         `{"MediaContainer":{"StatisticsBandwidth":[{"bytes":300,"at":3000},{"bytes":100,"at":1000},{"bytes":200,"at":2000}]}}`,
			initAt:       500,
			wantTransmit: 600,
			wantLastAt:   3000,
			wantRead:     true,
		},
		{
			name:         "duplicate_timestamps",
			json:         `{"MediaContainer":{"StatisticsBandwidth":[{"bytes":100,"at":2000},{"bytes":200,"at":2000},{"bytes":300,"at":3000}]}}`,
			initAt:       1000,
			wantTransmit: 600,
			wantLastAt:   3000,
			wantRead:     true,
		},
		{
			name:         "single_new_entry",
			json:         `{"MediaContainer":{"StatisticsBandwidth":[{"bytes":500,"at":5000}]}}`,
			initAt:       4000,
			wantTransmit: 500,
			wantLastAt:   5000,
			wantRead:     true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.json == "" || r.URL.Path != "/statistics/bandwidth" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				fmt.Fprint(w, tc.json)
			})
			ts := httptest.NewServer(handler)
			defer ts.Close()

			client := newTestClient(t, ts)
			srv := New(client)
			srv.LastBandwidthAt = tc.initAt
			if tc.json == "" {
				srv.TransmitBytes = 999
			}

			srv.refreshBandwidth(t.Context())

			srv.mu.Lock()
			transmit := srv.TransmitBytes
			lastAt := srv.LastBandwidthAt
			read := srv.BandwidthRead
			errs := srv.ErrorCounts["bandwidth"]
			srv.mu.Unlock()

			if transmit != tc.wantTransmit {
				t.Errorf("transmitBytes = %v, want %v", transmit, tc.wantTransmit)
			}
			if lastAt != tc.wantLastAt {
				t.Errorf("lastBandwidthAt = %d, want %d", lastAt, tc.wantLastAt)
			}
			if read != tc.wantRead {
				t.Errorf("BandwidthRead = %t, want %t", read, tc.wantRead)
			}
			if errs != tc.wantErrors {
				t.Errorf("bandwidth errors = %v, want %v", errs, tc.wantErrors)
			}
		})
	}
}

func TestRefresh_populates_server_state(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media/providers":
			fmt.Fprint(w, `{"MediaContainer":{
				"friendlyName":"TestPlex","machineIdentifier":"abc123","version":"1.40.0",
				"MediaProvider":[{"identifier":"com.plexapp.plugins.library","Feature":[
					{"type":"content","Directory":[
						{"title":"Movies","id":"1","type":"movie","durationTotal":1000,"storageTotal":2000},
						{"title":"TV Shows","id":"2","type":"show","durationTotal":3000,"storageTotal":4000},
						{"title":"Playlists","id":"3","type":"playlist","durationTotal":0,"storageTotal":0}
					]}
				]}]
			}}`)
		case "/":
			fmt.Fprint(w, `{"MediaContainer":{
				"friendlyName":"TestPlex","machineIdentifier":"abc123",
				"version":"1.40.0","platform":"Linux","platformVersion":"6.1",
				"myPlexSubscription":true,"transcoderActiveVideoSessions":2
			}}`)
		case "/statistics/resources":
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsResources":[
				{"hostCpuUtilization":50.0,"hostMemoryUtilization":70.0}
			]}}`)
		case "/statistics/bandwidth":
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsBandwidth":[]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)

	err := srv.Refresh(t.Context())
	if err != nil {
		t.Fatalf("refresh() error: %v", err)
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()

	if srv.Name != "TestPlex" {
		t.Errorf("name = %q, want TestPlex", srv.Name)
	}
	if srv.ID != "abc123" {
		t.Errorf("id = %q, want abc123", srv.ID)
	}
	if srv.Platform != "Linux" {
		t.Errorf("platform = %q, want Linux", srv.Platform)
	}
	if !srv.PlexPass {
		t.Error("plexPass = false, want true")
	}
	if srv.ActiveTranscodes != 2 {
		t.Errorf("activeTranscodes = %d, want 2", srv.ActiveTranscodes)
	}
	if len(srv.Libraries) != 2 {
		t.Errorf("libraries count = %d, want 2", len(srv.Libraries))
	}
}

func TestRefresh_preserves_item_counts(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media/providers":
			fmt.Fprint(w, `{"MediaContainer":{
				"friendlyName":"Plex","machineIdentifier":"id1","version":"1.0",
				"MediaProvider":[{"identifier":"com.plexapp.plugins.library","Feature":[
					{"type":"content","Directory":[
						{"title":"Movies","id":"1","type":"movie","durationTotal":100,"storageTotal":200}
					]}
				]}]
			}}`)
		case "/":
			fmt.Fprint(w, `{"MediaContainer":{
				"friendlyName":"Plex","machineIdentifier":"id1","version":"1.0",
				"platform":"Linux","platformVersion":"6.1"
			}}`)
		case "/statistics/resources":
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsResources":[]}}`)
		case "/statistics/bandwidth":
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsBandwidth":[]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)

	srv.Libraries = []library.Library{
		{ID: "1", Name: "Movies", Type: library.TypeMovie, ItemsCount: 500, ItemsKnown: true},
	}
	srv.LastItemsRefresh = time.Now()

	err := srv.Refresh(t.Context())
	if err != nil {
		t.Fatalf("refresh() error: %v", err)
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()

	if len(srv.Libraries) != 1 {
		t.Fatalf("libraries count = %d, want 1", len(srv.Libraries))
	}
	if srv.Libraries[0].ItemsCount != 500 {
		t.Errorf("ItemsCount = %d, want 500 (preserved)", srv.Libraries[0].ItemsCount)
	}
}

func TestRefresh_filters_non_library_providers(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media/providers":
			fmt.Fprint(w, `{"MediaContainer":{
				"friendlyName":"Plex","machineIdentifier":"id1","version":"1.0",
				"MediaProvider":[
					{"identifier":"com.plexapp.plugins.library","Feature":[
						{"type":"content","Directory":[
							{"title":"Movies","id":"1","type":"movie"}
						]},
						{"type":"timeline","Directory":[
							{"title":"Timeline","id":"99","type":"movie"}
						]}
					]},
					{"identifier":"tv.plex.provider.vod","Feature":[
						{"type":"content","Directory":[
							{"title":"VOD","id":"50","type":"movie"}
						]}
					]}
				]
			}}`)
		case "/":
			fmt.Fprint(w, `{"MediaContainer":{"friendlyName":"Plex","machineIdentifier":"id1","version":"1.0"}}`)
		case "/statistics/resources":
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsResources":[]}}`)
		case "/statistics/bandwidth":
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsBandwidth":[]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)

	err := srv.Refresh(t.Context())
	if err != nil {
		t.Fatalf("refresh() error: %v", err)
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()

	if len(srv.Libraries) != 1 {
		t.Errorf("libraries count = %d, want 1", len(srv.Libraries))
	}
}

func TestRefresh_provider_error_returns_error(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)

	err := srv.Refresh(t.Context())
	if err == nil {
		t.Fatal("refresh() should return error on provider failure")
	}
}

func TestRefresh_server_info_error_returns_error(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media/providers":
			fmt.Fprint(w, `{"MediaContainer":{
				"friendlyName":"Plex","machineIdentifier":"id1","version":"1.0",
				"MediaProvider":[{"identifier":"com.plexapp.plugins.library","Feature":[
					{"type":"content","Directory":[
						{"title":"Movies","id":"1","type":"movie"}
					]}
				]}]
			}}`)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)

	err := srv.Refresh(t.Context())
	if err == nil {
		t.Fatal("refresh() should return error when server info fetch fails")
	}
	if !strings.Contains(err.Error(), "fetching server info") {
		t.Errorf("error = %q, want to contain 'fetching server info'", err.Error())
	}
}

func TestRunRefreshLoop_cancels_cleanly(t *testing.T) {
	// Bubbled, which turns the negative timer assertion into a proof. The
	// synthetic clock only advances when every bubble goroutine is durably
	// blocked, so cancel() lands before the loop's 5s ticker can fire and
	// "zero refresh calls" is exact rather than a race the real clock usually
	// won. httptest.NewTestServer is what makes the bubble legal: it serves
	// over an in-memory net, where httptest.NewServer's accept goroutine
	// parks indefinitely on a real socket, never becomes durably blocked, and
	// so would freeze the bubble's clock.
	synctest.Test(t, func(t *testing.T) {
		var hits atomic.Int64
		ts := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusInternalServerError)
		}))

		// NewTestServer leaves Server.URL unset and its client routes every
		// request to the handler regardless of host, so this base URL is a
		// placeholder that is never dialed -- it only has to satisfy
		// plexapi's scheme+host check, and a loopback host keeps the
		// library's plaintext-to-a-remote-host warning out of test output.
		client := newTestClientAt(t, "http://127.0.0.1:32400", ts.Client())
		srv := New(client)

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { srv.RunRefreshLoop(ctx); close(done) }()

		// Cancel before the 5s ticker fires.
		cancel()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("runRefreshLoop did not exit after context cancel")
		}
		if n := hits.Load(); n != 0 {
			t.Errorf("expected 0 refresh calls before first tick, got %d", n)
		}
	})
}

func TestRecordError_known_type_increments(t *testing.T) {
	srv := New(&plex.Client{})
	srv.recordError("refresh")
	srv.recordError("refresh")
	srv.recordError("sessions_fetch")

	srv.mu.Lock()
	defer srv.mu.Unlock()

	if srv.ErrorCounts["refresh"] != 2 {
		t.Errorf("errorCounts[refresh] = %v, want 2", srv.ErrorCounts["refresh"])
	}
	if srv.ErrorCounts["sessions_fetch"] != 1 {
		t.Errorf("errorCounts[sessions_fetch] = %v, want 1", srv.ErrorCounts["sessions_fetch"])
	}
}

func TestRecordError_unknown_type_dropped(t *testing.T) {
	srv := New(&plex.Client{})
	srv.recordError("totally_unknown_type")

	srv.mu.Lock()
	defer srv.mu.Unlock()

	if _, ok := srv.ErrorCounts["totally_unknown_type"]; ok {
		t.Error("unknown error type should be silently dropped")
	}
}

func TestRecordError_nil_map_initialized(t *testing.T) {
	srv := &Server{Sessions: sessions.NewTracker()}
	srv.recordError("refresh")

	srv.mu.Lock()
	defer srv.mu.Unlock()

	if srv.ErrorCounts == nil {
		t.Fatal("errorCounts should be initialized")
	}
	if srv.ErrorCounts["refresh"] != 1 {
		t.Errorf("errorCounts[refresh] = %v, want 1", srv.ErrorCounts["refresh"])
	}
}

func TestSnapshot_boolean_conversions(t *testing.T) {
	srv := &Server{
		Name:              "Srv",
		ID:                "id1",
		Version:           "1.0",
		Platform:          "Linux",
		PlatformVersion:   "6.1",
		PlexPass:          true,
		HTTPReachable:     true,
		SessionsReachable: true,
		ResourcesRead:     true,
		BandwidthRead:     true,
		Sessions:          sessions.NewTracker(),
		ErrorCounts:       map[string]float64{"refresh": 3},
		Libraries: []library.Library{
			{ID: "1", Name: "Movies", Type: library.TypeMovie, ItemsCount: 10},
		},
	}

	snap := srv.snapshot()

	if snap.PlexPass != metrics.ValTrue {
		t.Errorf("plexPass = %q, want true", snap.PlexPass)
	}
	if snap.HTTPReachable != 1.0 {
		t.Errorf("httpReachable = %v, want 1.0", snap.HTTPReachable)
	}
	if snap.SessionsReachable != 1.0 {
		t.Errorf("sessionsReachable = %v, want 1.0", snap.SessionsReachable)
	}
	if !snap.ResourcesRead {
		t.Error("ResourcesRead = false, want true")
	}
	if !snap.BandwidthRead {
		t.Error("BandwidthRead = false, want true")
	}
	if snap.ErrorCounts["refresh"] != 3 {
		t.Errorf("errorCounts[refresh] = %v, want 3", snap.ErrorCounts["refresh"])
	}
	if len(snap.Libraries) != 1 || snap.Libraries[0].ID != "1" {
		t.Errorf("libraries not copied correctly")
	}
}

func TestSnapshot_false_booleans(t *testing.T) {
	srv := &Server{
		PlexPass:          false,
		HTTPReachable:     false,
		SessionsReachable: false,
		Sessions:          sessions.NewTracker(),
	}

	snap := srv.snapshot()

	if snap.PlexPass != metrics.ValFalse {
		t.Errorf("plexPass = %q, want false", snap.PlexPass)
	}
	if snap.HTTPReachable != 0.0 {
		t.Errorf("httpReachable = %v, want 0.0", snap.HTTPReachable)
	}
	if snap.SessionsReachable != 0.0 {
		t.Errorf("sessionsReachable = %v, want 0.0", snap.SessionsReachable)
	}
	if snap.ResourcesRead {
		t.Error("ResourcesRead = true, want false")
	}
	if snap.BandwidthRead {
		t.Error("BandwidthRead = true, want false")
	}
}

func TestRefreshBandwidth_accumulates_across_calls(t *testing.T) {
	callCount := 0
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/statistics/bandwidth" {
			callCount++
			if callCount == 1 {
				fmt.Fprint(w, `{"MediaContainer":{"StatisticsBandwidth":[
					{"bytes":100,"at":2000}
				]}}`)
			} else {
				fmt.Fprint(w, `{"MediaContainer":{"StatisticsBandwidth":[
					{"bytes":100,"at":2000},
					{"bytes":200,"at":3000}
				]}}`)
			}
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)
	srv.LastBandwidthAt = 1000

	srv.refreshBandwidth(t.Context())

	srv.mu.Lock()
	if srv.TransmitBytes != 100 {
		t.Errorf("after call 1: transmitBytes = %v, want 100", srv.TransmitBytes)
	}
	if srv.LastBandwidthAt != 2000 {
		t.Errorf("after call 1: lastBandwidthAt = %d, want 2000", srv.LastBandwidthAt)
	}
	srv.mu.Unlock()

	srv.refreshBandwidth(t.Context())

	srv.mu.Lock()
	if srv.TransmitBytes != 300 {
		t.Errorf("after call 2: transmitBytes = %v, want 300 (100 + 200)", srv.TransmitBytes)
	}
	if srv.LastBandwidthAt != 3000 {
		t.Errorf("after call 2: lastBandwidthAt = %d, want 3000", srv.LastBandwidthAt)
	}
	srv.mu.Unlock()
}

func TestRefresh_prevItems_preserves_known_counts_only(t *testing.T) {
	// A read count carries across a library-list rebuild, a zero one
	// included; an unread count stays unread rather than becoming a
	// published zero.
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media/providers":
			fmt.Fprint(w, `{"MediaContainer":{
				"friendlyName":"Plex","machineIdentifier":"id1","version":"1.0",
				"MediaProvider":[{"identifier":"com.plexapp.plugins.library","Feature":[
					{"type":"content","Directory":[
						{"title":"Movies","id":"1","type":"movie"},
						{"title":"TV","id":"2","type":"show"},
						{"title":"Music","id":"3","type":"artist"}
					]}
				]}]
			}}`)
		case "/":
			fmt.Fprint(w, `{"MediaContainer":{"friendlyName":"Plex","machineIdentifier":"id1","version":"1.0"}}`)
		case "/statistics/resources":
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsResources":[]}}`)
		case "/statistics/bandwidth":
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsBandwidth":[]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)

	srv.Libraries = []library.Library{
		{ID: "1", Name: "Movies", Type: library.TypeMovie, ItemsCount: 100, ItemsKnown: true},
		{ID: "2", Name: "TV", Type: library.TypeShow, ItemsCount: 0, ItemsKnown: true},
		{ID: "3", Name: "Music", Type: library.TypeArtist},
	}
	srv.LastItemsRefresh = time.Now()

	err := srv.Refresh(t.Context())
	if err != nil {
		t.Fatalf("refresh() error: %v", err)
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()

	if len(srv.Libraries) != 3 {
		t.Fatalf("libraries count = %d, want 3", len(srv.Libraries))
	}
	if got := srv.Libraries[0]; got.ItemsCount != 100 || !got.ItemsKnown {
		t.Errorf("Movies = (%d, known %t), want (100, known true)", got.ItemsCount, got.ItemsKnown)
	}
	if got := srv.Libraries[1]; got.ItemsCount != 0 || !got.ItemsKnown {
		t.Errorf("TV = (%d, known %t), want (0, known true) — a read zero must survive the rebuild",
			got.ItemsCount, got.ItemsKnown)
	}
	if got := srv.Libraries[2]; got.ItemsKnown {
		t.Errorf("Music = (%d, known %t), want known false for a count never read",
			got.ItemsCount, got.ItemsKnown)
	}
}

func TestRefresh_items_refresh_triggered_after_15_minutes(t *testing.T) {
	itemsRequested := false
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media/providers":
			fmt.Fprint(w, `{"MediaContainer":{
				"friendlyName":"Plex","machineIdentifier":"id1","version":"1.0",
				"MediaProvider":[{"identifier":"com.plexapp.plugins.library","Feature":[
					{"type":"content","Directory":[
						{"title":"Movies","id":"1","type":"movie"}
					]}
				]}]
			}}`)
		case "/":
			fmt.Fprint(w, `{"MediaContainer":{"friendlyName":"Plex","machineIdentifier":"id1","version":"1.0"}}`)
		case "/statistics/resources":
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsResources":[]}}`)
		case "/statistics/bandwidth":
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsBandwidth":[]}}`)
		default:
			if strings.HasPrefix(r.URL.Path, "/library/sections/") {
				itemsRequested = true
				fmt.Fprint(w, `{"MediaContainer":{"totalSize":42}}`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)
	srv.LastItemsRefresh = time.Now().Add(-20 * time.Minute)

	err := srv.Refresh(t.Context())
	if err != nil {
		t.Fatalf("refresh() error: %v", err)
	}

	if !itemsRequested {
		t.Error("items refresh should be triggered when lastItemsRefresh > 15 minutes ago")
	}
}

func TestRefresh_items_refresh_skipped_when_recent(t *testing.T) {
	itemsRequested := false
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/media/providers":
			fmt.Fprint(w, `{"MediaContainer":{
				"friendlyName":"Plex","machineIdentifier":"id1","version":"1.0",
				"MediaProvider":[{"identifier":"com.plexapp.plugins.library","Feature":[
					{"type":"content","Directory":[
						{"title":"Movies","id":"1","type":"movie"}
					]}
				]}]
			}}`)
		case "/":
			fmt.Fprint(w, `{"MediaContainer":{"friendlyName":"Plex","machineIdentifier":"id1","version":"1.0"}}`)
		case "/statistics/resources":
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsResources":[]}}`)
		case "/statistics/bandwidth":
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsBandwidth":[]}}`)
		default:
			if strings.HasPrefix(r.URL.Path, "/library/sections/") {
				itemsRequested = true
				fmt.Fprint(w, `{"MediaContainer":{"totalSize":42}}`)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)
	srv.LastItemsRefresh = time.Now().Add(-5 * time.Minute)

	err := srv.Refresh(t.Context())
	if err != nil {
		t.Fatalf("refresh() error: %v", err)
	}

	if itemsRequested {
		t.Error("items refresh should NOT be triggered when lastItemsRefresh < 15 minutes ago")
	}
}

// A Plex Pass fetch counts as a deadline miss only when the refresh deadline
// ran out under it, the case where its gauges keep serving old values.
func TestRefreshPlexPass_counts_deadline_misses(t *testing.T) {
	cases := []struct {
		name          string
		slowPath      string
		status        int
		marker        bool
		cancel        bool
		wantResources float64
		wantBandwidth float64
	}{
		{name: "resources past the deadline", slowPath: "/statistics/resources", wantResources: 1, wantBandwidth: 1},
		{name: "bandwidth past the deadline", slowPath: "/statistics/bandwidth", wantBandwidth: 1},
		{name: "no Plex Pass", status: http.StatusNotFound, marker: true},
		{name: "a server error", status: http.StatusInternalServerError},
		{name: "a shutdown is no deadline miss", slowPath: "/statistics/resources", cancel: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == tc.slowPath {
					<-r.Context().Done()
					return
				}
				if tc.status != 0 {
					if tc.marker {
						w.Header().Set("X-Plex-Protocol", "1.0")
					}
					w.WriteHeader(tc.status)
					return
				}
				switch r.URL.Path {
				case "/statistics/resources":
					fmt.Fprint(w, `{"MediaContainer":{"StatisticsResources":[]}}`)
				case "/statistics/bandwidth":
					fmt.Fprint(w, `{"MediaContainer":{"StatisticsBandwidth":[]}}`)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer ts.Close()
			srv := New(newTestClient(t, ts))

			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			if tc.cancel {
				cancel()
			}
			srv.refreshResources(ctx)
			srv.refreshBandwidth(ctx)

			for fetch, want := range map[string]float64{"resources": tc.wantResources, "bandwidth": tc.wantBandwidth} {
				got, ok := valueOf(t, srv, metrics.DescRefreshDeadlineExceeded, map[string]string{"fetch": fetch})
				if !ok {
					t.Errorf("no plex_refresh_deadline_exceeded_total{fetch=%q} sample", fetch)
				}
				if got != want {
					t.Errorf("plex_refresh_deadline_exceeded_total{fetch=%q} = %v, want %v", fetch, got, want)
				}
			}
		})
	}
}

// fakeRefreshPlex answers every request with status, or as a Plex server
// with no libraries while status is 200.
func fakeRefreshPlex(status *atomic.Int32) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s := int(status.Load()); s != http.StatusOK {
			w.WriteHeader(s)
			return
		}
		switch r.URL.Path {
		case "/media/providers":
			fmt.Fprint(w, `{"MediaContainer":{"friendlyName":"Plex","machineIdentifier":"id1","version":"1.0","MediaProvider":[]}}`)
		case "/":
			fmt.Fprint(w, `{"MediaContainer":{"friendlyName":"Plex","machineIdentifier":"id1","version":"1.0"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func TestRefreshTick_logs_a_standing_failure_once(t *testing.T) {
	logs := capture.Default(t)
	var status atomic.Int32
	status.Store(http.StatusUnauthorized)
	ts := httptest.NewServer(fakeRefreshPlex(&status))
	defer ts.Close()
	srv := New(newTestClient(t, ts))
	srv.Pace = nil

	for range 10 {
		srv.refreshTick(t.Context())
	}
	if got := logs.CountLevel(slog.LevelWarn, "refresh failed"); got != 1 {
		t.Errorf("WARN refresh failed logged %d times over 10 failing ticks, want 1", got)
	}
	if got, _ := valueOf(t, srv, metrics.DescErrors, map[string]string{"type": "refresh"}); got != 10 {
		t.Errorf("plex_exporter_errors_total{type=refresh} = %v, want 10", got)
	}

	status.Store(http.StatusNotFound)
	for range 3 {
		srv.refreshTick(t.Context())
	}
	if got := logs.CountLevel(slog.LevelWarn, "refresh failed"); got != 2 {
		t.Errorf("WARN refresh failed logged %d times after the error changed, want 2", got)
	}

	status.Store(http.StatusOK)
	srv.refreshTick(t.Context())
	srv.refreshTick(t.Context())
	if got := logs.CountLevel(slog.LevelInfo, "refresh recovered"); got != 1 {
		t.Errorf("INFO refresh recovered logged %d times, want 1", got)
	}
	if v, ok := logs.Attr("refresh recovered", "failed_for"); !ok || v.Kind() != slog.KindDuration {
		t.Errorf("refresh recovered failed_for = %v (present %v), want a duration", v, ok)
	}
	if got, _ := valueOf(t, srv, metrics.DescHTTPReachable, nil); got != 1 {
		t.Errorf("plex_http_reachable = %v after recovery, want 1", got)
	}
}

// A degraded start already logged the failure, so the refresh loop logs
// only its end, measured from the start.
func TestStartDegraded_seeds_the_outage(t *testing.T) {
	logs := capture.Default(t)
	var status atomic.Int32
	status.Store(http.StatusUnauthorized)
	ts := httptest.NewServer(fakeRefreshPlex(&status))
	defer ts.Close()
	srv := New(newTestClient(t, ts))
	srv.Pace = nil

	err := srv.Refresh(t.Context())
	if err == nil {
		t.Fatal("Setup: Refresh() error = nil against a server answering 401")
	}
	srv.StartDegraded(err)
	if got, ok := valueOf(t, srv, metrics.DescHTTPReachable, nil); !ok || got != 0 {
		t.Errorf("plex_http_reachable = %v (present %v) after a degraded start, want 0", got, ok)
	}
	srv.refreshTick(t.Context())
	if logs.Contains("refresh failed") {
		t.Errorf("the first tick re-logged the startup failure: %v", logs.Messages())
	}
	if got, _ := valueOf(t, srv, metrics.DescErrors, map[string]string{"type": "refresh"}); got != 2 {
		t.Errorf("plex_exporter_errors_total{type=refresh} = %v, want 2 (start and tick)", got)
	}

	status.Store(http.StatusOK)
	srv.refreshTick(t.Context())
	if got := logs.CountLevel(slog.LevelInfo, "refresh recovered"); got != 1 {
		t.Errorf("INFO refresh recovered logged %d times, want 1", got)
	}
}
