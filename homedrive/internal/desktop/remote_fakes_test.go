package desktop

import (
	"context"
	"io"
	"log/slog"
	"runtime"
	"sync"
	"testing"
	"time"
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
