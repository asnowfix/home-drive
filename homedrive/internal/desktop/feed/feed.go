package feed

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	httpx "github.com/asnowfix/home-drive/homedrive/internal/http"
)

// MaxWaiters is the number of simultaneous long-polls (design 6.6.2).
const MaxWaiters = 8

// ErrTooManyWaiters is returned when MaxWaiters polls are already blocked.
var ErrTooManyWaiters = errors.New("feed: too many waiters")

// Options configure a Feed. All fields are optional.
type Options struct {
	// Clock drives every timer; nil selects the wall clock.
	Clock Clock
	Log   *slog.Logger
}

// Sources are the VFS views the ticker reads. Either may be nil: without
// Stats the ticker does nothing, without Queue there is no snapshot.
type Sources struct {
	Stats control.StatsSource
	Queue QueueSource
}

// Feed is the change feed of one desktop agent. Create it with New, hand it
// to the producers (Emit), then Install it on the control server. All methods
// are safe for concurrent use and on a nil *Feed.
type Feed struct {
	clock Clock
	log   *slog.Logger
	ring  ChangeRing

	mu      sync.Mutex
	pend    pending
	flushT  Timer
	notify  chan struct{} // closed and replaced on every publish
	waiters int

	// Set by Install under mu.
	epoch   string
	metrics *httpx.Metrics
	done    <-chan struct{}
	src     Sources
	stateFn func() control.State

	// Activity ticker (ticker.go), guarded by mu except tk, which only the
	// tick goroutine touches.
	lastTouch   time.Time
	touched     bool
	tickRunning bool
	firstStep   chan struct{} // closed after the first step of a chain
	tk          tickState
	snap        atomic.Pointer[Snapshot]

	queueFailing atomic.Bool // inside a streak of snapshot failures
	queueBroken  atomic.Bool // the last failure was ErrQueueShape
}

// New returns an idle feed: no goroutine, no timer, a few hundred bytes.
func New(opt Options) *Feed {
	if opt.Clock == nil {
		opt.Clock = realClock{}
	}
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	return &Feed{clock: opt.Clock, log: opt.Log, notify: make(chan struct{})}
}

// Seq implements control.SeqSource: the position of the newest published
// record.
func (f *Feed) Seq() uint64 {
	if f == nil {
		return 0
	}
	return f.ring.Seq()
}

// Emit queues a change record. It is the API producers call (pins: #219).
// Records wait out the 250 ms coalescing window, which drops duplicate
// (path, kind) pairs and collapses bursts. path is relative to the mount
// root; it is ignored for KindCache and KindMount, and an empty path is
// ignored for KindItem. Emit never blocks on I/O.
func (f *Feed) Emit(path string, kind Kind) {
	if f == nil {
		return
	}
	switch kind {
	case KindCache, KindMount:
		path = ""
	case KindItem, KindSubtree:
		if path = cleanPath(path); path == "" && kind == KindItem {
			return
		}
	default:
		return
	}
	f.mu.Lock()
	n := f.pend.add(pendKey{path: path, kind: kind})
	switch {
	case n >= maxPending:
		f.flushLocked()
	case f.flushT == nil:
		f.flushT = f.clock.AfterFunc(coalesceWindow, f.flush)
	}
	f.mu.Unlock()
}

// flush is the coalescing timer callback.
func (f *Feed) flush() {
	f.mu.Lock()
	f.flushLocked()
	f.mu.Unlock()
}

// flushLocked publishes the pending records and wakes the waiters.
func (f *Feed) flushLocked() {
	if f.flushT != nil {
		f.flushT.Stop()
		f.flushT = nil
	}
	recs := f.pend.take()
	if len(recs) == 0 {
		return
	}
	before := f.ring.Overflow()
	for _, k := range recs {
		f.ring.Push(k.path, k.kind)
	}
	if f.metrics != nil {
		f.metrics.AddCounter("homedrive_desktop_changes_ring_overflow_total", int64(f.ring.Overflow()-before))
	}
	close(f.notify)
	f.notify = make(chan struct{})
}

// Poll answers one long-poll: records after since, waiting up to wait for
// the first one. resync is true when since is outside the ring. A zero wait
// never blocks. It returns ErrTooManyWaiters when it would block as a ninth
// waiter, and an empty result when ctx ends or the server shuts down.
func (f *Feed) Poll(ctx context.Context, since uint64, wait time.Duration) (recs []Record, resync bool, err error) {
	if f == nil {
		return nil, false, nil
	}
	if recs, resync = f.ring.Since(since, MaxResponseRecords); resync || len(recs) > 0 || wait <= 0 {
		return recs, resync, nil
	}
	if !f.addWaiter() {
		return nil, false, ErrTooManyWaiters
	}
	defer f.removeWaiter()

	timeout := make(chan struct{})
	t := f.clock.AfterFunc(wait, func() { close(timeout) })
	defer t.Stop()
	for {
		f.mu.Lock()
		wake, done := f.notify, f.done
		f.mu.Unlock()
		// Read after taking wake: a publish in between closes wake.
		if recs, resync = f.ring.Since(since, MaxResponseRecords); resync || len(recs) > 0 {
			return recs, resync, nil
		}
		select {
		case <-wake:
		case <-timeout:
			return nil, false, nil
		case <-ctx.Done():
			return nil, false, nil
		case <-done: // nil channel until Install: blocks forever, as intended
			return nil, false, nil
		}
	}
}

func (f *Feed) addWaiter() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.waiters >= MaxWaiters {
		return false
	}
	f.waiters++
	f.setWaitersGauge()
	f.startTickerLocked()
	return true
}

func (f *Feed) removeWaiter() {
	f.mu.Lock()
	f.waiters--
	f.setWaitersGauge()
	f.mu.Unlock()
}

func (f *Feed) setWaitersGauge() {
	if f.metrics != nil {
		f.metrics.SetGauge("homedrive_desktop_changes_waiters", int64(f.waiters))
	}
}
