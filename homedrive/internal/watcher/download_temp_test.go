package watcher

import (
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// TestWatcher_DownloadTempAndRename replays what RcloneFS.DownloadFile does
// (issue #335): write a hidden temp file, then rename it over the
// destination. The temp file must never be emitted, and the final rename must
// be dropped as a self-induced write once the journal entry is recorded after
// the rename (the #122 ordering: the guard is re-run when the debouncer fires).
func TestWatcher_DownloadTempAndRename(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux inotify semantics")
	}
	tests := []struct {
		name         string
		record       bool // journal the destination after the rename
		wantDestPush bool
	}{
		{"journaled after rename is suppressed", true, false},
		{"unjournaled rename is a normal event", false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			dest := filepath.Join(root, "a.txt")
			tmp := filepath.Join(root, ".a.txt.homedrive-tmp-123456")
			store := &stubStore{records: map[string]*SyncRecord{}}
			cfg := Config{LocalRoot: root, Debounce: 300 * time.Millisecond, DirRenamePairWindow: 200 * time.Millisecond}
			w, err := New(cfg, store, slog.Default())
			if err != nil {
				t.Fatal(err)
			}
			startWatcher(t, w)

			if err := os.WriteFile(tmp, []byte("downloaded"), 0o644); err != nil {
				t.Fatal(err)
			}
			mt := time.Now().Add(-time.Hour).Truncate(time.Second)
			if err := os.Chtimes(tmp, mt, mt); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(tmp, dest); err != nil {
				t.Fatal(err)
			}
			if tc.record {
				// The puller journals only after DownloadFile returns, i.e.
				// after the rename, while the debounce window is still open.
				info, err := os.Stat(dest)
				if err != nil {
					t.Fatal(err)
				}
				store.set(dest, &SyncRecord{LocalMtime: info.ModTime(), Size: info.Size()})
			}

			var destEvents int
			for _, ev := range collectEvents(t, w, 900*time.Millisecond) {
				if ev.Event == nil {
					continue
				}
				if ev.Event.Path == tmp {
					t.Errorf("temp file event emitted: %+v", ev.Event)
				}
				if ev.Event.Path == dest {
					destEvents++
				}
			}
			if got := destEvents > 0; got != tc.wantDestPush {
				t.Errorf("destination events = %d, want push=%v", destEvents, tc.wantDestPush)
			}
		})
	}
}
