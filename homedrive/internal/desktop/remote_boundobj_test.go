package desktop

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

// objectRig is a boundedRig with one object "a" fetched through the guard
// (so it is a guardObject over a boundedObject, as the VFS sees it).
func objectRig(t *testing.T) (*boundedRig, rclonefs.Object) {
	t.Helper()
	r := newBoundedRig(t)
	r.h.seed("a", "one", t0)
	o, err := r.g.NewObject(context.Background(), "a")
	if err != nil {
		t.Fatal(err)
	}
	return r, o
}

// The fs.Object half of design section 10's EveryMethodBounded: with each
// object call hanging, Open, SetModTime and Remove return ErrRemoteTimeout
// within the class bound.
func TestBoundedObject_EveryMethodBounded(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		op   func(o rclonefs.Object) error
	}{
		{"Open", func(o rclonefs.Object) error { rc, err := o.Open(ctx); closeIf(rc); return err }},
		{"SetModTime", func(o rclonefs.Object) error { return o.SetModTime(ctx, t0) }},
		{"Remove", func(o rclonefs.Object) error { return o.Remove(ctx) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r, o := objectRig(t)
			r.h.hang(tc.name)
			ch := r.run(func() error { return tc.op(o) })
			r.armed(1)
			r.clk.Advance(rigCallTimeout)
			if err := recvErr(t, ch); !errors.Is(err, ErrRemoteTimeout) {
				t.Fatalf("%s hung = %v, want ErrRemoteTimeout within %s", tc.name, err, rigCallTimeout)
			}
		})
	}
}

func closeIf(rc io.ReadCloser) {
	if rc != nil {
		_ = rc.Close()
	}
}

// Update is an upload: no total deadline, and an open breaker fails it at once.
func TestBoundedObject_Update(t *testing.T) {
	ctx := context.Background()
	in := func() io.Reader { return strings.NewReader("two") }
	t.Run("no total deadline", func(t *testing.T) {
		r, o := objectRig(t)
		r.h.hang("Update")
		ch := r.run(func() error { return o.Update(ctx, in(), srcInfo("a", t0)) })
		r.clk.Advance(time.Hour)
		select {
		case err := <-ch:
			t.Fatalf("an Update was cut after an hour: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		r.h.unhang()
		if err := recvErr(t, ch); err != nil {
			t.Fatalf("Update after release = %v", err)
		}
	})
	t.Run("breaker open", func(t *testing.T) {
		r, o := objectRig(t)
		r.h.hangAll = true
		ch := r.run(func() error { _, err := r.g.NewObject(ctx, "x"); return err })
		r.armed(1)
		r.clk.Advance(rigCallTimeout)
		if err := recvErr(t, ch); !errors.Is(err, ErrRemoteTimeout) {
			t.Fatalf("lookup = %v", err)
		}
		if err := recvErr(t, r.run(func() error { return o.Update(ctx, in(), srcInfo("a", t0)) })); !errors.Is(err, ErrDriveUnreachable) {
			t.Fatalf("Update with the breaker open = %v, want ErrDriveUnreachable", err)
		}
	})
}

// A late successful Open closes its reader (design 5.2).
func TestBoundedObject_LateOpenClosed(t *testing.T) {
	r, o := objectRig(t)
	r.h.hang("Open")
	ch := r.run(func() error { rc, err := o.Open(context.Background()); closeIf(rc); return err })
	r.armed(1)
	r.clk.Advance(rigCallTimeout)
	if err := recvErr(t, ch); !errors.Is(err, ErrRemoteTimeout) {
		t.Fatalf("Open = %v, want ErrRemoteTimeout", err)
	}
	if n := r.h.closes.Load(); n != 0 {
		t.Fatalf("%d readers closed before the late Open returned", n)
	}
	r.h.unhang()
	waitFor(t, "the late reader to be closed", func() bool { return r.h.closes.Load() == 1 })
}

// After a successful Open the inner ctx outlives the call, so the stream can be
// read, and it ends when the reader is closed.
func TestBoundedObject_OpenCtxLifetime(t *testing.T) {
	r, o := objectRig(t)
	rc, err := o.Open(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r.h.mu.Lock()
	ictx := r.h.openCtx
	r.h.mu.Unlock()
	if err := ictx.Err(); err != nil {
		t.Fatalf("the ctx of a returned reader is already done: %v", err)
	}
	if b, err := io.ReadAll(rc); err != nil || string(b) != "one" {
		t.Fatalf("read = %q, %v", b, err)
	}
	if err := rc.Close(); err != nil {
		t.Fatal(err)
	}
	if ictx.Err() == nil {
		t.Error("the ctx outlived Close")
	}
	if n := r.h.closes.Load(); n != 1 {
		t.Errorf("reader closed %d times, want 1", n)
	}
}

func TestBoundedObject_CallerCancel(t *testing.T) {
	r, o := objectRig(t)
	r.h.hang("Open")
	ctx, cancel := context.WithCancel(context.Background())
	ch := r.run(func() error { rc, err := o.Open(ctx); closeIf(rc); return err })
	r.armed(1)
	cancel()
	if err := recvErr(t, ch); err != context.Canceled { //nolint:errorlint // must be the unwrapped value
		t.Fatalf("Open cancelled = %v, want context.Canceled itself", err)
	}
	if r.b.c.health.isOpen() {
		t.Error("the caller's cancellation opened the breaker")
	}
}

// Every object boundedFs returns is a boundedObject, whichever call made it,
// and the accessors and optional interfaces read through.
func TestBoundedObject_WrapsEveryResult(t *testing.T) {
	ctx := context.Background()
	r := newBoundedRig(t)
	r.h.seed("a", "one", t0)
	src, err := r.b.NewObject(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	cp, cerr := r.b.Copy(ctx, src, "c")
	mv, merr := r.b.Move(ctx, src, "m")
	put, perr := r.b.Put(ctx, strings.NewReader("p"), srcInfo("p", t0))
	pu, uerr := r.b.PutUnchecked(ctx, strings.NewReader("q"), srcInfo("q", t0))
	list, lerr := r.b.List(ctx, "")
	tests := []struct {
		name string
		o    rclonefs.Object
		err  error
	}{
		{"NewObject", src, err}, {"Copy", cp, cerr}, {"Move", mv, merr},
		{"Put", put, perr}, {"PutUnchecked", pu, uerr},
	}
	for _, e := range list {
		if o, ok := e.(rclonefs.Object); ok {
			tests = append(tests, struct {
				name string
				o    rclonefs.Object
				err  error
			}{"List " + o.Remote(), o, lerr})
		}
	}
	if len(tests) < 6 {
		t.Fatalf("List returned %d objects", len(tests)-5)
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.err != nil {
				t.Fatal(tc.err)
			}
			if _, ok := tc.o.(*boundedObject); !ok {
				t.Errorf("got %T, want *boundedObject", tc.o)
			}
		})
	}
	bo := src.(*boundedObject)
	if bo.ID() == "" || bo.ParentID() != "root" || bo.Remote() != "a" || bo.Size() != 3 || bo.Fs() != rclonefs.Info(r.b) {
		t.Errorf("accessors: id=%q parent=%q remote=%q size=%d", bo.ID(), bo.ParentID(), bo.Remote(), bo.Size())
	}
	if h, err := bo.Hash(ctx, hash.MD5); err != nil || h == "" {
		t.Errorf("Hash = %q, %v", h, err)
	}
	if bo.MimeType(ctx) == "" && bo.String() == "" {
		t.Error("MimeType and String read nothing")
	}
	if md, err := bo.Metadata(ctx); err != nil || md != nil {
		t.Errorf("Metadata = %v, %v: the fake has none", md, err)
	}
	if !bo.Storable() || bo.ModTime(ctx).IsZero() {
		t.Error("Storable or ModTime did not read through")
	}
	if unwrapBounded(bo) == rclonefs.Object(bo) {
		t.Error("unwrapBounded kept the wrapper")
	}
}
