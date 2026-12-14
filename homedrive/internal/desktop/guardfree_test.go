package desktop

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
)

// The destination shortcut (guardfree.go). These tests call NewObject then
// Move on the GuardFs, as rclone's (*File).rename does; the same two calls
// through a real VFS are in guardfree_rclone_test.go.

const freeAge = destMaxAge // what withDestListing allows when dir_cache_time is longer

// freeRig is a boundedRig with the shortcut on and a Drive poll the test
// controls.
type freeRig struct {
	*boundedRig
	poll   chan time.Duration
	cancel context.CancelFunc
}

func newFreeRig(t *testing.T) *freeRig {
	t.Helper()
	r := &freeRig{boundedRig: newBoundedRig(t, withDestListing(freeAge))}
	r.h.seed("src", "one", t0)
	r.h.seed("dst/a.txt", "a", t0)
	return r
}

// feed registers the VFS's ChangeNotify with the given poll interval and
// waits until GuardFs has handed it to the remote.
func (r *freeRig) feed(interval time.Duration) {
	r.t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r.t.Cleanup(cancel)
	r.cancel = cancel
	r.poll = make(chan time.Duration)
	r.g.ChangeNotify(ctx, func(string, rclonefs.EntryType) {}, r.poll)
	r.h.mu.Lock()
	up := r.h.notifyPoll
	r.h.mu.Unlock()
	go func() { // the backend's poll goroutine
		for range up {
		}
	}()
	r.setPoll(interval)
}

func (r *freeRig) setPoll(interval time.Duration) {
	r.t.Helper()
	r.poll <- interval
	waitFor(r.t, "the poll interval to be taken", func() bool { return r.g.polling.Load() == int64(interval) })
}

func (r *freeRig) list(dir string) {
	r.t.Helper()
	if _, err := r.g.List(context.Background(), dir); err != nil {
		r.t.Fatalf("List(%q) = %v", dir, err)
	}
}

// ready is the usual state: the poll runs and dst was just listed.
func (r *freeRig) ready() {
	r.t.Helper()
	r.feed(30 * time.Second)
	r.list("dst")
}

// rename does what the VFS does for a rename: ask for the destination (the
// error is ignored by rclone), then move. It returns the answer to the first
// and the Drive calls both made.
func (r *freeRig) rename(from, to string) (calls []string, lookup error) {
	r.t.Helper()
	ctx := context.Background()
	src, err := r.h.fakeDriveFs.NewObject(ctx, from)
	if err != nil {
		r.t.Fatalf("source %q: %v", from, err)
	}
	n := len(r.h.callLog())
	_, lookup = r.g.NewObject(ctx, to)
	_, _ = r.g.Move(ctx, src, to)
	return r.h.callLog()[n:], lookup
}

func lookupCalls(calls []string) int {
	n := 0
	for _, c := range calls {
		if strings.HasPrefix(c, "NewObject ") {
			n++
		}
	}
	return n
}

// unreachable makes one call outside dst fail as a network error, which opens
// the breaker; heal closes it again with a successful call.
func (r *freeRig) unreachable() {
	r.t.Helper()
	r.h.fail("Mkdir", &net.OpError{Op: "dial", Err: errors.New("no route to host")})
	if err := r.g.Mkdir(context.Background(), "elsewhere/probe"); err == nil {
		r.t.Fatal("the injected failure did not reach the caller")
	}
}

func (r *freeRig) heal() {
	r.t.Helper()
	r.clk.Advance(rigProbeInterval)
	if err := r.g.Mkdir(context.Background(), "elsewhere/ok"); err != nil {
		r.t.Fatalf("probe = %v", err)
	}
}

func TestDestShortcut_OneCallWhenFresh(t *testing.T) {
	r := newFreeRig(t)
	r.ready()
	calls, lookup := r.rename("src", "dst/new.txt")
	if !errors.Is(lookup, rclonefs.ErrorObjectNotFound) {
		t.Fatalf("lookup = %v, want ErrorObjectNotFound", lookup)
	}
	if want := []string{"Move src -> dst/new.txt"}; strings.Join(calls, "|") != strings.Join(want, "|") {
		t.Errorf("Drive calls = %q, want %q", calls, want)
	}
}

func TestDestShortcut_TwoCallsWithoutIt(t *testing.T) {
	r := newBoundedRig(t) // no withDestListing
	r.h.seed("src", "one", t0)
	fr := &freeRig{boundedRig: r}
	fr.feed(30 * time.Second)
	fr.list("dst")
	calls, _ := fr.rename("src", "dst/new.txt")
	if want := "NewObject dst/new.txt|Move src -> dst/new.txt"; strings.Join(calls, "|") != want {
		t.Errorf("Drive calls = %q, want %q", calls, want)
	}
}

func TestDestShortcut_Cases(t *testing.T) {
	tests := []struct {
		name  string
		setup func(r *freeRig)
		to    string
		free  bool // answered without Drive
	}{
		{"fresh listing, free name", func(r *freeRig) { r.ready() }, "dst/new.txt", true},
		{"name in the listing", func(r *freeRig) { r.ready() }, "dst/a.txt", false},
		{"name in the listing, other case", func(r *freeRig) { r.ready() }, "dst/A.TXT", false},
		{"folder never listed", func(r *freeRig) { r.ready() }, "other/new.txt", false},
		{"never listed at all", func(r *freeRig) { r.feed(30 * time.Second) }, "dst/new.txt", false},
		{"listing 59 s old", func(r *freeRig) { r.ready(); r.clk.Advance(59 * time.Second) }, "dst/new.txt", true},
		{"listing 61 s old", func(r *freeRig) { r.ready(); r.clk.Advance(61 * time.Second) }, "dst/new.txt", false},
		{"listing at the bound", func(r *freeRig) { r.ready(); r.clk.Advance(freeAge) }, "dst/new.txt", true},
		{"listing past the bound", func(r *freeRig) { r.ready(); r.clk.Advance(freeAge + time.Millisecond) }, "dst/new.txt", false},
		{"feed never registered", func(r *freeRig) { r.list("dst") }, "dst/new.txt", false},
		{"feed switched off", func(r *freeRig) { r.ready(); r.setPoll(0) }, "dst/new.txt", false},
		{"feed ended", func(r *freeRig) {
			r.ready()
			r.cancel()
			waitFor(r.t, "the feed to end", func() bool { return r.g.polling.Load() == 0 })
		}, "dst/new.txt", false},
		{"feed restarted after the listing", func(r *freeRig) { r.ready(); r.setPoll(0); r.setPoll(30 * time.Second) }, "dst/new.txt", false},
		{"Drive unreachable", func(r *freeRig) { r.ready(); r.unreachable() }, "dst/new.txt", false},
		{"unreachable since the listing, reachable again", func(r *freeRig) {
			r.ready()
			r.clk.Advance(time.Second)
			r.unreachable()
			r.heal()
		}, "dst/new.txt", false},
		{"unreachable before the listing", func(r *freeRig) {
			r.feed(30 * time.Second)
			r.unreachable()
			r.heal()
			r.clk.Advance(time.Second)
			r.list("dst")
		}, "dst/new.txt", true},
		{"change in the folder", func(r *freeRig) { r.ready(); r.h.notifyFn("dst/x", rclonefs.EntryObject) }, "dst/new.txt", false},
		{"change of the folder itself", func(r *freeRig) { r.ready(); r.h.notifyFn("dst", rclonefs.EntryDirectory) }, "dst/new.txt", false},
		{"change of an ancestor", func(r *freeRig) { r.ready(); r.h.notifyFn("", rclonefs.EntryDirectory) }, "dst/new.txt", false},
		{"change injected by homedrive", func(r *freeRig) { r.ready(); r.g.InjectChange("dst/x", rclonefs.EntryObject) }, "dst/new.txt", false},
		{"change in another folder", func(r *freeRig) { r.ready(); r.h.notifyFn("elsewhere/x", rclonefs.EntryObject) }, "dst/new.txt", true},
		{"listing refreshed after the change", func(r *freeRig) {
			r.ready()
			r.h.notifyFn("dst/x", rclonefs.EntryObject)
			r.list("dst")
		}, "dst/new.txt", true},
		{"directory cache flushed", func(r *freeRig) { r.ready(); r.g.DirCacheFlush() }, "dst/new.txt", false},
		{"failed listing", func(r *freeRig) {
			r.feed(30 * time.Second)
			r.h.fail("List", errors.New("boom"))
			_, _ = r.g.List(context.Background(), "dst")
		}, "dst/new.txt", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newFreeRig(t)
			tc.setup(r)
			calls, lookup := r.rename("src", tc.to)
			if tc.free {
				if !errors.Is(lookup, rclonefs.ErrorObjectNotFound) || lookupCalls(calls) != 0 {
					t.Errorf("lookup = %v, calls = %q; want not found with no lookup on Drive", lookup, calls)
				}
				return
			}
			if lookupCalls(calls) == 0 && !errors.Is(lookup, ErrDriveUnreachable) {
				t.Errorf("lookup = %v, calls = %q; want Drive asked", lookup, calls)
			}
		})
	}
}

// A listing during which a change was reported is not trusted.
func TestDestShortcut_ListingOverlappingAChange(t *testing.T) {
	r := newFreeRig(t)
	r.feed(30 * time.Second)
	r.h.hang("ListP")
	done := r.run(func() error { _, err := r.g.List(context.Background(), "dst"); return err })
	r.armed(1)
	r.h.notifyFn("dst/x", rclonefs.EntryObject)
	r.h.unhang()
	if err := recvErr(t, done); err != nil {
		t.Fatal(err)
	}
	calls, lookup := r.rename("src", "dst/new.txt")
	if lookupCalls(calls) != 1 {
		t.Errorf("lookup = %v, calls = %q; want Drive asked", lookup, calls)
	}
}

// The window the issue names: a name created on Drive after the listing and
// not yet reported. The shortcut answers "free" for it, as the VFS's own
// directory listing does; the change feed ends that. This pins both.
func TestDestShortcut_CreatedOnDriveAfterTheListing(t *testing.T) {
	r := newFreeRig(t)
	r.ready()
	r.h.seed("dst/theirs.txt", "someone else's", t0) // another client; nothing reported yet

	if _, err := r.g.NewObject(context.Background(), "dst/theirs.txt"); !errors.Is(err, rclonefs.ErrorObjectNotFound) {
		t.Fatalf("before the report: lookup = %v; the documented window (up to the freshness bound) is that it answers not found", err)
	}
	r.h.notifyFn("dst/theirs.txt", rclonefs.EntryObject) // the poll reports it
	o, err := r.g.NewObject(context.Background(), "dst/theirs.txt")
	if err != nil || o == nil {
		t.Fatalf("after the report: lookup = %v, %v; want the file from Drive", o, err)
	}
}

// Moves into one folder in a row (mv a b c dest/) all take the short path,
// and a name GuardFs just moved to is never answered free.
func TestDestShortcut_BatchOfMoves(t *testing.T) {
	r := newFreeRig(t)
	r.h.seed("s1", "1", t0)
	r.h.seed("s2", "2", t0)
	r.h.seed("s3", "3", t0)
	r.ready()
	for i, to := range []string{"dst/n1", "dst/n2", "dst/n3"} {
		calls, lookup := r.rename([]string{"s1", "s2", "s3"}[i], to)
		if !errors.Is(lookup, rclonefs.ErrorObjectNotFound) || lookupCalls(calls) != 0 || len(calls) != 1 {
			t.Fatalf("move %d: lookup = %v, calls = %q; want one Move and no lookup", i+1, lookup, calls)
		}
	}
	if _, err := r.g.NewObject(context.Background(), "dst/n2"); err != nil {
		t.Errorf("lookup of a name GuardFs moved to = %v, want it found on Drive", err)
	}
}

func TestDestShortcut_OwnWrites(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name string
		do   func(r *freeRig) error
		ask  string
		free bool // asked name answered without Drive afterwards
	}{
		{"Move to the name", func(r *freeRig) error { c, _ := r.rename("src", "dst/m.txt"); _ = c; return nil }, "dst/m.txt", false},
		{"Move to another name", func(r *freeRig) error { c, _ := r.rename("src", "dst/m.txt"); _ = c; return nil }, "dst/other.txt", true},
		{"Copy to the name", func(r *freeRig) error {
			o, _ := r.h.fakeDriveFs.NewObject(ctx, "src")
			_, err := r.g.Copy(ctx, o, "dst/c.txt")
			return err
		}, "dst/c.txt", false},
		{"Copy to another name", func(r *freeRig) error {
			o, _ := r.h.fakeDriveFs.NewObject(ctx, "src")
			_, err := r.g.Copy(ctx, o, "dst/c.txt")
			return err
		}, "dst/other.txt", true},
		{"Mkdir of the name", func(r *freeRig) error { return r.g.Mkdir(ctx, "dst/sub") }, "dst/sub", false},
		{"Mkdir of another name", func(r *freeRig) error { return r.g.Mkdir(ctx, "dst/sub") }, "dst/other", true},
		{"DirMove to the name", func(r *freeRig) error {
			r.h.seed("from/f.txt", "f", t0)
			return r.g.DirMove(ctx, r.h.fakeDriveFs, "from", "dst/moved")
		}, "dst/moved", false},
		{"DirMove to another name", func(r *freeRig) error {
			r.h.seed("from/f.txt", "f", t0)
			return r.g.DirMove(ctx, r.h.fakeDriveFs, "from", "dst/moved")
		}, "dst/other", true},
		{"Put of the name", func(r *freeRig) error {
			_, err := r.g.Put(ctx, strings.NewReader("x"), srcInfo("dst/p.txt", t0))
			return err
		}, "dst/p.txt", false},
		{"Put of another name", func(r *freeRig) error {
			_, err := r.g.Put(ctx, strings.NewReader("x"), srcInfo("dst/p.txt", t0))
			return err
		}, "dst/other.txt", false}, // an upload may also make a conflict copy: the folder is forgotten
		{"Rmdir of the folder (refused: not empty)", func(r *freeRig) error { _ = r.g.Rmdir(ctx, "dst"); return nil }, "dst/other.txt", false},
		{"Purge of the folder", func(r *freeRig) error { return r.g.Purge(ctx, "dst") }, "dst/other.txt", false},
		{"a Move that failed", func(r *freeRig) error {
			r.h.fail("Move", errors.New("boom"))
			c, _ := r.rename("src", "dst/m.txt")
			_ = c
			return nil
		}, "dst/other.txt", false}, // it may have succeeded on Drive after the caller gave up
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newFreeRig(t)
			r.ready()
			if err := tc.do(r); err != nil {
				t.Fatalf("write: %v", err)
			}
			n := len(r.h.callLog())
			_, err := r.g.NewObject(ctx, tc.ask)
			asked := lookupCalls(r.h.callLog()[n:]) > 0
			if tc.free && (asked || !errors.Is(err, rclonefs.ErrorObjectNotFound)) {
				t.Errorf("lookup of %s = %v, asked Drive = %v; want free without Drive", tc.ask, err, asked)
			}
			if !tc.free && !asked {
				t.Errorf("lookup of %s did not reach Drive (%v)", tc.ask, err)
			}
		})
	}
}

// A path unknownDests holds is looked up on Drive, which is what clears it;
// if that lookup fails again the Move is refused, as without the shortcut.
func TestDestShortcut_UnknownDestination(t *testing.T) {
	r := newFreeRig(t)
	r.timeoutLookup("dst/x")
	r.ready()

	calls, lookup := r.rename("src", "dst/y")
	if !errors.Is(lookup, rclonefs.ErrorObjectNotFound) || lookupCalls(calls) != 0 {
		t.Errorf("another path: lookup = %v, calls = %q; want the shortcut", lookup, calls)
	}
	r.h.seed("src2", "two", t0)
	src2, _ := r.h.fakeDriveFs.NewObject(context.Background(), "src2")
	n := len(r.h.callLog())
	r.h.fail("NewObject", errors.New("lookup failed, not as unreachable"))
	_, _ = r.g.NewObject(context.Background(), "dst/x")
	_, err := r.g.Move(context.Background(), src2, "dst/x")
	calls = r.h.callLog()[n:]
	if !errors.Is(err, ErrDriveUnreachable) {
		t.Errorf("Move to a held path whose lookup failed = %v, want the refusal", err)
	}
	if lookupCalls(calls) != 1 {
		t.Fatalf("held path: calls = %q; want one lookup on Drive", calls)
	}
	for _, c := range calls {
		if strings.HasPrefix(c, "Move ") {
			t.Errorf("a Move reached Drive for a destination whose lookup did not answer: %q", calls)
		}
	}
	r.h.seed("src3", "three", t0)
	calls, lookup = r.rename("src3", "dst/x") // this lookup answers: the path is cleared
	if !errors.Is(lookup, rclonefs.ErrorObjectNotFound) || len(calls) != 2 {
		t.Errorf("after an answered lookup: lookup = %v, calls = %q; want lookup then Move", lookup, calls)
	}
}

// notifyingLink gives linkDrive the ChangeNotify GuardFs needs to see a feed.
type notifyingLink struct{ *linkDrive }

func (n notifyingLink) ChangeNotify(ctx context.Context, _ func(string, rclonefs.EntryType), poll <-chan time.Duration) {
	go func() {
		for {
			select {
			case _, ok := <-poll:
				if !ok {
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
}

// A Google file is listed as "<name>.link.html" and shown as "<name>.gdoc.html"
// (#302): a rename onto any name it answers to is not reported free.
func TestDestShortcut_GoogleFileNames(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	d := newLinkDrive()
	d.addGoogle("dst/Budget", "document")
	d.addFile("dst/a.txt", "a")
	d.addFile("dst/Report", "r")
	clk := newRemoteFakeClock()
	g := NewGuardFs(ctx, notifyingLink{d}, withDestListing(freeAge),
		withBounds(remoteOptions{CallTimeout: time.Minute, Clock: clk, Log: discardLog}))
	poll := make(chan time.Duration)
	g.ChangeNotify(ctx, func(string, rclonefs.EntryType) {}, poll)
	poll <- 30 * time.Second
	waitFor(t, "the poll interval", func() bool { return g.polling.Load() > 0 })
	if got := shownNames(t, g, "dst"); strings.Join(got, ",") != "dst/Budget.gdoc.html,dst/Report,dst/a.txt" {
		t.Fatalf("listing = %q", got)
	}
	tests := []struct {
		name string
		to   string
		free bool
	}{
		{"the shown name", "dst/Budget.gdoc.html", false},
		{"the Drive name", "dst/Budget.link.html", false},
		{"the name of the native file", "dst/Budget", false},
		{"another case of the shown name", "dst/BUDGET.gdoc.html", false},
		{"a plain file", "dst/a.txt", false},
		{"a shown name over a plain file's name", "dst/Report.gdoc.html", false},
		{"a free shown name", "dst/Other.gdoc.html", true},
		{"a free Drive name", "dst/Other.link.html", true},
		{"a free plain name", "dst/other.txt", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			n := len(d.calls)
			_, err := g.NewObject(ctx, tc.to)
			asked := len(d.calls) > n
			if tc.free && (asked || !errors.Is(err, rclonefs.ErrorObjectNotFound)) {
				t.Errorf("lookup of %s = %v, asked Drive = %v; want free without Drive", tc.to, err, asked)
			}
			if !tc.free && !asked {
				t.Errorf("lookup of %s did not reach Drive (%v)", tc.to, err)
			}
		})
	}
}

// With no bounds there is no breaker to trust: the shortcut stays off.
func TestDestShortcut_NeedsBounds(t *testing.T) {
	f := newFakeDriveFs()
	f.seed("dst/a.txt", "a", t0)
	g := NewGuardFs(context.Background(), f, withDestListing(freeAge))
	if g.names != nil {
		t.Fatal("record set built without bounds")
	}
	if _, err := g.List(context.Background(), "dst"); err != nil {
		t.Fatal(err)
	}
	if g.destFree("dst/new.txt") {
		t.Error("shortcut on without bounds")
	}
}

// The bound is the VFS dir-cache time, but never more than a minute; a
// dir-cache time of 0 (or less) switches the shortcut off.
func TestWithDestListing_Bound(t *testing.T) {
	tests := []struct {
		name string
		in   time.Duration
		want time.Duration
	}{
		{"default dir-cache time", 5 * time.Minute, time.Minute},
		{"exactly a minute", time.Minute, time.Minute},
		{"shorter dir-cache time", 30 * time.Second, 30 * time.Second},
		{"zero", 0, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var o guardOptions
			withDestListing(tc.in)(&o)
			if o.destAge != tc.want {
				t.Errorf("bound = %v, want %v", o.destAge, tc.want)
			}
			g := NewGuardFs(context.Background(), newFakeDriveFs(), withBounds(remoteOptions{CallTimeout: time.Minute}), withDestListing(tc.in))
			if (g.names != nil) != (tc.want > 0) {
				t.Errorf("record set present = %v, want %v", g.names != nil, tc.want > 0)
			}
		})
	}
}
