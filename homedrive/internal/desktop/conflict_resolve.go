package desktop

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/asnowfix/home-drive/homedrive/internal/desktop/cacheprobe"

	rclonefs "github.com/rclone/rclone/fs"
	"github.com/rclone/rclone/fs/hash"
)

// errNoSuffix is returned when the ".old.<N>" format could not be compiled.
var errNoSuffix = errors.New("desktop: .old.<N> suffix format unavailable")

// errCopyMismatch is returned when the uploaded .old.<N> does not have the
// size and MD5 of the local content.
var errCopyMismatch = errors.New("desktop: uploaded conflict copy differs from the local content")

// errNoFreeOldName is returned when no .old.<N> name is free.
var errNoFreeOldName = errors.New("desktop: no free .old.<N> name")

// oldPlan is where the loser of a conflict goes (design 6.6).
type oldPlan struct {
	path    string
	reuse   rclonefs.Object // an identical copy already on Drive, or nil
	release func()
}

// resolveConflict applies newer_wins to a conflict on p (design 6.5.1 and
// 6.5.2). It returns the object now at p and, when the remote won, the object
// describing the local content kept at the .old.<N> (the rebased form of
// guardObject). On an error nothing at p was overwritten, except that a
// failed update after a successful copy leaves the copy for the retry to
// reuse.
func (g *GuardFs) resolveConflict(ctx context.Context, c *guardCache, cur rclonefs.Object, in io.Reader, src rclonefs.ObjectInfo, source string, opts []rclonefs.OpenOption) (winner, content rclonefs.Object, err error) {
	p := src.Remote()
	localT, remoteT := g.truncated(src.ModTime(ctx)), g.truncated(cur.ModTime(ctx))
	remoteWins := remoteT.After(localT)
	resolution, who := resolutionLocal, "local"
	if remoteWins {
		resolution, who = resolutionRemote, "remote"
	}
	slog.Info("conflict detected", "op", "conflict", "path", p, "local_mtime", localT, "remote_mtime", remoteT,
		"winner", who, "base_source", source)
	if localT.Equal(remoteT) {
		slog.Warn("equal mtime conflict, checksums differ; local wins", "op", "conflict", "path", p)
	}
	loser := rclonefs.ObjectInfo(src)
	if !remoteWins {
		loser = cur
	}
	plan, err := g.planOld(ctx, c, p, loser)
	if err != nil {
		return nil, nil, g.conflictFailed(p, "", err)
	}
	defer plan.release()
	g.publishDetected(p, localT, remoteT)

	if remoteWins {
		content, err = g.keepLocalAside(ctx, plan, in, src, opts)
		winner = cur
	} else {
		winner = cur
		if err = g.keepRemoteAside(ctx, plan, cur); err == nil {
			err = cur.Update(ctx, in, src, opts...) // by ID: keeps shares and revisions
		}
	}
	if err != nil {
		return nil, nil, g.conflictFailed(p, plan.path, err)
	}
	if remoteWins {
		g.InjectChange(p, rclonefs.EntryObject) // the VFS must fetch the winner
	}
	g.InjectChange(plan.path, rclonefs.EntryObject)
	slog.Info("conflict resolved", "op", "conflict", "path", p, "resolution", resolution, "old_path", plan.path, "reused_copy", plan.reuse != nil)
	g.publishResolved(p, resolution, plan.path)
	g.auditConflict(p, resolution, plan.path)
	return winner, content, nil
}

// conflictFailed logs and audits a resolution that failed; the item stays
// dirty and the writeback retries.
func (g *GuardFs) conflictFailed(p, oldPath string, err error) error {
	err = fmt.Errorf("desktop: resolving conflict on %s: %w", p, err)
	slog.Error("conflict resolution failed, nothing overwritten", "op", "conflict", "path", p, "old_path", oldPath, "error", err)
	g.auditConflictError(p, err)
	return err
}

// keepRemoteAside is the local-newer copy (6.5.1 step 2): a server-side copy
// of the remote version to the .old.<N>, skipped when plan.reuse is set.
func (g *GuardFs) keepRemoteAside(ctx context.Context, plan oldPlan, cur rclonefs.Object) error {
	if plan.reuse != nil {
		return nil
	}
	cp, ok := g.remote.(rclonefs.Copier)
	if !ok {
		return rclonefs.ErrorCantCopy
	}
	_, err := cp.Copy(ctx, cur, plan.path)
	return err
}

// keepLocalAside is the remote-newer upload (6.5.2 step 2): the local content
// goes to the .old.<N> as a new file (PutUnchecked never updates a file that
// appeared there meanwhile). It returns the object describing that content.
func (g *GuardFs) keepLocalAside(ctx context.Context, plan oldPlan, in io.Reader, src rclonefs.ObjectInfo, opts []rclonefs.OpenOption) (rclonefs.Object, error) {
	if plan.reuse != nil {
		return plan.reuse, nil
	}
	put := g.remote.Features().PutUnchecked
	if put == nil {
		put = g.remote.Put
	}
	o, err := put(ctx, in, rclonefs.NewOverrideRemote(src, plan.path), opts...)
	if err != nil {
		return nil, err
	}
	// dst is rebased to the winner: a bad copy reaching operations.Copy's
	// verify would make it trash the winner by ID. Check here instead.
	if !copyMatches(ctx, o, src) {
		if rerr := o.Remove(ctx); rerr != nil {
			slog.Warn("could not remove a corrupt conflict copy", "op", "conflict", "old_path", plan.path, "error", rerr)
		}
		return nil, fmt.Errorf("%w: %s", errCopyMismatch, plan.path)
	}
	return o, nil
}

// truncated rounds t to the remote's precision, as newer_wins compares.
func (g *GuardFs) truncated(t time.Time) time.Time {
	if p := g.remote.Precision(); p > 0 {
		return t.Truncate(p)
	}
	return t
}

// copyMatches reports whether a freshly uploaded copy has src's content:
// the sizes are equal, and the MD5s are equal when both are known. Unlike
// sameContent it does not fail on a missing hash: a copy we just wrote is not
// removed because the remote reported no MD5.
func copyMatches(ctx context.Context, o rclonefs.Object, src rclonefs.ObjectInfo) bool {
	if o.Size() != src.Size() {
		return false
	}
	oh, err := o.Hash(ctx, hash.MD5)
	if err != nil || oh == "" {
		return true
	}
	sh, err := src.Hash(ctx, hash.MD5)
	return err != nil || sh == "" || sh == oh
}

// keepModified resolves delete-vs-modify (design 6.5.3): the remote file is
// gone, so the edit is uploaded as a new file at p.
func (g *GuardFs) keepModified(ctx context.Context, in io.Reader, src rclonefs.ObjectInfo, source string, opts []rclonefs.OpenOption) (rclonefs.Object, error) {
	p := src.Remote()
	slog.Info("conflict detected: remote deleted or renamed while edited locally; keeping the edit as a new file",
		"op", "conflict", "path", p, "resolution", resolutionKeepMod, "base_source", source)
	g.publish("conflict.detected", map[string]any{"path": p, "resolution": resolutionKeepMod, "dry_run": false})
	o, err := g.remote.Put(ctx, in, src, opts...)
	if err != nil {
		return nil, g.conflictFailed(p, "", err)
	}
	g.auditConflict(p, resolutionKeepMod, "")
	return o, nil
}

// planOld picks the .old.<N> for p (design 6.6): an identical copy already
// next to p, else the first N free on Drive, in the cache and among the
// resolutions in flight (reserved until plan.release).
func (g *GuardFs) planOld(ctx context.Context, c *guardCache, p string, loser rclonefs.ObjectInfo) (oldPlan, error) {
	m := defaultSuffix
	if m == nil {
		return oldPlan{}, errNoSuffix
	}
	dir := path.Dir(p)
	if dir == "." {
		dir = ""
	}
	entries, err := g.remote.List(ctx, dir)
	if err != nil && !errors.Is(err, rclonefs.ErrorDirNotFound) {
		return oldPlan{}, fmt.Errorf("listing %q for .old.<N>: %w", dir, err)
	}
	siblings := map[string]rclonefs.Object{}
	for _, e := range entries {
		if o, ok := e.(rclonefs.Object); ok && strings.HasPrefix(o.Remote(), p+m.Pre()) {
			siblings[o.Remote()] = o
		}
	}
	names := make([]string, 0, len(siblings))
	for n := range siblings {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if b, _, ok := m.TrimOne(n); ok && b == p && sameContent(ctx, siblings[n], loser) {
			return oldPlan{path: n, reuse: siblings[n], release: func() {}}, nil
		}
	}
	inUse := func(n string) bool {
		if _, ok := siblings[n]; ok {
			return true
		}
		st := c.probe.Lookup(n).State
		// Unknown is taken too (torn or unreadable metadata), except for a
		// name cacheprobe can never map: it answers Unknown for all of them,
		// which would leave no free N. For those the Drive listing and the
		// in-flight set decide; residual: a dirty local .old.<N> of such a
		// name that is not uploaded yet goes unseen.
		return st != cacheprobe.None && (st != cacheprobe.Unknown || cacheprobe.Encodable(n))
	}
	old, release, err := g.conf.claim(m, p, inUse)
	if err != nil {
		return oldPlan{}, err
	}
	return oldPlan{path: old, release: release}, nil
}
