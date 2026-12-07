package desktop

import (
	"context"
	"io"
	"time"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

// boundedObject is the fs.Object half of boundedFs (design desktop-guardfs.md
// section 5.2). The Drive calls an object makes go through the same
// remoteCaller as the Fs's:
//
//   - Open is bounded to time to first byte. The inner ctx then lives until the
//     returned ReadCloser is closed (a stalled stream is bounded by the
//     connection's idle timeout), and a ReadCloser that arrives after the
//     caller gave up is closed (callOpen).
//   - SetModTime and Remove are metadata calls.
//   - Update is an upload: no total deadline, the breaker applies first.
//
// The accessors (Size, ModTime, Hash, ...) are local and forwarded. The
// optional interfaces IDer, ParentIDer, MimeTyper and Metadataer are
// forwarded, like guardObject does. Move and Copy unwrap the object before
// calling Drive, which type-asserts its own object type.
type boundedObject struct {
	b     *boundedFs
	inner rclonefs.Object
}

// wrap returns o as a boundedObject (never double-wrapping), keeping a nil
// object nil.
func (b *boundedFs) wrap(o rclonefs.Object) rclonefs.Object {
	switch o.(type) {
	case nil, *boundedObject:
		return o
	}
	return &boundedObject{b: b, inner: o}
}

// wrapEntries wraps the objects of a listing batch; directories pass through.
func (b *boundedFs) wrapEntries(entries rclonefs.DirEntries) rclonefs.DirEntries {
	out := make(rclonefs.DirEntries, len(entries))
	for i, e := range entries {
		if o, ok := e.(rclonefs.Object); ok {
			e = b.wrap(o)
		}
		out[i] = e
	}
	return out
}

// unwrapBounded returns Drive's own object for a boundedObject, looking
// through a guardObject too.
func unwrapBounded(o rclonefs.Object) rclonefs.Object {
	if g, ok := o.(*guardObject); ok {
		o = g.identity()
	}
	if w, ok := o.(*boundedObject); ok {
		return w.inner
	}
	return o
}

// Fs implements fs.DirEntry.
func (o *boundedObject) Fs() rclonefs.Info { return o.b }

// String implements fs.DirEntry.
func (o *boundedObject) String() string { return o.inner.String() }

// Remote implements fs.DirEntry.
func (o *boundedObject) Remote() string { return o.inner.Remote() }

// ModTime implements fs.DirEntry.
func (o *boundedObject) ModTime(ctx context.Context) time.Time { return o.inner.ModTime(ctx) }

// Size implements fs.DirEntry.
func (o *boundedObject) Size() int64 { return o.inner.Size() }

// Hash implements fs.ObjectInfo.
func (o *boundedObject) Hash(ctx context.Context, ty hash.Type) (string, error) {
	return o.inner.Hash(ctx, ty)
}

// Storable implements fs.ObjectInfo.
func (o *boundedObject) Storable() bool { return o.inner.Storable() }

// SetModTime implements fs.Object: a metadata call.
func (o *boundedObject) SetModTime(ctx context.Context, t time.Time) error {
	return o.b.metaErr(ctx, o.Remote(), func(ctx context.Context) error { return o.inner.SetModTime(ctx, t) })
}

// Open implements fs.Object: bounded to the first byte (callOpen).
func (o *boundedObject) Open(ctx context.Context, options ...rclonefs.OpenOption) (io.ReadCloser, error) {
	return callOpen(o.b.c, ctx, o.Remote(), o.b.d, func(ctx context.Context) (io.ReadCloser, error) {
		return o.inner.Open(ctx, options...)
	})
}

// Update implements fs.Object: upload class, no total deadline.
func (o *boundedObject) Update(ctx context.Context, in io.Reader, src rclonefs.ObjectInfo, options ...rclonefs.OpenOption) error {
	return o.b.c.call(ctx, opUpload, o.Remote(), 0, func(ctx context.Context) error {
		return o.inner.Update(ctx, in, src, options...)
	})
}

// Remove implements fs.Object: a metadata call.
func (o *boundedObject) Remove(ctx context.Context) error {
	return o.b.metaErr(ctx, o.Remote(), o.inner.Remove)
}

// ID implements fs.IDer.
func (o *boundedObject) ID() string {
	if d, ok := o.inner.(rclonefs.IDer); ok {
		return d.ID()
	}
	return ""
}

// ParentID implements fs.ParentIDer.
func (o *boundedObject) ParentID() string {
	if d, ok := o.inner.(rclonefs.ParentIDer); ok {
		return d.ParentID()
	}
	return ""
}

// MimeType implements fs.MimeTyper.
func (o *boundedObject) MimeType(ctx context.Context) string {
	if d, ok := o.inner.(rclonefs.MimeTyper); ok {
		return d.MimeType(ctx)
	}
	return ""
}

// Metadata implements fs.Metadataer; nil when the remote object has none.
func (o *boundedObject) Metadata(ctx context.Context) (rclonefs.Metadata, error) {
	if d, ok := o.inner.(rclonefs.Metadataer); ok {
		return d.Metadata(ctx)
	}
	return nil, nil
}
