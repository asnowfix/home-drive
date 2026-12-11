package desktop

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestBoundedCall_Success(t *testing.T) {
	r := newRemoteRig(t, nil)
	v, err := callValue(r.c, context.Background(), opMeta, "p", rigCallTimeout,
		func(context.Context) (int, error) { return 7, nil }, nil)
	if err != nil || v != 7 {
		t.Fatalf("got %d, %v", v, err)
	}
	if reach, _, _ := r.c.health.Reachability(); reach == nil || !*reach {
		t.Fatalf("reachable = %v, want true", reach)
	}
}

func TestBoundedCall_InnerErrorPassesThrough(t *testing.T) {
	r := newRemoteRig(t, nil)
	want := &apiErr{404}
	err := r.c.call(context.Background(), opMeta, "p", rigCallTimeout,
		func(context.Context) error { return want })
	if !errors.Is(err, want) {
		t.Fatalf("got %v, want the inner error unchanged", err)
	}
}

func TestBoundedCall_TimesOutExactlyAtDeadline(t *testing.T) {
	base := goroutineCount()
	r := newRemoteRig(t, nil)
	release := make(chan struct{})
	ch := r.start(context.Background(), opMeta, hang(release))
	waitFor(t, "deadline timer", func() bool { return r.clk.Pending() == 1 })

	r.clk.Advance(rigCallTimeout - time.Millisecond)
	select {
	case err := <-ch:
		t.Fatalf("returned before the deadline: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	r.clk.Advance(time.Millisecond)
	err := recvErr(t, ch)
	if !errors.Is(err, ErrRemoteTimeout) || errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want ErrRemoteTimeout and not Canceled", err)
	}
	if got := r.c.Abandoned(); got != 1 {
		t.Fatalf("abandoned = %d, want 1", got)
	}
	close(release)
	waitFor(t, "abandoned count to drop", func() bool { return r.c.Abandoned() == 0 })
	settleGoroutines(t, base)
}

func TestBoundedCall_CallerCancelReturnsCtxErrUnwrapped(t *testing.T) {
	tests := []struct {
		name   string
		mkCtx  func() (context.Context, context.CancelFunc)
		want   error
		cancel bool
	}{
		{"canceled", func() (context.Context, context.CancelFunc) { return context.WithCancel(context.Background()) }, context.Canceled, true},
		{"deadline", func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(context.Background(), time.Now().Add(30*time.Millisecond))
		}, context.DeadlineExceeded, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			base := goroutineCount()
			r := newRemoteRig(t, nil)
			ctx, cancel := tt.mkCtx()
			defer cancel()
			release := make(chan struct{})
			ch := r.start(ctx, opMeta, hang(release))
			if tt.cancel {
				waitFor(t, "call to start", func() bool { return r.clk.Pending() == 1 })
				cancel()
			}
			if err := recvErr(t, ch); err != tt.want { //nolint:errorlint // must be the unwrapped value
				t.Fatalf("got %v, want %v unwrapped", err, tt.want)
			}
			if reach, _, _ := r.c.health.Reachability(); reach != nil {
				t.Fatalf("caller cancel changed reachability to %v", *reach)
			}
			close(release)
			waitFor(t, "abandoned count to drop", func() bool { return r.c.Abandoned() == 0 })
			settleGoroutines(t, base)
		})
	}
}

func TestBoundedCall_CancelledCtxErrorFromInnerIsUnwrapped(t *testing.T) {
	r := newRemoteRig(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	err := r.c.call(ctx, opMeta, "p", rigCallTimeout, func(ictx context.Context) error {
		cancel()
		<-ictx.Done()
		return errors.Join(errors.New("wrapped"), ictx.Err())
	})
	if err != context.Canceled { //nolint:errorlint // must be the unwrapped value
		t.Fatalf("got %v, want context.Canceled unwrapped", err)
	}
}

func TestBoundedCall_AbandonedCapRefusesWithoutStartingGoroutine(t *testing.T) {
	base := goroutineCount()
	r := newRemoteRig(t, func(o *remoteOptions) { o.MaxAbandoned = 2 })
	release := make(chan struct{})
	for i := 0; i < 2; i++ {
		// Each call is cancelled by the caller: neutral, so the breaker stays
		// closed and the cap alone refuses the third.
		ctx, cancel := context.WithCancel(context.Background())
		ch := r.start(ctx, opMeta, hang(release))
		waitFor(t, "call to start", func() bool { return r.clk.Pending() >= 1 })
		cancel()
		_ = recvErr(t, ch)
	}
	if got := r.c.Abandoned(); got != 2 {
		t.Fatalf("abandoned = %d, want 2", got)
	}
	var started atomic.Int32
	err := r.c.call(context.Background(), opMeta, "p", rigCallTimeout,
		func(context.Context) error { started.Add(1); return nil })
	if !errors.Is(err, ErrDriveUnreachable) || started.Load() != 0 {
		t.Fatalf("err = %v, started = %d; want ErrDriveUnreachable and no start", err, started.Load())
	}
	close(release)
	waitFor(t, "abandoned count to drop", func() bool { return r.c.Abandoned() == 0 })
	if err := r.c.call(context.Background(), opMeta, "p", rigCallTimeout,
		func(context.Context) error { return nil }); err != nil {
		t.Fatalf("after the abandoned calls ended: %v", err)
	}
	settleGoroutines(t, base)
}

func TestBoundedCall_LateSuccessIsDiscarded(t *testing.T) {
	r := newRemoteRig(t, nil)
	release := make(chan struct{})
	discarded := make(chan int, 1)
	type res struct {
		v   int
		err error
	}
	ch := make(chan res, 1)
	go func() {
		v, err := callValue(r.c, context.Background(), opDownload, "p", rigCallTimeout,
			func(context.Context) (int, error) { <-release; return 42, nil },
			func(v int) { discarded <- v })
		ch <- res{v, err}
	}()
	waitFor(t, "deadline timer", func() bool { return r.clk.Pending() == 1 })
	r.clk.Advance(rigCallTimeout)
	if got := <-ch; !errors.Is(got.err, ErrRemoteTimeout) || got.v != 0 {
		t.Fatalf("got %+v, want a timeout and no value", got)
	}
	close(release)
	select {
	case v := <-discarded:
		if v != 42 {
			t.Fatalf("discarded %d, want 42", v)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("late result was not handed to discard")
	}
	// The late success is a reachable-class result: the call did get an answer.
	waitFor(t, "late success to be recorded", func() bool {
		reach, _, _ := r.c.health.Reachability()
		return reach != nil && *reach
	})
}

func TestBoundedCall_LateErrorIsNotDiscarded(t *testing.T) {
	r := newRemoteRig(t, nil)
	release := make(chan struct{})
	var discards atomic.Int32
	go func() {
		_, _ = callValue(r.c, context.Background(), opDownload, "p", rigCallTimeout,
			func(context.Context) (int, error) { <-release; return 0, syscall.ECONNREFUSED },
			func(int) { discards.Add(1) })
	}()
	waitFor(t, "deadline timer", func() bool { return r.clk.Pending() == 1 })
	r.clk.Advance(rigCallTimeout)
	waitFor(t, "abandonment", func() bool { return r.c.Abandoned() == 1 })
	close(release)
	waitFor(t, "abandoned count to drop", func() bool { return r.c.Abandoned() == 0 })
	if discards.Load() != 0 {
		t.Fatal("discard called for a failed call")
	}
}

func TestBoundedCall_ProgressRestartsTheDeadline(t *testing.T) {
	r := newRemoteRig(t, nil)
	batch := make(chan struct{})
	progressed := make(chan struct{})
	release := make(chan struct{})
	ch := r.start(context.Background(), opList, func(ctx context.Context) error {
		<-batch
		progress(ctx)
		close(progressed)
		<-release
		return nil
	})
	waitFor(t, "deadline timer", func() bool { return r.clk.Pending() == 1 })
	r.clk.Advance(4 * time.Second)
	close(batch) // a batch arrives at t=4s: the deadline moves to t=9s
	<-progressed
	r.clk.Advance(rigCallTimeout - time.Second) // t=8s: the original timer fires, the call re-arms
	select {
	case err := <-ch:
		t.Fatalf("returned at t=8s despite progress at t=4s: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	waitFor(t, "re-armed timer", func() bool { return r.clk.Pending() == 1 })
	r.clk.Advance(time.Second) // t=9s: the deadline falls due
	if err := recvErr(t, ch); !errors.Is(err, ErrRemoteTimeout) {
		t.Fatalf("got %v, want a timeout at t=9s", err)
	}
	r.finish(t, release)
}

func TestBoundedCall_ProgressIgnoredWithoutACall(t *testing.T) {
	progress(context.Background()) // must not panic
}

func TestBoundedCall_NoGoroutineLeak(t *testing.T) {
	base := goroutineCount()
	r := newRemoteRig(t, nil)
	release := make(chan struct{})
	for i := 0; i < 5; i++ {
		ch := r.start(context.Background(), opMeta, hang(release))
		waitFor(t, "deadline timer", func() bool { return r.clk.Pending() >= 1 })
		r.clk.Advance(rigCallTimeout)
		_ = recvErr(t, ch)
		r.clk.Advance(rigProbeInterval) // let the breaker admit the next probe
	}
	close(release)
	waitFor(t, "abandoned count to drop", func() bool { return r.c.Abandoned() == 0 })
	settleGoroutines(t, base)
}

// ctxProbe is a ReadCloser that records Close.
type ctxProbe struct{ closed atomic.Int32 }

func (p *ctxProbe) Read([]byte) (int, error) { return 0, io.EOF }
func (p *ctxProbe) Close() error             { p.closed.Add(1); return nil }

func TestBoundedCall_OpenCtxLivesUntilClose(t *testing.T) {
	r := newRemoteRig(t, nil)
	var inner context.Context
	rc, err := callOpen(r.c, context.Background(), "p", rigCallTimeout, func(ctx context.Context) (io.ReadCloser, error) {
		inner = ctx
		return &ctxProbe{}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if inner.Err() != nil {
		t.Fatalf("inner ctx ended before Close: %v", inner.Err())
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if inner.Err() == nil {
		t.Fatal("Close did not cancel the inner ctx")
	}
}

func TestBoundedCall_OpenFailureCancelsInnerCtx(t *testing.T) {
	r := newRemoteRig(t, nil)
	var inner context.Context
	_, err := callOpen(r.c, context.Background(), "p", rigCallTimeout, func(ctx context.Context) (io.ReadCloser, error) {
		inner = ctx
		return nil, &apiErr{404}
	})
	if err == nil || inner.Err() == nil {
		t.Fatalf("err = %v, inner ctx err = %v; want a failure and a cancelled ctx", err, inner.Err())
	}
}

func TestBoundedCall_LateOpenIsClosed(t *testing.T) {
	r := newRemoteRig(t, nil)
	release := make(chan struct{})
	p := &ctxProbe{}
	ch := make(chan error, 1)
	go func() {
		_, err := callOpen(r.c, context.Background(), "p", rigCallTimeout, func(context.Context) (io.ReadCloser, error) {
			<-release
			return p, nil
		})
		ch <- err
	}()
	waitFor(t, "deadline timer", func() bool { return r.clk.Pending() == 1 })
	r.clk.Advance(rigCallTimeout)
	if err := recvErr(t, ch); !errors.Is(err, ErrRemoteTimeout) {
		t.Fatalf("got %v", err)
	}
	r.finish(t, release)
	waitFor(t, "late ReadCloser to be closed", func() bool { return p.closed.Load() == 1 })
}

func TestBoundedCall_CallTimeoutZeroMeansNoDeadline(t *testing.T) {
	r := newRemoteRig(t, func(o *remoteOptions) { o.CallTimeout = 0 })
	r.open(t)
	r.clk.Advance(rigProbeInterval)
	release := make(chan struct{})
	ch := make(chan error, 1)
	go func() { ch <- r.c.call(context.Background(), opMeta, "p", 0, hang(release)) }()
	waitFor(t, "probe slot timer", func() bool { return r.clk.Pending() == 1 })
	// The slot comes back after one probe interval even though the call has
	// no deadline, so the mount can recover while that call hangs.
	r.clk.Advance(rigProbeInterval)
	if err := r.c.call(context.Background(), opMeta, "p", 0, failWith(nil)); err != nil {
		t.Fatalf("probe after the slot hold: %v", err)
	}
	close(release)
	if err := recvErr(t, ch); err != nil {
		t.Fatal(err)
	}
}
