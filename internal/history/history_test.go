package history

import (
	"context"
	"errors"
	"io"
	"iter"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/core/masked"
	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/plex-exporter/internal/pulse"
	"github.com/cplieger/plexapi/v4"
	"github.com/cplieger/plexapi/v4/plextest"
)

// fakeSource serves rows viewed at or after since, from the page's Start
// offset, in pages of the asked size, each page refused once ctx ends, and
// ends as plexapi's WalkHistory does: without an error, or with
// StopWindowUnconfirmed on a resumed read when unnamedWindow says the first
// answer did not name the offset asked for. A set end ends every walk.
// failPage >= 0 makes that page an error; calls counts walks.
type fakeSource struct {
	end           error
	rows          []plexapi.HistoryEntry
	since         []int64
	starts        []int
	failPage      int
	calls         int
	mu            sync.Mutex
	unnamedWindow bool
}

func (f *fakeSource) set(fn func(*fakeSource)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeSource) walks() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *fakeSource) WalkHistory(ctx context.Context, since int64, page plexapi.Page) iter.Seq2[plexapi.HistoryEntry, error] {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	f.since = append(f.since, since)
	f.starts = append(f.starts, page.Start)
	rows, failPage, end, unnamed := slices.Clone(f.rows), f.failPage, f.end, f.unnamedWindow
	return func(yield func(plexapi.HistoryEntry, error) bool) {
		var sel []plexapi.HistoryEntry
		for _, r := range rows {
			if r.ViewedAt >= since || r.ViewedAt == 0 {
				sel = append(sel, r)
			}
		}
		sel = sel[min(page.Start, len(sel)):]
		for p := 0; p*page.Size < len(sel); p++ {
			if err := ctx.Err(); err != nil {
				yield(plexapi.HistoryEntry{}, err)
				return
			}
			if p == failPage {
				yield(plexapi.HistoryEntry{}, errors.New("plex restarted"))
				return
			}
			for _, r := range sel[p*page.Size : min(len(sel), (p+1)*page.Size)] {
				if !yield(r, nil) {
					return
				}
			}
		}
		switch {
		case end != nil:
		case page.Start > 0 && unnamed:
			end = &plexapi.IncompleteReadError{Stop: plexapi.StopWindowUnconfirmed, Read: int64(len(sel))}
		default:
			return
		}
		yield(plexapi.HistoryEntry{}, end)
	}
}

type countingPacer struct{ waits int }

func (p *countingPacer) Wait(context.Context) { p.waits++ }

func newStore(src Source) *Store {
	return New(src, &countingPacer{})
}

// mustBootstrap runs the full read a test builds on and stops the test
// unless it completes, so a broken setup is not reported as a later failure.
func mustBootstrap(ctx context.Context, t *testing.T, s *Store) {
	t.Helper()
	if st := s.Bootstrap(ctx); st != StatusComplete {
		t.Fatalf("Setup: Bootstrap() = %q, want complete", st)
	}
}

func row(key string, viewedAt int64) plexapi.HistoryEntry {
	return plexapi.HistoryEntry{RatingKey: key, ViewedAt: viewedAt}
}

func TestBootstrap_of_a_history_with_plays_is_complete(t *testing.T) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("7", 100), row("7", 300), row("8", 200), row("7", 300)}}
	s := newStore(src)
	if st := s.Bootstrap(t.Context()); st != StatusComplete {
		t.Fatalf("Bootstrap() = %q, want complete", st)
	}
	if got := s.LastPlay(7); got != 300 {
		t.Errorf("LastPlay(7) = %d, want 300", got)
	}
	if v := s.View(); !v.Ready || v.LastSuccess.IsZero() || v.Unmatched != 0 {
		t.Errorf("View() = %+v, want ready, a last success and no unmatched rows", v)
	}
}

// An answer that does not say how many plays there are proves nothing, whatever
// rows came before it.
func TestBootstrap_without_a_proven_end_is_a_failure(t *testing.T) {
	s := newStore(&fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("7", 100)}, end: &plexapi.IncompleteReadError{Stop: plexapi.StopEndUnconfirmed, Read: 1}})
	if st := s.Bootstrap(t.Context()); st != StatusFailed {
		t.Errorf("Bootstrap() = %q, want failed", st)
	}
}

// Plex has just started and answers a history without a play: every item would
// read as never played.
func TestBootstrap_of_an_empty_history_builds_nothing(t *testing.T) {
	s := newStore(&fakeSource{failPage: -1})
	if st := s.Bootstrap(t.Context()); st != statusEmpty {
		t.Fatalf("Bootstrap() = %q, want empty", st)
	}
	if v := s.View(); v.Ready || !v.LastSuccess.IsZero() {
		t.Errorf("View() = %+v, want not ready and no last success", v)
	}
}

// Plex answers its history, then none of it, then all of it again.
func TestIncremental_an_emptied_history_keeps_the_map(t *testing.T) {
	plays := []plexapi.HistoryEntry{row("1", 1000), row("2", 1200)}
	src := &fakeSource{failPage: -1, rows: plays}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	confirmed := s.View().LastSuccess
	s.now = func() time.Time { return confirmed.Add(48 * time.Hour) }

	src.rows = nil
	if err := s.Incremental(t.Context()); !errors.Is(err, errNoPlays) {
		t.Fatalf("Incremental() of an emptied history error = %v, want errNoPlays", err)
	}
	if v := s.View(); !v.Ready || !v.LastSuccess.Equal(confirmed) || s.LastPlay(1) != 1000 {
		t.Errorf("View() = %+v, LastPlay(1) = %d, want the map of the last full answer and its time", v, s.LastPlay(1))
	}

	src.rows = plays
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Incremental() error = %v", err)
	}
	if v := s.View(); !v.LastSuccess.Equal(confirmed.Add(48 * time.Hour)) {
		t.Errorf("LastSuccess = %v after the plays are back, want now", v.LastSuccess)
	}
}

// A read that stops at its cap has rows left, so it confirms nothing yet.
func TestIncremental_a_capped_read_confirms_only_when_drained(t *testing.T) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 1000)}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	confirmed := s.View().LastSuccess
	s.now = func() time.Time { return confirmed.Add(time.Hour) }
	for i := range maxIncrementalPages*pageSize + 5 {
		src.rows = append(src.rows, row("2", int64(2000+i)))
	}
	for i, want := range []time.Time{confirmed, confirmed.Add(time.Hour)} {
		if err := s.Incremental(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := s.View().LastSuccess; !got.Equal(want) {
			t.Errorf("LastSuccess after read %d = %v, want %v", i+1, got, want)
		}
	}
}

// A player with a wrong clock reports a play next year. The plays after it are
// still read within 5 minutes.
func TestIncremental_a_play_from_the_future_hides_none(t *testing.T) {
	now := time.Now().Unix()
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", now-1000), row("2", now+365*24*3600)}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	src.rows = append(src.rows, row("3", now))
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := s.LastPlay(3); got != now {
		t.Errorf("LastPlay(3) = %d, want %d", got, now)
	}
}

// Somebody deletes their newest play in Plex. The older ones are still there.
func TestIncremental_a_deleted_newest_play_is_no_emptied_history(t *testing.T) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 1000), row("2", 5000)}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	confirmed := s.View().LastSuccess
	s.now = func() time.Time { return confirmed.Add(time.Hour) }
	src.rows = src.rows[:1]
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Incremental() error = %v", err)
	}
	if got := s.View().LastSuccess; !got.Equal(confirmed.Add(time.Hour)) {
		t.Errorf("LastSuccess = %v, want now: Plex still lists a play", got)
	}
}

// A state is logged when it begins and when it ends, and only a failed read
// counts as an error.
func TestRun_logs_an_unconfirmed_history_once(t *testing.T) {
	for name, tc := range map[string]struct {
		breakIt func(*fakeSource)
		errs    int
	}{
		"no plays": {func(f *fakeSource) { f.rows = nil }, 0},
		"failing":  {func(f *fakeSource) { f.failPage = 0 }, 4},
	} {
		t.Run(name, func(t *testing.T) {
			rec := capture.Default(t)
			synctest.Test(t, func(t *testing.T) {
				plays := []plexapi.HistoryEntry{row("1", 1000)}
				src := &fakeSource{failPage: -1, rows: plays}
				var errs atomic.Int32
				ctx, cancel := context.WithCancel(t.Context())
				go newStore(src).Run(ctx, pulse.Pulse{}, func() {}, func() { errs.Add(1) })
				synctest.Wait()
				src.set(tc.breakIt)
				time.Sleep(4*incrementalInterval + time.Second)
				src.set(func(f *fakeSource) { f.rows, f.failPage = plays, -1 })
				time.Sleep(2 * incrementalInterval)
				cancel()
				synctest.Wait()
				if n := rec.CountLevel(slog.LevelWarn, "history not confirmed, the watch figures stay as they were"); n != 1 {
					t.Errorf("warnings = %d, want 1; %v", n, rec.Messages())
				}
				if n := rec.CountLevel(slog.LevelInfo, "history confirmed again"); n != 1 {
					t.Errorf("lines on its end = %d, want 1; %v", n, rec.Messages())
				}
				if n := int(errs.Load()); n != tc.errs {
					t.Errorf("errors counted = %d, want %d", n, tc.errs)
				}
			})
		})
	}
}

// New plays taken by an increment or a catch-up keep the figures shown.
func TestIncremental_and_catchup_with_plays_keep_the_map_current(t *testing.T) {
	for name, read := range map[string]func(*Store, context.Context) error{
		"incremental": (*Store).Incremental,
		"catchup":     (*Store).catchup,
	} {
		t.Run(name, func(t *testing.T) {
			src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 1000)}}
			s := newStore(src)
			mustBootstrap(t.Context(), t, s)
			src.rows = append(src.rows, row("4", time.Now().Unix()))
			if err := read(s, t.Context()); err != nil {
				t.Fatalf("%s() error = %v", name, err)
			}
			if v := s.View(); v.Status != StatusComplete || !v.Ready {
				t.Errorf("View() Status, Ready = %q, %v, want complete, true", v.Status, v.Ready)
			}
			if got := s.LastPlay(4); got != src.rows[1].ViewedAt {
				t.Errorf("LastPlay(4) = %d, want %d: the rows are kept", got, src.rows[1].ViewedAt)
			}
		})
	}
}

func TestBootstrap_counts_unusable_rows_and_never_writes_them(t *testing.T) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{
		row("5", 100),
		{RatingKey: "6", HistoryKey: "/status/sessions/history/1"},
		{RatingKey: "", ViewedAt: 120, HistoryKey: "/status/sessions/history/2"},
		{RatingKey: "+12", ViewedAt: 130, HistoryKey: "/status/sessions/history/3"},
	}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	if v := s.View(); v.Unmatched != 2 || v.Deleted != 1 {
		t.Errorf("View() Unmatched, Deleted = %d, %d, want 2, 1", v.Unmatched, v.Deleted)
	}
	for _, k := range []uint64{6, 12, 0} {
		if got := s.LastPlay(k); got != 0 {
			t.Errorf("LastPlay(%d) = %d, want 0: an unusable row is never written", k, got)
		}
	}
	src.rows = append(src.rows, row("9", 500))
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Incremental() error = %v", err)
	}
	if v := s.View(); v.Unmatched != 2 || v.Deleted != 1 {
		t.Errorf("after a clean increment View() Unmatched, Deleted = %d, %d, want 2, 1: only a new full read clears them", v.Unmatched, v.Deleted)
	}
	src.rows = src.rows[:1]
	mustBootstrap(t.Context(), t, s)
	if v := s.View(); v.Unmatched != 0 || v.Deleted != 0 {
		t.Errorf("after a clean bootstrap View() Unmatched, Deleted = %d, %d, want 0, 0", v.Unmatched, v.Deleted)
	}
}

// Plays of deleted items arrive with no item key. They are counted once
// each, an overlapping re-read included, and never count as unmatched.
func TestBootstrap_counts_deleted_item_rows_apart_from_unmatched(t *testing.T) {
	deleted := func(id string, at int64) plexapi.HistoryEntry {
		return plexapi.HistoryEntry{HistoryKey: "/status/sessions/history/" + id, ViewedAt: at, AccountID: 2}
	}
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{
		row("5", 1000), deleted("1", 1000), deleted("2", 1000), deleted("3", 1100),
	}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	src.rows = append(src.rows, deleted("4", 1200), row("6", 1200))
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Incremental() error = %v", err)
	}
	if v := s.View(); v.Deleted != 4 || v.Unmatched != 0 {
		t.Errorf("View() Deleted, Unmatched = %d, %d, want 4, 0; reads started at %v", v.Deleted, v.Unmatched, src.since)
	}
	if got := s.LastPlay(6); got != 1200 {
		t.Errorf("LastPlay(6) = %d, want 1200", got)
	}
}

// A full read can hold maxCountedRows rows, so its count is exact; later
// reads saturate at the cap instead of growing without bound.
func TestBootstrap_counts_every_unmatched_row_of_a_full_read(t *testing.T) {
	rows := make([]plexapi.HistoryEntry, 0, maxPages*pageSize)
	rows = append(rows, row("1", 1000))
	for i := range maxPages*pageSize - 1 {
		rows = append(rows, plexapi.HistoryEntry{RatingKey: "bad", HistoryKey: "/status/sessions/history/" + strconv.Itoa(i), ViewedAt: 1})
	}
	src := &fakeSource{failPage: -1, rows: rows}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	if v := s.View(); v.Unmatched != maxPages*pageSize-1 {
		t.Errorf("after a full read View().Unmatched = %d, want %d", v.Unmatched, maxPages*pageSize-1)
	}
	src.rows = append(src.rows,
		plexapi.HistoryEntry{RatingKey: "bad", HistoryKey: "/status/sessions/history/new-1", ViewedAt: 2000},
		plexapi.HistoryEntry{RatingKey: "bad", HistoryKey: "/status/sessions/history/new-2", ViewedAt: 2000})
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Incremental() error = %v", err)
	}
	if v := s.View(); v.Unmatched != maxCountedRows {
		t.Errorf("after two more unmatched rows View().Unmatched = %d, want the cap %d", v.Unmatched, maxCountedRows)
	}
}

// bigKeySource yields n distinct unmatched rows, each with a fresh 1 MiB
// item key and no history key, and keeps none of them.
type bigKeySource struct{ n int }

func (b bigKeySource) WalkHistory(context.Context, int64, plexapi.Page) iter.Seq2[plexapi.HistoryEntry, error] {
	return func(yield func(plexapi.HistoryEntry, error) bool) {
		for i := range b.n {
			if !yield(plexapi.HistoryEntry{RatingKey: strings.Repeat("x", 1<<20) + strconv.Itoa(i), ViewedAt: 1}, nil) {
				return
			}
		}
	}
}

func TestBootstrap_unmatched_rows_do_not_retain_their_keys(t *testing.T) {
	const n = 64
	s := newStore(bigKeySource{n: n})
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	mustBootstrap(t.Context(), t, s)
	runtime.GC()
	runtime.ReadMemStats(&after)
	if v := s.View(); v.Unmatched != n {
		t.Errorf("View().Unmatched = %d, want %d", v.Unmatched, n)
	}
	if grew := int64(after.HeapAlloc) - int64(before.HeapAlloc); grew > 8<<20 {
		t.Errorf("live heap grew %d MiB after reading %d unmatched rows with 1 MiB keys, want under 8 MiB", grew>>20, n)
	}
	runtime.KeepAlive(s)
}

func TestBootstrap_failure_discards_the_map(t *testing.T) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 10)}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	before := s.View().Gen
	src.failPage = 0
	if st := s.Bootstrap(t.Context()); st != StatusFailed {
		t.Fatalf("Bootstrap() = %q, want failed", st)
	}
	v := s.View()
	if v.Ready || s.LastPlay(1) != 0 {
		t.Errorf("after a failed bootstrap Ready=%v LastPlay(1)=%d, want false and 0", v.Ready, s.LastPlay(1))
	}
	if v.Gen <= before {
		t.Errorf("Gen = %d after a failed bootstrap, want past %d", v.Gen, before)
	}
}

// The client's row cap is a read limit like the exporter's own page budget.
func TestBootstrap_row_cap_stop_is_over_limit(t *testing.T) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 10)}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	src.end = &plexapi.IncompleteReadError{Stop: plexapi.StopRowLimit, Read: 1, Limit: 1}
	if st := s.Bootstrap(t.Context()); st != statusOverLimit {
		t.Fatalf("Bootstrap() = %q after StopRowLimit, want %q", st, statusOverLimit)
	}
	if s.LastPlay(1) != 0 {
		t.Errorf("LastPlay(1) = %d, want 0: a read over the limit is discarded", s.LastPlay(1))
	}
}

// Plex takes the request and never begins its answer, so the transport's
// header timeout ends the read. Its error matches context.DeadlineExceeded, as
// the end of the 20 minutes a full read may take does, but only those minutes
// and the row count are limits that wait a day (docs/metrics.md).
func TestBootstrap_a_stalled_page_is_a_failure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const headerTimeout = 15 * time.Second
		stalled := &http.Transport{
			ResponseHeaderTimeout: headerTimeout,
			DialContext: func(context.Context, string, string) (net.Conn, error) {
				conn, plex := net.Pipe()
				go func() { _, _ = io.Copy(io.Discard, plex) }()
				return conn, nil
			},
		}
		client, err := plexapi.New("http://plex:32400", masked.NewSecret(plextest.Token), plexapi.WithHTTPClient(&http.Client{Transport: stalled}))
		if err != nil {
			t.Fatal(err)
		}
		start := time.Now()
		st := newStore(client).Bootstrap(t.Context())
		if took := time.Since(start); took != headerTimeout {
			t.Fatalf("Setup: the read ended after %v, want the header timeout's %v", took, headerTimeout)
		}
		if st != StatusFailed {
			t.Errorf("Bootstrap() = %q when Plex never begins its answer, want %q", st, StatusFailed)
		}
	})
}

// Any other incomplete read is a failure.
func TestBootstrap_incomplete_read_fails(t *testing.T) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 10)}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	src.end = &plexapi.IncompleteReadError{Stop: plexapi.StopUnidentified, Read: 1}
	if st := s.Bootstrap(t.Context()); st != StatusFailed {
		t.Fatalf("Bootstrap() = %q after StopUnidentified, want failed", st)
	}
	if s.LastPlay(1) != 0 {
		t.Errorf("LastPlay(1) = %d, want 0: a failed read is discarded", s.LastPlay(1))
	}
}

func TestBootstrap_over_the_page_limit(t *testing.T) {
	rows := make([]plexapi.HistoryEntry, maxPages*pageSize+1)
	for i := range rows {
		rows[i] = row("1", int64(i+1))
	}
	s := newStore(&fakeSource{failPage: -1, rows: rows})
	if st := s.Bootstrap(t.Context()); st != statusOverLimit {
		t.Fatalf("Bootstrap() = %q, want over_limit", st)
	}
	if s.LastPlay(1) != 0 {
		t.Errorf("LastPlay(1) = %d, want 0: an over-limit read is discarded", s.LastPlay(1))
	}
}

func TestIncremental_failure_keeps_state_and_cursor(t *testing.T) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 1000)}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	src.failPage = 0
	if err := s.Incremental(t.Context()); err == nil {
		t.Fatal("Incremental() error = nil, want the page error")
	}
	if s.LastPlay(1) != 1000 || !s.View().Ready {
		t.Errorf("after a failed increment LastPlay(1)=%d Ready=%v, want 1000 and true", s.LastPlay(1), s.View().Ready)
	}
	src.failPage = -1
	src.rows = append(src.rows, row("2", 1200))
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Incremental() error = %v", err)
	}
	if got := src.since[len(src.since)-1]; got != 1000-incrementalOverlap {
		t.Errorf("increment read from %d, want %d (cursor minus the overlap)", got, 1000-incrementalOverlap)
	}
	if s.LastPlay(2) != 1200 {
		t.Errorf("LastPlay(2) = %d, want 1200", s.LastPlay(2))
	}
}

// A capped increment moves the cursor past unmatched rows too, so a long
// run of them cannot hide the plays after it.
func TestIncremental_cap_moves_past_unmatched_rows(t *testing.T) {
	rows := []plexapi.HistoryEntry{row("1", 1000)}
	src := &fakeSource{failPage: -1, rows: rows}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	for i := range maxIncrementalPages * pageSize {
		src.rows = append(src.rows, row("bad", int64(2000+i)))
	}
	src.rows = append(src.rows, row("9", 2000+maxIncrementalPages*pageSize))
	for i := range 2 {
		if err := s.Incremental(t.Context()); err != nil {
			t.Fatalf("Incremental() #%d error = %v", i+1, err)
		}
	}
	if got := s.LastPlay(9); got != 2000+maxIncrementalPages*pageSize {
		t.Errorf("LastPlay(9) after two capped increments = %d, want %d; reads started at %v",
			got, 2000+maxIncrementalPages*pageSize, src.since)
	}
}

// A cap-sized run of rows sharing one second cannot be stepped over by
// timestamp, so successive increments page on from the row offset and reach
// both a play in that same second and one after it.
func TestIncremental_capped_read_inside_one_second_reaches_the_rows_after_it(t *testing.T) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 1000)}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	for range maxIncrementalPages * pageSize {
		src.rows = append(src.rows, row("bad", 2000))
	}
	src.rows = append(src.rows, row("8", 2000), row("9", 2001))
	for i := range 2 {
		if err := s.Incremental(t.Context()); err != nil {
			t.Fatalf("Incremental() #%d error = %v", i+1, err)
		}
	}
	if got8, got9 := s.LastPlay(8), s.LastPlay(9); got8 != 2000 || got9 != 2001 {
		t.Errorf("LastPlay(8), LastPlay(9) after two capped increments = %d, %d, want 2000, 2001; reads started at since %v, offset %v",
			got8, got9, src.since, src.starts)
	}
}

// A window longer than two caps is drained across successive reads, each
// starting where the last one stopped.
func TestIncremental_drain_spans_several_capped_reads(t *testing.T) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 1000)}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	for range 2 * maxIncrementalPages * pageSize {
		src.rows = append(src.rows, row("bad", 2000))
	}
	src.rows = append(src.rows, row("9", 2000))
	for i := range 3 {
		if err := s.Incremental(t.Context()); err != nil {
			t.Fatalf("Incremental() #%d error = %v", i+1, err)
		}
	}
	if got := s.LastPlay(9); got != 2000 {
		t.Errorf("LastPlay(9) after three increments = %d, want 2000; reads started at offset %v", got, src.starts)
	}
}

// Once the capped window is drained, the next increment returns to the
// cursor minus the overlap, from the first row.
func TestIncremental_resumes_the_overlap_after_a_drained_window(t *testing.T) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 1000)}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	for range maxIncrementalPages * pageSize {
		src.rows = append(src.rows, row("bad", 2000))
	}
	src.rows = append(src.rows, row("9", 2001))
	for i := range 3 {
		if err := s.Incremental(t.Context()); err != nil {
			t.Fatalf("Incremental() #%d error = %v", i+1, err)
		}
	}
	wantSince := []int64{0, 700, 700, 2001 - incrementalOverlap}
	wantStarts := []int{0, 0, maxIncrementalPages * pageSize, 0}
	if !slices.Equal(src.since, wantSince) || !slices.Equal(src.starts, wantStarts) {
		t.Errorf("reads started at since %v, offset %v, want since %v, offset %v", src.since, src.starts, wantSince, wantStarts)
	}
}

// A failed read while draining keeps the continuation, so the retry pages on
// from the same row.
func TestIncremental_failure_while_draining_keeps_the_offset(t *testing.T) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 1000)}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	for range maxIncrementalPages * pageSize {
		src.rows = append(src.rows, row("bad", 2000))
	}
	src.rows = append(src.rows, row("9", 2000))
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Incremental() #1 error = %v", err)
	}
	src.failPage = 0
	if err := s.Incremental(t.Context()); err == nil {
		t.Fatal("Incremental() #2 error = nil, want the page error")
	}
	src.failPage = -1
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Incremental() #3 error = %v", err)
	}
	if got := s.LastPlay(9); got != 2000 {
		t.Errorf("LastPlay(9) = %d, want 2000; reads started at since %v, offset %v", got, src.since, src.starts)
	}
	if got := src.starts[len(src.starts)-1]; got != maxIncrementalPages*pageSize {
		t.Errorf("retry read from offset %d, want %d", got, maxIncrementalPages*pageSize)
	}
}

// A resumed read whose first answer does not name the offset asked for
// cannot place its rows (plexapi StopWindowUnconfirmed), so the increment
// fails and keeps the drain and the last success for the retry.
func TestIncremental_unconfirmed_window_keeps_the_drain(t *testing.T) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 1000)}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	for range maxIncrementalPages * pageSize {
		src.rows = append(src.rows, row("bad", 2000))
	}
	src.rows = append(src.rows, row("9", 2000))
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Incremental() #1 error = %v", err)
	}
	before := s.View().LastSuccess
	s.now = func() time.Time { return before.Add(time.Minute) }
	src.unnamedWindow = true
	err := s.Incremental(t.Context())
	if ire, ok := errors.AsType[*plexapi.IncompleteReadError](err); !ok || ire.Stop != plexapi.StopWindowUnconfirmed {
		t.Fatalf("Incremental() #2 error = %v, want StopWindowUnconfirmed", err)
	}
	if got := s.View().LastSuccess; !got.Equal(before) {
		t.Errorf("LastSuccess = %v after an unconfirmed window, want %v", got, before)
	}
	src.unnamedWindow = false
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Incremental() #3 error = %v", err)
	}
	if got := src.starts[len(src.starts)-1]; got != maxIncrementalPages*pageSize {
		t.Errorf("retry read from offset %d, want %d", got, maxIncrementalPages*pageSize)
	}
}

// A full read replaces the read state, so an increment after it starts from
// the rebuilt cursor rather than an older capped window.
func TestBootstrap_closes_an_open_drain(t *testing.T) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 1000)}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	for range maxIncrementalPages * pageSize {
		src.rows = append(src.rows, row("bad", 2000))
	}
	src.rows = append(src.rows, row("9", 3000))
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Incremental() #1 error = %v", err)
	}
	mustBootstrap(t.Context(), t, s)
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Incremental() #2 error = %v", err)
	}
	gotSince, gotStart := src.since[len(src.since)-1], src.starts[len(src.starts)-1]
	if gotSince != 3000-incrementalOverlap || gotStart != 0 {
		t.Errorf("increment after a rebuild read from since %d, offset %d, want %d, 0", gotSince, gotStart, 3000-incrementalOverlap)
	}
}

// The full read's cursor covers its trailing unmatched rows, so the first
// increment starts after them.
func TestBootstrap_cursor_covers_trailing_unmatched_rows(t *testing.T) {
	rows := []plexapi.HistoryEntry{row("1", 1000)}
	for i := range maxIncrementalPages * pageSize {
		rows = append(rows, row("bad", int64(2000+i)))
	}
	src := &fakeSource{failPage: -1, rows: rows}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	src.rows = append(src.rows, row("9", 2000+maxIncrementalPages*pageSize))
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Incremental() error = %v", err)
	}
	if got := s.LastPlay(9); got != 2000+maxIncrementalPages*pageSize {
		t.Errorf("LastPlay(9) after one increment = %d, want %d; reads started at %v",
			got, 2000+maxIncrementalPages*pageSize, src.since)
	}
}

// Without a history key, the account tells two unmatched plays of one item
// at one second apart.
func TestBootstrap_counts_unmatched_plays_of_two_accounts_apart(t *testing.T) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{
		{RatingKey: "+5", ViewedAt: 100, AccountID: 1},
		{RatingKey: "+5", ViewedAt: 100, AccountID: 2},
	}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	if v := s.View(); v.Unmatched != 2 {
		t.Errorf("View().Unmatched = %d, want 2: one row per account", v.Unmatched)
	}
}

func TestCatchup_merges_a_late_play(t *testing.T) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", time.Now().Unix())}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	late := time.Now().Add(-2 * time.Hour).Unix()
	src.rows = append(src.rows, row("2", late))
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Incremental() error = %v", err)
	}
	if s.LastPlay(2) != 0 {
		t.Fatalf("LastPlay(2) = %d after the increment, want 0: the play is behind the cursor", s.LastPlay(2))
	}
	for range 2 {
		if err := s.catchup(t.Context()); err != nil {
			t.Fatalf("catchup() error = %v", err)
		}
	}
	if s.LastPlay(2) != late {
		t.Errorf("LastPlay(2) = %d, want %d", s.LastPlay(2), late)
	}
}

func TestCatchup_moves_neither_the_last_success_nor_the_cursor(t *testing.T) {
	start := time.Unix(1_800_000_000, 0)
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", start.Unix()-3600)}}
	s := newStore(src)
	s.now = func() time.Time { return start }
	mustBootstrap(t.Context(), t, s)
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Setup: Incremental() error = %v", err)
	}
	s.now = func() time.Time { return start.Add(time.Minute) }
	src.rows = append(src.rows, row("2", start.Unix()))
	if err := s.catchup(t.Context()); err != nil {
		t.Fatalf("catchup() error = %v", err)
	}
	if got := s.View().LastSuccess; !got.Equal(start) {
		t.Errorf("LastSuccess = %v after a catch-up, want %v", got, start)
	}
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Incremental() error = %v", err)
	}
	if got, want := src.since[len(src.since)-1], start.Unix()-3600-incrementalOverlap; got != want {
		t.Errorf("increment after a catch-up read from since %d, want %d", got, want)
	}
}

// The store reads under plexapi.Paced, so the client waits on the pacer
// before each request it sends.
func TestRead_paces_every_request(t *testing.T) {
	rows := make([]plexapi.HistoryEntry, 3*pageSize)
	for i := range rows {
		rows[i] = row("1", int64(i+1))
	}
	fp := plextest.New(t)
	fp.SetHistory(rows...)
	client, err := plexapi.New("http://plex.test", masked.NewSecret(plextest.Token), plexapi.WithHTTPClient(&http.Client{Transport: fp.Transport()}))
	if err != nil {
		t.Fatal(err)
	}
	p := &countingPacer{}
	mustBootstrap(t.Context(), t, New(client, p))
	if n := len(fp.Requests()); n != 3 || p.waits != n {
		t.Errorf("pacer waited %d times for %d requests, want 3 of each, one for each page", p.waits, n)
	}
}
