package desktop

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/cacheprobe"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/vfs"
	"github.com/rclone/rclone/vfs/vfscommon"
)

// stampedEvents records conflict events with the time they were published.
type stampedEvents struct {
	mu  sync.Mutex
	got []stampedEvent
}

type stampedEvent struct {
	topic string
	at    time.Time
}

func (s *stampedEvents) Topic(parts ...string) string { return strings.Join(parts, "/") }

func (s *stampedEvents) PublishJSON(topic string, _ any) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.got = append(s.got, stampedEvent{topic, time.Now()})
	return nil
}

// when returns the time of the first event with this topic suffix.
func (s *stampedEvents) when(suffix string) (time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, e := range s.got {
		if strings.HasSuffix(e.topic, suffix) {
			return e.at, true
		}
	}
	return time.Time{}, false
}

func (s *stampedEvents) count(suffix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, e := range s.got {
		if strings.HasSuffix(e.topic, suffix) {
			n++
		}
	}
	return n
}

// realEnv is a real rclone VFS (cache mode full) over a local directory
// standing for Drive, with the guard in between.
type realEnv struct {
	t        *testing.T
	remote   string
	cacheDir string
	spec     Spec
	opt      *vfscommon.Options
	fs       *driveLikeFs
	g        *GuardFs
	ev       *stampedEvents
	v        *vfs.VFS
	probe    *cacheprobe.Probe
	// guardOpts are given to NewGuardFs (none by default: no bounds).
	guardOpts []guardOption
}

// newRealEnv mounts nothing: it builds the VFS the mounter builds, without
// FUSE. seed maps remote paths to contents (mtime one hour ago).
func newRealEnv(t *testing.T, seed map[string]string) *realEnv {
	t.Helper()
	// 100 ms, not production's 0 (#288 removed the grace period): a short
	// grace period lets these tests model rclone's late close of a read item,
	// which letItemsClose waits out. TestGuardRealVFS_AtomicSaveProdTiming
	// covers the production values; a reader holding P open across a save is
	// #293, not covered.
	return newRealEnvTimed(t, seed, 100*time.Millisecond, time.Second)
}

// newRealEnvProd keeps the handle-caching and writeback values vfsOptions
// gives production.
func newRealEnvProd(t *testing.T, seed map[string]string) *realEnv {
	t.Helper()
	return newRealEnvTimed(t, seed, 0, 0)
}

// newRealEnvTimed overrides HandleCaching and WriteBack when non-zero.
func newRealEnvTimed(t *testing.T, seed map[string]string, handleCaching, writeBack time.Duration, guardOpts ...guardOption) *realEnv {
	t.Helper()
	sandbox := t.TempDir()
	home := filepath.Join(sandbox, "home")
	for _, k := range []string{"HOME", "XDG_CACHE_HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME"} {
		t.Setenv(k, home)
	}
	e := &realEnv{t: t, remote: filepath.Join(sandbox, "remote"), cacheDir: filepath.Join(sandbox, "cache"), guardOpts: guardOpts}
	e.spec = Spec{
		Remote: e.remote, TokenFile: filepath.Join(sandbox, "cfg", "rclone.conf"), CacheDir: e.cacheDir,
		CacheMaxSize: 1 << 30, CacheMaxAge: noAgeLimit, CachePoll: time.Minute, PollInterval: time.Minute,
	}
	mustMkdir(t, e.remote)
	for _, d := range []string{e.cacheDir, filepath.Dir(e.spec.TokenFile)} {
		mustMkdir(t, d)
	}
	if err := prepareRclone(e.spec); err != nil {
		t.Fatal(err)
	}
	for p, body := range seed {
		e.putRemote(p, body, time.Now().Add(-time.Hour))
	}
	e.fs = newDriveLikeFs(t, e.remote)
	e.ev = &stampedEvents{}
	e.opt = vfsOptions(e.spec)
	if handleCaching != 0 {
		e.opt.HandleCaching = rclonefs.Duration(handleCaching)
	}
	if writeBack != 0 {
		e.opt.WriteBack = rclonefs.Duration(writeBack)
	}
	e.start(true)
	t.Cleanup(func() { e.v.Shutdown() })
	return e
}

// start builds the guard and the VFS (again, for a restart). guarded false
// hands the VFS the bare Fs.
func (e *realEnv) start(guarded bool) {
	e.t.Helper()
	ctx := context.Background()
	var f rclonefs.Fs = e.fs
	if guarded {
		e.g = NewGuardFs(ctx, e.fs, e.guardOpts...)
		e.g.setConflictSinks(e.ev, nil)
		f = e.g
	}
	e.v = vfs.New(ctx, f, e.opt)
	if guarded && !e.g.attachVFS(e.v.Stats(), e.opt.FastFingerprint) {
		e.t.Fatal("guard could not attach to the VFS")
	}
	e.probe, _ = probeFor(e.t, e.v)
}

// restart shuts the VFS down and builds a new one over the same cache, as a
// process restart does (the guard's in-memory tables are lost too).
func (e *realEnv) restart(guarded bool) {
	e.t.Helper()
	e.v.Shutdown()
	e.start(guarded)
}

func (e *realEnv) abs(p string) string { return filepath.Join(e.remote, filepath.FromSlash(p)) }

// putRemote writes a file in the backing directory: an edit made on Drive.
func (e *realEnv) putRemote(p, body string, mtime time.Time) {
	e.t.Helper()
	full := e.abs(p)
	mustMkdir(e.t, filepath.Dir(full))
	if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
		e.t.Fatal(err)
	}
	if err := os.Chtimes(full, mtime, mtime); err != nil {
		e.t.Fatal(err)
	}
}

// remoteBody returns the backing file's content, "" and false when absent.
func (e *realEnv) remoteBody(p string) (string, bool) {
	b, err := os.ReadFile(e.abs(p))
	return string(b), err == nil
}

// remoteNames lists the files of the backing directory root.
func (e *realEnv) remoteNames() []string {
	ents, err := os.ReadDir(e.remote)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, d := range ents {
		out = append(out, d.Name())
	}
	return out
}

// write replaces a file's content through the VFS (open, truncate, write,
// close), as an editor that saves in place does.
func (e *realEnv) write(name, body string) {
	e.t.Helper()
	h, err := e.v.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		e.t.Fatal(err)
	}
	if _, err := io.WriteString(h, body); err != nil {
		e.t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		e.t.Fatal(err)
	}
}

// read returns a file's content through the VFS.
func (e *realEnv) read(name string) string {
	e.t.Helper()
	h, err := e.v.OpenFile(name, os.O_RDONLY, 0)
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = h.Close() }()
	b, err := io.ReadAll(h)
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

// queue returns the VFS's upload counters.
func (e *realEnv) queue() (queued, inProgress int) {
	dc, _ := e.v.Stats()["diskCache"].(rc.Params)
	queued, _ = dc["uploadsQueued"].(int)
	inProgress, _ = dc["uploadsInProgress"].(int)
	return queued, inProgress
}

// waitUploaded waits until the item is clean and the writeback queue empty.
func (e *realEnv) waitUploaded(name string) {
	e.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		q, p := e.queue()
		if in := e.probe.Lookup(name); q == 0 && p == 0 && !in.Dirty && in.State != cacheprobe.Unknown {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out waiting for %s to be uploaded (queue %d, in progress %d, item %+v)", name, q, p, e.probe.Lookup(name))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitDirty waits until the item has unuploaded changes.
func (e *realEnv) waitDirty(name string) {
	e.t.Helper()
	waitFor(e.t, name+" to be dirty", func() bool { return e.probe.Lookup(name).Dirty })
}

// rename renames through the VFS.
func (e *realEnv) rename(from, to string) {
	e.t.Helper()
	if err := e.v.Rename(from, to); err != nil {
		e.t.Fatal(err)
	}
}

// letItemsClose waits out the (test) --vfs-handle-caching so the cache items
// of files read so far are closed before a save. An item closed after a
// rename over its path writes its metadata and mtime onto the file renamed
// there (desktop-conflicts.md 14). Production has no grace period (#288), so
// only a reader still holding the file open can do that now (#293); these
// tests keep the wait to test the guard rather than that rclone race.
func (e *realEnv) letItemsClose() { time.Sleep(4 * time.Duration(e.opt.HandleCaching)) }
