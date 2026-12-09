package desktop

import (
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
)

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
