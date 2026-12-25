package syncer

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func newQuotaSyncer(t *testing.T, gate *QuotaGate) (*Syncer, *mockRemoteFS, string) {
	t.Helper()
	root := t.TempDir()
	createLocalFile(t, root, "b.txt", subtreeT0)
	remote := newMockRemoteFS()
	cfg := DefaultConfig()
	cfg.LocalRoot = root
	s := New(cfg, remote, newMockStore(), newMockAuditLogger(),
		newMockPublisher(), newDiscardLogger(), WithSleepFunc(noSleep), WithQuotaGate(gate))
	return s, remote, root
}

func pushOne(t *testing.T, s *Syncer, path string) {
	t.Helper()
	events := make(chan Event, 1)
	events <- Event{Path: path, Op: OpWrite, At: time.Now()}
	runSyncer(t, s, events, make(chan DirRename), func() {})
}

func TestQuotaGate_PausedPushSkippedThenResumed(t *testing.T) {
	gate := &QuotaGate{}
	s, remote, _ := newQuotaSyncer(t, gate)

	gate.PausePush()
	pushOne(t, s, "b.txt")
	if n := len(remote.getCopyCalls()); n != 0 {
		t.Fatalf("uploads while paused: %d", n)
	}

	gate.ResumePush()
	pushOne(t, s, "b.txt")
	if n := len(remote.getCopyCalls()); n != 1 {
		t.Fatalf("want 1 upload after resume, got %d", n)
	}
}

func TestQuotaGate_ExhaustedUploadPausesOnceWithoutRetry(t *testing.T) {
	gate := &QuotaGate{}
	var hook atomic.Int32
	gate.OnExhausted(func() { hook.Add(1) })
	s, remote, _ := newQuotaSyncer(t, gate)
	remote.copyErr = func(string) error {
		return fmt.Errorf("copy: %w", ErrQuotaExhausted)
	}

	pushOne(t, s, "b.txt")
	if n := len(remote.getCopyCalls()); n != 1 {
		t.Errorf("quota error must not be retried: %d attempts", n)
	}
	if !gate.PushPaused() {
		t.Error("gate not paused after quota refusal")
	}
	if hook.Load() != 1 {
		t.Errorf("hook calls = %d, want 1", hook.Load())
	}

	// A second refusal while already paused does not call the hook again.
	gate.ReportExhausted()
	if hook.Load() != 1 {
		t.Errorf("hook called again while paused: %d", hook.Load())
	}
}

func TestQuotaGate_NilGateNeverPauses(t *testing.T) {
	var gate *QuotaGate
	if gate.PushPaused() {
		t.Error("nil gate paused")
	}
	gate.ReportExhausted() // must not panic
}

func TestQuotaGate_ReportExhaustedConcurrentCallsHookOnce(t *testing.T) {
	gate := &QuotaGate{}
	var hook atomic.Int32
	gate.OnExhausted(func() { hook.Add(1) })
	var wg sync.WaitGroup
	for range 16 {
		wg.Add(1)
		go func() { defer wg.Done(); gate.ReportExhausted() }()
	}
	wg.Wait()
	if hook.Load() != 1 {
		t.Errorf("hook calls = %d, want 1", hook.Load())
	}
}

func TestBisync_QuotaGate_SkipsUploadsKeepsDownloads(t *testing.T) {
	tests := []struct {
		name       string
		paused     bool
		wantCopies int
		wantPulls  int
	}{
		{"paused", true, 0, 1},
		{"not_paused", false, 1, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			createLocalFile(t, root, "up.txt", subtreeT0)
			b, _, remote, _, _, _ := newTestBisync(t, root, false)
			remote.Seed("down.txt", subtreeT0, "m")
			gate := &QuotaGate{}
			if tt.paused {
				gate.PausePush()
			}
			b.SetQuotaGate(gate)

			b.execute(context.Background())

			if n := len(remote.getCopyCalls()); n != tt.wantCopies {
				t.Errorf("uploads = %d, want %d", n, tt.wantCopies)
			}
			if n := len(remote.downloadedFiles); n != tt.wantPulls {
				t.Errorf("downloads = %d, want %d", n, tt.wantPulls)
			}
		})
	}
}

func TestBisync_QuotaGate_RefusedUploadPausesGate(t *testing.T) {
	root := t.TempDir()
	createLocalFile(t, root, "up.txt", subtreeT0)
	b, _, remote, _, _, _ := newTestBisync(t, root, false)
	remote.copyErr = func(string) error { return errors.Join(errors.New("403"), ErrQuotaExhausted) }
	gate := &QuotaGate{}
	b.SetQuotaGate(gate)

	b.execute(context.Background())

	if !gate.PushPaused() {
		t.Error("gate not paused after bisync upload refused for quota")
	}
}
