package sessions

import (
	"context"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/plexapi/v4"
)

// sessionTimeout bounds how long a stopped session may remain in the
// tracker map before prune reclaims it.
const sessionTimeout = time.Minute

// staleSessionTimeout bounds how long a session can sit in a non-stopped
// state without receiving any update before we consider it orphaned and
// prune it.
const staleSessionTimeout = 5 * time.Minute

// PruneInterval is how often RunPruneLoop sweeps the tracker.
const PruneInterval = time.Minute

// maxSessionKeyLen and maxTrackedSessions bound the session tracker
// against a compromised or buggy Plex server that streams unbounded
// distinct sessionKey values. SessionKey is used both as a map key and
// as a Prometheus label value, so unbounded growth would OOM the
// exporter and inflate Mimir's active-series count.
const (
	maxSessionKeyLen   = 64
	maxTrackedSessions = 256
)

// Session is a single tracked Plex playback session. All fields are
// exported so callers (the Prometheus collector and the session poll
// handler in package server) can read and mutate the tracked state
// under the tracker's mutex without a wall of getter methods.
type Session struct {
	PlayStarted    time.Time
	LastUpdate     time.Time
	TranscodeType  string
	SubtitleAction string
	LibName        string
	LibID          string
	LibType        string
	// MediaKey is the rating key MediaMeta was fetched for; see MediaResolved.
	MediaKey string
	// VideoDecode, VideoEncode and the two codecs are set while the session
	// transcodes video (VideoTranscoding); see VideoPipeline.
	VideoDecode      string
	VideoEncode      string
	SourceVideoCodec string
	TargetVideoCodec string
	// An empty State means Plex sent none of plexapi's four words.
	State            plexapi.PlayerState
	Meta             plexapi.Item
	MediaMeta        plexapi.Item
	PrevPlayedTime   time.Duration
	VideoTranscoding bool
}

// Tracker is the in-memory active-session map. All lock-protected
// operations are encapsulated as methods; external callers must not
// access the mutex directly.
type Tracker struct {
	Sessions map[string]Session
	dropped  uint64
	// fullDrops counts the refusals since the map last filled, and
	// is non-zero exactly while the map is logged as full.
	fullDrops uint64
	mu        sync.Mutex
}

// NewTracker returns an empty session tracker ready for use.
func NewTracker() *Tracker {
	return &Tracker{
		Sessions: make(map[string]Session),
	}
}

// normalizeKey truncates a session key to maxSessionKeyLen so write and
// lookup always use the same map key. The cut must land on a rune boundary:
// the key is emitted verbatim as the `session` Prometheus label, and an
// invalid label value panics the collector goroutine.
func normalizeKey(id string) string {
	return textsafe.CapBytes(id, maxSessionKeyLen)
}

// UpdateLibraryLabels applies fn to the session identified by id under
// the tracker's lock. No-op if the session does not exist.
func (t *Tracker) UpdateLibraryLabels(id string, fn func(*Session)) {
	id = normalizeKey(id)
	t.mu.Lock()
	defer t.mu.Unlock()
	if ss, ok := t.Sessions[id]; ok {
		fn(&ss)
		t.Sessions[id] = ss
	}
}

// Counts returns how many sessions the tracker holds and how many times it
// has refused a new session at its cap since it was created.
func (t *Tracker) Counts() (tracked int, dropped uint64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.Sessions), t.dropped
}

// SnapshotSessions returns a copy of the sessions map under the tracker's lock.
func (t *Tracker) SnapshotSessions() map[string]Session {
	t.mu.Lock()
	defer t.mu.Unlock()
	return maps.Clone(t.Sessions)
}

// MediaResolved reports whether the tracked session id already carries
// library metadata fetched for exactly ratingKey AND resolved library
// labels, so the session poll can skip the /library/metadata refetch.
// MediaMeta is immutable per rating key; a rating-key change (episode
// auto-advance within one session) or unresolved labels (a degraded start
// before the library list is known) returns false and forces a refetch.
func (t *Tracker) MediaResolved(id, ratingKey string) bool {
	id = normalizeKey(id)
	t.mu.Lock()
	defer t.mu.Unlock()
	s, ok := t.Sessions[id]
	return ok && ratingKey != "" && s.MediaKey == ratingKey && s.LibName != ""
}

// bankPlayTime banks a playing session's elapsed play time into
// PrevPlayedTime, keeping plex_play_seconds_total monotonic. Caller holds
// the tracker mutex.
func (s *Session) bankPlayTime(now time.Time) {
	elapsed := now.Sub(s.PlayStarted)
	s.PrevPlayedTime += elapsed
}

// Update records a state transition for the given session key. The meta
// and mediaMeta arguments may be nil; when non-nil they replace the
// cached metadata on the tracked session. On a playing→non-playing
// transition the elapsed play time is banked into PrevPlayedTime to keep
// plex_play_seconds_total monotonic.
func (t *Tracker) Update(id string, newState plexapi.PlayerState, meta, mediaMeta *plexapi.Item) {
	id = normalizeKey(id)
	t.mu.Lock()
	defer t.mu.Unlock()

	// Reject new sessions once the map is full; existing sessions continue
	// to update. RunPruneLoop handles reclaiming stopped sessions.
	if _, existing := t.Sessions[id]; !existing && len(t.Sessions) >= maxTrackedSessions {
		t.dropped++
		if t.fullDrops == 0 {
			slog.Warn("session map full, dropping new sessions",
				"tracked", len(t.Sessions), "cap", maxTrackedSessions)
		}
		t.fullDrops++
		return
	}

	s := t.Sessions[id]
	if meta != nil {
		s.Meta = *meta
	}
	if mediaMeta != nil {
		s.MediaMeta = *mediaMeta
		if meta != nil {
			s.MediaKey = meta.RatingKey
		}
	}

	if s.State == plexapi.PlayerPlaying && newState != plexapi.PlayerPlaying {
		s.bankPlayTime(time.Now())
	}
	if s.State != plexapi.PlayerPlaying && newState == plexapi.PlayerPlaying {
		s.PlayStarted = time.Now()
	}

	s.State = newState
	s.LastUpdate = time.Now()
	t.Sessions[id] = s
}

// MarkAbsentStopped transitions every tracked session whose key is not in
// presentKeys to stopped, so a stream that vanished from the poll
// moves onto the 60s stopped-prune path instead of lingering to the
// 5-minute stale timeout. A session already stopped is left untouched; a
// playing session banks its elapsed play time on the implicit
// playing->stopped transition.
func (t *Tracker) MarkAbsentStopped(presentKeys []string) {
	present := make(map[string]bool, len(presentKeys))
	for _, k := range presentKeys {
		present[normalizeKey(k)] = true
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := time.Now()
	for k := range t.Sessions {
		if present[k] {
			continue
		}
		s := t.Sessions[k]
		if s.State == plexapi.PlayerStopped {
			continue
		}
		if s.State == plexapi.PlayerPlaying {
			s.bankPlayTime(now)
		}
		s.State = plexapi.PlayerStopped
		s.LastUpdate = now
		t.Sessions[k] = s
	}
}

// prune reclaims stopped sessions past the session timeout and non-stopped
// sessions idle past the stale-session timeout. Safe to call concurrently
// with Update.
func (t *Tracker) prune() {
	t.mu.Lock()
	defer t.mu.Unlock()
	var pruned, stale int
	for k := range t.Sessions {
		s := t.Sessions[k]
		remove := false
		switch {
		case s.State == plexapi.PlayerStopped && time.Since(s.LastUpdate) > sessionTimeout:
			remove = true
			pruned++
		case s.State != plexapi.PlayerStopped && time.Since(s.LastUpdate) > staleSessionTimeout:
			slog.Warn("pruning stale non-stopped session",
				"id", k, "state", s.State, "idle", time.Since(s.LastUpdate))
			remove = true
			stale++
		}
		if remove {
			delete(t.Sessions, k)
		}
	}
	if pruned > 0 || stale > 0 {
		slog.Debug("pruned expired sessions",
			"stopped", pruned, "stale", stale, "remaining", len(t.Sessions))
	}
	if t.fullDrops > 0 && len(t.Sessions) < maxTrackedSessions {
		slog.Info("session map has room again", "dropped", t.fullDrops)
		t.fullDrops = 0
	}
}

// RunPruneLoop drops, once a minute until ctx is cancelled, stopped sessions
// idle over a minute and other sessions idle over five minutes.
func (t *Tracker) RunPruneLoop(ctx context.Context, beat func()) {
	ticker := time.NewTicker(PruneInterval)
	defer ticker.Stop()
	for {
		beat()
		select {
		case <-ticker.C:
			t.prune()
		case <-ctx.Done():
			return
		}
	}
}
