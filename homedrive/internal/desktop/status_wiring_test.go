package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/cacheprobe"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/pins"
)

// probeFake answers every path with a fixed cache state.
type probeFake struct{ st cacheprobe.State }

func (p probeFake) Lookup(string) cacheprobe.Info { return cacheprobe.Info{State: p.st} }

// probeMount is a pin mount with a cache probe.
type probeMount struct{ pinMount }

func (probeMount) PinProbe() pins.CacheProbe { return probeFake{cacheprobe.Partial} }

// TestRun_StatusWiring checks that Run serves /v1/status from the pin
// service, the feed and the mount's probe, that the "cache" token is offered
// with a probe, and that a pin reaches the change feed as a subtree record.
func TestRun_StatusWiring(t *testing.T) {
	cfg, env := runFixture(t)
	f := newFakeMount()
	deps, _ := newDeps(env, f, &fakeNotifier{})
	fd := feed.New(feed.Options{})
	deps.Feed = fd
	pm := probeMount{pinMount{statsMount{f, control.CacheStats{}}}}
	deps.Mounter = mounterFunc(func(Spec) (Mount, error) { return pm, nil })

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- Run(ctx, cfg, deps) }()
	sock := filepath.Join(cfg.RuntimeDir, control.SocketName)
	waitFor(t, "control socket", func() bool { _, err := os.Stat(sock); return err == nil })

	if code, body := unixPost(t, sock, "/v1/pin", `{"paths":["Docs"]}`); code != 200 {
		t.Fatalf("POST /v1/pin = %d %s", code, body)
	}
	code, body := unixPost(t, sock, "/v1/status", `{"paths":["Docs","Docs/a.txt","Other",".."]}`)
	if code != 200 {
		t.Fatalf("POST /v1/status = %d %s", code, body)
	}
	var doc struct {
		Epoch string
		Seq   uint64
		Items []map[string]any
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Items) != 4 || doc.Items[0]["pin"] != "self" || doc.Items[1]["pin"] != "inherited" ||
		doc.Items[1]["pin_root"] != "Docs" || doc.Items[2]["pin"] != nil || doc.Items[2]["cache"] != "partial" ||
		doc.Items[3]["error"] != "invalid_path" {
		t.Errorf("status = %s", body)
	}

	// The pin's subtree record is published after the 250 ms window.
	waitFor(t, "the pin's feed record", func() bool { return fd.Seq() > 0 })
	_, changes := unixGet(t, sock, fmt.Sprintf("/v1/changes?epoch=%s&since=0", doc.Epoch))
	var ch struct{ Changes []feed.Record }
	if err := json.Unmarshal(changes, &ch); err != nil {
		t.Fatal(err)
	}
	has := func(kind feed.Kind, path string) bool {
		for _, rec := range ch.Changes {
			if rec.Kind == kind && rec.Path == path {
				return true
			}
		}
		return false
	}
	if !has(feed.KindSubtree, "Docs") {
		t.Errorf("no subtree record for the pinned folder: %s", changes)
	}
	// The pinner queued the partial file: its queue entry is an item record.
	waitFor(t, "the pinner's item record", func() bool {
		_, b := unixGet(t, sock, fmt.Sprintf("/v1/changes?epoch=%s&since=0", doc.Epoch))
		ch.Changes = nil
		return json.Unmarshal(b, &ch) == nil && has(feed.KindItem, "Docs/a.txt")
	})

	_, mount := unixGet(t, sock, "/v1/mount")
	var md control.MountDoc
	if err := json.Unmarshal(mount, &md); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(md.Features); got != "[cache download_queued pin]" {
		t.Errorf("features = %s", got)
	}

	cancel()
	if err := <-errc; err != nil {
		t.Fatalf("Run: %v", err)
	}
}

// issueGuardMount is a mount whose VFS runs over a GuardFs.
type issueGuardMount struct {
	statsMount
	g *GuardFs
}

func (m issueGuardMount) Guard() *GuardFs { return m.g }

// TestRun_StatusIssueWiring checks that a failed transfer recorded by the
// GuardFs shows as the issue of its path in /v1/status, and that the mount
// document lists transfer_errors.
func TestRun_StatusIssueWiring(t *testing.T) {
	cfg, env := runFixture(t)
	f := newFakeMount()
	deps, _ := newDeps(env, f, &fakeNotifier{})
	g := NewGuardFs(context.Background(), newFakeDriveFs())
	g.issues.Record("a.txt", codeUploadFailed, "upload", errors.New("drive said no"))
	deps.Mounter = mounterFunc(func(Spec) (Mount, error) { return issueGuardMount{statsMount{f, control.CacheStats{}}, g}, nil })

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- Run(ctx, cfg, deps) }()
	sock := filepath.Join(cfg.RuntimeDir, control.SocketName)
	waitFor(t, "control socket", func() bool { _, err := os.Stat(sock); return err == nil })

	_, body := unixPost(t, sock, "/v1/status", `{"paths":["a.txt","b.txt"]}`)
	var doc struct{ Items []map[string]any }
	if err := json.Unmarshal(body, &doc); err != nil || len(doc.Items) != 2 {
		t.Fatalf("status = %s (%v)", body, err)
	}
	is, _ := doc.Items[0]["issue"].(map[string]any)
	if is["code"] != "upload_failed" || is["op"] != "upload" || is["message"] != "drive said no" || is["tries"] != float64(1) {
		t.Errorf("issue of a.txt = %v", doc.Items[0]["issue"])
	}
	if doc.Items[1]["issue"] != nil {
		t.Errorf("issue of b.txt = %v", doc.Items[1]["issue"])
	}
	var mount []byte
	waitFor(t, "the mount document", func() bool {
		c, b := unixGet(t, sock, "/v1/mount")
		mount = b
		return c == 200
	})
	if !strings.Contains(string(mount), `"transfer_errors"`) {
		t.Errorf("mount document lacks transfer_errors: %s", mount)
	}
	cancel()
	if err := <-errc; err != nil {
		t.Fatalf("Run: %v", err)
	}
}
