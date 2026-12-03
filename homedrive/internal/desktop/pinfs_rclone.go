package desktop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/cacheprobe"
	"github.com/asnowfix/home-drive/homedrive/internal/desktop/pins"

	"github.com/rclone/rclone/fs/rc"
	"github.com/rclone/rclone/vfs"
)

// pinReadBuf is the buffer of a full read: small, since the bytes are
// discarded and only the side effect (the file becoming resident) matters.
const pinReadBuf = 256 << 10

// vfsPinFS is the pins.FS of a mounted rclone VFS. It goes through the VFS
// (not the backend), so listings use the directory cache and reads fill the
// disk cache, exactly like an application reading the mount.
type vfsPinFS struct{ v *vfs.VFS }

// withCtx runs fn and returns when it does or when ctx is cancelled. rclone's
// VFS calls cannot be cancelled and may hang on a slow Drive (design 8.2: the
// 238 s listing), so an abandoned call finishes in the background; its result
// is dropped.
func withCtx[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	type result struct {
		v   T
		err error
	}
	ch := make(chan result, 1)
	go func() { v, err := fn(); ch <- result{v, err} }()
	select {
	case r := <-ch:
		return r.v, r.err
	case <-ctx.Done():
		var zero T
		return zero, ctx.Err()
	}
}

func mapVFSErr(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return pins.ErrNotExist
	}
	return err
}

func entryOf(n vfs.Node) pins.Entry {
	return pins.Entry{Name: n.Name(), Size: n.Size(), IsDir: n.IsDir(), ModTime: n.ModTime()}
}

func (f vfsPinFS) Stat(ctx context.Context, path string) (pins.Entry, error) {
	e, err := withCtx(ctx, func() (pins.Entry, error) {
		n, err := f.v.Stat(path)
		if err != nil {
			return pins.Entry{}, mapVFSErr(err)
		}
		return entryOf(n), nil
	})
	return e, err
}

func (f vfsPinFS) ReadDir(ctx context.Context, path string) ([]pins.Entry, error) {
	return withCtx(ctx, func() ([]pins.Entry, error) {
		n, err := f.v.Stat(path)
		if err != nil {
			return nil, mapVFSErr(err)
		}
		dir, ok := n.(*vfs.Dir)
		if !ok {
			return nil, fmt.Errorf("desktop: %q: %w", path, syscall.ENOTDIR)
		}
		nodes, err := dir.ReadDirAll()
		if err != nil {
			return nil, mapVFSErr(err)
		}
		out := make([]pins.Entry, len(nodes))
		for i, c := range nodes {
			out[i] = entryOf(c)
		}
		return out, nil
	})
}

// ReadFile reads and discards n bytes (all of them when n < 0). The whole
// open, read and close runs in one goroutine, so when ctx ends the caller
// returns at once (a read stuck on a stalled download cannot block a
// shutdown) while the goroutine closes its handle as soon as the VFS lets
// go of it, including a handle whose open finished after the caller left.
func (f vfsPinFS) ReadFile(ctx context.Context, path string, n int64) error {
	_, err := withCtx(ctx, func() (struct{}, error) { return struct{}{}, f.readFile(ctx, path, n) })
	return err
}

func (f vfsPinFS) readFile(ctx context.Context, path string, n int64) error {
	h, err := f.v.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return mapVFSErr(err)
	}
	defer func() { _ = h.Close() }()
	var r io.Reader = ctxReader{ctx: ctx, r: h}
	if n >= 0 {
		r = io.LimitReader(r, n)
	}
	_, err = io.CopyBuffer(io.Discard, struct{ io.Reader }{r}, make([]byte, pinReadBuf))
	return err
}

// ctxReader stops a full read between chunks once ctx is cancelled.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// PinFS returns the pins.FS of the mounted VFS.
func (m *rcloneMount) PinFS() pins.FS { return vfsPinFS{v: m.mp.VFS} }

// PinProbe returns the cache probe of the mounted VFS, or nil when the VFS
// has no disk cache.
func (m *rcloneMount) PinProbe() pins.CacheProbe {
	dc, ok := m.mp.VFS.Stats()["diskCache"].(rc.Params)
	if !ok {
		return nil
	}
	root, _ := dc["pathMeta"].(string)
	if root == "" {
		return nil
	}
	return cacheprobe.New(root)
}
