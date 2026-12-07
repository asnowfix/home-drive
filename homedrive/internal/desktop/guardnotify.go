package desktop

import (
	"sync/atomic"
	"time"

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

// ContributeMount fills the drive block from the breaker (design 5.3):
// reachable stays null until the first remote call has completed, and
// last_ok / last_error are RFC 3339 UTC timestamps, null until they happen.
func (c guardContributor) ContributeMount(doc *control.MountDoc) {
	if c.g.health == nil {
		return
	}
	reachable, ok, failed := c.g.health.Reachability()
	doc.Drive = control.DriveDoc{Reachable: reachable, LastOK: rfc3339(ok), LastError: rfc3339(failed)}
}

// rfc3339 formats t in UTC, or nil when t is zero.
func rfc3339(t time.Time) *string {
	if t.IsZero() {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

// emitMount tells feed clients that the mount document changed.
func (g *GuardFs) emitMount() {
	if fd := g.relay.feed.Load(); fd != nil {
		fd.Emit("", feed.KindMount)
	}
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
