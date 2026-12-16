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
// through the states shutdown must tell apart (#309). The write-back delay is
// an hour, so nothing uploads during a case.
func TestRcloneMountFlushState_Cases(t *testing.T) {
	tests := []struct {
		name       string
		act        func(t *testing.T, e *realEnv) func() // returns a cleanup run before the env goes away
		wantQueued bool                                  // the item is in the upload queue
		wantMeta   bool                                  // the metadata says Dirty
		wantBusy   bool
	}{
		{
			name:     "ReadOnlyOpenIsBusyNotDirty",
			wantBusy: true,
			act: func(t *testing.T, e *realEnv) func() {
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
			name:       "ClosedWithinWriteBackDelayIsDirty",
			wantQueued: true,
			wantMeta:   true,
			wantBusy:   true,
			act: func(t *testing.T, e *realEnv) func() {
				e.write("a.txt", localEdit)
				return func() {}
			},
		},
		{
			// Open for write after the first write: not queued (that happens
			// at close), but rclone has saved Dirty in the metadata, which is
			// what makes the stop wait for it.
			name:     "OpenForWriteIsDirtyInMetadataNotQueued",
			wantMeta: true,
			wantBusy: true,
			act: func(t *testing.T, e *realEnv) func() {
				h, err := e.v.OpenFile("a.txt", os.O_WRONLY|os.O_TRUNC, 0o644)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := h.WriteString(localEdit); err != nil {
					t.Fatal(err)
				}
				return func() { _ = h.Close() }
			},
		},
		{
			name: "IdleIsNeither",
			act:  func(t *testing.T, e *realEnv) func() { return func() {} },
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newRealEnv(t, map[string]string{"a.txt": baseContent})
			e.opt.WriteBack = rclonefs.Duration(time.Hour)
			e.restart(true)
			defer tc.act(t, e)()
			st := flushMount(e).FlushState()
			if got := st.UploadsQueued > 0; got != tc.wantQueued {
				t.Errorf("UploadsQueued = %d, want queued=%v", st.UploadsQueued, tc.wantQueued)
			}
			if got := st.DirtyMetadata > 0; got != tc.wantMeta {
				t.Errorf("DirtyMetadata = %d, want dirty=%v", st.DirtyMetadata, tc.wantMeta)
			}
			if got := st.Dirty() > 0; got != (tc.wantQueued || tc.wantMeta) {
				t.Errorf("Dirty() = %d disagrees with its parts", st.Dirty())
			}
			if st.Busy != tc.wantBusy {
				t.Errorf("Busy = %v, want %v", st.Busy, tc.wantBusy)
			}
		})
	}
}

// TestRcloneMountFlushState_DrainsAfterUpload: with a short write-back delay
// the state goes from dirty to zero once the upload is done, which is the
// early exit of the flush wait.
func TestRcloneMountFlushState_DrainsAfterUpload(t *testing.T) {
	e := newRealEnv(t, map[string]string{"a.txt": baseContent}) // 1 s write-back delay
	m := flushMount(e)
	e.write("a.txt", localEdit)
	if m.FlushState().Dirty() == 0 {
		t.Fatal("a just-saved file does not count as dirty")
	}
	waitFor(t, "the flush state to drain", func() bool { return m.FlushState().Dirty() == 0 })
	if got, _ := e.remoteBody("a.txt"); got != localEdit {
		t.Errorf("a.txt on Drive = %q, want %q", got, localEdit)
	}
}
