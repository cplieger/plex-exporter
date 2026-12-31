package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/cplieger/go/core/textsafe"
	"github.com/cplieger/plex-exporter/internal/library"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plex-exporter/internal/pulse"
	"github.com/cplieger/plexapi/v4"
)

// Cadences and the per-call deadline of the reads Refresh adds on its tick.
const (
	sectionsInterval   = time.Minute
	activitiesInterval = 30 * time.Second
	updaterInterval    = 15 * time.Minute
	prefsInterval      = 15 * time.Minute
	backgroundDeadline = 10 * time.Second
)

// backgroundBudget bounds one refreshBackground pass, a var so a test can
// shorten it. Startup refreshes before the listener binds, so it is a term
// of StartupBudget, whose other half is the image healthcheck's unhealthy
// point: nothing listens yet, so each probe is refused at connect instead
// of spending its timeout. It sits under the four deadlines summed, so a
// read it cuts mid-flight records its own type, and a pass behind one that
// spent refreshBudget can space two activitiesAt stamps past
// activitiesStaleAfter.
var backgroundBudget = 30 * time.Second

// errBackgroundBudget is the cause backgroundBudget's end carries into the
// read's error, which is what tells it from the caller's context ending.
var errBackgroundBudget = errors.New("background read budget spent")

// StartupBudget is the longest the startup Refresh and its background pass
// may take before the listener binds. The image healthcheck's unhealthy point
// is the other half of that invariant.
//
//deadset:ignore DS1102 -- read by image_contract_test.go, which prices it against the HEALTHCHECK line
func StartupBudget() time.Duration { return refreshBudget + backgroundBudget }

// BackgroundBudget is the bound one refreshBackground pass keeps, and the
// term of StartupBudget that is not refreshBudget.
//
//deadset:ignore DS1102 -- read by docs_contract_test.go, which prices docs/how-it-works.md against it
func BackgroundBudget() time.Duration { return backgroundBudget }

// BackgroundDeadline is the deadline each background read keeps on its own.
//
//deadset:ignore DS1102 -- read by docs_contract_test.go, which prices docs/how-it-works.md against it
func BackgroundDeadline() time.Duration { return backgroundDeadline }

// BackgroundReadCount is how many endpoints one refreshBackground pass can
// read, which backgroundReads decides.
//
//deadset:ignore DS1102 -- read by docs_contract_test.go, which prices docs/how-it-works.md against it
func BackgroundReadCount() int { return len(backgroundReads) }

// activitiesStaleAfter is how long the last good activities answer is
// published as current; it outlasts one failed read.
const activitiesStaleAfter = 3 * activitiesInterval

// prefsStaleAfter is how long the last good scan schedule is published; it
// outlasts two failed reads, so one does not reset PlexExporterLibraryScanOverdue.
const prefsStaleAfter = 3 * prefsInterval

// maxScanInterval is the ceiling above which a scan interval is read as an
// answer this cannot use. A week is far above the longest interval Plex
// offers, whose settings enumeration tops out at a day, and it keeps
// PlexExporterLibraryScanOverdue's 2*interval+3600 threshold reachable.
const maxScanInterval = 7 * 24 * time.Hour

// section is one /library/sections entry; scannedAt is 0 when unknown.
type section struct {
	id, typ   string
	scannedAt int64
}

// activityKey identifies one plex_server_activity_progress_ratio series.
type activityKey struct{ typ, libType, libID string }

// updateState is the decided update status; known is false while it reads
// Unknown.
type updateState struct {
	state     string
	checkedAt int64
	available float64
	known     bool
}

type backgroundState struct {
	lastSections, lastActivities, lastUpdater, lastPrefs time.Time
	// activitiesAt and prefsAt are when each was last read successfully.
	activitiesAt, prefsAt time.Time
	sections              []section
	activities            map[activityKey]float64
	update                updateState
	scanInterval          time.Duration
	sectionsRead          bool
	scheduleUnknown       bool
}

// backgroundRead is one read refreshBackground runs: its cadence and the due
// clock it stamps. A read belongs to this table or refreshBackground never
// runs it. Field order is fieldalignment's.
type backgroundRead struct {
	read  func(*Server, context.Context)
	last  func(*backgroundState) time.Time
	every time.Duration
}

var backgroundReads = []backgroundRead{
	{(*Server).refreshSections, func(b *backgroundState) time.Time { return b.lastSections }, sectionsInterval},
	{(*Server).refreshActivities, func(b *backgroundState) time.Time { return b.lastActivities }, activitiesInterval},
	{(*Server).refreshUpdater, func(b *backgroundState) time.Time { return b.lastUpdater }, updaterInterval},
	{(*Server).refreshPrefs, func(b *backgroundState) time.Time { return b.lastPrefs }, prefsInterval},
}

// refreshBackground runs whichever of the background reads are due. Each has
// its own deadline and error type and never fails the caller's refresh.
func (s *Server) refreshBackground(outer context.Context) {
	ctx, cancel := context.WithTimeoutCause(outer, backgroundBudget, errBackgroundBudget)
	defer cancel()
	now := time.Now()
	s.mu.Lock()
	cadences := make([]float64, len(backgroundReads))
	due := make([]int, 0, len(backgroundReads))
	for i, r := range backgroundReads {
		if since := now.Sub(r.last(&s.background)); since >= r.every {
			// Ratio, not integer quotient, which floors reads inside one
			// cadence to one key; cross-multiplying overflows the saturated
			// gap an unset due clock gives now.Sub.
			cadences[i], due = float64(since)/float64(r.every), append(due, i)
		}
	}
	s.mu.Unlock()
	// Most overdue first, counted in each read's own cadences, so a budget the
	// first reads spend delays the rest instead of retiring them: in table
	// order, whichever read comes last would be cut on every pass while the
	// earlier ones are slow.
	slices.SortStableFunc(due, func(a, b int) int { return cmp.Compare(cadences[b], cadences[a]) })
	for _, i := range due {
		// A read admitted here owns its failure, its slot wait included, and
		// stamps its due clock; one the budget never reaches stamps nothing.
		if ctx.Err() != nil {
			return
		}
		backgroundReads[i].read(s, ctx)
	}
}

// callerEnded reports whether the context the caller owns ended this read
// rather than a fault, so a read that missed its own deadline and any answer
// Plex sent still count. The verdict comes from outer's cause, not the
// error's identity: backgroundBudget's end is a fault too, and reaches err as
// errBackgroundBudget or, when it lands while the retrying transport waits,
// as a bare context.DeadlineExceeded. A site returns on it before publishing
// anything and before stamping its due clock, or a read that reached no
// server withdraws series and defers its own retry a cadence.
func callerEnded(outer context.Context, err error) bool {
	if outer.Err() == nil {
		return false
	}
	if !errors.Is(err, context.Canceled) &&
		!errors.Is(err, context.DeadlineExceeded) &&
		!errors.Is(err, errBackgroundBudget) {
		return false
	}
	return !errors.Is(context.Cause(outer), errBackgroundBudget)
}

// paced bounds one background read by backgroundDeadline, under pace.
func (s *Server) paced(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithTimeout(ctx, backgroundDeadline)
	return s.pace(ctx, s.pulses.refresh), cancel
}

// pace returns ctx pacing each request attempt sent under it on s.Pace, and beating
// p for each; a nil Pace paces nothing.
func (s *Server) pace(ctx context.Context, p pulse.Pulse) context.Context {
	if s.Pace == nil {
		return ctx
	}
	return plexapi.Paced(ctx, p.Pacer(s.Pace).Wait)
}

func (s *Server) refreshSections(ctx context.Context) {
	outer := ctx
	ctx, cancel := s.paced(ctx)
	defer cancel()
	secs, err := s.Client.Sections(ctx)
	if callerEnded(outer, err) {
		slog.Debug("library sections skipped, context ended", "error", err)
		return
	}
	s.mu.Lock()
	s.background.lastSections = time.Now()
	s.mu.Unlock()
	if err != nil {
		s.sectionsOutage.failed("library sections read", time.Now(), err)
		s.recordError(metrics.ErrorSectionsFetch)
		return
	}
	s.sectionsOutage.recovered("library sections read", time.Now())
	out := make([]section, 0, min(len(secs), library.MaxLibraries))
	for _, sec := range secs {
		if len(out) == library.MaxLibraries || !library.IsType(sec.Type) {
			continue
		}
		// A dropped section loses its last-scan series and its activity
		// labels, and nothing else names the refusal.
		if plexapi.RatingKey(sec.Key).Validate() != nil {
			id, _ := textsafe.SanitizeSingleLineCapped(sec.Key, maxLabelLen, "...")
			slog.Warn("library sections: invalid section id, skipping", "library_id", id)
			s.recordError(metrics.ErrorLibraryItems)
			continue
		}
		var scanned int64
		if sec.ScannedAt != nil && *sec.ScannedAt > 0 {
			scanned = int64(*sec.ScannedAt)
		}
		out = append(out, section{id: sec.Key, typ: sec.Type, scannedAt: scanned})
	}
	s.mu.Lock()
	s.background.sections = out
	s.background.sectionsRead = true
	s.mu.Unlock()
}

func (s *Server) refreshActivities(ctx context.Context) {
	outer := ctx
	ctx, cancel := s.paced(ctx)
	defer cancel()
	acts, err := s.Client.Activities(ctx)
	if callerEnded(outer, err) {
		slog.Debug("activities skipped, context ended", "error", err)
		return
	}
	s.mu.Lock()
	s.background.lastActivities = time.Now()
	secs := s.background.sections
	s.mu.Unlock()
	if err != nil {
		s.activitiesOutage.failed("activities read", time.Now(), err)
		s.recordError(metrics.ErrorActivitiesFetch)
		return
	}
	s.activitiesOutage.recovered("activities read", time.Now())
	merged := mergeActivities(acts, secs)
	s.mu.Lock()
	s.background.activities = merged
	s.background.activitiesAt = time.Now()
	s.mu.Unlock()
}

// mergeActivities maps Plex activities onto the bounded series set: a type
// from a closed list, and the labels of the library the activity names.
// Two activities on one series keep the larger progress. An activity naming
// a section the list cannot resolve is dropped, because empty labels are
// what a task naming no library carries (docs/metrics.md).
func mergeActivities(acts []plexapi.Activity, secs []section) map[activityKey]float64 {
	types := make(map[string]string, len(secs))
	for _, sec := range secs {
		types[sec.id] = sec.typ
	}
	out := make(map[activityKey]float64)
	for _, a := range acts {
		ratio, ok := progressRatio(a.Progress)
		if !ok {
			slog.Debug("activity dropped", "reason", "progress missing or out of range")
			continue
		}
		key := activityKey{typ: activityType(a.Type)}
		if a.LibrarySectionID != "" {
			typ, known := types[a.LibrarySectionID]
			if !known {
				slog.Debug("activity dropped", "reason", "library section not in the section list")
				continue
			}
			key.libType, key.libID = typ, a.LibrarySectionID
		}
		if prev, seen := out[key]; !seen || ratio > prev {
			out[key] = ratio
		}
	}
	return out
}

// progressRatio maps Plex's percentage (-1 for no estimate) to 0-1 or -1.
func progressRatio(p *float64) (float64, bool) {
	switch {
	case p == nil || math.IsNaN(*p) || *p < -1 || *p > 100:
		return 0, false
	case *p < 0:
		return -1, true
	default:
		return *p / 100, true
	}
}

// activityType buckets Plex's dotted activity type names.
func activityType(t string) string {
	t = strings.ToLower(t)
	switch {
	case strings.HasPrefix(t, "library.update.section"), strings.HasPrefix(t, "library.scan"):
		return "scan"
	case strings.HasPrefix(t, "media.generate"), strings.HasPrefix(t, "media.analyze"):
		return "analysis"
	case strings.HasPrefix(t, "library.refresh"), strings.HasPrefix(t, "library.update.item"),
		strings.HasPrefix(t, "agent."), strings.HasPrefix(t, "metadata."):
		return "metadata"
	case strings.HasPrefix(t, "butler."), strings.HasPrefix(t, "database."), strings.HasPrefix(t, "library.optimize"),
		strings.HasPrefix(t, "library.clean"):
		return "maintenance"
	case strings.HasPrefix(t, "transcode."), strings.HasPrefix(t, "sync."), strings.HasPrefix(t, "download."):
		return "streaming"
	default:
		return metrics.FallbackOther
	}
}

func (s *Server) refreshUpdater(ctx context.Context) {
	outer := ctx
	ctx, cancel := s.paced(ctx)
	defer cancel()
	st, err := s.Client.UpdateStatus(ctx)
	if callerEnded(outer, err) {
		slog.Debug("update status skipped, context ended", "error", err)
		return
	}
	if err != nil && !errors.Is(err, plexapi.ErrRouteNotServed) {
		slog.Warn("update status unavailable", "error", err)
		s.recordError(metrics.ErrorUpdaterFetch)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.background.lastUpdater = time.Now()
	s.background.update = updateState{}
	if err == nil {
		s.background.update = decideUpdate(st, s.Version)
	}
}

// Update states that mean the running server is behind the release.
var behindStates = map[string]bool{
	"available": true, "notify": true, "downloading": true, "downloaded": true,
	"tonight": true, "installing": true, "error": true, "skipped": true,
}

// decideUpdate maps an update check to Up to date (0), Update available
// (1), or unknown. A release counts only when its version differs from the
// running one, so an installed build Plex keeps listing reads up to date.
func decideUpdate(st *plexapi.UpdateStatus, running string) updateState {
	running = strings.TrimSpace(running)
	if st == nil || st.CheckedAt == nil || *st.CheckedAt <= 0 || st.Status == nil || *st.Status != 0 || running == "" {
		return updateState{}
	}
	out := updateState{known: true, checkedAt: int64(*st.CheckedAt), state: "none"}
	for i, r := range st.Releases {
		state := strings.ToLower(strings.TrimSpace(r.State))
		v := 0.0
		if behindStates[state] && strings.TrimSpace(r.Version) != running {
			v = 1
		}
		if !behindStates[state] && state != "done" {
			state = metrics.FallbackOther
		}
		if i == 0 || v > out.available {
			out.available, out.state = v, state
		}
	}
	return out
}

// prefSetting is one /:/prefs entry. Plex types value by the setting, so it
// stays raw until the setting is known.
type prefSetting struct {
	ID    string          `json:"id"`
	Value json.RawMessage `json:"value"`
}

func (s *Server) refreshPrefs(ctx context.Context) {
	outer := ctx
	ctx, cancel := s.paced(ctx)
	defer cancel()
	var prefs plexapi.MC[struct {
		Setting []prefSetting `json:"Setting"`
	}]
	err := s.Client.GetInto(ctx, "/:/prefs", &prefs)
	if callerEnded(outer, err) {
		slog.Debug("server preferences skipped, context ended", "error", err)
		return
	}
	var interval time.Duration
	publish, unknown := false, false
	// Logged below rather than here: whether an unknown schedule is worth a
	// warning depends on the state this read replaces.
	unknownCause := ""
	var unknownArgs []any
	switch {
	case errors.Is(err, plexapi.ErrRouteNotServed):
		// An unserved route is this error's only cause, so no read failed and
		// no error label moves; what is unknown is the schedule, which is the
		// state the condition gauge publishes.
		publish, unknown = true, true
		unknownCause, unknownArgs = "server preferences route not served", []any{"error", err}
	case err != nil:
		// /:/prefs is a route call, so the only unknown answer it can carry is
		// the code-200 kind the library reports permanent: no transient gate.
		slog.Warn("server preferences unavailable", "error", err)
		s.recordError(metrics.ErrorPrefsFetch)
	default:
		switch read, sched, unusable := scheduledScanInterval(prefs.MediaContainer.Setting); sched {
		case scheduleAbsent:
			// Stamping a zero interval is how the series is withheld: collectCatalog
			// emits only above zero, so a current read with nothing in it drops the
			// series on the next scrape instead of carrying the last interval for
			// prefsStaleAfter. The condition gauge is what an operator alerts on.
			publish, unknown = true, true
			unknownCause = "server preferences name no scan schedule"
		case scheduleUnusable:
			if unusable.id == "" {
				slog.Warn("server preferences carried no settings at all")
			} else {
				value, _ := textsafe.SanitizeSingleLineCapped(unusable.value, maxLabelLen, "...")
				slog.Warn("server preferences named no usable scan schedule",
					"setting", unusable.id, "value", value, "max_interval", maxScanInterval)
			}
			s.recordError(metrics.ErrorPrefsFetch)
		case scheduleRead:
			interval, publish = read, true
		}
	}
	s.mu.Lock()
	// A schedule this exporter never held is a configuration, not a fault, and
	// no operator can act on a warning about one. Only its loss is warned
	// about, inside the window the gauge pair is published for.
	lost := unknown && !s.background.scheduleUnknown && time.Since(s.background.prefsAt) <= prefsStaleAfter
	s.background.lastPrefs = time.Now()
	if publish {
		s.background.scanInterval = interval
		s.background.scheduleUnknown = unknown
		s.background.prefsAt = time.Now()
	}
	s.mu.Unlock()
	if unknownCause != "" {
		if lost {
			slog.Warn(unknownCause, unknownArgs...)
		} else {
			slog.Debug(unknownCause, unknownArgs...)
		}
	}
}

// scanSchedule is what a preferences answer said about periodic scanning.
// scheduleAbsent is an answer that named no scan schedule, which is nothing
// known rather than a verdict about the server: a Plex omitting the row and a
// proxy serving a trimmed settings list read identically here. scheduleUnusable
// is an answer naming the setting in a form this cannot act on.
type scanSchedule int

const (
	scheduleAbsent scanSchedule = iota
	scheduleRead
	scheduleUnusable
)

// unusableSetting names the preferences row behind a scheduleUnusable
// verdict: the setting's id and the value Plex sent for it, both empty when
// the answer named no setting at all.
type unusableSetting struct{ id, value string }

// scheduledScanInterval returns how often Plex scans every library on its
// own, which of the three answers the settings carried, and for an unusable
// one the row it came from: scheduleRead with 0 while "Scan my library
// periodically" is off, scheduleAbsent when no ScheduledLibraryUpdatesEnabled
// setting was named, and scheduleUnusable when the answer named no setting at
// all, a named setting could not be read, or scanning is on without an
// interval between 1 second and maxScanInterval.
func scheduledScanInterval(settings []prefSetting) (time.Duration, scanSchedule, unusableSetting) {
	// GetInto's envelope check passes {"MediaContainer":{}}, and Plex's own
	// answer carries dozens of rows, so no row at all is an answer this
	// cannot act on rather than one that named no schedule.
	if len(settings) == 0 {
		return 0, scheduleUnusable, unusableSetting{}
	}
	var enabled plexapi.FlexBool
	var seconds plexapi.FlexInt
	named, readable, intervalOK := false, false, false
	var rawEnabled, rawInterval string
	for _, st := range settings {
		switch st.ID {
		case "ScheduledLibraryUpdatesEnabled":
			named, rawEnabled = true, string(st.Value)
			// FlexBool decodes an unaccepted value to false, so Valid is the parse.
			readable = json.Unmarshal(st.Value, &enabled) == nil && enabled.Valid()
		case "ScheduledLibraryUpdateInterval":
			rawInterval = string(st.Value)
			intervalOK = json.Unmarshal(st.Value, &seconds) == nil &&
				seconds > 0 && seconds <= plexapi.FlexInt(maxScanInterval/time.Second)
		}
	}
	switch {
	case !named:
		return 0, scheduleAbsent, unusableSetting{}
	case !readable:
		return 0, scheduleUnusable, unusableSetting{"ScheduledLibraryUpdatesEnabled", rawEnabled}
	case enabled.Bool() && !intervalOK:
		return 0, scheduleUnusable, unusableSetting{"ScheduledLibraryUpdateInterval", rawInterval}
	case !enabled.Bool():
		return 0, scheduleRead, unusableSetting{}
	}
	return time.Duration(seconds) * time.Second, scheduleRead, unusableSetting{}
}
