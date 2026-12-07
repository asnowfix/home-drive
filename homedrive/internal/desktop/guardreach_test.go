package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"reflect"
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
	g := NewGuardFs(context.Background(), f, withBounds(remoteOptions{
		CallTimeout: rigCallTimeout, ProbeInterval: rigProbeInterval, Clock: clk, Log: discardLog}))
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
	if n != 1 {
		t.Fatalf("mount records after the first result = %d, want 1", n)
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
	if n != 1 {
		t.Fatalf("mount records after the outage began = %d, want 1", n)
	}

	// A failure while already unreachable is not a change: no new record.
	clk.Advance(10 * time.Second)
	f.fail("NewObject", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}) // the probe fails too
	_, _ = g.NewObject(ctx, "a")
	if _, n = mountRecords(t, fd, seq); n != 0 {
		t.Errorf("mount records while still unreachable = %d, want 0", n)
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
