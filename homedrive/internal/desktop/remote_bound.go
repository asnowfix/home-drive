package desktop

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

// boundedFs is the fs.Fs half of design desktop-guardfs.md section 5.2: it runs
// every call to the inner Drive Fs through remoteCaller, with the deadline of
// the call's class (metadata: call_timeout; listing: call_timeout to the first
// batch and between batches; upload: none). GuardFs uses it as g.remote, so
// every remote call of desktop mode, D4's conflict calls included, is bounded.
//
// The fs.Object half (Open, Update, Remove, SetModTime) is boundedObject
// (#258): until then the objects it returns are the inner ones and their
// methods are not bounded.
//
// It exposes PutUnchecked (D4 uploads a remote-newer copy with it), Shutdown
// and CleanUp. GuardFs does not expose PutUnchecked itself, and boundedFs is
// never handed to the VFS, so this opens no bypass.
type boundedFs struct {
	inner    rclonefs.Fs
	c        *remoteCaller
	d        time.Duration
	features *rclonefs.Features
	unknown  *unknownDests
}

func newBoundedFs(ctx context.Context, inner rclonefs.Fs, o remoteOptions) *boundedFs {
	b := &boundedFs{inner: inner, d: o.CallTimeout}
	ttl := 2 * o.CallTimeout
	if ttl <= 0 { // no deadline: the set still matters after an unreachable lookup
		ttl = 2 * DefaultCallTimeout
	}
	o.Lookup = func(ctx context.Context, path string) error {
		_, err := inner.NewObject(ctx, path)
		return err
	}
	b.c = newRemoteCaller(o)
	b.unknown = newUnknownDests(b.c.clock, ttl)
	b.features = guardFeatures(ctx, b, inner)
	return b
}

// Name implements fs.Info.
func (b *boundedFs) Name() string { return b.inner.Name() }

// Root implements fs.Info.
func (b *boundedFs) Root() string { return b.inner.Root() }

// String implements fs.Info.
func (b *boundedFs) String() string { return b.inner.String() }

// Precision implements fs.Info.
func (b *boundedFs) Precision() time.Duration { return b.inner.Precision() }

// Hashes implements fs.Info.
func (b *boundedFs) Hashes() hash.Set { return b.inner.Hashes() }

// Features implements fs.Info.
func (b *boundedFs) Features() *rclonefs.Features { return b.features }

// meta runs a metadata-class call.
func meta[T any](b *boundedFs, ctx context.Context, path string, fn func(ctx context.Context) (T, error)) (T, error) {
	return callValue(b.c, ctx, opMeta, path, b.d, fn, nil)
}

// metaErr runs a metadata-class call with no result.
func (b *boundedFs) metaErr(ctx context.Context, path string, fn func(ctx context.Context) error) error {
	return b.c.call(ctx, opMeta, path, b.d, fn)
}

// NewObject implements fs.Fs. It feeds the unknown-destination set.
func (b *boundedFs) NewObject(ctx context.Context, remote string) (rclonefs.Object, error) {
	o, err := meta(b, ctx, remote, func(ctx context.Context) (rclonefs.Object, error) {
		return b.inner.NewObject(ctx, remote)
	})
	b.unknown.observe(ctx, remote, err)
	return o, err
}

// List implements fs.Fs. Drive lists by pages (ListP): the deadline restarts
// with each page, so a large folder is not cut while pages keep arriving.
func (b *boundedFs) List(ctx context.Context, dir string) (rclonefs.DirEntries, error) {
	lp, ok := b.inner.(rclonefs.ListPer)
	if !ok {
		return callValue(b.c, ctx, opList, dir, b.d, func(ctx context.Context) (rclonefs.DirEntries, error) {
			return b.inner.List(ctx, dir)
		}, nil)
	}
	return callValue(b.c, ctx, opList, dir, b.d, func(ctx context.Context) (rclonefs.DirEntries, error) {
		var out rclonefs.DirEntries
		err := lp.ListP(ctx, dir, func(e rclonefs.DirEntries) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			out = append(out, e...)
			progress(ctx)
			return nil
		})
		return out, err
	}, nil)
}

// pageGate hands the batches of an abandoned listing to nobody: once closed,
// forward refuses, and close waits for a forward in progress. The gate is
// closed by the abandon hook, before the inner ctx is cancelled, so a page
// cannot reach the caller once the call has failed. Time spent in the
// caller's callback counts against the listing deadline (the VFS callback only
// queues the entries).
type pageGate struct {
	mu     sync.Mutex
	closed bool
}

func (g *pageGate) forward(ctx context.Context, cb rclonefs.ListRCallback, e rclonefs.DirEntries) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || ctx.Err() != nil {
		return ErrRemoteTimeout
	}
	progress(ctx)
	err := cb(e)
	progress(ctx)
	return err
}

func (g *pageGate) close() {
	g.mu.Lock()
	g.closed = true
	g.mu.Unlock()
}

// stream runs a callback-style listing under the listing deadline.
func (b *boundedFs) stream(ctx context.Context, dir string, cb rclonefs.ListRCallback,
	run func(ctx context.Context, cb rclonefs.ListRCallback) error) error {
	var g pageGate
	defer g.close()
	_, err := callHooked(b.c, ctx, opList, dir, b.d, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, run(ctx, func(e rclonefs.DirEntries) error { return g.forward(ctx, cb, e) })
	}, hooks[struct{}]{onAbandon: g.close})
	return err
}

// ListP implements fs.ListPer.
func (b *boundedFs) ListP(ctx context.Context, dir string, callback rclonefs.ListRCallback) error {
	do, ok := b.inner.(rclonefs.ListPer)
	if !ok {
		return rclonefs.ErrorNotImplemented
	}
	return b.stream(ctx, dir, callback, func(ctx context.Context, cb rclonefs.ListRCallback) error {
		return do.ListP(ctx, dir, cb)
	})
}

// ListR implements fs.ListRer.
func (b *boundedFs) ListR(ctx context.Context, dir string, callback rclonefs.ListRCallback) error {
	do, ok := b.inner.(rclonefs.ListRer)
	if !ok {
		return rclonefs.ErrorNotImplemented
	}
	return b.stream(ctx, dir, callback, func(ctx context.Context, cb rclonefs.ListRCallback) error {
		return do.ListR(ctx, dir, cb)
	})
}

// Put implements fs.Fs: upload class, no total deadline.
func (b *boundedFs) Put(ctx context.Context, in io.Reader, src rclonefs.ObjectInfo, options ...rclonefs.OpenOption) (rclonefs.Object, error) {
	return callValue(b.c, ctx, opUpload, src.Remote(), 0, func(ctx context.Context) (rclonefs.Object, error) {
		return b.inner.Put(ctx, in, src, options...)
	}, nil)
}

// PutUnchecked implements fs.PutUncheckeder: upload class.
func (b *boundedFs) PutUnchecked(ctx context.Context, in io.Reader, src rclonefs.ObjectInfo, options ...rclonefs.OpenOption) (rclonefs.Object, error) {
	do, ok := b.inner.(rclonefs.PutUncheckeder)
	if !ok {
		return nil, rclonefs.ErrorNotImplemented
	}
	return callValue(b.c, ctx, opUpload, src.Remote(), 0, func(ctx context.Context) (rclonefs.Object, error) {
		return do.PutUnchecked(ctx, in, src, options...)
	}, nil)
}

// Mkdir implements fs.Fs.
func (b *boundedFs) Mkdir(ctx context.Context, dir string) error {
	return b.metaErr(ctx, dir, func(ctx context.Context) error { return b.inner.Mkdir(ctx, dir) })
}

// Rmdir implements fs.Fs.
func (b *boundedFs) Rmdir(ctx context.Context, dir string) error {
	return b.metaErr(ctx, dir, func(ctx context.Context) error { return b.inner.Rmdir(ctx, dir) })
}

// refuseUnknown fails a Move or Copy whose destination lookup timed out
// (design section 5.5).
func (b *boundedFs) refuseUnknown(op, remote string) error {
	if b.unknown.blocked(remote) {
		return fmt.Errorf("%w: %s to %q: destination lookup did not answer", ErrDriveUnreachable, op, remote)
	}
	return nil
}

// Move implements fs.Mover.
func (b *boundedFs) Move(ctx context.Context, src rclonefs.Object, remote string) (rclonefs.Object, error) {
	do, ok := b.inner.(rclonefs.Mover)
	if !ok {
		return nil, rclonefs.ErrorCantMove
	}
	if err := b.refuseUnknown("move", remote); err != nil {
		return nil, err
	}
	return meta(b, ctx, remote, func(ctx context.Context) (rclonefs.Object, error) { return do.Move(ctx, src, remote) })
}

// Copy implements fs.Copier.
func (b *boundedFs) Copy(ctx context.Context, src rclonefs.Object, remote string) (rclonefs.Object, error) {
	do, ok := b.inner.(rclonefs.Copier)
	if !ok {
		return nil, rclonefs.ErrorCantCopy
	}
	if err := b.refuseUnknown("copy", remote); err != nil {
		return nil, err
	}
	return meta(b, ctx, remote, func(ctx context.Context) (rclonefs.Object, error) { return do.Copy(ctx, src, remote) })
}

// DirMove implements fs.DirMover. Drive wants its own *Fs as src.
func (b *boundedFs) DirMove(ctx context.Context, src rclonefs.Fs, srcRemote, dstRemote string) error {
	do, ok := b.inner.(rclonefs.DirMover)
	if !ok {
		return rclonefs.ErrorCantDirMove
	}
	switch s := src.(type) {
	case *boundedFs:
		src = s.inner
	case *GuardFs:
		if sb, ok := s.remote.(*boundedFs); ok {
			src = sb.inner
		} else {
			src = s.remote
		}
	}
	return b.metaErr(ctx, dstRemote, func(ctx context.Context) error {
		return do.DirMove(ctx, src, srcRemote, dstRemote)
	})
}

// Purge implements fs.Purger.
func (b *boundedFs) Purge(ctx context.Context, dir string) error {
	do, ok := b.inner.(rclonefs.Purger)
	if !ok {
		return rclonefs.ErrorCantPurge
	}
	return b.metaErr(ctx, dir, func(ctx context.Context) error { return do.Purge(ctx, dir) })
}

// About implements fs.Abouter.
func (b *boundedFs) About(ctx context.Context) (*rclonefs.Usage, error) {
	do, ok := b.inner.(rclonefs.Abouter)
	if !ok {
		return nil, rclonefs.ErrorNotImplemented
	}
	return meta(b, ctx, "", func(ctx context.Context) (*rclonefs.Usage, error) { return do.About(ctx) })
}

// CleanUp implements fs.CleanUpper: a metadata call.
func (b *boundedFs) CleanUp(ctx context.Context) error {
	do, ok := b.inner.(rclonefs.CleanUpper)
	if !ok {
		return rclonefs.ErrorNotImplemented
	}
	return b.metaErr(ctx, "", do.CleanUp)
}

// Shutdown implements fs.Shutdowner. Local, so not bounded.
func (b *boundedFs) Shutdown(ctx context.Context) error {
	if do, ok := b.inner.(rclonefs.Shutdowner); ok {
		return do.Shutdown(ctx)
	}
	return nil
}

// DirCacheFlush implements fs.DirCacheFlusher. Local, so not bounded.
func (b *boundedFs) DirCacheFlush() {
	if do, ok := b.inner.(rclonefs.DirCacheFlusher); ok {
		do.DirCacheFlush()
	}
}

// ChangeNotify implements fs.ChangeNotifier. Not bounded: the backend runs
// its own poll goroutine, and GuardFs's relay sees its results.
func (b *boundedFs) ChangeNotify(ctx context.Context, fn func(string, rclonefs.EntryType), poll <-chan time.Duration) {
	if do, ok := b.inner.(rclonefs.ChangeNotifier); ok {
		do.ChangeNotify(ctx, fn, poll)
	}
}
