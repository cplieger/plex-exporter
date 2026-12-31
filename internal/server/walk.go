package server

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/cplieger/plex-exporter/internal/history"
	"github.com/cplieger/plex-exporter/internal/library"
	"github.com/cplieger/plex-exporter/internal/libstats"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plexapi/v4"
)

// Bounds of the catalog walk.
const (
	maxWalkedLibraries = 32
	walkPageSize       = 500
	walkDeadline       = 10 * time.Minute
	walkInterval       = time.Hour
	walkTypeMovie      = 1
)

var errWalkLimit = errors.New("library has more items than the walk limit")

// libWalk is one library's last successful walk. stamp is the history
// generation the watch figures were built from, 0 when no complete history
// was held for the whole walk.
type libWalk struct {
	lastSuccess time.Time
	// confirmed is when Plex had last confirmed that history as the walk began.
	confirmed time.Time
	stats     libstats.Stats
	duration  time.Duration
	stamp     uint64
	walked    bool
	failed    bool
}

type walkState struct {
	libs         map[string]*libWalk
	passDuration time.Duration
	passDone     bool
}

// walkableLibraries returns the video libraries the walk reads, in section
// id order, and how many past maxWalkedLibraries it skips.
func walkableLibraries(libs []library.Library) (walk []library.Library, skipped int) {
	for _, l := range libs {
		switch l.Type {
		case library.TypeMovie, library.TypeShow, library.TypeHomevideo:
			walk = append(walk, l)
		}
	}
	slices.SortFunc(walk, func(a, b library.Library) int {
		x, _ := strconv.ParseUint(a.ID, 10, 64)
		y, _ := strconv.ParseUint(b.ID, 10, 64)
		return cmp.Compare(x, y)
	})
	if len(walk) > maxWalkedLibraries {
		return walk[:maxWalkedLibraries], len(walk) - maxWalkedLibraries
	}
	return walk, 0
}

// RunLibraryWalkLoop walks every walkable library once the section list has
// been read, then again an hour after each pass started, or at once when
// the previous pass ran longer. A completed history rebuild triggers a
// pass over the libraries whose figures predate it.
func (s *Server) RunLibraryWalkLoop(ctx context.Context) {
	if !s.waitForSections(ctx) {
		return
	}
	for {
		start := time.Now()
		s.walkPass(ctx, false)
		if !s.waitNextPass(ctx, start.Add(walkInterval)) {
			return
		}
	}
}

// signalWalk asks the walk loop to re-walk libraries built from an older
// history generation; repeated signals before it runs coalesce.
func (s *Server) signalWalk() {
	select {
	case s.walkSignal <- struct{}{}:
	default:
	}
}

func (s *Server) waitForSections(ctx context.Context) bool {
	t := time.NewTicker(sessionPollInterval)
	defer t.Stop()
	for {
		s.pulses.walk.Beat()
		s.mu.Lock()
		read := s.background.sectionsRead
		s.mu.Unlock()
		if read {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		}
	}
}

func (s *Server) waitNextPass(ctx context.Context, at time.Time) bool {
	for {
		s.pulses.walk.Beat()
		t := time.NewTimer(time.Until(at))
		select {
		case <-s.pulses.walk.C():
			t.Stop()
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
			return true
		case <-s.walkSignal:
			t.Stop()
			s.walkPass(ctx, true)
		}
	}
}

// walkPass walks the walkable libraries in order; staleOnly limits it to
// those whose watch figures are not from the current history generation.
func (s *Server) walkPass(ctx context.Context, staleOnly bool) {
	libs, _ := walkableLibraries(s.snapshotLibraries())
	start := time.Now()
	gen := s.historyView().Gen
	for _, lib := range libs {
		if staleOnly && s.stampOf(lib.ID) == gen {
			continue
		}
		s.walkLibrary(ctx, &lib)
		if ctx.Err() != nil {
			return
		}
	}
	if staleOnly {
		return
	}
	s.mu.Lock()
	s.walks.passDuration = time.Since(start)
	s.walks.passDone = true
	keep := make(map[string]bool, len(libs))
	for _, l := range libs {
		keep[l.ID] = true
	}
	for id := range s.walks.libs {
		if !keep[id] {
			delete(s.walks.libs, id)
		}
	}
	s.mu.Unlock()
}

// walkLibrary walks one library under the shared pace, its catalog pages and
// show-year reads alike, and stores the figures when the walk completes.
func (s *Server) walkLibrary(ctx context.Context, lib *library.Library) {
	gen0, confirmed := s.stampableGen(), s.historyView().LastSuccess
	start := time.Now()
	wctx, cancel := context.WithTimeout(s.pace(ctx, s.pulses.walk), walkDeadline)
	defer cancel()
	played := func(key uint64) int64 {
		if s.History == nil {
			return 0
		}
		return s.History.LastPlay(key)
	}
	stats, err := libstats.Aggregate(s.pagedItems(wctx, lib), lib.Type == library.TypeShow, played, start)
	if err == nil {
		s.endShowYears(ctx, wctx, lib.ID, s.fillShowYears(wctx, lib.ID, &stats))
	}
	gen1 := s.stampableGen()

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.walks.libs == nil {
		s.walks.libs = make(map[string]*libWalk)
	}
	w := s.walks.libs[lib.ID]
	if w == nil {
		w = &libWalk{}
		s.walks.libs[lib.ID] = w
	}
	if err != nil {
		if ctx.Err() == nil {
			if !w.failed {
				slog.Warn("library walk failed", "library_id", lib.ID, "error", err)
			}
			s.recordErrorLocked(metrics.ErrorLibraryWalk)
			w.failed = true
		}
		return
	}
	for i := range stats.Recent {
		stats.Recent[i].LibraryID, stats.Recent[i].LibraryType = lib.ID, lib.Type
	}
	for i := range stats.Largest {
		stats.Largest[i].LibraryID, stats.Largest[i].LibraryType = lib.ID, lib.Type
	}
	stamp := uint64(0)
	if gen0 != 0 && gen0 == gen1 {
		stamp = gen0
	}
	*w = libWalk{stats: stats, lastSuccess: time.Now(), confirmed: confirmed, duration: time.Since(start), stamp: stamp, walked: true}
}

// fillShowYears sets the year of each listed show from the library's last
// walk, or else from the show's metadata. A failed read leaves it unknown, and
// the first one is returned.
func (s *Server) fillShowYears(ctx context.Context, libID string, st *libstats.Stats) error {
	years := s.knownShowYears(libID)
	var failed error
	for _, list := range [][]libstats.Item{st.Largest, st.Recent} {
		for i := range list {
			key := list[i].ShowKey
			if key == 0 {
				continue
			}
			y, ok := years[key]
			if !ok {
				var err error
				y, err = s.showYear(ctx, key)
				failed = cmp.Or(failed, err)
				years[key] = y
			}
			list[i].Year = y
		}
	}
	return failed
}

func (s *Server) knownShowYears(libID string) map[uint64]int {
	years := make(map[uint64]int)
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.walks.libs[libID]; w != nil {
		for _, list := range [][]libstats.Item{w.stats.Largest, w.stats.Recent} {
			for _, it := range list {
				if it.ShowKey != 0 && it.Year != 0 {
					years[it.ShowKey] = it.Year
				}
			}
		}
	}
	return years
}

// endShowYears logs what came of the shows' years, a failure once while it lasts.
// The end of walk, the walk's own context, is a fault, that of outer is the
// exporter's stop.
func (s *Server) endShowYears(outer, walk context.Context, libID string, err error) {
	if outer.Err() != nil {
		return
	}
	o := s.yearsOutages[libID]
	if o == nil {
		o = &outage{}
		if s.yearsOutages == nil {
			s.yearsOutages = make(map[string]*outage)
		}
		s.yearsOutages[libID] = o
	}
	read := "show years read of library " + libID
	if err == nil {
		o.recovered(read, time.Now())
		return
	}
	if walk.Err() != nil {
		s.recordError(metrics.ErrorMetadataFetch) // showYear leaves an ended walk to its caller
	}
	o.failed(read, time.Now(), err)
}

func (s *Server) showYear(ctx context.Context, key uint64) (int, error) {
	it, err := s.Client.Metadata(ctx, plexapi.RatingKey(strconv.FormatUint(key, 10)))
	if err != nil {
		if ctx.Err() == nil {
			s.recordError(metrics.ErrorMetadataFetch)
		}
		return 0, err
	}
	return it.Year, nil
}

func walkType(libType string) int {
	switch libType {
	case library.TypeMovie:
		return walkTypeMovie
	case library.TypeShow:
		return plexapi.MetadataTypeEpisode
	default:
		return 0
	}
}

// pagedItems walks one library. The item limit is the client's row cap
// (plex.NewClient); its stop is reported as errWalkLimit.
func (s *Server) pagedItems(ctx context.Context, lib *library.Library) iter.Seq2[plexapi.Item, error] {
	seq := s.Client.WalkSectionItems(ctx, plexapi.RatingKey(lib.ID), walkType(lib.Type), plexapi.Page{Size: walkPageSize})
	return func(yield func(plexapi.Item, error) bool) {
		for it, err := range seq {
			if err != nil {
				if ire, ok := errors.AsType[*plexapi.IncompleteReadError](err); ok && ire.Stop == plexapi.StopRowLimit {
					err = fmt.Errorf("%w: %w", errWalkLimit, err)
				}
				yield(plexapi.Item{}, err)
				return
			}
			if !yield(it, nil) {
				return
			}
		}
	}
}

func (s *Server) historyView() history.View {
	if s.History == nil {
		return history.View{}
	}
	return s.History.View()
}

// stampableGen is the history generation a walk may be stamped with now,
// or 0 when no complete history is held.
func (s *Server) stampableGen() uint64 {
	if v := s.historyView(); v.Ready {
		return v.Gen
	}
	return 0
}

func (s *Server) stampOf(id string) uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if w := s.walks.libs[id]; w != nil && w.walked {
		return w.stamp
	}
	return 0
}
