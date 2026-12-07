package desktop

import (
	"context"
	"errors"
	"testing"

	rclonefs "github.com/rclone/rclone/fs"
)

func TestPageGate_Refuses(t *testing.T) {
	var calls int
	cb := func(rclonefs.DirEntries) error { calls++; return nil }
	live := context.Background()
	dead, cancel := context.WithCancel(context.Background())
	cancel()
	tests := []struct {
		name    string
		ctx     context.Context
		closed  bool
		wantErr bool
	}{
		{"open", live, false, false},
		{"closed", live, true, true},
		{"ctx done", dead, false, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			calls = 0
			var g pageGate
			if tc.closed {
				g.close()
			}
			err := g.forward(tc.ctx, cb, nil)
			if (err != nil) != tc.wantErr || (calls == 1) == tc.wantErr {
				t.Errorf("err=%v calls=%d, wantErr=%v", err, calls, tc.wantErr)
			}
			if tc.wantErr && !errors.Is(err, ErrRemoteTimeout) {
				t.Errorf("err = %v, want ErrRemoteTimeout", err)
			}
		})
	}
}

// A page that lands after the decision to abandon but before the inner ctx is
// cancelled (the gap) must not reach the caller: the abandon hook closes the
// gate first. The inner page is attempted from inside the hook's window, with
// the ctx still live.
func TestBoundedFs_ListPageInAbandonGap(t *testing.T) {
	r := newBoundedRig(t)
	var delivered int
	var g pageGate
	inner := make(chan struct{})
	attempt := make(chan error, 1)
	ch := make(chan error, 1)
	go func() {
		_, err := callHooked(r.b.c, context.Background(), opList, "gap", rigCallTimeout,
			func(ctx context.Context) (struct{}, error) {
				<-inner // a page is attempted just after the abandon decision
				attempt <- g.forward(ctx, func(rclonefs.DirEntries) error { delivered++; return nil }, nil)
				<-ctx.Done()
				return struct{}{}, ctx.Err()
			}, hooks[struct{}]{onAbandon: func() {
				g.close()
				close(inner)
				// the page is attempted while the ctx is not yet cancelled
				if err := <-attempt; err == nil {
					t.Error("a page was accepted in the abandon gap")
				}
			}})
		ch <- err
	}()
	r.armed(1)
	r.clk.Advance(rigCallTimeout)
	if err := recvErr(t, ch); !errors.Is(err, ErrRemoteTimeout) {
		t.Fatalf("call = %v, want ErrRemoteTimeout", err)
	}
	if delivered != 0 {
		t.Errorf("%d pages reached the caller after the abandon decision", delivered)
	}
}
