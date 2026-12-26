package main

import (
	"context"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/pins"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/status"
)

// memPinFS is a minimal pins.FS: files maps a path to its size, directories
// are implied.
type memPinFS map[string]int64

func (m memPinFS) Stat(_ context.Context, p string) (pins.Entry, error) {
	if n, ok := m[p]; ok {
		return pins.Entry{Name: p, Size: n}, nil
	}
	for q := range m {
		if strings.HasPrefix(q, p+"/") {
			return pins.Entry{Name: p, IsDir: true}, nil
		}
	}
	return pins.Entry{}, pins.ErrNotExist
}

func (m memPinFS) ReadDir(_ context.Context, p string) ([]pins.Entry, error) {
	var out []pins.Entry
	for q, n := range m {
		if rest, ok := strings.CutPrefix(q, p+"/"); ok && !strings.Contains(rest, "/") {
			out = append(out, pins.Entry{Name: rest, Size: n})
		}
	}
	return out, nil
}

func (m memPinFS) ReadFile(context.Context, string, int64) error { return nil }

// TestCtlDesktop_RealHandlers drives `ctl desktop` against the real control
// server with the real status and pins handlers (fake pin FS, no VFS).
func TestCtlDesktop_RealHandlers(t *testing.T) {
	dir, err := os.MkdirTemp("", "hd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	rt, err := control.Prepare(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	srv, err := control.NewServer(control.Options{
		Runtime: rt, MountPoint: "/m", MountPointResolved: "/m", Version: "t", CacheCapBytes: 1000, Log: log,
		PeerCheck: func(*net.UnixConn) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	svc, err := pins.NewService(pins.Options{
		FS: memPinFS{"Photos/a.jpg": 100, "Photos/b.jpg": 100, "Big/x.bin": 900}, CapBytes: 1000, Log: log,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.RegisterHandlers(srv); err != nil {
		t.Fatal(err)
	}
	if err := status.New(status.Options{Pins: svc}).Install(srv); err != nil {
		t.Fatal(err)
	}
	srv.SetState(control.StateMounted)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
	})

	run := func(args ...string) (string, error) {
		return runDesktop(t, nil, append([]string{"--runtime-dir", dir}, args...)...)
	}
	out, err := run("pin", "/m/Photos")
	if err != nil || !strings.Contains(out, "pinned: /m/Photos") || !strings.Contains(out, "200 B of 800 B limit") {
		t.Fatalf("pin out=%q err=%v", out, err)
	}
	out, err = runTop(t, "pin", "--runtime-dir", dir)
	if err != nil || !strings.Contains(out, "200 B  /m/Photos") || !strings.Contains(out, "pinned total: 200 B of 800 B limit") {
		t.Fatalf("pin list out=%q err=%v", out, err)
	}
	out, err = run("status", "/m/Photos/a.jpg", "/m/Other")
	if err != nil || !strings.Contains(out, "inherited (from Photos)") || !strings.Contains(out, "pinned:   no") {
		t.Fatalf("status out=%q err=%v", out, err)
	}
	_, err = run("pin", "/m/Big")
	if err == nil || !strings.Contains(err.Error(), "Not pinned: ") || !strings.Contains(err.Error(), "pin limit:    800 B") {
		t.Fatalf("pin_limit err=%v", err)
	}
	_, err = run("unpin", "/m/Photos/a.jpg")
	if err == nil || !strings.Contains(err.Error(), "pinned through: Photos") {
		t.Fatalf("pinned_by_ancestor err=%v", err)
	}
	_, err = run("pin", "/m/Nope")
	if err == nil || !strings.Contains(err.Error(), "(not_found)") {
		t.Fatalf("not_found err=%v", err)
	}
	out, err = run("unpin", "/m/Photos")
	if err != nil || !strings.Contains(out, "unpinned: /m/Photos") {
		t.Fatalf("unpin out=%q err=%v", out, err)
	}
}
