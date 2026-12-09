package desktop

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"syscall"
)

// Sentinels returned by the bounded remote layer (design desktop-guardfs.md
// section 5.4). They must wrap neither context.Canceled (the write-back would
// retry every 5 s for the whole outage) nor any fs.Error* value (a timeout
// could become ENOENT); mount2 maps every other error to EIO.
var (
	// ErrRemoteTimeout is the call's own deadline: Drive gave no answer in time.
	ErrRemoteTimeout = errors.New("desktop: remote call timed out")
	// ErrDriveUnreachable is a fast failure: the breaker is open, or too many
	// abandoned calls are still alive.
	ErrDriveUnreachable = errors.New("desktop: Drive is unreachable")
)

// healthClass is what one call result says about Drive reachability.
type healthClass int

const (
	// classNeutral changes nothing (the caller gave up, not Drive).
	classNeutral healthClass = iota
	// classReachable: Drive, or a local layer above it, answered.
	classReachable
	// classUnreachable: no answer, or the network refused.
	classUnreachable
)

func (c healthClass) String() string {
	switch c {
	case classReachable:
		return "reachable"
	case classUnreachable:
		return "unreachable"
	default:
		return "neutral"
	}
}

// connErrnos are the connection-level errnos that mean "the network is down or
// the peer is gone" when they surface without a *net.OpError around them.
var connErrnos = []error{
	syscall.ECONNREFUSED, syscall.ENETUNREACH, syscall.EHOSTUNREACH,
	syscall.ECONNRESET, syscall.ETIMEDOUT,
}

// classify maps the result of one remote call to a healthClass. Standard
// library only (fs/fserrors is not on the import allow-list). The first
// matching rule wins (design section 5.3):
//
//  1. nil: reachable.
//  2. the caller's own ctx is done, or the error is context.Canceled: neutral.
//  3. ErrRemoteTimeout: unreachable (rule M3 is applied by remoteHealth).
//  4. a *net.OpError or *net.DNSError anywhere in the chain: unreachable.
//  5. any net.Error in the chain with Timeout() true: unreachable.
//  6. a connection errno, or io.EOF / io.ErrUnexpectedEOF inside a *url.Error
//     (a connection dropped mid-request): unreachable. Known gap, for M1:
//     the http2 "client connection lost" string error.
//  7. anything else, including Google API errors with an HTTP status and an
//     OAuth invalid_grant wrapped in a *url.Error: reachable.
//
// net/http wraps every transport error in a *url.Error, which itself
// implements net.Error; rule 2 comes first so that *url.Error{Err:
// context.Canceled} (what the write-back's upload cancellation produces) is
// neutral. Rule 5 walks the whole chain rather than stopping at the first
// net.Error, so a *url.Error whose Timeout() is false does not hide a deeper
// timeout.
func classify(ctx context.Context, err error) healthClass {
	switch {
	case err == nil:
		return classReachable
	case ctx.Err() != nil || errors.Is(err, context.Canceled):
		return classNeutral
	case errors.Is(err, ErrRemoteTimeout):
		return classUnreachable
	}
	var op *net.OpError
	var dns *net.DNSError
	var ue *url.Error
	// A connection dropped mid-request surfaces as EOF around the transport.
	if errors.As(err, &ue) && (errors.Is(ue.Err, io.EOF) || errors.Is(ue.Err, io.ErrUnexpectedEOF)) {
		return classUnreachable
	}
	if errors.As(err, &op) || errors.As(err, &dns) || chainHasTimeout(err) {
		return classUnreachable
	}
	for _, no := range connErrnos {
		if errors.Is(err, no) {
			return classUnreachable
		}
	}
	return classReachable
}

// chainHasTimeout reports whether any error in the Unwrap tree is a net.Error
// whose Timeout() is true.
func chainHasTimeout(err error) bool {
	if err == nil {
		return false
	}
	if ne, ok := err.(net.Error); ok && ne.Timeout() {
		return true
	}
	switch u := err.(type) {
	case interface{ Unwrap() error }:
		return chainHasTimeout(u.Unwrap())
	case interface{ Unwrap() []error }:
		for _, e := range u.Unwrap() {
			if chainHasTimeout(e) {
				return true
			}
		}
	}
	return false
}
