package sessions

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/plexapi/v4"
)

func TestTrackerUpdate(t *testing.T) {
	tracker := NewTracker()

	meta := &plexapi.Item{Title: "Test Movie", Type: "movie"}
	tracker.Update("s1", plexapi.PlayerPlaying, meta, nil)

	tracker.mu.Lock()
	s := tracker.Sessions["s1"]
	tracker.mu.Unlock()

	if s.State != plexapi.PlayerPlaying {
		t.Errorf("state = %q, want playing", s.State)
	}
	if s.Meta.Title != "Test Movie" {
		t.Errorf("title = %q, want Test Movie", s.Meta.Title)
	}
	if s.PlayStarted.IsZero() {
		t.Error("PlayStarted should be set")
	}
}

func TestTrackerUpdate_stop_accumulates_time(t *testing.T) {
	// Bubbled: bankPlayTime reads time.Now(), so on the synthetic clock the
	// banked duration equals exactly the slept interval, which a real clock
	// could only assert "> 0" for.
	synctest.Test(t, func(t *testing.T) {
		tracker := NewTracker()

		meta := &plexapi.Item{
			Title: "Test",
			Media: []plexapi.Media{{Bitrate: 1000}},
		}
		tracker.Update("s1", plexapi.PlayerPlaying, meta, nil)
		synctest.Sleep(10 * time.Millisecond)
		tracker.Update("s1", plexapi.PlayerStopped, nil, nil)

		tracker.mu.Lock()
		s := tracker.Sessions["s1"]
		tracker.mu.Unlock()

		if s.PrevPlayedTime != 10*time.Millisecond {
			t.Errorf("PrevPlayedTime = %v, want exactly 10ms", s.PrevPlayedTime)
		}
	})
}

func TestTrackerUpdateMetadata(t *testing.T) {
	tracker := NewTracker()

	meta := &plexapi.Item{Title: "Original"}
	tracker.Update("s1", plexapi.PlayerPlaying, meta, nil)

	newMeta := &plexapi.Item{Title: "Updated"}
	tracker.Update("s1", plexapi.PlayerPlaying, newMeta, nil)

	tracker.mu.Lock()
	s := tracker.Sessions["s1"]
	tracker.mu.Unlock()

	if s.Meta.Title != "Updated" {
		t.Errorf("title = %q, want Updated", s.Meta.Title)
	}
}

func TestTrackerNilMeta(t *testing.T) {
	tracker := NewTracker()

	tracker.Update("s1", plexapi.PlayerPlaying, nil, nil)

	tracker.mu.Lock()
	s := tracker.Sessions["s1"]
	tracker.mu.Unlock()

	if s.State != plexapi.PlayerPlaying {
		t.Errorf("state = %q, want playing", s.State)
	}
}

func TestRunPruneLoop_prunes_on_its_tick_until_cancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tracker := NewTracker()
		stale := func(id string) {
			tracker.mu.Lock()
			defer tracker.mu.Unlock()
			tracker.Sessions[id] = Session{State: plexapi.PlayerStopped, LastUpdate: time.Now().Add(-sessionTimeout - time.Nanosecond)}
		}
		pending := func(id string) bool {
			tracker.mu.Lock()
			defer tracker.mu.Unlock()
			_, ok := tracker.Sessions[id]
			return ok
		}

		stale("s1")
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan struct{})
		go func() { tracker.RunPruneLoop(ctx, func() {}); close(done) }()
		time.Sleep(time.Minute - time.Nanosecond)
		synctest.Wait()
		if !pending("s1") {
			t.Fatal("RunPruneLoop pruned before its first one-minute tick")
		}

		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if pending("s1") {
			t.Error("a session stopped past sessionTimeout survived the first tick, want it pruned")
		}

		stale("s2")
		time.Sleep(time.Minute - time.Nanosecond)
		synctest.Wait()
		if !pending("s2") {
			t.Fatal("RunPruneLoop pruned between its one-minute ticks")
		}
		time.Sleep(time.Nanosecond)
		synctest.Wait()
		if pending("s2") {
			t.Error("a session stopped past sessionTimeout after the first tick survived the second, want it pruned on every tick")
		}
		select {
		case <-done:
			t.Fatal("RunPruneLoop returned after its ticks, want it running until cancelled")
		default:
		}

		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("RunPruneLoop did not exit after context cancel")
		}
	})
}

func TestSessionTrackerResumeAfterStop(t *testing.T) {
	// Bubbled; the two legs sleep for different durations so the banked
	// total (10ms + 25ms) proves both play windows were accumulated, not
	// overwritten.
	synctest.Test(t, func(t *testing.T) {
		tracker := NewTracker()

		meta := &plexapi.Item{
			Title: "Resume Test",
			Media: []plexapi.Media{{Bitrate: 2000}},
		}
		tracker.Update("s1", plexapi.PlayerPlaying, meta, nil)
		synctest.Sleep(10 * time.Millisecond)
		tracker.Update("s1", plexapi.PlayerStopped, nil, nil)

		tracker.mu.Lock()
		prev := tracker.Sessions["s1"].PrevPlayedTime
		tracker.mu.Unlock()

		if prev != 10*time.Millisecond {
			t.Errorf("PrevPlayedTime after first stop = %v, want exactly 10ms", prev)
		}

		// Resume playing
		tracker.Update("s1", plexapi.PlayerPlaying, nil, nil)
		synctest.Sleep(25 * time.Millisecond)
		tracker.Update("s1", plexapi.PlayerStopped, nil, nil)

		tracker.mu.Lock()
		after := tracker.Sessions["s1"].PrevPlayedTime
		tracker.mu.Unlock()

		if after != 35*time.Millisecond {
			t.Errorf("PrevPlayedTime after resume+stop = %v, want exactly 35ms (10ms + 25ms accumulated)", after)
		}
	})
}

func TestSessionTrackerMediaMetaUpdate(t *testing.T) {
	tracker := NewTracker()

	meta := &plexapi.Item{Title: "Session", RatingKey: "12345"}
	mediaMeta := &plexapi.Item{Title: "Media Info", Type: "movie"}
	tracker.Update("s1", plexapi.PlayerPlaying, meta, mediaMeta)

	tracker.mu.Lock()
	s := tracker.Sessions["s1"]
	tracker.mu.Unlock()

	if s.MediaMeta.Title != "Media Info" {
		t.Errorf("mediaMeta.Title = %q, want Media Info", s.MediaMeta.Title)
	}
	if s.MediaMeta.Type != "movie" {
		t.Errorf("mediaMeta.Type = %q, want movie", s.MediaMeta.Type)
	}
	// Stored metadata carries the rating key it was fetched for, so the next
	// poll can skip the refetch while the session stays on the same item.
	if s.MediaKey != "12345" {
		t.Errorf("MediaKey = %q, want 12345", s.MediaKey)
	}
}

func TestSessionTrackerUpdate_truncates_long_session_key(t *testing.T) {
	tracker := NewTracker()
	longKey := strings.Repeat("x", maxSessionKeyLen+20)
	meta := &plexapi.Item{Title: "Long Key"}
	tracker.Update(longKey, plexapi.PlayerPlaying, meta, nil)

	tracker.mu.Lock()
	defer tracker.mu.Unlock()

	truncated := longKey[:maxSessionKeyLen]
	if _, ok := tracker.Sessions[truncated]; !ok {
		t.Errorf("session should be stored under truncated key (len=%d)", maxSessionKeyLen)
	}
	if _, ok := tracker.Sessions[longKey]; ok {
		t.Error("session should NOT be stored under the full-length key")
	}
}

func TestSessionTrackerUpdate_rejects_new_when_full(t *testing.T) {
	tracker := NewTracker()

	for i := range maxTrackedSessions {
		tracker.Update(fmt.Sprintf("s%d", i), plexapi.PlayerPlaying, nil, nil)
	}

	tracker.mu.Lock()
	count := len(tracker.Sessions)
	tracker.mu.Unlock()

	if count != maxTrackedSessions {
		t.Fatalf("sessions count = %d, want %d", count, maxTrackedSessions)
	}

	// New session should be rejected
	tracker.Update("new-session", plexapi.PlayerPlaying, nil, nil)

	tracker.mu.Lock()
	_, exists := tracker.Sessions["new-session"]
	afterCount := len(tracker.Sessions)
	tracker.mu.Unlock()

	if exists {
		t.Error("new session should be rejected when tracker is full")
	}
	if afterCount != maxTrackedSessions {
		t.Errorf("sessions count = %d, want %d (unchanged)", afterCount, maxTrackedSessions)
	}
}

func TestTrackerCounts_counts_each_dropped_session(t *testing.T) {
	tracker := NewTracker()
	for i := range maxTrackedSessions {
		tracker.Update(fmt.Sprintf("s%d", i), plexapi.PlayerPlaying, nil, nil)
	}
	if tracked, dropped := tracker.Counts(); tracked != maxTrackedSessions || dropped != 0 {
		t.Fatalf("Setup: Counts() = %d, %d at the cap, want %d, 0", tracked, dropped, maxTrackedSessions)
	}

	for i := range 5 {
		tracker.Update(fmt.Sprintf("new%d", i), plexapi.PlayerPlaying, nil, nil)
	}
	tracker.Update("new0", plexapi.PlayerPlaying, nil, nil)
	tracker.Update("s0", plexapi.PlayerPaused, nil, nil)

	tracked, dropped := tracker.Counts()
	if tracked != maxTrackedSessions {
		t.Errorf("tracked = %d, want %d", tracked, maxTrackedSessions)
	}
	if dropped != 6 {
		t.Errorf("dropped = %d, want 6: five new sessions, one refused twice, and no drop for a tracked one", dropped)
	}
}

func TestSessionTrackerUpdate_existing_session_updates_when_full(t *testing.T) {
	tracker := NewTracker()

	for i := range maxTrackedSessions {
		tracker.Update(fmt.Sprintf("s%d", i), plexapi.PlayerPlaying, nil, nil)
	}

	tracker.Update("s0", plexapi.PlayerStopped, nil, nil)

	tracker.mu.Lock()
	s := tracker.Sessions["s0"]
	tracker.mu.Unlock()

	if s.State != plexapi.PlayerStopped {
		t.Errorf("existing session state = %q, want stopped (should update even when full)", s.State)
	}
}

func TestUpdateLibraryLabels_normalizes_long_key(t *testing.T) {
	// UpdateLibraryLabels must truncate the key the same way Update does, so
	// a session stored via Update with a >64-byte key is found by
	// UpdateLibraryLabels using the original long key.
	tracker := NewTracker()
	longKey := strings.Repeat("a", maxSessionKeyLen+30)

	tracker.Update(longKey, plexapi.PlayerPlaying, &plexapi.Item{Title: "LongKey"}, nil)

	truncated := longKey[:maxSessionKeyLen]
	tracker.mu.Lock()
	if _, ok := tracker.Sessions[truncated]; !ok {
		t.Fatal("session not found under truncated key after Update")
	}
	tracker.mu.Unlock()

	var called bool
	tracker.UpdateLibraryLabels(longKey, func(s *Session) {
		called = true
		s.LibName = "Movies"
		s.LibID = "1"
		s.LibType = "movie"
	})
	if !called {
		t.Fatal("UpdateLibraryLabels did not find session with long key (truncation mismatch)")
	}

	tracker.mu.Lock()
	s := tracker.Sessions[truncated]
	tracker.mu.Unlock()
	if s.LibName != "Movies" {
		t.Errorf("LibName = %q, want Movies", s.LibName)
	}
}

func TestUpdateLibraryLabels_short_key_unchanged(t *testing.T) {
	tracker := NewTracker()
	shortKey := "short-session-id"

	tracker.Update(shortKey, plexapi.PlayerPlaying, &plexapi.Item{Title: "Short"}, nil)

	var called bool
	tracker.UpdateLibraryLabels(shortKey, func(s *Session) {
		called = true
		s.LibName = "TV Shows"
	})
	if !called {
		t.Fatal("UpdateLibraryLabels should find session with short key")
	}

	tracker.mu.Lock()
	s := tracker.Sessions[shortKey]
	tracker.mu.Unlock()
	if s.LibName != "TV Shows" {
		t.Errorf("LibName = %q, want TV Shows", s.LibName)
	}
}

func TestNormalizeKey(t *testing.T) {
	// Three regions matter: below the cap (unchanged), exactly at the cap
	// (unchanged — the limit is inclusive), and above the cap (truncated to
	// exactly maxSessionKeyLen bytes).
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"short key unchanged", "abc123", "abc123"},
		{"below cap unchanged", strings.Repeat("a", maxSessionKeyLen-1), strings.Repeat("a", maxSessionKeyLen-1)},
		{"at cap unchanged", strings.Repeat("b", maxSessionKeyLen), strings.Repeat("b", maxSessionKeyLen)},
		{"one past cap truncated", strings.Repeat("c", maxSessionKeyLen+1), strings.Repeat("c", maxSessionKeyLen)},
		{"well past cap truncated", strings.Repeat("y", maxSessionKeyLen+50), strings.Repeat("y", maxSessionKeyLen)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := normalizeKey(tc.in); got != tc.want {
				t.Errorf("normalizeKey(len=%d) = %q (len %d), want len %d",
					len(tc.in), got, len(got), len(tc.want))
			}
		})
	}
}

func TestTrackerUpdate_playing_to_paused_accumulates(t *testing.T) {
	tracker := NewTracker()
	tracker.mu.Lock()
	tracker.Sessions["s1"] = Session{
		State:       plexapi.PlayerPlaying,
		PlayStarted: time.Now().Add(-10 * time.Second),
		LastUpdate:  time.Now(),
		Meta:        plexapi.Item{Media: []plexapi.Media{{Bitrate: 1000}}},
	}
	tracker.mu.Unlock()

	tracker.Update("s1", plexapi.PlayerPaused, nil, nil)

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	s := tracker.Sessions["s1"]
	if s.State != plexapi.PlayerPaused {
		t.Errorf("state = %q, want paused", s.State)
	}
	if s.PrevPlayedTime == 0 {
		t.Error("PrevPlayedTime should accumulate on a playing->paused transition")
	}
}

func TestTrackerUpdate_paused_to_playing_resets_playstarted(t *testing.T) {
	tracker := NewTracker()
	oldStart := time.Now().Add(-time.Hour)
	tracker.mu.Lock()
	tracker.Sessions["s1"] = Session{
		State:       plexapi.PlayerPaused,
		PlayStarted: oldStart,
		LastUpdate:  time.Now(),
	}
	tracker.mu.Unlock()

	tracker.Update("s1", plexapi.PlayerPlaying, nil, nil)

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	s := tracker.Sessions["s1"]
	if !s.PlayStarted.After(oldStart) {
		t.Errorf("PlayStarted = %v, want reset to a recent time after %v", s.PlayStarted, oldStart)
	}
	if time.Since(s.PlayStarted) > time.Minute {
		t.Errorf("PlayStarted not reset to ~now: %v", s.PlayStarted)
	}
}

func TestMarkAbsentStopped(t *testing.T) {
	withMedia := plexapi.Item{Media: []plexapi.Media{{Bitrate: 1000}}}
	noMedia := plexapi.Item{Title: "no media"}

	tests := []struct {
		name           string
		state          plexapi.PlayerState
		meta           plexapi.Item
		present        []string
		wantState      plexapi.PlayerState
		wantTimeBanked bool
	}{
		{
			name:           "absent playing with media banks play time",
			state:          plexapi.PlayerPlaying,
			meta:           withMedia,
			present:        nil,
			wantState:      plexapi.PlayerStopped,
			wantTimeBanked: true,
		},
		{
			name:           "absent playing without media banks play time",
			state:          plexapi.PlayerPlaying,
			meta:           noMedia,
			present:        nil,
			wantState:      plexapi.PlayerStopped,
			wantTimeBanked: true,
		},
		{
			name:           "absent paused transitions to stopped without banking",
			state:          plexapi.PlayerPaused,
			meta:           withMedia,
			present:        nil,
			wantState:      plexapi.PlayerStopped,
			wantTimeBanked: false,
		},
		{
			name:           "present playing session is left untouched",
			state:          plexapi.PlayerPlaying,
			meta:           withMedia,
			present:        []string{"s1"},
			wantState:      plexapi.PlayerPlaying,
			wantTimeBanked: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tracker := NewTracker()
			tracker.mu.Lock()
			tracker.Sessions["s1"] = Session{
				State:       tc.state,
				PlayStarted: time.Now().Add(-10 * time.Second),
				LastUpdate:  time.Now().Add(-10 * time.Second),
				Meta:        tc.meta,
			}
			tracker.mu.Unlock()

			tracker.MarkAbsentStopped(tc.present)

			tracker.mu.Lock()
			defer tracker.mu.Unlock()
			s := tracker.Sessions["s1"]
			if s.State != tc.wantState {
				t.Errorf("state = %q, want %q", s.State, tc.wantState)
			}
			if (s.PrevPlayedTime > 0) != tc.wantTimeBanked {
				t.Errorf("PrevPlayedTime = %v, wantBanked = %v", s.PrevPlayedTime, tc.wantTimeBanked)
			}
		})
	}
}

func TestMarkAbsentStopped_already_stopped_not_rebanked(t *testing.T) {
	tracker := NewTracker()
	stoppedAt := time.Now().Add(-2 * time.Minute)
	tracker.mu.Lock()
	tracker.Sessions["gone"] = Session{
		State:          plexapi.PlayerStopped,
		PlayStarted:    time.Now().Add(-10 * time.Minute),
		LastUpdate:     stoppedAt,
		PrevPlayedTime: 5 * time.Second,
		Meta:           plexapi.Item{Media: []plexapi.Media{{Bitrate: 1000}}},
	}
	tracker.mu.Unlock()

	tracker.MarkAbsentStopped(nil)

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	s := tracker.Sessions["gone"]
	if s.PrevPlayedTime != 5*time.Second {
		t.Errorf("PrevPlayedTime = %v, want 5s unchanged (already-stopped session must not re-bank)", s.PrevPlayedTime)
	}
	if !s.LastUpdate.Equal(stoppedAt) {
		t.Errorf("LastUpdate = %v, want unchanged %v (early continue must skip the LastUpdate bump so prune can still reclaim)", s.LastUpdate, stoppedAt)
	}
}

func TestMarkAbsentStopped_normalizes_present_keys(t *testing.T) {
	tracker := NewTracker()
	longKey := strings.Repeat("k", maxSessionKeyLen+30)
	tracker.Update(longKey, plexapi.PlayerPlaying, &plexapi.Item{Title: "long"}, nil)

	// Reporting the same long key as present must normalize to the stored
	// key so the session is not transitioned to stopped.
	tracker.MarkAbsentStopped([]string{longKey})

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	s := tracker.Sessions[normalizeKey(longKey)]
	if s.State != plexapi.PlayerPlaying {
		t.Errorf("state = %q, want playing (a present key must be normalized to match the stored key)", s.State)
	}
}

func TestNormalizeKey_continuation_bytes_walk_to_zero(t *testing.T) {
	// A session key longer than maxSessionKeyLen made entirely of UTF-8
	// continuation bytes (0x80) has no rune-start byte, so the boundary walk
	// decrements i from maxSessionKeyLen down to 0. The guard must stop at zero
	// (i > 0): a >= guard would index id[0], step to -1, and panic on id[:-1].
	input := strings.Repeat("\x80", maxSessionKeyLen+1)

	got := normalizeKey(input)

	if got != "" {
		t.Errorf("normalizeKey(all-continuation-bytes len=%d) = %q (len=%d), want %q",
			len(input), got, len(got), "")
	}
	if len(got) > maxSessionKeyLen {
		t.Errorf("normalizeKey result len %d exceeds maxSessionKeyLen %d", len(got), maxSessionKeyLen)
	}
}

func TestSnapshotSessions_returns_independent_copy(t *testing.T) {
	tracker := NewTracker()
	tracker.Update("s1", plexapi.PlayerPlaying, nil, nil)

	snap := tracker.SnapshotSessions()
	if len(snap) != 1 {
		t.Fatalf("snapshot len = %d, want 1", len(snap))
	}

	// Mutating the returned map must not affect the tracker's: the collector
	// iterates the snapshot outside the tracker lock, so a shared map would
	// be a data race.
	snap["s2"] = Session{State: plexapi.PlayerPlaying}
	delete(snap, "s1")

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if _, ok := tracker.Sessions["s1"]; !ok {
		t.Error("deleting from the snapshot removed s1 from the tracker (map not copied)")
	}
	if _, ok := tracker.Sessions["s2"]; ok {
		t.Error("adding to the snapshot leaked s2 into the tracker (map not copied)")
	}
}

func TestTrackerUpdate_stop_without_media_banks_time(t *testing.T) {
	tracker := NewTracker()
	tracker.mu.Lock()
	tracker.Sessions["s1"] = Session{
		State:       plexapi.PlayerPlaying,
		PlayStarted: time.Now().Add(-10 * time.Second),
		LastUpdate:  time.Now(),
	}
	tracker.mu.Unlock()

	tracker.Update("s1", plexapi.PlayerStopped, nil, nil)

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	s := tracker.Sessions["s1"]
	if s.PrevPlayedTime == 0 {
		t.Error("PrevPlayedTime should be banked on a playing->stopped transition even without media")
	}
}
