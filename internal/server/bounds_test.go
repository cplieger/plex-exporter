package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plex-exporter/internal/pacer"
	"github.com/cplieger/plexapi/v4"
	"github.com/cplieger/plexapi/v4/plextest"
)

// TestTimingBounds writes each bound as a literal, so changing a constant
// fails its row.
func TestTimingBounds(t *testing.T) {
	failed := plextest.Answer{Body: `{}`}
	for _, tc := range []struct {
		check func(*testing.T, time.Duration)
		name  string
		d     time.Duration
	}{
		{name: "refresh loop tick", d: 5 * time.Second, check: loopTicks((*Server).RunRefreshLoop, "GET /")},
		{name: "session poll tick", d: 5 * time.Second, check: loopTicks((*Server).RunSessionPollLoop, "GET /status/sessions")},
		{name: "providers read gate", d: time.Minute, check: boundProvidersGate},
		{name: "item count gate", d: 15 * time.Minute, check: boundItemsGate},
		{name: "refresh budget shared by its reads", d: 45 * time.Second, check: boundRefreshBudget},
		{name: "background budget", d: 30 * time.Second, check: boundBackgroundBudget},
		{name: "background read deadline, slot inside it", d: 10 * time.Second, check: boundBackgroundDeadline(4 * time.Second)},
		{name: "background read deadline, slot past it", d: 10 * time.Second, check: boundBackgroundDeadline(15 * time.Second)},
		{name: "pacing between background requests", d: 500 * time.Millisecond, check: boundPacing},
		{name: "sections cadence, answered", d: time.Minute, check: cadence("GET /library/sections", plextest.Answer{}, "")},
		{name: "sections cadence, failed", d: time.Minute, check: cadence("GET /library/sections", failed, metrics.ErrorSectionsFetch)},
		{name: "sections cadence, unserved", d: time.Minute, check: cadence("GET /library/sections", notServed, metrics.ErrorSectionsFetch)},
		{name: "activities cadence, answered", d: 30 * time.Second, check: cadence("GET /activities", plextest.Answer{}, "")},
		{name: "activities cadence, failed", d: 30 * time.Second, check: cadence("GET /activities", failed, metrics.ErrorActivitiesFetch)},
		{name: "activities cadence, unserved", d: 30 * time.Second, check: cadence("GET /activities", notServed, metrics.ErrorActivitiesFetch)},
		{name: "updater cadence, answered", d: 15 * time.Minute, check: cadence("GET /updater/status", plextest.Answer{}, "")},
		{name: "updater cadence, failed", d: 15 * time.Minute, check: cadence("GET /updater/status", failed, metrics.ErrorUpdaterFetch)},
		{name: "updater cadence, unserved", d: 15 * time.Minute, check: cadence("GET /updater/status", notServed, "")},
		{name: "prefs cadence, answered", d: 15 * time.Minute, check: cadence("GET /:/prefs", plextest.Answer{}, "")},
		{name: "prefs cadence, failed", d: 15 * time.Minute, check: cadence("GET /:/prefs", failed, metrics.ErrorPrefsFetch)},
		{name: "prefs cadence, unserved", d: 15 * time.Minute, check: cadence("GET /:/prefs", notServed, "")},
		{name: "activities published while fresh", d: 90 * time.Second, check: boundActivitiesFresh},
		{name: "scan schedule published while fresh", d: 45 * time.Minute, check: boundPrefsFresh},
		{name: "walk start on the section list tick", d: 5 * time.Second, check: boundWalkStart},
		{name: "walk interval", d: time.Hour, check: boundWalkInterval},
		{name: "walk deadline over the listing", d: 10 * time.Minute, check: boundWalkDeadline},
		{name: "walk deadline over the show year reads", d: 10 * time.Minute, check: boundWalkYearDeadline},
		{name: "session list deadline", d: 30 * time.Second, check: boundSessionList},
		{name: "metadata deadline after the session list", d: 30 * time.Second, check: boundMetadataAfterList},
		{name: "metadata deadline shared by the reads", d: 30 * time.Second, check: boundMetadataShared},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { tc.check(t, tc.d) })
		})
	}
}

func answeredPlex(t *testing.T) *fakePlex {
	t.Helper()
	fp := newFakePlex(t)
	fp.Answer("GET /activities", plextest.Answer{Body: `{"MediaContainer":{}}`})
	fp.Answer("GET /updater/status", plextest.Answer{Body: `{"MediaContainer":{"size":0,"canInstall":false,"checkedAt":1700000000,"status":0}}`})
	fp.Answer("GET /:/prefs", plextest.Answer{Body: prefsBody("true", "3600")})
	return fp
}

// slowly answers each request for one of paths d after it arrives, or ends it
// with its context's cause first, and returns a reader of the arrival times.
// A delayed read is how a row tells a stamp taken at its start from one taken
// at its end.
func slowly(fp *fakePlex, d time.Duration, paths ...string) func() []time.Time {
	var (
		mu sync.Mutex
		at []time.Time
	)
	fp.setStep(func(r *http.Request, next http.RoundTripper) (*http.Response, error) {
		if slices.Contains(paths, r.URL.Path) {
			mu.Lock()
			at = append(at, time.Now())
			mu.Unlock()
			select {
			case <-time.After(d):
			case <-r.Context().Done():
				return nil, context.Cause(r.Context())
			}
		}
		return next.RoundTrip(r)
	})
	return func() []time.Time {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(at)
	}
}

func readsOf(fp *fakePlex, prefix string) int {
	n := 0
	for _, line := range fp.Requests() {
		if strings.HasPrefix(line, prefix) {
			n++
		}
	}
	return n
}

func errorsOf(srv *Server, typ metrics.ErrorType) float64 {
	srv.mu.Lock()
	defer srv.mu.Unlock()
	return srv.ErrorCounts[typ]
}

func loopTicks(run func(*Server, context.Context), line string) func(*testing.T, time.Duration) {
	return func(t *testing.T, d time.Duration) {
		fp := newRefreshPlex(t, "")
		srv := New(fp.client(t))
		srv.Pace = nil
		ctx, cancel := context.WithCancel(t.Context())
		start := time.Now()
		go run(srv, ctx)
		for _, step := range []struct {
			sleep time.Duration
			want  int
		}{{d - time.Nanosecond, 0}, {time.Nanosecond, 1}, {d, 2}} {
			time.Sleep(step.sleep)
			synctest.Wait()
			if n := reads(fp, line); n != step.want {
				t.Errorf("%q sent %d times %v after the loop started, want %d", line, n, time.Since(start), step.want)
			}
		}
		cancel()
		synctest.Wait()
	}
}

// boundProvidersGate: each providers read takes 2 s, and a failed one leaves
// the read due at once.
func boundProvidersGate(t *testing.T, d time.Duration) {
	fp := newRefreshPlex(t, "")
	slowly(fp, 2*time.Second, "/media/providers")
	fp.Answer(providersRoute, plextest.Answer{Body: `{}`})
	srv := New(fp.client(t))
	srv.Pace = nil
	if err := srv.Refresh(t.Context()); err == nil {
		t.Fatal("Setup: Refresh() = nil on a providers answer with no envelope")
	}
	fp.Answer(providersRoute, libraryProviders(""))
	for i, step := range []struct {
		sleep time.Duration
		want  int
	}{{time.Nanosecond, 2}, {d, 2}, {time.Nanosecond, 3}} {
		time.Sleep(step.sleep)
		if err := srv.Refresh(t.Context()); err != nil {
			t.Fatalf("Refresh() error = %v", err)
		}
		if n := readsOf(fp, "GET /media/providers"); n != step.want {
			t.Errorf("providers read %d times after Refresh %d (%v after the one before), want %d", n, i+2, step.sleep, step.want)
		}
	}
}

// boundItemsGate: the count read takes 2 s, and a failed count still starts
// the cadence.
func boundItemsGate(t *testing.T, d time.Duration) {
	fp := newRefreshPlex(t, `{"title":"Movies","id":"1","type":"movie"}`)
	fp.SetSections(plexapi.Section{Key: "1", Title: "Movies", Type: plexapi.SectionTypeMovie})
	count := countRoute("1", 0)
	fp.Answer(count, plextest.Answer{Body: `{}`})
	slowly(fp, 2*time.Second, "/library/sections/1/all")
	srv := New(fp.client(t))
	srv.Pace = nil
	if err := srv.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh() error = %v", err)
	}
	if _, published := libItemsGauge(t, srv, "Movies"); published || reads(fp, count) != 1 {
		t.Fatalf("Setup: after a failed count, %d reads and the gauge published %t, want 1 and false", reads(fp, count), published)
	}
	fp.Answer(count, total(2))
	for _, step := range []struct {
		sleep time.Duration
		want  int
	}{{d, 1}, {time.Nanosecond, 2}} {
		time.Sleep(step.sleep)
		if err := srv.Refresh(t.Context()); err != nil {
			t.Fatalf("Refresh() error = %v", err)
		}
		if n := reads(fp, count); n != step.want {
			t.Errorf("item count read %d times, want %d", n, step.want)
		}
	}
	if got, published := libItemsGauge(t, srv, "Movies"); got != 2 || !published {
		t.Errorf("plex_library_items{library=Movies} = %v (published %t) after the due count, want 2", got, published)
	}
}

// boundRefreshBudget: providers and identity answer 10 s in each and the
// resources read hangs, so a budget restarted after either read would let the
// hang run longer.
func boundRefreshBudget(t *testing.T, d time.Duration) {
	fp := newRefreshPlex(t, "")
	slowly(fp, 10*time.Second, "/media/providers", "/")
	fp.Hang(resourcesRoute)
	srv := New(fp.client(t))
	srv.Pace = nil
	start := time.Now()
	if err := srv.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh() error = %v, want nil: only providers and identity fail it", err)
	}
	if took := time.Since(start); took != d {
		t.Errorf("Refresh took %v, want %v from its start", took, d)
	}
	srv.mu.Lock()
	n := srv.deadlineMisses[string(metrics.ErrorResources)]
	srv.mu.Unlock()
	if n != 1 {
		t.Errorf("resources deadline misses = %v, want 1: the budget cut the held read", n)
	}
	lines := fp.Requests()
	held := slices.IndexFunc(lines, func(l string) bool { return strings.HasPrefix(l, "GET /statistics/resources") })
	background := slices.IndexFunc(lines, func(l string) bool { return l == "GET /library/sections" || l == "GET /activities" })
	if held < 0 || background < held {
		t.Errorf("requests %q: want the held resources read before any background read", lines)
	}
}

// boundBackgroundBudget: each due read answers 8 s in, so the budget cuts the
// fourth, the prefs read, in flight.
func boundBackgroundBudget(t *testing.T, d time.Duration) {
	fp := answeredPlex(t)
	slowly(fp, 8*time.Second, "/activities", "/library/sections", "/updater/status", "/:/prefs")
	srv := newWalkServer(t, fp, movies)
	start := time.Now()
	srv.refreshBackground(t.Context())
	if took := time.Since(start); took != d {
		t.Errorf("a pass of four reads answering 8s in each took %v, want %v", took, d)
	}
	for typ, want := range map[metrics.ErrorType]float64{
		metrics.ErrorActivitiesFetch: 0, metrics.ErrorSectionsFetch: 0, metrics.ErrorUpdaterFetch: 0, metrics.ErrorPrefsFetch: 1,
	} {
		if n := errorsOf(srv, typ); n != want {
			t.Errorf("%s errors = %v, want %v", typ, n, want)
		}
	}
}

// boundBackgroundDeadline: the read's pacing slot comes slot after it asks;
// the deadline counts from before that wait and ends the wait too. Either way
// the read failed on its own deadline, so it records its type and stamps its
// due clock.
func boundBackgroundDeadline(slot time.Duration) func(*testing.T, time.Duration) {
	return func(t *testing.T, d time.Duration) {
		fp := newFakePlex(t)
		fp.Hang("GET /library/sections")
		srv := newWalkServer(t, fp, movies)
		srv.Pace = pacer.New(slot)
		srv.Pace.Wait(t.Context())
		start := time.Now()
		srv.refreshSections(t.Context())
		if took := time.Since(start); took != d {
			t.Errorf("the sections read with a slot %v away ended after %v, want %v", slot, took, d)
		}
		if reached := requested(fp, "GET", "/library/sections"); reached != (slot < d) {
			t.Errorf("the sections request reached Plex = %t with a slot %v away, want %t", reached, slot, slot < d)
		}
		if n := errorsOf(srv, metrics.ErrorSectionsFetch); n != 1 {
			t.Errorf("sections_fetch errors = %v, want 1", n)
		}
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if srv.background.lastSections.IsZero() {
			t.Error("lastSections = the zero time, want it stamped: the read was admitted and failed")
		}
	}
}

func boundPacing(t *testing.T, d time.Duration) {
	fp := answeredPlex(t)
	arrivals := slowly(fp, 0, "/activities", "/library/sections", "/updater/status", "/:/prefs")
	srv := New(fp.client(t))
	srv.refreshBackground(t.Context())
	at := arrivals()
	if len(at) != 4 {
		t.Fatalf("Setup: the pass sent %d background requests, want 4", len(at))
	}
	for i := 1; i < len(at); i++ {
		if gap := at[i].Sub(at[i-1]); gap != d {
			t.Errorf("background request %d started %v after the one before, want %v", i+1, gap, d)
		}
	}
}

// cadence checks the background read of line is due exactly d after its
// first read ended, on answer (the zero Answer is a clean answer). The read
// takes 2 s; recorded is the error type the answer records, empty for none.
func cadence(line string, answer plextest.Answer, recorded metrics.ErrorType) func(*testing.T, time.Duration) {
	return func(t *testing.T, d time.Duration) {
		fp := answeredPlex(t)
		if answer.Body != "" || answer.Status != 0 {
			fp.Answer(line, answer)
		}
		_, path, _ := strings.Cut(line, " ")
		slowly(fp, 2*time.Second, path)
		srv := newWalkServer(t, fp, movies)
		srv.refreshBackground(t.Context())
		for _, typ := range backgroundErrorTypes {
			want := 0.0
			if typ == recorded {
				want = 1
			}
			if n := errorsOf(srv, typ); n != want {
				t.Fatalf("Setup: %s errors after the first pass = %v, want %v", typ, n, want)
			}
		}
		start := time.Now()
		for _, step := range []struct {
			sleep time.Duration
			want  int
		}{{d - time.Nanosecond, 1}, {time.Nanosecond, 2}} {
			time.Sleep(step.sleep)
			srv.refreshBackground(t.Context())
			if n := reads(fp, line); n != step.want {
				t.Errorf("%q read %d times by the pass %v after the first read ended, want %d", line, n, time.Since(start), step.want)
			}
		}
	}
}

func boundActivitiesFresh(t *testing.T, d time.Duration) {
	fp := newFakePlex(t)
	fp.Answer("GET /activities", plextest.Answer{Body: `{"MediaContainer":{"Activity":[{"uuid":"a","type":"butler.task","progress":40}]}}`})
	slowly(fp, 2*time.Second, "/activities")
	srv := newWalkServer(t, fp, movies)
	srv.refreshActivities(t.Context())
	freshFor(t, d, func() {
		fp.Answer("GET /activities", plextest.Answer{Body: `{}`})
		srv.refreshActivities(t.Context())
	}, func() int { return len(series(t, srv, metrics.DescActivityProgress)) })
	if n := errorsOf(srv, metrics.ErrorActivitiesFetch); n != 1 {
		t.Errorf("activities_fetch errors = %v, want 1 from the failed read", n)
	}
}

func boundPrefsFresh(t *testing.T, d time.Duration) {
	fp := newFakePlex(t)
	fp.Answer("GET /:/prefs", plextest.Answer{Body: prefsBody("true", "3600")})
	slowly(fp, 2*time.Second, "/:/prefs")
	srv := newWalkServer(t, fp, movies)
	srv.refreshPrefs(t.Context())
	freshFor(t, d, func() {
		fp.Answer("GET /:/prefs", plextest.Answer{Body: `{}`})
		srv.refreshPrefs(t.Context())
	}, func() int { return len(series(t, srv, metrics.DescScanInterval)) })
	if n := errorsOf(srv, metrics.ErrorPrefsFetch); n != 1 {
		t.Errorf("prefs_fetch errors = %v, want 1 from the failed read", n)
	}
}

// freshFor checks a series from a read that ended now is published d later,
// across a failed read in between, and gone 1 ns after.
func freshFor(t *testing.T, d time.Duration, fail func(), published func() int) {
	t.Helper()
	start := time.Now()
	time.Sleep(d / 2)
	fail()
	time.Sleep(time.Until(start.Add(d)))
	if n := published(); n != 1 {
		t.Errorf("series published %v after the last good read ended = %d, want 1", d, n)
	}
	time.Sleep(time.Nanosecond)
	if n := published(); n != 0 {
		t.Errorf("series published %v after the last good read ended = %d, want 0", d+time.Nanosecond, n)
	}
}

const walkLine = "GET /library/sections/1/all"

// boundWalkStart: the section list is read between the loop's first and
// second ticks, so the walk starts on the second.
func boundWalkStart(t *testing.T, d time.Duration) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, movies)
	fp.SetItems("1", movieRow(1, 10))
	ctx, cancel := context.WithCancel(t.Context())
	go srv.RunLibraryWalkLoop(ctx)
	time.Sleep(d + time.Second)
	srv.refreshSections(t.Context())
	time.Sleep(d - time.Second - time.Nanosecond)
	synctest.Wait()
	if n := readsOf(fp, walkLine); n != 0 {
		t.Errorf("the walk read the library %d times before the second %v tick, want 0", n, d)
	}
	time.Sleep(time.Nanosecond)
	synctest.Wait()
	if n := readsOf(fp, walkLine); n == 0 {
		t.Errorf("the walk had not read the library at the second %v tick", d)
	}
	cancel()
	synctest.Wait()
}

// boundWalkInterval: each listing read takes 2 s, so a pass scheduled from
// the previous one's end would start late.
func boundWalkInterval(t *testing.T, d time.Duration) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, movies)
	fp.SetItems("1", movieRow(1, 10))
	arrivals := slowly(fp, 2*time.Second, "/library/sections/1/all")
	srv.background.sectionsRead = true
	ctx, cancel := context.WithCancel(t.Context())
	go srv.RunLibraryWalkLoop(ctx)
	time.Sleep(time.Minute)
	pass := len(arrivals())
	if pass == 0 {
		t.Fatal("Setup: the first walk read nothing")
	}
	time.Sleep(2 * d)
	if at := arrivals(); len(at) != 3*pass || at[pass].Sub(at[0]) != d || at[2*pass].Sub(at[0]) != 2*d {
		t.Errorf("listing reads at %v, want passes of %d reads starting %v apart", at, pass, d)
	}
	cancel()
	synctest.Wait()
}

func boundWalkDeadline(t *testing.T, d time.Duration) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, movies)
	fp.Hang(walkLine + "?*")
	lib := movies
	start := time.Now()
	if srv.walkLibrary(t.Context(), &lib, 0) {
		t.Fatal("walkLibrary() = true on a held listing")
	}
	if took := time.Since(start); took != d {
		t.Errorf("the walk of a held listing ended after %v, want %v", took, d)
	}
	if n := errorsOf(srv, metrics.ErrorLibraryWalk); n != 1 {
		t.Errorf("library_walk errors = %v, want 1", n)
	}
}

// boundWalkYearDeadline: each listing read answers a minute in and the show's
// year read hangs, which the walk's deadline also ends.
func boundWalkYearDeadline(t *testing.T, d time.Duration) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, shows)
	fp.SetItems("2", episodeRow(1, 1, 7))
	slowly(fp, time.Minute, "/library/sections/2/all")
	fp.Hang("GET /library/metadata/40")
	lib := shows
	start := time.Now()
	if !srv.walkLibrary(t.Context(), &lib, 0) {
		t.Fatal("walkLibrary() = false, want the listing read")
	}
	if !slices.Contains(fp.Requests(), "GET /library/metadata/40") {
		t.Fatal("Setup: the show's year read never reached Plex")
	}
	if took := time.Since(start); took != d {
		t.Errorf("the walk with a held year read ended after %v, want %v", took, d)
	}
}

func boundSessionList(t *testing.T, d time.Duration) {
	fp := newFakePlex(t)
	fp.Hang("GET /status/sessions")
	srv := New(fp.client(t))
	start := time.Now()
	srv.refreshSessions(t.Context())
	if took := time.Since(start); took != d {
		t.Errorf("the held session list read ended after %v, want %v", took, d)
	}
	if n := errorsOf(srv, metrics.ErrorSessionsFetch); n != 1 {
		t.Errorf("sessions_fetch errors = %v, want 1", n)
	}
}

// boundMetadataAfterList: the session list answers 20 s in, and the metadata
// read after it hangs to a deadline of its own.
func boundMetadataAfterList(t *testing.T, d time.Duration) {
	fp := filmPlex(t, "700")
	fp.SetSessions(playingRow("s1", "700", plexapi.PlayerPlaying))
	slowly(fp, 20*time.Second, "/status/sessions")
	fp.Hang("GET /library/metadata/700")
	srv := New(fp.client(t))
	start := time.Now()
	srv.refreshSessions(t.Context())
	if took := time.Since(start); took != 20*time.Second+d {
		t.Errorf("the poll took %v, want %v", took, 20*time.Second+d)
	}
	if n := errorsOf(srv, metrics.ErrorMetadataFetch); n != 1 {
		t.Errorf("metadata_fetch errors = %v, want 1", n)
	}
}

// boundMetadataShared: four reads, the worker limit, answer 20 s in; the
// hanging sixth gets its worker then, so a fresh deadline per read would let
// it run to 50 s.
func boundMetadataShared(t *testing.T, d time.Duration) {
	keys := []string{"700", "701", "702", "703", "704", "705"}
	fp := filmPlex(t, keys...)
	var delayed []string
	for _, key := range keys[:5] {
		delayed = append(delayed, "/library/metadata/"+key)
	}
	slowly(fp, 20*time.Second, delayed...)
	fp.Hang("GET /library/metadata/705")
	srv := New(fp.client(t))
	work := make([]sessionWork, len(keys))
	for i, key := range keys {
		work[i] = sessionWork{sess: &plexapi.Item{SessionKey: "s" + key, RatingKey: key}, state: plexapi.PlayerPlaying, keyUsable: true}
	}
	start := time.Now()
	srv.fetchSessionMedia(t.Context(), work)
	if !slices.Contains(fp.Requests(), "GET /library/metadata/705") {
		t.Fatal("Setup: the sixth metadata read never reached Plex")
	}
	if took := time.Since(start); took != d {
		t.Errorf("the metadata reads ended after %v, want %v from their start", took, d)
	}
}
