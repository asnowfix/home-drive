package pins

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestPinner_NewFileInPinnedFolder: a file added after the pin is queued and
// read in full on the notification alone (the interval is an hour), and is
// counted in the root's size.
func TestPinner_NewFileInPinnedFolder(t *testing.T) {
	tests := []struct {
		name string
		path string // reported by the notification
		size int64
	}{
		{"remote add", "Docs/new.txt", 4 * kib},
		{"local create or write", "Docs/sub/made.odt", 8 * kib},
		{"local move in", "Docs/moved.bin", 2 * kib},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fsys := newFakeFS(map[string]int64{"Docs/old.txt": kib})
			s := newSvc(t, fsys, gib, fastPinner)
			ctx := started(t, s)
			if _, err := s.Pin(ctx, []string{"Docs"}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "initial read", func() bool { return len(fsys.readLog()) == 1 && s.QueueLen() == 0 })
			fsys.mu.Lock()
			fsys.files[tt.path] = tt.size
			fsys.mu.Unlock()
			s.NotifyChange(tt.path)
			waitFor(t, "full read of the new file", func() bool {
				for _, r := range fsys.readLog() {
					if r == tt.path+":all" {
						return true
					}
				}
				return false
			})
			waitFor(t, "size refresh", func() bool { return s.PinnedBytes() == kib+tt.size })
		})
	}
}

func TestPinner_SizeRefreshPersistence(t *testing.T) {
	tests := []struct {
		name      string
		gap       time.Duration
		wantOnDsk int64 // bytes in pins.json right after the refresh
		afterStop int64 // and after Stop
	}{
		{"saved at once past the gap", time.Nanosecond, 3 * kib, 3 * kib},
		{"batched within the gap, flushed on Stop", time.Hour, kib, 3 * kib},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			fsys := newFakeFS(map[string]int64{"D/a": kib})
			s := newSvc(t, fsys, gib, func(o *Options) { fastPinner(o); o.Dir = dir; o.SaveGap = tt.gap })
			ctx, cancel := context.WithCancel(context.Background())
			s.Start(ctx)
			if _, err := s.Pin(ctx, []string{"D"}); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "idle", func() bool { return s.QueueLen() == 0 && len(fsys.readLog()) == 1 })
			fsys.mu.Lock()
			fsys.files["D/b"] = 2 * kib
			fsys.mu.Unlock()
			s.NotifyChange("D/b")
			waitFor(t, "memory refresh", func() bool { return s.PinnedBytes() == 3*kib })
			time.Sleep(20 * time.Millisecond)
			if got := storedBytes(t, dir); got != tt.wantOnDsk {
				t.Errorf("pins.json bytes = %d, want %d", got, tt.wantOnDsk)
			}
			cancel()
			s.Stop()
			if got := storedBytes(t, dir); got != tt.afterStop {
				t.Errorf("pins.json bytes after Stop = %d, want %d", got, tt.afterStop)
			}
		})
	}
}

func storedBytes(t *testing.T, dir string) int64 {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, storeFile))
	if err != nil {
		t.Fatal(err)
	}
	var doc storeDoc
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	var n int64
	for _, r := range doc.Roots {
		n += r.Bytes
	}
	return n
}

// TestPinner_GrowthPastLimitWarnsAndKeepsPin: growth over the 80% limit is
// logged at WARN and the folder stays pinned.
func TestPinner_GrowthPastLimitWarnsAndKeepsPin(t *testing.T) {
	var buf syncBuf
	log := slog.New(slog.NewJSONHandler(&buf, nil))
	fsys := newFakeFS(map[string]int64{"D/a": 100})
	s := newSvc(t, fsys, 1000, func(o *Options) { fastPinner(o); o.Log = log }) // limit 800
	ctx := started(t, s)
	if _, err := s.Pin(ctx, []string{"D"}); err != nil {
		t.Fatal(err)
	}
	fsys.mu.Lock()
	fsys.files["D/big"] = 900
	fsys.mu.Unlock()
	s.NotifyChange("D/big")
	waitFor(t, "refresh", func() bool { return s.PinnedBytes() == 1000 })
	waitFor(t, "warning", func() bool { return strings.Contains(buf.String(), "past the pin limit") })
	if st := s.PinState("D/big"); st.Kind != PinnedInherited {
		t.Errorf("D/big pin state = %v, want inherited (no silent unpin)", st)
	}
	if got := s.Roots(); len(got) != 1 || got[0] != "D" {
		t.Errorf("roots = %v, want [D]", got)
	}
}

// syncBuf is a goroutine-safe log sink.
type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}
