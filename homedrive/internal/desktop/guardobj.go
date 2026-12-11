package desktop

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/feed"
)

// guardObject wraps a remote object. The VFS reads File.o concurrently with
// the writeback goroutine, and a later change (the rebased form of
// desktop-conflicts.md 6.5.2) swaps what the object describes, so the two
// fields below are only touched under mu.
//
//   - inner is the identity: the file at the path now (ID, Remove, Update,
//     SetModTime, Remote, source of Move/Copy).
//   - content is nil, or the object describing the content now on Drive when
//     it differs from inner (Size, Hash, ModTime, Open).
//
// Optional interfaces: IDer, ParentIDer, MimeTyper and Metadataer are
// forwarded. ObjectUnWrapper is not (it would let callers reach the unguarded
// object), nor are SetMetadataer, SetTierer and GetTierer (Drive has no
// tiers, and nothing in the VFS or operations.Copy sets metadata on the
// remote object).
type guardObject struct {
	g       *GuardFs
	mu      sync.RWMutex
	inner   rclonefs.Object
	content rclonefs.Object
	// shown is the name a link file (gdoclink.go) is shown under, "" for
	// every other object. It is set once, when the object is made.
	shown string
}

// rebind swaps what the object describes. content may be nil.
func (o *guardObject) rebind(identity, content rclonefs.Object) {
	o.mu.Lock()
	o.inner, o.content = identity, content
	o.mu.Unlock()
}

// identity returns the object at the path.
func (o *guardObject) identity() rclonefs.Object {
	o.mu.RLock()
	defer o.mu.RUnlock()
	return o.inner
}

// view returns the object that describes the content.
func (o *guardObject) view() rclonefs.Object {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.content != nil {
		return o.content
	}
	return o.inner
}

// Fs implements fs.DirEntry: the GuardFs, so SameConfig checks see one Fs.
func (o *guardObject) Fs() rclonefs.Info { return o.g }

// String implements fs.DirEntry.
func (o *guardObject) String() string { return o.identity().String() }

// Remote implements fs.DirEntry.
func (o *guardObject) Remote() string {
	if o.shown != "" {
		return o.shown
	}
	return o.identity().Remote()
}

// ModTime implements fs.DirEntry.
func (o *guardObject) ModTime(ctx context.Context) time.Time { return o.view().ModTime(ctx) }

// Size implements fs.DirEntry.
func (o *guardObject) Size() int64 { return o.view().Size() }

// Hash implements fs.ObjectInfo.
func (o *guardObject) Hash(ctx context.Context, ty hash.Type) (string, error) {
	return o.view().Hash(ctx, ty)
}

// Storable implements fs.ObjectInfo.
func (o *guardObject) Storable() bool { return o.identity().Storable() }

// SetModTime implements fs.Object. For a dirty item it refuses with
// ErrorCantSetModTime, which rclone treats as a no-op (file.go
// _applyPendingModTime): stamping the remote would give it the local touch
// time and skew newer_wins, while the new mtime is in the cache file and
// travels with the upload. No base snapshot is taken (design 6.3): a touch
// changes neither the MD5 nor the fingerprint source.
func (o *guardObject) SetModTime(ctx context.Context, t time.Time) error {
	if o.shown != "" {
		return rclonefs.ErrorCantSetModTime // a touch must not change the Google file's modification time
	}
	if o.g.isDirty(o.Remote()) {
		slog.Debug("skipped remote SetModTime of a file with unuploaded changes", "op", "conflict", "path", o.Remote())
		return rclonefs.ErrorCantSetModTime
	}
	return o.identity().SetModTime(ctx, t)
}

// Open implements fs.Object. It reads through view(): when a later change sets
// content (D4's remote-newer copy), that object must come from g.remote (the
// boundedFs), or Open is no longer bounded to time to first byte.
func (o *guardObject) Open(ctx context.Context, options ...rclonefs.OpenOption) (io.ReadCloser, error) {
	v := o.view()
	rc, err := v.Open(ctx, options...)
	o.g.recordOpen(ctx, o.Remote(), err)
	if err == nil {
		o.g.recordTransfer(ctx, o.Remote(), v) // the version the cache now holds
	}
	return rc, err
}

// Update implements fs.Object through the conflict check. Every outcome ends
// in rebind inside upload (design M1: operations.Copy verifies and, on a
// mismatch, removes this object itself). No lock is held across the upload.
func (o *guardObject) Update(ctx context.Context, in io.Reader, src rclonefs.ObjectInfo, options ...rclonefs.OpenOption) error {
	if o.shown != "" {
		o.g.recordUpload(ctx, o.shown, errLinkReadOnly)
		return errLinkReadOnly
	}
	_, err := o.g.upload(ctx, o, in, src, options...)
	o.g.recordUpload(ctx, src.Remote(), err)
	return err
}

// Remove implements fs.Object. What is known about the path goes with it.
func (o *guardObject) Remove(ctx context.Context) error {
	path := o.Remote()
	err := o.identity().Remove(ctx)
	if err == nil {
		o.g.forget(path)
		o.g.emitRemoved(path, feed.KindItem)
	}
	return err
}

// ID implements fs.IDer.
func (o *guardObject) ID() string {
	if d, ok := o.identity().(rclonefs.IDer); ok {
		return d.ID()
	}
	return ""
}

// ParentID implements fs.ParentIDer.
func (o *guardObject) ParentID() string {
	if d, ok := o.identity().(rclonefs.ParentIDer); ok {
		return d.ParentID()
	}
	return ""
}

// MimeType implements fs.MimeTyper.
func (o *guardObject) MimeType(ctx context.Context) string {
	if d, ok := o.identity().(rclonefs.MimeTyper); ok {
		return d.MimeType(ctx)
	}
	return ""
}

// Metadata implements fs.Metadataer; nil when the remote object has none.
func (o *guardObject) Metadata(ctx context.Context) (rclonefs.Metadata, error) {
	if d, ok := o.identity().(rclonefs.Metadataer); ok {
		return d.Metadata(ctx)
	}
	return nil, nil
}
