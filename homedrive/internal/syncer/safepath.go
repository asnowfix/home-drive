package syncer

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/asnowfix/home-drive/homedrive/internal/rcloneclient"
)

// ErrUnsafeRemotePath is returned when a remote path cannot be mapped to a
// location strictly inside the local root (issue #161).
var ErrUnsafeRemotePath = errors.New("unsafe remote path")

// localPathFor maps a remote-relative path to its absolute local path under
// root. Every join of a Drive-supplied path (listing, change, conflict
// target) onto local_root goes through it: the path must be a valid remote
// path (no "..", empty or "." component, no backslash or NUL) and the joined
// result must still lie strictly under root. Joins that are not Drive-fed do
// not use it: paths from the local walk, or journal paths that were
// validated before being journaled (chain repair, retention GC, the
// pull_subtree sweep, bisync's read-only Lstat in deleteRemote). Besides the
// lexical check it refuses a path whose existing components, the last one
// included, are symlinks (ErrThroughSymlink): a Drive-fed write, rename or
// delete must never go through a link (issue #191; the copy_resolved_links
// opt-in puts Drive paths at and under links on purpose, push-only).
func localPathFor(root, rel string) (string, error) {
	if !rcloneclient.ValidRemotePath(rel) {
		return "", fmt.Errorf("%w: %q", ErrUnsafeRemotePath, rel)
	}
	clean := filepath.Clean(root)
	full := filepath.Join(clean, filepath.FromSlash(rel))
	r, err := filepath.Rel(clean, full)
	if err != nil || r == "." || r == ".." || filepath.IsAbs(r) ||
		strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("%w: %q", ErrUnsafeRemotePath, rel)
	}
	if err := rejectSymlinkedPath(clean, r); err != nil {
		return "", err
	}
	return full, nil
}

// ErrThroughSymlink is returned when a local path to write goes through, or
// is, a symlink under the root. It wraps ErrUnsafeRemotePath.
var ErrThroughSymlink = fmt.Errorf("%w: through a symlink", ErrUnsafeRemotePath)

// rejectSymlinkedPath Lstats each component of rel under root, stopping at
// the first one that does not exist (nothing below it can be a link). Any
// other Lstat error (permission, I/O) is returned: the path cannot be vetted,
// so it is refused rather than assumed link-free.
func rejectSymlinkedPath(root, rel string) error {
	_, err := firstSymlink(root, rel)
	return err
}

// firstSymlink returns the root-relative (OS separator) path of the first
// symlink component of rel, with ErrThroughSymlink, or "" and nil when there
// is none and a missing component ended the walk.
func firstSymlink(root, rel string) (string, error) {
	cur := root
	for _, comp := range strings.Split(rel, string(filepath.Separator)) {
		cur = filepath.Join(cur, comp)
		fi, err := os.Lstat(cur)
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil
		}
		if err != nil {
			return "", fmt.Errorf("checking %q for symlinks: %w", filepath.ToSlash(rel), err)
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			link, _ := filepath.Rel(root, cur)
			return link, fmt.Errorf("%w: %q", ErrThroughSymlink, filepath.ToSlash(rel))
		}
	}
	return "", nil
}

// logThroughSymlink logs, at ERROR, a Drive-derived write or delete that
// localPathFor refused because rel is or goes through a symlink (issue
// #166). Any other error is left to its existing handling.
func logThroughSymlink(log *slog.Logger, op, rel string, err error) {
	if errors.Is(err, ErrThroughSymlink) {
		log.Error("refused: Drive change goes through a symlink in local_root",
			"op", op, "origin", "remote", "path", rel, "error", err)
	}
}

// symlinkedAncestor reports whether a directory component above rel (the
// last component excluded) is a symlink under root. It costs one Lstat per
// ancestor, stopping at the first missing component.
func symlinkedAncestor(root, rel string) bool {
	_, ok := symlinkedAncestorPath(root, rel)
	return ok
}

// symlinkedAncestorPath is symlinkedAncestor that also returns the
// root-relative slash path of the offending link. A component that cannot be
// lstat-ed for another reason than absence counts as not vetted: the path is
// reported through itself.
func symlinkedAncestorPath(root, rel string) (string, bool) {
	dir := filepath.Dir(filepath.FromSlash(rel))
	if dir == "." {
		return "", false
	}
	link, err := firstSymlink(filepath.Clean(root), dir)
	if err == nil {
		return "", false
	}
	if link == "" {
		link = dir
	}
	return filepath.ToSlash(link), true
}
