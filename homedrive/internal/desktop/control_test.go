package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	"github.com/asnowfix/home-drive/homedrive/internal/tokenlock"
)

// statsMount adds control.StatsSource to the shared fake mount.
type statsMount struct {
	*fakeMount
	stats control.CacheStats
}

func (s statsMount) CacheStats() (control.CacheStats, bool) { return s.stats, true }

func unixGet(t *testing.T, sock, path string) (int, []byte) {
	t.Helper()
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}}}
	resp, err := c.Get("http://agent" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestRun_ControlServerLifecycle(t *testing.T) {
	cfg, env := runFixture(t)
	f := newFakeMount()
	deps, _ := newDeps(env, f, &fakeNotifier{})
	deps.Version = "1.2.3"
	sm := statsMount{f, control.CacheStats{UsedBytes: 7, Files: 1}}
	deps.Mounter = mounterFunc(func(Spec) (Mount, error) { return sm, nil })

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- Run(ctx, cfg, deps) }()

	sock := filepath.Join(cfg.RuntimeDir, control.SocketName)
	disco := filepath.Join(cfg.RuntimeDir, control.DiscoveryName)
	waitFor(t, "discovery file", func() bool { _, err := os.Stat(disco); return err == nil })

	code, body := unixGet(t, sock, "/v1/mount")
	if code != 200 {
		t.Fatalf("GET /v1/mount = %d %s", code, body)
	}
	var doc control.MountDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.State != control.StateMounted || doc.Version != "1.2.3" || doc.MountPoint != cfg.MountPoint ||
		doc.Cache.UsedBytes != 7 || doc.Cache.CapBytes != 1<<30 {
		t.Errorf("doc = %+v", doc)
	}
	var d control.Discovery
	raw, _ := os.ReadFile(disco)
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	if d.Socket != sock || d.MountPoint != cfg.MountPoint || d.MountPointResolved == "" {
		t.Errorf("discovery = %+v", d)
	}

	cancel()
	if err := <-errc; err != nil {
		t.Fatalf("Run: %v", err)
	}
	if _, err := os.Lstat(sock); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket must be gone after shutdown: %v", err)
	}
	if _, err := os.Stat(disco); err != nil {
		t.Errorf("discovery file must stay in place: %v", err)
	}
	rt, err := control.Prepare(cfg.RuntimeDir)
	if err != nil {
		t.Fatalf("discovery lock not released: %v", err)
	}
	rt.Close()
}

type mounterFunc func(Spec) (Mount, error)

func (f mounterFunc) Mount(_ context.Context, s Spec) (Mount, error) { return f(s) }

func TestRun_ControlStartupRefusals(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, cfg *Config)
		want  error
	}{
		{"RuntimeDirGroupReadable", func(t *testing.T, cfg *Config) {
			mustMkdir(t, cfg.RuntimeDir)
			if err := os.Chmod(cfg.RuntimeDir, 0o750); err != nil {
				t.Fatal(err)
			}
		}, control.ErrRuntimeDirMode},
		{"DiscoveryLockHeld", func(t *testing.T, cfg *Config) {
			mustMkdir(t, cfg.RuntimeDir)
			l, err := tokenlock.Acquire(filepath.Join(cfg.RuntimeDir, control.DiscoveryName))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = l.Release() })
		}, tokenlock.ErrHeld},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, env := runFixture(t)
			deps, fm := newDeps(env, newFakeMount(), nil)
			tc.setup(t, cfg)
			err := Run(context.Background(), cfg, deps)
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if fm.spec != (Spec{}) {
				t.Error("nothing may be mounted after a failed check")
			}
		})
	}
}

func TestResolveMountPoint_Symlinked(t *testing.T) {
	root := t.TempDir()
	real := filepath.Join(root, "real")
	mustMkdir(t, real)
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Skip("symlinks unavailable")
	}
	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct{ name, in, want string }{
		{"ParentIsSymlink", filepath.Join(link, "HomeDrive"), filepath.Join(resolvedRoot, "real", "HomeDrive")},
		{"MissingParentFallsBack", filepath.Join(root, "absent", "HomeDrive"), filepath.Join(root, "absent", "HomeDrive")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveMountPoint(tc.in); got != tc.want {
				t.Errorf("resolveMountPoint(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
