package feed

import (
	"context"
	"errors"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
)

// Activity ticker constants (design 6.6.4).
const (
	// TickInterval is the period of the ticker while a client is present.
	TickInterval = 2 * time.Second
	// ActivityWindow keeps the ticker alive after the last Touch.
	ActivityWindow = 60 * time.Second
	// slowEmitInterval limits the cache record and the cache-bytes mount
	// record.
	slowEmitInterval = 10 * time.Second
	// bigQueueInterval is the snapshot period while the queue exceeds
	// MaxQueueEntries, because rclone builds and sorts the whole queue on
	// every call.
	bigQueueInterval = 10 * time.Second
)

// tickState is what the ticker remembers between ticks. Only the tick
// goroutine uses it; ticks never overlap.
type tickState struct {
	have      bool
	stats     control.CacheStats
	state     control.State
	lastCache time.Time
	lastMount time.Time
	wantCache bool // a cache drop is waiting for the 10 s limit
	wantMount bool // a cache-bytes change is waiting for the 10 s limit
	nextSnap  time.Time
}

// Touch records client activity and starts the ticker if it is idle. #221
// calls it on every /v1/status request: the ticker then runs for
// ActivityWindow. A client that holds a long-poll needs no Touch.
func (f *Feed) Touch() {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.lastTouch, f.touched = f.clock.Now(), true
	f.startTickerLocked()
	f.mu.Unlock()
}

// Queue returns the latest upload-queue snapshot. It is nil (empty) while
// the ticker is idle or before the first snapshot; callers treat that as
// "transfer unknown", which is null in /v1/status.
func (f *Feed) Queue() *Snapshot {
	if f == nil {
		return nil
	}
	return f.snap.Load()
}

// TransferOf answers the transfer and upload_retrying questions of #221 for
// one mount-relative path, from the latest snapshot.
func (f *Feed) TransferOf(path string) Transfer {
	e, ok := f.Queue().Lookup(path)
	switch {
	case !ok:
		return Transfer{}
	case e.Uploading:
		return Transfer{State: TransferUploading, Tries: e.Tries}
	default:
		return Transfer{State: TransferQueued, Tries: e.Tries, Retrying: e.Retrying()}
	}
}

// startTickerLocked schedules the first tick now unless a chain is running
// or the feed is not installed (nothing to read).
func (f *Feed) startTickerLocked() {
	if f.tickRunning || f.src.Stats == nil {
		return
	}
	f.tickRunning = true
	f.clock.AfterFunc(0, f.tick)
}

// activeLocked: a waiter exists, or a status request came in recently.
func (f *Feed) activeLocked() bool {
	return f.waiters > 0 || (f.touched && f.clock.Now().Sub(f.lastTouch) < ActivityWindow)
}

// tick runs one ticker step and schedules the next, or stops the chain when
// no client is present (idle cost: no timer, no goroutine).
func (f *Feed) tick() {
	f.mu.Lock()
	stop := !f.activeLocked()
	if !stop {
		select {
		case <-f.done:
			stop = true
		default:
		}
	}
	if stop {
		f.tickRunning = false
		f.snap.Store(nil)
		f.tk.nextSnap = time.Time{}
		f.mu.Unlock()
		return
	}
	f.mu.Unlock()

	f.step()

	f.mu.Lock()
	f.clock.AfterFunc(TickInterval, f.tick)
	f.mu.Unlock()
}

// step makes one VFS.Stats() call and derives the records from it (design
// 6.6.4).
func (f *Feed) step() {
	st, ok := f.src.Stats.CacheStats()
	if !ok {
		return
	}
	now := f.clock.Now()
	t := &f.tk
	state := f.stateFn()
	if t.have {
		if state != t.state || st.UploadsQueued != t.stats.UploadsQueued ||
			st.UploadsInProgress != t.stats.UploadsInProgress {
			f.Emit("", KindMount) // at once; this refetch covers the bytes too
			t.wantMount = false
		}
		if st.Files < t.stats.Files || st.UsedBytes < t.stats.UsedBytes {
			t.wantCache = true
		}
		if st.UsedBytes != t.stats.UsedBytes || st.OutOfSpace != t.stats.OutOfSpace {
			t.wantMount = true
		}
	}
	t.have, t.stats, t.state = true, st, state
	if t.wantCache && now.Sub(t.lastCache) >= slowEmitInterval {
		f.Emit("", KindCache)
		t.wantCache, t.lastCache = false, now
	}
	if t.wantMount && now.Sub(t.lastMount) >= slowEmitInterval {
		f.Emit("", KindMount)
		t.wantMount, t.lastMount = false, now
	}
	if f.src.Queue != nil && (st.UploadsQueued+st.UploadsInProgress > 0 || f.snap.Load().Len() > 0) &&
		!now.Before(t.nextSnap) {
		f.snapshotQueue(now)
	}
}

// snapshotQueue reads the upload queue, diffs it against the previous
// snapshot into item records and publishes the new snapshot.
func (f *Feed) snapshotQueue(now time.Time) {
	entries, total, err := f.src.Queue.Queue(context.Background(), MaxQueueEntries)
	if err != nil {
		f.queueFailed(err)
		return
	}
	f.queueFailing.Store(false)
	f.queueBroken.Store(false)
	next := newSnapshot(entries, total)
	if old := f.snap.Load(); old == nil && next.Len() > collapseThreshold {
		// First snapshot after idle: one record per queued path could
		// overflow the ring and force every client to resync.
		f.Emit("", KindSubtree)
	} else {
		diffSnapshots(old, next, func(p string) { f.Emit(p, KindItem) })
	}
	f.snap.Store(next)
	if total > MaxQueueEntries {
		f.tk.nextSnap = now.Add(bigQueueInterval)
	} else {
		f.tk.nextSnap = time.Time{}
	}
}

// queueFailed drops the snapshot (transfer unknown, never stale), logs once
// per streak of failures, and marks the queue source broken when rclone's
// entry shape changed, which removes the upload feature tokens.
func (f *Feed) queueFailed(err error) {
	if f.snap.Swap(nil).Len() > 0 {
		// Clients show upload states from the dropped snapshot; make them
		// refetch instead of keeping stale ones.
		f.Emit("", KindSubtree)
	}
	if errors.Is(err, ErrQueueShape) {
		f.queueBroken.Store(true)
	}
	if !f.queueFailing.Swap(true) {
		f.log.Warn("upload queue snapshot failed", "op", "feed", "error", err)
	}
}
