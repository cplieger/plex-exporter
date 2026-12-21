package server

import (
	"context"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/plex-exporter/internal/library"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plex-exporter/internal/plex"
	"github.com/cplieger/plex-exporter/internal/sessions"
	"github.com/cplieger/plexapi/v4"
	"github.com/cplieger/plexapi/v4/plextest"
)

const (
	providersRoute = "GET /media/providers?*"
	resourcesRoute = "GET /statistics/resources?*"
	bandwidthRoute = "GET /statistics/bandwidth?*"
)

var (
	noResources = plextest.Answer{Body: `{"MediaContainer":{"StatisticsResources":[]}}`}
	noBandwidth = plextest.Answer{Body: `{"MediaContainer":{"StatisticsBandwidth":[]}}`}
	unmarked404 = plextest.Answer{Status: http.StatusNotFound, Unmarked: true}
)

func libraryProviders(dirs string) plextest.Answer {
	return plextest.Answer{Body: `{"MediaContainer":{"friendlyName":"Plex","machineIdentifier":"id1","version":"1.0",
		"MediaProvider":[{"identifier":"com.plexapp.plugins.library","Feature":[{"type":"content","Directory":[` + dirs + `]}]}]}}`}
}

func requested(fp *fakePlex, method, path string) bool {
	return slices.ContainsFunc(fp.Requests(), func(line string) bool {
		target, ok := strings.CutPrefix(line, method+" ")
		target, _, _ = strings.Cut(target, "?")
		return ok && target == path
	})
}

func newRefreshPlex(t *testing.T, dirs string) *fakePlex {
	t.Helper()
	fp := newFakePlex(t)
	fp.Answer(providersRoute, libraryProviders(dirs))
	fp.Answer(resourcesRoute, noResources)
	fp.Answer(bandwidthRoute, noBandwidth)
	fp.unserved("GET /activities", "GET /updater/status", "GET /:/prefs")
	return fp
}

func TestRefreshResources_updates_host_metrics(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer(resourcesRoute, plextest.Answer{Body: `{"MediaContainer":{"StatisticsResources":[
		{"hostCpuUtilization":25.0,"hostMemoryUtilization":50.0},
		{"hostCpuUtilization":42.0,"hostMemoryUtilization":65.0}
	]}}`})
	srv := New(fp.client(t))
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
			fp := newFakePlex(t)
			fp.Answer(resourcesRoute, plextest.Answer{Body: `{"MediaContainer":{"StatisticsResources":[{"hostCpuUtilization":42,"hostMemoryUtilization":65}]}}`})
			srv := New(fp.client(t))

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
	fp := newFakePlex(t)
	fp.Answer(resourcesRoute, noResources)
	srv := New(fp.client(t))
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
	fp := newFakePlex(t)
	fp.unserved(resourcesRoute)
	srv := New(fp.client(t))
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
		fetch   metrics.ErrorType
		refresh func(*Server, context.Context)
		answer  plextest.Answer
		want    float64
	}{
		{"resources, a 404 no Plex server wrote", "resources", (*Server).refreshResources, unmarked404, 0},
		{"resources, a route Plex does not serve", "resources", (*Server).refreshResources, notServed, 0},
		{"resources, a token Plex refused", "resources", (*Server).refreshResources, plextest.Answer{Status: http.StatusUnauthorized}, 1},
		{"bandwidth, a 404 no Plex server wrote", "bandwidth", (*Server).refreshBandwidth, unmarked404, 0},
		{"bandwidth, a route Plex does not serve", "bandwidth", (*Server).refreshBandwidth, notServed, 0},
		{"bandwidth, a token Plex refused", "bandwidth", (*Server).refreshBandwidth, plextest.Answer{Status: http.StatusUnauthorized}, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fp := newFakePlex(t)
			fp.Answer("GET /statistics/"+string(tc.fetch)+"?*", tc.answer)
			srv := New(fp.client(t))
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
			fp := newFakePlex(t)
			srv := New(fp.client(t))
			srv.LastBandwidthAt = tc.initAt
			if tc.json == "" {
				fp.unserved(bandwidthRoute)
				srv.TransmitBytes = 999
			} else {
				fp.Answer(bandwidthRoute, plextest.Answer{Body: tc.json})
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
	fp := newRefreshPlex(t, "")
	fp.Answer(providersRoute, plextest.Answer{Body: `{"MediaContainer":{
		"friendlyName":"TestPlex","machineIdentifier":"abc123","version":"1.40.0",
		"MediaProvider":[{"identifier":"com.plexapp.plugins.library","Feature":[
			{"type":"content","Directory":[
				{"title":"Movies","id":"1","type":"movie","durationTotal":1000,"storageTotal":2000},
				{"title":"TV Shows","id":"2","type":"show","durationTotal":3000,"storageTotal":4000},
				{"title":"Playlists","id":"3","type":"playlist","durationTotal":0,"storageTotal":0}
			]}
		]}]
	}}`})
	fp.SetIdentity(&plexapi.ServerIdentity{
		FriendlyName: "TestPlex", MachineIdentifier: "abc123", Version: "1.40.0", Platform: "Linux", PlatformVersion: "6.1",
		MyPlexSubscription: true, TranscoderActiveVideoSessions: 2,
	})
	fp.Answer(resourcesRoute, plextest.Answer{Body: `{"MediaContainer":{"StatisticsResources":[
		{"hostCpuUtilization":50.0,"hostMemoryUtilization":70.0}
	]}}`})
	srv := New(fp.client(t))
	srv.Pace = nil
	srv.LastItemsRefresh = time.Now()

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
	fp := newRefreshPlex(t, `{"title":"Movies","id":"1","type":"movie","durationTotal":100,"storageTotal":200}`)
	srv := New(fp.client(t))
	srv.Pace = nil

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
	fp := newRefreshPlex(t, "")
	fp.Answer(providersRoute, plextest.Answer{Body: `{"MediaContainer":{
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
	}}`})
	srv := New(fp.client(t))
	srv.Pace = nil
	srv.LastItemsRefresh = time.Now()

	err := srv.Refresh(t.Context())
	if err != nil {
		t.Fatalf("refresh() error: %v", err)
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()

	if len(srv.Libraries) != 1 || srv.Libraries[0].ID != "1" || srv.Libraries[0].Name != "Movies" {
		t.Errorf("libraries = %+v, want only Movies (1): the timeline feature and the VOD provider are no libraries", srv.Libraries)
	}
}

func TestRefresh_provider_error_returns_error(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer(providersRoute, plextest.Answer{Status: http.StatusInternalServerError})
	srv := New(fp.client(t))

	err := srv.Refresh(t.Context())
	if err == nil {
		t.Fatal("refresh() should return error on provider failure")
	}
}

func TestRefresh_server_info_error_returns_error(t *testing.T) {
	fp := newRefreshPlex(t, `{"title":"Movies","id":"1","type":"movie"}`)
	fp.Answer("GET /", plextest.Answer{Status: http.StatusInternalServerError})
	srv := New(fp.client(t))

	err := srv.Refresh(t.Context())
	if err == nil {
		t.Fatal("refresh() should return error when server info fetch fails")
	}
	if !strings.Contains(err.Error(), "fetching server info") {
		t.Errorf("error = %q, want to contain 'fetching server info'", err.Error())
	}
}

func TestRunRefreshLoop_cancels_cleanly(t *testing.T) {
	// The loop is parked in its select before cancel(), so its 5s ticker
	// cannot fire first and "no request" is exact.
	synctest.Test(t, func(t *testing.T) {
		fp := newFakePlex(t)
		srv := New(fp.client(t))

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { srv.RunRefreshLoop(ctx); close(done) }()
		synctest.Wait()

		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("RunRefreshLoop did not exit after context cancel")
		}
		if got := fp.Requests(); len(got) != 0 {
			t.Errorf("requests before the first tick = %q, want none", got)
		}
	})
}

func TestRecordError_known_type_increments(t *testing.T) {
	srv := New(&plex.Client{})
	srv.recordError(metrics.ErrorRefresh)
	srv.recordError(metrics.ErrorRefresh)
	srv.recordError(metrics.ErrorSessionsFetch)

	srv.mu.Lock()
	defer srv.mu.Unlock()

	if srv.ErrorCounts[metrics.ErrorRefresh] != 2 {
		t.Errorf("errorCounts[refresh] = %v, want 2", srv.ErrorCounts[metrics.ErrorRefresh])
	}
	if srv.ErrorCounts[metrics.ErrorSessionsFetch] != 1 {
		t.Errorf("errorCounts[sessions_fetch] = %v, want 1", srv.ErrorCounts[metrics.ErrorSessionsFetch])
	}
}

func TestRecordError_nil_map_initialized(t *testing.T) {
	srv := &Server{Sessions: sessions.NewTracker()}
	srv.recordError(metrics.ErrorRefresh)

	srv.mu.Lock()
	defer srv.mu.Unlock()

	if srv.ErrorCounts == nil {
		t.Fatal("errorCounts should be initialized")
	}
	if srv.ErrorCounts[metrics.ErrorRefresh] != 1 {
		t.Errorf("errorCounts[refresh] = %v, want 1", srv.ErrorCounts[metrics.ErrorRefresh])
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
		ErrorCounts:       map[metrics.ErrorType]float64{metrics.ErrorRefresh: 3},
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
	fp := newFakePlex(t)
	fp.Queue(bandwidthRoute,
		plextest.Answer{Body: `{"MediaContainer":{"StatisticsBandwidth":[{"bytes":100,"at":2000}]}}`},
		plextest.Answer{Body: `{"MediaContainer":{"StatisticsBandwidth":[{"bytes":100,"at":2000},{"bytes":200,"at":3000}]}}`})
	srv := New(fp.client(t))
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
	fp := newRefreshPlex(t, `{"title":"Movies","id":"1","type":"movie"},{"title":"TV","id":"2","type":"show"},{"title":"Music","id":"3","type":"artist"}`)
	srv := New(fp.client(t))
	srv.Pace = nil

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

func TestRefresh_items_refresh_due_after_15_minutes(t *testing.T) {
	for _, tc := range []struct {
		name      string
		since     time.Duration
		count     float64
		listed    bool
		published bool
	}{
		{"read just over 15 minutes ago", 15*time.Minute + time.Nanosecond, 2, true, true},
		{"read 15 minutes ago", 15 * time.Minute, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fp := newRefreshPlex(t, `{"title":"Movies","id":"1","type":"movie"}`)
				fp.SetSections(plexapi.Section{Key: "1", Title: "Movies", Type: plexapi.SectionTypeMovie})
				fp.SetItems("1", movieRow(1, 10), movieRow(2, 10))
				srv := New(fp.client(t))
				srv.Pace = nil
				srv.LastItemsRefresh = time.Now().Add(-tc.since)

				if err := srv.Refresh(t.Context()); err != nil {
					t.Fatalf("refresh() error: %v", err)
				}

				srv.mu.Lock()
				libs := srv.Libraries
				srv.mu.Unlock()
				if len(libs) != 1 || libs[0].ID != "1" || libs[0].Name != "Movies" {
					t.Fatalf("libraries = %+v, want only Movies (1)", libs)
				}
				if listed := requested(fp, "GET", "/library/sections/1/all"); listed != tc.listed {
					t.Errorf("Movies item count read = %t, want %t", listed, tc.listed)
				}
				if got, published := libItemsGauge(t, srv, "Movies"); got != tc.count || published != tc.published {
					t.Errorf("plex_library_items{library=Movies} = %v (published %t), want %v (published %t)", got, published, tc.count, tc.published)
				}
			})
		})
	}
}

// A Plex Pass fetch counts as a deadline miss only when the refresh deadline
// ran out under it, the case where its gauges keep serving old values.
func TestRefreshPlexPass_counts_deadline_misses(t *testing.T) {
	cases := []struct {
		name          string
		slowPath      string
		answer        plextest.Answer
		wantResources float64
		wantBandwidth float64
		cancel        bool
	}{
		{name: "resources past the deadline", slowPath: "/statistics/resources", wantResources: 1, wantBandwidth: 1},
		{name: "bandwidth past the deadline", slowPath: "/statistics/bandwidth", wantBandwidth: 1},
		{name: "no Plex Pass", answer: notServed},
		{name: "a server error", answer: plextest.Answer{Status: http.StatusInternalServerError, Unmarked: true}},
		{name: "a shutdown is no deadline miss", slowPath: "/statistics/resources", cancel: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The bubble's clock moves only once every read is blocked, so the
			// budget ends at the held read and never under a slow runner.
			synctest.Test(t, func(t *testing.T) {
				fp := newFakePlex(t)
				resources, bandwidth := noResources, noBandwidth
				if tc.answer.Status != 0 {
					resources, bandwidth = tc.answer, tc.answer
				}
				fp.Answer(resourcesRoute, resources)
				fp.Answer(bandwidthRoute, bandwidth)
				if tc.slowPath != "" {
					want := context.DeadlineExceeded
					if tc.cancel {
						want = context.Canceled
					}
					hangUntil(t, fp, want, "GET "+tc.slowPath+"?*")
				}
				srv := New(fp.client(t))

				ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
				defer cancel()
				done := make(chan struct{})
				go func() {
					srv.refreshResources(ctx)
					srv.refreshBandwidth(ctx)
					close(done)
				}()
				if tc.cancel {
					synctest.Wait()
					cancel()
				}
				<-done

				if tc.slowPath != "" && !requested(fp, "GET", tc.slowPath) {
					t.Errorf("no request reached the held route %s", tc.slowPath)
				}
				if tc.cancel {
					srv.mu.Lock()
					resources, bandwidth := srv.ErrorCounts[metrics.ErrorResources], srv.ErrorCounts[metrics.ErrorBandwidth]
					srv.mu.Unlock()
					if resources != 0 || bandwidth != 0 {
						t.Errorf("resources and bandwidth errors = %v and %v, want 0: a shutdown during a held read is no failed read", resources, bandwidth)
					}
				}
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
		})
	}
}

func TestRefreshTick_logs_a_standing_failure_once(t *testing.T) {
	logs := capture.Default(t)
	fp := newRefreshPlex(t, "")
	fp.Answer(providersRoute, plextest.Answer{Status: http.StatusUnauthorized})
	srv := New(fp.client(t))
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

	fp.Answer(providersRoute, notServed)
	for range 3 {
		srv.refreshTick(t.Context())
	}
	if got := logs.CountLevel(slog.LevelWarn, "refresh failed"); got != 2 {
		t.Errorf("WARN refresh failed logged %d times after the error changed, want 2", got)
	}

	fp.Answer(providersRoute, libraryProviders(""))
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
	fp := newRefreshPlex(t, "")
	fp.Answer(providersRoute, plextest.Answer{Status: http.StatusUnauthorized})
	srv := New(fp.client(t))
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

	fp.Answer(providersRoute, libraryProviders(""))
	srv.refreshTick(t.Context())
	if got := logs.CountLevel(slog.LevelInfo, "refresh recovered"); got != 1 {
		t.Errorf("INFO refresh recovered logged %d times, want 1", got)
	}
}
