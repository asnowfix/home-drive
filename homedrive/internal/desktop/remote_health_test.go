package desktop

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func failWith(err error) func(context.Context) error {
	return func(context.Context) error { return err }
}

// open drives the rig's breaker open with one refused call.
func (r *remoteRig) open(t *testing.T) {
	t.Helper()
	if err := r.c.call(context.Background(), opMeta, "p", rigCallTimeout, failWith(syscall.ECONNREFUSED)); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("seed call: %v", err)
	}
	if !r.c.health.isOpen() {
		t.Fatal("breaker did not open")
	}
}

func TestBreaker_OpensOnUnreachableOnly(t *testing.T) {
	tests := []struct {
		name     string
		err      error
		wantOpen bool
	}{
		{"refused", syscall.ECONNREFUSED, true},
		{"dns-like timeout", timeoutNetErr{}, true},
		{"google 403", &apiErr{403}, false},
		{"google 404", &apiErr{404}, false},
		{"google 500", &apiErr{500}, false},
		{"canceled", context.Canceled, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRemoteRig(t, nil)
			_ = r.c.call(context.Background(), opMeta, "p", rigCallTimeout, failWith(tt.err))
			if got := r.c.health.isOpen(); got != tt.wantOpen {
				t.Fatalf("open = %v, want %v", got, tt.wantOpen)
			}
		})
	}
}

func TestBreaker_FailsFastWithOneProbePerInterval(t *testing.T) {
	r := newRemoteRig(t, nil)
	r.open(t)
	var started atomic.Int32
	count := func(context.Context) error { started.Add(1); return nil }

	// Within the interval since opening: nothing goes through.
	if err := r.c.call(context.Background(), opMeta, "p", rigCallTimeout, count); !errors.Is(err, ErrDriveUnreachable) || started.Load() != 0 {
		t.Fatalf("err = %v, started = %d; want fail fast", err, started.Load())
	}
	r.clk.Advance(rigProbeInterval)

	// One probe goes through; while it runs the others fail fast.
	release := make(chan struct{})
	probe := r.start(context.Background(), opMeta, hang(release))
	waitFor(t, "probe to start", func() bool { return r.clk.Pending() >= 1 })
	if err := r.c.call(context.Background(), opMeta, "p", rigCallTimeout, count); !errors.Is(err, ErrDriveUnreachable) {
		t.Fatalf("second call while probing: %v", err)
	}
	r.finish(t, release)
	if err := recvErr(t, probe); err != nil {
		t.Fatalf("probe: %v", err)
	}
	// The probe succeeded: the breaker is closed and calls flow again.
	if err := r.c.call(context.Background(), opMeta, "p", rigCallTimeout, count); err != nil || started.Load() != 1 {
		t.Fatalf("after recovery: err = %v, started = %d", err, started.Load())
	}
	if got := r.Changes(); len(got) != 2 || got[0] || !got[1] {
		t.Fatalf("changes = %v, want [false true] (one per flip, not per call)", got)
	}
}

func TestBreaker_FailedProbeKeepsItOpenUntilNextInterval(t *testing.T) {
	r := newRemoteRig(t, nil)
	r.open(t)
	r.clk.Advance(rigProbeInterval)
	if err := r.c.call(context.Background(), opMeta, "p", rigCallTimeout, failWith(syscall.ECONNREFUSED)); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("probe: %v", err)
	}
	if err := r.c.call(context.Background(), opMeta, "p", rigCallTimeout, failWith(nil)); !errors.Is(err, ErrDriveUnreachable) {
		t.Fatalf("right after a failed probe: %v", err)
	}
	r.clk.Advance(rigProbeInterval)
	if err := r.c.call(context.Background(), opMeta, "p", rigCallTimeout, failWith(nil)); err != nil {
		t.Fatalf("next probe: %v", err)
	}
}

func TestBreaker_ProbeSlotReleasedAtCallTimeout(t *testing.T) {
	// A listing probe whose deadline keeps being pushed back by batches must
	// still free the slot after call_timeout, whatever the call does.
	for _, class := range []opKind{opMeta, opList, opDownload} {
		t.Run(string(class), func(t *testing.T) {
			r := newRemoteRig(t, nil)
			r.open(t)
			r.clk.Advance(rigProbeInterval)
			release := make(chan struct{})
			batch := make(chan struct{})
			progressed := make(chan struct{})
			ch := make(chan error, 1)
			go func() {
				ch <- r.c.call(context.Background(), class, "p", rigCallTimeout, func(ctx context.Context) error {
					<-batch
					progress(ctx) // keeps a listing alive past call_timeout
					close(progressed)
					<-release
					return nil
				})
			}()
			waitFor(t, "probe to start", func() bool { return r.clk.Pending() == 2 }) // deadline + slot timers
			r.clk.Advance(rigCallTimeout - time.Second)
			close(batch)
			<-progressed
			r.clk.Advance(time.Second) // call_timeout since the probe began: the slot is free
			var started atomic.Int32
			err := r.c.call(context.Background(), opMeta, "p", rigCallTimeout, func(context.Context) error { started.Add(1); return nil })
			if err != nil || started.Load() != 1 {
				t.Fatalf("second probe after call_timeout: err = %v, started = %d", err, started.Load())
			}
			r.finish(t, release)
			if err := <-ch; err != nil {
				t.Fatalf("probe call: %v", err)
			}
		})
	}
}

func TestBreaker_UploadNeverTakesTheProbeSlot(t *testing.T) {
	r := newRemoteRig(t, nil)
	// A long upload runs while the breaker is closed.
	release := make(chan struct{})
	up := make(chan error, 1)
	started := make(chan struct{})
	go func() {
		up <- r.c.call(context.Background(), opUpload, "p", 0, func(context.Context) error { close(started); <-release; return nil })
	}()
	<-started
	r.open(t)
	r.clk.Advance(rigProbeInterval)
	// The slot is free despite the running upload: a metadata call probes.
	if err := r.c.call(context.Background(), opMeta, "p", rigCallTimeout, failWith(nil)); err != nil {
		t.Fatalf("probe while an upload runs: %v", err)
	}
	r.finish(t, release)
	if err := recvErr(t, up); err != nil {
		t.Fatalf("upload: %v", err)
	}
}

func TestBreaker_UploadProbesWithLookup(t *testing.T) {
	tests := []struct {
		name        string
		lookup      func(context.Context, string) error
		wantRun     bool
		wantUnreach bool
	}{
		{"lookup answers not-found", func(context.Context, string) error { return &apiErr{404} }, true, false},
		{"lookup ok", func(context.Context, string) error { return nil }, true, false},
		{"lookup refused", func(context.Context, string) error { return syscall.ECONNREFUSED }, false, true},
		{"no lookup configured", nil, false, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRemoteRig(t, func(o *remoteOptions) { o.Lookup = tt.lookup })
			r.open(t)
			r.clk.Advance(rigProbeInterval)
			var ran atomic.Int32
			err := r.c.call(context.Background(), opUpload, "p", 0, func(context.Context) error { ran.Add(1); return nil })
			if (ran.Load() == 1) != tt.wantRun || errors.Is(err, ErrDriveUnreachable) != tt.wantUnreach {
				t.Fatalf("err = %v, ran = %d; want run=%v unreachable=%v", err, ran.Load(), tt.wantRun, tt.wantUnreach)
			}
		})
	}
}

func TestBreaker_UploadFailsFastBeforeTheProbeInterval(t *testing.T) {
	var looked atomic.Int32
	r := newRemoteRig(t, func(o *remoteOptions) {
		o.Lookup = func(context.Context, string) error { looked.Add(1); return nil }
	})
	r.open(t)
	var ran atomic.Int32
	err := r.c.call(context.Background(), opUpload, "p", 0, func(context.Context) error { ran.Add(1); return nil })
	if !errors.Is(err, ErrDriveUnreachable) || looked.Load() != 0 || ran.Load() != 0 {
		t.Fatalf("err = %v, lookups = %d, runs = %d", err, looked.Load(), ran.Load())
	}
}

func TestBreaker_UploadProbeTimesOutAndFreesTheSlot(t *testing.T) {
	release := make(chan struct{})
	r := newRemoteRig(t, func(o *remoteOptions) {
		o.Lookup = func(context.Context, string) error { <-release; return nil }
	})
	r.open(t)
	r.clk.Advance(rigProbeInterval)
	var ran atomic.Int32
	ch := make(chan error, 1)
	go func() {
		ch <- r.c.call(context.Background(), opUpload, "p", 0, func(context.Context) error { ran.Add(1); return nil })
	}()
	waitFor(t, "lookup probe", func() bool { return r.clk.Pending() == 2 })
	r.clk.Advance(rigCallTimeout)
	if err := recvErr(t, ch); !errors.Is(err, ErrDriveUnreachable) || ran.Load() != 0 {
		t.Fatalf("err = %v, ran = %d; want ErrDriveUnreachable and the upload not started", err, ran.Load())
	}
	r.finish(t, release)
}

func TestBreaker_ClosesOnLateSuccess(t *testing.T) {
	r := newRemoteRig(t, nil)
	release := make(chan struct{})
	ch := r.start(context.Background(), opMeta, hang(release))
	waitFor(t, "deadline timer", func() bool { return r.clk.Pending() == 1 })
	r.clk.Advance(rigCallTimeout)
	if err := recvErr(t, ch); !errors.Is(err, ErrRemoteTimeout) {
		t.Fatalf("got %v", err)
	}
	if !r.c.health.isOpen() {
		t.Fatal("a timeout with no earlier answer must open the breaker")
	}
	r.finish(t, release) // the abandoned call completes after all
	waitFor(t, "breaker to close", func() bool { return !r.c.health.isOpen() })
}

func TestBreaker_TimeoutAfterRecentReachableResultStaysClosed(t *testing.T) {
	tests := []struct {
		name     string
		okAt     time.Duration // when the reachable result came back; call starts at t=0
		wantOpen bool
	}{
		{"answer 2s before the timeout", 3 * time.Second, false},
		{"answer exactly call_timeout before", 0, true},
		{"no answer at all", -1, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newRemoteRig(t, nil)
			release := make(chan struct{})
			ch := r.start(context.Background(), opMeta, hang(release))
			waitFor(t, "deadline timer", func() bool { return r.clk.Pending() == 1 })
			if tt.okAt >= 0 {
				r.clk.Advance(tt.okAt)
				if err := r.c.call(context.Background(), opMeta, "p", rigCallTimeout, failWith(&apiErr{404})); err != nil && !errors.As(err, new(*apiErr)) {
					t.Fatal(err)
				}
			}
			r.clk.Advance(rigCallTimeout - tt.okAt)
			if err := recvErr(t, ch); !errors.Is(err, ErrRemoteTimeout) {
				t.Fatalf("got %v, want a timeout", err)
			}
			if got := r.c.health.isOpen(); got != tt.wantOpen {
				t.Fatalf("open = %v, want %v", got, tt.wantOpen)
			}
			r.finish(t, release)
		})
	}
}

func TestBreaker_ReachabilityState(t *testing.T) {
	r := newRemoteRig(t, nil)
	if reach, ok, bad := r.c.health.Reachability(); reach != nil || !ok.IsZero() || !bad.IsZero() {
		t.Fatalf("before any call: %v %v %v, want unknown", reach, ok, bad)
	}
	_ = r.c.call(context.Background(), opMeta, "p", rigCallTimeout, failWith(nil))
	okAt := r.clk.Now()
	r.clk.Advance(time.Minute)
	r.open(t)
	reach, ok, bad := r.c.health.Reachability()
	if reach == nil || *reach || !ok.Equal(okAt) || !bad.Equal(r.clk.Now()) {
		t.Fatalf("after outage: reach=%v lastOK=%v lastError=%v", reach, ok, bad)
	}
	if got := r.Changes(); len(got) != 2 || !got[0] || got[1] {
		t.Fatalf("changes = %v, want [true false]", got)
	}
}

func TestBreaker_CallerCancelNeverMovesState(t *testing.T) {
	r := newRemoteRig(t, nil)
	r.open(t)
	r.clk.Advance(rigProbeInterval)
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	ch := r.start(ctx, opMeta, hang(release))
	waitFor(t, "probe to start", func() bool { return r.clk.Pending() == 2 })
	cancel()
	if err := recvErr(t, ch); err != context.Canceled { //nolint:errorlint // must be unwrapped
		t.Fatalf("got %v", err)
	}
	if !r.c.health.isOpen() {
		t.Fatal("a cancelled probe closed the breaker")
	}
	r.finish(t, release)
}

func TestBreaker_LateUnreachableResultIsStale(t *testing.T) {
	r := newRemoteRig(t, nil)
	release := make(chan struct{})
	var ended atomic.Bool
	ch := r.start(context.Background(), opMeta, func(context.Context) error {
		<-release
		ended.Store(true)
		return syscall.ECONNREFUSED
	})
	waitFor(t, "deadline timer", func() bool { return r.clk.Pending() == 1 })
	r.clk.Advance(rigCallTimeout) // A times out and opens the breaker
	if err := recvErr(t, ch); !errors.Is(err, ErrRemoteTimeout) {
		t.Fatalf("got %v", err)
	}
	r.clk.Advance(rigProbeInterval)
	if err := r.c.call(context.Background(), opMeta, "p", rigCallTimeout, failWith(nil)); err != nil {
		t.Fatalf("probe: %v", err) // closes the breaker
	}
	r.clk.Advance(time.Second)
	r.finish(t, release) // A's late refusal started before the probe's answer
	waitFor(t, "late result", func() bool { return ended.Load() })
	time.Sleep(20 * time.Millisecond)
	if r.c.health.isOpen() {
		t.Fatal("a stale late failure reopened the breaker")
	}
}

func TestBreaker_OnChangeIsSerializedInStateOrder(t *testing.T) {
	r := newRemoteRig(t, nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				r.c.health.observe(classReachable, false, "x", time.Time{})
				r.c.health.observe(classUnreachable, false, "x", time.Time{})
			}
		}()
	}
	wg.Wait()
	got := r.Changes()
	if len(got) == 0 {
		t.Fatal("no callbacks")
	}
	for i := 1; i < len(got); i++ {
		if got[i] == got[i-1] {
			t.Fatalf("callbacks duplicated or out of order at %d: %v", i, got[i-1:i+1])
		}
	}
	if reach, _, _ := r.c.health.Reachability(); reach == nil || got[len(got)-1] != *reach {
		t.Fatalf("last callback %v disagrees with state %v", got[len(got)-1], reach)
	}
}
