package desktop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/pins"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs"
)

// pinVFS builds a real rclone VFS (cache mode full, like the mount) over a
// local-backend directory, without FUSE and without any network.
// probeBigSize is large enough that reading a few bytes leaves most of the
// file uncached.
const probeBigSize = 32 << 20

func pinVFS(t *testing.T) (*vfs.VFS, string, string) {
	t.Helper()
	sandbox := t.TempDir()
	home := filepath.Join(sandbox, "home")
	for _, k := range []string{"HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		t.Setenv(k, home)
	}
	remote := filepath.Join(sandbox, "remote")
	files := map[string]string{
		"Docs/a.txt": "alpha", "Docs/sub/b.txt": "bravo!", "other.txt": "zzz", "ops.txt": "operations",
		"probe/untouched.bin": "u", "probe/full.bin": strings.Repeat("f", 2048), "probe/empty.txt": "",
		"probe/big.bin": strings.Repeat("b", probeBigSize), "probe/dirty.txt": "original", "probe/clean2.txt": "control",
	}
	for p, body := range files {
		full := filepath.Join(remote, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	spec := Spec{
		Remote: remote, TokenFile: filepath.Join(sandbox, "cfg", "rclone.conf"), CacheDir: filepath.Join(sandbox, "cache"),
		CacheMaxSize: 1 << 30, CacheMaxAge: noAgeLimit, CachePoll: time.Minute, PollInterval: time.Minute,
	}
	for _, d := range []string{spec.CacheDir, filepath.Dir(spec.TokenFile)} {
		mustMkdir(t, d)
	}
	if err := prepareRclone(spec); err != nil {
		t.Fatal(err)
	}
	f, err := rclonefs.NewFs(context.Background(), remote)
	if err != nil {
		t.Fatal(err)
	}
	// rclone saves a file's ranges when it closes the cache item, which is
	// --vfs-handle-caching after the last handle closed (5 s by default):
	// shorten it so the tests do not wait for it.
	opt := vfsOptions(spec)
	opt.HandleCaching = rclonefs.Duration(100 * time.Millisecond)
	// Keep dirty items dirty: the fingerprint pin needs one that is not
	// uploaded before the test has looked at it. No subtest on this shared
	// VFS may therefore rely on an upload happening.
	opt.WriteBack = rclonefs.Duration(time.Hour)
	v := vfs.New(context.Background(), f, opt)
	t.Cleanup(v.Shutdown)
	return v, spec.CacheDir, remote
}

// TestVFSPinFS shares one VFS between its subtests: rclone's global options
// are initialised once per process (prepareRclone), and the subtests need
// the same cache directory.
func TestVFSPinFS_RealVFS(t *testing.T) {
	v, cacheDir, remote := pinVFS(t)
	t.Run("operations", func(t *testing.T) { vfsPinFSOperations(t, v) })
	t.Run("cacheprobe", func(t *testing.T) { cacheProbeOnRealVFS(t, v) })
	t.Run("fingerprint", func(t *testing.T) { fingerprintOnRealVFS(t, v, remote) })
	t.Run("pinner", func(t *testing.T) { pinnerOnRealVFS(t, v, cacheDir) })
}

func vfsPinFSOperations(t *testing.T, v *vfs.VFS) {
	fsys := vfsPinFS{v: v}
	ctx := context.Background()

	e, err := fsys.Stat(ctx, "Docs/a.txt")
	if err != nil || e.IsDir || e.Size != 5 {
		t.Fatalf("Stat file = %+v, %v", e, err)
	}
	if e, err = fsys.Stat(ctx, "Docs"); err != nil || !e.IsDir {
		t.Fatalf("Stat dir = %+v, %v", e, err)
	}
	ents, err := fsys.ReadDir(ctx, "Docs")
	if err != nil || len(ents) != 2 {
		t.Fatalf("ReadDir = %+v, %v", ents, err)
	}
	for _, p := range []string{"missing", "Docs/missing.txt"} {
		if _, err := fsys.Stat(ctx, p); !errors.Is(err, pins.ErrNotExist) {
			t.Errorf("Stat(%q) err = %v, want ErrNotExist", p, err)
		}
	}
	if _, err := fsys.ReadDir(ctx, "Docs/a.txt"); err == nil {
		t.Error("ReadDir of a file: want an error")
	}
	if err := fsys.ReadFile(ctx, "ops.txt", 1); err != nil {
		t.Errorf("touch: %v", err)
	}
	if err := fsys.ReadFile(ctx, "ops.txt", -1); err != nil {
		t.Errorf("full read: %v", err)
	}
	if err := fsys.ReadFile(ctx, "nope", -1); !errors.Is(err, pins.ErrNotExist) {
		t.Errorf("read of a missing file: %v", err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := fsys.ReadFile(cancelled, "ops.txt", -1); !errors.Is(err, context.Canceled) {
		t.Errorf("read with a cancelled context: %v", err)
	}
}

// pinnerOnRealVFS pins a folder through the service on a real VFS and checks
// the pinner made its files resident in the disk cache, which the unpinned
// file is not.
func pinnerOnRealVFS(t *testing.T, v *vfs.VFS, cacheDir string) {
	svc, err := pins.NewService(pins.Options{
		Dir: t.TempDir(), FS: vfsPinFS{v: v}, CapBytes: 1 << 30, Log: quietLog, Probe: probeFor0(t, v),
		Debounce: time.Millisecond, Interval: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	svc.Start(ctx)
	defer func() { cancel(); svc.Stop() }()
	res, err := svc.Pin(ctx, []string{"Docs"})
	if err != nil || res.PinnedBytes != 11 {
		t.Fatalf("Pin = %+v, %v", res, err)
	}
	waitFor(t, "files resident in the cache", func() bool {
		n := 0
		for _, f := range findFiles(t, filepath.Join(cacheDir, "vfs")) {
			if strings.HasSuffix(f, "a.txt") || strings.HasSuffix(f, "b.txt") {
				n++
			}
		}
		return n == 2 && svc.QueueLen() == 0
	})
	for _, f := range findFiles(t, filepath.Join(cacheDir, "vfs")) {
		if strings.HasSuffix(f, "other.txt") {
			t.Errorf("unpinned file is in the cache: %s", f)
		}
	}
}

func probeFor0(t *testing.T, v *vfs.VFS) pins.CacheProbe {
	p, _ := probeFor(t, v)
	return p
}
