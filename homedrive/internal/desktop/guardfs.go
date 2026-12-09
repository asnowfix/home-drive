package desktop

import (
	"context"
	"io"
	"sync/atomic"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

// GuardFs sits between the VFS and the Drive fs.Fs (desktop-conflicts.md
// section 6.2). rclone has no pre-upload hook: dirty items are uploaded by
// vfscache Item._store through operations.Copy on the fs.Fs given to vfs.New,
// so wrapping that fs.Fs is the only place an upload can be seen.
//
// This is the skeleton: every method forwards to g.remote and wraps the
// objects it returns. Conflict logic, deadlines and the change-feed tee are
// added later (#246, #247, D2). Every remote call goes through g.remote,
// never through a captured inner object's Fs, so a later decorator on
// g.remote is inherited by all of them.
type GuardFs struct {
	remote   rclonefs.Fs
	features *rclonefs.Features
	relay    notifyRelay

	// Conflict detection (desktop-conflicts.md 6.3): cache is set by the
	// mounter once the VFS exists; snaps holds the base saved across a rename
	// of a dirty item, transfers the last version transferred per path.
	cache     atomic.Pointer[guardCache]
	snaps     *fpTable
	gaps      *gapTable // uploads that returned before rclone cleared Dirty
	transfers *fpTable

	// Resolution (desktop-conflicts.md 6.5-6.8): event and audit sinks, and
	// the .old.<N> names reserved by resolutions in flight.
	conf conflictState
}

// NewGuardFs wraps remote. Name, Root, String, Precision and Hashes are the
// remote's own, so rclone's cache directories (vfs/<Name>/<Root>) and every
// fs.Fingerprint string are identical to those of the unwrapped Fs.
func NewGuardFs(ctx context.Context, remote rclonefs.Fs) *GuardFs {
	g := &GuardFs{remote: remote, snaps: newFPTable(maxSnapshots), gaps: newGapTable(), transfers: newFPTable(maxTransfers)}
	g.features = guardFeatures(ctx, g, remote)
	return g
}

// guardFeatures builds the feature set with rclone's wrapper idiom (Fill from
// the methods g implements, Mask with the remote's), starting from a struct
// with every maskable boolean true. IsLocal and Overlay stay false (Mask does
// not propagate them). g implements neither PutStreamer, PutUncheckeder,
// OpenWriterAter nor OpenChunkWriter, so none is exposed: each would let an
// upload bypass Put/Update. A boolean added by a future rclone starts false
// (fail closed). WriteDirSetModTime, WriteMetadata and UserMetadata are left
// false too: the methods behind them (DirSetModTime, SetMetadata) are not
// forwarded.
func guardFeatures(ctx context.Context, g *GuardFs, remote rclonefs.Fs) *rclonefs.Features {
	all := &rclonefs.Features{
		CaseInsensitive: true, DuplicateFiles: true, ReadMimeType: true, WriteMimeType: true,
		ReadMetadata:    true,
		ReadDirMetadata: true, WriteDirMetadata: true,
		UserDirMetadata: true, DirModTimeUpdatesOnWrite: true, CanHaveEmptyDirectories: true,
		BucketBased: true, BucketBasedRootOK: true, SetTier: true, GetTier: true,
		ServerSideAcrossConfigs: true, SlowModTime: true, SlowHash: true,
		FilterAware: true, PartialUploads: true, NoMultiThreading: true,
		ChunkWriterDoesntSeek: true, DoubleSlash: true,
	}
	return all.Fill(ctx, g).Mask(ctx, remote)
}

// Name implements fs.Info.
func (g *GuardFs) Name() string { return g.remote.Name() }

// Root implements fs.Info.
func (g *GuardFs) Root() string { return g.remote.Root() }

// String implements fs.Info.
func (g *GuardFs) String() string { return g.remote.String() }

// Precision implements fs.Info.
func (g *GuardFs) Precision() time.Duration { return g.remote.Precision() }

// Hashes implements fs.Info.
func (g *GuardFs) Hashes() hash.Set { return g.remote.Hashes() }

// Features implements fs.Info.
func (g *GuardFs) Features() *rclonefs.Features { return g.features }

// List implements fs.Fs, wrapping the objects.
func (g *GuardFs) List(ctx context.Context, dir string) (rclonefs.DirEntries, error) {
	entries, err := g.remote.List(ctx, dir)
	return g.wrapEntries(entries), err
}

// NewObject implements fs.Fs.
func (g *GuardFs) NewObject(ctx context.Context, remote string) (rclonefs.Object, error) {
	o, err := g.remote.NewObject(ctx, remote)
	if err != nil {
		return nil, err
	}
	return g.wrap(o), nil
}

// Put implements fs.Fs: a new file, or one the VFS has no remote object for.
// It goes through the conflict check (conflict_guard.go), which may turn it
// into an update of the file already at the path.
func (g *GuardFs) Put(ctx context.Context, in io.Reader, src rclonefs.ObjectInfo, options ...rclonefs.OpenOption) (rclonefs.Object, error) {
	return g.upload(ctx, nil, in, src, options...)
}

// Mkdir implements fs.Fs.
func (g *GuardFs) Mkdir(ctx context.Context, dir string) error { return g.remote.Mkdir(ctx, dir) }

// Rmdir implements fs.Fs.
func (g *GuardFs) Rmdir(ctx context.Context, dir string) error { return g.remote.Rmdir(ctx, dir) }

// Move implements fs.Mover. Drive type-asserts its own object type, so the
// wrapper is removed from src and put back on the result. The base of a dirty
// source is saved first: rclone recomputes the item's fingerprint from the
// object Move returns, which would make a remote change the new base.
func (g *GuardFs) Move(ctx context.Context, src rclonefs.Object, remote string) (rclonefs.Object, error) {
	do, ok := g.remote.(rclonefs.Mover)
	if !ok {
		return nil, rclonefs.ErrorCantMove
	}
	from := src.Remote()
	snap := g.snapshotMove(from)
	o, err := do.Move(ctx, unwrapObject(src), remote)
	if err == nil {
		g.moved(from, remote, snap)
	}
	return g.wrapResult(o, err)
}

// Copy implements fs.Copier (server-side copy), unwrapping like Move.
func (g *GuardFs) Copy(ctx context.Context, src rclonefs.Object, remote string) (rclonefs.Object, error) {
	do, ok := g.remote.(rclonefs.Copier)
	if !ok {
		return nil, rclonefs.ErrorCantCopy
	}
	o, err := do.Copy(ctx, unwrapObject(src), remote)
	return g.wrapResult(o, err)
}

// DirMove implements fs.DirMover. src is normally g itself (the VFS moves
// within one Fs); Drive wants its own *Fs.
func (g *GuardFs) DirMove(ctx context.Context, src rclonefs.Fs, srcRemote, dstRemote string) error {
	do, ok := g.remote.(rclonefs.DirMover)
	if !ok {
		return rclonefs.ErrorCantDirMove
	}
	if sg, ok := src.(*GuardFs); ok {
		src = sg.remote
	}
	err := do.DirMove(ctx, src, srcRemote, dstRemote)
	if err == nil {
		g.snaps.delPrefix(srcRemote)
		g.transfers.delPrefix(srcRemote)
	}
	return err
}

// Purge implements fs.Purger.
func (g *GuardFs) Purge(ctx context.Context, dir string) error {
	if do, ok := g.remote.(rclonefs.Purger); ok {
		return do.Purge(ctx, dir)
	}
	return rclonefs.ErrorCantPurge
}

// DirCacheFlush implements fs.DirCacheFlusher.
func (g *GuardFs) DirCacheFlush() {
	if do, ok := g.remote.(rclonefs.DirCacheFlusher); ok {
		do.DirCacheFlush()
	}
}

// About implements fs.Abouter.
func (g *GuardFs) About(ctx context.Context) (*rclonefs.Usage, error) {
	if do, ok := g.remote.(rclonefs.Abouter); ok {
		return do.About(ctx)
	}
	return nil, rclonefs.ErrorNotImplemented
}

// ListR implements fs.ListRer, wrapping the objects of every batch.
func (g *GuardFs) ListR(ctx context.Context, dir string, callback rclonefs.ListRCallback) error {
	do, ok := g.remote.(rclonefs.ListRer)
	if !ok {
		return rclonefs.ErrorNotImplemented
	}
	return do.ListR(ctx, dir, func(entries rclonefs.DirEntries) error {
		return callback(g.wrapEntries(entries))
	})
}

// Shutdown implements fs.Shutdowner.
func (g *GuardFs) Shutdown(ctx context.Context) error {
	if do, ok := g.remote.(rclonefs.Shutdowner); ok {
		return do.Shutdown(ctx)
	}
	return nil
}

// CleanUp implements fs.CleanUpper.
func (g *GuardFs) CleanUp(ctx context.Context) error {
	if do, ok := g.remote.(rclonefs.CleanUpper); ok {
		return do.CleanUp(ctx)
	}
	return rclonefs.ErrorNotImplemented
}

// ChangeNotify implements fs.ChangeNotifier: the VFS callback is kept by the
// relay (which can inject changes) and the remote's polling is pointed at it.
//
// The poll channel is proxied: the VFS sends on it unbuffered, and when it
// closes (VFS shutdown) or ctx ends the relay forgets the callback, so
// InjectChange reports false instead of calling a dead VFS.
func (g *GuardFs) ChangeNotify(ctx context.Context, fn func(string, rclonefs.EntryType), poll <-chan time.Duration) {
	g.relay.set(fn)
	proxy := make(chan time.Duration)
	if do, ok := g.remote.(rclonefs.ChangeNotifier); ok {
		do.ChangeNotify(ctx, g.forward, proxy)
	}
	go func() {
		defer close(proxy)
		defer g.relay.set(nil)
		for {
			select {
			case d, open := <-poll:
				if !open {
					return
				}
				select { // the remote may not read (it has none, or stopped)
				case proxy <- d:
				case <-ctx.Done():
					return
				}
			case <-ctx.Done():
				return
			}
		}
	}()
}

// InjectChange tells the VFS that path changed on the remote, invalidating
// the parent directory listing. It reports false when the VFS has not
// registered its callback yet.
func (g *GuardFs) InjectChange(path string, typ rclonefs.EntryType) bool {
	g.snapshotChanged(path, typ)
	return g.relay.Inject(path, typ)
}

// forward is the callback handed to the remote's ChangeNotify.
func (g *GuardFs) forward(path string, typ rclonefs.EntryType) {
	g.snapshotChanged(path, typ)
	g.relay.forward(path, typ)
}

// wrapResult wraps a Put/Move/Copy result, keeping a nil object nil (a typed
// nil inside the interface would defeat the callers' nil checks).
func (g *GuardFs) wrapResult(o rclonefs.Object, err error) (rclonefs.Object, error) {
	if o == nil {
		return nil, err
	}
	return g.wrap(o), err
}

// wrap returns o as a guardObject (never double-wrapping).
func (g *GuardFs) wrap(o rclonefs.Object) rclonefs.Object {
	if _, ok := o.(*guardObject); ok {
		return o
	}
	return &guardObject{g: g, inner: o}
}

// wrapEntries wraps the objects of a listing; directories pass through.
func (g *GuardFs) wrapEntries(entries rclonefs.DirEntries) rclonefs.DirEntries {
	out := make(rclonefs.DirEntries, len(entries))
	for i, e := range entries {
		if o, ok := e.(rclonefs.Object); ok {
			e = g.wrap(o)
		}
		out[i] = e
	}
	return out
}

// unwrapObject returns the remote's own object for a guardObject.
func unwrapObject(o rclonefs.Object) rclonefs.Object {
	if w, ok := o.(*guardObject); ok {
		return w.identity()
	}
	return o
}
