package desktop

import (
	"errors"

	// The VFS cache stores its data and metadata through rclone's local
	// backend (vfs/vfscache/cache.go). Without it rclone logs an error and
	// silently runs with no cache (#234). Desktop code is the only place
	// allowed to import it (homedrive-rclone-import skill, AGENTS.md).
	_ "github.com/rclone/rclone/backend/local"
	"github.com/rclone/rclone/fs/rc"
)

// ErrVFSCacheDisabled is returned when the VFS came up without its disk
// cache: rclone only logs that failure, so the mount checks for it.
var ErrVFSCacheDisabled = errors.New("desktop: VFS disk cache is disabled (see the rclone log line above)")

// requireDiskCache checks VFS.Stats() for the "diskCache" entry that rclone
// adds only when the cache was created (vfs/vfs.go, VFS.Stats).
func requireDiskCache(stats rc.Params) error {
	if _, ok := stats["diskCache"].(rc.Params); !ok {
		return ErrVFSCacheDisabled
	}
	return nil
}
