package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/cplieger/go/measure/v3"
	"github.com/cplieger/plex-exporter/internal/library"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plex-exporter/internal/sessions"
	"github.com/cplieger/plexapi/v4"
	"pgregory.net/rapid"
)

// testMeta constructs a plexapi.Item from JSON to avoid anonymous
// struct tag mismatches in test literals.
//
// It takes testing.TB so benchmarks share the same decode path: a
// hand-written literal breaks when Item.Player/Session/User become
// pointers, since assigning through them compiles and then nil-derefs.
func testMeta(tb testing.TB, jsonStr string) plexapi.Item {
	tb.Helper()
	var m plexapi.Item
	if err := json.Unmarshal([]byte(jsonStr), &m); err != nil {
		tb.Fatalf("testMeta: %v", err)
	}
	return m
}

// sample is one exporter series as Registry.Gather reads it.
type sample struct {
	labels map[string]string
	family string
	value  float64
}

// gatherSamples runs collect once through a registry, failing on any sample
// the collector dropped, and returns every plex_* sample in page order.
func gatherSamples(tb testing.TB, collect func(*emitter)) []sample {
	tb.Helper()
	return gatherCollector(tb, newCollector(collect))
}

// gatherCollector is gatherSamples for a whole collector.
func gatherCollector(tb testing.TB, c *measure.Collector) []sample {
	tb.Helper()
	reg := measure.NewRegistry("")
	if err := reg.Register(c); err != nil {
		tb.Fatalf("Setup: register: %v", err)
	}
	fams, err := reg.Gather(tb.Context())
	if err != nil {
		tb.Fatalf("Gather() error = %v", err)
	}
	var out []sample
	for _, f := range fams {
		if !strings.HasPrefix(f.Name, "plex_") {
			continue
		}
		for _, smp := range f.Samples {
			labels := make(map[string]string, len(smp.Labels))
			for _, l := range smp.Labels {
				labels[l.Name] = l.Value
			}
			out = append(out, sample{labels: labels, family: f.Name, value: smp.Value})
		}
	}
	return out
}

// servePage returns the /metrics page a registry holding only c serves.
func servePage(tb testing.TB, c *measure.Collector) string {
	tb.Helper()
	reg := measure.NewRegistry("")
	if err := reg.Register(c); err != nil {
		tb.Fatalf("Setup: register: %v", err)
	}
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(tb.Context(), http.MethodGet, "/metrics", http.NoBody))
	if rec.Code != http.StatusOK {
		tb.Fatalf("GET /metrics = %d, want 200", rec.Code)
	}
	return rec.Body.String()
}

// byFamily groups samples by family name.
func byFamily(ss []sample) map[string][]sample {
	out := make(map[string][]sample)
	for _, s := range ss {
		out[s.family] = append(out[s.family], s)
	}
	return out
}

// --- Tests: sessionLabels ---

func TestSessionLabels(t *testing.T) {
	tests := []struct {
		name      string
		wantTitle string
		wantChild string
		wantGC    string
		meta      plexapi.Item
	}{
		{
			name:      "movie",
			meta:      plexapi.Item{Type: "movie", Title: "Inception"},
			wantTitle: "Inception",
		},
		{
			name: "episode",
			meta: plexapi.Item{
				Type: "episode", GrandparentTitle: "Breaking Bad",
				ParentTitle: "Season 1", Title: "Pilot",
			},
			wantTitle: "Breaking Bad", wantChild: "Season 1", wantGC: "Pilot",
		},
		{
			name: "track",
			meta: plexapi.Item{
				Type: "track", GrandparentTitle: "Pink Floyd",
				ParentTitle: "The Wall", Title: "Comfortably Numb",
			},
			wantTitle: "Pink Floyd", wantChild: "The Wall", wantGC: "Comfortably Numb",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			title, child, gc := sessionLabels(&tt.meta)
			if title != tt.wantTitle || child != tt.wantChild || gc != tt.wantGC {
				t.Errorf("sessionLabels() = (%q, %q, %q), want (%q, %q, %q)",
					title, child, gc, tt.wantTitle, tt.wantChild, tt.wantGC)
			}
		})
	}
}

func TestSessionLabels_movie_returns_title_only(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		title := rapid.String().Draw(t, "title")
		m := &plexapi.Item{Type: "movie", Title: title}
		gotTitle, gotChild, gotGC := sessionLabels(m)
		if gotTitle != title {
			t.Errorf("sessionLabels(movie) title = %q, want %q", gotTitle, title)
		}
		if gotChild != "" {
			t.Errorf("sessionLabels(movie) child = %q, want empty", gotChild)
		}
		if gotGC != "" {
			t.Errorf("sessionLabels(movie) grandchild = %q, want empty", gotGC)
		}
	})
}

func TestSessionLabels_episode_returns_hierarchy(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		gp := rapid.String().Draw(t, "grandparent")
		p := rapid.String().Draw(t, "parent")
		title := rapid.String().Draw(t, "title")
		m := &plexapi.Item{
			Type:             "episode",
			GrandparentTitle: gp,
			ParentTitle:      p,
			Title:            title,
		}
		gotTitle, gotChild, gotGC := sessionLabels(m)
		if gotTitle != gp {
			t.Errorf("sessionLabels(episode) title = %q, want %q", gotTitle, gp)
		}
		if gotChild != p {
			t.Errorf("sessionLabels(episode) child = %q, want %q", gotChild, p)
		}
		if gotGC != title {
			t.Errorf("sessionLabels(episode) grandchild = %q, want %q", gotGC, title)
		}
	})
}

// --- Tests: orDefault ---

func TestOrDefault(t *testing.T) {
	if got := orDefault("hello", "world"); got != "hello" {
		t.Errorf("orDefault(hello, world) = %q, want hello", got)
	}
	if got := orDefault("", "world"); got != "world" {
		t.Errorf("orDefault(empty, world) = %q, want world", got)
	}
}

func TestOrDefault_non_empty_returns_input(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := rapid.StringMatching(".+").Draw(t, "input")
		def := rapid.String().Draw(t, "default")
		got := orDefault(s, def)
		if got != s {
			t.Errorf("orDefault(%q, %q) = %q, want %q", s, def, got, s)
		}
	})
}

func TestOrDefault_empty_returns_default(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		def := rapid.String().Draw(t, "default")
		got := orDefault("", def)
		if got != def {
			t.Errorf("orDefault(\"\", %q) = %q, want %q", def, got, def)
		}
	})
}

// --- Tests: truncLabel (UTF-8 truncation at label boundary) ---

func TestTruncLabel(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"empty", "", ""},
		{"short ascii passthrough", "hello", "hello"},
		{"exact max length passthrough", strings.Repeat("a", maxLabelLen), strings.Repeat("a", maxLabelLen)},
		{"one byte over max truncates", strings.Repeat("a", maxLabelLen+1), strings.Repeat("a", maxLabelLen)},
		{
			"2-byte codepoint straddling boundary is dropped",
			strings.Repeat("a", 127) + "é" + "xx",
			strings.Repeat("a", 127),
		},
		{
			"3-byte codepoint straddling boundary is dropped",
			strings.Repeat("a", 126) + "€" + "zz",
			strings.Repeat("a", 126),
		},
		{
			"4-byte codepoint straddling boundary is dropped",
			strings.Repeat("a", 125) + "😀" + "zz",
			strings.Repeat("a", 125),
		},
		{
			"codepoint ending exactly at boundary is kept",
			strings.Repeat("a", 126) + "é" + "zz",
			strings.Repeat("a", 126) + "é",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := truncLabel(tc.input)
			if got != tc.want {
				t.Errorf("truncLabel(%q) = %q (len=%d), want %q (len=%d)",
					tc.input, got, len(got), tc.want, len(tc.want))
			}
		})
	}
}

func TestTruncLabel_invariants(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		s := rapid.String().Draw(t, "input")
		got := truncLabel(s)

		if len(got) > maxLabelLen {
			t.Fatalf("truncLabel(%q) len=%d exceeds maxLabelLen=%d", s, len(got), maxLabelLen)
		}
		if len(got) > len(s) {
			t.Fatalf("truncLabel(%q) len=%d exceeds input len=%d", s, len(got), len(s))
		}
		if utf8.ValidString(s) && !utf8.ValidString(got) {
			t.Fatalf("truncLabel(%q) produced invalid UTF-8 %q from valid input", s, got)
		}
		// Idempotent: truncating again must return the same value.
		if got2 := truncLabel(got); got2 != got {
			t.Fatalf("truncLabel not idempotent: truncLabel(%q)=%q, truncLabel(%q)=%q",
				s, got, got, got2)
		}
	})
}

// TestTruncLabel_all_continuation_bytes_walks_to_zero forces truncLabel's
// UTF-8 boundary-walk loop all the way down to i==0. A string longer than
// maxLabelLen made entirely of continuation bytes (0x80) has no rune-start
// byte, so the loop decrements i from maxLabelLen down to 0. The guard must
// stop AT zero (i > 0): a >= guard would index s[0], step to i=-1, and panic
// on s[:-1]. Plex API label strings are user-controlled and may be malformed
// UTF-8, so this is a real input class.
func TestTruncLabel_all_continuation_bytes_walks_to_zero(t *testing.T) {
	input := strings.Repeat("\x80", maxLabelLen+1)

	got := truncLabel(input)

	if got != "" {
		t.Errorf("truncLabel(all-continuation-bytes len=%d) = %q (len=%d), want %q",
			len(input), got, len(got), "")
	}
}

// --- Tests: streamLabels ---

func TestStreamLabels(t *testing.T) {
	tests := []struct {
		name     string
		wantType string
		wantRes  string
		meta     plexapi.Item
	}{
		{
			name:     "no media",
			meta:     plexapi.Item{},
			wantType: metrics.ValUnknown,
			wantRes:  "",
		},
		{
			name: "media with part decision",
			meta: plexapi.Item{
				Media: []plexapi.Media{{
					VideoResolution: "1080",
					Part:            []plexapi.Part{{Decision: "transcode"}},
				}},
			},
			wantType: "transcode",
			wantRes:  "1080",
		},
		{
			name: "media with empty part decision",
			meta: plexapi.Item{
				Media: []plexapi.Media{{
					VideoResolution: "4k",
					Part:            []plexapi.Part{{Decision: ""}},
				}},
			},
			wantType: metrics.ValUnknown,
			wantRes:  "4k",
		},
		{
			name: "media with no parts",
			meta: plexapi.Item{
				Media: []plexapi.Media{{VideoResolution: "720"}},
			},
			wantType: metrics.ValUnknown,
			wantRes:  "720",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotType, gotRes := streamLabels(&tt.meta)
			if gotType != tt.wantType {
				t.Errorf("streamLabels() type = %q, want %q", gotType, tt.wantType)
			}
			if gotRes != tt.wantRes {
				t.Errorf("streamLabels() res = %q, want %q", gotRes, tt.wantRes)
			}
		})
	}
}

// --- Tests: resolveLibrary ---

func TestResolveLibrary(t *testing.T) {
	libs := map[string]library.Library{
		"5": {ID: "5", Name: "4K Movies", Type: library.TypeMovie},
	}
	tests := []struct {
		name     string
		wantName string
		wantID   string
		wantType string
		sess     sessions.Session
	}{
		{
			name:     "cached library labels",
			sess:     sessions.Session{LibName: "Movies", LibID: "1", LibType: library.TypeMovie},
			wantName: "Movies",
			wantID:   "1",
			wantType: library.TypeMovie,
		},
		{
			name: "lookup by librarySectionID",
			sess: sessions.Session{
				MediaMeta: plexapi.Item{LibrarySectionID: 5},
			},
			wantName: "4K Movies",
			wantID:   "5",
			wantType: library.TypeMovie,
		},
		{
			name: "unknown fallback",
			sess: sessions.Session{
				MediaMeta: plexapi.Item{LibrarySectionID: 999},
			},
			wantName: metrics.ValUnknown,
			wantID:   "0",
			wantType: metrics.ValUnknown,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, id, typ := resolveLibrary(&tt.sess, libs)
			if name != tt.wantName {
				t.Errorf("resolveLibrary() name = %q, want %q", name, tt.wantName)
			}
			if id != tt.wantID {
				t.Errorf("resolveLibrary() id = %q, want %q", id, tt.wantID)
			}
			if typ != tt.wantType {
				t.Errorf("resolveLibrary() type = %q, want %q", typ, tt.wantType)
			}
		})
	}
}

// --- Tests: LabelAllowlist.Normalize ---

func TestNormalizeLabel(t *testing.T) {
	allowed := &metrics.LabelAllowlist{
		Allowed:  map[string]bool{"movie": true, "episode": true},
		Fallback: "other",
	}
	tests := []struct {
		name  string
		input string
		want  string
	}{
		{"known value passthrough", "movie", "movie"},
		{"case insensitive match returns lowercased", "Movie", "movie"},
		{"unknown value returns other", "clip", "other"},
		{"empty string returns other", "", "other"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := allowed.Normalize(tt.input)
			if got != tt.want {
				t.Errorf("Normalize(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestNormalizeLabel_with_known_allowlists(t *testing.T) {
	// Verify that the actual production allowlists work as expected.
	tests := []struct {
		name  string
		input string
		list  *metrics.LabelAllowlist
		want  string
	}{
		{"known stream type", "transcode", metrics.StreamTypeAllowlist, "transcode"},
		{"unknown stream type", "remux", metrics.StreamTypeAllowlist, "other"},
		{"known media type", "episode", metrics.MediaTypeAllowlist, "episode"},
		{"unknown media type", "audiobook", metrics.MediaTypeAllowlist, "other"},
		{"known resolution", "1080", metrics.ResolutionAllowlist, "1080"},
		{"unknown resolution", "8k", metrics.ResolutionAllowlist, "other"},
		{"empty resolution is known", "", metrics.ResolutionAllowlist, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.list.Normalize(tt.input)
			if got != tt.want {
				t.Errorf("Normalize(%q) = %q, want %q", tt.input, got, tt.want)
			}
		})
	}
}

func TestCollectServerMetrics(t *testing.T) {
	srv := &Server{
		Name:             "TestServer",
		ID:               "abc123",
		Version:          "1.40.0",
		Platform:         "Linux",
		PlatformVersion:  "6.1",
		PlexPass:         true,
		HostCPU:          0.42,
		HostMem:          0.65,
		TransmitBytes:    12345,
		ActiveTranscodes: 2,
		ResourcesRead:    true,
		BandwidthRead:    true,
		Libraries: []library.Library{
			{ID: "1", Name: "Movies", Type: library.TypeMovie, DurationTotal: 1000, StorageTotal: 2000, ItemsCount: 50, ItemsKnown: true},
			{ID: "2", Name: "TV Shows", Type: library.TypeShow, DurationTotal: 3000, StorageTotal: 4000},
		},
		Sessions: sessions.NewTracker(),
	}

	ms := gatherSamples(t, srv.collect)
	// Base: http_reachable, session_poll_reachable, http_retries, server_info,
	// active_transcodes, cpu + mem (ResourcesRead), transmit (BandwidthRead)
	// + len(metrics.ErrorTypes) error counters.
	// Plus: 2x lib_duration, 2x lib_storage, 1x lib_items (only Movies has a count that was read)
	// + walk_skipped and walk_complete
	// + 1x walkable per video library
	// + the tracker's two series and one deadline counter per fetch.
	// scan_schedule_unknown is absent: Plex's settings were never read.
	want := 8 + len(metrics.ErrorTypes) + 5 + 2 + 2 + 2 + len(metrics.RefreshFetches)
	if len(ms) != want {
		t.Errorf("Collect produced %d metrics, want %d", len(ms), want)
		for i, m := range ms {
			t.Logf("  [%d] %s", i, m.family)
		}
	}
}

func TestCollectWithPlexPassFalse(t *testing.T) {
	srv := &Server{
		Name:     "Srv",
		ID:       "id1",
		PlexPass: false,
		Sessions: sessions.NewTracker(),
	}

	ms := gatherSamples(t, srv.collect)
	// Base: http_reachable, session_poll_reachable, http_retries, server_info,
	// active_transcodes + len(metrics.ErrorTypes) error counters. The statistics
	// endpoints were never read, so cpu, mem and transmit are absent, and so is
	// scan_schedule_unknown. + walk_skipped and walk_complete + the tracker's
	// two series and one deadline counter per fetch.
	want := 5 + len(metrics.ErrorTypes) + 2 + 2 + len(metrics.RefreshFetches)
	if len(ms) != want {
		t.Errorf("Collect produced %d metrics, want %d", len(ms), want)
	}

	byDesc := byFamily(gatherSamples(t, srv.collect))
	for _, d := range []*metrics.Desc{metrics.DescHostCPU, metrics.DescHostMem, metrics.DescTransmitBytes} {
		if got := byDesc[d.Name]; len(got) != 0 {
			t.Errorf("Collect emitted %d %s samples, want 0 while the Plex Pass endpoint was never read", len(got), d.Name)
		}
	}
}

func TestCollectWithActiveSessions(t *testing.T) {
	tracker := sessions.NewTracker()
	meta := testMeta(t, `{
		"Player":{"device":"TV","product":"Plex for LG","local":true},
		"Session":{"location":"lan","bandwidth":10000},
		"User":{"title":"admin"},
		"Media":[{"videoResolution":"2160","bitrate":20000,"Part":[{"decision":"transcode"}]}]
	}`)
	mediaMeta := testMeta(t, `{"type":"movie","title":"4K Movie","Media":[{"videoResolution":"2160"}]}`)
	tracker.Sessions["s1"] = sessions.Session{
		PlayStarted:    time.Now().Add(-5 * time.Second),
		LastUpdate:     time.Now(),
		State:          sessions.StatePlaying,
		LibName:        "Movies",
		LibID:          "1",
		LibType:        library.TypeMovie,
		Meta:           meta,
		MediaMeta:      mediaMeta,
		TranscodeType:  "video",
		SubtitleAction: metrics.ValBurn,
	}

	srv := &Server{
		Name:             "TestPlex",
		ID:               "plex1",
		Version:          "1.40.0",
		Platform:         "Linux",
		PlatformVersion:  "6.1",
		PlexPass:         true,
		HostCPU:          0.5,
		HostMem:          0.7,
		TransmitBytes:    50000,
		ActiveTranscodes: 1,
		ResourcesRead:    true,
		BandwidthRead:    true,
		Libraries: []library.Library{
			{ID: "1", Name: "Movies", Type: library.TypeMovie, DurationTotal: 5000, StorageTotal: 10000, ItemsCount: 100, ItemsKnown: true},
		},
		Sessions: tracker,
	}

	ms := gatherSamples(t, srv.collect)
	// Base 8 (+ metrics.ErrorTypes) + 1 lib_duration + 1 lib_storage
	// + 1 lib_items + play_count + play_seconds + session_bandwidth + session_bitrate
	// + walk_skipped, walk_complete and 1 walkable, with
	// scan_schedule_unknown absent while Plex's settings were never read
	// + the tracker's two series and one deadline counter per fetch.
	want := 8 + len(metrics.ErrorTypes) + 3 + 4 + 3 + 2 + len(metrics.RefreshFetches)
	if len(ms) != want {
		t.Errorf("Collect with sessions produced %d metrics, want %d", len(ms), want)
	}
}

func TestCollectMultipleLibraries(t *testing.T) {
	srv := &Server{
		Name:    "Srv",
		ID:      "id1",
		Version: "1.0",
		Libraries: []library.Library{
			{ID: "1", Name: "Movies", Type: library.TypeMovie, DurationTotal: 100, StorageTotal: 200, ItemsCount: 10, ItemsKnown: true},
			{ID: "2", Name: "TV", Type: library.TypeShow, DurationTotal: 300, StorageTotal: 400, ItemsCount: 20, ItemsKnown: true},
			{ID: "3", Name: "Music", Type: library.TypeArtist, DurationTotal: 500, StorageTotal: 600, ItemsCount: 30, ItemsKnown: true},
		},
		Sessions: sessions.NewTracker(),
	}

	ms := gatherSamples(t, srv.collect)
	// Base 5 (no host or bandwidth read) (+ metrics.ErrorTypes) + 3x lib_duration,
	// 3x lib_storage, 3x lib_items + walk_skipped, walk_complete and a walkable
	// series for each of the two video libraries, with scan_schedule_unknown
	// absent while Plex's settings were never read
	// + the tracker's two series and one deadline counter per fetch.
	want := 5 + len(metrics.ErrorTypes) + 9 + 4 + 2 + len(metrics.RefreshFetches)
	if len(ms) != want {
		t.Errorf("Collect multi-lib produced %d metrics, want %d", len(ms), want)
	}
}

func TestCollect_host_metrics_values(t *testing.T) {
	// Verify actual numeric values of host CPU and memory metrics.
	srv := &Server{
		Name:          "Srv",
		ID:            "id1",
		HostCPU:       0.42,
		HostMem:       0.65,
		ResourcesRead: true,
		Sessions:      sessions.NewTracker(),
	}

	byDesc := byFamily(gatherSamples(t, srv.collect))

	cpuMetrics := byDesc[metrics.DescHostCPU.Name]
	if len(cpuMetrics) != 1 {
		t.Fatalf("expected 1 cpu metric, got %d", len(cpuMetrics))
	}
	cpuVal := cpuMetrics[0].value
	if cpuVal != 0.42 {
		t.Errorf("host_cpu = %v, want 0.42", cpuVal)
	}

	memMetrics := byDesc[metrics.DescHostMem.Name]
	if len(memMetrics) != 1 {
		t.Fatalf("expected 1 mem metric, got %d", len(memMetrics))
	}
	memVal := memMetrics[0].value
	if memVal != 0.65 {
		t.Errorf("host_mem = %v, want 0.65", memVal)
	}
}

func TestCollect_library_items_published_for_a_known_count_including_zero(t *testing.T) {
	// A library whose count was read emits plex_library_items even when that
	// count is zero — an emptied library must report 0, not vanish. A library
	// whose count was never read emits nothing, so an unread section is never
	// published as a zero.
	srv := &Server{
		Name: "Srv",
		ID:   "id1",
		Libraries: []library.Library{
			{ID: "1", Name: "Movies", Type: library.TypeMovie, ItemsCount: 100, ItemsKnown: true},
			{ID: "2", Name: "TV", Type: library.TypeShow, ItemsCount: 0, ItemsKnown: true},
			{ID: "3", Name: "Music", Type: library.TypeArtist},
		},
		Sessions: sessions.NewTracker(),
	}

	byDesc := byFamily(gatherSamples(t, srv.collect))
	itemMetrics := byDesc[metrics.DescLibItems.Name]
	if len(itemMetrics) != 2 {
		t.Fatalf("expected 2 lib_items metrics (Movies and the emptied TV), got %d", len(itemMetrics))
	}

	byLibrary := make(map[string]float64, len(itemMetrics))
	contentTypes := make(map[string]string, len(itemMetrics))
	for _, m := range itemMetrics {
		labels, val := m.labels, m.value
		byLibrary[labels["library"]] = val
		contentTypes[labels["library"]] = labels["content_type"]
	}

	if got, ok := byLibrary["Movies"]; !ok || got != 100 {
		t.Errorf("lib_items{library=Movies} = %v (present %t), want 100", got, ok)
	}
	if got, ok := byLibrary["TV"]; !ok || got != 0 {
		t.Errorf("lib_items{library=TV} = %v (present %t), want 0 for a library read as empty", got, ok)
	}
	if _, ok := byLibrary["Music"]; ok {
		t.Error("lib_items{library=Music} was published, want absent for a count never read")
	}
	if contentTypes["Movies"] != "movies" {
		t.Errorf("content_type = %q, want movies", contentTypes["Movies"])
	}
	if contentTypes["TV"] != "episodes" {
		t.Errorf("content_type = %q, want episodes", contentTypes["TV"])
	}
}

// TestSessionIndex pins the grandchild_index label derivation: episodes and
// tracks expose their Plex index (episode/track number) as a string; movies
// and other types, and a missing/zero index, yield "".
func TestSessionIndex(t *testing.T) {
	tests := []struct {
		name string
		json string
		want string
	}{
		{"episode with index", `{"type":"episode","index":5}`, "5"},
		{"track with index", `{"type":"track","index":12}`, "12"},
		{"movie has no episode number", `{"type":"movie","index":0}`, ""},
		{"episode missing index", `{"type":"episode"}`, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := testMeta(t, tc.json)
			if got := sessionIndex(&m); got != tc.want {
				t.Errorf("sessionIndex(%s) = %q, want %q", tc.json, got, tc.want)
			}
		})
	}
}

// --- Tests: the identity gate ---

func TestCollect_blind_start_emits_only_exporter_metrics(t *testing.T) {
	// A transient failure on the first Refresh starts the exporter degraded:
	// it has never learned who the server is, so it publishes only its own
	// metrics and no server-scoped series (which would carry an empty
	// identity and land on a series no alert or dashboard matches).
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer ts.Close()

	srv := New(newTestClient(t, ts))
	if err := srv.Refresh(t.Context()); err == nil {
		t.Fatal("Refresh() error = nil, want an error from a server answering 500")
	}
	srv.recordError(metrics.ErrorRefresh)
	srv.SetHTTPReachable(false)

	ms := gatherSamples(t, srv.collect)

	// Five single-sample exporter metrics, one error counter per type and
	// one deadline counter per Plex Pass fetch. Fails without the identity
	// gate: plex_server_info alone adds one.
	if want := 5 + len(metrics.ErrorTypes) + len(metrics.RefreshFetches); len(ms) != want {
		t.Errorf("Collect produced %d metrics while blind, want %d", len(ms), want)
		for i, m := range ms {
			t.Logf("  [%d] %s", i, m.family)
		}
	}

	byDesc := make(map[string][]sample)
	for _, m := range ms {
		byDesc[m.family] = append(byDesc[m.family], m)
	}
	for _, d := range []*metrics.Desc{
		metrics.DescServerInfo, metrics.DescHostCPU, metrics.DescActiveTranscodes, metrics.DescLibDuration,
	} {
		if got := byDesc[d.Name]; len(got) != 0 {
			t.Errorf("Collect emitted %d %s samples while blind, want 0", len(got), d.Name)
		}
	}

	for _, m := range ms {
		labels := m.labels
		for _, name := range []string{metrics.LabelServer, metrics.LabelServerID} {
			if v, ok := labels[name]; ok {
				t.Errorf("%s carries %s=%q while blind, want no identity label", m.family, name, v)
			}
		}
	}

	reach := byDesc[metrics.DescHTTPReachable.Name]
	if len(reach) != 1 {
		t.Fatalf("Collect emitted %d plex_http_reachable samples, want 1", len(reach))
	}
	if v := reach[0].value; v != 0 {
		t.Errorf("plex_http_reachable = %v while blind, want 0", v)
	}

	var refreshErrors float64
	for _, m := range byDesc[metrics.DescErrors.Name] {
		labels, v := m.labels, m.value
		if labels["type"] == "refresh" {
			refreshErrors = v
		}
	}
	if refreshErrors != 1 {
		t.Errorf("plex_exporter_errors_total{type=refresh} = %v, want 1", refreshErrors)
	}
}

// Before Plex has answered, the page already carries the build the exporter
// runs, so a query can join any of its series on it.
func TestCollector_serves_build_info_before_plex_answers(t *testing.T) {
	reg := measure.NewRegistry("")
	reg.MustRegister(New(nil).Collector("v1.4.0"))
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/metrics", http.NoBody))
	page := rec.Body.String()

	if want := `plex_exporter_build_info{version="v1.4.0"} 1` + "\n"; !strings.Contains(page, want) {
		t.Errorf("page lacks %q:\n%s", want, page)
	}
	if n := strings.Count(page, "\nplex_exporter_build_info{"); n != 1 {
		t.Errorf("page carries %d plex_exporter_build_info samples, want 1", n)
	}
}

func TestCollect_session_tracker_fill_and_drops(t *testing.T) {
	srv := New(nil)
	for i := range 256 {
		srv.Sessions.Update(fmt.Sprintf("s%d", i), sessions.StatePlaying, nil, nil)
	}
	for i := range 3 {
		srv.Sessions.Update(fmt.Sprintf("new%d", i), sessions.StatePlaying, nil, nil)
	}

	if got, ok := valueOf(t, srv, metrics.DescSessionsTracked, nil); !ok || got != 256 {
		t.Errorf("plex_sessions_tracked = %v (present %t), want 256", got, ok)
	}
	if got, ok := valueOf(t, srv, metrics.DescSessionsDropped, nil); !ok || got != 3 {
		t.Errorf("plex_sessions_dropped_total = %v (present %t), want 3", got, ok)
	}
}

func TestCollect_plex_pass_gauges_absent_until_read(t *testing.T) {
	// Host CPU/memory publish only once /statistics/resources has answered,
	// and transmit bytes only once /statistics/bandwidth has: both 404 without
	// Plex Pass, and a value nothing read must not be published as 0.
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/statistics/resources" {
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsResources":[
				{"hostCpuUtilization":25.0,"hostMemoryUtilization":50.0},
				{"hostCpuUtilization":42.0,"hostMemoryUtilization":65.0}
			]}}`)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer ts.Close()

	srv := New(newTestClient(t, ts))
	srv.ID = "id1"
	srv.Name = "Srv"

	byDesc := byFamily(gatherSamples(t, srv.collect))

	if got := byDesc[metrics.DescServerInfo.Name]; len(got) != 1 {
		t.Errorf("Collect emitted %d plex_server_info samples with identity known, want 1", len(got))
	}
	// Fails without the ResourcesRead and BandwidthRead gates: each would
	// publish a 0 before its endpoint was ever read.
	for _, d := range []*metrics.Desc{metrics.DescHostCPU, metrics.DescHostMem, metrics.DescTransmitBytes} {
		if got := byDesc[d.Name]; len(got) != 0 {
			t.Errorf("Collect emitted %d %s samples before the endpoint was read, want 0", len(got), d.Name)
		}
	}

	srv.refreshResources(t.Context())

	byDesc = byFamily(gatherSamples(t, srv.collect))

	// Fails if refreshResources forgets to set ResourcesRead.
	cpu := byDesc[metrics.DescHostCPU.Name]
	if len(cpu) != 1 {
		t.Fatalf("Collect emitted %d plex_host_cpu_utilization_ratio samples after a read, want 1", len(cpu))
	}
	if v := cpu[0].value; v != 0.42 {
		t.Errorf("plex_host_cpu_utilization_ratio = %v, want 0.42", v)
	}
	mem := byDesc[metrics.DescHostMem.Name]
	if len(mem) != 1 {
		t.Fatalf("Collect emitted %d plex_host_memory_utilization_ratio samples after a read, want 1", len(mem))
	}
	if v := mem[0].value; v != 0.65 {
		t.Errorf("plex_host_memory_utilization_ratio = %v, want 0.65", v)
	}
	if got := byDesc[metrics.DescTransmitBytes.Name]; len(got) != 0 {
		t.Errorf("Collect emitted %d plex_transmit_bytes_total samples while bandwidth 404s, want 0", len(got))
	}
}

func TestCollect_host_gauges_go_absent_when_a_statistics_read_answers_nothing(t *testing.T) {
	// The gauges carry what the last read found, so a read that answered
	// nothing withdraws them: serving the last good value on makes a dead
	// Plex Pass read look like a healthy host.
	var answers atomic.Bool
	answers.Store(true)
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !answers.Load() {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.URL.Path {
		case "/statistics/resources":
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsResources":[{"hostCpuUtilization":42.0,"hostMemoryUtilization":65.0}]}}`)
		case "/statistics/bandwidth":
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsBandwidth":[{"bytes":100,"at":1000}]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	srv := New(newTestClient(t, ts))
	srv.ID, srv.Name = "id1", "Srv"
	hostGauges := []*metrics.Desc{metrics.DescHostCPU, metrics.DescHostMem, metrics.DescTransmitBytes}

	srv.refreshResources(t.Context())
	srv.refreshBandwidth(t.Context())
	byDesc := byFamily(gatherSamples(t, srv.collect))
	for _, d := range hostGauges {
		if got := byDesc[d.Name]; len(got) != 1 {
			t.Fatalf("Collect emitted %d %s samples after a good read, want 1", len(got), d.Name)
		}
	}

	answers.Store(false)
	srv.refreshResources(t.Context())
	srv.refreshBandwidth(t.Context())
	byDesc = byFamily(gatherSamples(t, srv.collect))
	for _, d := range hostGauges {
		if got := byDesc[d.Name]; len(got) != 0 {
			t.Errorf("Collect emitted %d %s samples after a read that answered nothing, want 0", len(got), d.Name)
		}
	}
}

func TestCollect_identity_persists_across_failed_refresh(t *testing.T) {
	// Identity is overwritten only by a successful providers fetch, so a
	// Refresh that fails after one that worked keeps plex_server_info on the
	// earlier identity while plex_http_reachable reads 0.
	var fail atomic.Bool
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		switch r.URL.Path {
		case "/media/providers":
			fmt.Fprint(w, `{"MediaContainer":{
				"friendlyName":"TestPlex","machineIdentifier":"abc123","version":"1.40.0",
				"MediaProvider":[{"identifier":"com.plexapp.plugins.library","Feature":[
					{"type":"content","Directory":[
						{"title":"Movies","id":"1","type":"movie","durationTotal":1000,"storageTotal":2000}
					]}
				]}]
			}}`)
		case "/":
			fmt.Fprint(w, `{"MediaContainer":{
				"friendlyName":"TestPlex","machineIdentifier":"abc123",
				"version":"1.40.0","platform":"Linux","platformVersion":"6.1"
			}}`)
		case "/statistics/resources":
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsResources":[]}}`)
		case "/statistics/bandwidth":
			fmt.Fprint(w, `{"MediaContainer":{"StatisticsBandwidth":[]}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	srv := New(newTestClient(t, ts))
	if err := srv.Refresh(t.Context()); err != nil {
		t.Fatalf("first Refresh() error = %v, want nil", err)
	}
	srv.SetHTTPReachable(true)

	// Force the providers fetch again so the failure lands before s.ID is
	// assigned, the path a degraded start takes.
	srv.mu.Lock()
	srv.LastProvidersRefresh = time.Time{}
	srv.mu.Unlock()
	fail.Store(true)
	if err := srv.Refresh(t.Context()); err == nil {
		t.Fatal("second Refresh() error = nil, want an error from a server answering 500")
	}
	srv.SetHTTPReachable(false)

	byDesc := byFamily(gatherSamples(t, srv.collect))

	// Fails if identity were cleared on error, and fails if the gate were
	// widened to "identity known AND reachable".
	info := byDesc[metrics.DescServerInfo.Name]
	if len(info) != 1 {
		t.Fatalf("Collect emitted %d plex_server_info samples after a failed refresh, want 1", len(info))
	}
	labels := info[0].labels
	if labels[metrics.LabelServer] != "TestPlex" || labels[metrics.LabelServerID] != "abc123" {
		t.Errorf("plex_server_info labels = server=%q server_id=%q, want TestPlex abc123",
			labels[metrics.LabelServer], labels[metrics.LabelServerID])
	}

	reach := byDesc[metrics.DescHTTPReachable.Name]
	if len(reach) != 1 {
		t.Fatalf("Collect emitted %d plex_http_reachable samples, want 1", len(reach))
	}
	labels, v := reach[0].labels, reach[0].value
	if v != 0 {
		t.Errorf("plex_http_reachable = %v after a failed refresh, want 0", v)
	}
	if _, ok := labels[metrics.LabelServer]; ok {
		t.Errorf("plex_http_reachable carries server=%q, want no identity label", labels[metrics.LabelServer])
	}
}

// A counted key outside its label's declared values reaches measure, which
// drops it and reports the drop through Gather rather than serving it.
func TestCollector_drops_and_reports_an_undeclared_value(t *testing.T) {
	tests := []struct {
		name   string
		desc   *metrics.Desc
		label  string
		record func(*Server)
	}{
		{"error type", metrics.DescErrors, "type", func(s *Server) {
			s.recordError(metrics.ErrorType("totally_unknown_type"))
		}},
		{"deadline fetch", metrics.DescRefreshDeadlineExceeded, "fetch", func(s *Server) {
			s.mu.Lock()
			s.deadlineMisses = map[string]float64{"totally_unknown_type": 1}
			s.mu.Unlock()
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := New(nil)
			tt.record(srv)
			reg := measure.NewRegistry("")
			reg.MustRegister(srv.Collector("v1.4.0"))

			fams, err := reg.Gather(t.Context())
			if err == nil || !strings.Contains(err.Error(), "outside the label's declared values") {
				t.Errorf("Gather() error = %v, want the undeclared-value drop", err)
			}
			for _, f := range fams {
				if f.Name != tt.desc.Name {
					continue
				}
				for _, smp := range f.Samples {
					for _, l := range smp.Labels {
						if l.Name == tt.label && l.Value == "totally_unknown_type" {
							t.Errorf("%s serves %s=%q, want it dropped", f.Name, l.Name, l.Value)
						}
					}
				}
			}
		})
	}
}
