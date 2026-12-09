package desktop

import (
	"context"
	"errors"
	"sync"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
)

// maxUnknownDests caps the set of unknown destinations.
const maxUnknownDests = 64

// unknownDests is the "unknown destination" set of design section 5.5. The
// VFS discards the error of NewObject(newPath) before operations.Move: if that
// lookup timed out, the move would believe the destination absent and create
// a duplicate (Drive allows two files with one name). A path whose lookup
// timed out, or found Drive unreachable, is therefore refused as the target of
// a Move or Copy until a lookup succeeds or 2 x call_timeout has passed.
type unknownDests struct {
	clock remoteClock
	ttl   time.Duration

	mu sync.Mutex
	m  map[string]time.Time // path -> when the lookup failed
}

func newUnknownDests(clock remoteClock, ttl time.Duration) *unknownDests {
	return &unknownDests{clock: clock, ttl: ttl, m: map[string]time.Time{}}
}

// observe records the result of a NewObject(path) made under ctx. A found or
// not-found answer clears the path; a timeout or an unreachable-class error
// adds it; anything else (the caller giving up, a Drive error) leaves it as is.
func (u *unknownDests) observe(ctx context.Context, path string, err error) {
	switch {
	case err == nil || errors.Is(err, rclonefs.ErrorObjectNotFound):
		u.mu.Lock()
		delete(u.m, path)
		u.mu.Unlock()
	case ctx.Err() != nil || errors.Is(err, context.Canceled):
	case errors.Is(err, ErrRemoteTimeout) || errors.Is(err, ErrDriveUnreachable) ||
		classify(ctx, err) == classUnreachable:
		u.add(path)
	}
}

func (u *unknownDests) add(path string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if _, ok := u.m[path]; !ok && len(u.m) >= maxUnknownDests {
		var oldest string
		var at time.Time
		for p, t := range u.m {
			if oldest == "" || t.Before(at) {
				oldest, at = p, t
			}
		}
		delete(u.m, oldest)
	}
	u.m[path] = u.clock.Now()
}

// blocked reports whether path is an unknown destination; an expired entry is
// dropped.
func (u *unknownDests) blocked(path string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	t, ok := u.m[path]
	if ok && u.clock.Now().Sub(t) >= u.ttl {
		delete(u.m, path)
		return false
	}
	return ok
}
