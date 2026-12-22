package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plex-exporter/internal/pacer"
	"github.com/cplieger/plexapi/v4"
	"github.com/cplieger/plexapi/v4/plextest"
)

// TestTimingBounds holds every timing bound and cadence of this package at its
// shipped value, written as a literal so a changed constant fails its row. Each row runs in a synctest bubble and looks at both
// sides of the instant its behaviour flips: a cadence 1 ns before and at its
// boundary, a strict gate at it and 1 ns past, a deadline or budget by the
// exact time the read it cuts took, a loop over two ticks.
func TestTimingBounds(t *testing.T) {
	for _, tc := range []struct {
		check func(*testing.T, time.Duration)
		name  string
		d     time.Duration
	}{
		{name: "refresh loop tick", d: 5 * time.Second, check: loopTicks((*Server).RunRefreshLoop, "GET /")},
		{name: "session poll tick", d: 5 * time.Second, check: loopTicks((*Server).RunSessionPollLoop, "GET /status/sessions")},
		{name: "providers read gate", d: time.Minute, check: refreshGate("GET /media/providers")},
		{name: "item count gate", d: 15 * time.Minute, check: refreshGate("GET /library/sections/1/all")},
		{name: "refresh budget shared by its reads", d: 45 * time.Second, check: boundRefreshBudget},
		{name: "background budget", d: 30 * time.Second, check: boundBackgroundBudget},
		{name: "background read deadline with its pacing wait", d: 10 * time.Second, check: boundBackgroundDeadline},
		{name: "sections cadence, answered", d: time.Minute, check: cadence("GET /library/sections", "")},
		{name: "sections cadence, failed", d: time.Minute, check: cadence("GET /library/sections", metrics.ErrorSectionsFetch)},
		{name: "activities cadence, answered", d: 30 * time.Second, check: cadence("GET /activities", "")},
		{name: "activities cadence, failed", d: 30 * time.Second, check: cadence("GET /activities", metrics.ErrorActivitiesFetch)},
		{name: "updater cadence, answered", d: 15 * time.Minute, check: cadence("GET /updater/status", "")},
		{name: "updater cadence, failed", d: 15 * time.Minute, check: cadence("GET /updater/status", metrics.ErrorUpdaterFetch)},
		{name: "prefs cadence, answered", d: 15 * time.Minute, check: cadence("GET /:/prefs", "")},
		{name: "prefs cadence, failed", d: 15 * time.Minute, check: cadence("GET /:/prefs", metrics.ErrorPrefsFetch)},
		{name: "activities published while fresh", d: 90 * time.Second, check: boundActivitiesFresh},
		{name: "scan schedule published while fresh", d: 45 * time.Minute, check: boundPrefsFresh},
		{name: "walk start on the section list tick", d: 5 * time.Second, check: boundWalkStart},
		{name: "walk interval", d: time.Hour, check: boundWalkInterval},
		{name: "walk deadline", d: 10 * time.Minute, check: boundWalkDeadline},
		{name: "session list deadline", d: 30 * time.Second, check: boundSessionList},
		{name: "metadata deadline after the session list", d: 30 * time.Second, check: boundMetadataAfterList},
		{name: "metadata deadline shared by the workers", d: 30 * time.Second, check: boundMetadataShared},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { tc.check(t, tc.d) })
		})
	}
}

// answeredPlex answers each background read with a body it reads cleanly.
func answeredPlex(t *testing.T) *fakePlex {
	t.Helper()
	fp := newFakePlex(t)
	fp.Answer("GET /activities", plextest.Answer{Body: `{"MediaContainer":{}}`})
	fp.Answer("GET /updater/status", plextest.Answer{Body: `{"MediaContainer":{"size":0,"canInstall":false,"checkedAt":1700000000,"status":0}}`})
	fp.Answer("GET /:/prefs", plextest.Answer{Body: prefsBody("true", "3600")})
	return fp
}

// slowly answers each request for one of paths d after it arrives, or ends it
// with its context's cause when that ends first.
func slowly(fp *fakePlex, d time.Duration, paths ...string) {
	fp.setStep(func(r *http.Request, next http.RoundTripper) (*http.Response, error) {
		if slices.Contains(paths, r.URL.Path) {
			select {
			case <-time.After(d):
			case <-r.Context().Done():
				return nil, context.Cause(r.Context())
			}
		}
		return next.RoundTrip(r)
	})
}

// readsOf counts the fake's request lines that start with prefix.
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

// refreshGate checks Refresh reads prefix on its first call, skips it on a
// call d after that read and reads it again 1 ns later, so a call that never
// stamps the read reads it every time.
func refreshGate(prefix string) func(*testing.T, time.Duration) {
	return func(t *testing.T, d time.Duration) {
		fp := newRefreshPlex(t, `{"title":"Movies","id":"1","type":"movie"}`)
		fp.SetSections(plexapi.Section{Key: "1", Title: "Movies", Type: plexapi.SectionTypeMovie})
		fp.SetItems("1", movieRow(1, 10), movieRow(2, 10))
		srv := New(fp.client(t))
		srv.Pace = nil
		start := time.Now()
		for _, step := range []struct {
			sleep time.Duration
			want  int
		}{{0, 1}, {d, 1}, {time.Nanosecond, 2}} {
			time.Sleep(step.sleep)
			if err := srv.Refresh(t.Context()); err != nil {
				t.Fatalf("Refresh() error = %v", err)
			}
			if n := readsOf(fp, prefix); n != step.want {
				t.Errorf("%q read %d times after the Refresh %v after the first read, want %d", prefix, n, time.Since(start), step.want)
			}
		}
	}
}

// boundRefreshBudget: identity answers 20 s in and the resources read hangs,
// so a budget restarted after identity would let the hang run 20 s longer.
func boundRefreshBudget(t *testing.T, d time.Duration) {
	fp := newRefreshPlex(t, "")
	slowly(fp, 20*time.Second, "/")
	fp.Hang(resourcesRoute)
	srv := New(fp.client(t))
	srv.Pace = nil
	start := time.Now()
	if err := srv.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh() error = %v, want nil: only providers and identity fail it", err)
	}
	if took := time.Since(start); took != d {
		t.Errorf("Refresh took %v with identity answering 20s in and resources held, want %v from its start", took, d)
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if n := srv.deadlineMisses[string(metrics.ErrorResources)]; n != 1 {
		t.Errorf("resources deadline misses = %v, want 1: the budget cut the held read", n)
	}
}

// boundBackgroundBudget runs the shipped budget in flight: each due read
// answers 8 s in, so the fourth is cut d after the pass starts and records
// its own type.
func boundBackgroundBudget(t *testing.T, d time.Duration) {
	fp := answeredPlex(t)
	slowly(fp, 8*time.Second, "/activities", "/library/sections", "/updater/status", "/:/prefs")
	srv := newWalkServer(t, fp, movies)
	start := time.Now()
	srv.refreshBackground(t.Context())
	if took := time.Since(start); took != d {
		t.Errorf("a pass of four reads answering 8s in each took %v, want the %v budget", took, d)
	}
	for typ, want := range map[metrics.ErrorType]float64{
		metrics.ErrorActivitiesFetch: 0, metrics.ErrorSectionsFetch: 0, metrics.ErrorUpdaterFetch: 0, metrics.ErrorPrefsFetch: 1,
	} {
		if n := errorsOf(srv, typ); n != want {
			t.Errorf("%s errors = %v, want %v: the budget cuts the fourth read, the prefs read, in flight", typ, n, want)
		}
	}
}

// boundBackgroundDeadline: the read's slot comes 4 s after it asks, and the
// deadline counts from before that wait.
func boundBackgroundDeadline(t *testing.T, d time.Duration) {
	fp := newFakePlex(t)
	fp.Hang("GET /library/sections")
	srv := newWalkServer(t, fp, movies)
	srv.Pace = pacer.New(4 * time.Second)
	if err := srv.Pace.Wait(t.Context()); err != nil {
		t.Fatalf("Setup: taking the pacer's first slot: %v", err)
	}
	start := time.Now()
	srv.refreshSections(t.Context())
	if took := time.Since(start); took != d {
		t.Errorf("the held sections read ended %v after it asked for a slot 4s away, want %v", took, d)
	}
	if n := errorsOf(srv, metrics.ErrorSectionsFetch); n != 1 {
		t.Errorf("sections_fetch errors = %v, want 1: a read past its own deadline is a fault", n)
	}
}

// cadence checks the background read of line is due exactly d after its
// first read stamped it, whether that read was answered or, for a failure
// type, failed on an answer with no envelope and recorded that type.
func cadence(line string, failure metrics.ErrorType) func(*testing.T, time.Duration) {
	return func(t *testing.T, d time.Duration) {
		fp := answeredPlex(t)
		if failure != "" {
			fp.Answer(line, plextest.Answer{Body: `{}`})
		}
		srv := newWalkServer(t, fp, movies)
		srv.refreshBackground(t.Context())
		for _, typ := range backgroundErrorTypes {
			want := 0.0
			if typ == failure {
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
		}{{0, 1}, {d - time.Nanosecond, 1}, {time.Nanosecond, 2}} {
			time.Sleep(step.sleep)
			if step.sleep != 0 {
				srv.refreshBackground(t.Context())
			}
			if n := reads(fp, line); n != step.want {
				t.Errorf("%q read %d times by the pass %v after the first, want %d", line, n, time.Since(start), step.want)
			}
		}
	}
}

func boundActivitiesFresh(t *testing.T, d time.Duration) {
	fp := newFakePlex(t)
	fp.Answer("GET /activities", plextest.Answer{Body: `{"MediaContainer":{"Activity":[{"uuid":"a","type":"butler.task","progress":40}]}}`})
	srv := newWalkServer(t, fp, movies)
	srv.refreshActivities(t.Context())
	freshFor(t, d, func() int { return len(series(t, srv, metrics.DescActivityProgress)) })
}

func boundPrefsFresh(t *testing.T, d time.Duration) {
	fp := newFakePlex(t)
	fp.Answer("GET /:/prefs", plextest.Answer{Body: prefsBody("true", "3600")})
	srv := newWalkServer(t, fp, movies)
	srv.refreshPrefs(t.Context())
	freshFor(t, d, func() int { return len(series(t, srv, metrics.DescScanInterval)) })
}

// freshFor checks a series read now is published d later and gone 1 ns after.
func freshFor(t *testing.T, d time.Duration, published func() int) {
	t.Helper()
	time.Sleep(d)
	if n := published(); n != 1 {
		t.Errorf("series published %v after the read = %d, want 1", d, n)
	}
	time.Sleep(time.Nanosecond)
	if n := published(); n != 0 {
		t.Errorf("series published %v after the read = %d, want 0", d+time.Nanosecond, n)
	}
}

const walkLine = "GET /library/sections/1/all"

func walkLoop(t *testing.T, sectionsRead bool) (*fakePlex, *Server, context.CancelFunc) {
	t.Helper()
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, movies)
	fp.SetItems("1", movieRow(1, 10))
	srv.background.sectionsRead = sectionsRead
	ctx, cancel := context.WithCancel(t.Context())
	go srv.RunLibraryWalkLoop(ctx)
	return fp, srv, cancel
}

// boundWalkStart: the section list is read 1 s in, and the loop sees it on
// its next tick.
func boundWalkStart(t *testing.T, d time.Duration) {
	fp, srv, cancel := walkLoop(t, false)
	time.Sleep(time.Second)
	srv.mu.Lock()
	srv.background.sectionsRead = true
	srv.mu.Unlock()
	time.Sleep(d - time.Second - time.Nanosecond)
	synctest.Wait()
	if n := readsOf(fp, walkLine); n != 0 {
		t.Errorf("the walk read the library %d times before the %v tick, want 0", n, d)
	}
	time.Sleep(time.Nanosecond)
	synctest.Wait()
	if n := readsOf(fp, walkLine); n == 0 {
		t.Errorf("the walk had not read the library at the %v tick", d)
	}
	cancel()
	synctest.Wait()
}

func boundWalkInterval(t *testing.T, d time.Duration) {
	fp, _, cancel := walkLoop(t, true)
	synctest.Wait()
	pass := readsOf(fp, walkLine)
	if pass == 0 {
		t.Fatal("Setup: the first walk read nothing")
	}
	start := time.Now()
	for _, step := range []struct {
		sleep  time.Duration
		passes int
	}{{d - time.Nanosecond, 1}, {time.Nanosecond, 2}, {d, 3}} {
		time.Sleep(step.sleep)
		synctest.Wait()
		if n := readsOf(fp, walkLine); n != step.passes*pass {
			t.Errorf("library reads %v after the first walk = %d, want %d passes of %d", time.Since(start), n, step.passes, pass)
		}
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
// fan-out after it gets a deadline of its own.
func boundMetadataAfterList(t *testing.T, d time.Duration) {
	fp := filmPlex(t, "700")
	fp.SetSessions(playingRow("s1", "700", plexapi.PlayerPlaying))
	slowly(fp, 20*time.Second, "/status/sessions")
	fp.Hang("GET /library/metadata/700")
	srv := New(fp.client(t))
	start := time.Now()
	srv.refreshSessions(t.Context())
	if took := time.Since(start); took != 20*time.Second+d {
		t.Errorf("a poll whose list answered 20s in and whose metadata read hangs took %v, want %v", took, 20*time.Second+d)
	}
	if n := errorsOf(srv, metrics.ErrorMetadataFetch); n != 1 {
		t.Errorf("metadata_fetch errors = %v, want 1", n)
	}
}

// boundMetadataShared: four reads answer 20 s in and free the slot the fifth
// waits for, which then hangs, so a deadline per worker would let it run 20 s
// longer.
func boundMetadataShared(t *testing.T, d time.Duration) {
	keys := []string{"700", "701", "702", "703", "704"}
	fp := filmPlex(t, keys...)
	slowly(fp, 20*time.Second, "/library/metadata/700", "/library/metadata/701", "/library/metadata/702", "/library/metadata/703")
	fp.Hang("GET /library/metadata/704")
	srv := New(fp.client(t))
	work := make([]sessionWork, len(keys))
	for i, key := range keys {
		work[i] = sessionWork{sess: &plexapi.Item{SessionKey: "s" + key, RatingKey: key}, state: plexapi.PlayerPlaying, keyUsable: true}
	}
	start := time.Now()
	srv.fetchSessionMedia(t.Context(), work)
	if !slices.Contains(fp.Requests(), "GET /library/metadata/704") {
		t.Fatal("Setup: the fifth metadata read never reached Plex")
	}
	if took := time.Since(start); took != d {
		t.Errorf("the fan-out ended after %v, want %v from its start", took, d)
	}
}
