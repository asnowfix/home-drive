package desktop

import (
	"crypto/md5" //nolint:gosec // compared with the MD5 Drive reports, not a security use
	"encoding/hex"
	"os"
	"strings"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/vfs"
)

func md5hex(s string) string {
	sum := md5.Sum([]byte(s)) //nolint:gosec // see import
	return hex.EncodeToString(sum[:])
}

// dirtyWithRemoteEdit leaves a.txt with an unuploaded local edit and a newer
// version on Drive, the state every scenario below starts from.
func dirtyWithRemoteEdit(t *testing.T, remoteMtime time.Time) *realEnv {
	t.Helper()
	e := newRealEnv(t, map[string]string{"a.txt": baseContent})
	e.read("a.txt")
	e.letItemsClose()
	e.write("a.txt", localEdit)
	e.waitDirty("a.txt")
	e.putRemote("a.txt", remoteEdit, remoteMtime)
	return e
}

// TestGuardRealVFS_RenameDirty: rename of a dirty file after a remote change
// (design M2). rclone moves the remote file, which has the remote edit, and
// recomputes the item's fingerprint from what Move returns; the guard's
// snapshot keeps the base. Measured here: the metadata file on disk is not
// rewritten by the rename, and only the next save puts the new fingerprint in
// it.
func TestGuardRealVFS_RenameDirty(t *testing.T) {
	buf := captureLog(t)
	e := dirtyWithRemoteEdit(t, time.Now().Add(time.Hour))
	before := e.probe.Lookup("a.txt").Fingerprint
	e.rename("a.txt", "b.txt")
	if got := e.probe.Lookup("b.txt").Fingerprint; got != before {
		t.Errorf("on-disk fingerprint right after the rename = %q, want the unchanged %q", got, before)
	}
	readThrough(t, e.v, "b.txt", 1) // the close saves the item's in-memory metadata
	waitFor(t, "the next save to write the moved version's fingerprint", func() bool {
		return strings.Contains(e.probe.Lookup("b.txt").Fingerprint, md5hex(remoteEdit))
	})
	e.waitUploaded("b.txt")

	if got, _ := e.remoteBody("b.txt"); got != remoteEdit {
		t.Errorf("b.txt on Drive = %q, want the winner %q", got, remoteEdit)
	}
	if got, _ := e.remoteBody("b.txt.old.1"); got != localEdit {
		t.Errorf("b.txt.old.1 = %q, want %q", got, localEdit)
	}
	if _, ok := e.remoteBody("a.txt"); ok {
		t.Error("a.txt still on Drive after the rename")
	}
	if !strings.Contains(buf.String(), `"base_source":"snapshot"`) {
		t.Errorf("the base did not come from the snapshot:\n%s", buf)
	}
}

// TestGuardRealVFS_TouchDirty: a touch of a dirty file does not stamp the
// remote (design M2), and the conflict is still found.
func TestGuardRealVFS_TouchDirty(t *testing.T) {
	buf := captureLog(t)
	remoteMtime := time.Now().Add(time.Hour).Truncate(time.Second)
	e := dirtyWithRemoteEdit(t, remoteMtime)
	touch := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	n, err := e.v.Stat("a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := n.SetModTime(touch); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(e.abs("a.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().Equal(remoteMtime) {
		t.Errorf("the touch reached Drive: mtime %v, want %v", fi.ModTime(), remoteMtime)
	}
	e.waitUploaded("a.txt")

	// The touch time (2 h ahead) travels with the upload and wins newer_wins.
	if got, _ := e.remoteBody("a.txt"); got != localEdit {
		t.Errorf("a.txt = %q, want the local edit", got)
	}
	if got, _ := e.remoteBody("a.txt.old.1"); got != remoteEdit {
		t.Errorf("a.txt.old.1 = %q, want %q", got, remoteEdit)
	}
	if !strings.Contains(buf.String(), `"base_source":"item"`) {
		t.Errorf("the base did not come from the item metadata:\n%s", buf)
	}
}

// TestGuardRealVFS_AfterRelist covers the "remaining loss of the base" of
// design 6.3: the VFS re-lists after a remote change, the dirty file is
// re-opened with I/O (which makes item.o the re-listed object, _checkObject),
// and the handle then changes the file. File.SetModTime reaches
// Item.setModTime, which recomputes the fingerprint from item.o: the base is
// lost and the conflict missed (#287). A write or a truncate does not
// recompute it; they are here to keep it that way. GuardFs therefore
// snapshots the base of a dirty path when the change notification arrives.
func TestGuardRealVFS_AfterRelist(t *testing.T) {
	tests := []struct {
		name   string
		flag   int
		mutate func(t *testing.T, n vfs.Node, h vfs.Handle)
		// wantLocal is what a.txt holds on Drive afterwards when the local
		// side wins (the mutation carries the newest mtime).
		wantLocal string
		// keepsFP: rclone must not recompute the item's fingerprint on this
		// mutation. If a future rclone does, the snapshot would be hiding it.
		keepsFP bool
	}{
		{"touch", os.O_RDONLY, func(t *testing.T, n vfs.Node, _ vfs.Handle) {
			if err := n.SetModTime(time.Now().Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
		}, localEdit, false},
		{"write", os.O_RDWR, func(t *testing.T, _ vfs.Node, h vfs.Handle) {
			if _, err := h.WriteAt([]byte("Z"), 0); err != nil {
				t.Fatal(err)
			}
		}, "Zocal edit", true},
		{"truncate", os.O_RDWR, func(t *testing.T, _ vfs.Node, h vfs.Handle) {
			if err := h.Truncate(5); err != nil {
				t.Fatal(err)
			}
		}, "local", true},
		{"write then touch", os.O_RDWR, func(t *testing.T, n vfs.Node, h vfs.Handle) {
			if _, err := h.WriteAt([]byte("Z"), 0); err != nil {
				t.Fatal(err)
			}
			if err := n.SetModTime(time.Now().Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
		}, "Zocal edit", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			buf := captureLog(t)
			e := dirtyWithRemoteEdit(t, time.Now().Add(-time.Minute))
			before := e.probe.Lookup("a.txt").Fingerprint
			e.g.InjectChange("a.txt", rclonefs.EntryObject) // what a Drive poll does: the next listing is fresh
			if _, err := e.v.ReadDir(""); err != nil {
				t.Fatal(err)
			}
			n, err := e.v.Stat("a.txt")
			if err != nil {
				t.Fatal(err)
			}
			if o, ok := n.DirEntry().(rclonefs.Object); !ok || o.Size() != int64(len(remoteEdit)) {
				t.Fatalf("the re-list did not give the VFS the remote version: %v", n.DirEntry())
			}
			h, err := e.v.OpenFile("a.txt", tt.flag, 0)
			if err != nil {
				t.Fatal(err)
			}
			// The open is lazy: only I/O makes the handle open the cache
			// item and set item.o to the re-listed object.
			if _, err := h.Read(make([]byte, 1)); err != nil {
				t.Fatal(err)
			}
			tt.mutate(t, n, h)
			if tt.keepsFP {
				if got := e.probe.Lookup("a.txt").Fingerprint; got != before {
					t.Errorf("fingerprint after re-open and %s = %q, want the base %q", tt.name, got, before)
				}
			}
			_ = h.Close()
			e.waitUploaded("a.txt")
			if got, _ := e.remoteBody("a.txt.old.1"); got != remoteEdit {
				t.Errorf("a.txt.old.1 = %q, want %q: the conflict was missed", got, remoteEdit)
			}
			if got, _ := e.remoteBody("a.txt"); got != tt.wantLocal {
				t.Errorf("a.txt = %q, want %q", got, tt.wantLocal)
			}
			// The touch rewrites the item's fingerprint: the base must come
			// from the snapshot taken when the change was notified.
			if !strings.Contains(buf.String(), `"base_source":"snapshot"`) {
				t.Errorf("the base did not come from the snapshot:\n%s", buf)
			}
			if e.ev.count("conflict.detected") != 1 {
				t.Errorf("events %+v\n%s", e.ev.got, buf)
			}
		})
	}
}

// TestGuardRealVFS_RemoteNewerConverges: after a remote-newer resolution the
// VFS must serve the winner (design 6.5.2 step 4). The time from the
// conflict.resolved event to the first read of the winner is logged; the
// writeback queue must be empty.
func TestGuardRealVFS_RemoteNewerConverges(t *testing.T) {
	e := dirtyWithRemoteEdit(t, time.Now().Add(time.Hour))
	e.waitUploaded("a.txt")
	resolved, ok := e.ev.when("conflict.resolved")
	if !ok {
		t.Fatal("no conflict.resolved event")
	}
	var reads int
	var first string
	for time.Since(resolved) < 10*time.Second {
		reads++
		got := e.read("a.txt")
		if first == "" {
			first = got
		}
		if got == remoteEdit {
			t.Logf("winner served %v after conflict.resolved, on read %d (first read: %q)", time.Since(resolved), reads, first)
			if q, p := e.queue(); q != 0 || p != 0 {
				t.Errorf("writeback queue = %d queued, %d in progress, want empty", q, p)
			}
			if got, _ := e.remoteBody("a.txt.old.1"); got != localEdit {
				t.Errorf("a.txt.old.1 = %q, want %q", got, localEdit)
			}
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("the VFS still serves %q 10 s after the resolution, want %q", e.read("a.txt"), remoteEdit)
}

// TestGuardRealVFS_Restart: a dirty item survives VFS.Shutdown and a new
// vfs.New; the guard has lost its tables, and the reloaded item's metadata
// still gives the base, so the conflict is found.
func TestGuardRealVFS_Restart(t *testing.T) {
	buf := captureLog(t)
	e := newRealEnv(t, map[string]string{"a.txt": baseContent})
	e.opt.WriteBack = rclonefs.Duration(time.Hour) // stays dirty across the restart
	e.restart(true)
	e.read("a.txt")
	e.letItemsClose()
	e.write("a.txt", localEdit)
	e.waitDirty("a.txt")
	e.putRemote("a.txt", remoteEdit, time.Now().Add(time.Hour))

	e.opt.WriteBack = rclonefs.Duration(time.Second)
	e.restart(true)
	if !e.probe.Lookup("a.txt").Dirty {
		t.Fatal("the dirty item was not reloaded")
	}
	e.waitUploaded("a.txt")
	if got, _ := e.remoteBody("a.txt"); got != remoteEdit {
		t.Errorf("a.txt = %q, want the winner %q", got, remoteEdit)
	}
	if got, _ := e.remoteBody("a.txt.old.1"); got != localEdit {
		t.Errorf("a.txt.old.1 = %q, want %q", got, localEdit)
	}
	if !strings.Contains(buf.String(), `"base_source":"item"`) {
		t.Errorf("base not from the reloaded item:\n%s", buf)
	}
}
