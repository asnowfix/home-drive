package desktop

import (
	"strings"
	"testing"
	"time"

	"github.com/rclone/rclone/vfs"
)

// The destination shortcut through a real rclone VFS (cache mode full): the
// rename is rclone's own (*File).rename, which asks the Fs for the destination
// and then moves. The remote is a local directory that logs every call.

func TestDestShortcut_RealVFSRename(t *testing.T) {
	tests := []struct {
		name  string
		opts  []guardOption
		wait  bool // wait for the VFS to start the Drive poll before renaming
		to    string
		calls string // the remote calls the rename makes, joined by "|"
	}{
		{
			name: "shortcut on, destination listed",
			opts: []guardOption{withBounds(remoteOptions{CallTimeout: time.Minute}), withDestListing(5 * time.Minute)},
			wait: true, to: "dst/new.txt",
			calls: "Move src.txt -> dst/new.txt",
		},
		{
			name: "shortcut on, name taken",
			opts: []guardOption{withBounds(remoteOptions{CallTimeout: time.Minute}), withDestListing(5 * time.Minute)},
			wait: true, to: "dst/keep.txt",
			calls: "NewObject dst/keep.txt|Move src.txt -> dst/keep.txt",
		},
		{
			name:  "shortcut off",
			opts:  []guardOption{withBounds(remoteOptions{CallTimeout: time.Minute})},
			to:    "dst/new.txt",
			calls: "NewObject dst/new.txt|Move src.txt -> dst/new.txt",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newRealEnvTimed(t, map[string]string{"src.txt": "s", "dst/keep.txt": "k"}, 100*time.Millisecond, time.Second, tc.opts...)
			if tc.wait {
				waitFor(t, "the VFS to start the Drive poll", func() bool { return e.g.polling.Load() > 0 })
			}
			// The VFS lists the root and the destination, through the guard.
			node, err := e.v.Stat("dst")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := node.(*vfs.Dir).ReadDirAll(); err != nil {
				t.Fatal(err)
			}
			n := len(e.fs.callLog())
			e.rename("src.txt", tc.to)
			got := strings.Join(e.fs.callLog()[n:], "|")
			if got != tc.calls {
				t.Errorf("remote calls of the rename = %q, want %q", got, tc.calls)
			}
			if _, ok := e.remoteBody(tc.to); !ok {
				t.Errorf("%s is not on the remote after the rename", tc.to)
			}
			if _, ok := e.remoteBody("src.txt"); ok {
				t.Error("src.txt is still on the remote")
			}
		})
	}
}
