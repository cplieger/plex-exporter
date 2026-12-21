package server

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/plex-exporter/internal/library"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plexapi/v4"
	"github.com/cplieger/plexapi/v4/plextest"
)

// plextest models no artist item listing, so an artist library's counts are
// scripted on their exact keys.
func countRoute(section string, typ int) string {
	q := url.Values{"X-Plex-Container-Start": {"0"}, "X-Plex-Container-Size": {"1"}}
	if typ > 0 {
		q.Set("type", strconv.Itoa(typ))
	}
	return "GET /library/sections/" + section + "/all?" + q.Encode()
}

func total(n int) plextest.Answer {
	return plextest.Answer{Body: fmt.Sprintf(`{"MediaContainer":{"totalSize":%d}}`, n)}
}

var failed = plextest.Answer{Status: http.StatusInternalServerError}

func stock(typ string, first, n int) []plexapi.Item {
	out := make([]plexapi.Item, n)
	for i := range out {
		out[i] = plexapi.Item{RatingKey: strconv.Itoa(first + i), Type: typ}
	}
	return out
}

func TestRefreshLibraryItems_counts_by_type(t *testing.T) {
	fp := newFakePlex(t)
	fp.SetSections(
		plexapi.Section{Key: "1", Title: "Movies", Type: plexapi.SectionTypeMovie},
		plexapi.Section{Key: "2", Title: "TV Shows", Type: plexapi.SectionTypeShow},
	)
	fp.SetItems("1", stock("movie", 1, 150)...)
	fp.SetItems("2", slices.Concat(stock("show", 1001, 25), stock(plexapi.TypeEpisode, 2001, 500))...)
	fp.Answer(countRoute("3", 10), total(2000))
	srv := New(fp.client(t))
	srv.Libraries = []library.Library{
		{ID: "1", Name: "Movies", Type: library.TypeMovie},
		{ID: "2", Name: "TV Shows", Type: library.TypeShow},
		{ID: "3", Name: "Music", Type: library.TypeArtist},
	}

	srv.refreshLibraryItems(t.Context())

	srv.mu.Lock()
	defer srv.mu.Unlock()

	if srv.Libraries[0].ItemsCount != 150 {
		t.Errorf("Movies ItemsCount = %d, want 150", srv.Libraries[0].ItemsCount)
	}
	if srv.Libraries[1].ItemsCount != 500 {
		t.Errorf("TV Shows ItemsCount = %d, want 500 (episodes)", srv.Libraries[1].ItemsCount)
	}
	if srv.Libraries[2].ItemsCount != 2000 {
		t.Errorf("Music ItemsCount = %d, want 2000 (tracks)", srv.Libraries[2].ItemsCount)
	}
}

func TestRefreshLibraryItems_no_libraries_is_noop(t *testing.T) {
	fp := newFakePlex(t)
	srv := New(fp.client(t))
	srv.Libraries = nil

	srv.refreshLibraryItems(t.Context())

	if got := fp.Requests(); len(got) != 0 {
		t.Errorf("requests = %q, want none with no libraries", got)
	}
	if len(srv.Libraries) != 0 {
		t.Errorf("libraries count = %d, want 0", len(srv.Libraries))
	}
}

// An artist library counts tracks (type 10) first, then type 7, then the
// section's default; a zero or a failed read moves on to the next.
func TestRefreshLibraryItems_artist_fallback(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		tracks, seven, deflt plextest.Answer
		want                 int64
		asked                []int
	}{
		{"tracks zero", total(0), total(350), total(50), 350, []int{10, 7}},
		{"tracks failed", failed, total(777), total(50), 777, []int{10, 7}},
		{"tracks and type 7 zero", total(0), total(0), total(99), 99, []int{10, 7, 0}},
		{"tracks and type 7 failed", failed, failed, total(42), 42, []int{10, 7, 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fp := newFakePlex(t)
			fp.SetSections(plexapi.Section{Key: "1", Title: "Music", Type: "artist"})
			fp.Answer(countRoute("1", 10), tc.tracks)
			fp.Answer(countRoute("1", 7), tc.seven)
			fp.Answer(countRoute("1", 0), tc.deflt)
			srv := New(fp.client(t))
			srv.Libraries = []library.Library{
				{ID: "1", Name: "Music", Type: library.TypeArtist},
			}

			srv.refreshLibraryItems(t.Context())

			srv.mu.Lock()
			got := srv.Libraries[0]
			srv.mu.Unlock()
			if got.ItemsCount != tc.want || !got.ItemsKnown {
				t.Errorf("Music = (%d, known %t), want (%d, known true)", got.ItemsCount, got.ItemsKnown, tc.want)
			}
			var want []string
			for _, typ := range tc.asked {
				want = append(want, countRoute("1", typ))
			}
			if got := fp.Requests(); !slices.Equal(got, want) {
				t.Errorf("requests = %q, want %q", got, want)
			}
		})
	}
}

// library.Build keeps a section id plexapi refuses off this path, so this
// pins tryItemCount's error arm rather than the library's refusal, which
// TestBuild_skips_a_section_id_plexapi_refuses owns.
func TestFillItemCount_a_key_plexapi_refuses_counts_one_error_and_no_fetch(t *testing.T) {
	fp := newFakePlex(t)
	srv := New(fp.client(t))
	lb := library.Library{ID: "not-numeric", Name: "Bad Section", Type: library.TypeMovie}

	srv.fillItemCount(t.Context(), &lb)

	if got := fp.Requests(); len(got) != 0 {
		t.Errorf("requests = %q, want none: the read of a section id plexapi.RatingKey.Validate refuses must fail before a request is built", got)
	}
	if lb.ItemsCount != 0 {
		t.Errorf("ItemsCount = %d, want 0 (a refused section id was never read)", lb.ItemsCount)
	}
	if lb.ItemsKnown {
		t.Error("ItemsKnown = true, want false: a refused section id was never read")
	}
	srv.mu.Lock()
	got := srv.ErrorCounts["library_items"]
	srv.mu.Unlock()
	if got != 1 {
		t.Errorf("ErrorCounts[library_items] = %v, want 1", got)
	}
}

// A library directory plexapi refuses publishes no plex_library_* series at
// all, so Refresh's counter is the only sign it was dropped; the refusal
// itself is TestBuild_skips_a_section_id_plexapi_refuses's subject.
func TestRefresh_a_refused_library_id_counts_one_library_items_error(t *testing.T) {
	fp := newRefreshPlex(t, `{"title":"Movies","id":"1","type":"movie"},{"title":"Zero","id":"0","type":"movie"}`)
	fp.SetIdentity(&plexapi.ServerIdentity{
		FriendlyName: "Plex", MachineIdentifier: "id1", Version: "1.0", Platform: "Linux", PlatformVersion: "6.1",
	})
	fp.SetSections(plexapi.Section{Key: "1", Title: "Movies", Type: plexapi.SectionTypeMovie})
	fp.SetItems("1", stock("movie", 1, 150)...)
	srv := New(fp.client(t))
	srv.Pace = nil

	if err := srv.Refresh(t.Context()); err != nil {
		t.Fatalf("Refresh() error: %v", err)
	}

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if len(srv.Libraries) != 1 {
		t.Fatalf("libraries = %d, want 1: an id plexapi.RatingKey.Validate refuses must not be published", len(srv.Libraries))
	}
	if srv.Libraries[0].ID != "1" {
		t.Errorf("published library ID = %q, want the canonical id 1", srv.Libraries[0].ID)
	}
	if got := srv.ErrorCounts["library_items"]; got != 1 {
		t.Errorf("ErrorCounts[library_items] = %v, want 1: the dropped directory reaches an operator through this counter alone", got)
	}
}

// libItemsGauge returns the plex_library_items value for the named library and
// whether the gauge was published for it at all.
func libItemsGauge(t *testing.T, srv *Server, libName string) (float64, bool) {
	t.Helper()
	for _, m := range series(t, srv, metrics.DescLibItems) {
		if m.labels["library"] == libName {
			return m.value, true
		}
	}
	return 0, false
}

func TestRefreshLibraryItems_successful_zero_is_published_as_zero(t *testing.T) {
	// A library emptied to exactly zero items answers 0, and that answer is
	// authoritative: it replaces the last count read and reaches the gauge as 0
	// rather than leaving the stale value in place forever.
	fp := newFakePlex(t)
	fp.SetSections(plexapi.Section{Key: "1", Title: "Movies", Type: plexapi.SectionTypeMovie})
	srv := New(fp.client(t))
	srv.ID = "id1"
	srv.Name = "Srv"
	srv.Libraries = []library.Library{
		{ID: "1", Name: "Movies", Type: library.TypeMovie, ItemsCount: 900, ItemsKnown: true},
	}

	srv.refreshLibraryItems(t.Context())

	srv.mu.Lock()
	got := srv.Libraries[0]
	srv.mu.Unlock()
	if got.ItemsCount != 0 || !got.ItemsKnown {
		t.Errorf("Movies = (%d, known %t), want (0, known true) after a successful zero answer",
			got.ItemsCount, got.ItemsKnown)
	}

	val, published := libItemsGauge(t, srv, "Movies")
	if !published {
		t.Fatal("plex_library_items{library=Movies} absent, want it published at 0")
	}
	if val != 0 {
		t.Errorf("plex_library_items{library=Movies} = %v, want 0", val)
	}
}

func TestRefreshLibraryItems_fetch_failure_keeps_previous_count(t *testing.T) {
	// A query that fails is not an answer, so the previous count stands and the
	// gauge does not move: an outage must never read as a collapse.
	fp := newFakePlex(t)
	fp.Answer("GET /library/sections/1/all?*", failed)
	srv := New(fp.client(t))
	srv.ID = "id1"
	srv.Name = "Srv"
	srv.Libraries = []library.Library{
		{ID: "1", Name: "Movies", Type: library.TypeMovie, ItemsCount: 900, ItemsKnown: true},
	}

	srv.refreshLibraryItems(t.Context())

	if !requested(fp, "GET", "/library/sections/1/all") {
		t.Fatal("refreshLibraryItems never read the Movies count")
	}
	srv.mu.Lock()
	got := srv.Libraries[0]
	srv.mu.Unlock()
	if got.ItemsCount != 900 || !got.ItemsKnown {
		t.Errorf("Movies = (%d, known %t), want (900, known true) preserved across a failed fetch",
			got.ItemsCount, got.ItemsKnown)
	}

	val, published := libItemsGauge(t, srv, "Movies")
	if !published {
		t.Fatal("plex_library_items{library=Movies} absent, want the previous count still published")
	}
	if val != 900 {
		t.Errorf("plex_library_items{library=Movies} = %v, want 900 (unchanged by a failed fetch)", val)
	}
}

func TestRefreshLibraryItems_unread_library_publishes_nothing(t *testing.T) {
	// A library whose count has never been read is not published as a zero, so
	// a fetch failing from the very first refresh emits no series at all.
	fp := newFakePlex(t)
	fp.Answer("GET /library/sections/1/all?*", failed)
	srv := New(fp.client(t))
	srv.ID = "id1"
	srv.Name = "Srv"
	srv.Libraries = []library.Library{
		{ID: "1", Name: "Movies", Type: library.TypeMovie},
	}

	srv.refreshLibraryItems(t.Context())

	if !requested(fp, "GET", "/library/sections/1/all") {
		t.Fatal("refreshLibraryItems never read the Movies count")
	}
	if val, published := libItemsGauge(t, srv, "Movies"); published {
		t.Errorf("plex_library_items{library=Movies} = %v, want absent for a count never read", val)
	}
}

func TestRefreshLibraryItems_a_spent_deadline_skips_one_read_per_library(t *testing.T) {
	// plex_refresh_deadline_exceeded_total counts reads skipped, and
	// PlexExporterRefreshIncomplete's threshold is built on one item count per
	// library (docs/monitoring.md, alerts/promql.yaml). An artist library has
	// three metadata types to try; once the tracks read has spent the
	// deadline, the other two never reach Plex.
	synctest.Test(t, func(t *testing.T) {
		tracks := countRoute("1", 10)
		fp := newFakePlex(t)
		hangUntil(t, fp, context.DeadlineExceeded, tracks)
		srv := New(fp.client(t))
		srv.Libraries = []library.Library{
			{ID: "1", Name: "Music", Type: library.TypeArtist},
		}
		ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
		defer cancel()

		srv.refreshLibraryItems(ctx)

		if got := fp.Requests(); !slices.Equal(got, []string{tracks}) {
			t.Errorf("requests = %q, want only the tracks count %q", got, tracks)
		}
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if n := srv.deadlineMisses["library_items"]; n != 1 {
			t.Errorf("library_items deadline misses = %v, want 1 for one library whose count read ran out of time", n)
		}
	})
}
