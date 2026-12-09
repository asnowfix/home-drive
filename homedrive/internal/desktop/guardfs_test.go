package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/config"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
)

var t0 = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

func newGuard(t *testing.T) (*GuardFs, *fakeDriveFs) {
	t.Helper()
	e := newGuardEnv(t)
	return e.g, e.f
}

// srcInfo is the ObjectInfo an upload carries.
func srcInfo(remote string, mtime time.Time) rclonefs.ObjectInfo {
	return fakeSrc{remote: remote, modTime: mtime, data: "x"}
}

func TestGuardFs_Features(t *testing.T) {
	g, f := newGuard(t)
	ft := g.Features()
	if f.Features().PutStream == nil || f.Features().PutUnchecked == nil {
		t.Fatal("fake should offer PutStream and PutUnchecked, or this test proves nothing")
	}
	hidden := map[string]bool{
		"OpenWriterAt": ft.OpenWriterAt != nil, "OpenChunkWriter": ft.OpenChunkWriter != nil,
		"PutStream": ft.PutStream != nil, "PutUnchecked": ft.PutUnchecked != nil,
	}
	for name, exposed := range hidden {
		if exposed {
			t.Errorf("%s is exposed: an upload could bypass the guard", name)
		}
	}
	exposed := map[string]bool{
		"Move": ft.Move != nil, "Copy": ft.Copy != nil, "DirMove": ft.DirMove != nil, "Purge": ft.Purge != nil,
		"ChangeNotify": ft.ChangeNotify == nil, // the fake has none: masked out
		"ListR":        ft.ListR == nil,        // likewise
	}
	for name, ok := range exposed {
		if !ok {
			t.Errorf("feature %s not passed through as the remote has it", name)
		}
	}
}

func TestGuardFs_Features_Booleans(t *testing.T) {
	f := newFakeDriveFs()
	inner := f.Features()
	got := NewGuardFs(context.Background(), f).Features()
	vi, vg := reflect.ValueOf(*inner), reflect.ValueOf(*got)
	for i := range vi.NumField() {
		name := vi.Type().Field(i).Name
		if vi.Field(i).Kind() != reflect.Bool || name == "IsLocal" || name == "Overlay" {
			continue
		}
		if vi.Field(i).Bool() != vg.Field(i).Bool() {
			t.Errorf("feature %s = %v, want the remote's %v", name, vg.Field(i).Bool(), vi.Field(i).Bool())
		}
	}
	if got.IsLocal || got.Overlay {
		t.Errorf("IsLocal=%v Overlay=%v, want both false", got.IsLocal, got.Overlay)
	}
}

func TestGuardFs_Identity(t *testing.T) {
	g, f := newGuard(t)
	if g.Name() != f.Name() || g.Root() != f.Root() || g.String() != f.String() ||
		g.Precision() != f.Precision() || g.Hashes() != f.Hashes() {
		t.Errorf("identity differs: %s/%s/%s vs %s/%s/%s", g.Name(), g.Root(), g.String(), f.Name(), f.Root(), f.String())
	}
	if rclonefs.ConfigString(g) != rclonefs.ConfigString(f) {
		t.Errorf("ConfigString %q != %q", rclonefs.ConfigString(g), rclonefs.ConfigString(f))
	}
}

func TestGuardFs_Wrapping(t *testing.T) {
	ctx := context.Background()
	g, f := newGuard(t)
	f.seed("a.txt", "one", t0)
	tests := []struct {
		name string
		get  func() (rclonefs.Object, error)
	}{
		{"NewObject", func() (rclonefs.Object, error) { return g.NewObject(ctx, "a.txt") }},
		{"Put", func() (rclonefs.Object, error) { return g.Put(ctx, strings.NewReader("two"), srcInfo("b.txt", t0)) }},
		{"List", func() (rclonefs.Object, error) {
			e, err := g.List(ctx, "")
			if err != nil || len(e) == 0 {
				return nil, err
			}
			return e[0].(rclonefs.Object), nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o, err := tt.get()
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := o.(*guardObject); !ok {
				t.Fatalf("got %T, want *guardObject", o)
			}
			if o.Fs() != rclonefs.Info(g) {
				t.Error("Fs() is not the GuardFs")
			}
		})
	}
}

func TestGuardFs_Errors(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")
	g, f := newGuard(t)
	if o, err := g.NewObject(ctx, "missing"); o != nil || !errors.Is(err, rclonefs.ErrorObjectNotFound) {
		t.Errorf("NewObject missing = %v, %v; want a nil object and ErrorObjectNotFound", o, err)
	}
	f.fail("Put", boom)
	o, err := g.Put(ctx, strings.NewReader("x"), srcInfo("c.txt", t0))
	if o != nil || !errors.Is(err, boom) {
		t.Errorf("Put = %v, %v; want a nil interface and %v", o, err, boom)
	}
	if err := g.ListR(ctx, "", func(rclonefs.DirEntries) error { return nil }); !errors.Is(err, rclonefs.ErrorNotImplemented) {
		t.Errorf("ListR on a remote without it = %v", err)
	}
}

func TestGuardFs_PutUpdatesInPlace(t *testing.T) {
	ctx := context.Background()
	g, f := newGuard(t)
	id := f.seed("a.txt", "old", t0)
	o, err := g.Put(ctx, strings.NewReader("newer"), srcInfo("a.txt", t0.Add(time.Hour)))
	if err != nil {
		t.Fatal(err)
	}
	if got := o.(*guardObject).ID(); got != id {
		t.Errorf("ID after Put = %s, want %s (Drive updates an existing name in place)", got, id)
	}
}

func TestGuardFs_Unwrapping(t *testing.T) {
	ctx := context.Background()
	g, f := newGuard(t)
	f.seed("a.txt", "one", t0)
	f.seed("dir/x.txt", "x", t0)
	a, _ := g.NewObject(ctx, "a.txt")
	tests := []struct {
		name string
		do   func() (rclonefs.Object, error)
		want string
	}{
		{"Move", func() (rclonefs.Object, error) { return g.Features().Move(ctx, a, "m.txt") }, "Move a.txt -> m.txt"},
		{"Copy", func() (rclonefs.Object, error) { return g.Features().Copy(ctx, a, "c.txt") }, "Copy a.txt -> c.txt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o, err := tt.do()
			if err != nil {
				t.Fatalf("the fake type-asserts its own objects, so a wrapper leaked: %v", err)
			}
			if _, ok := o.(*guardObject); !ok {
				t.Errorf("result is %T, want a wrapped object", o)
			}
			if log := f.callLog(); log[len(log)-1] != tt.want {
				t.Errorf("last call = %q, want %q", log[len(log)-1], tt.want)
			}
		})
	}
	t.Run("DirMove", func(t *testing.T) {
		if err := g.Features().DirMove(ctx, g, "dir", "dir2"); err != nil {
			t.Fatalf("DirMove with the GuardFs as src: %v", err)
		}
		if _, err := f.NewObject(ctx, "dir2/x.txt"); err != nil {
			t.Errorf("moved file not found: %v", err)
		}
	})
}

// TestGuardFs_CachePathsAndFingerprints is the proof that wrapping changes
// nothing a user can see: a real VFS over the local backend, once raw and once
// behind GuardFs, makes the same cache files and stores the same fingerprint.
func TestGuardFs_CachePathsAndFingerprints(t *testing.T) {
	remote := t.TempDir()
	if err := os.WriteFile(filepath.Join(remote, "doc.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := Spec{TokenFile: filepath.Join(t.TempDir(), "rclone.conf")}
	run := func(wrap bool) (tree []string, fingerprint string) {
		spec.CacheDir = t.TempDir()
		if err := prepareRclone(spec); err != nil {
			t.Fatal(err)
		}
		var f rclonefs.Fs
		f, err := rclonefs.NewFs(context.Background(), remote)
		if err != nil {
			t.Fatal(err)
		}
		if wrap {
			f = NewGuardFs(context.Background(), f)
		}
		opt := vfsOptions(Spec{CacheMaxAge: 0, CachePoll: time.Minute, PollInterval: 0})
		opt.CacheMode = vfscommon.CacheModeFull
		v := vfs.New(context.Background(), f, opt)
		defer v.Shutdown()
		h, err := v.OpenFile("doc.txt", os.O_RDONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		b := make([]byte, 5)
		if _, err := h.Read(b); err != nil || !bytes.Equal(b, []byte("hello")) {
			t.Fatalf("read = %q, %v", b, err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		return cacheTree(t, config.GetCacheDir()), metaFingerprint(t, config.GetCacheDir())
	}
	plainTree, plainFP := run(false)
	guardTree, guardFP := run(true)
	if len(plainTree) < 2 {
		t.Fatalf("no cache files were made: %v", plainTree)
	}
	if !reflect.DeepEqual(plainTree, guardTree) {
		t.Errorf("cache paths differ:\n plain %v\n guard %v", plainTree, guardTree)
	}
	if plainFP == "" || plainFP != guardFP {
		t.Errorf("fingerprints: plain %q, guard %q", plainFP, guardFP)
	}
}

func cacheTree(t *testing.T, dir string) (out []string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// metaFingerprint reads the Fingerprint field of the item's vfsMeta file.
func metaFingerprint(t *testing.T, dir string) string {
	t.Helper()
	for _, p := range cacheTree(t, filepath.Join(dir, "vfsMeta")) {
		b, err := os.ReadFile(filepath.Join(dir, "vfsMeta", filepath.FromSlash(p)))
		if err != nil {
			t.Fatal(err)
		}
		var item struct{ Fingerprint string }
		if err := json.Unmarshal(b, &item); err == nil && item.Fingerprint != "" {
			return item.Fingerprint
		}
	}
	return ""
}

// TestGuardFs_Forwarded drives the forwarded methods that nothing else
// exercises and checks the remote saw the call.
func TestGuardFs_Forwarded(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		do   func(g *GuardFs) error
		want string
	}{
		{"Mkdir", func(g *GuardFs) error { return g.Mkdir(ctx, "d") }, "Mkdir d"},
		{"Rmdir", func(g *GuardFs) error { return g.Rmdir(ctx, "d") }, "Rmdir d"},
		{"Purge", func(g *GuardFs) error { return g.Purge(ctx, "d") }, "Purge d"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, f := newGuard(t)
			if err := tt.do(g); err != nil {
				t.Fatal(err)
			}
			if log := f.callLog(); len(log) != 1 || log[0] != tt.want {
				t.Errorf("remote calls = %v, want [%s]", log, tt.want)
			}
		})
	}
	t.Run("absent on the remote", func(t *testing.T) {
		g, _ := newGuard(t)
		if _, err := g.About(ctx); !errors.Is(err, rclonefs.ErrorNotImplemented) {
			t.Errorf("About = %v", err)
		}
		if err := g.CleanUp(ctx); !errors.Is(err, rclonefs.ErrorNotImplemented) {
			t.Errorf("CleanUp = %v", err)
		}
		if err := g.Shutdown(ctx); err != nil {
			t.Errorf("Shutdown = %v", err)
		}
		g.DirCacheFlush()
	})
}

func TestRemoveRecords_Success(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		do   func(g *GuardFs, f *fakeDriveFs) error
		want feed.Record
	}{
		{"object Remove", func(g *GuardFs, f *fakeDriveFs) error {
			f.seed("d/a.txt", "one", t0)
			o, err := g.NewObject(ctx, "d/a.txt")
			if err != nil {
				return err
			}
			return o.Remove(ctx)
		}, feed.Record{Path: "d/a.txt", Kind: feed.KindItem}},
		{"Rmdir", func(g *GuardFs, _ *fakeDriveFs) error { return g.Rmdir(ctx, "d") },
			feed.Record{Path: "d", Kind: feed.KindSubtree}},
		{"Purge", func(g *GuardFs, _ *fakeDriveFs) error { return g.Purge(ctx, "d") },
			feed.Record{Path: "d", Kind: feed.KindSubtree}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, f := newGuard(t)
			clk := &orderClock{}
			fd := feed.New(feed.Options{Clock: clk})
			g.SetFeed(fd)
			if err := tt.do(g, f); err != nil {
				t.Fatal(err)
			}
			clk.flush()
			recs, _, _ := fd.Poll(ctx, 0, 0)
			if len(recs) != 1 || recs[0].Path != tt.want.Path || recs[0].Kind != tt.want.Kind {
				t.Errorf("records = %+v, want %+v", recs, tt.want)
			}
		})
	}
}

func TestRemoveRecords_Failure(t *testing.T) {
	ctx := context.Background()
	boom := errors.New("boom")
	tests := []struct {
		name string
		op   string
		do   func(g *GuardFs, f *fakeDriveFs) error
	}{
		{"object Remove", "Remove", func(g *GuardFs, f *fakeDriveFs) error {
			f.seed("a.txt", "one", t0)
			o, err := g.NewObject(ctx, "a.txt")
			if err != nil {
				return err
			}
			return o.Remove(ctx)
		}},
		{"Rmdir", "Rmdir", func(g *GuardFs, _ *fakeDriveFs) error { return g.Rmdir(ctx, "d") }},
		{"Purge", "Purge", func(g *GuardFs, _ *fakeDriveFs) error { return g.Purge(ctx, "d") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			g, f := newGuard(t)
			clk := &orderClock{}
			g.SetFeed(feed.New(feed.Options{Clock: clk}))
			f.fail(tt.op, boom)
			if err := tt.do(g, f); !errors.Is(err, boom) {
				t.Fatalf("err = %v, want %v", err, boom)
			}
			if clk.flush != nil {
				t.Error("a failed removal emitted a feed record")
			}
		})
	}
}

func TestRemoveRecords_NoFeed(t *testing.T) {
	g, f := newGuard(t)
	f.seed("a.txt", "one", t0)
	o, _ := g.NewObject(context.Background(), "a.txt")
	if err := o.Remove(context.Background()); err != nil {
		t.Fatalf("Remove without a feed: %v", err)
	}
}

// TestGuard_MoveSnapshotsBase: renaming a dirty file keeps the base it
// started from, because rclone recomputes the item's fingerprint from the
// object Move returns, which already carries a remote change (design 6.3).
func TestGuard_MoveSnapshotsBase(t *testing.T) {
	tests := []struct {
		name     string
		dirty    bool
		wantBase string
		want     bool // a conflict is detected after the rename
	}{
		{"dirty: the snapshot is the base", true, baseSnapshot, true},
		{"clean: no snapshot, the renamed item's fingerprint is the base", false, baseItem, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			e := newGuardEnv(t)
			buf := captureLog(t)
			now := time.Now()
			o := e.dirtyEdit(t, "a.txt", "base", now)
			e.item(t, "a.txt", fp(o), tt.dirty)
			e.f.seed("a.txt", "remote edit", now.Add(time.Hour)) // changed before the rename
			moved, err := e.g.Features().Move(ctx, o, "b.txt")
			if err != nil {
				t.Fatal(err)
			}
			// What rclone does: the item moves, its fingerprint now comes from
			// the object Move returned (the remote change).
			e.item(t, "b.txt", fp(moved), tt.dirty)
			e.cacheFile(t, "b.txt", localEdit)
			if _, ok := e.g.snaps.get("a.txt"); ok {
				t.Error("snapshot left on the old path")
			}
			if fpb, src := e.g.baseOf("b.txt", e.g.cache.Load()); src != tt.wantBase {
				t.Errorf("base source = %s (%q), want %s", src, fpb, tt.wantBase)
			}
			if _, err := e.copyThrough(moved, localSrc("b.txt")); err != nil {
				t.Fatal(err)
			}
			if got := conflictLogged(buf); got != tt.want {
				t.Errorf("conflict detected = %v, want %v", got, tt.want)
			}
		})
	}
	t.Run("removing the path drops the snapshot", func(t *testing.T) {
		e := newGuardEnv(t)
		o := e.dirtyEdit(t, "a.txt", "base", time.Now())
		moved, err := e.g.Features().Move(context.Background(), o, "b.txt")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := e.g.snaps.get("b.txt"); !ok {
			t.Fatal("no snapshot after the rename of a dirty file")
		}
		if err := moved.Remove(context.Background()); err != nil {
			t.Fatal(err)
		}
		if _, ok := e.g.snaps.get("b.txt"); ok {
			t.Error("snapshot outlived the path")
		}
	})
	t.Run("a failed Move leaves the tables alone", func(t *testing.T) {
		e := newGuardEnv(t)
		o := e.dirtyEdit(t, "a.txt", "base", time.Now())
		e.g.transfers.put("a.txt", "fp")
		e.f.fail("Move", errors.New("boom"))
		if _, err := e.g.Features().Move(context.Background(), o, "b.txt"); err == nil {
			t.Fatal("Move succeeded")
		}
		if _, ok := e.g.transfers.get("a.txt"); !ok {
			t.Error("transfer record dropped by a failed Move")
		}
		if _, ok := e.g.snaps.get("b.txt"); ok {
			t.Error("snapshot stored for a Move that failed")
		}
	})
}

// TestGuard_OpenKeepsSnapshot: re-reading a renamed dirty file must not end
// the edit its snapshot belongs to; only a successful upload does.
func TestGuard_OpenKeepsSnapshot(t *testing.T) {
	ctx := context.Background()
	e := newGuardEnv(t)
	o := e.dirtyEdit(t, "a.txt", "base", time.Now())
	moved, err := e.g.Features().Move(ctx, o, "b.txt")
	if err != nil {
		t.Fatal(err)
	}
	rc, err := moved.Open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_ = rc.Close()
	if _, ok := e.g.snaps.get("b.txt"); !ok {
		t.Fatal("Open cleared the snapshot")
	}
	if _, ok := e.g.transfers.get("b.txt"); !ok {
		t.Error("Open did not record the transfer")
	}
}

func TestGuard_DirMove_ForgetsPrefix(t *testing.T) {
	e := newGuardEnv(t)
	e.f.seed("d/x", "x", t0)
	for _, k := range []string{"d/x", "d/sub/y", "dd/z"} {
		e.g.snaps.put(k, "fp")
		e.g.transfers.put(k, "fp")
	}
	if err := e.g.Features().DirMove(context.Background(), e.g, "d", "e"); err != nil {
		t.Fatal(err)
	}
	for _, tbl := range []*fpTable{e.g.snaps, e.g.transfers} {
		if _, ok := tbl.get("d/x"); ok {
			t.Error("entry under the old prefix kept")
		}
		if _, ok := tbl.get("d/sub/y"); ok {
			t.Error("nested entry under the old prefix kept")
		}
		if _, ok := tbl.get("dd/z"); !ok {
			t.Error("sibling with a common name prefix dropped")
		}
	}
}

// A folder that moved away or was purged takes its recorded failures with it
// (#292 item 5), and the fingerprint tables with it.
func TestGuard_FolderGone_ClearsIssues(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		gone func(g *GuardFs) error
	}{
		{"DirMove", func(g *GuardFs) error { return g.Features().DirMove(ctx, g, "d", "e") }},
		{"Purge", func(g *GuardFs) error { return g.Purge(ctx, "d") }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newGuardEnv(t)
			e.f.seed("d/x", "x", t0)
			keys := []string{"d/x", "d/sub/y", "dd/z"}
			for _, k := range keys {
				e.g.issues.Record(k, codeUploadFailed, "upload", errors.New("boom"))
				e.g.snaps.put(k, "fp")
				e.g.transfers.put(k, "fp")
			}
			if err := tc.gone(e.g); err != nil {
				t.Fatal(err)
			}
			for k, gone := range map[string]bool{"d/x": true, "d/sub/y": true, "dd/z": false} {
				if _, ok := e.g.issues.Lookup(k); ok == gone {
					t.Errorf("issue of %q present = %v, want %v", k, ok, !gone)
				}
				if _, ok := e.g.transfers.get(k); ok == gone {
					t.Errorf("transfer of %q present = %v, want %v", k, ok, !gone)
				}
				if _, ok := e.g.snaps.get(k); ok == gone {
					t.Errorf("snapshot of %q present = %v, want %v", k, ok, !gone)
				}
			}
		})
	}
}

func TestGuard_Unencodable_NoRetryNoWarn(t *testing.T) {
	probeRetryDelay = time.Hour // a retry would hang the test
	t.Cleanup(func() { probeRetryDelay = 10 * time.Millisecond })
	e := newGuardEnv(t)
	buf := captureLog(t)
	if _, src := e.g.baseOf("bad\x01name", e.g.cache.Load()); src != baseNone {
		t.Errorf("source = %s", src)
	}
	if buf.Len() != 0 {
		t.Errorf("logged for a name that has no metadata file: %s", buf)
	}
}
