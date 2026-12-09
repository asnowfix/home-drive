package desktop

import (
	"context"
	"errors"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
)

func TestBoundedFs_EveryMethodBounded(t *testing.T) {
	ctx := context.Background()
	in := func() *strings.Reader { return strings.NewReader("x") }
	tests := []struct {
		name string
		op   func(r *boundedRig, src rclonefs.Object) error
	}{
		{"NewObject", func(r *boundedRig, _ rclonefs.Object) error { _, err := r.g.NewObject(ctx, "a"); return err }},
		{"List", func(r *boundedRig, _ rclonefs.Object) error { _, err := r.g.List(ctx, ""); return err }},
		{"ListR", func(r *boundedRig, _ rclonefs.Object) error {
			return r.g.ListR(ctx, "", func(rclonefs.DirEntries) error { return nil })
		}},
		{"ListP", func(r *boundedRig, _ rclonefs.Object) error {
			return r.b.ListP(ctx, "", func(rclonefs.DirEntries) error { return nil })
		}},
		{"Mkdir", func(r *boundedRig, _ rclonefs.Object) error { return r.g.Mkdir(ctx, "d") }},
		{"Rmdir", func(r *boundedRig, _ rclonefs.Object) error { return r.g.Rmdir(ctx, "d") }},
		{"Move", func(r *boundedRig, s rclonefs.Object) error { _, err := r.g.Move(ctx, s, "b"); return err }},
		{"Copy", func(r *boundedRig, s rclonefs.Object) error { _, err := r.g.Copy(ctx, s, "b"); return err }},
		{"DirMove", func(r *boundedRig, _ rclonefs.Object) error { return r.g.DirMove(ctx, r.g, "d", "e") }},
		{"Purge", func(r *boundedRig, _ rclonefs.Object) error { return r.g.Purge(ctx, "d") }},
		{"About", func(r *boundedRig, _ rclonefs.Object) error { _, err := r.g.About(ctx); return err }},
		{"CleanUp", func(r *boundedRig, _ rclonefs.Object) error { return r.g.CleanUp(ctx) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newBoundedRig(t)
			r.h.seed("a", "one", t0)
			src, err := r.h.fakeDriveFs.NewObject(ctx, "a")
			if err != nil {
				t.Fatal(err)
			}
			r.h.hang(tc.name)
			r.h.hang("ListP") // List pages through ListP
			ch := r.run(func() error { return tc.op(r, src) })
			r.armed(1)
			r.clk.Advance(rigCallTimeout)
			err = recvErr(t, ch)
			if !errors.Is(err, ErrRemoteTimeout) {
				t.Fatalf("%s hung returned %v, want ErrRemoteTimeout within %s", tc.name, err, rigCallTimeout)
			}
		})
	}
	// Uploads have no deadline of their own: they return as soon as the
	// breaker is open (here, opened by a timed-out lookup). GuardFs.Put
	// fails earlier, at the conflict check's NewObject (a metadata call), so
	// it does not show that an upload never takes the probe slot: BoundedPut
	// calls the boundedFs upload route directly, and so does PutUnchecked.
	uploads := []struct {
		name string
		op   func(r *boundedRig) error
	}{
		{"Put", func(r *boundedRig) error { _, err := r.g.Put(ctx, in(), srcInfo("n", t0)); return err }},
		{"BoundedPut", func(r *boundedRig) error { _, err := r.b.Put(ctx, in(), srcInfo("n", t0)); return err }},
		{"PutUnchecked", func(r *boundedRig) error { _, err := r.b.PutUnchecked(ctx, in(), srcInfo("n", t0)); return err }},
	}
	for _, tc := range uploads {
		t.Run(tc.name+"_BreakerOpen", func(t *testing.T) {
			r := newBoundedRig(t)
			r.h.hangAll = true
			ch := r.run(func() error { _, err := r.g.NewObject(ctx, "a"); return err })
			r.armed(1)
			r.clk.Advance(rigCallTimeout)
			if err := recvErr(t, ch); !errors.Is(err, ErrRemoteTimeout) {
				t.Fatalf("lookup = %v", err)
			}
			if err := recvErr(t, r.run(func() error { return tc.op(r) })); !errors.Is(err, ErrDriveUnreachable) {
				t.Fatalf("%s with the breaker open = %v, want ErrDriveUnreachable", tc.name, err)
			}
		})
	}
}

func TestBoundedFs_UploadNoDeadline(t *testing.T) {
	r := newBoundedRig(t)
	r.h.hang("Put")
	ch := r.run(func() error {
		_, err := r.g.Put(context.Background(), strings.NewReader("x"), srcInfo("n", t0))
		return err
	})
	r.clk.Advance(time.Hour)
	select {
	case err := <-ch:
		t.Fatalf("an upload was cut after an hour: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	r.h.unhang()
	if err := recvErr(t, ch); err != nil {
		t.Fatalf("Put after release = %v", err)
	}
}

func TestBoundedFs_CallerCancelUnwrapped(t *testing.T) {
	r := newBoundedRig(t)
	r.h.hang("Mkdir")
	ctx, cancel := context.WithCancel(context.Background())
	ch := r.run(func() error { return r.g.Mkdir(ctx, "d") })
	r.armed(1)
	cancel()
	err := recvErr(t, ch)
	if err != context.Canceled { //nolint:errorlint // must be the unwrapped value
		t.Fatalf("Mkdir cancelled = %v, want context.Canceled itself", err)
	}
	if r.b.c.health.isOpen() {
		t.Error("the caller's cancellation opened the breaker")
	}
}

func TestBoundedFs_ListProgress(t *testing.T) {
	ctx := context.Background()
	batch := rclonefs.DirEntries{}
	t.Run("batches keep the listing alive", func(t *testing.T) {
		r := newBoundedRig(t)
		step := make(chan struct{})
		r.h.pages = func(_ context.Context, cb rclonefs.ListRCallback) error {
			for range 3 {
				<-step
				if err := cb(batch); err != nil {
					return err
				}
			}
			return nil
		}
		arrived := make(chan struct{}, 3)
		ch := r.run(func() error {
			return r.b.ListP(ctx, "", func(rclonefs.DirEntries) error { arrived <- struct{}{}; return nil })
		})
		r.armed(1)
		for range 3 { // 12 s in all, never 5 s without a batch
			step <- struct{}{}
			<-arrived // the deadline was restarted before the callback ran
			r.clk.Advance(4 * time.Second)
		}
		if got := len(arrived); got != 0 {
			t.Fatalf("%d unread arrivals", got)
		}
		if err := recvErr(t, ch); err != nil {
			t.Fatalf("ListP = %v, want nil", err)
		}
	})
	t.Run("a stall times out and a late batch is not forwarded", func(t *testing.T) {
		r := newBoundedRig(t)
		step, lateErr := make(chan struct{}), make(chan error, 1)
		r.h.pages = func(_ context.Context, cb rclonefs.ListRCallback) error {
			<-step
			lateErr <- cb(batch)
			return nil
		}
		var got int
		ch := r.run(func() error {
			return r.b.ListP(ctx, "", func(rclonefs.DirEntries) error { got++; return nil })
		})
		r.armed(1)
		r.clk.Advance(rigCallTimeout)
		if err := recvErr(t, ch); !errors.Is(err, ErrRemoteTimeout) {
			t.Fatalf("stalled ListP = %v, want ErrRemoteTimeout", err)
		}
		close(step)
		if err := <-lateErr; err == nil {
			t.Error("a late batch was accepted")
		}
		if got != 0 {
			t.Errorf("the consumer got %d batches after the timeout", got)
		}
	})
	t.Run("List uses ListP pages", func(t *testing.T) {
		r := newBoundedRig(t)
		r.h.seed("a", "one", t0)
		e, err := r.g.List(ctx, "")
		if err != nil || len(e) != 1 {
			t.Fatalf("List = %v, %v", e, err)
		}
		// The fake's ListP reads through its own List, which logs second.
		if got := strings.Join(r.h.callLog(), ","); got != "ListP ,List " {
			t.Errorf("calls = %q, want exactly the ListP entry then the fake's List", got)
		}
	})
}

func TestBoundedFs_Features(t *testing.T) {
	r := newBoundedRig(t)
	ft := r.b.Features()
	have := map[string]bool{
		"PutUnchecked": ft.PutUnchecked != nil, "Shutdown": ft.Shutdown != nil, "CleanUp": ft.CleanUp != nil,
		"ListP": ft.ListP != nil, "ListR": ft.ListR != nil, "Move": ft.Move != nil, "Copy": ft.Copy != nil,
		"DirMove": ft.DirMove != nil, "Purge": ft.Purge != nil, "About": ft.About != nil,
		"ChangeNotify": ft.ChangeNotify != nil, "DirCacheFlush": ft.DirCacheFlush != nil,
	}
	for name, ok := range have {
		if !ok {
			t.Errorf("boundedFs lacks feature %s", name)
		}
	}
	var _ rclonefs.PutUncheckeder = r.b
	var _ rclonefs.Shutdowner = r.b
	var _ rclonefs.CleanUpper = r.b
	if _, ok := rclonefs.Fs(r.g).(rclonefs.PutUncheckeder); ok || r.g.Features().PutUnchecked != nil {
		t.Error("GuardFs exposes PutUnchecked: an upload could bypass the guard")
	}
	if r.g.Features().PutStream != nil || r.g.Features().OpenWriterAt != nil {
		t.Error("GuardFs exposes a streaming upload")
	}
	// A remote without a feature is masked out, not forwarded as a stub.
	plain := newBoundedFs(context.Background(), newFakeDriveFs(), remoteOptions{CallTimeout: time.Second, Log: discardLog})
	pf := plain.Features()
	if pf.ListP != nil || pf.ListR != nil || pf.About != nil || pf.CleanUp != nil {
		t.Error("features the remote lacks were exposed")
	}
	if _, err := plain.About(context.Background()); !errors.Is(err, rclonefs.ErrorNotImplemented) {
		t.Errorf("About on a remote without it = %v", err)
	}
}

func TestBoundedFs_Identity(t *testing.T) {
	r := newBoundedRig(t)
	if r.b.Name() != r.h.Name() || r.b.Root() != r.h.Root() || r.b.String() != r.h.String() ||
		r.b.Precision() != r.h.Precision() || r.b.Hashes() != r.h.Hashes() {
		t.Error("boundedFs identity differs from the remote's")
	}
	if rclonefs.ConfigString(r.g) != rclonefs.ConfigString(r.h) {
		t.Errorf("ConfigString %q != %q", rclonefs.ConfigString(r.g), rclonefs.ConfigString(r.h))
	}
}

func TestBoundedFs_Unbounded(t *testing.T) {
	t.Run("no option", func(t *testing.T) {
		f := newFakeDriveFs()
		if g := NewGuardFs(context.Background(), f); g.remote != rclonefs.Fs(f) {
			t.Errorf("g.remote is %T, want the remote itself", g.remote)
		}
	})
	t.Run("call_timeout 0 has no deadline but the breaker", func(t *testing.T) {
		clk := newRemoteFakeClock()
		h := newHangDrive()
		g := NewGuardFs(context.Background(), h, withBounds(remoteOptions{Clock: clk, Log: discardLog}))
		b, ok := g.remote.(*boundedFs)
		if !ok {
			t.Fatalf("g.remote is %T, want *boundedFs", g.remote)
		}
		h.hang("Mkdir")
		ch := make(chan error, 1)
		go func() { ch <- g.Mkdir(context.Background(), "d") }()
		clk.Advance(time.Hour)
		select {
		case err := <-ch:
			t.Fatalf("a call without deadline returned after an hour: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		h.unhang()
		if err := recvErr(t, ch); err != nil {
			t.Fatal(err)
		}
		h.fail("Mkdir", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED})
		_ = g.Mkdir(context.Background(), "e")
		if !b.c.health.isOpen() {
			t.Error("the breaker did not run with call_timeout 0")
		}
	})
}

func TestBoundedFs_PassThrough(t *testing.T) {
	r := newBoundedRig(t)
	ctx, poll := context.Background(), make(chan time.Duration)
	seen := make(chan string, 1)
	r.g.ChangeNotify(ctx, func(p string, _ rclonefs.EntryType) { seen <- p }, poll)
	waitFor(t, "ChangeNotify to reach the remote", func() bool {
		r.h.mu.Lock()
		defer r.h.mu.Unlock()
		return r.h.notifyFn != nil
	})
	r.h.notifyFn("x", rclonefs.EntryObject)
	if got := recvStr(t, seen); got != "x" {
		t.Errorf("a change did not reach the VFS callback: %q", got)
	}
	r.h.mu.Lock()
	r.h.hangAll = true // local calls must not wait on the remote
	r.h.mu.Unlock()
	if err := r.b.Shutdown(ctx); err != nil {
		t.Errorf("Shutdown = %v", err)
	}
	r.b.DirCacheFlush()
	plain := newBoundedFs(ctx, newFakeDriveFs(), remoteOptions{CallTimeout: time.Second, Log: discardLog})
	plain.ChangeNotify(ctx, nil, poll) // a remote without it: no-op
	if err := plain.Shutdown(ctx); err != nil {
		t.Errorf("Shutdown on a remote without it = %v", err)
	}
}

func recvStr(t *testing.T, ch <-chan string) string {
	t.Helper()
	select {
	case s := <-ch:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("nothing received")
		return ""
	}
}

func TestBoundedFs_PassesDriveErrors(t *testing.T) {
	r := newBoundedRig(t)
	if _, err := r.g.NewObject(context.Background(), "missing"); !errors.Is(err, rclonefs.ErrorObjectNotFound) {
		t.Fatalf("NewObject missing = %v, want ErrorObjectNotFound untouched", err)
	}
	boom := errors.New("drive said no")
	r.h.fail("Mkdir", boom)
	if err := r.g.Mkdir(context.Background(), "d"); !errors.Is(err, boom) {
		t.Fatalf("Mkdir = %v, want the remote's error", err)
	}
}
