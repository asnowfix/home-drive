package stats

import (
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/syncer"
	"github.com/asnowfix/home-drive/homedrive/pkg/homedrive"
)

const (
	// FineSlotSize is the width of one slot of the fine ring that backs the
	// 1m and 5m windows. Those windows are accurate to this width.
	FineSlotSize = 10 * time.Second

	// fineSlots is the ring length: the 5m window (30 slots) plus one, so
	// the partially filled current slot never evicts a slot still in the
	// 5m window. Memory: fineSlots * sizeof(fineSlot) = 31 * 40 B = 1240 B.
	fineSlots = 31
)

// fineWindows are the windows served by the fine ring (slots = dur/FineSlotSize).
var fineWindows = []struct {
	name string
	dur  time.Duration
}{
	{homedrive.Window1m, time.Minute},
	{homedrive.Window5m, 5 * time.Minute},
}

// fineSlot holds the transfer counters of one FineSlotSize interval. idx is
// the interval number (unix seconds / FineSlotSize); a slot whose idx does
// not match the interval being read or written is stale.
type fineSlot struct {
	idx       int64
	filesUp   int64
	filesDown int64
	bytesUp   int64
	bytesDown int64
}

// fineRing is a fixed-size in-memory ring of transfer counters. It is not
// persisted: it starts empty with every process, so the 1m and 5m coverage
// is bounded by the process start (Tracker.born), not by the persisted since.
// Callers hold Tracker.mu.
type fineRing [fineSlots]fineSlot

func slotIndex(t time.Time) int64 { return t.Unix() / int64(FineSlotSize/time.Second) }

// add counts one successful transfer that happened at at, as of now. A
// record dated in the future is clamped to now; one older than the ring is
// dropped. A slot holding another interval (an expired one, or one dated
// ahead of now after a clock step back) is cleared before reuse, so a
// rollover never double counts.
func (r *fineRing) add(at, now time.Time, dir string, bytes int64) {
	cur := slotIndex(now)
	idx := slotIndex(at)
	if idx > cur {
		idx = cur
	}
	if idx <= cur-fineSlots {
		return
	}
	s := &r[((idx%fineSlots)+fineSlots)%fineSlots]
	if s.idx != idx {
		*s = fineSlot{idx: idx}
	}
	switch dir {
	case syncer.DirUp:
		s.filesUp++
		s.bytesUp += bytes
	case syncer.DirDown:
		s.filesDown++
		s.bytesDown += bytes
	}
}

// sum totals the slots of the last n intervals ending with the current
// one (so the window is between (n-1) and n slots long).
func (r *fineRing) sum(now time.Time, n int64) (c homedrive.Counts) {
	cur := slotIndex(now)
	for i := range r {
		s := &r[i]
		if s.idx <= cur-n || s.idx > cur {
			continue
		}
		c.FilesUp += s.filesUp
		c.FilesDown += s.filesDown
		c.BytesUp += s.bytesUp
		c.BytesDown += s.bytesDown
	}
	return c
}

// covered is min(window, now-since) in whole seconds, never negative.
func covered(window time.Duration, since, now time.Time) time.Duration {
	c := now.Sub(since)
	if c > window {
		c = window
	}
	if c < 0 {
		c = 0
	}
	return c.Truncate(time.Second)
}

// throughput builds the five-window figures. counts holds the 1h/24h/7d
// sums from the persisted buckets (covered since the store's first start);
// the 1m/5m sums come from the fine ring, which only covers the time since
// this process started recording: max(since, born).
func throughput(counts map[string]homedrive.Counts, ring *fineRing, since, born, now time.Time) map[string]homedrive.Throughput {
	out := make(map[string]homedrive.Throughput, len(fineWindows)+len(windows))
	fineSince := since
	if born.After(fineSince) {
		fineSince = born
	}
	add := func(name string, dur time.Duration, from time.Time, c homedrive.Counts) {
		out[name] = homedrive.NewThroughput(int64(dur/time.Second),
			int64(covered(dur, from, now)/time.Second),
			c.BytesUp, c.BytesDown, c.FilesUp, c.FilesDown)
	}
	for _, w := range fineWindows {
		add(w.name, w.dur, fineSince, ring.sum(now, int64(w.dur/FineSlotSize)))
	}
	for _, w := range windows {
		add(w.name, w.dur, since, counts[w.name])
	}
	return out
}
