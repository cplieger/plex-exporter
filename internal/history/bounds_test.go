package history

import (
	"context"
	"iter"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/plexapi/v4"
)

// TestTimingBounds holds every timing bound and cadence of the history reads at its
// shipped value, written as a literal so a changed constant fails its row. Each row runs in a synctest bubble and looks at both
// sides of the instant its behaviour flips, a loop over two ticks.
func TestTimingBounds(t *testing.T) {
	for _, tc := range []struct {
		check func(*testing.T, time.Duration)
		name  string
		d     time.Duration
	}{
		{name: "bootstrap deadline", d: 20 * time.Minute, check: boundBootstrapDeadline},
		{name: "current for an hour after a read", d: time.Hour, check: boundCurrent},
		{name: "increment cadence", d: 5 * time.Minute, check: boundIncrements},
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

// heldSource holds every history read until its context ends.
type heldSource struct{}

func (heldSource) WalkHistory(ctx context.Context, _ int64, _ plexapi.Page, _ func(context.Context) error) iter.Seq2[plexapi.HistoryEntry, error] {
	return func(yield func(plexapi.HistoryEntry, error) bool) {
		<-ctx.Done()
		yield(plexapi.HistoryEntry{}, ctx.Err())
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

func boundCurrent(t *testing.T, d time.Duration) {
	s := newStore(&fakeSource{failPage: -1})
	if st := s.Bootstrap(t.Context()); st != StatusComplete {
		t.Fatalf("Setup: Bootstrap() = %q, want complete", st)
	}
	time.Sleep(d - time.Nanosecond)
	if !s.View().Current {
		t.Errorf("View().Current = false %v after the read, want true", d-time.Nanosecond)
	}
	time.Sleep(time.Nanosecond)
	if s.View().Current {
		t.Errorf("View().Current = true %v after the read, want false", d)
	}
}

// runSince starts Run over src and returns a cancel that stops it.
func runSince(t *testing.T, src Source) context.CancelFunc {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	go newStore(src).Run(ctx, func() {}, func() {})
	synctest.Wait()
	return func() {
		cancel()
		synctest.Wait()
	}
}

// ticks checks count is want[0] once the loop started, then want[i] after
// each of the gaps.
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
	stop := runSince(t, src)
	ticks(t, "history reads", src.walks, []time.Duration{d - time.Nanosecond, time.Nanosecond, d}, []int{1, 1, 2, 3})
	stop()
}

// boundCatchups counts the reads from a since past the one row's play, which
// only a catch-up asks for: an increment reads from that play less the overlap.
func boundCatchups(t *testing.T, d time.Duration) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 1000)}}
	stop := runSince(t, src)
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

// boundCatchupWindow: a play d before the catch-up is read again and one a
// second older is not.
func boundCatchupWindow(t *testing.T, d time.Duration) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", time.Now().Unix())}}
	s := newStore(src)
	mustBootstrap(t.Context(), t, s)
	edge := time.Now().Add(-d).Unix()
	src.rows = append(src.rows, row("2", edge), row("3", edge-1))
	if err := s.catchup(t.Context()); err != nil {
		t.Fatalf("catchup() error = %v", err)
	}
	if got := s.Visit(2, 0); got != edge {
		t.Errorf("Visit(2) = %d after a catch-up, want the play %v back, %d", got, d, edge)
	}
	if got := s.Visit(3, 0); got != 0 {
		t.Errorf("Visit(3) = %d after a catch-up, want 0: its play is a second past the lookback", got)
	}
}

func boundOverLimitRetry(t *testing.T, d time.Duration) {
	src := &fakeSource{failPage: -1, rows: []plexapi.HistoryEntry{row("1", 1000)}, end: &plexapi.IncompleteReadError{Stop: plexapi.StopRowLimit}}
	stop := runSince(t, src)
	ticks(t, "history reads", src.walks, []time.Duration{d - time.Nanosecond, time.Nanosecond, d}, []int{1, 1, 2, 3})
	stop()
}

// boundFailedRetry: each failed bootstrap waits twice the last wait, from d
// up to 6 hours.
func boundFailedRetry(t *testing.T, d time.Duration) {
	src := &fakeSource{failPage: 0, rows: []plexapi.HistoryEntry{row("1", 1000)}}
	stop := runSince(t, src)
	gaps, want := []time.Duration{}, []int{1}
	for wait, n := d, 1; n <= 9; wait, n = min(2*wait, 6*time.Hour), n+1 {
		gaps = append(gaps, wait-time.Nanosecond, time.Nanosecond)
		want = append(want, n, n+1)
	}
	if gaps[len(gaps)-2] != 6*time.Hour-time.Nanosecond {
		t.Fatalf("Setup: nine retries from %v never reach the 6h ceiling", d)
	}
	ticks(t, "history reads", src.walks, gaps, want)
	stop()
}
