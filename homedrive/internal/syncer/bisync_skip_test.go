package syncer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"testing"
	"time"
)

var skipT0 = time.Date(2026, 12, 1, 22, 0, 0, 0, time.UTC)

// logCount counts the JSON log lines with the given level and message.
func logCount(t *testing.T, buf *bytes.Buffer, level, msg string) int {
	t.Helper()
	n := 0
	dec := json.NewDecoder(bytes.NewReader(buf.Bytes()))
	for dec.More() {
		var rec map[string]any
		if err := dec.Decode(&rec); err != nil {
			t.Fatalf("decode log: %v", err)
		}
		if rec["level"] == level && rec["msg"] == msg {
			n++
		}
	}
	return n
}

// skipWorld is a Bisync wired to capture its log and outcomes.
type skipWorld struct {
	b       *Bisync
	remote  *mockRemoteFS
	journal *mockJournal
	rec     *fakeRecorder
	logs    *bytes.Buffer
}

func newSkipWorld(t *testing.T) *skipWorld {
	t.Helper()
	b, _, remote, journal, _, _ := newTestBisync(t, t.TempDir(), false)
	w := &skipWorld{b: b, remote: remote, journal: journal,
		rec: &fakeRecorder{}, logs: &bytes.Buffer{}}
	b.rec = w.rec
	b.log = slog.New(slog.NewJSONHandler(w.logs, nil))
	return w
}

func (w *skipWorld) pass(diffs []FileDiff) (pushed, pulled, conflicts int) {
	return w.b.syncDiffs(context.Background(), diffs)
}

func gdocDiff(path, id string, mtime time.Time, size int64) FileDiff {
	return FileDiff{
		Path:       path,
		Kind:       DiffLocalChanged,
		LocalInfo:  &LocalFileInfo{Path: path, Size: size, ModTime: mtime},
		RemoteInfo: &RemoteObject{Path: path, RemoteID: id, ModTime: skipT0},
	}
}

var errGdocMock = fmt.Errorf("rcloneclient: copy: %w: %w", ErrGoogleDocument,
	errors.New("can't update google document type without --drive-import-formats"))

func TestBisyncGoogleDoc_SkippedOnceAcrossPasses(t *testing.T) {
	w := newSkipWorld(t)
	w.remote.Seed("To-do list.xlsx", skipT0, "")
	w.remote.copyErr = func(string) error { return errGdocMock }
	d := gdocDiff("To-do list.xlsx", "id-1", skipT0, 10)

	tests := []struct {
		name          string
		wantConflicts int
		wantWarn      int // cumulative
	}{
		{"first pass reports", 1, 1},
		{"second pass is silent", 0, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pushed, _, conflicts := w.pass([]FileDiff{d})
			if pushed != 0 || conflicts != tt.wantConflicts {
				t.Errorf("pushed=%d conflicts=%d, want 0 and %d", pushed, conflicts, tt.wantConflicts)
			}
			warn := logCount(t, w.logs, "WARN",
				"bisync push skipped: Drive object is a native Google document")
			if warn != tt.wantWarn {
				t.Errorf("WARN count = %d, want %d", warn, tt.wantWarn)
			}
			if e := logCount(t, w.logs, "ERROR", "bisync push failed"); e != 0 {
				t.Errorf("ERROR 'bisync push failed' logged %d times, want 0", e)
			}
		})
	}
	if w.journal.Exists("To-do list.xlsx") {
		t.Error("skipped push must not be journaled")
	}
	if got := w.rec.byOp(OutBisyncPush); len(got) != 0 {
		t.Errorf("skip recorded as a push outcome: %+v", got)
	}
	if got := w.rec.byOp(OutConflict); len(got) != 1 || got[0].Err != nil {
		t.Errorf("conflict outcomes = %+v, want exactly one without error", got)
	}
	if !w.remote.HasFile("To-do list.xlsx") ||
		len(w.remote.getDeleteCalls()) != 0 || len(w.remote.getMoveCalls()) != 0 {
		t.Error("Drive object must be left untouched (no delete, no move)")
	}
}

func TestBisyncGoogleDoc_ReReportedWhenSituationChanges(t *testing.T) {
	base := gdocDiff("To-do list.xlsx", "id-1", skipT0, 10)
	tests := []struct {
		name   string
		second FileDiff
	}{
		{"local mtime changed", gdocDiff("To-do list.xlsx", "id-1", skipT0.Add(time.Hour), 10)},
		{"local size changed", gdocDiff("To-do list.xlsx", "id-1", skipT0, 11)},
		{"remote id changed", gdocDiff("To-do list.xlsx", "id-2", skipT0, 10)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newSkipWorld(t)
			w.remote.copyErr = func(string) error { return errGdocMock }
			w.pass([]FileDiff{base})
			_, _, conflicts := w.pass([]FileDiff{tt.second})
			if conflicts != 1 {
				t.Errorf("conflicts = %d, want 1 (re-reported)", conflicts)
			}
			if warn := logCount(t, w.logs, "WARN",
				"bisync push skipped: Drive object is a native Google document"); warn != 2 {
				t.Errorf("WARN count = %d, want 2", warn)
			}
		})
	}
}

func TestBisyncGoogleDoc_ResolvedThenReturnsIsReReported(t *testing.T) {
	w := newSkipWorld(t)
	w.remote.copyErr = func(string) error { return errGdocMock }
	d := gdocDiff("a.xlsx", "id-1", skipT0, 10)
	w.pass([]FileDiff{d})
	w.pass(nil) // the item went away (renamed): memory is dropped
	if _, _, c := w.pass([]FileDiff{d}); c != 1 {
		t.Errorf("conflicts = %d, want 1 after the skip had been absent", c)
	}
}

func TestBisyncGoogleDoc_OrdinaryPushFailureStillErrors(t *testing.T) {
	w := newSkipWorld(t)
	w.remote.copyErr = func(string) error { return errors.New("network down") }
	d := gdocDiff("a.txt", "id-1", skipT0, 10)

	for i := 0; i < 2; i++ {
		if _, _, c := w.pass([]FileDiff{d}); c != 0 {
			t.Errorf("pass %d: conflicts = %d, want 0", i, c)
		}
	}
	if e := logCount(t, w.logs, "ERROR", "bisync push failed"); e != 2 {
		t.Errorf("ERROR count = %d, want 2 (every pass)", e)
	}
	got := w.rec.byOp(OutBisyncPush)
	if len(got) != 2 || got[0].Err == nil {
		t.Errorf("push outcomes = %+v, want 2 failures", got)
	}
	if len(w.rec.byOp(OutConflict)) != 0 {
		t.Error("ordinary failure must not be recorded as a conflict")
	}
}

func danglingDiff(path, id string, mtime time.Time) FileDiff {
	return FileDiff{
		Path: path, Kind: DiffRemoteOnly,
		RemoteInfo: &RemoteObject{Path: path, RemoteID: id, ModTime: mtime},
	}
}

func TestBisyncDangling_WarnedOncePerState(t *testing.T) {
	const msg = "bisync skipping dangling Drive shortcut"
	base := danglingDiff("Rapport", "id-1", skipT0)
	tests := []struct {
		name     string
		second   FileDiff
		wantWarn int
	}{
		{"same state", base, 1},
		{"mtime changed", danglingDiff("Rapport", "id-1", skipT0.Add(time.Hour)), 2},
		{"remote id changed", danglingDiff("Rapport", "id-2", skipT0), 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newSkipWorld(t)
			w.remote.downloadErr["Rapport"] = fmt.Errorf("mock: %w", ErrDanglingShortcut)
			w.pass([]FileDiff{base})
			w.pass([]FileDiff{tt.second})
			if n := logCount(t, w.logs, "WARN", msg); n != tt.wantWarn {
				t.Errorf("WARN count = %d, want %d", n, tt.wantWarn)
			}
			if w.journal.Exists("Rapport") {
				t.Error("journal entry written for dangling shortcut")
			}
			if got := w.rec.get(); len(got) != 0 {
				t.Errorf("dangling shortcut recorded outcomes: %+v", got)
			}
			if e := logCount(t, w.logs, "ERROR", "bisync pull failed"); e != 0 {
				t.Errorf("ERROR count = %d, want 0", e)
			}
		})
	}
}
