package desktop

import (
	"context"
	"io"
	"log/slog"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/cacheprobe"

	rclonefs "github.com/rclone/rclone/fs"
)

var discardLog = slog.New(slog.NewJSONHandler(io.Discard, nil))

// remoteFakeClock is a manual remoteClock: timers fire synchronously, in
// order, inside Advance.
type remoteFakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*remoteFakeTimer
}

type remoteFakeTimer struct {
	c       *remoteFakeClock
	at      time.Time
	f       func()
	stopped bool
	fired   bool
}

func newRemoteFakeClock() *remoteFakeClock {
	return &remoteFakeClock{now: time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)}
}

func (c *remoteFakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *remoteFakeClock) AfterFunc(d time.Duration, f func()) remoteTimer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &remoteFakeTimer{c: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}

func (t *remoteFakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := !t.stopped && !t.fired
	t.stopped = true
	return was
}

// Pending is the number of armed timers.
func (c *remoteFakeClock) Pending() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, t := range c.timers {
		if !t.stopped && !t.fired {
			n++
		}
	}
	return n
}

// Advance moves time forward by d, firing every timer that falls due in order.
func (c *remoteFakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	target := c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var next *remoteFakeTimer
		for _, t := range c.timers {
			if !t.stopped && !t.fired && !t.at.After(target) && (next == nil || t.at.Before(next.at)) {
				next = t
			}
		}
		if next == nil {
			c.now = target
			c.mu.Unlock()
			return
		}
		next.fired = true
		if next.at.After(c.now) {
			c.now = next.at
		}
		c.mu.Unlock()
		next.f()
	}
}

// remoteRig is a remoteCaller on a fake clock with 5 s call_timeout and 2 s
// probe interval, recording every change of reachability.
type remoteRig struct {
	clk     *remoteFakeClock
	c       *remoteCaller
	mu      sync.Mutex
	changes []bool
}

const (
	rigCallTimeout   = 5 * time.Second
	rigProbeInterval = 2 * time.Second
)

func newRemoteRig(t *testing.T, mutate func(*remoteOptions)) *remoteRig {
	t.Helper()
	r := &remoteRig{clk: newRemoteFakeClock()}
	o := remoteOptions{
		CallTimeout: rigCallTimeout, ProbeInterval: rigProbeInterval, Clock: r.clk, Log: discardLog,
		OnChange: func(reachable bool, _ string) {
			r.mu.Lock()
			r.changes = append(r.changes, reachable)
			r.mu.Unlock()
		},
	}
	if mutate != nil {
		mutate(&o)
	}
	r.c = newRemoteCaller(o)
	return r
}

func (r *remoteRig) Changes() []bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]bool(nil), r.changes...)
}

// start runs one bounded call in the background and returns its result chan.
func (r *remoteRig) start(ctx context.Context, op opKind, fn func(context.Context) error) <-chan error {
	ch := make(chan error, 1)
	go func() { ch <- r.c.call(ctx, op, "p", rigCallTimeout, fn) }()
	return ch
}

// hang is an inner call that ignores its context until release is closed.
func hang(release <-chan struct{}) func(context.Context) error {
	return func(context.Context) error { <-release; return nil }
}

func recvErr(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("call did not return")
		return nil
	}
}

// settleGoroutines fails the test if goroutines started since base remain.
func settleGoroutines(t *testing.T, base int) {
	t.Helper()
	waitFor(t, "goroutines to exit", func() bool { return runtime.NumGoroutine() <= base })
}

func goroutineCount() int { return runtime.NumGoroutine() }

// finish releases hung inner calls and waits until none is left abandoned, so
// the next test's goroutine baseline is clean.
func (r *remoteRig) finish(t *testing.T, release chan struct{}) {
	t.Helper()
	close(release)
	waitFor(t, "abandoned count to drop", func() bool { return r.c.Abandoned() == 0 })
}

// hangDrive wraps fakeDriveFs; the calls named in hung (or every call, with
// hangAll) block until unhang, ignoring their context, like a Drive call stuck
// in the pacer or the token lock (design section 4.2). It also offers the
// optional features the plain fake lacks (ListP, ListR, About, CleanUp,
// Shutdown, ChangeNotify), so the whole feature set can be tested.
type hangDrive struct {
	*fakeDriveFs
	mu      sync.Mutex
	hung    map[string]bool
	hangAll bool
	release chan struct{}
	// pages, if set, replaces ListP: it receives the callback.
	pages func(ctx context.Context, cb rclonefs.ListRCallback) error
	// set by ChangeNotify
	notifyFn   func(string, rclonefs.EntryType)
	notifyPoll <-chan time.Duration
	// set by hangObject.Open
	openCtx context.Context
	closes  atomic.Int32
}

func newHangDrive() *hangDrive {
	return &hangDrive{fakeDriveFs: newFakeDriveFs(), hung: map[string]bool{}, release: make(chan struct{})}
}

func (h *hangDrive) hang(op string) {
	h.mu.Lock()
	h.hung[op] = true
	h.mu.Unlock()
}

// unhang frees every blocked call and stops hanging.
func (h *hangDrive) unhang() {
	h.mu.Lock()
	h.hung, h.hangAll = map[string]bool{}, false
	close(h.release)
	h.release = make(chan struct{})
	h.mu.Unlock()
}

func (h *hangDrive) block(op string) {
	h.mu.Lock()
	rel, hung := h.release, h.hangAll || h.hung[op]
	h.mu.Unlock()
	if hung {
		<-rel
	}
}

func (h *hangDrive) Features() *rclonefs.Features {
	return (&rclonefs.Features{CanHaveEmptyDirectories: true, DuplicateFiles: true}).
		Fill(context.Background(), h)
}

func (h *hangDrive) NewObject(ctx context.Context, r string) (rclonefs.Object, error) {
	h.block("NewObject")
	o, err := h.fakeDriveFs.NewObject(ctx, r)
	return h.wrapObj(o), err
}

func (h *hangDrive) List(ctx context.Context, d string) (rclonefs.DirEntries, error) {
	h.block("List")
	e, err := h.fakeDriveFs.List(ctx, d)
	return h.wrapEntries(e), err
}

func (h *hangDrive) Put(ctx context.Context, in io.Reader, src rclonefs.ObjectInfo, o ...rclonefs.OpenOption) (rclonefs.Object, error) {
	h.block("Put")
	r, err := h.fakeDriveFs.Put(ctx, in, src, o...)
	return h.wrapObj(r), err
}

func (h *hangDrive) PutUnchecked(ctx context.Context, in io.Reader, src rclonefs.ObjectInfo, o ...rclonefs.OpenOption) (rclonefs.Object, error) {
	h.block("PutUnchecked")
	r, err := h.fakeDriveFs.PutUnchecked(ctx, in, src, o...)
	return h.wrapObj(r), err
}

func (h *hangDrive) Mkdir(ctx context.Context, d string) error {
	h.block("Mkdir")
	return h.fakeDriveFs.Mkdir(ctx, d)
}

func (h *hangDrive) Rmdir(ctx context.Context, d string) error {
	h.block("Rmdir")
	return h.fakeDriveFs.Rmdir(ctx, d)
}

func (h *hangDrive) Move(ctx context.Context, s rclonefs.Object, r string) (rclonefs.Object, error) {
	h.block("Move")
	o, err := h.fakeDriveFs.Move(ctx, rawObj(s), r)
	return h.wrapObj(o), err
}

func (h *hangDrive) Copy(ctx context.Context, s rclonefs.Object, r string) (rclonefs.Object, error) {
	h.block("Copy")
	o, err := h.fakeDriveFs.Copy(ctx, rawObj(s), r)
	return h.wrapObj(o), err
}

func (h *hangDrive) DirMove(ctx context.Context, s rclonefs.Fs, a, b string) error {
	h.block("DirMove")
	return h.fakeDriveFs.DirMove(ctx, s, a, b)
}

func (h *hangDrive) Purge(ctx context.Context, d string) error {
	h.block("Purge")
	return h.fakeDriveFs.Purge(ctx, d)
}

func (h *hangDrive) ListP(ctx context.Context, d string, cb rclonefs.ListRCallback) error {
	_ = h.enter("ListP", d)
	h.block("ListP")
	if h.pages != nil {
		return h.pages(ctx, cb)
	}
	e, err := h.fakeDriveFs.List(ctx, d)
	if err != nil {
		return err
	}
	return cb(h.wrapEntries(e))
}

func (h *hangDrive) ListR(ctx context.Context, d string, cb rclonefs.ListRCallback) error {
	h.block("ListR")
	return h.ListP(ctx, d, cb)
}

func (h *hangDrive) About(context.Context) (*rclonefs.Usage, error) {
	h.block("About")
	return &rclonefs.Usage{}, nil
}

func (h *hangDrive) CleanUp(context.Context) error {
	h.block("CleanUp")
	return nil
}

func (h *hangDrive) Shutdown(context.Context) error { return nil }

func (h *hangDrive) DirCacheFlush() {}

func (h *hangDrive) ChangeNotify(_ context.Context, fn func(string, rclonefs.EntryType), poll <-chan time.Duration) {
	h.mu.Lock()
	h.notifyFn, h.notifyPoll = fn, poll
	h.mu.Unlock()
}

// boundedRig is a GuardFs over a boundedFs over a hangDrive, on a fake clock.
type boundedRig struct {
	t   *testing.T
	clk *remoteFakeClock
	h   *hangDrive
	g   *GuardFs
	b   *boundedFs
}

func newBoundedRig(t *testing.T, opts ...guardOption) *boundedRig {
	t.Helper()
	r := &boundedRig{t: t, clk: newRemoteFakeClock(), h: newHangDrive()}
	r.g = NewGuardFs(context.Background(), r.h, append([]guardOption{withBounds(remoteOptions{
		CallTimeout: rigCallTimeout, ProbeInterval: rigProbeInterval, Clock: r.clk, Log: discardLog,
	})}, opts...)...)
	b, ok := r.g.remote.(*boundedFs)
	if !ok {
		t.Fatalf("g.remote is %T, want *boundedFs", r.g.remote)
	}
	r.b = b
	// Uploads need the VFS cache location (D4); an empty fake cache stands in.
	r.g.cache.Store(&guardCache{probe: cacheprobe.New(t.TempDir()), dataRoot: t.TempDir()})
	t.Cleanup(func() {
		r.h.unhang()
		waitFor(t, "abandoned calls to end", func() bool { return b.c.Abandoned() == 0 })
	})
	return r
}

// run starts op in the background and returns its error channel.
func (r *boundedRig) run(op func() error) <-chan error {
	ch := make(chan error, 1)
	go func() { ch <- op() }()
	return ch
}

// armed waits until n timers are pending, i.e. the call is in flight.
func (r *boundedRig) armed(n int) {
	r.t.Helper()
	waitFor(r.t, "call to arm its deadline", func() bool { return r.clk.Pending() >= n })
}

// hangObject is an object of hangDrive: Open, Update, Remove and SetModTime
// hang like the Fs calls do. Drive type-asserts its own object type, so
// hangDrive's Move and Copy take the wrapper off (rawObj): a wrapper that
// reached them would fail with ErrorCantMove, as it would on Drive.
type hangObject struct {
	*fakeDriveObject
	h *hangDrive
}

func (h *hangDrive) wrapObj(o rclonefs.Object) rclonefs.Object {
	if fo, ok := o.(*fakeDriveObject); ok {
		return &hangObject{fakeDriveObject: fo, h: h}
	}
	return o
}

func (h *hangDrive) wrapEntries(e rclonefs.DirEntries) rclonefs.DirEntries {
	out := make(rclonefs.DirEntries, len(e))
	for i, x := range e {
		if o, ok := x.(rclonefs.Object); ok {
			x = h.wrapObj(o)
		}
		out[i] = x
	}
	return out
}

func rawObj(o rclonefs.Object) rclonefs.Object {
	if w, ok := o.(*hangObject); ok {
		return w.fakeDriveObject
	}
	return o
}

func (o *hangObject) SetModTime(ctx context.Context, t time.Time) error {
	o.h.block("SetModTime")
	return o.fakeDriveObject.SetModTime(ctx, t)
}

func (o *hangObject) Remove(ctx context.Context) error {
	o.h.block("Remove")
	return o.fakeDriveObject.Remove(ctx)
}

func (o *hangObject) Update(ctx context.Context, in io.Reader, src rclonefs.ObjectInfo, opt ...rclonefs.OpenOption) error {
	o.h.block("Update")
	return o.fakeDriveObject.Update(ctx, in, src, opt...)
}

// Open records the ctx it was given and counts closes of its reader, so a test
// can see that a late reader was closed and that the ctx ends with the reader.
func (o *hangObject) Open(ctx context.Context, opt ...rclonefs.OpenOption) (io.ReadCloser, error) {
	o.h.block("Open")
	rc, err := o.fakeDriveObject.Open(ctx, opt...)
	if err != nil {
		return nil, err
	}
	o.h.mu.Lock()
	o.h.openCtx = ctx
	o.h.mu.Unlock()
	return &spyCloser{ReadCloser: rc, n: &o.h.closes}, nil
}

type spyCloser struct {
	io.ReadCloser
	n *atomic.Int32
}

func (s *spyCloser) Close() error { s.n.Add(1); return s.ReadCloser.Close() }
