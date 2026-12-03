package feed

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
)

// pass runs one ticker period and closes the coalescing window after it.
func (r *rig) pass() {
	r.clk.Advance(TickInterval)
	r.clk.Advance(coalesceWindow)
}

// records returns every record published so far, as "kind:path" strings.
func (r *rig) records() []string {
	recs, _ := r.f.ring.Since(0, MaxRecords)
	out := make([]string, len(recs))
	for i, rec := range recs {
		out[i] = fmt.Sprintf("%s:%s", rec.Kind, rec.Path)
	}
	return out
}

// start touches the feed and runs the first tick, which only sets baselines.
func (r *rig) start(t *testing.T) {
	t.Helper()
	r.f.Touch()
	r.clk.Advance(0)
	if r.stats.count() != 1 {
		t.Fatalf("first tick made %d Stats calls, want 1", r.stats.count())
	}
}

func TestTicker_IdleWithNoClient(t *testing.T) {
	r := newRig(t)
	if r.clk.Pending() != 0 {
		t.Fatalf("an idle feed holds %d timers, want 0", r.clk.Pending())
	}
	r.clk.Advance(10 * time.Minute)
	if r.stats.count() != 0 || r.queue.count() != 0 || len(r.records()) != 0 {
		t.Errorf("idle feed read the VFS: stats=%d queue=%d records=%v", r.stats.count(), r.queue.count(), r.records())
	}
}

func TestTicker_StopsAfterActivityWindow(t *testing.T) {
	r := newRig(t)
	r.start(t)
	r.clk.Advance(ActivityWindow - time.Second)
	if n := r.stats.count(); n < 25 {
		t.Fatalf("only %d ticks in %v of activity, want about one per %v", n, ActivityWindow, TickInterval)
	}
	r.clk.Advance(10 * time.Second) // the window has passed: the next tick stops the chain
	if r.clk.Pending() != 0 {
		t.Fatalf("the ticker still holds %d timers after the activity window", r.clk.Pending())
	}
	n := r.stats.count()
	r.clk.Advance(5 * time.Minute)
	if r.stats.count() != n {
		t.Errorf("Stats() called %d more times with no client", r.stats.count()-n)
	}
	r.f.Touch() // a new request restarts it
	r.clk.Advance(0)
	if r.stats.count() != n+1 {
		t.Errorf("Touch did not restart the ticker: %d calls, want %d", r.stats.count(), n+1)
	}
}

func TestTicker_WaiterKeepsItAlive(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	res := startPoll(ctx, r.f, 0, MaxWait)
	waitFor(t, "waiter", func() bool { return r.f.waiterCount() == 1 })
	r.clk.Advance(0)
	r.clk.Advance(20 * time.Second)
	if n := r.stats.count(); n < 10 {
		t.Fatalf("%d ticks in 20 s with a waiter, want about 10", n)
	}
	cancel()
	<-res
	r.clk.Advance(TickInterval + time.Second)
	if r.clk.Pending() != 0 {
		t.Errorf("ticker still armed (%d timers) after the last waiter left", r.clk.Pending())
	}
}

func TestTicker_Records(t *testing.T) {
	tests := []struct {
		name   string
		change func(r *rig)
		want   []string
	}{
		{"NothingChanged", func(r *rig) {}, nil},
		{"CacheFilesDrop", func(r *rig) { r.stats.set(func(s *control.CacheStats) { s.Files-- }) },
			[]string{"cache:"}},
		{"UploadCountsAtOnce", func(r *rig) { r.stats.set(func(s *control.CacheStats) { s.UploadsInProgress = 2 }) },
			[]string{"mount:"}},
		{"StateChange", func(r *rig) { r.srv.SetState(control.StateStopping) }, []string{"mount:"}},
		{"BytesGrow", func(r *rig) { r.stats.set(func(s *control.CacheStats) { s.UsedBytes += 50 }) },
			[]string{"mount:"}},
		{"BytesDrop", func(r *rig) { r.stats.set(func(s *control.CacheStats) { s.UsedBytes -= 50 }) },
			[]string{"cache:", "mount:"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.start(t)
			r.pass()
			if got := r.records(); len(got) != 0 {
				t.Fatalf("a steady VFS produced %v", got)
			}
			tc.change(r)
			r.pass()
			got := r.records()
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("records = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTicker_SlowRecordsAtMostEvery10s(t *testing.T) {
	r := newRig(t)
	r.start(t)
	drop := func() {
		r.stats.set(func(s *control.CacheStats) { s.Files--; s.UsedBytes -= 10 })
	}
	count := func(kind string) int {
		n := 0
		for _, rec := range r.records() {
			if rec == kind+":" {
				n++
			}
		}
		return n
	}
	drop()
	r.pass()
	if count("cache") != 1 || count("mount") != 1 {
		t.Fatalf("first drop: %v", r.records())
	}
	start := r.clk.Now()
	for i := 0; i < 3; i++ { // 3 more drops inside the 10 s window
		drop()
		r.pass()
	}
	if r.clk.Now().Sub(start) >= slowEmitInterval {
		t.Fatal("test setup: the window is already over")
	}
	if count("cache") != 1 || count("mount") != 1 {
		t.Fatalf("emitted again inside 10 s: %v", r.records())
	}
	for r.clk.Now().Sub(start) < slowEmitInterval+TickInterval {
		r.pass()
	}
	if count("cache") != 2 || count("mount") != 2 {
		t.Errorf("the pending drops were not reported after 10 s: %v", r.records())
	}
}

func TestTicker_QueueDiffAndTransfer(t *testing.T) {
	r := newRig(t)
	r.stats.set(func(s *control.CacheStats) { s.UploadsQueued = 1 })
	r.queue.set([]QueueEntry{{Name: "/docs/a.txt", Size: 5}}, 0)
	r.start(t)
	r.clk.Advance(coalesceWindow)
	if got := r.records(); fmt.Sprint(got) != "[item:docs/a.txt]" {
		t.Fatalf("first snapshot: %v", got)
	}
	if tr := r.f.TransferOf("docs/a.txt"); tr != (Transfer{State: TransferQueued}) {
		t.Errorf("queued file: %+v", tr)
	}

	steps := []struct {
		name  string
		entry QueueEntry
		want  Transfer
	}{
		{"UploadStarts", QueueEntry{Name: "docs/a.txt", Tries: 1, Uploading: true}, Transfer{State: TransferUploading, Tries: 1}},
		{"UploadFailsAndWaits", QueueEntry{Name: "docs/a.txt", Tries: 1}, Transfer{State: TransferQueued, Tries: 1, Retrying: true}},
		{"SecondAttempt", QueueEntry{Name: "docs/a.txt", Tries: 2, Uploading: true}, Transfer{State: TransferUploading, Tries: 2}},
		{"FailsAgain", QueueEntry{Name: "docs/a.txt", Tries: 2}, Transfer{State: TransferQueued, Tries: 2, Retrying: true}},
	}
	for _, s := range steps {
		before := len(r.records())
		r.queue.set([]QueueEntry{s.entry}, 0)
		r.pass()
		if got := r.f.TransferOf("docs/a.txt"); got != s.want {
			t.Errorf("%s: transfer = %+v, want %+v", s.name, got, s.want)
		}
		if got := r.records(); len(got) != before+1 || got[before] != "item:docs/a.txt" {
			t.Errorf("%s: records = %v", s.name, got)
		}
	}
	if n := r.f.Queue().Retrying(); n != 1 {
		t.Errorf("snapshot retrying = %d, want 1", n)
	}

	// Unchanged queue: a snapshot is taken, no record follows.
	before := len(r.records())
	r.pass()
	if len(r.records()) != before {
		t.Errorf("unchanged queue produced %v", r.records()[before:])
	}

	// The upload finishes: the entry leaves the queue, one more item record.
	r.queue.set(nil, 0)
	r.stats.set(func(s *control.CacheStats) { s.UploadsQueued = 0 })
	r.pass()
	if got := r.records(); got[len(got)-1] != "item:docs/a.txt" || got[len(got)-2] != "mount:" {
		t.Errorf("records after the upload = %v", got)
	}
	if r.f.TransferOf("docs/a.txt") != (Transfer{}) {
		t.Error("a finished upload must have no transfer state")
	}
	calls := r.queue.count()
	r.pass()
	r.pass()
	if r.queue.count() != calls {
		t.Error("an empty queue with no uploads must not be snapshotted")
	}
}

func TestTicker_SnapshotClearedWhenIdle(t *testing.T) {
	r := newRig(t)
	r.stats.set(func(s *control.CacheStats) { s.UploadsQueued = 1 })
	r.queue.set([]QueueEntry{{Name: "a"}}, 0)
	r.start(t)
	if r.f.Queue().Len() != 1 {
		t.Fatal("no snapshot while active")
	}
	r.clk.Advance(ActivityWindow + 2*TickInterval)
	if r.f.Queue() != nil || r.f.TransferOf("a") != (Transfer{}) {
		t.Error("a stale snapshot must not outlive the ticker: the transfer is unknown, not 'queued'")
	}
}

// TestTicker_TouchFromIdle: a Touch that starts the ticker returns a signal
// closed after the first step; a nil snapshot then gets its item records,
// published after the seq a status response would have read.
func TestTicker_TouchFromIdle(t *testing.T) {
	r := newRig(t)
	r.stats.set(func(s *control.CacheStats) { s.UploadsQueued = 1 })
	r.queue.set([]QueueEntry{{Name: "a", Tries: 2}}, 0)
	seq := r.f.Seq()
	first := r.f.Touch()
	if first == nil {
		t.Fatal("Touch from idle must return the first-step signal")
	}
	select {
	case <-first:
		t.Fatal("the signal closed before the step ran")
	default:
	}
	if r.f.Queue() != nil {
		t.Fatal("setup: a snapshot before the first step")
	}
	r.clk.Advance(0)
	select {
	case <-first:
	default:
		t.Fatal("the signal must close after the first step")
	}
	if tr := r.f.TransferOf("a"); !tr.Retrying {
		t.Errorf("TransferOf after the first step = %+v", tr)
	}
	if again := r.f.Touch(); again != nil {
		t.Error("a Touch while the ticker runs must not return a signal")
	}
	r.clk.Advance(coalesceWindow)
	if r.f.Seq() <= seq || fmt.Sprint(r.records()) != "[item:a]" {
		t.Errorf("seq %d (was %d), records %v: want item:a after the response's seq", r.f.Seq(), seq, r.records())
	}
}

// TestTicker_IdleDropEmitsSubtree: going idle drops a non-empty snapshot and
// tells clients to refetch.
func TestTicker_IdleDropEmitsSubtree(t *testing.T) {
	r := newRig(t)
	r.stats.set(func(s *control.CacheStats) { s.UploadsQueued = 1 })
	r.queue.set([]QueueEntry{{Name: "a"}}, 0)
	r.start(t)
	r.clk.Advance(ActivityWindow + 2*TickInterval)
	r.clk.Advance(coalesceWindow)
	if got := fmt.Sprint(r.records()); got != "[item:a subtree:]" {
		t.Errorf("records = %s, want [item:a subtree:]", got)
	}
}

func TestTicker_BigQueueBacksOff(t *testing.T) {
	r := newRig(t)
	r.stats.set(func(s *control.CacheStats) { s.UploadsQueued = MaxQueueEntries + 5 })
	entries := make([]QueueEntry, MaxQueueEntries)
	for i := range entries {
		entries[i] = QueueEntry{Name: fmt.Sprintf("d%d/f", i)}
	}
	r.queue.set(entries, MaxQueueEntries+5)
	r.start(t)
	if r.queue.count() != 1 {
		t.Fatalf("first tick snapshots once, got %d", r.queue.count())
	}
	snap := r.f.Queue()
	if snap.Len() != MaxQueueEntries || snap.Total() != MaxQueueEntries+5 || !snap.Truncated() {
		t.Errorf("snapshot len=%d total=%d truncated=%v", snap.Len(), snap.Total(), snap.Truncated())
	}
	r.clk.Advance(bigQueueInterval - time.Second) // 4 ticks
	if r.queue.count() != 1 {
		t.Errorf("snapshot repeated after %v: %d calls", bigQueueInterval-time.Second, r.queue.count())
	}
	if r.stats.count() < 5 {
		t.Errorf("the 2 s Stats() tick must go on while the snapshot backs off: %d", r.stats.count())
	}
	r.clk.Advance(2 * time.Second)
	if r.queue.count() != 2 {
		t.Errorf("snapshot after the 10 s back-off: %d calls, want 2", r.queue.count())
	}
	// Once the queue shrinks below the cap the 2 s cadence returns.
	r.queue.set(entries[:3], 3)
	r.stats.set(func(s *control.CacheStats) { s.UploadsQueued = 3 })
	r.clk.Advance(bigQueueInterval)
	n := r.queue.count()
	r.clk.Advance(TickInterval)
	if r.queue.count() != n+1 {
		t.Errorf("small queue not snapshotted every tick: %d -> %d", n, r.queue.count())
	}
}

func TestTicker_QueueErrorDropsSnapshot(t *testing.T) {
	tests := []struct {
		name       string
		err        error
		wantTokens string
	}{
		{"Transient", context.DeadlineExceeded, "[upload upload_retrying]"},
		{"ShapeChanged", fmt.Errorf("%w: renamed field", ErrQueueShape), "[]"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.stats.set(func(s *control.CacheStats) { s.UploadsQueued = 1 })
			r.queue.set([]QueueEntry{{Name: "a"}}, 0)
			r.start(t)
			if r.f.TransferOf("a").State != TransferQueued {
				t.Fatal("setup: no snapshot")
			}
			r.queue.mu.Lock()
			r.queue.err = tc.err
			r.queue.mu.Unlock()
			r.pass()
			if r.f.Queue() != nil || r.f.TransferOf("a") != (Transfer{}) {
				t.Error("a failed snapshot must leave the transfer unknown, not stale")
			}
			if got := fmt.Sprint(r.f.Features()); got != tc.wantTokens {
				t.Errorf("features = %s, want %s", got, tc.wantTokens)
			}
			calls := r.queue.count()
			r.pass()
			r.pass()
			if r.queue.count() != calls+2 {
				t.Error("the ticker must keep retrying the snapshot")
			}
			// Dropping a non-empty snapshot makes clients refetch, once: the
			// later failures drop nothing.
			n := 0
			for _, rec := range r.records() {
				if rec == "subtree:" {
					n++
				}
			}
			if n != 1 {
				t.Errorf("subtree records for the dropped snapshot = %d, want 1 (%v)", n, r.records())
			}
			// Recovery restores the snapshot and the tokens.
			r.queue.mu.Lock()
			r.queue.err = nil
			r.queue.mu.Unlock()
			r.pass()
			if r.f.TransferOf("a").State != TransferQueued || fmt.Sprint(r.f.Features()) != "[upload upload_retrying]" {
				t.Error("a successful snapshot must restore the state")
			}
		})
	}
}

func TestTicker_FirstBigSnapshotIsOneSubtree(t *testing.T) {
	tests := []struct {
		name  string
		n     int
		want  string
		items int
	}{
		{"AtThreshold", collapseThreshold, "", collapseThreshold},
		{"AboveThreshold", collapseThreshold + 1, "subtree:", 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			r.stats.set(func(s *control.CacheStats) { s.UploadsQueued = tc.n })
			entries := make([]QueueEntry, tc.n)
			for i := range entries {
				entries[i] = QueueEntry{Name: fmt.Sprintf("d%d/f", i)} // distinct dirs: no coalescer collapse
			}
			r.queue.set(entries, 0)
			r.start(t)
			r.clk.Advance(coalesceWindow)
			recs := r.records()
			if tc.want != "" && fmt.Sprint(recs) != "["+tc.want+"]" {
				t.Errorf("records = %v, want one %s", recs, tc.want)
			}
			if tc.want == "" && len(recs) != tc.items {
				t.Errorf("got %d records, want %d items", len(recs), tc.items)
			}
			if r.f.Queue().Len() != tc.n {
				t.Error("the snapshot must still hold every entry")
			}
		})
	}
}
