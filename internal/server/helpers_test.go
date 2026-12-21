package server

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cplieger/go/masked"
	"github.com/cplieger/plex-exporter/internal/history"
	"github.com/cplieger/plex-exporter/internal/library"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plex-exporter/internal/plex"
	"github.com/cplieger/plexapi/v4"
	"github.com/cplieger/plexapi/v4/plextest"
)

// testToken is the credential of every test client. The leading "$" mimics
// an unexpanded env-var placeholder the repo secret-scan regex excludes.
const testToken = "$fixture-test-token"

func newTestClient(t testing.TB, ts *httptest.Server) *plex.Client {
	t.Helper()
	return newTestClientAt(t, ts.URL, ts.Client())
}

func newTestClientAt(t testing.TB, serverURL string, hc *http.Client) *plex.Client {
	t.Helper()
	return clientOf(t, serverURL, testToken, hc)
}

func clientOf(t testing.TB, serverURL, token string, hc *http.Client) *plex.Client {
	t.Helper()
	api, err := plexapi.New(serverURL, masked.NewSecret(token), plexapi.WithHTTPClient(hc))
	if err != nil {
		t.Fatal(err)
	}
	return &plex.Client{Client: api}
}

// notServed is Plex's answer on a route the server does not serve.
var notServed = plextest.Answer{Status: http.StatusNotFound, Body: "<html><head><title>Not Found</title></head><body><h1>404 Not Found</h1></body></html>"}

// fakePlex is plextest's fake Plex with an optional step in front of it, for
// a test that runs its own code between requests.
type fakePlex struct {
	*plextest.Server
	step func(r *http.Request, next http.RoundTripper) (*http.Response, error)
	mu   sync.Mutex
}

// newFakePlex returns a fake whose optional background routes answer as a
// server that serves none of them, until the test answers them itself.
func newFakePlex(t testing.TB) *fakePlex {
	fp := &fakePlex{Server: plextest.New(t)}
	for _, key := range []string{"GET /activities", "GET /updater/status", "GET /:/prefs"} {
		fp.Answer(key, notServed)
	}
	return fp
}

// setStep puts fn in front of the fake; fn passes a request on with next.
func (fp *fakePlex) setStep(fn func(r *http.Request, next http.RoundTripper) (*http.Response, error)) {
	fp.mu.Lock()
	fp.step = fn
	fp.mu.Unlock()
}

func (fp *fakePlex) RoundTrip(r *http.Request) (*http.Response, error) {
	fp.mu.Lock()
	step := fp.step
	fp.mu.Unlock()
	if step == nil {
		return fp.Transport().RoundTrip(r)
	}
	return step(r, fp.Transport())
}

// client returns a client of the fake, in process.
func (fp *fakePlex) client(t testing.TB) *plex.Client {
	t.Helper()
	return clientOf(t, "http://plex.test", plextest.Token, &http.Client{Transport: fp})
}

// metadataReads counts the item-by-key reads among the fake's requests
// from index since on.
func (fp *fakePlex) metadataReads(since int) int {
	n := 0
	for _, line := range fp.Requests()[since:] {
		if strings.HasPrefix(line, "GET /library/metadata/") {
			n++
		}
	}
	return n
}

// marked answers r with status as Plex does, marker header included.
func marked(r *http.Request, status int) *http.Response {
	return &http.Response{
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		StatusCode: status,
		Proto:      "HTTP/1.1",
		ProtoMajor: 1,
		ProtoMinor: 1,
		Header:     http.Header{"X-Plex-Protocol": {"1.0"}},
		Body:       http.NoBody,
		Request:    r,
	}
}

// sectionsOf lists libs as the fake's sections.
func sectionsOf(libs []library.Library) []plexapi.Section {
	out := make([]plexapi.Section, len(libs))
	for i, l := range libs {
		out[i] = plexapi.Section{Key: l.ID, Title: l.Name, Type: l.Type}
	}
	return out
}

type noPace struct{}

func (noPace) Wait(ctx context.Context) error { return ctx.Err() }

// newWalkServer returns a Server over fp with pacing off and the given
// libraries known, which fp lists as its sections.
func newWalkServer(t *testing.T, fp *fakePlex, libs ...library.Library) *Server {
	t.Helper()
	fp.SetSections(sectionsOf(libs)...)
	client := fp.client(t)
	srv := New(client)
	srv.Pace = nil
	srv.History = history.New(client, noPace{})
	srv.Name, srv.ID = "srv", "mid"
	srv.Libraries = libs
	return srv
}

// bootstrap runs a full history read and stops the test unless it ends
// with want, so a broken setup is not reported as a later failure.
func bootstrap(t *testing.T, srv *Server, want history.Status) {
	t.Helper()
	if st := srv.History.Bootstrap(t.Context()); st != want {
		t.Fatalf("Setup: Bootstrap() = %q, want %q", st, want)
	}
}

// series collects srv once and returns the samples of d.
func series(t *testing.T, srv *Server, d *metrics.Desc) []sample {
	t.Helper()
	return byFamily(gatherSamples(t, srv.collect))[d.Name]
}

func valueOf(t *testing.T, srv *Server, d *metrics.Desc, match map[string]string) (float64, bool) {
	t.Helper()
	for _, s := range series(t, srv, d) {
		ok := true
		for k, v := range match {
			ok = ok && s.labels[k] == v
		}
		if ok {
			return s.value, true
		}
	}
	return 0, false
}

// movieRow is a 1080p movie of one sized part.
func movieRow(key, size int) plexapi.Item {
	return plexapi.Item{
		RatingKey: fmt.Sprint(key), Type: "movie", Title: fmt.Sprintf("Movie %d", key), Year: 2001, AddedAt: 1700000000,
		Media: []plexapi.Media{{VideoResolution: "1080", VideoCodec: "h264", Part: []plexapi.Part{{Size: sized(int64(size))}}}},
	}
}

func sized(n int64) *plexapi.FlexInt64 { return new(plexapi.FlexInt64(n)) }
