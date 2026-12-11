package syncer

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/store"
)

// A retention-GC refusal (an .old.<N> under a symlinked directory) must not
// report a prune: the journal entry stays, no audit line, no MQTT event,
// the file behind the link stays, and the refusal is logged at ERROR.
func TestBisync_RetentionGC_ThroughSymlink_KeepsEntry(t *testing.T) {
	root, outside := escapeFixture(t)
	b, _, _, journal, mqtt, audit := newTestBisync(t, root, false)
	var logBuf bytes.Buffer
	b.log = slog.New(slog.NewJSONHandler(&logBuf, nil))
	b.cfg.Retention = store.RetentionPolicy{MaxPerFile: 1}

	for _, n := range []string{"f.txt.old.1", "f.txt.old.2"} {
		createLocalFile(t, filepath.Dir(outside), "outside/"+n, deleteT0)
		journal.Seed(JournalEntry{
			Path: "link/" + n, LocalMtime: deleteT0, RemoteMtime: deleteT0,
			RemoteMD5: "m0", LastOrigin: "local",
		})
	}

	b.pruneAfterConflict(context.Background(), "link/f.txt")

	for _, n := range []string{"link/f.txt.old.1", "link/f.txt.old.2"} {
		if !journal.Exists(n) {
			t.Errorf("journal entry %s dropped although nothing was pruned", n)
		}
	}
	for _, n := range []string{"f.txt.old.1", "f.txt.old.2"} {
		if _, err := os.Lstat(filepath.Join(outside, n)); err != nil {
			t.Errorf("outside/%s removed through the link: %v", n, err)
		}
	}
	if strings.Contains(audit.String(), "conflict_gc") {
		t.Errorf("audit records a prune that did not happen: %s", audit.String())
	}
	if len(mqtt.published) != 0 {
		t.Errorf("MQTT published %v for a prune that did not happen", mqtt.published)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, `"level":"ERROR"`) || !strings.Contains(logs, "through a symlink") {
		t.Errorf("no ERROR naming the refusal; log: %s", logs)
	}
}

// A regular .old.<N> is still pruned and its entry dropped (no regression).
func TestBisync_RetentionGC_RegularFile_Pruned(t *testing.T) {
	root := t.TempDir()
	b, _, _, journal, _, _ := newTestBisync(t, root, false)
	b.cfg.Retention = store.RetentionPolicy{MaxPerFile: 1}
	for i, n := range []string{"f.txt.old.1", "f.txt.old.2"} {
		createLocalFile(t, root, n, deleteT0)
		mt := deleteT0.Add(time.Duration(i) * time.Minute)
		journal.Seed(JournalEntry{
			Path: n, LocalMtime: mt, RemoteMtime: mt,
			RemoteMD5: "m0", LastOrigin: "local",
		})
	}

	b.pruneAfterConflict(context.Background(), "f.txt")

	if journal.Exists("f.txt.old.1") && journal.Exists("f.txt.old.2") {
		t.Error("no sibling pruned for a regular file")
	}
}
