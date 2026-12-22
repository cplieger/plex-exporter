// Package history keeps the newest play of every item by any account, read
// from Plex's watch history, and says whether that record is current enough
// to publish figures built from it.
package history

import (
	"context"
	"errors"
	"hash/maphash"
	"iter"
	"log/slog"
	"math"
	"strconv"
	"sync"
	"time"

	"github.com/cplieger/plexapi/v4"
)

// Fixed bounds of the history reads.
const (
	pageSize            = 500
	maxPages            = 500
	maxIncrementalPages = 20
	maxCatchupPages     = 200
	bootstrapDeadline   = 20 * time.Minute
	staleAfter          = time.Hour
	incrementalInterval = 5 * time.Minute
	catchupInterval     = 24 * time.Hour
	catchupWindow       = 30 * 24 * time.Hour
	retryInterval       = 24 * time.Hour
	failedRetryFloor    = 5 * time.Minute
	failedRetryCeiling  = 6 * time.Hour
	incrementalOverlap  = 300
	// maxCountedRows caps each of the unmatched and deleted-item row
	// counts. A full read holds at most this many rows, so its counts are
	// exact; later reads saturate at it.
	maxCountedRows = maxPages * pageSize
)

// Status is the outcome of the last full history read, StatusComplete
// turning to StatusUnconfirmed when a later read takes a row, and an empty
// StatusUnconfirmed map turning to StatusComplete when a later read counts
// the whole history empty.
type Status string

// Status values published on plex_history_read_status.
const (
	StatusComplete    Status = "complete"
	StatusUnconfirmed Status = "unconfirmed"
	statusOverLimit   Status = "over_limit"
	StatusFailed      Status = "failed"
)

// Statuses lists every Status in display order.
var Statuses = []Status{StatusComplete, StatusUnconfirmed, statusOverLimit, StatusFailed}

// Source pages through watch history, calling wait before every page
// request; *plexapi.Client satisfies it.
type Source interface {
	WalkHistory(ctx context.Context, sinceUnix int64, page plexapi.Page, wait func(context.Context) error) iter.Seq2[plexapi.HistoryEntry, error]
}

// Pacer delays a background request until the shared budget allows it.
type Pacer interface {
	Wait(ctx context.Context) error
}

// entry is one item's newest play, as Unix seconds, and the last walk pass
// that saw the item. Both fit 32 bits until 2106 and keep the map small.
type entry struct{ at, pass uint32 }

func merge(m map[uint64]entry, key uint64, viewedAt int64) {
	e := m[key]
	e.at = max(e.at, uint32(min(max(viewedAt, 0), math.MaxUint32)))
	m[key] = e
}

// Store is the watched map and its read state. The zero value is not
// usable; call New.
type Store struct {
	lastSuccess time.Time
	watched     map[uint64]entry
	unmatched   map[uint64]struct{}
	deleted     map[uint64]struct{}
	src         Source
	pace        Pacer
	now         func() time.Time
	status      Status
	seed        maphash.Seed
	gen         uint64
	cursor      int64
	drain       drain
	mu          sync.Mutex
}

// drain continues a capped increment: the next read repeats since and
// starts at row offset, until a read ends under the cap. A timestamp alone
// cannot resume, because the rows past the cap may share the last second
// read. offset 0 means no capped window is open.
type drain struct {
	since  int64
	offset int
}

// New returns an empty Store reading src under pace.
func New(src Source, pace Pacer) *Store {
	return &Store{src: src, pace: pace, now: time.Now, seed: maphash.MakeSeed()}
}

// View is a consistent snapshot of the read state. Unmatched rows could be
// plays of a current item; Deleted rows are plays of items Plex no longer
// has, so they never stand for a current item.
type View struct {
	LastSuccess time.Time
	Status      Status
	Gen         uint64
	Unmatched   int
	Deleted     int
	Current     bool
}

// View reports the state at now. Current means the status is StatusComplete
// and the last success is under an hour old. Gen changes each time a full
// read ends, so equal Gen values bracket a span in which the watched map was
// neither rebuilt nor discarded.
func (s *Store) View() View {
	s.mu.Lock()
	defer s.mu.Unlock()
	return View{
		Status:      s.status,
		Gen:         s.gen,
		LastSuccess: s.lastSuccess,
		Unmatched:   len(s.unmatched),
		Deleted:     len(s.deleted),
		Current:     s.status == StatusComplete && s.now().Sub(s.lastSuccess) < staleAfter,
	}
}

// Visit returns the newest recorded play of key, or 0, and records that walk
// pass saw key in the catalog; pass 0 records nothing.
func (s *Store) Visit(key uint64, pass uint32) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.watched[key]
	if ok && pass != 0 {
		e.pass = pass
		s.watched[key] = e
	}
	return int64(e.at)
}

// Prune deletes every key that walk pass did not visit and whose newest
// play is before cutoff, the pass start. It does nothing when the map was
// rebuilt or discarded since gen, because the visits were recorded in a
// map that no longer exists.
func (s *Store) Prune(pass uint32, cutoff int64, gen uint64) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gen != gen || pass == 0 {
		return 0
	}
	n := 0
	for k, e := range s.watched {
		if e.pass != pass && int64(e.at) < cutoff {
			delete(s.watched, k)
			n++
		}
	}
	return n
}

var (
	errOverLimit   = errors.New("history over the read limit")
	errUnconfirmed = errors.New("history end unconfirmed")
)

// read pages from since, starting at row offset start, pacing every page
// request, handing at most pages*pageSize rows to visit. It returns the
// rows read and reports errOverLimit when a row past that budget arrives or
// the client's row cap stops the read, and errUnconfirmed when the read
// ended where no count says whether the history ran out or the server
// stopped answering.
func (s *Store) read(ctx context.Context, since int64, start, pages int, visit func(plexapi.HistoryEntry)) (int, error) {
	rows := 0
	for e, err := range s.src.WalkHistory(ctx, since, plexapi.Page{Start: start, Size: pageSize}, s.pace.Wait) {
		if err != nil {
			ire, ok := errors.AsType[*plexapi.IncompleteReadError](err)
			switch {
			case !ok:
				return rows, err
			case ire.Stop == plexapi.StopEndUnconfirmed:
				return rows, errUnconfirmed
			case ire.Stop == plexapi.StopWindowUnconfirmed:
				return rows, err
			case ire.Stop == plexapi.StopRowLimit:
				return rows, errOverLimit
			default:
				return rows, err
			}
		}
		if rows == pages*pageSize {
			return rows, errOverLimit
		}
		visit(e)
		rows++
	}
	return rows, nil
}

// rowKind is how a history row is used.
type rowKind uint8

const (
	rowPlay rowKind = iota
	rowDeleted
	rowUnmatched
)

// classify sorts a row. Plex omits the item key on a play of an item it has
// since deleted, so such a row belongs to no current item. Any other row
// without a numeric key or a play time is unmatched: it may be a play of a
// current item, which would then read as never played.
func classify(e *plexapi.HistoryEntry) (uint64, rowKind) {
	if e.RatingKey == "" {
		return 0, rowDeleted
	}
	key, err := strconv.ParseUint(e.RatingKey, 10, 64)
	if err != nil || e.ViewedAt <= 0 {
		return 0, rowUnmatched
	}
	return key, rowPlay
}

// fold writes a play to watched and counts any other row in its set.
func (s *Store) fold(watched map[uint64]entry, unmatched, deleted map[uint64]struct{}, e *plexapi.HistoryEntry) {
	switch key, kind := classify(e); kind {
	case rowPlay:
		merge(watched, key, e.ViewedAt)
	case rowDeleted:
		s.count(deleted, e)
	default:
		s.count(unmatched, e)
	}
}

// identity hashes a row to a fixed-size key, so a long untrusted key costs
// a row set 8 bytes. A row without a history key is identified by its item
// key, play time and account.
func (s *Store) identity(e *plexapi.HistoryEntry) uint64 {
	if e.HistoryKey != "" {
		return maphash.String(s.seed, "h"+e.HistoryKey)
	}
	b := strconv.AppendInt([]byte{'r'}, e.ViewedAt, 10)
	b = strconv.AppendInt(append(b, '|'), e.AccountID, 10)
	return maphash.Bytes(s.seed, append(append(b, '|'), e.RatingKey...))
}

func (s *Store) count(set map[uint64]struct{}, e *plexapi.HistoryEntry) {
	if len(set) < maxCountedRows {
		set[s.identity(e)] = struct{}{}
	}
}

// Bootstrap rebuilds the watched map from the whole history. A failure or
// a read past the limits discards the map, so nothing is built from part
// of the history. An unconfirmed end keeps the map as StatusUnconfirmed and
// leaves the last success where it was.
func (s *Store) Bootstrap(ctx context.Context) Status {
	ctx, cancel := context.WithTimeout(ctx, bootstrapDeadline)
	defer cancel()
	watched := make(map[uint64]entry)
	unmatched, deleted := make(map[uint64]struct{}), make(map[uint64]struct{})
	var cursor int64
	_, err := s.read(ctx, 0, 0, maxPages, func(e plexapi.HistoryEntry) {
		cursor = max(cursor, e.ViewedAt)
		s.fold(watched, unmatched, deleted, &e)
	})

	status := StatusComplete
	switch {
	case errors.Is(err, errUnconfirmed):
		status = StatusUnconfirmed
	case errors.Is(err, errOverLimit) || errors.Is(err, context.DeadlineExceeded):
		status = statusOverLimit
	case err != nil:
		status = StatusFailed
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen++
	s.status = status
	s.drain = drain{}
	if status != StatusComplete && status != StatusUnconfirmed {
		s.watched, s.unmatched, s.deleted, s.cursor = nil, nil, nil, 0
		return status
	}
	s.watched, s.unmatched, s.deleted, s.cursor = watched, unmatched, deleted, cursor
	if status == StatusComplete {
		s.lastSuccess = s.now()
	}
	return status
}

// Incremental reads plays since the cursor less the overlap, or on from an
// open drain. A failure keeps the map, the cursor and the drain; the page cap
// opens or extends a drain. An unconfirmed end merges its rows like a full
// end. Any row read turns a complete map StatusUnconfirmed, and a counted
// empty read of the whole history turns an empty one StatusComplete. A
// counted end, or rows before an unconfirmed end or the cap, renews the last
// success; a rowless unconfirmed end, which a server that stopped counting
// also answers, renews nothing.
func (s *Store) Incremental(ctx context.Context) error {
	s.mu.Lock()
	if s.watched == nil {
		s.mu.Unlock()
		return nil
	}
	since, start := max(s.cursor-incrementalOverlap, 0), 0
	if s.drain.offset > 0 {
		since, start = s.drain.since, s.drain.offset
	}
	s.mu.Unlock()
	cursor, rows, err := s.merge(ctx, since, start, maxIncrementalPages)
	capped := errors.Is(err, errOverLimit)
	if err != nil && !capped && !errors.Is(err, errUnconfirmed) {
		return err
	}
	s.mu.Lock()
	if err == nil && s.confirmsEmpty(since, start) {
		s.status = StatusComplete
	}
	s.cursor = max(s.cursor, cursor)
	s.drain = drain{}
	if capped {
		s.drain = drain{since: since, offset: start + rows}
	}
	if err == nil || rows > 0 {
		s.lastSuccess = s.now()
	}
	s.mu.Unlock()
	return nil
}

// confirmsEmpty reports whether a counted empty read from since and start
// confirms an empty unconfirmed map, with s.mu held: only a read of the whole
// history does, since a later window says nothing about the plays before it.
func (s *Store) confirmsEmpty(since int64, start int) bool {
	return since == 0 && start == 0 && s.status == StatusUnconfirmed &&
		len(s.watched) == 0 && len(s.unmatched) == 0 && len(s.deleted) == 0
}

// catchup re-reads the last 30 days for plays a client reported late. It
// never discards state and moves neither the last success nor the cursor;
// a failure or the page cap is returned for logging. An unconfirmed end
// merges its rows and returns nil; any row read turns a complete map
// StatusUnconfirmed.
func (s *Store) catchup(ctx context.Context) error {
	s.mu.Lock()
	ok := s.watched != nil
	s.mu.Unlock()
	if !ok {
		return nil
	}
	_, _, err := s.merge(ctx, s.now().Add(-catchupWindow).Unix(), 0, maxCatchupPages)
	if errors.Is(err, errUnconfirmed) {
		return nil
	}
	return err
}

// merge folds rows into the current map; max makes a re-read idempotent.
// No count confirms rows read after a full read, so the first one turns a
// complete map unconfirmed. It returns the newest play time of every row
// read, unusable ones included, and the row count.
func (s *Store) merge(ctx context.Context, since int64, start, pages int) (cursor int64, rows int, err error) {
	rows, err = s.read(ctx, since, start, pages, func(e plexapi.HistoryEntry) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.watched == nil {
			return
		}
		if s.status == StatusComplete {
			s.status = StatusUnconfirmed
		}
		cursor = max(cursor, e.ViewedAt)
		s.fold(s.watched, s.unmatched, s.deleted, &e)
	})
	return cursor, rows, err
}

// Run bootstraps, then reads new plays every 5 minutes and the last 30 days
// once a day, until ctx ends. After each bootstrap that keeps its map it
// calls onRebuilt. A failed bootstrap retries after 5 minutes, doubling to 6 hours;
// one over the limits retries a day later.
func (s *Store) Run(ctx context.Context, onRebuilt, onError func()) {
	backoff := failedRetryFloor
	for {
		wait := s.bootstrapOnce(ctx, &backoff, onRebuilt, onError)
		if wait == 0 {
			s.follow(ctx, onError)
			return
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
	}
}

func (s *Store) bootstrapOnce(ctx context.Context, backoff *time.Duration, onRebuilt, onError func()) time.Duration {
	switch st := s.Bootstrap(ctx); {
	case ctx.Err() != nil:
		return 0
	case st == StatusComplete || st == StatusUnconfirmed:
		v := s.View()
		if v.Unmatched > 0 {
			slog.Warn("history rows unmatched", "rows", v.Unmatched)
		}
		onRebuilt()
		return 0
	case st == statusOverLimit:
		slog.Warn("history over limit", "rows", maxPages*pageSize)
		return retryInterval
	default:
		onError()
		wait := *backoff
		*backoff = min(*backoff*2, failedRetryCeiling)
		slog.Warn("history bootstrap failed", "status", string(st), "retry_in", wait.String())
		return wait
	}
}

func (s *Store) follow(ctx context.Context, onError func()) {
	if ctx.Err() != nil {
		return
	}
	inc := time.NewTicker(incrementalInterval)
	defer inc.Stop()
	daily := time.NewTicker(catchupInterval)
	defer daily.Stop()
	unmatched := s.View().Unmatched
	for {
		select {
		case <-ctx.Done():
			return
		case <-inc.C:
			unmatched = s.incrementalTick(ctx, unmatched, onError)
		case <-daily.C:
			if err := s.catchup(ctx); err != nil && ctx.Err() == nil {
				slog.Warn("history catch-up incomplete", "error", err)
			}
		}
	}
}

// incrementalTick runs one increment and warns once when unmatched rows
// first appear; it returns the unmatched count for the next tick.
func (s *Store) incrementalTick(ctx context.Context, unmatched int, onError func()) int {
	if err := s.Incremental(ctx); err != nil && ctx.Err() == nil {
		onError()
		slog.Debug("history read failed", "error", err)
	}
	n := s.View().Unmatched
	if n > 0 && unmatched == 0 {
		slog.Warn("history rows unmatched", "rows", n)
	}
	return n
}
