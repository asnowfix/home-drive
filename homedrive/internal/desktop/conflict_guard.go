package desktop

import (
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/cacheprobe"
	"github.com/asnowfix/home-drive/homedrive/internal/oldsuffix"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

// errGuardNotReady is returned by an upload that arrives before the mounter
// has told the guard where the VFS keeps its cache metadata (the first
// milliseconds after vfs.New). The writeback retries.
var errGuardNotReady = errors.New("desktop: VFS cache location not known yet")

// defaultSuffix recognises ".old.<N>" names (design 6.4 step 1). Desktop mode
// has no suffix setting; the Nautilus extension assumes this format.
var defaultSuffix = func() *oldsuffix.Matcher {
	m, err := oldsuffix.New(oldsuffix.DefaultFormat)
	if err != nil {
		return nil // the copy rule is then off; the default format is valid
	}
	return m
}()

// googleAppsPrefix starts the MIME type of every Google-native document.
const googleAppsPrefix = "application/vnd.google-apps."

// noBaseSlack is how much newer than the local write the remote must be, with
// no base known, to count as a change made after it (design 6.4).
const noBaseSlack = time.Second

// decision is what an upload does (design 6.4 table).
type decision int

const (
	decPut     decision = iota // nothing at the path: create it
	decUpdate                  // update the file at the path, by its current ID
	decNothing                 // the remote already has this content
	decConflict
	decDeleted // base known, remote gone: delete-vs-modify
)

// upload is the body of GuardFs.Put (dst nil) and guardObject.Update. It
// returns the remote object now at the path; for an update it also rebinds
// dst to it (design M1: operations.Copy verifies dst itself and removes it by
// ID on a mismatch, so every outcome must leave dst describing the remote).
//
// A conflict is resolved by newer_wins (conflict_resolve.go): the loser is
// kept at <path>.old.<N>. When the remote wins, the object returned is the
// rebased form, whose content is the local one kept at the .old.<N>.
func (g *GuardFs) upload(ctx context.Context, dst *guardObject, in io.Reader, src rclonefs.ObjectInfo, opts ...rclonefs.OpenOption) (rclonefs.Object, error) {
	c := g.cache.Load()
	if c == nil {
		return nil, errGuardNotReady
	}
	p := src.Remote()
	defer g.noteUpload(p)() // the folder is forgotten before the upload and after
	cur, err := g.currentAt(ctx, p)
	if err != nil {
		return nil, err
	}
	dec, source, err := g.decide(ctx, c, p, cur, src)
	if err != nil {
		return nil, err
	}
	var o, content rclonefs.Object
	switch dec {
	case decPut:
		o, err = g.remote.Put(ctx, in, src, opts...)
	case decDeleted:
		o, err = g.keepModified(ctx, in, src, source, opts)
	case decNothing:
		o = cur
	case decConflict:
		o, content, err = g.resolveConflict(ctx, c, cur, in, src, source, opts)
	default: // decUpdate: by the ID of the file at the path now
		o = cur
		err = cur.Update(ctx, in, src, opts...)
	}
	if err != nil {
		return nil, err
	}
	// Order matters (#287): a change notification can arrive at any point
	// after the remote call. The record comes first so the gap marker is not
	// cleared by a stale record; the snapshot goes last, dropping one a
	// notification took before the marker existed.
	if content != nil {
		g.recordTransfer(ctx, p, content) // the cache holds the local content
	} else {
		g.recordTransfer(ctx, p, o)
	}
	g.gaps.set(p)  // rclone clears Dirty a moment later: no snapshot until then
	g.snaps.del(p) // the edit the snapshot belonged to is uploaded
	g.relay.localChange(p)
	if dst != nil {
		dst.rebind(o, content)
		return nil, nil
	}
	return g.wrapContent(o, content), nil
}

// wrapContent wraps o, in the rebased form when content is set.
func (g *GuardFs) wrapContent(o, content rclonefs.Object) rclonefs.Object {
	if content == nil {
		return g.wrap(o)
	}
	return &guardObject{g: g, inner: o, content: content}
}

// currentAt returns the remote's own object at p, nil when there is none.
func (g *GuardFs) currentAt(ctx context.Context, p string) (rclonefs.Object, error) {
	o, err := g.remote.NewObject(ctx, p)
	if errors.Is(err, rclonefs.ErrorObjectNotFound) {
		return nil, nil
	}
	return o, err
}

// decide applies the table of design 6.4.
// source is where the base came from (the base_source log field).
func (g *GuardFs) decide(ctx context.Context, c *guardCache, p string, cur rclonefs.Object, src rclonefs.ObjectInfo) (dec decision, source string, err error) {
	if cur != nil && isGoogleDoc(ctx, cur) {
		return decUpdate, "", nil // Drive refuses; not a conflict
	}
	if isCopy, err := g.isConflictCopy(ctx, c, p); err != nil {
		return 0, "", err
	} else if isCopy {
		return plainOrPut(cur), "", nil
	}
	base, source := g.baseOf(p, c)
	if cur == nil {
		if base == "" {
			return decPut, source, nil
		}
		return decDeleted, source, nil
	}
	var changed bool
	if base == "" {
		changed = cur.ModTime(ctx).Sub(c.localWriteTime(ctx, p, src)) > noBaseSlack
	} else {
		changed = fpChanged(base, rclonefs.Fingerprint(ctx, cur, c.fast))
	}
	if base != "" && !changed {
		return decUpdate, source, nil
	}
	if sameContent(ctx, cur, src) {
		return decNothing, source, nil
	}
	if !changed {
		return decUpdate, source, nil
	}
	return decConflict, source, nil
}

func plainOrPut(cur rclonefs.Object) decision {
	if cur == nil {
		return decPut
	}
	return decUpdate
}

// isConflictCopy applies the copy rule (design 6.4 step 1): p is a conflict
// copy when any prefix reached by repeatedly trimming one ".old.<N>" suffix
// exists in the cache or on Drive, so a copy is never checked for conflicts
// and no chains form. At most one NewObject per prefix, none for a name
// without a suffix.
func (g *GuardFs) isConflictCopy(ctx context.Context, c *guardCache, p string) (bool, error) {
	m := defaultSuffix
	if m == nil {
		return false, nil
	}
	for {
		base, _, ok := m.TrimOne(p)
		if !ok {
			return false, nil
		}
		p = base
		if st := c.probe.Probe(p); st == cacheprobe.Full || st == cacheprobe.Partial {
			return true, nil
		}
		o, err := g.currentAt(ctx, p)
		if err != nil {
			return false, err
		}
		if o != nil {
			return true, nil
		}
	}
}

// sameContent reports whether the remote object already holds src's bytes:
// equal sizes and equal MD5. The source's MD5 is only computed (a read of
// the cache file) when the sizes match and the remote has one.
func sameContent(ctx context.Context, cur rclonefs.Object, src rclonefs.ObjectInfo) bool {
	if cur.Size() != src.Size() {
		return false
	}
	ch, err := cur.Hash(ctx, hash.MD5)
	if err != nil || ch == "" {
		return false
	}
	sh, err := src.Hash(ctx, hash.MD5)
	return err == nil && sh == ch
}

// isGoogleDoc reports a Google-native document (no MD5, size -1) that Drive
// refuses to update.
func isGoogleDoc(ctx context.Context, o rclonefs.Object) bool {
	if d, ok := o.(rclonefs.MimeTyper); ok {
		return strings.HasPrefix(d.MimeType(ctx), googleAppsPrefix)
	}
	return false
}
