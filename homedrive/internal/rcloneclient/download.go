package rcloneclient

import (
	"context"
	"fmt"
	"io"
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

	f, err := os.Create(localPath)
	if err != nil {
		return fmt.Errorf("rcloneclient: create %q: %w", localPath, err)
	}
	defer func() { _ = f.Close() }()

	if _, err := io.Copy(f, rc); err != nil {
		return fmt.Errorf("rcloneclient: download %q: %w", localPath, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("rcloneclient: close %q: %w", localPath, err)
	}

	mtime := obj.ModTime(ctx)
	if err := os.Chtimes(localPath, mtime, mtime); err != nil {
		r.log.Warn("failed to preserve mtime after download",
			"path", localPath, "error", err)
	}
	return nil
}
