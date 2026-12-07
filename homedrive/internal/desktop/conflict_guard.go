package desktop

import (
	"context"
	"errors"
	"io"
	"log/slog"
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
// Detect-only (#246): a conflict is logged at WARN and the local content is
// uploaded over the remote one, exactly as without the guard. Resolutions are
// added by #247.
func (g *GuardFs) upload(ctx context.Context, dst *guardObject, in io.Reader, src rclonefs.ObjectInfo, opts ...rclonefs.OpenOption) (rclonefs.Object, error) {
	c := g.cache.Load()
	if c == nil {
		return nil, errGuardNotReady
	}
	p := src.Remote()
	cur, err := g.currentAt(ctx, p)
	if err != nil {
		return nil, err
	}
	dec, err := g.decide(ctx, c, p, cur, src)
	if err != nil {
		return nil, err
	}
	var o rclonefs.Object
	switch dec {
	case decPut, decDeleted:
		o, err = g.remote.Put(ctx, in, src, opts...)
	case decNothing:
		o = cur
	default: // decUpdate, decConflict: by the ID of the file at the path now
		o = cur
		err = cur.Update(ctx, in, src, opts...)
	}
	if err != nil {
		return nil, err
	}
	g.snaps.del(p) // the edit the snapshot belonged to is uploaded
	g.recordTransfer(ctx, p, o)
	if dst != nil {
		dst.rebind(o, nil)
		return nil, nil
	}
	return g.wrap(o), nil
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
func (g *GuardFs) decide(ctx context.Context, c *guardCache, p string, cur rclonefs.Object, src rclonefs.ObjectInfo) (decision, error) {
	if cur != nil && isGoogleDoc(ctx, cur) {
		return decUpdate, nil // Drive refuses; not a conflict
	}
	if isCopy, err := g.isConflictCopy(ctx, c, p); err != nil {
		return 0, err
	} else if isCopy {
		return plainOrPut(cur), nil
	}
	base, source := g.baseOf(p, c)
	if cur == nil {
		if base == "" {
			return decPut, nil
		}
		slog.Warn("remote deleted or renamed while edited locally; keeping the edit as a new file",
			"op", "conflict", "path", p, "resolution", "delete_vs_modify:keep_modified", "base_source", source)
		return decDeleted, nil
	}
	var changed bool
	if base == "" {
		changed = cur.ModTime(ctx).Sub(c.localWriteTime(ctx, p, src)) > noBaseSlack
	} else {
		changed = fpChanged(base, rclonefs.Fingerprint(ctx, cur, c.fast))
	}
	if base != "" && !changed {
		return decUpdate, nil
	}
	if sameContent(ctx, cur, src) {
		return decNothing, nil
	}
	if !changed {
		return decUpdate, nil
	}
	slog.Warn("conflict detected: both sides changed; uploading the local version over the remote one (detect-only)",
		"op", "conflict", "path", p, "base_source", source,
		"local_mtime", src.ModTime(ctx), "remote_mtime", cur.ModTime(ctx))
	return decConflict, nil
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
