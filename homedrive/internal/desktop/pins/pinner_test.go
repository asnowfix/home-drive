package pins

import (
	"context"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"
)

// fast pinner settings: a pass follows a kick after 1 ms.
func fastPinner(o *Options) {
	o.Debounce = time.Millisecond
	o.Interval = time.Hour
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

func TestPinner_ReadsNewFilesOnceThenTouches(t *testing.T) {
	fsys := newFakeFS(testTree())
	s := newSvc(t, fsys, 256*gib, fastPinner)
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	defer func() { cancel(); s.Stop() }()
	if _, err := s.Pin(ctx, []string{"Docs"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"Docs/big.iso:all", "Docs/sub/x.txt:all", "Docs/sub/y.txt:all"}
	waitFor(t, "full reads", func() bool { return len(fsys.readLog()) == 3 })
	waitFor(t, "empty queue", func() bool { return s.QueueLen() == 0 })
	if got := sorted(fsys.readLog()); !reflect.DeepEqual(got, want) {
		t.Fatalf("reads = %v, want %v", got, want)
	}

	// A second pass over unchanged files only touches them.
	fsys.clearReads()
	s.NotifyChange("Docs/sub/x.txt")
	waitFor(t, "touches", func() bool { return len(fsys.readLog()) == 3 })
	for _, r := range fsys.readLog() {
		if r[len(r)-2:] != ":1" {
			t.Errorf("read %q after the first pass, want a 1-byte touch", r)
		}
	}

	// A changed file is read fully again.
	fsys.clearReads()
	fsys.mu.Lock()
	fsys.files["Docs/sub/x.txt"] = 5 * kib
	fsys.mu.Unlock()
	s.NotifyChange("Docs/sub/x.txt")
	waitFor(t, "re-read", func() bool {
		for _, r := range fsys.readLog() {
			if r == "Docs/sub/x.txt:all" {
				return true
			}
		}
		return false
	})
	// The pass also refreshed the stored size: 10 GiB + 5 KiB + 2 KiB.
	waitFor(t, "size refresh", func() bool { return s.PinnedBytes() == 10*gib+7*kib })
}

func TestPinner_QueueVisibleAndEvents(t *testing.T) {
	fsys := newFakeFS(map[string]int64{"D/a": 1, "D/b": 2})
	gate := &gatedFS{fakeFS: fsys, release: make(chan struct{})}
	var ev events
	s := newSvc(t, gate, gib, func(o *Options) { fastPinner(o); o.OnChange = ev.hook })
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	defer func() { cancel(); s.Stop() }()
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
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	defer func() { cancel(); s.Stop() }()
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
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	defer func() { cancel(); s.Stop() }()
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
		if r[len(r)-4:] == ":all" && r != "D/a:all" {
			t.Errorf("read %q after unpin", r)
		}
	}
}

func TestPinner_WarmedTableIsBounded(t *testing.T) {
	files := map[string]int64{"D/a": 1, "D/b": 1, "D/c": 1}
	fsys := newFakeFS(files)
	s := newSvc(t, fsys, gib, func(o *Options) { fastPinner(o); o.MaxWarmed = 2 })
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	defer func() { cancel(); s.Stop() }()
	if _, err := s.Pin(ctx, []string{"D"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "initial reads", func() bool { return len(fsys.readLog()) == 3 })
	waitFor(t, "idle", func() bool { return s.QueueLen() == 0 })
	s.pn.mu.Lock()
	n := len(s.pn.warmed)
	s.pn.mu.Unlock()
	if n > 2 {
		t.Errorf("warmed = %d, want <= 2", n)
	}
	// With the table full, an old unknown file is only touched, not re-read.
	fsys.clearReads()
	s.NotifyChange("D/a")
	waitFor(t, "pass", func() bool { return len(fsys.readLog()) == 3 })
	for _, r := range fsys.readLog() {
		if r[len(r)-2:] != ":1" {
			t.Errorf("read %q, want touches only", r)
		}
	}
}

func TestPinner_StartResumesStoredPins(t *testing.T) {
	dir := t.TempDir()
	fsys := newFakeFS(map[string]int64{"D/a": 1})
	s1 := newSvc(t, fsys, gib, func(o *Options) { o.Dir = dir })
	if _, err := s1.Pin(context.Background(), []string{"D"}); err != nil {
		t.Fatal(err)
	}
	s2 := newSvc(t, fsys, gib, func(o *Options) { fastPinner(o); o.Dir = dir })
	ctx, cancel := context.WithCancel(context.Background())
	s2.Start(ctx)
	defer func() { cancel(); s2.Stop() }()
	waitFor(t, "read after restart", func() bool { return len(fsys.readLog()) == 1 })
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
