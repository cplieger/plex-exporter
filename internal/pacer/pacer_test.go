package pacer

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// Three loops sharing one pacer never get more than two slots in any one
// second, however their calls interleave.
func TestWait_shared_by_several_loops_stays_under_two_per_second(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := New(DefaultInterval)
		var mu sync.Mutex
		var got []time.Time
		var wg sync.WaitGroup
		for range 3 {
			wg.Go(func() {
				for range 10 {
					p.Wait(t.Context())
					mu.Lock()
					got = append(got, time.Now())
					mu.Unlock()
				}
			})
		}
		wg.Wait()
		for i := range got {
			n := 0
			for _, u := range got {
				if !u.Before(got[i]) && u.Before(got[i].Add(time.Second)) {
					n++
				}
			}
			if n > 2 {
				t.Fatalf("%d requests in the second after %v, want at most 2", n, got[i])
			}
		}
		if len(got) != 30 {
			t.Errorf("granted %d slots, want 30", len(got))
		}
	})
}

// A caller whose context has already ended returns at once and takes no
// slot, so the next caller's slot is still the current one.
func TestWait_ended_context_takes_no_slot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := New(time.Hour)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		start := time.Now()
		p.Wait(ctx)
		p.Wait(t.Context())
		if took := time.Since(start); took != 0 {
			t.Errorf("an ended wait then a live one took %v, want 0: the ended wait took the free slot", took)
		}
	})
}

// A wait whose context ends returns then, and keeps its slot: the caller
// after it waits for the slot after that one.
func TestWait_returns_when_its_context_ends_and_keeps_its_slot(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := New(time.Hour)
		p.Wait(t.Context())
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		p.Wait(ctx)
		if took := time.Since(start); took != time.Minute {
			t.Errorf("a wait whose context ends after a minute returned after %v", took)
		}
		p.Wait(t.Context())
		if took := time.Since(start); took != 2*time.Hour {
			t.Errorf("the next wait returned %v after the ended one began, want 2h: the ended wait kept its slot", took)
		}
	})
}
