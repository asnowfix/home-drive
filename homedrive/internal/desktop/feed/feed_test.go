package feed

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
)

func newBare(t *testing.T) (*Feed, *fakeClock) {
	t.Helper()
	clk := newFakeClock()
	return New(Options{Clock: clk, Log: quietLog}), clk
}

func (f *Feed) waiterCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.waiters
}

func TestEmit_NilFeedIsSafe(t *testing.T) {
	var f *Feed
	f.Emit("a", KindItem)
	f.Touch()
	if f.Seq() != 0 || f.Queue() != nil || f.TransferOf("a") != (Transfer{}) {
		t.Error("a nil feed must be empty")
	}
	if recs, resync, err := f.Poll(context.Background(), 0, time.Second); recs != nil || resync || err != nil {
		t.Errorf("nil Poll = %v %v %v", recs, resync, err)
	}
}

func TestEmit_Coalescing(t *testing.T) {
	tests := []struct {
		name string
		emit func(f *Feed)
		want []Record
	}{
		{"DuplicatesDropped", func(f *Feed) {
			f.Emit("a", KindItem)
			f.Emit("a", KindItem)
			f.Emit("/a/", KindItem)
			f.Emit("a", KindSubtree) // another kind is kept
			f.Emit("b", KindItem)
		}, []Record{{1, "a", KindItem}, {2, "a", KindSubtree}, {3, "b", KindItem}}},
		{"PathNormalisedAndKindsWithoutPath", func(f *Feed) {
			f.Emit("x/y", KindCache)
			f.Emit("z", KindMount)
			f.Emit("", KindItem) // meaningless: dropped
			f.Emit("", KindSubtree)
			f.Emit("q", Kind("bogus"))
		}, []Record{{1, "", KindCache}, {2, "", KindMount}, {3, "", KindSubtree}}},
		{"SixtyFourStay", func(f *Feed) {
			for i := 0; i < 64; i++ {
				f.Emit(fmt.Sprintf("d/f%d", i), KindItem)
			}
		}, nil}, // checked by count below
		{"SixtyFiveCollapse", func(f *Feed) {
			for i := 0; i < 65; i++ {
				f.Emit(fmt.Sprintf("d/f%d", i), KindItem)
			}
			f.Emit("other/f", KindItem)
		}, []Record{{1, "d", KindSubtree}, {2, "other/f", KindItem}}},
		{"CollapseIsPerDirectory", func(f *Feed) {
			for i := 0; i < 40; i++ {
				f.Emit(fmt.Sprintf("a/f%d", i), KindItem)
				f.Emit(fmt.Sprintf("b/f%d", i), KindItem)
			}
		}, nil}, // 40 + 40, neither collapses: 80 records
		{"RootDirectoryBurst", func(f *Feed) {
			for i := 0; i < 70; i++ {
				f.Emit(fmt.Sprintf("f%d", i), KindItem)
			}
		}, []Record{{1, "", KindSubtree}}},
		{"CollapseMergesWithExplicitSubtree", func(f *Feed) {
			f.Emit("d", KindSubtree)
			for i := 0; i < 65; i++ {
				f.Emit(fmt.Sprintf("d/f%d", i), KindItem)
			}
		}, []Record{{1, "d", KindSubtree}}},
	}
	counts := map[string]int{"SixtyFourStay": 64, "CollapseIsPerDirectory": 80}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, clk := newBare(t)
			tc.emit(f)
			if f.Seq() != 0 {
				t.Fatal("records must wait for the coalescing window")
			}
			clk.Advance(coalesceWindow - time.Millisecond)
			if f.Seq() != 0 {
				t.Fatal("published before the window closed")
			}
			clk.Advance(time.Millisecond)
			recs, _ := f.ring.Since(0, 1000)
			if n, ok := counts[tc.name]; ok {
				if len(recs) != n {
					t.Fatalf("got %d records, want %d", len(recs), n)
				}
				return
			}
			if fmt.Sprint(recs) != fmt.Sprint(tc.want) {
				t.Errorf("records = %v, want %v", recs, tc.want)
			}
		})
	}
}

func TestEmit_PendingBoundForcesFlush(t *testing.T) {
	f, clk := newBare(t)
	for i := 0; i < maxPending; i++ {
		f.Emit(fmt.Sprintf("d%d/f", i), KindItem) // distinct dirs: no collapse
	}
	if f.Seq() == 0 {
		t.Error("maxPending distinct records must flush before the window ends")
	}
	if clk.Pending() != 0 {
		t.Error("the flush timer must be stopped after an early flush")
	}
}

func TestPoll_ReturnsAtOnceWhenRecordsExist(t *testing.T) {
	f, clk := newBare(t)
	f.Emit("a", KindItem)
	clk.Advance(coalesceWindow)
	recs, resync, err := f.Poll(context.Background(), 0, 25*time.Second)
	if err != nil || resync || len(recs) != 1 || recs[0].Path != "a" {
		t.Fatalf("got %v %v %v", recs, resync, err)
	}
	if f.waiterCount() != 0 {
		t.Error("an immediate answer must not hold a waiter slot")
	}
}

type pollResult struct {
	recs   []Record
	resync bool
	err    error
}

func startPoll(ctx context.Context, f *Feed, since uint64, wait time.Duration) <-chan pollResult {
	ch := make(chan pollResult, 1)
	go func() {
		recs, resync, err := f.Poll(ctx, since, wait)
		ch <- pollResult{recs, resync, err}
	}()
	return ch
}

func TestPoll_WakeUpTimeoutAndCancel(t *testing.T) {
	t.Run("WakesOnPublish", func(t *testing.T) {
		f, clk := newBare(t)
		res := startPoll(context.Background(), f, 0, 25*time.Second)
		waitFor(t, "waiter", func() bool { return f.waiterCount() == 1 })
		f.Emit("a", KindItem)
		select {
		case <-res:
			t.Fatal("woke before the coalescing window closed")
		default:
		}
		clk.Advance(coalesceWindow)
		r := <-res
		if r.err != nil || len(r.recs) != 1 || r.recs[0].Seq != 1 {
			t.Fatalf("got %+v", r)
		}
		waitFor(t, "slot release", func() bool { return f.waiterCount() == 0 })
	})
	t.Run("TimesOutEmpty", func(t *testing.T) {
		f, clk := newBare(t)
		res := startPoll(context.Background(), f, 0, 25*time.Second)
		waitFor(t, "waiter", func() bool { return f.waiterCount() == 1 })
		clk.Advance(24 * time.Second)
		select {
		case <-res:
			t.Fatal("returned before the wait elapsed")
		default:
		}
		clk.Advance(time.Second)
		r := <-res
		if r.err != nil || r.resync || len(r.recs) != 0 {
			t.Fatalf("got %+v, want an empty answer", r)
		}
	})
	t.Run("ReturnsOnContextCancel", func(t *testing.T) {
		f, _ := newBare(t)
		ctx, cancel := context.WithCancel(context.Background())
		res := startPoll(ctx, f, 0, 25*time.Second)
		waitFor(t, "waiter", func() bool { return f.waiterCount() == 1 })
		cancel()
		if r := <-res; r.err != nil || len(r.recs) != 0 {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("ZeroWaitDoesNotBlock", func(t *testing.T) {
		f, _ := newBare(t)
		if recs, resync, err := f.Poll(context.Background(), 0, 0); recs != nil || resync || err != nil {
			t.Fatalf("got %v %v %v", recs, resync, err)
		}
	})
}

func TestPoll_ResyncOnOverflow(t *testing.T) {
	f, clk := newBare(t)
	for i := 0; i < MaxRecords+1; i++ {
		f.Emit(fmt.Sprintf("d%d/f", i), KindItem)
		clk.Advance(coalesceWindow)
	}
	recs, resync, err := f.Poll(context.Background(), 0, time.Second)
	if err != nil || !resync || len(recs) != 0 {
		t.Fatalf("stale cursor: %v %v %v, want resync", recs, resync, err)
	}
	recs, resync, _ = f.Poll(context.Background(), 1, time.Second)
	if resync || len(recs) != MaxResponseRecords {
		t.Fatalf("cursor at the edge: resync=%v n=%d, want %d records", resync, len(recs), MaxResponseRecords)
	}
}

func TestPoll_NinthWaiterRefused(t *testing.T) {
	f, clk := newBare(t)
	var results []<-chan pollResult
	for i := 0; i < MaxWaiters; i++ {
		results = append(results, startPoll(context.Background(), f, 0, 25*time.Second))
	}
	waitFor(t, "eight waiters", func() bool { return f.waiterCount() == MaxWaiters })
	if _, _, err := f.Poll(context.Background(), 0, 25*time.Second); !errors.Is(err, ErrTooManyWaiters) {
		t.Fatalf("ninth waiter: err = %v, want ErrTooManyWaiters", err)
	}
	f.Emit("a", KindItem)
	clk.Advance(coalesceWindow)
	for _, ch := range results {
		if r := <-ch; r.err != nil || len(r.recs) != 1 {
			t.Fatalf("waiter got %+v", r)
		}
	}
	waitFor(t, "slots released", func() bool { return f.waiterCount() == 0 })
	if _, _, err := f.Poll(context.Background(), 1, 0); err != nil {
		t.Errorf("after release: %v", err)
	}
}
