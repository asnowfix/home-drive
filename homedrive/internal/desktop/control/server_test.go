package control

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"testing"
	"time"
)

var quietLog = slog.New(slog.NewJSONHandler(io.Discard, nil))

type fakeStats struct {
	st CacheStats
	ok bool
}

func (f *fakeStats) CacheStats() (CacheStats, bool) { return f.st, f.ok }

type fakeContrib struct {
	feats []string
	pin   int64
}

func (f *fakeContrib) Features() []string { return f.feats }

func (f *fakeContrib) ContributeMount(d *MountDoc) {
	d.Cache.PinnedBytes = &f.pin
}

type fakeSeq uint64

func (f fakeSeq) Seq() uint64 { return uint64(f) }

// startServer prepares a runtime dir, starts a server and returns a client
// that talks to its socket.
func startServer(t *testing.T, mod func(*Options)) (*Server, *http.Client, *Runtime) {
	t.Helper()
	rt, err := Prepare(privateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rt.Close)
	opt := Options{
		Runtime: rt, MountPoint: "/home/u/HomeDrive", MountPointResolved: "/data/home/u/HomeDrive",
		Version: "9.9.9", CacheCapBytes: 1000, StatsTTL: -1, Log: quietLog,
		Now:   func() time.Time { return time.Date(2026, 12, 3, 9, 0, 0, 123, time.UTC) },
		Stats: &fakeStats{st: CacheStats{UsedBytes: 10, Files: 2, UploadsQueued: 3, UploadsInProgress: 1}, ok: true},
	}
	if mod != nil {
		mod(&opt)
	}
	srv, err := NewServer(opt)
	if err != nil {
		t.Fatal(err)
	}
	srv.SetState(StateMounted)
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	return srv, unixClient(rt.SocketPath()), rt
}

func unixClient(sock string) *http.Client {
	return &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}},
	}
}

func get(t *testing.T, c *http.Client, path string) (int, []byte) {
	t.Helper()
	resp, err := c.Get("http://agent" + path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestStart_SocketAndDiscovery(t *testing.T) {
	_, c, rt := startServer(t, nil)
	fi, err := os.Stat(rt.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm() != 0o600 {
		t.Errorf("socket mode = %v, want a 0600 socket", fi.Mode())
	}
	fi, err = os.Stat(rt.DiscoveryPath())
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("discovery mode = %v, want 0600", fi.Mode().Perm())
	}
	raw, _ := os.ReadFile(rt.DiscoveryPath())
	var d Discovery
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	want := Discovery{Schema: "1.0", API: "v1", Socket: rt.SocketPath(),
		MountPoint: "/home/u/HomeDrive", MountPointResolved: "/data/home/u/HomeDrive"}
	if d != want {
		t.Errorf("discovery = %+v, want %+v", d, want)
	}
	if code, _ := get(t, c, "/healthz"); code != http.StatusOK {
		t.Errorf("healthz = %d", code)
	}
}

func TestStart_StaleSocket(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T, sock string)
		wantErr bool
	}{
		{"StaleSocketReplaced", func(t *testing.T, sock string) {
			ln, err := net.Listen("unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			ln.(*net.UnixListener).SetUnlinkOnClose(false) // leave the file behind, as a crash would
			_ = ln.Close()
		}, false},
		{"RegularFileRefused", func(t *testing.T, sock string) {
			if err := os.WriteFile(sock, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rt, err := Prepare(privateDir(t))
			if err != nil {
				t.Fatal(err)
			}
			defer rt.Close()
			tc.setup(t, rt.SocketPath())
			srv, err := NewServer(Options{Runtime: rt, Log: quietLog})
			if err != nil {
				t.Fatal(err)
			}
			err = srv.Start()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Start err = %v, wantErr %v", err, tc.wantErr)
			}
			if err == nil {
				_ = srv.Shutdown(context.Background())
			}
		})
	}
}

func TestShutdown_RemovesSocketKeepsDiscovery(t *testing.T) {
	srv, _, rt := startServer(t, nil)
	if err := srv.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(rt.SocketPath()); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("socket still present: %v", err)
	}
	if _, err := os.Stat(rt.DiscoveryPath()); err != nil {
		t.Errorf("discovery file must stay: %v", err)
	}
}

func TestNewServer_RequiresRuntime(t *testing.T) {
	if _, err := NewServer(Options{}); err == nil {
		t.Fatal("NewServer without a runtime must fail")
	}
}

func TestShutdown_CancelsRequestContexts(t *testing.T) {
	srv, c, _ := startServer(t, nil)
	entered := make(chan struct{})
	if err := srv.Handle(http.MethodGet, "/v1/hang", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-r.Context().Done()
		WriteError(w, 503, CodeStarting, "stopping")
	})); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = c.Get("http://agent/v1/hang") }()
	<-entered
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if time.Since(start) > time.Second {
		t.Errorf("Shutdown took %v with a hanging handler", time.Since(start))
	}
	select {
	case <-srv.Done():
	default:
		t.Error("Done must be closed after Shutdown")
	}
}

func TestServe_FatalErrorSurfaces(t *testing.T) {
	srv, _, _ := startServer(t, nil)
	// Closing the listener out from under Serve makes Accept fail with an
	// error other than ErrServerClosed.
	srv.listenMu.Lock()
	_ = srv.ln.Close()
	srv.listenMu.Unlock()
	select {
	case err := <-srv.Err():
		if err == nil {
			t.Fatal("nil error")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("fatal Serve error was not surfaced")
	}
}
