package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/plex-exporter/internal/history"
	"github.com/cplieger/plex-exporter/internal/library"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plex-exporter/internal/pacer"
	"github.com/cplieger/plex-exporter/internal/plex"
	"github.com/cplieger/plex-exporter/internal/sessions"
	"github.com/cplieger/plexapi/v4"
	"golang.org/x/sync/errgroup"
)

// Server is the Plex orchestrator. Fields are exported so the collector and
// tests can read and mutate them under mu without accessor methods.
type Server struct {
	LastItemsRefresh     time.Time
	LastProvidersRefresh time.Time
	ErrorCounts          map[metrics.ErrorType]float64
	deadlineMisses       map[string]float64
	Client               *plex.Client
	Sessions             *sessions.Tracker
	// History and Pace may be nil, which turns off watch figures and pacing.
	History          *history.Store
	Pace             *pacer.Pacer
	walkSignal       chan struct{}
	pulses           pulses
	PlatformVersion  string
	ID               string
	Name             string
	Version          string
	Platform         string
	walks            walkState
	outage           outage
	refusal          refusal // of the refresh loop
	sessionsRefusal  refusal // of the session poll loop
	sectionsOutage   outage
	activitiesOutage outage
	// yearsOutages is each library's failed read of its shows' years. Only the
	// walk loop touches it.
	yearsOutages      map[string]*outage
	Libraries         []library.Library
	background        backgroundState
	HostMem           float64
	HostCPU           float64
	TransmitBytes     float64
	LastBandwidthAt   int
	ActiveTranscodes  int
	mu                sync.Mutex
	HTTPReachable     bool
	SessionsReachable bool
	PlexPass          bool
	ResourcesRead     bool
	BandwidthRead     bool
}

// New returns an initialised Server for the given Plex HTTP client.
// LastBandwidthAt is seeded to "now" so the first bandwidth refresh only
// picks up samples produced after startup, matching legacy behaviour.
func New(client *plex.Client) *Server {
	pace := pacer.New(pacer.DefaultInterval)
	return &Server{
		Client:          client,
		LastBandwidthAt: int(time.Now().Unix()),
		Sessions:        sessions.NewTracker(),
		ErrorCounts:     make(map[metrics.ErrorType]float64, len(metrics.ErrorTypes)),
		Pace:            pace,
		History:         history.New(client, pace),
		walkSignal:      make(chan struct{}, 1),
	}
}

// RunHistoryLoop reads watch history until ctx ends, signalling the walk
// loop after each full rebuild. It returns at once when History is nil.
func (s *Server) RunHistoryLoop(ctx context.Context) {
	if s.History == nil {
		return
	}
	s.History.Run(ctx, s.pulses.history, s.signalWalk, func() { s.recordError(metrics.ErrorHistoryFetch) })
}

func (s *Server) recordError(typ metrics.ErrorType) {
	s.mu.Lock()
	s.recordErrorLocked(typ)
	s.mu.Unlock()
}

// RunPruneLoop forgets ended sessions until ctx ends.
func (s *Server) RunPruneLoop(ctx context.Context) { s.Sessions.RunPruneLoop(ctx, s.pulses.prune.Beat) }

// recordErrorLocked is recordError for a caller already holding s.mu.
func (s *Server) recordErrorLocked(typ metrics.ErrorType) {
	if s.ErrorCounts == nil {
		s.ErrorCounts = make(map[metrics.ErrorType]float64, len(metrics.ErrorTypes))
	}
	s.ErrorCounts[typ]++
}

// providersRefreshInterval is the /media/providers fetch cadence. That
// metadata only changes on upgrade/library-edit timescales, so refetching
// it on every 5s tick like identity/resources/bandwidth bought nothing.
const providersRefreshInterval = time.Minute

// refreshInterval is how often RunRefreshLoop reads the server.
const refreshInterval = 5 * time.Second

const refreshBudget = 45 * time.Second

// Refresh polls Plex for server identity, library list, host resources and
// bandwidth, from startup and from RunRefreshLoop on a ticker. The zero
// LastProvidersRefresh on the first call always fetches providers, so
// startup's error classification still keys on that endpoint. Only the
// providers and identity reads fail the call; every other read degrades in
// place. refreshBudget bounds those two, the statistics reads and the item
// counts; refreshBackground owns the background reads' context and deadline.
func (s *Server) Refresh(outerCtx context.Context) error {
	ctx, cancel := context.WithTimeout(outerCtx, refreshBudget)
	defer cancel()

	s.mu.Lock()
	needProviders := time.Since(s.LastProvidersRefresh) > providersRefreshInterval
	s.mu.Unlock()
	if needProviders {
		providers, err := s.Client.Providers(ctx)
		if err != nil {
			return fmt.Errorf("fetching providers: %w", err)
		}

		s.mu.Lock()
		s.ID = providers.MachineIdentifier
		s.Name = providers.FriendlyName
		s.Version = providers.Version

		// Presence in the map is the validity signal: only a count that was
		// actually read carries over, so an unread section stays unknown
		// rather than becoming a published zero.
		prevItems := make(map[string]int64, len(s.Libraries))
		for _, lib := range s.Libraries {
			if lib.ItemsKnown {
				prevItems[lib.ID] = lib.ItemsCount
			}
		}

		libs, refused := library.Build(providers, prevItems)
		s.Libraries = libs
		s.LastProvidersRefresh = time.Now()
		for range refused {
			s.recordErrorLocked(metrics.ErrorLibraryItems)
		}
		s.mu.Unlock()
		if refused > 0 {
			slog.Warn("media providers: library id plexapi refuses, section dropped", "count", refused)
		}
	}

	s.mu.Lock()
	needItemsRefresh := time.Since(s.LastItemsRefresh) > 15*time.Minute
	s.mu.Unlock()

	info, err := s.Client.Identity(ctx)
	if err != nil {
		return fmt.Errorf("fetching server info: %w", err)
	}
	s.mu.Lock()
	s.Platform = info.Platform
	s.PlatformVersion = info.PlatformVersion
	s.PlexPass = info.MyPlexSubscription
	s.ActiveTranscodes = info.TranscoderActiveVideoSessions
	s.mu.Unlock()

	if needItemsRefresh {
		s.refreshLibraryItems(ctx)
		s.mu.Lock()
		s.LastItemsRefresh = time.Now()
		s.mu.Unlock()
	}

	// Resources + bandwidth are Plex Pass features and may 404.
	s.refreshResources(ctx)
	s.refreshBandwidth(ctx)
	// The caller's context, not the budget: each background read classifies
	// its own failure against it, so a budget that ends first would turn a
	// hanging Plex into a read recorded nowhere. backgroundBudget owns the
	// bound the pass keeps.
	s.refreshBackground(outerCtx)
	return nil
}

// outage is a standing failure of one read, so the log names each of its causes
// once and says when it ends, not on every tick. Only the loop that runs the read
// touches it once the loop has started.
type outage struct {
	since  time.Time
	causes map[string]bool
}

func (o *outage) failed(read string, now time.Time, err error) {
	if o.since.IsZero() {
		*o = outage{since: now, causes: make(map[string]bool)}
	}
	if !o.causes[err.Error()] {
		o.causes[err.Error()] = true
		log := slog.Warn
		if plexapi.KindOf(err) == plexapi.KindUnauthorized {
			log = slog.Error
		}
		log(read+" failed", "error", err)
	}
}

func (o *outage) recovered(read string, now time.Time) {
	if o.since.IsZero() {
		return
	}
	slog.Info(read+" recovered", "failed_for", now.Sub(o.since))
	*o = outage{}
}

// StartDegraded records a failed first Refresh, which the caller has
// logged, so RunRefreshLoop logs only its recovery or a different error.
// Call it before RunRefreshLoop starts.
func (s *Server) StartDegraded(err error) {
	s.refusal.note(time.Now(), err)
	s.recordError(metrics.ErrorRefresh)
	s.SetHTTPReachable(false)
	s.outage = outage{since: time.Now(), causes: map[string]bool{err.Error(): true}}
}

// RunRefreshLoop invokes Refresh on a 5-second ticker until ctx is
// cancelled; time.Ticker drops the ticks that fall while a Refresh runs.
func (s *Server) RunRefreshLoop(ctx context.Context) {
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()
	for {
		s.pulses.refresh.Beat()
		select {
		case <-ticker.C:
			s.refreshTick(ctx)
		case <-ctx.Done():
			return
		}
	}
}

// refreshTick runs one Refresh and records its outcome. Every failure
// counts in plex_exporter_errors_total, a tick that holds a refused token back
// included; the log follows outage.
func (s *Server) refreshTick(ctx context.Context) {
	err := s.refusal.answer(time.Now())
	if err == nil {
		err = s.Refresh(ctx)
		if ctx.Err() != nil {
			return // the exporter stops
		}
		s.refusal.note(time.Now(), err)
	}
	if err != nil {
		s.SetHTTPReachable(false)
		s.recordError(metrics.ErrorRefresh)
		s.outage.failed("refresh", time.Now(), err)
		return
	}
	s.SetHTTPReachable(true)
	s.outage.recovered("refresh", time.Now())
}

// SetHTTPReachable sets the HTTPReachable flag under lock.
func (s *Server) SetHTTPReachable(v bool) {
	s.mu.Lock()
	s.HTTPReachable = v
	s.mu.Unlock()
}

// SetSessionsReachable sets the SessionsReachable flag under lock.
func (s *Server) SetSessionsReachable(v bool) {
	s.mu.Lock()
	s.SessionsReachable = v
	s.mu.Unlock()
}

func (s *Server) snapshotLibraries() []library.Library {
	s.mu.Lock()
	libs := make([]library.Library, len(s.Libraries))
	copy(libs, s.Libraries)
	s.mu.Unlock()
	return libs
}

// snapshot is the metric-visible state of Server at one instant. PlexPass
// is a string so it is emitted directly as a Prometheus label value.
type snapshot struct {
	walks               map[string]libWalk
	activities          map[activityKey]float64
	ErrorCounts         map[metrics.ErrorType]float64
	deadlineMisses      map[string]float64
	PlatformVersion     string
	Name                string
	ID                  string
	Version             string
	Platform            string
	PlexPass            string
	Libraries           []library.Library
	sections            []section
	update              updateState
	history             history.View
	passDuration        time.Duration
	scanInterval        time.Duration
	HostCPU             float64
	HostMem             float64
	TransmitBytes       float64
	ActiveTranscodes    int
	HTTPReachable       float64
	SessionsReachable   float64
	Retries             float64
	sessionsDropped     float64
	sessionsTracked     int
	ResourcesRead       bool
	BandwidthRead       bool
	passDone            bool
	historyEnabled      bool
	scanScheduleRead    bool
	scanScheduleUnknown bool
}

// snapshot returns a consistent point-in-time copy of the server's
// metric-visible state, so a scrape never holds s.mu while it emits.
func (s *Server) snapshot() snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap := snapshot{
		Name:             truncLabel(s.Name),
		ID:               truncLabel(s.ID),
		Version:          truncLabel(s.Version),
		Platform:         truncLabel(s.Platform),
		PlatformVersion:  truncLabel(s.PlatformVersion),
		PlexPass:         "false",
		HostCPU:          s.HostCPU,
		HostMem:          s.HostMem,
		TransmitBytes:    s.TransmitBytes,
		ActiveTranscodes: s.ActiveTranscodes,
		ResourcesRead:    s.ResourcesRead,
		BandwidthRead:    s.BandwidthRead,
		Libraries:        make([]library.Library, len(s.Libraries)),
		ErrorCounts:      make(map[metrics.ErrorType]float64, len(s.ErrorCounts)),
	}
	copy(snap.Libraries, s.Libraries)
	maps.Copy(snap.ErrorCounts, s.ErrorCounts)
	snap.deadlineMisses = maps.Clone(s.deadlineMisses)
	if s.Sessions != nil {
		tracked, dropped := s.Sessions.Counts()
		snap.sessionsTracked, snap.sessionsDropped = tracked, float64(dropped)
	}
	snap.walks = make(map[string]libWalk, len(s.walks.libs))
	for id, w := range s.walks.libs {
		snap.walks[id] = *w
	}
	snap.passDuration, snap.passDone = s.walks.passDuration, s.walks.passDone
	snap.sections = s.background.sections
	if time.Since(s.background.activitiesAt) <= activitiesStaleAfter {
		snap.activities = s.background.activities
	}
	snap.update = s.background.update
	if time.Since(s.background.prefsAt) <= prefsStaleAfter {
		snap.scanInterval = s.background.scanInterval
		snap.scanScheduleUnknown = s.background.scheduleUnknown
		snap.scanScheduleRead = true
	}
	if s.History != nil {
		snap.historyEnabled = true
		snap.history = s.History.View()
	}
	if s.PlexPass {
		snap.PlexPass = "true"
	}
	if s.HTTPReachable {
		snap.HTTPReachable = 1.0
	}
	if s.SessionsReachable {
		snap.SessionsReachable = 1.0
	}
	if s.Client != nil {
		snap.Retries = float64(s.Client.Retries())
	}
	return snap
}

func (s *Server) refreshLibraryItems(ctx context.Context) {
	s.mu.Lock()
	libs := make([]library.Library, len(s.Libraries))
	copy(libs, s.Libraries)
	s.mu.Unlock()

	// Each goroutine writes to its own slice index, so no mutex is needed
	// for the results.
	workers := min(4, len(libs))
	if workers == 0 {
		return
	}
	ch := make(chan int, len(libs))
	for i := range libs {
		ch <- i
	}
	close(ch)

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for i := range ch {
				s.fillItemCount(ctx, &libs[i])
			}
		})
	}
	wg.Wait()

	s.writeBackItemCounts(libs)
}

// fillItemCount sets lb.ItemsCount from the library type's item-count
// queries. A positive result wins immediately; a zero falls through to the
// next type in the chain (library.ItemCountTypes' artist-library fallback).
// An all-zero outcome is authoritative once any query answered — a library
// emptied to zero must publish 0. If no query answered, the previous count
// is left untouched so a fetch outage never reads as a collapse.
func (s *Server) fillItemCount(ctx context.Context, lb *library.Library) {
	var (
		count    int64
		answered bool
	)
	for _, typ := range library.ItemCountTypes(lb.Type) {
		c, ok := s.tryItemCount(ctx, lb.ID, typ)
		if !ok {
			// A spent context fails each remaining type with no request
			// leaving the process, counting one skipped read several times.
			if ctx.Err() != nil {
				break
			}
			continue
		}
		answered = true
		count = c
		if c > 0 {
			break
		}
	}
	if !answered {
		slog.Debug("library item count unavailable",
			"library", lb.Name, "id", lb.ID, "type", lb.Type)
		return
	}
	lb.ItemsCount = count
	lb.ItemsKnown = true
}

// writeBackItemCounts matches by index and ID so a library-list rebuild
// racing the fetch can't write a count onto the wrong section.
func (s *Server) writeBackItemCounts(libs []library.Library) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, lb := range libs {
		if i < len(s.Libraries) && s.Libraries[i].ID == lb.ID {
			s.Libraries[i].ItemsCount = lb.ItemsCount
			s.Libraries[i].ItemsKnown = lb.ItemsKnown
		}
	}
}

func (s *Server) tryItemCount(ctx context.Context, libID string, metadataType int) (count int64, answered bool) {
	count, err := s.Client.CountSectionItems(ctx, plexapi.RatingKey(libID), metadataType)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("library item count fetch failed",
				"library_id", libID, "type_param", metadataType, "error", err)
			s.recordError(metrics.ErrorLibraryItems)
		} else {
			s.recordDeadlineMiss(ctx, "library_items")
		}
		return 0, false
	}
	return count, true
}

// recordDeadlineMiss counts a read that failed because the refresh deadline
// ran out, and not because Plex answered or shut down.
func (s *Server) recordDeadlineMiss(ctx context.Context, fetch string) {
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.deadlineMisses == nil {
		s.deadlineMisses = make(map[string]float64, len(metrics.RefreshFetches))
	}
	s.deadlineMisses[fetch]++
}

// statisticsUnread reports a Plex Pass statistics read that answered
// nothing. Two 404s stay quiet: Plex's own on a route it does not serve,
// which is how a server without Plex Pass says so, and the markerless one of
// a proxy or a wrong base URL, which refreshUpdater and refreshPrefs raise on
// their 15-minute cadence rather than this read's 5 seconds. Every other
// cause names the read, so the 401 of a wrong token reaches an operator.
func (s *Server) statisticsUnread(ctx context.Context, typ metrics.ErrorType, err error) {
	fetch := string(typ)
	var se *plexapi.StatusError
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		s.recordDeadlineMiss(ctx, fetch)
		slog.Warn("plex pass statistics skipped, deadline passed", "fetch", fetch, "error", err)
	case ctx.Err() != nil:
		slog.Debug("plex pass statistics skipped, context ended", "fetch", fetch, "error", err)
	case errors.Is(err, plexapi.ErrRouteNotServed),
		errors.As(err, &se) && se.Code == http.StatusNotFound:
		slog.Debug("plex pass statistics unavailable", "fetch", fetch, "error", err)
	default:
		slog.Warn("plex pass statistics read failed", "fetch", fetch, "error", err)
		s.recordError(typ)
	}
}

func (s *Server) refreshResources(ctx context.Context) {
	stats, err := s.Client.StatisticsResources(ctx, 6)
	if err != nil {
		s.statisticsUnread(ctx, metrics.ErrorResources, err)
		s.mu.Lock()
		s.ResourcesRead = false
		s.mu.Unlock()
		return
	}
	// A Plex holding no sample in the window and something trimming the rows
	// in transit send the same empty answer, so no error type may be recorded
	// on it: withdrawing the gauges is all it supports.
	if len(stats) == 0 {
		slog.Debug("plex pass statistics carried no rows", "fetch", "resources")
		s.mu.Lock()
		s.ResourcesRead = false
		s.mu.Unlock()
		return
	}
	latest := stats[len(stats)-1]
	s.mu.Lock()
	s.HostCPU = latest.HostCPUUtilization / 100
	s.HostMem = latest.HostMemoryUtilization / 100
	s.ResourcesRead = true
	s.mu.Unlock()
}

func (s *Server) refreshBandwidth(ctx context.Context) {
	samples, err := s.Client.StatisticsBandwidth(ctx, 6)
	if err != nil {
		s.statisticsUnread(ctx, metrics.ErrorBandwidth, err)
		s.mu.Lock()
		s.BandwidthRead = false
		s.mu.Unlock()
		return
	}
	// refreshResources owns why a zero-row answer records no error type.
	if len(samples) == 0 {
		slog.Debug("plex pass statistics carried no rows", "fetch", "bandwidth")
		s.mu.Lock()
		s.BandwidthRead = false
		s.mu.Unlock()
		return
	}
	updates := samples
	slices.SortFunc(updates, func(a, b plexapi.StatisticsBandwidth) int { return a.At - b.At })

	// Only samples newer than LastBandwidthAt are added (watermark
	// accumulation). This assumes the 5s refresh cadence never exceeds the
	// sample window the undocumented /statistics/bandwidth endpoint returns;
	// a missed window would undercount plex_transmit_bytes_total, which the
	// README already labels indicative-only.
	s.mu.Lock()
	defer s.mu.Unlock()
	s.BandwidthRead = true
	highest := s.LastBandwidthAt
	for _, u := range updates {
		if u.At > s.LastBandwidthAt {
			s.TransmitBytes += float64(u.Bytes)
			if u.At > highest {
				highest = u.At
			}
		}
	}
	s.LastBandwidthAt = highest
}

// sessionPollInterval is the interval between /status/sessions polls.
// Short enough (~5s) that the 60s tracker retention catches transient
// sessions between scrapes.
const sessionPollInterval = 5 * time.Second

// sessionFetchDeadline bounds the sessions read and, separately, the
// metadata reads one poll fans out; a var so a test can shorten it.
var sessionFetchDeadline = 30 * time.Second

// SessionPollBudget is the longest one session poll may take: the session
// list read and the metadata fan-out after it each get their own
// sessionFetchDeadline.
//
//deadset:ignore DS1102 -- read by docs_contract_test.go, which prices docs/how-it-works.md against it
func SessionPollBudget() time.Duration { return 2 * sessionFetchDeadline }

// RunSessionPollLoop polls Plex's active sessions every 5 seconds, feeding
// the tracker with session state, transcode classification and library
// labels, until ctx is cancelled.
func (s *Server) RunSessionPollLoop(ctx context.Context) {
	ticker := time.NewTicker(sessionPollInterval)
	defer ticker.Stop()
	for {
		s.pulses.sessions.Beat()
		select {
		case <-ticker.C:
			s.refreshSessions(ctx)
		case <-ctx.Done():
			return
		}
	}
}

// sessionWork's keyUsable is false when the library refuses its rating
// key, which gates the metadata read only: the session is still tracked.
type sessionWork struct {
	sess      *plexapi.Item
	state     plexapi.PlayerState
	keyUsable bool
}

func (s *Server) refreshSessions(ctx context.Context) {
	if s.sessionsRefusal.answer(time.Now()) != nil {
		s.recordError(metrics.ErrorSessionsFetch)
		s.SetSessionsReachable(false)
		return
	}
	fetchCtx, cancel := context.WithTimeout(ctx, sessionFetchDeadline)
	defer cancel()

	activeSessions, err := s.Client.Sessions(fetchCtx)
	s.sessionsRefusal.note(time.Now(), err)
	if err != nil {
		if !callerEnded(ctx, err) {
			slog.Warn("session poll: failed to fetch sessions", "error", err)
			s.recordError(metrics.ErrorSessionsFetch)
		}
		s.SetSessionsReachable(false)
		return
	}
	// Set reachable BEFORE the empty-sessions early return so a healthy
	// "no one watching" poll correctly reads 1 rather than going stale.
	s.SetSessionsReachable(true)

	// Plex drops an ended stream from /status/sessions rather than reporting
	// it "stopped", so mark any tracked session absent from this poll as
	// stopped: that moves it onto the 60s stopped-prune path instead of the
	// 5-minute stale-orphan path, banking its final play time.
	present := make([]string, 0, len(activeSessions))
	for i := range activeSessions {
		if k := activeSessions[i].SessionKey; k != "" {
			present = append(present, k)
		}
	}
	s.Sessions.MarkAbsentStopped(present)

	work := s.buildSessionWork(activeSessions)
	if len(work) == 0 {
		return
	}

	mediaResults := s.fetchSessionMedia(ctx, work)

	libs := s.snapshotLibraries()
	for i := range work {
		s.applySessionUpdate(&work[i], mediaResults[i], libs)
	}
}

// buildSessionWork skips sessions with an empty key, which cannot be
// tracked, and marks (recording) a rating key the library refuses so the
// later /library/metadata/<key> fetch is never built from unvalidated input.
// Such a session is still played by someone, so it stays in the play
// metrics and only its library labels are lost.
func (s *Server) buildSessionWork(activeSessions []plexapi.Item) []sessionWork {
	work := make([]sessionWork, 0, len(activeSessions))
	for i := range activeSessions {
		m := &activeSessions[i]
		if m.SessionKey == "" {
			continue
		}
		keyUsable := true
		if err := plexapi.RatingKey(m.RatingKey).Validate(); err != nil {
			key, _ := textsafe.SanitizeSingleLineCapped(m.RatingKey, maxLabelLen, "...")
			slog.Warn("session poll: invalid rating key", "key", key)
			s.recordError(metrics.ErrorInvalidRatingKey)
			keyUsable = false
		}
		var state plexapi.PlayerState
		if m.Player != nil && m.Player.State.Known() {
			state = m.Player.State
		}
		work = append(work, sessionWork{sess: m, state: state, keyUsable: keyUsable})
	}
	return work
}

// fetchSessionMedia fetches each work item's library metadata concurrently
// (at most 4 in flight), keyed by work index, under its own
// sessionFetchDeadline. Every error leaves that index unset and records
// metadata_fetch, except ctx ending, which callerEnded owns, and the reads
// that deadline cut short, which record once for the pass and nothing when
// it cut none. The caller still applies session state without library
// labels. A session already carrying metadata for its current rating key is
// skipped: MediaMeta is immutable per key.
func (s *Server) fetchSessionMedia(ctx context.Context, work []sessionWork) []*plexapi.Item {
	outer := ctx
	ctx, cancel := context.WithTimeout(ctx, sessionFetchDeadline)
	defer cancel()
	results := make([]*plexapi.Item, len(work))
	var deadlineHit atomic.Bool
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(min(4, len(work)))
	for i, w := range work {
		if !w.keyUsable || s.Sessions.MediaResolved(w.sess.SessionKey, w.sess.RatingKey) {
			continue
		}
		g.Go(func() error {
			item, err := s.Client.Metadata(gctx, plexapi.RatingKey(w.sess.RatingKey))
			switch {
			case err == nil:
				results[i] = item
			case callerEnded(outer, err):
				// The caller leaving is not Plex failing, and callerEnded owns it.
			case ctx.Err() != nil:
				// One spent deadline is one fault however many reads were behind
				// it, so the arm after Wait records for all of them at once.
				deadlineHit.Store(true)
			default:
				slog.Warn("session poll: metadata fetch failed", "key", w.sess.RatingKey, "error", err)
				s.recordError(metrics.ErrorMetadataFetch)
			}
			return nil
		})
	}
	_ = g.Wait()
	if deadlineHit.Load() && outer.Err() == nil {
		slog.Warn("session poll: metadata fetch deadline spent", "deadline", sessionFetchDeadline)
		s.recordError(metrics.ErrorMetadataFetch)
	}
	return results
}

// applySessionUpdate feeds one session's state into the tracker, attaches
// library labels when metadata was fetched, and classifies any transcode.
func (s *Server) applySessionUpdate(w *sessionWork, media *plexapi.Item, libs []library.Library) {
	if media == nil {
		s.Sessions.Update(w.sess.SessionKey, w.state, w.sess, nil)
	} else {
		s.Sessions.Update(w.sess.SessionKey, w.state, w.sess, media)
		s.Sessions.UpdateLibraryLabels(w.sess.SessionKey, func(ss *sessions.Session) {
			fillSessionLibrary(ss, media, libs)
		})
	}
	s.classifyTranscode(w.sess)
}

// classifyTranscode derives transcode kind, subtitle action and the video
// pipeline from the session's embedded TranscodeSession and writes them to
// the tracked session. Without a TranscodeSession only the video pipeline
// is cleared, so a session that stopped transcoding leaves that series.
func (s *Server) classifyTranscode(sess *plexapi.Item) {
	ts := sess.TranscodeSession
	if ts == nil {
		s.Sessions.UpdateLibraryLabels(sess.SessionKey, func(ss *sessions.Session) {
			ss.VideoTranscoding = false
		})
		return
	}
	kind := sessions.TranscodeKind(ts)
	subtitle := sessions.SubtitleAction(ts)
	decode, encode, video := sessions.VideoPipeline(ts)
	s.Sessions.UpdateLibraryLabels(sess.SessionKey, func(ss *sessions.Session) {
		ss.TranscodeType = kind
		ss.SubtitleAction = subtitle
		ss.VideoTranscoding = video
		ss.VideoDecode, ss.VideoEncode = decode, encode
		ss.SourceVideoCodec = metrics.NormalizeCodec(ts.SourceVideoCodec)
		ss.TargetVideoCodec = metrics.NormalizeCodec(ts.VideoCodec)
	})
}

// fillSessionLibrary populates library labels on ss when missing, matching
// media's LibrarySectionID against libs. No-op if ss already has a name.
func fillSessionLibrary(ss *sessions.Session, media *plexapi.Item, libs []library.Library) {
	if ss.LibName != "" {
		return
	}
	for _, lib := range libs {
		if lib.ID != strconv.Itoa(int(media.LibrarySectionID)) {
			continue
		}
		ss.LibName = lib.Name
		ss.LibID = lib.ID
		ss.LibType = lib.Type
		return
	}
}
