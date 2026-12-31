// Package pulse lets a loop show that it turns.
package pulse

import (
	"context"
	"time"

	"github.com/cplieger/go/health/v2"
)

// Pulse is one loop's sign of life. The zero Pulse shows it to nobody.
type Pulse struct {
	loop *health.Loop
}

// Of returns the Pulse that beats loop.
func Of(loop *health.Loop) Pulse { return Pulse{loop: loop} }

// Beat says that the loop turns.
func (p Pulse) Beat() {
	if p.loop != nil {
		p.loop.Beat()
	}
}

// C wakes a loop that waits for long, so that it can beat.
func (p Pulse) C() <-chan time.Time {
	if p.loop == nil {
		return nil
	}
	return p.loop.C()
}

// Waiter lets a request wait for its slot.
type Waiter interface {
	Wait(ctx context.Context)
}

// Pacer is w for one loop: each request attempt of a long read beats, so only an
// attempt that hangs stops the pulse.
func (p Pulse) Pacer(w Waiter) Waiter { return pacer{Waiter: w, pulse: p} }

type pacer struct {
	Waiter
	pulse Pulse
}

func (b pacer) Wait(ctx context.Context) {
	b.pulse.Beat()
	b.Waiter.Wait(ctx)
	b.pulse.Beat()
}
