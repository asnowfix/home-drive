package syncer

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // test: Drive-style MD5 equality
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const checkName = "doc.txt"

var (
	checkBase   = skipT0                       // journal baseline mtime
	checkRemote = skipT0.Add(time.Hour)        // Drive edit
	checkOlder  = skipT0.Add(30 * time.Minute) // Drive edit older than the local one
	checkLocal  = skipT0.Add(2 * time.Hour)
)

func hexMD5(s string) string {
	sum := md5.Sum([]byte(s)) //nolint:gosec // test
	return hex.EncodeToString(sum[:])
}

type checkWorld struct {
	s      *Syncer
	remote *mockRemoteFS
	store  *mockStore
	audit  *mockAuditLogger
	pub    *mockPublisher
	rec    *fakeRecorder
	logs   *bytes.Buffer
	root   string
}

func newCheckWorld(t *testing.T, maxAttempts int, sleep func(context.Context, time.Duration)) *checkWorld {
	t.Helper()
	w := &checkWorld{
		remote: newMockRemoteFS(), store: newMockStore(),
		audit: newMockAuditLogger(), pub: newMockPublisher(),
		rec: &fakeRecorder{}, logs: &bytes.Buffer{}, root: t.TempDir(),
	}
	cfg := DefaultConfig()
	cfg.Workers = 1
	cfg.LocalRoot = w.root
	cfg.Retry.MaxAttempts = maxAttempts
	w.s = New(cfg, w.remote, w.store, w.audit, w.pub,
		slog.New(slog.NewJSONHandler(w.logs, nil)),
		WithSleepFunc(sleep), WithRecorder(w.rec))
	return w
}

func (w *checkWorld) writeLocal(t *testing.T, name, content string, mtime time.Time) {
	t.Helper()
	p := filepath.Join(w.root, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func (w *checkWorld) push(t *testing.T) {
	t.Helper()
	events := make(chan Event, 1)
	events <- Event{Path: checkName, Op: OpWrite, At: time.Now()}
	runSyncer(t, w.s, events, make(chan DirRename), func() {})
}

func TestSyncerPushRemoteCheck_Cases(t *testing.T) {
	baseline := JournalEntry{
		Path: checkName, LocalMtime: checkBase, RemoteMtime: checkBase,
		RemoteMD5: hexMD5("v1"), LastOrigin: "local",
	}
	tests := []struct {
		name       string
		journal    *JournalEntry
		remoteMD5  string // "" = no remote file
		remoteMod  time.Time
		wantCopy   int
		wantMoves  int
		wantDown   int
		wantWinner string // "", "local" or "remote"
	}{
		{"remote unchanged uploads as before", &baseline, hexMD5("v1"), checkBase, 1, 0, 0, ""},
		{"remote touched only (same MD5) uploads", &baseline, hexMD5("v1"), checkRemote, 1, 0, 0, ""},
		{"remote absent with baseline uploads", &baseline, "", time.Time{}, 1, 0, 0, ""},
		{"remote absent no baseline uploads", nil, "", time.Time{}, 1, 0, 0, ""},
		{"remote changed, local newer: local wins", &baseline, hexMD5("v2"), checkRemote, 1, 1, 0, "local"},
		{"remote changed, remote newer: remote wins", &baseline, hexMD5("v2"), checkLocal.Add(time.Hour), 0, 0, 1, "remote"},
		{"remote created, no baseline: conflict", nil, hexMD5("other"), checkOlder, 1, 1, 0, "local"},
		{"remote changed to identical bytes uploads", &baseline, hexMD5("local-edit"), checkRemote, 1, 0, 0, ""},
		{"no baseline, identical bytes uploads", nil, hexMD5("local-edit"), checkRemote, 1, 0, 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newCheckWorld(t, 1, noSleep)
			w.writeLocal(t, checkName, "local-edit", checkLocal)
			if tt.journal != nil {
				w.store.entries[checkName] = *tt.journal
			}
			if tt.remoteMD5 != "" {
				w.remote.Seed(checkName, tt.remoteMod, tt.remoteMD5)
			}
			w.push(t)

			if got := len(w.remote.getCopyCalls()); got != tt.wantCopy {
				t.Errorf("CopyFile calls = %d, want %d", got, tt.wantCopy)
			}
			if got := len(w.remote.getMoveCalls()); got != tt.wantMoves {
				t.Errorf("MoveFile calls = %d, want %d", got, tt.wantMoves)
			}
			if got := len(w.remote.downloadedFiles); got != tt.wantDown {
				t.Errorf("DownloadFile calls = %d, want %d", got, tt.wantDown)
			}
			conf := w.rec.byOp(OutConflict)
			if tt.wantWinner == "" {
				if len(conf) != 0 || len(w.rec.byOp(OutPush)) != 1 {
					t.Errorf("want one plain push outcome, got conflicts=%d pushes=%d",
						len(conf), len(w.rec.byOp(OutPush)))
				}
				return
			}
			assertPushConflict(t, w, tt.wantWinner)
		})
	}
}

// assertPushConflict checks that both versions survive, the conflict was
// reported (outcome, audit, MQTT) and the journal holds the winner.
func assertPushConflict(t *testing.T, w *checkWorld, winner string) {
	t.Helper()
	oldPath := checkName + ".old.1"
	if len(w.rec.byOp(OutConflict)) != 1 || len(w.rec.byOp(OutPush)) != 0 {
		t.Errorf("want exactly one conflict outcome and no push outcome")
	}
	var detected, resolved int
	for _, m := range w.pub.getMessages() {
		switch {
		case strings.HasSuffix(m.Topic, "conflict.detected"):
			detected++
		case strings.HasSuffix(m.Topic, "conflict.resolved"):
			resolved++
		}
	}
	if detected != 1 || resolved != 1 {
		t.Errorf("conflict events detected=%d resolved=%d, want 1/1", detected, resolved)
	}
	var audited bool
	for _, e := range w.audit.getEntries() {
		if e.Op == "conflict" && e.OldPath == oldPath && e.Resolution == "newer_wins:"+winner {
			audited = true
		}
	}
	if !audited {
		t.Errorf("no conflict audit entry for %s: %+v", oldPath, w.audit.getEntries())
	}
	if _, ok := w.store.entries[oldPath]; !ok {
		t.Errorf("journal lacks the loser entry %s", oldPath)
	}
	got, ok := w.store.entries[checkName]
	if !ok || got.LastOrigin != winner {
		t.Errorf("journal entry for %s = %+v ok=%v, want origin %s", checkName, got, ok, winner)
	}
	switch winner {
	case "local":
		if !w.remote.HasFile(oldPath) || !w.remote.HasFile(checkName) {
			t.Errorf("remote must hold both the loser %s and the upload", oldPath)
		}
		if got.RemoteMD5 != hexMD5("local-edit") {
			t.Errorf("journaled RemoteMD5 = %q, want the uploaded content's", got.RemoteMD5)
		}
	case "remote":
		old, err := os.ReadFile(filepath.Join(w.root, oldPath))
		if err != nil || string(old) != "local-edit" {
			t.Errorf("local loser not preserved at %s: %q %v", oldPath, old, err)
		}
		if _, err := os.Stat(filepath.Join(w.root, checkName)); err != nil {
			t.Errorf("remote winner not downloaded: %v", err)
		}
	}
}

func TestSyncerPushRemoteCheck_StatFails(t *testing.T) {
	statErr := errors.New("network down")
	tests := []struct {
		name     string
		heal     bool // Stat recovers after the first backoff
		wantCopy int
	}{
		{"persistent failure never uploads", false, 0},
		{"transient failure is retried then uploads", true, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var w *checkWorld
			sleeps := 0
			w = newCheckWorld(t, 3, func(context.Context, time.Duration) {
				sleeps++
				if tt.heal {
					w.remote.mu.Lock()
					w.remote.statErr = nil
					w.remote.mu.Unlock()
				}
			})
			w.writeLocal(t, checkName, "local-edit", checkLocal)
			w.remote.Seed(checkName, checkRemote, hexMD5("v2"))
			w.remote.statErr = statErr
			// Remote content equals local, so a healed Stat uploads as before.
			w.remote.Seed(checkName, checkRemote, hexMD5("local-edit"))
			w.push(t)

			if got := len(w.remote.getCopyCalls()); got != tt.wantCopy {
				t.Errorf("CopyFile calls = %d, want %d", got, tt.wantCopy)
			}
			if got := len(w.remote.getMoveCalls()); got != 0 {
				t.Errorf("MoveFile calls = %d, want 0", got)
			}
			if tt.heal {
				if sleeps != 1 || len(w.rec.byOp(OutPush)) != 1 {
					t.Errorf("sleeps=%d pushes=%d, want 1 retry then one push", sleeps, len(w.rec.byOp(OutPush)))
				}
				return
			}
			if sleeps != 2 {
				t.Errorf("backoffs = %d, want 2 (3 attempts)", sleeps)
			}
			pushes := w.rec.byOp(OutPush)
			if len(pushes) != 1 || pushes[0].Err == nil || !errors.Is(pushes[0].Err, statErr) {
				t.Errorf("want one failed push outcome wrapping the Stat error, got %+v", pushes)
			}
		})
	}
}
