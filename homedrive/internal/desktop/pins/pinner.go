package pins

import (
	"context"
	"sync"
	"time"
)

// pinner keeps pinned folders warm in the VFS cache (desktop-mode.md 8.2,
// option O1).
//
// A pass walks a pinned folder through the VFS, one directory listing at a
// time. A file that is new or changed since it was last read is queued, and
// a single worker reads queued files fully, one after the other. A file read
// before is only touched (one byte), which refreshes its access time so LRU
// eviction takes unpinned items first.
//
// Memory is bounded by the queue (MaxQueue paths), the fingerprints of files
// already read (MaxWarmed entries) and the directory listings of the walk in
// progress. A walk blocks while the queue is full instead of growing it.
// Idle cost is one ticker.
type pinner struct {
	interval, debounce time.Duration
	maxWarmed          int
	queue              chan queueItem
	kickc              chan struct{}

	mu       sync.Mutex
	set      map[string]struct{} // paths in the queue or being read
	warmed   map[string]warmEntry
	dirty    map[string]struct{} // roots to visit after a change or a new pin
	gen      uint32
	lastPass time.Time

	svc    *Service
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type queueItem struct {
	path  string
	entry warmEntry
}

// warmEntry fingerprints a file that was read fully.
type warmEntry struct {
	size, mtime int64
	gen         uint32
}

func (p *pinner) init(opt Options) {
	p.interval, p.debounce, p.maxWarmed = opt.Interval, opt.Debounce, opt.MaxWarmed
	if p.interval <= 0 {
		p.interval = DefaultInterval
	}
	if p.debounce <= 0 {
		p.debounce = DefaultDebounce
	}
	if p.maxWarmed <= 0 {
		p.maxWarmed = DefaultMaxWarmed
	}
	n := opt.MaxQueue
	if n <= 0 {
		n = DefaultMaxQueue
	}
	p.queue = make(chan queueItem, n)
	p.kickc = make(chan struct{}, 1)
	p.set = make(map[string]struct{})
	p.warmed = make(map[string]warmEntry)
	p.dirty = make(map[string]struct{})
}

func (p *pinner) start(ctx context.Context, svc *Service) {
	ctx, p.cancel = context.WithCancel(ctx)
	p.svc = svc
	for _, r := range svc.Roots() { // the first pass after a restart
		p.kick(r)
	}
	p.wg.Add(2)
	go func() { defer p.wg.Done(); p.scanLoop(ctx) }()
	go func() { defer p.wg.Done(); p.worker(ctx) }()
}

func (p *pinner) stop() {
	if p.cancel != nil {
		p.cancel()
	}
	p.wg.Wait()
}

// kick asks for a pass over one pinned root soon.
func (p *pinner) kick(root string) {
	p.mu.Lock()
	p.dirty[root] = struct{}{}
	p.mu.Unlock()
	select {
	case p.kickc <- struct{}{}:
	default:
	}
}

func (p *pinner) takeDirty() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]string, 0, len(p.dirty))
	for r := range p.dirty {
		out = append(out, r)
	}
	p.dirty = make(map[string]struct{})
	return out
}

// NotifyChange tells the pinner that Drive changed path (a remote change
// seen by the poll, or a local write). If it lies in a pinned folder, that
// folder is revisited after the debounce. It is cheap, never blocks and is
// safe to call from any goroutine; a path outside every pin does nothing.
func (s *Service) NotifyChange(path string) {
	if st := s.PinState(path); st.Kind != NotPinned {
		s.pn.kick(st.Root)
	}
}

// Queued reports whether the file is waiting in the pinner's queue or being
// read by it: the source of the status item's transfer "download_queued".
// Folders are never queued; a client that needs "something below is queued"
// asks per file.
func (s *Service) Queued(path string) bool {
	s.pn.mu.Lock()
	defer s.pn.mu.Unlock()
	_, ok := s.pn.set[path]
	return ok
}

// QueueLen is the number of files waiting or being read.
func (s *Service) QueueLen() int {
	s.pn.mu.Lock()
	defer s.pn.mu.Unlock()
	return len(s.pn.set)
}

func (p *pinner) scanLoop(ctx context.Context) {
	tick := time.NewTicker(p.interval)
	defer tick.Stop()
	for {
		var roots []string
		full := false
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			roots, full = p.svc.Roots(), true
		case <-p.kickc:
			select {
			case <-time.After(p.debounce):
			case <-ctx.Done():
				return
			}
			roots = p.takeDirty()
		}
		if len(roots) > 0 {
			p.pass(ctx, roots, full)
		}
	}
}

// pass visits roots. After a complete pass over every root, fingerprints of
// files not seen any more are forgotten.
func (p *pinner) pass(ctx context.Context, roots []string, full bool) {
	p.mu.Lock()
	p.gen++
	gen, last := p.gen, p.lastPass
	p.lastPass = time.Now()
	p.mu.Unlock()
	sizes := make(map[string]int64, len(roots))
	complete := true
	for _, r := range roots {
		if ctx.Err() != nil {
			return
		}
		if p.svc.PinState(r).Kind != PinnedSelf {
			continue
		}
		total, err := p.visitRoot(ctx, r, gen, last)
		if err != nil {
			complete = false
			if ctx.Err() == nil {
				p.svc.log.Warn("pinner pass failed", "op", "pin", "path", r, "error", err)
			}
			continue
		}
		sizes[r] = total
	}
	p.svc.updateBytes(sizes)
	if full && complete {
		p.prune(gen)
	}
}

// visitRoot walks one pinned root and returns its size.
func (p *pinner) visitRoot(ctx context.Context, root string, gen uint32, last time.Time) (int64, error) {
	var total int64
	err := walkFiles(ctx, p.svc.opt.FS, root, func(path string, e Entry) error {
		total += e.Size
		fp := warmEntry{size: e.Size, mtime: e.ModTime.UnixNano(), gen: gen}
		if p.needsRead(path, fp, e.ModTime.After(last)) {
			return p.enqueue(ctx, queueItem{path: path, entry: fp})
		}
		if err := p.svc.opt.FS.ReadFile(ctx, path, 1); err != nil && ctx.Err() == nil {
			p.svc.log.Debug("pinner touch failed", "op", "pin", "path", path, "error", err)
		}
		return nil
	})
	return total, err
}

// needsRead decides between a full read and a one-byte touch. A known,
// unchanged file is touched. An unknown file is read fully, except when the
// fingerprint table is full and the file is older than the previous pass
// (then it can only be touched, which keeps the table bounded).
func (p *pinner) needsRead(path string, fp warmEntry, newer bool) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	w, known := p.warmed[path]
	if known && w.size == fp.size && w.mtime == fp.mtime {
		w.gen = fp.gen
		p.warmed[path] = w
		return false
	}
	if known {
		return true
	}
	return len(p.warmed) < p.maxWarmed || newer
}

// enqueue adds a file to the queue, blocking while it is full.
func (p *pinner) enqueue(ctx context.Context, it queueItem) error {
	p.mu.Lock()
	if _, dup := p.set[it.path]; dup {
		p.mu.Unlock()
		return nil
	}
	p.set[it.path] = struct{}{}
	p.mu.Unlock()
	select {
	case p.queue <- it:
		p.svc.emit(it.path, false)
		return nil
	case <-ctx.Done():
		p.mu.Lock()
		delete(p.set, it.path)
		p.mu.Unlock()
		return ctx.Err()
	}
}

func (p *pinner) worker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case it := <-p.queue:
			p.read(ctx, it)
		}
	}
}

// read reads one queued file fully, unless it was unpinned meanwhile.
func (p *pinner) read(ctx context.Context, it queueItem) {
	var err error
	if p.svc.PinState(it.path).Kind != NotPinned {
		err = p.svc.opt.FS.ReadFile(ctx, it.path, -1)
	}
	p.mu.Lock()
	delete(p.set, it.path)
	if err == nil {
		if _, known := p.warmed[it.path]; known || len(p.warmed) < p.maxWarmed {
			it.entry.gen = p.gen
			p.warmed[it.path] = it.entry
		}
	}
	p.mu.Unlock()
	if err != nil && ctx.Err() == nil {
		p.svc.log.Warn("pinner read failed", "op", "pin", "path", it.path, "error", err)
	}
	p.svc.emit(it.path, false)
}

func (p *pinner) prune(gen uint32) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, w := range p.warmed {
		if w.gen < gen {
			delete(p.warmed, k)
		}
	}
}

// updateBytes records the sizes seen by a pass, persisting once and only if
// one changed. A root unpinned meanwhile is ignored.
func (s *Service) updateBytes(sizes map[string]int64) {
	if len(sizes) == 0 {
		return
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.RLock()
	work := copyRoots(s.roots)
	s.mu.RUnlock()
	changed := false
	for r, n := range sizes {
		if old, ok := work[r]; ok && old != n {
			work[r], changed = n, true
		}
	}
	if !changed {
		return
	}
	if err := s.commit(work); err != nil {
		s.log.Warn("pin sizes not saved", "op", "pin", "error", err)
	}
}
