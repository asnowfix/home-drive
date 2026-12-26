package pins

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// Defaults of Options.
const (
	// DefaultSizingTimeout is the 20 s deadline of a pin request (Q10).
	DefaultSizingTimeout = 20 * time.Second
	// DefaultInterval is how often the pinner revisits every pinned folder.
	// desktop-mode.md section 8.2 says "after each cache-clean tick" (10 s
	// by default). A pass costs one directory listing per folder (VFS dir
	// cache) and one small metadata read per file, so one minute is cheap;
	// changes under a pinned folder trigger an immediate pass of that
	// folder (Service.NotifyChange).
	DefaultInterval = time.Minute
	// DefaultDebounce coalesces bursts of changes before a folder pass.
	DefaultDebounce = 2 * time.Second
	// DefaultSaveGap is the least time between two rewrites of pins.json for
	// size refreshes alone (pin and unpin always write at once).
	DefaultSaveGap = 30 * time.Second
	// DefaultMaxQueue bounds the files waiting to be read fully.
	DefaultMaxQueue = 512
	// DefaultStopTimeout bounds how long Stop waits for the pinner.
	DefaultStopTimeout = 2 * time.Second
	// The 80% rule: pinned bytes may use at most 4/5 of the cache cap.
	limitNum, limitDen = 4, 5
)

// Options configure a Service. FS is required.
type Options struct {
	// Dir is the state directory holding pins.json; "" keeps pins in memory
	// only (tests).
	Dir string
	FS  FS
	// CapBytes is the effective VFS cache cap; the pin limit is
	// floor(0.8 * CapBytes).
	CapBytes int64
	Log      *slog.Logger
	// OnChange may also be set later with SetOnChange.
	OnChange func(path string, subtree bool)

	// SizingTimeout (0: 20 s) and After (nil: time.After) form the
	// injectable clock of the sizing deadline.
	SizingTimeout time.Duration
	After         func(time.Duration) <-chan time.Time
	// Interval (0: 1 min), Debounce (0: 2 s), MaxQueue (0: 512) and
	// StopTimeout (0: 2 s) tune the pinner.
	Interval    time.Duration
	Debounce    time.Duration
	MaxQueue    int
	StopTimeout time.Duration
	// SaveGap (0: 30 s) limits how often size refreshes rewrite pins.json.
	SaveGap time.Duration
	// RecentFor (0: 15 s) is how long a file read fully is left alone.
	RecentFor time.Duration
	// Probe reports what the VFS cache holds of a file; nil means unknown
	// for every file, and the pinner then reads only new or changed files.
	Probe CacheProbe
}

// Kind is the pin state of a path.
type Kind int

// The pin states of the status item (6.6.2): "pin" is null, "self" or
// "inherited".
const (
	NotPinned Kind = iota
	PinnedSelf
	PinnedInherited
)

// String returns the status-item value: "", "self" or "inherited".
func (k Kind) String() string {
	switch k {
	case PinnedSelf:
		return "self"
	case PinnedInherited:
		return "inherited"
	}
	return ""
}

// State is the pin state of one path. Root is the pinned ancestor when Kind
// is PinnedInherited (the status item's pin_root) and the path itself when
// PinnedSelf.
type State struct {
	Kind Kind
	Root string
}

// Service owns the pin set, the pin rules and the pinner.
type Service struct {
	opt   Options
	log   *slog.Logger
	store *store

	// opMu serialises Pin, Unpin and the pinner's size updates against each
	// other; mu guards roots and is held only briefly, never across FS calls.
	opMu  sync.Mutex
	mu    sync.RWMutex
	roots map[string]int64 // pinned root -> bytes at last sizing or pass

	// sizesDirty and lastSave (guarded by opMu) track pass-refreshed sizes
	// not yet written to pins.json.
	sizesDirty bool
	lastSave   time.Time

	// beforeApply is a test hook run between sizing and applying a pin.
	beforeApply func(attempt int)

	onChange atomic.Pointer[func(path string, subtree bool)]
	pn       pinner
}

// NewService loads the pin store and returns a Service. Start launches the
// pinner.
func NewService(opt Options) (*Service, error) {
	if opt.FS == nil {
		return nil, errors.New("pins: Options.FS is required")
	}
	if opt.Log == nil {
		opt.Log = slog.Default()
	}
	if opt.SizingTimeout <= 0 {
		opt.SizingTimeout = DefaultSizingTimeout
	}
	if opt.After == nil {
		opt.After = time.After
	}
	s := &Service{opt: opt, log: opt.Log, store: newStore(opt.Dir)}
	roots, err := s.store.load(s.log)
	if err != nil {
		return nil, err
	}
	s.roots = roots
	if opt.OnChange != nil {
		s.SetOnChange(opt.OnChange)
	}
	s.pn.init(opt)
	return s, nil
}

// SetOnChange sets the change hook (nil clears it). It is called after a
// pin or unpin is committed, with subtree true for a folder (the whole
// subtree changed state) and false for a file, and for single files when
// they enter or leave the download queue. It may be called from any
// goroutine, must not block and must not call back into the Service.
func (s *Service) SetOnChange(fn func(path string, subtree bool)) {
	if fn == nil {
		s.onChange.Store(nil)
		return
	}
	s.onChange.Store(&fn)
}

func (s *Service) emit(path string, subtree bool) {
	if fn := s.onChange.Load(); fn != nil {
		(*fn)(path, subtree)
	}
}

// LimitBytes is floor(0.8 * cap).
func (s *Service) LimitBytes() int64 { return s.opt.CapBytes * limitNum / limitDen }

// PinnedBytes is the sum of the sizes of the pinned roots.
func (s *Service) PinnedBytes() int64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return sumBytes(s.roots)
}

// Roots returns the pinned roots, sorted.
func (s *Service) Roots() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, 0, len(s.roots))
	for p := range s.roots {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// RootSize is one pinned root and the size recorded when it was pinned.
type RootSize struct {
	Path  string `json:"path"`
	Bytes int64  `json:"bytes"`
}

// RootSizes returns the pinned roots with their sizes, sorted by path.
func (s *Service) RootSizes() []RootSize {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]RootSize, 0, len(s.roots))
	for p, n := range s.roots {
		out = append(out, RootSize{Path: p, Bytes: n})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// PinState reports whether the mount-relative path is pinned itself, pinned
// through an ancestor, or not pinned. The lookup walks at most MaxDepth
// ancestors in memory. An invalid path is not pinned.
func (s *Service) PinState(path string) State {
	p, err := CleanPath(path)
	if err != nil {
		return State{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return lookup(s.roots, p)
}

// lookup finds the pin state of a clean path in a root set.
func lookup(roots map[string]int64, p string) State {
	if _, ok := roots[p]; ok {
		return State{Kind: PinnedSelf, Root: p}
	}
	for q := parentOf(p); q != ""; q = parentOf(q) {
		if _, ok := roots[q]; ok {
			return State{Kind: PinnedInherited, Root: q}
		}
	}
	return State{}
}

func sumBytes(roots map[string]int64) int64 {
	var n int64
	for _, b := range roots {
		n += b
	}
	return n
}

func copyRoots(m map[string]int64) map[string]int64 {
	out := make(map[string]int64, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// commit persists next and, only if that succeeded, makes it the pin set.
func (s *Service) commit(next map[string]int64) error {
	if err := s.store.save(next); err != nil {
		return err
	}
	s.sizesDirty, s.lastSave = false, time.Now()
	s.mu.Lock()
	s.roots = next
	s.mu.Unlock()
	return nil
}

// Start launches the pinner. It runs until ctx is cancelled or Stop.
func (s *Service) Start(ctx context.Context) { s.pn.start(ctx, s) }

// Stop cancels the pinner and waits for it, including a file read in
// progress, so nothing keeps a VFS handle open past the unmount.
func (s *Service) Stop() {
	s.pn.stop()
	s.opMu.Lock()
	defer s.opMu.Unlock()
	if s.sizesDirty {
		s.flushSizes()
	}
}
