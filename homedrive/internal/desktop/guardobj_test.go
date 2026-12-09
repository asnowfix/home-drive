package desktop

import (
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

func TestGuardObject_PassThrough(t *testing.T) {
	ctx := context.Background()
	g, f := newGuard(t)
	id := f.seed("a.txt", "hello", t0)
	o, _ := g.NewObject(ctx, "a.txt")
	var _ rclonefs.IDer = o.(*guardObject)
	md5, err := o.Hash(ctx, hash.MD5)
	if err != nil || md5 != sumMD5([]byte("hello"), false) {
		t.Errorf("Hash = %q, %v", md5, err)
	}
	tests := []struct {
		name      string
		got, want any
	}{
		{"ID", o.(rclonefs.IDer).ID(), id},
		{"ParentID", o.(rclonefs.ParentIDer).ParentID(), "root"},
		{"MimeType", o.(rclonefs.MimeTyper).MimeType(ctx), "text/plain"},
		{"Size", o.Size(), int64(5)},
		{"ModTime", o.ModTime(ctx), t0},
		{"Remote", o.Remote(), "a.txt"},
		{"Storable", o.Storable(), true},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s = %v, want %v", tt.name, tt.got, tt.want)
		}
	}
	rc, err := o.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(rc); string(b) != "hello" {
		t.Errorf("Open read %q", b)
	}
	if _, ok := o.(rclonefs.ObjectUnWrapper); ok {
		t.Error("guardObject exposes UnWrap: callers could reach the unguarded object")
	}
}

func TestGuardObject_Mutations(t *testing.T) {
	ctx := context.Background()
	g, f := newGuard(t)
	f.seed("a.txt", "old", t0)
	o, _ := g.NewObject(ctx, "a.txt")
	later := t0.Add(time.Hour)
	if err := o.Update(ctx, strings.NewReader("newer"), srcInfo("a.txt", later)); err != nil {
		t.Fatal(err)
	}
	if o.Size() != 5 || !o.ModTime(ctx).Equal(later) {
		t.Errorf("after Update: size %d mtime %v (the remote object updates itself)", o.Size(), o.ModTime(ctx))
	}
	if err := o.SetModTime(ctx, t0); err != nil || !o.ModTime(ctx).Equal(t0) {
		t.Errorf("SetModTime: %v, mtime %v", err, o.ModTime(ctx))
	}
	if err := o.Remove(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := g.NewObject(ctx, "a.txt"); !errors.Is(err, rclonefs.ErrorObjectNotFound) {
		t.Errorf("after Remove: %v", err)
	}
}

func TestGuardObject_GoogleDoc(t *testing.T) {
	ctx := context.Background()
	g, f := newGuard(t)
	f.seedDoc("notes")
	o, _ := g.NewObject(ctx, "notes")
	if o.Size() != -1 || o.(rclonefs.MimeTyper).MimeType(ctx) != fakeDocMime {
		t.Errorf("doc: size %d mime %q", o.Size(), o.(rclonefs.MimeTyper).MimeType(ctx))
	}
	if h, _ := o.Hash(ctx, hash.MD5); h != "" {
		t.Errorf("doc has hash %q", h)
	}
	if err := o.Update(ctx, strings.NewReader("x"), srcInfo("notes", t0)); !errors.Is(err, errFakeGoogleDoc) {
		t.Errorf("Update on a doc = %v, want the remote's refusal passed through", err)
	}
}

// TestGuardObject_RebindVerify drives the step operations.Copy takes after
// dst.Update: verify dst against src (size and MD5), and Remove it on a
// mismatch. After rebind, dst must describe what was written, or the file
// just uploaded would be deleted by ID.
func TestGuardObject_RebindVerify(t *testing.T) {
	ctx := context.Background()
	const content = "local edit"
	src := fakeSrc{remote: "a.txt", modTime: t0, data: content}
	tests := []struct {
		name   string
		rebind func(g *GuardFs, f *fakeDriveFs, dst *guardObject)
		wantOK bool
	}{
		{"not rebound", func(*GuardFs, *fakeDriveFs, *guardObject) {}, false},
		{"rebound to the file now at the path", func(g *GuardFs, f *fakeDriveFs, dst *guardObject) {
			cur, _ := f.NewObject(ctx, "a.txt")
			_ = cur.Update(ctx, strings.NewReader(content), src)
			dst.rebind(cur, nil)
		}, true},
		{"rebased: identity of the winner, content of the copy", func(g *GuardFs, f *fakeDriveFs, dst *guardObject) {
			winner, _ := f.NewObject(ctx, "a.txt")
			cp, _ := f.PutUnchecked(ctx, strings.NewReader(content), srcInfo("a.txt.old.1", t0))
			dst.rebind(winner, cp)
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, f := newGuard(t)
			f.seed("a.txt", "remote edit", t0)
			o, _ := g.NewObject(ctx, "a.txt")
			dst := o.(*guardObject)
			tt.rebind(g, f, dst)
			md5, _ := dst.Hash(ctx, hash.MD5)
			if ok := dst.Size() == src.Size() && md5 == sumMD5([]byte(content), false); ok != tt.wantOK {
				t.Errorf("verify = %v, want %v", ok, tt.wantOK)
			}
			if tt.wantOK {
				if dst.Remote() != "a.txt" || dst.ID() == "" {
					t.Errorf("identity lost: %q %q", dst.Remote(), dst.ID())
				}
			}
		})
	}
}

func TestGuardObject_RebindRace(t *testing.T) {
	ctx := context.Background()
	g, f := newGuard(t)
	f.seed("a.txt", "x", t0)
	o, _ := g.NewObject(ctx, "a.txt")
	dst := o.(*guardObject)
	other, _ := f.NewObject(ctx, "a.txt")
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for range 200 {
				dst.rebind(other, nil)
			}
		}()
		go func() {
			defer wg.Done()
			for range 200 {
				_ = dst.Size()
				_ = dst.ID()
				_ = dst.Remote()
			}
		}()
	}
	wg.Wait()
}

// TestGuard_SetModTime_Dirty: touching a file with unuploaded changes must
// not stamp the remote (it would skew newer_wins) and takes no snapshot.
func TestGuard_SetModTime_Dirty(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name      string
		dirty     bool
		wantErr   error
		wantStamp bool
	}{
		{"dirty: refused, rclone treats it as a no-op", true, rclonefs.ErrorCantSetModTime, false},
		{"clean: forwarded", false, nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newGuardEnv(t)
			captureLog(t)
			e.f.seed("a.txt", "base", t0)
			o, _ := e.g.NewObject(ctx, "a.txt")
			e.item(t, "a.txt", fp(o), tt.dirty)
			if err := o.SetModTime(ctx, t0.Add(time.Hour)); !errors.Is(err, tt.wantErr) {
				t.Errorf("SetModTime = %v, want %v", err, tt.wantErr)
			}
			if got := calledWith(e.f, "SetModTime a.txt"); got != tt.wantStamp {
				t.Errorf("remote SetModTime called = %v, want %v", got, tt.wantStamp)
			}
			if e.g.snaps.size() != 0 {
				t.Error("a touch took a snapshot")
			}
		})
	}
}
