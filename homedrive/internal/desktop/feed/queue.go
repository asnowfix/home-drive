package feed

import (
	"context"
	"errors"
)

// ErrQueueShape is returned by a QueueSource when the VFS queue entries no
// longer have the expected fields. The feed then stops advertising the upload
// features until a snapshot succeeds.
var ErrQueueShape = errors.New("feed: unexpected upload queue entry shape")

// MaxQueueEntries bounds the upload-queue snapshot (design 6.7). Beyond it,
// paths missing from the snapshot have no transfer state; the counts of
// /v1/mount stay exact because they come from VFS.Stats().
const MaxQueueEntries = 10000

// QueueEntry is one file in the VFS write-back queue.
type QueueEntry struct {
	// Name is the path relative to the mount root.
	Name string
	Size int64
	// Tries counts the upload attempts started so far.
	Tries int
	// Uploading is true while a transfer runs.
	Uploading bool
}

// Retrying is the upload_retrying condition of design 6.7: an attempt has
// started and none is running now. A successful upload leaves the queue.
func (e QueueEntry) Retrying() bool { return e.Tries >= 1 && !e.Uploading }

// QueueSource reads the VFS upload queue in process. Package desktop
// implements it over the vfs/queue rc call.
type QueueSource interface {
	// Queue returns at most limit entries (uploading ones first) and the
	// total number of queued files.
	Queue(ctx context.Context, limit int) (entries []QueueEntry, total int, err error)
}

// Snapshot is an immutable copy of the upload queue taken by the ticker.
// The zero value and a nil *Snapshot are empty. Lookup is safe for
// concurrent use.
type Snapshot struct {
	entries  map[string]QueueEntry
	total    int
	retrying int
}

// Lookup returns the entry for a mount-relative path.
func (s *Snapshot) Lookup(path string) (QueueEntry, bool) {
	if s == nil {
		return QueueEntry{}, false
	}
	e, ok := s.entries[cleanPath(path)]
	return e, ok
}

// TransferOf answers the transfer and upload_retrying questions of #221 for
// one mount-relative path. A nil snapshot answers "nothing" for every path:
// callers that must tell unknown from empty check for nil first.
func (s *Snapshot) TransferOf(path string) Transfer {
	e, ok := s.Lookup(path)
	switch {
	case !ok:
		return Transfer{}
	case e.Uploading:
		return Transfer{State: TransferUploading, Tries: e.Tries}
	default:
		return Transfer{State: TransferQueued, Tries: e.Tries, Retrying: e.Retrying()}
	}
}

// NewSnapshot builds a snapshot from entries and the reported total.
func NewSnapshot(entries []QueueEntry, total int) *Snapshot { return newSnapshot(entries, total) }

// Len is the number of entries kept (at most MaxQueueEntries).
func (s *Snapshot) Len() int {
	if s == nil {
		return 0
	}
	return len(s.entries)
}

// Total is the queue length the VFS reported, which may exceed Len.
func (s *Snapshot) Total() int {
	if s == nil {
		return 0
	}
	return s.total
}

// Truncated is true when the queue was longer than the snapshot cap.
func (s *Snapshot) Truncated() bool { return s != nil && s.total > len(s.entries) }

// Retrying counts the entries in the upload_retrying condition.
func (s *Snapshot) Retrying() int {
	if s == nil {
		return 0
	}
	return s.retrying
}

func newSnapshot(entries []QueueEntry, total int) *Snapshot {
	s := &Snapshot{entries: make(map[string]QueueEntry, len(entries)), total: total}
	for _, e := range entries {
		e.Name = cleanPath(e.Name)
		s.entries[e.Name] = e
		if e.Retrying() {
			s.retrying++
		}
	}
	return s
}

// diffSnapshots calls emit for every path whose queue state differs between
// old and next: added, removed, or changed uploading/tries.
func diffSnapshots(old, next *Snapshot, emit func(path string)) {
	for name, e := range next.entriesOrNil() {
		if o, ok := old.entriesOrNil()[name]; !ok || o.Uploading != e.Uploading || o.Tries != e.Tries {
			emit(name)
		}
	}
	for name := range old.entriesOrNil() {
		if _, ok := next.entriesOrNil()[name]; !ok {
			emit(name)
		}
	}
}

func (s *Snapshot) entriesOrNil() map[string]QueueEntry {
	if s == nil {
		return nil
	}
	return s.entries
}

// TransferState is the transfer field of a /v1/status item (design 6.6.2).
type TransferState string

// Upload transfer states. The empty string means nothing in flight (null).
const (
	TransferNone      TransferState = ""
	TransferUploading TransferState = "uploading"
	TransferQueued    TransferState = "upload_queued"
)

// Transfer is what the snapshot says about one path, for #221.
type Transfer struct {
	// State is uploading, upload_queued, or empty when the path is not in
	// the snapshot.
	State TransferState
	// Tries is the number of upload attempts started; 0 when not queued.
	Tries int
	// Retrying is true when the path has an upload_retrying issue:
	// Tries >= 1 and no transfer running.
	Retrying bool
}
