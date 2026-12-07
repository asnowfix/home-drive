package desktop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"
)

// opKind is the operation class of one remote call (design section 5.2).
type opKind string

const (
	opMeta     opKind = "metadata" // one request, bounded as a whole
	opList     opKind = "listing"  // bounded to the first batch, then between batches
	opDownload opKind = "download" // bounded until Open returns (see callOpen)
	opUpload   opKind = "upload"   // no total deadline; never takes the probe slot
)

// maxAbandonedCalls is the cap on abandoned calls alive at once.
const maxAbandonedCalls = 16

// remoteOptions configures a remoteCaller.
type remoteOptions struct {
	// CallTimeout bounds one call; 0 or less means no deadline.
	CallTimeout time.Duration
	// ProbeInterval defaults to DefaultProbeInterval.
	ProbeInterval time.Duration
	// MaxAbandoned defaults to maxAbandonedCalls.
	MaxAbandoned int
	Clock        remoteClock // defaults to the wall clock
	Log          *slog.Logger
	// Lookup is the bounded NewObject an upload runs as its probe while the
	// breaker is open; without it uploads fail fast during an outage.
	Lookup func(ctx context.Context, path string) error
	// OnChange is told of every change of reachability.
	OnChange func(reachable bool, cause string)
}

// remoteCaller is the core of boundedFs (design section 5.2): it bounds one
// remote call, abandons it at the deadline and keeps the breaker informed. It
// is not wired into GuardFs yet.
type remoteCaller struct {
	clock  remoteClock
	health *remoteHealth
	max    int
	lookup func(ctx context.Context, path string) error

	mu        sync.Mutex
	abandoned int
}

func newRemoteCaller(o remoteOptions) *remoteCaller {
	if o.Clock == nil {
		o.Clock = realRemoteClock{}
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.ProbeInterval <= 0 {
		o.ProbeInterval = DefaultProbeInterval
	}
	if o.MaxAbandoned <= 0 {
		o.MaxAbandoned = maxAbandonedCalls
	}
	return &remoteCaller{
		clock: o.Clock, max: o.MaxAbandoned, lookup: o.Lookup,
		health: newRemoteHealth(o.Clock, o.Log, o.CallTimeout, o.ProbeInterval, o.OnChange),
	}
}

// Abandoned is the number of abandoned calls still running.
func (c *remoteCaller) Abandoned() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.abandoned
}

// call is callValue for a call with no result to release.
func (c *remoteCaller) call(ctx context.Context, op opKind, path string, d time.Duration,
	fn func(ctx context.Context) error) error {
	_, err := callValue(c, ctx, op, path, d, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, fn(ctx)
	}, nil)
	return err
}

type callPhase int

const (
	phaseRunning callPhase = iota
	phaseDone
	phaseAbandoned
)

// callState is guarded by remoteCaller.mu.
type callState struct {
	phase      callPhase
	deadlineAt time.Time
	d          time.Duration
}

type outcome[T any] struct {
	v   T
	err error
}

type touchKey struct{}

// progress tells the bounded call carrying ctx that a listing batch arrived:
// the deadline restarts from now. It is a no-op for any other ctx.
func progress(ctx context.Context) {
	if f, ok := ctx.Value(touchKey{}).(func()); ok {
		f()
	}
}

// callValue runs fn on its own goroutine and returns its result, or
// ErrRemoteTimeout (wrapped) once d passes without completion (d <= 0: no
// deadline). If the caller's ctx ends first it returns ctx.Err() unwrapped.
// On either, fn's ctx is cancelled and the call is abandoned: it ends on its
// own, its late result still updates reachability, and a late successful
// value is handed to discard (close it, drop its entries). fn must not hand
// entries to its caller once its ctx is done.
//
// While the breaker is open the call fails at once with ErrDriveUnreachable,
// except the one probe per interval. An upload never takes the probe slot
// itself: it runs c.lookup(path) as the probe and proceeds only if that
// closed the breaker.
func callValue[T any](c *remoteCaller, ctx context.Context, op opKind, path string, d time.Duration,
	fn func(ctx context.Context) (T, error), discard func(T)) (T, error) {
	return callHooked(c, ctx, op, path, d, fn, hooks[T]{discard: discard})
}

// callHooked is callValue with the full set of hooks.
func callHooked[T any](c *remoteCaller, ctx context.Context, op opKind, path string, d time.Duration,
	fn func(ctx context.Context) (T, error), h hooks[T]) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	adm, ok := c.health.admit()
	if !ok {
		return zero, unreachableErr(op, path)
	}
	if op == opUpload && adm.probe {
		if err := c.probeForUpload(ctx, adm, path); err != nil {
			return zero, err
		}
		adm = admission{}
	}
	return runCall(c, ctx, op, path, d, adm, fn, h)
}

// callOpen is callValue for a download Open: the inner ctx outlives the call,
// because the returned ReadCloser reads from it, and is cancelled when the
// ReadCloser is closed (or on any failure). A late ReadCloser is closed.
func callOpen(c *remoteCaller, ctx context.Context, path string, d time.Duration,
	fn func(ctx context.Context) (io.ReadCloser, error)) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	adm, ok := c.health.admit()
	if !ok {
		return nil, unreachableErr(opDownload, path)
	}
	return runCall(c, ctx, opDownload, path, d, adm, fn, hooks[io.ReadCloser]{
		discard: func(rc io.ReadCloser) { _ = rc.Close() },
		keep: func(rc io.ReadCloser, cancel context.CancelFunc) io.ReadCloser {
			return &cancelOnClose{ReadCloser: rc, cancel: cancel}
		},
	})
}

// cancelOnClose cancels the inner ctx of a download once it is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (r *cancelOnClose) Close() error {
	err := r.ReadCloser.Close()
	r.cancel()
	return err
}

// hooks are the optional per-result actions of one call.
type hooks[T any] struct {
	// discard releases a successful result that arrived after abandonment.
	discard func(T)
	// keep takes over the inner cancel func on success (instead of calling
	// it), returning the value to hand to the caller.
	keep func(T, context.CancelFunc) T
	// onAbandon runs when the call is given up (deadline or caller), before
	// the inner ctx is cancelled and before the call is marked abandoned.
	onAbandon func()
}

// probeForUpload runs the upload's own NewObject as the probe it holds.
func (c *remoteCaller) probeForUpload(ctx context.Context, adm admission, path string) error {
	if c.lookup == nil {
		c.health.release(adm)
		return unreachableErr(opUpload, path)
	}
	_, err := runCall(c, ctx, opMeta, path, c.health.callTimeout, adm,
		func(ctx context.Context) (struct{}, error) { return struct{}{}, c.lookup(ctx, path) }, hooks[struct{}]{})
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if c.health.isOpen() {
		return unreachableErr(opUpload, path)
	}
	return nil
}

func unreachableErr(op opKind, path string) error {
	return fmt.Errorf("%w: %s %q", ErrDriveUnreachable, op, path)
}

func timeoutErr(op opKind, path string, d time.Duration) error {
	return fmt.Errorf("%w: %s %q: no answer within %s", ErrRemoteTimeout, op, path, d)
}

// runCall starts fn and waits for it, the deadline or the caller. adm is the
// probe slot the call holds, released when the call ends or is abandoned.
func runCall[T any](c *remoteCaller, ctx context.Context, op opKind, path string, d time.Duration,
	adm admission, fn func(ctx context.Context) (T, error), h hooks[T]) (T, error) {
	var zero T
	defer c.health.release(adm)
	c.mu.Lock()
	if c.abandoned >= c.max {
		c.mu.Unlock()
		return zero, unreachableErr(op, path)
	}
	st := &callState{d: d}
	if d > 0 {
		st.deadlineAt = c.clock.Now().Add(d)
	}
	c.mu.Unlock()

	ictx, cancel := context.WithCancel(ctx)
	ictx = context.WithValue(ictx, touchKey{}, func() {
		c.mu.Lock()
		if st.d > 0 {
			st.deadlineAt = c.clock.Now().Add(st.d)
		}
		c.mu.Unlock()
	})
	done := make(chan outcome[T], 1)
	started := c.clock.Now()
	go func() {
		v, err := fn(ictx)
		c.mu.Lock()
		if st.phase == phaseAbandoned {
			c.abandoned--
			c.mu.Unlock()
			c.recordLate(ctx, err, started)
			if err == nil && h.discard != nil {
				h.discard(v)
			}
			return
		}
		st.phase = phaseDone
		c.mu.Unlock()
		done <- outcome[T]{v, err}
	}()

	expired := make(chan struct{}, 1)
	var timer remoteTimer
	arm := func(wait time.Duration) {
		timer = c.clock.AfterFunc(wait, func() {
			select {
			case expired <- struct{}{}:
			default:
			}
		})
	}
	if d > 0 {
		arm(d)
		defer func() { timer.Stop() }()
	}
	for {
		select {
		case o := <-done:
			return finish(c, ctx, cancel, h, o)
		case <-ctx.Done():
			return abandon(c, ctx, cancel, h, st, done, ctx.Err())
		case <-expired:
			c.mu.Lock()
			rem := st.deadlineAt.Sub(c.clock.Now())
			c.mu.Unlock()
			if rem > 0 { // a listing batch moved the deadline
				arm(rem)
				continue
			}
			return abandon(c, ctx, cancel, h, st, done, timeoutErr(op, path, d))
		}
	}
}

// finish records a completed call. On success a keep hook may take over the
// cancel func (a download's ctx must outlive the call).
func finish[T any](c *remoteCaller, ctx context.Context, cancel context.CancelFunc, h hooks[T], o outcome[T]) (T, error) {
	if o.err == nil && h.keep != nil {
		o.v = h.keep(o.v, cancel)
	} else {
		cancel()
	}
	if o.err != nil && ctx.Err() != nil {
		o.err = ctx.Err()
	}
	c.record(ctx, o.err)
	return o.v, o.err
}

// abandon gives up on a running call, unless it finished in the meantime.
func abandon[T any](c *remoteCaller, ctx context.Context, cancel context.CancelFunc, h hooks[T], st *callState,
	done chan outcome[T], cause error) (T, error) {
	if h.onAbandon != nil {
		h.onAbandon()
	}
	c.mu.Lock()
	if st.phase == phaseDone {
		c.mu.Unlock()
		return finish(c, ctx, cancel, h, <-done)
	}
	st.phase = phaseAbandoned
	c.abandoned++
	c.mu.Unlock()
	cancel()
	c.record(ctx, cause)
	var zero T
	return zero, cause
}

// record feeds one result to the breaker.
func (c *remoteCaller) record(ctx context.Context, err error) {
	cls := classify(ctx, err)
	c.health.observe(cls, errors.Is(err, ErrRemoteTimeout), causeOf(cls, err), time.Time{})
}

// recordLate records the result of an abandoned call that ended on its own. A
// late unreachable result is stale if a reachable one came back since the
// call started: it must not reopen a breaker a probe has closed.
func (c *remoteCaller) recordLate(ctx context.Context, err error, started time.Time) {
	cls := classify(ctx, err)
	c.health.observe(cls, errors.Is(err, ErrRemoteTimeout), causeOf(cls, err), started)
}

func causeOf(cls healthClass, err error) string {
	if err == nil || cls != classUnreachable {
		return cls.String()
	}
	return err.Error()
}
