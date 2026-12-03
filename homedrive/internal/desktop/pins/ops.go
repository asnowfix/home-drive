package pins

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync/atomic"
)

// Result is the outcome of a successful Pin or Unpin.
type Result struct {
	// Paths echoes the request, cleaned, in request order. For Pin it
	// includes paths that were already pinned (themselves or through an
	// ancestor).
	Paths []string
	// PinnedBytes and LimitBytes are the totals after the operation.
	PinnedBytes int64
	LimitBytes  int64
}

// cleanBatch validates a request: 1 to MaxBatch paths, each clean. Duplicates
// are dropped, the request order is kept.
func cleanBatch(paths []string) ([]string, error) {
	if len(paths) == 0 {
		return nil, fmt.Errorf("%w: no paths", ErrInvalidPath)
	}
	out := make([]string, 0, len(paths))
	seen := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		c, err := CleanPath(p)
		if err != nil {
			return nil, &PathError{Path: p, Err: err}
		}
		if _, dup := seen[c]; !dup {
			seen[c] = struct{}{}
			out = append(out, c)
		}
	}
	return out, nil
}

// Pin pins the mount-relative paths, all or nothing (design 6.6.2).
//
//   - A folder that contains pinned items absorbs them: the inner pins go
//     and the 80% check counts the bytes once.
//   - A path inside a pinned folder (or already pinned) is a no-op success.
//   - A pin whose bytes would push the pinned total above LimitBytes fails
//     with *LimitError; more than MaxRoots roots fails with ErrTooManyPins.
//   - Sizing a folder lists it under the sizing deadline: ErrSizingTimeout
//     past it, ErrDriveUnreachable when a listing fails, a *PathError
//     wrapping ErrNotExist for a missing path. Nothing is pinned then.
func (s *Service) Pin(ctx context.Context, paths []string) (Result, error) {
	req, err := cleanBatch(paths)
	if err != nil {
		return Result{}, err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	parent := ctx
	ctx, finish := s.sizingContext(parent)
	defer finish()

	s.mu.RLock()
	work := copyRoots(s.roots)
	s.mu.RUnlock()

	// Shallow paths first, so a folder and a path inside it in one request
	// give the same result in either order.
	order := append([]string(nil), req...)
	sort.SliceStable(order, func(i, j int) bool { return depth(order[i]) < depth(order[j]) })
	var added []string
	for _, p := range order {
		if lookup(work, p).Kind != NotPinned {
			continue
		}
		if err := s.addRoot(ctx, parent, work, p, finish); err != nil {
			return Result{}, err
		}
		added = append(added, p)
	}
	if len(added) > 0 {
		if err := s.commit(work); err != nil {
			return Result{}, err
		}
		for _, p := range added {
			s.emit(p, true)
			s.pn.kick(p)
		}
		s.log.Info("pinned", "op", "pin", "count", len(added), "pinned_bytes", sumBytes(work))
	}
	return Result{Paths: req, PinnedBytes: sumBytes(work), LimitBytes: s.LimitBytes()}, nil
}

// addRoot sizes p and adds it to work, absorbing the roots below it.
func (s *Service) addRoot(ctx, parent context.Context, work map[string]int64, p string, finish func() bool) error {
	size, err := s.measure(ctx, p)
	if err != nil {
		return s.mapSizingErr(parent, p, err, finish)
	}
	var absorbed []string
	total := sumBytes(work)
	for q, b := range work {
		if isUnder(q, p) {
			absorbed = append(absorbed, q)
			total -= b
		}
	}
	after := total + size
	if limit := s.LimitBytes(); after > limit {
		return &LimitError{Path: p, ItemBytes: size, PinnedAfter: after, LimitBytes: limit, CapBytes: s.opt.CapBytes}
	}
	if len(work)-len(absorbed)+1 > MaxRoots {
		return fmt.Errorf("%w: at most %d", ErrTooManyPins, MaxRoots)
	}
	for _, q := range absorbed {
		delete(work, q)
	}
	work[p] = size
	return nil
}

// Unpin removes the pins of the mount-relative paths, all or nothing. A path
// that is only pinned through an ancestor fails with *AncestorError, a path
// that is not pinned at all with *NotPinnedError.
func (s *Service) Unpin(_ context.Context, paths []string) (Result, error) {
	req, err := cleanBatch(paths)
	if err != nil {
		return Result{}, err
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	s.mu.RLock()
	work := copyRoots(s.roots)
	s.mu.RUnlock()
	for _, p := range req {
		switch st := lookup(work, p); st.Kind {
		case NotPinned:
			return Result{}, &NotPinnedError{Path: p}
		case PinnedInherited:
			return Result{}, &AncestorError{Path: p, Ancestor: st.Root}
		}
	}
	for _, p := range req {
		delete(work, p)
	}
	if err := s.commit(work); err != nil {
		return Result{}, err
	}
	for _, p := range req {
		s.emit(p, true)
	}
	s.log.Info("unpinned", "op", "unpin", "count", len(req), "pinned_bytes", sumBytes(work))
	return Result{Paths: req, PinnedBytes: sumBytes(work), LimitBytes: s.LimitBytes()}, nil
}

// sizingContext derives the context of one pin request, cancelled when the
// sizing deadline (the injectable clock) fires. finish releases it and
// reports whether the deadline fired.
func (s *Service) sizingContext(parent context.Context) (context.Context, func() bool) {
	ctx, cancel := context.WithCancel(parent)
	var fired atomic.Bool
	timer := s.opt.After(s.opt.SizingTimeout)
	done := make(chan struct{})
	go func() {
		defer close(done)
		select {
		case <-timer:
			fired.Store(true)
			cancel()
		case <-ctx.Done():
		}
	}()
	return ctx, func() bool {
		cancel()
		<-done
		return fired.Load()
	}
}

// measure returns the bytes of a file, or the sum of the sizes of the files
// below a folder.
func (s *Service) measure(ctx context.Context, p string) (int64, error) {
	st, err := s.opt.FS.Stat(ctx, p)
	if err != nil {
		return 0, err
	}
	if !st.IsDir {
		return st.Size, nil
	}
	var total int64
	err = walkFiles(ctx, s.opt.FS, p, func(_ string, e Entry) error {
		total += e.Size
		return nil
	})
	return total, err
}

// mapSizingErr turns an FS error into the error of the pin contract.
func (s *Service) mapSizingErr(parent context.Context, p string, err error, finish func() bool) error {
	if errors.Is(err, ErrNotExist) {
		return &PathError{Path: p, Err: ErrNotExist}
	}
	switch fired := finish(); {
	case fired:
		return fmt.Errorf("%w: %q", ErrSizingTimeout, p)
	case parent.Err() != nil:
		return fmt.Errorf("%w: %w", ErrStopped, parent.Err())
	}
	return fmt.Errorf("%w: %v", ErrDriveUnreachable, err)
}
