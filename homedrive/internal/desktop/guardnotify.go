package desktop

import (
	"sync/atomic"

	rclonefs "github.com/rclone/rclone/fs"
)

// notifyRelay keeps the VFS's ChangeNotify callback (Dir.changeNotify) so
// that homedrive can inject a change the Drive poll has not reported (for
// instance the winner of a conflict resolution, desktop-conflicts.md 6.5.2).
// D2 later tees the same stream into the change feed here.
type notifyRelay struct {
	fn atomic.Pointer[func(string, rclonefs.EntryType)]
}

func (r *notifyRelay) set(fn func(string, rclonefs.EntryType)) { r.fn.Store(&fn) }

// forward is the callback handed to the remote's ChangeNotify.
func (r *notifyRelay) forward(path string, typ rclonefs.EntryType) { r.Inject(path, typ) }

// Inject calls the stored VFS callback; false when none is registered.
func (r *notifyRelay) Inject(path string, typ rclonefs.EntryType) bool {
	fn := r.fn.Load()
	if fn == nil || *fn == nil {
		return false
	}
	(*fn)(path, typ)
	return true
}
