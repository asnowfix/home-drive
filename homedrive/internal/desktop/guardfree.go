package desktop

import (
	"time"

	rclonefs "github.com/rclone/rclone/fs"
)

// The destination shortcut (issue #308, design desktop-guardfs.md section 5.10).
//
// rclone's (*File).rename asks the Fs whether the destination name exists
// (NewObject(newPath), one Drive files.list) before it moves the file (one
// files.update), and the FUSE call waits for both. GuardFs.NewObject answers
// "not found" at once when destFree holds, which halves a move. Every other
// case asks Drive exactly as before.
//
// Callers of NewObject on the GuardFs in rclone v1.76.0: the rename above;
// vfscache Item.reload (dirty items at start-up, before any listing, so never
// shortcut); and Item._ensure when item.o is nil (a file the VFS is writing:
// not on Drive yet, so "not found" is also Drive's answer, and an upload
// drops the folder's record). GuardFs cannot tell them apart and does not
// need to: for each, "the name was free in a listing taken a moment ago" is
// what the VFS itself already believes of the folder (its own directory cache
// is built from the same listing).

// destMaxAge caps how old a listing may be and still answer a lookup. A
// failed changes.list poll loses that interval's changes without a trace
// (desktop-guardfs.md 5.10), so age is the real limit; the maintainer chose
// 1 minute (#308), twice the default poll interval.
const destMaxAge = time.Minute

// withDestListing enables the shortcut for listings up to min(dirCacheTime,
// destMaxAge) old: the VFS dir-cache time bounds what the VFS itself trusts.
// 0 or less turns it off. It needs withBounds (the breaker and the clock);
// without both it is off. Independently, the shortcut is off while the poll
// is not running (destFree).
func withDestListing(dirCacheTime time.Duration) guardOption {
	return func(g *guardOptions) { g.destAge = min(dirCacheTime, destMaxAge) }
}

// destFree reports whether the name p is known to be free on Drive, so that
// NewObject(p) may answer fs.ErrorObjectNotFound without asking. All of:
//
//   - the folder of p was listed through List within the freshness bound, and
//     no name of that listing (nor any alias of p, see blockedNames) is p;
//   - nothing was reported or written in the folder since (see listedDirs);
//   - the Drive change feed is running: the VFS registered ChangeNotify and
//     its poll interval is not 0;
//   - Drive is reachable now and no call failed as unreachable since the
//     listing (a poll that fails leaves no trace here, so this is the proxy);
//   - the unknown-destination set (section 5.5) does not hold p: a lookup that
//     did not answer must be redone, which is what clears it.
func (g *GuardFs) destFree(p string) bool {
	if g.names == nil || g.polling.Load() <= 0 || g.health == nil {
		return false
	}
	if b, ok := g.remote.(*boundedFs); ok && b.destUnknown(p) {
		return false
	}
	dir, name := splitPath(p)
	at, ok := g.names.freeIn(dir, blockedNames(name))
	if !ok {
		return false
	}
	reachable, _, lastError := g.health.Reachability()
	return reachable != nil && *reachable && !lastError.After(at)
}

// destUnknown reports whether a lookup of p (or of the Drive name of a Google
// file shown as p) did not answer lately.
func (b *boundedFs) destUnknown(p string) bool {
	if b.unknown.blocked(p) {
		return true
	}
	if s := reservedSuffix(p); s != "" {
		return b.unknown.blocked(driveName(p, s))
	}
	return false
}

// listedNames returns every name the listing makes taken: the entries as the
// remote reported them, and as shown (Google files under their shown names).
// It is false for a folder too large to hold.
func listedNames(raw, shown rclonefs.DirEntries) ([]string, bool) {
	if len(raw) > maxDirNames {
		return nil, false
	}
	out := make([]string, 0, len(raw)+len(shown))
	for _, set := range []rclonefs.DirEntries{raw, shown} {
		for _, e := range set {
			_, name := splitPath(e.Remote())
			out = append(out, blockedNames(name)...)
		}
	}
	return out, true
}

// expectName is called before GuardFs asks Drive to create or move something
// to p: the name is held as taken from now on, and the returned func, called
// with the call's error, forgets the folder when the call failed (it may have
// succeeded on Drive after the caller gave up on it).
func (g *GuardFs) expectName(p string) func(error) {
	dir, name := splitPath(p)
	g.names.reserve(dir, blockedNames(name))
	return func(err error) {
		if err != nil {
			g.names.drop(dir)
		}
	}
}

// pollChanged is told when the feed starts, stops or changes interval. The
// changes made while it was off are only reported after it is back, so no
// record outlives the change.
func (g *GuardFs) pollChanged(d time.Duration) {
	if g.polling.Swap(int64(d)) != int64(d) {
		g.names.dropAll()
	}
}

// noteUpload forgets the folder of p around an upload: it may create p, a
// conflict copy "p.old.<N>" or a replacement, and the outcome is not known
// when the call is abandoned. The returned func forgets it again afterwards.
func (g *GuardFs) noteUpload(p string) func() {
	dir, _ := splitPath(p)
	g.names.drop(dir)
	return func() { g.names.drop(dir) }
}
