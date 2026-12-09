//go:build !linux

package desktop

import (
	"os"
	"path/filepath"
	"time"
)

// fileCtime has no portable ctime off Linux (desktop mode is Linux only);
// the mtime keeps the package building and type-checking on macOS.
func fileCtime(root, rel string) (time.Time, bool) {
	fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return time.Time{}, false
	}
	return fi.ModTime(), true
}
