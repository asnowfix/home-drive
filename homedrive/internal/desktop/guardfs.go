package desktop

import (
	"context"
	"io"
	"sync/atomic"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
)

// GuardFs sits between the VFS and the Drive fs.Fs (desktop-conflicts.md
// section 6.2). rclone has no pre-upload hook: dirty items are uploaded by
// vfscache Item._store through operations.Copy on the fs.Fs given to vfs.New,
// so wrapping that fs.Fs is the only place an upload can be seen.
//
// Most methods forward to g.remote and wrap the objects it returns. What
// GuardFs adds: the conflict check on Put and guardObject.Update
// (conflict_guard.go), the IssueTable record of failed transfers, feed records
// for deletions and remote changes (guardnotify.go), and the hiding and
// refusal of root trash folders (trashguard.go). With withBounds, g.remote is
// a boundedFs, which gives every remote call a deadline and the breaker.
// Every remote call goes through g.remote, never through a captured inner
// object's Fs, so the decorator is inherited by all of them.
type GuardFs struct {
	remote   rclonefs.Fs
	features *rclonefs.Features
	relay    notifyRelay
	health   *remoteHealth // the breaker's state; nil without withBounds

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

	// issues is the last failed transfer per path (desktop-guardfs.md 5.7).
	issues *IssueTable

	// names and polling serve the destination shortcut (guardfree.go): the
	// folders listed lately (nil when off), and the interval the VFS asked
	// the Drive poll to run at (0: not running).
	names   *listedDirs
	polling atomic.Int64
}

// NewGuardFs wraps remote. Name, Root, String, Precision and Hashes are the
// remote's own, so rclone's cache directories (vfs/<Name>/<Root>) and every
// fs.Fingerprint string are identical to those of the unwrapped Fs.
//
// With withBounds, every call to remote goes through a boundedFs (design
// desktop-guardfs.md section 5.2). A call timeout of 0 means no deadline, but
// the breaker still runs (section 8), so reachability keeps being reported;
// without withBounds, remote is used as is.
func NewGuardFs(ctx context.Context, remote rclonefs.Fs, opts ...guardOption) *GuardFs {
	var o guardOptions
	for _, apply := range opts {
		apply(&o)
	}
	g := &GuardFs{snaps: newFPTable(maxSnapshots), gaps: newGapTable(), transfers: newFPTable(maxTransfers)}
	if o.bounds != nil {
		bo := *o.bounds
		next := bo.OnChange
		bo.OnChange = func(reachable bool, cause string) {
			g.emitMount() // a mount record: clients refetch /v1/mount (5.3)
			if next != nil {
				next(reachable, cause)
			}
		}
		b := newBoundedFs(ctx, remote, bo)
		g.health = b.c.health
		if o.destAge > 0 {
			g.names = newListedDirs(b.c.clock, o.destAge)
		}
		remote = b
	}
	g.issues = newIssueTable(nil, func(p string) { g.emitRemoved(p, feed.KindItem) })
	g.remote = remote
	g.features = guardFeatures(ctx, g, remote)
	return g
}

type guardOptions struct {
	bounds  *remoteOptions
	destAge time.Duration
}

type guardOption func(*guardOptions)

// withBounds bounds every remote call of the GuardFs (see NewGuardFs).
func withBounds(o remoteOptions) guardOption {
	return func(g *guardOptions) { g.bounds = &o }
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
func guardFeatures(ctx context.Context, g rclonefs.Fs, remote rclonefs.Fs) *rclonefs.Features {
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
	if inRootTrash(dir) {
		return nil, rclonefs.ErrorDirNotFound
	}
	epoch, at := g.names.begin()
	entries, err := g.remote.List(ctx, dir)
	shown := g.mapEntries(ctx, withoutRootTrash(entries))
	if err == nil {
		if names, ok := listedNames(entries, shown); ok {
			g.names.store(dir, epoch, at, names)
		}
	}
	return shown, err
}

// NewObject implements fs.Fs.
func (g *GuardFs) NewObject(ctx context.Context, remote string) (rclonefs.Object, error) {
	if inRootTrash(remote) {
		return nil, rclonefs.ErrorObjectNotFound
	}
	if g.destFree(remote) {
		return nil, rclonefs.ErrorObjectNotFound // see guardfree.go
	}
	if o, ok, err := g.newLinkOrFile(ctx, remote); ok {
		return o, err
	}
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
	if inRootTrash(src.Remote()) {
		// Recorded so the user sees a reason: the VFS only calls Put when the
		// write-back uploads the file, and it retries a refused one forever.
		g.recordUpload(ctx, src.Remote(), errTrashRefused)
		return nil, errTrashRefused
	}
	if reservedSuffix(src.Remote()) != "" {
		g.recordUpload(ctx, src.Remote(), errLinkName)
		return nil, errLinkName
	}
	o, err := g.upload(ctx, nil, in, src, options...)
	g.recordUpload(ctx, src.Remote(), err)
	return o, err
}

// Mkdir implements fs.Fs.
func (g *GuardFs) Mkdir(ctx context.Context, dir string) error {
	if inRootTrash(dir) {
		return errTrashRefused
	}
	done := g.expectName(dir)
	err := g.remote.Mkdir(ctx, dir)
	done(err)
	return err
}

// Rmdir implements fs.Fs.
func (g *GuardFs) Rmdir(ctx context.Context, dir string) error {
	err := g.remote.Rmdir(ctx, dir)
	g.names.dropTree(dir)
	if err == nil {
		g.emitRemoved(dir, feed.KindSubtree)
	}
	return err
}

// Move implements fs.Mover. Drive type-asserts its own object type, so the
// wrapper is removed from src and put back on the result. The base of a dirty
// source is saved first: rclone recomputes the item's fingerprint from the
// object Move returns, which would make a remote change the new base.
func (g *GuardFs) Move(ctx context.Context, src rclonefs.Object, remote string) (rclonefs.Object, error) {
	do, ok := g.remote.(rclonefs.Mover)
	if !ok {
		return nil, rclonefs.ErrorCantMove
	}
	if inRootTrash(remote) {
		return nil, errTrashRefused
	}
	to := remote
	if l := linkObjectOf(src); l != nil {
		var err error
		if to, err = linkMoveTarget(l, remote); err != nil {
			return nil, err
		}
	} else if reservedSuffix(remote) != "" {
		return nil, errLinkName
	}
	from := src.Remote()
	snap := g.snapshotMove(from)
	done, doneTo := g.expectName(remote), g.expectName(to)
	o, err := do.Move(ctx, unwrapObject(src), to)
	done(err)
	doneTo(err)
	if err == nil {
		g.moved(from, remote, snap)
		g.relay.localChange(remote)
	}
	return g.wrapMoved(o, err, remote, to != remote)
}

// Copy implements fs.Copier (server-side copy), unwrapping like Move.
func (g *GuardFs) Copy(ctx context.Context, src rclonefs.Object, remote string) (rclonefs.Object, error) {
	do, ok := g.remote.(rclonefs.Copier)
	if !ok {
		return nil, rclonefs.ErrorCantCopy
	}
	if inRootTrash(remote) {
		return nil, errTrashRefused
	}
	if linkObjectOf(src) != nil || reservedSuffix(remote) != "" {
		return nil, rclonefs.ErrorCantCopy // a Google file cannot be copied as bytes, nor made from them
	}
	done := g.expectName(remote)
	o, err := do.Copy(ctx, unwrapObject(src), remote)
	done(err)
	if err == nil {
		g.relay.localChange(remote)
	}
	return g.wrapResult(o, err)
}

// DirMove implements fs.DirMover. src is normally g itself (the VFS moves
// within one Fs); Drive wants its own *Fs.
func (g *GuardFs) DirMove(ctx context.Context, src rclonefs.Fs, srcRemote, dstRemote string) error {
	do, ok := g.remote.(rclonefs.DirMover)
	if !ok {
		return rclonefs.ErrorCantDirMove
	}
	if inRootTrash(dstRemote) {
		return errTrashRefused
	}
	if sg, ok := src.(*GuardFs); ok {
		src = sg.remote
	}
	done := g.expectName(dstRemote)
	err := do.DirMove(ctx, src, srcRemote, dstRemote)
	done(err)
	g.names.dropTree(srcRemote)
	g.names.dropTree(dstRemote)
	if err == nil {
		g.snaps.delPrefix(srcRemote)
		g.transfers.delPrefix(srcRemote)
		g.issues.ClearPrefix(srcRemote)
		g.relay.localChange(dstRemote)
	}
	return err
}

// Purge implements fs.Purger.
func (g *GuardFs) Purge(ctx context.Context, dir string) error {
	do, ok := g.remote.(rclonefs.Purger)
	if !ok {
		return rclonefs.ErrorCantPurge
	}
	err := do.Purge(ctx, dir)
	g.names.dropTree(dir)
	if err == nil {
		g.snaps.delPrefix(dir)
		g.transfers.delPrefix(dir)
		g.issues.ClearPrefix(dir)
		g.emitRemoved(dir, feed.KindSubtree)
	}
	return err
}

// DirCacheFlush implements fs.DirCacheFlusher.
func (g *GuardFs) DirCacheFlush() {
	g.names.dropAll()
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
		return callback(g.mapEntries(ctx, withoutRootTrash(entries)))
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
	do, polled := g.remote.(rclonefs.ChangeNotifier)
	if polled {
		do.ChangeNotify(ctx, g.forward, proxy)
	}
	go func() {
		defer close(proxy)
		defer g.relay.set(nil)
		defer g.pollChanged(0)
		for {
			select {
			case d, open := <-poll:
				if !open {
					return
				}
				select { // the remote may not read (it has none, or stopped)
				case proxy <- d:
					if polled {
						g.pollChanged(d)
					}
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
	g.names.changed(path, typ)
	g.snapshotChanged(path, typ)
	return g.relay.Inject(path, typ)
}

// forward is the callback handed to the remote's ChangeNotify.
func (g *GuardFs) forward(path string, typ rclonefs.EntryType) {
	g.names.changed(path, typ)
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

// wrapMoved wraps the result of a Move; a link file keeps the shown name it
// was moved to (the backend only knows its ".link.html" name).
func (g *GuardFs) wrapMoved(o rclonefs.Object, err error, shown string, link bool) (rclonefs.Object, error) {
	if o == nil || !link {
		return g.wrapResult(o, err)
	}
	return &guardObject{g: g, inner: o, shown: shown}, err
}

// wrap returns o as a guardObject (never double-wrapping).
func (g *GuardFs) wrap(o rclonefs.Object) rclonefs.Object {
	if _, ok := o.(*guardObject); ok {
		return o
	}
	return &guardObject{g: g, inner: o}
}

// unwrapObject returns the remote's own object for a guardObject.
func unwrapObject(o rclonefs.Object) rclonefs.Object {
	if w, ok := o.(*guardObject); ok {
		return w.identity()
	}
	return o
}
