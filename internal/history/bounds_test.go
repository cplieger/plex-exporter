package history

import (
	"context"
	"errors"
	"iter"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/plexapi/v4"
)

// TestTimingBounds writes each bound as a literal, so changing a constant
// fails its row.
func TestTimingBounds(t *testing.T) {
	for _, tc := range []struct {
		check func(*testing.T, time.Duration)
		name  string
		d     time.Duration
	}{
		{name: "bootstrap deadline", d: 20 * time.Minute, check: boundBootstrapDeadline},
		{name: "current for an hour after a read", d: time.Hour, check: boundCurrent},
		{name: "a counted empty increment renews the hour", d: time.Hour, check: incrementFreshness(nil, nil, StatusComplete, true)},
		{name: "rowless unconfirmed increments renew nothing", d: time.Hour, check: boundRowlessKeeps},
		{name: "plays before an unconfirmed end renew", d: time.Hour, check: incrementFreshness(played, nil, StatusUnconfirmed, true)},
		{name: "plays before the row cap renew", d: time.Hour, check: incrementFreshness(played, &plexapi.IncompleteReadError{Stop: plexapi.StopRowLimit, Read: 1}, StatusUnconfirmed, true)},
		{name: "plays before a failed page renew nothing", d: time.Hour, check: incrementFreshness(played, errors.New("plex restarted"), StatusUnconfirmed, false)},
		{name: "increment cadence", d: 5 * time.Minute, check: boundIncrements},
		{name: "increment overlap", d: 300 * time.Second, check: boundIncrementOverlap},
		{name: "catch-up cadence", d: 24 * time.Hour, check: boundCatchups},
		{name: "catch-up lookback", d: 30 * 24 * time.Hour, check: boundCatchupWindow},
		{name: "over-limit retry", d: 24 * time.Hour, check: boundOverLimitRetry},
		{name: "failed bootstrap retry, doubling to 6 h", d: 5 * time.Minute, check: boundFailedRetry},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) { tc.check(t, tc.d) })
		})
	}
}

type heldSource struct{}

func (heldSource) WalkHistory(ctx context.Context, _ int64, _ plexapi.Page, _ func(context.Context) error) iter.Seq2[plexapi.HistoryEntry, error] {
	return func(yield func(plexapi.HistoryEntry, error) bool) {
		<-ctx.Done()
		yield(plexapi.HistoryEntry{}, ctx.Err())
	}
}

// slowSource answers each read d after it starts, so a row can tell a stamp
// taken at a read's start from one taken at its end.
type slowSource struct {
	Source
	d time.Duration
}

func (s slowSource) WalkHistory(ctx context.Context, since int64, page plexapi.Page, wait func(context.Context) error) iter.Seq2[plexapi.HistoryEntry, error] {
	return func(yield func(plexapi.HistoryEntry, error) bool) {
		time.Sleep(s.d)
		for e, err := range s.Source.WalkHistory(ctx, since, page, wait) {
			if !yield(e, err) {
				return
			}
		}
	}
}

func boundBootstrapDeadline(t *testing.T, d time.Duration) {
	s := newStore(heldSource{})
	start := time.Now()
	if st := s.Bootstrap(t.Context()); st != statusOverLimit {
		t.Errorf("Bootstrap() of a held read = %q, want %q", st, statusOverLimit)
	}
	if took := time.Since(start); took != d {
		t.Errorf("the held bootstrap ended after %v, want %v", took, d)
	}
}

// boundCurrent: the full read takes 2 s, and a failed increment inside the
// window does not renew it.
func boundCurrent(t *testing.T, d time.Duration) {
	src := &fakeSource{failPage: -1}
	s := newStore(slowSource{src, 2 * time.Second})
	if st := s.Bootstrap(t.Context()); st != StatusComplete {
		t.Fatalf("Setup: Bootstrap() = %q, want complete", st)
	}
	start := time.Now()
	src.set(func(f *fakeSource) { f.end = errors.New("plex restarted") })
	time.Sleep(d / 2)
	if err := s.Incremental(t.Context()); err == nil {
		t.Fatal("Setup: Incremental() = nil on a failing read")
	}
	time.Sleep(time.Until(start.Add(d - time.Nanosecond)))
	if !s.View().Current {
		t.Errorf("View().Current = false %v after the full read ended, want true", d-time.Nanosecond)
	}
	time.Sleep(time.Nanosecond)
	if s.View().Current {
		t.Errorf("View().Current = true %v after the full read ended, want false", d)
	}
}

var played = []plexapi.HistoryEntry{row("1", 1000)}

func incrementFreshness(rows []plexapi.HistoryEntry, end error, status Status, renews bool) func(*testing.T, time.Duration) {
	return func(t *testing.T, d time.Duration) {
		src := &fakeSource{failPage: -1}
		s := newStore(slowSource{src, 2 * time.Second})
		if st := s.Bootstrap(t.Context()); st != StatusComplete {
			t.Fatalf("Setup: Bootstrap() of a counted empty history = %q, want complete", st)
		}
		last := time.Now()
		time.Sleep(d / 2)
		src.set(func(f *fakeSource) { f.rows, f.end = rows, end })
		err := s.Incremental(t.Context())
		_, incomplete := errors.AsType[*plexapi.IncompleteReadError](end)
		if failed := end != nil && !incomplete; (err != nil) != failed {
			t.Fatalf("Incremental() error = %v, want an error %t", err, failed)
		}
		if renews {
			last = time.Now()
		}
		if v := s.View(); v.Status != status || !v.LastSuccess.Equal(last) {
			t.Fatalf("View() Status, LastSuccess = %q, %v, want %q, %v", v.Status, v.LastSuccess, status, last)
		}
		if status == StatusComplete {
			currentUntil(t, s, last.Add(d))
		}
	}
}

func boundRowlessKeeps(t *testing.T, d time.Duration) {
	src := &fakeSource{failPage: -1}
	s := newStore(slowSource{src, 2 * time.Second})
	if st := s.Bootstrap(t.Context()); st != StatusComplete {
		t.Fatalf("Setup: Bootstrap() of a counted empty history = %q, want complete", st)
	}
	last := time.Now()
	src.set(func(f *fakeSource) { f.end = &plexapi.IncompleteReadError{Stop: plexapi.StopEndUnconfirmed} })
	rowless := func() {
		t.Helper()
		if err := s.Incremental(t.Context()); err != nil {
			t.Fatalf("Incremental() error = %v", err)
		}
		if v := s.View(); v.Status != StatusComplete || !v.LastSuccess.Equal(last) {
			t.Errorf("View() Status, LastSuccess = %q, %v %v after the last success, want complete, %v", v.Status, v.LastSuccess, time.Since(last), last)
		}
	}
	time.Sleep(d / 3)
	rowless()
	time.Sleep(d / 3)
	rowless()
	currentUntil(t, s, last.Add(d))
	rowless()
	src.set(func(f *fakeSource) { f.end = nil })
	if err := s.Incremental(t.Context()); err != nil || !s.View().Current {
		t.Errorf("a counted empty read after the hour: error %v, View().Current %t, want nil, true", err, s.View().Current)
	}
}

// currentUntil checks s is current 1 ns before until and not at it.
func currentUntil(t *testing.T, s *Store, until time.Time) {
	t.Helper()
	time.Sleep(time.Until(until.Add(-time.Nanosecond)))
	if !s.View().Current {
		t.Errorf("View().Current = false 1ns before %v, want true", until)
	}
	time.Sleep(time.Nanosecond)
	if s.View().Current {
		t.Errorf("View().Current = true at %v, want false", until)
	}
}

func runStore(t *testing.T, src Source) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	go newStore(src).Run(ctx, func() {}, func() {})
	synctest.Wait()
	return func() {
		cancel()
		synctest.Wait()
	}
}

// ticks checks count is want[0] at the start, then want[i] after each gap.
func ticks(t *testing.T, what string, count func() int, gaps []time.Duration, want []int) {
	t.Helper()
	start := time.Now()
	if n := count(); n != want[0] {
		t.Fatalf("Setup: %s at the start = %d, want %d", what, n, want[0])
	}
	for i, gap := range gaps {
		time.Sleep(gap)
		synctest.Wait()
		if n := count(); n != want[i+1] {
			t.Errorf("%s %v after the start = %d, want %d", what, time.Since(start), n, want[i+1])
		}
	}
}

func boundIncrements(t *testing.T, d time.Duration) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 1000)}}
	stop := runStore(t, src)
	ticks(t, "history reads", src.walks, []time.Duration{d - time.Nanosecond, time.Nanosecond, d}, []int{1, 1, 2, 3})
	stop()
}

func boundIncrementOverlap(t *testing.T, d time.Duration) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 1000)}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	if err := s.Incremental(t.Context()); err != nil {
		t.Fatalf("Incremental() error = %v", err)
	}
	if got, want := src.since[len(src.since)-1], 1000-int64(d/time.Second); got != want {
		t.Errorf("increment read from %d, want %d: the newest play less %v", got, want, d)
	}
}

// boundCatchups counts the reads from a since past the one row's play: only a
// catch-up asks for one, an increment reads from that play less the overlap.
func boundCatchups(t *testing.T, d time.Duration) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 1000)}}
	stop := runStore(t, src)
	catchups := func() int {
		n := 0
		src.set(func(f *fakeSource) {
			for _, since := range f.since {
				if since > 1000 {
					n++
				}
			}
		})
		return n
	}
	ticks(t, "catch-up reads", catchups, []time.Duration{d - time.Nanosecond, time.Nanosecond, d}, []int{0, 0, 1, 2})
	stop()
}

// boundCatchupWindow runs at a whole second and 1 ns before one, because the
// read asks from a whole second: a play at the cutoff is read and one a second
// older is not.
func boundCatchupWindow(t *testing.T, d time.Duration) {
	for _, offset := range []time.Duration{0, time.Second - time.Nanosecond} {
		time.Sleep(offset)
		cutoff := time.Now().Add(-d).Unix()
		src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", time.Now().Unix())}}
		s := newStore(src)
		mustBootstrap(t.Context(), t, s)
		src.rows = append(src.rows, row("2", cutoff), row("3", cutoff-1))
		if err := s.catchup(t.Context()); err != nil {
			t.Fatalf("catchup() error = %v", err)
		}
		if got := s.Visit(2, 0); got != cutoff {
			t.Errorf("at %v: Visit(2) = %d after a catch-up, want the play at the cutoff, %d", time.Now(), got, cutoff)
		}
		if got := s.Visit(3, 0); got != 0 {
			t.Errorf("at %v: Visit(3) = %d after a catch-up, want 0 for a play a second before the cutoff", time.Now(), got)
		}
	}
}

func boundOverLimitRetry(t *testing.T, d time.Duration) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 1000)}, end: &plexapi.IncompleteReadError{Stop: plexapi.StopRowLimit}}
	stop := runStore(t, src)
	ticks(t, "history reads", src.walks, []time.Duration{d - time.Nanosecond, time.Nanosecond, d}, []int{1, 1, 2, 3})
	stop()
}

// boundFailedRetry: each failed bootstrap waits twice the last wait, from d up
// to 6 hours; the read that ends the run succeeds.
func boundFailedRetry(t *testing.T, d time.Duration) {
	src := &fakeSource{failPage: 0, rows: []plexapi.HistoryEntry{row("1", 1000)}}
	var errs, rebuilt atomic.Int32
	ctx, cancel := context.WithCancel(t.Context())
	go newStore(src).Run(ctx, func() { rebuilt.Add(1) }, func() { errs.Add(1) })
	synctest.Wait()
	const retries = 9
	wait := d
	for retry := 1; retry <= retries; retry++ {
		time.Sleep(wait - time.Nanosecond)
		synctest.Wait()
		if n := src.walks(); n != retry {
			t.Errorf("reads 1 ns before retry %d (a %v wait) = %d, want %d", retry, wait, n, retry)
		}
		if retry == retries {
			src.set(func(f *fakeSource) { f.failPage = -1 })
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if n := src.walks(); n != retry+1 {
			t.Errorf("reads at retry %d (a %v wait) = %d, want %d", retry, wait, n, retry+1)
		}
		if retry < retries {
			wait = min(2*wait, 6*time.Hour)
		}
	}
	if wait != 6*time.Hour {
		t.Fatalf("Setup: %d retries from %v end on a %v wait, want two at 6h", retries, d, wait)
	}
	if n, m := errs.Load(), rebuilt.Load(); n != retries || m != 1 {
		t.Errorf("error callbacks = %d and rebuilds = %d, want %d and 1", n, m, retries)
	}
	cancel()
	synctest.Wait()
}
