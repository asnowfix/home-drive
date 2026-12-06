package desktop

import (
	"context"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
)

// notifyingFake is a fake remote that has ChangeNotify.
type notifyingFake struct {
	*fakeDriveFs
	fn func(string, rclonefs.EntryType)
}

// Features re-fills from n so that ChangeNotify is advertised.
func (n *notifyingFake) Features() *rclonefs.Features {
	return (&rclonefs.Features{}).Fill(context.Background(), n)
}

func (n *notifyingFake) ChangeNotify(_ context.Context, fn func(string, rclonefs.EntryType), _ <-chan time.Duration) {
	n.fn = fn
}

func TestNotifyRelay_Inject(t *testing.T) {
	type call struct {
		path string
		typ  rclonefs.EntryType
	}
	var got []call
	tests := []struct {
		name     string
		register bool
		want     bool
	}{
		{"before the VFS registers", false, false},
		{"after the VFS registers", true, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got = nil
			var r notifyRelay
			if tt.register {
				r.set(func(p string, ty rclonefs.EntryType) { got = append(got, call{p, ty}) })
			}
			if ok := r.Inject("d/a.txt", rclonefs.EntryObject); ok != tt.want {
				t.Errorf("Inject = %v, want %v", ok, tt.want)
			}
			if tt.want && (len(got) != 1 || got[0] != (call{"d/a.txt", rclonefs.EntryObject})) {
				t.Errorf("callback calls = %v", got)
			}
		})
	}
}

func TestGuardFs_ChangeNotify(t *testing.T) {
	var seen []string
	vfsFn := func(p string, _ rclonefs.EntryType) { seen = append(seen, p) }

	t.Run("remote with ChangeNotify is relayed", func(t *testing.T) {
		seen = nil
		n := &notifyingFake{fakeDriveFs: newFakeDriveFs()}
		g := NewGuardFs(context.Background(), n)
		if g.Features().ChangeNotify == nil {
			t.Fatal("ChangeNotify feature masked out although the remote has it")
		}
		g.Features().ChangeNotify(context.Background(), vfsFn, make(chan time.Duration))
		n.fn("polled", rclonefs.EntryObject) // the remote's poll reports a change
		g.InjectChange("injected", rclonefs.EntryObject)
		if len(seen) != 2 || seen[0] != "polled" || seen[1] != "injected" {
			t.Errorf("VFS callback saw %v", seen)
		}
	})

	t.Run("remote without ChangeNotify drains the poll channel", func(t *testing.T) {
		g, _ := newGuard(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		poll := make(chan time.Duration)
		g.ChangeNotify(ctx, vfsFn, poll)
		select {
		case poll <- time.Second:
		case <-time.After(2 * time.Second):
			t.Fatal("nobody reads the poll channel: the VFS would block")
		}
		if g.InjectChange("x", rclonefs.EntryObject); len(seen) == 0 || seen[len(seen)-1] != "x" {
			t.Errorf("injection did not reach the callback: %v", seen)
		}
	})
}

func TestGuardFs_ChangeNotify_Shutdown(t *testing.T) {
	g, _ := newGuard(t)
	poll := make(chan time.Duration)
	g.ChangeNotify(context.Background(), func(string, rclonefs.EntryType) {}, poll)
	if !g.InjectChange("x", rclonefs.EntryObject) {
		t.Fatal("injection refused while the VFS is running")
	}
	close(poll) // VFS shutdown
	deadline := time.Now().Add(2 * time.Second)
	for g.InjectChange("x", rclonefs.EntryObject) {
		if time.Now().After(deadline) {
			t.Fatal("relay still holds the callback after the poll channel closed")
		}
		time.Sleep(time.Millisecond)
	}
}
