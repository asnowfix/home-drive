package cacheprobe

import (
	"os"
	"syscall"
)

// readMeta opens the metadata file without following a symlink and without
// blocking on a FIFO, then reads it with a size bound. O_NOFOLLOW covers
// only the last path element; the parent directories lie inside the cache
// directory, which rclone creates and owns (mode 0700 below the user's
// cache), so a symlink planted there would need that user's own rights.
func readMeta(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return readBounded(f)
}
