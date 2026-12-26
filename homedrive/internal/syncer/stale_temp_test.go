package syncer

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCleanStaleDownloadTemps_Cases(t *testing.T) {
	root := t.TempDir()
	write := func(rel string) string {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	stale := []string{
		write(".a.txt.homedrive-tmp-123"),
		write("sub/dir/.b.bin.homedrive-tmp-9"),
	}
	keep := []string{
		write("a.txt"),
		write("homedrive-tmp-notes.txt"),        // not hidden: a user file
		write(".hidden"),                        // hidden, no infix
		write(".Trash-1000/.c.homedrive-tmp-1"), // trash is never entered
	}

	if got := CleanStaleDownloadTemps(root, newDiscardLogger()); got != len(stale) {
		t.Errorf("removed = %d, want %d", got, len(stale))
	}
	for _, p := range stale {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("stale temp %s still present (%v)", p, err)
		}
	}
	for _, p := range keep {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("file %s must be kept: %v", p, err)
		}
	}
}

// TestBisync_StaleTempNotPushed checks the listing bisync diffs against
// ignores a leftover temp file, so nothing is uploaded for it.
func TestBisync_StaleTempNotPushed(t *testing.T) {
	root := t.TempDir()
	t0 := time.Date(2026, 4, 28, 12, 0, 0, 0, time.UTC)
	createLocalFile(t, root, "a.txt", t0)
	createLocalFile(t, root, "sub/.a.txt.homedrive-tmp-77", t0)
	b, _, _ := newNestedBisync(t, root, t0)

	files, err := b.walkLocal(context.Background())
	if err != nil {
		t.Fatalf("walkLocal: %v", err)
	}
	if len(files) != 1 || files[0].Path != "a.txt" {
		t.Errorf("walkLocal = %+v, want only a.txt", files)
	}
}
