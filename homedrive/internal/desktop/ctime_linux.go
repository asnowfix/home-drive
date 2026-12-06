//go:build linux

package desktop

import (
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// fileCtime returns the inode change time of root/rel (writes, renames and
// utimes all bump it).
func fileCtime(root, rel string) (time.Time, bool) {
	fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return time.Time{}, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return time.Time{}, false
	}
	return time.Unix(int64(st.Ctim.Sec), int64(st.Ctim.Nsec)), true //nolint:unconvert // 32-bit fields
}
