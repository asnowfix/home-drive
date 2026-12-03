package feed

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

// TestFeed_ConcurrentEmitFlushPoll runs producers (including enough distinct
// paths to force early flushes), the timer-driven flush, and pollers together
// under -race, then checks the ring's invariants.
func TestFeed_ConcurrentEmitFlushPoll(t *testing.T) {
	f, clk := newBare(t)
	var wg sync.WaitGroup
	stop := make(chan struct{})

	for p := 0; p < 4; p++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 3000; i++ {
				f.Emit(fmt.Sprintf("p%d/d%d/f", p, i), KindItem) // distinct dirs; reaches maxPending
				f.Emit("", KindMount)
			}
		}()
	}
	var pollers sync.WaitGroup
	for p := 0; p < MaxWaiters/2; p++ {
		pollers.Add(1)
		go func() {
			defer pollers.Done()
			var since uint64
			for {
				select {
				case <-stop:
					return
				default:
				}
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Millisecond)
				recs, resync, err := f.Poll(ctx, since, time.Second)
				cancel()
				if err != nil {
					continue
				}
				if resync {
					since = f.Seq()
					continue
				}
				for _, r := range recs {
					if r.Seq != since+1 {
						t.Errorf("gap: got seq %d after %d", r.Seq, since)
						return
					}
					since = r.Seq
				}
			}
		}()
	}
	wg.Add(1)
	go func() { // the timer-driven flush, racing with the early ones
		defer wg.Done()
		for i := 0; i < 200; i++ {
			clk.Advance(coalesceWindow)
		}
	}()
	wg.Wait()
	clk.Advance(coalesceWindow)
	close(stop)
	pollers.Wait()

	if n := f.ring.Len(); n > MaxRecords {
		t.Errorf("ring holds %d records, cap %d", n, MaxRecords)
	}
	if f.Seq() < MaxRecords {
		t.Errorf("only %d records published", f.Seq())
	}
	if f.waiterCount() != 0 {
		t.Errorf("%d waiter slots leaked", f.waiterCount())
	}
}
