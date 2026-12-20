package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cplieger/go/slogx/capture"
	"github.com/cplieger/plex-exporter/internal/library"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plex-exporter/internal/sessions"
	"github.com/cplieger/plexapi/v4"
)

// TestRefreshSessions_basic_playing_session carries the live /status/sessions
// wire shape: Plex quotes Media.id, Part.id and Stream.id on this endpoint but
// sends them bare on /library/metadata/<key>, so both forms appear below.
func TestRefreshSessions_basic_playing_session(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status/sessions":
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{
				"sessionKey":"s1",
				"ratingKey":"100",
				"type":"movie",
				"title":"Test Movie",
				"Player":{"device":"Chrome","product":"Plex Web","state":"playing","local":true},
				"Session":{"location":"lan","bandwidth":5000},
				"User":{"title":"testuser"},
				"Media":[{"id":"55","videoResolution":"1080","bitrate":8000,
					"Part":[{"id":"66","decision":"copy","Stream":[{"id":"77","streamType":2}]}]}]
			}]}}`)
		case "/library/metadata/100":
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{
				"ratingKey":"100",
				"type":"movie",
				"title":"Test Movie",
				"librarySectionID":"1",
				"Media":[{"id":55,"videoResolution":"1080","Part":[{"id":66}]}]
			}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)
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
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status/sessions":
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{
				"sessionKey":"s2",
				"ratingKey":"200",
				"type":"movie",
				"title":"Transcode Movie",
				"Player":{"device":"Roku","product":"Plex for Roku","state":"playing","local":false},
				"Session":{"location":"wan","bandwidth":3000},
				"User":{"title":"viewer"},
				"Media":[{"videoResolution":"720","bitrate":4000,"Part":[{"decision":"transcode"}]}],
				"TranscodeSession":{
					"key":"/transcode/sessions/abc123",
					"videoDecision":"transcode",
					"audioDecision":"copy",
					"subtitleDecision":"burn",
					"sourceVideoCodec":"hevc",
					"sourceAudioCodec":"eac3",
					"videoCodec":"h264",
					"audioCodec":"eac3",
					"container":"mkv"
				}
			}]}}`)
		case "/library/metadata/200":
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{
				"type":"movie",
				"title":"Transcode Movie",
				"librarySectionID":"1",
				"Media":[{"videoResolution":"1080"}]
			}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)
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
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status/sessions":
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{
				"sessionKey":"s3",
				"ratingKey":"300",
				"type":"movie",
				"title":"Both Transcode",
				"Player":{"device":"TV","state":"playing"},
				"User":{"title":"u1"},
				"Media":[{"Part":[{"decision":"transcode"}]}],
				"TranscodeSession":{
					"key":"/transcode/sessions/def456",
					"videoDecision":"transcode",
					"audioDecision":"transcode",
					"subtitleDecision":"copy",
					"sourceVideoCodec":"hevc",
					"sourceAudioCodec":"dts",
					"videoCodec":"h264",
					"audioCodec":"aac",
					"container":"mkv"
				}
			}]}}`)
		case "/library/metadata/300":
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{
				"type":"movie","title":"Both Transcode"
			}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)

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
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status/sessions":
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{
				"sessionKey":"s4",
				"ratingKey":"400",
				"type":"movie",
				"title":"Direct Play",
				"Player":{"device":"AppleTV","state":"playing","local":true},
				"User":{"title":"u2"},
				"Media":[{"videoResolution":"4k","Part":[{"decision":"directplay"}]}]
			}]}}`)
		case "/library/metadata/400":
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{
				"type":"movie","title":"Direct Play"
			}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)

	srv.refreshSessions(t.Context())

	snap := srv.Sessions.SnapshotSessions()
	s := snap["s4"]
	if s.TranscodeType != "" {
		t.Errorf("transcodeType = %q, want empty (no transcode session)", s.TranscodeType)
	}
	if s.SubtitleAction != "" {
		t.Errorf("subtitleAction = %q, want empty (no transcode session)", s.SubtitleAction)
	}
}

func TestRefreshSessions_empty_response(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/status/sessions" {
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[]}}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)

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
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/status/sessions" {
					fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{
						"sessionKey":"s5",
						"ratingKey":%q,
						"type":"movie",
						"title":"Refused Key",
						"Player":{"device":"Chrome","product":"Plex Web","state":"playing","local":true},
						"User":{"title":"u3"}
					}]}}`, tc.ratingKey)
					return
				}
				w.WriteHeader(http.StatusNotFound)
			})
			ts := httptest.NewServer(handler)
			defer ts.Close()

			client := newTestClient(t, ts)
			srv := New(client)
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
		})
	}
}

// Plex owns the rating key's bytes, so the key the library refuses reaches the
// log as untrusted text: a raw newline in it would forge a second record and an
// escape would carry terminal control.
func TestRefreshSessions_rejected_rating_key_is_sanitised_in_the_log(t *testing.T) {
	logs := capture.Default(t)
	body := `{"MediaContainer":{"Metadata":[{
		"sessionKey":"s5",
		"ratingKey":"1\n2\u001b[31m` + strings.Repeat("9", 2*maxLabelLen) + `",
		"Player":{"state":"playing"},
		"User":{"title":"u3"}
	}]}}`
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/status/sessions" {
			fmt.Fprint(w, body)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	srv := New(newTestClient(t, ts))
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
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)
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
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status/sessions":
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{
				"sessionKey":"s6",
				"ratingKey":"600",
				"type":"movie",
				"title":"Metadata Fail",
				"Player":{"device":"TV","state":"paused"},
				"User":{"title":"u4"},
				"Media":[{"Part":[{"decision":"copy"}]}]
			}]}}`)
		case "/library/metadata/600":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)

	srv.refreshSessions(t.Context())

	snap := srv.Sessions.SnapshotSessions()
	if len(snap) != 1 {
		t.Fatalf("expected 1 session, got %d", len(snap))
	}
	s := snap["s6"]
	if s.State != plexapi.PlayerPaused {
		t.Errorf("state = %q, want paused", s.State)
	}
}

func TestRefreshSessions_multiple_sessions(t *testing.T) {
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status/sessions":
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[
				{
					"sessionKey":"sa",
					"ratingKey":"10",
					"Player":{"state":"playing"},
					"User":{"title":"u1"},
					"Media":[{"Part":[{"decision":"directplay"}]}]
				},
				{
					"sessionKey":"sb",
					"ratingKey":"20",
					"Player":{"state":"paused"},
					"User":{"title":"u2"},
					"Media":[{"Part":[{"decision":"transcode"}]}],
					"TranscodeSession":{
						"key":"/transcode/sessions/xyz",
						"videoDecision":"copy",
						"audioDecision":"transcode",
						"subtitleDecision":"",
						"sourceVideoCodec":"h264",
						"sourceAudioCodec":"dts",
						"videoCodec":"h264",
						"audioCodec":"aac",
						"container":"mkv"
					}
				}
			]}}`)
		case "/library/metadata/10", "/library/metadata/20":
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"type":"movie","title":"M"}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)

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
	handler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"MediaContainer":{"Metadata":[]}}`)
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)

	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { srv.RunSessionPollLoop(ctx); close(done) }()

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("RunSessionPollLoop did not exit after context cancel")
	}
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
	var pollCount int
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status/sessions":
			pollCount++
			if pollCount == 1 {
				fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"sessionKey":"s1","ratingKey":"100","type":"movie","Player":{"device":"TV","state":"playing"},"User":{"title":"u1"},"Media":[{"bitrate":8000,"Part":[{"decision":"copy"}]}]}]}}`)
				return
			}
			// Second poll: s1 has vanished from /status/sessions.
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[]}}`)
		case "/library/metadata/100":
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"100","type":"movie","title":"Vanish Test","librarySectionID":"1"}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)
	srv.Libraries = []library.Library{
		{ID: "1", Name: "Movies", Type: library.TypeMovie},
	}

	// Poll 1: s1 is actively playing.
	srv.refreshSessions(t.Context())
	snap := srv.Sessions.SnapshotSessions()
	if snap["s1"].State != plexapi.PlayerPlaying {
		t.Fatalf("after poll 1: s1 state = %q, want playing", snap["s1"].State)
	}

	// Poll 2: s1 is absent; refreshSessions must reconcile it to StateStopped
	// (the MarkAbsentStopped path) so it lands on the 60s stopped-prune timer
	// instead of the 5m stale-orphan path. It stays tracked because
	// refreshSessions itself does not prune.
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
	var (
		mu        sync.Mutex
		metaHits  = map[string]int{}
		pollCount int
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status/sessions":
			mu.Lock()
			pollCount++
			key := "100"
			if pollCount >= 3 {
				key = "101" // episode auto-advance: same session, new rating key
			}
			mu.Unlock()
			fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{
				"sessionKey":"s1",
				"ratingKey":"%s",
				"type":"episode",
				"Player":{"device":"TV","state":"playing"},
				"User":{"title":"u1"},
				"Media":[{"Part":[{"decision":"directplay"}]}]
			}]}}`, key)
		case "/library/metadata/100":
			mu.Lock()
			metaHits["100"]++
			mu.Unlock()
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{
				"ratingKey":"100","type":"episode","title":"Episode One","librarySectionID":"1"
			}]}}`)
		case "/library/metadata/101":
			mu.Lock()
			metaHits["101"]++
			mu.Unlock()
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{
				"ratingKey":"101","type":"episode","title":"Episode Two","librarySectionID":"1"
			}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)
	srv.Libraries = []library.Library{
		{ID: "1", Name: "Shows", Type: library.TypeShow},
	}

	// Poll 1: first sight of s1/100 fetches metadata.
	srv.refreshSessions(t.Context())
	mu.Lock()
	got := metaHits["100"]
	mu.Unlock()
	if got != 1 {
		t.Fatalf("after poll 1: metadata/100 hits = %d, want 1", got)
	}

	// Poll 2: same session, same rating key -- cached, no refetch.
	srv.refreshSessions(t.Context())
	mu.Lock()
	got = metaHits["100"]
	mu.Unlock()
	if got != 1 {
		t.Errorf("after poll 2: metadata/100 hits = %d, want 1 (cached)", got)
	}
	snap := srv.Sessions.SnapshotSessions()
	if title := snap["s1"].MediaMeta.Title; title != "Episode One" {
		t.Errorf("after poll 2: MediaMeta.Title = %q, want Episode One (cache preserved)", title)
	}

	// Poll 3: rating key advances to 101 -- cache invalidated, refetch.
	srv.refreshSessions(t.Context())
	mu.Lock()
	h100, h101 := metaHits["100"], metaHits["101"]
	mu.Unlock()
	if h100 != 1 || h101 != 1 {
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
	var (
		mu       sync.Mutex
		metaHits int
	)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/status/sessions":
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{
				"sessionKey":"s1",
				"ratingKey":"100",
				"type":"movie",
				"Player":{"device":"TV","state":"playing"},
				"User":{"title":"u1"},
				"Media":[{"Part":[{"decision":"directplay"}]}]
			}]}}`)
		case "/library/metadata/100":
			mu.Lock()
			metaHits++
			mu.Unlock()
			fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{
				"ratingKey":"100","type":"movie","title":"M","librarySectionID":"1"
			}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	client := newTestClient(t, ts)
	srv := New(client)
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
	mu.Lock()
	got := metaHits
	mu.Unlock()
	if got != 2 {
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
	tests := map[string]struct {
		body   string
		status int
	}{
		"not_found":       {status: http.StatusNotFound},
		"empty_container": {status: http.StatusOK, body: `{"MediaContainer":{"Metadata":[]}}`},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/status/sessions":
					fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{
						"sessionKey":"s7",
						"ratingKey":"700",
						"type":"movie",
						"title":"Vanished Item",
						"Player":{"device":"TV","state":"playing"},
						"User":{"title":"u5"},
						"Media":[{"Part":[{"decision":"copy"}]}]
					}]}}`)
				case "/library/metadata/700":
					// Without the marker a 404 is a *plexapi.StatusError, a
					// different disposition from the one this test pins.
					w.Header().Set("X-Plex-Protocol", "1.0")
					w.WriteHeader(test.status)
					fmt.Fprint(w, test.body)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			})
			ts := httptest.NewServer(handler)
			defer ts.Close()

			client := newTestClient(t, ts)
			srv := New(client)
			srv.Libraries = []library.Library{
				{ID: "1", Name: "Movies", Type: library.TypeMovie},
			}

			srv.refreshSessions(t.Context())

			srv.mu.Lock()
			errCount := srv.ErrorCounts["metadata_fetch"]
			srv.mu.Unlock()
			if errCount != 1 {
				t.Errorf("metadata/700 answered %d %q: errorCounts[metadata_fetch] = %v, want 1", test.status, test.body, errCount)
			}
			snap := srv.Sessions.SnapshotSessions()
			s, ok := snap["s7"]
			if !ok {
				t.Fatalf("metadata/700 answered %d %q: session s7 not tracked, want tracked without library labels", test.status, test.body)
			}
			if s.State != plexapi.PlayerPlaying {
				t.Errorf("metadata/700 answered %d %q: state = %q, want playing", test.status, test.body, s.State)
			}
			if s.LibName != "" {
				t.Errorf("metadata/700 answered %d %q: libName = %q, want empty (no metadata to match a library)", test.status, test.body, s.LibName)
			}
		})
	}
}

// The session poll runs on the process context, so a shutdown mid-poll is the
// caller leaving and not Plex failing: it withdraws the reachability gauge and
// records no collection error.
func TestRefreshSessions_a_caller_leaving_records_no_error(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"MediaContainer":{"Metadata":[]}}`)
	}))
	defer ts.Close()

	srv := New(newTestClient(t, ts))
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

// The poll's own 30s deadline is a Plex too slow to answer, which the metadata
// counter has to carry, while the caller's context ending is not. Guarding on
// the errgroup's context instead of the caller's collapses the two.
func TestFetchSessionMedia_records_its_own_deadline_and_not_the_caller_leaving(t *testing.T) {
	for _, tc := range []struct {
		name        string
		deadline    time.Duration
		callerEnded bool
		want        float64
	}{
		{"caller ended", 30 * time.Second, true, 0},
		{"poll deadline", time.Nanosecond, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"700","title":"Film"}]}}`)
			}))
			defer ts.Close()

			saved := sessionFetchDeadline
			sessionFetchDeadline = tc.deadline
			t.Cleanup(func() { sessionFetchDeadline = saved })

			srv := New(newTestClient(t, ts))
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

			srv.fetchSessionMedia(ctx, work)

			srv.mu.Lock()
			defer srv.mu.Unlock()
			if n := srv.ErrorCounts["metadata_fetch"]; n != tc.want {
				t.Errorf("metadata_fetch errors = %v, want %v", n, tc.want)
			}
		})
	}
}

// One spent poll deadline is one fault, so it counts once however many
// metadata reads were still queued behind it; counting per read would report
// a deadline miss as that many reads Plex failed.
func TestFetchSessionMedia_a_spent_deadline_counts_once_for_the_pass(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"700","title":"Film"}]}}`)
	}))
	defer ts.Close()

	saved := sessionFetchDeadline
	sessionFetchDeadline = time.Nanosecond
	t.Cleanup(func() { sessionFetchDeadline = saved })

	srv := New(newTestClient(t, ts))
	var work []sessionWork
	for _, key := range []string{"700", "701", "702"} {
		work = append(work, sessionWork{
			sess:      &plexapi.Item{SessionKey: "s" + key, RatingKey: key},
			state:     plexapi.PlayerPlaying,
			keyUsable: true,
		})
	}

	srv.fetchSessionMedia(t.Context(), work)

	srv.mu.Lock()
	defer srv.mu.Unlock()
	if n := srv.ErrorCounts["metadata_fetch"]; n != 1 {
		t.Errorf("metadata_fetch errors = %v, want 1: three reads behind one spent deadline are one fault, not three failed reads", n)
	}
}

// The deadline counts for the reads it cut short, so a pass it cut none of
// owes the counter nothing: every session here already carries metadata for
// its rating key, so no read is issued and the clock alone is left. Guarding
// the arm on the context instead counts a fault no read suffered.
func TestFetchSessionMedia_a_spent_deadline_that_cut_no_read_records_nothing(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("read of %s: the session's metadata is already cached", r.URL.Path)
	}))
	defer ts.Close()

	saved := sessionFetchDeadline
	sessionFetchDeadline = time.Nanosecond
	t.Cleanup(func() { sessionFetchDeadline = saved })

	srv := New(newTestClient(t, ts))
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

// A player's state reaches the tracker only as one of plexapi's four words.
// Any other word, a word in another case and a session with no player reach
// it empty, which the tracker reads as neither playing nor stopped.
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
