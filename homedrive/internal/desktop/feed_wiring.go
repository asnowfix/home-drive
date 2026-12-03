package desktop

import (
	"fmt"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
)

// installFeed puts the change feed on srv and returns it (a private one when
// deps.Feed is nil). The mount supplies the VFS views when it implements them
// (the production one does; some fakes do not).
func installFeed(srv *control.Server, m Mount, deps Deps) (*feed.Feed, error) {
	fd := deps.Feed
	if fd == nil {
		fd = feed.New(feed.Options{Log: deps.Log})
	}
	var src feed.Sources
	src.Stats, _ = m.(control.StatsSource)
	src.Queue, _ = m.(feed.QueueSource)
	if err := fd.Install(srv, src); err != nil {
		return nil, fmt.Errorf("desktop: %w", err)
	}
	return fd, nil
}

// pinChangeHook connects the pin service's change hook to the feed: a folder
// changes a whole subtree, a file is one item.
func pinChangeHook(fd *feed.Feed) func(path string, subtree bool) {
	return func(path string, subtree bool) {
		if subtree {
			fd.Emit(path, feed.KindSubtree)
			return
		}
		fd.Emit(path, feed.KindItem)
	}
}
