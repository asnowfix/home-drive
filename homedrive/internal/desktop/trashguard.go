package desktop

import (
	"fmt"
	"strings"

	rclonefs "github.com/rclone/rclone/fs"
)

// Trash guard (desktop-guardfs.md section 5.8, issue #262).
//
// GLib's trash code (GNOME Files "Move to Trash", `gio trash`) puts a file
// that is not on the home filesystem into $topdir/.Trash-$uid, creating it at
// the mount root. On `homedrive mount` that is a folder on Drive, outside
// Drive's own trash (measured in #254). The x-gvfs-notrash mount option
// cannot be used: it is a userspace option of util-linux mount(8), which
// records it in /run/mount/utab for GLib. go-fuse's mount2 only hands its
// options to fusermount3 -o (or the mount(2) data string with direct mount),
// and neither writes utab, so the option never reaches GLib (#254 saw the same
// with `rclone mount`).
//
// So GuardFs hides these root names and refuses to create them. The VFS root
// is the Drive remote root, so "the mount root" is the empty directory path.
// Folders that already exist on Drive are only hidden, never touched.

// errTrashRefused is returned for a create or move into a root trash name. It
// wraps fs.ErrorPermissionDenied: mount2's translateError walks the wrap chain
// (fserrors.Cause) and maps that sentinel to EPERM.
var errTrashRefused = fmt.Errorf("desktop: trash folders are not allowed at the mount root: %w",
	rclonefs.ErrorPermissionDenied)

// isTrashName reports whether name is ".Trash" or ".Trash-<digits>".
func isTrashName(name string) bool {
	rest, ok := strings.CutPrefix(name, ".Trash")
	if !ok || rest == "" {
		return ok
	}
	digits, ok := strings.CutPrefix(rest, "-")
	if !ok || digits == "" {
		return false
	}
	for _, c := range digits {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// inRootTrash reports whether the remote path is a root trash folder or lies
// below one (its first component is a trash name).
func inRootTrash(remote string) bool {
	first, _, _ := strings.Cut(remote, "/")
	return isTrashName(first)
}

// withoutRootTrash drops the entries that are, or lie below, a root trash
// folder. Remote paths are relative to the remote root, so this holds for any
// listing, including ListR batches.
func withoutRootTrash(entries rclonefs.DirEntries) rclonefs.DirEntries {
	out := make(rclonefs.DirEntries, 0, len(entries))
	for _, e := range entries {
		if !inRootTrash(e.Remote()) {
			out = append(out, e)
		}
	}
	return out
}
