package desktop

import (
	"log/slog"
	"sync"
	"time"
)

// remoteTimer is the part of *time.Timer the remote layer uses.
type remoteTimer interface{ Stop() bool }

// remoteClock abstracts time so tests drive deadlines, the probe interval and
// the probe-slot release without sleeping.
type remoteClock interface {
	Now() time.Time
	// AfterFunc runs f in its own goroutine once d has elapsed.
	AfterFunc(d time.Duration, f func()) remoteTimer
}

type realRemoteClock struct{}

func (realRemoteClock) Now() time.Time { return time.Now() }

func (realRemoteClock) AfterFunc(d time.Duration, f func()) remoteTimer {
	return time.AfterFunc(d, f)
}

// DefaultProbeInterval is the minimum gap between two probes while the breaker
// is open (design section 5.3).
const DefaultProbeInterval = 5 * time.Second

// admission records whether a call holds the probe slot.
type admission struct {
	probe bool
	seq   uint64
}

// remoteHealth is the breaker and the reachability state (design section
// 5.3). Closed: every call goes through. Open (Drive unreachable): calls fail
// fast, except one probe per probeInterval. Any reachable-class result closes
// the breaker, wherever it comes from (a probe, an upload, a late abandoned
// call).
type remoteHealth struct {
	clock         remoteClock
	log           *slog.Logger
	callTimeout   time.Duration
	probeInterval time.Duration
	// onChange runs, outside the lock, on every change of state (including
	// the first result, which moves reachable from unknown to known).
	onChange func(reachable bool, cause string)

	cbMu sync.Mutex // serializes observe, hence onChange, in state order

	mu        sync.Mutex
	known     bool // a reachable or unreachable result has been seen
	open      bool // breaker open: Drive considered unreachable
	lastOK    time.Time
	lastError time.Time
	lastProbe time.Time
	probeBusy bool
	probeSeq  uint64
	probeTmr  remoteTimer
}

func newRemoteHealth(clock remoteClock, log *slog.Logger, callTimeout, probeInterval time.Duration,
	onChange func(bool, string)) *remoteHealth {
	return &remoteHealth{clock: clock, log: log, callTimeout: callTimeout,
		probeInterval: probeInterval, onChange: onChange}
}

// Reachability returns the state for the mount document: reachable is nil
// until the first remote call has completed.
func (h *remoteHealth) Reachability() (reachable *bool, lastOK, lastError time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.known {
		r := !h.open
		reachable = &r
	}
	return reachable, h.lastOK, h.lastError
}

// isOpen reports whether the breaker is open.
func (h *remoteHealth) isOpen() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.open
}

// admit decides whether a call may start. While the breaker is open only one
// probe per interval gets through; the slot is released by release, or by
// itself after call_timeout. Uploads call it only to take their own probe.
func (h *remoteHealth) admit() (admission, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.open {
		return admission{}, true
	}
	if h.probeBusy || h.clock.Now().Sub(h.lastProbe) < h.probeInterval {
		return admission{}, false
	}
	h.probeBusy = true
	h.probeSeq++
	h.lastProbe = h.clock.Now()
	a := admission{probe: true, seq: h.probeSeq}
	// The slot is never held longer than call_timeout, whatever happens to
	// the call (a listing's deadline resets between batches). With the bound
	// disabled (call_timeout 0) the hold is one probe interval instead.
	hold := h.callTimeout
	if hold <= 0 {
		hold = h.probeInterval
	}
	h.probeTmr = h.clock.AfterFunc(hold, func() { h.release(a) })
	return a, true
}

// release frees the probe slot if a still holds it.
func (h *remoteHealth) release(a admission) {
	if !a.probe {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.probeBusy && h.probeSeq == a.seq {
		h.probeBusy = false
		if h.probeTmr != nil {
			h.probeTmr.Stop()
			h.probeTmr = nil
		}
	}
}

// observe records one call result. timeout marks an ErrRemoteTimeout, which
// rule M3 ignores when a reachable result came back within the last
// call_timeout: throttling is not an outage.
//
// since is the start of an abandoned call reporting late: its unreachable
// result is ignored if a reachable one arrived after since (zero: no check).
// Callbacks are serialized, in state order, under cbMu, so a subscriber never
// sees a stale value last.
func (h *remoteHealth) observe(class healthClass, timeout bool, cause string, since time.Time) {
	if class == classNeutral {
		return
	}
	h.cbMu.Lock()
	defer h.cbMu.Unlock()
	h.mu.Lock()
	now := h.clock.Now()
	wasOpen, wasKnown := h.open, h.known
	if class == classReachable {
		h.lastOK = now
		h.open = false
	} else {
		if !since.IsZero() && h.lastOK.After(since) {
			h.mu.Unlock()
			return
		}
		if timeout && !h.lastOK.IsZero() && now.Sub(h.lastOK) < h.callTimeout {
			h.mu.Unlock()
			return
		}
		h.lastError = now
		if !wasOpen {
			h.lastProbe = now // first probe one interval after opening
		}
		h.open = true
	}
	h.known = true
	changed := !wasKnown || wasOpen != h.open
	reachable := !h.open
	h.mu.Unlock()
	if changed {
		h.log.Info("drive reachability changed", "op", "drive_reachable", "reachable", reachable, "cause", cause)
		if h.onChange != nil {
			h.onChange(reachable, cause)
		}
	}
}
