package syncer

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
)

// Chain repair never renames through a symlink (issue #166): both ends are
// vetted, the file behind the link stays, and the error is ErrThroughSymlink.
func TestBisync_ChainRepair_RenameLocal_ThroughSymlink(t *testing.T) {
	root, outside := escapeFixture(t)
	createLocalFile(t, filepath.Dir(outside), "outside/notes.md.old.1.old.1", deleteT0)
	b, _, _, _, _, _ := newTestBisync(t, root, false)

	for _, tt := range []struct{ name, from, to string }{
		{"from_below_link", "link/notes.md.old.1.old.1", "notes.md.old.2"},
		{"to_below_link", "real.txt", "link/notes.md.old.2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := b.renameLocal(tt.from, tt.to); !errors.Is(err, ErrThroughSymlink) {
				t.Fatalf("renameLocal(%q, %q) = %v, want ErrThroughSymlink", tt.from, tt.to, err)
			}
			if _, err := os.Lstat(filepath.Join(outside, "notes.md.old.1.old.1")); err != nil {
				t.Errorf("outside file moved through the link: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(outside, "notes.md.old.2")); err == nil {
				t.Error("a file was created through the link")
			}
			if _, err := os.Lstat(filepath.Join(root, "real.txt")); err != nil {
				t.Errorf("real.txt moved: %v", err)
			}
		})
	}
}

// Through RepairChains the refusal is logged once (the "chain repair
// failed" ERROR), not twice.
func TestBisync_ChainRepair_ThroughSymlink_LoggedOnce(t *testing.T) {
	root, outside := escapeFixture(t)
	createLocalFile(t, filepath.Dir(outside), "outside/notes.md", deleteT0)
	createLocalFile(t, filepath.Dir(outside), "outside/notes.md.old.1.old.1", deleteT0)
	b, _, _, _, _, _ := newTestBisync(t, root, false)
	var logBuf bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&logBuf, nil))

	deps := RepairDeps{
		Matcher:      b.cfg.Matcher,
		RenameLocal:  b.renameLocal,
		RenameRemote: func(context.Context, string, string) error { return nil },
		JournalGet:   b.journal.Get, JournalDelete: b.journal.Delete, JournalPut: b.journal.Put,
		Log: log,
	}
	locals := []LocalFileInfo{{Path: "link/notes.md"}, {Path: "link/notes.md.old.1.old.1"}}
	if _, err := RepairChains(context.Background(), deps, locals, nil); err != nil {
		t.Fatalf("RepairChains: %v", err)
	}

	if got := bytes.Count(logBuf.Bytes(), []byte(`"level":"ERROR"`)); got != 1 {
		t.Errorf("ERROR lines = %d, want 1; log: %s", got, logBuf.String())
	}
	if _, err := os.Lstat(filepath.Join(outside, "notes.md.old.1.old.1")); err != nil {
		t.Errorf("outside file moved through the link: %v", err)
	}
}
