package server

import (
	"time"

	"github.com/cplieger/plexapi/v4"
)

const (
	refusedWaitFirst   = 5 * time.Second
	refusedWaitLongest = 5 * time.Minute
)

// refusal holds back a token that Plex refuses: each 401 in a row doubles the wait
// until it is sent again, and any other outcome ends it. The zero value holds
// nothing back.
type refusal struct {
	err   error // the 401 every read gets until the wait is over
	until time.Time
	wait  time.Duration
}

// answer is the 401 to give in place of a request at now, or nil to send it.
func (r *refusal) answer(now time.Time) error {
	if now.Before(r.until) {
		return r.err
	}
	return nil
}

// note takes the outcome of a request that was sent.
func (r *refusal) note(now time.Time, err error) {
	if plexapi.KindOf(err) != plexapi.KindUnauthorized {
		*r = refusal{}
		return
	}
	r.err = err
	r.wait = min(max(2*r.wait, refusedWaitFirst), refusedWaitLongest)
	r.until = now.Add(r.wait)
}

// refused is the 401 to give in place of a request, or nil to send it.
func (s *Server) refused() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refusal.answer(time.Now())
}

func (s *Server) noteRefusal(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refusal.note(time.Now(), err)
}
