package desktop

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
)

// queueMount adds the feed's queue source to statsMount.
type queueMount struct {
	statsMount
	entries []feed.QueueEntry
}

func (q queueMount) Queue(_ context.Context, limit int) ([]feed.QueueEntry, int, error) {
	return q.entries[:min(limit, len(q.entries))], len(q.entries), nil
}

// quietGet is unixGet for goroutines: it never touches t and returns "" on
// any error (the agent shutting down under it is expected).
func quietGet(sock, path string) string {
	c := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", sock)
		}}}
	resp, err := c.Get("http://agent" + path)
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}

// TestRun_ChangeFeedWiring checks that Run installs the feed from Deps.Feed:
// /v1/mount carries seq and the upload tokens, a producer's Emit reaches a
// long-poll, and shutdown does not wait for the held poll.
func TestRun_ChangeFeedWiring(t *testing.T) {
	cfg, env := runFixture(t)
	f := newFakeMount()
	deps, _ := newDeps(env, f, &fakeNotifier{})
	fd := feed.New(feed.Options{})
	deps.Feed = fd
	qm := queueMount{
		statsMount: statsMount{f, control.CacheStats{UsedBytes: 7, Files: 1, UploadsQueued: 1}},
		entries:    []feed.QueueEntry{{Name: "a.txt", Tries: 1}},
	}
	deps.Mounter = mounterFunc(func(Spec) (Mount, error) { return qm, nil })

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- Run(ctx, cfg, deps) }()
	sock := filepath.Join(cfg.RuntimeDir, control.SocketName)
	waitFor(t, "discovery file", func() bool {
		_, err := os.Stat(filepath.Join(cfg.RuntimeDir, control.DiscoveryName))
		return err == nil
	})

	var doc control.MountDoc
	code, body := unixGet(t, sock, "/v1/mount")
	if code != 200 || json.Unmarshal(body, &doc) != nil {
		t.Fatalf("GET /v1/mount = %d %s", code, body)
	}
	if fmt.Sprint(doc.Features) != "[upload upload_retrying]" || doc.Seq != 0 {
		t.Errorf("features=%v seq=%d", doc.Features, doc.Seq)
	}

	// A long-poll started now is woken by a producer's Emit (real clock: the
	// 250 ms coalescing window is the only wait).
	poll := make(chan string, 1)
	go func() {
		poll <- quietGet(sock, "/v1/changes?epoch="+doc.Epoch+"&since=0&wait=20")
	}()
	waitFor(t, "long-poll waiter", func() bool { return fd.Queue() != nil && fd.Queue().Len() == 1 })
	if tr := fd.TransferOf("a.txt"); !tr.Retrying || tr.State != feed.TransferQueued {
		t.Errorf("TransferOf = %+v, want a retrying queued upload from the ticker", tr)
	}
	fd.Emit("docs/x", feed.KindItem)
	select {
	case b := <-poll:
		var ch struct {
			Changes []feed.Record `json:"changes"`
		}
		if err := json.Unmarshal([]byte(b), &ch); err != nil || len(ch.Changes) == 0 {
			t.Fatalf("long-poll answer: %s", b)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the long-poll was not woken")
	}

	// Shutdown must not wait for a held poll (wait=20 s; the deadline below
	// is shorter). The deterministic version of this is in package feed.
	go quietGet(sock, "/v1/changes?epoch="+doc.Epoch+"&since=1&wait=20")
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return while a long-poll was held")
	}
}

// TestPinChangeHook_Kinds: a file change is an item record, a folder change
// a subtree record.
func TestPinChangeHook_Kinds(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		subtree bool
		want    string
	}{
		{"File", "Docs/a.txt", false, "{1 Docs/a.txt item}"},
		{"Folder", "Docs", true, "{1 Docs subtree}"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fd := feed.New(feed.Options{})
			pinChangeHook(fd)(tc.path, tc.subtree)
			waitFor(t, "the record", func() bool { return fd.Seq() > 0 })
			recs, _, err := fd.Poll(context.Background(), 0, 0)
			if err != nil || len(recs) != 1 || fmt.Sprint(recs[0]) != tc.want {
				t.Errorf("records = %v (%v), want %s", recs, err, tc.want)
			}
		})
	}
}

// guardMount is a mount whose VFS "runs over" a GuardFs.
type guardMount struct {
	statsMount
	g *GuardFs
}

func (m guardMount) Guard() *GuardFs { return m.g }

// TestRun_GuardWiring: a Mount with a GuardFs gets the feed tee and lists
// remote_changes in the mount document; a remote change reaches the feed.
func TestRun_GuardWiring(t *testing.T) {
	cfg, env := runFixture(t)
	f := newFakeMount()
	deps, _ := newDeps(env, f, &fakeNotifier{})
	fd := feed.New(feed.Options{})
	deps.Feed = fd
	n := &notifyingFake{fakeDriveFs: newFakeDriveFs()}
	g := NewGuardFs(context.Background(), n)
	gm := guardMount{statsMount: statsMount{f, control.CacheStats{}}, g: g}
	deps.Mounter = mounterFunc(func(Spec) (Mount, error) { return gm, nil })

	ctx, cancel := context.WithCancel(context.Background())
	errc := make(chan error, 1)
	go func() { errc <- Run(ctx, cfg, deps) }()
	sock := filepath.Join(cfg.RuntimeDir, control.SocketName)
	waitFor(t, "discovery file", func() bool {
		_, err := os.Stat(filepath.Join(cfg.RuntimeDir, control.DiscoveryName))
		return err == nil
	})
	var doc control.MountDoc
	code, body := unixGet(t, sock, "/v1/mount")
	if code != 200 || json.Unmarshal(body, &doc) != nil {
		t.Fatalf("GET /v1/mount = %d %s", code, body)
	}
	found := false
	for _, ft := range doc.Features {
		found = found || ft == "remote_changes"
	}
	if !found {
		t.Errorf("features = %v, want remote_changes", doc.Features)
	}
	g.ChangeNotify(ctx, func(string, rclonefs.EntryType) {}, make(chan time.Duration))
	n.fn("Docs", rclonefs.EntryDirectory)
	waitFor(t, "the record", func() bool { return fd.Seq() > 0 })
	recs, _, _ := fd.Poll(context.Background(), 0, 0)
	if len(recs) != 1 || recs[0].Path != "Docs" || recs[0].Kind != feed.KindSubtree {
		t.Errorf("records = %+v", recs)
	}
	cancel()
	if err := <-errc; err != nil {
		t.Fatalf("Run: %v", err)
	}
}
