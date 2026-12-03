package pins

import (
	"context"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// fast pinner settings: a pass follows a kick after 1 ms.
func fastPinner(o *Options) {
	o.Debounce = time.Millisecond
	o.Interval = time.Hour
	o.RecentFor = time.Millisecond
}

type events struct {
	mu sync.Mutex
	ev []string
}

func (e *events) hook(path string, subtree bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if subtree {
		path += "/"
	}
	e.ev = append(e.ev, path)
}

func (e *events) list() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.ev...)
}

func sorted(s []string) []string { out := append([]string(nil), s...); sort.Strings(out); return out }

// started runs the pinner of s until the test ends.
func started(t *testing.T, s *Service) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	t.Cleanup(func() { cancel(); s.Stop() })
	return ctx
}

func TestPinner_ReadsFromTheCacheState(t *testing.T) {
	fsys := newFakeFS(testTree())
	s := newSvc(t, fsys, 256*gib, fastPinner)
	ctx := started(t, s)
	if _, err := s.Pin(ctx, []string{"Docs"}); err != nil {
		t.Fatal(err)
	}
	all := []string{"Docs/big.iso:all", "Docs/sub/x.txt:all", "Docs/sub/y.txt:all"}
	waitFor(t, "full reads", func() bool { return len(fsys.readLog()) == 3 && s.QueueLen() == 0 })
	if got := sorted(fsys.readLog()); !reflect.DeepEqual(got, all) {
		t.Fatalf("reads = %v, want %v", got, all)
	}

	// Cached and recently used: a pass has nothing to do.
	fsys.clearReads()
	s.NotifyChange("Docs/sub/x.txt")
	time.Sleep(50 * time.Millisecond)
	if got := fsys.readLog(); len(got) != 0 {
		t.Errorf("reads of fully cached recent files: %v", got)
	}

	// Cached with an old access time: a one-byte touch, no download.
	fsys.age("Docs/big.iso")
	s.NotifyChange("Docs/sub/x.txt")
	waitFor(t, "touch", func() bool { return len(fsys.readLog()) == 1 })
	if got := fsys.readLog(); got[0] != "Docs/big.iso:1" {
		t.Errorf("reads = %v, want one touch of big.iso", got)
	}

	// Evicted (now not cached): the next pass downloads it fully again.
	fsys.clearReads()
	fsys.evict("Docs/sub/y.txt")
	s.NotifyChange("Docs/sub/x.txt")
	waitFor(t, "re-read after eviction", func() bool { return len(fsys.readLog()) == 1 })
	if got := fsys.readLog(); got[0] != "Docs/sub/y.txt:all" {
		t.Errorf("reads = %v, want a full read of y.txt", got)
	}

	// Partly evicted (a touch restored one chunk): fully read, not touched.
	waitFor(t, "idle", func() bool { return s.QueueLen() == 0 })
	fsys.clearReads()
	fsys.evict("Docs/sub/x.txt")
	if err := fsys.ReadFile(ctx, "Docs/sub/x.txt", 1); err != nil {
		t.Fatal(err)
	}
	fsys.clearReads()
	s.NotifyChange("Docs/sub/x.txt")
	waitFor(t, "re-read of a partial file", func() bool { return len(fsys.readLog()) == 1 })
	if got := fsys.readLog(); got[0] != "Docs/sub/x.txt:all" {
		t.Errorf("reads = %v, want a full read of x.txt", got)
	}

	// A changed size (cached at another size) is read fully again.
	waitFor(t, "idle", func() bool { return s.QueueLen() == 0 })
	fsys.clearReads()
	fsys.mu.Lock()
	fsys.files["Docs/sub/y.txt"] = 9 * kib
	fsys.mu.Unlock()
	s.NotifyChange("Docs/sub/y.txt")
	waitFor(t, "re-read of a changed file", func() bool { return len(fsys.readLog()) == 1 })
	// The pass also refreshed the stored size: 10 GiB + 1 KiB + 9 KiB.
	waitFor(t, "size refresh", func() bool { return s.PinnedBytes() == 10*gib+10*kib })
}

func TestPinner_RestartRestoresEvictedFiles(t *testing.T) {
	dir := t.TempDir()
	fsys := newFakeFS(map[string]int64{"D/a": 1, "D/b": 1})
	s1 := newSvc(t, fsys, gib, func(o *Options) { o.Dir = dir })
	if _, err := s1.Pin(context.Background(), []string{"D"}); err != nil {
		t.Fatal(err)
	}
	// D/a is still in the cache from before the restart, D/b was evicted.
	if err := fsys.ReadFile(context.Background(), "D/a", -1); err != nil {
		t.Fatal(err)
	}
	fsys.clearReads()
	s2 := newSvc(t, fsys, gib, func(o *Options) { fastPinner(o); o.Dir = dir })
	started(t, s2)
	waitFor(t, "read after restart", func() bool { return len(fsys.readLog()) >= 1 })
	time.Sleep(30 * time.Millisecond)
	if got := fsys.readLog(); !reflect.DeepEqual(got, []string{"D/b:all"}) {
		t.Errorf("reads after restart = %v, want only D/b read fully", got)
	}
}

func TestPinner_UnknownCacheStateReadsOnlyChanges(t *testing.T) {
	fsys := newFakeFS(map[string]int64{"D/a": 1})
	fsys.mtime["D/a"] = time.Now()
	s := newSvc(t, fsys, gib, func(o *Options) { fastPinner(o); o.Probe = nil })
	ctx := started(t, s)
	if _, err := s.Pin(ctx, []string{"D"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "first read", func() bool { return len(fsys.readLog()) == 1 })
	waitFor(t, "idle", func() bool { return s.QueueLen() == 0 })
	fsys.clearReads()
	s.NotifyChange("D/a") // unchanged since the previous pass
	waitFor(t, "touch", func() bool { return len(fsys.readLog()) == 1 })
	if got := fsys.readLog(); got[0] != "D/a:1" {
		t.Errorf("reads = %v, want a touch", got)
	}
}

func TestPinner_QueueVisibleAndEvents(t *testing.T) {
	fsys := newFakeFS(map[string]int64{"D/a": 1, "D/b": 2})
	gate := &gatedFS{fakeFS: fsys, release: make(chan struct{})}
	var ev events
	s := newSvc(t, gate, gib, func(o *Options) { fastPinner(o); o.OnChange = ev.hook })
	ctx := started(t, s)
	if _, err := s.Pin(ctx, []string{"D"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "both queued", func() bool { return s.Queued("D/a") && s.Queued("D/b") })
	if s.Queued("D") || s.Queued("D/zzz") {
		t.Error("only queued files report true")
	}
	close(gate.release)
	waitFor(t, "drained", func() bool { return s.QueueLen() == 0 && len(ev.list()) >= 5 })
	// pin event, then per file one enqueue and one dequeue event.
	got := ev.list()
	if got[0] != "D/" || len(got) != 5 {
		t.Errorf("events = %v, want D/ then 2 per file", got)
	}
}

// gatedFS blocks full reads until release is closed.
type gatedFS struct {
	*fakeFS
	release chan struct{}
}

func (g *gatedFS) ReadFile(ctx context.Context, p string, n int64) error {
	if n < 0 {
		select {
		case <-g.release:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return g.fakeFS.ReadFile(ctx, p, n)
}

func TestPinner_QueueIsBounded(t *testing.T) {
	files := map[string]int64{}
	for _, n := range []string{"a", "b", "c", "d", "e", "f"} {
		files["D/"+n] = 1
	}
	gate := &gatedFS{fakeFS: newFakeFS(files), release: make(chan struct{})}
	s := newSvc(t, gate, gib, func(o *Options) { fastPinner(o); o.MaxQueue = 2 })
	ctx := started(t, s)
	if _, err := s.Pin(ctx, []string{"D"}); err != nil {
		t.Fatal(err)
	}
	// One file is being read, two wait in the queue, the walk is blocked on
	// the next: never more than MaxQueue + 2 paths held.
	waitFor(t, "queue full", func() bool { return s.QueueLen() >= 3 })
	time.Sleep(20 * time.Millisecond)
	if n := s.QueueLen(); n > 4 {
		t.Errorf("queue holds %d paths, want a bounded number (<= 4)", n)
	}
	close(gate.release)
	waitFor(t, "all read", func() bool { return len(gate.readLog()) == 6 })
}

func TestPinner_UnpinnedFileIsSkipped(t *testing.T) {
	gate := &gatedFS{fakeFS: newFakeFS(map[string]int64{"D/a": 1, "D/b": 1}), release: make(chan struct{})}
	s := newSvc(t, gate, gib, fastPinner)
	ctx := started(t, s)
	if _, err := s.Pin(ctx, []string{"D"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "queued", func() bool { return s.QueueLen() == 2 })
	if _, err := s.Unpin(ctx, []string{"D"}); err != nil {
		t.Fatal(err)
	}
	close(gate.release)
	waitFor(t, "drained", func() bool { return s.QueueLen() == 0 })
	for _, r := range gate.readLog() {
		if strings.HasSuffix(r, ":all") && r != "D/a:all" {
			t.Errorf("read %q after unpin", r)
		}
	}
}

// stuckFS never returns from a full read, whatever the context says: the
// worst case for Stop.
type stuckFS struct {
	*fakeFS
	entered chan struct{}
	block   chan struct{}
}

func (g *stuckFS) ReadFile(_ context.Context, _ string, n int64) error {
	if n < 0 {
		select {
		case g.entered <- struct{}{}:
		default:
		}
		<-g.block
	}
	return nil
}

func TestPinner_StopIsBounded(t *testing.T) {
	tests := []struct {
		name string
		fs   func() (FS, func())
	}{
		{"read honours the context", func() (FS, func()) {
			g := &gatedFS{fakeFS: newFakeFS(map[string]int64{"D/a": 1}), release: make(chan struct{})}
			return g, func() {}
		}},
		{"read ignores the context", func() (FS, func()) {
			g := &stuckFS{fakeFS: newFakeFS(map[string]int64{"D/a": 1}), entered: make(chan struct{}, 1), block: make(chan struct{})}
			return g, func() { close(g.block) }
		}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fsys, release := tc.fs()
			defer release()
			s := newSvc(t, fsys, gib, func(o *Options) { fastPinner(o); o.StopTimeout = 100 * time.Millisecond })
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			s.Start(ctx)
			if _, err := s.Pin(ctx, []string{"D"}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "a read in progress", func() bool { return s.Queued("D/a") })
			time.Sleep(20 * time.Millisecond)
			done := make(chan struct{})
			go func() { s.Stop(); close(done) }()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("Stop did not return while a read was blocked")
			}
		})
	}
}

func TestNotifyChange_OutsidePins(t *testing.T) {
	s := newSvc(t, newFakeFS(testTree()), 256*gib, fastPinner)
	s.NotifyChange("Docs/x") // nothing pinned: no-op, no panic
	s.NotifyChange("../bad")
	s.pn.mu.Lock()
	n := len(s.pn.dirty)
	s.pn.mu.Unlock()
	if n != 0 {
		t.Errorf("dirty = %d, want 0", n)
	}
}

// rclone saves a file's ranges only when it closes the cache item, a few
// seconds after the last handle closed: a pass in between must not read the
// file again.
func TestPinner_NoSecondReadBeforeMetadataCatchesUp(t *testing.T) {
	fsys := newFakeFS(map[string]int64{"D/a": 1})
	s := newSvc(t, fsys, gib, func(o *Options) { fastPinner(o); o.RecentFor = time.Minute })
	ctx := started(t, s)
	if _, err := s.Pin(ctx, []string{"D"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "first read", func() bool { return len(fsys.readLog()) == 1 && s.QueueLen() == 0 })
	fsys.evict("D/a") // the probe still reports the pre-read state
	fsys.clearReads()
	s.NotifyChange("D/a")
	time.Sleep(50 * time.Millisecond)
	if got := fsys.readLog(); len(got) != 0 {
		t.Errorf("re-read right after a full read: %v", got)
	}
}
