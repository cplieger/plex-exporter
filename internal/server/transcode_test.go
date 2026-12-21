package server

import (
	"encoding/json"
	"maps"
	"testing"

	"github.com/cplieger/plex-exporter/internal/library"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plexapi/v4"
)

func played(id, product, decision string, ts *plexapi.TranscodeSession) plexapi.Item {
	return plexapi.Item{
		SessionKey: id, RatingKey: "1", Type: "movie", Title: "A",
		Player:           &plexapi.Player{Product: product, State: plexapi.PlayerPlaying},
		User:             &plexapi.SessionUser{Title: "u"},
		Media:            []plexapi.Media{{Part: []plexapi.Part{{Decision: decision}}}},
		TranscodeSession: ts,
	}
}

func TestCollect_video_transcode_series_per_transcoding_session(t *testing.T) {
	hwRequested := new(plexapi.FlexBool)
	if err := json.Unmarshal([]byte("true"), hwRequested); err != nil {
		t.Fatal(err)
	}
	fp := newFakePlex(t)
	fp.SetSessions(
		played("hw", "Plex Web", "transcode", &plexapi.TranscodeSession{
			VideoDecision: "transcode", SourceVideoCodec: "hevc", VideoCodec: "h264",
			TranscodeHwRequested: hwRequested, TranscodeHwDecoding: "vaapi", TranscodeHwEncoding: "vaapi",
		}),
		played("sw", "Plex for Roku", "transcode", &plexapi.TranscodeSession{
			VideoDecision: "transcode", SourceVideoCodec: "hevc", VideoCodec: "h264",
			TranscodeHwRequested: new(plexapi.FlexBool),
		}),
		played("dp", "Infuse", "directplay", nil),
	)
	fp.SetItems("1", plexapi.Item{RatingKey: "1", Type: "movie", Title: "A", LibrarySectionID: 1})
	srv := New(fp.client(t))
	srv.Name, srv.ID = "srv", "mid"
	srv.Libraries = []library.Library{{ID: "1", Name: "Movies", Type: library.TypeMovie}}
	srv.refreshSessions(t.Context())

	want := map[string]string{"hw": "hardware/hardware hevc>h264", "sw": "software/software hevc>h264"}
	active := series(t, srv, metrics.DescSessionVideoTranscode)
	got := map[string]string{}
	for _, s := range active {
		got[s.labels["session"]] = s.labels["decode"] + "/" + s.labels["encode"] + " " + s.labels["source_codec"] + ">" + s.labels["target_codec"]
		if s.value != 1 {
			t.Errorf("video transcode series of %s = %v, want 1 while it transcodes", s.labels["session"], s.value)
		}
	}
	if len(active) != len(want) || !maps.Equal(got, want) {
		t.Errorf("video transcode series = %v (%d samples), want %v, one each", got, len(active), want)
	}

	// The hardware session drops to direct play and the software one ends.
	fp.SetSessions(plexapi.Item{
		SessionKey: "hw", RatingKey: "1", Type: "movie",
		Player: &plexapi.Player{State: plexapi.PlayerPlaying},
		Media:  []plexapi.Media{{Part: []plexapi.Part{{Decision: "directplay"}}}},
	})
	srv.refreshSessions(t.Context())
	left := series(t, srv, metrics.DescSessionVideoTranscode)
	if len(left) != 1 {
		t.Fatalf("video transcode series after the second poll = %v, want only the ended session sw", left)
	}
	s := left[0]
	if got := s.labels["session"] + " " + s.labels["decode"] + "/" + s.labels["encode"] + " " + s.labels["source_codec"] + ">" + s.labels["target_codec"]; got != "sw software/software hevc>h264" || s.value != 0 {
		t.Errorf("video transcode series = %q (value %v), want %q at value 0", got, s.value, "sw software/software hevc>h264")
	}
}
