package server

import (
	"time"

	"github.com/cplieger/go/health/v2"
	"github.com/cplieger/plex-exporter/internal/history"
	"github.com/cplieger/plex-exporter/internal/pulse"
	"github.com/cplieger/plex-exporter/internal/sessions"
)

// pulses are the loops' signs of life. The zero value shows none.
type pulses struct {
	refresh, sessions, prune, history, walk pulse.Pulse
}

// idleBeat is how often a loop that waits for minutes or hours wakes to beat.
const idleBeat = time.Minute

// WatchLoops registers the exporter's loops in loops, before any of them runs, and
// returns what /healthz says when one stops turning. A read that Plex does not
// answer ends at its own time limit, so it stops no loop.
func (s *Server) WatchLoops(loops *health.Loops) ([]health.Check, error) {
	// A long read beats before each request attempt. One attempt whose answer drips in
	// can last as long as the whole read may.
	long := func(read time.Duration) health.Lease {
		return health.Lease{Interval: idleBeat, Cycles: 3, Timeout: read, Attempts: 1}
	}
	specs := []health.LoopSpec{
		{ID: "refresh", Lease: health.Lease{Interval: refreshInterval, Cycles: 3, Timeout: refreshBudget + backgroundBudget, Attempts: 1}},
		{ID: "sessions", Lease: health.Lease{Interval: sessionPollInterval, Cycles: 3, Timeout: sessionFetchDeadline, Attempts: 1}},
		{ID: "prune", Lease: health.Lease{Interval: sessions.PruneInterval, Cycles: 3}},
		{ID: "history", Lease: long(history.LongestRead)},
		{ID: "library_walk", Lease: long(walkDeadline)},
	}
	reasons := []string{
		"the loop that reads the Plex server has stopped",
		"the loop that reads who is watching has stopped",
		"the loop that forgets ended sessions has stopped",
		"the loop that reads the watch history has stopped",
		"the loop that reads the libraries has stopped",
	}
	l, err := loops.AddAll(specs...)
	if err != nil {
		return nil, err
	}
	s.pulses = pulses{refresh: pulse.Of(l[0]), sessions: pulse.Of(l[1]), prune: pulse.Of(l[2]), history: pulse.Of(l[3]), walk: pulse.Of(l[4])}
	checks := make([]health.Check, len(l))
	for i := range l {
		checks[i] = health.Check{Signal: l[i], Name: specs[i].ID, Reason: reasons[i]}
	}
	return checks, nil
}
