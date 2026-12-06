package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
)

// fakeAgent is a desktop control server on a Unix listener. Socket paths are
// limited to 107 bytes, so the runtime dir is a short os.MkdirTemp dir.
type fakeAgent struct {
	dir  string
	mu   sync.Mutex
	reqs []string // "METHOD path body"
}

// startFakeAgent serves handler on <dir>/control.sock and writes desktop.json

// for the mount at mount (resolved is mount_point_resolved).

func startFakeAgent(t *testing.T, mount, resolved string, h http.HandlerFunc) *fakeAgent {
	t.Helper()
	dir, err := os.MkdirTemp("", "hd")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	f := &fakeAgent{dir: dir}
	sock := filepath.Join(dir, control.SocketName)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.reqs = append(f.reqs, r.Method+" "+r.URL.Path+" "+string(body))
		f.mu.Unlock()
		h(w, r)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	disc, _ := json.Marshal(control.Discovery{Schema: "1.0", API: "v1", Socket: sock,
		MountPoint: mount, MountPointResolved: resolved})
	if err := os.WriteFile(filepath.Join(dir, control.DiscoveryName), disc, 0o600); err != nil {
		t.Fatalf("write discovery: %v", err)
	}
	return f
}

func (f *fakeAgent) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reqs...)
}

func replyJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// runDesktop executes `ctl desktop <args>` and returns stdout and the error.

func runDesktop(t *testing.T, env map[string]string, args ...string) (string, error) {
	t.Helper()
	old := desktopEnvFunc
	desktopEnvFunc = func() (desktop.Env, error) {
		return desktop.Env{Getenv: func(k string) string { return env[k] }, Home: "/nonexistent"}, nil
	}
	t.Cleanup(func() { desktopEnvFunc = old })
	var out bytes.Buffer
	cmd := newCtlCmd()
	cmd.SetOut(&out)
	cmd.SetErr(io.Discard)
	cmd.SetArgs(append([]string{"desktop"}, args...))
	err := cmd.Execute()
	return out.String(), err
}

func TestDesktopRuntimeDir_Precedence(t *testing.T) {
	env := desktop.Env{Home: "/h", Getenv: func(k string) string {
		return map[string]string{"HOMEDRIVE_RUNTIME_DIR": "/from/env", "XDG_RUNTIME_DIR": "/run/user/1"}[k]
	}}
	if got := desktopRuntimeDir("/from/flag", env); got != "/from/flag" {
		t.Errorf("flag: got %q", got)
	}
	if got := desktopRuntimeDir("", env); got != "/from/env" {
		t.Errorf("env: got %q", got)
	}
	env.Getenv = func(k string) string { return map[string]string{"XDG_RUNTIME_DIR": "/run/user/1"}[k] }
	if got := desktopRuntimeDir("", env); got != "/run/user/1/home-drive" {
		t.Errorf("default: got %q", got)
	}
}

func TestCtlDesktop_Discovery(t *testing.T) {
	f := startFakeAgent(t, "/m", "/m", func(w http.ResponseWriter, _ *http.Request) {
		replyJSON(w, 200, `{"api":"v1","state":"mounted","mount_point":"/m"}`)
	})
	tests := []struct {
		name string
		env  map[string]string
		args []string
	}{
		{"flag", nil, []string{"--runtime-dir", f.dir, "mount"}},
		{"env var", map[string]string{"HOMEDRIVE_RUNTIME_DIR": f.dir}, []string{"mount"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, err := runDesktop(t, tt.env, tt.args...)
			if err != nil || !strings.Contains(out, "mounted") {
				t.Fatalf("out=%q err=%v", out, err)
			}
		})
	}
	t.Run("missing discovery file", func(t *testing.T) {
		_, err := runDesktop(t, nil, "--runtime-dir", t.TempDir(), "mount")
		if err == nil || !strings.Contains(err.Error(), "no desktop agent found") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("dead socket", func(t *testing.T) {
		dir, _ := os.MkdirTemp("", "hd")
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		d, _ := json.Marshal(control.Discovery{Socket: filepath.Join(dir, "gone.sock"), MountPoint: "/m"})
		_ = os.WriteFile(filepath.Join(dir, control.DiscoveryName), d, 0o600)
		_, err := runDesktop(t, nil, "--runtime-dir", dir, "mount")
		if err == nil || !strings.Contains(err.Error(), "did not answer") {
			t.Fatalf("err = %v", err)
		}
	})
}
