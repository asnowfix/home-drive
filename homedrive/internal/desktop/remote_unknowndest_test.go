package desktop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
)

func TestSentinel_NotCanceledNotFsError(t *testing.T) {
	r := newBoundedRig(t)
	r.h.hangAll = true
	ch := r.run(func() error { _, err := r.g.NewObject(context.Background(), "a"); return err })
	r.armed(1)
	r.clk.Advance(rigCallTimeout)
	timeout := recvErr(t, ch)
	unreachable := recvErr(t, r.run(func() error { return r.g.Mkdir(context.Background(), "d") }))
	mapped := []error{
		context.Canceled, rclonefs.ErrorObjectNotFound, rclonefs.ErrorDirNotFound, rclonefs.ErrorDirExists,
		rclonefs.ErrorPermissionDenied, rclonefs.ErrorNotImplemented, rclonefs.ErrorCantMove,
	}
	tests := []struct {
		name     string
		err      error
		sentinel error
	}{
		{"timeout", timeout, ErrRemoteTimeout},
		{"unreachable", unreachable, ErrDriveUnreachable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if !errors.Is(tc.err, tc.sentinel) {
				t.Fatalf("err = %v, want %v", tc.err, tc.sentinel)
			}
			for _, m := range mapped {
				if errors.Is(tc.err, m) {
					t.Errorf("%v wraps %v: mount2 would not map it to EIO", tc.err, m)
				}
			}
			// What mount2's translateError looks at first: the innermost error.
			if c := mount2Cause(tc.err); c != tc.sentinel { //nolint:errorlint // identity wanted
				t.Errorf("mount2 sees %v, want the bare sentinel %v", c, tc.sentinel)
			}
		})
	}
}

// timeoutLookup makes NewObject(p) time out, then lets the remote answer again
// and closes the breaker with a successful call, so only the unknown-
// destination set can refuse a Move.
func (r *boundedRig) timeoutLookup(p string) {
	r.t.Helper()
	r.h.hang("NewObject")
	ch := r.run(func() error { _, err := r.g.NewObject(context.Background(), p); return err })
	r.armed(1)
	r.clk.Advance(rigCallTimeout)
	if err := recvErr(r.t, ch); !errors.Is(err, ErrRemoteTimeout) {
		r.t.Fatalf("lookup = %v, want a timeout", err)
	}
	r.h.unhang()
	waitFor(r.t, "abandoned lookup to end", func() bool { return r.b.c.Abandoned() == 0 })
	r.clk.Advance(rigProbeInterval)
	if err := r.g.Mkdir(context.Background(), "probe"); err != nil {
		r.t.Fatalf("probe = %v", err)
	}
}

func (r *boundedRig) moveTo(p string) error {
	r.t.Helper()
	src, err := r.h.fakeDriveFs.NewObject(context.Background(), "src")
	if err != nil {
		r.t.Fatal(err)
	}
	_, err = r.g.Move(context.Background(), src, p)
	return err
}

func TestUnknownDest_RefusesMoveAndCopy(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		op   func(r *boundedRig, p string) error
	}{
		{"Move", func(r *boundedRig, p string) error { return r.moveTo(p) }},
		{"Copy", func(r *boundedRig, p string) error {
			src, _ := r.h.fakeDriveFs.NewObject(ctx, "src")
			_, err := r.g.Copy(ctx, src, p)
			return err
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newBoundedRig(t)
			r.h.seed("src", "one", t0)
			r.h.seed("dst", "old", t0)
			r.timeoutLookup("dst")
			err := tc.op(r, "dst")
			if !errors.Is(err, ErrDriveUnreachable) || !strings.Contains(err.Error(), "destination lookup") {
				t.Fatalf("%s to an unknown destination = %v, want the refusal", tc.name, err)
			}
			if got := strings.Join(r.h.callLog(), ","); strings.Contains(got, tc.name+" ") {
				t.Errorf("%s reached the remote: %s", tc.name, got)
			}
			if err := tc.op(r, "other"); err != nil {
				t.Errorf("%s to another path = %v", tc.name, err)
			}
		})
	}
}

func TestUnknownDest_Expires(t *testing.T) {
	r := newBoundedRig(t)
	r.h.seed("src", "one", t0)
	r.timeoutLookup("dst") // at t=5 s; the Mkdir probe ran at t=7 s
	r.clk.Advance(2*rigCallTimeout - rigProbeInterval - time.Millisecond)
	if err := r.moveTo("dst"); err == nil {
		t.Fatal("refusal ended before 2 x call_timeout")
	}
	r.clk.Advance(time.Millisecond)
	if err := r.moveTo("dst"); err != nil {
		t.Fatalf("Move after 2 x call_timeout = %v", err)
	}
}

func TestUnknownDest_ClearedByLookup(t *testing.T) {
	tests := []struct {
		name string
		seed bool // the destination exists
	}{
		{"found", true},
		{"not found", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newBoundedRig(t)
			r.h.seed("src", "one", t0)
			if tc.seed {
				r.h.seed("dst", "old", t0)
			}
			r.timeoutLookup("dst")
			if _, err := r.g.NewObject(context.Background(), "dst"); err != nil && !errors.Is(err, rclonefs.ErrorObjectNotFound) {
				t.Fatalf("lookup = %v", err)
			}
			if err := r.moveTo("dst"); err != nil {
				t.Fatalf("Move after a successful lookup = %v", err)
			}
		})
	}
}

func TestUnknownDest_NotAddedByOtherErrors(t *testing.T) {
	ctx := context.Background()
	t.Run("caller cancel", func(t *testing.T) {
		r := newBoundedRig(t)
		r.h.seed("src", "one", t0)
		r.h.hang("NewObject")
		cctx, cancel := context.WithCancel(ctx)
		ch := r.run(func() error { _, err := r.g.NewObject(cctx, "dst"); return err })
		r.armed(1)
		cancel()
		if err := recvErr(t, ch); !errors.Is(err, context.Canceled) {
			t.Fatalf("lookup = %v", err)
		}
		if r.b.unknown.blocked("dst") {
			t.Error("a cancelled lookup made the destination unknown")
		}
	})
	t.Run("drive error", func(t *testing.T) {
		r := newBoundedRig(t)
		r.h.fail("NewObject", errors.New("drive said no"))
		_, _ = r.g.NewObject(ctx, "dst")
		if r.b.unknown.blocked("dst") {
			t.Error("a Drive error made the destination unknown")
		}
	})
}

func TestUnknownDest_Cap(t *testing.T) {
	clk := newRemoteFakeClock()
	u := newUnknownDests(clk, time.Hour)
	for i := range maxUnknownDests + 1 {
		u.add(fmt.Sprintf("p%d", i))
		clk.Advance(time.Second)
	}
	if u.blocked("p0") {
		t.Error("the oldest entry was kept past the cap")
	}
	for i := 1; i <= maxUnknownDests; i++ {
		if !u.blocked(fmt.Sprintf("p%d", i)) {
			t.Fatalf("p%d was dropped, only the oldest should be", i)
		}
	}
	if n := len(u.m); n != maxUnknownDests {
		t.Errorf("%d entries, want the cap %d", n, maxUnknownDests)
	}
}
