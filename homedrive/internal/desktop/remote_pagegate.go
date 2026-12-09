package desktop

import (
	"context"
	"sync"

	rclonefs "github.com/rclone/rclone/fs"
)

// pageGate hands the batches of an abandoned listing to nobody: once closed,
// forward refuses, and close waits for a forward in progress. The gate is
// closed by the abandon hook, before the inner ctx is cancelled, so a page
// cannot reach the caller once the call has failed. Time spent in the
// caller's callback counts against the listing deadline (the VFS callback only
// queues the entries).
type pageGate struct {
	mu     sync.Mutex
	closed bool
}

func (g *pageGate) forward(ctx context.Context, cb rclonefs.ListRCallback, e rclonefs.DirEntries) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || ctx.Err() != nil {
		return ErrRemoteTimeout
	}
	progress(ctx)
	err := cb(e)
	progress(ctx)
	return err
}

func (g *pageGate) close() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
}
