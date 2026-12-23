package server

import (
	"net/http"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/plex-exporter/internal/history"
	"github.com/cplieger/plex-exporter/internal/library"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plex-exporter/internal/pacer"
	"github.com/cplieger/plexapi/v4"
)

// shortPage is the row count the fake server answers a walkPageSize or
// history page-size request with, so every page boundary falls between the
// readers' own page multiples. Five such pages hold 1500 rows, more than
// ceil(1500/500)+1 requests: a reader bounded by request count stops short.
const shortPage = 300

// pacedServer runs a real shared pacer. Call it inside the synctest bubble,
// so the bubble's clock stamps every request.
func pacedServer(t *testing.T) (*fakePlex, *Server, func() []time.Time) {
	t.Helper()
	fp := newFakePlex(t)
	fp.SetPageCap(shortPage)
	fp.SetSections(sectionsOf([]library.Library{movies})...)
	var mu sync.Mutex
	var at []time.Time
	fp.setStep(func(r *http.Request, next http.RoundTripper) (*http.Response, error) {
		mu.Lock()
		at = append(at, time.Now())
		mu.Unlock()
		return next.RoundTrip(r)
	})
	client := fp.client(t)
	srv := New(client)
	srv.Pace = pacer.New(pacer.DefaultInterval)
	srv.History = history.New(client, srv.Pace)
	srv.Name, srv.ID = "srv", "mid"
	srv.Libraries = []library.Library{movies}
	return fp, srv, func() []time.Time {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(at)
	}
}

// busiestSecond returns the most requests that start inside any one-second
// window.
func busiestSecond(at []time.Time) int {
	most := 0
	for i := range at {
		n := 0
		for _, u := range at {
			if !u.Before(at[i]) && u.Before(at[i].Add(time.Second)) {
				n++
			}
		}
		most = max(most, n)
	}
	return most
}

func TestWalkPass_short_pages_stay_under_two_requests_a_second(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fp, srv, requests := pacedServer(t)
		fp.SetItems("1", manyMovies(1, 5*shortPage)...)
		srv.History = nil
		srv.walkPass(t.Context(), false)

		// manyMovies sizes rows 1000 to 2499 bytes; their sum is 2624250.
		if v, ok := valueOf(t, srv, metrics.DescResolutionBytes, libMatch("1", "video_resolution", "1080")); !ok || v != 2624250 {
			t.Errorf("1080 bytes after five %d-row pages = %v (present %v), want 2624250", shortPage, v, ok)
		}
		at := requests()
		if len(at) != 5 {
			t.Errorf("catalog page requests = %d, want 5", len(at))
		}
		if n := busiestSecond(at); n > 2 {
			t.Errorf("busiest second of the walk held %d requests (at %v), want at most 2", n, at)
		}
	})
}

func TestWalkLibrary_a_show_year_read_waits_for_its_own_slot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fp, srv, requests := pacedServer(t)
		fp.SetSections(sectionsOf([]library.Library{shows})...)
		fp.SetItems("2", episodeRow(1, 1, 7))
		srv.Libraries, srv.History = []library.Library{shows}, nil
		lib := shows
		if !srv.walkLibrary(t.Context(), &lib, 0) {
			t.Fatal("Setup: walkLibrary() = false, want the listing read")
		}
		if !slices.Contains(fp.Requests(), "GET /library/metadata/40") {
			t.Fatal("Setup: the ranked show's year read never reached Plex")
		}
		at := requests()
		for i := 1; i < len(at); i++ {
			if gap := at[i].Sub(at[i-1]); gap != pacer.DefaultInterval {
				t.Errorf("request %d of the show walk started %v after the one before, want %v", i+1, gap, pacer.DefaultInterval)
			}
		}
	})
}

func TestBootstrap_short_pages_stay_under_two_requests_a_second(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fp, srv, requests := pacedServer(t)
		plays := make([]plexapi.HistoryEntry, 5*shortPage)
		for i := range plays {
			plays[i] = plexapi.HistoryEntry{RatingKey: "10", ViewedAt: int64(1700000000 + i)}
		}
		fp.SetHistory(plays...)
		if st := srv.History.Bootstrap(t.Context()); st != history.StatusUnconfirmed {
			t.Fatalf("Bootstrap() over five %d-row pages = %q, want unconfirmed", shortPage, st)
		}
		if got, want := srv.History.Visit(10, 0), int64(1700000000+5*shortPage-1); got != want {
			t.Errorf("Visit(10, 0) = %d, want %d from the last page", got, want)
		}
		at := requests()
		if len(at) != 6 {
			t.Errorf("history page requests = %d, want 6: five pages and the rowless answer that ends a history walk", len(at))
		}
		if n := busiestSecond(at); n > 2 {
			t.Errorf("busiest second of the history read held %d requests (at %v), want at most 2", n, at)
		}
	})
}
