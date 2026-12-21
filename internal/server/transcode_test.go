package server

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/cplieger/plex-exporter/internal/library"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plexapi/v4"
)

// played is session id playing item 1 on product, with Part decision.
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
	// A hardware transcode, a software transcode of the same source, and a
	// direct play.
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

	got := map[string]string{}
	for _, s := range series(t, srv, metrics.DescSessionVideoTranscode) {
		got[s.labels["session"]] = s.labels["decode"] + "/" + s.labels["encode"] + " " + s.labels["source_codec"] + ">" + s.labels["target_codec"]
	}
	want := map[string]string{"hw": "hardware/hardware hevc>h264", "sw": "software/software hevc>h264"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("video transcode series = %v, want %v", got, want)
	}

	// The hardware session drops to direct play and the software one ends.
	fp.SetSessions(plexapi.Item{
		SessionKey: "hw", RatingKey: "1", Type: "movie",
		Player: &plexapi.Player{State: plexapi.PlayerPlaying},
		Media:  []plexapi.Media{{Part: []plexapi.Part{{Decision: "directplay"}}}},
	})
	srv.refreshSessions(t.Context())
	for _, s := range series(t, srv, metrics.DescSessionVideoTranscode) {
		if s.labels["session"] == "hw" {
			t.Errorf("session hw still has a video transcode series after it stopped transcoding: %v", s.labels)
		}
		// An ended session keeps its row for a minute; it must not keep
		// adding transcode time while it waits to be pruned.
		if s.labels["session"] == "sw" && s.value != 0 {
			t.Errorf("ended session sw: video transcode value = %v, want 0", s.value)
		}
	}
}
