package desktop

import (
	"sync/atomic"

	rclonefs "github.com/rclone/rclone/fs"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
)

// notifyRelay keeps the VFS's ChangeNotify callback (Dir.changeNotify) so
// that homedrive can inject a change the Drive poll has not reported (for
// instance the winner of a conflict resolution, desktop-conflicts.md 6.5.2).
// The remote's own stream (forward) is teed, in order, to the change feed,
// the pinner and then the VFS; Inject is not (desktop-guardfs.md 5.7).
type notifyRelay struct {
	fn   atomic.Pointer[func(string, rclonefs.EntryType)]
	feed atomic.Pointer[feed.Feed]
	pins atomic.Pointer[changeNotifier]
}

// changeNotifier is what the relay needs of the pin service (*pins.Service).
type changeNotifier interface{ NotifyChange(path string) }

func (r *notifyRelay) set(fn func(string, rclonefs.EntryType)) { r.fn.Store(&fn) }

// forward is the callback handed to the remote's ChangeNotify: feed record,
// pinner, then the VFS callback. Feed.Emit and NotifyChange never block, so
// neither can hold up the VFS.
func (r *notifyRelay) forward(path string, typ rclonefs.EntryType) {
	if fd := r.feed.Load(); fd != nil {
		fd.Emit(path, kindOf(typ))
	}
	if pn := r.pins.Load(); pn != nil && *pn != nil {
		(*pn).NotifyChange(path)
	}
	r.Inject(path, typ)
}

// localChange tells the pinner that homedrive itself created, uploaded,
// copied or moved path (or a folder, for a directory move): a file added to
// a pinned folder through the mount must be pinned like one added on Drive
// (#328). It reaches neither the feed (the VFS already knows the change and
// Drive's poll echoes it) nor the VFS callback. NotifyChange never blocks.
func (r *notifyRelay) localChange(path string) {
	if pn := r.pins.Load(); pn != nil && *pn != nil {
		(*pn).NotifyChange(path)
	}
}

// kindOf maps a Drive change to its feed record kind: a changed directory
// affects its whole subtree.
func kindOf(typ rclonefs.EntryType) feed.Kind {
	if typ == rclonefs.EntryDirectory {
		return feed.KindSubtree
	}
	return feed.KindItem
}

// SetFeed wires the change feed (nil unwires). Safe at any time.
func (g *GuardFs) SetFeed(fd *feed.Feed) { g.relay.feed.Store(fd) }

// SetPins wires the pinner (nil unwires). Safe at any time.
func (g *GuardFs) SetPins(pn changeNotifier) { g.relay.pins.Store(&pn) }

// emitRemoved records a successful removal: a file is one item, a directory
// a whole subtree.
func (g *GuardFs) emitRemoved(path string, kind feed.Kind) {
	if fd := g.relay.feed.Load(); fd != nil {
		fd.Emit(path, kind)
	}
}

// guardContributor adds GuardFs's feature tokens to the mount document
// (GuardFs's own Features method is fs.Info's).
type guardContributor struct{ g *GuardFs }

// Features lists remote_changes once the feed is wired, and drive_reachable
// when the remote calls are bounded (the breaker then tracks reachability).
// transfer_errors comes from the status handler, which serves the table.
func (c guardContributor) Features() []string {
	var f []string
	if c.g.relay.feed.Load() != nil {
		f = append(f, "remote_changes")
	}
	if c.g.health != nil {
		f = append(f, "drive_reachable")
	}
	return f
}

// Contributor returns the mount-document contributor of g.
func (g *GuardFs) Contributor() control.MountContributor { return guardContributor{g} }

// Inject calls the stored VFS callback; false when none is registered.
func (r *notifyRelay) Inject(path string, typ rclonefs.EntryType) bool {
	fn := r.fn.Load()
	if fn == nil || *fn == nil {
		return false
	}
	(*fn)(path, typ)
	return true
}
