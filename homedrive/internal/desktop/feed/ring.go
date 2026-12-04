package feed

import (
	"path"
	"strings"
	"sync"
)

// Kind says what a Record invalidates (design 6.6.4).
type Kind string

// The four record kinds.
const (
	// KindItem: path may have changed; refetch it.
	KindItem Kind = "item"
	// KindSubtree: everything under path may have changed.
	KindSubtree Kind = "subtree"
	// KindCache: residency may have changed anywhere; refetch live items.
	KindCache Kind = "cache"
	// KindMount: refetch /v1/mount.
	KindMount Kind = "mount"
)

// Ring and response caps (design 6.6.4, 6.6.2).
const (
	// MaxRecords is the ring capacity in records.
	MaxRecords = 1024
	// MaxPathBytes is the ring capacity in bytes of paths.
	MaxPathBytes = 256 << 10
	// MaxResponseRecords bounds one /v1/changes response.
	MaxResponseRecords = 512
)

// Record is one change. Path is relative to the mount root with forward
// slashes, and empty for KindCache and KindMount (and for a KindSubtree of
// the whole mount).
type Record struct {
	Seq  uint64 `json:"seq"`
	Path string `json:"path"`
	Kind Kind   `json:"kind"`
}

// ChangeRing keeps the most recent records: at most MaxRecords records or
// MaxPathBytes bytes of paths, whichever is reached first. seq grows by 1
// per record for the life of the process (one epoch).
type ChangeRing struct {
	mu       sync.Mutex
	buf      [MaxRecords]Record
	head, n  int    // index of the oldest record, count kept
	bytes    int    // sum of len(Path) over kept records
	last     uint64 // seq of the newest record (0: none yet)
	dropped  uint64 // seq of the newest record that was evicted (0: none)
	overflow uint64 // number of evicted records
}

// Push appends a record and returns its seq. It evicts the oldest records
// until the caps hold again.
func (r *ChangeRing) Push(p string, k Kind) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	for r.n > 0 && (r.n == MaxRecords || r.bytes+len(p) > MaxPathBytes) {
		old := r.buf[r.head]
		r.buf[r.head] = Record{} // release the path string
		r.head = (r.head + 1) % MaxRecords
		r.n--
		r.bytes -= len(old.Path)
		r.dropped = old.Seq
		r.overflow++
	}
	r.last++
	r.buf[(r.head+r.n)%MaxRecords] = Record{Seq: r.last, Path: p, Kind: k}
	r.n++
	r.bytes += len(p)
	return r.last
}

// Seq is the seq of the newest record, 0 before the first.
func (r *ChangeRing) Seq() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.last
}

// Overflow counts the records evicted so far.
func (r *ChangeRing) Overflow() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.overflow
}

// Len is the number of records kept.
func (r *ChangeRing) Len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.n
}

// Since returns up to max records with seq > since, oldest first. resync is
// true (and recs empty) when since is older than the oldest kept record, that
// is, a record the caller never saw was evicted, or when since is ahead of
// the ring (a cursor from another epoch).
func (r *ChangeRing) Since(since uint64, max int) (recs []Record, resync bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if since > r.last || since < r.dropped {
		return nil, true
	}
	avail := int(r.last - since)
	want := min(avail, max)
	if want == 0 {
		return nil, false
	}
	recs = make([]Record, 0, want)
	first := r.n - avail // index, from head, of the record with seq since+1
	for i := 0; i < want; i++ {
		recs = append(recs, r.buf[(r.head+first+i)%MaxRecords])
	}
	return recs, false
}

// cleanPath normalises a path to the feed's form: slash-separated, relative
// to the mount, no leading slash, "" for the root.
func cleanPath(p string) string {
	p = strings.TrimLeft(p, "/")
	if p == "" {
		return ""
	}
	p = path.Clean(p)
	if p == "." {
		return ""
	}
	return p
}
