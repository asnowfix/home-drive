package desktop

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"reflect"
	"syscall"
	"testing"
	"time"
)

var quietLog = slog.New(slog.NewJSONHandler(io.Discard, nil))

func TestShutdown_Sequencing(t *testing.T) {
	errBusy := errors.New("fusermount3: failed to unmount /x: Device or resource busy (code exit status 1)")
	tests := []struct {
		name      string
		setup     func(f *fakeMount)
		wantCalls []string
		wantRes   ShutdownResult
		wantErr   bool
	}{
		{
			name:      "FlushThenUnmount",
			setup:     func(f *fakeMount) { f.states = []FlushState{{UploadsQueued: 1, Busy: true}, {}} },
			wantCalls: []string{"flush", "unmount", "close"},
		},
		{
			name: "FlushTimeoutLeavesDirtyInCache",
			setup: func(f *fakeMount) {
				f.states = []FlushState{{UploadsQueued: 1, UploadsInProgress: 1, Busy: true}}
			},
			wantCalls: []string{"flush", "unmount", "close"},
			wantRes:   ShutdownResult{FlushTimedOut: true},
		},
		{
			name: "EBUSYFallsBackToLazy",
			setup: func(f *fakeMount) {
				f.unmountErrs = []error{errBusy}
			},
			wantCalls: []string{"flush", "unmount", "lazy", "close"},
			wantRes:   ShutdownResult{Lazy: true},
		},
		{
			name: "TypedEBUSYFallsBackToLazy",
			setup: func(f *fakeMount) {
				f.unmountErrs = []error{syscall.EBUSY}
			},
			wantCalls: []string{"flush", "unmount", "lazy", "close"},
			wantRes:   ShutdownResult{Lazy: true},
		},
		{
			name: "OtherUnmountErrorIsFatal",
			setup: func(f *fakeMount) {
				f.unmountErrs = []error{errors.New("permission denied")}
			},
			wantCalls: []string{"flush", "unmount", "close"},
			wantErr:   true,
		},
		{
			name: "LazyFailureIsFatal",
			setup: func(f *fakeMount) {
				f.unmountErrs = []error{errBusy}
				f.lazyErr = errors.New("no fusermount3")
			},
			wantCalls: []string{"flush", "unmount", "lazy", "close"},
			wantRes:   ShutdownResult{Lazy: true},
			wantErr:   true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeMount()
			tc.setup(f)
			n := &fakeNotifier{}
			res, err := Shutdown(f, n, 50*time.Millisecond, quietLog)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if res != tc.wantRes {
				t.Errorf("result = %+v, want %+v", res, tc.wantRes)
			}
			if got := f.Calls(); !reflect.DeepEqual(got, tc.wantCalls) {
				t.Errorf("calls = %v, want %v", got, tc.wantCalls)
			}
			if got := n.Events(); !reflect.DeepEqual(got, []string{"stopping"}) {
				t.Errorf("notify events = %v, want [stopping]", got)
			}
		})
	}
}

func TestIsBusy_Cases(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{syscall.EBUSY, true},
		{errors.New("Device or resource busy"), true},
		{errors.New("permission denied"), false},
	}
	for _, tc := range tests {
		if got := isBusy(tc.err); got != tc.want {
			t.Errorf("isBusy(%v) = %v", tc.err, got)
		}
	}
}

func TestFlushUploads_Cases(t *testing.T) {
	const timeout = 100 * time.Millisecond
	const msgHeld = "files held open, nothing to upload; not waiting"
	const msgPending = "uploads still pending at flush timeout; dirty items stay in the cache and re-upload at next start"
	dirty := FlushState{UploadsQueued: 2, UploadsInProgress: 1, Busy: true}
	tests := []struct {
		name        string
		states      []FlushState
		wantDone    bool
		wantMinWait time.Duration // the wait must last at least this long
		wantMaxWait time.Duration // and at most this long (0: no bound)
		wantMsg     string        // "" means nothing is logged
		wantAttrs   map[string]any
	}{
		{
			name:        "EmptyProceedsAtOnce",
			states:      []FlushState{{}},
			wantDone:    true,
			wantMaxWait: timeout / 2,
		},
		{
			name:        "ReadOnlyOpenDoesNotWait",
			states:      []FlushState{{Busy: true}},
			wantDone:    true,
			wantMaxWait: timeout / 2,
			wantMsg:     msgHeld,
			wantAttrs:   map[string]any{"held_open": true, "dirty_metadata": float64(0), "dirty_queued": float64(0)},
		},
		{
			name:        "DirtyTimesOutWithCounts",
			states:      []FlushState{dirty},
			wantMinWait: timeout,
			wantMsg:     msgPending,
			wantAttrs:   map[string]any{"dirty_queued": float64(2), "dirty_in_progress": float64(1)},
		},
		{
			name:        "DirtyDrainsEarly",
			states:      []FlushState{dirty, dirty, {Busy: true}},
			wantDone:    true,
			wantMaxWait: timeout,
			wantMsg:     msgHeld,
		},
		{
			name:        "DirtyAndOpenTimesOut",
			states:      []FlushState{{UploadsQueued: 1, Busy: true}},
			wantMinWait: timeout,
			wantMsg:     msgPending,
			wantAttrs:   map[string]any{"dirty_queued": float64(1), "dirty_in_progress": float64(0)},
		},
		{
			// A file open for write: dirty in the metadata, not queued.
			name:        "OpenForWriteWaitsAndLogsMetadataCount",
			states:      []FlushState{{DirtyMetadata: 1, Busy: true}},
			wantMinWait: timeout,
			wantMsg:     msgPending,
			wantAttrs: map[string]any{
				"dirty_metadata": float64(1), "dirty_queued": float64(0),
				"dirty_in_progress": float64(0), "held_open": true,
			},
		},
		{
			name:        "MetadataDrainsEarly",
			states:      []FlushState{{DirtyMetadata: 2, Busy: true}, {DirtyMetadata: 1, Busy: true}, {Busy: true}},
			wantDone:    true,
			wantMaxWait: timeout,
			wantMsg:     msgHeld,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeMount()
			f.states = tc.states
			var buf bytes.Buffer
			log := slog.New(slog.NewJSONHandler(&buf, nil))
			start := time.Now()
			done := flushUploads(f, timeout, 5*time.Millisecond, log)
			waited := time.Since(start)
			if done != tc.wantDone {
				t.Errorf("done = %v, want %v", done, tc.wantDone)
			}
			if waited < tc.wantMinWait {
				t.Errorf("waited %v, want at least %v", waited, tc.wantMinWait)
			}
			if tc.wantMaxWait > 0 && waited > tc.wantMaxWait {
				t.Errorf("waited %v, want at most %v", waited, tc.wantMaxWait)
			}
			if tc.wantMsg == "" {
				if buf.Len() != 0 {
					t.Errorf("unexpected log: %s", buf.String())
				}
				return
			}
			var rec map[string]any
			if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
				t.Fatalf("log is not one JSON record: %v: %q", err, buf.String())
			}
			if rec["msg"] != tc.wantMsg {
				t.Errorf("msg = %v, want %q", rec["msg"], tc.wantMsg)
			}
			for k, v := range tc.wantAttrs {
				if rec[k] != v {
					t.Errorf("attr %s = %v, want %v", k, rec[k], v)
				}
			}
		})
	}
}
