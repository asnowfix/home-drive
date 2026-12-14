package desktop

import (
	"sync"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/cacheprobe"
)

// dirtyTracker counts cache items whose metadata says Dirty, for the flush
// wait (#309). The metadata is the only place a file open for write shows up:
// rclone saves Dirty=true at the first write, but queues the item for upload
// only when it closes.
//
// Cost: a full walk reads one bounded file per cached item, which is too much
// to repeat every 100 ms on a large cache. So the tracker walks the tree once,
// then re-reads only the files found dirty. A full walk happens again only
// when that set has drained, to confirm nothing else became dirty meanwhile
// (a clean cache therefore costs exactly one walk at stop). A lagging
// signal cannot end the wait early: an item that has just uploaded may still
// read Dirty for a moment, which only lengthens the wait by one poll.
type dirtyTracker struct {
	mu    sync.Mutex
	root  string
	probe *cacheprobe.Probe
	known []string // dirty paths from the last walk, still dirty at the last check
}

// count returns the number of dirty items below the metadata root pathMeta.
// An empty pathMeta (cache disabled) counts zero.
func (d *dirtyTracker) count(pathMeta string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.probe == nil || d.root != pathMeta {
		d.probe, d.root, d.known = cacheprobe.New(pathMeta), pathMeta, nil
	}
	if len(d.known) > 0 {
		d.known = d.probe.Recheck(d.known)
	}
	if len(d.known) == 0 {
		d.known = d.probe.ScanDirty()
	}
	return len(d.known)
}
