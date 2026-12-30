package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cplieger/go/core/slogx/capture"
	"github.com/cplieger/plex-exporter/internal/library"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plex-exporter/internal/sessions"
	"github.com/cplieger/plexapi/v4"
	"github.com/cplieger/plexapi/v4/plextest"
)

func playingRow(id, key string, state plexapi.PlayerState) plexapi.Item {
	return plexapi.Item{
		SessionKey: id, RatingKey: key, Type: "movie",
		Player: &plexapi.Player{Device: "TV", State: state},
		User:   &plexapi.SessionUser{Title: "u1"},
	}
}

func reads(fp *fakePlex, line string) int {
	n := 0
	for _, l := range fp.Requests() {
		if l == line {
			n++
		}
	}
	return n
}

// Plex quotes Media.id, Part.id and Stream.id on /status/sessions and sends
// them bare on /library/metadata/<key>; the fake writes each route's form.
func TestRefreshSessions_basic_playing_session(t *testing.T) {
	fp := newFakePlex(t)
	fp.SetSessions(plexapi.Item{
		SessionKey: "s1", RatingKey: "100", Type: "movie", Title: "Test Movie",
		Player:  &plexapi.Player{Device: "Chrome", Product: "Plex Web", State: plexapi.PlayerPlaying, Local: true},
		Session: &plexapi.SessionBandwidth{Location: "lan", Bandwidth: 5000},
		User:    &plexapi.SessionUser{Title: "testuser"},
		Media: []plexapi.Media{{
			ID: 55, VideoResolution: "1080", Bitrate: 8000,
			Part: []plexapi.Part{{ID: 66, Decision: "copy", Stream: []plexapi.Stream{{ID: 77, StreamType: plexapi.StreamTypeAudio}}}},
		}},
	})
	fp.SetItems("1", plexapi.Item{
		RatingKey: "100", Type: "movie", Title: "Test Movie", LibrarySectionID: 1,
		Media: []plexapi.Media{{ID: 55, VideoResolution: "1080", Part: []plexapi.Part{{ID: 66}}}},
	})
	srv := New(fp.client(t))
	srv.Libraries = []library.Library{
		{ID: "1", Name: "Movies", Type: library.TypeMovie},
	}

	srv.refreshSessions(t.Context())

	snap := srv.Sessions.SnapshotSessions()
	if len(snap) != 1 {
		t.Fatalf("expected 1 session, got %d", len(snap))
	}
	s, ok := snap["s1"]
	if !ok {
		t.Fatal("session 's1' not found in tracker")
	}
	if s.State != plexapi.PlayerPlaying {
		t.Errorf("state = %q, want playing", s.State)
	}
	if s.LibName != "Movies" {
		t.Errorf("libName = %q, want Movies", s.LibName)
	}
	if s.LibID != "1" {
		t.Errorf("libID = %q, want 1", s.LibID)
	}
	srv.mu.Lock()
	reachable := srv.SessionsReachable
	srv.mu.Unlock()
	if !reachable {
		t.Errorf("sessionsReachable = %v, want true after successful poll", reachable)
	}
}

func TestRefreshSessions_with_transcode_session(t *testing.T) {
	fp := newFakePlex(t)
	fp.SetSessions(plexapi.Item{
		SessionKey: "s2", RatingKey: "200", Type: "movie", Title: "Transcode Movie",
		Player:  &plexapi.Player{Device: "Roku", Product: "Plex for Roku", State: plexapi.PlayerPlaying},
		Session: &plexapi.SessionBandwidth{Location: "wan", Bandwidth: 3000},
		User:    &plexapi.SessionUser{Title: "viewer"},
		Media:   []plexapi.Media{{VideoResolution: "720", Bitrate: 4000, Part: []plexapi.Part{{Decision: "transcode"}}}},
		TranscodeSession: &plexapi.TranscodeSession{
			VideoDecision: "transcode", AudioDecision: "copy", SubtitleDecision: "burn",
			SourceVideoCodec: "hevc", SourceAudioCodec: "eac3", VideoCodec: "h264", AudioCodec: "eac3",
		},
	})
	fp.SetItems("1", plexapi.Item{
		RatingKey: "200", Type: "movie", Title: "Transcode Movie", LibrarySectionID: 1,
		Media: []plexapi.Media{{VideoResolution: "1080"}},
	})
	srv := New(fp.client(t))
	srv.Libraries = []library.Library{
		{ID: "1", Name: "Movies", Type: library.TypeMovie},
	}

	srv.refreshSessions(t.Context())

	snap := srv.Sessions.SnapshotSessions()
	if len(snap) != 1 {
		t.Fatalf("expected 1 session, got %d", len(snap))
	}
	s, ok := snap["s2"]
	if !ok {
		t.Fatal("session 's2' not found in tracker")
	}
	if s.State != plexapi.PlayerPlaying {
		t.Errorf("state = %q, want playing", s.State)
	}
	if s.TranscodeType != metrics.ValVideo {
		t.Errorf("transcodeType = %q, want %q", s.TranscodeType, metrics.ValVideo)
	}
	if s.SubtitleAction != metrics.ValBurn {
		t.Errorf("subtitleAction = %q, want %q", s.SubtitleAction, metrics.ValBurn)
	}
}

func TestRefreshSessions_both_transcode(t *testing.T) {
	fp := newFakePlex(t)
	row := playingRow("s3", "300", plexapi.PlayerPlaying)
	row.Media = []plexapi.Media{{Part: []plexapi.Part{{Decision: "transcode"}}}}
	row.TranscodeSession = &plexapi.TranscodeSession{
		VideoDecision: "transcode", AudioDecision: "transcode", SubtitleDecision: "copy",
		SourceVideoCodec: "hevc", SourceAudioCodec: "dts", VideoCodec: "h264", AudioCodec: "aac",
	}
	fp.SetSessions(row)
	fp.SetItems("1", plexapi.Item{RatingKey: "300", Type: "movie", Title: "Both Transcode"})
	srv := New(fp.client(t))

	srv.refreshSessions(t.Context())

	snap := srv.Sessions.SnapshotSessions()
	s := snap["s3"]
	if s.TranscodeType != metrics.ValBoth {
		t.Errorf("transcodeType = %q, want %q", s.TranscodeType, metrics.ValBoth)
	}
	if s.SubtitleAction != metrics.ValCopy {
		t.Errorf("subtitleAction = %q, want %q", s.SubtitleAction, metrics.ValCopy)
	}
}

func TestRefreshSessions_no_transcode_session(t *testing.T) {
	fp := newFakePlex(t)
	row := playingRow("s4", "400", plexapi.PlayerPlaying)
	row.Media = []plexapi.Media{{VideoResolution: "4k", Part: []plexapi.Part{{Decision: "directplay"}}}}
	fp.SetSessions(row)
	fp.SetItems("1", plexapi.Item{RatingKey: "400", Type: "movie", Title: "Direct Play"})
	srv := New(fp.client(t))

	srv.refreshSessions(t.Context())

	s, ok := srv.Sessions.SnapshotSessions()["s4"]
	if !ok {
		t.Fatal("s4 is not tracked, want the direct-play session")
	}
	if s.TranscodeType != "" {
		t.Errorf("transcodeType = %q, want empty (no transcode session)", s.TranscodeType)
	}
	if s.SubtitleAction != "" {
		t.Errorf("subtitleAction = %q, want empty (no transcode session)", s.SubtitleAction)
	}
}

func TestRefreshSessions_empty_response(t *testing.T) {
	srv := New(newFakePlex(t).client(t))

	srv.refreshSessions(t.Context())

	snap := srv.Sessions.SnapshotSessions()
	if len(snap) != 0 {
		t.Errorf("expected 0 sessions, got %d", len(snap))
	}
	srv.mu.Lock()
	reachable := srv.SessionsReachable
	srv.mu.Unlock()
	if !reachable {
		t.Errorf("sessionsReachable = %v, want true after successful empty poll", reachable)
	}
}

// A rating key the library refuses gates the metadata read only. Someone is
// watching that stream, so it stays in the play metrics and reaches the
// stopped path when Plex drops it; only its library labels are lost.
func TestRefreshSessions_invalid_rating_key_keeps_the_session(t *testing.T) {
	// A key the gate passes and the library then refuses would be counted as
	// metadata_fetch, so each form the library refuses is checked here.
	for _, tc := range []struct {
		name, ratingKey string
	}{
		{"non-numeric", "not-a-number"},
		{"leading zero", "007"},
		{"zero", "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fp := newFakePlex(t)
			fp.SetSessions(playingRow("s5", tc.ratingKey, plexapi.PlayerPlaying))
			srv := New(fp.client(t))
			srv.Name, srv.ID = "srv", "mid"

			srv.refreshSessions(t.Context())

			snap := srv.Sessions.SnapshotSessions()
			if len(snap) != 1 {
				t.Fatalf("tracked sessions = %d, want 1: a refused key is not an absent stream", len(snap))
			}
			if got := series(t, srv, metrics.DescPlayCount); len(got) != 1 {
				t.Errorf("plex_plays_active series = %d, want 1", len(got))
			}
			srv.mu.Lock()
			errCount := srv.ErrorCounts["invalid_rating_key"]
			fetchCount := srv.ErrorCounts["metadata_fetch"]
			srv.mu.Unlock()
			if errCount != 1 {
				t.Errorf("errorCounts[invalid_rating_key] = %v, want 1", errCount)
			}
			if fetchCount != 0 {
				t.Errorf("errorCounts[metadata_fetch] = %v, want 0: the key never reached a read", fetchCount)
			}
			if n := fp.metadataReads(0); n != 0 {
				t.Errorf("metadata reads = %d, want 0", n)
			}
		})
	}
}

// Plex owns the rating key's bytes, so the key the library refuses reaches the
// log as untrusted text: a raw newline in it would forge a second record and an
// escape would carry terminal control.
func TestRefreshSessions_rejected_rating_key_is_sanitised_in_the_log(t *testing.T) {
	logs := capture.Default(t)
	fp := newFakePlex(t)
	fp.SetSessions(playingRow("s5", "1\n2\x1b[31m"+strings.Repeat("9", 2*maxLabelLen), plexapi.PlayerPlaying))
	srv := New(fp.client(t))

	srv.refreshSessions(t.Context())

	key, ok := logs.AttrValueExact("session poll: invalid rating key", "key")
	if !ok {
		t.Fatalf("no invalid rating key record, logged: %v", logs.Messages())
	}
	if strings.ContainsAny(key, "\n\r\x1b") {
		t.Errorf("logged key = %q, want no control runes", key)
	}
	if len(key) > maxLabelLen {
		t.Errorf("logged key is %d bytes, want at most %d", len(key), maxLabelLen)
	}
}

func TestRefreshSessions_fetch_error_records_error(t *testing.T) {
	fp := newFakePlex(t)
	fp.Answer("GET /status/sessions", plextest.Answer{Status: http.StatusInternalServerError})
	srv := New(fp.client(t))
	srv.SetSessionsReachable(true) // seed true so the error branch's flip to false is observable

	srv.refreshSessions(t.Context())

	srv.mu.Lock()
	errCount := srv.ErrorCounts["sessions_fetch"]
	reachable := srv.SessionsReachable
	srv.mu.Unlock()
	if errCount != 1 {
		t.Errorf("errorCounts[sessions_fetch] = %v, want 1", errCount)
	}
	if reachable {
		t.Errorf("sessionsReachable = %v, want false after fetch error", reachable)
	}
}

func TestRefreshSessions_metadata_fetch_failure_still_updates_tracker(t *testing.T) {
	fp := newFakePlex(t)
	fp.SetSessions(playingRow("s6", "600", plexapi.PlayerPaused))
	fp.Answer("GET /library/metadata/600", plextest.Answer{Status: http.StatusInternalServerError})
	srv := New(fp.client(t))

	srv.refreshSessions(t.Context())

	snap := srv.Sessions.SnapshotSessions()
	if len(snap) != 1 {
		t.Fatalf("expected 1 session, got %d", len(snap))
	}
	if n := reads(fp, "GET /library/metadata/600"); n != 1 {
		t.Errorf("metadata/600 reads = %d, want 1", n)
	}
	s := snap["s6"]
	if s.State != plexapi.PlayerPaused {
		t.Errorf("state = %q, want paused", s.State)
	}
}

func TestRefreshSessions_multiple_sessions(t *testing.T) {
	fp := newFakePlex(t)
	sa := playingRow("sa", "10", plexapi.PlayerPlaying)
	sa.Media = []plexapi.Media{{Part: []plexapi.Part{{Decision: "directplay"}}}}
	sb := playingRow("sb", "20", plexapi.PlayerPaused)
	sb.Media = []plexapi.Media{{Part: []plexapi.Part{{Decision: "transcode"}}}}
	sb.TranscodeSession = &plexapi.TranscodeSession{
		VideoDecision: "copy", AudioDecision: "transcode",
		SourceVideoCodec: "h264", SourceAudioCodec: "dts", VideoCodec: "h264", AudioCodec: "aac",
	}
	fp.SetSessions(sa, sb)
	fp.SetItems("1",
		plexapi.Item{RatingKey: "10", Type: "movie", Title: "M"},
		plexapi.Item{RatingKey: "20", Type: "movie", Title: "M"})
	srv := New(fp.client(t))

	srv.refreshSessions(t.Context())

	snap := srv.Sessions.SnapshotSessions()
	if len(snap) != 2 {
		t.Fatalf("expected 2 sessions, got %d", len(snap))
	}
	if snap["sa"].State != plexapi.PlayerPlaying {
		t.Errorf("sa state = %q, want playing", snap["sa"].State)
	}
	if snap["sb"].State != plexapi.PlayerPaused {
		t.Errorf("sb state = %q, want paused", snap["sb"].State)
	}
	// sb has audio transcode (audioDecision=transcode, dts→aac)
	if snap["sb"].TranscodeType != metrics.ValAudio {
		t.Errorf("sb transcodeType = %q, want %q", snap["sb"].TranscodeType, metrics.ValAudio)
	}
}

func TestRunSessionPollLoop_cancels_cleanly(t *testing.T) {
	// The loop is parked in its select before cancel(), so no tick can fire
	// first.
	synctest.Test(t, func(t *testing.T) {
		fp := newFakePlex(t)
		srv := New(fp.client(t))

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { srv.RunSessionPollLoop(ctx); close(done) }()
		synctest.Wait()

		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("RunSessionPollLoop did not exit after context cancel")
		}
		if got := fp.Requests(); len(got) != 0 {
			t.Errorf("requests before the first tick = %q, want none", got)
		}
	})
}

func TestFillSessionLibrary(t *testing.T) {
	libs := []library.Library{{ID: "5", Name: "4K Movies", Type: library.TypeMovie}}

	t.Run("preset libName is preserved", func(t *testing.T) {
		ss := &sessions.Session{LibName: "Preset", LibID: "1", LibType: "movie"}
		media := testMeta(t, `{"librarySectionID":"5"}`)
		fillSessionLibrary(ss, &media, libs)
		if ss.LibName != "Preset" || ss.LibID != "1" || ss.LibType != "movie" {
			t.Errorf("preset labels overwritten: got (%q,%q,%q)", ss.LibName, ss.LibID, ss.LibType)
		}
	})

	t.Run("matching section sets labels", func(t *testing.T) {
		ss := &sessions.Session{}
		media := testMeta(t, `{"librarySectionID":"5"}`)
		fillSessionLibrary(ss, &media, libs)
		if ss.LibName != "4K Movies" || ss.LibID != "5" || ss.LibType != library.TypeMovie {
			t.Errorf("labels = (%q,%q,%q), want (4K Movies,5,movie)", ss.LibName, ss.LibID, ss.LibType)
		}
	})

	t.Run("no matching section leaves labels empty", func(t *testing.T) {
		ss := &sessions.Session{}
		media := testMeta(t, `{"librarySectionID":"999"}`)
		fillSessionLibrary(ss, &media, libs)
		if ss.LibName != "" || ss.LibID != "" || ss.LibType != "" {
			t.Errorf("labels should be empty on no match: got (%q,%q,%q)", ss.LibName, ss.LibID, ss.LibType)
		}
	})
}

func TestRefreshSessions_vanished_session_marked_stopped(t *testing.T) {
	fp := newFakePlex(t)
	fp.SetSessions(playingRow("s1", "100", plexapi.PlayerPlaying))
	fp.SetItems("1", plexapi.Item{RatingKey: "100", Type: "movie", Title: "Vanish Test", LibrarySectionID: 1})
	srv := New(fp.client(t))
	srv.Libraries = []library.Library{
		{ID: "1", Name: "Movies", Type: library.TypeMovie},
	}

	// Poll 1: s1 is actively playing.
	srv.refreshSessions(t.Context())
	snap := srv.Sessions.SnapshotSessions()
	if snap["s1"].State != plexapi.PlayerPlaying {
		t.Fatalf("after poll 1: s1 state = %q, want playing", snap["s1"].State)
	}

	// Poll 2: s1 is absent; refreshSessions must reconcile it to stopped
	// (the MarkAbsentStopped path) so it lands on the 60s stopped-prune timer
	// instead of the 5m stale-orphan path. It stays tracked because
	// refreshSessions itself does not prune.
	fp.SetSessions()
	srv.refreshSessions(t.Context())
	snap = srv.Sessions.SnapshotSessions()
	s, ok := snap["s1"]
	if !ok {
		t.Fatal("after poll 2: s1 should still be tracked (stopped, not yet pruned)")
	}
	if s.State != plexapi.PlayerStopped {
		t.Errorf("after poll 2: s1 state = %q, want stopped (vanished session must be reconciled)", s.State)
	}
}

// TestRefreshSessions_metadata_cached_per_rating_key pins the per-key
// metadata cache: while a session stays on the same rating key the
// /library/metadata fetch happens exactly once (the tracked MediaMeta is
// reused), and a rating-key change (episode auto-advance within one
// session) invalidates the cache and refetches.
func TestRefreshSessions_metadata_cached_per_rating_key(t *testing.T) {
	const read100, read101 = "GET /library/metadata/100", "GET /library/metadata/101"
	fp := newFakePlex(t)
	fp.SetItems("1",
		plexapi.Item{RatingKey: "100", Type: "episode", Title: "Episode One", LibrarySectionID: 1},
		plexapi.Item{RatingKey: "101", Type: "episode", Title: "Episode Two", LibrarySectionID: 1})
	episode := func(key string) plexapi.Item {
		row := playingRow("s1", key, plexapi.PlayerPlaying)
		row.Type = plexapi.TypeEpisode
		return row
	}
	fp.SetSessions(episode("100"))
	srv := New(fp.client(t))
	srv.Libraries = []library.Library{
		{ID: "1", Name: "Shows", Type: library.TypeShow},
	}

	srv.refreshSessions(t.Context())
	if got := reads(fp, read100); got != 1 {
		t.Fatalf("after poll 1: metadata/100 hits = %d, want 1", got)
	}

	since := len(fp.Requests())
	srv.refreshSessions(t.Context())
	if got := fp.metadataReads(since); got != 0 {
		t.Errorf("after poll 2: metadata reads = %d, want 0 (cached)", got)
	}
	snap := srv.Sessions.SnapshotSessions()
	if title := snap["s1"].MediaMeta.Title; title != "Episode One" {
		t.Errorf("after poll 2: MediaMeta.Title = %q, want Episode One (cache preserved)", title)
	}

	fp.SetSessions(episode("101"))
	srv.refreshSessions(t.Context())
	if h100, h101 := reads(fp, read100), reads(fp, read101); h100 != 1 || h101 != 1 {
		t.Errorf("after poll 3: metadata hits = 100:%d 101:%d, want 100:1 101:1", h100, h101)
	}
	snap = srv.Sessions.SnapshotSessions()
	if title := snap["s1"].MediaMeta.Title; title != "Episode Two" {
		t.Errorf("after poll 3: MediaMeta.Title = %q, want Episode Two (refetched on key change)", title)
	}
	if lib := snap["s1"].LibName; lib != "Shows" {
		t.Errorf("after poll 3: LibName = %q, want Shows", lib)
	}
}

// TestRefreshSessions_unresolved_library_refetches_metadata pins the
// degraded-start recovery contract: a session whose library labels could
// not resolve at first fetch (library list not yet known) keeps refetching
// metadata until the labels resolve, instead of caching the unresolved state
// for the session's lifetime.
func TestRefreshSessions_unresolved_library_refetches_metadata(t *testing.T) {
	fp := newFakePlex(t)
	fp.SetSessions(playingRow("s1", "100", plexapi.PlayerPlaying))
	fp.SetItems("1", plexapi.Item{RatingKey: "100", Type: "movie", Title: "M", LibrarySectionID: 1})
	srv := New(fp.client(t))
	// Degraded start: the library list is not known yet.
	srv.refreshSessions(t.Context())
	snap := srv.Sessions.SnapshotSessions()
	if lib := snap["s1"].LibName; lib != "" {
		t.Fatalf("after poll 1: LibName = %q, want empty (no libraries known)", lib)
	}

	// Refresh recovered: the library list is now known. The next poll must
	// refetch (unresolved labels are not cached) and resolve the labels.
	srv.Libraries = []library.Library{
		{ID: "1", Name: "Movies", Type: library.TypeMovie},
	}
	srv.refreshSessions(t.Context())
	if got := reads(fp, "GET /library/metadata/100"); got != 2 {
		t.Errorf("metadata hits = %d, want 2 (unresolved labels force refetch)", got)
	}
	snap = srv.Sessions.SnapshotSessions()
	if lib := snap["s1"].LibName; lib != "Movies" {
		t.Errorf("after poll 2: LibName = %q, want Movies (labels resolved on refetch)", lib)
	}
}

// TestRefreshSessions_metadata_absent_records_error pins the disposition of a
// library item a live session points at but the server will not return.
// plexapi's Metadata answers an unknown answer for a 404 and for a container
// without the asked key alike, and fetchSessionMedia treats every error the
// same way: Warn plus plex_exporter_errors_total{type="metadata_fetch"}. The
// session stays tracked with its state, without library labels.
func TestRefreshSessions_metadata_absent_records_error(t *testing.T) {
	tests := map[string]*plextest.Answer{
		// The fake holds no item 700, so it answers Plex's marked 404.
		"not_found":       nil,
		"empty_container": {Body: `{"MediaContainer":{"Metadata":[]}}`},
	}
	for name, answer := range tests {
		t.Run(name, func(t *testing.T) {
			fp := newFakePlex(t)
			fp.SetSessions(playingRow("s7", "700", plexapi.PlayerPlaying))
			if answer != nil {
				fp.Answer("GET /library/metadata/700", *answer)
			}
			srv := New(fp.client(t))
			srv.Libraries = []library.Library{
				{ID: "1", Name: "Movies", Type: library.TypeMovie},
			}

			srv.refreshSessions(t.Context())

			if n := reads(fp, "GET /library/metadata/700"); n != 1 {
				t.Errorf("metadata/700 reads = %d, want 1", n)
			}
			srv.mu.Lock()
			errCount := srv.ErrorCounts["metadata_fetch"]
			srv.mu.Unlock()
			if errCount != 1 {
				t.Errorf("errorCounts[metadata_fetch] = %v, want 1", errCount)
			}
			snap := srv.Sessions.SnapshotSessions()
			s, ok := snap["s7"]
			if !ok {
				t.Fatal("session s7 not tracked, want tracked without library labels")
			}
			if s.State != plexapi.PlayerPlaying {
				t.Errorf("state = %q, want playing", s.State)
			}
			if s.LibName != "" {
				t.Errorf("libName = %q, want empty (no metadata to match a library)", s.LibName)
			}
		})
	}
}

// The session poll runs on the process context, so a shutdown mid-poll is the
// caller leaving and not Plex failing: it withdraws the reachability gauge and
// records no collection error.
func TestRefreshSessions_a_caller_leaving_records_no_error(t *testing.T) {
	srv := New(newFakePlex(t).client(t))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	srv.refreshSessions(ctx)

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if n := srv.ErrorCounts["sessions_fetch"]; n != 0 {
		t.Errorf("sessions_fetch errors = %v, want 0 for a poll the caller ended", n)
	}
	if srv.SessionsReachable {
		t.Error("SessionsReachable = true, want false: the poll read nothing")
	}
}

func filmPlex(t *testing.T, keys ...string) *fakePlex {
	t.Helper()
	fp := newFakePlex(t)
	items := make([]plexapi.Item, len(keys))
	for i, key := range keys {
		items[i] = plexapi.Item{RatingKey: key, Type: "movie", Title: "Film"}
	}
	fp.SetItems("1", items...)
	return fp
}

// The poll's own 30s deadline is a Plex too slow to answer, which the metadata
// counter has to carry, while the caller's context ending is not. Guarding on
// the errgroup's context instead of the caller's collapses the two.
func TestFetchSessionMedia_records_its_own_deadline_and_not_the_caller_leaving(t *testing.T) {
	for _, tc := range []struct {
		name        string
		callerEnded bool
		want        float64
	}{
		{"caller ended", true, 0},
		{"poll deadline", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				fp := filmPlex(t, "700")
				if !tc.callerEnded {
					hangUntil(t, fp, context.DeadlineExceeded, "GET /library/metadata/700")
				}
				srv := New(fp.client(t))
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tc.callerEnded {
					cancel()
				}
				work := []sessionWork{{
					sess:      &plexapi.Item{SessionKey: "s1", RatingKey: "700"},
					state:     plexapi.PlayerPlaying,
					keyUsable: true,
				}}

				start := time.Now()
				srv.fetchSessionMedia(ctx, work)

				if !tc.callerEnded && !slices.Contains(fp.Requests(), "GET /library/metadata/700") {
					t.Fatal("Setup: the metadata read never reached Plex, so the deadline cut nothing")
				}
				if took := time.Since(start); !tc.callerEnded && took != sessionFetchDeadline {
					t.Errorf("the held metadata read ended after %v, want the poll's %v deadline", took, sessionFetchDeadline)
				}
				srv.mu.Lock()
				defer srv.mu.Unlock()
				if n := srv.ErrorCounts["metadata_fetch"]; n != tc.want {
					t.Errorf("metadata_fetch errors = %v, want %v", n, tc.want)
				}
			})
		})
	}
}

// One spent poll deadline is one fault, so it counts once however many
// metadata reads were still queued behind it; counting per read would report
// a deadline miss as that many reads Plex failed.
func TestFetchSessionMedia_a_spent_deadline_counts_once_for_the_pass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		keys := []string{"700", "701", "702"}
		fp := filmPlex(t, keys...)
		srv := New(fp.client(t))
		var held []string
		var work []sessionWork
		for _, key := range keys {
			held = append(held, "GET /library/metadata/"+key)
			work = append(work, sessionWork{
				sess:      &plexapi.Item{SessionKey: "s" + key, RatingKey: key},
				state:     plexapi.PlayerPlaying,
				keyUsable: true,
			})
		}
		hangUntil(t, fp, context.DeadlineExceeded, held...)

		start := time.Now()
		srv.fetchSessionMedia(t.Context(), work)

		for _, key := range keys {
			if !slices.Contains(fp.Requests(), "GET /library/metadata/"+key) {
				t.Fatalf("Setup: the metadata read of %s never reached Plex, so the deadline cut fewer than three reads", key)
			}
		}
		if took := time.Since(start); took != sessionFetchDeadline {
			t.Errorf("the held metadata reads ended after %v, want the poll's %v deadline", took, sessionFetchDeadline)
		}
		srv.mu.Lock()
		defer srv.mu.Unlock()
		if n := srv.ErrorCounts["metadata_fetch"]; n != 1 {
			t.Errorf("metadata_fetch errors = %v, want 1: three reads behind one spent deadline are one fault, not three failed reads", n)
		}
	})
}

// The deadline counts for the reads it cut short, so a pass it cut none of
// owes the counter nothing: every session here already carries metadata for
// its rating key, so no read is issued and the clock alone is left. Guarding
// the arm on the context instead counts a fault no read suffered.
func TestFetchSessionMedia_a_spent_deadline_that_cut_no_read_records_nothing(t *testing.T) {
	fp := filmPlex(t, "700")
	fp.setStep(func(r *http.Request, next http.RoundTripper) (*http.Response, error) {
		t.Errorf("request %s %s, want none: the session's metadata is already resolved", r.Method, r.URL)
		return next.RoundTrip(r)
	})

	saved := sessionFetchDeadline
	sessionFetchDeadline = 0
	t.Cleanup(func() { sessionFetchDeadline = saved })

	srv := New(fp.client(t))
	sess := &plexapi.Item{SessionKey: "s1", RatingKey: "700", Type: "movie"}
	srv.Sessions.Update("s1", plexapi.PlayerPlaying, sess, &plexapi.Item{RatingKey: "700", Title: "Film"})
	srv.Sessions.UpdateLibraryLabels("s1", func(ss *sessions.Session) { ss.LibName = "Movies" })

	srv.fetchSessionMedia(t.Context(), []sessionWork{{
		sess:      sess,
		state:     plexapi.PlayerPlaying,
		keyUsable: true,
	}})

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if n := srv.ErrorCounts["metadata_fetch"]; n != 0 {
		t.Errorf("metadata_fetch errors = %v, want 0: the deadline cut no read short", n)
	}
}

// Only plexapi's four state words reach the tracker; anything else reaches
// it empty.
func TestBuildSessionWork_keeps_only_known_player_states(t *testing.T) {
	for _, tc := range []struct {
		name   string
		player *plexapi.Player
		want   plexapi.PlayerState
	}{
		{"playing", &plexapi.Player{State: "playing"}, plexapi.PlayerPlaying},
		{"paused", &plexapi.Player{State: "paused"}, plexapi.PlayerPaused},
		{"buffering", &plexapi.Player{State: "buffering"}, plexapi.PlayerBuffering},
		{"stopped", &plexapi.Player{State: "stopped"}, plexapi.PlayerStopped},
		{"another word", &plexapi.Player{State: "seeking"}, ""},
		{"another case", &plexapi.Player{State: "Playing"}, ""},
		{"no state", &plexapi.Player{}, ""},
		{"no player", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work := New(nil).buildSessionWork([]plexapi.Item{{SessionKey: "s1", RatingKey: "700", Player: tc.player}})
			if len(work) != 1 {
				t.Fatalf("buildSessionWork kept %d sessions, want 1", len(work))
			}
			if work[0].state != tc.want {
				t.Errorf("state = %q, want %q", work[0].state, tc.want)
			}
		})
	}
}
