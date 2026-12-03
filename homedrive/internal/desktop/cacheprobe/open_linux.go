package cacheprobe

import (
	"os"
	"syscall"
)

// readMeta opens the metadata file without following a symlink and without
// blocking on a FIFO, then reads it with a size bound.
func readMeta(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return readBounded(f)
}
