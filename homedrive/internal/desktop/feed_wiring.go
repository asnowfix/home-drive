package desktop

import (
	"fmt"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
)

// installFeed puts the change feed on srv. The mount supplies the VFS views
// when it implements them (the production one does; some fakes do not).
func installFeed(srv *control.Server, m Mount, deps Deps) error {
	fd := deps.Feed
	if fd == nil {
		fd = feed.New(feed.Options{Log: deps.Log})
	}
	var src feed.Sources
	src.Stats, _ = m.(control.StatsSource)
	src.Queue, _ = m.(feed.QueueSource)
	if err := fd.Install(srv, src); err != nil {
		return fmt.Errorf("desktop: %w", err)
	}
	return nil
}
