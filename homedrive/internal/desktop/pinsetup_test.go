package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/pins"
)

// tinyFS is a pins.FS with one folder: Docs/a.txt (10 bytes).
type tinyFS struct{}

func (tinyFS) Stat(_ context.Context, p string) (pins.Entry, error) {
	switch p {
	case "Docs":
		return pins.Entry{Name: "Docs", IsDir: true}, nil
	case "Docs/a.txt":
		return pins.Entry{Name: "a.txt", Size: 10}, nil
	}
	return pins.Entry{}, pins.ErrNotExist
}

func (tinyFS) ReadDir(_ context.Context, p string) ([]pins.Entry, error) {
	if p != "Docs" {
		return nil, pins.ErrNotExist
	}
	return []pins.Entry{{Name: "a.txt", Size: 10}}, nil
}

func (tinyFS) ReadFile(context.Context, string, int64) error { return nil }

// pinMount is a fake mount that offers a VFS to the pinner.
type pinMount struct{ statsMount }

func (pinMount) PinFS() pins.FS { return tinyFS{} }

func unixPost(t *testing.T, sock, path, body string) (int, []byte) {
	t.Helper()
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}}}
	resp, err := c.Post("http://agent"+path, "application/json", bytes.NewBufferString(body))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestRun_PinEndpoints(t *testing.T) {
	cfg, env := runFixture(t)
	f := newFakeMount()
	deps, _ := newDeps(env, f, &fakeNotifier{})
	pm := pinMount{statsMount{f, control.CacheStats{}}}
	deps.Mounter = mounterFunc(func(Spec) (Mount, error) { return pm, nil })
	var svc *pins.Service
	deps.PinsSetup = func(s *pins.Service) { svc = s }

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- Run(ctx, cfg, deps) }()
	sock := filepath.Join(cfg.RuntimeDir, control.SocketName)
	waitFor(t, "control socket", func() bool { _, err := os.Stat(sock); return err == nil })

	if code, body := unixPost(t, sock, "/v1/pin", `{"paths":["Docs"]}`); code != 200 {
		t.Fatalf("POST /v1/pin = %d %s", code, body)
	}
	if st := svc.PinState("Docs/a.txt"); st.Kind != pins.PinnedInherited || st.Root != "Docs" {
		t.Errorf("PinState = %+v", st)
	}
	if _, err := os.Stat(filepath.Join(cfg.StateDir, "pins.json")); err != nil {
		t.Errorf("pin store not written under state_dir: %v", err)
	}
	_, body := unixGet(t, sock, "/v1/mount")
	var doc control.MountDoc
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Cache.PinnedBytes == nil || *doc.Cache.PinnedBytes != 10 || doc.Cache.PinLimitBytes == nil ||
		*doc.Cache.PinLimitBytes != (1<<30)*4/5 || len(doc.Features) != 2 {
		t.Errorf("mount doc = %s", body)
	}
	if code, body := unixPost(t, sock, "/v1/unpin", `{"paths":["Docs/a.txt"]}`); code != 409 {
		t.Errorf("unpin of an inherited pin = %d %s, want 409", code, body)
	}

	cancel()
	if err := <-errc; err != nil {
		t.Fatalf("Run: %v", err)
	}
}
