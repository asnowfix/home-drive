package feed

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
)

var quietLog = slog.New(slog.NewJSONHandler(io.Discard, nil))

// fakeClock is a manual clock: timers fire, synchronously and in order, inside
// Advance.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
}

type fakeTimer struct {
	c       *fakeClock
	at      time.Time
	f       func()
	stopped bool
	fired   bool
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	t := &fakeTimer{c: c, at: c.now.Add(d), f: f}
	c.timers = append(c.timers, t)
	return t
}

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	was := !t.stopped && !t.fired
	t.stopped = true
	return was
}

// Pending is the number of armed timers.
func (c *fakeClock) Pending() int {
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

// Advance moves time forward by d, firing every timer that falls due, in
// order, including timers armed by the callbacks.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	target := c.now.Add(d)
	c.mu.Unlock()
	for {
		c.mu.Lock()
		var due []*fakeTimer
		for _, t := range c.timers {
			if !t.stopped && !t.fired && !t.at.After(target) {
				due = append(due, t)
			}
		}
		if len(due) == 0 {
			c.now = target
			c.timers = c.live()
			c.mu.Unlock()
			return
		}
		sort.SliceStable(due, func(i, j int) bool { return due[i].at.Before(due[j].at) })
		t := due[0]
		t.fired = true
		if t.at.After(c.now) {
			c.now = t.at
		}
		c.mu.Unlock()
		t.f()
	}
}

func (c *fakeClock) live() []*fakeTimer {
	var out []*fakeTimer
	for _, t := range c.timers {
		if !t.stopped && !t.fired {
			out = append(out, t)
		}
	}
	return out
}

// fakeStats serves scripted statistics and counts calls.
type fakeStats struct {
	mu    sync.Mutex
	st    control.CacheStats
	calls int
}

func (f *fakeStats) CacheStats() (control.CacheStats, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.st, true
}

func (f *fakeStats) set(mod func(*control.CacheStats)) {
	f.mu.Lock()
	mod(&f.st)
	f.mu.Unlock()
}

func (f *fakeStats) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// fakeQueue serves a scripted upload queue and counts calls.
type fakeQueue struct {
	mu      sync.Mutex
	entries []QueueEntry
	total   int // 0: len(entries)
	calls   int
	err     error
}

func (q *fakeQueue) Queue(_ context.Context, limit int) ([]QueueEntry, int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.calls++
	if q.err != nil {
		return nil, 0, q.err
	}
	total := q.total
	if total == 0 {
		total = len(q.entries)
	}
	return append([]QueueEntry(nil), q.entries[:min(limit, len(q.entries))]...), total, nil
}

func (q *fakeQueue) set(entries []QueueEntry, total int) {
	q.mu.Lock()
	q.entries, q.total = entries, total
	q.mu.Unlock()
}

func (q *fakeQueue) count() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.calls
}

// waitFor spins until ok, for state set by goroutines the test cannot join.
func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// rig is a Feed installed on a started control server, with a fake clock.
type rig struct {
	f      *Feed
	clk    *fakeClock
	srv    *control.Server
	client *http.Client
	stats  *fakeStats
	queue  *fakeQueue
}

func newRig(t *testing.T) *rig {
	t.Helper()
	dir, err := os.MkdirTemp("", "hd") // short: socket paths are length-limited
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	rt, err := control.Prepare(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	r := &rig{clk: newFakeClock(), stats: &fakeStats{st: control.CacheStats{UsedBytes: 100, Files: 4}}, queue: &fakeQueue{}}
	r.srv, err = control.NewServer(control.Options{
		Runtime: rt, MountPoint: "/m", Stats: r.stats, StatsTTL: -1, Log: quietLog,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.f = New(Options{Clock: r.clk, Log: quietLog})
	if err := r.f.Install(r.srv, Sources{Stats: r.stats, Queue: r.queue}); err != nil {
		t.Fatal(err)
	}
	r.srv.SetState(control.StateMounted)
	if err := r.srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.srv.Shutdown(context.Background()) })
	sock := rt.SocketPath()
	r.client = &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}}}
	return r
}

// emitNow publishes records immediately: emit, then close the window.
func (r *rig) emitNow(path string, kind Kind) {
	r.f.Emit(path, kind)
	r.clk.Advance(coalesceWindow)
}
