package desktop

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs"
)

// Design desktop-guardfs.md section 10, integration list: rclone's real VFS
// (cache mode full) over GuardFs over boundedFs over a fake Drive whose calls
// can be made to hang, on the wall clock with a short call_timeout.
const (
	vfsCallTimeout = 300 * time.Millisecond
	vfsSlack       = time.Second // "within call_timeout + 1 s"
)

type vfsRig struct {
	t *testing.T
	h *hangDrive
	g *GuardFs
	v *vfs.VFS
}

// newVFSRig warms a VFS over a fake Drive: cached.txt is read (so it is in the
// cache), the root and "listed" are listed, "unlisted" never is.
func newVFSRig(t *testing.T) *vfsRig {
	t.Helper()
	dir := t.TempDir()
	spec := Spec{
		Remote: "fake", TokenFile: filepath.Join(dir, "rclone.conf"), CacheDir: filepath.Join(dir, "cache"),
		CacheMaxSize: 1 << 30, CacheMaxAge: noAgeLimit, CachePoll: time.Minute,
	}
	if err := prepareRclone(spec); err != nil {
		t.Fatal(err)
	}
	h := newHangDrive()
	for _, n := range []string{"cached.txt", "listed/f.txt", "unlisted/g.txt", "ren-src.txt", "ren-dst.txt", "del.txt"} {
		h.seed(n, "content of "+n, t0)
	}
	g := NewGuardFs(context.Background(), h, withBounds(remoteOptions{
		CallTimeout: vfsCallTimeout, ProbeInterval: 200 * time.Millisecond, Log: discardLog,
	}))
	opt := vfsOptions(spec)
	opt.WriteBack = rclonefs.Duration(100 * time.Millisecond)
	v := vfs.New(context.Background(), g, opt)
	if !g.attachVFS(v.Stats(), opt.FastFingerprint) { // as the mounter does: uploads need it
		t.Fatal("the VFS reports no cache metadata path")
	}
	r := &vfsRig{t: t, h: h, g: g, v: v}
	t.Cleanup(func() {
		h.unhang()
		v.Shutdown()
	})
	if got := r.read("cached.txt"); got != "content of cached.txt" {
		t.Fatalf("warm read = %q", got)
	}
	r.list("")
	r.list("listed")
	return r
}

func (r *vfsRig) read(name string) string {
	r.t.Helper()
	b, err := r.tryRead(name)
	if err != nil {
		r.t.Fatalf("read %s: %v", name, err)
	}
	return b
}

func (r *vfsRig) tryRead(name string) (string, error) {
	h, err := r.v.OpenFile(name, os.O_RDONLY, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = h.Close() }()
	b, err := io.ReadAll(h)
	return string(b), err
}

func (r *vfsRig) tryList(dir string) ([]string, error) {
	n, err := r.v.Stat(dir)
	if err != nil {
		return nil, err
	}
	nodes, err := n.(*vfs.Dir).ReadDirAll()
	var out []string
	for _, e := range nodes {
		out = append(out, e.Name())
	}
	return out, err
}

func (r *vfsRig) list(dir string) []string {
	r.t.Helper()
	out, err := r.tryList(dir)
	if err != nil {
		r.t.Fatalf("list %q: %v", dir, err)
	}
	return out
}

func (r *vfsRig) outage() {
	r.h.mu.Lock()
	r.h.hangAll = true
	r.h.mu.Unlock()
}

func (r *vfsRig) recover() { r.h.unhang() }

func timed(f func() error) (time.Duration, error) {
	start := time.Now()
	err := f()
	return time.Since(start), err
}

// Each operation that needs Drive fails within call_timeout + 1 s, with an
// error that is not ENOENT, while Drive hangs.
func TestRcloneVFS_OutageFailsFast(t *testing.T) {
	tests := []struct {
		name string
		do   func(r *vfsRig) error
	}{
		{"uncached read", func(r *vfsRig) error { _, err := r.tryRead("listed/f.txt"); return err }},
		{"unlisted folder", func(r *vfsRig) error { _, err := r.tryList("unlisted"); return err }},
		{"mkdir", func(r *vfsRig) error { return r.v.Mkdir("newdir", 0o700) }},
		{"rename", func(r *vfsRig) error { return r.v.Rename("ren-src.txt", "renamed.txt") }},
		{"delete", func(r *vfsRig) error { return r.v.Remove("del.txt") }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newVFSRig(t)
			r.outage()
			d, err := timed(func() error { return tc.do(r) })
			t.Logf("%s: %v in %v", tc.name, err, d.Round(time.Millisecond))
			if err == nil {
				t.Fatalf("%s succeeded while Drive hangs", tc.name)
			}
			if d > vfsCallTimeout+vfsSlack {
				t.Errorf("%s took %v, want under %v", tc.name, d, vfsCallTimeout+vfsSlack)
			}
			if errors.Is(err, vfs.ENOENT) {
				t.Errorf("%s = %v: a timeout must not look like not-found", tc.name, err)
			}
		})
	}
}

// With Drive hanging, a cached read and a listed folder keep working at trial
// speed (design G2), the first of them after the breaker opened.
func TestRcloneVFS_CachedAndListedKeepWorking(t *testing.T) {
	r := newVFSRig(t)
	r.outage()
	if _, err := timed(func() error { _, err := r.tryList("unlisted"); return err }); err == nil {
		t.Fatal("an unlisted folder was listed while Drive hangs")
	}
	if !r.g.remote.(*boundedFs).c.health.isOpen() {
		t.Fatal("the breaker is not open after a timeout: the test does not cover the open state")
	}
	d, err := timed(func() error {
		if got, err := r.tryRead("cached.txt"); err != nil || got != "content of cached.txt" {
			t.Errorf("cached read = %q, %v", got, err)
		}
		if got, err := r.tryList("listed"); err != nil || strings.Join(got, ",") != "f.txt" {
			t.Errorf("listed folder = %v, %v", got, err)
		}
		return nil
	})
	if err != nil || d >= vfsCallTimeout {
		t.Errorf("cached read and listed folder took %v (err %v), want under %v: no remote call may block", d, err, vfsCallTimeout)
	}
}

// The destination exists, its lookup hangs: the rename fails, and Drive holds
// exactly one object at the destination name and the source (design 5.5).
func TestRcloneVFS_RenameOverHangingLookup(t *testing.T) {
	r := newVFSRig(t)
	r.h.hang("NewObject")
	d, err := timed(func() error { return r.v.Rename("ren-src.txt", "ren-dst.txt") })
	t.Logf("rename over a hanging lookup: %v in %v", err, d.Round(time.Millisecond))
	if err == nil {
		t.Fatal("the rename succeeded although the destination lookup hung")
	}
	if d > vfsCallTimeout+vfsSlack {
		t.Errorf("rename took %v, want under %v", d, vfsCallTimeout+vfsSlack)
	}
	r.recover()
	waitFor(t, "abandoned lookups to end", func() bool { return r.g.remote.(*boundedFs).c.Abandoned() == 0 })
	var dst, src int
	r.h.fakeDriveFs.mu.Lock()
	for _, f := range r.h.files {
		switch f.remote {
		case "ren-dst.txt":
			dst++
		case "ren-src.txt":
			src++
		}
	}
	r.h.fakeDriveFs.mu.Unlock()
	if dst != 1 || src != 1 {
		t.Errorf("Drive holds %d objects at the destination and %d at the source, want 1 and 1 (nothing moved, no duplicate)", dst, src)
	}
}

// A rename while Drive is healthy goes through guardObject and boundedObject
// (the double unwrap before Drive's own type assertion) and takes effect.
func TestRcloneVFS_RenameHealthy(t *testing.T) {
	r := newVFSRig(t)
	if err := r.v.Rename("ren-src.txt", "moved.txt"); err != nil {
		t.Fatalf("rename on a healthy Drive = %v", err)
	}
	var moved, old int
	r.h.fakeDriveFs.mu.Lock()
	for _, f := range r.h.files {
		switch f.remote {
		case "moved.txt":
			moved++
		case "ren-src.txt":
			old++
		}
	}
	r.h.fakeDriveFs.mu.Unlock()
	if moved != 1 || old != 0 {
		t.Errorf("Drive holds %d objects at the new name and %d at the old one, want 1 and 0", moved, old)
	}
}

// A file written during the outage stays queued, keeps being retried, and is
// uploaded after Drive returns with no other activity on the mount (G4).
func TestRcloneVFS_WriteBackResumes(t *testing.T) {
	r := newVFSRig(t)
	r.outage()
	h, err := r.v.OpenFile("dirty.txt", os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Write([]byte("written offline")); err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	// Several retries fail while Drive hangs (100, 200, 400 ms backoff).
	time.Sleep(time.Second)
	if r.onDrive("dirty.txt") {
		t.Fatal("the file reached Drive during the outage")
	}
	r.recover()
	waitFor(t, "the dirty file to be uploaded after the outage", func() bool { return r.onDrive("dirty.txt") })
}

func (r *vfsRig) onDrive(name string) bool {
	r.h.fakeDriveFs.mu.Lock()
	defer r.h.fakeDriveFs.mu.Unlock()
	for _, f := range r.h.files {
		if f.remote == name && string(f.data) == "written offline" {
			return true
		}
	}
	return false
}
