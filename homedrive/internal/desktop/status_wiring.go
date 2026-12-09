package desktop

import (
	"fmt"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/pins"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/status"
)

// installStatus registers POST /v1/status. svc is nil when the mount has no
// VFS to pin in; the cache probe comes from the mount when it has a disk
// cache.
func installStatus(srv *control.Server, m Mount, svc *pins.Service, fd *feed.Feed) error {
	opt := status.Options{Transfers: fd, Seq: fd}
	if svc != nil {
		opt.Pins = svc
	}
	if gp, ok := m.(guardProvider); ok && gp.Guard() != nil {
		opt.Issues = issueSource{gp.Guard().issues}
	}
	if p := probeOf(m); p != nil {
		opt.Cache = p
	}
	if err := status.New(opt).Install(srv); err != nil {
		return fmt.Errorf("desktop: %w", err)
	}
	return nil
}
