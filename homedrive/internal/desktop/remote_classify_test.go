package desktop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"syscall"
	"testing"

	rclonefs "github.com/rclone/rclone/fs"
)

// timeoutNetErr is a net.Error with Timeout() true (dial, TLS handshake and
// response-header timeouts have this shape).
type timeoutNetErr struct{}

func (timeoutNetErr) Error() string   { return "tls handshake timeout" }
func (timeoutNetErr) Timeout() bool   { return true }
func (timeoutNetErr) Temporary() bool { return true }

// apiErr stands for a *googleapi.Error: an HTTP status from Drive.
type apiErr struct{ code int }

func (e *apiErr) Error() string { return fmt.Sprintf("googleapi: Error %d", e.code) }

func TestClassify_Table(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	refused := &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	tests := []struct {
		name string
		ctx  context.Context
		err  error
		want healthClass
	}{
		{"nil", context.Background(), nil, classReachable},
		{"canceled", context.Background(), context.Canceled, classNeutral},
		{"canceled wrapped", context.Background(), fmt.Errorf("op: %w", context.Canceled), classNeutral},
		{"url.Error around canceled", context.Background(), &url.Error{Op: "Get", URL: "https://x", Err: context.Canceled}, classNeutral},
		{"callers ctx done beats refused", cancelled, refused, classNeutral},
		{"callers ctx done, nil error", cancelled, nil, classReachable},
		{"our timeout", context.Background(), fmt.Errorf("%w: metadata %q", ErrRemoteTimeout, "p"), classUnreachable},
		{"invalid_grant in url.Error", context.Background(),
			&url.Error{Op: "Post", URL: "https://oauth2", Err: errors.New("oauth2: cannot fetch token: invalid_grant")}, classReachable},
		{"url.Error around refused", context.Background(), &url.Error{Op: "Get", URL: "https://x", Err: refused}, classUnreachable},
		{"op error", context.Background(), &net.OpError{Op: "read", Err: errors.New("broken")}, classUnreachable},
		{"dns", context.Background(), &net.DNSError{Err: "no such host", Name: "www.googleapis.com"}, classUnreachable},
		{"response header timeout", context.Background(), timeoutNetErr{}, classUnreachable},
		{"url.Error around handshake timeout", context.Background(), &url.Error{Op: "Get", URL: "https://x", Err: timeoutNetErr{}}, classUnreachable},
		{"timeout deep in a join", context.Background(), errors.Join(errors.New("a"), fmt.Errorf("b: %w", timeoutNetErr{})), classUnreachable},
		{"deadline exceeded not from the caller", context.Background(), context.DeadlineExceeded, classUnreachable},
		{"bare ECONNRESET", context.Background(), syscall.ECONNRESET, classUnreachable},
		{"ENETUNREACH in SyscallError", context.Background(), os.NewSyscallError("connect", syscall.ENETUNREACH), classUnreachable},
		{"EHOSTUNREACH", context.Background(), fmt.Errorf("w: %w", syscall.EHOSTUNREACH), classUnreachable},
		{"ETIMEDOUT", context.Background(), syscall.ETIMEDOUT, classUnreachable},
		{"url.Error around EOF", context.Background(), &url.Error{Op: "Get", URL: "https://x", Err: io.EOF}, classUnreachable},
		{"url.Error around unexpected EOF", context.Background(), &url.Error{Op: "Get", URL: "https://x", Err: fmt.Errorf("w: %w", io.ErrUnexpectedEOF)}, classUnreachable},
		{"bare EOF is a local layer", context.Background(), io.EOF, classReachable},
		{"google 404", context.Background(), &apiErr{404}, classReachable},
		{"google 403", context.Background(), &apiErr{403}, classReachable},
		{"google 500", context.Background(), fmt.Errorf("w: %w", &apiErr{500}), classReachable},
		{"plain error", context.Background(), errors.New("boom"), classReachable},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := classify(tt.ctx, tt.err); got != tt.want {
				t.Fatalf("classify(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestClassify_SentinelsStayEIOShaped(t *testing.T) {
	// Design 5.4: the sentinels must not wrap context.Canceled, or the
	// write-back would retry every 5 s for the whole outage.
	for _, err := range []error{
		timeoutErr(opMeta, "p", 5), unreachableErr(opUpload, "p"),
	} {
		if errors.Is(err, context.Canceled) {
			t.Fatalf("%v wraps context.Canceled", err)
		}
	}
	if !errors.Is(timeoutErr(opMeta, "p", 5), ErrRemoteTimeout) || !errors.Is(unreachableErr(opMeta, "p"), ErrDriveUnreachable) {
		t.Fatal("sentinels not matchable with errors.Is")
	}
}

func TestSentinel_NotCanceledNotFsError(t *testing.T) {
	r := newBoundedRig(t)
	r.h.hangAll = true
	ch := r.run(func() error { _, err := r.g.NewObject(context.Background(), "a"); return err })
	r.armed(1)
	r.clk.Advance(rigCallTimeout)
	timeout := recvErr(t, ch)
	unreachable := recvErr(t, r.run(func() error { return r.g.Mkdir(context.Background(), "d") }))
	mapped := []error{
		context.Canceled, rclonefs.ErrorObjectNotFound, rclonefs.ErrorDirNotFound, rclonefs.ErrorDirExists,
		rclonefs.ErrorPermissionDenied, rclonefs.ErrorNotImplemented, rclonefs.ErrorCantMove,
	}
	tests := []struct {
		name     string
		err      error
		sentinel error
	}{
		{"timeout", timeout, ErrRemoteTimeout},
		{"unreachable", unreachable, ErrDriveUnreachable},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if !errors.Is(tc.err, tc.sentinel) {
				t.Fatalf("err = %v, want %v", tc.err, tc.sentinel)
			}
			for _, m := range mapped {
				if errors.Is(tc.err, m) {
					t.Errorf("%v wraps %v: mount2 would not map it to EIO", tc.err, m)
				}
			}
			// What mount2's translateError looks at first: the innermost error.
			if c := mount2Cause(tc.err); c != tc.sentinel { //nolint:errorlint // identity wanted
				t.Errorf("mount2 sees %v, want the bare sentinel %v", c, tc.sentinel)
			}
		})
	}
}
