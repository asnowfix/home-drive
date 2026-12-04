package feed

import (
	"path"
	"time"
)

// Coalescing constants (design 6.6.4).
const (
	// coalesceWindow is how long records are held to drop duplicates.
	coalesceWindow = 250 * time.Millisecond
	// collapseThreshold: more than this many item records under one
	// directory in a window become one subtree record.
	collapseThreshold = 64
	// maxPending forces an early flush so a burst cannot grow the buffer
	// without bound inside one window.
	maxPending = 4096
)

type pendKey struct {
	path string
	kind Kind
}

// pending is the set of records waiting for the end of the window, in first
// seen order.
type pending struct {
	order []pendKey
	seen  map[pendKey]struct{}
}

// add records k unless it is already pending and reports the pending count.
func (p *pending) add(k pendKey) int {
	if p.seen == nil {
		p.seen = make(map[pendKey]struct{})
	}
	if _, dup := p.seen[k]; !dup {
		p.seen[k] = struct{}{}
		p.order = append(p.order, k)
	}
	return len(p.order)
}

// take empties the buffer and returns the records to publish: duplicates
// dropped, and each directory with more than collapseThreshold item records
// replaced by one subtree record at the position of its first item. The
// count is per direct parent directory, as the design words it ("under one
// directory"); items in deeper directories are not added to it.
func (p *pending) take() []pendKey {
	order := p.order
	p.order, p.seen = nil, nil

	perDir := make(map[string]int)
	for _, k := range order {
		if k.kind == KindItem {
			perDir[path.Dir("/"+k.path)]++
		}
	}
	out := make([]pendKey, 0, len(order))
	emitted := make(map[pendKey]struct{})
	push := func(k pendKey) {
		if _, dup := emitted[k]; !dup {
			emitted[k] = struct{}{}
			out = append(out, k)
		}
	}
	for _, k := range order {
		if k.kind == KindItem {
			if dir := path.Dir("/" + k.path); perDir[dir] > collapseThreshold {
				push(pendKey{path: cleanPath(dir), kind: KindSubtree})
				continue
			}
		}
		push(k)
	}
	return out
}
