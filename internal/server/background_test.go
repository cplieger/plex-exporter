package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plex-exporter/internal/pacer"
	"github.com/cplieger/plexapi/v4"
	"github.com/cplieger/plexapi/v4/plextest"
)

var optionalRoutes = []string{
	resourcesRoute, bandwidthRoute, "GET /updater/status", "GET /:/prefs", "GET /library/sections", "GET /activities",
}

func newBackgroundPlex(t *testing.T, dirs string, markerless ...string) *fakePlex {
	t.Helper()
	fp := newRefreshPlex(t, dirs)
	for _, key := range markerless {
		fp.Answer(key, unmarked404)
	}
	return fp
}

var twoSections = []plexapi.Section{
	{Key: "1", Title: "Movies", Type: plexapi.SectionTypeMovie, ScannedAt: new(plexapi.FlexInt64(1700000000))},
	{Key: "2", Title: "TV", Type: plexapi.SectionTypeShow},
}

func TestRefreshSections_scan_time_absent_leaves_no_series(t *testing.T) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, movies, shows)
	fp.SetSections(twoSections...)
	srv.refreshSections(t.Context())
	got := series(t, srv, metrics.DescLastScan)
	if len(got) != 1 || got[0].labels["library_id"] != "1" || got[0].value != 1700000000 {
		t.Errorf("last_scan series = %+v, want only library 1 at 1700000000", got)
	}
}

// One process holds one answer to "is this a valid rating key": a section key
// library.Build refuses publishes no section series either, or a library_id
// appears on the scan and activity series and never on plex_library_items.
func TestRefreshSections_skips_a_key_the_library_refuses(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer("GET /library/sections", plextest.Answer{Body: `{"MediaContainer":{"Directory":[
		{"key":"0","title":"Zero","type":"movie","scannedAt":1700000001},
		{"key":"007","title":"Padded","type":"movie","scannedAt":1700000002},
		{"key":"abc","title":"Words","type":"show","scannedAt":1700000003},
		{"key":"1","title":"Movies","type":"movie","scannedAt":1700000000}]}}`})
	srv := newWalkServer(t, fp, movies, shows)
	srv.refreshSections(t.Context())
	got := series(t, srv, metrics.DescLastScan)
	if len(got) != 1 || got[0].labels["library_id"] != "1" {
		t.Errorf("last_scan series = %+v, want only library 1: 0, 007 and abc are keys plexapi refuses", got)
	}
	srv.mu.Lock()
	n := srv.ErrorCounts["library_items"]
	srv.mu.Unlock()
	if n != 3 {
		t.Errorf("library_items errors = %v, want one per refused section: a dropped library has no series to alert on", n)
	}
}

// What ended a read decides whether it counts, not when the check ran: a
// fault that answers as the caller's context ends must still reach
// PlexExporterRouteReadErrors or PlexExporterCollectionErrors, or an operator
// sees no sign of it.
func TestCallerEnded(t *testing.T) {
	live, liveCancel := context.WithCancel(t.Context())
	t.Cleanup(liveCancel)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, expiredCancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
	t.Cleanup(expiredCancel)
	budget, budgetCancel := context.WithTimeoutCause(t.Context(), -time.Second, errBackgroundBudget)
	t.Cleanup(budgetCancel)
	read := func(cause error) error { return fmt.Errorf("plex GET /updater/status: %w", cause) }
	for _, tc := range []struct {
		name  string
		outer context.Context
		err   error
		want  bool
	}{
		{"the read succeeded", expired, nil, false},
		{"the caller cancelled the refresh", cancelled, read(context.Canceled), true},
		{"the caller's context expired", expired, read(context.DeadlineExceeded), true},
		{"the read missed its own deadline", live, read(context.DeadlineExceeded), false},
		{"the background budget ended while the transport waited to retry", budget, read(context.DeadlineExceeded), false},
		{"Plex answered 500 as the caller's context ended", expired, read(&plexapi.StatusError{Code: 500, Path: "/updater/status"}), false},
		{"the body did not decode as the caller's context ended", expired, read(&json.SyntaxError{}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := callerEnded(tc.outer, tc.err); got != tc.want {
				t.Errorf("callerEnded(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// The caller's context ending mid-read is not a failed Plex read, so the
// by-type panel must not show a fault that did not happen.
func TestRefreshSections_ended_context_records_no_error(t *testing.T) {
	srv := newWalkServer(t, newFakePlex(t), movies)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	srv.refreshSections(ctx)
	srv.mu.Lock()
	n := srv.ErrorCounts["sections_fetch"]
	srv.mu.Unlock()
	if n != 0 {
		t.Errorf("sections_fetch errors = %v, want 0 on a context that ended", n)
	}
}

// The caller stays live while the read's own deadline expires.
func TestBackgroundReads_own_deadline_records_an_error(t *testing.T) {
	for _, tc := range []struct {
		read  func(*Server, context.Context)
		name  string
		route string
		typ   metrics.ErrorType
	}{
		{(*Server).refreshSections, "sections", "GET /library/sections", metrics.ErrorSectionsFetch},
		{(*Server).refreshActivities, "activities", "GET /activities", metrics.ErrorActivitiesFetch},
		{(*Server).refreshUpdater, "updater", "GET /updater/status", metrics.ErrorUpdaterFetch},
		{(*Server).refreshPrefs, "prefs", "GET /:/prefs", metrics.ErrorPrefsFetch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fp := newFakePlex(t)
				srv := newWalkServer(t, fp, movies)
				hangUntil(t, fp, context.DeadlineExceeded, tc.route)
				start := time.Now()
				tc.read(srv, t.Context())
				method, path, _ := strings.Cut(tc.route, " ")
				if !requested(fp, method, path) {
					t.Fatalf("Setup: %s never reached Plex, so no deadline cut it", tc.route)
				}
				if took := time.Since(start); took != backgroundDeadline {
					t.Errorf("the read took %v, want its own %v deadline", took, backgroundDeadline)
				}
				srv.mu.Lock()
				n := srv.ErrorCounts[tc.typ]
				srv.mu.Unlock()
				if n != 1 {
					t.Errorf("%s errors = %v, want 1 on a read that missed its own deadline", tc.typ, n)
				}
			})
		})
	}
}

// Two activity types in one library and one server-wide task give three
// series; a library is counted once however many tasks it runs.
func TestRefreshActivities_maps_types_and_libraries(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer("GET /activities", plextest.Answer{Body: `{"MediaContainer":{"Activity":[
		{"uuid":"a","type":"library.update.section","progress":40,"Context":{"librarySectionID":"1"}},
		{"uuid":"b","type":"media.generate.credits","progress":-1,"Context":{"librarySectionID":1}},
		{"uuid":"c","type":"butler.optimize","progress":10},
		{"uuid":"d","type":"library.update.section","progress":20,"Context":{"librarySectionID":"1"}},
		{"uuid":"e","type":"media.generate.bif","Context":{"librarySectionID":"2"}},
		{"uuid":"f","type":"library.update.section","progress":7000,"Context":{"librarySectionID":"2"}}]}}`})
	srv := newWalkServer(t, fp, movies, shows)
	fp.SetSections(twoSections...)
	srv.refreshSections(t.Context())
	srv.refreshActivities(t.Context())

	want := map[string]float64{"scan/1": 0.4, "analysis/1": -1, "maintenance/": 0.1}
	got := map[string]float64{}
	for _, s := range series(t, srv, metrics.DescActivityProgress) {
		got[s.labels["activity_type"]+"/"+s.labels["library_id"]] = s.value
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("activity series = %v, want %v (absent progress and 7000%% dropped)", got, want)
	}
}

// Every due clock is unset on the startup pass, so the four reads rank by
// inverse cadence and /activities (30s) comes before /library/sections (60s).
// An activity published without its library labels reads as a server-wide
// task (docs/metrics.md), so one naming a section the list cannot resolve
// yet is dropped while a task naming no library publishes.
func TestRefreshBackground_cold_start_drops_the_unresolved_library_task(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer("GET /activities", plextest.Answer{Body: `{"MediaContainer":{"Activity":[
		{"uuid":"a","type":"library.update.section","progress":40,"Context":{"librarySectionID":"1"}},
		{"uuid":"b","type":"butler.optimize","progress":10}]}}`})
	fp.unserved("GET /updater/status", "GET /:/prefs")
	srv := newWalkServer(t, fp, movies, shows)
	fp.SetSections(twoSections...)
	srv.refreshBackground(t.Context())
	got := series(t, srv, metrics.DescActivityProgress)
	if len(got) != 1 || got[0].labels["activity_type"] != "maintenance" || got[0].labels["library_id"] != "" {
		t.Errorf("activity series on the startup pass = %+v, want only the task that names no library", got)
	}
	// The activities read answered, so its own clock is stamped and the scan
	// publishes on the next due read, which has the sections answer.
	srv.mu.Lock()
	srv.background.lastActivities = time.Now().Add(-activitiesInterval)
	srv.mu.Unlock()
	srv.refreshBackground(t.Context())
	if n := len(series(t, srv, metrics.DescActivityProgress)); n != 2 {
		t.Errorf("activity series on the next due read = %d, want 2: the scan is labelled once the sections answer arrives", n)
	}
	scan, ok := valueOf(t, srv, metrics.DescActivityProgress, map[string]string{"activity_type": "scan", "library_type": "movie", "library_id": "1"})
	if !ok || scan != 0.4 {
		t.Errorf("scan progress labelled movie/1 on the next due read = %v (found %v), want 0.4", scan, ok)
	}
}

// A sections read that succeeds carrying no usable row leaves the list
// empty, so an activity naming a section has nothing to resolve against and
// the labels it would publish read as a server-wide task.
func TestRefreshBackground_publishes_no_task_the_section_list_cannot_resolve(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sections string
	}{
		{"a 200 carrying no rows", `{"MediaContainer":{}}`},
		{"a 200 whose section key is not canonical", `{"MediaContainer":{"Directory":[
			{"key":"/library/sections/1","title":"Movies","type":"movie"}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fp := newFakePlex(t)
			fp.Answer("GET /library/sections", plextest.Answer{Body: tc.sections})
			fp.Answer("GET /activities", plextest.Answer{Body: `{"MediaContainer":{"Activity":[
				{"uuid":"a","type":"library.update.section","progress":40,"Context":{"librarySectionID":"1"}},
				{"uuid":"b","type":"butler.optimize","progress":10}]}}`})
			fp.unserved("GET /updater/status", "GET /:/prefs")
			srv := newWalkServer(t, fp, movies, shows)
			for pass := 1; pass <= 2; pass++ {
				srv.refreshBackground(t.Context())
				// The task naming no library proves the activities read
				// published; only the unresolved one may be missing.
				if got := series(t, srv, metrics.DescActivityProgress); len(got) != 1 || got[0].labels["library_id"] != "" {
					t.Errorf("activity series on pass %d = %+v, want only the task naming no library: an unresolved section publishes no task", pass, got)
				}
				// The startup pass reads activities before sections, so the
				// second pass reads them again against the sections answer.
				srv.mu.Lock()
				srv.background.lastActivities = time.Now().Add(-activitiesInterval)
				srv.mu.Unlock()
			}
			reads := map[string]int{}
			for _, line := range fp.Requests() {
				reads[line]++
			}
			if reads["GET /library/sections"] != 1 || reads["GET /activities"] != 2 {
				t.Errorf("reads = %v, want the sections answer once and activities on both passes", reads)
			}
			if n := srv.ErrorCounts["sections_fetch"]; n != 0 {
				t.Errorf("sections_fetch errors = %v, want 0: the sections answer was read and held no usable row", n)
			}
		})
	}
}

func TestRefreshActivities_failed_reads_stop_publishing_the_last_answer(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer("GET /activities", plextest.Answer{Body: `{"MediaContainer":{"Activity":[
		{"uuid":"a","type":"library.update.section","progress":40,"Context":{"librarySectionID":"1"}}]}}`})
	srv := newWalkServer(t, fp, movies, shows)
	fp.SetSections(twoSections...)
	srv.refreshSections(t.Context())
	srv.refreshActivities(t.Context())
	if got := series(t, srv, metrics.DescActivityProgress); len(got) != 1 {
		t.Fatalf("Setup: activity series after a good read = %d, want 1", len(got))
	}

	fp.Answer("GET /activities", notServed)
	srv.refreshActivities(t.Context())
	if got := series(t, srv, metrics.DescActivityProgress); len(got) != 1 {
		t.Errorf("activity series after one failed read = %d, want 1: one miss is tolerated", len(got))
	}

	srv.mu.Lock()
	srv.background.activitiesAt = time.Now().Add(-activitiesStaleAfter - time.Second)
	srv.mu.Unlock()
	srv.refreshActivities(t.Context())
	if got := series(t, srv, metrics.DescActivityProgress); len(got) != 0 {
		t.Errorf("activity series once the last good read is %v old = %v, want none", activitiesStaleAfter, got)
	}
	if n := srv.ErrorCounts["activities_fetch"]; n != 2 {
		t.Errorf("activities_fetch errors = %v, want 2", n)
	}
}

// The same guard as the other three reads: a context the caller ended is not
// a failed read. TestRefresh_survives_a_failing_or_hanging_activities_read
// holds the other half, that a hang past the read's own deadline counts.
func TestRefreshActivities_ended_context_records_no_error(t *testing.T) {
	srv := newWalkServer(t, newFakePlex(t), movies)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	srv.refreshActivities(ctx)
	srv.mu.Lock()
	n := srv.ErrorCounts["activities_fetch"]
	srv.mu.Unlock()
	if n != 0 {
		t.Errorf("activities_fetch errors = %v, want 0 on a context that ended", n)
	}
}

func TestRefreshActivities_hostile_answer_stays_bounded(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	// One task names a known section, so the bounds hold over a read that
	// publishes.
	acts := []string{fmt.Sprintf(`{"uuid":"known","type":"library.update.section","title":%q,"progress":50,"Context":{"librarySectionID":"1"}}`, strings.Repeat("t", 10_000))}
	for i := range 1000 {
		acts = append(acts, fmt.Sprintf(`{"uuid":"%d","type":%q,"title":%q,"progress":%d,"Context":{"librarySectionID":"%d"}}`,
			i, strings.Repeat("x", r.IntN(40)), strings.Repeat("t", 10_000), r.IntN(100), r.IntN(1_000_000)))
	}
	fp := newFakePlex(t)
	fp.Answer("GET /activities", plextest.Answer{Body: `{"MediaContainer":{"Activity":[` + strings.Join(acts, ",") + `]}}`})
	srv := newWalkServer(t, fp, movies, shows)
	fp.SetSections(twoSections...)
	srv.refreshSections(t.Context())
	srv.refreshActivities(t.Context())
	got := series(t, srv, metrics.DescActivityProgress)
	if v, ok := valueOf(t, srv, metrics.DescActivityProgress, map[string]string{"activity_type": "scan", "library_id": "1"}); !ok || v != 0.5 {
		t.Errorf("scan progress of library 1 = %v (present %v), want 0.5 from the one task naming a known section", v, ok)
	}
	if limit := 6 * (2 + 1); len(got) > limit {
		t.Errorf("activity series = %d, want at most %d", len(got), limit)
	}
	for _, s := range got {
		for k, v := range s.labels {
			if strings.Contains(v, "tttt") {
				t.Errorf("label %s carries an activity title", k)
			}
		}
	}
}

// The background reads never fail a refresh: a 404 and a hang on
// /activities leave the refresh, and so plex_http_reachable, healthy.
func TestRefresh_survives_a_failing_or_hanging_activities_read(t *testing.T) {
	for _, hang := range []bool{false, true} {
		t.Run(fmt.Sprintf("hang=%v", hang), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fp := newBackgroundPlex(t, "")
				fp.SetSections(plexapi.Section{Key: "1", Title: "Movies", Type: plexapi.SectionTypeMovie})
				if hang {
					hangUntil(t, fp, context.DeadlineExceeded, "GET /activities")
				} else {
					fp.Answer("GET /activities", unmarked404)
				}
				srv := New(fp.client(t))
				srv.Pace = nil
				start := time.Now()
				if err := srv.Refresh(t.Context()); err != nil {
					t.Fatalf("Refresh() error = %v, want nil", err)
				}
				// In the bubble only a held read moves the clock.
				want := time.Duration(0)
				if hang {
					want = 10 * time.Second
				}
				if took := time.Since(start); took != want {
					t.Errorf("Refresh took %v, want %v", took, want)
				}
				if !requested(fp, "GET", "/activities") {
					t.Fatal("Refresh never read /activities")
				}
				srv.mu.Lock()
				n := srv.ErrorCounts["activities_fetch"]
				srv.mu.Unlock()
				if n != 1 {
					t.Errorf("activities_fetch errors = %v, want 1", n)
				}
			})
		})
	}
}

func TestDecideUpdate(t *testing.T) {
	const running = "1.40.2.8395-c67dce28e"
	rel := func(version, state string) plexapi.UpdateRelease {
		return plexapi.UpdateRelease{Version: version, State: state}
	}
	checked := new(plexapi.FlexInt64(1_700_000_000))
	tests := []struct {
		name      string
		st        plexapi.UpdateStatus
		running   string
		known     bool
		available float64
		state     string
	}{
		{"no release", plexapi.UpdateStatus{CheckedAt: checked, Status: new(0)}, running, true, 0, "none"},
		{"available", plexapi.UpdateStatus{CheckedAt: checked, Status: new(0), Releases: []plexapi.UpdateRelease{rel("1.41", "available")}}, running, true, 1, "available"},
		{"notify", plexapi.UpdateStatus{CheckedAt: checked, Status: new(0), Releases: []plexapi.UpdateRelease{rel("1.41", "notify")}}, running, true, 1, "notify"},
		{"skipped is still behind", plexapi.UpdateStatus{CheckedAt: checked, Status: new(0), Releases: []plexapi.UpdateRelease{rel("1.41", "skipped")}}, running, true, 1, "skipped"},
		{"downloaded", plexapi.UpdateStatus{CheckedAt: checked, Status: new(0), Releases: []plexapi.UpdateRelease{rel("1.41", "downloaded")}}, running, true, 1, "downloaded"},
		{"done", plexapi.UpdateStatus{CheckedAt: checked, Status: new(0), Releases: []plexapi.UpdateRelease{rel("1.41", "done")}}, running, true, 0, "done"},
		{"running version listed", plexapi.UpdateStatus{CheckedAt: checked, Status: new(0), Releases: []plexapi.UpdateRelease{rel(running, "notify")}}, running, true, 0, "notify"},
		{"two releases, higher wins", plexapi.UpdateStatus{CheckedAt: checked, Status: new(0), Releases: []plexapi.UpdateRelease{rel(running, "notify"), rel("1.42", "available")}}, running, true, 1, "available"},
		{"unknown state", plexapi.UpdateStatus{CheckedAt: checked, Status: new(0), Releases: []plexapi.UpdateRelease{rel("1.41", "weird")}}, running, true, 0, "other"},
		{"updater error", plexapi.UpdateStatus{CheckedAt: checked, Status: new(3)}, running, false, 0, ""},
		{"never checked", plexapi.UpdateStatus{CheckedAt: new(plexapi.FlexInt64(0)), Status: new(0)}, running, false, 0, ""},
		{"running version unknown", plexapi.UpdateStatus{CheckedAt: checked, Status: new(0)}, "", false, 0, ""},
	}
	for _, tt := range tests {
		t.Run(strings.ReplaceAll(tt.name, " ", "_"), func(t *testing.T) {
			got := decideUpdate(&tt.st, tt.running)
			if got.known != tt.known || got.available != tt.available || got.state != tt.state {
				t.Errorf("decideUpdate(%s) = %+v, want known=%v available=%v state=%q", tt.name, got, tt.known, tt.available, tt.state)
			}
		})
	}
}

func TestRefreshUpdater_route_not_served_counts_no_error(t *testing.T) {
	fp := newFakePlex(t)
	fp.unserved("GET /updater/status")
	srv := newWalkServer(t, fp, movies)
	srv.refreshUpdater(t.Context())
	if got := fp.Requests(); !slices.Equal(got, []string{"GET /updater/status"}) {
		t.Fatalf("Setup: requests %q, want the one updater read", got)
	}
	srv.mu.Lock()
	n := srv.ErrorCounts["updater_fetch"]
	srv.mu.Unlock()
	if n != 0 || len(series(t, srv, metrics.DescUpdateAvailable)) != 0 {
		t.Errorf("updater 404: errors=%v series=%d, want 0 and 0", n, len(series(t, srv, metrics.DescUpdateAvailable)))
	}
}

// A 404 carrying no marker header is something other than Plex answering, so
// it is an operator fault the error counter must show, not a feature this
// server lacks.
func TestRefreshUpdater_markerless_not_found_records_an_error(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer("GET /updater/status", plextest.Answer{Status: http.StatusNotFound, Unmarked: true})
	srv := newWalkServer(t, fp, movies)
	srv.refreshUpdater(t.Context())
	srv.mu.Lock()
	n := srv.ErrorCounts["updater_fetch"]
	srv.mu.Unlock()
	if n != 1 {
		t.Errorf("updater_fetch errors = %v, want 1", n)
	}
	if got := series(t, srv, metrics.DescUpdateAvailable); len(got) != 0 {
		t.Errorf("update_available series = %+v, want none", got)
	}
}

// A read the caller's context ended never reached Plex, so it is not a
// failed read: counting it pages an operator for a server that answered
// nothing wrong.
func TestRefreshUpdater_ended_context_records_no_error(t *testing.T) {
	logs := capture.Default(t)
	srv := newWalkServer(t, newFakePlex(t), movies)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	srv.refreshUpdater(ctx)
	srv.mu.Lock()
	n := srv.ErrorCounts["updater_fetch"]
	srv.mu.Unlock()
	if n != 0 {
		t.Errorf("updater_fetch errors = %v, want 0 on a context that ended", n)
	}
	if got := logs.CountExact("update status unavailable"); got != 0 {
		t.Errorf("read-failed records = %d, want 0 on a context that ended", got)
	}
}

// A caller's context that ends during the update read must not withdraw the
// published update series: nothing failed, nothing newer was read, and the
// next read is updaterInterval away.
func TestRefreshUpdater_ended_context_keeps_the_published_state(t *testing.T) {
	srv := newWalkServer(t, newFakePlex(t), movies)
	srv.mu.Lock()
	srv.background.update = updateState{state: "available", checkedAt: 1700000000, available: 1, known: true}
	srv.mu.Unlock()
	if got := series(t, srv, metrics.DescUpdateAvailable); len(got) != 1 {
		t.Fatalf("Setup: update_available series = %d, want 1 published", len(got))
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	srv.refreshUpdater(ctx)
	if got := series(t, srv, metrics.DescUpdateAvailable); len(got) != 1 || got[0].value != 1 {
		t.Errorf("update_available series = %+v after a read the caller ended, want the published 1 kept", got)
	}
	if got := series(t, srv, metrics.DescUpdateChecked); len(got) != 1 {
		t.Errorf("update_checked series = %d after a read the caller ended, want 1 kept", len(got))
	}
}

// Same operator fault as the markerless 404: an answer with no MediaContainer
// is a non-Plex origin or a wrong base URL, and decoding it yields the same
// empty update status as a Plex answer holding none, so GetInto refuses it.
func TestRefreshUpdater_envelopeless_answer_records_an_error(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer("GET /updater/status", plextest.Answer{Body: `{}`})
	srv := newWalkServer(t, fp, movies)
	srv.refreshUpdater(t.Context())
	srv.mu.Lock()
	n := srv.ErrorCounts["updater_fetch"]
	srv.mu.Unlock()
	if got := series(t, srv, metrics.DescUpdateAvailable); n != 1 || len(got) != 0 {
		t.Errorf("envelopeless updater answer: errors=%v series=%d, want 1 and 0", n, len(got))
	}
}

func TestRefreshUpdater_publishes_the_decision(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer("GET /updater/status", plextest.Answer{Body: `{"MediaContainer":{"checkedAt":1700000000,"status":0,"Release":[{"version":"1.42","state":"available","downloadURL":"https://example.invalid/?X-Plex-Token=secret"}]}}`})
	srv := newWalkServer(t, fp, movies)
	srv.Version = "1.40"
	srv.refreshUpdater(t.Context())
	if v, ok := valueOf(t, srv, metrics.DescUpdateAvailable, map[string]string{"state": "available"}); !ok || v != 1 {
		t.Errorf("update_available = %v (present %v), want 1", v, ok)
	}
	if v, _ := valueOf(t, srv, metrics.DescUpdateChecked, nil); v != 1700000000 {
		t.Errorf("update_checked = %v, want 1700000000", v)
	}
	body, _ := json.Marshal(series(t, srv, metrics.DescUpdateAvailable))
	if strings.Contains(string(body), "secret") {
		t.Error("an update series carries the download URL token")
	}
}

// The body a live server sends when no update is available: no Release
// element, plus fields the decoder does not model. The tile reads 0, Up to
// date.
func TestRefreshUpdater_no_update_available_reads_up_to_date(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer("GET /updater/status", plextest.Answer{Body: `{"MediaContainer":{"size":0,"canInstall":false,"checkedAt":1700000000,"status":0}}`})
	srv := newWalkServer(t, fp, movies)
	srv.Version = "1.40.2.8395-c67dce28e"
	srv.refreshUpdater(t.Context())
	if got := series(t, srv, metrics.DescUpdateAvailable); len(got) != 1 || got[0].value != 0 || got[0].labels["state"] != "none" {
		t.Errorf("update_available series = %+v, want one series state=none value 0", got)
	}
}

func prefsBody(enabled, interval string) string {
	return `{"MediaContainer":{"size":3,"Setting":[
		{"id":"FriendlyName","type":"text","value":"home"},
		{"id":"ScheduledLibraryUpdatesEnabled","type":"bool","default":false,"value":` + enabled + `},
		{"id":"ScheduledLibraryUpdateInterval","type":"int","default":3600,"value":` + interval + `,"enumValues":"900:every 15 minutes|86400:daily"}]}}`
}

func TestRefreshPrefs_publishes_the_scheduled_scan_interval(t *testing.T) {
	tests := []struct {
		name, body string
		want       float64
		present    bool
	}{
		{"on hourly", prefsBody("true", "3600"), 3600, true},
		{"on daily as strings", prefsBody(`"1"`, `"86400"`), 86400, true},
		{"off", prefsBody("false", "3600"), 0, false},
		{"unreadable flag", prefsBody(`"sometimes"`, "3600"), 0, false},
		{"unreadable interval", prefsBody("true", `"hourly"`), 0, false},
		{"zero interval", prefsBody("true", "0"), 0, false},
		{"settings missing", `{"MediaContainer":{"size":1,"Setting":[{"id":"FriendlyName","value":"home"}]}}`, 0, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fp := newFakePlex(t)
			fp.Answer("GET /:/prefs", plextest.Answer{Body: tt.body})
			srv := newWalkServer(t, fp, movies)
			srv.refreshPrefs(t.Context())
			v, ok := valueOf(t, srv, metrics.DescScanInterval, map[string]string{"server": "srv", "server_id": "mid"})
			if ok != tt.present || v != tt.want {
				t.Errorf("scan interval = %v (present %v), want %v (present %v)", v, ok, tt.want, tt.present)
			}
		})
	}
}

// One failed read must not drop the schedule, or PlexExporterLibraryScanOverdue
// would start its for: again; a schedule that cannot be read for longer
// stops being published.
func TestRefreshPrefs_failed_reads_stop_publishing_the_last_schedule(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer("GET /:/prefs", plextest.Answer{Body: prefsBody("true", "3600")})
	srv := newWalkServer(t, fp, movies)
	srv.refreshPrefs(t.Context())
	if got := series(t, srv, metrics.DescScanInterval); len(got) != 1 {
		t.Fatalf("Setup: scan interval series after a good read = %d, want 1", len(got))
	}

	fp.Answer("GET /:/prefs", plextest.Answer{Status: http.StatusInternalServerError})
	srv.refreshPrefs(t.Context())
	if got := series(t, srv, metrics.DescScanInterval); len(got) != 1 {
		t.Errorf("scan interval series after one failed read = %d, want 1", len(got))
	}

	srv.mu.Lock()
	srv.background.prefsAt = time.Now().Add(-prefsStaleAfter - time.Second)
	srv.mu.Unlock()
	if got := series(t, srv, metrics.DescScanInterval); len(got) != 0 {
		t.Errorf("scan interval series once the last good read is %v old = %v, want none", prefsStaleAfter, got)
	}
	srv.mu.Lock()
	n := srv.ErrorCounts["prefs_fetch"]
	srv.mu.Unlock()
	if n != 1 {
		t.Errorf("prefs_fetch errors = %v, want 1", n)
	}
}

// FlexBool accepts a JSON null and reads it as a valid false, so a null
// ScheduledLibraryUpdatesEnabled is periodic scanning off rather than an
// answer this cannot act on.
func TestRefreshPrefs_a_null_scan_flag_reads_as_scanning_off(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer("GET /:/prefs", plextest.Answer{Body: prefsBody("null", "3600")})
	srv := newWalkServer(t, fp, movies)
	srv.refreshPrefs(t.Context())
	if got := series(t, srv, metrics.DescScanInterval); len(got) != 0 {
		t.Errorf("scan interval series = %+v, want none", got)
	}
	srv.mu.Lock()
	n := srv.ErrorCounts["prefs_fetch"]
	srv.mu.Unlock()
	if n != 0 {
		t.Errorf("prefs_fetch errors = %v, want 0", n)
	}
	if v, ok := valueOf(t, srv, metrics.DescScanScheduleUnknown, nil); !ok || v != 0 {
		t.Errorf("scan schedule unknown = %v (present %v), want 0: scanning off is a known schedule", v, ok)
	}
}

// PlexExporterLibraryScanOverdue joins on the scan-interval series, so that
// series must still publish when PlexExporterRouteReadErrors reaches an
// operator for the failing preferences read that withheld it. The constant
// and the rule file have no other link.
func TestPrefsStaleAfter_outlives_the_collection_errors_alert(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "alerts", "promql.yaml"))
	if err != nil {
		t.Fatalf("Setup: read alerts/promql.yaml: %v", err)
	}
	rule := regexp.MustCompile(`(?s)- alert: PlexExporterRouteReadErrors\n.*?\[(\d+)m\]\)\s*\)\s*>= (\d+)\s*\n\s*for: (\d+)m`).FindStringSubmatch(string(raw))
	if rule == nil {
		t.Fatal("Setup: no PlexExporterRouteReadErrors increase window, threshold and for: in alerts/promql.yaml")
	}
	nums := make([]int, 3)
	for i, s := range rule[1:] {
		if nums[i], err = strconv.Atoi(s); err != nil {
			t.Fatalf("Setup: %q: %v", s, err)
		}
	}
	window, threshold, hold := time.Duration(nums[0])*time.Minute, nums[1], time.Duration(nums[2])*time.Minute
	if span := time.Duration(threshold-1) * prefsInterval; span > window {
		t.Fatalf("%d failed reads %v apart span %v, more than the rule's %v window", threshold, prefsInterval, span, window)
	}
	fire := time.Duration(threshold)*prefsInterval + hold
	if fire >= prefsStaleAfter {
		t.Errorf("the alert fires %v into a permanent fault and the schedule stops publishing after %v; want the schedule to outlive the alert", fire, prefsStaleAfter)
	}
}

// A settings read that keeps failing withdraws the scan-schedule pair and
// raises prefs_fetch, so PlexExporterScanScheduleUnknown must not be able to
// page for that fault: its wait outlasts the series.
func TestPrefsStaleAfter_withdraws_the_pair_before_the_schedule_rule_pages(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "alerts", "promql.yaml"))
	if err != nil {
		t.Fatalf("Setup: read alerts/promql.yaml: %v", err)
	}
	rule := regexp.MustCompile(`(?s)- alert: PlexExporterScanScheduleUnknown\n.*?\n\s*for: (\d+[mh])`).FindStringSubmatch(string(raw))
	if rule == nil {
		t.Fatal("Setup: no PlexExporterScanScheduleUnknown for: in alerts/promql.yaml")
	}
	pages, err := time.ParseDuration(rule[1])
	if err != nil {
		t.Fatalf("Setup: %q: %v", rule[1], err)
	}
	if pages <= prefsStaleAfter {
		t.Errorf("the schedule rule pages after %v and a failing read withdraws the pair after %v; want the series gone first, so prefs_fetch is what reports a failing read", pages, prefsStaleAfter)
	}
}

func TestRefreshBackground_reads_the_scan_schedule(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer("GET /:/prefs", plextest.Answer{Body: prefsBody("true", "21600")})
	fp.unserved("GET /activities", "GET /updater/status")
	srv := newWalkServer(t, fp, movies)
	srv.refreshBackground(t.Context())
	if v, ok := valueOf(t, srv, metrics.DescScanInterval, nil); !ok || v != 21600 {
		t.Errorf("scan interval after a background refresh = %v (present %v), want 21600", v, ok)
	}
}

// An unserved settings route is the third way the scan schedule becomes
// unknown and the only one that moves no error counter, so the condition
// gauge is the whole of what an operator can alert on for it.
func TestRefreshPrefs_unserved_route_reports_an_unknown_schedule(t *testing.T) {
	fp := newFakePlex(t)
	fp.unserved("GET /:/prefs")
	srv := newWalkServer(t, fp, movies)
	srv.refreshPrefs(t.Context())
	if v, ok := valueOf(t, srv, metrics.DescScanScheduleUnknown, nil); !ok || v != 1 {
		t.Errorf("scan schedule unknown after an unserved /:/prefs = %v (present %v), want 1", v, ok)
	}
	srv.mu.Lock()
	n := srv.ErrorCounts["prefs_fetch"]
	srv.mu.Unlock()
	if got := series(t, srv, metrics.DescScanInterval); n != 0 || len(got) != 0 {
		t.Errorf("unserved /:/prefs: errors=%v interval series=%d, want 0 and 0", n, len(got))
	}
}

// Same operator fault as on the updater route: a markerless 404 on /:/prefs
// did not come from Plex.
func TestRefreshPrefs_markerless_not_found_records_an_error(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer("GET /:/prefs", plextest.Answer{Status: http.StatusNotFound, Unmarked: true})
	srv := newWalkServer(t, fp, movies)
	srv.refreshPrefs(t.Context())
	srv.mu.Lock()
	n := srv.ErrorCounts["prefs_fetch"]
	srv.mu.Unlock()
	if got := series(t, srv, metrics.DescScanInterval); n != 1 || len(got) != 0 {
		t.Errorf("markerless prefs 404: errors=%v series=%d, want 1 and 0", n, len(got))
	}
}

// The same ended context on the preferences read, whose type sits on the
// same fast counting rule as the updater's.
func TestRefreshPrefs_ended_context_records_no_error(t *testing.T) {
	logs := capture.Default(t)
	fp := newFakePlex(t)
	fp.Answer("GET /:/prefs", plextest.Answer{Body: prefsBody("true", "21600")})
	srv := newWalkServer(t, fp, movies)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	srv.refreshPrefs(ctx)
	srv.mu.Lock()
	n := srv.ErrorCounts["prefs_fetch"]
	srv.mu.Unlock()
	if got := series(t, srv, metrics.DescScanInterval); n != 0 || len(got) != 0 {
		t.Errorf("prefs read on a context that ended: errors=%v series=%d, want 0 and 0", n, len(got))
	}
	if got := logs.CountExact("server preferences unavailable"); got != 0 {
		t.Errorf("read-failed records = %d, want 0 on a context that ended", got)
	}
}

// An answer carrying no MediaContainer is what a wrong base URL or a non-Plex
// origin sends; decoding it yields the same zero settings as a Plex answer
// holding nothing, so GetInto refuses it and the read counts as failed.
func TestRefreshPrefs_envelopeless_answer_records_an_error(t *testing.T) {
	// The count alone reaches 1 through either arm, so the read's failure is
	// asserted by the arm that only GetInto's envelope refusal can take.
	logs := capture.Default(t)
	fp := newFakePlex(t)
	fp.Answer("GET /:/prefs", plextest.Answer{Body: `{}`})
	srv := newWalkServer(t, fp, movies)
	srv.refreshPrefs(t.Context())
	srv.mu.Lock()
	n := srv.ErrorCounts["prefs_fetch"]
	srv.mu.Unlock()
	if got := series(t, srv, metrics.DescScanInterval); n != 1 || len(got) != 0 {
		t.Errorf("envelopeless prefs answer: errors=%v series=%d, want 1 and 0", n, len(got))
	}
	if got := logs.CountExact("server preferences unavailable"); got != 1 {
		t.Errorf("read-failed records = %d, want 1 on an answer carrying no envelope", got)
	}
	if got := logs.CountExact("server preferences named no usable scan schedule"); got != 0 {
		t.Errorf("schedule-unusable records = %d, want 0: the answer never reached the schedule check", got)
	}
}

// An envelope with rows is a complete answer to GetInto, so an answer whose
// settings do not include ScheduledLibraryUpdatesEnabled reaches here. Nothing
// distinguishes a Plex omitting the row from a proxy serving a trimmed settings
// list, so the read is stamped with no interval: the series goes on the next
// scrape with no earlier interval carried, and no error label moves.
func TestRefreshPrefs_answer_naming_no_schedule_stays_quiet(t *testing.T) {
	logs := capture.Default(t)
	fp := newFakePlex(t)
	fp.Answer("GET /:/prefs", plextest.Answer{Body: `{"MediaContainer":{"size":1,"Setting":[{"id":"FriendlyName","type":"text","value":"home"}]}}`})
	srv := newWalkServer(t, fp, movies)
	// A live earlier read, inside prefsStaleAfter, is what the series would be
	// published from if this answer did not stamp one of its own.
	seeded := time.Now().Add(-prefsInterval)
	srv.mu.Lock()
	srv.background.scanInterval, srv.background.prefsAt = time.Hour, seeded
	srv.mu.Unlock()
	srv.refreshPrefs(t.Context())
	srv.mu.Lock()
	n := srv.ErrorCounts["prefs_fetch"]
	interval, at := srv.background.scanInterval, srv.background.prefsAt
	srv.mu.Unlock()
	if got := series(t, srv, metrics.DescScanInterval); n != 0 || len(got) != 0 {
		t.Errorf("prefs answer naming no schedule: errors=%v series=%d, want 0 and 0", n, len(got))
	}
	if interval != 0 {
		t.Errorf("scanInterval = %v, want 0: this answer carries no earlier interval", interval)
	}
	if !at.After(seeded) {
		t.Error("prefsAt did not advance, so the earlier interval keeps publishing for prefsStaleAfter")
	}
	if got := logs.CountExact("server preferences named no usable scan schedule"); got != 0 {
		t.Errorf("schedule-unusable records = %d, want 0: an absent setting is not an unusable one", got)
	}
	if got := logs.CountLevel(slog.LevelWarn, "server preferences name no scan schedule"); got != 1 {
		t.Errorf("records at warn = %d, want 1: the earlier answer named a schedule this one lost", got)
	}
}

// A schedule this exporter has never read is Plex's own configuration, and a
// warning every 15m about it names nothing an operator can change.
// PlexExporterScanScheduleUnknown fires on the same transition.
func TestRefreshPrefs_a_schedule_never_named_is_not_warned_about(t *testing.T) {
	logs := capture.Default(t)
	fp := newFakePlex(t)
	fp.Answer("GET /:/prefs", plextest.Answer{Body: `{"MediaContainer":{"size":1,"Setting":[{"id":"FriendlyName","type":"text","value":"home"}]}}`})
	srv := newWalkServer(t, fp, movies)
	srv.refreshPrefs(t.Context())
	if v, ok := valueOf(t, srv, metrics.DescScanScheduleUnknown, nil); !ok || v != 1 {
		t.Fatalf("Setup: scan schedule unknown = %v (present %v), want 1", v, ok)
	}
	if got := logs.CountLevel(slog.LevelWarn, "server preferences name no scan schedule"); got != 0 {
		t.Errorf("records at warn = %d, want 0: no earlier answer named a schedule to lose", got)
	}
	if got := logs.CountLevel(slog.LevelDebug, "server preferences name no scan schedule"); got != 1 {
		t.Errorf("records at debug = %d, want the state recorded once", got)
	}
}

// The settings read runs every 15m, so an unknown schedule that keeps being
// unknown would log forever; only its loss is the fault.
func TestRefreshPrefs_a_lost_schedule_is_warned_about_once(t *testing.T) {
	logs := capture.Default(t)
	fp := newFakePlex(t)
	fp.Answer("GET /:/prefs", plextest.Answer{Body: prefsBody("true", "3600")})
	srv := newWalkServer(t, fp, movies)
	srv.refreshPrefs(t.Context())
	if v, ok := valueOf(t, srv, metrics.DescScanScheduleUnknown, nil); !ok || v != 0 {
		t.Fatalf("Setup: scan schedule unknown = %v (present %v), want 0", v, ok)
	}
	fp.Answer("GET /:/prefs", plextest.Answer{Body: `{"MediaContainer":{"size":1,"Setting":[{"id":"FriendlyName","type":"text","value":"home"}]}}`})
	srv.refreshPrefs(t.Context())
	srv.refreshPrefs(t.Context())
	if got := logs.CountLevel(slog.LevelWarn, "server preferences name no scan schedule"); got != 1 {
		t.Errorf("records at warn = %d over two unknown reads, want 1 for the read that lost the schedule", got)
	}
}

// The unknown-schedule state is its own series because the two causes read
// identically: a Plex omitting the row and a proxy serving a trimmed settings
// list. Neither publishes an interval, so without this series the overdue
// rule is disarmed with nothing an operator can alert on.
func TestRefreshPrefs_publishes_whether_the_scan_schedule_is_unknown(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer("GET /:/prefs", plextest.Answer{Body: `{"MediaContainer":{"size":1,"Setting":[{"id":"FriendlyName","type":"text","value":"home"}]}}`})
	srv := newWalkServer(t, fp, movies)
	if _, ok := valueOf(t, srv, metrics.DescScanScheduleUnknown, nil); ok {
		t.Error("scan schedule unknown is published before any settings answer, want it absent as the interval is")
	}
	srv.refreshPrefs(t.Context())
	if v, ok := valueOf(t, srv, metrics.DescScanScheduleUnknown, nil); !ok || v != 1 {
		t.Errorf("after an answer naming no schedule = %v (present %v), want 1", v, ok)
	}
	fp.Answer("GET /:/prefs", plextest.Answer{Body: prefsBody("true", "3600")})
	srv.refreshPrefs(t.Context())
	if v, ok := valueOf(t, srv, metrics.DescScanScheduleUnknown, nil); !ok || v != 0 {
		t.Errorf("after a read naming a schedule = %v (present %v), want 0", v, ok)
	}
}

// The gauge and the interval are one settings answer's two halves, so an
// answer too old to publish an interval must not keep publishing a verdict
// either: the rule would name a lost schedule while prefs_fetch names the
// read that is actually failing.
func TestRefreshPrefs_an_aged_out_answer_withdraws_the_unknown_verdict(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer("GET /:/prefs", plextest.Answer{Body: `{"MediaContainer":{"size":1,"Setting":[{"id":"FriendlyName","type":"text","value":"home"}]}}`})
	srv := newWalkServer(t, fp, movies)
	srv.refreshPrefs(t.Context())
	if v, ok := valueOf(t, srv, metrics.DescScanScheduleUnknown, nil); !ok || v != 1 {
		t.Fatalf("Setup: scan schedule unknown = %v (present %v), want 1", v, ok)
	}
	srv.mu.Lock()
	srv.background.prefsAt = time.Now().Add(-prefsStaleAfter - time.Second)
	srv.mu.Unlock()
	if v, ok := valueOf(t, srv, metrics.DescScanScheduleUnknown, nil); ok {
		t.Errorf("scan schedule unknown = %v once the last settings answer is older than %v, want it withdrawn with its interval", v, prefsStaleAfter)
	}
}

// An answer that names the schedule setting and no usable interval is one this
// cannot act on: publishing 0 for it would drop the series
// PlexExporterLibraryScanOverdue joins on, and publishing an interval the
// rule's threshold cannot be crossed at disables that rule silently.
// FlexInt reads null, "" and "0" into 0 and the whole int64 range without an
// error, so none of these may pass as the quiet "scanning is off" answer.
func TestRefreshPrefs_answer_naming_no_usable_schedule_records_an_error(t *testing.T) {
	const on = `{"id":"ScheduledLibraryUpdatesEnabled","value":true}`
	prefs := func(rows ...string) string {
		return `{"MediaContainer":{"Setting":[` + strings.Join(rows, ",") + `]}}`
	}
	for _, tc := range []struct {
		name  string
		prefs string
	}{
		{"no settings at all", `{"MediaContainer":{}}`},
		{"no interval row", prefs(on)},
		{"interval null", prefs(on, `{"id":"ScheduledLibraryUpdateInterval","value":null}`)},
		{"interval empty string", prefs(on, `{"id":"ScheduledLibraryUpdateInterval","value":""}`)},
		{"interval zero", prefs(on, `{"id":"ScheduledLibraryUpdateInterval","value":0}`)},
		{"interval quoted zero", prefs(on, `{"id":"ScheduledLibraryUpdateInterval","value":"0"}`)},
		{"interval negative", prefs(on, `{"id":"ScheduledLibraryUpdateInterval","value":-1}`)},
		{"interval unparseable", prefs(on, `{"id":"ScheduledLibraryUpdateInterval","value":"soon"}`)},
		{"interval above the ceiling", prefs(on, `{"id":"ScheduledLibraryUpdateInterval","value":604801}`)},
		{"interval overflowing a duration", prefs(on, `{"id":"ScheduledLibraryUpdateInterval","value":9300000000}`)},
		{"enabled flag in no accepted form", prefs(`{"id":"ScheduledLibraryUpdatesEnabled","value":"yes"}`, `{"id":"ScheduledLibraryUpdateInterval","value":3600}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fp := newFakePlex(t)
			fp.Answer("GET /:/prefs", plextest.Answer{Body: tc.prefs})
			srv := newWalkServer(t, fp, movies)
			srv.refreshPrefs(t.Context())
			srv.mu.Lock()
			n := srv.ErrorCounts["prefs_fetch"]
			at := srv.background.prefsAt
			srv.mu.Unlock()
			if got := series(t, srv, metrics.DescScanInterval); n != 1 || len(got) != 0 {
				t.Errorf("prefs answer with no usable schedule: errors=%v series=%d, want 1 and 0", n, len(got))
			}
			if !at.IsZero() {
				t.Error("prefsAt moved on an answer with no usable schedule, want the last good read to age out")
			}
		})
	}
}

// prefs_fetch is selected by PlexExporterRouteReadErrors, which pages on two
// errors in 45m against a 15m read, so an unusable schedule pages an operator
// within three reads. The warning beside it has to name the setting, the value
// Plex sent for it and the ceiling it failed, or the page arrives with nothing
// to act on. An answer naming no row at all has no setting to name, so it says
// that instead of carrying two empty attributes.
func TestRefreshPrefs_unusable_schedule_warns_with_the_setting_and_its_value(t *testing.T) {
	const on = `{"id":"ScheduledLibraryUpdatesEnabled","value":true}`
	const named = "server preferences named no usable scan schedule"
	const noRows = "server preferences carried no settings at all"
	for _, tc := range []struct {
		name, prefs, message, setting, value, maxInterval string
	}{
		{
			"interval above the ceiling",
			`{"MediaContainer":{"Setting":[` + on + `,{"id":"ScheduledLibraryUpdateInterval","value":604801}]}}`,
			named, "ScheduledLibraryUpdateInterval", "604801", maxScanInterval.String(),
		},
		{
			"enabled flag in no accepted form",
			`{"MediaContainer":{"Setting":[{"id":"ScheduledLibraryUpdatesEnabled","value":"yes"}]}}`,
			named, "ScheduledLibraryUpdatesEnabled", `"yes"`, maxScanInterval.String(),
		},
		{
			// What a wrong base URL and a proxy trimming the rows both answer.
			"an answer carrying no settings at all",
			`{"MediaContainer":{}}`,
			noRows, "", "", "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := capture.Default(t)
			fp := newFakePlex(t)
			fp.Answer("GET /:/prefs", plextest.Answer{Body: tc.prefs})
			srv := newWalkServer(t, fp, movies)
			srv.refreshPrefs(t.Context())
			if got := logs.CountLevel(slog.LevelWarn, tc.message); got != 1 {
				t.Errorf("WARN %q logged %d times, want 1", tc.message, got)
			}
			for _, attr := range []struct{ name, want string }{
				{"setting", tc.setting},
				{"value", tc.value},
				{"max_interval", tc.maxInterval},
			} {
				got, present := logs.AttrValueExact(capture.Message(tc.message), capture.AttrName(attr.name))
				if got != attr.want || present != (attr.want != "") {
					t.Errorf("the warning names %s %q (present=%v), want %q (present=%v)",
						attr.name, got, present, attr.want, attr.want != "")
				}
			}
		})
	}
}

// A read the caller ended published nothing, so it must leave its due clock
// alone: restamping defers the next read a whole cadence for a read that
// reached no server.
func TestBackgroundReads_ended_context_leaves_the_due_clock(t *testing.T) {
	for i, r := range backgroundReads {
		t.Run(fmt.Sprintf("read %d", i), func(t *testing.T) {
			srv := newWalkServer(t, newFakePlex(t), movies)
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			r.read(srv, ctx)
			srv.mu.Lock()
			defer srv.mu.Unlock()
			if last := r.last(&srv.background); !last.IsZero() {
				t.Errorf("the due clock was stamped at %v, want it left unset so the next tick reads again", last)
			}
		})
	}
}

// backgroundErrorTypes is the error type each background read records, typed
// from the error-type row docs/metrics.md publishes rather than read from the
// table under test. len(backgroundReads) is asserted against it, so a read
// added to that table fails the suite until its type is named here.
var backgroundErrorTypes = map[string]metrics.ErrorType{
	"sections":   "sections_fetch",
	"activities": "activities_fetch",
	"updater":    "updater_fetch",
	"prefs":      "prefs_fetch",
}

// The refresh budget bounds the reads Refresh fails on and must not reach the
// background reads: each classifies its own failure against the caller's
// context, so a read handed a spent budget reads a hanging or wrong-answering
// Plex as the caller going away and records nothing. The recorded types are
// also checked as a set, so a type absent from the table below, or one new to
// it, fails here.
func TestRefresh_background_reads_record_their_type_after_the_budget_ends(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// Markerless, so each background read reads the operator fault it
		// records and not the unserved route it degrades on.
		fp := newBackgroundPlex(t, "", optionalRoutes...)
		// Held until the budget's end cancels it, so every background read
		// runs after the budget is spent.
		hangUntil(t, fp, context.DeadlineExceeded, resourcesRoute)
		srv := New(fp.client(t))
		srv.Pace = nil
		start := time.Now()
		if err := srv.Refresh(t.Context()); err != nil {
			t.Fatalf("Setup: Refresh() error = %v, want nil: the %v budget has to outlast the providers and identity reads", err, refreshBudget)
		}
		if !requested(fp, "GET", "/statistics/resources") {
			t.Fatal("Setup: Refresh never read /statistics/resources, so the budget was not spent on it")
		}
		if took := time.Since(start); took != refreshBudget {
			t.Fatalf("Setup: Refresh took %v, want the held resources read to spend the %v budget", took, refreshBudget)
		}
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if n := srv.deadlineMisses[string(metrics.ErrorResources)]; n != 1 {
			t.Fatalf("Setup: resources deadline misses = %v, want 1: the held read has to spend the budget", n)
		}
		if len(backgroundReads) != len(backgroundErrorTypes) {
			t.Fatalf("backgroundReads holds %d reads and backgroundErrorTypes names %d: name the new read's error type there", len(backgroundReads), len(backgroundErrorTypes))
		}
		for read, typ := range backgroundErrorTypes {
			if n := srv.ErrorCounts[typ]; n != 1 {
				t.Errorf("%s errors = %v, want 1 for the %s read that ran once the budget was spent", typ, n, read)
			}
		}
		recorded := make([]metrics.ErrorType, 0, len(metrics.ErrorTypes))
		for _, typ := range metrics.ErrorTypes {
			if srv.ErrorCounts[typ] > 0 {
				recorded = append(recorded, typ)
			}
		}
		slices.Sort(recorded)
		if want := slices.Sorted(maps.Values(backgroundErrorTypes)); !slices.Equal(recorded, want) {
			t.Errorf("the types recorded once the budget was spent = %v, want the background reads' %v", recorded, want)
		}
	})
}

// A read that runs under refreshBudget classifies its own failures against
// that budget, so one reached after it is spent records no collection error:
// a Plex slow enough to end the budget mid-pass left the pass incomplete,
// which plex_refresh_deadline_exceeded_total carries and
// PlexExporterRefreshIncomplete reads. The complement is the enforcement: no
// type outside backgroundErrorTypes may be recorded, so a classifying read
// added under the budget needs no row here.
func TestRefresh_a_budgeted_read_counts_a_deadline_miss_once_the_budget_ends(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fp := newBackgroundPlex(t, `{"title":"Movies","id":"1","type":"movie"}`, optionalRoutes...)
		// Held until the budget's end cancels it: the item-count read shares
		// the budget with Refresh.
		count := countRoute("1", 0)
		hangUntil(t, fp, context.DeadlineExceeded, count)
		srv := New(fp.client(t))
		srv.Pace = nil
		start := time.Now()
		if err := srv.Refresh(t.Context()); err != nil {
			t.Fatalf("Setup: Refresh() error = %v, want nil: the %v budget has to outlast the providers and identity reads", err, refreshBudget)
		}
		if !slices.Contains(fp.Requests(), count) {
			t.Fatalf("Setup: Refresh never sent the Movies item count %q, so the budget did not end during it", count)
		}
		if took := time.Since(start); took != refreshBudget {
			t.Fatalf("Setup: Refresh took %v, want the held item count to spend the %v budget", took, refreshBudget)
		}
		srv.mu.Lock()
		defer srv.mu.Unlock()
		background := make(map[metrics.ErrorType]bool, len(backgroundErrorTypes))
		for _, typ := range backgroundErrorTypes {
			background[typ] = true
		}
		if len(backgroundReads) != len(backgroundErrorTypes) {
			t.Fatalf("backgroundReads holds %d reads and backgroundErrorTypes names %d: name the new read's error type there", len(backgroundReads), len(backgroundErrorTypes))
		}
		for _, typ := range metrics.ErrorTypes {
			if background[typ] {
				continue
			}
			if n := srv.ErrorCounts[typ]; n != 0 {
				t.Errorf("%s errors = %v, want 0: the budget ending mid-pass is the caller going away, not a failed read", typ, n)
			}
		}
		if n := srv.deadlineMisses["library_items"]; n != 1 {
			t.Errorf("library_items deadline misses = %v, want 1: the pass the budget ended is what the refresh rule reads", n)
		}
		if len(srv.Libraries) != 1 {
			t.Fatalf("libraries = %d, want 1 from the providers answer", len(srv.Libraries))
		}
		if srv.Libraries[0].ItemsKnown {
			t.Error("Movies ItemsKnown = true, want false: the item count was never read")
		}
	})
}

// Startup runs Refresh synchronously before the listener binds, so one
// background pass is bounded whatever Plex does: a hang spends
// backgroundBudget instead of running each read's own deadline in turn. The
// budget's end is a fault and not the caller going away, so the read it cut
// records its type, while the reads it never admitted record nothing and keep
// their due clocks. This runs the pacer Server.New builds: /activities (30s)
// takes the first slot, /library/sections (60s) hangs on the next, and the
// 15-minute reads are not admitted once the budget is spent.
func TestRefreshBackground_bounds_the_pass_and_records_the_read_it_cut(t *testing.T) {
	saved := backgroundBudget
	backgroundBudget = pacer.DefaultInterval + 200*time.Millisecond
	t.Cleanup(func() { backgroundBudget = saved })
	synctest.Test(t, func(t *testing.T) {
		fp := newFakePlex(t)
		fp.Answer("GET /activities", plextest.Answer{Body: `{"MediaContainer":{}}`})
		srv := newWalkServer(t, fp, movies)
		srv.Pace = pacer.New(pacer.DefaultInterval)
		hangUntil(t, fp, errBackgroundBudget, "GET /library/sections")
		start := time.Now()
		srv.refreshBackground(t.Context())
		if !requested(fp, "GET", "/library/sections") {
			t.Fatal("Setup: the pass never reached the held sections read, so the budget cut nothing")
		}
		if took := time.Since(start); took != backgroundBudget {
			t.Errorf("refreshBackground() ran %v on a hanging Plex, want the %v budget: the listener binds after it", took, backgroundBudget)
		}
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if n := srv.ErrorCounts["sections_fetch"]; n != 1 {
			t.Errorf("sections_fetch errors = %v, want 1: a Plex slow enough to spend the budget is a fault, not the caller going away", n)
		}
		if n := srv.ErrorCounts["activities_fetch"]; n != 0 {
			t.Errorf("activities_fetch errors = %v, want 0: the read that took the first slot answered", n)
		}
		if srv.background.lastActivities.IsZero() {
			t.Error("lastActivities = the zero time, want it stamped: the pass reached that read before the budget went")
		}
		for _, typ := range []metrics.ErrorType{metrics.ErrorUpdaterFetch, metrics.ErrorPrefsFetch} {
			if n := srv.ErrorCounts[typ]; n != 0 {
				t.Errorf("%s errors = %v, want 0: a read the pass never reached read nothing to fail", typ, n)
			}
		}
		for name, at := range map[string]time.Time{
			"lastUpdater": srv.background.lastUpdater,
			"lastPrefs":   srv.background.lastPrefs,
		} {
			if !at.IsZero() {
				t.Errorf("%s = %v, want the zero time: a read the pass never reached is due on the next one", name, at)
			}
		}
	})
}

// Every due clock is unset, so /activities, the shortest cadence, is admitted
// first. Its slot is an hour away, and the budget sits below the read's own
// deadline.
func TestRefreshBackground_an_admitted_read_owns_its_slot_wait(t *testing.T) {
	saved := backgroundBudget
	backgroundBudget = 5 * time.Second
	t.Cleanup(func() { backgroundBudget = saved })
	for _, tc := range []struct {
		name        string
		callerAfter time.Duration
		took        time.Duration
		recorded    float64
	}{
		{name: "pass budget ends in the wait", took: 5 * time.Second, recorded: 1},
		{name: "caller ends in the wait", callerAfter: time.Second, took: time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fp := newFakePlex(t)
				srv := newWalkServer(t, fp, movies)
				srv.Pace = pacer.New(time.Hour)
				srv.Pace.Wait(t.Context())
				ctx := t.Context()
				if tc.callerAfter > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.callerAfter)
					defer cancel()
				}
				start := time.Now()
				srv.refreshBackground(ctx)
				if took := time.Since(start); took != tc.took {
					t.Errorf("refreshBackground() took %v, want %v", took, tc.took)
				}
				if n := len(fp.Requests()); n != 0 {
					t.Errorf("%d requests reached Plex, want 0: the only admitted read never left its slot wait", n)
				}
				srv.mu.Lock()
				defer srv.mu.Unlock()
				if n := srv.ErrorCounts[metrics.ErrorActivitiesFetch]; n != tc.recorded {
					t.Errorf("activities_fetch errors = %v, want %v", n, tc.recorded)
				}
				if stamped := !srv.background.lastActivities.IsZero(); stamped != (tc.recorded == 1) {
					t.Errorf("lastActivities stamped = %t, want %t", stamped, tc.recorded == 1)
				}
				for _, typ := range []metrics.ErrorType{metrics.ErrorSectionsFetch, metrics.ErrorUpdaterFetch, metrics.ErrorPrefsFetch} {
					if n := srv.ErrorCounts[typ]; n != 0 {
						t.Errorf("%s errors = %v, want 0: the pass never admitted that read", typ, n)
					}
				}
				for name, at := range map[string]time.Time{
					"lastSections": srv.background.lastSections,
					"lastUpdater":  srv.background.lastUpdater,
					"lastPrefs":    srv.background.lastPrefs,
				} {
					if !at.IsZero() {
						t.Errorf("%s = %v, want the zero time: the pass never admitted that read", name, at)
					}
				}
			})
		})
	}
}

// A pass that cannot reach every due read delays the rest; it must not retire
// them. A read the spent budget never admits keeps its due clock, so it is
// due again next pass, and a fixed read order starves whichever read it puts
// last for as long as the earlier ones are slow. The two 15-minute reads are
// the ones that order cost: nothing else publishes the scan-schedule pair or
// moves prefs_fetch, which docs/monitoring.md tells an operator to read
// first.
func TestRefreshBackground_reaches_the_long_cadence_reads_a_slow_plex_delays(t *testing.T) {
	saved := backgroundBudget
	backgroundBudget = 300 * time.Millisecond
	t.Cleanup(func() { backgroundBudget = saved })
	// How many of its own cadences each 15-minute read stands past due while
	// the short reads stand one past. Below two, an order counted in whole
	// cadences ties the pair with them and the table order decides.
	for _, overdue := range []float64{3, 1.9} {
		t.Run(fmt.Sprintf("%.1f cadences past due", overdue), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fp := newFakePlex(t)
				fp.unserved("GET /activities", "GET /updater/status", "GET /:/prefs")
				srv := newWalkServer(t, fp, movies)
				srv.Pace = pacer.New(time.Millisecond)
				hangUntil(t, fp, errBackgroundBudget, "GET /library/sections")
				const passes = 3
				before := time.Now()
				for pass := range passes {
					// Both short reads are due again on every pass, so the
					// overdue 15-minute reads have to win their turn by order.
					now := time.Now()
					srv.mu.Lock()
					srv.background.lastSections = now.Add(-sectionsInterval)
					srv.background.lastActivities = now.Add(-activitiesInterval)
					if srv.background.lastUpdater.IsZero() {
						srv.background.lastUpdater = now.Add(-time.Duration(overdue * float64(updaterInterval)))
						srv.background.lastPrefs = now.Add(-time.Duration(overdue * float64(prefsInterval)))
					}
					srv.mu.Unlock()
					sent := len(fp.Requests())
					srv.refreshBackground(t.Context())
					if !slices.Contains(fp.Requests()[sent:], "GET /library/sections") {
						t.Fatalf("Setup: pass %d never reached the held sections read, so it had no order to choose", pass)
					}
					if took := time.Since(now); took != backgroundBudget {
						t.Fatalf("Setup: pass %d took %v, want the held sections read to spend the %v budget", pass, took, backgroundBudget)
					}
				}
				srv.mu.Lock()
				defer srv.mu.Unlock()
				for _, r := range []struct {
					at   time.Time
					path string
				}{
					{srv.background.lastUpdater, "/updater/status"},
					{srv.background.lastPrefs, "/:/prefs"},
				} {
					if !requested(fp, "GET", r.path) {
						t.Errorf("%s unread after %d passes: a read the budget cuts is delayed, not retired", r.path, passes)
					}
					if r.at.Before(before) {
						t.Errorf("%s due clock = %v, unstamped after %d passes", r.path, r.at, passes)
					}
				}
			})
		})
	}
}

// Every due clock is unset on the startup pass, so the four reads rank by
// inverse cadence, which puts the two 15-minute reads last. The budget a
// hanging short read spends cuts them, and the contract is that the pass
// after reaches both.
func TestRefreshBackground_reaches_the_startup_pass_reads_it_cut_on_the_next(t *testing.T) {
	saved := backgroundBudget
	backgroundBudget = 300 * time.Millisecond
	t.Cleanup(func() { backgroundBudget = saved })
	synctest.Test(t, func(t *testing.T) {
		fp := newFakePlex(t)
		fp.unserved("GET /activities", "GET /updater/status", "GET /:/prefs")
		srv := newWalkServer(t, fp, movies)
		srv.Pace = pacer.New(time.Millisecond)
		hangUntil(t, fp, errBackgroundBudget, "GET /library/sections")
		start := time.Now()
		srv.refreshBackground(t.Context())
		if !requested(fp, "GET", "/library/sections") {
			t.Fatal("Setup: the startup pass never reached the held sections read, so the budget cut nothing")
		}
		if took := time.Since(start); took != backgroundBudget {
			t.Fatalf("Setup: the startup pass took %v, want the held sections read to spend the %v budget", took, backgroundBudget)
		}
		srv.mu.Lock()
		updater, prefs := srv.background.lastUpdater, srv.background.lastPrefs
		srv.mu.Unlock()
		for name, at := range map[string]time.Time{"lastUpdater": updater, "lastPrefs": prefs} {
			if !at.IsZero() {
				t.Fatalf("%s = %v after the startup pass, want the zero time: /library/sections hangs, so the pass spends its budget before either read", name, at)
			}
		}
		sent := len(fp.Requests())
		srv.refreshBackground(t.Context())
		srv.mu.Lock()
		defer srv.mu.Unlock()
		for _, r := range []struct {
			at   time.Time
			line string
		}{
			{srv.background.lastUpdater, "GET /updater/status"},
			{srv.background.lastPrefs, "GET /:/prefs"},
		} {
			if !slices.Contains(fp.Requests()[sent:], r.line) {
				t.Errorf("the second pass left %q unread: a read the startup budget cuts is delayed one pass, not retired", r.line)
			}
			if r.at.IsZero() {
				t.Errorf("%q due clock = the zero time after the second pass", r.line)
			}
		}
	})
}

// Server.Refresh owns which reads fail the call. main's operatorFixable reads
// an ErrRouteNotServed out of Refresh as an operator fault on that basis, so a
// markered 404 on any optional read must leave the refresh healthy.
func TestRefresh_optional_route_404s_leave_the_refresh_healthy(t *testing.T) {
	fp := newBackgroundPlex(t, "")
	fp.unserved(optionalRoutes...)
	srv := New(fp.client(t))
	srv.Pace = nil
	if err := srv.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh() error = %v, want nil", err)
	}
	for _, key := range optionalRoutes {
		path := strings.TrimSuffix(strings.TrimPrefix(key, "GET "), "?*")
		if !requested(fp, "GET", path) {
			t.Errorf("Refresh never read %s, so its 404 is unpinned here", path)
		}
	}
}

// A read that keeps failing says why once, not every time, and says when it is over.
func TestBackgroundReads_log_a_standing_failure_once(t *testing.T) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, shows)
	fp.SetSections(twoSections...)
	fp.SetItems("2", episodeRow(1, 1, 7))
	reads := map[string]struct {
		route string
		read  func()
	}{
		"library sections read":        {"GET /library/sections", func() { srv.refreshSections(t.Context()) }},
		"activities read":              {"GET /activities", func() { srv.refreshActivities(t.Context()) }},
		"show years read of library 2": {"GET /library/metadata/40", func() { srv.walkPass(t.Context(), false) }},
	}
	for name, r := range reads {
		t.Run(name, func(t *testing.T) {
			logs := capture.Default(t)
			fp.Answer(r.route, plextest.Answer{Status: http.StatusInternalServerError})
			for range 3 {
				r.read()
			}
			if n := logs.CountLevel(slog.LevelWarn, name+" failed"); n != 1 {
				t.Errorf("lines on the failure = %d, want 1; %v", n, logs.Messages())
			}
			body := `{"MediaContainer":{}}`
			if name == "show years read of library 2" {
				body = `{"MediaContainer":{"Metadata":[{"ratingKey":"40","type":"show","title":"Show","year":2008}]}}`
			}
			fp.Answer(r.route, plextest.Answer{Body: body})
			r.read()
			r.read()
			if n := logs.CountLevel(slog.LevelInfo, name+" recovered"); n != 1 {
				t.Errorf("lines on its end = %d, want 1; %v", n, logs.Messages())
			}
		})
	}
}

// Plex hangs on the metadata of one show until the walk's time is over. The walk
// is a good one, so only this line and this count tell why the year is missing.
func TestWalkPass_a_hanging_show_is_logged_and_counted_once(t *testing.T) {
	logs := capture.Default(t)
	synctest.Test(t, func(t *testing.T) {
		fp := newFakePlex(t)
		srv := newWalkServer(t, fp, shows)
		fp.SetItems("2", episodeRow(1, 1, 7))
		fp.Hang("GET /library/metadata/40")
		for range 2 {
			srv.walkPass(t.Context(), false)
		}
		if n := logs.CountLevel(slog.LevelWarn, "show years read of library 2 failed"); n != 1 {
			t.Errorf("lines on two walks that hung = %d, want 1; %v", n, logs.Messages())
		}
		if n := srv.ErrorCounts[metrics.ErrorMetadataFetch]; n != 2 {
			t.Errorf("metadata_fetch errors = %v, want one for each walk", n)
		}
	})
}
