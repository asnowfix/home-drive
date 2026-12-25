package syncer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestBisync_PullNoEchoPush_Cases: a file pulled by bisync must not be
// pushed back by the next pass, and a further pass must do nothing (#325).
// The mock download leaves the file with the current mtime, far from the
// listed remote mtime, like a real download whose mtime was not preserved.
func TestBisync_PullNoEchoPush_Cases(t *testing.T) {
	remoteMtime := time.Date(2026, 4, 28, 12, 0, 0, 0, time.UTC)

	tests := []struct {
		name  string
		setup func(w *guardWorld)
	}{
		{"remote_only", func(w *guardWorld) {
			w.remote.Seed("docs/a.docx", remoteMtime, "m1")
		}},
		{"remote_wins_conflict", func(w *guardWorld) {
			createLocalFile(w.t, w.root, "docs/a.docx", remoteMtime.Add(-48*time.Hour))
			w.remote.Seed("docs/a.docx", remoteMtime, "m1")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newGuardWorld(t, false)
			tt.setup(w)

			w.b.execute(context.Background())
			if n := len(w.remote.downloadedFiles); n != 1 {
				t.Fatalf("pass 1: downloads = %d, want 1", n)
			}

			// The journal must match what the watcher and classify see.
			info, err := os.Stat(filepath.Join(w.root, "docs", "a.docx"))
			if err != nil {
				t.Fatal(err)
			}
			entry, _ := w.journal.Get("docs/a.docx")
			if !mtimeClose(entry.LocalMtime, info.ModTime()) {
				t.Errorf("journal LocalMtime %v, file mtime %v: echo guard would not match",
					entry.LocalMtime, info.ModTime())
			}

			w.b.execute(context.Background())
			w.b.execute(context.Background())
			// The renamed conflict loser (.old.N) is legitimately pushed.
			for _, c := range w.remote.copiedFiles {
				if filepath.Base(c.Src) == "a.docx" {
					t.Errorf("echo push of %s after pull", c.Src)
				}
			}
			if n := len(w.remote.downloadedFiles); n != 1 {
				t.Errorf("downloads after 3 passes = %d, want 1 (loop)", n)
			}
		})
	}
}
