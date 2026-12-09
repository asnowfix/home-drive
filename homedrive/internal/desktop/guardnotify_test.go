package desktop

import (
	"context"
	"reflect"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/cacheprobe"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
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

// orderClock is a feed.Clock that logs the first Emit of a coalescing window
// (the feed schedules its flush timer synchronously inside Emit) and keeps
// the flush function to run on demand.
type orderClock struct {
	log   *[]string
	flush func()
}

func (c *orderClock) Now() time.Time { return t0 }

func (c *orderClock) AfterFunc(_ time.Duration, f func()) feed.Timer {
	if c.log != nil {
		*c.log = append(*c.log, "feed")
	}
	c.flush = f
	return stopper{}
}

type stopper struct{}

func (stopper) Stop() bool { return true }

// pinsSpy records NotifyChange calls.
type pinsSpy struct {
	log   *[]string
	paths []string
}

func (p *pinsSpy) NotifyChange(path string) {
	*p.log = append(*p.log, "pins")
	p.paths = append(p.paths, path)
}

func TestNotifyRelay_TeeOrder(t *testing.T) {
	tests := []struct {
		name     string
		withFeed bool
		withPins bool
		typ      rclonefs.EntryType
		want     []string
		kind     feed.Kind
	}{
		{"all sinks, file", true, true, rclonefs.EntryObject, []string{"feed", "pins", "vfs"}, feed.KindItem},
		{"all sinks, directory", true, true, rclonefs.EntryDirectory, []string{"feed", "pins", "vfs"}, feed.KindSubtree},
		{"feed only", true, false, rclonefs.EntryObject, []string{"feed", "vfs"}, feed.KindItem},
		{"pins only", false, true, rclonefs.EntryObject, []string{"pins", "vfs"}, feed.KindItem},
		{"no sink", false, false, rclonefs.EntryObject, []string{"vfs"}, feed.KindItem},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var order []string
			clk := &orderClock{log: &order}
			fd := feed.New(feed.Options{Clock: clk})
			n := &notifyingFake{fakeDriveFs: newFakeDriveFs()}
			g := NewGuardFs(context.Background(), n)
			if tt.withFeed {
				g.SetFeed(fd)
			}
			spy := &pinsSpy{log: &order}
			if tt.withPins {
				g.SetPins(spy)
			}
			g.ChangeNotify(context.Background(), func(string, rclonefs.EntryType) { order = append(order, "vfs") }, make(chan time.Duration))
			n.fn("d/a", tt.typ)
			if !reflect.DeepEqual(order, tt.want) {
				t.Fatalf("order = %v, want %v", order, tt.want)
			}
			if tt.withPins && !reflect.DeepEqual(spy.paths, []string{"d/a"}) {
				t.Errorf("pins saw %v", spy.paths)
			}
			if tt.withFeed {
				clk.flush()
				recs, _, _ := fd.Poll(context.Background(), 0, 0)
				if len(recs) != 1 || recs[0].Path != "d/a" || recs[0].Kind != tt.kind {
					t.Errorf("feed records = %+v, want one %q record of kind %v", recs, "d/a", tt.kind)
				}
			}
		})
	}
}

func TestNotifyRelay_InjectNotTeed(t *testing.T) {
	var order []string
	clk := &orderClock{log: &order}
	g, _ := newGuard(t)
	g.SetFeed(feed.New(feed.Options{Clock: clk}))
	g.SetPins(&pinsSpy{log: &order})
	g.ChangeNotify(context.Background(), func(string, rclonefs.EntryType) { order = append(order, "vfs") }, make(chan time.Duration))
	g.InjectChange("conflict.old.1", rclonefs.EntryObject)
	if !reflect.DeepEqual(order, []string{"vfs"}) {
		t.Errorf("Inject reached %v, want only the VFS", order)
	}
}

func TestGuardContributor_Features(t *testing.T) {
	g, _ := newGuard(t)
	c := g.Contributor()
	if f := c.Features(); len(f) != 0 {
		t.Errorf("features before SetFeed = %v", f)
	}
	g.SetFeed(feed.New(feed.Options{}))
	if f := c.Features(); !reflect.DeepEqual(f, []string{"remote_changes"}) {
		t.Errorf("features = %v, want [remote_changes]", f)
	}
	g.SetFeed(nil)
	if f := c.Features(); len(f) != 0 {
		t.Errorf("features after unwire = %v", f)
	}
}

// TestGuard_PollNotificationAllSinks: one poll notification for a dirty path
// reaches the change feed, the pinner and the VFS (D2's tee), and the conflict
// snapshot is taken before the first of them (D4, #287).
func TestGuard_PollNotificationAllSinks(t *testing.T) {
	n := &notifyingFake{fakeDriveFs: newFakeDriveFs()}
	g := NewGuardFs(context.Background(), n)
	e := &guardEnv{g: g, meta: t.TempDir()}
	g.cache.Store(&guardCache{probe: cacheprobe.New(e.meta), dataRoot: t.TempDir()})
	e.item(t, "a.txt", "fp-base", true)

	var order []string
	snapAt := map[string]string{}
	snap := func(sink string) {
		snapAt[sink], _ = g.snaps.get("a.txt")
		order = append(order, sink)
	}
	clk := &orderClock{}
	fd := feed.New(feed.Options{Clock: clk})
	g.SetFeed(fd)
	g.SetPins(&hookPins{fn: func() { snap("pins") }})
	g.ChangeNotify(context.Background(), func(string, rclonefs.EntryType) { snap("vfs") }, make(chan time.Duration))

	n.fn("a.txt", rclonefs.EntryObject)

	if !reflect.DeepEqual(order, []string{"pins", "vfs"}) {
		t.Fatalf("sinks = %v, want [pins vfs]", order)
	}
	for sink, fp := range snapAt {
		if fp != "fp-base" {
			t.Errorf("snapshot when %s was told = %q, want fp-base", sink, fp)
		}
	}
	clk.flush()
	recs, _, _ := fd.Poll(context.Background(), 0, 0)
	if len(recs) != 1 || recs[0].Path != "a.txt" || recs[0].Kind != feed.KindItem {
		t.Errorf("feed records = %+v, want one item record for a.txt", recs)
	}
	if got, _ := g.snaps.get("a.txt"); got != "fp-base" {
		t.Errorf("snapshot after the notification = %q, want fp-base", got)
	}
}

// hookPins runs fn on every NotifyChange.
type hookPins struct{ fn func() }

func (h *hookPins) NotifyChange(string) { h.fn() }
