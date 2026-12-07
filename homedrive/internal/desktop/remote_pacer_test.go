package desktop

import (
	"context"
	"errors"
	"net"
	"runtime/debug"
	"syscall"
	"testing"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/lib/pacer"
)

// pinnedRclone is the rclone version the design (section 5.2) was verified
// against: the pacer's endCall resets ConsecutiveRetries on a call that does
// not ask for a retry, and drive's shouldRetry (drive.go) returns
// retry=false on a context error. Bumping rclone means re-reading both.
const pinnedRclone = "v1.76.0"

func rcloneVersion(t *testing.T) string {
	t.Helper()
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		t.Skip("no build info")
	}
	for _, d := range bi.Deps {
		if d.Path == "github.com/rclone/rclone" {
			if d.Replace != nil {
				return d.Replace.Version
			}
			return d.Version
		}
	}
	t.Skip("rclone is not a dependency of this binary")
	return ""
}

// TestPacer_PinnedVersion fails when rclone is not the version the claim of
// TestPacer_CancelResetsSleep was verified against, so a bump (dependabot
// groups minor and patch bumps) cannot pass unreviewed. The behavioural test
// below still runs on any version and reports on its own.
func TestPacer_PinnedVersion(t *testing.T) {
	if v := rcloneVersion(t); v != pinnedRclone {
		t.Fatalf("rclone is %s, the pacer claim is verified for %s: re-read lib/pacer/pacer.go endCall and drive.go shouldRetry, then update pinnedRclone", v, pinnedRclone)
	}
}

// TestPacer_CancelResetsSleep checks the claim of design 5.2 that an abandoned
// call, once cancelled, brings the Drive pacer back to no sleep: the cancelled
// call returns (false, context.Canceled) as drive's shouldRetry does, and
// endCall resets ConsecutiveRetries. The drive half is checked by review.
func TestPacer_CancelResetsSleep(t *testing.T) {
	refused := &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}
	retryable := func() (bool, error) { return true, refused }
	cancelled := func() (bool, error) { return false, context.Canceled }
	newPacer := func() *rclonefs.Pacer { return rclonefs.NewPacer(context.Background(), pacer.NewGoogleDrive()) }
	// timeNext runs one call and reports whether it returned within d.
	timeNext := func(p *rclonefs.Pacer, d time.Duration) (returned bool, wait func()) {
		done := make(chan struct{})
		go func() { _ = p.CallNoRetry(retryable); close(done) }()
		select {
		case <-done:
			return true, func() {}
		case <-time.After(d):
			return false, func() { <-done }
		}
	}
	const patience = 500 * time.Millisecond // an escalated pacer sleeps 1 s or more

	t.Run("control: without the reset the next call waits", func(t *testing.T) {
		p := newPacer()
		_ = p.CallNoRetry(retryable)
		_ = p.CallNoRetry(retryable)
		returned, wait := timeNext(p, patience)
		if returned {
			t.Fatal("the escalated pacer did not delay the next call: the test measures nothing")
		}
		wait()
	})
	t.Run("a cancelled call resets the sleep", func(t *testing.T) {
		p := newPacer()
		_ = p.CallNoRetry(retryable)
		if err := p.CallNoRetry(cancelled); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled call = %v", err)
		}
		if returned, wait := timeNext(p, patience); !returned {
			wait()
			t.Fatal("the call after a cancelled one still waits for a pacer token")
		}
	})
}
