package desktop

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/cacheprobe"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
	"github.com/rclone/rclone/fs/rc"
)

// guardEnv is a GuardFs over a fakeDriveFs with a fake VFS cache: item
// metadata files in meta (what rclone's vfsMeta holds) and cache files in
// data.
type guardEnv struct {
	g    *GuardFs
	f    *fakeDriveFs
	data string
	meta string
}

func newGuardEnv(t *testing.T) *guardEnv {
	t.Helper()
	f := newFakeDriveFs()
	e := &guardEnv{g: NewGuardFs(context.Background(), f), f: f, data: t.TempDir(), meta: t.TempDir()}
	e.g.cache.Store(&guardCache{probe: cacheprobe.New(e.meta), dataRoot: e.data})
	return e
}

// item writes rclone's metadata for path (the fields cacheprobe reads).
func (e *guardEnv) item(t *testing.T, path, fingerprint string, dirty bool) {
	t.Helper()
	p := filepath.Join(e.meta, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"Size":0,"Fingerprint":%q,"Dirty":%t}`, fingerprint, dirty)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// cacheFile writes the cache data file of path (its ctime is now).
func (e *guardEnv) cacheFile(t *testing.T, path, content string) {
	t.Helper()
	p := filepath.Join(e.data, filepath.FromSlash(path))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// fp is the fingerprint rclone would store for o.
func fp(o rclonefs.ObjectInfo) string {
	return rclonefs.Fingerprint(context.Background(), o, false)
}

// dirtyEdit is a file the VFS holds with unuploaded changes: the remote
// object it opened (returned), its item recording that object's fingerprint
// as the base, and the cache file.
func (e *guardEnv) dirtyEdit(t *testing.T, path, remoteContent string, remoteMtime time.Time) *guardObject {
	t.Helper()
	e.f.seed(path, remoteContent, remoteMtime)
	o, err := e.g.NewObject(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	e.item(t, path, fp(o), true)
	e.cacheFile(t, path, "local edit")
	return o.(*guardObject)
}

// copyThrough mimics operations.Copy for an upload: Update on dst when the
// VFS holds a remote object (Put otherwise), then verify size and MD5 and
// Remove on a mismatch, as copy.verify and removeFailedCopy do.
func (e *guardEnv) copyThrough(dst rclonefs.Object, src fakeSrc) (rclonefs.Object, error) {
	ctx := context.Background()
	var err error
	if dst == nil {
		dst, err = e.g.Put(ctx, bytes.NewReader([]byte(src.data)), src)
	} else {
		err = dst.Update(ctx, bytes.NewReader([]byte(src.data)), src)
	}
	if err != nil {
		return nil, err
	}
	if got, _ := dst.Hash(ctx, hash.MD5); dst.Size() != src.Size() || got != sumMD5([]byte(src.data), false) {
		_ = dst.Remove(ctx)
	}
	return dst, nil
}

// captureLog routes slog's default logger into the returned buffer.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestFPTable_Bounds(t *testing.T) {
	tbl := newFPTable(3)
	for _, k := range []string{"a", "b", "c"} {
		tbl.put(k, "fp-"+k)
	}
	tbl.get("a") // a is now the most recent; b the oldest
	tbl.put("d", "fp-d")
	if _, ok := tbl.get("b"); ok {
		t.Error("oldest entry b not evicted")
	}
	if v, ok := tbl.get("a"); !ok || v != "fp-a" {
		t.Errorf("a = %q, %v", v, ok)
	}
	tbl.put("a", "new")
	if v, _ := tbl.get("a"); v != "new" || tbl.size() != 3 {
		t.Errorf("update in place: a = %q, size %d", v, tbl.size())
	}
	tbl.del("a")
	tbl.del("missing")
	if tbl.size() != 2 {
		t.Errorf("size after del = %d", tbl.size())
	}
	g, _ := newGuard(t)
	for i := range maxSnapshots + 10 {
		g.snaps.put(fmt.Sprint(i), "x")
	}
	for i := range maxTransfers + 10 {
		g.transfers.put(fmt.Sprint(i), "x")
	}
	if g.snaps.size() != maxSnapshots || g.transfers.size() != maxTransfers {
		t.Errorf("tables hold %d and %d, want %d and %d", g.snaps.size(), g.transfers.size(), maxSnapshots, maxTransfers)
	}
}

func TestFPChanged_Cases(t *testing.T) {
	const m1, m2 = "d41d8cd98f00b204e9800998ecf8427e", "0cc175b9c0f1b6a831c399e269772661"
	tests := []struct {
		name      string
		base, cur string
		want      bool
	}{
		{"identical", "5,2026-12-01 09:00:00 +0000 UTC," + m1, "5,2026-12-01 09:00:00 +0000 UTC," + m1, false},
		{"touch only: same MD5", "5,2026-12-01 09:00:00 +0000 UTC," + m1, "5,2026-12-02 09:00:00 +0000 UTC," + m1, false},
		{"content: other MD5", "5,2026-12-01 09:00:00 +0000 UTC," + m1, "5,2026-12-01 09:00:00 +0000 UTC," + m2, true},
		{"no hash: any difference", "5,2026-12-01 09:00:00 +0000 UTC", "5,2026-12-02 09:00:00 +0000 UTC", true},
		{"size only", "5", "6", true},
		{"hash on one side", "5,2026-12-01 09:00:00 +0000 UTC," + m1, "5,2026-12-01 09:00:00 +0000 UTC", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := fpChanged(tt.base, tt.cur); got != tt.want {
				t.Errorf("fpChanged = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestGuard_AttachVFS(t *testing.T) {
	g, _ := newGuard(t)
	g.cache.Store(nil)
	tests := []struct {
		name  string
		stats rc.Params
		ok    bool
	}{
		{"no disk cache", rc.Params{}, false},
		{"wrong type", rc.Params{"diskCache": "x"}, false},
		{"no pathMeta", rc.Params{"diskCache": rc.Params{"path": "/d"}}, false},
		{"complete", rc.Params{"diskCache": rc.Params{"path": "/d", "pathMeta": "/m"}}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if ok := g.attachVFS(tt.stats, true); ok != tt.ok {
				t.Errorf("attachVFS = %v, want %v", ok, tt.ok)
			}
		})
	}
	if c := g.cache.Load(); c == nil || c.dataRoot != "/d" || !c.fast {
		t.Errorf("cache = %+v", c)
	}
}

func TestGuard_BaseOf_Order(t *testing.T) {
	probeRetryDelay = 0
	t.Cleanup(func() { probeRetryDelay = 10 * time.Millisecond })
	e := newGuardEnv(t)
	c := e.g.cache.Load()
	e.item(t, "a", "item-fp", true)
	e.g.transfers.put("a", "transfer-fp")
	tests := []struct {
		name         string
		prep         func()
		wantFP, want string
	}{
		{"item first, before the transfer record", func() {}, "item-fp", baseItem},
		{"snapshot beats the item", func() { e.g.snaps.put("a", "snap-fp") }, "snap-fp", baseSnapshot},
		{"empty item fingerprint falls to the transfer", func() { e.g.snaps.del("a"); e.item(t, "a", "", true) }, "transfer-fp", baseTransfer},
		{"torn metadata falls to the transfer", func() {
			if err := os.WriteFile(filepath.Join(e.meta, "a"), []byte(`{"Size":`), 0o600); err != nil {
				t.Fatal(err)
			}
		}, "transfer-fp", baseTransfer},
		{"nothing known", func() { e.g.transfers.del("a") }, "", baseNone},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.prep()
			if fp, src := e.g.baseOf("a", c); fp != tt.wantFP || src != tt.want {
				t.Errorf("baseOf = %q, %s; want %q, %s", fp, src, tt.wantFP, tt.want)
			}
		})
	}
}

func TestGuard_SnapshotChanged(t *testing.T) {
	const (
		fresh   = "fresh"   // an upload of the path returned just now
		expired = "expired" // ... longer ago than gapTTL
	)
	tests := []struct {
		name     string
		typ      rclonefs.EntryType
		dirty    bool
		item     bool
		presnap  string
		transfer string // last transfer record of the path
		gap      string
		wantSnap string
	}{
		{"dirty object", rclonefs.EntryObject, true, true, "", "", "", "fp-base"},
		{"clean object", rclonefs.EntryObject, false, true, "", "", "", ""},
		{"directory", rclonefs.EntryDirectory, true, true, "", "", "", ""},
		{"no item", rclonefs.EntryObject, false, false, "", "", "", ""},
		{"existing snapshot kept", rclonefs.EntryObject, true, true, "fp-older", "", "", "fp-older"},
		{"transfer matches the item", rclonefs.EntryObject, true, true, "", "fp-base", "", "fp-base"},
		// The item and the transfer record legitimately differ without an
		// upload in flight: these must still be snapshotted.
		{"collaborative: item moved to the remote version, record is ours", rclonefs.EntryObject, true, true, "", "fp-ours", "", "fp-base"},
		{"rename over an existing path", rclonefs.EntryObject, true, true, "", "fp-overwritten", "", "fp-base"},
		{"after a remote-newer winner was opened", rclonefs.EntryObject, true, true, "", "fp-winner-download", "", "fp-base"},
		// Put returned, rclone has not cleared Dirty: the item still has the
		// old fingerprint, the transfer record the uploaded one.
		{"upload gap", rclonefs.EntryObject, true, true, "", "fp-uploaded", fresh, ""},
		{"upload gap over: item caught up", rclonefs.EntryObject, true, true, "", "fp-base", fresh, "fp-base"},
		{"upload gap expired", rclonefs.EntryObject, true, true, "", "fp-uploaded", expired, "fp-base"},
		{"upload gap, item already clean", rclonefs.EntryObject, false, true, "", "fp-uploaded", fresh, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newGuardEnv(t)
			if tt.item {
				e.item(t, "d/a.txt", "fp-base", tt.dirty)
			}
			if tt.presnap != "" {
				e.g.snaps.put("d/a.txt", tt.presnap)
			}
			if tt.transfer != "" {
				e.g.transfers.put("d/a.txt", tt.transfer)
			}
			switch tt.gap {
			case fresh:
				e.g.gaps.set("d/a.txt")
			case expired:
				e.g.gaps.set("d/a.txt")
				e.g.gaps.now = func() time.Time { return time.Now().Add(2 * gapTTL) }
			}
			e.g.snapshotChanged("d/a.txt", tt.typ)
			if !tt.dirty && e.g.gaps.active("d/a.txt") {
				t.Error("marker kept for a clean item")
			}
			got, _ := e.g.snaps.get("d/a.txt")
			if got != tt.wantSnap {
				t.Errorf("snapshot = %q, want %q", got, tt.wantSnap)
			}
		})
	}
	t.Run("cache not attached", func(t *testing.T) {
		g := NewGuardFs(context.Background(), newFakeDriveFs())
		g.snapshotChanged("a", rclonefs.EntryObject) // must not panic
		if g.snaps.size() != 0 {
			t.Error("snapshot taken without a cache")
		}
	})
}

// TestGuard_PollNotificationSnapshots: a change reported by the remote's own
// ChangeNotify (the Drive poll) takes the snapshot, then reaches the VFS.
func TestGuard_PollNotificationSnapshots(t *testing.T) {
	n := &notifyingFake{fakeDriveFs: newFakeDriveFs()}
	g := NewGuardFs(context.Background(), n)
	meta := t.TempDir()
	g.cache.Store(&guardCache{probe: cacheprobe.New(meta), dataRoot: t.TempDir()})
	e := &guardEnv{g: g, meta: meta}
	e.item(t, "a.txt", "fp-base", true)
	var snapAtVFS string
	g.Features().ChangeNotify(context.Background(), func(p string, _ rclonefs.EntryType) {
		snapAtVFS, _ = g.snaps.get(p) // the snapshot must exist before the VFS hears of it
	}, make(chan time.Duration))
	n.fn("a.txt", rclonefs.EntryObject)
	if snapAtVFS != "fp-base" {
		t.Errorf("snapshot when the VFS was told = %q, want fp-base", snapAtVFS)
	}
}

// putHookFs runs after is called after every Put reached the remote.
type putHookFs struct {
	*fakeDriveFs
	after func()
}

func (h *putHookFs) Put(ctx context.Context, in io.Reader, src rclonefs.ObjectInfo, opts ...rclonefs.OpenOption) (rclonefs.Object, error) {
	o, err := h.fakeDriveFs.Put(ctx, in, src, opts...)
	h.after()
	return o, err
}

// TestGuard_UploadWindows: a notification for a dirty path that arrives right
// after the remote Put returned (before the upload is recorded), or right
// after the upload returned (rclone has not cleared Dirty), leaves no
// snapshot behind, so the next edit does not conflict with our own upload.
func TestGuard_UploadWindows(t *testing.T) {
	h := &putHookFs{fakeDriveFs: newFakeDriveFs()}
	g := NewGuardFs(context.Background(), h)
	e := &guardEnv{g: g, f: h.fakeDriveFs, data: t.TempDir(), meta: t.TempDir()}
	g.cache.Store(&guardCache{probe: cacheprobe.New(e.meta), dataRoot: e.data})
	e.item(t, "new.txt", "fp-old", true)
	g.transfers.put("new.txt", "fp-old")
	var inWindow string
	h.after = func() {
		g.snapshotChanged("new.txt", rclonefs.EntryObject) // before recordTransfer
		inWindow, _ = g.snaps.get("new.txt")
	}
	if _, err := g.Put(context.Background(), strings.NewReader(localEdit), localSrc("new.txt")); err != nil {
		t.Fatal(err)
	}
	if inWindow != "fp-old" {
		t.Fatalf("the test did not exercise the window: snapshot inside Put = %q", inWindow)
	}
	if got, ok := g.snaps.get("new.txt"); ok {
		t.Errorf("snapshot %q survived the upload", got)
	}
	// After the upload, rclone still shows Dirty with the old fingerprint.
	g.snapshotChanged("new.txt", rclonefs.EntryObject)
	if got, ok := g.snaps.get("new.txt"); ok {
		t.Errorf("snapshot %q taken in the gap after the upload", got)
	}
}
