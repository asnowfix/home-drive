package rcloneclient

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	rclonefs "github.com/rclone/rclone/fs"
)

// danglingShortcutMimeType is the mime type rclone's backend/drive assigns
// (in resolveShortcut, when the shortcut target returns 404) to a dangling
// Drive shortcut. It is not a real Google mime type; it is pinned to rclone
// v1.75.2 and must be re-checked when rclone is upgraded.
const danglingShortcutMimeType = "application/vnd.google-apps.shortcut.dangling"

// DownloadFile downloads the remote file at remotePath to localPath,
// preserving the remote mtime for loop-prevention.
func (r *RcloneFS) DownloadFile(ctx context.Context, remotePath, localPath string) error {
	obj, err := r.lookupFile(ctx, remotePath)
	if err != nil {
		return fmt.Errorf("rcloneclient: open remote %q: %w", remotePath, err)
	}

	// rclone's drive backend marks a shortcut whose target is gone with a
	// made-up mime type and only fails later, in Open, with a plain
	// errors.New. Classify it here by structure (issue #82).
	if rclonefs.MimeType(ctx, obj) == danglingShortcutMimeType {
		return fmt.Errorf("rcloneclient: download %q: %w", remotePath, ErrDanglingShortcut)
	}

	rc, err := obj.Open(ctx)
	if err != nil {
		return fmt.Errorf("rcloneclient: open stream %q: %w", remotePath, err)
	}
	defer func() { _ = rc.Close() }()

	if err := os.MkdirAll(filepath.Dir(localPath), 0o755); err != nil {
		return fmt.Errorf("rcloneclient: mkdirall for %q: %w", localPath, err)
	}

	spec := downloadSpec{size: obj.Size(), md5: remoteMD5(ctx, obj), mtime: obj.ModTime(ctx)}
	if err := atomicWrite(localPath, spec, rc); err != nil {
		return fmt.Errorf("rcloneclient: download %q: %w", localPath, err)
	}
	return nil
}

// remoteMD5 returns the MD5 the backend advertises for obj, or "" when it
// has none (or the lookup fails: the size check still applies). The hash
// type is discovered through the Fs's own hash set so no rclone fs/hash
// import is needed outside desktop code.
func remoteMD5(ctx context.Context, obj rclonefs.Object) string {
	f := obj.Fs()
	if f == nil {
		return ""
	}
	for _, t := range f.Hashes().Array() {
		if t.String() != "md5" {
			continue
		}
		sum, err := obj.Hash(ctx, t)
		if err != nil {
			return ""
		}
		return sum
	}
	return ""
}
