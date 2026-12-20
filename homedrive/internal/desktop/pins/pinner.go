package pins

import (
	"context"
	"sync"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/cacheprobe"
)

// CacheProbe tells how much of a file the VFS disk cache holds. It is
// implemented by *cacheprobe.Probe.
type CacheProbe interface {
	Lookup(rel string) cacheprobe.Info
}

// pinner keeps pinned folders warm in the VFS cache (desktop-mode.md 8.2,
// option O1).
//
// A pass walks a pinned folder through the VFS, one directory listing at a
// time, and asks the cache itself (the CacheProbe, one small metadata read
// per file) what is resident. A file that is not fully cached, for any
// reason (never read, evicted, changed remotely, restart), is queued, and a
// single worker reads queued files fully, one after the other. A fully
// cached file is only touched (one byte) when its access time is getting
// old, which keeps LRU eviction taking unpinned items first.
//
// Memory is bounded by the queue (MaxQueue paths), a table of files read in
// the last 15 s (4096 paths at most) and the directory listings of the walk
// in progress; nothing is remembered per file between passes. A
// walk blocks while the queue is full instead of growing it. Idle cost is
// one ticker.
type pinner struct {
	interval, debounce, stopWait, recentFor time.Duration
	probe                                   CacheProbe
	queue                                   chan queueItem
	kickc                                   chan struct{}

	mu       sync.Mutex
	set      map[string]struct{}  // paths in the queue or being read
	recent   map[string]time.Time // files read fully lately, see recentFor
	dirty    map[string]struct{}  // roots to visit after a change or a new pin
	lastPass time.Time

	svc    *Service
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type queueItem struct{ path string }

const (
	// defaultRecentFor is how long a file read fully is not read again. rclone
	// saves a file's ranges to its metadata only when it closes the cache
	// item. homedrive sets --vfs-handle-caching to 0 (#288), so the item
	// closes with the last handle and the probe sees the ranges at once;
	// the 15 s stays as margin (a handle held open by another reader
	// delays the close).
	defaultRecentFor = 15 * time.Second
	// maxRecent bounds the table; beyond it files are simply not recorded.
	maxRecent = 4096
)

func (p *pinner) init(opt Options) {
	p.interval, p.debounce, p.stopWait, p.recentFor = opt.Interval, opt.Debounce, opt.StopTimeout, opt.RecentFor
	p.probe = opt.Probe
	if p.interval <= 0 {
		p.interval = DefaultInterval
	}
	if p.debounce <= 0 {
		p.debounce = DefaultDebounce
	}
	if p.recentFor <= 0 {
		p.recentFor = defaultRecentFor
	}
	if p.stopWait <= 0 {
		p.stopWait = DefaultStopTimeout
	}
	n := opt.MaxQueue
	if n <= 0 {
		n = DefaultMaxQueue
	}
	p.queue = make(chan queueItem, n)
	p.kickc = make(chan struct{}, 1)
	p.set = make(map[string]struct{})
	p.recent = make(map[string]time.Time)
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

// stop cancels the pinner and waits for its goroutines, but at most
// stopWait: the FS contract says calls return promptly once the context
// ends, and a misbehaving one must not delay the unmount.
func (p *pinner) stop() {
	if p.cancel != nil {
		p.cancel()
	}
	done := make(chan struct{})
	go func() { p.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(p.stopWait):
		p.svc.log.Warn("pinner did not stop in time, continuing", "op", "pin", "wait", p.stopWait.String())
	}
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
// seen by the poll, or a local create, upload, copy or move reported by
// GuardFs). If it lies in a pinned folder, that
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
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			roots = p.svc.Roots()
		case <-p.kickc:
			select {
			case <-time.After(p.debounce):
			case <-ctx.Done():
				return
			}
			roots = p.takeDirty()
		}
		if len(roots) > 0 {
			p.pass(ctx, roots)
		}
	}
}

// pass visits roots and records the sizes it saw.
func (p *pinner) pass(ctx context.Context, roots []string) {
	p.mu.Lock()
	last := p.lastPass
	p.lastPass = time.Now()
	p.mu.Unlock()
	sizes := make(map[string]int64, len(roots))
	for _, r := range roots {
		if ctx.Err() != nil {
			return
		}
		if p.svc.PinState(r).Kind != PinnedSelf {
			continue
		}
		total, err := p.visitRoot(ctx, r, last)
		if err != nil {
			if ctx.Err() == nil {
				p.svc.log.Warn("pinner pass failed", "op", "pin", "path", r, "error", err)
			}
			continue
		}
		sizes[r] = total
	}
	p.svc.updateBytes(sizes)
}

// visitRoot walks one pinned root and returns its size.
func (p *pinner) visitRoot(ctx context.Context, root string, last time.Time) (int64, error) {
	var total int64
	err := walkFiles(ctx, p.svc.opt.FS, root, func(path string, e Entry) error {
		total += e.Size
		switch p.decide(path, e, last) {
		case actRead:
			return p.enqueue(ctx, queueItem{path: path})
		case actTouch:
			if err := p.svc.opt.FS.ReadFile(ctx, path, 1); err != nil && ctx.Err() == nil {
				p.svc.log.Debug("pinner touch failed", "op", "pin", "path", path, "error", err)
			}
		}
		return nil
	})
	return total, err
}

type action int

const (
	actNothing action = iota
	actTouch
	actRead
)

// decide chooses what to do with one file from what the cache holds.
//
//   - Fully cached at the current size: touch it when its access time is
//     older than two passes (a fresh one needs nothing).
//   - Not cached, partly cached, or cached at another size: read it fully.
//   - Unknown (no probe, unreadable or torn metadata, a name the probe cannot
//     map): read it fully only if it changed since the previous pass,
//     otherwise touch it. Reading unknown files on every pass would
//     re-read them forever.
func (p *pinner) decide(path string, e Entry, last time.Time) action {
	if p.readLately(path) {
		return actNothing
	}
	var in cacheprobe.Info
	if p.probe != nil {
		in = p.probe.Lookup(path)
	}
	switch in.State {
	case cacheprobe.Full:
		// Only the size is compared. The metadata's ModTime is the time rclone
		// last touched the item, not the remote modification time, so it
		// cannot be compared with the listing. A same-size edit waits for
		// rclone's own fingerprint check on the next open (best effort, as
		// desktop-mode.md section 8.2 accepts).
		if in.Size != e.Size {
			return actRead
		}
		if !in.ATime.IsZero() && time.Since(in.ATime) < 2*p.interval {
			return actNothing
		}
		return actTouch
	case cacheprobe.None, cacheprobe.Partial:
		return actRead
	}
	if e.ModTime.After(last) {
		return actRead
	}
	return actTouch
}

// readLately reports whether the file was read fully within recentFor, and
// forgets expired entries it meets.
func (p *pinner) readLately(path string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	at, ok := p.recent[path]
	if ok && time.Since(at) >= p.recentFor {
		delete(p.recent, path)
		ok = false
	}
	return ok
}

// markRead records a completed full read; expired entries are dropped when
// the table is full.
func (p *pinner) markRead(path string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.recent) >= maxRecent {
		for k, at := range p.recent {
			if time.Since(at) >= p.recentFor {
				delete(p.recent, k)
			}
		}
	}
	if len(p.recent) < maxRecent {
		p.recent[path] = time.Now()
	}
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
	if err == nil {
		p.markRead(it.path)
	}
	p.mu.Lock()
	delete(p.set, it.path)
	p.mu.Unlock()
	if err != nil && ctx.Err() == nil {
		p.svc.log.Warn("pinner read failed", "op", "pin", "path", it.path, "error", err)
	}
	p.svc.emit(it.path, false)
}

// updateBytes records the sizes seen by a pass. The in-memory sizes (what
// PinnedBytes and GET /v1/mount report) follow every pass; pins.json is
// rewritten at most once per SaveGap (an SD card should not see a write
// per downloaded file), and flushed on Stop. A root unpinned meanwhile is
// ignored. A total above the pin limit is logged and kept: a size refresh
// never unpins anything.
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
	if changed {
		s.mu.Lock()
		s.roots = work
		s.sizesDirty = true
		s.mu.Unlock()
		s.warnOverLimit(work)
	}
	if s.sizesDirty && time.Since(s.lastSave) >= s.saveGap() {
		s.flushSizes()
	}
}

// warnOverLimit logs when growth pushed the pinned total over the 80% limit.
// Pins stay; the user decides what to unpin (pinned_bytes and
// pin_limit_bytes in GET /v1/mount show the overrun).
func (s *Service) warnOverLimit(roots map[string]int64) {
	if total, limit := sumBytes(roots), s.LimitBytes(); total > limit {
		s.log.Warn("pinned folders grew past the pin limit; nothing was unpinned",
			"op", "pin", "pinned_bytes", total, "pin_limit_bytes", limit)
	}
}

func (s *Service) saveGap() time.Duration {
	if s.opt.SaveGap > 0 {
		return s.opt.SaveGap
	}
	return DefaultSaveGap
}

// flushSizes persists the current sizes. The caller holds opMu.
func (s *Service) flushSizes() {
	s.mu.RLock()
	cur := copyRoots(s.roots)
	s.mu.RUnlock()
	if err := s.store.save(cur); err != nil {
		s.log.Warn("pin sizes not saved", "op", "pin", "error", err)
		s.lastSave = time.Now() // retry after the gap, not on every pass
		return
	}
	s.sizesDirty, s.lastSave = false, time.Now()
}
