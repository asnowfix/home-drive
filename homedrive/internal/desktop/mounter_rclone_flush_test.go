package desktop

import (
	"os"
	"testing"
	"time"

	"github.com/rclone/rclone/cmd/mountlib"
	rclonefs "github.com/rclone/rclone/fs"
)

// flushMount wraps the env's VFS the way the mounter does; FlushState only
// reads mp.VFS.
func flushMount(e *realEnv) *rcloneMount {
	return &rcloneMount{mp: &mountlib.MountPoint{VFS: e.v}}
}

// TestRcloneMountFlushState_Cases runs the real rclone VFS (fake local remote)
// through the three states shutdown must tell apart (#309).
func TestRcloneMountFlushState_Cases(t *testing.T) {
	tests := []struct {
		name      string
		act       func(e *realEnv) func() // returns a cleanup run before the env goes away
		wantDirty bool
		wantBusy  bool
	}{
		{
			name:     "ReadOnlyOpenIsBusyNotDirty",
			wantBusy: true,
			act: func(e *realEnv) func() {
				h, err := e.v.OpenFile("a.txt", os.O_RDONLY, 0)
				if err != nil {
					t.Fatal(err)
				}
				// The cache item is opened by the first read, not by OpenFile.
				if _, err := h.ReadAt(make([]byte, 4), 0); err != nil {
					t.Fatal(err)
				}
				return func() { _ = h.Close() }
			},
		},
		{
			// Closed inside the write-back delay: not uploading yet, but it
			// must already count as dirty, or shutdown would skip it.
			name:      "ClosedWithinWriteBackDelayIsDirty",
			wantDirty: true,
			wantBusy:  true,
			act: func(e *realEnv) func() {
				e.write("a.txt", localEdit)
				return func() {}
			},
		},
		{
			name: "IdleIsNeither",
			act:  func(e *realEnv) func() { return func() {} },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newRealEnv(t, map[string]string{"a.txt": baseContent})
			e.opt.WriteBack = rclonefs.Duration(time.Hour) // never uploads during the test
			e.restart(true)
			cleanup := tc.act(e)
			defer cleanup()
			st := flushMount(e).FlushState()
			if got := st.Dirty() > 0; got != tc.wantDirty {
				t.Errorf("Dirty() = %d, want dirty=%v", st.Dirty(), tc.wantDirty)
			}
			if st.Busy != tc.wantBusy {
				t.Errorf("Busy = %v, want %v", st.Busy, tc.wantBusy)
			}
		})
	}
}
