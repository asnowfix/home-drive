// path_lock.go serialises work on one path across the push syncer, the
// Puller and bisync (issue #342). Without it the push's Drive lookup
// (checkRemoteBeforePush) and its upload are separated by a window in which
// the Puller, which only holds bisyncMu.RLock like the push does, can
// download a newer Drive version that the push then overwrites.
//
// Design: a refcounted map of the paths in flight, not a lock per tracked
// file and not a fixed stripe set. An entry exists only while someone holds
// or waits for the path and is deleted when the last reference is released,
// so memory is bounded by the number of concurrent operations (push workers
// plus the single Puller plus bisync, a handful), whatever the tree size on
// a Raspberry Pi 3B+. Unlike striping it has no false sharing: two different
// paths never wait for each other.
//
// Lock order, repo-wide: bisyncMu first, then path locks; never wait on
// bisyncMu while holding a path lock; never hold a path lock across a retry
// backoff sleep (take it per attempt). Several paths are taken in one call,
// sorted and deduplicated, so two multi-path callers cannot deadlock; the
// one nested case (Puller folder-delete sweep: folder, then one descendant
// at a time) also respects lexicographic order, since a descendant sorts
// after its folder.
//
// The lock is not reentrant: resolveConflict never locks, its callers
// (push, pull, bisync) already hold the path.
package syncer

import (
	"slices"
	"sync"
)

// PathLocks is a set of per-path mutexes held only while in use. The zero
// value is not usable; use NewPathLocks.
type PathLocks struct {
	mu      sync.Mutex // guards m and every entry's refs
	m       map[string]*pathLock
	waiters func(path string) // test hook, called before blocking; nil in production
}

type pathLock struct {
	mu   sync.Mutex
	refs int
}

// NewPathLocks returns an empty lock set.
func NewPathLocks() *PathLocks {
	return &PathLocks{m: make(map[string]*pathLock)}
}

// Lock acquires every given path (sorted, deduplicated) and returns the
// function that releases them. A nil receiver is a no-op lock, so zero-value
// structs built by tests keep working.
func (l *PathLocks) Lock(paths ...string) (unlock func()) {
	if l == nil {
		return func() {}
	}
	sorted := slices.Clone(paths)
	slices.Sort(sorted)
	sorted = slices.Compact(sorted)

	held := make([]*pathLock, 0, len(sorted))
	keys := make([]string, 0, len(sorted))
	for _, p := range sorted {
		l.mu.Lock()
		e := l.m[p]
		if e == nil {
			e = &pathLock{}
			l.m[p] = e
		}
		e.refs++
		l.mu.Unlock()
		if l.waiters != nil {
			l.waiters(p)
		}
		e.mu.Lock()
		held = append(held, e)
		keys = append(keys, p)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			for i := len(held) - 1; i >= 0; i-- {
				held[i].mu.Unlock()
				l.mu.Lock()
				held[i].refs--
				if held[i].refs == 0 {
					delete(l.m, keys[i])
				}
				l.mu.Unlock()
			}
		})
	}
}

// Len returns the number of paths currently held or waited for.
func (l *PathLocks) Len() int {
	if l == nil {
		return 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.m)
}

// keptLock runs retry attempts under the path lock, one acquisition per
// attempt (so no lock is held across a backoff sleep), and keeps the lock of
// the successful attempt until Release, so the caller can write the journal
// before anyone else touches the path. Not safe for concurrent use.
type keptLock struct{ release func() }

// attempt takes the paths, runs fn and releases them if fn failed.
func (k *keptLock) attempt(l *PathLocks, fn func() error, paths ...string) error {
	unlock := l.Lock(paths...)
	if err := fn(); err != nil {
		unlock()
		return err
	}
	k.release = unlock
	return nil
}

// Release drops the lock kept by a successful attempt, if any.
func (k *keptLock) Release() {
	if k.release != nil {
		k.release()
		k.release = nil
	}
}
