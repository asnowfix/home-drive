package syncer

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const (
	gdocPushWarn = "push skipped: Drive object is a native Google document"
	gdocName     = "To-do list.xlsx"
)

// gdocPushWorld is a one-worker Syncer wired to capture logs, outcomes,
// audit entries and MQTT events.
type gdocPushWorld struct {
	s      *Syncer
	remote *mockRemoteFS
	store  *mockStore
	audit  *mockAuditLogger
	pub    *mockPublisher
	rec    *fakeRecorder
	logs   *bytes.Buffer
	root   string
}

func newGdocPushWorld(t *testing.T, maxAttempts int, copyErr error) *gdocPushWorld {
	t.Helper()
	w := &gdocPushWorld{
		remote: newMockRemoteFS(), store: newMockStore(),
		audit: newMockAuditLogger(), pub: newMockPublisher(),
		rec: &fakeRecorder{}, logs: &bytes.Buffer{}, root: t.TempDir(),
	}
	w.remote.Seed(gdocName, skipT0, "")
	// RemoteFS.Stat never returns a Google-native document (#331): the
	// pre-upload check sees no remote file and the upload's own
	// ErrGoogleDocument (mocked below) drives the skip.
	w.remote.statErr = ErrRemoteNotFound
	w.remote.copyErr = func(string) error { return copyErr }
	cfg := DefaultConfig()
	cfg.Workers = 1
	cfg.LocalRoot = w.root
	cfg.Retry.MaxAttempts = maxAttempts
	w.s = New(cfg, w.remote, w.store, w.audit, w.pub,
		slog.New(slog.NewJSONHandler(w.logs, nil)),
		WithSleepFunc(noSleep), WithRecorder(w.rec))
	return w
}

// push writes the local file with the given content and mtime, then pushes
// one event for it through the worker.
func (w *gdocPushWorld) push(t *testing.T, op Op, content string, mtime time.Time) {
	t.Helper()
	p := filepath.Join(w.root, gdocName)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	events := make(chan Event, 1)
	events <- Event{Path: gdocName, Op: op, At: time.Now()}
	runSyncer(t, w.s, events, make(chan DirRename), func() {})
	// runSyncer closes its channels; the Syncer itself stays reusable.
}

func TestSyncerGoogleDocPush_Skipped(t *testing.T) {
	t1 := skipT0.Add(time.Hour)
	type step struct {
		content string
		mtime   time.Time
		warns   int // cumulative WARN count after this push
	}
	tests := []struct {
		name  string
		op    Op
		steps []step
	}{
		{"create reports once", OpCreate, []step{{"abc", skipT0, 1}}},
		{"write reports once", OpWrite, []step{{"abc", skipT0, 1}}},
		{"same mtime and size is silent", OpWrite, []step{
			{"abc", skipT0, 1}, {"abc", skipT0, 1}, {"abc", skipT0, 1}}},
		{"changed mtime reports again", OpWrite, []step{
			{"abc", skipT0, 1}, {"abc", t1, 2}}},
		{"changed size reports again", OpWrite, []step{
			{"abc", skipT0, 1}, {"abcd", skipT0, 2}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newGdocPushWorld(t, 5, errGdocMock)
			for i, st := range tt.steps {
				w.push(t, tt.op, st.content, st.mtime)
				if got := logCount(t, w.logs, "WARN", gdocPushWarn); got != st.warns {
					t.Errorf("step %d: WARN count = %d, want %d", i, got, st.warns)
				}
			}
			if got := len(w.remote.getCopyCalls()); got != len(tt.steps) {
				t.Errorf("CopyFile calls = %d, want %d (no retry)", got, len(tt.steps))
			}
			if e := logCount(t, w.logs, "ERROR", "push failed"); e != 0 {
				t.Errorf("ERROR 'push failed' logged %d times, want 0", e)
			}
			if n := logCount(t, w.logs, "WARN", "attempt failed"); n != 0 {
				t.Errorf("'attempt failed' logged %d times, want 0", n)
			}
			wantReports := tt.steps[len(tt.steps)-1].warns
			conf := w.rec.byOp(OutConflict)
			if len(conf) != wantReports {
				t.Fatalf("conflict outcomes = %d, want %d", len(conf), wantReports)
			}
			for _, o := range conf {
				if o.Err != nil {
					t.Errorf("conflict outcome carries an error: %v", o.Err)
				}
			}
			if got := w.rec.byOp(OutPush); len(got) != 0 {
				t.Errorf("skip recorded as push outcome: %+v", got)
			}
			if len(w.store.getPuts()) != 0 {
				t.Error("skipped push must not be journaled")
			}
			if ev := w.pub.getEvents(); len(ev) != 0 {
				t.Errorf("published %d events, want none (no push.failure)", len(ev))
			}
			entries := w.audit.getEntries()
			if len(entries) != wantReports {
				t.Fatalf("audit entries = %d, want %d", len(entries), wantReports)
			}
			for _, e := range entries {
				if e.Op != "conflict" || e.Resolution != "skipped:google_document" || e.Error != "" {
					t.Errorf("audit entry = %+v", e)
				}
			}
			if !w.remote.HasFile(gdocName) ||
				len(w.remote.getDeleteCalls()) != 0 || len(w.remote.getMoveCalls()) != 0 {
				t.Error("Drive object must be left untouched (no delete, no move)")
			}
		})
	}
}

func TestSyncerGoogleDocPush_GenericErrorStillRetries(t *testing.T) {
	w := newGdocPushWorld(t, 3, errors.New("boom"))
	w.push(t, OpWrite, "abc", skipT0)
	if got := len(w.remote.getCopyCalls()); got != 3 {
		t.Errorf("CopyFile calls = %d, want 3 (MaxAttempts)", got)
	}
	if e := logCount(t, w.logs, "ERROR", "push failed"); e != 1 {
		t.Errorf("ERROR 'push failed' logged %d times, want 1", e)
	}
	if got := logCount(t, w.logs, "WARN", gdocPushWarn); got != 0 {
		t.Errorf("Google-document WARN logged %d times for a generic error", got)
	}
	if got := w.rec.byOp(OutPush); len(got) != 1 || got[0].Err == nil {
		t.Errorf("push outcomes = %+v, want one failure", got)
	}
}

func TestSyncerGoogleDocPush_ReReportedAfterSuccess(t *testing.T) {
	w := newGdocPushWorld(t, 5, errGdocMock)
	w.push(t, OpWrite, "abc", skipT0)
	w.remote.copyErr = func(string) error { return nil } // document removed on Drive
	w.push(t, OpWrite, "abc", skipT0)
	w.remote.copyErr = func(string) error { return errGdocMock }
	w.push(t, OpWrite, "abc", skipT0)
	if got := logCount(t, w.logs, "WARN", gdocPushWarn); got != 2 {
		t.Errorf("WARN count = %d, want 2 (memory dropped after a normal push)", got)
	}
}

func TestSyncerGoogleDocPush_MemoryBounded(t *testing.T) {
	s := New(DefaultConfig(), newMockRemoteFS(), newMockStore(), nil, nil, newDiscardLogger())
	for i := 0; i < 3*maxGdocSkips; i++ {
		s.firstGdocSighting(filepath.Join("d", string(rune('a'+i%26)), time.Duration(i).String()), gdocPushState{})
	}
	if n := len(s.gdocSkips); n > maxGdocSkips {
		t.Errorf("skip memory = %d entries, want <= %d", n, maxGdocSkips)
	}
}

func TestRetryFunc_GoogleDocumentNotRetried(t *testing.T) {
	calls := 0
	err := retryFunc(context.Background(), DefaultRetryConfig(), newDiscardLogger(), "write", noSleep,
		func(context.Context) error { calls++; return errGdocMock })
	if calls != 1 {
		t.Errorf("calls = %d, want 1", calls)
	}
	if !errors.Is(err, ErrGoogleDocument) || errors.Is(err, ErrRetriesExhausted) {
		t.Errorf("err = %v, want ErrGoogleDocument and not ErrRetriesExhausted", err)
	}
}
