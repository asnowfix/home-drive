package desktop

import (
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
)

const (
	remoteEdit  = "edited on Drive meanwhile"
	baseContent = "original content"
)

// boolInt is 1 for true.
func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// TestGuardRealVFS_Trial is the trial of 2026-11-15 (desktop-mode.md 3.2):
// a cached file is edited locally, Drive changes the same file before the
// upload, and both versions must survive.
func TestGuardRealVFS_Trial(t *testing.T) {
	cases := []struct {
		name        string
		remoteMtime time.Duration // relative to now
		wantP       string
		wantOld     string
	}{
		{"local newer", -time.Minute, localEdit, remoteEdit},
		{"remote newer", time.Hour, remoteEdit, localEdit},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newRealEnv(t, map[string]string{"a.txt": baseContent})
			if got := e.read("a.txt"); got != baseContent {
				t.Fatalf("first read = %q", got)
			}
			e.write("a.txt", localEdit)
			e.waitDirty("a.txt")
			e.putRemote("a.txt", remoteEdit, time.Now().Add(tc.remoteMtime))
			e.waitUploaded("a.txt")

			if got, _ := e.remoteBody("a.txt"); got != tc.wantP {
				t.Errorf("a.txt on Drive = %q, want %q", got, tc.wantP)
			}
			if got, _ := e.remoteBody("a.txt.old.1"); got != tc.wantOld {
				t.Errorf("a.txt.old.1 on Drive = %q, want %q", got, tc.wantOld)
			}
			if e.ev.count("conflict.detected") != 1 || e.ev.count("conflict.resolved") != 1 {
				t.Errorf("events = %+v", e.ev.got)
			}
		})
	}
}

// TestGuardRealVFS_AtomicSave covers the editors that never write P in place
// (design B1): gedit writes .goutputstream-XXXXXX and renames it over P,
// rsync writes .P.XXXXXX. The renamed file has no remote object, so the base
// comes from the last transfer of P.
func TestGuardRealVFS_AtomicSave(t *testing.T) {
	patterns := map[string]string{"gedit": ".goutputstream-ABC123", "rsync": ".a.txt.Xy12Zk"}
	cases := []struct {
		name        string
		remoteMtime time.Duration // zero: Drive unchanged
		wantP       string
		wantOld     string // "": no copy
	}{
		{"remote unchanged", 0, localEdit, ""},
		{"remote changed, local newer", -time.Minute, localEdit, remoteEdit},
		{"remote changed, remote newer", time.Hour, remoteEdit, localEdit},
	}
	for pname, tmp := range patterns {
		for _, tc := range cases {
			t.Run(pname+"/"+tc.name, func(t *testing.T) {
				e := newRealEnv(t, map[string]string{"a.txt": baseContent})
				e.read("a.txt")
				e.letItemsClose() // see letItemsClose
				e.write(tmp, localEdit)
				e.rename(tmp, "a.txt")
				e.waitDirty("a.txt")
				if tc.remoteMtime != 0 {
					e.putRemote("a.txt", remoteEdit, time.Now().Add(tc.remoteMtime))
				}
				e.waitUploaded("a.txt")

				if got, _ := e.remoteBody("a.txt"); got != tc.wantP {
					t.Errorf("a.txt on Drive = %q, want %q", got, tc.wantP)
				}
				old, hasOld := e.remoteBody("a.txt.old.1")
				if hasOld != (tc.wantOld != "") || old != tc.wantOld {
					t.Errorf("a.txt.old.1 = %q (exists %v), want %q", old, hasOld, tc.wantOld)
				}
				want := boolInt(tc.wantOld != "")
				if got := e.ev.count("conflict.detected"); got != want {
					t.Errorf("conflict.detected events = %d, want %d", got, want)
				}
				if names := e.remoteNames(); len(names) != 1+want {
					t.Errorf("Drive holds %v: a temp file leaked or a copy is missing", names)
				}
			})
		}
	}
}

// TestGuardRealVFS_AtomicSaveCrashWindow answers the question of #288: after
// an atomic save, the item metadata on disk must say Dirty until the upload,
// so a restart (a crash) still uploads the edit. With rclone's 5 s
// handle-caching the old item's late close wrote Dirty=false over it.
func TestGuardRealVFS_AtomicSaveCrashWindow(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for the handle-caching window")
	}
	e := newRealEnvProd(t, map[string]string{"a.txt": baseContent})
	e.opt.WriteBack = rclonefs.Duration(time.Hour) // never uploads before the "crash"
	e.restart(true)
	e.read("a.txt")
	e.write(".goutputstream-ABC123", localEdit)
	e.rename(".goutputstream-ABC123", "a.txt")
	e.waitDirty("a.txt")
	time.Sleep(time.Duration(e.opt.HandleCaching) + time.Second) // the old item has closed
	if !e.probe.Lookup("a.txt").Dirty {
		t.Fatal("metadata says Dirty=false after the old item closed: a crash now drops the edit")
	}
	e.opt.WriteBack = rclonefs.Duration(time.Second)
	e.restart(true)
	e.waitUploaded("a.txt")
	if got, _ := e.remoteBody("a.txt"); got != localEdit {
		t.Errorf("a.txt on Drive after restart = %q, want %q", got, localEdit)
	}
}

// TestGuardRealVFS_AtomicSaveProdTiming is TestGuardRealVFS_AtomicSave at the
// production handle-caching and writeback values, saving right after the read
// (#288): the grace timer of the read's cache item must not stamp the old
// remote mtime on the renamed file.
func TestGuardRealVFS_AtomicSaveProdTiming(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the production writeback delay")
	}
	e := newRealEnvProd(t, map[string]string{"a.txt": baseContent})
	e.read("a.txt")
	e.write(".goutputstream-ABC123", localEdit)
	e.rename(".goutputstream-ABC123", "a.txt")
	e.waitDirty("a.txt")
	e.putRemote("a.txt", remoteEdit, time.Now().Add(-time.Minute))
	e.waitUploaded("a.txt")

	if got, _ := e.remoteBody("a.txt"); got != localEdit {
		t.Errorf("a.txt on Drive = %q, want %q (the fresh save lost newer_wins)", got, localEdit)
	}
	if got, _ := e.remoteBody("a.txt.old.1"); got != remoteEdit {
		t.Errorf("a.txt.old.1 on Drive = %q, want %q", got, remoteEdit)
	}
}

// TestGuardRealVFS_RestartUploadsDirty is the evidence for #304: a package
// upgrade restarts homedrive-desktop.service, and what the user saved but
// Drive has not received yet must still reach Drive. With uploads held back
// the item is Dirty in the cache; a Shutdown and a new vfs.New over the same
// cache dir (what the restarted process does) reload it and upload it, for a
// file created and for a file edited in place, with no conflict copy.
func TestGuardRealVFS_RestartUploadsDirty(t *testing.T) {
	tests := []struct {
		name string
		seed map[string]string
		file string
	}{
		{"NewFile", nil, "new.txt"},
		{"EditedInPlace", map[string]string{"a.txt": baseContent}, "a.txt"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			e := newRealEnv(t, tc.seed)
			e.opt.WriteBack = rclonefs.Duration(time.Hour) // nothing uploads before the restart
			e.restart(true)
			if tc.seed != nil {
				e.read(tc.file)
				e.letItemsClose()
			}
			e.write(tc.file, localEdit)
			e.waitDirty(tc.file)
			if _, onDrive := e.remoteBody(tc.file); onDrive && tc.seed == nil {
				t.Fatal("the new file reached Drive before the restart")
			}

			e.opt.WriteBack = rclonefs.Duration(time.Second)
			e.restart(true)
			if !e.probe.Lookup(tc.file).Dirty {
				t.Fatal("the dirty item was not reloaded from the cache")
			}
			e.waitUploaded(tc.file)
			if got, _ := e.remoteBody(tc.file); got != localEdit {
				t.Errorf("%s on Drive after the restart = %q, want %q", tc.file, got, localEdit)
			}
			if names := e.remoteNames(); len(names) != 1 {
				t.Errorf("Drive holds %v, want only %s (no conflict copy)", names, tc.file)
			}
		})
	}
}
