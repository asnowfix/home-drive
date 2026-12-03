package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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

func TestPeerCheck_RejectsOtherUID(t *testing.T) {
	tests := []struct {
		name     string
		check    func(*net.UnixConn) error
		wantOpen bool
	}{
		{"DefaultSameUID", nil, true},
		{"AcceptingFake", func(*net.UnixConn) error { return nil }, true},
		{"OtherUIDFake", func(*net.UnixConn) error { return ErrPeerRejected }, false},
		{"OtherUIDViaSameUserCheck", sameUserCheck(os.Getuid() + 1), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, c, _ := startServer(t, func(o *Options) { o.PeerCheck = tc.check })
			resp, err := c.Get("http://agent/healthz")
			if resp != nil {
				_ = resp.Body.Close()
			}
			if tc.wantOpen && err != nil {
				t.Fatalf("same-UID request failed: %v", err)
			}
			if !tc.wantOpen && err == nil {
				t.Fatal("a rejected peer must have its connection closed")
			}
		})
	}
}

func TestMount_Document(t *testing.T) {
	srv, c, _ := startServer(t, nil)
	if err := srv.Handle(http.MethodGet, "/v1/mount", http.NotFoundHandler()); err == nil {
		t.Error("duplicate registration must fail")
	}
	code, body := get(t, c, "/v1/mount")
	if code != http.StatusOK {
		t.Fatalf("status = %d: %s", code, body)
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	checks := map[string]any{
		"schema": "1.0", "api": "v1", "epoch": srv.Epoch(), "seq": float64(0),
		"ts": "2026-12-03T09:00:00Z", "version": "9.9.9", "state": "mounted",
		"mount_point": "/home/u/HomeDrive", "quota": nil,
	}
	for k, want := range checks {
		if got, ok := m[k]; !ok || got != want {
			t.Errorf("%s = %v (present %v), want %v", k, got, ok, want)
		}
	}
	if f, ok := m["features"].([]any); !ok || len(f) != 0 {
		t.Errorf("features = %v, want []", m["features"])
	}
	if len(srv.Epoch()) != 8 {
		t.Errorf("epoch %q", srv.Epoch())
	}
	cache := m["cache"].(map[string]any)
	if cache["used_bytes"] != float64(10) || cache["cap_bytes"] != float64(1000) || cache["files"] != float64(2) ||
		cache["out_of_space"] != false || cache["pinned_bytes"] != nil || cache["pin_limit_bytes"] != nil {
		t.Errorf("cache = %v", cache)
	}
	up := m["uploads"].(map[string]any)
	if up["queued"] != float64(3) || up["in_progress"] != float64(1) || up["retrying"] != float64(0) {
		t.Errorf("uploads = %v", up)
	}
	drive := m["drive"].(map[string]any)
	if drive["reachable"] != nil || drive["last_ok"] != nil || drive["last_error"] != nil {
		t.Errorf("drive = %v", drive)
	}
}

func TestMount_StatesAndStarting(t *testing.T) {
	tests := []struct {
		name     string
		stats    StatsSource
		state    State
		wantCode int
		wantBody string
	}{
		{"NoStatsSource", nil, StateMounted, 503, CodeStarting},
		{"VFSNotReady", &fakeStats{}, StateMounted, 503, CodeStarting},
		{"StateStarting", &fakeStats{ok: true}, StateStarting, 503, CodeStarting},
		{"Mounted", &fakeStats{ok: true}, StateMounted, 200, `"state":"mounted"`},
		{"Stopping", &fakeStats{ok: true}, StateStopping, 200, `"state":"stopping"`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv, c, _ := startServer(t, func(o *Options) { o.Stats = tc.stats })
			srv.SetState(tc.state)
			code, body := get(t, c, "/v1/mount")
			if code != tc.wantCode || !strings.Contains(string(body), tc.wantBody) {
				t.Fatalf("got %d %s", code, body)
			}
			if code == 503 && !strings.Contains(string(body), `"error"`) {
				t.Errorf("503 body lacks error: %s", body)
			}
		})
	}
}

func TestMount_ContributorsAndSeq(t *testing.T) {
	srv, c, _ := startServer(t, nil)
	srv.AddContributor(&fakeContrib{feats: []string{"pin", "cache"}, pin: 42})
	srv.AddContributor(&fakeContrib{feats: []string{"cache", "upload"}})
	srv.SetSeqSource(fakeSeq(1042))
	_, body := get(t, c, "/v1/mount")
	var doc MountDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(doc.Features, ","); got != "cache,pin,upload" {
		t.Errorf("features = %q, want merged sorted unique", got)
	}
	if doc.Seq != 1042 || doc.Cache.PinnedBytes == nil {
		t.Errorf("doc = %+v", doc)
	}
}

func TestStatsCache_TTL(t *testing.T) {
	calls := 0
	src := statsFunc(func() (CacheStats, bool) { calls++; return CacheStats{Files: calls}, true })
	now := time.Unix(0, 0)
	srv, c, _ := startServer(t, func(o *Options) {
		o.Stats, o.StatsTTL, o.Now = src, time.Second, func() time.Time { return now }
	})
	get(t, c, "/v1/mount")
	get(t, c, "/v1/mount")
	if calls != 1 {
		t.Fatalf("Stats called %d times inside the TTL, want 1", calls)
	}
	now = now.Add(2 * time.Second)
	get(t, c, "/v1/mount")
	if calls != 2 {
		t.Fatalf("Stats called %d times after the TTL, want 2", calls)
	}
	_ = srv
}

type statsFunc func() (CacheStats, bool)

func (f statsFunc) CacheStats() (CacheStats, bool) { return f() }

func TestRouting_ErrorsAndLimits(t *testing.T) {
	srv, c, _ := startServer(t, nil)
	if err := srv.Handle(http.MethodPost, "/v1/echo", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.ReadAll(r.Body); err != nil {
			WriteError(w, http.StatusRequestEntityTooLarge, CodeBodyTooLarge, "too large")
			return
		}
		WriteJSON(w, http.StatusOK, map[string]string{"ok": "1"})
	})); err != nil {
		t.Fatal(err)
	}
	post := func(path string, n int) (int, string) {
		resp, err := c.Post("http://agent"+path, "application/json", bytes.NewReader(make([]byte, n)))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	tests := []struct {
		name      string
		do        func() (int, string)
		wantCode  int
		wantCode2 string
	}{
		{"UnknownPath", func() (int, string) { b, _ := getBody(c, "/nope"); return b.code, b.body }, 404, CodeNotFound},
		{"WrongMethod", func() (int, string) { return post("/v1/mount", 0) }, 405, CodeMethodNotAllowed},
		{"BodyAtLimit", func() (int, string) { return post("/v1/echo", maxBodyBytes) }, 200, ""},
		{"BodyOverLimit", func() (int, string) { return post("/v1/echo", maxBodyBytes+1) }, 413, CodeBodyTooLarge},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			code, body := tc.do()
			if code != tc.wantCode {
				t.Fatalf("code = %d (%s), want %d", code, body, tc.wantCode)
			}
			if tc.wantCode2 != "" {
				var e map[string]string
				if err := json.Unmarshal([]byte(body), &e); err != nil || e["code"] != tc.wantCode2 || e["error"] == "" {
					t.Errorf("error body = %s", body)
				}
			}
		})
	}
}

type resp struct {
	code int
	body string
}

func getBody(c *http.Client, path string) (resp, error) {
	r, err := c.Get("http://agent" + path)
	if err != nil {
		return resp{}, err
	}
	defer func() { _ = r.Body.Close() }()
	b, _ := io.ReadAll(r.Body)
	return resp{r.StatusCode, string(b)}, nil
}

func TestHealthzAndMetrics(t *testing.T) {
	srv, c, _ := startServer(t, nil)
	code, body := get(t, c, "/healthz")
	if code != 200 || !strings.Contains(string(body), `"healthy":true`) {
		t.Errorf("healthz = %d %s", code, body)
	}
	get(t, c, "/v1/mount")
	code, body = get(t, c, "/metrics")
	if code != 200 {
		t.Fatalf("metrics = %d", code)
	}
	for _, want := range []string{
		"homedrive_desktop_cache_used_bytes 10", "homedrive_desktop_cache_cap_bytes 1000",
		"homedrive_desktop_uploads_queued 3", "homedrive_desktop_http_requests_total_mount 1",
	} {
		if !strings.Contains(string(body), want) {
			t.Errorf("metrics lack %q:\n%s", want, body)
		}
	}
	srv.SetState(StateStopping)
	if code, _ := get(t, c, "/healthz"); code != http.StatusServiceUnavailable {
		t.Errorf("healthz while stopping = %d, want 503", code)
	}
}

func TestNewServer_RequiresRuntime(t *testing.T) {
	if _, err := NewServer(Options{}); err == nil {
		t.Fatal("NewServer without a runtime must fail")
	}
}

func TestPeerUID_SameProcess(t *testing.T) {
	sock := filepath.Join(privateDir(t), "s")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		c, err := net.Dial("unix", sock)
		if err == nil {
			defer func() { _ = c.Close() }()
			time.Sleep(200 * time.Millisecond)
		}
	}()
	c, err := ln.(*net.UnixListener).AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if err := sameUserCheck(os.Getuid())(c); err != nil {
		t.Errorf("same-UID check failed: %v", err)
	}
}

func TestDecodeJSON(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantOK   bool
		wantCode int
		wantErr  string
	}{
		{"Valid", `{"paths":["a"]}`, true, 200, ""},
		{"Empty", ``, false, 400, CodeBadRequest},
		{"Malformed", `{"paths":`, false, 400, CodeBadRequest},
		{"TrailingData", `{"paths":[]} {}`, false, 400, CodeBadRequest},
		{"TooLarge", `{"paths":["` + strings.Repeat("a", maxBodyBytes) + `"]}`, false, 413, CodeBodyTooLarge},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var got struct{ Paths []string }
			ok := true
			srv, c, _ := startServer(t, nil)
			if err := srv.Handle(http.MethodPost, "/v1/dec", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if ok = DecodeJSON(w, r, &got); ok {
					WriteJSON(w, 200, got)
				}
			})); err != nil {
				t.Fatal(err)
			}
			resp, err := c.Post("http://agent/v1/dec", "application/json", strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			if ok != tc.wantOK || resp.StatusCode != tc.wantCode {
				t.Fatalf("ok=%v code=%d body=%s", ok, resp.StatusCode, b)
			}
			if tc.wantErr != "" && !strings.Contains(string(b), `"code":"`+tc.wantErr+`"`) {
				t.Errorf("body = %s", b)
			}
		})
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

func TestStats_SlowWalkDoesNotBlockRegistration(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	src := statsFunc(func() (CacheStats, bool) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return CacheStats{}, true
	})
	srv, c, _ := startServer(t, func(o *Options) { o.Stats = src })
	go func() { _, _ = c.Get("http://agent/v1/mount") }()
	<-entered
	done := make(chan error, 1)
	go func() { done <- srv.Handle(http.MethodGet, "/v1/other", http.NotFoundHandler()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("route registration blocked behind VFS.Stats")
	}
	close(release)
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
