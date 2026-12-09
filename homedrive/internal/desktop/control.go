package desktop

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/control"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/pins"
)

// controlStopTimeout bounds the wait for in-flight control requests when the
// agent stops.
const controlStopTimeout = 2 * time.Second

// controlHandle is the running control server of one desktop agent.
type controlHandle struct {
	srv  *control.Server
	pins *pins.Service // nil when the mount has no VFS to pin in (fakes)
}

// startControl builds and starts the control server once the mount is up
// (design section 6.8: desktop mode only; NAS mode never calls it). The
// token lock and the discovery lock (rt) are held, so a stale socket may be
// unlinked.
func startControl(rt *control.Runtime, m Mount, deps Deps, spec Spec, resolved string) (*controlHandle, error) {
	opt := control.Options{
		Runtime:            rt,
		MountPoint:         spec.MountPoint,
		MountPointResolved: resolved,
		Version:            deps.Version,
		CacheCapBytes:      spec.CacheMaxSize,
		Log:                deps.Log,
	}
	if src, ok := m.(control.StatsSource); ok {
		opt.Stats = src
	}
	srv, err := control.NewServer(opt)
	if err != nil {
		return nil, fmt.Errorf("desktop: %w", err)
	}
	fd, err := installFeed(srv, m, deps)
	if err != nil {
		return nil, err
	}
	h := &controlHandle{srv: srv}
	if h.pins, err = setupPins(srv, m, deps, spec, fd); err != nil {
		h.abort()
		return nil, fmt.Errorf("desktop: %w", err)
	}
	wireGuard(srv, m, fd, h.pins)
	if err := installStatus(srv, m, h.pins, fd); err != nil {
		h.abort()
		return nil, err
	}
	if deps.ControlSetup != nil {
		if err := deps.ControlSetup(srv, m); err != nil {
			h.abort()
			return nil, fmt.Errorf("desktop: control setup: %w", err)
		}
	}
	if err := srv.Start(); err != nil {
		h.abort()
		return nil, fmt.Errorf("desktop: %w", err)
	}
	srv.SetState(control.StateMounted)
	return h, nil
}

// abort releases a server that never started serving.
func (c *controlHandle) abort() {
	if c.pins != nil {
		c.pins.Stop()
	}
	_ = c.srv.Shutdown(context.Background())
}

// errs yields the fatal control-server error; nil (blocks forever) on a nil
// handle.
func (c *controlHandle) errs() <-chan error {
	if c == nil {
		return nil
	}
	return c.srv.Err()
}

// stop marks the document "stopping" and closes the socket. It runs before
// the unmount. Safe on nil.
func (c *controlHandle) stop(log *slog.Logger) {
	if c == nil {
		return
	}
	c.srv.SetState(control.StateStopping)
	// The pinner stops first so no VFS handle is open when the unmount starts.
	if c.pins != nil {
		c.pins.Stop()
	}
	ctx, cancel := context.WithTimeout(context.Background(), controlStopTimeout)
	defer cancel()
	if err := c.srv.Shutdown(ctx); err != nil {
		log.Warn("control server shutdown", "op", "control", "error", err)
	}
}

// resolveMountPoint is EvalSymlinks(parent)/base, computed on the parent only
// so it never touches the FUSE mount. It falls back to the cleaned path.
func resolveMountPoint(mountPoint string) string {
	clean := filepath.Clean(mountPoint)
	parent, err := filepath.EvalSymlinks(filepath.Dir(clean))
	if err != nil {
		return clean
	}
	return filepath.Join(parent, filepath.Base(clean))
}
