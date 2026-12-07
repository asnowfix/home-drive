package desktop

import (
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/rclone/rclone/fs/rc"
)

// TestGuardRealVFS_NoInjectionControl is the control for the convergence
// measurement: when the resolution cannot tell the VFS about the winner
// (the relay has no callback), the VFS keeps serving the local content. It
// shows the time measured in RemoteNewerConverges is the injection's.
func TestGuardRealVFS_NoInjectionControl(t *testing.T) {
	e := dirtyWithRemoteEdit(t, time.Now().Add(time.Hour))
	e.g.relay.set(nil)
	e.waitUploaded("a.txt")
	time.Sleep(500 * time.Millisecond)
	if got := e.read("a.txt"); got != localEdit {
		t.Errorf("without injection the VFS serves %q, want the stale local content %q", got, localEdit)
	}
}

// cacheLayout reads what the VFS wrote for the named files: the relative
// paths below the cache dir and each item's fingerprint.
func cacheLayout(t *testing.T, e *realEnv, names ...string) (paths map[string]bool, fps map[string]string) {
	t.Helper()
	paths, fps = map[string]bool{}, map[string]string{}
	for _, n := range names {
		e.read(n)
	}
	e.letItemsClose()
	for _, n := range names {
		waitFor(t, n+" to have a fingerprint", func() bool { return e.probe.Lookup(n).Fingerprint != "" })
		fps[n] = e.probe.Lookup(n).Fingerprint
	}
	for _, root := range []string{"vfs", "vfsMeta"} {
		for _, f := range findFiles(t, filepath.Join(e.cacheDir, root)) {
			rel, err := filepath.Rel(e.cacheDir, f)
			if err != nil {
				t.Fatal(err)
			}
			paths[rel] = true
		}
	}
	return paths, fps
}

// TestGuardRealVFS_CacheLayoutUnchanged: GuardFs must not move the VFS cache
// (an upgrade would otherwise orphan the user's cache and pins) nor change
// any fingerprint (items would be dropped as stale). The same remote is read
// by a VFS over the bare Fs, then, from an empty cache, by one over GuardFs.
func TestGuardRealVFS_CacheLayoutUnchanged(t *testing.T) {
	files := map[string]string{"a.txt": baseContent, "dir/b.txt": "second file"}
	e := newRealEnv(t, files)
	e.restart(false)
	barePaths, bareFps := cacheLayout(t, e, "a.txt", "dir/b.txt")
	bareStats, _ := e.v.Stats()["diskCache"].(rc.Params)
	e.v.Shutdown()
	for _, d := range []string{"vfs", "vfsMeta"} {
		if err := os.RemoveAll(filepath.Join(e.cacheDir, d)); err != nil {
			t.Fatal(err)
		}
	}

	e.start(true)
	guardedPaths, guardedFps := cacheLayout(t, e, "a.txt", "dir/b.txt")
	if !maps.Equal(barePaths, guardedPaths) || len(barePaths) == 0 {
		t.Errorf("cache files differ:\nbare    %v\nguarded %v", barePaths, guardedPaths)
	}
	if !maps.Equal(bareFps, guardedFps) {
		t.Errorf("fingerprints differ:\nbare    %v\nguarded %v", bareFps, guardedFps)
	}
	guardedStats, _ := e.v.Stats()["diskCache"].(rc.Params)
	for _, k := range []string{"path", "pathMeta"} {
		if bareStats[k] == nil || bareStats[k] != guardedStats[k] {
			t.Errorf("diskCache %s: bare %v, guarded %v", k, bareStats[k], guardedStats[k])
		}
	}
}
