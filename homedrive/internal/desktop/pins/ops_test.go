package pins

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"
)

// tree: 100 GiB of photos (two folders), a 10 GiB doc, and small files; cap
// 256 GiB, so the pin limit is 204 GiB (floor of 0.8 x 256 GiB = 204.8).
func testTree() map[string]int64 {
	return map[string]int64{
		"Photos/2024/a.jpg": 40 * gib, "Photos/2024/b.jpg": 30 * gib, "Photos/2025/c.jpg": 30 * gib,
		"Docs/big.iso": 10 * gib, "Docs/sub/x.txt": kib, "Docs/sub/y.txt": 2 * kib,
		"Video/all.mkv": 150 * gib, "note.txt": 5,
	}
}

func TestPin_Rules(t *testing.T) {
	const capBytes = 256 * gib
	tests := []struct {
		name      string
		pre       []string // pinned first
		pin       []string
		wantPaths []string
		wantRoots []string
		wantBytes int64
		wantErr   func(error) bool
	}{
		{name: "folder", pin: []string{"Docs"}, wantPaths: []string{"Docs"},
			wantRoots: []string{"Docs"}, wantBytes: 10*gib + 3*kib},
		{name: "file", pin: []string{"note.txt"}, wantPaths: []string{"note.txt"},
			wantRoots: []string{"note.txt"}, wantBytes: 5},
		{name: "trailing slash and duplicates", pin: []string{"Docs/", "Docs"}, wantPaths: []string{"Docs"},
			wantRoots: []string{"Docs"}, wantBytes: 10*gib + 3*kib},
		{name: "absorbs inner pins", pre: []string{"Docs/sub", "Docs/big.iso"}, pin: []string{"Docs"},
			wantPaths: []string{"Docs"}, wantRoots: []string{"Docs"}, wantBytes: 10*gib + 3*kib},
		{name: "inside a pinned folder is a no-op", pre: []string{"Docs"}, pin: []string{"Docs/sub/x.txt"},
			wantPaths: []string{"Docs/sub/x.txt"}, wantRoots: []string{"Docs"}, wantBytes: 10*gib + 3*kib},
		{name: "already pinned is a no-op", pre: []string{"Docs"}, pin: []string{"Docs"},
			wantPaths: []string{"Docs"}, wantRoots: []string{"Docs"}, wantBytes: 10*gib + 3*kib},
		{name: "folder and child in one request, child first", pin: []string{"Docs/sub", "Docs"},
			wantPaths: []string{"Docs/sub", "Docs"}, wantRoots: []string{"Docs"}, wantBytes: 10*gib + 3*kib},
		{name: "two roots", pre: []string{"Photos"}, pin: []string{"Docs/big.iso"},
			wantPaths: []string{"Docs/big.iso"}, wantRoots: []string{"Docs/big.iso", "Photos"}, wantBytes: 110 * gib},
		{name: "over the limit", pre: []string{"Photos"}, pin: []string{"Video"},
			wantErr: func(err error) bool {
				var l *LimitError
				return errors.As(err, &l) && l.Path == "Video" && l.ItemBytes == 150*gib &&
					l.PinnedAfter == 250*gib && l.LimitBytes == capBytes*4/5 && l.CapBytes == capBytes
			}},
		{name: "absorption counts bytes once", pre: []string{"Photos/2024"}, pin: []string{"Photos"},
			wantPaths: []string{"Photos"}, wantRoots: []string{"Photos"}, wantBytes: 100 * gib},
		{name: "all or nothing", pin: []string{"Docs", "Video", "Photos"},
			wantErr: func(err error) bool { var l *LimitError; return errors.As(err, &l) && l.Path == "Photos" }},
		{name: "missing path", pin: []string{"Docs", "Nope"},
			wantErr: func(err error) bool { return errors.Is(err, ErrNotExist) }},
		{name: "invalid path", pin: []string{"../x"}, wantErr: func(err error) bool { return errors.Is(err, ErrInvalidPath) }},
		{name: "mount root", pin: []string{"/"}, wantErr: func(err error) bool { return errors.Is(err, ErrInvalidPath) }},
		{name: "empty request", pin: nil, wantErr: func(err error) bool { return errors.Is(err, ErrInvalidPath) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newSvc(t, newFakeFS(testTree()), capBytes, nil)
			if len(tc.pre) > 0 {
				if _, err := s.Pin(context.Background(), tc.pre); err != nil {
					t.Fatalf("pre-pin: %v", err)
				}
			}
			before := s.Roots()
			res, err := s.Pin(context.Background(), tc.pin)
			if tc.wantErr != nil {
				if err == nil || !tc.wantErr(err) {
					t.Fatalf("err = %v", err)
				}
				if !reflect.DeepEqual(s.Roots(), before) {
					t.Errorf("roots changed on error: %v -> %v", before, s.Roots())
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(res.Paths, tc.wantPaths) || !reflect.DeepEqual(s.Roots(), tc.wantRoots) ||
				res.PinnedBytes != tc.wantBytes || s.PinnedBytes() != tc.wantBytes {
				t.Errorf("paths %v roots %v bytes %d (service %d), want %v %v %d",
					res.Paths, s.Roots(), res.PinnedBytes, s.PinnedBytes(), tc.wantPaths, tc.wantRoots, tc.wantBytes)
			}
			if res.LimitBytes != capBytes*4/5 {
				t.Errorf("limit = %d, want %d", res.LimitBytes, capBytes*4/5)
			}
		})
	}
}

func TestPin_ExactLimit(t *testing.T) {
	// Photos is 100 GiB: a 125 GiB cap gives a limit of exactly 100 GiB, a
	// 124 GiB cap one byte-range below it.
	tests := []struct {
		name     string
		capBytes int64
		ok       bool
	}{{"at the limit", 125 * gib, true}, {"just over", 124 * gib, false}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newSvc(t, newFakeFS(testTree()), tc.capBytes, nil)
			_, err := s.Pin(context.Background(), []string{"Photos"})
			var l *LimitError
			if tc.ok && err != nil || !tc.ok && !errors.As(err, &l) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}

func TestPin_RootCap(t *testing.T) {
	files := map[string]int64{}
	for i := 0; i <= MaxRoots; i++ {
		files[fmt.Sprintf("d%03d/f", i)] = 1
	}
	tests := []struct {
		name  string
		count int
		ok    bool
	}{{"at the cap", MaxRoots, true}, {"cap plus one", MaxRoots + 1, false}}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newSvc(t, newFakeFS(files), 1<<40, nil)
			var err error
			for i := 0; i < tc.count && err == nil; i += MaxBatch {
				var batch []string
				for j := i; j < i+MaxBatch && j < tc.count; j++ {
					batch = append(batch, fmt.Sprintf("d%03d", j))
				}
				_, err = s.Pin(context.Background(), batch)
			}
			if tc.ok && err != nil || !tc.ok && !errors.Is(err, ErrTooManyPins) {
				t.Fatalf("err = %v", err)
			}
			if got := len(s.Roots()); tc.ok && got != MaxRoots || !tc.ok && got > MaxRoots {
				t.Errorf("roots = %d", got)
			}
		})
	}
}

func TestPin_SizingDeadline(t *testing.T) {
	fire := make(chan time.Time)
	fsys := newFakeFS(testTree())
	fsys.hang = true
	s := newSvc(t, fsys, 256*gib, func(o *Options) {
		o.After = func(d time.Duration) <-chan time.Time {
			if d != DefaultSizingTimeout {
				t.Errorf("deadline = %v, want 20s", d)
			}
			return fire
		}
	})
	errc := make(chan error, 1)
	go func() { _, err := s.Pin(context.Background(), []string{"Docs"}); errc <- err }()
	fire <- time.Time{} // the 20 s are over
	if err := <-errc; !errors.Is(err, ErrSizingTimeout) {
		t.Fatalf("err = %v, want ErrSizingTimeout", err)
	}
	if len(s.Roots()) != 0 {
		t.Errorf("roots = %v, want none", s.Roots())
	}
}

func TestPin_DriveError(t *testing.T) {
	fsys := newFakeFS(testTree())
	fsys.err = errBoom
	s := newSvc(t, fsys, 256*gib, nil)
	if _, err := s.Pin(context.Background(), []string{"Docs"}); !errors.Is(err, ErrDriveUnreachable) {
		t.Fatalf("err = %v, want ErrDriveUnreachable", err)
	}
}

func TestUnpin_Cases(t *testing.T) {
	tests := []struct {
		name    string
		unpin   []string
		wantErr func(error) bool
		roots   []string
	}{
		{name: "root", unpin: []string{"Docs"}, roots: []string{"Photos"}},
		{name: "inherited", unpin: []string{"Docs/sub"}, roots: []string{"Docs", "Photos"},
			wantErr: func(err error) bool { var a *AncestorError; return errors.As(err, &a) && a.Ancestor == "Docs" }},
		{name: "not pinned", unpin: []string{"Video"}, roots: []string{"Docs", "Photos"},
			wantErr: func(err error) bool { var n *NotPinnedError; return errors.As(err, &n) }},
		{name: "all or nothing", unpin: []string{"Docs", "Video"}, roots: []string{"Docs", "Photos"},
			wantErr: func(err error) bool { var n *NotPinnedError; return errors.As(err, &n) }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := newSvc(t, newFakeFS(testTree()), 256*gib, nil)
			if _, err := s.Pin(context.Background(), []string{"Docs", "Photos"}); err != nil {
				t.Fatal(err)
			}
			res, err := s.Unpin(context.Background(), tc.unpin)
			if tc.wantErr != nil && (err == nil || !tc.wantErr(err)) {
				t.Fatalf("err = %v", err)
			}
			if tc.wantErr == nil && (err != nil || res.PinnedBytes != 100*gib) {
				t.Fatalf("res %+v err %v", res, err)
			}
			if !reflect.DeepEqual(s.Roots(), tc.roots) {
				t.Errorf("roots = %v, want %v", s.Roots(), tc.roots)
			}
		})
	}
}

func TestPin_BusyAfterThreeAttempts(t *testing.T) {
	files := map[string]int64{"A/x": 1, "B/x": 1, "C/x": 1}
	s := newSvc(t, newFakeFS(files), gib, nil)
	if _, err := s.Pin(context.Background(), []string{"A", "B", "C"}); err != nil {
		t.Fatal(err)
	}
	// Each attempt, a different folder is unpinned between the sizing and
	// the commit, so a new path needs sizing every time.
	calls := 0
	s.beforeApply = func(attempt int) {
		calls++
		if _, err := s.Unpin(context.Background(), []string{[]string{"A", "B", "C"}[attempt]}); err != nil {
			t.Error(err)
		}
	}
	_, err := s.Pin(context.Background(), []string{"A/x", "B/x", "C/x"})
	if !errors.Is(err, ErrBusy) || calls != maxPinAttempts {
		t.Fatalf("err = %v after %d attempts, want ErrBusy after %d", err, calls, maxPinAttempts)
	}
	if got := s.Roots(); len(got) != 0 {
		t.Errorf("roots = %v, want none (all three were unpinned, nothing pinned)", got)
	}
}
