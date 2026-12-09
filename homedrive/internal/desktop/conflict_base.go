package desktop

import (
	"container/list"
	"context"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/cacheprobe"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/rc"
)

// Bounds of the in-memory tables (desktop-conflicts.md 6.3, driver 4).
const (
	maxSnapshots = 1024
	maxTransfers = 4096

	// probeAttempts re-reads a metadata file rclone was rewriting in place
	// (Item._save): cacheprobe answers Unknown for a torn file.
	probeAttempts = 3
)

// probeRetryDelay is a variable so tests need not wait.
var probeRetryDelay = 10 * time.Millisecond

// Where a base came from (the base_source log field).
const (
	baseSnapshot = "snapshot"
	baseItem     = "item"
	baseTransfer = "transfer"
	baseNone     = "none"
)

// guardCache is what GuardFs learns from the VFS once it is mounted.
type guardCache struct {
	probe    *cacheprobe.Probe
	dataRoot string // VFS.Stats()["diskCache"]["path"]: the cache files
	fast     bool   // the VFS's FastFingerprint option
}

// attachVFS gives the guard the cache locations (design 6.3: "pathMeta") and
// the fingerprint flavour of the VFS, from VFS.Stats(). Until it succeeds,
// uploads fail with a retryable error rather than guess.
func (g *GuardFs) attachVFS(stats rc.Params, fast bool) bool {
	dc, ok := stats["diskCache"].(rc.Params)
	if !ok {
		return false
	}
	meta, _ := dc["pathMeta"].(string)
	data, _ := dc["path"].(string)
	if meta == "" {
		return false
	}
	g.cache.Store(&guardCache{probe: cacheprobe.New(meta), dataRoot: data, fast: fast})
	return true
}

// fpTable is a bounded LRU map from path to fingerprint.
type fpTable struct {
	mu  sync.Mutex
	max int
	ll  *list.List // front = most recent; values are *fpEntry
	idx map[string]*list.Element
}

type fpEntry struct{ key, fp string }

func newFPTable(max int) *fpTable {
	return &fpTable{max: max, ll: list.New(), idx: map[string]*list.Element{}}
}

func (t *fpTable) get(key string) (string, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	el, ok := t.idx[key]
	if !ok {
		return "", false
	}
	t.ll.MoveToFront(el)
	return el.Value.(*fpEntry).fp, true
}

func (t *fpTable) put(key, fp string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if el, ok := t.idx[key]; ok {
		el.Value.(*fpEntry).fp = fp
		t.ll.MoveToFront(el)
		return
	}
	t.idx[key] = t.ll.PushFront(&fpEntry{key: key, fp: fp})
	for t.ll.Len() > t.max {
		last := t.ll.Back()
		t.ll.Remove(last)
		delete(t.idx, last.Value.(*fpEntry).key)
	}
}

func (t *fpTable) del(key string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if el, ok := t.idx[key]; ok {
		t.ll.Remove(el)
		delete(t.idx, key)
	}
}

// delPrefix removes every key equal to dir or below it (dir + "/").
func (t *fpTable) delPrefix(dir string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, el := range t.idx {
		if k == dir || strings.HasPrefix(k, dir+"/") {
			t.ll.Remove(el)
			delete(t.idx, k)
		}
	}
}

func (t *fpTable) size() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ll.Len()
}

// lookupMeta reads the item metadata of path, retrying a torn read. A name
// cacheprobe cannot map to a metadata file is answered Unknown at once.
func (c *guardCache) lookupMeta(path string) cacheprobe.Info {
	var info cacheprobe.Info
	if !cacheprobe.Encodable(path) {
		return info
	}
	for i := range probeAttempts {
		if info = c.probe.Lookup(path); info.State != cacheprobe.Unknown {
			return info
		}
		if i < probeAttempts-1 {
			time.Sleep(probeRetryDelay)
		}
	}
	return info
}

// baseOf resolves the version the local edit of path started from, in the
// order of design 6.3. source is baseNone, with an empty fingerprint, when
// every step failed (the caller then applies the mtime rule).
func (g *GuardFs) baseOf(path string, c *guardCache) (fp, source string) {
	if fp, ok := g.snaps.get(path); ok {
		return fp, baseSnapshot
	}
	info := c.lookupMeta(path)
	if info.State == cacheprobe.Unknown {
		if cacheprobe.Encodable(path) {
			slog.Warn("cache metadata unreadable, base falls back", "op", "conflict", "path", path)
		}
	} else if info.Fingerprint != "" {
		return info.Fingerprint, baseItem
	}
	if fp, ok := g.transfers.get(path); ok {
		return fp, baseTransfer
	}
	return "", baseNone
}

// snapshotMove returns the base to keep across a rename of a dirty item
// (design 6.3, M2): rclone recomputes the item's fingerprint from the object
// Move returns, which carries the current remote metadata. from is the old
// path. It returns "" when the item is clean or has no base.
func (g *GuardFs) snapshotMove(from string) string {
	c := g.cache.Load()
	if c == nil || !c.lookupMeta(from).Dirty {
		return ""
	}
	fp, _ := g.baseOf(from, c)
	return fp
}

// snapshotChanged keeps the base of a dirty file across a remote change
// (design 6.3, #287). The notification comes before the VFS re-lists the
// directory, and a later re-open with I/O makes the re-listed object item.o:
// File.SetModTime then recomputes the item's fingerprint from it
// (Item.setModTime), and the remote's version would become the base. A clean
// path costs one metadata read, a dirty one at most one table entry (the
// snapshot ends with the upload, and the table is bounded).
func (g *GuardFs) snapshotChanged(path string, typ rclonefs.EntryType) {
	c := g.cache.Load()
	if c == nil || typ != rclonefs.EntryObject {
		return
	}
	if _, ok := g.snaps.get(path); ok {
		return
	}
	info := c.lookupMeta(path)
	if !info.Dirty {
		g.gaps.del(path)
		return
	}
	if g.inUploadGap(path, info.Fingerprint) {
		return
	}
	if fp, source := g.baseOf(path, c); source != baseNone {
		g.snaps.put(path, fp)
	}
}

// inUploadGap reports whether an upload of path has returned but rclone has
// not yet finished with the item (item._store runs after operations.Copy:
// it rewrites the fingerprint, then clears Dirty). In that gap the item is
// still Dirty with the old fingerprint while the upload's own version is the
// remote; a snapshot would make the next edit conflict with our own upload.
// The marker (set in upload) ends when the item's fingerprint equals the
// transfer record, or after gapTTL.
func (g *GuardFs) inUploadGap(path, itemFP string) bool {
	if !g.gaps.active(path) {
		return false
	}
	if tfp, ok := g.transfers.get(path); ok && tfp == itemFP {
		g.gaps.del(path)
		return false
	}
	return true
}

// Bounds of the upload-gap markers.
const (
	gapTTL  = 5 * time.Second
	maxGaps = 256
)

// gapTable holds the paths whose upload returned a moment ago. Bounded;
// expired entries are dropped first when it is full.
type gapTable struct {
	mu  sync.Mutex
	now func() time.Time
	at  map[string]time.Time
}

func newGapTable() *gapTable { return &gapTable{now: time.Now, at: map[string]time.Time{}} }

func (t *gapTable) set(path string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if len(t.at) >= maxGaps {
		for k, v := range t.at {
			if now.Sub(v) > gapTTL {
				delete(t.at, k)
			}
		}
		for k := range t.at { // still full: the marker is advisory, make room
			if len(t.at) < maxGaps {
				break
			}
			delete(t.at, k)
		}
	}
	t.at[path] = now
}

func (t *gapTable) active(path string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	v, ok := t.at[path]
	if ok && t.now().Sub(v) > gapTTL {
		delete(t.at, path)
		return false
	}
	return ok
}

func (t *gapTable) del(path string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.at, path)
}

// moved updates the tables after a successful Move from -> to.
func (g *GuardFs) moved(from, to, snap string) {
	g.forget(from)
	g.snaps.del(to)
	if snap != "" {
		g.snaps.put(to, snap)
	}
}

// forget drops what is known about a path that was removed or renamed away.
func (g *GuardFs) forget(path string) {
	g.snaps.del(path)
	g.transfers.del(path)
	g.issues.Clear(path)
}

// isDirty reports whether the cache holds unuploaded changes for path.
func (g *GuardFs) isDirty(path string) bool {
	c := g.cache.Load()
	return c != nil && c.lookupMeta(path).Dirty
}

// recordTransfer remembers the version of path now on the remote (design
// 6.3 step 3). It leaves snapshots alone: only a successful upload ends the
// edit a snapshot belongs to, not a re-read.
func (g *GuardFs) recordTransfer(ctx context.Context, path string, o rclonefs.ObjectInfo) {
	c := g.cache.Load()
	if c == nil || o == nil {
		return
	}
	g.transfers.put(path, rclonefs.Fingerprint(ctx, o, c.fast))
}

// fpHash returns the hash part of a fingerprint "size[,modtime][,hash]", or
// "" when it has none. The modtime part contains spaces, a hash never does.
func fpHash(fp string) string {
	i := strings.LastIndexByte(fp, ',')
	if i < 0 || strings.ContainsRune(fp[i+1:], ' ') {
		return ""
	}
	return fp[i+1:]
}

// fpChanged reports whether cur differs from base. With a hash on both
// sides only the hash counts, so a touch-only remote change is not a content
// change (as NAS mode's remoteChangedSince).
func fpChanged(base, cur string) bool {
	if base == cur {
		return false
	}
	if bh, ch := fpHash(base), fpHash(cur); bh != "" && ch != "" {
		return bh != ch
	}
	return true
}

// localWriteTime is when the local content was written: the cache file's
// ctime (design 6.4; the path is joined with FromSlash only, rclone's OS
// encoder rewrites a few names that then fall back to the mtime), which tools that preserve mtimes (rsync -a, cp -p) do
// not carry. When the cache file cannot be statted it falls back to the
// source's mtime.
func (c *guardCache) localWriteTime(ctx context.Context, path string, src rclonefs.ObjectInfo) time.Time {
	if c.dataRoot != "" {
		if t, ok := fileCtime(c.dataRoot, path); ok {
			return t
		}
	}
	return src.ModTime(ctx)
}
