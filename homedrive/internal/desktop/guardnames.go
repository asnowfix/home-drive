package desktop

import (
	"container/list"
	"path"
	"strings"
	"sync"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
)

// Bounds of listedDirs (design desktop-guardfs.md section 5.10). The names are
// stored as lowercase strings of at most maxNameLen bytes, so the worst case
// is maxListedNames x (maxNameLen + about 50 bytes of header and map slot),
// about 2.5 MB; ordinary names are 20 to 40 bytes, which is under 0.7 MB.
const (
	maxListedDirs  = 32   // folders held at once (least recently used goes first)
	maxDirNames    = 2048 // a larger folder is not held: moves into it ask Drive
	maxListedNames = 8192 // names held across all folders
	maxNameLen     = 255  // a longer name is not held (its folder is not either)
)

// listedDirs remembers, for the folders GuardFs listed recently, which names
// they held. A name absent from a fresh record is free in that folder, so the
// lookup of a move's destination (rclone's NewObject(newPath), which costs a
// Drive request) can be answered without Drive (guardfree.go).
//
// The record is only a hint and every doubt drops it: any change reported for
// the folder, any write GuardFs makes into it (reserve before the call, drop
// when the call fails), an overflow of a bound. epoch counts those events so a
// listing that was running while one happened is not stored.
//
// The zero value is not usable; a nil *listedDirs is, and records nothing.
type listedDirs struct {
	clock  remoteClock
	maxAge time.Duration

	mu    sync.Mutex
	epoch uint64
	dirs  map[string]*listedDir
	lru   *list.List // of *listedDir, most recently used first
	total int        // names held, over all folders
}

type listedDir struct {
	dir   string
	at    time.Time // when the listing started
	names map[string]struct{}
	el    *list.Element
}

func newListedDirs(clock remoteClock, maxAge time.Duration) *listedDirs {
	return &listedDirs{clock: clock, maxAge: maxAge, dirs: map[string]*listedDir{}, lru: list.New()}
}

// begin is called before a listing starts: it returns the epoch and the time
// the listing is dated with (its start, so a change during it is after it).
func (l *listedDirs) begin() (epoch uint64, at time.Time) {
	if l == nil {
		return 0, time.Time{}
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.epoch, l.clock.Now()
}

// store records the names of dir, unless something changed since begin or a
// bound is exceeded. The names must already be lowercase blockedNames.
func (l *listedDirs) store(dir string, epoch uint64, at time.Time, names []string) {
	if l == nil || len(names) > maxDirNames {
		return
	}
	set := make(map[string]struct{}, len(names))
	for _, n := range names {
		if len(n) > maxNameLen {
			return
		}
		set[n] = struct{}{}
	}
	if len(set) > maxDirNames {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if epoch != l.epoch {
		return
	}
	l.delLocked(dir)
	for l.lru.Len() >= maxListedDirs || (l.total+len(set) > maxListedNames && l.lru.Len() > 0) {
		l.delLocked(l.lru.Back().Value.(*listedDir).dir)
	}
	d := &listedDir{dir: dir, at: at, names: set}
	d.el = l.lru.PushFront(d)
	l.dirs[dir] = d
	l.total += len(set)
}

// freeIn reports whether none of names (lowercase blockedNames of the name
// asked about) is held for dir, and returns when the listing was taken. ok is
// false when there is no fresh record.
func (l *listedDirs) freeIn(dir string, names []string) (at time.Time, ok bool) {
	if l == nil {
		return time.Time{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	d := l.dirs[dir]
	if d == nil {
		return time.Time{}, false
	}
	if l.clock.Now().Sub(d.at) > l.maxAge {
		l.delLocked(dir)
		return time.Time{}, false
	}
	for _, n := range names {
		if _, taken := d.names[n]; taken {
			return time.Time{}, false
		}
	}
	l.lru.MoveToFront(d.el)
	return d.at, true
}

// reserve notes that GuardFs is about to create name (lowercase) in dir.
func (l *listedDirs) reserve(dir string, names []string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.epoch++
	d := l.dirs[dir]
	if d == nil {
		return
	}
	for _, n := range names {
		if _, ok := d.names[n]; ok {
			continue
		}
		if len(n) > maxNameLen || len(d.names) >= maxDirNames || l.total >= maxListedNames {
			l.delLocked(dir) // no room to be exact: no record
			return
		}
		d.names[n] = struct{}{}
		l.total++
	}
}

// drop forgets dir.
func (l *listedDirs) drop(dir string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.epoch++
	l.delLocked(dir)
}

// dropTree forgets dir and every folder below it.
func (l *listedDirs) dropTree(dir string) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.epoch++
	l.dropTreeLocked(dir)
}

// dropAll forgets everything.
func (l *listedDirs) dropAll() {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.epoch++
	l.dropTreeLocked("")
}

// changed handles a change the Drive poll (or an injection) reported at p: the
// folder holding p changed, and if p is a folder so did everything below it.
func (l *listedDirs) changed(p string, typ rclonefs.EntryType) {
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.epoch++
	dir, _ := splitPath(p)
	l.delLocked(dir)
	if typ == rclonefs.EntryDirectory || p == "" {
		l.dropTreeLocked(p)
	}
}

func (l *listedDirs) dropTreeLocked(dir string) {
	if dir == "" {
		l.dirs, l.total = map[string]*listedDir{}, 0
		l.lru.Init()
		return
	}
	for k := range l.dirs {
		if k == dir || strings.HasPrefix(k, dir+"/") {
			l.delLocked(k)
		}
	}
}

func (l *listedDirs) delLocked(dir string) {
	if d := l.dirs[dir]; d != nil {
		l.lru.Remove(d.el)
		l.total -= len(d.names)
		delete(l.dirs, dir)
	}
}

// splitPath splits a remote path into its folder ("" for the root) and name.
func splitPath(p string) (dir, name string) {
	dir, name = path.Split(p)
	return strings.TrimSuffix(dir, "/"), name
}

// blockedNames returns the lowercase names that make name taken, or that name
// makes taken (Drive allows two files with one name and rclone's lookup is by
// name, so a collision under any of these is a doubt): the name itself; for a
// Google file shown as "<stem><suffix>", its Drive name "<stem>.link.html"
// and the stem (the native Google file keeps the stem as its name); for a
// Drive link export name "<stem>.link.html", the stem. Names are compared in
// lower case, which only ever adds doubt.
func blockedNames(name string) []string {
	out := []string{strings.ToLower(name)}
	if s := reservedSuffix(name); s != "" {
		out = append(out, strings.ToLower(driveName(name, s)), strings.ToLower(strings.TrimSuffix(name, s)))
	}
	if strings.HasSuffix(name, linkExt) {
		out = append(out, strings.ToLower(strings.TrimSuffix(name, linkExt)))
	}
	return out
}
