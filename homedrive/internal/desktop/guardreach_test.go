package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
)

// driveJSON renders the drive block the way GET /v1/mount does.
func driveJSON(t *testing.T, c control.MountContributor) map[string]any {
	t.Helper()
	var doc control.MountDoc
	c.ContributeMount(&doc)
	raw, err := json.Marshal(doc.Drive)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// mountRecords polls the feed for records after since and returns the newest
// seq and the number of mount records.
func mountRecords(t *testing.T, fd *feed.Feed, since uint64) (uint64, int) {
	t.Helper()
	recs, _, err := fd.Poll(context.Background(), since, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	n, last := 0, since
	for _, r := range recs {
		if r.Kind == feed.KindMount {
			n++
		}
		last = r.Seq
	}
	return last, n
}

func TestGuardReach_MountDoc(t *testing.T) {
	clk := newRemoteFakeClock()
	f := newFakeDriveFs()
	var changes atomic.Int32 // the chained OnChange: exactly one call per change
	g := NewGuardFs(context.Background(), f, withBounds(remoteOptions{
		CallTimeout: rigCallTimeout, ProbeInterval: rigProbeInterval, Clock: clk, Log: discardLog,
		OnChange: func(bool, string) { changes.Add(1) }}))
	fd := feed.New(feed.Options{Log: discardLog})
	g.SetFeed(fd)
	c := g.Contributor()
	ctx := context.Background()
	t0 := clk.Now().UTC().Format(time.RFC3339)

	want := func(reachable, ok, failed any) map[string]any {
		return map[string]any{"reachable": reachable, "last_ok": ok, "last_error": failed}
	}
	if got := driveJSON(t, c); !reflect.DeepEqual(got, want(nil, nil, nil)) {
		t.Fatalf("before the first call: %v", got)
	}

	f.seed("a", "x", clk.Now())
	if _, err := g.NewObject(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if got := driveJSON(t, c); !reflect.DeepEqual(got, want(true, t0, nil)) {
		t.Fatalf("after a good call: %v", got)
	}
	seq, n := mountRecords(t, fd, 0)
	if n != 1 || changes.Load() != 1 {
		t.Fatalf("after the first result: mount records = %d, OnChange calls = %d, want 1 and 1", n, changes.Load())
	}

	clk.Advance(10 * time.Second)
	t1 := clk.Now().UTC().Format(time.RFC3339)
	f.fail("NewObject", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED})
	if _, err := g.NewObject(ctx, "a"); err == nil {
		t.Fatal("NewObject succeeded against a refused connection")
	}
	if got := driveJSON(t, c); !reflect.DeepEqual(got, want(false, t0, t1)) {
		t.Fatalf("after a refused call: %v", got)
	}
	seq, n = mountRecords(t, fd, seq)
	if n != 1 || changes.Load() != 2 {
		t.Fatalf("after the outage began: mount records = %d, OnChange calls = %d, want 1 and 2", n, changes.Load())
	}

	// A failure while already unreachable is not a change: no new record.
	clk.Advance(10 * time.Second)
	t2 := clk.Now().UTC().Format(time.RFC3339)
	f.fail("NewObject", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}) // the probe fails too
	_, _ = g.NewObject(ctx, "a")
	// last_error moved, so the probe did run and was classified.
	if got := driveJSON(t, c); !reflect.DeepEqual(got, want(false, t0, t2)) {
		t.Errorf("after a failed probe: %v", got)
	}
	if _, n = mountRecords(t, fd, seq); n != 0 || changes.Load() != 2 {
		t.Errorf("while still unreachable: mount records = %d, OnChange calls = %d, want 0 and 2", n, changes.Load())
	}
}

func TestGuardReach_Features(t *testing.T) {
	tests := []struct {
		name string
		g    *GuardFs
		want []string
	}{
		{"bounded", NewGuardFs(context.Background(), newFakeDriveFs(), withBounds(remoteOptions{Log: discardLog})),
			[]string{"drive_reachable"}},
		{"unbounded", NewGuardFs(context.Background(), newFakeDriveFs()), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.g.Contributor().Features(); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Features = %v, want %v", got, tt.want)
			}
			if tt.want == nil {
				if got := driveJSON(t, tt.g.Contributor()); got["reachable"] != nil {
					t.Errorf("unbounded mount reports %v", got)
				}
			}
		})
	}
}

func TestGuardReach_NoFeed(t *testing.T) {
	f := newFakeDriveFs()
	g := NewGuardFs(context.Background(), f, withBounds(remoteOptions{Log: discardLog}))
	f.fail("NewObject", errors.New("boom")) // an answered error is still reachable
	_, _ = g.NewObject(context.Background(), "a")
	if got := driveJSON(t, g.Contributor()); got["reachable"] != true {
		t.Errorf("reachable = %v, want true", got["reachable"])
	}
}

// TestRun_DriveReachableMount: GET /v1/mount over the control socket shows
// drive_reachable, an all-null drive block before the first remote call, and
// the reachable state with last_ok after one.
func TestRun_DriveReachableMount(t *testing.T) {
	cfg, env := runFixture(t)
	f := newFakeMount()
	deps, _ := newDeps(env, f, &fakeNotifier{})
	clk := newRemoteFakeClock()
	drive := newFakeDriveFs()
	drive.seed("a", "x", clk.Now())
	g := NewGuardFs(context.Background(), drive, withBounds(remoteOptions{
		CallTimeout: rigCallTimeout, Clock: clk, Log: discardLog}))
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
	get := func() control.MountDoc {
		var doc control.MountDoc
		code, body := unixGet(t, sock, "/v1/mount")
		if code != 200 || json.Unmarshal(body, &doc) != nil {
			t.Fatalf("GET /v1/mount = %d %s", code, body)
		}
		return doc
	}
	doc := get()
	if doc.Drive != (control.DriveDoc{}) || !slices.Contains(doc.Features, "drive_reachable") {
		t.Errorf("before a call: drive = %+v, features = %v", doc.Drive, doc.Features)
	}
	if _, err := g.NewObject(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	d := get().Drive
	if d.Reachable == nil || !*d.Reachable || d.LastOK == nil || *d.LastOK != clk.Now().UTC().Format(time.RFC3339) || d.LastError != nil {
		t.Errorf("after a call: drive = %+v", d)
	}
	cancel()
	if err := <-errc; err != nil {
		t.Fatalf("Run: %v", err)
	}
}
