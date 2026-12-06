package desktop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
	"github.com/rclone/rclone/cmd/mountlib"
	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs"
)

// TestRcloneMount_QueueInProcess drives the real vfs/queue rc call against a
// real VFS (local backend, cache mode full, write-back delay of an hour so a
// closed file stays queued). It pins the shape of rclone's queue entries to
// the version in go.mod and proves the call is reachable in process.
func TestRcloneMount_QueueInProcess(t *testing.T) {
	dir := t.TempDir()
	spec := Spec{
		Remote: "local", TokenFile: filepath.Join(dir, "rclone.conf"), CacheDir: filepath.Join(dir, "cache"),
		CacheMaxSize: 1 << 30, CacheMaxAge: noAgeLimit, CachePoll: time.Minute, PollInterval: time.Minute,
	}
	if err := prepareRclone(spec); err != nil {
		t.Fatal(err)
	}
	remote := filepath.Join(dir, "remote")
	if err := os.Mkdir(remote, 0o700); err != nil {
		t.Fatal(err)
	}
	f, err := rclonefs.NewFs(context.Background(), remote)
	if err != nil {
		t.Fatal(err)
	}
	opt := vfsOptions(spec)
	opt.WriteBack = rclonefs.Duration(time.Hour)
	v := vfs.New(context.Background(), f, opt)
	t.Cleanup(v.Shutdown)
	m := &rcloneMount{mp: &mountlib.MountPoint{VFS: v}}

	entries, total, err := m.Queue(context.Background(), 10)
	if err != nil || len(entries) != 0 || total != 0 {
		t.Fatalf("empty queue: %v %d %v", entries, total, err)
	}

	for _, name := range []string{"one.txt", "two.txt"} {
		h, err := v.OpenFile(name, os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Write([]byte("hello")); err != nil {
			t.Fatal(err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
	}
	entries, total, err = m.Queue(context.Background(), 10)
	if err != nil || total != 2 || len(entries) != 2 {
		t.Fatalf("two queued files: %v %d %v", entries, total, err)
	}
	for _, e := range entries {
		if (e.Name != "one.txt" && e.Name != "two.txt") || e.Size != 5 || e.Uploading || e.Tries != 0 {
			t.Errorf("entry = %+v", e)
		}
	}
	// The limit cuts the list but not the total.
	entries, total, err = m.Queue(context.Background(), 1)
	if err != nil || total != 2 || len(entries) != 1 {
		t.Errorf("limit 1: %v %d %v", entries, total, err)
	}
}

// inner has the Name field promoted through a nil pointer in the case above.
type inner struct{ Name string }

func TestQueueEntries_Shapes(t *testing.T) {
	type good struct {
		Name      string
		Size      int64
		Tries     int
		Uploading bool
	}
	tests := []struct {
		name      string
		in        any
		limit     int
		wantN     int
		wantTotal int
		wantErr   bool
	}{
		{"Nil", nil, 5, 0, 0, false},
		{"Good", []good{{"a", 1, 2, true}, {"b", 1, 0, false}}, 5, 2, 2, false},
		{"Limited", []good{{}, {}, {}}, 2, 2, 3, false},
		{"NotASlice", "x", 5, 0, 0, true},
		{"NotStructs", []int{1}, 5, 0, 0, true},
		{"MissingField", []struct{ Name string }{{"a"}}, 5, 0, 0, true},
		{"NilEmbeddedPointer", []struct {
			*inner
			Tries     int
			Uploading bool
			Size      int64
		}{{}}, 5, 0, 0, true},
		{"WrongType", []struct {
			Name      string
			Size      string
			Tries     int
			Uploading bool
		}{{}}, 5, 0, 0, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, total, err := queueEntries(tc.in, tc.limit)
			if tc.wantErr && !errors.Is(err, feed.ErrQueueShape) {
				t.Errorf("err = %v, want feed.ErrQueueShape", err)
			}
			if (err != nil) != tc.wantErr || len(got) != tc.wantN || total != tc.wantTotal {
				t.Errorf("got %v %d %v", got, total, err)
			}
		})
	}
}
