package control

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/asnowfix/home-drive/homedrive/internal/tokenlock"
)

func privateDir(t *testing.T) string {
	t.Helper()
	// Short path: a socket path over 107 bytes fails on macOS t.TempDir().
	dir, err := os.MkdirTemp("", "hd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func TestPrepare_Refusals(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T) (dir string, uid int)
		want  error
	}{
		{"OwnedByAnotherUID", func(t *testing.T) (string, int) { return privateDir(t), os.Getuid() + 1 }, ErrRuntimeDirOwner},
		{"GroupReadable", func(t *testing.T) (string, int) {
			d := privateDir(t)
			if err := os.Chmod(d, 0o750); err != nil {
				t.Fatal(err)
			}
			return d, os.Getuid()
		}, ErrRuntimeDirMode},
		{"WorldAccessible", func(t *testing.T) (string, int) {
			d := privateDir(t)
			if err := os.Chmod(d, 0o701); err != nil {
				t.Fatal(err)
			}
			return d, os.Getuid()
		}, ErrRuntimeDirMode},
		{"NotADirectory", func(t *testing.T) (string, int) {
			f := filepath.Join(t.TempDir(), "f")
			if err := os.WriteFile(f, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			return f, os.Getuid()
		}, ErrNotDirectory},
		{"SocketPathTooLong", func(t *testing.T) (string, int) {
			d := filepath.Join(t.TempDir(), strings.Repeat("x", 100))
			if err := os.Mkdir(d, 0o700); err != nil {
				t.Fatal(err)
			}
			return d, os.Getuid()
		}, ErrSocketPathLen},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir, uid := tc.setup(t)
			rt, err := prepare(dir, uid)
			if rt != nil {
				rt.Close()
			}
			if !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestPrepare_MissingDir(t *testing.T) {
	if _, err := Prepare(filepath.Join(t.TempDir(), "absent")); err == nil {
		t.Fatal("a missing runtime dir must fail")
	}
}

func TestPrepare_SecondInstanceFails(t *testing.T) {
	dir := privateDir(t)
	first, err := Prepare(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Prepare(dir); !errors.Is(err, tokenlock.ErrHeld) {
		t.Fatalf("second Prepare err = %v, want tokenlock.ErrHeld", err)
	}
	first.Close()
	again, err := Prepare(dir)
	if err != nil {
		t.Fatalf("Prepare after Close: %v", err)
	}
	again.Close()
	again.Close() // idempotent
	var nilRT *Runtime
	nilRT.Close()
}

func TestWriteDiscovery_ContentAndMode(t *testing.T) {
	dir := privateDir(t)
	path := filepath.Join(dir, DiscoveryName)
	want := Discovery{
		Schema: "1.0", API: "v1", Socket: filepath.Join(dir, SocketName),
		MountPoint: "/home/u/HomeDrive", MountPointResolved: "/data/home/u/HomeDrive",
	}
	for i := 0; i < 2; i++ { // second pass replaces the first atomically
		if err := writeDiscovery(path, want); err != nil {
			t.Fatal(err)
		}
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got Discovery
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("discovery = %+v, want %+v", got, want)
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp-") {
			t.Errorf("temp file %q left behind", e.Name())
		}
	}
}
