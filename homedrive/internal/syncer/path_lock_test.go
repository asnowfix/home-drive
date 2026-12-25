package syncer

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const lockWait = 5 * time.Second

// waitDone fails the test if done is not closed within lockWait.
func waitDone(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(lockWait):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func goDone(fn func()) <-chan struct{} {
	ch := make(chan struct{})
	go func() { defer close(ch); fn() }()
	return ch
}

func TestPathLocks_SamePathExcludes(t *testing.T) {
	l := NewPathLocks()
	unlock := l.Lock("a")
	var entered atomic.Bool
	done := goDone(func() { defer l.Lock("a")(); entered.Store(true) })
	time.Sleep(20 * time.Millisecond) // not load-bearing: the check below is
	if entered.Load() {
		t.Fatal("second Lock(a) entered while the first was held")
	}
	unlock()
	waitDone(t, done, "second holder")
	if n := l.Len(); n != 0 {
		t.Errorf("Len() = %d after release, want 0", n)
	}
}

func TestPathLocks_DifferentPathsDoNotBlock(t *testing.T) {
	l := NewPathLocks()
	defer l.Lock("a")()
	done := goDone(func() { l.Lock("b")() })
	waitDone(t, done, "Lock(b) while a is held")
}

func TestPathLocks_ReverseOrderNoDeadlock(t *testing.T) {
	tests := []struct {
		name string
		a, b []string
	}{
		{"reversed pair", []string{"x", "y"}, []string{"y", "x"}},
		{"duplicates", []string{"x", "x", "y"}, []string{"y", "y", "x"}},
		{"folder and descendant", []string{"d", "d/f"}, []string{"d/f", "d"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			l := NewPathLocks()
			var wg sync.WaitGroup
			for _, paths := range [][]string{tt.a, tt.b, tt.a, tt.b} {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for range 500 {
						l.Lock(paths...)()
					}
				}()
			}
			waitDone(t, goDone(wg.Wait), "multi-path lockers")
			if n := l.Len(); n != 0 {
				t.Errorf("Len() = %d after all released, want 0", n)
			}
		})
	}
}

func TestPathLocks_NilIsNoop(t *testing.T) {
	var l *PathLocks
	l.Lock("a", "b")()
	if l.Len() != 0 {
		t.Error("nil PathLocks must hold nothing")
	}
}

func TestPathLocks_UnlockTwiceIsSafe(t *testing.T) {
	l := NewPathLocks()
	unlock := l.Lock("a")
	unlock()
	unlock()
	l.Lock("a")()
	if n := l.Len(); n != 0 {
		t.Errorf("Len() = %d, want 0", n)
	}
}

// raceRemote wraps mockRemoteFS with content tracking, an ordered event log
// and a pause after the push's Stat, the window of issue #342.
type raceRemote struct {
	*mockRemoteFS
	log      *eventLog
	content  sync.Map // remote path -> string
	pauseOn  string   // path whose Stat pauses; "" disables
	statted  chan struct{}
	resume   chan struct{}
	pauseOne sync.Once
}

type eventLog struct {
	mu sync.Mutex
	ev []string
}

func (l *eventLog) add(s string) { l.mu.Lock(); l.ev = append(l.ev, s); l.mu.Unlock() }
func (l *eventLog) all() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.ev...)
}

func (r *raceRemote) Stat(ctx context.Context, p string) (RemoteObject, error) {
	obj, err := r.mockRemoteFS.Stat(ctx, p)
	r.log.add("stat")
	if p == r.pauseOn {
		r.pauseOne.Do(func() { close(r.statted); <-r.resume })
	}
	return obj, err
}

func (r *raceRemote) CopyFile(ctx context.Context, src, dstDir string) (RemoteObject, error) {
	r.log.add("copy")
	obj, err := r.mockRemoteFS.CopyFile(ctx, src, dstDir)
	if err == nil {
		data, _ := os.ReadFile(src)
		r.content.Store(obj.Path, string(data))
	}
	return obj, err
}

func (r *raceRemote) DownloadFile(_ context.Context, remotePath, localPath string) error {
	r.log.add("download")
	v, _ := r.content.Load(remotePath)
	s, _ := v.(string)
	return os.WriteFile(localPath, []byte(s), 0o644)
}

type raceStore struct {
	*mockStore
	log *eventLog
}

func (s *raceStore) Get(ctx context.Context, p string) (JournalEntry, bool, error) {
	s.log.add("get")
	return s.mockStore.Get(ctx, p)
}

func (s *raceStore) Put(ctx context.Context, e JournalEntry) error {
	s.log.add("put")
	return s.mockStore.Put(ctx, e)
}

// raceWorld is a push Syncer and a Puller on one root, remote, store and
// PathLocks, like the agent wires them.
type raceWorld struct {
	s      *Syncer
	p      *Puller
	remote *raceRemote
	store  *raceStore
	locks  *PathLocks
	root   string
}

func newRaceWorld(t *testing.T, pauseOn string) *raceWorld {
	t.Helper()
	log := &eventLog{}
	w := &raceWorld{
		remote: &raceRemote{mockRemoteFS: newMockRemoteFS(), log: log, pauseOn: pauseOn,
			statted: make(chan struct{}), resume: make(chan struct{})},
		store: &raceStore{mockStore: newMockStore(), log: log},
		locks: NewPathLocks(),
		root:  t.TempDir(),
	}
	cfg := DefaultConfig()
	cfg.Workers = 2
	cfg.LocalRoot = w.root
	cfg.Retry.MaxAttempts = 1
	w.s = New(cfg, w.remote, w.store, newMockAuditLogger(), newMockPublisher(),
		newDiscardLogger(), WithSleepFunc(noSleep), WithPathLocks(w.locks))
	w.p = NewPuller(PullerConfig{
		Interval: 30 * time.Second, LocalRoot: w.root, ConflictPolicy: PolicyNewerWins,
		PathLocks: w.locks,
	}, w.remote, w.store, newMockAuditLogger(), newMockPublisher(), newDiscardLogger(),
		fixedClock(checkLocal.Add(time.Hour)))
	return w
}

func (w *raceWorld) writeLocal(t *testing.T, name, content string, mtime time.Time) {
	t.Helper()
	p := filepath.Join(w.root, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

// TestPathLocks_PullWaitsForPushOfSamePath interleaves a Puller change with a
// push of the same path, paused between its Drive lookup and its upload. The
// pull must start only after the push journaled: a pull inside the window
// resolves against a journal the push is about to rewrite. Without the lock
// the waiter hook never fires and the test fails on its timeout.
func TestPathLocks_PullWaitsForPushOfSamePath(t *testing.T) {
	w := newRaceWorld(t, checkName)
	w.writeLocal(t, checkName, "local-edit", checkLocal)
	w.remote.content.Store(checkName, "v1")
	w.remote.Seed(checkName, checkBase, hexMD5("v1"))
	w.store.entries[checkName] = JournalEntry{
		Path: checkName, LocalMtime: checkBase, RemoteMtime: checkBase,
		RemoteMD5: hexMD5("v1"), LastOrigin: "local",
	}
	var calls atomic.Int32
	queued := make(chan struct{})
	w.locks.waiters = func(string) {
		if calls.Add(1) == 2 { // the push took the first, the pull is the second
			close(queued)
		}
	}

	ctx := context.Background()
	pushDone := goDone(func() {
		w.s.handleEvent(ctx, Event{Path: checkName, Op: OpWrite, At: time.Now()})
	})
	waitDone(t, w.remote.statted, "push to reach its Drive lookup")

	// A Drive change for the same path, polled now: older than the local edit.
	v2 := RemoteObject{Path: checkName, Size: 2, MD5: hexMD5("v2"), ModTime: checkRemote, RemoteID: "id-doc"}
	var pullErr error
	pullDone := goDone(func() { pullErr = w.p.processChange(ctx, Change{Path: checkName, Object: &v2}) })
	waitDone(t, queued, "pull to queue behind the push")
	if got := w.remote.log.all(); len(got) != 2 || got[1] != "stat" {
		t.Fatalf("events before the push resumed = %v, want [get stat]", got)
	}

	close(w.remote.resume)
	waitDone(t, pushDone, "push")
	waitDone(t, pullDone, "pull")
	if pullErr != nil {
		t.Fatalf("processChange: %v", pullErr)
	}

	// The push's whole lookup-upload-journal sequence precedes the pull's.
	got := strings.Join(w.remote.log.all(), ",")
	if !strings.HasPrefix(got, "get,stat,copy,put,get,") {
		t.Errorf("event order = %s, want the push (get,stat,copy,put) before any pull event", got)
	}
	// Clean outcome: Drive and local agree on the local edit, nothing lost,
	// nothing renamed aside.
	if v, _ := w.remote.content.Load(checkName); v != "local-edit" {
		t.Errorf("Drive content = %v, want local-edit", v)
	}
	if b, _ := os.ReadFile(filepath.Join(w.root, checkName)); string(b) != "local-edit" {
		t.Errorf("local content = %q, want local-edit", b)
	}
	if m, _ := filepath.Glob(filepath.Join(w.root, "*.old.*")); len(m) != 0 {
		t.Errorf("unexpected conflict copies: %v", m)
	}
	if n := w.locks.Len(); n != 0 {
		t.Errorf("PathLocks.Len() = %d after both finished, want 0", n)
	}
}

// TestPathLocks_PushOfOtherPathNotBlocked pauses the push of one path inside
// its lookup window and pushes another path meanwhile.
func TestPathLocks_PushOfOtherPathNotBlocked(t *testing.T) {
	w := newRaceWorld(t, checkName)
	w.writeLocal(t, checkName, "a", checkLocal)
	w.writeLocal(t, "other.txt", "b", checkLocal)
	ctx := context.Background()

	slow := goDone(func() { w.s.handleEvent(ctx, Event{Path: checkName, Op: OpWrite, At: time.Now()}) })
	waitDone(t, w.remote.statted, "first push to pause")
	fast := goDone(func() { w.s.handleEvent(ctx, Event{Path: "other.txt", Op: OpWrite, At: time.Now()}) })
	waitDone(t, fast, "push of another path while the first is paused")
	if !w.remote.HasFile("other.txt") {
		t.Error("other.txt was not uploaded")
	}
	if w.locks.Len() != 1 {
		t.Errorf("PathLocks.Len() = %d while one push is in flight, want 1", w.locks.Len())
	}
	close(w.remote.resume)
	waitDone(t, slow, "paused push")
	if n := w.locks.Len(); n != 0 {
		t.Errorf("PathLocks.Len() = %d after all pushes, want 0", n)
	}
}

// TestPathLocks_DirRenameLocksBothEnds checks a rename waits for a push on
// either end and that opposite-direction renames cannot deadlock.
func TestPathLocks_DirRenameLocksBothEnds(t *testing.T) {
	w := newRaceWorld(t, "")
	ctx := context.Background()
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(2)
		go func() { defer wg.Done(); w.s.handleDirRename(ctx, DirRename{From: "a", To: "b"}) }()
		go func() { defer wg.Done(); w.s.handleDirRename(ctx, DirRename{From: "b", To: "a"}) }()
	}
	waitDone(t, goDone(wg.Wait), "opposite dir renames")
	if n := w.locks.Len(); n != 0 {
		t.Errorf("PathLocks.Len() = %d, want 0", n)
	}
}
