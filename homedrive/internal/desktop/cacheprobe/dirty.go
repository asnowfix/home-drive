package cacheprobe

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// ScanDirty walks the whole metadata tree and returns the paths (relative to
// the metadata root, in the on-disk encoding, usable with Recheck only) of the
// items that hold local changes not yet uploaded. rclone saves Dirty=true at
// the first write (vfs/vfscache/item.go, Item.WriteAt -> _dirty -> _save), so
// this includes a file still open for write, which the upload queue does not
// show until the file closes.
//
// A metadata file that cannot be read or parsed (rclone rewrites it in place,
// so a reader can see a torn one; or it is over the size bound) counts as
// dirty: the caller waits at worst until its own timeout, and never ends a
// flush early on a file it could not judge. A file that vanishes during the
// walk is clean.
//
// The cost is one directory walk and one bounded read per metadata file, so
// callers should not repeat it at a high rate on a large cache: scan once,
// then Recheck the result.
func (p *Probe) ScanDirty() []string {
	if p == nil || p.root == "" {
		return nil
	}
	var out []string
	_ = filepath.WalkDir(p.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil // unreadable subtree: nothing below it can be judged
		}
		if p.dirtyAt(path) {
			if rel, err := filepath.Rel(p.root, path); err == nil {
				out = append(out, rel)
			}
		}
		return nil
	})
	return out
}

// Recheck re-reads the metadata of paths returned by ScanDirty and returns
// those still dirty. It reads only those files, so it is cheap to repeat.
func (p *Probe) Recheck(paths []string) []string {
	if p == nil || p.root == "" {
		return nil
	}
	var out []string
	for _, rel := range paths {
		if p.dirtyAt(filepath.Join(p.root, rel)) {
			out = append(out, rel)
		}
	}
	return out
}

// dirtyAt reports whether the metadata file at path says Dirty, or cannot be
// judged (see ScanDirty).
func (p *Probe) dirtyAt(path string) bool {
	b, err := readMeta(path)
	if errors.Is(err, os.ErrNotExist) {
		return false
	}
	if err != nil {
		return true
	}
	in := parse(b)
	return in.State == Unknown || in.Dirty
}
