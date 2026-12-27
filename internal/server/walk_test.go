package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/plex-exporter/internal/history"
	"github.com/cplieger/plex-exporter/internal/library"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plex-exporter/internal/sessions"
	"github.com/cplieger/plexapi/v4"
	"github.com/cplieger/plexapi/v4/plextest"
)

var (
	movies = library.Library{ID: "1", Name: "Movies", Type: library.TypeMovie}
	shows  = library.Library{ID: "2", Name: "TV", Type: library.TypeShow}
)

func libMatch(id string, extra ...string) map[string]string {
	m := map[string]string{"library_id": id}
	for i := 0; i+1 < len(extra); i += 2 {
		m[extra[i]] = extra[i+1]
	}
	return m
}

// manyMovies returns n movie rows keyed from base, so a library spans
// several walk pages.
func manyMovies(base, n int) []plexapi.Item {
	rows := make([]plexapi.Item, n)
	for i := range rows {
		rows[i] = movieRow(base+i, 1000+i)
	}
	return rows
}

func episodeRow(season, episode, size int) plexapi.Item {
	return plexapi.Item{
		RatingKey: "50", Type: plexapi.TypeEpisode, GrandparentRatingKey: "40", GrandparentTitle: "Show",
		ParentIndex: plexapi.FlexInt(season), Index: plexapi.FlexInt(episode), AddedAt: 1800000000,
		Media: []plexapi.Media{{Part: []plexapi.Part{{Size: sized(int64(size))}}}},
	}
}

func moviePage(start int) string {
	return fmt.Sprintf("GET /library/sections/1/all?X-Plex-Container-Size=%d&X-Plex-Container-Start=%d&includeGuids=1&type=%d", walkPageSize, start, walkTypeMovie)
}

// pageStart is the start a listing request asks for, 0 when it sends none.
func pageStart(r *http.Request) int {
	n, _ := strconv.Atoi(r.URL.Query().Get("X-Plex-Container-Start"))
	return n
}

func rowsJSON(t *testing.T, items []plexapi.Item) string {
	t.Helper()
	b, err := json.Marshal(items)
	if err != nil {
		t.Fatalf("Setup: %v", err)
	}
	return string(b)
}

const historyRoute = "GET /status/sessions/history/all?*"

// onePlay is a history with one play, of an item no test library holds.
var onePlay = plextest.Answer{Body: `{"MediaContainer":{"offset":0,"size":1,"totalSize":1,"Metadata":[{"historyKey":"/status/sessions/history/1","ratingKey":"99","viewedAt":1700000000}]}}`}

// queueHistory answers one full history read with the raw rows of a
// testdata file in one page. Every other history request answers 500, so only
// this page can succeed. 500 rows is the history reader's page size.
func queueHistory(t *testing.T, fp *fakePlex, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatalf("Setup: read %s: %v", name, err)
	}
	var rows []json.RawMessage
	if err := json.Unmarshal(raw, &rows); err != nil {
		t.Fatalf("Setup: decode %s: %v", name, err)
	}
	const page = "GET /status/sessions/history/all?sort=viewedAt:asc&viewedAt>=0&X-Plex-Container-Start=0&X-Plex-Container-Size=500"
	n := len(rows)
	fp.Answer(historyRoute, plextest.Answer{Status: http.StatusInternalServerError})
	fp.Queue(page, plextest.Answer{Body: fmt.Sprintf(`{"MediaContainer":{"offset":0,"size":%d,"totalSize":%d,"Metadata":%s}}`, n, n, raw)})
	return page
}

func neverBytes(t *testing.T, srv *Server, lib string) (float64, bool) {
	t.Helper()
	return valueOf(t, srv, metrics.DescWatchAgeBytes, libMatch(lib, "last_watched", "never"))
}

func TestWalkPass_publishes_largest_items_and_watch_figures(t *testing.T) {
	fp := newFakePlex(t)
	played := time.Now().Add(-time.Hour).Unix()
	srv := newWalkServer(t, fp, movies)
	fp.SetItems("1", movieRow(10, 500), movieRow(11, 900))
	fp.SetHistory(plexapi.HistoryEntry{RatingKey: "10", ViewedAt: played})
	bootstrap(t, srv, history.StatusComplete)
	srv.walkPass(t.Context(), false)

	if v, ok := neverBytes(t, srv, "1"); !ok || v != 900 {
		t.Errorf("never-played bytes = %v (present %v), want 900 for the item without a play", v, ok)
	}
	if v, ok := valueOf(t, srv, metrics.DescTopItemBytes, libMatch("1", "rating_key", "11", "title", "Movie 11", "year", "2001")); !ok || v != 900 {
		t.Errorf("top item 11 bytes = %v (present %v), want 900", v, ok)
	}
	if v, _ := valueOf(t, srv, metrics.DescTopItemLastPlayed, libMatch("1", "rating_key", "10")); v != float64(played) {
		t.Errorf("top item 10 last played = %v, want %d", v, played)
	}
	if v, ok := valueOf(t, srv, metrics.DescTopItemLastPlayed, libMatch("1", "rating_key", "11")); !ok || v != 0 {
		t.Errorf("top item 11 last played = %v (present %v), want 0 for no recorded play", v, ok)
	}
	if v, _ := valueOf(t, srv, metrics.DescWatchAgeComplete, nil); v != 1 {
		t.Errorf("watch_age_complete = %v, want 1", v)
	}
	if v, _ := valueOf(t, srv, metrics.DescWalkComplete, nil); v != 1 {
		t.Errorf("walk_complete = %v, want 1", v)
	}
}

// A failed library keeps its previous figures and its plays.
func TestWalkPass_failed_library_keeps_its_watched_set(t *testing.T) {
	fp := newFakePlex(t)
	now := time.Now()
	other := library.Library{ID: "2", Name: "Other", Type: library.TypeMovie}
	srv := newWalkServer(t, fp, movies, other)
	lib1 := manyMovies(100, walkPageSize+5)
	fp.SetItems("1", lib1...)
	fp.SetItems("2", movieRow(900, 10))
	// Item 602 sits on the second page, the one that fails below.
	plays := []plexapi.HistoryEntry{{RatingKey: "602", ViewedAt: now.Add(-48 * time.Hour).Unix()}, {RatingKey: "900", ViewedAt: now.Add(-time.Hour).Unix()}}
	fp.SetHistory(plays...)
	bootstrap(t, srv, history.StatusComplete)
	srv.walkPass(t.Context(), false)
	before, ok := valueOf(t, srv, metrics.DescResolutionBytes, libMatch("1", "video_resolution", "1080"))
	if !ok {
		t.Fatal("Setup: no 1080 bytes series after the first walk")
	}

	faulted := 0
	fp.setStep(func(r *http.Request, next http.RoundTripper) (*http.Response, error) {
		if r.URL.Path == "/library/sections/1/all" && pageStart(r) > 0 {
			faulted++
			return marked(r, http.StatusInternalServerError), nil
		}
		return next.RoundTrip(r)
	})
	srv.walkPass(t.Context(), false)
	if faulted != 1 {
		t.Fatalf("Setup: library 1's later page was faulted %d times, want once", faulted)
	}
	if got, _ := valueOf(t, srv, metrics.DescResolutionBytes, libMatch("1", "video_resolution", "1080")); got != before {
		t.Errorf("1080 bytes after a failed walk = %v, want the previous %v", got, before)
	}
	if srv.History.LastPlay(602) == 0 {
		t.Error("LastPlay(602) = 0 after a pass where its library failed, want its play kept")
	}
	if v, ok := valueOf(t, srv, metrics.DescWalkComplete, nil); !ok || v != 0 {
		t.Errorf("walk_complete = %v (present %v) after a failed library, want 0", v, ok)
	}

	// A new item lands in library 1, already read this pass, and is played
	// while library 2 is being read.
	var added sync.Once
	fp.setStep(func(r *http.Request, next http.RoundTripper) (*http.Response, error) {
		if r.URL.Path == "/library/sections/2/all" {
			added.Do(func() {
				fp.SetItems("1", append(lib1, movieRow(901, 10))...)
				fp.SetHistory(append(plays, plexapi.HistoryEntry{RatingKey: "901", ViewedAt: time.Now().Unix() + 5})...)
				if err := srv.History.Incremental(t.Context()); err != nil {
					t.Errorf("Incremental() error = %v", err)
				}
			})
		}
		return next.RoundTrip(r)
	})
	srv.walkPass(t.Context(), false)
	if got, _ := valueOf(t, srv, metrics.DescResolutionBytes, libMatch("1", "video_resolution", "1080")); got != before {
		t.Errorf("1080 bytes after the recovered walk = %v, want %v", got, before)
	}
	if srv.History.LastPlay(901) == 0 {
		t.Error("LastPlay(901) = 0, want the play made during the pass kept")
	}
	if v, ok := valueOf(t, srv, metrics.DescWalkComplete, nil); !ok || v != 1 {
		t.Errorf("walk_complete = %v (present %v) after the recovered walk, want 1", v, ok)
	}
}

// Watch figures publish only from a walk stamped with the history
// generation that is current now.
func TestWalkPass_watch_figures_wait_for_a_walk_at_the_current_generation(t *testing.T) {
	setup := func(t *testing.T) (*fakePlex, *Server) {
		fp := newFakePlex(t)
		srv := newWalkServer(t, fp, movies)
		fp.SetItems("1", movieRow(10, 500))
		fp.Answer(historyRoute, onePlay)
		return fp, srv
	}
	absent := func(t *testing.T, srv *Server, when string) {
		t.Helper()
		if v, ok := neverBytes(t, srv, "1"); ok {
			t.Errorf("%s: watch-age series present (%v), want absent", when, v)
		}
		if _, ok := valueOf(t, srv, metrics.DescTopItemLastPlayed, libMatch("1")); ok {
			t.Errorf("%s: last-played series present, want absent", when)
		}
		if v, ok := valueOf(t, srv, metrics.DescWatchAgeComplete, nil); !ok || v != 0 {
			t.Errorf("%s: watch_age_complete = %v (present %v), want 0", when, v, ok)
		}
	}

	t.Run("walked_while_history_failed", func(t *testing.T) {
		fp, srv := setup(t)
		bootstrap(t, srv, history.StatusComplete)
		srv.walkPass(t.Context(), false)
		fp.Answer(historyRoute, plextest.Answer{Status: http.StatusInternalServerError})
		bootstrap(t, srv, history.StatusFailed)
		srv.walkPass(t.Context(), false)
		fp.Answer(historyRoute, onePlay)
		bootstrap(t, srv, history.StatusComplete)
		absent(t, srv, "after recovery, before the re-walk")
		srv.walkPass(t.Context(), true)
		if _, ok := neverBytes(t, srv, "1"); !ok {
			t.Error("after the re-walk: watch-age series absent, want present")
		}
	})

	t.Run("old_nonzero_stamp", func(t *testing.T) {
		fp, srv := setup(t)
		bootstrap(t, srv, history.StatusComplete)
		srv.walkPass(t.Context(), false)
		if srv.stampOf("1") == 0 {
			t.Fatal("Setup: the first walk was not stamped")
		}
		fp.Answer(historyRoute, plextest.Answer{Status: http.StatusInternalServerError})
		bootstrap(t, srv, history.StatusFailed)
		fp.Answer(historyRoute, onePlay)
		bootstrap(t, srv, history.StatusComplete)
		absent(t, srv, "stamped by an older complete generation")
	})

	t.Run("bootstrap_during_the_walk", func(t *testing.T) {
		fp, srv := setup(t)
		fp.SetItems("1", manyMovies(10, walkPageSize+1)...)
		bootstrap(t, srv, history.StatusComplete)
		var rebuilt sync.Once
		ran := false
		fp.setStep(func(r *http.Request, next http.RoundTripper) (*http.Response, error) {
			if r.URL.Path == "/library/sections/1/all" && pageStart(r) > 0 {
				rebuilt.Do(func() {
					ran = true
					if st := srv.History.Bootstrap(t.Context()); st != history.StatusComplete {
						t.Errorf("Bootstrap() during the walk = %q, want complete", st)
					}
				})
			}
			return next.RoundTrip(r)
		})
		srv.walkPass(t.Context(), false)
		if !ran {
			t.Fatal("Setup: the walk asked no later page, so no rebuild ran during it")
		}
		if got := srv.stampOf("1"); got != 0 {
			t.Errorf("stamp = %d for a walk spanning a rebuild, want 0", got)
		}
		absent(t, srv, "walk spanning a rebuild")
	})
}

// Plex answers its history, then none of it, as it does when it has just
// started, then all of it again. A watched film never reads as never played.
func TestWalkPass_watch_figures_stay_while_Plex_lists_no_plays(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		fp := newFakePlex(t)
		srv := newWalkServer(t, fp, movies)
		fp.SetItems("1", movieRow(10, 500), movieRow(11, 900))
		play := plexapi.HistoryEntry{RatingKey: "10", ViewedAt: time.Now().Add(-time.Hour).Unix()}
		fp.SetHistory(play)
		bootstrap(t, srv, history.StatusComplete)
		srv.walkPass(t.Context(), false)
		confirmed := time.Now().Unix()
		figures := func(when string, wantSuccess int64) {
			t.Helper()
			if v, ok := neverBytes(t, srv, "1"); !ok || v != 900 {
				t.Errorf("%s: never-played bytes = %v (present %v), want 900", when, v, ok)
			}
			if v, _ := valueOf(t, srv, metrics.DescTopItemLastPlayed, libMatch("1", "rating_key", "10")); int64(v) != play.ViewedAt {
				t.Errorf("%s: last play of 10 = %v, want %d", when, v, play.ViewedAt)
			}
			if v, _ := valueOf(t, srv, metrics.DescWatchAgeComplete, nil); v != 1 {
				t.Errorf("%s: watch_age_complete = %v, want 1", when, v)
			}
			if v, _ := valueOf(t, srv, metrics.DescWatchHistoryConfirmed, libMatch("1")); int64(v) != wantSuccess {
				t.Errorf("%s: watch history confirmed at %v, want %d", when, v, wantSuccess)
			}
		}
		figures("at first", confirmed)

		fp.SetHistory()
		time.Sleep(26 * time.Hour)
		if err := srv.History.Incremental(t.Context()); err == nil {
			t.Error("Incremental() of an emptied history = nil, want an error")
		}
		srv.walkPass(t.Context(), false)
		figures("without plays for a day", confirmed)

		// Somebody watched film 11 meanwhile. The tables learn of it with the next
		// walk, and until then they do not claim to be new.
		later := plexapi.HistoryEntry{RatingKey: "11", ViewedAt: time.Now().Add(-time.Hour).Unix()}
		fp.SetHistory(play, later)
		if err := srv.History.Incremental(t.Context()); err != nil {
			t.Fatal(err)
		}
		figures("with the plays back, before the walk", confirmed)
		srv.walkPass(t.Context(), false)
		if v, _ := neverBytes(t, srv, "1"); v != 0 {
			t.Errorf("never-played bytes after the walk = %v, want 0", v)
		}
		if v, _ := valueOf(t, srv, metrics.DescWatchHistoryConfirmed, libMatch("1")); int64(v) != time.Now().Unix() {
			t.Errorf("watch history confirmed at %v after the walk, want now", v)
		}
	})
}

// Plex lists a library empty for one pass, as with a lost mount. The plays of its
// films are still known when they are back, however long ago they were.
func TestWalkPass_a_library_empty_for_a_while_keeps_its_plays(t *testing.T) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, movies)
	film := movieRow(10, 500)
	fp.SetItems("1", film)
	played := time.Now().Add(-100 * 24 * time.Hour).Unix()
	fp.SetHistory(plexapi.HistoryEntry{RatingKey: "10", ViewedAt: played})
	bootstrap(t, srv, history.StatusComplete)
	srv.walkPass(t.Context(), false)
	fp.SetItems("1")
	srv.walkPass(t.Context(), false)
	fp.SetItems("1", film)
	srv.walkPass(t.Context(), false)
	if v, _ := valueOf(t, srv, metrics.DescTopItemLastPlayed, libMatch("1", "rating_key", "10")); int64(v) != played {
		t.Errorf("last play = %v, want %d", v, played)
	}
}

// The exporter starts while Plex lists no play: nothing is known, and the
// status says why.
func TestWalkPass_a_first_history_without_plays_publishes_no_watch_figures(t *testing.T) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, movies)
	fp.SetItems("1", movieRow(10, 500))
	if st := srv.History.Bootstrap(t.Context()); st != "empty" {
		t.Fatalf("Bootstrap() = %q, want empty", st)
	}
	srv.walkPass(t.Context(), false)
	if v, ok := neverBytes(t, srv, "1"); ok {
		t.Errorf("never-played bytes = %v, want none", v)
	}
	if _, ok := valueOf(t, srv, metrics.DescHistoryLastSuccess, nil); ok {
		t.Error("a last success is published, want none")
	}
	if v, _ := valueOf(t, srv, metrics.DescHistoryReadStatus, map[string]string{"status": "empty"}); v != 1 {
		t.Errorf(`history_read_status{status="empty"} = %v, want 1`, v)
	}
}

// With no library to read, unmatched history rows alone decide that the
// watch figures are incomplete.
func TestWalkPass_unmatched_history_rows_without_libraries_read_incomplete(t *testing.T) {
	cases := []struct {
		name    string
		history fixedHistory
		want    float64
	}{
		{name: "all_rows_matched", history: fixedHistory{{RatingKey: "10", ViewedAt: 100}}, want: 1},
		{name: "one_row_unmatched", history: fixedHistory{{RatingKey: "10", ViewedAt: 100}, {RatingKey: "x5", ViewedAt: 5}}, want: 0},
		{name: "one_deleted_item_row", history: fixedHistory{{RatingKey: "10", ViewedAt: 100}, {ViewedAt: 5}}, want: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newWalkServer(t, newFakePlex(t))
			srv.History = history.New(tc.history, noPace{})
			bootstrap(t, srv, history.StatusComplete)
			srv.walkPass(t.Context(), false)
			if v, ok := valueOf(t, srv, metrics.DescWatchAgeComplete, nil); !ok || v != tc.want {
				t.Errorf("watch_age_complete with no libraries = %v (present %v), want %v", v, ok, tc.want)
			}
		})
	}
}

func TestWalkPass_unmatched_history_rows_hide_watch_completeness(t *testing.T) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, movies)
	fp.SetItems("1", movieRow(10, 500))
	srv.History = history.New(fixedHistory{{RatingKey: "10", ViewedAt: time.Now().Unix()}, {RatingKey: "-1", ViewedAt: 5}, {RatingKey: "11"}}, noPace{})
	bootstrap(t, srv, history.StatusComplete)
	srv.walkPass(t.Context(), false)
	if v, _ := valueOf(t, srv, metrics.DescHistoryUnmatched, nil); v != 2 {
		t.Errorf("history_unmatched_rows = %v, want 2", v)
	}
	if v, ok := valueOf(t, srv, metrics.DescWatchAgeComplete, nil); !ok || v != 0 {
		t.Errorf("watch_age_complete = %v (present %v) with unmatched rows, want 0", v, ok)
	}
	// An unmatched row may be a play of any item, so no item may read as
	// never played and no watch-age figure may publish.
	if got := series(t, srv, metrics.DescTopItemLastPlayed); len(got) != 0 {
		t.Errorf("top-item last-played series with unmatched rows = %v, want none", got)
	}
	for _, d := range []*metrics.Desc{metrics.DescWatchAgeBytes, metrics.DescWatchAgeItems} {
		if got := series(t, srv, d); len(got) != 0 {
			t.Errorf("%s with unmatched rows = %v, want none", d.Name, got)
		}
	}
	if _, ok := valueOf(t, srv, metrics.DescTopItemBytes, libMatch("1", "rating_key", "10")); !ok {
		t.Error("top item 10 bytes absent, want the size published without its last play")
	}
}

// A fixture with the live history shape: plays of deleted items carry no
// ratingKey and some rows share one viewedAt second. Deleted-item rows are
// counted apart from unmatched ones, and both plays of the shared second
// are kept.
func TestWalkPass_deleted_item_history_rows_are_counted_apart(t *testing.T) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, movies)
	fp.SetItems("1", movieRow(10, 500), movieRow(11, 900))
	page := queueHistory(t, fp, "history-live-shape.json")
	bootstrap(t, srv, history.StatusComplete)
	var asked []string
	for _, line := range fp.Requests() {
		if strings.HasPrefix(line, "GET /status/sessions/history/all") {
			asked = append(asked, line)
		}
	}
	if !slices.Equal(asked, []string{page}) {
		t.Fatalf("Setup: history requests %q, want the scripted page %q", asked, page)
	}
	srv.walkPass(t.Context(), false)
	if v, ok := valueOf(t, srv, metrics.DescHistoryUnmatched, nil); !ok || v != 0 {
		t.Errorf("history_unmatched_rows = %v (present %v), want 0: a row without an item key is a deleted item", v, ok)
	}
	if v, _ := valueOf(t, srv, metrics.DescHistoryDeleted, nil); v != 4 {
		t.Errorf("history_deleted_item_rows = %v, want 4", v)
	}
	for _, key := range []uint64{10, 11} {
		if got := srv.History.LastPlay(key); got != 1700000200 {
			t.Errorf("LastPlay(%d) = %d, want 1700000200 from the shared second", key, got)
		}
	}
}

// A library whose byte total does not fit int64 fails its walk and keeps
// the figures of its last good walk.
func TestWalkPass_byte_total_overflow_keeps_the_last_figures(t *testing.T) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, movies)
	fp.SetItems("1", movieRow(10, 500))
	srv.walkPass(t.Context(), false)

	half := int64(1)<<62 + 1
	fp.SetItems("1",
		plexapi.Item{RatingKey: "20", Type: "movie", Title: "A", Media: []plexapi.Media{{Part: []plexapi.Part{{Size: sized(half)}}}}},
		plexapi.Item{RatingKey: "21", Type: "movie", Title: "B", Media: []plexapi.Media{{Part: []plexapi.Part{{Size: sized(half)}}}}},
	)
	srv.walkPass(t.Context(), false)
	if n := srv.ErrorCounts["library_walk"]; n != 1 {
		t.Errorf("library_walk errors = %v, want 1", n)
	}
	if v, ok := valueOf(t, srv, metrics.DescTopItemBytes, libMatch("1", "rating_key", "10")); !ok || v != 500 {
		t.Errorf("top item 10 bytes = %v (present %v), want the last good 500", v, ok)
	}
	if _, ok := valueOf(t, srv, metrics.DescTopItemBytes, libMatch("1", "rating_key", "20")); ok {
		t.Error("an item from the overflowing walk is published, want none")
	}
	if v, ok := valueOf(t, srv, metrics.DescWalkComplete, nil); !ok || v != 0 {
		t.Errorf("walk_complete = %v (present %v) after an overflowing walk, want 0", v, ok)
	}
}

func TestWalkPass_unsized_item_is_never_ranked(t *testing.T) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, movies)
	fp.SetItems("1", movieRow(10, 500), plexapi.Item{RatingKey: "11", Type: "movie", Title: "No size", Media: []plexapi.Media{{Part: []plexapi.Part{{ID: 1}}}}})
	srv.walkPass(t.Context(), false)
	if _, ok := valueOf(t, srv, metrics.DescTopItemBytes, libMatch("1", "rating_key", "11")); ok {
		t.Error("unsized item 11 is in the largest items, want it left out")
	}
	if v, _ := valueOf(t, srv, metrics.DescUnsizedItems, libMatch("1")); v != 1 {
		t.Errorf("unsized_items = %v, want 1", v)
	}
}

func TestWalkPass_recently_added_lists_ten_per_server(t *testing.T) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, movies, shows)
	var rows []plexapi.Item
	for i := range 15 {
		rows = append(rows, plexapi.Item{RatingKey: fmt.Sprint(i + 1), Type: "movie", Title: fmt.Sprintf("M%d", i+1), AddedAt: int64(1_700_000_000 + i), Media: []plexapi.Media{{Part: []plexapi.Part{{Size: sized(1)}}}}})
	}
	fp.SetItems("1", rows...)
	fp.SetItems("2", episodeRow(2, 3, 1))
	srv.walkPass(t.Context(), false)
	got := series(t, srv, metrics.DescRecentItemAdded)
	if len(got) != 10 {
		t.Fatalf("recently added series = %d, want 10", len(got))
	}
	if v, ok := valueOf(t, srv, metrics.DescRecentItemAdded, libMatch("2", "rating_key", "50", "title", "Show", "episode", "S02E03")); !ok || v != 1_800_000_000 {
		t.Errorf("newest episode = %v (present %v), want 1800000000", v, ok)
	}
	if _, ok := valueOf(t, srv, metrics.DescRecentItemAdded, libMatch("1", "rating_key", "1")); ok {
		t.Error("the oldest movie is listed, want only the 10 newest")
	}
}

// An episode row carries no show year, so a listed show takes its year
// from the show's own metadata, read once and kept across passes.
func TestWalkPass_listed_shows_carry_the_show_year(t *testing.T) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, shows)
	episode := episodeRow(2, 3, 7)
	episode.Year = 2015
	fp.SetItems("2", episode, plexapi.Item{RatingKey: "40", Type: "show", Title: "Show", Year: 2008})
	srv.walkPass(t.Context(), false)
	if _, ok := valueOf(t, srv, metrics.DescTopItemBytes, libMatch("2", "rating_key", "40", "year", "2008")); !ok {
		t.Errorf("largest show 40 series = %v, want year 2008", series(t, srv, metrics.DescTopItemBytes))
	}
	if _, ok := valueOf(t, srv, metrics.DescRecentItemAdded, libMatch("2", "rating_key", "50", "year", "2008")); !ok {
		t.Errorf("recently added show series = %v, want year 2008", series(t, srv, metrics.DescRecentItemAdded))
	}
	// A new size proves the second listing was read, not its figures kept.
	episode.Media[0].Part[0].Size = sized(8)
	fp.SetItems("2", episode)
	before := len(fp.Requests())
	srv.walkPass(t.Context(), false)
	if v, ok := valueOf(t, srv, metrics.DescTopItemBytes, libMatch("2", "rating_key", "40", "year", "2008")); !ok || v != 8 {
		t.Errorf("after a second pass largest show 40 series = %v, want 8 bytes and year 2008 kept", series(t, srv, metrics.DescTopItemBytes))
	}
	if n := fp.metadataReads(before); n != 0 {
		t.Errorf("second pass read show metadata %d times, want 0 for a show whose year is known", n)
	}
}

// A show whose metadata cannot be read is listed without a year, and the
// failed read is counted.
func TestWalkPass_failed_show_year_read_is_counted(t *testing.T) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, shows)
	fp.SetItems("2", episodeRow(1, 1, 7))
	srv.walkPass(t.Context(), false)
	if n := srv.ErrorCounts["metadata_fetch"]; n != 1 {
		t.Errorf("metadata_fetch errors = %v, want 1 for the one unreadable show", n)
	}
	if _, ok := valueOf(t, srv, metrics.DescTopItemBytes, libMatch("2", "rating_key", "40", "year", "")); !ok {
		t.Errorf("largest show 40 series = %v, want an empty year", series(t, srv, metrics.DescTopItemBytes))
	}
}

func TestWalkPass_title_label_is_bounded(t *testing.T) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, movies)
	fp.SetItems("1", plexapi.Item{RatingKey: "1", Type: "movie", Title: "\x1b[31m" + strings.Repeat("é", 5000), Media: []plexapi.Media{{Part: []plexapi.Part{{Size: sized(9)}}}}})
	srv.walkPass(t.Context(), false)
	got := series(t, srv, metrics.DescTopItemBytes)
	if len(got) != 1 {
		t.Fatalf("top item series = %d, want 1", len(got))
	}
	if l := got[0].labels["title"]; len(l) > maxLabelLen || strings.ContainsRune(l, 0x1b) || !strings.Contains(l, "é") {
		t.Errorf("title label is %d bytes (escape kept %v), want at most %d, no control runes and the text after the escape", len(l), strings.ContainsRune(l, 0x1b), maxLabelLen)
	}
}

func TestWalkPass_skips_libraries_past_the_limit(t *testing.T) {
	fp := newFakePlex(t)
	var libs []library.Library
	for i := range maxWalkedLibraries + 1 {
		libs = append(libs, library.Library{ID: fmt.Sprint(i + 1), Type: library.TypeMovie})
	}
	srv := newWalkServer(t, fp, libs...)
	for i, l := range libs {
		fp.SetItems(l.ID, movieRow(1000+i, 1))
	}
	srv.walkPass(t.Context(), false)
	if v, _ := valueOf(t, srv, metrics.DescWalkSkipped, nil); v != 1 {
		t.Errorf("walk_skipped_libraries = %v, want 1", v)
	}
	if n := len(series(t, srv, metrics.DescWalkable)); n != maxWalkedLibraries {
		t.Errorf("walkable series = %d, want %d", n, maxWalkedLibraries)
	}
	if v, ok := valueOf(t, srv, metrics.DescWalkComplete, nil); !ok || v != 0 {
		t.Errorf("walk_complete = %v (present %v) with skipped libraries, want 0", v, ok)
	}
	listed := map[string]bool{}
	for _, line := range fp.Requests() {
		if id, ok := strings.CutPrefix(line, "GET /library/sections/"); ok {
			listed[strings.SplitN(id, "/", 2)[0]] = true
		}
	}
	for _, l := range libs {
		if want := l.ID != libs[len(libs)-1].ID; listed[l.ID] != want {
			t.Errorf("library %s listed %v, want %v: the first %d are walked", l.ID, listed[l.ID], want, maxWalkedLibraries)
		}
	}
}

// A sample for a family the collector did not declare is dropped from the
// page, so every family this fixture emits must be in metrics.AllDescs, and
// the fixture emits every family.
func TestCollect_every_emitted_family_is_described(t *testing.T) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, library.Library{ID: "1", Name: "Movies", Type: library.TypeMovie, ItemsCount: 1, ItemsKnown: true})
	fp.SetSections(twoSections...)
	fp.Answer("GET /activities", plextest.Answer{Body: `{"MediaContainer":{"Activity":[{"uuid":"a","type":"library.update.section","progress":40,"Context":{"librarySectionID":"1"}}]}}`})
	fp.Answer("GET /updater/status", plextest.Answer{Body: `{"MediaContainer":{"checkedAt":1700000000,"status":0,"Release":[{"version":"2","state":"available"}]}}`})
	fp.Answer("GET /:/prefs", plextest.Answer{Body: prefsBody("true", "3600")})
	fp.SetItems("1", movieRow(10, 500))
	fp.Answer(historyRoute, onePlay)
	srv.Version, srv.ResourcesRead, srv.BandwidthRead = "1", true, true
	// refreshActivities drops an activity naming a section the list cannot
	// resolve, so the sections read lands before the background pass.
	srv.refreshSections(t.Context())
	srv.refreshBackground(t.Context())
	bootstrap(t, srv, history.StatusComplete)
	srv.walkPass(t.Context(), false)
	meta := testMeta(t, `{"sessionKey":"s1","Session":{"bandwidth":900},"Media":[{"bitrate":800}]}`)
	srv.Sessions.Update("s1", plexapi.PlayerPlaying, &meta, nil)
	srv.Sessions.UpdateLibraryLabels("s1", func(ss *sessions.Session) {
		ss.VideoTranscoding, ss.VideoDecode, ss.VideoEncode = true, "hardware", "hardware"
	})

	families := byFamily(gatherCollector(t, srv.Collector("v1")))
	for _, d := range metrics.AllDescs {
		if len(families[d.Name]) == 0 {
			t.Errorf("%s has no sample, want the fixture to emit every family", d.Name)
		}
	}
}

// An item added before the read offset shifts the next page, so the last
// row of the first page is served again and the added item never arrives:
// plexapi ends that walk incomplete, so the library keeps its last complete
// figures instead of publishing ones missing an item.
func TestWalkPass_row_repeated_across_pages_fails_the_walk(t *testing.T) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, movies)
	rows := manyMovies(100, walkPageSize+5)
	fp.SetItems("1", rows...)
	srv.walkPass(t.Context(), false)
	// The 505 movies are sized 1000 to 1504 bytes.
	if v, _ := valueOf(t, srv, metrics.DescResolutionBytes, libMatch("1", "video_resolution", "1080")); v != 632260 {
		t.Fatalf("Setup: 1080 bytes = %v, want 632260", v)
	}

	var prepended sync.Once
	fp.setStep(func(r *http.Request, next http.RoundTripper) (*http.Response, error) {
		resp, err := next.RoundTrip(r)
		if r.URL.Path == "/library/sections/1/all" && pageStart(r) == 0 {
			// The fake wrote this page from the rows it held, so only the
			// next page reads the shifted ones.
			prepended.Do(func() { fp.SetItems("1", append([]plexapi.Item{movieRow(99, 1)}, rows...)...) })
		}
		return resp, err
	})
	srv.walkPass(t.Context(), false)
	if v, _ := valueOf(t, srv, metrics.DescResolutionBytes, libMatch("1", "video_resolution", "1080")); v != 632260 {
		t.Errorf("1080 bytes after the repeated row = %v, want the previous 632260", v)
	}
	if v, ok := valueOf(t, srv, metrics.DescWalkComplete, nil); !ok || v != 0 {
		t.Errorf("walk_complete = %v (present %v) after the repeated row, want 0", v, ok)
	}
	if n := srv.ErrorCounts["library_walk"]; n != 1 {
		t.Errorf("library_walk errors = %v, want 1", n)
	}
}

// A library advertising more items than the client's row cap ends on the
// first answer as errWalkLimit.
func TestPagedItems_library_over_the_row_cap_is_the_walk_limit(t *testing.T) {
	fp := newFakePlex(t)
	srv := newWalkServer(t, fp, movies)
	fp.Answer("GET /library/sections/1/all?*", plextest.Answer{Body: fmt.Sprintf(`{"MediaContainer":{"totalSize":%d,"Metadata":%s}}`, plexapi.DefaultMaxListRows+1, rowsJSON(t, []plexapi.Item{movieRow(1, 10)}))})
	var err error
	rows := 0
	for _, e := range srv.pagedItems(t.Context(), &movies) {
		if e != nil {
			err = e
			break
		}
		rows++
	}
	if !errors.Is(err, errWalkLimit) {
		t.Errorf("walk error = %v after %d rows, want errWalkLimit", err, rows)
	}
}

func TestRunHistoryLoop_without_history_returns(t *testing.T) {
	srv := &Server{}
	srv.RunHistoryLoop(t.Context())
}
