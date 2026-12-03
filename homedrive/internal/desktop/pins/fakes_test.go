package pins

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/cacheprobe"
)

var quietLog = slog.New(slog.NewJSONHandler(io.Discard, nil))

const (
	kib int64 = 1 << 10
	gib int64 = 1 << 30
)

// fakeFS is an in-memory FS. Files are given as path -> size; directories
// are implied by the paths.
type fakeFS struct {
	mu    sync.Mutex
	files map[string]int64
	mtime map[string]time.Time
	reads []string // "path:n" in order
	err   error    // returned by ReadDir and Stat when set
	hang  bool     // ReadDir blocks until ctx is cancelled

	// The fake VFS cache, as seen by the pinner's CacheProbe: a full read
	// makes a file Full, a one-byte read makes an uncached file Partial.
	cache map[string]cacheprobe.Info
}

func newFakeFS(files map[string]int64) *fakeFS {
	return &fakeFS{files: files, mtime: map[string]time.Time{}, cache: map[string]cacheprobe.Info{}}
}

func (f *fakeFS) isDir(p string) bool {
	for q := range f.files {
		if strings.HasPrefix(q, p+"/") {
			return true
		}
	}
	return false
}

func (f *fakeFS) Stat(_ context.Context, p string) (Entry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return Entry{}, f.err
	}
	if n, ok := f.files[p]; ok {
		return Entry{Name: p, Size: n, ModTime: f.mtime[p]}, nil
	}
	if f.isDir(p) {
		return Entry{Name: p, IsDir: true}, nil
	}
	return Entry{}, ErrNotExist
}

func (f *fakeFS) ReadDir(ctx context.Context, p string) ([]Entry, error) {
	f.mu.Lock()
	hang, err := f.hang, f.err
	f.mu.Unlock()
	if hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	seen := map[string]Entry{}
	for q, n := range f.files {
		rest, ok := strings.CutPrefix(q, p+"/")
		if !ok {
			continue
		}
		name, _, nested := strings.Cut(rest, "/")
		if nested {
			seen[name] = Entry{Name: name, IsDir: true}
		} else {
			seen[name] = Entry{Name: name, Size: n, ModTime: f.mtime[q]}
		}
	}
	out := make([]Entry, 0, len(seen))
	for _, e := range seen {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (f *fakeFS) ReadFile(_ context.Context, p string, n int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.files[p]; !ok {
		return ErrNotExist
	}
	f.reads = append(f.reads, p+":"+itoa(n))
	in := f.cache[p]
	switch {
	case n < 0:
		in = cacheprobe.Info{State: cacheprobe.Full, Size: f.files[p], ATime: time.Now()}
	case in.State != cacheprobe.Full:
		in = cacheprobe.Info{State: cacheprobe.Partial, Size: f.files[p], ATime: time.Now()}
	default:
		in.ATime = time.Now()
	}
	f.cache[p] = in
	return nil
}

// Lookup implements CacheProbe.
func (f *fakeFS) Lookup(p string) cacheprobe.Info {
	f.mu.Lock()
	defer f.mu.Unlock()
	if in, ok := f.cache[p]; ok {
		return in
	}
	return cacheprobe.Info{State: cacheprobe.None}
}

// evict removes a file from the fake cache, as LRU eviction does.
func (f *fakeFS) evict(p string) {
	f.mu.Lock()
	delete(f.cache, p)
	f.mu.Unlock()
}

// age makes the cached access time of p old.
func (f *fakeFS) age(p string) {
	f.mu.Lock()
	in := f.cache[p]
	in.ATime = time.Now().Add(-24 * time.Hour)
	f.cache[p] = in
	f.mu.Unlock()
}

func (f *fakeFS) readLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.reads...)
}

func (f *fakeFS) clearReads() {
	f.mu.Lock()
	f.reads = nil
	f.mu.Unlock()
}

func itoa(n int64) string {
	if n < 0 {
		return "all"
	}
	return "1"
}

// newSvc builds a Service on fsys with a cap of capBytes and no state dir.
func newSvc(t *testing.T, fsys FS, capBytes int64, mod func(*Options)) *Service {
	t.Helper()
	opt := Options{FS: fsys, CapBytes: capBytes, Log: quietLog}
	if p, ok := fsys.(CacheProbe); ok {
		opt.Probe = p
	}
	if mod != nil {
		mod(&opt)
	}
	s, err := NewService(opt)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

var errBoom = errors.New("boom")
